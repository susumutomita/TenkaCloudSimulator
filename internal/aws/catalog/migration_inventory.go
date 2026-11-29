package catalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
)

const migrationInventorySchema = `
CREATE TABLE IF NOT EXISTS aws_ads_imports (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT NOT NULL, uri TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL, created TEXT NOT NULL, deleted TEXT,
 servers INTEGER NOT NULL, apps INTEGER NOT NULL, UNIQUE(region,token));
CREATE TABLE IF NOT EXISTS aws_ads_configurations (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('APPLICATION','SERVER')),
 name TEXT NOT NULL, external TEXT, import_id TEXT NOT NULL REFERENCES aws_ads_imports(id) ON DELETE CASCADE,
 UNIQUE(region,kind,name), UNIQUE(region,external));
CREATE TABLE IF NOT EXISTS aws_ads_members (
 server TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE,
 app TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, PRIMARY KEY(server,app));
CREATE TABLE IF NOT EXISTS aws_mgh_application_states (
 app TEXT PRIMARY KEY REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, status TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_mgh_associations (
 task TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 server TEXT NOT NULL REFERENCES aws_ads_configurations(id) ON DELETE CASCADE, description TEXT NOT NULL,
 PRIMARY KEY(task,server));
CREATE TABLE IF NOT EXISTS aws_mgh_updates (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, task TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 updated TEXT NOT NULL, state TEXT NOT NULL, UNIQUE(task,updated));
CREATE TABLE IF NOT EXISTS aws_mgh_cursor_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
INSERT OR IGNORE INTO aws_mgh_cursor_key VALUES(1,randomblob(32));`

var discoveryImport = &Service{
	Model: "discovery", Title: "AWS Application Discovery Service", IAMPrefix: "discovery", Issues: []int{226, 232},
	Resources: []*Resource{{Kind: "importTask", Shape: "ImportTask", IDMember: "importTaskId", ID: "uuid", ARN: "arn:{partition}:discovery:{region}:{account}:import-task/{id}", Limit: 32}},
	Ops: []Op{
		{Name: "StartImportTask", Kind: Create, Resource: "importTask", Handle: discoveryWorkflow},
		{Name: "DescribeImportTasks", Kind: List, Resource: "importTask", Handle: discoveryWorkflow},
		{Name: "ListConfigurations", Kind: List, Resource: "importTask", Handle: discoveryWorkflow},
		{Name: "DescribeConfigurations", Kind: Read, Resource: "importTask", Lookup: "configurationIds", Handle: discoveryWorkflow},
		{Name: "BatchDeleteImportData", Kind: Delete, Resource: "importTask", Lookup: "importTaskIds", Handle: discoveryWorkflow},
	},
	Bounds: []string{
		"The Migration Hub import dependency reads an actual authorized same-team S3 object in the local us-east-1 home Region. The CSV requires ExternalId, HostName and Applications columns, up to 100 unique server rows, 10 named applications per server and 64 KiB. Fresh imports cannot merge overlapping existing configurations. An import commits its inventory and membership before returning IMPORT_COMPLETE.",
		"Only imported SERVER and APPLICATION configurations are available. Supported query filters are documented in docs/aws-migration-hub.md. Imports retain idempotency receipts while their history exists. Deleting import data removes its configurations, application reports and task associations, while the S3 source remains owned by S3. No agent, export or external discovery source runs.",
	},
}

func migrationMissing(what string) error {
	return &fault{kind: "notfound", message: what + " does not exist."}
}

func migrationID(prefix string, n int) (string, error) {
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(data), nil
}

func migrationHome(q *request) error {
	if q.region != "us-east-1" {
		return Failure("HomeRegionNotSetException", "The local Migration Hub inventory is served in us-east-1.")
	}
	return nil
}

func migrationTransaction(q *request, fn func(*sql.Tx) (map[string]any, error)) (map[string]any, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := fn(tx)
	if err != nil {
		return nil, err
	}
	// Stored SQLite timestamps are RFC3339. Project them onto JSON 1.1's
	// numeric seconds and map the other official members before publication.
	encoder := encoder{q.b.model, q.b.model.Metadata.Protocol}
	projected, ok := encoder.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("migration result does not match its official response shape")
	}
	if err = q.ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return projected.(map[string]any), nil
}

func migrationValues(input any) []string {
	values, _ := input.([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, value.(string))
	}
	return out
}

// The official MGH token uses the standard Base64 alphabet and expires after
// 24 hours. Bind the last immutable list key to all query fields and authority.
type migrationCursor struct {
	Last, Scope string
	Expires     int64
}
type migrationItem struct {
	key string
	doc map[string]any
}

func migrationPage(q *request, tx *sql.Tx, items []migrationItem, field string, limit int64) (map[string]any, error) {
	tokenKey, sizeKey := "NextToken", "MaxResults"
	if q.b.spec.Model == "discovery" {
		tokenKey, sizeKey = "nextToken", "maxResults"
	}
	if n, ok := q.input[sizeKey].(int64); ok {
		if n < 1 || n > 100 {
			return nil, invalid("Page size must be 1 through 100.")
		}
		limit = n
	}
	var secret []byte
	if err := tx.QueryRowContext(q.ctx, "SELECT key FROM aws_mgh_cursor_key WHERE id=1").Scan(&secret); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"region": q.region, "who": q.principal, "op": q.op.Name, "params": fingerprint(q.input, tokenKey)})
	last := ""
	if token, exists := q.input[tokenKey]; exists {
		raw, err := base64.StdEncoding.DecodeString(token.(string))
		var c migrationCursor
		if err != nil || len(raw) <= sha256.Size {
			return nil, Failure("InvalidInputException", "Invalid pagination token.")
		}
		data, signature := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
		mac := hmac.New(sha256.New, secret)
		mac.Write(data)
		if !hmac.Equal(signature, mac.Sum(nil)) || json.Unmarshal(data, &c) != nil || c.Scope != scope || c.Last == "" || c.Expires <= q.now().Unix() {
			return nil, Failure("InvalidInputException", "Invalid or expired pagination token.")
		}
		last = c.Last
	}
	compare := strings.Compare
	if q.op.Name == "ListMigrationTasks" || q.op.Name == "ListMigrationTaskUpdates" {
		compare = func(left, right string) int { return strings.Compare(right, left) }
	}
	slices.SortFunc(items, func(a, b migrationItem) int { return compare(a.key, b.key) })
	if last != "" {
		first := sort.Search(len(items), func(i int) bool { return compare(items[i].key, last) > 0 })
		items = items[first:]
	}
	more := int64(len(items)) > limit
	if more {
		items = items[:limit]
	}
	values := make([]any, 0, len(items))
	for _, item := range items {
		values = append(values, item.doc)
	}
	out := map[string]any{field: values}
	if more {
		data, err := json.Marshal(migrationCursor{items[len(items)-1].key, scope, q.now().Add(24 * time.Hour).Unix()})
		if err != nil {
			return nil, err
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write(data)
		out[tokenKey] = base64.StdEncoding.EncodeToString(append(data, mac.Sum(nil)...))
	}
	return out, nil
}

func migrationQuota(q *request, tx *sql.Tx, query string, args []any, limit int) error {
	var count int
	if err := tx.QueryRowContext(q.ctx, query, args...).Scan(&count); err != nil {
		return err
	}
	if count >= limit {
		return &fault{kind: "limit", message: "The local migration inventory limit was reached."}
	}
	return nil
}

func migrationRequired(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return migrationMissing(what)
	}
	return err
}
