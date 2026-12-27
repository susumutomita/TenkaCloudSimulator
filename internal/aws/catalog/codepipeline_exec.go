package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// cpStartInput refuses the members of StartPipelineExecution that would
// change what runs and that the local engine does not apply.
func cpStartInput(input map[string]any) error {
	if cpSet(input["variables"]) || cpSet(input["sourceRevisions"]) {
		return invalid("The simulator starts the declared source only; variables and sourceRevisions are not simulated.")
	}
	return nil
}

func cpActionFilter(input map[string]any) error {
	if _, sent := cpObject(input["filter"])["latestInPipelineExecution"]; sent {
		return invalid("The latestInPipelineExecution filter is not simulated; filter by pipelineExecutionId.")
	}
	return nil
}

// cpWith runs one request on a pipeline brought to rest at the engine clock.
// The caller has already been authorized; everything is read and written in
// one transaction, so a deleted pipeline or execution answers not found.
func (q *request) cpWith(name string, use func(tx *sql.Tx, r row) error) error {
	arn := q.cpARN(name)
	return q.cpCommit(func(tx *sql.Tx) error {
		r, err := cpFind(tx, arn)
		if err != nil {
			return err
		}
		if err := q.cpAdvance(tx, r); err != nil {
			return err
		}
		return use(tx, r)
	})
}

func cpTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func cpStart(q *request) (map[string]any, error) {
	name := cpText(q.input["name"])
	if err := q.authorize(q.cpARN(name)); err != nil {
		return nil, err
	}
	var token any
	if sent, ok := q.input["clientRequestToken"].(string); ok {
		token = sent
	}
	var id string
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		if token != nil {
			// A repeated request token names the execution it started.
			err := tx.QueryRowContext(q.ctx, "SELECT id FROM aws_codepipeline_executions WHERE pipeline=? AND token=?", r.ARN, token).Scan(&id)
			if err == nil || !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// Only a new execution needs the current declaration to be runnable.
		plan, err := cpPlanOf(r.Document, q.region)
		if err != nil {
			return err
		}
		if plan.mode == "QUEUED" {
			var active int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_executions WHERE pipeline=? AND place<>'done'", r.ARN).Scan(&active); err != nil {
				return err
			}
			if active >= cpMaxQueuedExecutions {
				return &fault{kind: "limit", code: "ConcurrentPipelineExecutionsLimitExceededException", message: "The pipeline has reached the limit of 50 concurrent executions."}
			}
		}
		id = newID("uuid", "")
		version, _ := cpInt(r.Document["version"])
		now := q.now().UnixMilli()
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_codepipeline_executions(id,pipeline,version,mode,status,stage,place,trigger_detail,token,start_ms,update_ms)
 VALUES(?,?,?,?,'InProgress',0,'waiting',?,?,?,?)`, id, r.ARN, version, plan.mode, q.cpCaller(), token, now, now)); err != nil {
			return err
		}
		return q.cpAdvance(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"pipelineExecutionId": id}, nil
}

func cpStop(q *request) (map[string]any, error) {
	name, id := cpText(q.input["pipelineName"]), cpText(q.input["pipelineExecutionId"])
	if err := q.authorize(q.cpARN(name)); err != nil {
		return nil, err
	}
	abandon, _ := q.input["abandon"].(bool)
	var reason any
	if sent, ok := q.input["reason"].(string); ok {
		reason = sent
	}
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		e, err := cpScanExec(tx.QueryRowContext(q.ctx, "SELECT "+cpExecColumns+" FROM aws_codepipeline_executions WHERE pipeline=? AND id=?", r.ARN, id))
		if errors.Is(err, sql.ErrNoRows) || err == nil && e.place == "done" {
			// StopPipelineExecution models no not-found exception for an execution.
			return &fault{kind: "conflict", code: "PipelineExecutionNotStoppableException", message: "The pipeline execution is not in progress in this pipeline."}
		}
		if err != nil {
			return err
		}
		if e.status == "Stopping" && !abandon {
			return &fault{kind: "conflict", code: "DuplicatedStopRequestException", message: "The pipeline execution is already in a Stopping state; it can only be abandoned."}
		}
		now := q.now().UnixMilli()
		if e.place == "waiting" {
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET status='Stopped',place='done',ending='stop',stop_reason=?,update_ms=? WHERE seq=?", reason, now, e.seq)); err != nil {
				return err
			}
			return q.cpPruneHistory(tx, r.ARN)
		}
		if abandon {
			if _, err := tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_actions SET status='Abandoned',update_ms=? WHERE execution=? AND status='InProgress'", now, e.seq); err != nil {
				return err
			}
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET status='Stopping',ending='stop',stop_reason=coalesce(?,stop_reason),update_ms=? WHERE seq=?", reason, now, e.seq)); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_stage_runs SET status='Stopping' WHERE execution=? AND status IN ('InProgress','Stopping')", e.seq)); err != nil {
			return err
		}
		// With nothing in progress the execution is Stopped at once and the
		// stage takes the next waiting execution.
		return q.cpAdvance(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"pipelineExecutionId": id}, nil
}

// cpRevisions returns the source revisions an execution recorded, in action order.
func (q *request) cpRevisions(tx *sql.Tx, execution int64) ([]any, []any, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT action,detail FROM aws_codepipeline_actions WHERE execution=? ORDER BY seq", execution)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	artifacts, sources := []any{}, []any{}
	for rows.Next() {
		var action, text string
		if err := rows.Scan(&action, &text); err != nil {
			return nil, nil, err
		}
		detail, err := cpDetail(text)
		if err != nil {
			return nil, nil, err
		}
		if revision := cpObject(detail["revision"]); revision != nil {
			artifacts = append(artifacts, revision)
			sources = append(sources, map[string]any{"actionName": action, "revisionId": revision["revisionId"]})
		}
	}
	return artifacts, sources, rows.Err()
}

func cpTrigger(e cpExec) map[string]any {
	return map[string]any{"triggerType": "StartPipelineExecution", "triggerDetail": e.trigger}
}

func cpGetExecution(q *request) (map[string]any, error) {
	name, id := cpText(q.input["pipelineName"]), cpText(q.input["pipelineExecutionId"])
	if err := q.authorize(q.cpARN(name)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		e, err := cpScanExec(tx.QueryRowContext(q.ctx, "SELECT "+cpExecColumns+" FROM aws_codepipeline_executions WHERE pipeline=? AND id=?", r.ARN, id))
		if errors.Is(err, sql.ErrNoRows) {
			return cpMissing("PipelineExecutionNotFoundException", "The pipeline execution does not exist in the history of this pipeline.")
		}
		if err != nil {
			return err
		}
		artifacts, _, err := q.cpRevisions(tx, e.seq)
		out = map[string]any{"pipelineExecution": map[string]any{"pipelineName": name, "pipelineVersion": e.version, "pipelineExecutionId": e.id,
			"status": e.status, "artifactRevisions": artifacts, "trigger": cpTrigger(e), "executionMode": e.mode, "executionType": "STANDARD"}}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(out)
}

// cpPage reads the page size and the sequence number a token continues below.
func (q *request) cpPage(scope string) (int64, int64, error) {
	limit := int64(cpDefaultPage)
	if sent, ok := q.input["maxResults"].(int64); ok {
		limit = sent
	}
	after := int64(0)
	if token, sent := q.input["nextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok || after < 1 {
			return 0, 0, &fault{kind: "token", message: "The nextToken does not belong to this request."}
		}
	}
	return limit, after, nil
}

func cpListExecutions(q *request) (map[string]any, error) {
	name := cpText(q.input["pipelineName"])
	arn := q.cpARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	scope := arn + "\x00" + fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := q.cpPage(scope)
	if err != nil {
		return nil, err
	}
	stage := cpText(cpObject(cpObject(q.input["filter"])["succeededInStage"])["stageName"])
	out := map[string]any{}
	err = q.cpWith(name, func(tx *sql.Tx, r row) error {
		current, _ := cpInt(r.Document["version"])
		rows, err := tx.QueryContext(q.ctx, "SELECT "+cpExecColumns+` FROM aws_codepipeline_executions e WHERE pipeline=? AND (?=0 OR seq<?)
 AND (?='' OR version=? AND EXISTS(SELECT 1 FROM aws_codepipeline_stage_runs s WHERE s.execution=e.seq AND s.stage=? AND s.status='Succeeded'))
 ORDER BY seq DESC LIMIT ?`, r.ARN, after, after, stage, current, stage, limit+1)
		if err != nil {
			return err
		}
		var page []cpExec
		for rows.Next() {
			e, err := cpScanExec(rows)
			if err != nil {
				rows.Close()
				return err
			}
			page = append(page, e)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if int64(len(page)) > limit {
			page = page[:limit]
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, page[limit-1].seq)
		}
		summaries := []any{}
		for _, e := range page {
			_, sources, err := q.cpRevisions(tx, e.seq)
			if err != nil {
				return err
			}
			summary := map[string]any{"pipelineExecutionId": e.id, "status": e.status, "startTime": cpTime(e.start), "lastUpdateTime": cpTime(e.update),
				"sourceRevisions": sources, "trigger": cpTrigger(e), "executionMode": e.mode, "executionType": "STANDARD"}
			if e.stopReason.Valid {
				summary["stopTrigger"] = map[string]any{"reason": e.stopReason.String}
			}
			summaries = append(summaries, summary)
		}
		out["pipelineExecutionSummaries"] = summaries
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(out)
}

type cpActionRow struct {
	seq, start, update, version        int64
	id, execution, stage, action       string
	status, summary, updatedBy, detail string
	token                              sql.NullString
}

const cpActionColumns = "a.seq,a.id,e.id,e.version,a.stage,a.action,a.status,a.start_ms,a.update_ms,a.token,a.summary,a.updated_by,a.detail"

func cpScanAction(s scanner) (cpActionRow, error) {
	var a cpActionRow
	err := s.Scan(&a.seq, &a.id, &a.execution, &a.version, &a.stage, &a.action, &a.status, &a.start, &a.update, &a.token, &a.summary, &a.updatedBy, &a.detail)
	return a, err
}

func (q *request) cpActionRows(tx *sql.Tx, query string, args ...any) ([]cpActionRow, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+cpActionColumns+" FROM aws_codepipeline_actions a JOIN aws_codepipeline_executions e ON e.seq=a.execution "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cpActionRow
	for rows.Next() {
		a, err := cpScanAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func cpState(q *request) (map[string]any, error) {
	name := cpText(q.input["name"])
	if err := q.authorize(q.cpARN(name)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		current, _ := cpInt(r.Document["version"])
		latest, err := q.cpActionRows(tx, "WHERE a.pipeline=? AND a.seq IN (SELECT max(seq) FROM aws_codepipeline_actions WHERE pipeline=? GROUP BY stage,action)", r.ARN, r.ARN)
		if err != nil {
			return err
		}
		actions := map[[2]string]cpActionRow{}
		for _, a := range latest {
			actions[[2]string{a.stage, a.action}] = a
		}
		rows, err := tx.QueryContext(q.ctx, `SELECT s.stage,e.id,s.status FROM aws_codepipeline_stage_runs s JOIN aws_codepipeline_executions e ON e.seq=s.execution
 WHERE s.pipeline=? AND s.seq IN (SELECT max(seq) FROM aws_codepipeline_stage_runs WHERE pipeline=? GROUP BY stage)`, r.ARN, r.ARN)
		if err != nil {
			return err
		}
		runs := map[string]map[string]any{}
		for rows.Next() {
			var stage, id, status string
			if err := rows.Scan(&stage, &id, &status); err != nil {
				rows.Close()
				return err
			}
			runs[stage] = map[string]any{"pipelineExecutionId": id, "status": status}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		active, err := q.cpActive(tx, r.ARN)
		if err != nil {
			return err
		}
		states := []any{}
		for position, item := range cpList(r.Document["stages"]) {
			declared := cpObject(item)
			stage := cpText(declared["name"])
			state := map[string]any{"stageName": stage}
			if position > 0 {
				// No operation that disables a transition is bound.
				state["inboundTransitionState"] = map[string]any{"enabled": true}
			}
			if run := runs[stage]; run != nil {
				state["latestExecution"] = run
			}
			inbound := []any{}
			for _, e := range active {
				if e.place == "waiting" && e.stage == position {
					inbound = append(inbound, map[string]any{"pipelineExecutionId": e.id, "status": e.status})
				}
			}
			if len(inbound) > 0 && cpText(r.Document["executionMode"]) == "QUEUED" {
				state["inboundExecutions"] = inbound
			} else if len(inbound) > 0 {
				state["inboundExecution"] = inbound[0]
			}
			actionStates := []any{}
			for _, entry := range cpList(declared["actions"]) {
				action := cpText(cpObject(entry)["name"])
				actionState := map[string]any{"actionName": action}
				if a, ran := actions[[2]string{stage, action}]; ran {
					detail, err := cpDetail(a.detail)
					if err != nil {
						return err
					}
					execution := map[string]any{"actionExecutionId": a.id, "status": a.status, "lastStatusChange": cpTime(a.update)}
					if a.summary != "" {
						execution["summary"] = a.summary
					}
					if a.updatedBy != "" {
						execution["lastUpdatedBy"] = a.updatedBy
					}
					if a.token.Valid && a.status == "InProgress" {
						execution["token"] = a.token.String
					}
					result := cpObject(cpObject(detail["output"])["executionResult"])
					for _, member := range []string{"errorDetails", "externalExecutionId"} {
						if value := result[member]; value != nil {
							execution[member] = value
						}
					}
					actionState["latestExecution"] = execution
				}
				actionStates = append(actionStates, actionState)
			}
			state["actionStates"] = actionStates
			states = append(states, state)
		}
		out = map[string]any{"pipelineName": name, "pipelineVersion": current, "stageStates": states, "created": r.Document["created"], "updated": r.Document["updated"]}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(out)
}

func cpListActions(q *request) (map[string]any, error) {
	name := cpText(q.input["pipelineName"])
	arn := q.cpARN(name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	scope := arn + "\x00" + fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := q.cpPage(scope)
	if err != nil {
		return nil, err
	}
	execution, filtered := cpObject(q.input["filter"])["pipelineExecutionId"].(string)
	out := map[string]any{}
	byExecution := 0
	if filtered {
		byExecution = 1
	}
	err = q.cpWith(name, func(tx *sql.Tx, r row) error {
		if filtered {
			var found int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_executions WHERE pipeline=? AND id=?", r.ARN, execution).Scan(&found); err != nil {
				return err
			}
			if found == 0 {
				return cpMissing("PipelineExecutionNotFoundException", "The pipeline execution does not exist in the history of this pipeline.")
			}
		}
		page, err := q.cpActionRows(tx, "WHERE a.pipeline=? AND (?=0 OR a.seq<?) AND (?=0 OR e.id=?) ORDER BY a.seq DESC LIMIT ?", r.ARN, after, after, byExecution, execution, limit+1)
		if err != nil {
			return err
		}
		if int64(len(page)) > limit {
			page = page[:limit]
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, page[limit-1].seq)
		}
		details := []any{}
		for _, a := range page {
			stored, err := cpDetail(a.detail)
			if err != nil {
				return err
			}
			detail := map[string]any{"actionExecutionId": a.id, "pipelineVersion": a.version, "stageName": a.stage, "actionName": a.action,
				"startTime": cpTime(a.start), "lastUpdateTime": cpTime(a.update), "status": a.status, "input": stored["input"], "output": stored["output"]}
			if a.updatedBy != "" {
				detail["updatedBy"] = a.updatedBy
			}
			details = append(details, detail)
		}
		out["actionExecutionDetails"] = details
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(out)
}

// cpDeclares reports whether the current declaration has the stage and the action.
func cpDeclares(doc map[string]any, stage, action string) (bool, bool) {
	for _, item := range cpList(doc["stages"]) {
		if declared := cpObject(item); cpText(declared["name"]) == stage {
			for _, entry := range cpList(declared["actions"]) {
				if cpText(cpObject(entry)["name"]) == action {
					return true, true
				}
			}
			return true, false
		}
	}
	return false, false
}

func cpApprove(q *request) (map[string]any, error) {
	name, stage, action := cpText(q.input["pipelineName"]), cpText(q.input["stageName"]), cpText(q.input["actionName"])
	if err := q.authorize(q.cpARN(name) + "/" + stage + "/" + action); err != nil {
		return nil, err
	}
	result := cpObject(q.input["result"])
	summary, approved := cpText(result["summary"]), result["status"] == "Approved"
	now := q.now()
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		var seq, execution int64
		var status, text string
		var answered bool
		err := tx.QueryRowContext(q.ctx, "SELECT seq,execution,status,answered,detail FROM aws_codepipeline_actions WHERE pipeline=? AND stage=? AND action=? AND token=?",
			r.ARN, stage, action, q.input["token"]).Scan(&seq, &execution, &status, &answered, &text)
		if errors.Is(err, sql.ErrNoRows) {
			hasStage, hasAction := cpDeclares(r.Document, stage, action)
			switch {
			case !hasStage:
				return cpMissing("StageNotFoundException", "The pipeline has no stage with this name.")
			case !hasAction:
				return cpMissing("ActionNotFoundException", "The stage has no action with this name.")
			}
			return &fault{kind: "conflict", code: "InvalidApprovalTokenException", message: "The token does not name an approval request of this action."}
		}
		if err != nil {
			return err
		}
		if status != "InProgress" {
			if answered {
				return &fault{kind: "conflict", code: "ApprovalAlreadyCompletedException", message: "The approval action has already been approved or rejected."}
			}
			return &fault{kind: "conflict", code: "InvalidApprovalTokenException", message: "The approval request has expired or was abandoned."}
		}
		detail, err := cpDetail(text)
		if err != nil {
			return err
		}
		outcome := map[string]any{}
		status = "Succeeded"
		if !approved {
			status = "Failed"
			outcome["errorDetails"] = map[string]any{"code": "JobFailed", "message": "The approval action was rejected."}
		}
		if summary != "" {
			outcome["externalExecutionSummary"] = summary
		}
		detail["output"] = map[string]any{"executionResult": outcome}
		encoded, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_actions SET status=?,answered=1,summary=?,updated_by=?,update_ms=?,detail=? WHERE seq=? AND status='InProgress'",
			status, summary, q.cpCaller(), now.UnixMilli(), string(encoded), seq)); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?", now.UnixMilli(), execution)); err != nil {
			return err
		}
		return q.cpAdvance(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.cpProject(map[string]any{"approvedAt": now})
}
