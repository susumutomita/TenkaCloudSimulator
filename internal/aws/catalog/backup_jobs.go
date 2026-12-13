package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// On-demand backup and restore of Amazon Timestream for LiveAnalytics
// tables. A backup copies the records the table holds at the engine clock
// into the recovery point; a restore writes them into a new table. Both run
// to completion inside the request transaction.

const bkDefaultStartWindowMinutes = 480 // StartBackupJob: "the default is 8 hours".

type bkTableTarget struct{ region, account, database, table string }

func bkTimestreamTarget(arn string) (bkTableTarget, bool) {
	m := bkTimestreamRN.FindStringSubmatch(arn)
	if m == nil {
		return bkTableTarget{}, false
	}
	return bkTableTarget{m[1], m[2], m[3], m[4]}, true
}

func (q *request) startBackupJob() (map[string]any, error) {
	if _, ok := q.input["LogicallyAirGappedBackupVaultArn"]; ok {
		return nil, bkInvalidValue("Logically air-gapped backup vaults are not supported by the simulator.")
	}
	if options, _ := q.input["BackupOptions"].(map[string]any); len(options) > 0 {
		return nil, bkInvalidValue("BackupOptions do not apply to Timestream backups.")
	}
	if q.input["Index"] == "ENABLED" {
		return nil, bkInvalidValue("Backup indexes are not supported for Timestream recovery points.")
	}
	vault, _ := q.input["BackupVaultName"].(string)
	resource, _ := q.input["ResourceArn"].(string)
	target, ok := bkTimestreamTarget(resource)
	if !ok {
		return nil, bkInvalidValue("The simulator backs up Amazon Timestream for LiveAnalytics tables only; %s is not one.", resource)
	}
	if target.region != q.region || target.account != q.e.cfg.Account {
		return nil, bkInvalidValue("ResourceArn must name a table of this account in Region %s.", q.region)
	}
	role, _ := q.input["IamRoleArn"].(string)
	if !bkRoleARN.MatchString(role) {
		return nil, bkInvalidValue("IamRoleArn must be an IAM role ARN.")
	}
	startWindow := int64(bkDefaultStartWindowMinutes)
	if n, ok := bkInt(q.input["StartWindowMinutes"]); ok {
		if n < bkMinStartWindowMinutes || n > bkMaxWindowMinutes {
			return nil, bkInvalidValue("StartWindowMinutes is 60 to 52,560,000 minutes.")
		}
		startWindow = n
	}
	if n, ok := bkInt(q.input["CompleteWindowMinutes"]); ok {
		if n < 0 || n > bkMaxWindowMinutes {
			return nil, bkInvalidValue("CompleteWindowMinutes is at most 52,560,000 minutes.")
		}
	}
	lifecycle, err := bkLifecycle(q.input["Lifecycle"])
	if err != nil {
		return nil, err
	}
	tags := bkTags(q.input["RecoveryPointTags"])
	if err := bkCheckTags("RecoveryPointTags", tags, maxTagsPerResource); err != nil {
		return nil, err
	}
	if err := q.authorize(q.bkVaultARN(vault)); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	jobID, err := bkUpperID()
	if err != nil {
		return nil, err
	}
	pointID, err := bkUpperID()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		saved, token, err := q.bkToken(tx, "IdempotencyToken")
		if err != nil || saved != nil {
			out = saved
			return err
		}
		v, err := q.bkVault(tx, vault)
		if err != nil {
			return err
		}
		table, err := findARN(tx, "timestream-write", resource)
		if errors.Is(err, sql.ErrNoRows) {
			return bkNotFound("Timestream table %s does not exist.", resource)
		}
		if err != nil {
			return err
		}
		if err := q.bkJobBudget(tx); err != nil {
			return err
		}
		live, err := q.bkLivePoints(tx, "")
		if err != nil {
			return err
		}
		if len(live) >= bkRecoveryPointsPerRegion {
			return bkLimit("The simulator keeps at most %d recovery points per Region.", bkRecoveryPointsPerRegion)
		}
		window, err := memoryWindow(table)
		if err != nil {
			return err
		}
		now := q.now()
		records, err := tx.QueryContext(q.ctx, "SELECT stamp,dims,measure,kind,value,version FROM aws_timestream_records WHERE table_seq=? AND expires>? AND stamp>? ORDER BY stamp,dims,measure",
			table.Seq, now.UnixNano(), now.UnixNano()-window)
		if err != nil {
			return err
		}
		var copied []timeRecord
		for records.Next() {
			var r timeRecord
			if err := records.Scan(&r.stamp, &r.dims, &r.measure, &r.kind, &r.value, &r.version); err != nil {
				records.Close()
				return err
			}
			copied = append(copied, r)
		}
		records.Close()
		if err := records.Err(); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_backup_rp_records").Scan(&held); err != nil {
			return err
		}
		if held+len(copied) > bkRecordRowsPerTeam {
			return bkLimit("The simulator keeps at most %d backed-up records per team.", bkRecordRowsPerTeam)
		}
		size := int64(0)
		for _, r := range copied {
			size += int64(len(r.dims)+len(r.measure)+len(r.value)) + 16
		}
		arn := q.bkARN("recovery-point", pointID)
		retention, _ := table.Document["RetentionProperties"].(map[string]any)
		source := map[string]any{"DatabaseName": target.database, "TableName": target.table, "Tags": table.Tags,
			"MemoryStoreRetentionPeriodInHours": retention["MemoryStoreRetentionPeriodInHours"], "MagneticStoreRetentionPeriodInDays": retention["MagneticStoreRetentionPeriodInDays"]}
		for _, key := range []string{"MagneticStoreWriteProperties", "Schema"} {
			if value, ok := table.Document[key].(map[string]any); ok {
				source[key] = value
			}
		}
		stamp := now.Format(time.RFC3339Nano)
		doc := map[string]any{"ResourceArn": resource, "ResourceType": bkTimestreamType, "ResourceName": target.table, "IamRoleArn": role,
			"CreationDate": stamp, "InitiationDate": stamp, "CompletionDate": stamp, "BackupSizeInBytes": size, "BackupJobId": jobID, "Source": source}
		if lifecycle != nil {
			doc["Lifecycle"] = lifecycle
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		point := row{Service: "backup", Region: q.region, Kind: "recoveryPoint", Parent: v.Name, ID: pointID, Name: pointID, ARN: arn, Document: doc, Tags: tags, Seq: seq}
		if err := insertRow(tx, point); err != nil {
			return err
		}
		for _, r := range copied {
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_rp_records(rp_arn,stamp,dims,measure,kind,value,version) VALUES(?,?,?,?,?,?,?)",
				arn, r.stamp, r.dims, r.measure, r.kind, r.value, r.version)); err != nil {
				return err
			}
		}
		job := map[string]any{"AccountId": q.e.cfg.Account, "BackupJobId": jobID, "BackupVaultName": v.Name, "BackupVaultArn": v.ARN, "VaultType": "BACKUP_VAULT",
			"RecoveryPointArn": arn, "ResourceArn": resource, "ResourceType": bkTimestreamType, "ResourceName": target.table, "IamRoleArn": role,
			"CreationDate": stamp, "InitiationDate": stamp, "CompletionDate": stamp, "State": "COMPLETED", "PercentDone": "100.0", "BackupSizeInBytes": size,
			"StartBy": now.Add(time.Duration(startWindow) * time.Minute).Format(time.RFC3339Nano), "IsParent": false}
		if lifecycle != nil {
			job["RecoveryPointLifecycle"] = lifecycle
		}
		raw, err := json.Marshal(job)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_jobs(id,region,job,vault,resource_arn,resource_type,state,created_ms,completed_ms) VALUES(?,?,?,?,?,?,?,?,?)",
			jobID, q.region, string(raw), v.Name, resource, bkTimestreamType, "COMPLETED", now.UnixMilli(), now.UnixMilli())); err != nil {
			return err
		}
		out = map[string]any{"BackupJobId": jobID, "RecoveryPointArn": arn, "CreationDate": stamp, "IsParent": false}
		return q.bkSaveToken(tx, "IdempotencyToken", token, out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func bkJobDoc(raw string) (map[string]any, error) {
	var job map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&job); err != nil || job == nil {
		return nil, errors.New("stored backup job is corrupt")
	}
	return job, nil
}

func (q *request) describeBackupJob() (map[string]any, error) {
	return q.bkDescribeJob("aws_backup_jobs", "BackupJobId", "Backup job")
}

func (q *request) describeRestoreJob() (map[string]any, error) {
	return q.bkDescribeJob("aws_backup_restore_jobs", "RestoreJobId", "Restore job")
}

func (q *request) bkDescribeJob(table, member, label string) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, _ := q.input[member].(string)
	var raw string
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT job FROM "+table+" WHERE id=? AND region=? AND completed_ms>=?", id, q.region,
		q.now().Add(-bkJobHistoryDays*24*time.Hour).UnixMilli()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bkNotFound("%s %s does not exist.", label, id)
	}
	if err != nil {
		return nil, err
	}
	job, err := bkJobDoc(raw)
	if err != nil {
		return nil, err
	}
	return q.bkProject(job)
}

// bkJobFilter applies the documented By* filters of a job list to one job.
func (q *request) bkJobFilter(job map[string]any, filters map[string]string) bool {
	for member, field := range filters {
		want, ok := q.input[member]
		if !ok {
			continue
		}
		switch member {
		case "ByAccountId":
			if want != q.e.cfg.Account {
				return false
			}
		case "ByParentJobId", "ByRestoreTestingPlanArn":
			// No job of the simulator has a parent job or a restore testing plan.
			return false
		case "ByCreatedBefore", "ByCreatedAfter", "ByCompleteBefore", "ByCompleteAfter":
			at, _ := want.(time.Time)
			got, _ := bkStoredTime(job[field])
			if strings.HasSuffix(member, "Before") && !got.Before(at) || strings.HasSuffix(member, "After") && !got.After(at) {
				return false
			}
		default:
			if job[field] != want {
				return false
			}
		}
	}
	return true
}

func (q *request) bkListJobs(table, member string, filters map[string]string) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.bkRead(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, "SELECT seq, job FROM "+table+" WHERE region=? AND completed_ms>=? ORDER BY seq", q.region,
			q.now().Add(-bkJobHistoryDays*24*time.Hour).UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []bkItem{}
		for rows.Next() {
			var seq int64
			var raw string
			if err := rows.Scan(&seq, &raw); err != nil {
				return err
			}
			job, err := bkJobDoc(raw)
			if err != nil {
				return err
			}
			if q.bkJobFilter(job, filters) {
				items = append(items, bkItem{seq, job})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return q.bkPage(items, member, out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) listBackupJobs() (map[string]any, error) {
	if _, ok := q.input["ByMessageCategory"]; ok {
		return nil, bkInvalidValue("ByMessageCategory is not supported by the simulator.")
	}
	return q.bkListJobs("aws_backup_jobs", "BackupJobs", map[string]string{"ByResourceArn": "ResourceArn", "ByState": "State", "ByBackupVaultName": "BackupVaultName",
		"ByCreatedBefore": "CreationDate", "ByCreatedAfter": "CreationDate", "ByResourceType": "ResourceType", "ByAccountId": "AccountId",
		"ByCompleteBefore": "CompletionDate", "ByCompleteAfter": "CompletionDate", "ByParentJobId": "ParentJobId"})
}

func (q *request) listRestoreJobs() (map[string]any, error) {
	return q.bkListJobs("aws_backup_restore_jobs", "RestoreJobs", map[string]string{"ByAccountId": "AccountId", "ByResourceType": "ResourceType",
		"ByCreatedBefore": "CreationDate", "ByCreatedAfter": "CreationDate", "ByStatus": "Status", "ByCompleteBefore": "CompletionDate",
		"ByCompleteAfter": "CompletionDate", "ByRestoreTestingPlanArn": "", "ByParentJobId": ""})
}

// bkRestorePlan is the validated restore metadata of a Timestream table.
type bkRestorePlan struct {
	database, table       string
	memoryHours, magnetic int64
	writes, schema        map[string]any
}

func bkPositive(metadata map[string]string, key string, fallback any, max int64) (int64, error) {
	text, ok := metadata[key]
	if !ok {
		n, ok := bkInt(fallback)
		if !ok {
			return 0, errors.New("stored recovery point has no " + key)
		}
		return n, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 1 || n > max || strconv.FormatInt(n, 10) != text {
		return 0, bkInvalidValue("Metadata %s is a whole number from 1 to %d.", key, max)
	}
	return n, nil
}

// bkRestoreMetadata validates StartRestoreJob metadata against the keys the
// Backup Developer Guide lists for Timestream. Retention keys that are left
// out take the value the table had when it was backed up.
func bkRestoreMetadata(raw any, source map[string]any) (bkRestorePlan, error) {
	in, _ := raw.(map[string]any)
	metadata := map[string]string{}
	for k, v := range in {
		s, _ := v.(string)
		switch k {
		case "TableName", "DatabaseName", "MemoryStoreRetentionPeriodInHours", "MagneticStoreRetentionPeriodInDays", "EnableMagneticStoreWrites", "MagneticStoreWriteProperties", "aws:backup:request-id":
		default:
			return bkRestorePlan{}, bkInvalidValue("Metadata key %s is not a Timestream restore key.", k)
		}
		metadata[k] = s
	}
	var p bkRestorePlan
	for _, key := range []string{"DatabaseName", "TableName"} {
		if _, ok := metadata[key]; !ok {
			return p, &fault{kind: "validation", code: "MissingParameterValueException", message: "Metadata " + key + " is required to restore a Timestream table."}
		}
	}
	p.database, p.table = metadata["DatabaseName"], metadata["TableName"]
	if !timeIdent.MatchString(p.database) {
		return p, bkInvalidValue("Metadata DatabaseName names a Timestream database.")
	}
	if !timeIdent.MatchString(p.table) || len(p.table) < 2 {
		return p, bkInvalidValue("Metadata TableName consists of 2 to 256 letters, numbers, dashes, periods and underscores.")
	}
	var err error
	if p.memoryHours, err = bkPositive(metadata, "MemoryStoreRetentionPeriodInHours", source["MemoryStoreRetentionPeriodInHours"], 8766); err != nil {
		return p, err
	}
	if p.magnetic, err = bkPositive(metadata, "MagneticStoreRetentionPeriodInDays", source["MagneticStoreRetentionPeriodInDays"], 73000); err != nil {
		return p, err
	}
	if text, ok := metadata["MagneticStoreWriteProperties"]; ok {
		decoder := json.NewDecoder(strings.NewReader(text))
		var rest any
		if err := decoder.Decode(&p.writes); err != nil || p.writes == nil || decoder.Decode(&rest) != io.EOF {
			return p, bkInvalidValue("Metadata MagneticStoreWriteProperties is one JSON object.")
		}
		if err := bkWriteProperties(p.writes); err != nil {
			return p, err
		}
	}
	if text, ok := metadata["EnableMagneticStoreWrites"]; ok {
		if text != "true" && text != "false" {
			return p, bkInvalidValue("Metadata EnableMagneticStoreWrites is true or false.")
		}
		enabled := text == "true"
		if p.writes != nil && p.writes["EnableMagneticStoreWrites"] != enabled {
			return p, bkInvalidValue("EnableMagneticStoreWrites and MagneticStoreWriteProperties disagree.")
		}
		if p.writes == nil {
			// The flag alone keeps the backed-up rejected-data location.
			p.writes = map[string]any{"EnableMagneticStoreWrites": enabled}
			if saved, ok := source["MagneticStoreWriteProperties"].(map[string]any); ok && saved["MagneticStoreRejectedDataLocation"] != nil {
				p.writes["MagneticStoreRejectedDataLocation"] = saved["MagneticStoreRejectedDataLocation"]
			}
		}
	} else if _, ok := metadata["MagneticStoreWriteProperties"]; !ok {
		// Neither key: the table keeps the properties it had when backed up.
		p.writes, _ = source["MagneticStoreWriteProperties"].(map[string]any)
	}
	p.schema, _ = source["Schema"].(map[string]any)
	return p, nil
}

func bkWriteProperties(w map[string]any) error {
	if err := bkMembers("MagneticStoreWriteProperties", w, "EnableMagneticStoreWrites", "MagneticStoreRejectedDataLocation"); err != nil {
		return err
	}
	if _, ok := w["EnableMagneticStoreWrites"].(bool); !ok {
		return bkInvalidValue("MagneticStoreWriteProperties.EnableMagneticStoreWrites is a Boolean.")
	}
	if loc, ok := w["MagneticStoreRejectedDataLocation"]; ok {
		m, _ := loc.(map[string]any)
		if err := bkMembers("MagneticStoreRejectedDataLocation", m, "S3Configuration"); err != nil {
			return err
		}
		s3, _ := m["S3Configuration"].(map[string]any)
		if err := bkMembers("S3Configuration", s3, "BucketName", "ObjectKeyPrefix", "EncryptionOption", "KmsKeyId"); err != nil {
			return err
		}
		for k, v := range s3 {
			if _, ok := v.(string); !ok {
				return bkInvalidValue("S3Configuration.%s is a string.", k)
			}
		}
		if e, ok := s3["EncryptionOption"]; ok && e != "SSE_S3" && e != "SSE_KMS" {
			return bkInvalidValue("S3Configuration.EncryptionOption is SSE_S3 or SSE_KMS.")
		}
	}
	return nil
}

func (q *request) bkPointARN() (string, error) {
	arn, _ := q.input["RecoveryPointArn"].(string)
	id, ok := strings.CutPrefix(arn, q.bkARN("recovery-point", ""))
	if !ok || !bkRecoveryID.MatchString(id) {
		return "", bkNotFound("Recovery point %s does not exist.", arn)
	}
	return arn, nil
}

// bkLivePoint reads a recovery point of the Region that is still retained.
func (q *request) bkLivePoint(db querier, arn string) (row, error) {
	r, err := findARN(db, "backup", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "recoveryPoint" || r.Region != q.region) {
		return row{}, bkNotFound("Recovery point %s does not exist.", arn)
	}
	if err != nil {
		return row{}, err
	}
	live, err := bkLive(r.Document, q.now())
	if err != nil {
		return row{}, err
	}
	if !live {
		return row{}, bkNotFound("Recovery point %s does not exist.", arn)
	}
	return r, nil
}

func (q *request) startRestoreJob() (map[string]any, error) {
	if t, ok := q.input["ResourceType"]; ok && t != bkTimestreamType {
		return nil, bkInvalidValue("The simulator restores Timestream recovery points only.")
	}
	role, hasRole := q.input["IamRoleArn"].(string)
	if hasRole && !bkRoleARN.MatchString(role) {
		return nil, bkInvalidValue("IamRoleArn must be an IAM role ARN.")
	}
	arn, err := q.bkPointARN()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if hasRole {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	jobID, err := bkUpperID()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		saved, token, err := q.bkToken(tx, "IdempotencyToken")
		if err != nil || saved != nil {
			out = saved
			return err
		}
		point, err := q.bkLivePoint(tx, arn)
		if err != nil {
			return err
		}
		source, _ := point.Document["Source"].(map[string]any)
		plan, err := bkRestoreMetadata(q.input["Metadata"], source)
		if err != nil {
			return err
		}
		if err := q.bkJobBudget(tx); err != nil {
			return err
		}
		now := q.now()
		stamp := now.Format(time.RFC3339Nano)
		created, err := q.bkRestoreTable(tx, point, plan)
		job := map[string]any{"AccountId": q.e.cfg.Account, "RestoreJobId": jobID, "RecoveryPointArn": arn, "SourceResourceArn": point.Document["ResourceArn"],
			"BackupVaultArn": q.bkVaultARN(point.Parent), "CreationDate": stamp, "CompletionDate": stamp, "BackupSizeInBytes": point.Document["BackupSizeInBytes"],
			"ResourceType": bkTimestreamType, "RecoveryPointCreationDate": point.Document["CreationDate"], "IsParent": false}
		if hasRole {
			job["IamRoleArn"] = role
		}
		var failed *bkRestoreFailure
		switch {
		case errors.As(err, &failed):
			job["Status"], job["StatusMessage"] = "FAILED", failed.message
		case err != nil:
			return err
		default:
			job["Status"], job["PercentDone"], job["CreatedResourceArn"] = "COMPLETED", "100.0", created
			point.Document["LastRestoreTime"] = stamp
			if err := updateRow(tx, point); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(job)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_restore_jobs(id,region,job,resource_type,status,created_ms,completed_ms) VALUES(?,?,?,?,?,?,?)",
			jobID, q.region, string(raw), bkTimestreamType, job["Status"], now.UnixMilli(), now.UnixMilli())); err != nil {
			return err
		}
		out = map[string]any{"RestoreJobId": jobID}
		return q.bkSaveToken(tx, "IdempotencyToken", token, out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

// bkRestoreFailure is a restore that ran and failed. The job is recorded as
// FAILED and the destination is left as it was.
type bkRestoreFailure struct{ message string }

func (f *bkRestoreFailure) Error() string { return f.message }

// bkRestoreTable creates the destination table with the recovery point's
// records inside a savepoint. A failure rolls the savepoint back, so no table
// and no record of a failed restore remains.
func (q *request) bkRestoreTable(tx *sql.Tx, point row, plan bkRestorePlan) (string, error) {
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT backup_restore"); err != nil {
		return "", err
	}
	arn, err := q.bkWriteTable(tx, point, plan)
	if err != nil {
		if _, rollback := tx.ExecContext(q.ctx, "ROLLBACK TO backup_restore"); rollback != nil {
			return "", rollback
		}
	}
	if _, release := tx.ExecContext(q.ctx, "RELEASE backup_restore"); release != nil {
		return "", release
	}
	return arn, err
}

func (q *request) bkWriteTable(tx *sql.Tx, point row, plan bkRestorePlan) (string, error) {
	database, err := findBy(tx, "timestream-write", q.region, "database", "", plan.database, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return "", &bkRestoreFailure{fmt.Sprintf("Destination database %s does not exist.", plan.database)}
	}
	if err != nil {
		return "", err
	}
	if taken, err := nameTaken(tx, "timestream-write", q.region, "table", database.ID, plan.table); err != nil {
		return "", err
	} else if taken {
		return "", &bkRestoreFailure{fmt.Sprintf("Table %s already exists in database %s.", plan.table, plan.database)}
	}
	limit := timestreamWrite.resource("table").liveLimit()
	if n, err := countKind(tx, "timestream-write", q.region, "table", database.ID); err != nil {
		return "", err
	} else if n >= limit {
		return "", &bkRestoreFailure{fmt.Sprintf("Database %s already holds %d tables, the simulator's Timestream limit.", plan.database, limit)}
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return "", err
	}
	arn := fmt.Sprintf("arn:aws:timestream:%s:%s:database/%s/table/%s", q.region, q.e.cfg.Account, database.Name, plan.table)
	stamp := q.now().Format(time.RFC3339Nano)
	doc := map[string]any{"Arn": arn, "DatabaseName": database.Name, "TableName": plan.table, "TableStatus": "ACTIVE", "CreationTime": stamp, "LastUpdatedTime": stamp,
		"RetentionProperties": map[string]any{"MemoryStoreRetentionPeriodInHours": plan.memoryHours, "MagneticStoreRetentionPeriodInDays": plan.magnetic}}
	if plan.writes != nil {
		doc["MagneticStoreWriteProperties"] = plan.writes
	}
	if plan.schema != nil {
		doc["Schema"] = plan.schema
	}
	tags := map[string]string{}
	if copyTags, _ := q.input["CopySourceTagsToRestoredResource"].(bool); copyTags {
		source, _ := point.Document["Source"].(map[string]any)
		for k, v := range bkTags(source["Tags"]) {
			tags[k] = v
		}
	}
	table := row{Service: "timestream-write", Region: q.region, Kind: "table", Parent: database.ID, ID: plan.table, Name: plan.table, ARN: arn, Document: doc, Tags: tags, Seq: seq}
	if err := insertRow(tx, table); err != nil {
		var f *fault
		if errors.As(err, &f) {
			return "", &bkRestoreFailure{f.message}
		}
		return "", err
	}
	now := q.now().UnixNano()
	window := plan.memoryHours * int64(time.Hour)
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_timestream_records WHERE expires<=?", now); err != nil {
		return "", err
	}
	var global int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_timestream_records").Scan(&global); err != nil {
		return "", err
	}
	result, err := tx.ExecContext(q.ctx, `INSERT INTO aws_timestream_records(table_seq,stamp,dims,measure,kind,value,version,expires)
		SELECT ?,stamp,dims,measure,kind,value,version,stamp+? FROM aws_backup_rp_records WHERE rp_arn=? AND stamp>?`, seq, window, point.ARN, now-window)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if global+int(n) > timeTeamRecordLimit {
		return "", &bkRestoreFailure{fmt.Sprintf("The restored records would exceed the simulator's limit of %d Timestream records per team.", timeTeamRecordLimit)}
	}
	return arn, nil
}

func (q *request) bkRestoreValues(point row) map[string]any {
	source, _ := point.Document["Source"].(map[string]any)
	out := map[string]any{}
	for _, key := range []string{"DatabaseName", "TableName", "MemoryStoreRetentionPeriodInHours", "MagneticStoreRetentionPeriodInDays"} {
		out[key] = fmt.Sprint(source[key])
	}
	if writes, ok := source["MagneticStoreWriteProperties"].(map[string]any); ok {
		if enabled, ok := writes["EnableMagneticStoreWrites"].(bool); ok {
			out["EnableMagneticStoreWrites"] = strconv.FormatBool(enabled)
		}
		raw, _ := json.Marshal(writes)
		out["MagneticStoreWriteProperties"] = string(raw)
	}
	return out
}
