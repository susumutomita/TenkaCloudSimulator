package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Amazon Security Lake keeps its data lake configuration, log sources and
// subscribers in its own tables. The data lake ARN
// (data-lake/default) is already the ARN of the exception subscription row in
// the shared catalog table, so the data lake cannot be stored there.
//
// Nothing here collects, stores or serves security records: no Amazon S3
// bucket, Glue database, crawler or table, Lake Formation grant, IAM role,
// RAM share or notification endpoint is created. The tables hold exactly the
// configuration the API reads back.
const slSchema = `
CREATE TABLE IF NOT EXISTS aws_securitylake_lakes(region TEXT PRIMARY KEY, document TEXT NOT NULL, tags TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_securitylake_aws_sources(region TEXT NOT NULL, source TEXT NOT NULL, account TEXT NOT NULL, version TEXT NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY(region, source, account));
CREATE TABLE IF NOT EXISTS aws_securitylake_custom_sources(region TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL, document TEXT NOT NULL, seq INTEGER NOT NULL, created TEXT NOT NULL, PRIMARY KEY(region, name));
CREATE TABLE IF NOT EXISTS aws_securitylake_subscribers(id TEXT PRIMARY KEY, region TEXT NOT NULL, document TEXT NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_securitylake_subscribers_region ON aws_securitylake_subscribers(region, seq);
`

const (
	// slCustomSourceQuota: "You can add up to a maximum of 50 custom log
	// sources in an account" (Security Lake User Guide, custom sources).
	slCustomSourceQuota = 50
	// slCustomNameMax: CreateCustomLogSource documents a source name of at
	// most 20 characters so the provider role name stays under 64.
	slCustomNameMax = 20
	// slSubscriberSourceQuota: "The maximum number of sources that Security
	// Lake allows to add per subscriber is 10" (User Guide, subscriber management).
	slSubscriberSourceQuota = 10
	// slSubscriberLimit bounds subscribers per Region. A simulator limit:
	// the official pages read do not state a subscriber quota.
	slSubscriberLimit = 100
	// slDefaultPage is the page size when maxResults is omitted. A simulator
	// choice: the reference states no default.
	slDefaultPage = 100
	// slS3ManagedKey is the kmsKeyId that UpdateDataLake documents as
	// S3-managed encryption (SSE-S3), the default encryption.
	slS3ManagedKey = "S3_MANAGED_KEY"
)

// slVersions lists the AWS log source versions the OCSF page of the User Guide
// documents for each source: version 1 lacks EKS audit logs and WAFv2 logs.
// "latest" is accepted as the official pattern allows it.
var slVersions = map[string][]string{
	"ROUTE53": {"1.0", "2.0"}, "VPC_FLOW": {"1.0", "2.0"}, "SH_FINDINGS": {"1.0", "2.0"},
	"CLOUD_TRAIL_MGMT": {"1.0", "2.0"}, "LAMBDA_EXECUTION": {"1.0", "2.0"}, "S3_DATA": {"1.0", "2.0"},
	"EKS_AUDIT": {"2.0"}, "WAF": {"2.0"},
}

func (e *Engine) initSecurityLake() error {
	_, err := e.store.db.Exec(slSchema)
	return err
}

func (q *request) slLakeARN(region string) string {
	return "arn:aws:securitylake:" + region + ":" + q.e.cfg.Account + ":data-lake/default"
}

func (q *request) slSubscriberARN(region, id string) string {
	return "arn:aws:securitylake:" + region + ":" + q.e.cfg.Account + ":subscriber/" + id
}

// slNotFound and slConflict carry the modeled resourceName member. The
// reference does not list resourceType values, so none is invented.
func slNotFound(message, name string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message, fields: map[string]any{"resourceName": name}}
}

func slConflict(message, name string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message, fields: map[string]any{"resourceName": name}}
}

func slBad(format string, args ...any) error {
	return &fault{kind: "validation", code: "BadRequestException", message: fmt.Sprintf(format, args...)}
}

// slCheckText refuses control characters in every string of the input. SQLite
// stops some text functions at U+0000, and no documented member needs them.
// The JSON decoder already replaced any invalid UTF-8.
func slCheckText(value any) error {
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return slBad("Text members must not contain control characters.")
			}
		}
	case map[string]any:
		for key, item := range v {
			if err := slCheckText(key); err != nil {
				return err
			}
			if err := slCheckText(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := slCheckText(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// slCheckInput is the Check hook of every Security Lake write.
func slCheckInput(input map[string]any) error { return slCheckText(input) }

func slString(v any) string {
	s, _ := v.(string)
	return s
}

func slList(v any) []any {
	items, _ := v.([]any)
	return items
}

func slObject(v any) map[string]any {
	object, _ := v.(map[string]any)
	return object
}

// slTagText holds the characters the Security Lake User Guide allows in tag
// keys and values: letters, numbers, spaces and _ . : / = + - @.
var slTagText = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

// slTagMap reads the official tag list, refusing a key given twice, the
// reserved aws: prefix and characters the User Guide does not allow.
func slTagMap(v any) (map[string]string, error) {
	tags := map[string]string{}
	for _, item := range slList(v) {
		tag := slObject(item)
		key, value := slString(tag["key"]), slString(tag["value"])
		for _, text := range []string{key, value} {
			if strings.HasPrefix(strings.ToLower(text), "aws:") {
				return nil, slBad("The aws: prefix is reserved for use by AWS and cannot start a tag key or value.")
			}
			if !slTagText.MatchString(text) {
				return nil, slBad("Tag keys and values may contain only letters, numbers, spaces and _ . : / = + - @.")
			}
		}
		if _, repeated := tags[key]; repeated {
			return nil, slBad("The tag key %q is given more than once.", key)
		}
		tags[key] = value
	}
	return tags, nil
}

func slTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, key := range keys {
		out = append(out, map[string]any{"key": key, "value": tags[key]})
	}
	return out
}

// slServed refuses a Region the simulator does not serve.
func (q *request) slServed(region string) error {
	if !slices.Contains(q.e.cfg.Regions, region) {
		return slBad("The simulator does not serve the Region %s.", region)
	}
	return nil
}

// slTx runs one write in a transaction bound to the request context and
// commits only while the request is still live.
func (q *request) slTx(change func(*sql.Tx) error) error {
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

// slOutput projects a handler result through the official output shape.
func (q *request) slOutput(value map[string]any) (map[string]any, error) {
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid security lake output")
	}
	return projected.(map[string]any), nil
}

// slPage cuts one page out of items and returns the token of the next page.
// after maps an item to the position the next token continues from.
func (q *request) slPage(items []any, positions []int64, scope string) ([]any, string, error) {
	limit := int64(slDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	start := 0
	if token, ok := q.input["nextToken"].(string); ok && token != "" {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return nil, "", slBad("The nextToken does not belong to this request.")
		}
		start = sort.Search(len(positions), func(i int) bool { return positions[i] > after })
	}
	end := min(start+int(limit), len(items))
	if items == nil {
		items = []any{}
	}
	next := ""
	if end < len(items) {
		next = pageToken(q.op.Name, q.region, scope, positions[end-1])
	}
	return items[start:end], next, nil
}

func slDecode(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, fmt.Errorf("damaged security lake document")
	}
	return document, nil
}

func slTags(text string) (map[string]string, error) {
	tags := map[string]string{}
	if err := json.Unmarshal([]byte(text), &tags); err != nil || tags == nil {
		return nil, fmt.Errorf("damaged security lake tags")
	}
	return tags, nil
}

func slJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

func (q *request) slStamp() string { return q.now().Format(time.RFC3339Nano) }

// slHasLake reports whether a Region has a data lake, inside a transaction.
func slHasLake(tx querier, region string) (bool, error) {
	var n int
	err := tx.QueryRow("SELECT count(*) FROM aws_securitylake_lakes WHERE region=?", region).Scan(&n)
	return n > 0, err
}

func (q *request) slNeedLake(tx querier, region string) error {
	ok, err := slHasLake(tx, region)
	if err != nil {
		return err
	}
	if !ok {
		return slNotFound("Security Lake is not enabled in "+region+": create a data lake there first.", q.slLakeARN(region))
	}
	return nil
}
