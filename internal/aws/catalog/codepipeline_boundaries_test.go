package catalog

import (
	"path/filepath"

	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// cpEngineOn serves CodePipeline from an existing database, as a restart does.
func cpEngineOn(t *testing.T, e *cpEnv, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: e.h.now}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{codePipeline})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	e.install(h)
	return h
}

func (e *cpEnv) tables() string {
	e.t.Helper()
	out := ""
	for _, table := range []string{"aws_catalog_resources", "aws_codepipeline_versions", "aws_codepipeline_executions", "aws_codepipeline_stage_runs", "aws_codepipeline_actions", "cptest_objects"} {
		rows, err := e.h.db.Query("SELECT * FROM " + table + " ORDER BY 1,2,3")
		if err != nil {
			e.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(any)
			}
			if err := rows.Scan(values...); err != nil {
				e.t.Fatal(err)
			}
			for _, value := range values {
				out += fmt.Sprintf("%v|", *value.(*any))
			}
			out += "\n"
		}
		rows.Close()
	}
	return out
}

func TestCodePipelineStartRefusesDeclarationsItWouldNotRunInFull(t *testing.T) {
	e := newCPEnv(t)
	action := func(p map[string]any, stage, index int) map[string]any {
		return p["stages"].([]any)[stage].(map[string]any)["actions"].([]any)[index].(map[string]any)
	}
	config := func(p map[string]any, stage int) map[string]any {
		return action(p, stage, 0)["configuration"].(map[string]any)
	}
	build := func(more map[string]any) func(map[string]any) {
		return func(p map[string]any) { p["stages"].([]any)[1] = cpStageOf("Build", cpBuildAction("Compile", more)) }
	}
	cases := map[string]struct {
		change func(p map[string]any)
		say    string
	}{
		"parallel mode": {func(p map[string]any) { p["executionMode"], p["pipelineType"] = "PARALLEL", "V2" }, "execution modes"},
		"regional stores": {func(p map[string]any) {
			p["artifactStores"] = map[string]any{"us-east-1": p["artifactStore"]}
			delete(p, "artifactStore")
		}, "artifactStores"},
		"encrypted store": {func(p map[string]any) {
			p["artifactStore"].(map[string]any)["encryptionKey"] = map[string]any{"id": "k", "type": "KMS"}
		}, "encryption"},
		"pipeline variables": {func(p map[string]any) { p["variables"] = []any{map[string]any{"name": "v", "defaultValue": "1"}} }, "pipeline variables"},
		"triggers": {func(p map[string]any) {
			p["triggers"] = []any{map[string]any{"providerType": "CodeStarSourceConnection", "gitConfiguration": map[string]any{"sourceActionName": "Fetch"}}}
		}, "triggers need the pipeline type V2"},
		"stage blocker": {func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["blockers"] = []any{map[string]any{"name": "b", "type": "Schedule"}}
		}, "blockers"},
		"failure condition": {func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["onFailure"] = map[string]any{"result": "FAIL"}
		}, "onFailure"},
		"success condition": {func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["onSuccess"] = map[string]any{"conditions": []any{map[string]any{"result": "FAIL"}}}
		}, "onSuccess"},
		"entry condition": {func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["beforeEntry"] = map[string]any{"conditions": []any{map[string]any{"result": "FAIL"}}}
		}, "beforeEntry"},
		"action role":      {func(p map[string]any) { action(p, 2, 0)["roleArn"] = cpTestRole }, "roleArn"},
		"commands":         {func(p map[string]any) { action(p, 2, 0)["commands"] = []any{"ls"} }, "commands"},
		"output variables": {func(p map[string]any) { action(p, 2, 0)["outputVariables"] = []any{"v"} }, "outputVariables"},
		"environment": {func(p map[string]any) {
			action(p, 2, 0)["environmentVariables"] = []any{map[string]any{"name": "n", "value": "v"}}
		}, "environmentVariables"},
		"other Region":      {func(p map[string]any) { action(p, 2, 0)["region"] = "ap-northeast-1" }, "another Region"},
		"unknown namespace": {func(p map[string]any) { config(p, 2)["ObjectKey"] = "#{Other.VersionId}" }, "no earlier action provides"},
		"later namespace": {func(p map[string]any) {
			action(p, 1, 0)["configuration"] = map[string]any{"CustomData": "#{Later.V}"}
			action(p, 2, 0)["namespace"] = "Later"
		}, "no earlier action provides"},
		"pipeline variable":   {func(p map[string]any) { config(p, 2)["ObjectKey"] = "#{variables.v}" }, "no earlier action provides"},
		"broken reference":    {func(p map[string]any) { config(p, 2)["ObjectKey"] = "#{SourceVariables}" }, "not #{namespace.key}"},
		"namespace twice":     {func(p map[string]any) { action(p, 1, 0)["namespace"] = "SourceVariables" }, "declared twice"},
		"batch build":         {build(map[string]any{"BatchEnabled": "true"}), "batch builds"},
		"other primary":       {build(map[string]any{"PrimarySource": "other"}), "PrimarySource"},
		"build role":          {build(map[string]any{"ServiceRoleArnOverride": cpTestRole}), "sets ServiceRoleArnOverride"},
		"build variables":     {build(map[string]any{"EnvironmentVariables": `[{"name":"A"}]`}), "needs a name, a value"},
		"build variable text": {build(map[string]any{"EnvironmentVariables": `A=1`}), "JSON array"},
		"no build project":    {build(map[string]any{"ProjectName": ""}), "ProjectName is required"},
		"artifact files": {func(p map[string]any) {
			action(p, 0, 0)["outputArtifacts"] = []any{map[string]any{"name": "app", "files": []any{"a"}}}
		}, "output artifact files"},
		"action version":     {func(p map[string]any) { action(p, 2, 0)["actionTypeId"].(map[string]any)["version"] = "2" }, "version 2"},
		"unsupported action": {func(p map[string]any) { action(p, 2, 0)["actionTypeId"].(map[string]any)["provider"] = "CodeDeploy" }, "Deploy/CodeDeploy"},
		"source timeout":     {func(p map[string]any) { action(p, 0, 0)["timeoutInMinutes"] = 10 }, "manual approvals only"},
		"no source bucket":   {func(p map[string]any) { delete(config(p, 0), "S3Bucket") }, "S3Bucket and S3ObjectKey"},
		"no source key":      {func(p map[string]any) { delete(config(p, 0), "S3ObjectKey") }, "S3Bucket and S3ObjectKey"},
		"override flag":      {func(p map[string]any) { config(p, 0)["AllowOverrideForS3ObjectKey"] = "yes" }, "AllowOverrideForS3ObjectKey"},
		"polling by default": {func(p map[string]any) { delete(config(p, 0), "PollForSourceChanges") }, "never polls"},
		"polling":            {func(p map[string]any) { config(p, 0)["PollForSourceChanges"] = "true" }, "never polls"},
		"source extra key":   {func(p map[string]any) { config(p, 0)["Other"] = "x" }, "sets Other"},
		"no deploy bucket":   {func(p map[string]any) { delete(config(p, 2), "BucketName") }, "BucketName, Extract false and ObjectKey"},
		"extract":            {func(p map[string]any) { config(p, 2)["Extract"] = "true" }, "extraction is not simulated"},
		"no deploy key":      {func(p map[string]any) { delete(config(p, 2), "ObjectKey") }, "BucketName, Extract false and ObjectKey"},
		"deploy KMS key":     {func(p map[string]any) { config(p, 2)["KMSEncryptionKeyARN"] = "k" }, "sets KMSEncryptionKeyARN"},
		"approval SNS topic": {func(p map[string]any) {
			action(p, 1, 0)["configuration"] = map[string]any{"NotificationArn": "arn:aws:sns:us-east-1:000000000000:t"}
		}, "sets NotificationArn"},
		"source input": {func(p map[string]any) { action(p, 0, 0)["inputArtifacts"] = []any{map[string]any{"name": "app"}} }, "0 input and 1 output"},
		"source two outputs": {func(p map[string]any) {
			action(p, 0, 0)["outputArtifacts"] = []any{map[string]any{"name": "app"}, map[string]any{"name": "b"}}
		}, "0 input and 1 output"},
		"deploy without input": {func(p map[string]any) { delete(action(p, 2, 0), "inputArtifacts") }, "1 input and 0 output"},
		"approval output":      {func(p map[string]any) { action(p, 1, 0)["outputArtifacts"] = []any{map[string]any{"name": "x"}} }, "0 input and 0 output"},
		"unknown input":        {func(p map[string]any) { action(p, 2, 0)["inputArtifacts"] = []any{map[string]any{"name": "other"}} }, "not the output of an earlier action"},
		"duplicate output": {func(p map[string]any) {
			second := cpSourceAction()
			second["name"] = "Again"
			p["stages"].([]any)[0].(map[string]any)["actions"] = []any{cpSourceAction(), second}
		}, "declared twice"},
		"input of the same runOrder": {func(p map[string]any) {
			p["stages"].([]any)[0].(map[string]any)["actions"] = []any{cpSourceAction()}
			early := cpDeployAction()
			early["inputArtifacts"] = []any{map[string]any{"name": "late"}}
			p["stages"] = append(p["stages"].([]any)[:2], cpStageOf("Release", early), cpStageOf("Never", cpDeployAction()))
		}, "not the output of an earlier action"},
	}
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		pipeline := fmt.Sprintf("refused-%d", i)
		e.create(cpDeclaration(pipeline, cases[name].change))
		before := e.tables()
		r := e.cp("StartPipelineExecution", map[string]any{"name": pipeline})
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, cases[name].say) {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if e.tables() != before {
			t.Fatalf("%s: a refused start changed state", name)
		}
	}
	e.create(cpDeclaration("fine", nil))
	for name, input := range map[string]map[string]any{
		"variables":        {"name": "fine", "variables": []any{map[string]any{"name": "v", "value": "1"}}},
		"source revisions": {"name": "fine", "sourceRevisions": []any{map[string]any{"actionName": "Fetch", "revisionType": "S3_OBJECT_VERSION_ID", "revisionValue": "v0"}}},
	} {
		before := e.tables()
		e.refused(e.cp("StartPipelineExecution", input), 400, "ValidationException")
		if e.tables() != before {
			t.Fatalf("%s: a refused start changed state", name)
		}
	}
	// An empty override list asks for nothing.
	e.ok(e.cp("StartPipelineExecution", map[string]any{"name": "fine", "sourceRevisions": []any{}}))
	e.refused(e.cp("StartPipelineExecution", map[string]any{"name": "absent"}), 400, "PipelineNotFoundException")
	e.refused(e.cp("ListActionExecutions", map[string]any{"pipelineName": "fine", "filter": map[string]any{"latestInPipelineExecution": map[string]any{"pipelineExecutionId": "00000000-0000-4000-8000-000000000000", "startTimeRange": "All"}}}), 400, "ValidationException")
}

func TestCodePipelineActionsFailOnRolePermissionsBucketsAndObjects(t *testing.T) {
	type failure struct {
		arrange       func(e *cpEnv)
		action        string
		code, message string
	}
	sourceARN := "arn:aws:s3:::source/app.zip"
	cases := map[string]failure{
		"missing role":        {func(e *cpEnv) { delete(e.roles, cpTestRole) }, "Fetch", "PermissionError", "does not exist in the local IAM store or does not trust codepipeline.amazonaws.com"},
		"versioning denied":   {func(e *cpEnv) { e.roles[cpTestRole]["s3:GetBucketVersioning arn:aws:s3:::source"] = true }, "Fetch", "PermissionError", "does not allow s3:GetBucketVersioning on arn:aws:s3:::source."},
		"get denied":          {func(e *cpEnv) { e.roles[cpTestRole]["s3:GetObject "+sourceARN] = true }, "Fetch", "PermissionError", "does not allow s3:GetObject on " + sourceARN},
		"get version denied":  {func(e *cpEnv) { e.roles[cpTestRole]["s3:GetObjectVersion "+sourceARN] = true }, "Fetch", "PermissionError", "does not allow s3:GetObjectVersion on " + sourceARN},
		"artifact put denied": {func(e *cpEnv) { e.roles[cpTestRole]["s3:PutObject"] = true }, "Fetch", "PermissionError", "does not allow s3:PutObject on arn:aws:s3:::artifacts/f/app/"},
		"no source bucket":    {func(e *cpEnv) { inject(e.t, e.h.db, "DELETE FROM cptest_buckets WHERE name='source'") }, "Fetch", "ConfigurationError", "The source bucket source does not exist in this Region."},
		"bucket elsewhere": {func(e *cpEnv) {
			inject(e.t, e.h.db, "UPDATE cptest_buckets SET region='ap-northeast-1' WHERE name='source'")
		}, "Fetch", "ConfigurationError", "The source bucket source does not exist in this Region."},
		"unversioned source":   {func(e *cpEnv) { e.bucket("us-east-1", "source", false) }, "Fetch", "ConfigurationError", "does not have versioning enabled"},
		"no source object":     {func(e *cpEnv) { inject(e.t, e.h.db, "DELETE FROM cptest_objects WHERE bucket='source'") }, "Fetch", "ConfigurationError", "The source object app.zip does not exist in bucket source."},
		"no artifact bucket":   {func(e *cpEnv) { inject(e.t, e.h.db, "DELETE FROM cptest_buckets WHERE name='artifacts'") }, "Fetch", "ConfigurationError", "The bucket artifacts does not exist in this Region."},
		"artifact store full":  {func(e *cpEnv) { e.full = "artifacts" }, "Fetch", "JobFailed", "The local S3 store refused the object"},
		"artifact read denied": {func(e *cpEnv) { e.roles[cpTestRole]["s3:GetObject arn:aws:s3:::artifacts/*"] = true }, "Publish", "PermissionError", "does not allow s3:GetObject on arn:aws:s3:::artifacts/f/app/"},
		"deploy put denied":    {func(e *cpEnv) { e.roles[cpTestRole]["s3:PutObject arn:aws:s3:::site/live/app.zip"] = true }, "Publish", "PermissionError", "does not allow s3:PutObject on arn:aws:s3:::site/live/app.zip."},
		"no deploy bucket":     {func(e *cpEnv) { inject(e.t, e.h.db, "DELETE FROM cptest_buckets WHERE name='site'") }, "Publish", "ConfigurationError", "The bucket site does not exist in this Region."},
		"deploy store full":    {func(e *cpEnv) { e.full = "site" }, "Publish", "JobFailed", "The local S3 store refused the object live/app.zip in bucket site."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCPEnv(t)
			e.object("us-east-1", "site", "live/app.zip", "old", "previous release")
			e.create(cpDirect("f"))
			c.arrange(e)
			id := e.start("f")
			if e.status("f", id) != "Failed" {
				t.Fatal(e.status("f", id))
			}
			stage := map[string]string{"Fetch": "Source", "Publish": "Release"}[c.action]
			failed := e.action("f", stage, c.action)
			details, _ := failed["errorDetails"].(map[string]any)
			if failed["status"] != "Failed" || details["code"] != c.code || !strings.Contains(fmt.Sprint(details["message"]), c.message) {
				t.Fatalf("action %v", failed)
			}
			if e.stage("f", stage)["latestExecution"].(map[string]any)["status"] != "Failed" {
				t.Fatal("the stage must fail with its action")
			}
			// A failed run leaves the destination as it was, also when the
			// refused write had already removed the object.
			if e.stored("site", "live/app.zip") != "previous release" {
				t.Fatalf("destination %q", e.stored("site", "live/app.zip"))
			}
			if c.action == "Fetch" && (e.count("SELECT count(*) FROM cptest_objects WHERE bucket='artifacts'") != 0 || e.count("SELECT count(*) FROM aws_codepipeline_actions") != 1) {
				t.Fatal("a failed source stored an artifact or ran a later action")
			}
			listed := e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": "f"}))["actionExecutionDetails"].([]any)[0].(map[string]any)
			if listed["output"].(map[string]any)["executionResult"].(map[string]any)["errorDetails"].(map[string]any)["code"] != c.code || listed["output"].(map[string]any)["outputArtifacts"] != nil {
				t.Fatalf("listed %v", listed)
			}
			// The failure releases the stage: the next execution is not held.
			e.mu.Lock()
			e.roles, e.full = map[string]map[string]bool{cpTestRole: {}}, ""
			e.mu.Unlock()
			for _, bucket := range []string{"source", "artifacts", "site"} {
				inject(t, e.h.db, "DELETE FROM cptest_buckets WHERE name='"+bucket+"'")
				e.bucket("us-east-1", bucket, true)
			}
			e.object("us-east-1", "source", "app.zip", "v2", "release two")
			if next := e.start("f"); e.status("f", next) != "Succeeded" || e.stored("site", "live/app.zip") != "release two" {
				t.Fatalf("next %s", e.status("f", next))
			}
		})
	}
}

func TestCodePipelineDeployFailsWhenTheStoredArtifactWasRemoved(t *testing.T) {
	t.Run("role", func(t *testing.T) {
		e := newCPEnv(t)
		e.create(cpDeclaration("r", nil))
		id := e.start("r")
		delete(e.roles, cpTestRole)
		e.ok(e.answer("r", e.token("r"), "Approved"))
		if details := e.action("r", "Release", "Publish")["errorDetails"].(map[string]any); e.status("r", id) != "Failed" || details["code"] != "PermissionError" {
			t.Fatalf("%s %v", e.status("r", id), details)
		}
	})
	for name, remove := range map[string]string{"object": "DELETE FROM cptest_objects WHERE bucket='artifacts'", "bucket": "DELETE FROM cptest_buckets WHERE name='artifacts'"} {
		t.Run(name, func(t *testing.T) {
			e := newCPEnv(t)
			e.create(cpDeclaration("r", nil))
			id := e.start("r")
			inject(t, e.h.db, remove)
			e.ok(e.answer("r", e.token("r"), "Approved"))
			details := e.action("r", "Release", "Publish")["errorDetails"].(map[string]any)
			if e.status("r", id) != "Failed" || details["code"] != "JobFailed" || details["message"] != "The input artifact app is no longer in the artifact bucket artifacts." {
				t.Fatalf("%s %v", e.status("r", id), details)
			}
		})
	}
}

func TestCodePipelineInfrastructureFailureRollsTheWholeRequestBack(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("x", nil))
	id := e.start("x")
	token := e.token("x")
	e.broken = "site"
	before := e.tables()
	if r := e.answer("x", token, "Approved"); r.status != 500 {
		t.Fatalf("status %d %s", r.status, r.raw)
	}
	if e.tables() != before {
		t.Fatal("a failed request left a partial write")
	}
	e.broken = ""
	e.ok(e.answer("x", token, "Approved"))
	if e.status("x", id) != "Succeeded" {
		t.Fatal(e.status("x", id))
	}
	// Without the bridge nothing can run and nothing is recorded.
	e.h.engine.cfg.CodePipelineS3 = nil
	before = e.tables()
	if r := e.cp("StartPipelineExecution", map[string]any{"name": "x"}); r.status != 500 || e.tables() != before {
		t.Fatalf("status %d %s", r.status, r.raw)
	}
}

func TestCodePipelineAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	e := newCPEnv(t)
	decisions := map[string]string{}
	var mu sync.Mutex
	var calls []string
	e.h.engine.cfg.Authorize = func(_ context.Context, principal, action, resource string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, action+" "+resource)
		for _, key := range []string{action, action + " " + resource} {
			if decision := decisions[key]; decision != "" {
				return decision, nil
			}
		}
		return "allowed", nil
	}
	arn := "arn:aws:codepipeline:us-east-1:000000000000:auth"
	withCFN := cpDeclaration("auth", func(p map[string]any) {
		p["stages"] = append(p["stages"].([]any), cpStageOf("Stack", cpDeclared("Stack", "Deploy", "CloudFormation", map[string]any{
			"configuration": map[string]any{"ActionMode": "CREATE_UPDATE", "StackName": "s", "RoleArn": "arn:aws:iam::000000000000:role/cfn"}})))
		p["stages"].([]any)[0].(map[string]any)["actions"] = append(p["stages"].([]any)[0].(map[string]any)["actions"].([]any),
			cpDeclared("Repo", "Source", "CodeStarSourceConnection", map[string]any{"configuration": map[string]any{"ConnectionArn": "arn:aws:codestar-connections:us-east-1:000000000000:connection/c", "FullRepositoryId": "o/r", "BranchName": "main"}}))
	})
	e.create(withCFN)
	wantCreate := []string{"codepipeline:CreatePipeline " + arn, "iam:PassRole " + cpTestRole,
		"codestar-connections:PassConnection arn:aws:codestar-connections:us-east-1:000000000000:connection/c", "iam:PassRole arn:aws:iam::000000000000:role/cfn", "codepipeline:CreatePipeline " + arn}
	if fmt.Sprint(calls) != fmt.Sprint(wantCreate) {
		t.Fatalf("create checks %v", calls)
	}
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "auth"}))
	// Tags on create need TagResource; a create without tags does not ask for it.
	calls = nil
	tagged := map[string]any{"pipeline": cpDeclaration("auth", nil), "tags": []any{map[string]any{"key": "k", "value": "v"}}}
	for _, decision := range []string{"implicitDeny", "explicit-deny"} {
		decisions["codepipeline:TagResource"] = decision
		e.refused(e.cp("CreatePipeline", tagged), 403, "AccessDeniedException")
	}
	e.create(cpDeclaration("untagged", nil))
	delete(decisions, "codepipeline:TagResource")
	calls = nil
	e.ok(e.cp("CreatePipeline", tagged))
	if calls[len(calls)-1] != "codepipeline:TagResource "+arn {
		t.Fatalf("tagged create checks %v", calls)
	}
	id := e.start("auth")
	token := e.token("auth")
	requests := map[string]struct {
		action string
		send   func(name string) reply
	}{
		"CreatePipeline": {"codepipeline:CreatePipeline", func(name string) reply {
			return e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration(name+"-new", nil)})
		}},
		"CreatePipeline role": {"iam:PassRole", func(name string) reply {
			return e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration(name+"-new", nil)})
		}},
		"UpdatePipeline":      {"codepipeline:UpdatePipeline", func(name string) reply { return e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect(name)}) }},
		"UpdatePipeline role": {"iam:PassRole", func(name string) reply { return e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect(name)}) }},
		"UpdatePipeline stack role": {"iam:PassRole arn:aws:iam::000000000000:role/cfn", func(name string) reply {
			return e.cp("UpdatePipeline", map[string]any{"pipeline": func() map[string]any { p := withCFN; p["name"] = name; return p }()})
		}},
		"UpdatePipeline connection": {"codestar-connections:PassConnection", func(name string) reply {
			return e.cp("UpdatePipeline", map[string]any{"pipeline": func() map[string]any { p := withCFN; p["name"] = name; return p }()})
		}},
		"GetPipeline":            {"codepipeline:GetPipeline", func(name string) reply { return e.cp("GetPipeline", map[string]any{"name": name}) }},
		"StartPipelineExecution": {"codepipeline:StartPipelineExecution", func(name string) reply { return e.cp("StartPipelineExecution", map[string]any{"name": name}) }},
		"StopPipelineExecution": {"codepipeline:StopPipelineExecution", func(name string) reply {
			return e.cp("StopPipelineExecution", map[string]any{"pipelineName": name, "pipelineExecutionId": id, "abandon": true})
		}},
		"GetPipelineExecution": {"codepipeline:GetPipelineExecution", func(name string) reply {
			return e.cp("GetPipelineExecution", map[string]any{"pipelineName": name, "pipelineExecutionId": id})
		}},
		"ListPipelineExecutions": {"codepipeline:ListPipelineExecutions", func(name string) reply { return e.cp("ListPipelineExecutions", map[string]any{"pipelineName": name}) }},
		"GetPipelineState":       {"codepipeline:GetPipelineState", func(name string) reply { return e.cp("GetPipelineState", map[string]any{"name": name}) }},
		"ListActionExecutions":   {"codepipeline:ListActionExecutions", func(name string) reply { return e.cp("ListActionExecutions", map[string]any{"pipelineName": name}) }},
		"PutApprovalResult":      {"codepipeline:PutApprovalResult", func(name string) reply { return e.answer(name, token, "Approved") }},
	}
	// Past the approval deadline every denied request must still change nothing.
	e.h.now = e.h.now.Add(8 * 24 * time.Hour)
	for name, request := range requests {
		for _, decision := range []string{"implicitDeny", "explicit-deny"} {
			decisions[request.action] = decision
			before := e.tables()
			for _, pipeline := range []string{"auth", "absent"} {
				r := request.send(pipeline)
				if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision || strings.Contains(r.raw, "exist") {
					t.Fatalf("%s %s on %s: %d %s", name, decision, pipeline, r.status, r.raw)
				}
			}
			if e.tables() != before {
				t.Fatalf("%s: a denied request changed state", name)
			}
			delete(decisions, request.action)
		}
	}
	// Each operation is authorized on the resource the reference names.
	calls = nil
	e.refused(e.answer("auth", token, "Approved"), 400, "InvalidApprovalTokenException")
	e.ok(e.cp("GetPipelineState", map[string]any{"name": "auth"}))
	if fmt.Sprint(calls) != fmt.Sprint([]string{"codepipeline:PutApprovalResult " + arn + "/Gate/Review", "codepipeline:GetPipelineState " + arn}) {
		t.Fatalf("resources %v", calls)
	}
	// The recorded caller is the principal that sent the request.
	e.h.now = e.h.now.Add(time.Hour)
	next := cpCall(e.h, "us-east-1", "arn:aws:iam::000000000000:user/alice", "StartPipelineExecution", map[string]any{"name": "auth"})
	execution := e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "auth", "pipelineExecutionId": e.ok(next)["pipelineExecutionId"]}))
	if execution["pipelineExecution"].(map[string]any)["trigger"].(map[string]any)["triggerDetail"] != "arn:aws:iam::000000000000:user/alice" {
		t.Fatalf("trigger %v", execution)
	}
}

func TestCodePipelineUnboundOperationsAnswer501(t *testing.T) {
	e := newCPEnv(t)
	bound := map[string]bool{}
	for _, op := range codePipeline.Ops {
		bound[op.Name] = true
	}
	official := strings.Fields(`AcknowledgeJob AcknowledgeThirdPartyJob CreateCustomActionType DeleteCustomActionType DeleteWebhook DeregisterWebhookWithThirdParty
 DisableStageTransition EnableStageTransition GetActionType GetJobDetails GetThirdPartyJobDetails ListActionTypes ListDeployActionExecutionTargets
 ListRuleExecutions ListRuleTypes ListWebhooks OverrideStageCondition PollForJobs PollForThirdPartyJobs PutActionRevision PutJobFailureResult
 PutJobSuccessResult PutThirdPartyJobFailureResult PutThirdPartyJobSuccessResult PutWebhook RegisterWebhookWithThirdParty RetryStageExecution
 RollbackStage UpdateActionType`)
	if len(official)+len(bound) != 44 {
		t.Fatalf("%d unbound and %d bound operations do not add up to the 44 of the model", len(official), len(bound))
	}
	for _, op := range official {
		if bound[op] {
			t.Fatalf("%s is bound", op)
		}
		e.refused(e.cp(op, map[string]any{}), 501, "UnknownOperationException")
	}
	if r := e.cp("StartEverything", map[string]any{}); r.status != 400 {
		t.Fatalf("an operation outside the model: %d %s", r.status, r.raw)
	}
}

func TestCodePipelineStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("p", nil))
	id := e.start("p")
	token := e.token("p")
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("p", nil)}))
	// The same name in another Region is another pipeline with its own history.
	e.bucket("ap-northeast-1", "source", true)
	e.bucket("ap-northeast-1", "artifacts", true)
	e.bucket("ap-northeast-1", "site", true)
	e.object("ap-northeast-1", "source", "app.zip", "t1", "tokyo")
	e.refused(e.cpIn("ap-northeast-1", "GetPipeline", map[string]any{"name": "p"}), 400, "PipelineNotFoundException")
	e.refused(e.cpIn("ap-northeast-1", "GetPipelineExecution", map[string]any{"pipelineName": "p", "pipelineExecutionId": id}), 400, "PipelineNotFoundException")
	e.ok(e.cpIn("ap-northeast-1", "CreatePipeline", map[string]any{"pipeline": cpDirect("p")}))
	e.refused(e.cpIn("ap-northeast-1", "GetPipelineExecution", map[string]any{"pipelineName": "p", "pipelineExecutionId": id}), 400, "PipelineExecutionNotFoundException")
	e.refused(e.cpIn("ap-northeast-1", "StopPipelineExecution", map[string]any{"pipelineName": "p", "pipelineExecutionId": id}), 400, "PipelineExecutionNotStoppableException")
	e.refused(e.cpIn("ap-northeast-1", "PutApprovalResult", map[string]any{"pipelineName": "p", "stageName": "Gate", "actionName": "Review", "token": token, "result": map[string]any{"summary": "x", "status": "Approved"}}), 400, "StageNotFoundException")
	tokyo := e.ok(e.cpIn("ap-northeast-1", "StartPipelineExecution", map[string]any{"name": "p"}))["pipelineExecutionId"]
	if got := e.ok(e.cpIn("ap-northeast-1", "ListPipelineExecutions", map[string]any{"pipelineName": "p"}))["pipelineExecutionSummaries"].([]any); len(got) != 1 || got[0].(map[string]any)["pipelineExecutionId"] != tokyo || got[0].(map[string]any)["status"] != "Succeeded" {
		t.Fatalf("Tokyo history %v", got)
	}
	if got := e.ok(e.cpIn("ap-northeast-1", "ListActionExecutions", map[string]any{"pipelineName": "p"}))["actionExecutionDetails"].([]any); len(got) != 2 || got[0].(map[string]any)["input"].(map[string]any)["region"] != "ap-northeast-1" {
		t.Fatalf("Tokyo actions %v", got)
	}
	if e.stored("site", "live/app.zip") != "<absent>" || len(e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "p"}))["pipelineExecutionSummaries"].([]any)) != 1 {
		t.Fatal("the Tokyo execution reached us-east-1")
	}
	before := e.tables()
	e.h = cpEngineOn(t, e, e.h.db)
	if e.tables() != before {
		t.Fatal("start-up changed stored rows")
	}
	if e.status("p", id) != "InProgress" || e.token("p") != token {
		t.Fatal("the open approval was lost")
	}
	if p := e.ok(e.cp("GetPipeline", map[string]any{"name": "p", "version": 1}))["pipeline"].(map[string]any); p["version"] != json.Number("1") {
		t.Fatalf("version 1 after restart %v", p)
	}
	e.ok(e.answer("p", token, "Approved"))
	if e.status("p", id) != "Cancelled" {
		t.Fatal(e.status("p", id))
	}
	// Deleting the pipeline removes its history; a new one starts at version 1.
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "p"}))
	for _, table := range []string{"aws_codepipeline_versions", "aws_codepipeline_executions", "aws_codepipeline_stage_runs", "aws_codepipeline_actions"} {
		if got := e.count("SELECT count(*) FROM " + table + " WHERE pipeline LIKE '%us-east-1%'"); got != 0 {
			t.Fatalf("%s keeps %d rows of a deleted pipeline", table, got)
		}
	}
	if e.count("SELECT count(*) FROM aws_codepipeline_executions") != 1 {
		t.Fatal("deleting one pipeline removed the history of the other Region")
	}
	e.create(cpDeclaration("p", nil))
	if p := e.ok(e.cp("GetPipeline", map[string]any{"name": "p"}))["pipeline"].(map[string]any); p["version"] != json.Number("1") {
		t.Fatalf("recreated %v", p)
	}
	e.refused(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "p", "pipelineExecutionId": id}), 400, "PipelineExecutionNotFoundException")
}

func TestCodePipelineListsPageNewestFirstWithBoundTokens(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("p"))
	e.create(cpDirect("other"))
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, e.start("p"))
	}
	e.start("other")
	page := func(op, key string, input map[string]any) ([]string, string) {
		body := e.ok(e.cp(op, input))
		var got []string
		for _, item := range body[key].([]any) {
			entry := item.(map[string]any)
			if op == "ListPipelineExecutions" {
				got = append(got, entry["pipelineExecutionId"].(string))
			} else {
				got = append(got, entry["actionName"].(string))
			}
		}
		token, _ := body["nextToken"].(string)
		return got, token
	}
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"pipelineName": "p", "maxResults": 2}
		if token != "" {
			input["nextToken"] = token
		}
		var got []string
		got, token = page("ListPipelineExecutions", "pipelineExecutionSummaries", input)
		seen = append(seen, got...)
		if token == "" {
			if pages != 2 {
				t.Fatalf("pages %d", pages+1)
			}
			break
		}
		if len(got) != 2 {
			t.Fatalf("page of %d", len(got))
		}
	}
	if fmt.Sprint(seen) != fmt.Sprint([]string{ids[4], ids[3], ids[2], ids[1], ids[0]}) {
		t.Fatalf("order %v", seen)
	}
	_, token = page("ListPipelineExecutions", "pipelineExecutionSummaries", map[string]any{"pipelineName": "p", "maxResults": 2})
	for name, input := range map[string]map[string]any{
		"another pipeline": {"pipelineName": "other", "nextToken": token},
		"another filter":   {"pipelineName": "p", "nextToken": token, "filter": map[string]any{"succeededInStage": map[string]any{"stageName": "Source"}}},
		"not a token":      {"pipelineName": "p", "nextToken": "abc"},
		"a zero position":  {"pipelineName": "p", "nextToken": token[:16] + "0000000000000000"},
	} {
		if r := e.cp("ListPipelineExecutions", input); r.status != 400 || r.code() != "InvalidNextTokenException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	e.refused(e.cp("ListActionExecutions", map[string]any{"pipelineName": "p", "nextToken": token}), 400, "InvalidNextTokenException")
	e.refused(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "p", "maxResults": 101}), 400, "ValidationException")
	// Ten action executions, three to a page, and the filter of one execution.
	var actions []string
	token = ""
	for {
		input := map[string]any{"pipelineName": "p", "maxResults": 3}
		if token != "" {
			input["nextToken"] = token
		}
		var got []string
		got, token = page("ListActionExecutions", "actionExecutionDetails", input)
		actions = append(actions, got...)
		if token == "" {
			break
		}
	}
	if strings.Join(actions, " ") != strings.TrimSpace(strings.Repeat("Publish Fetch ", 5)) {
		t.Fatalf("actions %v", actions)
	}
	one, token := page("ListActionExecutions", "actionExecutionDetails", map[string]any{"pipelineName": "p", "maxResults": 1, "filter": map[string]any{"pipelineExecutionId": ids[2]}})
	two, last := page("ListActionExecutions", "actionExecutionDetails", map[string]any{"pipelineName": "p", "maxResults": 1, "nextToken": token, "filter": map[string]any{"pipelineExecutionId": ids[2]}})
	if fmt.Sprint(one, two) != "[Publish] [Fetch]" || last != "" {
		t.Fatalf("filtered %v %v %q", one, two, last)
	}
	e.refused(e.cp("ListActionExecutions", map[string]any{"pipelineName": "p", "filter": map[string]any{"pipelineExecutionId": "00000000-0000-4000-8000-000000000000"}}), 400, "PipelineExecutionNotFoundException")
	// The default page holds 100 executions.
	e.create(cpDirect("many"))
	for i := 0; i < 101; i++ {
		e.start("many")
	}
	first, token := page("ListPipelineExecutions", "pipelineExecutionSummaries", map[string]any{"pipelineName": "many"})
	rest, _ := page("ListPipelineExecutions", "pipelineExecutionSummaries", map[string]any{"pipelineName": "many", "nextToken": token})
	if len(first) != 100 || len(rest) != 1 {
		t.Fatalf("default page %d then %d", len(first), len(rest))
	}
}

func TestCodePipelineLoadsRowsWrittenBeforeExecutionsExisted(t *testing.T) {
	e := newCPEnv(t)
	// Exactly what the previous release stored: the declaration with version 1,
	// the default execution mode and both dates, and no row in any other table.
	rowOf := func(seq int, name, mode, provider string) string {
		document := fmt.Sprintf(`{"name":"%s","roleArn":"%s","artifactStore":{"type":"S3","location":"artifacts"},"stages":[{"name":"Source","actions":[{"name":"Source","actionTypeId":{"category":"Source","owner":"AWS","provider":"S3","version":"1"},"configuration":{"S3Bucket":"source","S3ObjectKey":"app.zip"},"outputArtifacts":[{"name":"src"}]}]},{"name":"Build","actions":[{"name":"Build","actionTypeId":{"category":"Build","owner":"AWS","provider":"%s","version":"1"},"configuration":{"ProjectName":"b"},"inputArtifacts":[{"name":"src"}]}]}],"version":1,"executionMode":"%s","created":"2026-10-01T09:00:00.25Z","updated":"2026-10-01T09:00:00.25Z"}`, name, cpTestRole, provider, mode)
		return fmt.Sprintf(`INSERT INTO aws_catalog_resources(%s) VALUES('codepipeline','us-east-1','pipeline','','%s','%s','arn:aws:codepipeline:us-east-1:000000000000:%s','%s','{"team":"a"}',%d,1)`, columns, name, name, name, document, seq)
	}
	inject(t, e.h.db, rowOf(1, "legacy", "SUPERSEDED", "CodeBuild"), rowOf(2, "legacy-parallel", "PARALLEL", "CodeBuild"), "UPDATE aws_catalog_sequence SET next=3 WHERE id=1")
	e.h = cpEngineOn(t, e, e.h.db)
	created := time.Date(2026, 10, 1, 9, 0, 0, 250_000_000, time.UTC)
	for _, name := range []string{"legacy", "legacy-parallel"} {
		got := e.ok(e.cp("GetPipeline", map[string]any{"name": name, "version": 1}))
		if got["pipeline"].(map[string]any)["version"] != json.Number("1") || !cpEpoch(t, got["metadata"].(map[string]any)["created"]).Equal(created) {
			t.Fatalf("%s: %v", name, got)
		}
		state := e.ok(e.cp("GetPipelineState", map[string]any{"name": name}))
		if len(state["stageStates"].([]any)) != 2 || state["stageStates"].([]any)[1].(map[string]any)["actionStates"].([]any)[0].(map[string]any)["actionName"] != "Build" {
			t.Fatalf("%s state %v", name, state)
		}
		if got := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": name}))["pipelineExecutionSummaries"].([]any); len(got) != 0 {
			t.Fatalf("%s history %v", name, got)
		}
		// The old rules accepted these declarations; the engine reports why it
		// cannot run them instead of promoting them.
		before := e.tables()
		e.refused(e.cp("StartPipelineExecution", map[string]any{"name": name}), 400, "ValidationException")
		if e.tables() != before {
			t.Fatal("a refused start changed an old row")
		}
	}
	if listed := e.ok(e.cp("ListPipelines", map[string]any{}))["pipelines"].([]any); len(listed) != 2 || listed[1].(map[string]any)["executionMode"] != "PARALLEL" {
		t.Fatalf("listed %v", listed)
	}
	if tags := e.ok(e.cp("ListTagsForResource", map[string]any{"resourceArn": "arn:aws:codepipeline:us-east-1:000000000000:legacy"}))["tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags %v", tags)
	}
	// An update makes the old row runnable and keeps its first version.
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect("legacy")}))
	if id := e.start("legacy"); e.status("legacy", id) != "Succeeded" {
		t.Fatal("the updated pipeline must run")
	}
	old := e.ok(e.cp("GetPipeline", map[string]any{"name": "legacy", "version": 1}))
	if old["pipeline"].(map[string]any)["stages"].([]any)[1].(map[string]any)["name"] != "Build" || !cpEpoch(t, old["metadata"].(map[string]any)["created"]).Equal(created) {
		t.Fatalf("version 1 %v", old)
	}
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "legacy-parallel"}))
}

func TestCodePipelineDamagedRowsAnswer500AndStayAsTheyWere(t *testing.T) {
	var e *cpEnv
	var id, token string
	damage := map[string]struct {
		statement string
		send      func() reply
	}{
		"action detail in a list":  {"UPDATE aws_codepipeline_actions SET detail='{' WHERE action='Fetch'", func() reply { return e.cp("ListActionExecutions", map[string]any{"pipelineName": "d"}) }},
		"action detail in a state": {"UPDATE aws_codepipeline_actions SET detail='null' WHERE action='Fetch'", func() reply { return e.cp("GetPipelineState", map[string]any{"name": "d"}) }},
		"action detail in history": {"UPDATE aws_codepipeline_actions SET detail='[]' WHERE action='Fetch'", func() reply { return e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "d"}) }},
		"action detail in a read": {"UPDATE aws_codepipeline_actions SET detail='x' WHERE action='Fetch'", func() reply {
			return e.cp("GetPipelineExecution", map[string]any{"pipelineName": "d", "pipelineExecutionId": id})
		}},
		"approval detail":                       {"UPDATE aws_codepipeline_actions SET detail='x' WHERE action='Review'", func() reply { return e.answer("d", token, "Approved") }},
		"expired approval detail":               {"UPDATE aws_codepipeline_actions SET detail='x',deadline_ms=0 WHERE action='Review'", func() reply { return e.cp("GetPipelineState", map[string]any{"name": "d"}) }},
		"earlier version":                       {"UPDATE aws_codepipeline_versions SET declaration='null'", func() reply { return e.cp("GetPipeline", map[string]any{"name": "d", "version": 1}) }},
		"pipeline version":                      {`UPDATE aws_catalog_resources SET document=json_remove(document,'$.version')`, func() reply { return e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("d", nil)}) }},
		"execution without a stage":             {"DELETE FROM aws_codepipeline_stage_runs", func() reply { return e.cp("GetPipelineState", map[string]any{"name": "d"}) }},
		"waiting in a pipeline that cannot run": {`UPDATE aws_catalog_resources SET document=json_set(document,'$.executionMode','PARALLEL')`, func() reply { return e.cp("GetPipelineState", map[string]any{"name": "d"}) }},
	}
	for name, d := range damage {
		t.Run(name, func(t *testing.T) {
			e = newCPEnv(t)
			e.create(cpDeclaration("d", nil))
			id = e.start("d")
			token = e.token("d")
			e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("d", nil)}))
			e.start("d")
			inject(t, e.h.db, d.statement)
			before := e.tables()
			if r := d.send(); r.status != 500 {
				t.Fatalf("status %d %s", r.status, r.raw)
			}
			if e.tables() != before {
				t.Fatal("a failed request changed the damaged rows")
			}
		})
	}
}

func TestCodePipelineConcurrentStartsUpdatesAndAnswersNeverFail(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("c", nil))
	e.start("c")
	token := e.token("c")
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string]int{}
	run := func(kind string, send func() reply) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := send()
			mu.Lock()
			defer mu.Unlock()
			if r.status == 200 {
				statuses[kind]++
			} else if r.status >= 500 || kind != "answer" {
				statuses["bad "+kind+" "+r.raw]++
			}
		}()
	}
	for i := 0; i < 12; i++ {
		run("start", func() reply { return e.cp("StartPipelineExecution", map[string]any{"name": "c"}) })
		run("update", func() reply { return e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("c", nil)}) })
		run("answer", func() reply { return e.answer("c", token, "Approved") })
		run("state", func() reply { return e.cp("GetPipelineState", map[string]any{"name": "c"}) })
	}
	wg.Wait()
	if statuses["start"] != 12 || statuses["update"] != 12 || statuses["answer"] != 1 || statuses["state"] != 12 || len(statuses) != 4 {
		t.Fatalf("outcomes %v", statuses)
	}
	// Every update took the next version exactly once.
	if p := e.ok(e.cp("GetPipeline", map[string]any{"name": "c"}))["pipeline"].(map[string]any); p["version"] != json.Number("13") || e.count("SELECT count(DISTINCT version) FROM aws_codepipeline_versions") != 12 {
		t.Fatalf("version %v", p["version"])
	}
	// At rest one execution holds the gate and at most one waits in front of it.
	if e.count("SELECT count(*) FROM aws_codepipeline_stage_runs WHERE status IN ('InProgress','Stopping')") > 1 || e.count("SELECT count(*) FROM aws_codepipeline_executions WHERE place='waiting'") > 1 {
		t.Fatal(e.tables())
	}
}

func TestCodePipelineWritesAreAtomicUnderStorageFaults(t *testing.T) {
	var token, id string
	setup := func(send func(e *cpEnv) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			e := &cpEnv{t: t, roles: map[string]map[string]bool{cpTestRole: {}}}
			e.h = &harness{t: t, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
			e.h = cpEngineOn(t, e, db)
			for _, bucket := range []string{"source", "artifacts", "site"} {
				e.bucket("us-east-1", bucket, true)
			}
			e.object("us-east-1", "source", "app.zip", "v1", "release one")
			e.create(cpDeclaration("f", nil))
			id = e.start("f")
			e.start("f")
			token = e.token("f")
			return func(context.Context) error {
				if r := send(e); r.status != 200 {
					return errors.New(r.raw)
				}
				return nil
			}
		}
	}
	for name, send := range map[string]func(e *cpEnv) reply{
		"StartPipelineExecution": func(e *cpEnv) reply { return e.cp("StartPipelineExecution", map[string]any{"name": "f"}) },
		"PutApprovalResult":      func(e *cpEnv) reply { return e.answer("f", token, "Approved") },
		"StopPipelineExecution": func(e *cpEnv) reply {
			return e.cp("StopPipelineExecution", map[string]any{"pipelineName": "f", "pipelineExecutionId": id, "abandon": true})
		},
		"UpdatePipeline": func(e *cpEnv) reply { return e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect("f")}) },
		"CreatePipeline": func(e *cpEnv) reply { return e.cp("CreatePipeline", map[string]any{"pipeline": cpDirect("g")}) },
		"DeletePipeline": func(e *cpEnv) reply { return e.cp("DeletePipeline", map[string]any{"name": "f"}) },
		"expiry on a read": func(e *cpEnv) reply {
			e.h.now = e.h.now.Add(8 * 24 * time.Hour)
			return e.cp("GetPipelineState", map[string]any{"name": "f"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if failed := sweepFaultsMode(t, faultAtomic, setup(send)); failed == 0 {
				t.Fatal("no fault reached the request")
			}
			sweepFaultsMode(t, faultRecover, setup(send))
		})
	}
}

func TestCodePipelineDeclarationsObserveTheDocumentedStructureQuotas(t *testing.T) {
	e := newCPEnv(t)
	stages := func(count, actions int) func(p map[string]any) {
		return func(p map[string]any) {
			list := []any{cpStageOf("Source", cpSourceAction())}
			for i := 1; i < count; i++ {
				var group []any
				for j := 0; j < actions; j++ {
					group = append(group, cpDeclared(fmt.Sprintf("a%d", j), "Approval", "Manual", nil))
				}
				list = append(list, cpStageOf(fmt.Sprintf("s%d", i), group...))
			}
			p["stages"] = list
		}
	}
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("fifty", stages(50, 1))}))
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("stages", stages(51, 1))}), 400, "InvalidStructureException")
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("wide", stages(2, 50))}))
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("wider", stages(2, 51))}), 400, "InvalidStageDeclarationException")
	// The request bound of 4,096 decoded values ends a declaration long before
	// the documented 1,000 actions.
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("thousand", stages(21, 50))}), 400, "ValidationException")
	// The same rules guard UpdatePipeline, and a refused update keeps the version.
	e.refused(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("fifty", stages(51, 1))}), 400, "InvalidStructureException")
	e.refused(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("fifty", func(p map[string]any) { p["stages"].([]any)[1].(map[string]any)["name"] = "Source" })}), 400, "InvalidStageDeclarationException")
	e.refused(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("fifty", func(p map[string]any) {
		p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["actionTypeId"].(map[string]any)["owner"] = "Custom"
	})}), 400, "InvalidActionDeclarationException")
	if p := e.ok(e.cp("GetPipeline", map[string]any{"name": "fifty"}))["pipeline"].(map[string]any); p["version"] != json.Number("1") || e.count("SELECT count(*) FROM aws_codepipeline_versions") != 0 {
		t.Fatalf("a refused update changed the pipeline: %v", p["version"])
	}
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("fifty", nil)}), 400, "PipelineNameInUseException")
	// A 50-stage pipeline of approvals runs; its second stage holds the execution.
	id := e.start("fifty")
	if e.status("fifty", id) != "InProgress" || e.stage("fifty", "s1")["latestExecution"].(map[string]any)["status"] != "InProgress" {
		t.Fatal(e.status("fifty", id))
	}
}

// A participant identity of the real policy store drives the whole workflow:
// every decision reads that store, so a decision taken inside the write
// transaction would stall the single connection.
func TestCodePipelineParticipantPolicyAllowsDeniesAndExplicitlyDenies(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	identities := core.NewIdentities(store)
	mine := "arn:aws:codepipeline:us-east-1:000000000000:mine"
	allow := func(actions []string, resources ...string) core.Statement {
		return core.Statement{Effect: "Allow", Action: core.StringList(actions), Resource: core.StringList(resources)}
	}
	if err := identities.Set("team", core.Policy{Version: "2012-10-17", Statement: core.Statements{
		allow([]string{"codepipeline:*"}, mine, mine+"/*", "arn:aws:codepipeline:us-east-1:000000000000:locked"),
		allow([]string{"iam:PassRole"}, cpTestRole),
		{Effect: "Deny", Action: core.StringList{"codepipeline:StartPipelineExecution", "codepipeline:GetPipelineState"}, Resource: core.StringList{"arn:aws:codepipeline:us-east-1:000000000000:locked"}},
	}}); err != nil {
		t.Fatal(err)
	}
	e := &cpEnv{t: t, roles: map[string]map[string]bool{cpTestRole: {}}}
	e.h = &harness{t: t, db: store.Database(), now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	engine, err := New(store.Database(), Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot, Now: func() time.Time { return e.h.now }}, []*Service{codePipeline})
	if err != nil {
		t.Fatal(err)
	}
	e.h.engine = engine
	e.install(e.h)
	for _, bucket := range []string{"source", "artifacts", "site"} {
		e.bucket("us-east-1", bucket, true)
	}
	e.object("us-east-1", "source", "app.zip", "v1", "release one")
	team := func(op string, input any) reply {
		done := make(chan reply, 1)
		go func() { done <- cpCall(e.h, "us-east-1", "team", op, input) }()
		select {
		case r := <-done:
			return r
		case <-time.After(30 * time.Second):
			t.Fatalf("%s stalled", op)
			return reply{}
		}
	}
	e.ok(team("CreatePipeline", map[string]any{"pipeline": cpDeclaration("mine", nil)}))
	e.ok(team("CreatePipeline", map[string]any{"pipeline": cpDeclaration("locked", nil)}))
	id := e.ok(team("StartPipelineExecution", map[string]any{"name": "mine"}))["pipelineExecutionId"]
	state := e.ok(team("GetPipelineState", map[string]any{"name": "mine"}))
	token := state["stageStates"].([]any)[1].(map[string]any)["actionStates"].([]any)[0].(map[string]any)["latestExecution"].(map[string]any)["token"]
	e.ok(team("PutApprovalResult", map[string]any{"pipelineName": "mine", "stageName": "Gate", "actionName": "Review", "token": token, "result": map[string]any{"summary": "ok", "status": "Approved"}}))
	execution := e.ok(team("GetPipelineExecution", map[string]any{"pipelineName": "mine", "pipelineExecutionId": id}))["pipelineExecution"].(map[string]any)
	if execution["status"] != "Succeeded" || execution["trigger"].(map[string]any)["triggerDetail"] != "arn:aws:iam::000000000000:user/team" || e.stored("site", "live/app.zip") != "release one" {
		t.Fatalf("execution %v", execution)
	}
	e.ok(team("UpdatePipeline", map[string]any{"pipeline": cpDirect("mine")}))
	e.ok(team("ListPipelineExecutions", map[string]any{"pipelineName": "mine"}))
	e.ok(team("ListActionExecutions", map[string]any{"pipelineName": "mine"}))
	before := e.tables()
	for name, r := range map[string]reply{
		"explicit deny on start":   team("StartPipelineExecution", map[string]any{"name": "locked"}),
		"explicit deny on state":   team("GetPipelineState", map[string]any{"name": "locked"}),
		"no statement for another": team("StartPipelineExecution", map[string]any{"name": "theirs"}),
		"no statement to create":   team("CreatePipeline", map[string]any{"pipeline": cpDeclaration("theirs", nil)}),
		"role outside the policy": team("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("mine", func(p map[string]any) {
			p["roleArn"] = "arn:aws:iam::000000000000:role/other"
		})}),
		"tags without TagResource": cpCall(e.h, "us-east-1", "nobody", "CreatePipeline", map[string]any{"pipeline": cpDeclaration("mine2", nil), "tags": []any{map[string]any{"key": "k", "value": "v"}}}),
	} {
		if r.status != 403 || r.code() != "AccessDeniedException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if e.tables() != before {
		t.Fatal("a denied participant request changed state")
	}
}

func TestCodePipelineRegionHoldsAThousandPipelines(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("first"))
	var document string
	if err := e.h.db.QueryRow("SELECT document FROM aws_catalog_resources").Scan(&document); err != nil {
		t.Fatal(err)
	}
	inject(t, e.h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<1000)
 INSERT INTO aws_catalog_resources(%s) SELECT 'codepipeline','us-east-1','pipeline','','p'||i,'p'||i,'arn:aws:codepipeline:us-east-1:000000000000:p'||i,'%s','{}',i,1 FROM n`, columns, document),
		"UPDATE aws_catalog_sequence SET next=1001 WHERE id=1")
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDirect("one-too-many")}), 400, "LimitExceededException")
	// The quota is per Region.
	e.ok(e.cpIn("ap-northeast-1", "CreatePipeline", map[string]any{"pipeline": cpDirect("one-too-many")}))
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "p2"}))
	e.create(cpDirect("fits-again"))
}

func TestCodePipelineTagsFollowTheDocumentedCharacterRules(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("tagged"))
	arn := "arn:aws:codepipeline:us-east-1:000000000000:tagged"
	tag := func(key, value string) reply {
		return e.cp("TagResource", map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"key": key, "value": value}}})
	}
	for _, good := range [][2]string{{"team", "a"}, {"コスト 区分", "開発 1"}, {"a+b-c=d.e_f:g/h@i", "+-=._:/@"}, {"empty", ""}, {"awsome", "not aws"}} {
		e.ok(tag(good[0], good[1]))
	}
	stored := len(e.ok(e.cp("ListTagsForResource", map[string]any{"resourceArn": arn}))["tags"].([]any))
	for _, bad := range [][2]string{{"aws:reserved", "v"}, {"AWS:reserved", "v"}, {"k", "Aws:v"}, {"trailing ", "v"}, {"k", "trailing "}, {" ", "v"}, {"k", "  "},
		{"k?", "v"}, {"k", "v^"}, {"k*", "v"}, {"k[", "v"}, {`k\`, "v"}, {"k~", "v"}, {"k!", "v"}, {"k#", "v"}, {"k$", "v"}, {"k%", "v"}, {"k&", "v"},
		{"k(", "v"}, {"k)", "v"}, {"k>", "v"}, {"k<", "v"}, {"k|", "v"}, {`k"`, "v"}, {"k'", "v"}, {"k", "v\U0001F600"}, {"\U0001F680", "v"}, {"k,", "v"}, {"k\tk", "v"}} {
		e.refused(tag(bad[0], bad[1]), 400, "InvalidTagsException")
		e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDirect("never"), "tags": []any{map[string]any{"key": bad[0], "value": bad[1]}}}), 400, "InvalidTagsException")
	}
	if got := len(e.ok(e.cp("ListTagsForResource", map[string]any{"resourceArn": arn}))["tags"].([]any)); got != stored || stored != 5 {
		t.Fatalf("tags %d, before the refusals %d", got, stored)
	}
	e.refused(e.cp("GetPipeline", map[string]any{"name": "never"}), 400, "PipelineNotFoundException")
}

func TestCodePipelineRefusesObjectKeysAndTextTheLocalStoresCannotHold(t *testing.T) {
	e := newCPEnv(t)
	withKeys := func(name, sourceKey, deployKey string, more func(p map[string]any)) map[string]any {
		return cpDeclaration(name, func(p map[string]any) {
			p["stages"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"].(map[string]any)["S3ObjectKey"] = sourceKey
			p["stages"].([]any)[2].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"].(map[string]any)["ObjectKey"] = deployKey
			if more != nil {
				more(p)
			}
		})
	}
	// 341 three-byte characters and one byte are exactly 1,024 bytes.
	longest := strings.Repeat("\u3042", 341) + "a"
	e.object("us-east-1", "source", longest, "v1", "long key")
	e.create(withKeys("longest", longest, longest, nil))
	if id := e.start("longest"); e.status("longest", id) != "InProgress" {
		t.Fatal("a 1,024-byte key must run")
	}
	e.ok(e.answer("longest", e.token("longest"), "Approved"))
	if e.stored("site", longest) != "long key" {
		t.Fatal("the 1,024-byte destination key was not written")
	}
	before := e.tables()
	for name, declaration := range map[string]map[string]any{
		"deploy key of 1,025 bytes":         withKeys("bad", "app.zip", longest+"b", nil),
		"deploy key of 3,000 bytes":         withKeys("bad", "app.zip", strings.Repeat("\u3042", 1000), nil),
		"deploy key with NUL":               withKeys("bad", "app.zip", "a\x00b", nil),
		"deploy key with a line break":      withKeys("bad", "app.zip", "x\ny\x01", nil),
		"deploy key with a line feed":       withKeys("bad", "app.zip", "x\ny", nil),
		"source key with a carriage return": withKeys("bad", "a\rb", "live/app.zip", nil),
		"deploy key with a noncharacter":    withKeys("bad", "app.zip", "a\uffffb", nil),
		"source key of 1,025 bytes":         withKeys("bad", longest+"b", "live/app.zip", nil),
		"source key with a tab":             withKeys("bad", "a\tb", "live/app.zip", nil),
		"configuration value with NUL": withKeys("bad", "app.zip", "live/app.zip", func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"] = map[string]any{"CustomData": "look\x00here"}
		}),
		"configuration value with a vertical tab": withKeys("bad", "app.zip", "live/app.zip", func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"] = map[string]any{"CustomData": "a\vb"}
		}),
		"configuration key with a line feed": withKeys("bad", "app.zip", "live/app.zip", func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"] = map[string]any{"Custom\nData": "x"}
		}),
		"configuration key with a control character": withKeys("bad", "app.zip", "live/app.zip", func(p map[string]any) {
			p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"] = map[string]any{"Custom\x07Data": "x"}
		}),
	} {
		e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": declaration}), 400, "InvalidActionDeclarationException")
		declaration["name"] = "longest"
		if r := e.cp("UpdatePipeline", map[string]any{"pipeline": declaration}); r.status != 400 || r.code() != "InvalidActionDeclarationException" {
			t.Fatalf("%s on update: %d %s", name, r.status, r.raw)
		}
	}
	// A key of another provider is that provider's business, and DEL is a
	// character the S3 store accepts.
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": withKeys("del", "app.zip", "a\x7fb", nil)}))
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "del"}))
	// Other configuration values can span lines, such as the JSON of
	// CloudFormation ParameterOverrides, and are returned as sent.
	overrides := "{\r\n\t\"Stage\": \"prod\",\n\t\"Size\": \"1\"\n}"
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": withKeys("lines", "app.zip", "live/app.zip", func(p map[string]any) {
		p["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"] = map[string]any{"ParameterOverrides": overrides}
	})}))
	stored := e.ok(e.cp("GetPipeline", map[string]any{"name": "lines"}))["pipeline"].(map[string]any)["stages"].([]any)[1].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"].(map[string]any)
	if stored["ParameterOverrides"] != overrides {
		t.Fatalf("multi-line configuration value stored as %q", stored["ParameterOverrides"])
	}
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "lines"}))
	if e.tables() != before {
		t.Fatal("a refused declaration changed state")
	}
	// A row of the earlier release can hold such a key: it is refused when started.
	for column, key := range map[string]string{"ObjectKey": "a\\u0000b", "S3ObjectKey": strings.Repeat("\u3042", 400)} {
		stage := map[string]int{"S3ObjectKey": 0, "ObjectKey": 2}[column]
		inject(t, e.h.db, fmt.Sprintf(`UPDATE aws_catalog_resources SET document=json_set(document,'$.stages[%d].actions[0].configuration.%s',json('"%s"')) WHERE name='longest'`, stage, column, key))
		before = e.tables()
		r := e.cp("StartPipelineExecution", map[string]any{"name": "longest"})
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, column+" of action") || e.tables() != before {
			t.Fatalf("%s: %d %s", column, r.status, r.raw)
		}
		inject(t, e.h.db, fmt.Sprintf(`UPDATE aws_catalog_resources SET document=json_set(document,'$.stages[%d].actions[0].configuration.%s','app.zip') WHERE name='longest'`, stage, column))
	}
	// Free text of the history: the stop reason and the approval summary.
	e.create(cpDeclaration("text", nil))
	id := e.start("text")
	token := e.token("text")
	before = e.tables()
	e.refused(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "text", "pipelineExecutionId": id, "reason": "x\x00y\x07"}), 400, "ValidationException")
	e.refused(e.cp("PutApprovalResult", map[string]any{"pipelineName": "text", "stageName": "Gate", "actionName": "Review", "token": token,
		"result": map[string]any{"summary": "a\x00b", "status": "Approved"}}), 400, "ValidationException")
	if e.tables() != before {
		t.Fatal("refused text changed state")
	}
	e.ok(e.cp("PutApprovalResult", map[string]any{"pipelineName": "text", "stageName": "Gate", "actionName": "Review", "token": token,
		"result": map[string]any{"summary": "\u627f\u8a8d ok", "status": "Approved"}}))
	// One request names a tag key once.
	arn := "arn:aws:codepipeline:us-east-1:000000000000:text"
	twice := []any{map[string]any{"key": "team", "value": "a"}, map[string]any{"key": "team", "value": "b"}}
	e.refused(e.cp("TagResource", map[string]any{"resourceArn": arn, "tags": twice}), 400, "InvalidTagsException")
	e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDirect("twice"), "tags": twice}), 400, "InvalidTagsException")
	if tags := e.ok(e.cp("ListTagsForResource", map[string]any{"resourceArn": arn}))["tags"].([]any); len(tags) != 0 {
		t.Fatalf("tags %v", tags)
	}
}

// The store's own rule is the last guard: a key it refuses fails the action
// and writes nothing.
func TestCodePipelineActionFailsWhenTheStoreRefusesTheKey(t *testing.T) {
	e := newCPEnv(t)
	e.object("us-east-1", "site", "live/app.zip", "old", "previous release")
	e.create(cpDirect("k"))
	bridge := e.h.engine.cfg.CodePipelineS3
	write := bridge.Write
	bridge.Write = func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
		if bucket == "site" {
			return ErrCodePipelineKeyInvalid
		}
		return write(ctx, tx, region, bucket, key, data)
	}
	id := e.start("k")
	details := e.action("k", "Release", "Publish")["errorDetails"].(map[string]any)
	if e.status("k", id) != "Failed" || details["code"] != "ConfigurationError" || !strings.Contains(fmt.Sprint(details["message"]), "not printable UTF-8 of at most 1024 bytes") ||
		e.stored("site", "live/app.zip") != "previous release" {
		t.Fatalf("%s %v", e.status("k", id), details)
	}
}
