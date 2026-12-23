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
INSERT OR IGNORE INTO aws_mgh_cursor_key VALUES(1,randomblob(32));
CREATE TABLE IF NOT EXISTS aws_ads_agents (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, host TEXT NOT NULL, ip TEXT NOT NULL, mac TEXT NOT NULL, version TEXT NOT NULL,
 health TEXT NOT NULL CHECK(health IN ('HEALTHY','UNHEALTHY','SHUTDOWN')), registered TEXT NOT NULL, pinged TEXT NOT NULL,
 start_requested INTEGER NOT NULL DEFAULT 0, UNIQUE(region,host));
CREATE TABLE IF NOT EXISTS aws_ads_tasks (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('EXPORT','DELETE')), doc TEXT NOT NULL, archive BLOB);`

// migrationHomeRegion is the only Region that holds the local inventory.
const migrationHomeRegion = "us-east-1"

var discoveryImport = &Service{
	Model: "discovery", Title: "AWS Application Discovery Service", IAMPrefix: "discovery", Issues: []int{226, 232},
	Resources: []*Resource{{Kind: "importTask", Shape: "ImportTask", IDMember: "importTaskId", ID: "uuid", ARN: "arn:{partition}:discovery:{region}:{account}:import-task/{id}", Limit: 32}},
	Ops: []Op{
		{Name: "StartImportTask", Kind: Create, Resource: "importTask", Handle: startDiscoveryImport},
		{Name: "DescribeImportTasks", Kind: List, Resource: "importTask", Handle: discoveryHandler(describeDiscoveryImports)},
		{Name: "ListConfigurations", Kind: List, Resource: "importTask", Handle: discoveryHandler(discoveryConfigurations)},
		{Name: "DescribeConfigurations", Kind: Read, Resource: "importTask", Lookup: "configurationIds", Handle: discoveryHandler(discoveryConfigurations)},
		{Name: "BatchDeleteImportData", Kind: Delete, Resource: "importTask", Lookup: "importTaskIds", Handle: discoveryHandler(deleteDiscoveryImports)},
		{Name: "GetDiscoverySummary", Kind: Native, Handle: discoveryHandler(discoverySummary)},
		{Name: "StartExportTask", Kind: Native, Handle: discoveryHandler(startDiscoveryExport)},
		{Name: "DescribeExportTasks", Kind: Native, Handle: discoveryHandler(describeDiscoveryExports)},
		{Name: "StartBatchDeleteConfigurationTask", Kind: Native, Handle: discoveryHandler(startDiscoveryDeletion)},
		{Name: "DescribeBatchDeleteConfigurationTask", Kind: Native, Handle: discoveryHandler(describeDiscoveryDeletion)},
		{Name: "DescribeAgents", Kind: Native, Handle: discoveryHandler(describeDiscoveryAgents)},
		{Name: "StartDataCollectionByAgentIds", Kind: Native, Handle: discoveryHandler(instructDiscoveryAgents(true))},
		{Name: "StopDataCollectionByAgentIds", Kind: Native, Handle: discoveryHandler(instructDiscoveryAgents(false))},
		{Name: "BatchDeleteAgents", Kind: Native, Handle: discoveryHandler(deleteDiscoveryAgents)},
	},
	Bounds: []string{
		"The Migration Hub import dependency reads an actual authorized same-team S3 object in the local us-east-1 home Region. The CSV requires ExternalId, HostName and Applications columns, up to 100 unique server rows, 10 named applications per server and 64 KiB. Fresh imports cannot merge overlapping existing configurations. An import commits its inventory and membership before returning IMPORT_COMPLETE.",
		"Only SERVER and APPLICATION configurations are available: imported ones, and servers that the exercise collector found. Supported query filters are documented in docs/aws-migration-hub.md. Imports retain idempotency receipts while their history exists. Deleting import data removes its configurations, application reports and task associations, while the S3 source remains owned by S3 and a server that the exercise collector also found stays.",
		"StartExportTask writes the stored servers, applications and memberships into a ZIP archive of three CSV files before it returns, with a fourth for the addresses that the exercise collector found. configurationsDownloadUrl is a path of this simulator, not an Amazon S3 URL: it needs the simulator's access token and the discovery:DescribeExportTasks permission, and it does not expire. The latest 32 exports are kept. filters, startTime, endTime and preferences are refused, because no process, connection or performance data of an agent and no EC2 recommendation exists. StartBatchDeleteConfigurationTask deletes up to 200 servers with their memberships and migration associations before it returns, and reports each ID it did not find in failedConfigurations. Import history and earlier exports stay. The latest 32 deletion tasks are kept.",
		"No AWS Discovery Agent, AWS collector or connector runs, and no host is scanned. When the team operator starts the simulator with --discovery-cloud-map-service and the ID of one existing AWS Cloud Map HTTP service in us-east-1, the simulator's own exercise collector registers as an agent named <service ID>.cloud-map-collector.simulator and contacts Discovery every second. After it received StartDataCollectionByAgentIds it is RUNNING and STARTED and stores the server name (attribute hostName) and the addresses (AWS_INSTANCE_IPV4, AWS_INSTANCE_IPV6) that each registered instance declares. After it received StopDataCollectionByAgentIds it is STOPPED and reads nothing. It never deletes a server, keeps at most 1000 that no import holds, and is UNHEALTHY while it cannot collect or after its service was deleted. A force-deleted agent registers again under a new ID without its instruction.",
		"Every other agent is synthetic: the team operator reported it through the operator-only control POST /_simulator/v1/discovery/agents, at most 100. Its health is the reported one, or UNKNOWN after an hour without a report. It collects nothing, so it stays START_SCHEDULED after a start instruction. GetDiscoverySummary counts no connector, AWS collector or tagged server.",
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
	if q.region != migrationHomeRegion {
		return Failure("HomeRegionNotSetException", "The local Migration Hub inventory is served in "+migrationHomeRegion+".")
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

// distinctIDs refuses a list of identifiers outside its bounds or with a repeat.
func distinctIDs(ids []string, least, most int, what string) error {
	if len(ids) < least || len(ids) > most {
		return invalid("Supply %d to %d %s IDs.", least, most, what)
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return invalid("Repeated %s ID.", what)
		}
	}
	return nil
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
