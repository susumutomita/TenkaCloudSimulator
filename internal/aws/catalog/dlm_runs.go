package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"strings"
	"time"
)

// Amazon Data Lifecycle Manager runs. Creating or updating a policy stores its
// next slot in the same transaction, and RunLifecyclePolicies runs each due
// slot in one transaction: the snapshots, the deletions, the record of the run
// and the next slot are stored together, so a run is never seen half done and
// is not repeated after a restart.

// aws_dlm_slots holds the next slot of a policy, in seconds since the epoch, or
// none when nothing is due. role is the execution role that a caller with
// iam:PassRole gave the policy; the policy runs only with that role.
const dlmSchema = `CREATE TABLE IF NOT EXISTS aws_dlm_slots(
 policy TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 role TEXT NOT NULL, slot INTEGER);
CREATE INDEX IF NOT EXISTS aws_dlm_slots_due ON aws_dlm_slots(slot);
CREATE TABLE IF NOT EXISTS aws_dlm_runs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 policy TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 slot TEXT NOT NULL, ran TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('SUCCEEDED','FAILED','SKIPPED')),
 created INTEGER NOT NULL, deleted INTEGER NOT NULL, detail TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_dlm_runs_policy ON aws_dlm_runs(policy, seq);`

const (
	dlmWindow     = time.Hour // documented: a run starts within one hour after its slot
	dlmBatch      = 100       // policies of one tick
	dlmRunHistory = 100       // kept runs of a policy
	dlmRunsShown  = 20

	dlmTagPolicy   = "aws:dlm:lifecycle-policy-id"
	dlmTagSchedule = "aws:dlm:lifecycle-schedule-name"
	dlmTagExpires  = "aws:dlm:expirationTime"
	dlmTagManaged  = "dlm:managed"
)

// DLMRefusal is why a policy cannot use its execution role.
type DLMRefusal struct{ Message string }

func (f *DLMRefusal) Error() string { return f.Message }

// DLMRun is one slot of a policy that has passed.
type DLMRun struct {
	Slot    string `json:"slot"`
	RanAt   string `json:"ranAt"`
	Status  string `json:"status"`
	Created int    `json:"snapshotsCreated"`
	Deleted int    `json:"snapshotsDeleted"`
	Detail  string `json:"detail,omitempty"`
}

// dlmRule is one schedule of a policy that runs.
type dlmRule struct {
	dlmSchedule
	name     string
	add      map[string]string
	copyTags bool
	count    int64
	age      int64
	unit     string
}

// expires is when an age rule ends the retention of a snapshot made at now.
func (r dlmRule) expires(now time.Time) time.Time {
	n := int(r.age)
	switch r.unit {
	case "DAYS":
		return now.AddDate(0, 0, n)
	case "WEEKS":
		return now.AddDate(0, 0, 7*n)
	case "MONTHS":
		return now.AddDate(0, n, 0)
	}
	return now.AddDate(n, 0, 0)
}

// dlmPolicy is a policy that runs.
type dlmPolicy struct {
	id      string
	targets map[string][]string
	rules   []dlmRule
}

// targeted reports whether a volume has at least one of the target tags.
func (p dlmPolicy) targeted(tags map[string]string) bool {
	for key, values := range p.targets {
		for _, value := range values {
			if have, ok := tags[key]; ok && have == value {
				return true
			}
		}
	}
	return false
}

// next is the first slot after a time and the schedules that start in it.
func (p dlmPolicy) next(after time.Time) (slot time.Time, fired []dlmRule) {
	for _, rule := range p.rules {
		at := rule.after(after, 1)
		if len(at) == 0 {
			continue
		}
		if fired == nil || at[0].Before(slot) {
			slot, fired = at[0], nil
		}
		if at[0].Equal(slot) {
			fired = append(fired, rule)
		}
	}
	return slot, fired
}

// dlmRunnable reads a stored policy, or says why the simulator does not run it.
func dlmRunnable(policy row, role string) (p dlmPolicy, reason string) {
	if err := dlmValidateDetails(policy.Document["PolicyDetails"]); err != nil {
		return p, err.Error()
	}
	details, _ := policy.Document["PolicyDetails"].(map[string]any)
	kind, types := dlmPolicyShape(policy.Document)
	if !dlmSnapshotsVolumes(kind, types) {
		return p, "Only an EBS_SNAPSHOT_MANAGEMENT policy for VOLUME runs: the simulator creates no AMI, and no instance has an attached volume."
	}
	p = dlmPolicy{id: policy.ID, targets: map[string][]string{}}
	tags, _ := details["TargetTags"].([]any)
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key := dlmText(tag["Key"])
		p.targets[key] = append(p.targets[key], dlmText(tag["Value"]))
	}
	if len(tags) == 0 {
		return p, "The policy has no TargetTags, so it selects no volume."
	}
	names := map[string]bool{}
	schedules, _ := details["Schedules"].([]any)
	for _, item := range schedules {
		schedule, _ := item.(map[string]any)
		parsed, err := dlmParseSchedule(schedule)
		if err != nil {
			return p, err.Error()
		}
		retain, ok := schedule["RetainRule"].(map[string]any)
		if !ok {
			return p, "A schedule has no RetainRule, so its snapshots would never be deleted."
		}
		rule := dlmRule{dlmSchedule: parsed, name: dlmText(schedule["Name"]), add: dlmTags(schedule["TagsToAdd"]), copyTags: schedule["CopyTags"] == true, unit: dlmText(retain["IntervalUnit"])}
		rule.count, _ = dlmInt(retain["Count"])
		rule.age, _ = dlmInt(retain["Interval"])
		if names[rule.name] {
			return p, "Two schedules have the same Name or both have none, so their snapshots could not be told apart."
		}
		names[rule.name] = true
		if len(p.rules) > 0 && (p.rules[0].count > 0) != (rule.count > 0) {
			return p, "All schedules of a policy must have the same retention type: Count or Interval."
		}
		p.rules = append(p.rules, rule)
	}
	if role != dlmText(policy.Document["ExecutionRoleArn"]) {
		return p, "The execution role was not given by a caller with iam:PassRole on it. Update ExecutionRoleArn to start the policy."
	}
	return p, ""
}

func dlmTags(raw any) map[string]string {
	out := map[string]string{}
	items, _ := raw.([]any)
	for _, item := range items {
		tag, _ := item.(map[string]any)
		out[dlmText(tag["Key"])] = dlmText(tag["Value"])
	}
	return out
}

// dlmRecord plans the policy in the transaction that creates or updates it.
func dlmRecord(q *request, tx *sql.Tx, policy *row) error {
	role, _, err := dlmSlot(tx, policy.ARN)
	if err != nil {
		return err
	}
	// Sending the role the policy already runs with passes nothing new.
	if given, ok := q.input["ExecutionRoleArn"].(string); ok && given != role {
		role = ""
		if q.passed[given] {
			role = given
		}
	}
	dlmExplain(policy, role)
	return dlmPlan(tx, *policy, role, q.now())
}

// dlmExplain keeps in StatusMessage why an enabled policy never runs. In the
// ERROR state it is the reason of the refused run and stays.
func dlmExplain(policy *row, role string) {
	state := policy.Document["State"]
	if state == "ERROR" {
		return
	}
	delete(policy.Document, "StatusMessage")
	if _, reason := dlmRunnable(*policy, role); reason != "" && state == "ENABLED" {
		policy.Document["StatusMessage"] = reason
	}
}

// dlmAdopt explains, when a database is opened, the policies that were stored
// before the simulator ran policies: nobody passed their role.
func (e *Engine) dlmAdopt() error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT arn, " + columns + " FROM aws_catalog_resources WHERE service='dlm' AND kind='lifecyclePolicy' AND arn NOT IN (SELECT policy FROM aws_dlm_slots)")
	if err != nil {
		return err
	}
	var old []row
	for rows.Next() {
		var arn string
		policy, err := scanRow(keyedScan{rows, []any{&arn}})
		if err != nil {
			log.Printf("dlm: leaving the unreadable stored policy %q in place: %v", arn, err)
			continue
		}
		old = append(old, policy)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, policy := range old {
		dlmExplain(&policy, "")
		if err := updateUnchecked(tx, policy); err != nil {
			log.Printf("dlm: the stored policy %q does not say why it does not run: %v", policy.ARN, err)
		}
		if err := dlmPlan(tx, policy, "", e.cfg.Now()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// dlmSlot reads the passed role and the next slot of a policy, if it has them.
func dlmSlot(db querier, policy string) (role string, slot sql.NullInt64, err error) {
	err = db.QueryRow("SELECT role, slot FROM aws_dlm_slots WHERE policy=?", policy).Scan(&role, &slot)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return role, slot, err
}

// dlmPlan stores the first slot of an enabled policy after a time.
func dlmPlan(tx *sql.Tx, policy row, role string, after time.Time) error {
	var slot sql.NullInt64
	if p, reason := dlmRunnable(policy, role); reason == "" && policy.Document["State"] == "ENABLED" {
		if at, fired := p.next(after); fired != nil {
			slot = sql.NullInt64{Int64: at.Unix(), Valid: true}
		}
	}
	_, err := tx.Exec("INSERT INTO aws_dlm_slots(policy, role, slot) VALUES(?,?,?) ON CONFLICT(policy) DO UPDATE SET role=excluded.role, slot=excluded.slot", policy.ARN, role, slot)
	return err
}

// RunLifecyclePolicies runs due lifecycle policies until ctx ends.
func (e *Engine) RunLifecyclePolicies(ctx context.Context) {
	if e.cfg.DLMRole == nil {
		return
	}
	worker := &lifecycleWorker{e: e}
	everyTick(ctx, time.Second, func() { worker.runDue(ctx) })
}

// lifecycleWorker is the one loop that runs policies.
type lifecycleWorker struct {
	e *Engine
	workerClock
}

func (w *lifecycleWorker) runDue(ctx context.Context) {
	now, end := w.tick(w.e.cfg.Now)
	defer end()
	rows, err := w.e.store.db.QueryContext(ctx, "SELECT policy FROM aws_dlm_slots WHERE slot<=? ORDER BY slot LIMIT ?", now.Unix(), dlmBatch)
	if err != nil {
		return
	}
	var due []string
	for rows.Next() {
		var arn string
		if rows.Scan(&arn) == nil {
			due = append(due, arn)
		}
	}
	rows.Close()
	for _, arn := range due {
		_ = w.run(ctx, arn) // A run that cannot be stored is undone and made again.
	}
}

// run handles the due slot of one policy in its own transaction.
func (w *lifecycleWorker) run(ctx context.Context, arn string) error {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := w.e.cfg.Now().UTC()
	role, slot, err := dlmSlot(tx, arn)
	if err != nil || !slot.Valid || slot.Int64 > now.Unix() {
		return err // The policy was changed since it was selected.
	}
	policy, err := findARN(tx, "dlm", arn)
	if err != nil {
		return err
	}
	at := time.Unix(slot.Int64, 0).UTC()
	r := &lifecycleRun{e: w.e, tx: tx, policy: policy, now: now, DLMRun: DLMRun{Slot: at.Format(time.RFC3339), RanAt: now.Format(time.RFC3339), Status: "SUCCEEDED"}}
	after := at
	if at.Add(dlmWindow).Before(w.since) {
		r.Status, r.Detail = "SKIPPED", "The simulator was stopped or suspended for the hour in which the run could start. Missed slots are not replayed."
		after = w.since.Add(-dlmWindow - time.Nanosecond)
	} else if p, reason := dlmRunnable(policy, role); reason == "" {
		_, fired := p.next(at.Add(-time.Nanosecond))
		if err := r.execute(ctx, p, fired); err != nil {
			return err
		}
	}
	if err := r.record(); err != nil {
		return err
	}
	if err := dlmPlan(tx, r.policy, role, after); err != nil {
		return err
	}
	return tx.Commit()
}

// lifecycleRun is one run of a policy.
type lifecycleRun struct {
	e      *Engine
	tx     *sql.Tx
	policy row
	now    time.Time
	DLMRun
}

// execute acts as the execution role. When the role cannot be used or lacks a
// permission, what the run did so far stays and the policy enters the ERROR
// state, in which it creates and deletes nothing until it is enabled again.
func (r *lifecycleRun) execute(ctx context.Context, p dlmPolicy, fired []dlmRule) error {
	err := r.act(ctx, p, fired)
	var refusal *DLMRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	r.fail(refusal.Message)
	r.policy.Document["State"], r.policy.Document["StatusMessage"] = "ERROR", refusal.Message
	return updateRow(r.tx, r.policy)
}

// fail records the first reason why a run did not do all of its work.
func (r *lifecycleRun) fail(reason string) {
	if r.Status != "FAILED" {
		r.Status, r.Detail = "FAILED", reason
	}
}

func (r *lifecycleRun) act(ctx context.Context, p dlmPolicy, fired []dlmRule) error {
	allowed, err := r.e.cfg.DLMRole(ctx, r.tx, dlmText(r.policy.Document["ExecutionRoleArn"]))
	if err != nil {
		return err
	}
	need := func(resource string, actions ...string) error {
		for _, action := range actions {
			if !allowed(action, resource) {
				return &DLMRefusal{"The execution role is not allowed to call " + action + " on " + resource + "."}
			}
		}
		return nil
	}
	if err := need("*", "ec2:DescribeVolumes", "ec2:DescribeSnapshots"); err != nil {
		return err
	}
	volumes, err := EBSVolumes(r.tx, r.policy.Region)
	if err != nil {
		return err
	}
	exists, managed := map[string]bool{}, map[string]bool{}
	for _, volume := range volumes {
		exists[volume.ID] = true
		if !p.targeted(volume.Tags) {
			continue
		}
		managed[volume.ID] = true
		id := NewEBSID("snapshot")
		target := EBSARN("snapshot", r.policy.Region, id)
		if err := need(EBSARN("volume", r.policy.Region, volume.ID), "ec2:CreateSnapshot"); err != nil {
			return err
		}
		if err := need(target, "ec2:CreateSnapshot", "ec2:CreateTags"); err != nil {
			return err
		}
		if err := r.snapshot(p, fired, volume, id); err != nil {
			return err
		}
	}
	if len(managed) == 0 {
		r.Detail = "No volume of the Region has a target tag."
	}
	snapshots, err := EBSSnapshots(r.tx, r.policy.Region, r.now)
	if err != nil {
		return err
	}
	expired := p.expired(snapshots, exists, managed, r.now)
	if len(expired) == 0 {
		return nil
	}
	rules, err := rbinRulesOf(r.tx, r.policy.Region)
	if err != nil {
		return err
	}
	for _, id := range expired {
		if err := need(EBSARN("snapshot", r.policy.Region, id), "ec2:DeleteSnapshot"); err != nil {
			return err
		}
		deleted, err := rules.expire(r.tx, r.now, r.policy.Region, id)
		if err != nil {
			return err
		}
		if deleted {
			r.Deleted++
		}
	}
	return nil
}

// snapshot makes one snapshot of a volume for all schedules that start in this
// slot: it has the tags of all of them and the longest retention. A volume that
// EC2 refuses to snapshot fails alone.
func (r *lifecycleRun) snapshot(p dlmPolicy, fired []dlmRule, volume EBSVolume, id string) (err error) {
	lead, tags := fired[0], map[string]string{}
	for _, rule := range fired {
		if rule.count > lead.count || rule.expires(r.now).After(lead.expires(r.now)) {
			lead = rule
		}
		if rule.copyTags {
			for key, value := range volume.Tags {
				if !strings.HasPrefix(key, "aws:") {
					tags[key] = value
				}
			}
		}
	}
	for _, rule := range fired {
		maps.Copy(tags, rule.add)
	}
	tags[dlmTagManaged], tags[dlmTagPolicy] = "true", p.id
	if lead.name != "" {
		tags[dlmTagSchedule] = lead.name
	}
	if lead.count == 0 {
		tags[dlmTagExpires] = lead.expires(r.now).Format(time.RFC3339)
	}
	if _, err := r.tx.Exec("SAVEPOINT dlm_snapshot"); err != nil {
		return err
	}
	_, err = SnapshotEBSVolume(r.tx, r.now, EBSSnapshot{ID: id, Region: r.policy.Region, VolumeID: volume.ID, Tags: tags,
		Description: "Created for policy: " + p.id + " schedule: " + lead.name})
	undo := ""
	var refused *EBSFailure
	if errors.As(err, &refused) {
		r.fail(volume.ID + ": " + refused.Error())
		undo, err = "ROLLBACK TO dlm_snapshot; ", nil
	} else if err == nil {
		r.Created++
	}
	if err != nil {
		return err
	}
	_, err = r.tx.Exec(undo + "RELEASE dlm_snapshot")
	return err
}

// expired lists the snapshots of the policy whose retention has ended. A volume
// that lost its target tags is not managed any more. Of a deleted volume only
// age rules still delete, and an age rule always keeps the last snapshot.
func (p dlmPolicy) expired(snapshots []EBSSnapshot, exists, managed map[string]bool, now time.Time) (ids []string) {
	rules := map[string]dlmRule{}
	for _, rule := range p.rules {
		rules[rule.name] = rule
	}
	newer := map[[2]string]int64{}
	for i := len(snapshots) - 1; i >= 0; i-- {
		s := snapshots[i]
		rule, known := rules[s.Tags[dlmTagSchedule]]
		if s.Released || s.Tags[dlmTagPolicy] != p.id || !known || exists[s.VolumeID] && !managed[s.VolumeID] {
			continue
		}
		group := [2]string{s.VolumeID, rule.name}
		rank := newer[group]
		newer[group]++
		if rule.count > 0 {
			if exists[s.VolumeID] && rank >= rule.count {
				ids = append(ids, s.ID)
			}
			continue
		}
		if expires, err := time.Parse(time.RFC3339, s.Tags[dlmTagExpires]); err == nil && rank > 0 && !expires.After(now) {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// record keeps the run and forgets the oldest ones of the policy.
func (r *lifecycleRun) record() error {
	if _, err := r.tx.Exec("INSERT INTO aws_dlm_runs(policy, slot, ran, status, created, deleted, detail) VALUES(?,?,?,?,?,?,?)",
		r.policy.ARN, r.Slot, r.RanAt, r.Status, r.Created, r.Deleted, r.Detail); err != nil {
		return err
	}
	_, err := r.tx.Exec("DELETE FROM aws_dlm_runs WHERE policy=?1 AND seq<=COALESCE((SELECT seq FROM aws_dlm_runs WHERE policy=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2), 0)", r.policy.ARN, dlmRunHistory)
	return err
}

// dlmRuns lists the newest runs of a policy, newest first.
func dlmRuns(db querier, policy string) ([]DLMRun, error) {
	rows, err := db.Query("SELECT slot, ran, status, created, deleted, detail FROM aws_dlm_runs WHERE policy=? ORDER BY seq DESC LIMIT ?", policy, dlmRunsShown)
	if err != nil {
		return nil, fmt.Errorf("read lifecycle runs: %w", err)
	}
	defer rows.Close()
	out := []DLMRun{}
	for rows.Next() {
		var run DLMRun
		if err := rows.Scan(&run.Slot, &run.RanAt, &run.Status, &run.Created, &run.Deleted, &run.Detail); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}
