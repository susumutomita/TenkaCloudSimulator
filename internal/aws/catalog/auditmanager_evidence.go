package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// amManualObjectBytes is the documented maximum size of one manual evidence file.
const amManualObjectBytes = 100 << 20

// amS3 splits an S3 URI of the official S3Url form into bucket and key.
func amS3(uri string) (bucket, key string, ok bool) {
	bucket, key, _ = strings.Cut(uri[len("s3://"):], "/")
	return bucket, key, bucket != ""
}

func (q *request) amControlSetARN(assessment, set string) string {
	return q.amARN("assessment", assessment) + "/controlSet/" + set
}

type amFolder struct {
	seq, created                                    int64
	id, assessment, set, control, name, day, author string
	total, collected, selected                      int
}

const amFolderColumns = `f.seq, f.id, f.assessment, f.control_set, f.control, f.control_name, f.day, f.created_ms, f.author,
 (SELECT count(*) FROM aws_auditmanager_evidence e WHERE e.folder=f.id),
 (SELECT count(e.event) FROM aws_auditmanager_evidence e WHERE e.folder=f.id),
 (SELECT COALESCE(sum(e.selected),0) FROM aws_auditmanager_evidence e WHERE e.folder=f.id)`

func amScanFolder(s scanner) (amFolder, error) {
	var f amFolder
	err := s.Scan(&f.seq, &f.id, &f.assessment, &f.set, &f.control, &f.name, &f.day, &f.created, &f.author, &f.total, &f.collected, &f.selected)
	return f, err
}

// view lists the members the simulator can state for a folder. Collected
// evidence is always user activity; no other automated type is collected.
func (f amFolder) view(assessmentID string) map[string]any {
	view := map[string]any{"id": f.id, "name": f.day, "date": amStamp(f.created), "assessmentId": assessmentID, "controlSetId": f.set,
		"controlId": f.control, "controlName": f.name, "totalEvidence": f.total, "assessmentReportSelectionCount": f.selected,
		"evidenceByTypeManualCount": f.total - f.collected, "evidenceByTypeConfigurationDataCount": 0, "evidenceByTypeComplianceCheckCount": 0,
		"evidenceByTypeComplianceCheckIssuesCount": 0, "evidenceByTypeUserActivityCount": f.collected}
	if f.author != "" {
		view["author"] = f.author
	}
	return view
}

// amFindFolder resolves a folder of one assessment by the folder's own ID.
func amFindFolder(db querier, assessment, id string) (amFolder, error) {
	f, err := amScanFolder(db.QueryRow("SELECT "+amFolderColumns+" FROM aws_auditmanager_folders f WHERE f.id=? AND f.assessment=?", id, assessment))
	if errors.Is(err, sql.ErrNoRows) {
		return f, amMissing("evidenceFolder", id)
	}
	return f, err
}

// amSetControl finds a control of a control set in a stored assessment.
func amSetControl(r row, set, control string) (map[string]any, error) {
	for _, item := range amList(amMap(r.Document["framework"])["controlSets"]) {
		if candidate := amMap(item); candidate["id"] == set {
			for _, entry := range amList(candidate["controls"]) {
				if found := amMap(entry); found["id"] == control {
					return found, nil
				}
			}
			return nil, amMissing("control", control)
		}
	}
	return nil, amMissing("controlSet", set)
}

type amManual struct{ kind, value, bucket, key string }

func amImportEvidence(q *request) (map[string]any, error) {
	assessmentID, set, control := amText(q.input["assessmentId"]), amText(q.input["controlSetId"]), amText(q.input["controlId"])
	var items []amManual
	for _, entry := range amList(q.input["manualEvidence"]) {
		evidence := amMap(entry)
		if len(evidence) != 1 {
			return nil, invalid("manualEvidence can be only one of the following: evidenceFileName, s3ResourcePath, or textResponse.")
		}
		if text, ok := evidence["textResponse"].(string); ok {
			items = append(items, amManual{kind: "text", value: text})
			continue
		}
		uri, ok := evidence["s3ResourcePath"].(string)
		if !ok {
			return nil, invalid("evidenceFileName is not supported by the simulator: GetEvidenceFileUploadUrl is not implemented because presigned URLs are not served.")
		}
		bucket, key, ok := amS3(uri)
		if !ok || key == "" {
			return nil, invalid("s3ResourcePath %s must name an object as s3://bucket/key.", uri)
		}
		items = append(items, amManual{kind: "s3", value: uri, bucket: bucket, key: key})
	}
	if err := q.authorize(q.amControlSetARN(assessmentID, set)); err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.kind == "s3" {
			// The object is read with the caller's own Amazon S3 permission.
			if err := q.authorizeAction("s3:GetObject", "arn:aws:s3:::"+item.bucket+"/"+item.key); err != nil {
				return nil, err
			}
		}
	}
	now := q.now()
	day := now.Format("2006-01-02")
	arn := q.amARN("assessment", assessmentID)
	err := q.commit(func(tx *sql.Tx) error {
		r, err := amRow(tx, q.region, "assessment", assessmentID)
		if err != nil {
			return err
		}
		if r.Document["status"] != "ACTIVE" {
			return invalid("An inactive assessment is read-only; manual evidence can't be uploaded to it.")
		}
		found, err := amSetControl(r, set, control)
		if err != nil {
			return err
		}
		var today int
		if err := tx.QueryRowContext(q.ctx, `SELECT count(*) FROM aws_auditmanager_evidence e JOIN aws_auditmanager_folders f ON f.id=e.folder
			WHERE f.assessment=? AND f.control_set=? AND f.control=? AND f.day=? AND e.event IS NULL`, arn, set, control, day).Scan(&today); err != nil {
			return err
		}
		if today+len(items) > amDailyEvidence {
			return invalid("A control accepts %d manual evidence uploads each day; %d were already uploaded on %s (UTC).", amDailyEvidence, today, day)
		}
		for _, item := range items {
			if item.kind != "s3" {
				continue
			}
			if q.e.cfg.AuditManagerS3.Read == nil {
				return invalid("The S3 object %s is not available: no local Amazon S3 is connected.", item.value)
			}
			if _, err := q.e.cfg.AuditManagerS3.Read(q.ctx, tx, q.region, item.bucket, item.key, amManualObjectBytes); errors.Is(err, sql.ErrNoRows) {
				return invalid("The S3 object %s does not exist in this Region.", item.value)
			} else if err != nil {
				return err
			}
		}
		folder, err := q.amFolder(tx, amTarget{arn, set, control, amText(found["name"])}, now, q.principal)
		if err != nil {
			return err
		}
		for _, item := range items {
			id, err := newID("uuid", "")
			if err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_auditmanager_evidence(id, folder, time_ms, kind, value, selected) VALUES(?,?,?,?,?,0)", id, folder, now.UnixMilli(), item.kind, item.value)); err != nil {
				return err
			}
		}
		used, err := q.amStoredBytes(tx, false)
		if err != nil {
			return err
		}
		if used > amEvidenceBytes {
			return invalid("The simulator stores at most 16 MiB of manual evidence text and S3 URIs per team.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"errors": []any{}})
}

// amListFolders pages the folders of an assessment, optionally of one control.
func (q *request) amListFolders(arn, assessmentID, scope, filter string, args ...any) (map[string]any, error) {
	limit, after, err := q.amPage(scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+amFolderColumns+" FROM aws_auditmanager_folders f WHERE f.assessment=? AND f.seq>?"+filter+" ORDER BY f.seq LIMIT ?",
		append(append([]any{arn, after}, args...), limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		f, err := amScanFolder(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			out["nextToken"] = q.amNext(scope, last)
			break
		}
		last = f.seq
		items = append(items, f.view(assessmentID))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["evidenceFolders"] = items
	return q.amAnswer(out)
}

func amFoldersByAssessment(q *request) (map[string]any, error) {
	id := amText(q.input["assessmentId"])
	if err := q.authorize(q.amARN("assessment", id)); err != nil {
		return nil, err
	}
	r, err := amRow(q.e.store.db, q.region, "assessment", id)
	if err != nil {
		return nil, err
	}
	return q.amListFolders(r.ARN, id, id, "")
}

func amFoldersByControl(q *request) (map[string]any, error) {
	id, set, control := amText(q.input["assessmentId"]), amText(q.input["controlSetId"]), amText(q.input["controlId"])
	if err := q.authorize(q.amControlSetARN(id, set)); err != nil {
		return nil, err
	}
	r, err := amRow(q.e.store.db, q.region, "assessment", id)
	if err != nil {
		return nil, err
	}
	if _, err := amSetControl(r, set, control); err != nil {
		return nil, err
	}
	return q.amListFolders(r.ARN, id, fingerprint(map[string]any{"assessment": id, "set": set, "control": control}), " AND f.control_set=? AND f.control=?", set, control)
}

// amAuthorizedFolder authorizes the control set the request names and, when
// the folder belongs to another control set of the assessment, that one too:
// the AWS SDK code example "Create an assessment report" passes a folder ID
// as controlSetId, so the member does not have to name the folder's own set.
func (q *request) amAuthorizedFolder() (amFolder, error) {
	id, set := amText(q.input["assessmentId"]), amText(q.input["controlSetId"])
	if err := q.authorize(q.amControlSetARN(id, set)); err != nil {
		return amFolder{}, err
	}
	f, err := amFindFolder(q.e.store.db, q.amARN("assessment", id), amText(q.input["evidenceFolderId"]))
	if err != nil {
		return f, err
	}
	if f.set != set {
		if err := q.authorize(q.amControlSetARN(id, f.set)); err != nil {
			return f, err
		}
	}
	return f, nil
}

func amGetFolder(q *request) (map[string]any, error) {
	f, err := q.amAuthorizedFolder()
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"evidenceFolder": f.view(amText(q.input["assessmentId"]))})
}

// amEvidence is one stored piece of evidence. event is the ID of the CloudTrail
// event it was collected from, whose record is the value; manual evidence has none.
type amEvidence struct {
	seq, at                 int64
	id, folder, kind, value string
	selected                bool
	event                   sql.NullString
}

const amEvidenceColumns = "e.seq, e.id, e.folder, e.time_ms, e.kind, e.value, e.selected, e.event"

func (e *amEvidence) columns() []any {
	return []any{&e.seq, &e.id, &e.folder, &e.at, &e.kind, &e.value, &e.selected, &e.event}
}

// describe returns the members GetEvidence and the assessment report share,
// and the event of collected evidence.
func (e *amEvidence) describe(account string) (members, event map[string]any, err error) {
	members = map[string]any{"id": e.id, "time": amStamp(e.at), "awsAccountId": account, "dataSource": "Manual", "evidenceByType": "Manual"}
	if !e.event.Valid {
		return members, nil, nil
	}
	if err := json.Unmarshal([]byte(e.value), &event); err != nil {
		return nil, nil, err
	}
	members["dataSource"], members["evidenceByType"] = "AWS CloudTrail", "User activity"
	members["eventSource"], members["eventName"] = event["eventSource"], event["eventName"]
	return members, event, nil
}

// Bounds of Resource.value and of an evidence attribute value in the model.
const amResourceValue, amAttributeValue = 2048, 200

// amEvidenceView is one piece of evidence. AWS does not document where
// GetEvidence returns the text or the S3 URI of manual evidence or the source
// event of user activity; the simulator returns it as the value of the one
// included resource, and the members that identify an event as attributes.
func (q *request) amEvidenceView(s scanner) (int64, map[string]any, error) {
	var e amEvidence
	if err := s.Scan(e.columns()...); err != nil {
		return 0, nil, err
	}
	view, event, err := e.describe(q.e.cfg.Account)
	if err != nil {
		return 0, nil, err
	}
	view["evidenceFolderId"], view["evidenceAwsAccountId"], view["assessmentReportSelection"] = e.folder, q.e.cfg.Account, "No"
	if e.selected {
		view["assessmentReportSelection"] = "Yes"
	}
	resource := map[string]any{"value": e.value}
	if e.kind == "s3" {
		bucket, key, _ := amS3(e.value)
		resource["arn"] = "arn:aws:s3:::" + bucket + "/" + key
	}
	view["resourcesIncluded"] = []any{resource}
	if event != nil {
		if len(e.value) > amResourceValue {
			view["resourcesIncluded"] = []any{}
		}
		attributes := map[string]any{"userName": amMap(event["userIdentity"])["userName"]}
		for _, name := range []string{"eventID", "eventTime", "awsRegion", "sourceIPAddress", "requestID", "errorCode"} {
			attributes[name] = event[name]
		}
		for name, value := range attributes {
			if text := amText(value); text == "" || len(text) > amAttributeValue {
				delete(attributes, name)
			}
		}
		view["attributes"] = attributes
	}
	return e.seq, view, nil
}

func amEvidenceByFolder(q *request) (map[string]any, error) {
	f, err := q.amAuthorizedFolder()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.amPage(f.id)
	if err != nil {
		return nil, err
	}
	// The join keeps the read in one query: a folder deleted with its
	// assessment after authorization simply has no evidence left.
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+amEvidenceColumns+" FROM aws_auditmanager_evidence e WHERE e.folder=? AND e.seq>? ORDER BY e.seq LIMIT ?", f.id, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		seq, view, err := q.amEvidenceView(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			out["nextToken"] = q.amNext(f.id, last)
			break
		}
		last = seq
		items = append(items, view)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["evidence"] = items
	return q.amAnswer(out)
}

func amGetEvidence(q *request) (map[string]any, error) {
	f, err := q.amAuthorizedFolder()
	if err != nil {
		return nil, err
	}
	id := amText(q.input["evidenceId"])
	_, view, err := q.amEvidenceView(q.e.store.db.QueryRowContext(q.ctx, "SELECT "+amEvidenceColumns+" FROM aws_auditmanager_evidence e WHERE e.id=? AND e.folder=?", id, f.id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, amMissing("evidence", id)
	}
	if err != nil {
		return nil, err
	}
	return q.amAnswer(map[string]any{"evidence": view})
}

// amSelect adds evidence to, or removes it from, the assessment report
// selection: a whole folder, or the listed evidence of one folder.
func amSelect(selected int, listed bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		assessmentID, folder := amText(q.input["assessmentId"]), amText(q.input["evidenceFolderId"])
		arn := q.amARN("assessment", assessmentID)
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		ids := amList(q.input["evidenceIds"])
		err := q.commit(func(tx *sql.Tx) error {
			if _, err := amRow(tx, q.region, "assessment", assessmentID); err != nil {
				return err
			}
			if _, err := amFindFolder(tx, arn, folder); err != nil {
				return err
			}
			if !listed {
				_, err := tx.ExecContext(q.ctx, "UPDATE aws_auditmanager_evidence SET selected=? WHERE folder=?", selected, folder)
				return err
			}
			for _, id := range ids {
				result, err := tx.ExecContext(q.ctx, "UPDATE aws_auditmanager_evidence SET selected=? WHERE id=? AND folder=?", selected, amText(id), folder)
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					if err != nil {
						return err
					}
					return amMissing("evidence", amText(id))
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !listed {
			return map[string]any{}, nil
		}
		return q.amAnswer(map[string]any{"evidenceIds": ids, "errors": []any{}})
	}
}
