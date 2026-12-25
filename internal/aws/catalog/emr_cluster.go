package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Amazon EMR clusters and S3DistCp steps.
//
// A cluster is a stored record; no instance exists. A step is executed by the
// trusted EMRBridge as a bounded copy between two S3 prefixes of the same
// Region, with the permissions of the cluster's EC2 instance profile role.
// Nothing runs in the background: a step is executed by the first request that
// reads its cluster after the step is due, using the engine clock.

const (
	// The delays below are simulator choices; AWS publishes none.
	emrStartDelay     = 2 * time.Second
	emrStepDelay      = 3 * time.Second
	emrCancelDelay    = time.Second
	emrTerminateDelay = time.Second
	emrLiveClusters   = 64
	emrRetained       = 256
	emrStepsPerClust  = 256
	emrPage           = 50
	// EMRMaxFiles and EMRMaxBytes bound one S3DistCp step.
	EMRMaxFiles = 16
	EMRMaxBytes = 8 << 20
)

const emrSchema = `CREATE TABLE IF NOT EXISTS aws_emr_clusters(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, release TEXT NOT NULL,
 created_ms INTEGER NOT NULL, keep_alive INTEGER NOT NULL CHECK(keep_alive IN (0,1)),
 service_role TEXT NOT NULL, service_role_id TEXT NOT NULL,
 profile TEXT NOT NULL, profile_id TEXT NOT NULL, role TEXT NOT NULL, role_id TEXT NOT NULL,
 group_name TEXT NOT NULL, tags TEXT NOT NULL, principal TEXT NOT NULL,
 terminate_ms INTEGER, terminate_reason TEXT CHECK(terminate_reason IN ('USER_REQUEST','ALL_STEPS_COMPLETED')),
 UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_emr_steps(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, cluster_id TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 src_bucket TEXT NOT NULL, src_prefix TEXT NOT NULL, dst_bucket TEXT NOT NULL, dst_prefix TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','COMPLETED','FAILED')),
 cancel_ms INTEGER, started_ms INTEGER, ended_ms INTEGER, reason TEXT, detail TEXT,
 files INTEGER, bytes INTEGER,
 UNIQUE(region,id), FOREIGN KEY(region,cluster_id) REFERENCES aws_emr_clusters(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_emr_steps_cluster ON aws_emr_steps(region,cluster_id,seq);`

// EMRRoles is the identity a cluster is bound to at RunJobFlow time.
type EMRRoles struct {
	ServiceRole, ServiceRoleID string
	Profile, ProfileID         string
	Role, RoleID               string
}

// EMRCopy asks the trusted bridge to run one S3DistCp step inside the caller's
// transaction. Every identity is rechecked against the native IAM store.
type EMRCopy struct {
	Region                                     string
	Roles                                      EMRRoles
	SrcBucket, SrcPrefix, DstBucket, DstPrefix string
	MaxFiles                                   int
	MaxBytes                                   int64
}

// EMRCopyResult reports what a successful step copied.
type EMRCopyResult struct {
	Files int
	Bytes int64
}

// EMRCopyFailure is a business failure of one step: the step is FAILED and
// the bridge's writes of that step are rolled back.
type EMRCopyFailure struct{ Reason, Message string }

func (f *EMRCopyFailure) Error() string { return f.Reason + ": " + f.Message }

// EMRBridge is trusted composition supplied by the AWS provider.
type EMRBridge struct {
	// Roles resolves the service role and the EC2 instance profile with its
	// role in the transaction, or returns a validation Failure.
	Roles func(ctx context.Context, tx *sql.Tx, serviceRole, profile string) (EMRRoles, error)
	// Copy runs one step. A *EMRCopyFailure fails the step; any other error
	// aborts the transaction.
	Copy func(ctx context.Context, tx *sql.Tx, c EMRCopy) (EMRCopyResult, error)
}

type emrCluster struct {
	seq                        int64
	region, id, name, release  string
	created                    time.Time
	keepAlive                  bool
	roles                      EMRRoles
	groupName, tags, principal string
	terminate                  sql.NullInt64
	terminateReason            sql.NullString
}

type emrStep struct {
	seq                                    int64
	id, name, cluster                      string
	srcBucket, srcPrefix, dstBucket, dstPx string
	created                                time.Time
	state                                  string
	cancel, started, ended                 sql.NullInt64
	reason, detail                         sql.NullString
}

const emrClusterColumns = `seq,region,id,name,release,created_ms,keep_alive,service_role,service_role_id,profile,profile_id,role,role_id,group_name,tags,principal,terminate_ms,terminate_reason`
const emrStepColumns = `seq,id,name,cluster_id,src_bucket,src_prefix,dst_bucket,dst_prefix,created_ms,state,cancel_ms,started_ms,ended_ms,reason,detail`

type emrScanner interface{ Scan(...any) error }

func emrScanCluster(row emrScanner) (emrCluster, error) {
	var c emrCluster
	var created int64
	var keep int
	err := row.Scan(&c.seq, &c.region, &c.id, &c.name, &c.release, &created, &keep, &c.roles.ServiceRole, &c.roles.ServiceRoleID,
		&c.roles.Profile, &c.roles.ProfileID, &c.roles.Role, &c.roles.RoleID, &c.groupName, &c.tags, &c.principal, &c.terminate, &c.terminateReason)
	c.created, c.keepAlive = time.UnixMilli(created).UTC(), keep == 1
	return c, err
}

func emrScanStep(row emrScanner) (emrStep, error) {
	var s emrStep
	var created int64
	err := row.Scan(&s.seq, &s.id, &s.name, &s.cluster, &s.srcBucket, &s.srcPrefix, &s.dstBucket, &s.dstPx, &created, &s.state, &s.cancel, &s.started, &s.ended, &s.reason, &s.detail)
	s.created = time.UnixMilli(created).UTC()
	return s, err
}

func emrNotFound(kind, id string) error {
	return Failure("InvalidRequestException", fmt.Sprintf("%s id '%s' is not valid.", kind, id))
}

func (q *request) emrARN(id string) string {
	return "arn:aws:elasticmapreduce:" + q.region + ":" + q.e.cfg.Account + ":cluster/" + id
}

// emrRandom returns an identifier such as j-2AXXXXXXGAPLF. crypto/rand.Read
// cannot fail (it aborts the program instead).
func emrRandom(prefix string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 13)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return prefix + string(b)
}

func emrMS(t time.Time) int64 { return t.UnixMilli() }

// emrSteps loads every step of a cluster in submission order.
func emrSteps(ctx context.Context, db emrQuerier, region, cluster string) ([]emrStep, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+emrStepColumns+" FROM aws_emr_steps WHERE region=? AND cluster_id=? ORDER BY seq", region, cluster)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []emrStep
	for rows.Next() {
		s, err := emrScanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (q *request) emrLoad(db emrQuerier, id string) (emrCluster, error) {
	c, err := emrScanCluster(db.QueryRowContext(q.ctx, "SELECT "+emrClusterColumns+" FROM aws_emr_clusters WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, emrNotFound("Cluster", id)
	}
	return c, err
}

// emrState evaluates the cluster state at time now from stored facts.
func emrState(c emrCluster, steps []emrStep, now time.Time) (state, code, message string) {
	if c.terminate.Valid {
		end := time.UnixMilli(c.terminate.Int64)
		code, message = c.terminateReason.String, "Terminated by user request"
		if c.terminateReason.String == "ALL_STEPS_COMPLETED" {
			message = "Steps completed"
		}
		if now.Before(end.Add(emrTerminateDelay)) {
			return "TERMINATING", code, message
		}
		return "TERMINATED", code, message
	}
	if now.Before(c.created.Add(emrStartDelay)) {
		return "STARTING", "", ""
	}
	for _, s := range steps {
		if s.state == "PENDING" && (!s.cancel.Valid || now.Before(time.UnixMilli(s.cancel.Int64).Add(emrCancelDelay))) {
			return "RUNNING", "", ""
		}
	}
	return "WAITING", "", ""
}

// emrStepState evaluates one step. A step of a terminated cluster that never
// ran is CANCELLED at the termination time.
func emrStepState(c emrCluster, s emrStep, now time.Time) (state string, end sql.NullInt64) {
	if s.state != "PENDING" {
		return s.state, s.ended
	}
	if s.cancel.Valid {
		done := time.UnixMilli(s.cancel.Int64).Add(emrCancelDelay)
		if now.Before(done) {
			return "CANCEL_PENDING", sql.NullInt64{}
		}
		return "CANCELLED", sql.NullInt64{Int64: done.UnixMilli(), Valid: true}
	}
	if c.terminate.Valid {
		return "CANCELLED", c.terminate
	}
	return "PENDING", sql.NullInt64{}
}

type emrQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// emrAdvance executes the steps that are due and records auto-termination.
// It runs in the caller's write transaction.
func (q *request) emrAdvance(tx *sql.Tx, id string, now time.Time) error {
	c, err := q.emrLoad(tx, id)
	if err != nil || c.terminate.Valid {
		return err
	}
	bridge := q.e.cfg.EMR
	steps, err := emrSteps(q.ctx, tx, q.region, id)
	if err != nil {
		return err
	}
	ready := c.created.Add(emrStartDelay)
	if now.Before(ready) {
		return nil
	}
	for i := range steps {
		s := &steps[i]
		if s.state != "PENDING" || s.cancel.Valid {
			continue
		}
		if now.Before(s.created.Add(emrStepDelay)) {
			break
		}
		if bridge == nil || bridge.Copy == nil {
			return errors.New("EMR step execution is not composed")
		}
		if err := q.emrRun(tx, c, s, now); err != nil {
			return err
		}
	}
	if end, ended := emrEnd(c, steps, now); ended {
		return q.emrRecordEnd(tx, id, end)
	}
	return nil
}

// emrEnd reports whether a cluster that is not kept alive has ended by itself
// at time now, and when, from stored facts only: it has started and no step
// is pending (submitted, not run and not cancelled) or still cancelling. It
// ended at the latest of its start, its steps' end times and the end of their
// cancellations. A due step that has not run is pending: it runs, and its
// cluster can end, only when a request reads the cluster.
func emrEnd(c emrCluster, steps []emrStep, now time.Time) (time.Time, bool) {
	ready := c.created.Add(emrStartDelay)
	if c.terminate.Valid || c.keepAlive || now.Before(ready) {
		return time.Time{}, false
	}
	idle := ready
	for _, s := range steps {
		if s.state == "PENDING" && (!s.cancel.Valid || now.Before(time.UnixMilli(s.cancel.Int64).Add(emrCancelDelay))) {
			return time.Time{}, false
		}
		end := s.ended.Int64
		if s.cancel.Valid && s.state == "PENDING" {
			end = time.UnixMilli(s.cancel.Int64).Add(emrCancelDelay).UnixMilli()
		}
		if end > idle.UnixMilli() {
			idle = time.UnixMilli(end)
		}
	}
	return idle, true
}

func (q *request) emrRecordEnd(tx *sql.Tx, id string, end time.Time) error {
	_, err := tx.ExecContext(q.ctx, "UPDATE aws_emr_clusters SET terminate_ms=?,terminate_reason='ALL_STEPS_COMPLETED' WHERE region=? AND id=? AND terminate_ms IS NULL", emrMS(end), q.region, id)
	return err
}

// emrLive counts the live clusters of the Region at time now from stored
// facts, inside the caller's write transaction, and records the end of each
// cluster that ended by itself. It runs no step: another cluster's due step
// runs when a request reads that cluster, and until then the cluster is live.
func (q *request) emrLive(tx *sql.Tx, now time.Time) (int, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+emrClusterColumns+" FROM aws_emr_clusters WHERE region=? AND terminate_ms IS NULL ORDER BY seq", q.region)
	if err != nil {
		return 0, err
	}
	var clusters []emrCluster
	for rows.Next() {
		c, err := emrScanCluster(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		clusters = append(clusters, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	live := 0
	for _, c := range clusters {
		steps, err := emrSteps(q.ctx, tx, q.region, c.id)
		if err != nil {
			return 0, err
		}
		end, ended := emrEnd(c, steps, now)
		if !ended {
			live++
			continue
		}
		if err := q.emrRecordEnd(tx, c.id, end); err != nil {
			return 0, err
		}
	}
	return live, nil
}

// emrRun executes one step. Its writes are all or nothing: a business failure
// rolls the copy back to a savepoint before the step is marked FAILED.
func (q *request) emrRun(tx *sql.Tx, c emrCluster, s *emrStep, now time.Time) error {
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT emr_step"); err != nil {
		return err
	}
	result, err := q.e.cfg.EMR.Copy(q.ctx, tx, EMRCopy{Region: q.region, Roles: c.roles,
		SrcBucket: s.srcBucket, SrcPrefix: s.srcPrefix, DstBucket: s.dstBucket, DstPrefix: s.dstPx,
		MaxFiles: EMRMaxFiles, MaxBytes: EMRMaxBytes})
	var failure *EMRCopyFailure
	switch {
	case errors.As(err, &failure):
		if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO emr_step"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "RELEASE emr_step"); err != nil {
			return err
		}
		return emrFinish(q, tx, s, "FAILED", now, failure.Reason, failure.Message)
	case err != nil:
		return err
	}
	if _, err := tx.ExecContext(q.ctx, "RELEASE emr_step"); err != nil {
		return err
	}
	s.state = "COMPLETED"
	return emrFinish(q, tx, s, "COMPLETED", now, "", fmt.Sprintf("Copied %d files, %d bytes.", result.Files, result.Bytes))
}

func emrFinish(q *request, tx *sql.Tx, s *emrStep, state string, now time.Time, reason, detail string) error {
	res, err := tx.ExecContext(q.ctx, "UPDATE aws_emr_steps SET state=?,started_ms=?,ended_ms=?,reason=?,detail=? WHERE seq=? AND state='PENDING' AND cancel_ms IS NULL",
		state, emrMS(now), emrMS(now), nullable(reason), nullable(detail), s.seq)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("finishing an EMR step: %w", errNotOneRow)
	}
	s.state, s.started, s.ended = state, sql.NullInt64{Int64: emrMS(now), Valid: true}, sql.NullInt64{Int64: emrMS(now), Valid: true}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// emrTouch advances one cluster in its own transaction.
func (q *request) emrTouch(id string) error {
	return q.commit(func(tx *sql.Tx) error { return q.emrAdvance(tx, id, q.now()) })
}

func emrTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func emrTags(raw string) []any {
	var pairs [][2]string
	_ = json.Unmarshal([]byte(raw), &pairs)
	out := make([]any, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, map[string]any{"Key": p[0], "Value": p[1]})
	}
	return out
}

func (q *request) emrClusterStatus(c emrCluster, steps []emrStep, now time.Time) map[string]any {
	state, code, message := emrState(c, steps, now)
	timeline := map[string]any{"CreationDateTime": emrTime(emrMS(c.created))}
	if ready := c.created.Add(emrStartDelay); !now.Before(ready) {
		if !c.terminate.Valid || c.terminate.Int64 >= emrMS(ready) {
			timeline["ReadyDateTime"] = emrTime(emrMS(ready))
		}
	}
	if state == "TERMINATED" {
		timeline["EndDateTime"] = emrTime(c.terminate.Int64 + emrTerminateDelay.Milliseconds())
	}
	status := map[string]any{"State": state, "Timeline": timeline}
	if code != "" {
		status["StateChangeReason"] = map[string]any{"Code": code, "Message": message}
	}
	return status
}

func (q *request) emrClusterView(c emrCluster, steps []emrStep, now time.Time, summary bool) map[string]any {
	out := map[string]any{"Id": c.id, "Name": c.name, "ClusterArn": q.emrARN(c.id), "Status": q.emrClusterStatus(c, steps, now)}
	if summary {
		return out
	}
	out["ReleaseLabel"] = c.release
	out["ServiceRole"] = c.roles.ServiceRole
	out["AutoTerminate"] = !c.keepAlive
	out["TerminationProtected"] = false
	out["StepConcurrencyLevel"] = 1
	out["InstanceCollectionType"] = "INSTANCE_GROUP"
	out["Ec2InstanceAttributes"] = map[string]any{"IamInstanceProfile": c.roles.Profile}
	out["Tags"] = emrTags(c.tags)
	return out
}

func (q *request) emrStepView(c emrCluster, s emrStep, now time.Time) map[string]any {
	state, end := emrStepState(c, s, now)
	timeline := map[string]any{"CreationDateTime": emrTime(emrMS(s.created))}
	if s.started.Valid {
		timeline["StartDateTime"] = emrTime(s.started.Int64)
	}
	if end.Valid {
		timeline["EndDateTime"] = emrTime(end.Int64)
	}
	status := map[string]any{"State": state, "Timeline": timeline}
	if state == "FAILED" {
		status["FailureDetails"] = map[string]any{"Reason": s.reason.String, "Message": s.detail.String}
	} else if s.detail.Valid {
		status["StateChangeReason"] = map[string]any{"Message": s.detail.String}
	}
	return map[string]any{"Id": s.id, "Name": s.name, "ActionOnFailure": "CONTINUE", "Status": status,
		"Config": map[string]any{"Jar": emrDistCpCommand, "Args": []any{emrDistCpSubcommand, "--src=s3://" + s.srcBucket + "/" + s.srcPrefix, "--dest=s3://" + s.dstBucket + "/" + s.dstPx}}}
}

func (q *request) emrProject(shape string, value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(shape, value, 0)
	projected, _ := out.(map[string]any)
	return projected, nil
}

func (q *request) emrOutput(value map[string]any) (map[string]any, error) {
	return q.emrProject(q.official.Output, value)
}

// emrPaging validates Marker and returns the sequence the page continues
// before. The token binds operation, Region, caller and every filter.
func (q *request) emrPaging(scope string) (int64, error) {
	token, sent := q.input["Marker"].(string)
	if !sent {
		return 1<<62 - 1, nil
	}
	before, ok := pageAfter(token, q.op.Name, q.region, q.principal+"\x00"+scope)
	if !ok || before < 1 {
		return 0, Failure("InvalidRequestException", "The Marker is not valid for this request.")
	}
	return before, nil
}

func emrStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func emrIn(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// emrOperation serves the eight bound EMR operations.
func emrOperation(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "RunJobFlow":
		return q.emrRunJobFlow()
	case "ListClusters":
		return q.emrListClusters()
	case "DescribeCluster":
		return q.emrDescribeCluster()
	case "AddJobFlowSteps":
		return q.emrAddSteps()
	case "ListSteps":
		return q.emrListSteps()
	case "DescribeStep":
		return q.emrDescribeStep()
	case "CancelSteps":
		return q.emrCancelSteps()
	}
	return q.emrTerminate()
}

func (q *request) emrRunJobFlow() (map[string]any, error) {
	spec, _ := emrParseRun(q.input) // the Check hook has accepted it
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	for _, role := range []string{spec.ServiceRole, spec.Profile} {
		if err := q.authorizeAction("iam:PassRole", "arn:aws:iam::"+q.e.cfg.Account+":role/"+role); err != nil {
			return nil, err
		}
	}
	bridge := q.e.cfg.EMR
	if bridge == nil || bridge.Roles == nil || bridge.Copy == nil {
		return nil, Failure("ValidationException", "The simulator has no native IAM and S3 composition to run EMR clusters.")
	}
	id := emrRandom("j-")
	steps := make([]string, len(spec.Steps))
	for i := range steps {
		steps[i] = emrRandom("s-")
	}
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		roles, err := bridge.Roles(q.ctx, tx, spec.ServiceRole, spec.Profile)
		if err != nil {
			return err
		}
		// Count from stored facts at the engine clock, so that the count never
		// depends on an earlier read and no other cluster's step runs here.
		live, err := q.emrLive(tx, now)
		if err != nil {
			return err
		}
		if err := q.emrRetire(tx, now); err != nil {
			return err
		}
		if live >= emrLiveClusters {
			return &fault{kind: "validation", message: fmt.Sprintf("The simulator keeps at most %d live clusters per Region.", emrLiveClusters)}
		}
		keep := 0
		if spec.KeepAlive {
			keep = 1
		}
		tags, err := json.Marshal(spec.Tags)
		if err != nil {
			return err
		}
		if spec.Tags == nil {
			tags = []byte("[]")
		}
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_emr_clusters(region,id,name,release,created_ms,keep_alive,service_role,service_role_id,profile,profile_id,role,role_id,group_name,tags,principal)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, q.region, id, spec.Name, emrReleaseLabel, emrMS(now), keep,
			roles.ServiceRole, roles.ServiceRoleID, roles.Profile, roles.ProfileID, roles.Role, roles.RoleID, spec.GroupName, string(tags), q.principal)
		if err != nil {
			return err
		}
		return emrInsertSteps(q, tx, id, spec.Steps, steps, now)
	})
	if err != nil {
		return nil, err
	}
	return q.emrOutput(map[string]any{"JobFlowId": id, "ClusterArn": q.emrARN(id)})
}

func emrInsertSteps(q *request, tx *sql.Tx, cluster string, specs []emrStepSpec, ids []string, now time.Time) error {
	for i, s := range specs {
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_emr_steps(region,cluster_id,id,name,src_bucket,src_prefix,dst_bucket,dst_prefix,created_ms,state)
			VALUES(?,?,?,?,?,?,?,?,?,'PENDING')`, q.region, cluster, ids[i], s.Name, s.SrcBucket, s.SrcPrefix, s.DstBucket, s.DstPrefix, emrMS(now)); err != nil {
			return err
		}
	}
	return nil
}

// emrLiveIDs lists the clusters of the Region that have not terminated.
func (q *request) emrLiveIDs(tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT id FROM aws_emr_clusters WHERE region=? AND terminate_ms IS NULL ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// emrRetire deletes the oldest terminated clusters beyond the retention bound.
func (q *request) emrRetire(tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(q.ctx, "SELECT id FROM aws_emr_clusters WHERE region=? AND terminate_ms IS NOT NULL AND terminate_ms+?<=? ORDER BY terminate_ms DESC,seq DESC LIMIT -1 OFFSET ?",
		q.region, emrTerminateDelay.Milliseconds(), emrMS(now), emrRetained)
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		old = append(old, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range old {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_emr_clusters WHERE region=? AND id=?", q.region, id); err != nil {
			return err
		}
	}
	return nil
}

// emrOpen authorizes a cluster, advances it and returns it with its steps.
func (q *request) emrOpen(id string) (emrCluster, []emrStep, error) {
	if err := q.authorize(q.emrARN(id)); err != nil {
		return emrCluster{}, nil, err
	}
	if _, err := q.emrLoad(q.e.store.db, id); err != nil {
		return emrCluster{}, nil, err
	}
	if err := q.emrTouch(id); err != nil {
		return emrCluster{}, nil, err
	}
	c, err := q.emrLoad(q.e.store.db, id)
	if err != nil {
		return c, nil, err
	}
	steps, err := emrSteps(q.ctx, q.e.store.db, q.region, id)
	return c, steps, err
}

func (q *request) emrDescribeCluster() (map[string]any, error) {
	id, _ := q.input["ClusterId"].(string)
	c, steps, err := q.emrOpen(id)
	if err != nil {
		return nil, err
	}
	return q.emrOutput(map[string]any{"Cluster": q.emrClusterView(c, steps, q.now(), false)})
}

func (q *request) emrListClusters() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	states := emrStrings(q.input["ClusterStates"])
	var after, before time.Time
	scope := strings.Join(states, ",")
	if t, ok := q.input["CreatedAfter"].(time.Time); ok {
		after, scope = t, scope+"|"+t.UTC().Format(time.RFC3339Nano)
	}
	if t, ok := q.input["CreatedBefore"].(time.Time); ok {
		before, scope = t, scope+"|"+t.UTC().Format(time.RFC3339Nano)
	}
	limit, err := q.emrPaging(scope)
	if err != nil {
		return nil, err
	}
	var live []string
	err = q.commit(func(tx *sql.Tx) error {
		var err error
		live, err = q.emrLiveIDs(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, id := range live {
		if err := q.emrTouch(id); err != nil {
			return nil, err
		}
	}
	all, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+emrClusterColumns+" FROM aws_emr_clusters WHERE region=? AND seq<? ORDER BY seq DESC", q.region, limit)
	if err != nil {
		return nil, err
	}
	var clusters []emrCluster
	for all.Next() {
		c, err := emrScanCluster(all)
		if err != nil {
			all.Close()
			return nil, err
		}
		clusters = append(clusters, c)
	}
	if err := errors.Join(all.Err(), all.Close()); err != nil {
		return nil, err
	}
	now := q.now()
	list := []any{}
	var last int64
	more := false
	for _, c := range clusters {
		steps, err := emrSteps(q.ctx, q.e.store.db, q.region, c.id)
		if err != nil {
			return nil, err
		}
		state, _, _ := emrState(c, steps, now)
		if len(states) > 0 && !emrIn(states, state) || !after.IsZero() && !c.created.After(after) || !before.IsZero() && !c.created.Before(before) {
			continue
		}
		if len(list) == emrPage {
			more = true
			break
		}
		list = append(list, q.emrClusterView(c, steps, now, true))
		last = c.seq
	}
	out := map[string]any{"Clusters": list}
	if more {
		out["Marker"] = pageToken(q.op.Name, q.region, q.principal+"\x00"+scope, last)
	}
	return q.emrOutput(out)
}

func (q *request) emrAddSteps() (map[string]any, error) {
	id, _ := q.input["JobFlowId"].(string)
	specs, _ := emrParseSteps(q.input["Steps"], 1) // the Check hook has accepted it
	if err := q.authorize(q.emrARN(id)); err != nil {
		return nil, err
	}
	ids := make([]string, len(specs))
	for i := range ids {
		ids[i] = emrRandom("s-")
	}
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.emrLoad(tx, id); err != nil {
			return missingAs(err, emrRefuse("Cluster id '%s' is not valid.", id))
		}
		if err := q.emrAdvance(tx, id, now); err != nil {
			return err
		}
		c, err := q.emrLoad(tx, id)
		if err != nil {
			return err
		}
		steps, err := emrSteps(q.ctx, tx, q.region, id)
		if err != nil {
			return err
		}
		if state, _, _ := emrState(c, steps, now); state == "TERMINATING" || state == "TERMINATED" {
			return emrRefuse("Steps cannot be added to a cluster in state %s.", state)
		}
		if len(steps)+len(specs) > emrStepsPerClust {
			return &fault{kind: "validation", message: fmt.Sprintf("The simulator keeps at most %d steps per cluster.", emrStepsPerClust)}
		}
		return emrInsertSteps(q, tx, id, specs, ids, now)
	})
	if err != nil {
		return nil, err
	}
	list := make([]any, len(ids))
	for i, s := range ids {
		list[i] = s
	}
	return q.emrOutput(map[string]any{"StepIds": list})
}

func (q *request) emrListSteps() (map[string]any, error) {
	id, _ := q.input["ClusterId"].(string)
	states, ids := emrStrings(q.input["StepStates"]), emrStrings(q.input["StepIds"])
	if len(ids) > 10 {
		return nil, Failure("InvalidRequestException", "StepIds must hold at most 10 step IDs.")
	}
	scope := id + "|" + strings.Join(states, ",") + "|" + strings.Join(ids, ",")
	limit, err := q.emrPaging(scope)
	if err != nil {
		return nil, err
	}
	c, steps, err := q.emrOpen(id)
	if err != nil {
		return nil, err
	}
	now := q.now()
	sort.Slice(steps, func(i, j int) bool { return steps[i].seq > steps[j].seq })
	list := []any{}
	var last int64
	more := false
	for _, s := range steps {
		if s.seq >= limit {
			continue
		}
		state, _ := emrStepState(c, s, now)
		if len(states) > 0 && !emrIn(states, state) || len(ids) > 0 && !emrIn(ids, s.id) {
			continue
		}
		if len(list) == emrPage {
			more = true
			break
		}
		view := q.emrStepView(c, s, now)
		list = append(list, view)
		last = s.seq
	}
	out := map[string]any{"Steps": list}
	if more {
		out["Marker"] = pageToken(q.op.Name, q.region, q.principal+"\x00"+scope, last)
	}
	return q.emrOutput(out)
}

func (q *request) emrDescribeStep() (map[string]any, error) {
	id, _ := q.input["ClusterId"].(string)
	stepID, _ := q.input["StepId"].(string)
	c, steps, err := q.emrOpen(id)
	if err != nil {
		return nil, err
	}
	for _, s := range steps {
		if s.id == stepID {
			return q.emrOutput(map[string]any{"Step": q.emrStepView(c, s, q.now())})
		}
	}
	return nil, emrNotFound("Step", stepID)
}

func (q *request) emrCancelSteps() (map[string]any, error) {
	id, _ := q.input["ClusterId"].(string)
	if err := q.authorize(q.emrARN(id)); err != nil {
		return nil, err
	}
	ids := emrStrings(q.input["StepIds"])
	now := q.now()
	var results []any
	err := q.commit(func(tx *sql.Tx) error {
		results = nil
		if _, err := q.emrLoad(tx, id); err != nil {
			return err
		}
		if err := q.emrAdvance(tx, id, now); err != nil {
			return err
		}
		c, err := q.emrLoad(tx, id)
		if err != nil {
			return err
		}
		steps, err := emrSteps(q.ctx, tx, q.region, id)
		if err != nil {
			return err
		}
		byID := map[string]emrStep{}
		for _, s := range steps {
			byID[s.id] = s
		}
		for _, sid := range ids {
			s, found := byID[sid]
			entry := map[string]any{"StepId": sid, "Status": "FAILED"}
			state := ""
			if found {
				state, _ = emrStepState(c, s, now)
			}
			switch {
			case !found:
				entry["Reason"] = "No step with this ID exists in the cluster."
			case state == "PENDING":
				if _, err := tx.ExecContext(q.ctx, "UPDATE aws_emr_steps SET cancel_ms=? WHERE seq=? AND state='PENDING' AND cancel_ms IS NULL", emrMS(now), s.seq); err != nil {
					return err
				}
				entry["Status"] = "SUBMITTED"
			case state == "CANCEL_PENDING":
				entry["Status"] = "SUBMITTED"
			default:
				entry["Reason"] = "The step is already in state " + state + " and cannot be cancelled."
			}
			results = append(results, entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.emrOutput(map[string]any{"CancelStepsInfoList": results})
}

func (q *request) emrTerminate() (map[string]any, error) {
	var ids []string
	seen := map[string]bool{}
	for _, id := range emrStrings(q.input["JobFlowIds"]) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if err := q.authorize(q.emrARN(id)); err != nil {
			return nil, err
		}
	}
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := q.emrLoad(tx, id); err != nil {
				return missingAs(err, emrRefuse("Cluster id '%s' is not valid.", id))
			}
		}
		for _, id := range ids {
			if err := q.emrAdvance(tx, id, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(q.ctx, "UPDATE aws_emr_clusters SET terminate_ms=?,terminate_reason='USER_REQUEST' WHERE region=? AND id=? AND terminate_ms IS NULL", emrMS(now), q.region, id); err != nil {
				return err
			}
		}
		return nil
	})
	return map[string]any{}, err
}
