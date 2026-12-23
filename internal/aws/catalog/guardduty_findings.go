package catalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GuardDuty findings and member accounts are service-owned rows that belong to
// one detector. Deleting the detector deletes them through the foreign key.
const guardDutySchema = `
CREATE TABLE IF NOT EXISTS aws_guardduty_findings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 detector_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE, type TEXT NOT NULL, severity REAL NOT NULL, resource_type TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 feedback TEXT CHECK(feedback IS NULL OR feedback IN ('USEFUL','NOT_USEFUL')), comments TEXT);
CREATE INDEX IF NOT EXISTS aws_guardduty_findings_detector ON aws_guardduty_findings(detector_arn, seq);
CREATE TABLE IF NOT EXISTS aws_guardduty_members(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 detector_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 account_id TEXT NOT NULL, email TEXT NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(detector_arn, account_id));
CREATE TABLE IF NOT EXISTS aws_guardduty_page_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
INSERT OR IGNORE INTO aws_guardduty_page_key VALUES(1, randomblob(32));`

const (
	// guardDutyRetention is the documented finding retention period (90 days).
	guardDutyRetention = 90 * 24 * time.Hour
	// guardDutyFindingLimit is a simulator budget of live findings per detector.
	guardDutyFindingLimit = 1000
	// guardDutyMemberLimit is the documented quota of member accounts added by
	// invitation to one administrator account.
	guardDutyMemberLimit = 5000
	// guardDutyCriteriaLimit and guardDutyValueLimit are the documented filter
	// limits: at most 50 attributes, and at most 50 values for Equals/Not equals.
	guardDutyCriteriaLimit = 50
	guardDutyValueLimit    = 50
	guardDutySchemaVersion = "2.0"
)

// guardDutySampleTypes lists the finding types CreateSampleFindings serves; the
// rules over recorded events use some of them.
// Each one's default severity level and resource type (AccessKey) are those of
// the official finding-type reference; the number is the simulator's
// representative value inside the documented range of the level
// (Low 1.0-3.9, Medium 4.0-6.9, High 7.0-8.9).
var guardDutySampleTypes = map[string]float64{
	"Policy:IAMUser/RootCredentialUsage":               2,
	"Stealth:IAMUser/CloudTrailLoggingDisabled":        2,
	"UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B": 5,
	"Policy:S3/BucketBlockPublicAccessDisabled":        2,
	"Policy:S3/BucketAnonymousAccessGranted":           8,
	"Policy:S3/BucketPublicAccessGranted":              8,
	"Stealth:S3/ServerAccessLoggingDisabled":           2,
}

func guardDutySampleTypeNames() []string {
	names := make([]string, 0, len(guardDutySampleTypes))
	for name := range guardDutySampleTypes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func guardDutyMissingDetector() error {
	return Failure("BadRequestException", "The request is rejected because the input detectorId is not owned by the current account.")
}

// gdFinding is one stored finding.
type gdFinding struct {
	seq                    int64
	id, kind, resourceType string
	severity               float64
	created, updated       int64
	archived               bool
	feedback               sql.NullString
	// A finding of a rule names its source event; a sample has none.
	eventID, rule, record string
}

// Supported finding criteria attributes and the operators each accepts.
const (
	gdText = iota
	gdBool
	gdSeverity
	gdTime
)

var guardDutyCriteriaFields = map[string]int{
	"accountId": gdText, "region": gdText, "id": gdText, "type": gdText, "resource.resourceType": gdText,
	"service.archived": gdBool, "severity": gdSeverity, "updatedAt": gdTime,
}

type gdBound struct {
	op    string // gt, gte, lt, lte
	value float64
}

type gdCondition struct {
	eq, neq [][]string
	bounds  []gdBound
}

type gdCriteria map[string]gdCondition

func guardDutyInvalid(format string, args ...any) error {
	return Failure("BadRequestException", fmt.Sprintf(format, args...))
}

// parseGuardDutyCriteria validates a FindingCriteria value against the
// attributes and operators the simulator evaluates. A filter needs at least
// one attribute; a ListFindings query may have none.
func parseGuardDutyCriteria(value any, filter bool) (gdCriteria, error) {
	out := gdCriteria{}
	if value == nil {
		return out, nil
	}
	// The official shape is validated before this runs, on input and on the
	// stored filters it was saved from, so the types are those of the model.
	criteria, _ := value.(map[string]any)
	criterion, _ := criteria["Criterion"].(map[string]any)
	if filter && len(criterion) == 0 {
		return nil, guardDutyInvalid("A filter needs at least one finding criteria attribute.")
	}
	if len(criterion) > guardDutyCriteriaLimit {
		return nil, guardDutyInvalid("At most %d finding criteria attributes can be specified.", guardDutyCriteriaLimit)
	}
	for field, raw := range criterion {
		kind, known := guardDutyCriteriaFields[field]
		if !known {
			return nil, guardDutyInvalid("The simulator evaluates only the finding criteria attributes %s; %q is not supported.", strings.Join(guardDutyCriteriaNames(), ", "), field)
		}
		condition, ok := raw.(map[string]any)
		if !ok || len(condition) == 0 {
			return nil, guardDutyInvalid("The condition for %q must set at least one operator.", field)
		}
		var parsed gdCondition
		for op, operand := range condition {
			switch op {
			case "Eq", "Equals", "Neq", "NotEquals":
				values, err := guardDutyValues(field, kind, op, operand)
				if err != nil {
					return nil, err
				}
				if op == "Eq" || op == "Equals" {
					parsed.eq = append(parsed.eq, values)
				} else {
					parsed.neq = append(parsed.neq, values)
				}
			case "Gt", "Gte", "Lt", "Lte", "GreaterThan", "GreaterThanOrEqual", "LessThan", "LessThanOrEqual":
				if kind != gdSeverity && kind != gdTime {
					return nil, guardDutyInvalid("The %s operator applies only to severity and updatedAt, not %q.", op, field)
				}
				// The official Integer and Long members hold whole numbers;
				// Gt, Gte, Lt and Lte are 32-bit Integer members.
				n, _ := Number(operand)
				if len(op) <= 3 && (n < math.MinInt32 || n > math.MaxInt32) {
					return nil, guardDutyInvalid("The %s operator takes a 32-bit integer; use the Long operator %s for %q.", op, guardDutyLongOp(op), field)
				}
				parsed.bounds = append(parsed.bounds, gdBound{op: guardDutyBoundOp(op), value: n})
			default:
				return nil, guardDutyInvalid("The %s operator is not supported for %q.", op, field)
			}
		}
		out[field] = parsed
	}
	return out, nil
}

func guardDutyCriteriaNames() []string {
	names := make([]string, 0, len(guardDutyCriteriaFields))
	for name := range guardDutyCriteriaFields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func guardDutyBoundOp(op string) string {
	switch op {
	case "Gt", "GreaterThan":
		return "gt"
	case "Gte", "GreaterThanOrEqual":
		return "gte"
	case "Lt", "LessThan":
		return "lt"
	}
	return "lte"
}

// guardDutyLongOp names the Long operator that matches a 32-bit one.
func guardDutyLongOp(op string) string {
	return map[string]string{"Gt": "GreaterThan", "Gte": "GreaterThanOrEqual", "Lt": "LessThan", "Lte": "LessThanOrEqual"}[op]
}

func guardDutyValues(field string, kind int, op string, operand any) ([]string, error) {
	items, ok := operand.([]any)
	if !ok || len(items) == 0 {
		return nil, guardDutyInvalid("The %s operator of %q needs at least one value.", op, field)
	}
	if len(items) > guardDutyValueLimit {
		return nil, guardDutyInvalid("The %s operator of %q accepts at most %d values.", op, field, guardDutyValueLimit)
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item.(string)
		switch kind {
		case gdTime:
			return nil, guardDutyInvalid("updatedAt accepts only the greater-than and less-than operators.")
		case gdBool:
			if text != "true" && text != "false" {
				return nil, guardDutyInvalid("service.archived accepts only the values true and false.")
			}
		case gdSeverity:
			// The documented severity values are whole numbers 1 to 10.
			n, err := strconv.Atoi(text)
			if err != nil || n < 1 || n > 10 || strconv.Itoa(n) != text {
				return nil, guardDutyInvalid("severity equality values are the whole numbers 1 to 10.")
			}
		}
		values = append(values, text)
	}
	return values, nil
}

// guardDutyFilterCriteria checks CreateFilter and UpdateFilter input: stored
// criteria are evaluated by suppression rules, so they must be evaluable.
func guardDutyFilterCriteria(input map[string]any) error {
	if value, ok := input["FindingCriteria"]; ok {
		_, err := parseGuardDutyCriteria(value, true)
		return err
	}
	return nil
}

// field returns the text and number of a finding attribute.
func (f gdFinding) field(q *request, name string) (string, float64) {
	switch name {
	case "accountId":
		return q.e.cfg.Account, 0
	case "region":
		return q.region, 0
	case "id":
		return f.id, 0
	case "type":
		return f.kind, 0
	case "resource.resourceType":
		return f.resourceType, 0
	case "service.archived":
		return strconv.FormatBool(f.archived), 0
	case "severity":
		return strconv.Itoa(int(math.Floor(f.severity))), f.severity
	}
	return strconv.FormatInt(f.updated, 10), float64(f.updated)
}

func (c gdCriteria) matches(q *request, f gdFinding) bool {
	for name, condition := range c {
		text, number := f.field(q, name)
		for _, values := range condition.eq {
			if !slices.Contains(values, text) {
				return false
			}
		}
		for _, values := range condition.neq {
			if slices.Contains(values, text) {
				return false
			}
		}
		for _, bound := range condition.bounds {
			ok := false
			switch bound.op {
			case "gt":
				ok = number > bound.value
			case "gte":
				ok = number >= bound.value
			case "lt":
				ok = number < bound.value
			default:
				ok = number <= bound.value
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

// guardDutyDetector resolves the DetectorId of this request in its Region by
// the stored detector ID only, inside the caller's transaction.
func (q *request) guardDutyDetector(tx querier) (row, error) {
	id, _ := q.input["DetectorId"].(string)
	detector, err := findBy(tx, "guardduty", q.region, "detector", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, guardDutyMissingDetector()
	}
	return detector, err
}

func (q *request) guardDutyCutoff() int64 {
	return q.now().Add(-guardDutyRetention).UnixMilli()
}

// guardDutyFindings returns the retained findings of a detector in creation
// order, or the reason why recorded events could not become findings.
func (q *request) guardDutyFindings(tx querier, detector string) ([]gdFinding, error) {
	if q.guardDutyRefused != nil {
		return nil, q.guardDutyRefused
	}
	rows, err := tx.Query(`SELECT seq,id,type,resource_type,severity,created_ms,updated_ms,archived,feedback,
		COALESCE(event_id,''),COALESCE(rule,''),COALESCE(record,'')
		FROM aws_guardduty_findings LEFT JOIN aws_guardduty_finding_events ON finding_id=id
		WHERE detector_arn=? AND created_ms>? ORDER BY seq`, detector, q.guardDutyCutoff())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []gdFinding
	for rows.Next() {
		var f gdFinding
		if err := rows.Scan(&f.seq, &f.id, &f.kind, &f.resourceType, &f.severity, &f.created, &f.updated, &f.archived, &f.feedback, &f.eventID, &f.rule, &f.record); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func guardDutyTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func (q *request) guardDutyFindingDocument(detector row, f gdFinding) (map[string]any, error) {
	resource := map[string]any{"ResourceType": f.resourceType}
	service := map[string]any{
		"Archived": f.archived, "Count": int64(1), "DetectorId": detector.ID, "ServiceName": "guardduty",
		"EventFirstSeen": guardDutyTime(f.created), "EventLastSeen": guardDutyTime(f.created),
		// Provenance: a finding without a source event is a sample.
		"AdditionalInfo": map[string]any{"Value": `{"sample":true}`},
	}
	if f.feedback.Valid {
		service["UserFeedback"] = f.feedback.String
	}
	if f.eventID != "" {
		if err := f.provenance(resource, service); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"AccountId": q.e.cfg.Account, "Arn": detector.ARN + "/finding/" + f.id, "CreatedAt": guardDutyTime(f.created),
		"Id": f.id, "Partition": "aws", "Region": q.region, "Resource": resource,
		"SchemaVersion": guardDutySchemaVersion, "Service": service, "Severity": f.severity, "Type": f.kind,
		"UpdatedAt": guardDutyTime(f.updated),
	}, nil
}

// guardDutySort orders findings by a supported attribute, ties in creation order.
func (q *request) guardDutySort(findings []gdFinding) error {
	sortCriteria, _ := q.input["SortCriteria"].(map[string]any)
	if sortCriteria == nil {
		return nil
	}
	name, _ := sortCriteria["AttributeName"].(string)
	desc := sortCriteria["OrderBy"] == "DESC"
	if name == "" {
		return nil
	}
	kind, ok := guardDutyCriteriaFields[name]
	if !ok {
		return guardDutyInvalid("The simulator sorts only by %s; %q is not supported.", strings.Join(guardDutyCriteriaNames(), ", "), name)
	}
	sort.SliceStable(findings, func(i, j int) bool {
		a, an := findings[i].field(q, name)
		b, bn := findings[j].field(q, name)
		var less, equal bool
		if kind == gdSeverity || kind == gdTime {
			less, equal = an < bn, an == bn
		} else {
			less, equal = a < b, a == b
		}
		if equal {
			return findings[i].seq < findings[j].seq
		}
		return less != desc
	})
	return nil
}

func guardDutyFindingSample(q *request) (map[string]any, error) {
	requested, _ := q.input["FindingTypes"].([]any)
	if len(requested) == 0 {
		return nil, guardDutyInvalid("The simulator generates sample findings only for listed FindingTypes: %s.", strings.Join(guardDutySampleTypeNames(), ", "))
	}
	var types []string
	for _, item := range requested {
		name, _ := item.(string)
		if _, ok := guardDutySampleTypes[name]; !ok {
			return nil, guardDutyInvalid("The simulator does not generate sample findings of type %q; supported types: %s.", name, strings.Join(guardDutySampleTypeNames(), ", "))
		}
		if !slices.Contains(types, name) {
			types = append(types, name)
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		detector, err := q.guardDutyDetector(tx)
		if err != nil {
			return err
		}
		room, err := q.guardDutyRoom(tx, detector)
		if err != nil {
			return err
		}
		if len(types) > room {
			return guardDutyInvalid("The simulator keeps at most %d findings per detector.", guardDutyFindingLimit)
		}
		suppression, err := q.guardDutySuppression(tx, detector)
		if err != nil {
			return err
		}
		for _, name := range types {
			if err := q.guardDutyStore(tx, detector, suppression, gdFinding{kind: name, created: now}); err != nil {
				return err
			}
		}
		return nil
	})
}

// guardDutyRoom removes the findings past the retention period and returns how
// many more findings the detector can hold.
func (q *request) guardDutyRoom(tx *sql.Tx, detector row) (int, error) {
	if _, err := tx.Exec("DELETE FROM aws_guardduty_findings WHERE detector_arn=? AND created_ms<=?", detector.ARN, q.guardDutyCutoff()); err != nil {
		return 0, err
	}
	var live int
	err := tx.QueryRow("SELECT count(*) FROM aws_guardduty_findings WHERE detector_arn=?", detector.ARN).Scan(&live)
	return max(0, guardDutyFindingLimit-live), err
}

// guardDutyStore inserts a new finding of the given type and creation time,
// archived when a suppression rule matches it, together with its source event.
func (q *request) guardDutyStore(tx *sql.Tx, detector row, suppression []gdCriteria, f gdFinding) error {
	// crypto/rand.Read never returns an error.
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	f.id, f.resourceType, f.severity, f.updated = hex.EncodeToString(raw[:]), "AccessKey", guardDutySampleTypes[f.kind], f.created
	f.archived = slices.ContainsFunc(suppression, func(rule gdCriteria) bool { return rule.matches(q, f) })
	if err := exactlyOne(tx.Exec("INSERT INTO aws_guardduty_findings(detector_arn,id,type,severity,resource_type,created_ms,updated_ms,archived) VALUES(?,?,?,?,?,?,?,?)",
		detector.ARN, f.id, f.kind, f.severity, f.resourceType, f.created, f.updated, f.archived)); err != nil || f.eventID == "" {
		return err
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_guardduty_finding_events(event_id,finding_id,rule,record) VALUES(?,?,?,?)", f.eventID, f.id, f.rule, f.record))
}

// guardDutySuppression parses every ARCHIVE filter of the detector. A stored
// filter whose criteria the simulator cannot evaluate (written before the
// criteria were validated) refuses the generation instead of being skipped.
func (q *request) guardDutySuppression(tx *sql.Tx, detector row) ([]gdCriteria, error) {
	filters, err := list(tx, "guardduty", q.region, "filter", detector.ID)
	if err != nil {
		return nil, err
	}
	var rules []gdCriteria
	for _, filter := range filters {
		if filter.Document["Action"] != "ARCHIVE" {
			continue
		}
		rule, err := parseGuardDutyCriteria(filter.Document["FindingCriteria"], true)
		if err != nil {
			return nil, guardDutyInvalid("Suppression rule %q cannot be evaluated by the simulator; update its FindingCriteria first: %s", filter.Name, err.Error())
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func guardDutyListFindings(q *request) (map[string]any, error) {
	criteria, err := parseGuardDutyCriteria(q.input["FindingCriteria"], false)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return q.guardDutyRead(func(tx *sql.Tx, detector row) (map[string]any, error) {
		findings, err := q.guardDutyFindings(tx, detector.ARN)
		if err != nil {
			return nil, err
		}
		var matched []gdFinding
		for _, f := range findings {
			if criteria.matches(q, f) {
				matched = append(matched, f)
			}
		}
		if err := q.guardDutySort(matched); err != nil {
			return nil, err
		}
		ids := make([]any, 0, len(matched))
		for _, f := range matched {
			ids = append(ids, f.id)
		}
		out := map[string]any{}
		return out, q.guardDutyPage(tx, ids, "FindingIds", out)
	})
}

func guardDutyGetFindings(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	wanted := guardDutyStrings(q.input["FindingIds"])
	return q.guardDutyRead(func(tx *sql.Tx, detector row) (map[string]any, error) {
		findings, err := q.guardDutyFindings(tx, detector.ARN)
		if err != nil {
			return nil, err
		}
		var found []gdFinding
		for _, f := range findings {
			if slices.Contains(wanted, f.id) {
				found = append(found, f)
			}
		}
		if err := q.guardDutySort(found); err != nil {
			return nil, err
		}
		documents := make([]any, 0, len(found))
		for _, f := range found {
			document, err := q.guardDutyFindingDocument(detector, f)
			if err != nil {
				return nil, err
			}
			documents = append(documents, document)
		}
		return map[string]any{"Findings": documents}, nil
	})
}

// guardDutyUpdateFindings archives, unarchives or records feedback for a list
// of findings. Every ID must name a retained finding of the detector, or
// nothing changes.
func guardDutyUpdateFindings(q *request) (map[string]any, error) {
	ids := guardDutyStrings(q.input["FindingIds"])
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		detector, err := q.guardDutyDetector(tx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			var statement string
			args := []any{}
			switch q.op.Name {
			case "ArchiveFindings":
				statement = "UPDATE aws_guardduty_findings SET archived=1"
			case "UnarchiveFindings":
				statement = "UPDATE aws_guardduty_findings SET archived=0"
			default:
				statement = "UPDATE aws_guardduty_findings SET feedback=?, comments=?"
				args = append(args, q.input["Feedback"], q.input["Comments"])
			}
			args = append(args, detector.ARN, id, q.guardDutyCutoff())
			n, err := guardDutyAffected(tx.Exec(statement+" WHERE detector_arn=? AND id=? AND created_ms>?", args...))
			if err != nil {
				return err
			}
			if n != 1 {
				return guardDutyInvalid("The finding %q does not exist for this detector.", id)
			}
		}
		return nil
	})
}

// guardDutyAffected returns the number of rows a statement changed.
func guardDutyAffected(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func guardDutyStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// guardDutyRead runs a read after authorization and projects the result through
// the official output shape. Its transaction can write, because it starts with
// turning recorded events into findings.
func (q *request) guardDutyRead(read func(*sql.Tx, row) (map[string]any, error)) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		detector, err := q.guardDutyDetector(tx)
		if err != nil {
			return err
		}
		value, err := read(tx, detector)
		if err != nil {
			return err
		}
		out, err = q.guardDutyOutput(value)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// guardDutyPage returns one page of rows. The token carries the offset and an
// HMAC over the operation, Region, caller and query, keyed by a per-database
// secret, so a token is valid only for the query that issued it.
func (q *request) guardDutyPage(tx *sql.Tx, rows []any, member string, out map[string]any) error {
	var key []byte
	if err := tx.QueryRow("SELECT key FROM aws_guardduty_page_key WHERE id=1").Scan(&key); err != nil {
		return err
	}
	limit := int64(50)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	digest := fingerprint(q.input, "NextToken", "MaxResults")
	sign := func(n int64) string {
		v := strconv.FormatInt(n, 10)
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "guardduty\x00%s\x00%s\x00%s\x00%s\x00%s", q.op.Name, q.region, q.principal, digest, v)
		return v + "." + hex.EncodeToString(mac.Sum(nil)[:16])
	}
	start := int64(0)
	if token, ok := q.input["NextToken"].(string); ok && token != "" {
		prefix, _, _ := strings.Cut(token, ".")
		n, err := strconv.ParseInt(prefix, 10, 32)
		if err != nil || n <= 0 || !hmac.Equal([]byte(token), []byte(sign(n))) {
			return guardDutyInvalid("The NextToken does not belong to this request.")
		}
		start = min(n, int64(len(rows)))
	}
	end := min(start+limit, int64(len(rows)))
	out[member] = rows[start:end]
	if end < int64(len(rows)) {
		out["NextToken"] = sign(end)
	}
	return nil
}
