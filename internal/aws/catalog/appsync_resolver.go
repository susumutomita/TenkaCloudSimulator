package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// appSyncResolverMembers are the members of a resolver that are stored as
// supplied. typeName, fieldName and resolverArn are derived from the row.
var appSyncResolverMembers = []string{"dataSourceName", "requestMappingTemplate", "responseMappingTemplate", "kind", "syncConfig",
	"cachingConfig", "maxBatchSize", "runtime", "code", "metricsConfig"}

// appSyncCachingMaps are the maps whose entries the CachingConfig reference
// names as valid caching keys.
var appSyncCachingMaps = []string{"$context.arguments.", "$context.source.", "$context.identity."}

// appSyncResolverCheck applies the documented rules of CreateResolver and
// UpdateResolver that need the request alone.
func appSyncResolverCheck(input map[string]any) error {
	if kind, _ := input["kind"].(string); kind == "PIPELINE" || input["pipelineConfig"] != nil {
		return appSyncBad("Pipeline resolvers run functions, which the simulator does not implement; only UNIT resolvers are stored.")
	}
	if _, ok := input["dataSourceName"]; !ok {
		return appSyncBad("A UNIT resolver needs dataSourceName.")
	}
	runtime, hasRuntime := input["runtime"].(map[string]any)
	_, hasCode := input["code"]
	if hasCode != hasRuntime {
		return appSyncBad("code and runtime must be specified together.")
	}
	if hasRuntime && runtime["runtimeVersion"] != "1.0.0" {
		return appSyncBad("The only allowed runtimeVersion is 1.0.0.")
	}
	for _, member := range []string{"requestMappingTemplate", "responseMappingTemplate", "code"} {
		if text, _ := input[member].(string); strings.ContainsRune(text, 0) {
			return appSyncBad("%s must not contain the character U+0000.", member)
		}
	}
	if caching, ok := input["cachingConfig"].(map[string]any); ok {
		if ttl, _ := caching["ttl"].(int64); ttl < 1 || ttl > 3600 {
			return appSyncBad("cachingConfig.ttl must be 1 to 3600 seconds.")
		}
		keys, _ := caching["cachingKeys"].([]any)
		if len(keys) > 25 {
			return appSyncBad("A resolver has at most 25 caching keys.")
		}
		for _, item := range keys {
			key, _ := item.(string)
			if !appSyncCachingKey(key) {
				return appSyncBad("Caching key %q is not an entry of $context.arguments, $context.source or $context.identity.", key)
			}
		}
	}
	return nil
}

func appSyncCachingKey(key string) bool {
	for _, prefix := range appSyncCachingMaps {
		if len(key) > len(prefix) && strings.HasPrefix(key, prefix) && !strings.ContainsRune(key, 0) {
			return true
		}
	}
	return false
}

func (q *request) appSyncResolverARN(api row, typeName, fieldName string) string {
	return api.ARN + "/types/" + typeName + "/resolvers/" + fieldName
}

func (q *request) appSyncResolverView(api row, typeName, fieldName string, document map[string]any) map[string]any {
	view := map[string]any{"typeName": typeName, "fieldName": fieldName, "resolverArn": q.appSyncResolverARN(api, typeName, fieldName)}
	for _, member := range appSyncResolverMembers {
		if value, ok := document[member]; ok {
			view[member] = value
		}
	}
	return view
}

// appSyncPutResolver serves CreateResolver and UpdateResolver. Every read
// that decides the write happens inside the write transaction.
func appSyncPutResolver(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	typeName, _ := q.input["typeName"].(string)
	fieldName, _ := q.input["fieldName"].(string)
	source, _ := q.input["dataSourceName"].(string)
	document := map[string]any{"kind": "UNIT"}
	for _, member := range appSyncResolverMembers {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	// The stored JSON form is also the answer, so a create and a later read
	// agree. The document holds decoded JSON values only, so it always encodes.
	raw, _ := json.Marshal(document)
	_ = json.Unmarshal(raw, &document)
	var api row
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		if api, err = q.appSyncAPI(tx); err != nil {
			return err
		}
		schema, err := appSyncActiveSchema(tx, api.ARN)
		if err != nil {
			return err
		}
		typeFound, fieldFound := false, false
		if schema != nil {
			typeFound, fieldFound = schema.hasField(typeName, fieldName)
		}
		if !typeFound {
			return appSyncMissing("The schema of the GraphQL API has no object type named %s.", typeName)
		}
		if !fieldFound {
			return appSyncMissing("No field named %s was found on type %s.", fieldName, typeName)
		}
		dataSource, err := findBy(tx, "appsync", q.region, "dataSource", api.ID, source, "name")
		if errors.Is(err, sql.ErrNoRows) {
			return appSyncMissing("Data source %s was not found.", source)
		}
		if err != nil {
			return err
		}
		kind, _ := dataSource.Document["type"].(string)
		if appSyncNeedsTemplates(document, kind) {
			return appSyncBad("A VTL resolver on a %s data source needs requestMappingTemplate and responseMappingTemplate.", kind)
		}
		if q.op.Name == "UpdateResolver" {
			result, err := tx.ExecContext(q.ctx, "UPDATE aws_appsync_resolvers SET data_source=?, document=? WHERE api=? AND type_name=? AND field_name=?", source, string(raw), api.ARN, typeName, fieldName)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 1 {
				return err
			}
			return appSyncMissing("Resolver %s.%s was not found.", typeName, fieldName)
		}
		var taken, total int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(sum(type_name=? AND field_name=?),0) FROM aws_appsync_resolvers WHERE api=?", typeName, fieldName, api.ARN).Scan(&total, &taken); err != nil {
			return err
		}
		if taken > 0 {
			return appSyncBad("Only one resolver is allowed per field.")
		}
		if total >= appSyncMaxResolvers {
			return appSyncBad("The simulator stores at most %d resolvers per GraphQL API.", appSyncMaxResolvers)
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_appsync_resolvers(api,type_name,field_name,data_source,document) VALUES(?,?,?,?,?)", api.ARN, typeName, fieldName, source, string(raw))
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.appSyncOutput(map[string]any{"resolver": q.appSyncResolverView(api, typeName, fieldName, document)})
}

func appSyncGetResolver(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	typeName, _ := q.input["typeName"].(string)
	fieldName, _ := q.input["fieldName"].(string)
	var api row
	var text string
	err := q.appSyncRead(func(tx *sql.Tx) error {
		var err error
		if api, err = q.appSyncAPI(tx); err != nil {
			return err
		}
		err = tx.QueryRowContext(q.ctx, "SELECT document FROM aws_appsync_resolvers WHERE api=? AND type_name=? AND field_name=?", api.ARN, typeName, fieldName).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return appSyncMissing("Resolver %s.%s was not found.", typeName, fieldName)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	document, err := appSyncDecodeResolver(text)
	if err != nil {
		return nil, err
	}
	return q.appSyncOutput(map[string]any{"resolver": q.appSyncResolverView(api, typeName, fieldName, document)})
}

func appSyncListResolvers(q *request) (map[string]any, error) {
	limit := 25
	// The model's minimum is 0; the simulator reads 0 as the default page size.
	if n, ok := q.input["maxResults"].(int64); ok && n > 0 {
		limit = int(n)
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	typeName, _ := q.input["typeName"].(string)
	apiID, _ := q.input["apiId"].(string)
	scope := apiID + "\x00" + typeName
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, appSyncBad("The nextToken does not belong to this request.")
		}
	}
	resolvers := []any{}
	last, more := int64(0), false
	err := q.appSyncRead(func(tx *sql.Tx) error {
		api, err := q.appSyncAPI(tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT seq,field_name,document FROM aws_appsync_resolvers WHERE api=? AND type_name=? AND seq>? ORDER BY seq LIMIT ?", api.ARN, typeName, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var fieldName, text string
			if err := rows.Scan(&seq, &fieldName, &text); err != nil {
				return err
			}
			if len(resolvers) == limit {
				more = true
				break
			}
			document, err := appSyncDecodeResolver(text)
			if err != nil {
				return err
			}
			resolvers = append(resolvers, q.appSyncResolverView(api, typeName, fieldName, document))
			last = seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"resolvers": resolvers}
	if more {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return q.appSyncOutput(out)
}

func appSyncDeleteResolver(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	typeName, _ := q.input["typeName"].(string)
	fieldName, _ := q.input["fieldName"].(string)
	return nil, q.commit(func(tx *sql.Tx) error {
		api, err := q.appSyncAPI(tx)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_appsync_resolvers WHERE api=? AND type_name=? AND field_name=?", api.ARN, typeName, fieldName)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 1 {
			return err
		}
		return appSyncMissing("Resolver %s.%s was not found.", typeName, fieldName)
	})
}
