package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const cloudMapSchema = `
CREATE TABLE IF NOT EXISTS aws_cloudmap_key(singleton INTEGER PRIMARY KEY CHECK(singleton=1),secret BLOB NOT NULL CHECK(length(secret)=32));
INSERT OR IGNORE INTO aws_cloudmap_key VALUES(1,randomblob(32));
CREATE TABLE IF NOT EXISTS aws_cloudmap_instances(
 region TEXT NOT NULL, service TEXT NOT NULL, id TEXT NOT NULL, attributes TEXT NOT NULL,
 creator TEXT NOT NULL, health TEXT NOT NULL, pending TEXT NOT NULL, due INTEGER NOT NULL,
 seq INTEGER NOT NULL, PRIMARY KEY(region,service,id));
CREATE TABLE IF NOT EXISTS aws_cloudmap_operations(
 region TEXT NOT NULL,id TEXT NOT NULL,ns TEXT NOT NULL, service TEXT NOT NULL, instance TEXT NOT NULL,
 kind TEXT NOT NULL, created INTEGER NOT NULL,PRIMARY KEY(region,id));
CREATE TABLE IF NOT EXISTS aws_cloudmap_receipts(
 region TEXT NOT NULL,action TEXT NOT NULL,scope TEXT NOT NULL,token TEXT NOT NULL,
 fingerprint TEXT NOT NULL,result TEXT NOT NULL,created INTEGER NOT NULL,
 PRIMARY KEY(region,action,scope,token));`

// The policy evaluator is captured before opening SQLite. All parent resolution,
// counters, outcome receipts and membership changes then share one snapshot.
type cloudMapRequest struct {
	*request
	tx     *sql.Tx
	decide func(string, string) string
}

func (q *request) cloudMapWorkflow() (map[string]any, error) {
	// Existing read and list preserve legacy namespace rows and validation.
	if q.op.Name == "GetNamespace" {
		return q.read()
	}
	if q.op.Name == "ListNamespaces" {
		return q.list()
	}
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("Cloud Map operations require an IAM policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("empty Cloud Map IAM snapshot")
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c := cloudMapRequest{q, tx, decide}
	result, err := c.run()
	if err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, result, 0)
	if !ok {
		return nil, errors.New("cannot encode Cloud Map output")
	}
	return raw.(map[string]any), nil
}

func (c *cloudMapRequest) arg(key string) string { v, _ := c.input[key].(string); return v }
func (c *cloudMapRequest) permit(arns ...string) error {
	for _, arn := range arns {
		if err := c.checkDecision(c.decide("servicediscovery:"+c.op.Name, arn)); err != nil {
			return err
		}
	}
	return nil
}
func (c *cloudMapRequest) arn(kind, id string) string {
	return c.formatARN(c.b.spec.resource(kind), id, "", nil)
}
func cmInvalid(msg string) error { return Failure("InvalidInput", msg) }
func cmMissing(kind string) error {
	code := map[string]string{"namespace": "NamespaceNotFound", "service": "ServiceNotFound", "instance": "InstanceNotFound", "operation": "OperationNotFound"}[kind]
	return Failure(code, "The requested "+kind+" does not exist in this region.")
}
func cmFields(in map[string]any, names ...string) error {
	for k := range in {
		found := false
		for _, n := range names {
			if k == n {
				found = true
				break
			}
		}
		if !found {
			return cmInvalid("Unsupported Cloud Map member " + k + ".")
		}
	}
	return nil
}
func cmInt(v any, fallback int) int {
	if v == nil {
		return fallback
	}
	var n int
	if _, err := fmt.Sscan(fmt.Sprint(v), &n); err != nil {
		return -1
	}
	return n
}
func (c *cloudMapRequest) rowID(kind, id string) (row, error) {
	// ARNs are accepted only for the current account and region. Names never
	// resolve where AWS expects a resource ID.
	if strings.HasPrefix(id, "arn:") {
		prefix := c.arn(kind, "")
		if !strings.HasPrefix(id, prefix) {
			return row{}, cmMissing(kind)
		}
		id = strings.TrimPrefix(id, prefix)
	}
	r, err := scanRow(c.tx.QueryRowContext(c.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='servicediscovery' AND region=? AND kind=? AND id=?", c.region, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, cmMissing(kind)
	}
	return r, err
}
func (c *cloudMapRequest) scopeARN(kind, id string) string {
	if strings.HasPrefix(id, "arn:") {
		return id
	}
	return c.arn(kind, id)
}
func (c *cloudMapRequest) run() (map[string]any, error) {
	if owner := c.arg("OwnerAccount"); owner != "" && owner != c.e.cfg.Account {
		return nil, cmInvalid("Shared Cloud Map namespaces are unsupported.")
	}
	switch c.op.Name {
	case "CreateHttpNamespace", "CreateService":
		return c.createResource()
	case "UpdateHttpNamespace", "DeleteNamespace", "DeleteService":
		return c.changeResource()
	case "GetService":
		id := c.arg("Id")
		if err := c.permit(c.scopeARN("service", id)); err != nil {
			return nil, err
		}
		r, err := c.rowID("service", id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"Service": r.Document}, nil
	case "ListServices":
		return c.services()
	case "GetOperation":
		return c.operation()
	case "DiscoverInstances", "DiscoverInstancesRevision":
		return c.discover()
	default:
		id := c.arg("ServiceId")
		if err := c.permit(c.scopeARN("service", id)); err != nil {
			return nil, err
		}
		service, err := c.rowID("service", id)
		if err != nil {
			return nil, err
		}
		return c.instances(service)
	}
}

func (c *cloudMapRequest) receipt(scope, token string) (map[string]any, error) {
	if token == "" {
		return nil, nil
	}
	var saved, fp string
	err := c.tx.QueryRowContext(c.ctx, "SELECT fingerprint,result FROM aws_cloudmap_receipts WHERE region=? AND action=? AND scope=? AND token=? AND created>?", c.region, c.op.Name, scope, token, c.now().Add(-24*time.Hour).UnixMilli()).Scan(&fp, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fp != fingerprint(c.input, "") {
		return nil, cmInvalid("The creator request ID was already used with different parameters.")
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(saved), &result); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("empty Cloud Map request receipt")
	}
	if c.op.Name != "CreateService" {
		if operation, _ := result["OperationId"].(string); operation == "" {
			return nil, errors.New("missing Cloud Map operation in request receipt")
		}
	}
	return result, nil
}
func (c *cloudMapRequest) saveReceipt(scope, token string, result map[string]any) error {
	if token == "" {
		return nil
	}
	if err := c.prune(); err != nil {
		return err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return exactlyOne(c.tx.ExecContext(c.ctx, "INSERT INTO aws_cloudmap_receipts VALUES (?,?,?,?,?,?,?)", c.region, c.op.Name, scope, token, fingerprint(c.input, ""), string(raw), c.now().UnixMilli()))
}
func (c *cloudMapRequest) prune() error {
	cutoff := c.now().Add(-24 * time.Hour).UnixMilli()
	for _, table := range []string{"aws_cloudmap_operations", "aws_cloudmap_receipts"} {
		if _, err := c.tx.ExecContext(c.ctx, "DELETE FROM "+table+" WHERE created<=?", cutoff); err != nil {
			return err
		}
	}
	var n int
	err := c.tx.QueryRowContext(c.ctx, "SELECT (SELECT count(*) FROM aws_cloudmap_operations)+(SELECT count(*) FROM aws_cloudmap_receipts)").Scan(&n)
	if err != nil {
		return err
	}
	if n >= 10000 {
		return Failure("ResourceLimitExceeded", "The local operation and request receipt budget is full.")
	}
	return nil
}
func (c *cloudMapRequest) addOperation(kind, ns, service, instance string) (map[string]any, error) {
	if err := c.prune(); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	err = exactlyOne(c.tx.ExecContext(c.ctx, "INSERT INTO aws_cloudmap_operations(region,id,ns,service,instance,kind,created) VALUES(?,?,?,?,?,?,?)", c.region, id, ns, service, instance, kind, c.now().UnixMilli()))
	return map[string]any{"OperationId": id}, err
}
func (c *cloudMapRequest) operation() (map[string]any, error) {
	id := c.arg("OperationId")
	var ns, service, instance, kind string
	var created int64
	err := c.tx.QueryRowContext(c.ctx, "SELECT ns,service,instance,kind,created FROM aws_cloudmap_operations WHERE region=? AND id=? AND created>?", c.region, id, c.now().Add(-24*time.Hour).UnixMilli()).Scan(&ns, &service, &instance, &kind, &created)
	if errors.Is(err, sql.ErrNoRows) {
		if err := c.permit("*"); err != nil {
			return nil, err
		}
		return nil, cmMissing("operation")
	}
	if err != nil {
		return nil, err
	}
	if err = c.permit(c.arn("namespace", ns)); err != nil {
		return nil, err
	}
	targets := map[string]any{"NAMESPACE": ns}
	if service != "" {
		targets["SERVICE"] = service
	}
	if instance != "" {
		targets["INSTANCE"] = instance
	}
	stamp := time.UnixMilli(created).UTC()
	return map[string]any{"Operation": map[string]any{"Id": id, "Type": kind, "Status": "SUCCESS", "OwnerAccount": c.e.cfg.Account, "CreateDate": stamp, "UpdateDate": stamp, "Targets": targets}}, nil
}

func (c *cloudMapRequest) createResource() (map[string]any, error) {
	service := c.op.Name == "CreateService"
	kind := "namespace"
	scope := ""
	var ns row
	if service {
		kind = "service"
		scope = c.arg("NamespaceId")
		if scope == "" || c.input["DnsConfig"] != nil || c.input["HealthCheckConfig"] != nil {
			return nil, cmInvalid("HTTP service creation requires NamespaceId and does not support DNS or active Route 53 health checks.")
		}
		if v := c.arg("Type"); v != "" && v != "HTTP" {
			return nil, cmInvalid("Only HTTP service discovery is supported.")
		}
		if h, exists := c.input["HealthCheckCustomConfig"]; exists {
			v, _ := h.(map[string]any)
			if cmInt(v["FailureThreshold"], 1) != 1 {
				return nil, cmInvalid("The AWS custom health failure threshold is 1.")
			}
		}
		if err := c.permit(c.scopeARN("namespace", scope)); err != nil {
			return nil, err
		}
		var err error
		ns, err = c.rowID("namespace", scope)
		if err != nil {
			return nil, err
		}
		scope = ns.ID
	} else if err := c.permit("*"); err != nil {
		return nil, err
	}
	token := c.arg("CreatorRequestId")
	prior, err := c.receipt(scope, token)
	if err != nil {
		return nil, err
	}
	id, err := newID(c.b.spec.resource(kind).ID, c.arg("Name"))
	if err != nil {
		return nil, err
	}
	if service && prior != nil {
		obj, _ := prior["Service"].(map[string]any)
		id, _ = obj["Id"].(string)
		if id == "" {
			return nil, errors.New("invalid Cloud Map service receipt")
		}
	}
	arn := c.arn(kind, id)
	if service {
		if err = c.permit(arn); err != nil {
			return nil, err
		}
	}
	tags := map[string]string{}
	if value, ok := c.input["Tags"]; ok {
		tags = c.tagsFrom(c.b.model.shape(c.official.Input).Members["Tags"].Shape, value)
		if len(tags) != len(value.([]any)) || len(tags) > 50 {
			return nil, cmInvalid("At most 50 distinct tag keys are supported.")
		}
	}
	if len(tags) > 0 {
		if err = c.checkDecision(c.decide("servicediscovery:TagResource", arn)); err != nil {
			return nil, err
		}
	}
	if prior != nil {
		return prior, nil
	}
	if !service && token != "" {
		// A legacy namespace may own this request token; preserve its original ID.
		var target, fp string
		err = c.tx.QueryRowContext(c.ctx, "SELECT arn,fingerprint FROM aws_catalog_idempotency WHERE service='servicediscovery' AND region=? AND operation=? AND token=? AND created>?", c.region, c.op.Name, token, c.now().Unix()-idempotencyLifetime).Scan(&target, &fp)
		if err == nil {
			if fp != fingerprint(c.input, "CreatorRequestId") {
				return nil, cmInvalid("The namespace creator token has different parameters.")
			}
			old, e := findARN(c.tx, "servicediscovery", target)
			if errors.Is(e, sql.ErrNoRows) {
				return nil, cmMissing("namespace")
			}
			if e != nil {
				return nil, e
			}
			operation, _ := old.Document["OperationId"].(string)
			if operation == "" {
				return nil, errors.New("missing legacy Cloud Map namespace operation")
			}
			return map[string]any{"OperationId": operation}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	name := c.arg("Name")
	records, err := list(c.tx, "servicediscovery", c.region, kind, scope)
	if err != nil {
		return nil, err
	}
	for _, x := range records {
		if x.Name == name {
			if service {
				return nil, Failure("ServiceAlreadyExists", "A service with this name already exists in the namespace.")
			}
			return nil, Failure("NamespaceAlreadyExists", "This namespace already exists.")
		}
	}
	if len(records) >= c.b.spec.resource(kind).liveLimit() {
		return nil, Failure("ResourceLimitExceeded", "The local resource limit for this scope was reached.")
	}
	doc := map[string]any{"Id": id, "Arn": arn, "Name": name, "Type": "HTTP", "ResourceOwner": c.e.cfg.Account, "CreateDate": c.now().Format(time.RFC3339Nano)}
	for _, key := range []string{"CreatorRequestId", "Description", "HealthCheckCustomConfig"} {
		if v, ok := c.input[key]; ok {
			doc[key] = v
		}
	}
	r := row{Service: "servicediscovery", Region: c.region, Kind: kind, Parent: scope, ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}
	if r.Tags == nil {
		r.Tags = map[string]string{}
	}
	var result map[string]any
	if service {
		doc["NamespaceId"] = ns.ID
		doc["CreatedByAccount"] = c.e.cfg.Account
		doc["InstanceCount"] = 0
		doc["Revision"] = 1
		if err = cmCount(c.tx, ns, "ServiceCount", 1); err != nil {
			return nil, err
		}
		result = map[string]any{"Service": doc}
	} else {
		doc["Properties"] = map[string]any{"HttpProperties": map[string]any{"HttpName": name}}
		doc["ServiceCount"] = 0
		result, err = c.addOperation("CREATE_NAMESPACE", id, "", "")
		if err != nil {
			return nil, err
		}
		doc["OperationId"] = result["OperationId"]
	}
	r.Seq, err = nextSeq(c.tx)
	if err != nil {
		return nil, err
	}
	if err = insertRow(c.tx, r); err != nil {
		return nil, err
	}
	return result, c.saveReceipt(scope, token, result)
}
func cmCount(tx *sql.Tx, r row, key string, delta int) error {
	count := cmInt(r.Document[key], 0) + delta
	if count < 0 {
		return errors.New("invalid Cloud Map child count")
	}
	r.Document[key] = count
	return updateRow(tx, r)
}
func (c *cloudMapRequest) changeResource() (map[string]any, error) {
	kind := "namespace"
	if c.op.Name == "DeleteService" {
		kind = "service"
	}
	id := c.arg("Id")
	if err := c.permit(c.scopeARN(kind, id)); err != nil {
		return nil, err
	}
	r, err := c.rowID(kind, id)
	if err != nil {
		return nil, err
	}
	if c.op.Name == "UpdateHttpNamespace" {
		key := c.arg("UpdaterRequestId")
		prior, err := c.receipt(r.ID, key)
		if err != nil || prior != nil {
			return prior, err
		}
		patch, _ := c.input["Namespace"].(map[string]any)
		if err = cmFields(patch, "Description"); err != nil {
			return nil, err
		}
		if v, ok := patch["Description"]; ok {
			r.Document["Description"] = v
		}
		result, err := c.addOperation("UPDATE_NAMESPACE", r.ID, "", "")
		if err != nil {
			return nil, err
		}
		// Preserve the original create operation stored by previous versions.
		if err = updateRow(c.tx, r); err != nil {
			return nil, err
		}
		return result, c.saveReceipt(r.ID, key, result)
	}
	if kind == "service" {
		var children int
		if err = c.tx.QueryRowContext(c.ctx, "SELECT count(*) FROM aws_cloudmap_instances WHERE region=? AND service=?", c.region, r.ID).Scan(&children); err != nil {
			return nil, err
		}
		if children > 0 {
			return nil, Failure("ResourceInUse", "Deregister instances before deleting the service.")
		}
		ns, err := c.rowID("namespace", r.Parent)
		if err != nil {
			return nil, err
		}
		if err = cmCount(c.tx, ns, "ServiceCount", -1); err != nil {
			return nil, err
		}
		return map[string]any{}, deleteRow(c.tx, r)
	}
	children, err := countKind(c.tx, "servicediscovery", c.region, "service", r.ID)
	if err != nil {
		return nil, err
	}
	if children > 0 {
		return nil, Failure("ResourceInUse", "Delete services before deleting the namespace.")
	}
	if err = deleteRow(c.tx, r); err != nil {
		return nil, err
	}
	return c.addOperation("DELETE_NAMESPACE", r.ID, "", "")
}

func (c *cloudMapRequest) page(scope string, length int64) (int64, int64, string, error) {
	maximum := cmInt(c.input["MaxResults"], 100)
	if maximum <= 0 || maximum > 100 {
		return 0, 0, "", cmInvalid("MaxResults must be between 1 and 100.")
	}
	var start int64
	if token := c.arg("NextToken"); token != "" {
		v, ok := pageAfter(token, c.op.Name, c.region, scope)
		if !ok || v > length {
			return 0, 0, "", cmInvalid("Invalid or stale Cloud Map page token.")
		}
		start = v
	}
	end := start + min(int64(maximum), length-start)
	next := ""
	if end < length {
		next = pageToken(c.op.Name, c.region, scope, end)
	}
	return start, end, next, nil
}
func (c *cloudMapRequest) services() (map[string]any, error) {
	if err := c.permit("*"); err != nil {
		return nil, err
	}
	scope := ""
	if fs, ok := c.input["Filters"].([]any); ok && len(fs) > 0 {
		if len(fs) != 1 {
			return nil, cmInvalid("One NAMESPACE_ID EQ filter is supported.")
		}
		f, _ := fs[0].(map[string]any)
		vals, _ := f["Values"].([]any)
		if f["Name"] != "NAMESPACE_ID" || f["Condition"] != nil && f["Condition"] != "EQ" || len(vals) != 1 {
			return nil, cmInvalid("Use one NAMESPACE_ID EQ value.")
		}
		scope, _ = vals[0].(string)
	}
	rows, err := c.tx.QueryContext(c.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='servicediscovery' AND region=? AND kind='service' AND (?='' OR parent=?) ORDER BY seq", c.region, scope, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []any{}
	seq := []int64{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, r.Document)
		seq = append(seq, r.Seq)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return c.paged(scope, "Services", all, seq)
}
func (c *cloudMapRequest) paged(scope, field string, items []any, versions []int64) (map[string]any, error) {
	// Bind continuation to this immutable result generation, region, filter and
	// database-owned cursor salt. Another team's token cannot select this page.
	var salt []byte
	if err := c.tx.QueryRowContext(c.ctx, "SELECT secret FROM aws_cloudmap_key WHERE singleton=1").Scan(&salt); err != nil {
		return nil, err
	}
	scope = fmt.Sprintf("%x/%s/%v", salt, scope, versions)
	start, end, next, err := c.page(scope, int64(len(items)))
	if err != nil {
		return nil, err
	}
	out := map[string]any{field: items[start:end]}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
