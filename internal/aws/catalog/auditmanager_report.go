package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// amReportFormat names the simulator's own report rendering. AWS produces a
// ZIP archive with a PDF summary, evidence PDFs and a signed digest.txt.
const amReportFormat = "TenkaCloudSimulator Audit Manager assessment report, JSON version 1"

type amReport struct {
	seq, created                                                        int64
	id, assessmentID, assessmentName, name, description, author, status string
}

const amReportColumns = "seq, id, assessment_id, assessment_name, name, description, author, status, created_ms"

func amScanReport(s scanner) (amReport, error) {
	var r amReport
	err := s.Scan(&r.seq, &r.id, &r.assessmentID, &r.assessmentName, &r.name, &r.description, &r.author, &r.status, &r.created)
	return r, err
}

func (r amReport) view(account string) map[string]any {
	view := map[string]any{"id": r.id, "name": r.name, "awsAccountId": account, "assessmentId": r.assessmentID, "assessmentName": r.assessmentName,
		"author": r.author, "status": r.status, "creationTime": amStamp(r.created)}
	if r.description != "" {
		view["description"] = r.description
	}
	return view
}

// amDestination resolves the S3 bucket and key prefix of an assessment's
// report destination.
func amDestination(r row) (uri, bucket, prefix string) {
	uri = amText(amMap(r.Document["assessmentReportsDestination"])["destination"])
	if len(uri) < len("s3://") {
		return uri, "", ""
	}
	bucket, prefix, _ = amS3(uri)
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		prefix += "/"
	}
	return uri, bucket, prefix
}

// amReportDocument renders the evidence selected for the assessment report
// with the sections the "Assessment reports" page of the user guide names.
func (q *request) amReportDocument(tx *sql.Tx, r row, report amReport) ([]byte, error) {
	rows, err := tx.QueryContext(q.ctx, `SELECT f.control_set, f.control, f.control_name, f.day, `+amEvidenceColumns+`
		FROM aws_auditmanager_evidence e JOIN aws_auditmanager_folders f ON f.id=e.folder
		WHERE f.assessment=? AND e.selected=1 ORDER BY f.control_set, f.control, f.seq, e.seq`, r.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sets []map[string]any
	var set, control, folder map[string]any
	selected, controls := 0, 0
	for rows.Next() {
		var setName, controlID, controlName, day string
		var item amEvidence
		if err := rows.Scan(append([]any{&setName, &controlID, &controlName, &day}, item.columns()...)...); err != nil {
			return nil, err
		}
		if set == nil || set["name"] != setName {
			set = map[string]any{"name": setName, "controls": []any{}}
			sets, control = append(sets, set), nil
		}
		if control == nil || control["id"] != controlID {
			control = map[string]any{"id": controlID, "name": controlName, "controlSet": setName, "assessmentReportSelection": 0, "evidenceFolders": []any{}}
			set["controls"], folder = append(set["controls"].([]any), control), nil
			controls++
		}
		if folder == nil || folder["id"] != item.folder {
			folder = map[string]any{"id": item.folder, "name": day, "evidence": []any{}}
			control["evidenceFolders"] = append(control["evidenceFolders"].([]any), folder)
		}
		evidence, event, err := item.describe(q.e.cfg.Account)
		if err != nil {
			return nil, err
		}
		evidence["complianceCheck"] = "Inconclusive"
		switch {
		case event != nil:
			evidence["cloudTrailEvent"] = event
		case item.kind == "s3":
			evidence["s3ResourcePath"] = item.value
		default:
			evidence["textResponse"] = item.value
		}
		folder["evidence"] = append(folder["evidence"].([]any), evidence)
		control["assessmentReportSelection"] = control["assessmentReportSelection"].(int) + 1
		selected++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if selected == 0 {
		return nil, invalid("Add at least one piece of evidence to the assessment report before generating it.")
	}
	for _, set := range sets {
		for _, item := range set["controls"].([]any) {
			// The control summary comes from the custom control as it is now, when it still exists.
			control := item.(map[string]any)
			live, err := findBy(tx, amModel, q.region, "control", "", amText(control["id"]), "id")
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, member := range []string{"description", "testingInformation", "actionPlanTitle", "actionPlanInstructions"} {
				if value, ok := live.Document[member]; ok {
					control[member] = value
				}
			}
		}
	}
	framework := amMap(r.Document["framework"])
	return json.MarshalIndent(map[string]any{
		"format": amReportFormat,
		"notice": "Rendered locally by the simulator from the evidence selected for the assessment report. It is not the signed PDF and ZIP archive that AWS Audit Manager produces and has no digest.txt.",
		"report": map[string]any{"id": report.id, "name": report.name, "description": report.description, "generatedAt": amStamp(report.created), "generatedBy": report.author,
			"awsAccountId": q.e.cfg.Account, "totalControlsIncluded": controls, "assessmentReportSelection": selected},
		"assessment": map[string]any{"id": r.ID, "name": r.Document["name"], "status": r.Document["status"], "region": q.region,
			"awsAccountsInScope": amMap(r.Document["scope"])["awsAccounts"], "frameworkName": framework["name"], "auditOwners": r.Document["roles"], "lastUpdated": r.Document["lastUpdated"]},
		"controlSets": sets,
	}, "", " ")
}

func amCreateReport(q *request) (map[string]any, error) {
	assessmentID := amText(q.input["assessmentId"])
	if _, ok := q.input["queryStatement"]; ok {
		return nil, invalid("queryStatement needs evidence finder to be ENABLED; the simulator has no evidence finder.")
	}
	if err := q.authorize(q.amARN("assessment", assessmentID)); err != nil {
		return nil, err
	}
	observed, err := amRow(q.e.store.db, q.region, "assessment", assessmentID)
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	report := amReport{id: id, assessmentID: assessmentID, name: amText(q.input["name"]), description: amText(q.input["description"]), author: q.principal, status: "COMPLETE", created: q.now().UnixMilli()}
	destination, bucket, prefix := amDestination(observed)
	key := prefix + "auditmanager/" + assessmentID + "/" + report.name + "-" + id + ".json"
	if bucket != "" {
		// The report is published with the caller's own Amazon S3 write permission.
		if err := q.authorizeAction("s3:PutObject", "arn:aws:s3:::"+bucket+"/"+key); err != nil {
			return nil, err
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessment", assessmentID)
		if err != nil {
			return err
		}
		if current, _, _ := amDestination(r); current != destination {
			return invalid("The assessment report destination changed while the report was being generated; try again.")
		}
		report.assessmentName = amText(r.Document["name"])
		document, err := q.amReportDocument(tx, r, report)
		if err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_auditmanager_reports WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= amReportRows {
			return invalid("The simulator keeps at most %d assessment report records per Region; delete one first.", amReportRows)
		}
		// A refused publication leaves the bucket as it was and records a FAILED report.
		if _, err := tx.ExecContext(q.ctx, "SAVEPOINT auditmanager_report"); err != nil {
			return err
		}
		err = &ObjectRefusal{Message: "The assessment has no usable S3 report destination."}
		if write := q.e.cfg.AuditManagerS3.Write; write != nil && bucket != "" {
			err = write(q.ctx, tx, q.region, bucket, key, document)
		}
		var refused *ObjectRefusal
		if errors.As(err, &refused) {
			report.status, bucket, key = "FAILED", "", ""
			if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO auditmanager_report"); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "RELEASE auditmanager_report"); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_auditmanager_reports(id, region, assessment, assessment_id, assessment_name, name, description, author, status, created_ms, bucket, object_key)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, report.id, q.region, r.ARN, r.ID, report.assessmentName, report.name, report.description, report.author, report.status, report.created, bucket, key))
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"assessmentReport": report.view(q.e.cfg.Account)})
}

// amListReports lists the report records of the Region, newest first: the
// AWS SDK code example "Create an assessment report" reads a new report as
// the first item of ListAssessmentReports.
func amListReports(q *request) (map[string]any, error) {
	limit, after, err := q.amPage("")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	bound := "seq>?"
	if after > 0 {
		bound = "seq<?"
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+amReportColumns+" FROM aws_auditmanager_reports WHERE region=? AND "+bound+" ORDER BY seq DESC LIMIT ?", q.region, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		report, err := amScanReport(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			out["nextToken"] = q.amNext("", last)
			break
		}
		last = report.seq
		items = append(items, report.view(q.e.cfg.Account))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["assessmentReports"] = items
	return q.amAnswer(out)
}

// amDeleteReport deletes the report record. The object in Amazon S3 stays:
// this is the path the DeleteAssessmentReport documentation describes for a
// report that Audit Manager cannot delete from the bucket.
func amDeleteReport(q *request) (map[string]any, error) {
	assessmentID, id := amText(q.input["assessmentId"]), amText(q.input["assessmentReportId"])
	arn := q.amARN("assessment", assessmentID)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := amRow(tx, q.region, "assessment", assessmentID); err != nil {
			return err
		}
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_auditmanager_reports WHERE id=? AND assessment=?", id, arn)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return amMissing("assessmentReport", id)
		}
		return nil
	})
}
