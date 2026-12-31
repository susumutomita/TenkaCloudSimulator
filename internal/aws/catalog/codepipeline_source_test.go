package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// cpRepository is the repository tide/pools behind the connection tides.
type cpRepository struct {
	t    *testing.T
	mu   sync.Mutex
	refs map[string]string
	wait chan struct{} // when set, holds a read of a commit
	read func()        // when set, runs once at the end of a read of the refs
}

func (r *cpRepository) Connected(connection, provider string) bool {
	return connection == "tides" && provider == "GitHub"
}

func (r *cpRepository) Refs(_ context.Context, connection, repository string) (map[string]string, error) {
	if connection != "tides" || repository != "tide/pools" {
		return nil, &RepositoryRefusal{"Repository not found."}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	refs := map[string]string{}
	for ref, commit := range r.refs {
		refs[ref] = cpCommitID(commit)
	}
	if read := r.read; read != nil {
		r.read = nil
		read()
	}
	return refs, nil
}

func (r *cpRepository) Commit(ctx context.Context, _, _, commit string, archive bool) (RepositoryCommit, error) {
	r.mu.Lock()
	wait := r.wait
	r.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return RepositoryCommit{}, ctx.Err()
		}
	}
	found := RepositoryCommit{Authored: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Message: "Tide " + commit[39:]}
	if archive {
		found.Archive = []byte("files of " + commit)
	}
	return found, nil
}

func (r *cpRepository) Clone(_ context.Context, _, _, commit string) ([]BuildFile, error) {
	return []BuildFile{{Path: ".git", Directory: true, Mode: 0o755}, {Path: ".git/HEAD", Data: []byte(commit), Mode: 0o644}, {Path: "it's", Link: ".git/HEAD"},
		{Path: "ci/build.yml", Mode: 0o644, Data: []byte("version: 0.2\nphases:\n  build:\n    commands:\n      - export HEAD=$(cat \"it's\")\nenv:\n  exported-variables: [HEAD]\n")}}, nil
}

func (r *cpRepository) push(ref, commit string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs[ref] = commit
}

func cpCommitID(short string) string { return strings.Repeat("0", 40-len(short)) + short }

func (h cpBuildHost) Allows(_ context.Context, action, resource string) error {
	if h.e.denied == action {
		return &BuildFailure{"ACCESS_DENIED", "not allowed: " + action}
	}
	return nil
}

func (e *cpEnv) connect(target string, input any, op string) map[string]any {
	e.t.Helper()
	data, _ := json.Marshal(input)
	request := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	request.Header.Set("X-Amz-Target", target+"."+op)
	request.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(request, "codestar-connections", "us-east-1")
	return e.ok(e.h.do(request))
}

const (
	cpEarlierTarget = "com.amazonaws.codestar.connections.CodeStar_connections_20191201"
	cpCurrentTarget = "com.amazonaws.codeconnections.CodeConnections_20231201"
)

func newCPSourceEnv(t *testing.T) (*cpEnv, *cpRepository, string) {
	t.Helper()
	e := newCPBuildEnv(t, "")
	now, builds := e.h.now, e.h.engine.cfg.BuildContainers
	repository := &cpRepository{t: t, refs: map[string]string{"refs/heads/main": "1", "refs/tags/v1": "1"}}
	e.h = newHarness(t, codePipeline, codeBuild, codeConnections)
	e.h.now = now
	// The harness repeats a request with storage faults and then puts the earlier
	// state back, which would undo what a source action stores meanwhile.
	e.h.faults = nil
	e.install(e.h)
	e.h.engine.cfg.BuildContainers, e.h.engine.cfg.Repositories = builds, repository
	t.Cleanup(func() { e.h.engine.fetches.close() })
	for _, bucket := range []string{"artifacts", "site"} {
		e.bucket("us-east-1", bucket, true)
	}
	expect(t, (&cbTest{e.h}).call("CreateProject", cbProject("compile", "", func(p map[string]any) {
		p["source"] = map[string]any{"type": "CODEPIPELINE", "buildspec": "ci/build.yml"}
		p["artifacts"] = map[string]any{"type": "CODEPIPELINE"}
	})), 200, "")
	arn := e.connect(cpEarlierTarget, map[string]any{"ConnectionName": "tides", "ProviderType": "GitHub"}, "CreateConnection")["ConnectionArn"].(string)
	return e, repository, arn
}

// cpConnected is a pipeline whose source is a connection.
func cpConnected(name, connection string, last map[string]any, configuration map[string]any, change func(p map[string]any)) map[string]any {
	config := map[string]any{"ConnectionArn": connection, "FullRepositoryId": "tide/pools", "BranchName": "main"}
	for key, value := range configuration {
		config[key] = value
	}
	return cpDeclaration(name, func(p map[string]any) {
		p["pipelineType"] = "V2"
		p["stages"] = []any{cpStageOf("Source", cpDeclared("Fetch", "Source", "CodeStarSourceConnection", map[string]any{"configuration": config,
			"outputArtifacts": []any{map[string]any{"name": "app"}}, "namespace": "SourceVariables"})), cpStageOf("Release", last)}
		if change != nil {
			change(p)
		}
	})
}

// executions lists what started a pipeline, for which commit and with which
// result, the oldest first.
func (e *cpEnv) executions(name string) string {
	e.t.Helper()
	e.ends()
	list := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": name}))["pipelineExecutionSummaries"].([]any)
	text := ""
	for i := len(list) - 1; i >= 0; i-- {
		one := list[i].(map[string]any)
		commit := "-"
		if sources := one["sourceRevisions"].([]any); len(sources) > 0 {
			commit = strings.TrimLeft(sources[0].(map[string]any)["revisionId"].(string), "0")
		}
		text += fmt.Sprint(one["trigger"].(map[string]any)["triggerType"], " ", commit, " ", one["status"], ", ")
	}
	return text
}

func (e *cpEnv) watch() { e.h.engine.cpWatch(e.t.Context()) }

func TestConnectionsServeBothNamesAndTheHandshakeOfTheOperator(t *testing.T) {
	e, _, arn := newCPSourceEnv(t)
	if !strings.HasPrefix(arn, "arn:aws:codestar-connections:us-east-1:000000000000:connection/") {
		t.Errorf("the connection is %s", arn)
	}
	second := e.connect(cpCurrentTarget, map[string]any{"ConnectionName": "rocks", "ProviderType": "GitHub"}, "CreateConnection")["ConnectionArn"].(string)
	if !strings.HasPrefix(second, "arn:aws:codeconnections:") {
		t.Errorf("the connection is %s", second)
	}
	for _, target := range []string{cpEarlierTarget, cpCurrentTarget, "CodeStar_connections_20191201"} {
		status := map[any]any{}
		for _, item := range e.connect(target, map[string]any{}, "ListConnections")["Connections"].([]any) {
			status[item.(map[string]any)["ConnectionArn"]] = item.(map[string]any)["ConnectionStatus"]
		}
		if len(status) != 2 || status[arn] != "AVAILABLE" || status[second] != "PENDING" {
			t.Errorf("%s: %v", target, status)
		}
		if got := lookupPath(e.connect(target, map[string]any{"ConnectionArn": arn}, "GetConnection"), "Connection.ConnectionName"); got != "tides" {
			t.Errorf("%s: %v", target, got)
		}
	}
	// A connection of an earlier start becomes available with the option. When it
	// does not fit in the store, it stays as it was.
	inject(t, e.h.db, "UPDATE aws_catalog_resources SET document=json_set(document,'$.ConnectionStatus','PENDING') WHERE arn='"+arn+"'",
		fmt.Sprintf("INSERT INTO aws_catalog_resources("+columns+") SELECT 'filler','','','','x','x','x',printf('%%.*c', %d-sum(length(document)+length(tags)), 'x'),'',0,1 FROM aws_catalog_resources", maxStoredBytes))
	status := func() any {
		return lookupPath(e.connect(cpEarlierTarget, map[string]any{"ConnectionArn": arn}, "GetConnection"), "Connection.ConnectionStatus")
	}
	if err := e.h.engine.completeHandshakes(); err == nil || status() != "PENDING" {
		t.Errorf("%v: the connection is %v", err, status())
	}
	inject(t, e.h.db, "DELETE FROM aws_catalog_resources WHERE service='filler'")
	if err := e.h.engine.completeHandshakes(); err != nil || status() != "AVAILABLE" {
		t.Errorf("%v: the connection is %v", err, status())
	}
}

func TestCodePipelineRunsForEachChangeOfItsBranch(t *testing.T) {
	e, repository, arn := newCPSourceEnv(t)
	e.create(cpConnected("site", arn, cpDeployAction(), nil, nil))
	if got := e.executions("site"); got != "CreatePipeline 1 Succeeded, " || e.stored("site", "live/app.zip") != "files of "+cpCommitID("1") {
		t.Fatalf("%s: %s", got, e.stored("site", "live/app.zip"))
	}
	id := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "site"}))["pipelineExecutionSummaries"].([]any)[0].(map[string]any)["pipelineExecutionId"].(string)
	output := e.details("site", id)["Fetch"]["output"].(map[string]any)
	if got, want := fmt.Sprint(output["outputVariables"]), fmt.Sprintf("map[AuthorDate:2026-01-02T03:04:05Z BranchName:main CommitId:%s CommitMessage:Tide 1 ConnectionArn:%s FullRepositoryName:tide/pools]", cpCommitID("1"), arn); got != want {
		t.Errorf("%s\n%s", got, want)
	}
	if got := fmt.Sprint(e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "site", "pipelineExecutionId": id}))["pipelineExecution"].(map[string]any)["artifactRevisions"]); got != "[map[name:app revisionId:"+cpCommitID("1")+"]]" {
		t.Errorf("the revisions are %s", got)
	}

	// Another branch, a tag and an unchanged branch start nothing.
	repository.push("refs/heads/other", "2")
	repository.push("refs/tags/v2", "2")
	e.watch()
	repository.push("refs/heads/main", "3")
	e.watch()
	e.watch()
	if got := e.executions("site"); got != "CreatePipeline 1 Succeeded, WebhookV2 3 Succeeded, " {
		t.Error(got)
	}

	// Without change detection only a request starts it.
	e.create(cpConnected("manual", arn, cpDeployAction(), map[string]any{"DetectChanges": "false"}, nil))
	e.ends()
	e.watch()
	repository.push("refs/heads/main", "4")
	e.watch()
	e.ends()
	e.start("manual")
	if got := e.executions("manual"); got != "CreatePipeline 3 Succeeded, StartPipelineExecution 4 Succeeded, " {
		t.Error(got)
	}
}

func TestCodePipelineTriggersSelectTagsAndBranches(t *testing.T) {
	e, repository, arn := newCPSourceEnv(t)
	trigger := func(push ...any) func(map[string]any) {
		return func(p map[string]any) {
			git := map[string]any{"sourceActionName": "Fetch"}
			if len(push) > 0 {
				git["push"] = push
			}
			p["triggers"] = []any{map[string]any{"providerType": "CodeStarSourceConnection", "gitConfiguration": git}}
		}
	}
	filter := func(member string, includes, excludes []any) map[string]any {
		sides := map[string]any{"includes": includes}
		if excludes != nil {
			sides["excludes"] = excludes
		}
		return map[string]any{member: sides}
	}
	e.create(cpConnected("tags", arn, cpDeployAction(), map[string]any{"DetectChanges": "false"}, trigger(filter("tags", []any{"v*"}, []any{"v*-rc"}))))
	e.create(cpConnected("branches", arn, cpDeployAction(), nil, trigger(filter("branches", []any{"feature/**", "{fix,hot}-?"}, nil))))
	e.create(cpConnected("any", arn, cpDeployAction(), map[string]any{"DetectChanges": "false"}, trigger()))
	e.ends()
	for ref, commit := range map[string]string{"refs/tags/v2": "2", "refs/tags/v3-rc": "3", "refs/tags/x": "4", "refs/heads/feature/a/b": "5", "refs/heads/hot-1": "6", "refs/heads/hot-12": "7", "refs/heads/main": "8"} {
		repository.push(ref, commit)
	}
	e.watch()
	for name, want := range map[string]string{"tags": "WebhookV2 2 Succeeded, ", "any": "WebhookV2 8 Succeeded, ", "branches": "WebhookV2 5 Succeeded, WebhookV2 6 Succeeded, "} {
		if got := e.executions(name); got != "CreatePipeline 1 Succeeded, "+want {
			t.Errorf("%s: %s", name, got)
		}
	}
	for reason, change := range map[string]func(map[string]any){
		"pull requests": func(p map[string]any) {
			trigger()(p)
			p["triggers"].([]any)[0].(map[string]any)["gitConfiguration"].(map[string]any)["pullRequest"] = []any{map[string]any{"events": []any{"OPEN"}}}
		},
		"filePaths":              trigger(map[string]any{"filePaths": map[string]any{"includes": []any{"a"}}}),
		"either branches or tag": trigger(map[string]any{"branches": map[string]any{"includes": []any{"a"}}, "tags": map[string]any{"includes": []any{"a"}}}),
		"a pattern":              trigger(filter("tags", []any{"v[0-9]"}, nil)),
	} {
		name := strings.ReplaceAll(reason, " ", "-")
		e.create(cpConnected(name, arn, cpDeployAction(), nil, change))
		if r := e.cp("StartPipelineExecution", map[string]any{"name": name}); r.status != 400 || !strings.Contains(r.raw, reason) {
			t.Errorf("%s: %d %s", reason, r.status, r.raw)
		}
	}
}

func TestCodePipelineGivesABuildAFullClone(t *testing.T) {
	e, _, arn := newCPSourceEnv(t)
	config := map[string]any{"OutputArtifactFormat": "CODEBUILD_CLONE_REF"}
	last := cpBuildAction("Compile", nil)
	last["namespace"] = "Built"
	e.create(cpConnected("site", arn, last, config, nil))
	if got := e.executions("site"); got != "CreatePipeline 1 Succeeded, " {
		t.Fatal(got)
	}
	id := e.start("site")
	e.ends()
	if got := lookupPath(e.details("site", id)["Compile"], "output.outputVariables.HEAD"); got != cpCommitID("1") {
		t.Errorf("the build has %v: %v", got, e.details("site", id)["Compile"])
	}
	last = cpBuildAction("Compile", map[string]any{"BuildspecOverride": `{version: 0.2, phases: {build: {commands: ["true"]}}}`})
	e.create(cpConnected("inline", arn, last, config, nil))
	if got := e.executions("inline"); got != "CreatePipeline 1 Succeeded, " {
		t.Errorf("a buildspec in one line: %s %v", got, e.action("inline", "Last", "Compile"))
	}
	e.denied = "codestar-connections:UseConnection"
	id = e.start("site")
	e.ends()
	if got := fmt.Sprint(e.details("site", id)["Compile"]["output"]); !strings.Contains(got, "DOWNLOAD_SOURCE, Code: ACCESS_DENIED") {
		t.Error(got)
	}
}

func TestCodePipelineSourceFailuresAndInterruptions(t *testing.T) {
	e, repository, arn := newCPSourceEnv(t)
	pending := e.connect(cpCurrentTarget, map[string]any{"ConnectionName": "rocks", "ProviderType": "GitHub"}, "CreateConnection")["ConnectionArn"].(string)
	failed := func(name string, config map[string]any) string {
		t.Helper()
		e.create(cpConnected(name, arn, cpDeployAction(), config, nil))
		if got := e.executions(name); got != "CreatePipeline - Failed, " {
			t.Errorf("%s: %s", name, got)
		}
		return fmt.Sprint(e.action(name, "Source", "Fetch")["errorDetails"])
	}
	for name, one := range map[string]struct {
		config map[string]any
		want   string
	}{
		"unready":    {map[string]any{"ConnectionArn": pending}, "handshake is not complete"},
		"unknown":    {map[string]any{"ConnectionArn": arn + "0"}, "does not exist"},
		"branch":     {map[string]any{"BranchName": "none"}, "No branch none"},
		"repository": {map[string]any{"FullRepositoryId": "tide/none"}, "Repository not found"},
	} {
		if got := failed(name, one.config); !strings.Contains(got, one.want) || !strings.Contains(got, "ConfigurationError") {
			t.Errorf("%s: %s", name, got)
		}
	}
	e.mu.Lock()
	e.roles[cpTestRole] = map[string]bool{"codestar-connections:UseConnection": true}
	e.mu.Unlock()
	if got := failed("role", nil); !strings.Contains(got, "PermissionError") {
		t.Error(got)
	}
	e.mu.Lock()
	e.roles[cpTestRole] = map[string]bool{}
	e.mu.Unlock()

	// An abandoned source stays abandoned, and an interrupted one continues.
	repository.wait = make(chan struct{})
	e.create(cpConnected("site", arn, cpDeployAction(), nil, nil))
	id := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "site"}))["pipelineExecutionSummaries"].([]any)[0].(map[string]any)["pipelineExecutionId"]
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "site", "pipelineExecutionId": id, "abandon": true}))
	second := e.start("site")
	e.h.engine.fetches.close()
	if got := e.action("site", "Source", "Fetch")["status"]; got != "InProgress" {
		t.Errorf("the interrupted source is %v", got)
	}
	e.h.engine.fetches = cpFetches{}
	close(repository.wait)
	e.watch()
	if got := e.executions("site"); got != "CreatePipeline - Stopped, StartPipelineExecution 1 Succeeded, " || e.status("site", second) != "Succeeded" {
		t.Error(got)
	}

	// The next start of the simulator can lack the connection.
	repository.wait = make(chan struct{})
	third := e.start("site")
	e.h.engine.fetches.close()
	e.h.engine.fetches, e.h.engine.cfg.Repositories = cpFetches{}, nil
	e.action("site", "Source", "Fetch")
	e.ends()
	if got := fmt.Sprint(e.action("site", "Source", "Fetch")["errorDetails"]); !strings.Contains(got, "without --code-connection") || e.status("site", third) != "Failed" {
		t.Error(got)
	}
}

func TestCodePipelineAddsItsColumnsToAnEarlierDatabase(t *testing.T) {
	e := newCPEnv(t)
	for _, column := range []string{"trigger_type", "sources"} {
		if _, err := e.h.db.Exec("ALTER TABLE aws_codepipeline_executions DROP COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := cpMigrate(e.h.db); err != nil {
			t.Fatal(err)
		}
	}
	e.create(cpDirect("site"))
	if id := e.start("site"); e.status("site", id) != "Succeeded" {
		t.Error("the pipeline does not run")
	}
}

func TestCodePipelineForgetsWhatItReadOfAnEarlierSource(t *testing.T) {
	e, repository, arn := newCPSourceEnv(t)
	e.create(cpConnected("site", arn, cpDeployAction(), nil, nil))
	e.watch()
	repository.push("refs/heads/main", "2")
	repository.read = func() {
		e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpConnected("site", arn, cpDeployAction(), map[string]any{"FullRepositoryId": "tide/other"}, nil)}))
	}
	e.watch()
	if got := e.executions("site"); got != "CreatePipeline 1 Succeeded, " {
		t.Error(got)
	}
	r, err := findARN(e.h.engine.store.db, "codepipeline", "arn:aws:codepipeline:us-east-1:000000000000:site")
	if err != nil {
		t.Fatal(err)
	}
	if e.count("SELECT count(*) FROM aws_codepipeline_sources WHERE source=?", cpSourceKey(r.Document, "Fetch")) != 0 {
		t.Error("the refs of one repository count for another one")
	}
}
