package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Backup plans and resource selections are stored configuration: no rule
// schedule starts a job, so a plan never backs anything up by itself.

const bkDefaultSchedule = "cron(0 5 ? * * *)"

// bkPlanInput validates a BackupPlanInput and returns the stored BackupPlan.
// previous maps rule names of the current version to their rule IDs, which a
// rule keeps across versions.
func (q *request) bkPlanInput(tx *sql.Tx, v any, previous map[string]string) (map[string]any, error) {
	in, _ := v.(map[string]any)
	for _, key := range []string{"AdvancedBackupSettings", "ScanSettings"} {
		if list, _ := in[key].([]any); len(list) > 0 {
			return nil, bkInvalidValue("BackupPlan.%s is not supported by the simulator: it applies to resource types it cannot back up.", key)
		}
	}
	name, _ := in["BackupPlanName"].(string)
	if !bkDisplayName.MatchString(name) {
		return nil, bkInvalidValue("BackupPlanName must contain 1 to 50 alphanumeric or '-_.' characters.")
	}
	rules, _ := in["Rules"].([]any)
	if len(rules) < 1 || len(rules) > bkRulesPerPlan {
		return nil, bkInvalidValue("A backup plan has 1 to %d rules.", bkRulesPerPlan)
	}
	seen := map[string]bool{}
	out := []any{}
	for _, raw := range rules {
		rule, err := q.bkRule(tx, raw)
		if err != nil {
			return nil, err
		}
		ruleName := rule["RuleName"].(string)
		if seen[ruleName] {
			return nil, bkInvalidValue("Rule name %s is used twice in the backup plan.", ruleName)
		}
		seen[ruleName] = true
		if id, ok := previous[ruleName]; ok {
			rule["RuleId"] = id
		} else if rule["RuleId"], err = newID("uuid", ""); err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return map[string]any{"BackupPlanName": name, "Rules": out}, nil
}

func (q *request) bkRule(tx *sql.Tx, raw any) (map[string]any, error) {
	in, _ := raw.(map[string]any)
	if _, ok := in["TargetLogicallyAirGappedBackupVaultArn"]; ok {
		return nil, bkInvalidValue("Logically air-gapped backup vaults are not supported by the simulator.")
	}
	for _, key := range []string{"CopyActions", "IndexActions", "ScanActions"} {
		if list, _ := in[key].([]any); len(list) > 0 {
			return nil, bkInvalidValue("Rule.%s is not supported by the simulator: no copy, index or scan job is ever run.", key)
		}
	}
	if b, _ := in["EnableContinuousBackup"].(bool); b {
		return nil, bkInvalidValue("Continuous backup is not supported by the simulator.")
	}
	out := map[string]any{}
	out["RuleName"] = in["RuleName"]
	vault, _ := in["TargetBackupVaultName"].(string)
	if _, err := q.bkVault(tx, vault); err != nil {
		var f *fault
		if errors.As(err, &f) && f.kind == "notfound" {
			return nil, bkInvalidValue("Target backup vault %s does not exist.", vault)
		}
		return nil, err
	}
	out["TargetBackupVaultName"] = vault
	schedule := bkDefaultSchedule
	if s, ok := in["ScheduleExpression"].(string); ok {
		if !bkCron.MatchString(s) {
			return nil, bkInvalidValue("ScheduleExpression must be a cron() expression with six fields.")
		}
		schedule = s
	}
	out["ScheduleExpression"] = schedule
	if tz, ok := in["ScheduleExpressionTimezone"].(string); ok {
		out["ScheduleExpressionTimezone"] = tz
	}
	if n, ok := bkInt(in["StartWindowMinutes"]); ok {
		if n < bkMinStartWindowMinutes || n > bkMaxWindowMinutes {
			return nil, bkInvalidValue("StartWindowMinutes is 60 to 52,560,000 minutes.")
		}
		out["StartWindowMinutes"] = n
	}
	if n, ok := bkInt(in["CompletionWindowMinutes"]); ok {
		if n < 0 || n > bkMaxWindowMinutes {
			return nil, bkInvalidValue("CompletionWindowMinutes is at most 52,560,000 minutes.")
		}
		out["CompletionWindowMinutes"] = n
	}
	lifecycle, err := bkLifecycle(in["Lifecycle"])
	if err != nil {
		return nil, err
	}
	if lifecycle != nil {
		out["Lifecycle"] = lifecycle
	}
	if tags, ok := in["RecoveryPointTags"]; ok {
		t := bkTags(tags)
		if err := bkCheckTags("RecoveryPointTags", t, maxTagsPerResource); err != nil {
			return nil, err
		}
		out["RecoveryPointTags"] = t
	}
	if _, ok := in["EnableContinuousBackup"]; ok {
		out["EnableContinuousBackup"] = false
	}
	return out, nil
}

func (q *request) bkPlanRow(db querier, id string) (row, error) {
	r, err := findBy(db, "backup", q.region, "backupPlan", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, bkNotFound("Backup plan %s does not exist.", id)
	}
	return r, err
}

func (q *request) bkPlanID() (string, error) {
	id, _ := q.input["BackupPlanId"].(string)
	if !bkUUID.MatchString(id) {
		return "", bkNotFound("Backup plan %s does not exist.", id)
	}
	return id, nil
}

func bkCreator(v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", nil
	}
	if !bkDisplayName.MatchString(s) {
		return "", bkInvalidValue("CreatorRequestId must contain 1 to 50 alphanumeric or '-_.' characters.")
	}
	return s, nil
}

func bkPlanCreateOutput(r row) map[string]any {
	return map[string]any{"BackupPlanId": r.ID, "BackupPlanArn": r.ARN, "CreationDate": r.Document["CreationDate"], "VersionId": r.Document["VersionId"]}
}

func (q *request) createBackupPlan() (map[string]any, error) {
	creator, err := bkCreator(q.input["CreatorRequestId"])
	if err != nil {
		return nil, err
	}
	tags := bkTags(q.input["BackupPlanTags"])
	if err := bkCheckTags("BackupPlanTags", tags, maxTagsPerResource); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	version := bkVersionID()
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("backup:TagResource", arn); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		plans, err := list(tx, "backup", q.region, "backupPlan", "")
		if err != nil {
			return err
		}
		if creator != "" {
			for _, p := range plans {
				if p.Document["CreatorRequestId"] == creator {
					out = bkPlanCreateOutput(p)
					return nil
				}
			}
		}
		plan, err := q.bkPlanInput(tx, q.input["BackupPlan"], nil)
		if err != nil {
			return err
		}
		name := plan["BackupPlanName"].(string)
		for _, p := range plans {
			if p.Name == name {
				return &fault{kind: "conflict", code: "AlreadyExistsException", message: "A backup plan named " + name + " already exists."}
			}
		}
		if len(plans) >= bkPlansPerRegion {
			return bkLimit("At most %d backup plans exist per Region.", bkPlansPerRegion)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created := q.now()
		doc := map[string]any{"BackupPlan": plan, "VersionId": version, "CreationDate": created.Format(time.RFC3339Nano)}
		if creator != "" {
			doc["CreatorRequestId"] = creator
		}
		r := row{Service: "backup", Region: q.region, Kind: "backupPlan", ID: id, Name: name, ARN: arn, Document: doc, Tags: tags, Seq: seq}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		if err := q.bkInsertVersion(tx, arn, version, plan, created.UnixMilli()); err != nil {
			return err
		}
		out = bkPlanCreateOutput(r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) bkInsertVersion(tx *sql.Tx, arn, version string, plan map[string]any, created int64) error {
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	var n, next int64
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*), COALESCE(max(seq),0)+1 FROM aws_backup_plan_versions WHERE plan_arn=?", arn).Scan(&n, &next); err != nil {
		return err
	}
	if n >= bkVersionsPerPlan {
		return bkLimit("A backup plan keeps at most %d versions.", bkVersionsPerPlan)
	}
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_plan_versions(plan_arn,version,plan,created_ms,seq) VALUES(?,?,?,?,?)", arn, version, string(raw), created, next))
}

func (q *request) updateBackupPlan() (map[string]any, error) {
	id, err := q.bkPlanID()
	if err != nil {
		return nil, err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	version := bkVersionID()
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		r, err := q.bkPlanRow(tx, id)
		if err != nil {
			return err
		}
		previous := map[string]string{}
		current, _ := r.Document["BackupPlan"].(map[string]any)
		rules, _ := current["Rules"].([]any)
		for _, raw := range rules {
			rule, _ := raw.(map[string]any)
			previous[dataText(rule["RuleName"])] = dataText(rule["RuleId"])
		}
		plan, err := q.bkPlanInput(tx, q.input["BackupPlan"], previous)
		if err != nil {
			return err
		}
		name := plan["BackupPlanName"].(string)
		if name != r.Name {
			taken, err := nameTaken(tx, "backup", q.region, "backupPlan", "", name)
			if err != nil {
				return err
			}
			if taken {
				return bkInvalidValue("A backup plan named %s already exists.", name)
			}
		}
		created := q.now()
		r.Name = name
		r.Document["BackupPlan"] = plan
		r.Document["VersionId"] = version
		r.Document["CreationDate"] = created.Format(time.RFC3339Nano)
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_catalog_resources SET name=? WHERE service='backup' AND arn=? AND generation=?", name, r.ARN, r.Generation)); err != nil {
			return err
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		if err := q.bkInsertVersion(tx, arn, version, plan, created.UnixMilli()); err != nil {
			return err
		}
		out = bkPlanCreateOutput(r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) deleteBackupPlan() (map[string]any, error) {
	id, err := q.bkPlanID()
	if err != nil {
		return nil, err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		r, err := q.bkPlanRow(tx, id)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_backup_selections WHERE plan_arn=?", r.ARN).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return bkInvalidRequest("Delete the %d resource selections of backup plan %s before deleting the plan.", n, id)
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		out = map[string]any{"BackupPlanId": r.ID, "BackupPlanArn": r.ARN, "VersionId": r.Document["VersionId"], "DeletionDate": q.now()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) getBackupPlan() (map[string]any, error) {
	if n, ok := bkInt(q.input["MaxScheduledRunsPreview"]); ok && n > 0 {
		return nil, bkInvalidValue("MaxScheduledRunsPreview is not supported by the simulator: backup rules never run on their schedule.")
	}
	id, err := q.bkPlanID()
	if err != nil {
		return nil, err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkRead(func(tx *sql.Tx) error {
		r, err := q.bkPlanRow(tx, id)
		if err != nil {
			return err
		}
		out = map[string]any{"BackupPlanId": r.ID, "BackupPlanArn": r.ARN, "BackupPlan": r.Document["BackupPlan"], "VersionId": r.Document["VersionId"],
			"CreationDate": r.Document["CreationDate"], "CreatorRequestId": r.Document["CreatorRequestId"]}
		if version, ok := q.input["VersionId"].(string); ok && version != r.Document["VersionId"] {
			var raw string
			var created int64
			err := tx.QueryRowContext(q.ctx, "SELECT plan, created_ms FROM aws_backup_plan_versions WHERE plan_arn=? AND version=?", r.ARN, version).Scan(&raw, &created)
			if errors.Is(err, sql.ErrNoRows) {
				return bkNotFound("Backup plan %s has no version %s.", id, version)
			}
			if err != nil {
				return err
			}
			var plan map[string]any
			if err := json.Unmarshal([]byte(raw), &plan); err != nil {
				return errors.New("stored backup plan version is corrupt")
			}
			out["BackupPlan"], out["VersionId"], out["CreationDate"] = plan, version, bkTime(created)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func bkPlanListMember(r row) map[string]any {
	plan, _ := r.Document["BackupPlan"].(map[string]any)
	return map[string]any{"BackupPlanArn": r.ARN, "BackupPlanId": r.ID, "CreationDate": r.Document["CreationDate"], "VersionId": r.Document["VersionId"],
		"BackupPlanName": plan["BackupPlanName"], "CreatorRequestId": r.Document["CreatorRequestId"]}
}

func (q *request) listBackupPlans() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.bkRead(func(tx *sql.Tx) error {
		plans, err := list(tx, "backup", q.region, "backupPlan", "")
		if err != nil {
			return err
		}
		items := []bkItem{}
		for _, p := range plans {
			items = append(items, bkItem{p.Seq, bkPlanListMember(p)})
		}
		return q.bkPage(items, "BackupPlansList", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) listBackupPlanVersions() (map[string]any, error) {
	id, err := q.bkPlanID()
	if err != nil {
		return nil, err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.bkRead(func(tx *sql.Tx) error {
		r, err := q.bkPlanRow(tx, id)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT version, plan, created_ms, seq FROM aws_backup_plan_versions WHERE plan_arn=? ORDER BY seq", r.ARN)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []bkItem{}
		for rows.Next() {
			var version, raw string
			var created, seq int64
			if err := rows.Scan(&version, &raw, &created, &seq); err != nil {
				return err
			}
			var plan map[string]any
			if err := json.Unmarshal([]byte(raw), &plan); err != nil {
				return errors.New("stored backup plan version is corrupt")
			}
			items = append(items, bkItem{seq, map[string]any{"BackupPlanArn": r.ARN, "BackupPlanId": r.ID, "VersionId": version,
				"CreationDate": bkTime(created), "BackupPlanName": plan["BackupPlanName"], "CreatorRequestId": r.Document["CreatorRequestId"]}})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return q.bkPage(items, "BackupPlanVersionsList", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

// bkSelectionInput validates a BackupSelection and returns it as stored.
func bkSelectionInput(v any) (map[string]any, bool, error) {
	in, _ := v.(map[string]any)
	out := map[string]any{"SelectionName": in["SelectionName"]}
	role, _ := in["IamRoleArn"].(string)
	if !bkRoleARN.MatchString(role) {
		return nil, false, bkInvalidValue("IamRoleArn must be an IAM role ARN.")
	}
	out["IamRoleArn"] = role
	for _, key := range []string{"Resources", "NotResources"} {
		raw, ok := in[key].([]any)
		if !ok {
			continue
		}
		wild := 0
		for _, item := range raw {
			s, _ := item.(string)
			if s != "*" && !strings.HasPrefix(s, "arn:") {
				return nil, false, bkInvalidValue("%s holds resource ARNs or the * wildcard.", key)
			}
			if strings.Contains(s, "*") {
				wild++
			}
		}
		if wild > 0 && len(raw) > bkWildcardArns || len(raw) > bkArnsPerSelection {
			return nil, false, bkInvalidValue("%s holds at most 500 ARNs without wildcards, or 30 ARNs with wildcards.", key)
		}
		out[key] = raw
	}
	tagged := false
	if raw, ok := in["ListOfTags"].([]any); ok {
		if len(raw) > bkTagsPerSelection {
			return nil, false, bkInvalidValue("ListOfTags holds at most %d conditions.", bkTagsPerSelection)
		}
		for _, item := range raw {
			c, _ := item.(map[string]any)
			if dataText(c["ConditionKey"]) == "" {
				return nil, false, bkInvalidValue("ListOfTags conditions need a ConditionKey.")
			}
		}
		tagged = tagged || len(raw) > 0
		out["ListOfTags"] = raw
	}
	if raw, ok := in["Conditions"].(map[string]any); ok {
		total := 0
		for _, list := range raw {
			items, _ := list.([]any)
			for _, item := range items {
				c, _ := item.(map[string]any)
				if !strings.HasPrefix(dataText(c["ConditionKey"]), "aws:ResourceTag/") {
					return nil, false, bkInvalidValue("Condition keys have the form aws:ResourceTag/<key>.")
				}
				if _, ok := c["ConditionValue"].(string); !ok {
					return nil, false, bkInvalidValue("Conditions need a ConditionValue.")
				}
				total++
			}
		}
		if total > bkConditionsPerSel {
			return nil, false, bkInvalidValue("A resource assignment holds at most %d conditions.", bkConditionsPerSel)
		}
		tagged = tagged || total > 0
		out["Conditions"] = raw
	}
	raw, _ := json.Marshal(out)
	if len(raw) > bkSelectionBytes {
		return nil, false, bkInvalidValue("The simulator stores selection documents of at most 64 KiB.")
	}
	return out, tagged, nil
}

func bkSelectionTagged(selection map[string]any) bool {
	if l, _ := selection["ListOfTags"].([]any); len(l) > 0 {
		return true
	}
	c, _ := selection["Conditions"].(map[string]any)
	for _, list := range c {
		if items, _ := list.([]any); len(items) > 0 {
			return true
		}
	}
	return false
}

func (q *request) createBackupSelection() (map[string]any, error) {
	creator, err := bkCreator(q.input["CreatorRequestId"])
	if err != nil {
		return nil, err
	}
	selection, tagged, err := bkSelectionInput(q.input["BackupSelection"])
	if err != nil {
		return nil, err
	}
	id, err := q.bkPlanID()
	if err != nil {
		return nil, err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", selection["IamRoleArn"].(string)); err != nil {
		return nil, err
	}
	selectionID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkCommit(func(tx *sql.Tx) error {
		plan, err := q.bkPlanRow(tx, id)
		if err != nil {
			return err
		}
		stored, err := q.bkSelections(tx, plan.ARN)
		if err != nil {
			return err
		}
		taggedCount := 0
		for _, s := range stored {
			if creator != "" && s.creator == creator {
				out = map[string]any{"SelectionId": s.id, "BackupPlanId": id, "CreationDate": bkTime(s.created)}
				return nil
			}
			if bkSelectionTagged(s.selection) {
				taggedCount++
			}
		}
		if len(stored) >= bkSelectionsPerPlan {
			return bkLimit("A backup plan has at most %d resource assignments.", bkSelectionsPerPlan)
		}
		if tagged && taggedCount >= bkTagSelectionsPerPlan {
			return bkLimit("A backup plan has at most %d resource selections that use tags.", bkTagSelectionsPerPlan)
		}
		raw, err := json.Marshal(selection)
		if err != nil {
			return err
		}
		created := q.now().UnixMilli()
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_backup_selections(id,plan_arn,name,role,selection,creator,created_ms) VALUES(?,?,?,?,?,?,?)",
			selectionID, plan.ARN, selection["SelectionName"], selection["IamRoleArn"], string(raw), creator, created)); err != nil {
			return err
		}
		out = map[string]any{"SelectionId": selectionID, "BackupPlanId": id, "CreationDate": bkTime(created)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

type bkSelection struct {
	seq, created         int64
	id, name, role, plan string
	creator              string
	selection            map[string]any
}

func (q *request) bkSelections(db querier, planARN string) ([]bkSelection, error) {
	rows, err := db.Query("SELECT seq, id, name, role, selection, creator, created_ms FROM aws_backup_selections WHERE plan_arn=? ORDER BY seq", planARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bkSelection{}
	for rows.Next() {
		s := bkSelection{plan: planARN}
		var raw string
		if err := rows.Scan(&s.seq, &s.id, &s.name, &s.role, &raw, &s.creator, &s.created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s.selection); err != nil || s.selection == nil {
			return nil, errors.New("stored backup selection is corrupt")
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// bkSelectionOp authorizes a selection operation on its plan and finds the
// plan and, when SelectionId is given, the selection inside tx.
func (q *request) bkSelectionTarget() (string, string, error) {
	id, err := q.bkPlanID()
	if err != nil {
		return "", "", err
	}
	arn := q.bkARN("backup-plan", id)
	if err := q.authorize(arn); err != nil {
		return "", "", err
	}
	return id, arn, nil
}

func (q *request) bkFindSelection(db querier, planID string) (bkSelection, error) {
	plan, err := q.bkPlanRow(db, planID)
	if err != nil {
		return bkSelection{}, err
	}
	want, _ := q.input["SelectionId"].(string)
	all, err := q.bkSelections(db, plan.ARN)
	if err != nil {
		return bkSelection{}, err
	}
	for _, s := range all {
		if s.id == want {
			return s, nil
		}
	}
	return bkSelection{}, bkNotFound("Backup plan %s has no selection %s.", planID, want)
}

func (q *request) getBackupSelection() (map[string]any, error) {
	planID, _, err := q.bkSelectionTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkRead(func(tx *sql.Tx) error {
		s, err := q.bkFindSelection(tx, planID)
		if err != nil {
			return err
		}
		out = map[string]any{"BackupSelection": s.selection, "SelectionId": s.id, "BackupPlanId": planID, "CreationDate": bkTime(s.created)}
		if s.creator != "" {
			out["CreatorRequestId"] = s.creator
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) listBackupSelections() (map[string]any, error) {
	planID, _, err := q.bkSelectionTarget()
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.bkRead(func(tx *sql.Tx) error {
		plan, err := q.bkPlanRow(tx, planID)
		if err != nil {
			return err
		}
		all, err := q.bkSelections(tx, plan.ARN)
		if err != nil {
			return err
		}
		items := []bkItem{}
		for _, s := range all {
			item := map[string]any{"SelectionId": s.id, "SelectionName": s.name, "BackupPlanId": planID, "CreationDate": bkTime(s.created), "IamRoleArn": s.role}
			if s.creator != "" {
				item["CreatorRequestId"] = s.creator
			}
			items = append(items, bkItem{s.seq, item})
		}
		return q.bkPage(items, "BackupSelectionsList", out)
	})
	if err != nil {
		return nil, err
	}
	return q.bkProject(out)
}

func (q *request) deleteBackupSelection() (map[string]any, error) {
	planID, _, err := q.bkSelectionTarget()
	if err != nil {
		return nil, err
	}
	err = q.bkCommit(func(tx *sql.Tx) error {
		s, err := q.bkFindSelection(tx, planID)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_backup_selections WHERE id=? AND plan_arn=?", s.id, s.plan))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
