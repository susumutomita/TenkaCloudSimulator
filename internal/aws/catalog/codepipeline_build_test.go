package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cpBuildAction is a CodeBuild action that builds the source artifact.
func cpBuildAction(name string, configuration map[string]any) map[string]any {
	config := map[string]any{"ProjectName": "compile"}
	for key, value := range configuration {
		if config[key] = value; value == "" {
			delete(config, key)
		}
	}
	return cpDeclared(name, "Build", "CodeBuild", map[string]any{"configuration": config, "inputArtifacts": []any{map[string]any{"name": "app"}}})
}

// cpBuildHost gives a build the objects of the test store of the pipeline.
type cpBuildHost struct {
	*shellHost
	e *cpEnv
}

func (h cpBuildHost) Object(_ context.Context, bucket, key string) ([]byte, error) {
	return []byte(h.e.stored(bucket, key)), nil
}

func (h cpBuildHost) Store(_ context.Context, bucket, key string, data []byte, _ map[string]string) error {
	h.e.object("us-east-1", bucket, key, "b", string(data))
	return nil
}

func newCPBuildEnv(t *testing.T, buildspec string) *cpEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the commands need a POSIX shell")
	}
	e := newCPEnv(t)
	now := e.h.now
	e.h = newHarness(t, codePipeline, codeBuild)
	e.h.now = now
	e.install(e.h)
	for _, bucket := range []string{"source", "artifacts", "site"} {
		e.bucket("us-east-1", bucket, true)
	}
	e.object("us-east-1", "source", "app.zip", "v1", string(sourceArchive(t, "buildspec.yml", buildspec, "data.txt", "seven")))
	e.h.engine.cfg.BuildContainers = NewBuildContainers([]string{"aws/codebuild/standard:7.0"}, func(order BuildOrder) BuildHost {
		return cpBuildHost{&shellHost{order: order, root: t.TempDir()}, e}
	})
	t.Cleanup(func() { e.h.engine.cfg.BuildContainers.Close() })
	expect(t, (&cbTest{e.h}).call("CreateProject", cbProject("compile", "", func(p map[string]any) {
		p["source"] = map[string]any{"type": "CODEPIPELINE"}
		p["artifacts"] = map[string]any{"type": "CODEPIPELINE"}
	})), 200, "")
	return e
}

// ends waits for the executions without a request to the pipeline, because the
// end of a build moves its execution on.
func (e *cpEnv) ends() {
	e.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); e.count("SELECT count(*) FROM aws_codepipeline_executions WHERE place<>'done'") > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatal("the execution does not end")
		}
	}
}

func (e *cpEnv) details(name, execution string) map[string]map[string]any {
	e.t.Helper()
	out := map[string]map[string]any{}
	for _, item := range e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": name, "filter": map[string]any{"pipelineExecutionId": execution}}))["actionExecutionDetails"].([]any) {
		detail := item.(map[string]any)
		out[detail["actionName"].(string)] = detail
	}
	return out
}

func TestCodePipelineBuildsTheArtifactAndPassesItOn(t *testing.T) {
	e := newCPBuildEnv(t, `version: 0.2
env:
  exported-variables: [TAG]
phases:
  build:
    commands:
      - test "$CODEBUILD_INITIATOR" = codepipeline/b
      - test "$CODEBUILD_RESOLVED_SOURCE_VERSION" = "$VERSION"
      - export TAG="$VERSION-$(cat data.txt)"
      - echo "$RUN" > out.txt
artifacts:
  files: [out.txt]
`)
	e.create(cpDeclaration("b", func(p map[string]any) {
		compile := cpBuildAction("Compile", map[string]any{"PrimarySource": "app",
			"EnvironmentVariables": `[{"name":"VERSION","value":"#{SourceVariables.VersionId}"},{"name":"RUN","value":"#{codepipeline.PipelineExecutionId}","type":"PLAINTEXT"}]`})
		compile["outputArtifacts"], compile["namespace"] = []any{map[string]any{"name": "bundle"}}, "Built"
		check := cpBuildAction("Check", map[string]any{"BuildspecOverride": "version: 0.2\nphases: {build: {commands: [test -s out.txt]}}\n"})
		check["actionTypeId"].(map[string]any)["category"] = "Test"
		check["inputArtifacts"] = []any{map[string]any{"name": "bundle"}}
		publish := cpDeployAction()
		publish["runOrder"], publish["inputArtifacts"] = 2, []any{map[string]any{"name": "bundle"}}
		publish["configuration"].(map[string]any)["ObjectKey"] = "live/#{Built.TAG}.zip"
		p["stages"] = []any{p["stages"].([]any)[0], cpStageOf("Build", compile), cpStageOf("Release", check, publish)}
	}))
	id := e.start("b")
	e.ends()
	details := e.details("b", id)
	if e.status("b", id) != "Succeeded" {
		t.Fatalf("%v", details)
	}
	data := e.stored("site", "live/v1-seven.zip")
	archive, err := zip.NewReader(strings.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 1 {
		t.Fatalf("%q %v", data, err)
	}
	file, err := archive.Open("out.txt")
	if err != nil {
		t.Fatal(err)
	}
	if text, err := io.ReadAll(file); err != nil || string(text) != id+"\n" {
		t.Fatalf("%q %v", text, err)
	}
	output := details["Compile"]["output"].(map[string]any)
	build := output["executionResult"].(map[string]any)["externalExecutionId"].(string)
	stored := (&cbTest{e.h}).get(build)
	location := output["outputArtifacts"].([]any)[0].(map[string]any)["s3location"].(map[string]any)
	if stored["initiator"] != "codepipeline/b" || stored["resolvedSourceVersion"] != "v1" || stored["source"].(map[string]any)["type"] != "CODEPIPELINE" ||
		stored["artifacts"].(map[string]any)["location"] != "arn:aws:s3:::artifacts/"+location["key"].(string) {
		t.Errorf("build %v", stored)
	}
	if text, _ := json.Marshal(details["Publish"]["input"].(map[string]any)["resolvedConfiguration"]); !bytes.Contains(text, []byte("live/v1-seven.zip")) {
		t.Errorf("resolved %s", text)
	}
	if got := e.action("b", "Build", "Compile")["externalExecutionId"]; got != build {
		t.Errorf("state names the build %v", got)
	}
	// Only a pipeline can start the build of such a project.
	expect(t, (&cbTest{e.h}).call("StartBuild", map[string]any{"projectName": "compile"}), 400, "InvalidInputException")
}

func TestCodePipelineFailsWithItsBuild(t *testing.T) {
	e := newCPBuildEnv(t, "version: 0.2\nphases: {build: {commands: [exit 3]}}\n")
	for name, c := range map[string]struct {
		config map[string]any
		deny   string
		say    string
	}{
		"command":  {nil, "", "Build terminated with state: FAILED. Phase: BUILD, Code: COMMAND_EXECUTION_ERROR"},
		"project":  {map[string]any{"ProjectName": "absent"}, "", "Error calling startBuild: The project absent does not exist."},
		"role":     {nil, "codebuild:StartBuild", "does not allow codebuild:StartBuild"},
		"variable": {map[string]any{"EnvironmentVariables": `[{"name":"A","value":"#{SourceVariables.Absent}"}]`}, "", "#{SourceVariables.Absent} was not produced"},
		"control":  {map[string]any{"EnvironmentVariables": `[{"name":"A","value":"\u0001"}]`}, "", "control characters"},
	} {
		e.mu.Lock()
		e.roles[cpTestRole] = map[string]bool{c.deny: true}
		e.mu.Unlock()
		e.create(cpDeclaration(name, func(p map[string]any) {
			p["stages"].([]any)[1] = cpStageOf("Build", cpBuildAction("Compile", c.config))
		}))
		id := e.start(name)
		e.ends()
		if text, _ := json.Marshal(e.details(name, id)["Compile"]["output"]); e.status(name, id) != "Failed" || !bytes.Contains(text, []byte(c.say)) {
			t.Errorf("%s: %s", name, text)
		}
	}
}

// An execution holds its stage while the build runs, and StopBuild ends both.
func TestCodePipelineWaitsForItsBuild(t *testing.T) {
	e := newCPBuildEnv(t, "version: 0.2\nphases: {build: {commands: [sleep 60]}}\n")
	e.create(cpDeclaration("w", func(p map[string]any) { p["stages"].([]any)[1] = cpStageOf("Build", cpBuildAction("Compile", nil)) }))
	first, second := e.start("w"), e.start("w")
	action := e.action("w", "Build", "Compile")
	if action["status"] != "InProgress" || action["token"] != nil || e.inbound("w", "Build") != second {
		t.Fatalf("%v", e.stage("w", "Build"))
	}
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "w", "pipelineExecutionId": second}))
	expect(t, (&cbTest{e.h}).call("StopBuild", map[string]any{"id": action["externalExecutionId"]}), 200, "")
	e.ends()
	if e.status("w", first) != "Failed" || e.status("w", second) != "Stopped" || !strings.Contains(e.action("w", "Build", "Compile")["errorDetails"].(map[string]any)["message"].(string), "STOPPED") {
		t.Fatalf("%v", e.stage("w", "Build"))
	}
}
