package catalog

import (
	"database/sql"
	"time"
)

// amCheckCreateAssessment applies the documented rule that the roles of
// CreateAssessment can only be PROCESS_OWNER, and the tag key pattern.
func amCheckCreateAssessment(input map[string]any) error {
	for _, item := range amList(input["roles"]) {
		if amText(amMap(item)["roleType"]) != "PROCESS_OWNER" {
			return invalid("In CreateAssessment, roleType can only be PROCESS_OWNER.")
		}
	}
	return amCheckTags(input)
}

// amScope stores the accounts in scope. Audit Manager ignores awsServices and
// shows it as empty.
func amScope(value any) map[string]any {
	accounts := amList(amMap(value)["awsAccounts"])
	if accounts == nil {
		accounts = []any{}
	}
	return map[string]any{"awsAccounts": accounts, "awsServices": []any{}}
}

// amAssessmentView renders a stored assessment with the evidence counts of
// its controls and control sets.
func (q *request) amAssessmentView(db querier, r row) (map[string]any, error) {
	type key struct{ set, control string }
	type count struct{ total, collected, selected int }
	counts := map[key]count{}
	rows, err := db.Query(`SELECT f.control_set, f.control, count(*), count(e.event), sum(e.selected) FROM aws_auditmanager_folders f
		JOIN aws_auditmanager_evidence e ON e.folder=f.id WHERE f.assessment=? GROUP BY f.control_set, f.control`, r.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k key
		var n count
		if err := rows.Scan(&k.set, &k.control, &n.total, &n.collected, &n.selected); err != nil {
			return nil, err
		}
		counts[k] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	metadata := map[string]any{"id": r.ID, "delegations": []any{}}
	for _, member := range []string{"name", "description", "complianceType", "status", "assessmentReportsDestination", "scope", "roles", "creationTime", "lastUpdated"} {
		if value, ok := r.Document[member]; ok {
			metadata[member] = value
		}
	}
	framework := amMap(r.Document["framework"])
	frameworkMetadata := map[string]any{}
	for _, member := range []string{"name", "description", "complianceType"} {
		if value, ok := framework[member]; ok {
			frameworkMetadata[member] = value
		}
	}
	sets := []any{}
	for _, item := range amList(framework["controlSets"]) {
		set := amMap(item)
		controls, manual, system := []any{}, 0, 0
		for _, entry := range amList(set["controls"]) {
			control := amMap(entry)
			n := counts[key{amText(set["id"]), amText(control["id"])}]
			manual, system = manual+n.total-n.collected, system+n.collected
			controls = append(controls, map[string]any{"id": control["id"], "name": control["name"], "status": control["status"], "comments": []any{},
				"evidenceCount": n.total, "assessmentReportEvidenceCount": n.selected})
		}
		sets = append(sets, map[string]any{"id": set["id"], "status": set["status"], "controls": controls, "delegations": []any{},
			"systemEvidenceCount": system, "manualEvidenceCount": manual})
	}
	return map[string]any{"arn": r.ARN, "awsAccount": map[string]any{"id": q.e.cfg.Account}, "metadata": metadata, "tags": r.Tags,
		"framework": map[string]any{"id": framework["id"], "arn": framework["arn"], "metadata": frameworkMetadata, "controlSets": sets}}, nil
}

func amCreateAssessment(q *request) (map[string]any, error) {
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	r := row{Service: amModel, Region: q.region, Kind: "assessment", ID: id, ARN: q.amARN("assessment", id), Tags: map[string]string{},
		Document: map[string]any{"name": q.input["name"], "status": "ACTIVE", "assessmentReportsDestination": q.input["assessmentReportsDestination"],
			"scope": amScope(q.input["scope"]), "roles": q.input["roles"], "creationTime": now, "lastUpdated": now}}
	if value, ok := q.input["description"]; ok {
		r.Document["description"] = value
	}
	for key, value := range amMap(q.input["tags"]) {
		r.Tags[key] = amText(value)
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(r.Tags) > 0 {
		if err := q.authorizeAction("auditmanager:TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	var view map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		source, err := amRow(tx, q.region, "assessmentFramework", amText(q.input["frameworkId"]))
		if err != nil {
			return err
		}
		assessments, err := list(tx, amModel, q.region, "assessment", "")
		if err != nil {
			return err
		}
		active := 0
		for _, other := range assessments {
			if other.Document["status"] == "ACTIVE" {
				active++
			}
		}
		if active >= amAssessmentQuota {
			return amQuota("The Region already has %d active assessments, the default quota.", amAssessmentQuota)
		}
		framework := map[string]any{"id": source.ID, "arn": source.ARN}
		for _, member := range []string{"name", "description", "complianceType"} {
			if value, ok := source.Document[member]; ok {
				framework[member] = value
			}
		}
		if value, ok := source.Document["complianceType"]; ok {
			r.Document["complianceType"] = value
		}
		sets := []any{}
		for _, item := range amList(source.Document["controlSets"]) {
			set := amMap(item)
			controls := []any{}
			for _, member := range amList(set["controls"]) {
				control, err := amRow(tx, q.region, "control", amText(member))
				if err != nil {
					return err
				}
				controls = append(controls, map[string]any{"id": control.ID, "name": control.Document["name"], "status": "UNDER_REVIEW"})
			}
			sets = append(sets, map[string]any{"id": set["name"], "status": "ACTIVE", "controls": controls})
		}
		framework["controlSets"] = sets
		r.Document["framework"] = framework
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		view, err = q.amAssessmentView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"assessment": view})
}

func amGetAssessment(q *request) (map[string]any, error) {
	id := amText(q.input["assessmentId"])
	if err := q.authorize(q.amARN("assessment", id)); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.amRead(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessment", id)
		if err != nil {
			return err
		}
		view, err = q.amAssessmentView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"assessment": view})
}

func amListAssessments(q *request) (map[string]any, error) {
	status := amText(q.input["status"])
	limit, after, err := q.amPage(status)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, amModel, q.region, "assessment", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{}
	var last int64
	for _, r := range rows {
		if r.Seq <= after || status != "" && r.Document["status"] != status {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = q.amNext(status, last)
			break
		}
		last = r.Seq
		item := map[string]any{"id": r.ID, "delegations": []any{}}
		for _, member := range []string{"name", "complianceType", "status", "roles", "creationTime", "lastUpdated"} {
			if value, ok := r.Document[member]; ok {
				item[member] = value
			}
		}
		items = append(items, item)
	}
	out["assessmentMetadata"] = items
	return q.amAnswer(out)
}

// amChangeAssessment runs one write on a stored assessment in a transaction
// and answers with the assessment as stored.
func (q *request) amChangeAssessment(change func(r *row) error) (map[string]any, error) {
	id := amText(q.input["assessmentId"])
	if err := q.authorize(q.amARN("assessment", id)); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessment", id)
		if err != nil {
			return err
		}
		if err := change(&r); err != nil {
			return err
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		view, err = q.amAssessmentView(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"assessment": view})
}

func amUpdateAssessment(q *request) (map[string]any, error) {
	return q.amChangeAssessment(func(r *row) error {
		if r.Document["status"] != "ACTIVE" {
			return invalid("An inactive assessment is read-only and can't be edited.")
		}
		r.Document["scope"] = amScope(q.input["scope"])
		for input, stored := range map[string]string{"assessmentName": "name", "assessmentDescription": "description", "assessmentReportsDestination": "assessmentReportsDestination", "roles": "roles"} {
			if value, ok := q.input[input]; ok {
				r.Document[stored] = value
			}
		}
		r.Document["lastUpdated"] = q.now().Format(time.RFC3339Nano)
		return nil
	})
}

// amUpdateAssessmentStatus applies the documented change to inactive: it is
// irreversible, every control set becomes REVIEWED and every control that is
// UNDER_REVIEW becomes REVIEWED.
func amUpdateAssessmentStatus(q *request) (map[string]any, error) {
	return q.amChangeAssessment(func(r *row) error {
		status := amText(q.input["status"])
		if r.Document["status"] == status {
			return nil
		}
		if status == "ACTIVE" {
			return invalid("Changing an assessment to inactive is irreversible; it can't become active again.")
		}
		r.Document["status"] = status
		for _, item := range amList(amMap(r.Document["framework"])["controlSets"]) {
			set := amMap(item)
			set["status"] = "REVIEWED"
			for _, entry := range amList(set["controls"]) {
				if control := amMap(entry); control["status"] == "UNDER_REVIEW" {
					control["status"] = "REVIEWED"
				}
			}
		}
		r.Document["lastUpdated"] = q.now().Format(time.RFC3339Nano)
		return nil
	})
}

func amDeleteAssessment(q *request) (map[string]any, error) {
	id := amText(q.input["assessmentId"])
	if err := q.authorize(q.amARN("assessment", id)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessment", id)
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}
