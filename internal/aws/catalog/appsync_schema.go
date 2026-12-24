package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// AWS AppSync GraphQL schemas and resolvers. GraphQL APIs and data sources
// are rows of aws_catalog_resources; the schema of an API and its resolvers
// live in the two tables below and are removed with the API row. Nothing here
// answers a query (appsync_traffic.go does) and nothing evaluates a mapping
// template or resolver code.
const appSyncSchema = `
CREATE TABLE IF NOT EXISTS aws_appsync_schemas(api TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, definition BLOB, status TEXT NOT NULL CHECK(status IN ('SUCCESS','FAILED')), details TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_appsync_resolvers(seq INTEGER PRIMARY KEY AUTOINCREMENT, api TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, type_name TEXT NOT NULL, field_name TEXT NOT NULL, data_source TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(api,type_name,field_name));
`

// appSyncMaxResolvers bounds the resolvers of one API. It is a simulator
// choice: the AWS AppSync quota table names no resolver count.
const appSyncMaxResolvers = 200

// relaxAppSyncTemplatePattern lets a mapping template span lines. The model
// pattern is ^.*$, which the engine anchors and Go's "." stops at a line
// terminator, while the official templates are multi-line documents.
func relaxAppSyncTemplatePattern(model *Model) {
	if shape := model.Shapes["MappingTemplate"]; shape != nil && shape.Pattern == `^.*$` {
		shape.Pattern = `(?s)^.*$`
	}
}

func appSyncBad(format string, args ...any) error {
	return Failure("BadRequestException", fmt.Sprintf(format, args...))
}

func appSyncMissing(format string, args ...any) error {
	return &fault{kind: "notfound", message: fmt.Sprintf(format, args...)}
}

// appSyncAPI resolves the GraphQL API of a request by its apiId only.
func (q *request) appSyncAPI(db querier) (row, error) {
	id, _ := q.input["apiId"].(string)
	api, err := findBy(db, "appsync", q.region, "graphqlApi", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, appSyncMissing("GraphQL API %s was not found.", id)
	}
	return api, err
}

// appSyncRead runs the reads of one request in a single transaction, so an
// API deleted meanwhile gives NotFoundException and never a partial answer.
func (q *request) appSyncRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

func (q *request) appSyncOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid AWS AppSync output")
	}
	return out.(map[string]any), nil
}

type appSyncStoredSchema struct {
	definition []byte // the last definition that was accepted; nil when none was
	status     string
	details    string
	found      bool
}

func appSyncLoadSchema(db querier, api string) (appSyncStoredSchema, error) {
	var s appSyncStoredSchema
	err := db.QueryRow("SELECT definition,status,details FROM aws_appsync_schemas WHERE api=?", api).Scan(&s.definition, &s.status, &s.details)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	s.found = err == nil
	return s, err
}

// appSyncActiveSchema parses the accepted definition of an API. The parse
// succeeded when the definition was stored, so a failure is a damaged row.
func appSyncActiveSchema(db querier, api string) (*sdlSchema, error) {
	stored, err := appSyncLoadSchema(db, api)
	if err != nil || stored.definition == nil {
		return nil, err
	}
	schema, err := parseSDL(stored.definition)
	if err != nil {
		return nil, errors.New("stored AWS AppSync schema is invalid")
	}
	return schema, nil
}

// appSyncOrphan names the first resolver whose field a new schema lacks.
func appSyncOrphan(tx *sql.Tx, api string, schema *sdlSchema) (string, error) {
	rows, err := tx.Query("SELECT type_name,field_name FROM aws_appsync_resolvers WHERE api=? ORDER BY seq", api)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var typeName, fieldName string
		if err := rows.Scan(&typeName, &fieldName); err != nil {
			return "", err
		}
		if _, found := schema.hasField(typeName, fieldName); !found {
			return typeName + "." + fieldName, nil
		}
	}
	return "", rows.Err()
}

func appSyncStartSchema(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	definition, _ := q.input["definition"].([]byte)
	status, details := "SUCCESS", ""
	schema, problem := parseSDL(definition)
	if problem == nil {
		problem = schema.checkDefaults()
	}
	err := q.commit(func(tx *sql.Tx) error {
		api, err := q.appSyncAPI(tx)
		if err != nil {
			return err
		}
		if api.Document["apiType"] == "MERGED" {
			return appSyncBad("The schema of a merged API comes from its source APIs, which the simulator does not implement.")
		}
		if problem == nil {
			orphan, err := appSyncOrphan(tx, api.ARN, schema)
			if err != nil {
				return err
			}
			if orphan != "" {
				status, details = "FAILED", "The schema does not define the field "+orphan+", which has a resolver. Delete the resolver first."
			} else {
				details = fmt.Sprintf("The schema was stored with %d types.", len(schema.types))
			}
		} else {
			status, details = "FAILED", "Failed to parse the schema document: "+problem.Error()
		}
		if status == "FAILED" {
			_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_appsync_schemas(api,definition,status,details) VALUES(?,NULL,'FAILED',?)
				ON CONFLICT(api) DO UPDATE SET status='FAILED', details=excluded.details`, api.ARN, details)
			return err
		}
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_appsync_schemas(api,definition,status,details) VALUES(?,?,'SUCCESS',?)
			ON CONFLICT(api) DO UPDATE SET definition=excluded.definition, status='SUCCESS', details=excluded.details`, api.ARN, definition, details)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.appSyncOutput(map[string]any{"status": status})
}

func appSyncSchemaStatus(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var stored appSyncStoredSchema
	err := q.appSyncRead(func(tx *sql.Tx) error {
		api, err := q.appSyncAPI(tx)
		if err != nil {
			return err
		}
		stored, err = appSyncLoadSchema(tx, api.ARN)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !stored.found {
		return q.appSyncOutput(map[string]any{"status": "NOT_APPLICABLE"})
	}
	return q.appSyncOutput(map[string]any{"status": stored.status, "details": stored.details})
}

// appSyncIntrospectionCheck refuses the forms the simulator cannot produce: it
// keeps the accepted document as uploaded and builds neither the introspection
// JSON nor a copy without directives.
func appSyncIntrospectionCheck(input map[string]any) error {
	if input["format"] == "JSON" {
		return &fault{kind: "unsupported", message: "The simulator returns the schema only in SDL format."}
	}
	if include, ok := input["includeDirectives"].(bool); ok && !include {
		return &fault{kind: "unsupported", message: "The simulator returns the schema as uploaded and cannot leave out its directives."}
	}
	return nil
}

func appSyncIntrospection(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var stored appSyncStoredSchema
	err := q.appSyncRead(func(tx *sql.Tx) error {
		api, err := q.appSyncAPI(tx)
		if err != nil {
			return err
		}
		stored, err = appSyncLoadSchema(tx, api.ARN)
		return err
	})
	if err != nil {
		return nil, err
	}
	if stored.definition == nil {
		return nil, appSyncMissing("The GraphQL API has no schema.")
	}
	// schema is the blob payload of the response: the body is the document
	// itself, which the output projection (base64 text members) does not model.
	return map[string]any{"schema": stored.definition}, nil
}

// appSyncDecodeResolver reads the stored form of a resolver.
func appSyncDecodeResolver(text string) (map[string]any, error) {
	var document map[string]any
	if err := json.Unmarshal([]byte(text), &document); err != nil || document == nil {
		return nil, errors.New("stored AWS AppSync resolver is invalid")
	}
	return document, nil
}

// appSyncNeedsTemplates reports whether a resolver document depends on VTL
// mapping templates that it does not have. The CreateResolver reference says
// VTL request mapping templates are optional with a Lambda data source and
// that request and response templates are required for all other data sources.
func appSyncNeedsTemplates(document map[string]any, dataSourceType string) bool {
	if _, coded := document["code"]; coded || dataSourceType == "AWS_LAMBDA" {
		return false
	}
	_, request := document["requestMappingTemplate"]
	_, response := document["responseMappingTemplate"]
	return !request || !response
}

// appSyncDataSourceInUse refuses the deletion of a data source that a
// resolver of the same API names.
func appSyncDataSourceInUse(db querier, source row) error {
	api, _, _ := strings.Cut(source.ARN, "/datasources/")
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_appsync_resolvers WHERE api=? AND data_source=?", api, source.Name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return appSyncBad("Data source %s is used by %d resolver(s). Delete or change them first.", source.Name, n)
	}
	return nil
}

// appSyncDataSourceUpdate keeps the template rule true when the type of a
// data source changes under resolvers that already use it.
func appSyncDataSourceUpdate(db querier, previous, next row) error {
	kind, _ := next.Document["type"].(string)
	api, _, _ := strings.Cut(next.ARN, "/datasources/")
	rows, err := db.Query("SELECT type_name,field_name,document FROM aws_appsync_resolvers WHERE api=? AND data_source=? ORDER BY seq", api, next.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var typeName, fieldName, text string
		if err := rows.Scan(&typeName, &fieldName, &text); err != nil {
			return err
		}
		document, err := appSyncDecodeResolver(text)
		if err != nil {
			return err
		}
		if appSyncNeedsTemplates(document, kind) {
			return appSyncBad("Resolver %s.%s has no VTL request and response mapping templates, which a %s data source requires.", typeName, fieldName, kind)
		}
	}
	return rows.Err()
}

// appSyncReplaceDataSource makes UpdateDataSource a replacement: an optional
// member the request leaves out is removed, so a configuration of the
// previous type never stays behind.
func appSyncReplaceDataSource(document, supplied map[string]any) error {
	for _, member := range appSyncDataSourceFields {
		if _, ok := supplied[member]; !ok {
			delete(document, member)
		}
	}
	return nil
}

var appSyncDataSourceFields = []string{"description", "type", "serviceRoleArn", "dynamodbConfig", "lambdaConfig", "elasticsearchConfig",
	"openSearchServiceConfig", "httpConfig", "relationalDatabaseConfig", "eventBridgeConfig", "metricsConfig"}

// appSyncPassedRoles names, per operation, the members that pass an IAM role
// to AppSync. The service authorization reference lists iam:PassRole as a
// dependent action of exactly these six served operations.
var appSyncPassedRoles = map[string][]string{
	"CreateGraphqlApi": {"logConfig.cloudWatchLogsRoleArn", "mergedApiExecutionRoleArn"},
	"UpdateGraphqlApi": {"logConfig.cloudWatchLogsRoleArn", "mergedApiExecutionRoleArn"},
	"CreateDataSource": {"serviceRoleArn"},
	"UpdateDataSource": {"serviceRoleArn"},
	"CreateApi":        {"eventConfig.logConfig.cloudWatchLogsRoleArn"},
	"UpdateApi":        {"eventConfig.logConfig.cloudWatchLogsRoleArn"},
}

// appSyncStoring lists the native operations that store request text.
var appSyncStoring = map[string]bool{"CreateResolver": true, "UpdateResolver": true}

// appSyncPreflight runs before an AppSync operation touches the store and
// outside any transaction. It refuses U+0000 in every text member that a
// writing operation stores, and checks iam:PassRole on each role the request
// passes.
func (q *request) appSyncPreflight() error {
	if k := q.op.Kind; k == Create || k == Update || k == Tag || appSyncStoring[q.op.Name] {
		if path := appSyncNUL("", q.input); path != "" {
			return appSyncBad("%s must not contain the character U+0000.", path)
		}
	}
	if tags, ok := q.input["tags"].(map[string]any); ok {
		for key := range tags {
			if !appSyncTagKey(key) {
				return appSyncBad("Tag key %q must be 1 to 128 of the characters the TagKey pattern allows and must not start with aws:.", key)
			}
		}
	}
	for _, member := range appSyncPassedRoles[q.op.Name] {
		if role := dataText(lookupPath(q.input, member)); role != "" {
			if err := q.authorizeAction("iam:PassRole", role); err != nil {
				return err
			}
		}
	}
	return nil
}

// appSyncNUL returns the path of the first map key or string that contains
// U+0000, or "" when there is none. Blobs ([]byte) are not text.
func appSyncNUL(path string, value any) string {
	join := func(key string) string {
		if path == "" {
			return key
		}
		return path + "." + key
	}
	switch v := value.(type) {
	case string:
		if strings.ContainsRune(v, 0) {
			return path
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if strings.ContainsRune(key, 0) {
				return join("key")
			}
			if found := appSyncNUL(join(key), v[key]); found != "" {
				return found
			}
		}
	case []any:
		for i, item := range v {
			if found := appSyncNUL(fmt.Sprintf("%s[%d]", path, i), item); found != "" {
				return found
			}
		}
	}
	return ""
}

// appSyncTagKeyChars is the character class of the model's TagKey pattern
// ^(?!aws:)[ a-zA-Z+-=._:/]+$. The engine drops that pattern because RE2
// cannot compile the lookahead, so the whole rule is applied here. "+-=" is a
// range, as in the model.
var appSyncTagKeyChars = regexp.MustCompile(`^[ a-zA-Z+-=._:/]{1,128}$`)

func appSyncTagKey(key string) bool {
	return appSyncTagKeyChars.MatchString(key) && !strings.HasPrefix(key, "aws:")
}
