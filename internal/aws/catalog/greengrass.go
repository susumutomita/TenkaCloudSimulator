package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// AWS IoT Greengrass V2 control plane: private component versions built from
// inline recipes, deployments to AWS IoT things and thing groups, synthetic
// core devices and connectivity information. No Greengrass nucleus, IoT job
// or device exists; see docs/aws-iot-greengrass.md for every limit.
const ggModel = "greengrassv2"

const ggSchema = `
CREATE TABLE IF NOT EXISTS aws_gg_components(
 region TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, tags TEXT NOT NULL,
 PRIMARY KEY(region,name));
CREATE TABLE IF NOT EXISTS aws_gg_component_versions(
 region TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL,
 format TEXT NOT NULL CHECK(format IN ('JSON','YAML')),
 recipe_json BLOB NOT NULL, recipe_yaml BLOB NOT NULL,
 description TEXT, publisher TEXT, platforms TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,name,version),
 FOREIGN KEY(region,name) REFERENCES aws_gg_components(region,name) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_gg_deployments(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, target TEXT NOT NULL,
 revision INTEGER NOT NULL, name TEXT,
 status TEXT NOT NULL CHECK(status IN ('ACTIVE','CANCELED')),
 components TEXT NOT NULL, policies TEXT, job TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id));
CREATE INDEX IF NOT EXISTS aws_gg_deployments_target ON aws_gg_deployments(region,target,seq);
CREATE TABLE IF NOT EXISTS aws_gg_targets(
 region TEXT NOT NULL, target TEXT NOT NULL, revisions INTEGER NOT NULL, PRIMARY KEY(region,target));
CREATE TABLE IF NOT EXISTS aws_gg_connectivity(
 region TEXT NOT NULL, thing TEXT NOT NULL, info TEXT NOT NULL, version TEXT NOT NULL,
 PRIMARY KEY(region,thing));
CREATE TABLE IF NOT EXISTS aws_gg_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region,operation,token));
`

const (
	// Documented quotas (general reference, "AWS IoT Greengrass V2 endpoints
	// and quotas"): components per Region, versions per component, recipe
	// size and core device thing name length.
	ggComponentQuota    = 5000
	ggVersionQuota      = 5000
	ggRecipeBytes       = 16 * 1024
	ggThingNameBytes    = 124
	ggDeploymentLimit   = 1000 // simulator choice: deployments kept per Region
	ggTokenLifetime     = 8 * 3600
	ggDefaultPage       = 50 // documented for ListDeployments; a simulator choice elsewhere
	ggTagLimit          = maxTagsPerResource
	ggResourceComponent = "component"
	ggResourceVersion   = "componentVersion"
	ggResourceDeploy    = "deployment"
	ggResourceCore      = "coreDevice"
)

// initGreengrass creates the tables. modified_ms is the time a deployment was
// canceled; it is NULL for one that never changed and for one that a version
// without the column canceled.
func (e *Engine) initGreengrass() error {
	if _, err := e.store.db.Exec(ggSchema + ggCoreSchema); err != nil {
		return err
	}
	var present int
	if err := e.store.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('aws_gg_deployments') WHERE name='modified_ms'").Scan(&present); err != nil || present > 0 {
		return err
	}
	_, err := e.store.db.Exec("ALTER TABLE aws_gg_deployments ADD COLUMN modified_ms INTEGER")
	return err
}

// ggFault carries the members the model marks required on
// ResourceNotFoundException and ConflictException.
func ggFault(kind, resourceType, id, format string, args ...any) error {
	return &fault{kind: kind, message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceType": resourceType}}
}

func ggQuota(quota, format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"quotaCode": quota, "serviceCode": "greengrass"}}
}

func (q *request) ggPrefix() string {
	return "arn:aws:greengrass:" + q.region + ":" + q.e.cfg.Account + ":"
}
func (q *request) ggComponentARN(name string) string { return q.ggPrefix() + "components:" + name }
func (q *request) ggVersionARN(name, version string) string {
	return q.ggComponentARN(name) + ":versions:" + version
}
func (q *request) ggDeploymentARN(id string) string { return q.ggPrefix() + "deployments:" + id }
func (q *request) ggCoreDeviceARN(thing string) string {
	return q.ggPrefix() + "coreDevices:" + thing
}
func (q *request) ggConnectivityARN(thing string) string {
	return q.ggPrefix() + "/greengrass/things/" + thing + "/connectivityInfo"
}

// ggTarget is a parsed Greengrass V2 resource ARN.
type ggTarget struct {
	kind, name, version, id string
	public, local           bool
}

// ggParse splits a resource ARN that already matched the model's pattern.
// local is false for another partition, Region or account: such a resource
// is never found here. Component names and versions cannot contain a colon.
func (q *request) ggParse(arn string) ggTarget {
	parts := strings.Split(arn, ":")
	if len(parts) < 7 {
		return ggTarget{}
	}
	t := ggTarget{public: parts[4] == "aws"}
	t.local = parts[1] == "aws" && parts[3] == q.region && parts[4] == q.e.cfg.Account
	rest := parts[6:]
	switch parts[5] {
	case "components":
		switch {
		case len(rest) == 1 && rest[0] != "":
			t.kind, t.name = ggResourceComponent, rest[0]
		case len(rest) == 3 && rest[0] != "" && rest[1] == "versions" && rest[2] != "":
			t.kind, t.name, t.version = ggResourceVersion, rest[0], rest[2]
		}
	case "deployments":
		t.kind, t.id = ggResourceDeploy, strings.Join(rest, ":")
	case "coreDevices":
		t.kind, t.id = ggResourceCore, strings.Join(rest, ":")
	}
	return t
}

// ggPublicRefused answers a component ARN of the AWS-owned public catalog,
// which the simulator does not hold.
func ggPublicRefused() error {
	return invalid("AWS-provided public components (account aws) are not catalogued by the simulator; only private components exist.")
}

// ggText refuses control characters, which the stored text must not carry.
func ggText(member, text string) error {
	for _, r := range text {
		if unicode.IsControl(r) {
			return invalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

// ggThingName applies the documented 124-byte core device name quota.
func ggThingName(name string) error {
	if len(name) > ggThingNameBytes {
		return invalid("A core device thing name is at most %d bytes of UTF-8.", ggThingNameBytes)
	}
	return ggText("The thing name", name)
}

// ggTags validates a tag map: the "Tag naming limits and requirements" of
// the Tag Editor user guide reserve the aws: prefix and allow 50 user tags.
func ggTags(raw map[string]any) (map[string]string, error) {
	tags := map[string]string{}
	for k, v := range raw {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, invalid("Tag keys beginning with aws: are reserved for AWS use.")
		}
		value, _ := v.(string)
		if err := ggText("A tag key", k); err != nil {
			return nil, err
		}
		if err := ggText("A tag value", value); err != nil {
			return nil, err
		}
		tags[k] = value
	}
	if len(tags) > ggTagLimit {
		return nil, invalid("A resource can have at most %d tags.", ggTagLimit)
	}
	return tags, nil
}

func ggJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ggDecode reads stored JSON keeping numbers exact.
func ggDecode(text string, into any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	return decoder.Decode(into)
}

func ggTagsOf(text string) (map[string]any, error) {
	out := map[string]any{}
	if err := ggDecode(text, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ggProject passes a result through the official output shape so only
// modeled members leave and timestamps and wire names take their form.
func (q *request) ggProject(out map[string]any) (map[string]any, error) {
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid AWS IoT Greengrass output")
	}
	return value.(map[string]any), nil
}

// ggWrite runs one write transaction bound to the request context.
func (q *request) ggWrite(change func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// ggReplay returns the cached response of a successful create made with the
// same client token in the last 8 hours, the documented cache lifetime. The
// lookup and the purge use that one lifetime.
func (q *request) ggReplay(tx *sql.Tx) (map[string]any, bool, error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return nil, false, nil
	}
	var saved, result string
	err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_gg_tokens WHERE region=? AND operation=? AND token=? AND created>?",
		q.region, q.op.Name, token, q.now().Unix()-ggTokenLifetime).Scan(&saved, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if saved != fingerprint(q.input, "clientToken") {
		return nil, false, ggFault("mismatch", "clientToken", token, "The client token was already used with different parameters.")
	}
	out := map[string]any{}
	if err := ggDecode(result, &out); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (q *request) ggRemember(tx *sql.Tx, out map[string]any) error {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return nil
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_gg_tokens WHERE created<=?", q.now().Unix()-ggTokenLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_tokens").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return ggQuota("simulator-client-tokens", "The simulator keeps at most %d client tokens.", maxIdempotencyRows)
	}
	_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token,
		fingerprint(q.input, "clientToken"), ggJSON(out), q.now().Unix())
	return err
}

func ggNewID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// ggPageSize reads maxResults; the model bounds it to 1-100.
func (q *request) ggPageSize() int {
	if n, ok := Number(q.input["maxResults"]); ok {
		return int(n)
	}
	return ggDefaultPage
}

// ggAfter decodes nextToken for an operation, Region and filter scope.
func (q *request) ggAfter(scope string) (int64, error) {
	token, ok := q.input["nextToken"].(string)
	if !ok {
		return 0, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, &fault{kind: "token", message: "The nextToken is not valid for this request."}
	}
	return after, nil
}

// ggPage serves one page of a list in the order its rows were stored. query
// ends in a WHERE clause on rows with a seq column, which scan returns.
func (q *request) ggPage(db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, member, scope, query string, args []any, scan func(scanner) (int64, map[string]any, error)) (map[string]any, error) {
	after, err := q.ggAfter(scope)
	if err != nil {
		return nil, err
	}
	limit := q.ggPageSize()
	rows, err := db.QueryContext(q.ctx, query+" AND seq>? ORDER BY seq LIMIT ?", append(args, after, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, items, last := map[string]any{}, []any{}, int64(0)
	for rows.Next() {
		seq, item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		items, last = append(items, item), seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out[member] = items
	return out, nil
}

func ggValidUTF8(data []byte) bool { return utf8.Valid(data) && !bytes.ContainsRune(data, 0) }
