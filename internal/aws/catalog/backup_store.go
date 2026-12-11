package catalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS Backup native state.
//
// Backup plans and recovery points are rows of aws_catalog_resources (kinds
// backupPlan and recoveryPoint) so the generic TagResource, UntagResource and
// ListTags operations reach them by ARN. Plan versions, selections, the
// records a recovery point holds, backup jobs, restore jobs and idempotency
// tokens live in the tables below. A backup or restore runs to completion
// inside the request transaction: nothing runs in the background, and the
// retention of a recovery point is evaluated on read against the engine clock.
const backupSchema = `
CREATE TABLE IF NOT EXISTS aws_backup_plan_versions(
 plan_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version TEXT NOT NULL, plan TEXT NOT NULL, created_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL, PRIMARY KEY(plan_arn, version), UNIQUE(plan_arn, seq));
CREATE TABLE IF NOT EXISTS aws_backup_selections(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 plan_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 name TEXT NOT NULL, role TEXT NOT NULL, selection TEXT NOT NULL, creator TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_backup_selections_plan ON aws_backup_selections(plan_arn);
CREATE TABLE IF NOT EXISTS aws_backup_rp_records(
 rp_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 stamp INTEGER NOT NULL, dims TEXT NOT NULL, measure TEXT NOT NULL, kind TEXT NOT NULL, value TEXT NOT NULL, version INTEGER NOT NULL,
 PRIMARY KEY(rp_arn, stamp, dims, measure));
CREATE TABLE IF NOT EXISTS aws_backup_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL, job TEXT NOT NULL,
 vault TEXT NOT NULL, resource_arn TEXT NOT NULL, resource_type TEXT NOT NULL, state TEXT NOT NULL,
 created_ms INTEGER NOT NULL, completed_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_backup_jobs_region ON aws_backup_jobs(region, seq);
CREATE TABLE IF NOT EXISTS aws_backup_restore_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL, job TEXT NOT NULL,
 resource_type TEXT NOT NULL, status TEXT NOT NULL, created_ms INTEGER NOT NULL, completed_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_backup_restore_jobs_region ON aws_backup_restore_jobs(region, seq);
CREATE TABLE IF NOT EXISTS aws_backup_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region, operation, token));
`

// Documented AWS Backup quotas (Backup Developer Guide, "AWS Backup quotas",
// and the General Reference endpoints and quotas page).
const (
	bkPlansPerRegion        = 300  // Backup plans per Region per account.
	bkVersionsPerPlan       = 2000 // Versions per backup plan.
	bkRulesPerPlan          = 10   // Backup plan rules in a plan.
	bkSelectionsPerPlan     = 100  // Resource assignments per backup plan.
	bkTagSelectionsPerPlan  = 10   // Resource selections that use tags in a plan.
	bkTagsPerSelection      = 30   // Tags in a resource selection.
	bkConditionsPerSel      = 30   // Conditions in a resource assignment in a backup plan.
	bkArnsPerSelection      = 500  // BackupSelection.Resources without wildcards.
	bkWildcardArns          = 30   // BackupSelection.Resources with wildcards.
	bkMaxWindowMinutes      = 52560000
	bkMinStartWindowMinutes = 60
	bkMaxLifecycleDays      = 36500
	bkColdMinimumDays       = 90
)

// Simulator budgets. They are local limits, not AWS quotas.
const (
	bkRecoveryPointsPerRegion = 1000
	bkRecordRowsPerTeam       = 16384
	bkJobRowsPerTeam          = 10000
	bkJobHistoryDays          = 30
	bkSelectionBytes          = 64 << 10
	bkDefaultPage             = 1000
)

const bkTimestreamType = "Timestream"

var (
	bkDisplayName  = regexp.MustCompile(`^[a-zA-Z0-9\-_.]{1,50}$`)
	bkRoleARN      = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$`)
	bkCron         = regexp.MustCompile(`^cron\(\S+( \S+){5}\)$`)
	bkTimestreamRN = regexp.MustCompile(`^arn:aws:timestream:([a-z0-9-]+):([0-9]{12}):database/([a-zA-Z0-9_.-]{1,256})/table/([a-zA-Z0-9_.-]{1,256})$`)
	bkRecoveryID   = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	bkUUID         = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func (e *Engine) initBackup() error {
	rand.Read(e.bkPageKey[:]) // crypto/rand.Read never returns an error.
	_, err := e.store.db.Exec(backupSchema + timeRecordSchema)
	return err
}

func bkUpperID() (string, error) {
	id, err := newID("uuid", "")
	return strings.ToUpper(id), err
}

func bkVersionID() string {
	var b [32]byte
	rand.Read(b[:]) // crypto/rand.Read never returns an error.
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (q *request) bkARN(kind, id string) string {
	return fmt.Sprintf("arn:aws:backup:%s:%s:%s:%s", q.arnRegion(), q.e.cfg.Account, kind, id)
}

func bkNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func bkInvalidValue(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidParameterValueException", message: fmt.Sprintf(format, args...)}
}

func bkInvalidRequest(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidRequestException", message: fmt.Sprintf(format, args...)}
}

func bkLimit(format string, args ...any) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf(format, args...)}
}

func bkMembers(where string, value map[string]any, allowed ...string) error {
	for _, key := range slices.Sorted(maps.Keys(value)) {
		if !slices.Contains(allowed, key) {
			return bkInvalidValue("%s member %s is not supported by the simulator.", where, key)
		}
	}
	return nil
}

func bkInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func bkTags(v any) map[string]string {
	out := map[string]string{}
	m, _ := v.(map[string]any)
	for k, val := range m {
		out[k], _ = val.(string)
	}
	return out
}

func bkCheckTags(where string, tags map[string]string, limit int) error {
	if len(tags) > limit {
		return bkInvalidValue("%s holds at most %d tags.", where, limit)
	}
	for k, v := range tags {
		if k == "" || len(k) > 128 || strings.HasPrefix(k, "aws:") || len(v) > 256 {
			return bkInvalidValue("%s keys are 1 to 128 characters without the aws: prefix, and values are at most 256 characters.", where)
		}
	}
	return nil
}

func bkTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func bkStoredTime(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t.UTC(), err == nil
}

// bkProject passes a handler result, built from JSON-compatible values,
// through the official output shape.
func (q *request) bkProject(out map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(out)
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	_ = decoder.Decode(&normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, normalized, 0)
	return value.(map[string]any), nil
}

// bkPageLimit reads MaxResults (1-1000 in the official model). The default
// page size is the simulator's choice, the model maximum.
func (q *request) bkPageLimit() int {
	if n, ok := bkInt(q.input["MaxResults"]); ok {
		return int(n)
	}
	return bkDefaultPage
}

// bkSign binds a page token to the operation, Region, principal, the other
// request members and the sequence number of the last row of the page.
func (q *request) bkSign(seq int64) string {
	sum := fingerprint(q.input, "NextToken", "MaxResults")
	mac := hmac.New(sha256.New, q.e.bkPageKey[:])
	fmt.Fprintf(mac, "backup:%s:%s:%s:%s:%d", q.op.Name, q.region, q.principal, sum, seq)
	return strconv.FormatInt(seq, 10) + "." + hex.EncodeToString(mac.Sum(nil)[:16])
}

// bkAfter returns the sequence number after which the requested page starts.
func (q *request) bkAfter() (int64, error) {
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return 0, nil
	}
	prefix, _, _ := strings.Cut(token, ".")
	seq, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil || seq <= 0 || !hmac.Equal([]byte(token), []byte(q.bkSign(seq))) {
		return 0, bkInvalidValue("The NextToken does not belong to this request.")
	}
	return seq, nil
}

type bkItem struct {
	seq  int64
	item map[string]any
}

// bkPage returns the items after the request's token, one page long, and the
// token of the next page when more items follow. Items are in seq order.
func (q *request) bkPage(items []bkItem, member string, out map[string]any) error {
	after, err := q.bkAfter()
	if err != nil {
		return err
	}
	limit := q.bkPageLimit()
	page := []any{}
	for i, it := range items {
		if it.seq <= after {
			continue
		}
		if len(page) == limit {
			out["NextToken"] = q.bkSign(items[i-1].seq)
			break
		}
		page = append(page, it.item)
	}
	out[member] = page
	return nil
}

// bkLifecycle validates a Lifecycle input. -1 in both day members keeps a
// recovery point indefinitely, as documented for the Lifecycle structure.
func bkLifecycle(v any) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	l, _ := v.(map[string]any)
	if _, ok := l["DeleteAfterEvent"]; ok {
		return nil, bkInvalidValue("Lifecycle.DeleteAfterEvent is not valid as an input.")
	}
	out := map[string]any{}
	days := map[string]int64{}
	for _, key := range []string{"MoveToColdStorageAfterDays", "DeleteAfterDays"} {
		raw, ok := l[key]
		if !ok {
			continue
		}
		n, _ := bkInt(raw)
		if (n < 1 && n != -1) || n > bkMaxLifecycleDays {
			return nil, bkInvalidValue("Lifecycle.%s is -1 or 1 to %d days.", key, bkMaxLifecycleDays)
		}
		days[key] = n
		out[key] = n
	}
	move, hasMove := days["MoveToColdStorageAfterDays"]
	del, hasDel := days["DeleteAfterDays"]
	if (move == -1 || del == -1) && !(hasMove && hasDel && move == -1 && del == -1) {
		return nil, bkInvalidValue("Specify -1 for both MoveToColdStorageAfterDays and DeleteAfterDays to keep recovery points indefinitely.")
	}
	if hasMove && hasDel && move > 0 && del < move+bkColdMinimumDays {
		return nil, bkInvalidValue("DeleteAfterDays must be at least 90 days after MoveToColdStorageAfterDays.")
	}
	if opt, ok := l["OptInToArchiveForSupportedResources"]; ok {
		out["OptInToArchiveForSupportedResources"] = opt
	}
	return out, nil
}

// bkCalculated returns the instants a lifecycle moves a recovery point
// created at created to cold storage and deletes it, when it does.
func bkCalculated(lifecycle map[string]any, created time.Time) (cold, del *time.Time) {
	day := 24 * time.Hour
	if n, ok := bkInt(lifecycle["MoveToColdStorageAfterDays"]); ok && n > 0 {
		t := created.Add(time.Duration(n) * day)
		cold = &t
	}
	if n, ok := bkInt(lifecycle["DeleteAfterDays"]); ok && n > 0 {
		t := created.Add(time.Duration(n) * day)
		del = &t
	}
	return cold, del
}

func bkLifecycleOf(doc map[string]any) map[string]any {
	l, _ := doc["Lifecycle"].(map[string]any)
	return l
}

// bkPointCreated reads the creation instant of a stored recovery point.
func bkPointCreated(doc map[string]any) (time.Time, error) {
	t, ok := bkStoredTime(doc["CreationDate"])
	if !ok {
		return time.Time{}, errors.New("stored recovery point has no creation date")
	}
	return t, nil
}

// bkLive reports whether a stored recovery point is still retained at now.
func bkLive(doc map[string]any, now time.Time) (bool, error) {
	created, err := bkPointCreated(doc)
	if err != nil {
		return false, err
	}
	_, del := bkCalculated(bkLifecycleOf(doc), created)
	return del == nil || now.Before(*del), nil
}

// bkPurge removes every recovery point of the Region whose retention ended at
// or before now, with the records it holds. Every Backup write runs it first
// in its transaction, so an expired recovery point never counts against a
// vault or a limit, and none is reachable after its DeleteAt.
func (q *request) bkPurge(tx *sql.Tx) error {
	all, err := q.bkPoints(tx, "")
	if err != nil {
		return err
	}
	for _, r := range all {
		live, err := bkLive(r.Document, q.now())
		if err != nil {
			return err
		}
		if !live {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return q.bkPruneJobs(tx)
}

// bkPoints lists the stored recovery points of the Region, of one vault when
// vault is not empty, in creation order. Expired rows are included.
func (q *request) bkPoints(db querier, vault string) ([]row, error) {
	query := "SELECT " + columns + " FROM aws_catalog_resources WHERE service='backup' AND region=? AND kind='recoveryPoint'"
	args := []any{q.region}
	if vault != "" {
		query += " AND parent=?"
		args = append(args, vault)
	}
	rows, err := db.Query(query+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// bkLivePoints lists the recovery points retained at the engine clock.
func (q *request) bkLivePoints(db querier, vault string) ([]row, error) {
	all, err := q.bkPoints(db, vault)
	if err != nil {
		return nil, err
	}
	out := []row{}
	for _, r := range all {
		live, err := bkLive(r.Document, q.now())
		if err != nil {
			return nil, err
		}
		if live {
			out = append(out, r)
		}
	}
	return out, nil
}

// bkPruneJobs removes job records that completed more than the simulator's
// job history period before the engine clock.
func (q *request) bkPruneJobs(tx *sql.Tx) error {
	cutoff := q.now().Add(-bkJobHistoryDays * 24 * time.Hour).UnixMilli()
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_backup_jobs WHERE completed_ms<?", cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_backup_restore_jobs WHERE completed_ms<?", cutoff); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_backup_tokens WHERE created<=?", q.now().Unix()-idempotencyLifetime)
	return err
}

// bkJobBudget refuses a new job record once the team holds the simulator's
// job history budget.
func (q *request) bkJobBudget(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_backup_jobs)+(SELECT count(*) FROM aws_backup_restore_jobs)").Scan(&n); err != nil {
		return err
	}
	if n >= bkJobRowsPerTeam {
		return bkLimit("The simulator keeps at most %d backup and restore job records per team; records are removed %d days after completion.", bkJobRowsPerTeam, bkJobHistoryDays)
	}
	return nil
}

// bkToken returns the stored result of an idempotent request, or nil.
func (q *request) bkToken(tx *sql.Tx, member string) (map[string]any, string, error) {
	token, _ := q.input[member].(string)
	if token == "" {
		return nil, "", nil
	}
	var saved, raw string
	err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_backup_tokens WHERE region=? AND operation=? AND token=?", q.region, q.op.Name, token).Scan(&saved, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, token, nil
	}
	if err != nil {
		return nil, "", err
	}
	if saved != fingerprint(q.input, member) {
		return nil, "", bkInvalidRequest("The %s was already used with different parameters.", member)
	}
	var out map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		return nil, "", errors.New("stored backup idempotency result is corrupt")
	}
	return out, token, nil
}

func (q *request) bkSaveToken(tx *sql.Tx, member, token string, out map[string]any) error {
	if token == "" {
		return nil
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_backup_tokens").Scan(&n); err != nil {
		return err
	}
	if n >= maxIdempotencyRows {
		return bkLimit("The local idempotency token budget is exhausted.")
	}
	raw, _ := json.Marshal(out)
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token, fingerprint(q.input, member), string(raw), q.now().Unix()))
}

// bkVault reads the vault named by the request in the Region.
func (q *request) bkVault(db querier, name string) (row, error) {
	r, err := findBy(db, "backup", q.region, "backupVault", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, bkNotFound("Backup vault %s does not exist.", name)
	}
	return r, err
}

func (q *request) bkVaultARN(name string) string { return q.bkARN("backup-vault", name) }

// bkCommit runs change in a Backup write transaction after removing expired
// recovery points and old job records.
func (q *request) bkCommit(change func(*sql.Tx) error) error {
	return q.commit(func(tx *sql.Tx) error {
		if err := q.bkPurge(tx); err != nil {
			return err
		}
		return change(tx)
	})
}

// bkRead runs a read in one transaction snapshot.
func (q *request) bkRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

var backupBounds = []string{
	"StartBackupJob backs up an Amazon Timestream for LiveAnalytics table of the same account and Region, the only resource type the simulator can copy: the job copies every record the table holds in its memory-store window at the engine clock into a new recovery point and completes in the request, reporting State COMPLETED, PercentDone 100.0 and the simulator's byte count (dimensions, measure name and value plus 16 bytes per record) as BackupSizeInBytes. Any other ResourceArn is refused with InvalidParameterValueException, as are BackupOptions, Index ENABLED and LogicallyAirGappedBackupVaultArn. IamRoleArn needs iam:PassRole by the caller; the role is not assumed and its permissions on the table are not evaluated. StopBackupJob, copy, scan, index, report and restore-testing jobs return UnknownOperationException with HTTP 501.",
	"StartRestoreJob restores a Timestream recovery point into a new table of an existing database with the documented metadata keys DatabaseName and TableName (required), MemoryStoreRetentionPeriodInHours and MagneticStoreRetentionPeriodInDays (whole numbers; omitted ones take the backed-up table's values), EnableMagneticStoreWrites and MagneticStoreWriteProperties (without either, the backed-up magnetic store write properties are kept). The table Schema is copied from the backed-up table. Records older than the new table's memory-store window are not restored, because the simulator has no magnetic store. A restore whose database is missing, whose table exists, or that would exceed the Timestream limits of 100 tables per database or 1024 records per team is recorded as a FAILED restore job and changes nothing else. CopySourceTagsToRestoredResource copies the table tags captured at backup time.",
	"Recovery points report Status AVAILABLE and IsEncrypted false. Lifecycle DeleteAfterDays and MoveToColdStorageAfterDays (1 to 36500, DeleteAfterDays at least 90 days after the move, or -1 for both to keep indefinitely) are evaluated on read against the engine clock: StorageClass becomes COLD at MoveToColdStorageAt, and at DeleteAt the recovery point disappears from every read, including the tag operations, and the next native AWS Backup write (a plan, selection, job, lifecycle, recovery point or vault deletion request) removes it with its records. A recovery point without a lifecycle is kept until DeleteRecoveryPoint. UpdateRecoveryPointLifecycle without Lifecycle leaves it unchanged, refuses a new MoveToColdStorageAfterDays after the move to cold storage with InvalidRequestException, and deletes the recovery point at once when the new retention has already ended.",
	"Backup plans and resource selections are stored configuration: no rule schedule ever starts a job, so LastExecutionDate is never set, GetBackupPlan refuses MaxScheduledRunsPreview above 0, and no recovery point has CreatedBy. Rules accept RuleName, TargetBackupVaultName (an existing vault), a six-field cron() ScheduleExpression (default cron(0 5 ? * * *)), ScheduleExpressionTimezone, StartWindowMinutes (60 to 52,560,000), CompletionWindowMinutes, Lifecycle, RecoveryPointTags and EnableContinuousBackup false; copy, index and scan actions, advanced backup settings and scan settings are refused. A rule keeps its RuleId across versions while its RuleName stays the same. Selections are stored with their ARNs and tag conditions and never evaluated against resources.",
	"Documented quotas are enforced: 300 vaults and 300 backup plans per Region, 10 rules per plan, 2,000 versions per plan, 100 selections per plan of which 10 may use tags, 30 tag conditions and 30 conditions per selection, and 500 ARNs (30 with wildcards) in Resources and NotResources. A limit answers LimitExceededException where the operation models it and InvalidParameterValueException on UpdateBackupPlan and StartRestoreJob, which do not. Simulator budgets: 1,000 recovery points per Region, 16,384 backed-up records and 10,000 job records per team, selection documents of 64 KiB, and a default page size of 1,000. Backup and restore job records are kept for 30 days after completion, a simulator choice. DeleteBackupPlan refuses a plan with selections with InvalidRequestException and removes the plan with all its versions, so ListBackupPlans IncludeDeleted lists no deleted plan. DeleteBackupVault refuses a vault holding retained recovery points with InvalidRequestException.",
	"An IdempotencyToken of StartBackupJob or StartRestoreJob returns the first result for 24 hours and is refused with InvalidRequestException when the other parameters differ; a CreatorRequestId of CreateBackupPlan or CreateBackupSelection returns the plan or selection it created. CreateBackupPlan, CreateBackupVault, CreateFramework and CreateReportPlan check backup:TagResource on the new resource only when tags (BackupPlanTags, BackupVaultTags, FrameworkTags or ReportPlanTags) are given. Vaults shared from another account, logically air-gapped and restore access vaults, vault access policies, notifications and Vault Lock, legal holds, restore testing, protected-resource reads, global and Region settings are not implemented. Encryption keys are stored without contacting KMS, and the AWS managed backup key is not reported when EncryptionKeyArn is omitted.",
	"Frameworks report FrameworkStatus INACTIVE and no DeploymentStatus or NumberOfControls because no AWS Config rule is deployed or evaluated. Report plans store their S3 delivery channel without writing to it, ReportDeliveryChannel.Formats defaults to CSV, and framework ARNs in report settings are not checked. IdempotencyToken of the framework and report plan operations is a client token and is not echoed.",
}
