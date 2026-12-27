package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The build and test actions of a pipeline, and the variables that an action
// takes from earlier ones. A build runs as a container build of its project and
// keeps the action in progress until it ends.

// cpReference is a variable in an action configuration: #{namespace.key}.
var cpReference = regexp.MustCompile(`#\{([A-Za-z0-9@_-]+)\.([^#{}]+)\}`)

// cpBuildVariables reads the EnvironmentVariables of a CodeBuild action as the
// environmentVariablesOverride of StartBuild.
func cpBuildVariables(text string) ([]any, error) {
	if text == "" {
		return nil, nil
	}
	var variables []struct {
		Name  string  `json:"name"`
		Value *string `json:"value"`
		Type  string  `json:"type"`
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&variables); err != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("EnvironmentVariables must be a JSON array of objects with name, value and type")
	}
	out := []any{}
	for _, v := range variables {
		if v.Type == "" {
			v.Type = "PLAINTEXT"
		}
		if v.Name == "" || v.Value == nil || !slices.Contains([]string{"PLAINTEXT", "PARAMETER_STORE", "SECRETS_MANAGER"}, v.Type) {
			return nil, errors.New("each of the EnvironmentVariables needs a name, a value and a known type")
		}
		out = append(out, map[string]any{"name": v.Name, "value": *v.Value, "type": v.Type})
	}
	return out, nil
}

// cpBuildRefusal names what a CodeBuild action declares and no build honours.
func cpBuildRefusal(a cpAction) string {
	for _, option := range []string{"BatchEnabled", "CombineArtifacts"} {
		if value := a.config[option]; value != "" && value != "false" {
			return option + " must be false, because batch builds are not simulated"
		}
	}
	if primary := a.config["PrimarySource"]; primary != "" && !slices.Contains(a.inputs, primary) {
		return "PrimarySource must name an input artifact"
	}
	if a.config["ProjectName"] == "" {
		return "ProjectName is required"
	}
	if strings.HasPrefix(a.config["BuildspecOverride"], "arn:") {
		return "BuildspecOverride cannot name an Amazon S3 object"
	}
	if _, err := cpBuildVariables(a.config["EnvironmentVariables"]); err != nil {
		return err.Error()
	}
	return ""
}

// cpReferences checks the variables of an action against the namespaces of the
// actions that end before it starts.
func cpReferences(a cpAction, namespaces map[string]bool) error {
	for key, value := range a.config {
		for _, reference := range cpReference.FindAllStringSubmatch(value, -1) {
			if reference[1] == "codepipeline" && reference[2] == "PipelineExecutionId" || namespaces[reference[1]] {
				continue
			}
			return invalid("The simulator cannot run this pipeline: action %s references the variable %s in %s, which no earlier action provides.", a.name, reference[0], key)
		}
		if strings.Contains(cpReference.ReplaceAllString(value, ""), "#{") {
			return invalid("The simulator cannot run this pipeline: action %s has a variable reference in %s that is not #{namespace.key}.", a.name, key)
		}
	}
	return nil
}

// cpResolve replaces the variables of an action configuration. The missing
// variable is returned if an earlier action did not produce it.
func (q *request) cpResolve(tx *sql.Tx, e *cpExec, config map[string]string) (resolved map[string]string, missing string, err error) {
	variables := map[string]map[string]any{}
	if slices.ContainsFunc(slices.Collect(maps.Values(config)), cpReference.MatchString) {
		rows, err := tx.QueryContext(q.ctx, "SELECT detail FROM aws_codepipeline_actions WHERE execution=? AND status='Succeeded'", e.seq)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				return nil, "", err
			}
			detail, err := cpDetail(text)
			if err != nil {
				return nil, "", err
			}
			variables[cpText(cpObject(detail["input"])["namespace"])] = cpObject(cpObject(detail["output"])["outputVariables"])
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, "", err
		}
	}
	variables["codepipeline"] = map[string]any{"PipelineExecutionId": e.id}
	resolved = map[string]string{}
	for key, value := range config {
		resolved[key] = cpReference.ReplaceAllStringFunc(value, func(reference string) string {
			parts := cpReference.FindStringSubmatch(reference)
			found, ok := variables[parts[1]][parts[2]].(string)
			if !ok {
				missing = reference
			}
			return found
		})
	}
	return resolved, missing, nil
}

// cpBuild admits the build of an action. It runs once the transaction has
// committed. The input artifact is its source, and the build itself stores the
// output artifact, both as the service role of the project.
func (q *request) cpBuild(tx *sql.Tx, plan *cpPlan, e *cpExec, a cpAction, source map[string]any) (id string, artifacts []any, failed *cpResult, err error) {
	fail := func(result cpResult) (string, []any, *cpResult, error) { return "", nil, &result, nil }
	if q.e.cfg.BuildContainers == nil {
		return fail(cpFailed("ConfigurationError", "The simulator was started without an engine for container builds."))
	}
	decide, refused, err := q.cpDecide(tx, plan)
	if err != nil || refused != nil {
		return "", nil, refused, err
	}
	project := a.config["ProjectName"]
	for _, action := range []string{"codebuild:StartBuild", "codebuild:BatchGetBuilds"} {
		if arn := q.cbProjectARN(project); decide(action, arn) != "allowed" {
			return fail(cpFailed("PermissionError", "The policy of the pipeline role %s does not allow %s on %s.", plan.role, action, arn))
		}
	}
	location := cpObject(source["s3location"])
	pipeline := &cbPipeline{name: plan.name, bucket: cpText(location["bucket"]), key: cpText(location["key"])}
	revisions, _, err := q.cpRevisions(tx, e.seq)
	if err != nil {
		return "", nil, nil, err
	}
	for _, item := range revisions {
		if revision := cpObject(item); revision["name"] == source["name"] {
			pipeline.revision = cpText(revision["revisionId"])
		}
	}
	artifacts = []any{}
	if len(a.outputs) > 0 {
		pipeline.output = cpArtifactKey(plan, a.outputs[0])
		artifacts = append(artifacts, cpArtifact(a.outputs[0], pipeline.bucket, pipeline.output))
	}
	input := map[string]any{"projectName": project}
	variables, err := cpBuildVariables(a.config["EnvironmentVariables"])
	if err != nil {
		// The value of a variable broke the JSON text.
		return fail(cpFailed("ConfigurationError", "The configuration of the action is invalid: %s.", err))
	}
	if variables != nil {
		input["environmentVariablesOverride"] = variables
	}
	if buildspec := a.config["BuildspecOverride"]; buildspec != "" {
		input["buildspecOverride"] = buildspec
	}
	admission := &cbAdmission{}
	build := &request{e: q.e, region: q.region, ctx: q.ctx, input: input, cbPipeline: pipeline}
	if err = cbStartCheck(input); err == nil {
		err = build.cbAdmit(tx, admission, project, "", fingerprint(input), q.now().UnixMilli())
	}
	var refusal *fault
	if errors.As(err, &refusal) {
		return fail(cpFailed("ConfigurationError", "Error calling startBuild: %s", refusal.message))
	}
	q.cpBuilds = append(q.cpBuilds, admission)
	if err != nil {
		return "", nil, nil, err
	}
	next := *q
	next.ctx, next.cpBuilds, next.cpFetches, next.committed, next.w = context.WithoutCancel(q.ctx), nil, nil, nil, nil
	admission.done = func() {
		// The next request for the pipeline takes a step that fails here.
		_ = next.cpWith(plan.name, func(*sql.Tx, row) error { return nil })
	}
	return admission.build.id, artifacts, nil, nil
}

// cpCommit is commit for a change that can start builds and read repositories.
func (q *request) cpCommit(change func(*sql.Tx) error) error {
	err := q.commit(change)
	for _, admission := range q.cpBuilds {
		if err != nil {
			q.cbForget(admission)
		} else {
			q.cbLaunch(admission)
		}
	}
	if err == nil {
		for _, order := range q.cpFetches {
			q.cpLaunch(order)
		}
		q.e.cpSend()
	}
	q.cpBuilds, q.cpFetches = nil, nil
	return err
}

// cpEndBuilds ends the actions whose build has ended, and continues to read a
// repository for a source action that no work of this process belongs to.
func (q *request) cpEndBuilds(tx *sql.Tx, arn string, now int64) error {
	rows, err := tx.QueryContext(q.ctx, "SELECT seq,execution,id,action,detail FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND token IS NULL ORDER BY seq", arn)
	if err != nil {
		return err
	}
	type open struct {
		seq, execution int64
		id, action     string
		detail         map[string]any
	}
	var actions []open
	for rows.Next() {
		var a open
		var text string
		err := rows.Scan(&a.seq, &a.execution, &a.id, &a.action, &text)
		if err == nil {
			a.detail, err = cpDetail(text)
		}
		if err != nil {
			rows.Close()
			return err
		}
		actions = append(actions, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, a := range actions {
		if stored := a.detail["fetch"]; stored != nil {
			text, err := json.Marshal(stored)
			if err != nil {
				return err
			}
			order := cpFetchOrder{pipeline: strings.TrimPrefix(arn, q.cpARN("")), id: a.id, action: a.action}
			if err := json.Unmarshal(text, &order.fetch); err != nil {
				return err
			}
			q.cpFetches = append(q.cpFetches, order)
			continue
		}
		output := cpObject(a.detail["output"])
		result := cpObject(output["executionResult"])
		status, end, message := "Failed", now, "The build does not exist any more."
		build, err := cbFind(tx, q.region, cpText(result["externalExecutionId"]), now)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			view := build.view(now)
			if !view.complete {
				continue
			}
			end, message = view.end, "Build terminated with state: "+view.status
			for _, phase := range view.phases {
				if phase.status != "SUCCEEDED" {
					message += ". Phase: " + phase.kind + ", Code: " + phase.code + ", Message: " + phase.message
					break
				}
			}
			if view.status == "SUCCEEDED" {
				status = "Succeeded"
				output["outputArtifacts"] = a.detail["artifacts"]
				variables := map[string]any{}
				for _, item := range build.run.Exported {
					variables[cpText(cpObject(item)["name"])] = cpObject(item)["value"]
				}
				output["outputVariables"] = variables
			}
		}
		if status == "Failed" {
			result["errorDetails"] = map[string]any{"code": "JobFailed", "message": message}
		}
		delete(a.detail, "artifacts")
		encoded, err := json.Marshal(a.detail)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_actions SET status=?,update_ms=?,detail=? WHERE seq=? AND status='InProgress'", status, end, string(encoded), a.seq)); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?", end, a.execution)); err != nil {
			return err
		}
	}
	return nil
}
