package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
)

// AWS Security Hub CSPM: the hub of a Region, its standards subscriptions and
// control settings, member records and imported findings. Nothing here runs a
// security check, evaluates a resource or contacts another account.

const securityHubSchema = `
CREATE TABLE IF NOT EXISTS aws_securityhub_hub(
	region TEXT PRIMARY KEY,
	subscribed_ms INTEGER NOT NULL,
	generator TEXT NOT NULL CHECK(generator IN ('STANDARD_CONTROL','SECURITY_CONTROL')),
	tags TEXT NOT NULL,
	disabled_ms INTEGER);
CREATE TABLE IF NOT EXISTS aws_securityhub_standard(
	region TEXT NOT NULL,
	standard TEXT NOT NULL,
	enabled_ms INTEGER NOT NULL,
	PRIMARY KEY(region, standard));
CREATE TABLE IF NOT EXISTS aws_securityhub_control(
	region TEXT NOT NULL,
	standard TEXT NOT NULL,
	control TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('ENABLED','DISABLED')),
	reason TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, standard, control),
	FOREIGN KEY(region, standard) REFERENCES aws_securityhub_standard(region, standard) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_securityhub_member(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	account_id TEXT NOT NULL,
	email TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	UNIQUE(region, account_id));
CREATE TABLE IF NOT EXISTS aws_securityhub_finding(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	product_arn TEXT NOT NULL,
	id TEXT NOT NULL,
	updated_ms INTEGER NOT NULL,
	archived INTEGER NOT NULL CHECK(archived IN (0,1)),
	expires_ms INTEGER NOT NULL,
	customer TEXT NOT NULL,
	attributes TEXT NOT NULL,
	document TEXT NOT NULL,
	UNIQUE(region, product_arn, id));
CREATE TABLE IF NOT EXISTS aws_securityhub_finding_field(
	seq INTEGER NOT NULL REFERENCES aws_securityhub_finding(seq) ON DELETE CASCADE,
	attribute TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_securityhub_finding_field_pair ON aws_securityhub_finding_field(attribute, key, value);
CREATE INDEX IF NOT EXISTS aws_securityhub_finding_field_seq ON aws_securityhub_finding_field(seq);`

const (
	// shMemberQuota is the documented quota "Number of Security Hub member
	// accounts" of each administrator account in each Region.
	shMemberQuota = 10000
	// shFindingLimit bounds the live findings of one Region. It is a local
	// storage limit of the simulator, not an AWS quota.
	shFindingLimit = 10000
	// shFindingBytes is the documented maximum size of one finding (240 KB),
	// measured on the simulator's JSON encoding of the finding.
	shFindingBytes = 240 * 1024
	// shActiveRetention and shArchivedRetention are the documented times after
	// which a finding that was not updated is deleted.
	shActiveRetention   = 90 * 24 * time.Hour
	shArchivedRetention = 30 * 24 * time.Hour
	shTagLimit          = 50
	shBatchUpdateLimit  = 100
	shFilterAttributes  = 10
	shFilterValues      = 20
	shFindingsPage      = 100
	shMembersPage       = 50
)

// shTagKey is the official TagKey pattern without its negative lookahead,
// which the engine cannot compile; the aws: prefix is refused beside it.
var shTagKey = regexp.MustCompile(`^[a-zA-Z+-=._:/]+$`)

// shAssumeRolePolicy is the official AwsIamRoleAssumeRolePolicyDocument
// pattern [\u0009\u000A\u000D\u0020-\u007E\u00A1-\u00FF]+ in RE2 syntax; the
// generic validation drops it because RE2 does not read \u escapes.
var shAssumeRolePolicy = regexp.MustCompile(`^[\x{0009}\x{000A}\x{000D}\x{0020}-\x{007E}\x{00A1}-\x{00FF}]+$`)

var shAccountID = regexp.MustCompile(`^[0-9]{12}$`)

func (q *request) shHubARN() string {
	return "arn:aws:securityhub:" + q.region + ":" + q.e.cfg.Account + ":hub/default"
}

// shDefaultProduct is the product ARN of the account's own custom integration.
func (q *request) shDefaultProduct() string {
	return "arn:aws:securityhub:" + q.region + ":" + q.e.cfg.Account + ":product/" + q.e.cfg.Account + "/default"
}

func shFault(kind, code, message string) error {
	return &fault{kind: kind, code: code, message: message}
}

// shInvalid is the InvalidInputException of an operation that models it.
func shInvalid(format string, args ...any) error {
	return shFault("validation", "InvalidInputException", sprintf(format, args...))
}

func (q *request) shNotSubscribed() error {
	return shFault("validation", "InvalidAccessException", "Account "+q.e.cfg.Account+" is not subscribed to AWS Security Hub in "+q.region+".")
}

// shHub is the stored hub of one Region. A disabled hub keeps its row so the
// documented deletion times of its findings can be applied when it is enabled again.
type shHub struct {
	subscribed int64
	generator  string
	tags       map[string]string
	disabled   sql.NullInt64
}

// shLoadHub reads the hub row of a Region; a missing row is (nil, nil).
func shLoadHub(db querier, region string) (*shHub, error) {
	h := &shHub{}
	var tags string
	err := db.QueryRow("SELECT subscribed_ms,generator,tags,disabled_ms FROM aws_securityhub_hub WHERE region=?", region).
		Scan(&h.subscribed, &h.generator, &tags, &h.disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tags), &h.tags); err != nil || h.tags == nil {
		return nil, errors.New("stored Security Hub tags are corrupt")
	}
	return h, nil
}

// shEnabledHub returns the hub of the request's Region, or the documented
// error of an account that has not enabled Security Hub there.
func (q *request) shEnabledHub(db querier) (*shHub, error) {
	h, err := shLoadHub(db, q.region)
	if err != nil {
		return nil, err
	}
	if h == nil || h.disabled.Valid {
		return nil, q.shNotSubscribed()
	}
	return h, nil
}

// shRead runs a read in one transaction, so a result built from several rows
// never mixes two states. The authorizer is never called inside.
func (q *request) shRead(read func(tx *sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// shOp authorizes an operation on the hub of the Region, which is the resource
// the service authorization reference lists, and projects its result.
func shOp(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return shProjected(func(q *request) (map[string]any, error) {
		if err := q.authorize(q.shHubARN()); err != nil {
			return nil, err
		}
		return handle(q)
	})
}

// shProjected sends every result through the official output shape.
func shProjected(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		out, err := handle(q)
		if err != nil || q.official.Output == "" {
			return nil, err
		}
		enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		projected, ok := enc.project(q.official.Output, out, 0)
		if !ok {
			return nil, errors.New("Security Hub result does not match its official response shape")
		}
		return projected.(map[string]any), nil
	}
}

// shCheckTagKeys applies the official TagKey pattern to tag keys.
func shCheckTagKeys(keys []string) error {
	for _, key := range keys {
		if strings.HasPrefix(key, "aws:") || !shTagKey.MatchString(key) {
			return invalid("Tag key %q does not match the official TagKey pattern ^(?!aws:)[a-zA-Z+-=._:/]+$.", key)
		}
	}
	return nil
}

func shStringMap(value any) map[string]string {
	out := map[string]string{}
	entries, _ := value.(map[string]any)
	for key, entry := range entries {
		out[key], _ = entry.(string)
	}
	return out
}

func shKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func shCheckEnableTags(input map[string]any) error {
	return shCheckTagKeys(shKeys(shStringMap(input["Tags"])))
}

func shCheckTagInput(input map[string]any) error {
	keys := shKeys(shStringMap(input["Tags"]))
	for _, key := range anyList(input["TagKeys"]) {
		text, _ := key.(string)
		keys = append(keys, text)
	}
	return shCheckTagKeys(keys)
}

func anyList(value any) []any {
	list, _ := value.([]any)
	return list
}

func shJSON(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func shSubscribedAt(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func shEnableSecurityHub(q *request) (map[string]any, error) {
	tags := shStringMap(q.input["Tags"])
	generator, sent := q.input["ControlFindingGenerator"].(string)
	if !sent {
		// The documented default of an account that enables Security Hub on or
		// after February 23, 2023 and is not part of an organization.
		generator = "SECURITY_CONTROL"
	}
	defaults := true
	if value, sent := q.input["EnableDefaultStandards"].(bool); sent {
		defaults = value
	}
	// The service authorization reference lists securityhub:TagResource as a
	// dependent action of EnableSecurityHub; it is evaluated on the hub ARN
	// when the request carries tags, before the transaction.
	if len(tags) > 0 {
		if err := q.authorizeAction("securityhub:TagResource", q.shHubARN()); err != nil {
			return nil, err
		}
	}
	now := q.now().UnixMilli()
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		h, err := shLoadHub(tx, q.region)
		if err != nil {
			return err
		}
		if h != nil && !h.disabled.Valid {
			return shFault("conflict", "ResourceConflictException", "Account "+q.e.cfg.Account+" is already subscribed to Security Hub in "+q.region+".")
		}
		if h != nil {
			// The documented fate of the findings of a disabled hub: archived
			// findings are deleted 30 days and active findings 90 days after it
			// was disabled.
			if _, err := tx.Exec("DELETE FROM aws_securityhub_finding WHERE region=? AND (archived=1 AND ?>=? OR archived=0 AND ?>=?)", q.region,
				now, h.disabled.Int64+shArchivedRetention.Milliseconds(), now, h.disabled.Int64+shActiveRetention.Milliseconds()); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO aws_securityhub_hub(region,subscribed_ms,generator,tags,disabled_ms) VALUES(?,?,?,?,NULL)",
			q.region, now, generator, shJSON(tags)); err != nil {
			return err
		}
		for _, standard := range shStandards {
			if defaults && standard.byDefault {
				if _, err := tx.Exec("INSERT INTO aws_securityhub_standard(region,standard,enabled_ms) VALUES(?,?,?)", q.region, standard.key, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func shDescribeHub(q *request) (map[string]any, error) {
	h, err := q.shEnabledHub(q.e.store.db)
	if err != nil {
		return nil, err
	}
	if arn, sent := q.input["HubArn"].(string); sent && arn != q.shHubARN() {
		return nil, shFault("notfound", "ResourceNotFoundException", "HubArn does not name the hub of this account and Region.")
	}
	return map[string]any{"HubArn": q.shHubARN(), "SubscribedAt": shSubscribedAt(h.subscribed), "AutoEnableControls": true, "ControlFindingGenerator": h.generator}, nil
}

func shDisableSecurityHub(q *request) (map[string]any, error) {
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		for _, table := range []string{"aws_securityhub_standard", "aws_securityhub_member"} {
			if _, err := tx.Exec("DELETE FROM "+table+" WHERE region=?", q.region); err != nil {
				return err
			}
		}
		return exactlyOne(tx.Exec("UPDATE aws_securityhub_hub SET disabled_ms=?,tags='{}' WHERE region=? AND disabled_ms IS NULL", q.now().UnixMilli(), q.region))
	})
}

// shTags serves the three tag operations for the hub, the only taggable
// resource among those the simulator implements.
func shTags(q *request) (map[string]any, error) {
	arn, _ := q.input["ResourceArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	missing := shFault("notfound", "ResourceNotFoundException", "ResourceArn does not name the enabled hub of this account and Region.")
	if arn != q.shHubARN() {
		return nil, missing
	}
	if q.op.Name == "ListTagsForResource" {
		h, err := shLoadHub(q.e.store.db, q.region)
		if err != nil {
			return nil, err
		}
		if h == nil || h.disabled.Valid {
			return nil, missing
		}
		tags := map[string]any{}
		for key, value := range h.tags {
			tags[key] = value
		}
		return map[string]any{"Tags": tags}, nil
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		h, err := shLoadHub(tx, q.region)
		if err != nil {
			return err
		}
		if h == nil || h.disabled.Valid {
			return missing
		}
		for key, value := range shStringMap(q.input["Tags"]) {
			h.tags[key] = value
		}
		for _, key := range anyList(q.input["TagKeys"]) {
			text, _ := key.(string)
			delete(h.tags, text)
		}
		if len(h.tags) > shTagLimit {
			return shInvalid("A hub holds at most %d tags.", shTagLimit)
		}
		return exactlyOne(tx.Exec("UPDATE aws_securityhub_hub SET tags=? WHERE region=? AND disabled_ms IS NULL", shJSON(h.tags), q.region))
	})
}

// shPage reads MaxResults and NextToken for a list ordered by a sequence
// number. The token is bound to the operation, the Region and scope.
func (q *request) shPage(scope string, fallback int) (limit int, after int64, err error) {
	limit = fallback
	if size, sent := Number(q.input["MaxResults"]); sent {
		limit = int(size)
	}
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return 0, 0, shInvalid("NextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}
