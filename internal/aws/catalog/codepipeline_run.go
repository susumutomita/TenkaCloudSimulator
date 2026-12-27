package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

type cpAction struct {
	name, category, provider, namespace string
	runOrder, timeout                   int64
	config                              map[string]string
	inputs, outputs                     []string
}

type cpStage struct {
	name    string
	retry   string     // the retry mode of an automatic retry, or empty
	actions []cpAction // ordered by runOrder, then by declaration order
}

// cpPlan is the part of a declaration the local engine can run.
type cpPlan struct {
	name, role, bucket, mode string
	stages                   []cpStage
	watched                  map[string]*cpWatched // by source action
	sources                  map[string]string     // the key of each source with a connection
}

func cpSet(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func cpNames(value any) []string {
	var names []string
	for _, item := range cpList(value) {
		names = append(names, cpText(cpObject(item)["name"]))
	}
	return names
}

func cpOnlyKeys(config map[string]string, allowed ...string) string {
	for key := range config {
		found := false
		for _, name := range allowed {
			found = found || key == name
		}
		if !found {
			return key
		}
	}
	return ""
}

// cpPlanOf accepts exactly the declarations whose every member has a local
// effect, so a started execution never ignores part of its definition.
func cpPlanOf(doc map[string]any, region string) (*cpPlan, error) {
	refuse := func(format string, args ...any) (*cpPlan, error) {
		return nil, invalid("The simulator cannot run this pipeline: "+format, args...)
	}
	p := &cpPlan{name: cpText(doc["name"]), role: cpText(doc["roleArn"]), mode: cpText(doc["executionMode"])}
	if p.mode != "SUPERSEDED" && p.mode != "QUEUED" {
		return refuse("only the SUPERSEDED and QUEUED execution modes are simulated.")
	}
	store := cpObject(doc["artifactStore"])
	if store == nil {
		return refuse("artifactStores for cross-Region actions are not simulated.")
	}
	if cpSet(store["encryptionKey"]) {
		return refuse("artifact encryption with a KMS key is not simulated.")
	}
	p.bucket = cpText(store["location"])
	if cpSet(doc["variables"]) {
		return refuse("pipeline variables are not simulated.")
	}
	produced, namespaces := map[string]bool{}, map[string]bool{}
	for _, item := range cpList(doc["stages"]) {
		declared := cpObject(item)
		stage := cpStage{name: cpText(declared["name"])}
		for _, key := range []string{"blockers", "onSuccess", "beforeEntry"} {
			if cpSet(declared[key]) {
				return refuse("stage %s declares %s, which is not simulated.", stage.name, key)
			}
		}
		if failure := cpObject(declared["onFailure"]); cpSet(failure) {
			stage.retry = cpText(cpObject(failure["retryConfiguration"])["retryMode"])
			if failure["result"] != "RETRY" || stage.retry == "" || cpSet(failure["conditions"]) {
				return refuse("onFailure of stage %s needs the result RETRY with a retryMode and without conditions; nothing else is simulated.", stage.name)
			}
		}
		for _, entry := range cpList(declared["actions"]) {
			action := cpObject(entry)
			typeID := cpObject(action["actionTypeId"])
			a := cpAction{name: cpText(action["name"]), category: cpText(typeID["category"]), provider: cpText(typeID["provider"]),
				namespace: cpText(action["namespace"]), runOrder: 1, config: map[string]string{}}
			for _, key := range []string{"roleArn", "commands", "outputVariables", "environmentVariables"} {
				if cpSet(action[key]) {
					return refuse("action %s declares %s, which is not simulated.", a.name, key)
				}
			}
			if other := cpText(action["region"]); other != "" && other != region {
				return refuse("action %s runs in another Region.", a.name)
			}
			if order, sent := cpInt(action["runOrder"]); sent {
				a.runOrder = order
			}
			for key, value := range cpObject(action["configuration"]) {
				a.config[key] = cpText(value)
			}
			for _, artifact := range cpList(action["outputArtifacts"]) {
				if cpSet(cpObject(artifact)["files"]) {
					return refuse("action %s declares output artifact files.", a.name)
				}
			}
			a.inputs, a.outputs = cpNames(action["inputArtifacts"]), cpNames(action["outputArtifacts"])
			timeout, timed := cpInt(action["timeoutInMinutes"])
			kind := a.category + "/" + a.provider
			if cpText(typeID["version"]) != "1" || !slices.Contains([]string{"Source/S3", cpConnectionSource, "Build/CodeBuild", "Test/CodeBuild", "Deploy/S3", "Approval/Manual"}, kind) {
				return refuse("action %s uses %s version %s; only the Amazon S3 and connection sources, AWS CodeBuild, Amazon S3 deploy and manual approval actions of version 1 have a local backend.", a.name, kind, cpText(typeID["version"]))
			}
			if timed && kind != "Approval/Manual" {
				return refuse("timeoutInMinutes of action %s applies to manual approvals only.", a.name)
			}
			inputs, outputs, unknown := 0, 0, ""
			switch kind {
			case "Source/S3":
				outputs, unknown = 1, cpOnlyKeys(a.config, "S3Bucket", "S3ObjectKey", "PollForSourceChanges", "AllowOverrideForS3ObjectKey")
				override := a.config["AllowOverrideForS3ObjectKey"]
				if a.config["S3Bucket"] == "" || a.config["S3ObjectKey"] == "" || override != "" && override != "true" && override != "false" {
					return refuse("source action %s needs S3Bucket and S3ObjectKey, and AllowOverrideForS3ObjectKey is true or false.", a.name)
				}
				if !cpObjectKey(a.config["S3ObjectKey"]) {
					return refuse("S3ObjectKey of action %s is not printable UTF-8 of at most 1024 bytes.", a.name)
				}
				if a.config["PollForSourceChanges"] != "false" {
					return refuse("source action %s must set PollForSourceChanges to false, because the simulator never polls for source changes.", a.name)
				}
			case cpConnectionSource:
				outputs, unknown = 1, cpOnlyKeys(a.config, "ConnectionArn", "FullRepositoryId", "BranchName", "OutputArtifactFormat", "DetectChanges")
				if reason := cpConnectionRefusal(a); reason != "" {
					return refuse("in action %s, %s.", a.name, reason)
				}
			case "Deploy/S3":
				inputs, unknown = 1, cpOnlyKeys(a.config, "BucketName", "Extract", "ObjectKey")
				if a.config["BucketName"] == "" || a.config["Extract"] != "false" || a.config["ObjectKey"] == "" {
					return refuse("deploy action %s needs BucketName, Extract false and ObjectKey; extraction is not simulated.", a.name)
				}
				if !cpObjectKey(a.config["ObjectKey"]) {
					return refuse("ObjectKey of action %s is not printable UTF-8 of at most 1024 bytes.", a.name)
				}
			case "Build/CodeBuild", "Test/CodeBuild":
				inputs, outputs = 1, min(len(a.outputs), 1)
				unknown = cpOnlyKeys(a.config, "ProjectName", "PrimarySource", "BatchEnabled", "CombineArtifacts", "BuildspecOverride", "EnvironmentVariables")
				if reason := cpBuildRefusal(a); reason != "" {
					return refuse("in action %s, %s.", a.name, reason)
				}
			default:
				a.timeout, unknown = cpApprovalDefaultMin, cpOnlyKeys(a.config, "CustomData", "ExternalEntityLink")
				if timed {
					a.timeout = timeout
				}
			}
			if unknown != "" {
				return refuse("action %s sets %s, which is not simulated.", a.name, unknown)
			}
			if len(a.inputs) != inputs || len(a.outputs) != outputs {
				return refuse("action %s needs %d input and %d output artifacts.", a.name, inputs, outputs)
			}
			stage.actions = append(stage.actions, a)
		}
		sort.SliceStable(stage.actions, func(i, j int) bool { return stage.actions[i].runOrder < stage.actions[j].runOrder })
		for i, a := range stage.actions {
			if err := cpReferences(a, namespaces); err != nil {
				return nil, err
			}
			for _, name := range a.inputs {
				if !produced[name] {
					return refuse("input artifact %s of action %s is not the output of an earlier action.", name, a.name)
				}
			}
			// Outputs and variables reach only a later runOrder or stage.
			if last := i+1 == len(stage.actions); last || stage.actions[i+1].runOrder != a.runOrder {
				for j := i; j >= 0 && stage.actions[j].runOrder == a.runOrder; j-- {
					if space := stage.actions[j].namespace; space != "" {
						if namespaces[space] || space == "codepipeline" || space == "variables" {
							return refuse("the namespace %s of action %s is reserved or declared twice.", space, stage.actions[j].name)
						}
						namespaces[space] = true
					}
					for _, name := range stage.actions[j].outputs {
						if produced[name] {
							return refuse("output artifact %s is declared twice.", name)
						}
						produced[name] = true
					}
				}
			}
		}
		p.stages = append(p.stages, stage)
	}
	if reason := p.cpTriggers(doc); reason != "" {
		return refuse("%s", reason)
	}
	return p, nil
}

type cpExec struct {
	seq, version, start, update int64
	id, mode, status, place     string
	ending, trigger, triggered  string
	stage                       int
	stopReason                  sql.NullString
}

const cpExecColumns = "seq,id,version,mode,status,stage,place,ending,stop_reason,trigger_detail,trigger_type,start_ms,update_ms"

func cpScanExec(s scanner) (cpExec, error) {
	var e cpExec
	err := s.Scan(&e.seq, &e.id, &e.version, &e.mode, &e.status, &e.stage, &e.place, &e.ending, &e.stopReason, &e.trigger, &e.triggered, &e.start, &e.update)
	return e, err
}

func (q *request) cpActive(tx *sql.Tx, arn string) ([]cpExec, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+cpExecColumns+" FROM aws_codepipeline_executions WHERE pipeline=? AND place<>'done' ORDER BY seq", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cpExec
	for rows.Next() {
		e, err := cpScanExec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// cpHistoryCutoff is the start time at or before which a finished execution
// has left the documented 12 months of history.
func (q *request) cpHistoryCutoff() int64 {
	return q.now().AddDate(0, -cpHistoryMonths, 0).UnixMilli()
}

// cpPruneHistory runs after all transitions for the request. An approval
// that expires now can already be outside the history retention period.
func (q *request) cpPruneHistory(tx *sql.Tx, arn string) error {
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' AND start_ms<=?", arn, q.cpHistoryCutoff()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(q.ctx, `DELETE FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' AND seq NOT IN
 (SELECT seq FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' ORDER BY seq DESC LIMIT ?)`, arn, arn, cpKeptExecutions); err != nil {
		return err
	}
	return nil
}

// cpAdvance fails expired approvals, ends the actions of ended builds, moves the executions to rest under
// their stage locks and trims history in the same transaction.
func (q *request) cpAdvance(tx *sql.Tx, r row) error {
	now := q.now().UnixMilli()
	if err := q.cpExpire(tx, r.ARN, now); err != nil {
		return err
	}
	if err := q.cpEndBuilds(tx, r.ARN, now); err != nil {
		return err
	}
	plan, planErr := cpPlanOf(r.Document, q.region)
	for {
		active, err := q.cpActive(tx, r.ARN)
		if err != nil {
			return err
		}
		changed := false
		waiting := map[int][]cpExec{}
		for i := range active {
			if active[i].place == "waiting" {
				waiting[active[i].stage] = append(waiting[active[i].stage], active[i])
				continue
			}
			moved, err := q.cpRunStage(tx, plan, &active[i], now)
			if err != nil {
				return err
			}
			changed = changed || moved
		}
		if changed {
			continue
		}
		if len(waiting) > 0 && planErr != nil {
			return errors.New("an execution waits in a pipeline that cannot run")
		}
		positions := make([]int, 0, len(waiting))
		for position := range waiting {
			positions = append(positions, position)
		}
		sort.Ints(positions)
		for _, position := range positions {
			queue := waiting[position]
			if plan.mode == "SUPERSEDED" && len(queue) > 1 {
				// A more recent execution overtakes the ones waiting in front of a stage.
				for _, older := range queue[:len(queue)-1] {
					if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET status='Superseded',place='done',update_ms=? WHERE seq=? AND place='waiting'", now, older.seq)); err != nil {
						return err
					}
				}
				queue, changed = queue[len(queue)-1:], true
			}
			stage := plan.stages[position].name
			var locked int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_stage_runs WHERE pipeline=? AND stage=? AND status IN ('InProgress','Stopping')", r.ARN, stage).Scan(&locked); err != nil {
				return err
			}
			if locked > 0 {
				continue
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_codepipeline_stage_runs(execution,pipeline,stage,status) VALUES(?,?,?,'InProgress')", queue[0].seq, r.ARN, stage)); err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET place='stage',update_ms=? WHERE seq=? AND place='waiting'", now, queue[0].seq)); err != nil {
				return err
			}
			changed = true
		}
		if !changed {
			return q.cpPruneHistory(tx, r.ARN)
		}
	}
}

// cpExpire fails every open approval whose deadline has passed, at its deadline.
func (q *request) cpExpire(tx *sql.Tx, arn string, now int64) error {
	rows, err := tx.QueryContext(q.ctx, "SELECT seq,deadline_ms,detail FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND deadline_ms<=? ORDER BY seq", arn, now)
	if err != nil {
		return err
	}
	type due struct {
		seq, deadline int64
		detail        string
	}
	var expired []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.seq, &d.deadline, &d.detail); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, d := range expired {
		detail, err := cpFailedDetail(d.detail, "JobFailed", "The approval action timed out before a response was submitted.")
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_actions SET status='Failed',update_ms=?,detail=? WHERE seq=? AND status='InProgress'", d.deadline, detail, d.seq)); err != nil {
			return err
		}
	}
	return nil
}

func cpDetail(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var detail map[string]any
	if err := decoder.Decode(&detail); err != nil || detail == nil {
		return nil, errors.New("invalid stored action execution")
	}
	return detail, nil
}

// cpFailedDetail records the error of a failed action in its stored output.
func cpFailedDetail(text, code, message string) (string, error) {
	detail, err := cpDetail(text)
	if err != nil {
		return "", err
	}
	detail["output"] = map[string]any{"executionResult": map[string]any{"errorDetails": map[string]any{"code": code, "message": message}}}
	encoded, err := json.Marshal(detail)
	return string(encoded), err
}

// cpRunStage moves one execution inside its stage: it waits while an action
// is in progress, ends a stopped, cancelled or failed execution, and
// otherwise starts the next runOrder or leaves the stage.
func (q *request) cpRunStage(tx *sql.Tx, plan *cpPlan, e *cpExec, now int64) (bool, error) {
	var run int64
	if err := tx.QueryRowContext(q.ctx, "SELECT seq FROM aws_codepipeline_stage_runs WHERE execution=? AND status IN ('InProgress','Stopping')", e.seq).Scan(&run); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT action,status FROM aws_codepipeline_actions WHERE execution=? AND stage=(SELECT stage FROM aws_codepipeline_stage_runs WHERE seq=?)", e.seq, run)
	if err != nil {
		return false, err
	}
	ran, failed := map[string]bool{}, false
	for rows.Next() {
		var name, status string
		if err := rows.Scan(&name, &status); err != nil {
			rows.Close()
			return false, err
		}
		if status == "InProgress" {
			rows.Close()
			return false, nil
		}
		ran[name], failed = true, failed || status != "Succeeded"
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	finish := func(stage, execution string) (bool, error) {
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_stage_runs SET status=? WHERE seq=?", stage, run)); err != nil {
			return false, err
		}
		return true, exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET status=?,place='done',update_ms=? WHERE seq=? AND place='stage'", execution, now, e.seq))
	}
	switch {
	case e.ending == "stop":
		return finish("Stopped", "Stopped")
	case e.ending == "cancel":
		return finish("Cancelled", "Cancelled")
	case failed:
		if e.stage < len(plan.stages) && plan.stages[e.stage].retry != "" {
			if retried, err := q.cpRetry(tx, e, plan.stages[e.stage], now); err != nil || retried {
				return retried, err
			}
		}
		return finish("Failed", "Failed")
	}
	// An execution that is neither stopped nor cancelled runs the current
	// declaration, which StartPipelineExecution accepted.
	stage := plan.stages[e.stage]
	var group []cpAction
	for _, a := range stage.actions {
		if ran[a.name] {
			continue
		}
		if len(group) > 0 && a.runOrder != group[0].runOrder {
			break
		}
		group = append(group, a)
	}
	if len(group) == 0 {
		if e.stage == len(plan.stages)-1 {
			return finish("Succeeded", "Succeeded")
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_stage_runs SET status='Succeeded' WHERE seq=?", run)); err != nil {
			return false, err
		}
		return true, exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET place='waiting',stage=stage+1,update_ms=? WHERE seq=? AND place='stage'", now, e.seq))
	}
	for _, a := range group {
		if err := q.cpRunAction(tx, plan, e, stage.name, a, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

// cpRetry takes the actions that a failed stage runs again out of its way. A
// stage has one automatic retry in an execution.
func (q *request) cpRetry(tx *sql.Tx, e *cpExec, stage cpStage, now int64) (bool, error) {
	var before int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_retried_actions WHERE execution=? AND stage=?", e.seq, stage.name).Scan(&before); err != nil || before > 0 {
		return false, err
	}
	const again = " aws_codepipeline_actions WHERE execution=? AND stage=? AND (?='ALL_ACTIONS' OR status<>'Succeeded')"
	const columns = "seq,id,execution,pipeline,stage,action,status,start_ms,update_ms,deadline_ms,token,answered,summary,updated_by,detail"
	for _, statement := range []string{"INSERT INTO aws_codepipeline_retried_actions(" + columns + ") SELECT " + columns + " FROM" + again, "DELETE FROM" + again} {
		if _, err := tx.ExecContext(q.ctx, statement, e.seq, stage.name, stage.retry); err != nil {
			return false, err
		}
	}
	return true, exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?", now, e.seq))
}

type cpResult struct {
	code, message string // a failed action when code is set
	artifacts     []any
	variables     map[string]any
	revision      map[string]any
}

// record adds the result to a stored action and returns its status.
func (r cpResult) record(detail map[string]any) string {
	output := map[string]any{}
	detail["output"] = output
	if r.code != "" {
		output["executionResult"] = map[string]any{"errorDetails": map[string]any{"code": r.code, "message": r.message}}
		return "Failed"
	}
	output["outputArtifacts"] = append([]any{}, r.artifacts...)
	if r.variables != nil {
		output["outputVariables"] = r.variables
	}
	if r.revision != nil {
		detail["revision"] = r.revision
	}
	return "Succeeded"
}

func cpFailed(code, format string, args ...any) cpResult {
	return cpResult{code: code, message: fmt.Sprintf(format, args...)}
}

func cpS3ARN(bucket, key string) string {
	if key == "" {
		return "arn:aws:s3:::" + bucket
	}
	return "arn:aws:s3:::" + bucket + "/" + key
}

func cpArtifact(name, bucket, key string) map[string]any {
	return map[string]any{"name": name, "s3location": map[string]any{"bucket": bucket, "key": key}}
}

// cpArtifacts returns where the output artifacts of an execution were stored.
func (q *request) cpArtifacts(tx *sql.Tx, execution int64) (map[string]map[string]any, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT detail FROM aws_codepipeline_actions WHERE execution=? AND status='Succeeded' ORDER BY seq", execution)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]any{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		detail, err := cpDetail(text)
		if err != nil {
			return nil, err
		}
		for _, item := range cpList(cpObject(detail["output"])["outputArtifacts"]) {
			artifact := cpObject(item)
			out[cpText(artifact["name"])] = artifact
		}
	}
	return out, rows.Err()
}

// cpRunAction starts one action. S3 actions complete inside the transaction;
// a manual approval stays in progress with a token and a deadline, a build until
// it ends, and a source with a connection until its repository was read.
func (q *request) cpRunAction(tx *sql.Tx, plan *cpPlan, e *cpExec, stage string, a cpAction, now int64) error {
	id := newID("uuid", "")
	if q.e.cfg.CodePipelineS3 == nil {
		return errors.New("the CodePipeline local S3 bridge is not configured")
	}
	configuration, resolved := map[string]any{}, map[string]any{}
	for key, value := range a.config {
		configuration[key] = value
	}
	config, missing, err := q.cpResolve(tx, e, a.config)
	if err != nil {
		return err
	}
	a.config = config
	for key, value := range config {
		resolved[key] = value
	}
	stored, err := q.cpArtifacts(tx, e.seq)
	if err != nil {
		return err
	}
	inputs := []any{}
	for _, name := range a.inputs {
		// The plan guarantees that an earlier, succeeded action produced it.
		inputs = append(inputs, stored[name])
	}
	input := map[string]any{
		"actionTypeId":  map[string]any{"category": a.category, "owner": "AWS", "provider": a.provider, "version": "1"},
		"configuration": configuration, "resolvedConfiguration": resolved, "region": q.region, "inputArtifacts": inputs,
	}
	if a.namespace != "" {
		input["namespace"] = a.namespace
	}
	detail := map[string]any{"input": input, "output": map[string]any{}}
	status := "InProgress"
	var token, deadline any
	var result *cpResult // of an action that has ended
	switch {
	case missing != "":
		failed := cpFailed("ConfigurationError", "The variable %s was not produced by an earlier action.", missing)
		result = &failed
	case a.category == "Approval":
		token, deadline = newID("uuid", ""), now+a.timeout*60_000
	case a.kind() == cpConnectionSource:
		fetch, failed, err := q.cpPlanFetch(tx, plan, e, a)
		if err != nil {
			return err
		}
		if result = failed; failed == nil {
			detail["fetch"] = fetch
			q.cpFetches = append(q.cpFetches, cpFetchOrder{pipeline: plan.name, id: id, action: a.name, fetch: *fetch})
		}
	case a.category == "Source":
		ended, err := q.cpSource(tx, plan, a)
		if err != nil {
			return err
		}
		result = &ended
	case a.category == "Deploy":
		ended, err := q.cpDeploy(tx, plan, a, cpObject(cpObject(inputs[0])["s3location"]))
		if err != nil {
			return err
		}
		result = &ended
	default:
		build, artifacts, failed, err := q.cpBuild(tx, plan, e, a, cpObject(inputs[0]))
		if err != nil {
			return err
		}
		if result = failed; failed == nil {
			detail["artifacts"] = artifacts
			detail["output"] = map[string]any{"executionResult": map[string]any{"externalExecutionId": build}}
		}
	}
	if result != nil {
		status = result.record(detail)
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_codepipeline_actions(id,execution,pipeline,stage,action,status,start_ms,update_ms,deadline_ms,token,detail)
 VALUES(?,?,(SELECT pipeline FROM aws_codepipeline_executions WHERE seq=?),?,?,?,?,?,?,?,?)`, id, e.seq, e.seq, stage, a.name, status, now, now, deadline, token, string(encoded))); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?", now, e.seq)
	return err
}

// cpDecide returns the policy evaluator of the pipeline role, or the failure
// of an action that cannot assume it.
func (q *request) cpDecide(tx *sql.Tx, plan *cpPlan) (func(action, resource string) string, *cpResult, error) {
	decide, err := q.e.cfg.CodePipelineS3.Role(context.WithValue(q.ctx, pipelineARNKey{}, q.cpARN(plan.name)), tx, plan.role)
	if errors.Is(err, ErrCodePipelineRole) {
		failed := cpFailed("PermissionError", "The pipeline role %s does not exist in the local IAM store or does not trust %s.", plan.role, cpServicePrincipalName)
		return nil, &failed, nil
	}
	return decide, nil, err
}

// cpRole is cpDecide for the objects of Amazon S3.
func (q *request) cpRole(tx *sql.Tx, plan *cpPlan) (func(action, bucket, key string) bool, *cpResult, error) {
	decide, refused, err := q.cpDecide(tx, plan)
	if err != nil || refused != nil {
		return nil, refused, err
	}
	return func(action, bucket, key string) bool { return decide(action, cpS3ARN(bucket, key)) == "allowed" }, nil, nil
}

func cpDenied(plan *cpPlan, action, bucket, key string) cpResult {
	return cpFailed("PermissionError", "The policy of the pipeline role %s does not allow %s on %s.", plan.role, action, cpS3ARN(bucket, key))
}

// cpWrite stores one object under a savepoint, so a refused write leaves the
// bucket exactly as it was.
func (q *request) cpWrite(tx *sql.Tx, bucket, key string, data []byte) (*cpResult, error) {
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT cp_write"); err != nil {
		return nil, err
	}
	err := q.e.cfg.CodePipelineS3.Write(q.ctx, tx, q.region, bucket, key, data)
	var failed *cpResult
	switch {
	case errors.Is(err, ErrCodePipelineBucketMissing):
		result := cpFailed("ConfigurationError", "The bucket %s does not exist in this Region.", bucket)
		failed = &result
	case errors.Is(err, ErrCodePipelineKeyInvalid):
		result := cpFailed("ConfigurationError", "The object key for bucket %s is not printable UTF-8 of at most 1024 bytes.", bucket)
		failed = &result
	case errors.Is(err, ErrCodePipelineStoreFull):
		result := cpFailed("JobFailed", "The local S3 store refused the object %s in bucket %s.", key, bucket)
		failed = &result
	case err != nil:
		return nil, err
	}
	if failed != nil {
		if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO cp_write"); err != nil {
			return nil, err
		}
	}
	_, err = tx.ExecContext(q.ctx, "RELEASE cp_write")
	return failed, err
}

// cpSource copies the current version of the source object into the artifact
// bucket and reports its version ID and ETag as the source revision.
func (q *request) cpSource(tx *sql.Tx, plan *cpPlan, a cpAction) (cpResult, error) {
	bridge := q.e.cfg.CodePipelineS3
	bucket, key := a.config["S3Bucket"], a.config["S3ObjectKey"]
	allowed, refused, err := q.cpRole(tx, plan)
	if err != nil || refused != nil {
		return cpValue(refused), err
	}
	for _, check := range [][2]string{{"s3:GetBucketVersioning", ""}, {"s3:GetObject", key}, {"s3:GetObjectVersion", key}} {
		if !allowed(check[0], bucket, check[1]) {
			return cpDenied(plan, check[0], bucket, check[1]), nil
		}
	}
	versioned, err := bridge.Versioned(q.ctx, tx, q.region, bucket)
	if errors.Is(err, ErrCodePipelineBucketMissing) {
		return cpFailed("ConfigurationError", "The source bucket %s does not exist in this Region.", bucket), nil
	}
	if err != nil {
		return cpResult{}, err
	}
	if !versioned {
		return cpFailed("ConfigurationError", "The source bucket %s does not have versioning enabled.", bucket), nil
	}
	object, err := bridge.Read(q.ctx, tx, q.region, bucket, key)
	if errors.Is(err, ErrCodePipelineObjectMissing) {
		return cpFailed("ConfigurationError", "The source object %s does not exist in bucket %s.", key, bucket), nil
	}
	if err != nil {
		return cpResult{}, err
	}
	artifact := cpArtifactKey(plan, a.outputs[0])
	if !allowed("s3:PutObject", plan.bucket, artifact) {
		return cpDenied(plan, "s3:PutObject", plan.bucket, artifact), nil
	}
	failed, err := q.cpWrite(tx, plan.bucket, artifact, object.Data)
	if err != nil || failed != nil {
		return cpValue(failed), err
	}
	etag := strings.Trim(object.ETag, `"`)
	return cpResult{
		artifacts: []any{cpArtifact(a.outputs[0], plan.bucket, artifact)},
		variables: map[string]any{"BucketName": bucket, "ObjectKey": key, "VersionId": object.VersionID, "ETag": etag},
		revision: map[string]any{"name": a.outputs[0], "revisionId": object.VersionID, "revisionChangeIdentifier": etag,
			"created": object.Modified.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)},
	}, nil
}

// cpDeploy copies a stored artifact to the deploy bucket and key.
func (q *request) cpDeploy(tx *sql.Tx, plan *cpPlan, a cpAction, location map[string]any) (cpResult, error) {
	from, artifact := cpText(location["bucket"]), cpText(location["key"])
	bucket, key := a.config["BucketName"], a.config["ObjectKey"]
	allowed, refused, err := q.cpRole(tx, plan)
	if err != nil || refused != nil {
		return cpValue(refused), err
	}
	if !allowed("s3:GetObject", from, artifact) {
		return cpDenied(plan, "s3:GetObject", from, artifact), nil
	}
	if !allowed("s3:PutObject", bucket, key) {
		return cpDenied(plan, "s3:PutObject", bucket, key), nil
	}
	object, err := q.e.cfg.CodePipelineS3.Read(q.ctx, tx, q.region, from, artifact)
	if errors.Is(err, ErrCodePipelineObjectMissing) || errors.Is(err, ErrCodePipelineBucketMissing) {
		return cpFailed("JobFailed", "The input artifact %s is no longer in the artifact bucket %s.", a.inputs[0], from), nil
	}
	if err != nil {
		return cpResult{}, err
	}
	failed, err := q.cpWrite(tx, bucket, key, object.Data)
	return cpValue(failed), err
}

func cpValue(result *cpResult) cpResult {
	if result == nil {
		return cpResult{}
	}
	return *result
}

func cpArtifactKey(plan *cpPlan, name string) string {
	return cpPrefix(plan.name, 20) + "/" + cpPrefix(name, 10) + "/" + newID("hex:32", "")
}

// cpPrefix shortens a name for an artifact key as AWS does. The policies of
// roles name keys such as MyPipeline/SourceArti/*.
func cpPrefix(name string, limit int) string { return name[:min(len(name), limit)] }
