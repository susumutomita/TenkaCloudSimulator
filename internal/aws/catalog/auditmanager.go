package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// AWS Audit Manager native state. Custom controls, custom frameworks and
// assessments are rows of the shared catalog table, so the generic tag
// operations reach them by ARN. Evidence folders, evidence and assessment
// report records live in the tables below and are removed with their
// assessment.
const amSchema = `
CREATE TABLE IF NOT EXISTS aws_auditmanager_folders(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 assessment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 control_set TEXT NOT NULL, control TEXT NOT NULL, control_name TEXT NOT NULL,
 day TEXT NOT NULL, created_ms INTEGER NOT NULL, author TEXT NOT NULL,
 UNIQUE(assessment, control_set, control, day));
CREATE TABLE IF NOT EXISTS aws_auditmanager_evidence(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 folder TEXT NOT NULL REFERENCES aws_auditmanager_folders(id) ON DELETE CASCADE,
 time_ms INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('text','s3')),
 value TEXT NOT NULL, selected INTEGER NOT NULL CHECK(selected IN (0,1)));
CREATE INDEX IF NOT EXISTS aws_auditmanager_evidence_folder ON aws_auditmanager_evidence(folder, seq);
CREATE TABLE IF NOT EXISTS aws_auditmanager_reports(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 assessment TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 assessment_id TEXT NOT NULL, assessment_name TEXT NOT NULL, name TEXT NOT NULL,
 description TEXT NOT NULL, author TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETE','FAILED')), created_ms INTEGER NOT NULL,
 bucket TEXT NOT NULL, object_key TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_auditmanager_reports_region ON aws_auditmanager_reports(region, seq);
`

const (
	amModel = "auditmanager"
	// Documented default quotas ("Quotas" page of the Audit Manager User Guide).
	amFrameworkQuota  = 100
	amAssessmentQuota = 100
	amDailyEvidence   = 100
	// Simulator choices: the model and the documentation give no default page size.
	amDefaultPage = 100
	// Simulator limits on local storage; the first applies to manual and to
	// collected evidence separately.
	amEvidenceBytes = 16 << 20
	amReportRows    = 1000
)

// amTagKey is the official TagKey pattern ^(?!aws:)[a-zA-Z+-=._:/]+$ without
// its lookahead, which RE2 cannot express; amCheckTags applies the prefix rule.
var amTagKey = regexp.MustCompile(`^[a-zA-Z+-=._:/]+$`)

// amCheckTags applies the TagKey pattern the engine drops because of its lookahead.
func amCheckTags(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(key, "aws:") || !amTagKey.MatchString(key) {
			return invalid("Tag key %q must match ^(?!aws:)[a-zA-Z+-=._:/]+$.", key)
		}
	}
	return nil
}

// amAnyResource is the IAM resource of an operation for which the service
// authorization reference lists no resource type.
func amAnyResource(*request, string) string { return "*" }

func amMissing(kind, id string) *fault {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist in this Region.", kind, id),
		fields: map[string]any{"resourceId": id, "resourceType": kind}}
}

func amQuota(format string, args ...any) *fault {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

func (q *request) amARN(kind, id string) string {
	return "arn:aws:auditmanager:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func amText(value any) string {
	text, _ := value.(string)
	return text
}

func amList(value any) []any {
	list, _ := value.([]any)
	return list
}

func amMap(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func amStamp(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// amAnswer renders an output through the official shape, so timestamps and
// numbers take their wire form and only modeled members leave.
func (q *request) amAnswer(value map[string]any) (map[string]any, error) {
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
		return nil, fmt.Errorf("Audit Manager %s output is not representable", q.op.Name)
	}
	return projected.(map[string]any), nil
}

// amRead runs several reads against one snapshot.
func (q *request) amRead(read func(tx *sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// amPage returns the page size and the sequence number the page continues after.
func (q *request) amPage(scope string) (int, int64, error) {
	limit := amDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		after, ok := pageAfter(token, q.op.Name, q.region, scope)
		if !ok {
			return 0, 0, invalid("The nextToken does not belong to this request.")
		}
		return limit, after, nil
	}
	return limit, 0, nil
}

func (q *request) amNext(scope string, last int64) string {
	return pageToken(q.op.Name, q.region, scope, last)
}

func amRow(db querier, region, kind, id string) (row, error) {
	r, err := findBy(db, amModel, region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, amMissing(kind, id)
	}
	return r, err
}

// amControlSets validates the control sets of a framework request and returns
// their stored form and the distinct control IDs. A set keeps the ID it names;
// a set without one gets a new ID.
func amControlSets(value any, known map[string]bool) ([]any, []string, error) {
	names, ids, distinct := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var sets []any
	var controls []string
	for _, item := range amList(value) {
		set := amMap(item)
		name := amText(set["name"])
		if names[name] {
			return nil, nil, invalid("Control set name %q is repeated; an assessment identifies a control set by its name.", name)
		}
		names[name] = true
		id, named := set["id"].(string)
		if named {
			if !known[id] || ids[id] {
				return nil, nil, invalid("Control set id %q is not a distinct control set of this framework.", id)
			}
		} else {
			var err error
			if id, err = newID("uuid", ""); err != nil {
				return nil, nil, err
			}
		}
		ids[id] = true
		members, seen := []any{}, map[string]bool{}
		for _, entry := range amList(set["controls"]) {
			control := amText(amMap(entry)["id"])
			if seen[control] {
				return nil, nil, invalid("Control %s is repeated in control set %q.", control, name)
			}
			seen[control] = true
			members = append(members, control)
			if !distinct[control] {
				distinct[control] = true
				controls = append(controls, control)
			}
		}
		sets = append(sets, map[string]any{"id": id, "name": name, "controls": members})
	}
	return sets, controls, nil
}

// amFrameworkView joins a stored framework with its live custom controls.
func amFrameworkView(db querier, r row) (map[string]any, error) {
	view := map[string]any{"arn": r.ARN, "id": r.ID, "type": "Custom", "tags": r.Tags}
	for _, member := range []string{"name", "description", "complianceType", "createdAt", "lastUpdatedAt"} {
		if value, ok := r.Document[member]; ok {
			view[member] = value
		}
	}
	sets := []any{}
	for _, item := range amList(r.Document["controlSets"]) {
		set := amMap(item)
		controls := []any{}
		for _, id := range amList(set["controls"]) {
			control, err := findBy(db, amModel, r.Region, "control", "", amText(id), "id")
			if err != nil {
				return nil, err
			}
			partial := map[string]any{"arn": control.ARN, "id": control.ID}
			for member, value := range control.Document {
				partial[member] = value
			}
			controls = append(controls, partial)
		}
		sets = append(sets, map[string]any{"id": set["id"], "name": set["name"], "controls": controls})
	}
	view["controlSets"] = sets
	return view, nil
}

// amAuthorizeFramework authorizes a framework write on the framework and on
// every control it names, the two resource types the service authorization
// reference lists for CreateAssessmentFramework and UpdateAssessmentFramework.
func (q *request) amAuthorizeFramework(arn string, controls []string) error {
	if err := q.authorize(arn); err != nil {
		return err
	}
	for _, id := range controls {
		if err := q.authorize(q.amARN("control", id)); err != nil {
			return err
		}
	}
	return nil
}

func amControlsExist(tx *sql.Tx, region string, controls []string) error {
	for _, id := range controls {
		if _, err := amRow(tx, region, "control", id); err != nil {
			return err
		}
	}
	return nil
}

func amCreateFramework(q *request) (map[string]any, error) {
	sets, controls, err := amControlSets(q.input["controlSets"], nil)
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	r := row{Service: amModel, Region: q.region, Kind: "assessmentFramework", ID: id, ARN: q.amARN("assessmentFramework", id), Tags: map[string]string{},
		Document: map[string]any{"name": q.input["name"], "controlSets": sets, "createdAt": now, "lastUpdatedAt": now}}
	for _, member := range []string{"description", "complianceType"} {
		if value, ok := q.input[member]; ok {
			r.Document[member] = value
		}
	}
	for key, value := range amMap(q.input["tags"]) {
		r.Tags[key] = amText(value)
	}
	if err := q.amAuthorizeFramework(r.ARN, controls); err != nil {
		return nil, err
	}
	if len(r.Tags) > 0 {
		if err := q.authorizeAction("auditmanager:TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	var view map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		count, err := countKind(tx, amModel, q.region, r.Kind, "")
		if err != nil {
			return err
		}
		if count >= amFrameworkQuota {
			return amQuota("The Region already has %d custom frameworks, the default quota.", amFrameworkQuota)
		}
		if err := amControlsExist(tx, q.region, controls); err != nil {
			return err
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		view, err = amFrameworkView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"framework": view})
}

func amGetFramework(q *request) (map[string]any, error) {
	id := amText(q.input["frameworkId"])
	if err := q.authorize(q.amARN("assessmentFramework", id)); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.amRead(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessmentFramework", id)
		if err != nil {
			return err
		}
		view, err = amFrameworkView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"framework": view})
}

func amListFrameworks(q *request) (map[string]any, error) {
	kind := amText(q.input["frameworkType"])
	limit, after, err := q.amPage(kind)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{"frameworkMetadataList": items}
	if kind != "Custom" {
		// No standard framework is served.
		return q.amAnswer(out)
	}
	rows, err := list(q.e.store.db, amModel, q.region, "assessmentFramework", "")
	if err != nil {
		return nil, err
	}
	var last int64
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = q.amNext(kind, last)
			break
		}
		last = r.Seq
		item := map[string]any{"arn": r.ARN, "id": r.ID, "type": "Custom"}
		for _, member := range []string{"name", "description", "complianceType", "createdAt", "lastUpdatedAt"} {
			if value, ok := r.Document[member]; ok {
				item[member] = value
			}
		}
		sets := amList(r.Document["controlSets"])
		controls := 0
		for _, set := range sets {
			controls += len(amList(amMap(set)["controls"]))
		}
		item["controlsCount"], item["controlSetsCount"] = controls, len(sets)
		items = append(items, item)
	}
	out["frameworkMetadataList"] = items
	return q.amAnswer(out)
}

func amUpdateFramework(q *request) (map[string]any, error) {
	id := amText(q.input["frameworkId"])
	arn := q.amARN("assessmentFramework", id)
	var requested []string
	for _, item := range amList(q.input["controlSets"]) {
		for _, entry := range amList(amMap(item)["controls"]) {
			requested = append(requested, amText(amMap(entry)["id"]))
		}
	}
	if err := q.amAuthorizeFramework(arn, requested); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessmentFramework", id)
		if err != nil {
			return err
		}
		known := map[string]bool{}
		for _, item := range amList(r.Document["controlSets"]) {
			known[amText(amMap(item)["id"])] = true
		}
		sets, controls, err := amControlSets(q.input["controlSets"], known)
		if err != nil {
			return err
		}
		if err := amControlsExist(tx, q.region, controls); err != nil {
			return err
		}
		r.Document["name"], r.Document["controlSets"] = q.input["name"], sets
		for _, member := range []string{"description", "complianceType"} {
			if value, ok := q.input[member]; ok {
				r.Document[member] = value
			}
		}
		r.Document["lastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, r); err != nil {
			return err
		}
		view, err = amFrameworkView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"framework": view})
}

func amDeleteFramework(q *request) (map[string]any, error) {
	id := amText(q.input["frameworkId"])
	if err := q.authorize(q.amARN("assessmentFramework", id)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessmentFramework", id)
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// amDeleteControl deletes a custom control and, as the DeleteControl
// documentation states, removes it from every framework and assessment that
// it is part of.
func amDeleteControl(q *request) (map[string]any, error) {
	id := amText(q.input["controlId"])
	if err := q.authorize(q.amARN("control", id)); err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		control, err := amRow(tx, q.region, "control", id)
		if err != nil {
			return err
		}
		if err := deleteRow(tx, control); err != nil {
			return err
		}
		for kind, stamp := range map[string]string{"assessmentFramework": "lastUpdatedAt", "assessment": "lastUpdated"} {
			rows, err := list(tx, amModel, q.region, kind, "")
			if err != nil {
				return err
			}
			for _, r := range rows {
				owner := r.Document
				if kind == "assessment" {
					owner = amMap(r.Document["framework"])
				}
				changed := false
				for _, item := range amList(owner["controlSets"]) {
					set := amMap(item)
					kept := []any{}
					for _, entry := range amList(set["controls"]) {
						member := amText(entry)
						if kind == "assessment" {
							member = amText(amMap(entry)["id"])
						}
						if member == id {
							changed = true
							continue
						}
						kept = append(kept, entry)
					}
					set["controls"] = kept
				}
				if !changed {
					continue
				}
				r.Document[stamp] = now
				if err := updateRow(tx, r); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
