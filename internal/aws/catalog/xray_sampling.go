package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"time"
)

// Custom sampling rules are rows of the shared catalog table, so the
// service's tag operations address a rule ARN the same way they address a
// group ARN. The Default rule is built in; see xrayBuiltInDefault.
const (
	xrayRuleKind    = "samplingRule"
	xrayDefaultRule = "Default"
	// AWS documents 25 custom sampling rules per Region.
	xrayMaxCustomRules = 25
)

// The official RuleName shape has a length and no pattern. The name becomes
// an ARN segment, so the simulator refuses characters that would make the
// ARN or an IAM resource pattern ambiguous.
var xrayRuleName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

func (e *Engine) xrayRuleARN(region, name string) string {
	return "arn:aws:xray:" + region + ":" + e.cfg.Account + ":sampling-rule/" + name
}

// xrayDefaultRuleARN matches the Default rule of any Region and account.
var xrayDefaultRuleARN = regexp.MustCompile(`^arn:[^:]*:xray:[^:]*:[^:]*:sampling-rule/Default$`)

// xrayBuiltInDefault is a Region's Default rule before any local update. It
// is not stored: a fresh store holds no catalog row, and the rule becomes a
// stored row the first time UpdateSamplingRule changes it. AWS reports the
// Default rule's CreatedAt as the Unix epoch.
func (e *Engine) xrayBuiltInDefault(region string) row {
	arn := e.xrayRuleARN(region, xrayDefaultRule)
	epoch := time.Unix(0, 0).UTC().Format(time.RFC3339Nano)
	return row{Service: "xray", Region: region, Kind: xrayRuleKind, ID: xrayDefaultRule, Name: xrayDefaultRule, ARN: arn, Tags: map[string]string{},
		Document: map[string]any{
			"SamplingRule": map[string]any{
				"RuleName": xrayDefaultRule, "RuleARN": arn, "ResourceARN": "*", "Priority": json.Number("10000"),
				"FixedRate": json.Number("0.05"), "ReservoirSize": json.Number("1"), "ServiceName": "*", "ServiceType": "*",
				"Host": "*", "HTTPMethod": "*", "URLPath": "*", "Version": json.Number("1"), "Attributes": map[string]any{},
			},
			"CreatedAt": epoch, "ModifiedAt": epoch,
		}}
}

// xrayTagTarget refuses tags on the Default rule: it is built in, and
// whether it is stored yet must not change what a tag operation answers.
func xrayTagTarget(input map[string]any) error {
	if arn, _ := input["ResourceARN"].(string); xrayDefaultRuleARN.MatchString(arn) {
		return invalid("The Default sampling rule is built in and does not support tags in the simulator.")
	}
	return nil
}

func (q *request) xrayRuleRecord(r row) (map[string]any, error) {
	return q.xrayOutput(map[string]any{"SamplingRuleRecord": r.Document})
}

func createXRaySamplingRule(q *request) (map[string]any, error) {
	rule, _ := q.input["SamplingRule"].(map[string]any)
	name, named := rule["RuleName"].(string)
	target := "*"
	if named {
		target = name
	}
	arn := q.e.xrayRuleARN(q.region, target)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	switch {
	case rule["RuleARN"] != nil:
		return nil, invalid("RuleARN is assigned by the service; create a sampling rule by RuleName.")
	case !named:
		return nil, invalid("RuleName is required to create a sampling rule.")
	case !xrayRuleName.MatchString(name):
		return nil, invalid("RuleName may hold letters, digits, hyphens, underscores and periods in the simulator.")
	case name == xrayDefaultRule:
		return nil, invalid("A sampling rule named %s already exists.", name)
	case rule["Version"] != int64(1):
		return nil, invalid("Version must be 1.")
	}
	tags := map[string]string{}
	if value, sent := q.input["Tags"]; sent {
		tags = q.tagsFrom("TagList", value)
	}
	if len(tags) > maxTagsPerResource {
		// The tags family would select RuleLimitExceededException here.
		return nil, invalid("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	document, _ := stored(rule).(map[string]any)
	document["RuleARN"] = arn
	if document["Attributes"] == nil {
		document["Attributes"] = map[string]any{}
	}
	now := q.now().Format(time.RFC3339Nano)
	r := row{Service: "xray", Region: q.region, Kind: xrayRuleKind, ID: name, Name: name, ARN: arn, Tags: tags,
		Document: map[string]any{"SamplingRule": document, "CreatedAt": now, "ModifiedAt": now}}
	err := q.commit(func(tx *sql.Tx) error {
		taken, err := nameTaken(tx, "xray", q.region, xrayRuleKind, "", name)
		if err != nil {
			return err
		}
		if taken {
			return invalid("A sampling rule named %s already exists.", name)
		}
		var custom int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='xray' AND region=? AND kind=? AND name<>?", q.region, xrayRuleKind, xrayDefaultRule).Scan(&custom); err != nil {
			return err
		}
		if custom >= xrayMaxCustomRules {
			return &fault{kind: "limit", code: "RuleLimitExceededException", message: "A Region holds at most 25 custom sampling rules."}
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.xrayRuleRecord(r)
}

func getXRaySamplingRules(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, sent := q.input["NextToken"]; sent {
		return nil, invalid("GetSamplingRules returns every rule in one page; NextToken is not supported.")
	}
	rows, err := list(q.e.store.db, "xray", q.region, xrayRuleKind, "")
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(rows, func(r row) bool { return r.Name == xrayDefaultRule }) {
		rows = append(rows, q.e.xrayBuiltInDefault(q.region))
	}
	priority := func(r row) float64 {
		rule, _ := r.Document["SamplingRule"].(map[string]any)
		n, _ := Number(rule["Priority"])
		return n
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := priority(rows[i]), priority(rows[j]); a != b {
			return a < b
		}
		return rows[i].Name < rows[j].Name
	})
	records := make([]any, 0, len(rows))
	for _, r := range rows {
		if _, ok := r.Document["SamplingRule"].(map[string]any); !ok {
			return nil, errors.New("stored X-Ray sampling rule is corrupt; preserved for explicit repair")
		}
		records = append(records, r.Document)
	}
	return q.xrayOutput(map[string]any{"SamplingRuleRecords": records})
}

// changeXRaySamplingRule serves UpdateSamplingRule and DeleteSamplingRule,
// which address one rule by exactly one of its name or ARN.
func changeXRaySamplingRule(q *request) (map[string]any, error) {
	selector := q.input
	if q.op.Name == "UpdateSamplingRule" {
		selector, _ = q.input["SamplingRuleUpdate"].(map[string]any)
	}
	name, named := selector["RuleName"].(string)
	arn, addressed := selector["RuleARN"].(string)
	if named == addressed {
		return nil, invalid("Specify exactly one of RuleName or RuleARN.")
	}
	if named {
		arn = q.e.xrayRuleARN(q.region, name)
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := findARN(q.e.store.db, "xray", arn)
	builtIn := errors.Is(err, sql.ErrNoRows) && arn == q.e.xrayRuleARN(q.region, xrayDefaultRule)
	switch {
	case builtIn:
		r = q.e.xrayBuiltInDefault(q.region)
	case errors.Is(err, sql.ErrNoRows) || err == nil && (r.Region != q.region || r.Kind != xrayRuleKind):
		return nil, invalid("The sampling rule %s does not exist.", arn)
	case err != nil:
		return nil, err
	}
	rule, ok := r.Document["SamplingRule"].(map[string]any)
	if !ok {
		return nil, errors.New("stored X-Ray sampling rule is corrupt; preserved for explicit repair")
	}
	if q.op.Name == "DeleteSamplingRule" {
		if r.Name == xrayDefaultRule {
			return nil, invalid("The Default sampling rule cannot be deleted.")
		}
		if err := q.commit(func(tx *sql.Tx) error { return deleteRow(tx, r) }); err != nil {
			return nil, err
		}
		return q.xrayRuleRecord(r)
	}
	changed := false
	for key, value := range selector {
		switch key {
		case "RuleName", "RuleARN":
			continue
		case "FixedRate", "ReservoirSize":
		default:
			if r.Name == xrayDefaultRule {
				return nil, invalid("The Default sampling rule accepts only FixedRate and ReservoirSize.")
			}
		}
		rule[key] = stored(value)
		changed = true
	}
	if !changed {
		return nil, invalid("Specify at least one sampling rule member to change.")
	}
	// The update shape carries no numeric ranges; apply those of SamplingRule.
	if n, sent := Number(selector["Priority"]); sent && (n < 1 || n > 9999) {
		return nil, invalid("Priority must be between 1 and 9999.")
	}
	if n, sent := Number(selector["FixedRate"]); sent && (n < 0 || n > 1) {
		return nil, invalid("FixedRate must be between 0 and 1.")
	}
	if n, sent := Number(selector["ReservoirSize"]); sent && n < 0 {
		return nil, invalid("ReservoirSize must not be negative.")
	}
	r.Document["ModifiedAt"] = q.now().Format(time.RFC3339Nano)
	err = q.commit(func(tx *sql.Tx) error {
		if !builtIn {
			return updateRow(tx, r)
		}
		// The first update of the Default rule stores it.
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		r.Seq = seq
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.xrayRuleRecord(r)
}
