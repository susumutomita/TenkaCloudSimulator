package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// cbYear is the documented retention of build history, 1 year, counted as 365
// days. It is spelled out here, not taken from the implementation.
const cbYear = 365 * 24 * time.Hour

const cbRole = "arn:aws:iam::000000000000:role/codebuild-service"

type cbTest struct{ *harness }

func newCBTest(t *testing.T) *cbTest {
	t.Helper()
	c := &cbTest{newHarness(t, codeBuild)}
	// A clock with milliseconds, so second-resolution arithmetic is visible.
	c.now = c.now.Add(137 * time.Millisecond)
	return c
}

// sendCtx performs one JSON 1.1 request signed for a Region. It never calls
// t.Fatal, so it is safe in goroutines.
func (c *cbTest) sendCtx(ctx context.Context, region, op string, input any) reply {
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "CodeBuild_20161006."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "codebuild", region)
	recorder := httptest.NewRecorder()
	c.engine.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

// The project's own inline buildspec follows the same rule as an override: a
// C0 or C1 control other than a line break or tab refuses the build, quoted
// or not, and nothing is stored. The project itself is stored as AWS does.
func TestCodeBuildStartRefusesControlsInTheProjectBuildspec(t *testing.T) {
	c := newCBTest(t)
	for i, command := range []string{"\"true\u0085\"", "true\u0085", "\"true\u0001\"", "true\u007f"} {
		name := fmt.Sprintf("pj%d", i)
		c.project(name, cbSpec("build", command))
		before := c.dump()
		r := c.call("StartBuild", map[string]any{"projectName": name})
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, "control characters") || c.dump() != before {
			t.Fatalf("%q: %s", command, r.raw)
		}
	}
}

func (c *cbTest) send(region, op string, input any) reply {
	return c.sendCtx(context.Background(), region, op, input)
}

func (c *cbTest) call(op string, input any) reply { return c.send("us-east-1", op, input) }

// cbProject is a project inside the build fixture; change edits it.
func cbProject(name, buildspec string, change func(map[string]any)) map[string]any {
	project := map[string]any{
		"name":        name,
		"source":      map[string]any{"type": "NO_SOURCE", "buildspec": buildspec},
		"artifacts":   map[string]any{"type": "NO_ARTIFACTS"},
		"environment": map[string]any{"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL"},
		"serviceRole": cbRole,
		"logsConfig":  map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED"}},
	}
	if change != nil {
		change(project)
	}
	return project
}

func cbSpec(phases ...string) string {
	spec := "version: 0.2\nphases:\n"
	for i := 0; i+1 < len(phases); i += 2 {
		spec += "  " + phases[i] + ":\n    commands:\n"
		for _, command := range strings.Split(phases[i+1], ";") {
			spec += "      - " + command + "\n"
		}
	}
	return spec
}

func (c *cbTest) project(name, buildspec string) {
	c.t.Helper()
	expect(c.t, c.call("CreateProject", cbProject(name, buildspec, nil)), 200, "")
}

func (c *cbTest) start(name string, extra map[string]any) map[string]any {
	c.t.Helper()
	input := map[string]any{"projectName": name}
	for k, v := range extra {
		input[k] = v
	}
	r := c.call("StartBuild", input)
	expect(c.t, r, 200, "")
	return r.body["build"].(map[string]any)
}

func (c *cbTest) get(id string) map[string]any {
	c.t.Helper()
	r := c.call("BatchGetBuilds", map[string]any{"ids": []any{id}})
	expect(c.t, r, 200, "")
	builds := r.body["builds"].([]any)
	if len(builds) != 1 {
		c.t.Fatalf("build %s not returned: %s", id, r.raw)
	}
	return builds[0].(map[string]any)
}

// phases renders the reported phases as TYPE=STATUS(duration) words.
func cbPhases(build map[string]any) string {
	var words []string
	for _, item := range build["phases"].([]any) {
		phase := item.(map[string]any)
		word := str(phase["phaseType"])
		if status := str(phase["phaseStatus"]); status != "" {
			word += "=" + status
		}
		if d, ok := phase["durationInSeconds"]; ok {
			word += fmt.Sprintf("(%v)", d)
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

func (c *cbTest) dump() string {
	c.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT * FROM aws_codebuild_builds ORDER BY region,id", "SELECT * FROM aws_codebuild_numbers ORDER BY region,project_seq",
		"SELECT * FROM aws_codebuild_deleted_tokens ORDER BY region,token_hash",
		"SELECT * FROM aws_catalog_resources ORDER BY arn"} {
		rows, err := c.db.Query(query)
		if err != nil {
			c.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				c.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func (c *cbTest) restart() {
	c.t.Helper()
	engine, err := New(c.db, c.engine.cfg, []*Service{codeBuild})
	if err != nil {
		c.t.Fatal(err)
	}
	c.engine = engine
}

func (c *cbTest) advance(d time.Duration) { c.now = c.now.Add(d) }

func cbStrings(value any) []string {
	out := []string{}
	items, _ := value.([]any)
	for _, item := range items {
		out = append(out, str(item))
	}
	return out
}

func TestCodeBuildBuildRunsItsBuildspecOnTheEngineClock(t *testing.T) {
	c := newCBTest(t)
	c.project("demo", cbSpec("install", "sleep 2", "pre_build", "true", "build", "sleep 10;true", "post_build", "sleep 3"))
	started := c.now
	build := c.start("demo", nil)
	id := str(build["id"])
	if !cbBuildID.MatchString(id) || !strings.HasPrefix(id, "demo:") || build["arn"] != "arn:aws:codebuild:us-east-1:000000000000:build/"+id {
		t.Fatalf("identity %v %v", build["id"], build["arn"])
	}
	// JSON 1.1 timestamps are epoch seconds with milliseconds, numbers are numbers.
	wantStart := json.Number(fmt.Sprintf("%d.137", started.Unix()))
	if build["startTime"] != wantStart || build["buildNumber"] != json.Number("1") || build["timeoutInMinutes"] != json.Number("60") || build["buildComplete"] != false {
		t.Fatalf("wire types %v", build)
	}
	if build["buildStatus"] != "IN_PROGRESS" || build["currentPhase"] != "INSTALL" || cbPhases(build) != "SUBMITTED=SUCCEEDED(0) INSTALL=IN_PROGRESS" {
		t.Fatalf("a new build is in its first phase: %v %s", build["currentPhase"], cbPhases(build))
	}
	if _, ended := build["endTime"]; ended {
		t.Fatal("a running build has no endTime")
	}
	source := build["source"].(map[string]any)
	logs := build["logs"].(map[string]any)["cloudWatchLogs"].(map[string]any)
	environment := build["environment"].(map[string]any)
	if source["type"] != "NO_SOURCE" || !strings.Contains(str(source["buildspec"]), "sleep 10") || logs["status"] != "DISABLED" ||
		environment["image"] != "aws/codebuild/standard:7.0" || build["serviceRole"] != cbRole || build["queuedTimeoutInMinutes"] != json.Number("480") || build["projectName"] != "demo" {
		t.Fatalf("the build echoes what it ran with: %v", build)
	}
	for _, member := range []string{"artifacts", "initiator", "resolvedSourceVersion", "exportedEnvironmentVariables", "networkInterface"} {
		if _, present := build[member]; present {
			t.Fatalf("%s is not produced by the fixture", member)
		}
	}

	c.advance(2 * time.Second) // INSTALL and the instant PRE_BUILD end exactly now
	if got := c.get(id); got["currentPhase"] != "BUILD" || cbPhases(got) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(2) PRE_BUILD=SUCCEEDED(0) BUILD=IN_PROGRESS" {
		t.Fatalf("after 2s: %v %s", got["currentPhase"], cbPhases(got))
	}
	c.advance(12*time.Second + 999*time.Millisecond)
	if got := c.get(id); got["buildStatus"] != "IN_PROGRESS" || got["currentPhase"] != "POST_BUILD" {
		t.Fatalf("one millisecond before the end: %v %v", got["buildStatus"], got["currentPhase"])
	}
	c.advance(time.Millisecond)
	done := c.get(id)
	wantEnd := json.Number(fmt.Sprintf("%d.137", started.Add(15*time.Second).Unix()))
	if done["buildStatus"] != "SUCCEEDED" || done["buildComplete"] != true || done["currentPhase"] != "COMPLETED" || done["endTime"] != wantEnd ||
		cbPhases(done) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(2) PRE_BUILD=SUCCEEDED(0) BUILD=SUCCEEDED(10) POST_BUILD=SUCCEEDED(3) COMPLETED" {
		t.Fatalf("finished build %v %s", done, cbPhases(done))
	}
	last := done["phases"].([]any)[5].(map[string]any)
	post := done["phases"].([]any)[4].(map[string]any)
	if last["startTime"] != wantEnd || post["endTime"] != wantEnd || len(last) != 2 {
		t.Fatalf("COMPLETED carries only its start: %v %v", last, post)
	}
	// Far later the build reads the same; nothing advanced it in the background.
	c.advance(300 * 24 * time.Hour)
	if later := c.get(id); fmt.Sprint(later) != fmt.Sprint(done) {
		t.Fatalf("a finished build changed:\n%v\n%v", later, done)
	}
}

func TestCodeBuildPhaseFailuresFollowTheDocumentedTransitions(t *testing.T) {
	cases := []struct {
		name, spec, status, phases string
	}{
		{"install", cbSpec("install", "sleep 1;false;sleep 50", "build", "sleep 5"), "FAILED", "SUBMITTED=SUCCEEDED(0) INSTALL=FAILED(1) COMPLETED"},
		{"prebuild", cbSpec("pre_build", "false", "build", "sleep 5", "post_build", "sleep 5"), "FAILED", "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=FAILED(0) COMPLETED"},
		{"build", cbSpec("build", "sleep 2;false;sleep 9", "post_build", "sleep 3"), "FAILED", "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=FAILED(2) POST_BUILD=SUCCEEDED(3) COMPLETED"},
		{"postbuild", cbSpec("build", "true", "post_build", "sleep 1;false"), "FAILED", "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=SUCCEEDED(0) POST_BUILD=FAILED(1) COMPLETED"},
		{"nophases", "version: 0.2\nphases: {}\n", "SUCCEEDED", "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=SUCCEEDED(0) POST_BUILD=SUCCEEDED(0) COMPLETED"},
		{"quoted", "version: 0.2\nphases:\n  build:\n    commands: [\"  sleep 4 \", 'true']\n", "SUCCEEDED", "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=SUCCEEDED(4) POST_BUILD=SUCCEEDED(0) COMPLETED"},
	}
	c := newCBTest(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c.project(tc.name, tc.spec)
			id := str(c.start(tc.name, nil)["id"])
			c.advance(time.Hour)
			got := c.get(id)
			if got["buildStatus"] != tc.status || cbPhases(got) != tc.phases {
				t.Fatalf("%v %s", got["buildStatus"], cbPhases(got))
			}
			for _, item := range got["phases"].([]any) {
				phase := item.(map[string]any)
				contexts, has := phase["contexts"].([]any)
				if (phase["phaseStatus"] == "FAILED") != has {
					t.Fatalf("only a failed phase explains itself: %v", phase)
				}
				if has {
					context := contexts[0].(map[string]any)
					if context["statusCode"] != "COMMAND_EXECUTION_ERROR" || context["message"] != "Error while executing command: false. Reason: exit status 1" {
						t.Fatalf("context %v", context)
					}
				}
			}
		})
	}
}

func TestCodeBuildRefusesBuildspecsOutsideTheFixture(t *testing.T) {
	many := "version: 0.2\nphases:\n  build:\n    commands:\n" + strings.Repeat("      - true\n", cbMaxCommands+1)
	bad := map[string]string{
		"empty":           "  ",
		"path":            "config/buildspec.yml",
		"s3":              "arn:aws:s3:::bucket/buildspec.yml",
		"not yaml":        "version: [0.2",
		"two documents":   "version: 0.2\nphases: {}\n---\nversion: 0.2\nphases: {}\n",
		"version 0.1":     "version: 0.1\nphases: {}\n",
		"no version":      "phases: {}\n",
		"no phases":       "version: 0.2\n",
		"null phases":     "version: 0.2\nphases:\n",
		"env":             "version: 0.2\nenv:\n  variables:\n    A: b\nphases: {}\n",
		"artifacts":       "version: 0.2\nphases: {}\nartifacts:\n  files: ['**/*']\n",
		"unknown phase":   "version: 0.2\nphases:\n  deploy:\n    commands: [true]\n",
		"finally":         "version: 0.2\nphases:\n  build:\n    commands: [true]\n    finally: [true]\n",
		"on-failure":      "version: 0.2\nphases:\n  build:\n    on-failure: CONTINUE\n    commands: [true]\n",
		"runtime":         "version: 0.2\nphases:\n  install:\n    runtime-versions:\n      python: 3.x\n",
		"no commands":     "version: 0.2\nphases:\n  build: {}\n",
		"scalar commands": "version: 0.2\nphases:\n  build:\n    commands: true\n",
		"nested command":  "version: 0.2\nphases:\n  build:\n    commands:\n      - [true]\n",
		"echo":            cbSpec("build", "echo hello"),
		"exit":            cbSpec("build", "exit 1"),
		"sleep fraction":  cbSpec("build", "sleep 1.5"),
		"sleep suffix":    cbSpec("build", "sleep 2m"),
		"sleep 7 digits":  cbSpec("build", "sleep 1000000"),
		"sleep negative":  cbSpec("build", "sleep -1"),
		"two spaces":      cbSpec("build", "sleep  1"),
		"chained":         cbSpec("build", "true && true"),
		"after a failure": cbSpec("build", "false;make test"),
		"duplicate key":   "version: 0.2\nphases:\n  build:\n    commands: [true]\n  build:\n    commands: [false]\n",
		"duplicate root":  "version: 0.2\nversion: 0.2\nphases: {}\n",
		"anchor":          "version: 0.2\nphases:\n  build: &b\n    commands: [true]\n  post_build: *b\n",
		"command anchor":  "version: 0.2\nphases:\n  build:\n    commands: [&c true]\n",
		"list anchor":     "version: 0.2\nphases:\n  build:\n    commands: &l [true]\n",
		"root anchor":     "&r\nversion: 0.2\nphases: {}\n",
		"key anchor":      "version: 0.2\n&k phases: {}\n",
		"complex key":     "version: 0.2\n? [phases]\n: {}\nphases: {}\n",
		"sequence root":   "- version: 0.2\n",
		"too many":        many,
		"too long":        "version: 0.2\nphases: {}\n#" + strings.Repeat("x", cbMaxBuildspec),
	}
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	before := c.dump()
	for name, spec := range bad {
		t.Run(name, func(t *testing.T) {
			r := c.call("StartBuild", map[string]any{"projectName": "pj", "buildspecOverride": spec})
			expect(t, r, 400, "InvalidInputException")
			if !strings.Contains(r.raw, "buildspec") {
				t.Fatalf("the refusal names the buildspec: %s", r.raw)
			}
			if c.dump() != before {
				t.Fatal("a refused build left a trace")
			}
		})
	}
	// The same rules apply to the project's own buildspec.
	expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "source": map[string]any{"type": "NO_SOURCE", "buildspec": "config/buildspec.yml"}}), 200, "")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj"}), 400, "InvalidInputException")
	expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "source": map[string]any{"type": "NO_SOURCE"}}), 200, "")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj"}), 400, "InvalidInputException")
	// The boundary values are accepted.
	limit := "version: 0.2\nphases:\n  build:\n    commands:\n" + strings.Repeat("      - true\n", cbMaxCommands-1) + "      - sleep 999999\n"
	build := c.start("pj", map[string]any{"buildspecOverride": limit, "timeoutInMinutesOverride": 2160})
	c.advance(36 * time.Hour)
	if got := c.get(str(build["id"])); got["buildStatus"] != "TIMED_OUT" {
		t.Fatalf("status %v", got["buildStatus"])
	}
}

func TestCodeBuildStartRefusesProjectsOutsideTheFixtureWithoutATrace(t *testing.T) {
	spec := cbSpec("build", "true")
	set := func(member string, value any) func(map[string]any) {
		return func(p map[string]any) { p[member] = value }
	}
	environment := func(member string, value any) func(map[string]any) {
		return func(p map[string]any) { p["environment"].(map[string]any)[member] = value }
	}
	cases := []struct {
		name   string
		change func(map[string]any)
		member string
	}{
		{"s3-source", set("source", map[string]any{"type": "S3", "location": "bucket/source.zip", "buildspec": spec}), "source.type"},
		{"secondary-sources", set("secondarySources", []any{map[string]any{"type": "S3", "location": "b/k.zip", "sourceIdentifier": "extra"}}), "secondarySources"},
		{"secondary-versions", set("secondarySourceVersions", []any{map[string]any{"sourceIdentifier": "extra", "sourceVersion": "v1"}}), "secondarySourceVersions"},
		{"source-version", set("sourceVersion", "main"), "sourceVersion"},
		{"s3-artifacts", set("artifacts", map[string]any{"type": "S3", "location": "bucket"}), "artifacts.type"},
		{"secondary-artifacts", set("secondaryArtifacts", []any{map[string]any{"type": "S3", "location": "bucket", "artifactIdentifier": "extra"}}), "secondaryArtifacts"},
		{"s3-cache", set("cache", map[string]any{"type": "S3", "location": "bucket/cache"}), "cache.type"},
		{"local-cache", set("cache", map[string]any{"type": "LOCAL", "modes": []any{"LOCAL_SOURCE_CACHE"}}), "cache.type"},
		{"vpc", set("vpcConfig", map[string]any{"vpcId": "vpc-1", "subnets": []any{"subnet-1"}, "securityGroupIds": []any{"sg-1"}}), "vpcConfig"},
		{"efs", set("fileSystemLocations", []any{map[string]any{"type": "EFS", "location": "fs-1.efs.us-east-1.amazonaws.com:/", "mountPoint": "/mnt", "identifier": "efs"}}), "fileSystemLocations"},
		{"retries", set("autoRetryLimit", 2), "autoRetryLimit"},
		{"windows", environment("type", "WINDOWS_SERVER_2022_CONTAINER"), "environment.type"},
		{"lambda", environment("type", "LINUX_LAMBDA_CONTAINER"), "environment.type"},
		{"mac", environment("type", "MAC_ARM"), "environment.type"},
		{"fleet", environment("fleet", map[string]any{"fleetArn": "arn:aws:codebuild:us-east-1:000000000000:fleet/f:1"}), "environment.fleet"},
		{"registry", environment("registryCredential", map[string]any{"credential": "name", "credentialProvider": "SECRETS_MANAGER"}), "environment.registryCredential"},
		{"certificate", environment("certificate", "bucket/cert.pem"), "environment.certificate"},
		{"compute-config", environment("computeConfiguration", map[string]any{"vCpu": 2}), "environment.computeConfiguration"},
		{"docker-server", environment("dockerServer", map[string]any{"computeType": "BUILD_GENERAL1_SMALL"}), "environment.dockerServer"},
		{"parameter", environment("environmentVariables", []any{map[string]any{"name": "A", "value": "/a", "type": "PARAMETER_STORE"}}), "environment.environmentVariables"},
		{"secret", environment("environmentVariables", []any{map[string]any{"name": "A", "value": "s", "type": "SECRETS_MANAGER"}}), "environment.environmentVariables"},
		{"default-logs", func(p map[string]any) { delete(p, "logsConfig") }, "logsConfig.cloudWatchLogs.status"},
		{"cloudwatch", set("logsConfig", map[string]any{"cloudWatchLogs": map[string]any{"status": "ENABLED"}}), "logsConfig.cloudWatchLogs.status"},
		{"only-s3-disabled", set("logsConfig", map[string]any{"s3Logs": map[string]any{"status": "DISABLED"}}), "logsConfig.cloudWatchLogs.status"},
		{"s3-logs", set("logsConfig", map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED"}, "s3Logs": map[string]any{"status": "ENABLED", "location": "bucket/logs"}}), "logsConfig.s3Logs.status"},
	}
	c := newCBTest(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, c.call("CreateProject", cbProject(tc.name, spec, tc.change)), 200, "")
			before := c.dump()
			r := c.call("StartBuild", map[string]any{"projectName": tc.name})
			expect(t, r, 400, "InvalidInputException")
			if !strings.Contains(r.raw, tc.member+" ") {
				t.Fatalf("the refusal names %s: %s", tc.member, r.raw)
			}
			if c.dump() != before {
				t.Fatal("a refused build left a trace")
			}
		})
	}
	// What a NO_SOURCE build cannot use is accepted and echoed, not refused.
	expect(t, c.call("CreateProject", cbProject("wide", spec, func(p map[string]any) {
		p["source"] = map[string]any{"type": "NO_SOURCE", "buildspec": spec, "insecureSsl": false, "gitCloneDepth": 1}
		p["environment"] = map[string]any{"type": "ARM_CONTAINER", "image": "aws/codebuild/amazonlinux-aarch64-standard:3.0", "computeType": "BUILD_GENERAL1_LARGE", "privilegedMode": true,
			"imagePullCredentialsType": "CODEBUILD", "environmentVariables": []any{map[string]any{"name": "A", "value": "b", "type": "PLAINTEXT"}, map[string]any{"name": "C", "value": "d"}}}
		p["cache"] = map[string]any{"type": "NO_CACHE"}
		p["logsConfig"] = map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED"}, "s3Logs": map[string]any{"status": "DISABLED"}}
		p["encryptionKey"] = "alias/aws/s3"
		p["vpcConfig"] = map[string]any{}
		p["secondarySources"] = []any{}
		p["autoRetryLimit"] = 0
		p["buildBatchConfig"] = map[string]any{"timeoutInMins": 60}
	})), 200, "")
	build := c.start("wide", nil)
	environmentOut := build["environment"].(map[string]any)
	if environmentOut["type"] != "ARM_CONTAINER" || environmentOut["privilegedMode"] != true || len(environmentOut["environmentVariables"].([]any)) != 2 ||
		build["encryptionKey"] != "alias/aws/s3" || build["cache"].(map[string]any)["type"] != "NO_CACHE" || build["source"].(map[string]any)["gitCloneDepth"] != json.Number("1") ||
		build["logs"].(map[string]any)["s3Logs"].(map[string]any)["status"] != "DISABLED" {
		t.Fatalf("echo %v", build)
	}
	// logsConfigOverride decides the logs of one build, in both directions.
	expect(t, c.call("StartBuild", map[string]any{"projectName": "default-logs", "logsConfigOverride": map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED"}}}), 200, "")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "wide", "logsConfigOverride": map[string]any{"cloudWatchLogs": map[string]any{"status": "ENABLED"}}}), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "wide", "logsConfigOverride": map[string]any{}}), 400, "InvalidInputException")
}

func TestCodeBuildStartRefusesOverridesItWouldIgnore(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	before := c.dump()
	overrides := map[string]any{
		"sourceVersion": "main", "sourceTypeOverride": "NO_SOURCE", "sourceLocationOverride": "b/k.zip", "artifactsOverride": map[string]any{"type": "NO_ARTIFACTS"},
		"environmentVariablesOverride": []any{map[string]any{"name": "A", "value": "b"}}, "environmentTypeOverride": "LINUX_CONTAINER", "imageOverride": "x", "computeTypeOverride": "BUILD_GENERAL1_SMALL",
		"cacheOverride": map[string]any{"type": "NO_CACHE"}, "serviceRoleOverride": cbRole, "privilegedModeOverride": false, "queuedTimeoutInMinutesOverride": 5,
		"encryptionKeyOverride": "alias/k", "debugSessionEnabled": false, "autoRetryLimitOverride": 0, "gitCloneDepthOverride": 1, "insecureSslOverride": false,
		"reportBuildStatusOverride": false, "certificateOverride": "c", "imagePullCredentialsTypeOverride": "CODEBUILD", "secondarySourcesOverride": []any{},
		"secondarySourcesVersionOverride": []any{}, "secondaryArtifactsOverride": []any{}, "fleetOverride": map[string]any{}, "registryCredentialOverride": map[string]any{"credential": "c", "credentialProvider": "SECRETS_MANAGER"},
		"buildStatusConfigOverride": map[string]any{}, "gitSubmodulesConfigOverride": map[string]any{"fetchSubmodules": false}, "sourceAuthOverride": map[string]any{"type": "OAUTH"},
	}
	for member, value := range overrides {
		r := c.call("StartBuild", map[string]any{"projectName": "pj", member: value})
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, member+" is not supported") {
			t.Fatalf("%s: %s", member, r.raw)
		}
	}
	r := c.call("StartBuild", map[string]any{"projectName": "pj", "sourceVersion": "v", "imageOverride": "i"})
	if !strings.Contains(r.raw, "imageOverride, sourceVersion is not supported") {
		t.Fatalf("every unsupported member is named, in order: %s", r.raw)
	}
	// The model's own bounds come first.
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj", "timeoutInMinutesOverride": 4}), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj", "timeoutInMinutesOverride": 2161}), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": ""}), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{}), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "ghost"}), 400, "ResourceNotFoundException")
	if c.dump() != before {
		t.Fatal("a refused StartBuild left a trace")
	}
}

func TestCodeBuildStopBuildStopsOnlyARunningBuild(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("install", "sleep 5", "build", "sleep 60"))
	id := str(c.start("pj", nil)["id"])
	c.advance(7*time.Second + 600*time.Millisecond)
	stopped := c.call("StopBuild", map[string]any{"id": id})
	expect(t, stopped, 200, "")
	build := stopped.body["build"].(map[string]any)
	if build["buildStatus"] != "STOPPED" || build["buildComplete"] != true || build["currentPhase"] != "COMPLETED" ||
		cbPhases(build) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(5) PRE_BUILD=SUCCEEDED(0) BUILD=STOPPED(2) COMPLETED" {
		t.Fatalf("stopped build %v %s", build["buildStatus"], cbPhases(build))
	}
	end := build["endTime"]
	before := c.dump()
	c.advance(time.Hour)
	again := c.call("StopBuild", map[string]any{"id": id})
	expect(t, again, 200, "")
	if got := again.body["build"].(map[string]any); got["buildStatus"] != "STOPPED" || got["endTime"] != end || c.dump() != before {
		t.Fatalf("a second stop changes nothing: %v", got)
	}
	// A build that already ended keeps its final status.
	done := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "false")})["id"])
	before = c.dump()
	r := c.call("StopBuild", map[string]any{"id": done})
	expect(t, r, 200, "")
	if got := r.body["build"].(map[string]any); got["buildStatus"] != "FAILED" || c.dump() != before {
		t.Fatalf("a finished build is not stopped: %v", got["buildStatus"])
	}
	// Stopping exactly at the last instant is too late; one millisecond earlier is not.
	last := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "sleep 3")})["id"])
	early := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "sleep 3")})["id"])
	c.advance(2999 * time.Millisecond)
	expect(t, c.call("StopBuild", map[string]any{"id": early}), 200, "")
	c.advance(time.Millisecond)
	expect(t, c.call("StopBuild", map[string]any{"id": last}), 200, "")
	if a, b := c.get(early), c.get(last); a["buildStatus"] != "STOPPED" || b["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("boundary %v %v", a["buildStatus"], b["buildStatus"])
	}
	expect(t, c.call("StopBuild", map[string]any{"id": "pj:00000000-0000-4000-8000-000000000000"}), 400, "ResourceNotFoundException")
	expect(t, c.send("ap-northeast-1", "StopBuild", map[string]any{"id": id}), 400, "ResourceNotFoundException")
}

func TestCodeBuildTimeoutEndsABuildThatRunsLonger(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("install", "sleep 100", "build", "sleep 300", "post_build", "sleep 1"))
	expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "timeoutInMinutes": 5}), 200, "")
	late := str(c.start("pj", nil)["id"])
	exact := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "sleep 300")})["id"])
	long := str(c.start("pj", map[string]any{"timeoutInMinutesOverride": 7})["id"])
	if got := c.get(long); got["timeoutInMinutes"] != json.Number("7") {
		t.Fatalf("the override is the build's timeout: %v", got["timeoutInMinutes"])
	}
	c.advance(5*time.Minute - time.Millisecond)
	if got := c.get(late); got["buildStatus"] != "IN_PROGRESS" || got["currentPhase"] != "BUILD" {
		t.Fatalf("before the timeout: %v", got["buildStatus"])
	}
	c.advance(time.Millisecond)
	timedOut := c.get(late)
	if timedOut["buildStatus"] != "TIMED_OUT" || cbPhases(timedOut) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(100) PRE_BUILD=SUCCEEDED(0) BUILD=TIMED_OUT(200) COMPLETED" {
		t.Fatalf("timed out build %v %s", timedOut["buildStatus"], cbPhases(timedOut))
	}
	// A build that ends exactly at its timeout has finished.
	if got := c.get(exact); got["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("a build as long as its timeout succeeds: %v", got["buildStatus"])
	}
	if got := c.get(long); got["buildStatus"] != "IN_PROGRESS" {
		t.Fatalf("the longer override still runs: %v", got["buildStatus"])
	}
	// A stop after the timeout does not rewrite it.
	expect(t, c.call("StopBuild", map[string]any{"id": late}), 200, "")
	c.advance(time.Hour)
	if got := c.get(late); got["buildStatus"] != "TIMED_OUT" {
		t.Fatalf("status %v", got["buildStatus"])
	}
	if got := c.get(long); got["buildStatus"] != "SUCCEEDED" || cbPhases(got) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(100) PRE_BUILD=SUCCEEDED(0) BUILD=SUCCEEDED(300) POST_BUILD=SUCCEEDED(1) COMPLETED" {
		t.Fatalf("status %v %s", got["buildStatus"], cbPhases(got))
	}
}

func TestCodeBuildConcurrentBuildLimitCountsRunningBuildsAtTheEngineClock(t *testing.T) {
	c := newCBTest(t)
	spec := cbSpec("build", "sleep 30")
	expect(t, c.call("CreateProject", cbProject("zero", spec, func(p map[string]any) { p["concurrentBuildLimit"] = 0 })), 400, "InvalidInputException")
	expect(t, c.call("CreateProject", cbProject("minus", spec, func(p map[string]any) { p["concurrentBuildLimit"] = -1 })), 400, "InvalidInputException")
	expect(t, c.call("CreateProject", cbProject("two", spec, func(p map[string]any) { p["concurrentBuildLimit"] = 2 })), 200, "")
	c.project("free", spec)
	c.project("other", spec)
	first := str(c.start("two", nil)["id"])
	c.advance(10 * time.Second)
	second := str(c.start("two", nil)["id"])
	// Builds of other projects do not count.
	c.start("other", nil)
	before := c.dump()
	refused := c.call("StartBuild", map[string]any{"projectName": "two"})
	expect(t, refused, 400, "AccountLimitExceededException")
	if c.dump() != before {
		t.Fatal("a refused build left a trace")
	}
	// The first build ends by itself after 30 seconds; nothing has to observe it.
	c.advance(20*time.Second - time.Millisecond)
	expect(t, c.call("StartBuild", map[string]any{"projectName": "two"}), 400, "AccountLimitExceededException")
	c.advance(time.Millisecond)
	third := str(c.start("two", nil)["id"])
	expect(t, c.call("StartBuild", map[string]any{"projectName": "two"}), 400, "AccountLimitExceededException")
	// A stopped build frees its slot at once.
	expect(t, c.call("StopBuild", map[string]any{"id": third}), 200, "")
	c.start("two", nil)
	if got := c.get(first); got["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("first %v", got["buildStatus"])
	}
	if got := c.get(second); got["buildStatus"] != "IN_PROGRESS" {
		t.Fatalf("second %v", got["buildStatus"])
	}
	// A project without a limit is not limited.
	for range 5 {
		c.start("free", nil)
	}
	// UpdateProject validates the limit, and -1 removes it.
	expect(t, c.call("UpdateProject", map[string]any{"name": "two", "concurrentBuildLimit": 0}), 400, "InvalidInputException")
	expect(t, c.call("UpdateProject", map[string]any{"name": "two", "concurrentBuildLimit": -2}), 400, "InvalidInputException")
	lowered := c.call("UpdateProject", map[string]any{"name": "two", "concurrentBuildLimit": 1})
	expect(t, lowered, 200, "")
	if lowered.body["project"].(map[string]any)["concurrentBuildLimit"] != json.Number("1") {
		t.Fatalf("limit %v", lowered.body)
	}
	expect(t, c.call("StartBuild", map[string]any{"projectName": "two"}), 400, "AccountLimitExceededException")
	removed := c.call("UpdateProject", map[string]any{"name": "two", "concurrentBuildLimit": -1})
	expect(t, removed, 200, "")
	if _, kept := removed.body["project"].(map[string]any)["concurrentBuildLimit"]; kept {
		t.Fatalf("-1 removes the limit: %s", removed.raw)
	}
	c.start("two", nil)
}

func TestCodeBuildIdempotencyTokenReplaysForFiveMinutes(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 1"))
	c.project("qj", cbSpec("build", "sleep 1"))
	first := c.start("pj", map[string]any{"idempotencyToken": "tok", "timeoutInMinutesOverride": 10})
	c.advance(5*time.Minute - time.Millisecond)
	before := c.dump()
	replay := c.start("pj", map[string]any{"idempotencyToken": "tok", "timeoutInMinutesOverride": 10})
	if replay["id"] != first["id"] || replay["buildStatus"] != "SUCCEEDED" || c.dump() != before {
		t.Fatalf("a replay returns the same build as it reads now: %v", replay)
	}
	for _, changed := range []map[string]any{
		{"projectName": "pj", "idempotencyToken": "tok"},
		{"projectName": "pj", "idempotencyToken": "tok", "timeoutInMinutesOverride": 11},
		{"projectName": "qj", "idempotencyToken": "tok", "timeoutInMinutesOverride": 10},
	} {
		r := c.call("StartBuild", changed)
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, "idempotencyToken") {
			t.Fatalf("mismatch message %s", r.raw)
		}
	}
	if c.dump() != before {
		t.Fatal("a mismatched replay left a trace")
	}
	// The token is case sensitive, bound to its Region, and unused tokens start builds.
	if other := c.start("pj", map[string]any{"idempotencyToken": "TOK", "timeoutInMinutesOverride": 10}); other["id"] == first["id"] {
		t.Fatal("a different token must start a new build")
	}
	expect(t, c.send("ap-northeast-1", "StartBuild", map[string]any{"projectName": "pj", "idempotencyToken": "tok", "timeoutInMinutesOverride": 10}), 400, "ResourceNotFoundException")
	// The replay still works after the project is gone, and ends after five minutes.
	c.advance(time.Millisecond)
	fresh := c.start("pj", map[string]any{"idempotencyToken": "tok", "timeoutInMinutesOverride": 10})
	if fresh["id"] == first["id"] || fresh["buildNumber"] != json.Number("3") {
		t.Fatalf("after five minutes the token starts a new build: %v", fresh)
	}
	expect(t, c.call("DeleteProject", map[string]any{"name": "pj"}), 200, "")
	if replayed := c.start("pj", map[string]any{"idempotencyToken": "tok", "timeoutInMinutesOverride": 10}); replayed["id"] != fresh["id"] {
		t.Fatalf("replay after delete %v", replayed["id"])
	}
	// Builds without a token never replay each other.
	if a, b := c.start("qj", nil), c.start("qj", nil); a["id"] == b["id"] {
		t.Fatal("two builds without a token are two builds")
	}
}

func TestCodeBuildDeleteKeepsTokenUntilFiveMinutesFromStart(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	extra := map[string]any{"idempotencyToken": "tok"}
	id := str(c.start("pj", extra)["id"])
	c.advance(time.Minute)
	before := c.dump()
	ghost := "pj:00000000-0000-4000-8000-000000000000"
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{id, ghost}}), 400, "InvalidInputException")
	if c.dump() != before || c.start("pj", extra)["id"] != id {
		t.Fatal("a failed deletion changed the build or its token")
	}
	ids := map[string]any{"ids": []any{id}}
	expect(t, c.call("BatchDeleteBuilds", ids), 200, "")
	c.restart()
	r := c.call("BatchGetBuilds", ids)
	expect(t, r, 200, "")
	if len(r.body["builds"].([]any)) != 0 || fmt.Sprint(r.body["buildsNotFound"]) != "["+id+"]" {
		t.Fatalf("deleted build should be missing: %s", r.raw)
	}
	c.advance(4*time.Minute - time.Millisecond)
	before = c.dump()
	for _, input := range []map[string]any{
		{"projectName": "pj", "idempotencyToken": "tok"},
		{"projectName": "pj", "idempotencyToken": "tok", "timeoutInMinutesOverride": 10},
	} {
		expect(t, c.call("StartBuild", input), 400, "InvalidInputException")
	}
	expect(t, c.send("ap-northeast-1", "StartBuild", map[string]any{"projectName": "pj", "idempotencyToken": "tok"}), 400, "ResourceNotFoundException")
	if c.dump() != before {
		t.Fatal("retry after deletion changed the store")
	}
	c.advance(time.Millisecond)
	if fresh := c.start("pj", extra); fresh["id"] == id || fresh["buildNumber"] != json.Number("2") {
		t.Fatalf("expected a fresh build after five minutes: %v", fresh)
	}
	var n int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_codebuild_deleted_tokens").Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired tokens: %d, %v", n, err)
	}
}

func TestCodeBuildListsPageByHundredWithBoundTokens(t *testing.T) {
	c := newCBTest(t)
	c.project("many", cbSpec("build", "true"))
	c.project("few", cbSpec("build", "true"))
	var all, few []string
	for i := range 205 {
		all = append(all, str(c.start("many", nil)["id"]))
		if i < 3 {
			id := str(c.start("few", nil)["id"])
			all, few = append(all, id), append(few, id)
		}
	}
	slices.Sort(all)
	collect := func(op string, input map[string]any) ([]string, []string) {
		t.Helper()
		var ids, tokens []string
		for {
			r := c.call(op, input)
			expect(t, r, 200, "")
			page := cbStrings(r.body["ids"])
			token := str(r.body["nextToken"])
			if len(page) > cbPage || token != "" && len(page) != cbPage {
				t.Fatalf("page of %d with token %q", len(page), token)
			}
			ids = append(ids, page...)
			if token == "" {
				return ids, tokens
			}
			tokens = append(tokens, token)
			next := map[string]any{"nextToken": token}
			for k, v := range input {
				if k != "nextToken" {
					next[k] = v
				}
			}
			input = next
		}
	}
	ascending, tokens := collect("ListBuilds", map[string]any{"sortOrder": "ASCENDING"})
	if !slices.Equal(ascending, all) || len(tokens) != 2 {
		t.Fatalf("ascending lists %d of %d in %d pages", len(ascending), len(all), len(tokens)+1)
	}
	descending, _ := collect("ListBuilds", map[string]any{"sortOrder": "DESCENDING"})
	unsorted, defaultTokens := collect("ListBuilds", map[string]any{})
	slices.Reverse(all)
	if !slices.Equal(descending, all) || !slices.Equal(unsorted, all) {
		t.Fatal("descending by build ID is also the order without sortOrder")
	}
	// A token belongs to its operation, order and Region.
	expect(t, c.call("ListBuilds", map[string]any{"sortOrder": "DESCENDING", "nextToken": tokens[0]}), 400, "InvalidInputException")
	expect(t, c.call("ListBuilds", map[string]any{"nextToken": tokens[0]}), 400, "InvalidInputException")
	expect(t, c.call("ListBuilds", map[string]any{"sortOrder": "DESCENDING", "nextToken": defaultTokens[0]}), 200, "")
	expect(t, c.send("ap-northeast-1", "ListBuilds", map[string]any{"sortOrder": "ASCENDING", "nextToken": tokens[0]}), 400, "InvalidInputException")
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "many", "nextToken": tokens[0]}), 400, "InvalidInputException")
	for _, token := range []string{"x", tokens[0][:16], tokens[0] + "0", tokens[0][:16] + "zz", strings.ToUpper(tokens[0]), tokens[0][:16] + strings.ToUpper(tokens[0][16:])} {
		expect(t, c.call("ListBuilds", map[string]any{"sortOrder": "ASCENDING", "nextToken": token}), 400, "InvalidInputException")
	}
	// A page continues after a deleted cursor row. A build ID is <project>:<uuid>, so the cursor row is a build of
	// "many" whose number differs from run to run; what is left of "many" is worked out from that number.
	cursor := c.get(ascending[99])
	if cursor["projectName"] != "many" {
		t.Fatalf("the cursor row belongs to %v", cursor["projectName"])
	}
	var remaining []string // build numbers left in "many", newest first
	for n := 205; n >= 1; n-- {
		if s := fmt.Sprint(n); s != fmt.Sprint(cursor["buildNumber"]) {
			remaining = append(remaining, s)
		}
	}
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{ascending[99]}}), 200, "")
	if r := c.call("ListBuilds", map[string]any{"sortOrder": "ASCENDING", "nextToken": tokens[0]}); cbStrings(r.body["ids"])[0] != ascending[100] {
		t.Fatalf("continuation %s", r.raw)
	}

	// ListBuildsForProject: newest build number first, sortOrder only up to 100 builds.
	numbers := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			out = append(out, fmt.Sprint(c.get(id)["buildNumber"]))
		}
		return out
	}
	fewDefault, _ := collect("ListBuildsForProject", map[string]any{"projectName": "few"})
	fewAscending, _ := collect("ListBuildsForProject", map[string]any{"projectName": "few", "sortOrder": "ASCENDING"})
	fewDescending, _ := collect("ListBuildsForProject", map[string]any{"projectName": "few", "sortOrder": "DESCENDING"})
	if fmt.Sprint(numbers(fewDefault)) != "[3 2 1]" || !slices.Equal(fewAscending, few) || !slices.Equal(fewDescending, fewDefault) {
		t.Fatalf("project order %v %v", numbers(fewDefault), fewAscending)
	}
	manyIDs, manyTokens := collect("ListBuildsForProject", map[string]any{"projectName": "many"})
	if len(manyIDs) != 204 || len(manyTokens) != 2 {
		t.Fatalf("project pages %d %d", len(manyIDs), len(manyTokens))
	}
	if got := numbers(manyIDs); !slices.Equal(got, remaining) {
		t.Fatalf("project numbers after deleting build %v: %v", cursor["buildNumber"], got)
	}
	for i := 1; i < len(manyIDs); i++ {
		if a, b := c.get(manyIDs[i-1])["buildNumber"].(json.Number), c.get(manyIDs[i])["buildNumber"].(json.Number); len(a) < len(b) || len(a) == len(b) && a <= b {
			t.Fatalf("not descending by build number at %d: %s then %s", i, a, b)
		}
	}
	for _, order := range []string{"ASCENDING", "DESCENDING"} {
		expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "many", "sortOrder": order}), 400, "InvalidInputException")
	}
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "few", "nextToken": manyTokens[0]}), 400, "InvalidInputException")
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "many", "nextToken": "bogus"}), 400, "InvalidInputException")
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "ghost"}), 400, "ResourceNotFoundException")
	// With exactly 100 builds sortOrder is allowed again.
	var drop []any
	for _, id := range manyIDs[:104] {
		drop = append(drop, id)
	}
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": drop[:100]}), 200, "")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": drop[100:103]}), 200, "")
	// 101 builds are still more than 100.
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "many", "sortOrder": "ASCENDING"}), 400, "InvalidInputException")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": drop[103:]}), 200, "")
	hundred, hundredTokens := collect("ListBuildsForProject", map[string]any{"projectName": "many", "sortOrder": "ASCENDING"})
	if len(hundred) != 100 || len(hundredTokens) != 0 || !slices.Equal(numbers(hundred[:2]), []string{remaining[203], remaining[202]}) {
		t.Fatalf("hundred builds %d %v, oldest %v", len(hundred), hundredTokens, numbers(hundred[:2]))
	}
	// Deleting builds never renumbers the others, and the next build continues the count.
	if next := c.start("many", nil); next["buildNumber"] != json.Number("206") {
		t.Fatalf("next number %v", next["buildNumber"])
	}
	empty := c.send("ap-northeast-1", "ListBuilds", map[string]any{})
	if expect(t, empty, 200, ""); empty.raw != `{"ids":[]}` {
		t.Fatalf("empty list %s", empty.raw)
	}
}

func TestCodeBuildBatchOperationsReportEachBuild(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 10"))
	done := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "true")})["id"])
	running := str(c.start("pj", nil)["id"])
	ghost := "pj:00000000-0000-4000-8000-000000000000"
	r := c.call("BatchGetBuilds", map[string]any{"ids": []any{running, ghost, done, running, ghost}})
	expect(t, r, 200, "")
	builds := r.body["builds"].([]any)
	if len(builds) != 2 || builds[0].(map[string]any)["id"] != running || builds[1].(map[string]any)["id"] != done || fmt.Sprint(r.body["buildsNotFound"]) != "["+ghost+"]" {
		t.Fatalf("each build once, in request order: %s", r.raw)
	}
	if found := c.call("BatchGetBuilds", map[string]any{"ids": []any{done}}); strings.Contains(found.raw, "buildsNotFound") {
		t.Fatalf("no empty buildsNotFound: %s", found.raw)
	}
	for _, id := range []string{"nocolon", "pj:", ":00000000-0000-4000-8000-000000000000", "pj:not-a-uuid", "pj:00000000-0000-4000-8000-00000000000G", "pj:00000000-0000-4000-8000-0000000000000",
		"arn:aws:codebuild:us-east-1:000000000000:build/" + done, "-pj:00000000-0000-4000-8000-000000000000", "pj q:00000000-0000-4000-8000-000000000000", strings.ToUpper(done), done + " "} {
		for _, op := range []string{"BatchGetBuilds", "BatchDeleteBuilds"} {
			expect(t, c.call(op, map[string]any{"ids": []any{done, id}}), 400, "InvalidInputException")
		}
		expect(t, c.call("StopBuild", map[string]any{"id": id}), 400, "InvalidInputException")
	}
	expect(t, c.call("BatchGetBuilds", map[string]any{"ids": []any{}}), 400, "InvalidInputException")
	var tooMany []any
	for range 101 {
		tooMany = append(tooMany, done)
	}
	expect(t, c.call("BatchGetBuilds", map[string]any{"ids": tooMany}), 400, "InvalidInputException")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": tooMany}), 400, "InvalidInputException")

	// A missing build refuses the whole delete and deletes nothing.
	before := c.dump()
	missing := c.call("BatchDeleteBuilds", map[string]any{"ids": []any{done, ghost}})
	expect(t, missing, 400, "InvalidInputException")
	if !strings.Contains(missing.raw, ghost) || c.dump() != before {
		t.Fatalf("refused delete %s", missing.raw)
	}
	arn := func(id string) string { return "arn:aws:codebuild:us-east-1:000000000000:build/" + id }
	deleted := c.call("BatchDeleteBuilds", map[string]any{"ids": []any{running, done, done}})
	expect(t, deleted, 200, "")
	kept := deleted.body["buildsNotDeleted"].([]any)[0].(map[string]any)
	if fmt.Sprint(deleted.body["buildsDeleted"]) != "["+arn(done)+"]" || kept["id"] != arn(running) || kept["statusCode"] != "BUILD_IN_PROGRESS" || len(deleted.body["buildsNotDeleted"].([]any)) != 1 {
		t.Fatalf("delete report %s", deleted.raw)
	}
	if left := c.call("BatchGetBuilds", map[string]any{"ids": []any{running, done}}); len(left.body["builds"].([]any)) != 1 || fmt.Sprint(left.body["buildsNotFound"]) != "["+done+"]" {
		t.Fatalf("after delete %s", left.raw)
	}
	// Once it ended, the running build can be deleted; the reply then has no buildsNotDeleted.
	c.advance(10 * time.Second)
	last := c.call("BatchDeleteBuilds", map[string]any{"ids": []any{running}})
	if expect(t, last, 200, ""); last.raw != `{"buildsDeleted":["`+arn(running)+`"]}` {
		t.Fatalf("last delete %s", last.raw)
	}
	// A build in another Region is not this Region's build.
	other := str(c.start("pj", nil)["id"])
	expect(t, c.send("ap-northeast-1", "BatchDeleteBuilds", map[string]any{"ids": []any{other}}), 400, "InvalidInputException")
	if r := c.send("ap-northeast-1", "BatchGetBuilds", map[string]any{"ids": []any{other}}); fmt.Sprint(r.body["buildsNotFound"]) != "["+other+"]" {
		t.Fatalf("other Region %s", r.raw)
	}
	// BatchGetProjects reports unknown names instead of failing.
	projects := c.call("BatchGetProjects", map[string]any{"names": []any{"pj", "ghost"}})
	if expect(t, projects, 200, ""); len(projects.body["projects"].([]any)) != 1 || fmt.Sprint(projects.body["projectsNotFound"]) != "[ghost]" {
		t.Fatalf("projects %s", projects.raw)
	}
}

func TestCodeBuildBuildHistoryIsRetainedForOneYear(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 60"))
	old := str(c.start("pj", nil)["id"])
	c.advance(30 * time.Second)
	stopped := str(c.start("pj", nil)["id"])
	expect(t, c.call("StopBuild", map[string]any{"id": stopped}), 200, "") // ends 30s after the first started
	c.advance(30*time.Second + cbYear - time.Millisecond)
	// One millisecond before the year is over the first build is still there; the stopped one is gone.
	ids := cbStrings(c.call("ListBuilds", map[string]any{}).body["ids"])
	if !slices.Equal(ids, []string{old}) || c.get(old)["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("retained %v", ids)
	}
	if r := c.call("BatchGetBuilds", map[string]any{"ids": []any{stopped}}); fmt.Sprint(r.body["buildsNotFound"]) != "["+stopped+"]" {
		t.Fatalf("a stopped build is retained from its stop: %s", r.raw)
	}
	c.advance(time.Millisecond)
	before := c.dump()
	if r := c.call("BatchGetBuilds", map[string]any{"ids": []any{old}}); fmt.Sprint(r.body["buildsNotFound"]) != "["+old+"]" {
		t.Fatalf("expired build %s", r.raw)
	}
	expect(t, c.call("StopBuild", map[string]any{"id": old}), 400, "ResourceNotFoundException")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{old}}), 400, "InvalidInputException")
	if r := c.call("ListBuilds", map[string]any{}); r.raw != `{"ids":[]}` {
		t.Fatalf("list %s", r.raw)
	}
	if r := c.call("ListBuildsForProject", map[string]any{"projectName": "pj", "sortOrder": "ASCENDING"}); r.raw != `{"ids":[]}` {
		t.Fatalf("project list %s", r.raw)
	}
	if c.dump() != before {
		t.Fatal("reads never delete")
	}
	// The next StartBuild in the Region removes the expired rows; numbers go on.
	c.project("qj", cbSpec("build", "true"))
	c.start("qj", nil)
	var rows int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_codebuild_builds").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("expired rows are removed: %d %v", rows, err)
	}
	if next := c.start("pj", nil); next["buildNumber"] != json.Number("3") {
		t.Fatalf("number %v", next["buildNumber"])
	}
	// A second year later the same rule holds for the new builds, and a running build never expires.
	long := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "sleep 999999"), "timeoutInMinutesOverride": 2160})["id"])
	c.advance(36*time.Hour - time.Millisecond)
	if c.get(long)["buildStatus"] != "IN_PROGRESS" {
		t.Fatal("still running")
	}
	c.advance(cbYear)
	if got := c.get(long); got["buildStatus"] != "TIMED_OUT" {
		t.Fatalf("retained until a year after its end: %v", got["buildStatus"])
	}
	c.advance(time.Millisecond)
	if r := c.call("ListBuilds", map[string]any{}); r.raw != `{"ids":[]}` {
		t.Fatalf("second year %s", r.raw)
	}
	// Another Region's expired rows are not this Region's work.
	expect(t, c.send("ap-northeast-1", "CreateProject", cbProject("tk", cbSpec("build", "true"), nil)), 200, "")
	expect(t, c.send("ap-northeast-1", "StartBuild", map[string]any{"projectName": "tk"}), 200, "")
	if err := c.db.QueryRow("SELECT count(*) FROM aws_codebuild_builds WHERE region='us-east-1'").Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("other Region rows %d %v", rows, err)
	}
}

func TestCodeBuildRegionsAreIsolatedAndBuildsSurviveRestart(t *testing.T) {
	c := newCBTest(t)
	c.project("twin", cbSpec("build", "sleep 20"))
	expect(t, c.send("ap-northeast-1", "CreateProject", cbProject("twin", cbSpec("build", "false"), nil)), 200, "")
	east := str(c.start("twin", nil)["id"])
	tokyoReply := c.send("ap-northeast-1", "StartBuild", map[string]any{"projectName": "twin"})
	expect(t, tokyoReply, 200, "")
	tokyo := tokyoReply.body["build"].(map[string]any)
	if tokyo["buildNumber"] != json.Number("1") || tokyo["arn"] != "arn:aws:codebuild:ap-northeast-1:000000000000:build/"+str(tokyo["id"]) || tokyo["buildStatus"] != "FAILED" {
		t.Fatalf("each Region numbers and runs its own builds: %v", tokyo)
	}
	if ids := cbStrings(c.call("ListBuilds", map[string]any{}).body["ids"]); !slices.Equal(ids, []string{east}) {
		t.Fatalf("us-east-1 lists %v", ids)
	}
	if ids := cbStrings(c.send("ap-northeast-1", "ListBuildsForProject", map[string]any{"projectName": "twin"}).body["ids"]); !slices.Equal(ids, []string{str(tokyo["id"])}) {
		t.Fatalf("ap-northeast-1 lists %v", ids)
	}
	c.advance(5 * time.Second)
	expect(t, c.call("StopBuild", map[string]any{"id": east}), 200, "")
	second := str(c.start("twin", nil)["id"])

	before := c.dump()
	c.restart()
	if c.dump() != before {
		t.Fatal("opening the store again must not rewrite CodeBuild state")
	}
	if got := c.get(east); got["buildStatus"] != "STOPPED" || cbPhases(got) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=STOPPED(5) COMPLETED" {
		t.Fatalf("a stopped build survives a restart: %v", got)
	}
	c.advance(20 * time.Second)
	if got := c.get(second); got["buildStatus"] != "SUCCEEDED" || got["buildNumber"] != json.Number("2") {
		t.Fatalf("a running build finishes across a restart: %v", got)
	}
	if next := c.start("twin", nil); next["buildNumber"] != json.Number("3") {
		t.Fatalf("numbers continue after a restart: %v", next["buildNumber"])
	}
	if rows := opsRows(t, c.harness, codeBuildModel); rows != 2 {
		t.Fatalf("builds must not write rows into aws_catalog_resources, found %d", rows)
	}
}

func TestCodeBuildBuildsOutliveTheirProject(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 30"))
	done := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "true")})["id"])
	running := str(c.start("pj", nil)["id"])
	expect(t, c.call("DeleteProject", map[string]any{"name": "pj"}), 200, "")
	// "When you delete a project, its builds are not deleted."
	if got := c.get(running); got["buildStatus"] != "IN_PROGRESS" || got["projectName"] != "pj" {
		t.Fatalf("build of a deleted project %v", got)
	}
	if ids := cbStrings(c.call("ListBuilds", map[string]any{"sortOrder": "ASCENDING"}).body["ids"]); len(ids) != 2 {
		t.Fatalf("ListBuilds %v", ids)
	}
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "pj"}), 400, "ResourceNotFoundException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj"}), 400, "ResourceNotFoundException")
	expect(t, c.call("StopBuild", map[string]any{"id": running}), 200, "")
	// A new project of the same name starts its own numbering and lists only its own builds.
	expect(t, c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), func(p map[string]any) { p["concurrentBuildLimit"] = 1 })), 200, "")
	fresh := c.start("pj", nil)
	if fresh["buildNumber"] != json.Number("1") {
		t.Fatalf("number %v", fresh["buildNumber"])
	}
	if ids := cbStrings(c.call("ListBuildsForProject", map[string]any{"projectName": "pj"}).body["ids"]); !slices.Equal(ids, []string{str(fresh["id"])}) {
		t.Fatalf("the new project lists %v", ids)
	}
	var counters int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_codebuild_numbers").Scan(&counters); err != nil || counters != 1 {
		t.Fatalf("the counter of the deleted project is removed: %d %v", counters, err)
	}
	deleted := c.call("BatchDeleteBuilds", map[string]any{"ids": []any{done, running}})
	if expect(t, deleted, 200, ""); len(deleted.body["buildsDeleted"].([]any)) != 2 {
		t.Fatalf("builds of a deleted project can be deleted: %s", deleted.raw)
	}
}

func TestCodeBuildAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	c := newCBTest(t)
	c.project("guarded", cbSpec("build", "sleep 30"))
	c.project("open", cbSpec("build", "sleep 30"))
	guarded := str(c.start("guarded", nil)["id"])
	open := str(c.start("open", nil)["id"])
	ghost := "ghost:00000000-0000-4000-8000-000000000000"
	before := c.dump()
	project := func(name string) string { return "arn:aws:codebuild:us-east-1:000000000000:project/" + name }
	calls := []struct {
		op       string
		input    map[string]any
		resource string
	}{
		{"StartBuild", map[string]any{"projectName": "guarded"}, project("guarded")},
		{"StartBuild", map[string]any{"projectName": "ghost"}, project("ghost")},
		{"StopBuild", map[string]any{"id": guarded}, project("guarded")},
		{"StopBuild", map[string]any{"id": ghost}, project("ghost")},
		{"BatchGetBuilds", map[string]any{"ids": []any{open, guarded}}, project("guarded")},
		{"BatchGetBuilds", map[string]any{"ids": []any{ghost}}, project("ghost")},
		{"BatchDeleteBuilds", map[string]any{"ids": []any{open, guarded}}, project("guarded")},
		{"BatchDeleteBuilds", map[string]any{"ids": []any{ghost}}, project("ghost")},
		{"ListBuildsForProject", map[string]any{"projectName": "guarded"}, project("guarded")},
		{"ListBuildsForProject", map[string]any{"projectName": "ghost"}, project("ghost")},
		{"ListBuilds", map[string]any{}, "*"},
	}
	for _, call := range calls {
		t.Run(call.op+" "+call.resource, func(t *testing.T) {
			// An explicit deny on exactly the documented resource stops the call.
			key := "codebuild:" + call.op + " " + call.resource
			c.policy.deny[key] = true
			defer delete(c.policy.deny, key)
			denied := c.call(call.op, call.input)
			expect(t, denied, 403, "AccessDeniedException")
			if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || strings.Contains(denied.raw, "exist") {
				t.Fatalf("denial %q %s", denied.header.Get("X-Simulator-IAM-Decision"), denied.raw)
			}
			if c.dump() != before {
				t.Fatal("a denied call changed state")
			}
		})
	}
	// Exactly the listed action is evaluated on exactly the project of each build: no iam:PassRole, no build ARN.
	c.policy.calls = nil
	expect(t, c.call("BatchGetBuilds", map[string]any{"ids": []any{open, guarded, open, ghost}}), 200, "")
	expect(t, c.call("ListBuilds", map[string]any{}), 200, "")
	expect(t, c.call("ListBuildsForProject", map[string]any{"projectName": "open"}), 200, "")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "open", "idempotencyToken": "tk"}), 200, "")
	expect(t, c.call("StopBuild", map[string]any{"id": open}), 200, "")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{open, open}}), 200, "")
	want := []string{
		"simulator-admin codebuild:BatchGetBuilds " + project("open"), "simulator-admin codebuild:BatchGetBuilds " + project("guarded"), "simulator-admin codebuild:BatchGetBuilds " + project("ghost"),
		"simulator-admin codebuild:ListBuilds *", "simulator-admin codebuild:ListBuildsForProject " + project("open"), "simulator-admin codebuild:StartBuild " + project("open"),
		"simulator-admin codebuild:StopBuild " + project("open"), "simulator-admin codebuild:BatchDeleteBuilds " + project("open"),
	}
	if fmt.Sprint(c.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorization calls\n%v\nwant\n%v", c.policy.calls, want)
	}
	// A decision other than allowed, such as an implicit deny, refuses as well.
	c.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	implicit := c.call("BatchGetBuilds", map[string]any{"ids": []any{guarded}})
	if expect(t, implicit, 403, "AccessDeniedException"); implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
		t.Fatalf("decision %q", implicit.header.Get("X-Simulator-IAM-Decision"))
	}
	// An authorizer error is an internal failure, not a disclosure.
	c.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("policy store unavailable")
	}
	for _, call := range calls {
		expect(t, c.call(call.op, call.input), 500, "")
	}
}

func TestCodeBuildOperationsWithoutABackendAreNotBound(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	id := str(c.start("pj", nil)["id"])
	before := c.dump()
	for op, input := range map[string]map[string]any{
		"RetryBuild": {"id": id}, "StartBuildBatch": {"projectName": "pj"}, "StopBuildBatch": {"id": id}, "BatchGetBuildBatches": {"ids": []any{id}},
		"ListBuildBatches": {}, "InvalidateProjectCache": {"projectName": "pj"}, "StartSandbox": {"projectName": "pj"}, "CreateWebhook": {"projectName": "pj"},
		"BatchGetReports": {"reportArns": []any{"arn:aws:codebuild:us-east-1:000000000000:report/g:1"}}, "ListCuratedEnvironmentImages": {}, "UpdateProjectVisibility": {"projectArn": "a", "projectVisibility": "PRIVATE"},
		"ImportSourceCredentials": {"token": "tk", "serverType": "GITHUB", "authType": "PERSONAL_ACCESS_TOKEN"}, "CreateFleet": {"name": "f"}, "PutResourcePolicy": {"policy": "{}", "resourceArn": "a"},
	} {
		expect(t, c.call(op, input), 501, "UnknownOperationException")
	}
	// A name the pinned model does not have is not an operation at all.
	if r := c.call("DescribeBuilds", map[string]any{}); r.status != 400 || !strings.Contains(r.raw, "Unknown operation") {
		t.Fatalf("unknown operation %d %s", r.status, r.raw)
	}
	if c.dump() != before {
		t.Fatal("unbound operations changed state")
	}
}

func TestCodeBuildProjectsStoredByThePreviousReleaseStillLoad(t *testing.T) {
	c := newCBTest(t)
	// Rows exactly as the generic CreateProject of the previous release stored
	// them: no build tables existed, concurrentBuildLimit was not validated and
	// most projects had a real source and default logs.
	inject(t, c.db, "DROP TABLE aws_codebuild_builds", "DROP TABLE aws_codebuild_numbers", "DROP TABLE aws_codebuild_deleted_tokens")
	old := func(name string, seq int, extra string) string {
		document := `{"arn":"arn:aws:codebuild:us-east-1:000000000000:project/` + name + `","artifacts":{"type":"NO_ARTIFACTS"},"badge":{"badgeEnabled":false},"created":"2026-10-01T00:00:00Z",` +
			`"environment":{"computeType":"BUILD_GENERAL1_SMALL","image":"aws/codebuild/standard:7.0","type":"LINUX_CONTAINER"},"lastModified":"2026-10-01T00:00:00Z","name":"` + name + `",` +
			`"projectVisibility":"PRIVATE","queuedTimeoutInMinutes":480,"serviceRole":"` + cbRole + `","timeoutInMinutes":60,` + extra + `}`
		return fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('codebuild','us-east-1','project','','%s','%s','arn:aws:codebuild:us-east-1:000000000000:project/%s','%s','{"team":"a"}',%d,1)`, name, name, name, document, seq)
	}
	inject(t, c.db,
		old("legacy-s3", 1, `"source":{"type":"S3","location":"bucket/source.zip"}`),
		old("legacy-zero", 2, `"concurrentBuildLimit":0,"logsConfig":{"cloudWatchLogs":{"status":"DISABLED"}},"source":{"type":"NO_SOURCE","buildspec":"version: 0.2\nphases: {}\n"}`),
		old("legacy-fits", 3, `"logsConfig":{"cloudWatchLogs":{"status":"DISABLED"}},"source":{"type":"NO_SOURCE","buildspec":"version: 0.2\nphases:\n  build:\n    commands:\n      - sleep 1\n"}`),
		"UPDATE aws_catalog_sequence SET next=4")
	c.restart() // creates the build tables beside the old rows
	listed := c.call("BatchGetProjects", map[string]any{"names": []any{"legacy-s3", "legacy-zero", "legacy-fits"}})
	if expect(t, listed, 200, ""); len(listed.body["projects"].([]any)) != 3 || listed.body["projects"].([]any)[1].(map[string]any)["concurrentBuildLimit"] != json.Number("0") {
		t.Fatalf("old rows read as they were stored: %s", listed.raw)
	}
	before := c.dump()
	// An old project is never promoted into the fixture: StartBuild says why it cannot run.
	s3 := c.call("StartBuild", map[string]any{"projectName": "legacy-s3"})
	if expect(t, s3, 400, "InvalidInputException"); !strings.Contains(s3.raw, "source.type") {
		t.Fatalf("refusal %s", s3.raw)
	}
	zero := c.call("StartBuild", map[string]any{"projectName": "legacy-zero"})
	if expect(t, zero, 400, "InvalidInputException"); !strings.Contains(zero.raw, "concurrentBuildLimit is stored as a value below 1") {
		t.Fatalf("refusal %s", zero.raw)
	}
	if c.dump() != before {
		t.Fatal("refused builds changed the old rows")
	}
	if ids := c.call("ListBuildsForProject", map[string]any{"projectName": "legacy-s3"}); ids.raw != `{"ids":[]}` {
		t.Fatalf("an old project has no builds: %s", ids.raw)
	}
	// An old project inside the fixture builds, and an update repairs the invalid limit.
	if build := c.start("legacy-fits", nil); build["buildNumber"] != json.Number("1") || build["buildStatus"] != "IN_PROGRESS" {
		t.Fatalf("build %v", build)
	}
	expect(t, c.call("UpdateProject", map[string]any{"name": "legacy-zero", "concurrentBuildLimit": -1}), 200, "")
	c.start("legacy-zero", nil)
	expect(t, c.call("DeleteProject", map[string]any{"name": "legacy-s3"}), 200, "")
}

func TestCodeBuildConcurrentStartsAndStopsNeverFailWithServerErrors(t *testing.T) {
	c := newCBTest(t)
	expect(t, c.call("CreateProject", cbProject("race", cbSpec("build", "sleep 30"), func(p map[string]any) { p["concurrentBuildLimit"] = 5 })), 200, "")
	c.project("free", cbSpec("build", "sleep 30"))
	const workers = 24
	var wg sync.WaitGroup
	replies := make([]reply, workers)
	run := func(do func(i int) reply) {
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				replies[i] = do(i)
			}()
		}
		wg.Wait()
	}
	run(func(int) reply { return c.send("us-east-1", "StartBuild", map[string]any{"projectName": "race"}) })
	var numbers []string
	var ids []string
	for _, r := range replies {
		switch {
		case r.status == 200:
			build := r.body["build"].(map[string]any)
			numbers, ids = append(numbers, fmt.Sprint(build["buildNumber"])), append(ids, str(build["id"]))
		case r.status == 400 && r.code() == "AccountLimitExceededException":
		default:
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
	}
	slices.Sort(numbers)
	if fmt.Sprint(numbers) != "[1 2 3 4 5]" {
		t.Fatalf("exactly the limit starts, numbered without gaps: %v", numbers)
	}
	// One token used by many callers at once starts one build.
	run(func(int) reply {
		return c.send("us-east-1", "StartBuild", map[string]any{"projectName": "free", "idempotencyToken": "same"})
	})
	seen := map[string]bool{}
	for _, r := range replies {
		if r.status != 200 {
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
		seen[str(r.body["build"].(map[string]any)["id"])] = true
	}
	if len(seen) != 1 {
		t.Fatalf("one token started %d builds", len(seen))
	}
	run(func(i int) reply {
		if i%2 == 0 {
			return c.send("us-east-1", "StopBuild", map[string]any{"id": ids[0]})
		}
		return c.send("us-east-1", "BatchDeleteBuilds", map[string]any{"ids": []any{ids[0]}})
	})
	deleted := 0
	for i, r := range replies {
		switch {
		case r.status == 200 && i%2 == 1 && r.body["buildsDeleted"] != nil:
			deleted++
		case r.status == 200:
		case r.status == 400 && (r.code() == "ResourceNotFoundException" || r.code() == "InvalidInputException"):
		default:
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
	}
	if deleted > 1 {
		t.Fatalf("a build is deleted once, not %d times", deleted)
	}
}

func TestCodeBuildStoresAtMostAThousandBuildsPerRegion(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	c.start("pj", nil)
	for i := 1; i < cbMaxBuilds; i++ {
		inject(t, c.db, fmt.Sprintf(`INSERT INTO aws_codebuild_builds SELECT region, 'pj:00000000-0000-4000-8000-%012d', project, project_seq, %d, start_ms, end_ms, stop_ms, timeout_min, plan, snapshot, token, fingerprint FROM aws_codebuild_builds WHERE number=1`, i, i+1),
			"UPDATE aws_codebuild_numbers SET next=next+1")
	}
	before := c.dump()
	full := c.call("StartBuild", map[string]any{"projectName": "pj"})
	if expect(t, full, 400, "AccountLimitExceededException"); !strings.Contains(full.raw, "1000") || c.dump() != before {
		t.Fatalf("limit %s", full.raw)
	}
	// The cap is per Region, and deleting a build frees a slot.
	expect(t, c.send("ap-northeast-1", "CreateProject", cbProject("pj", cbSpec("build", "true"), nil)), 200, "")
	expect(t, c.send("ap-northeast-1", "StartBuild", map[string]any{"projectName": "pj"}), 200, "")
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{"pj:00000000-0000-4000-8000-000000000001"}}), 200, "")
	if next := c.start("pj", nil); next["buildNumber"] != json.Number("1001") {
		t.Fatalf("number %v", next["buildNumber"])
	}
}

func TestCodeBuildDamagedRowsAreReportedAndLeftAlone(t *testing.T) {
	damage := map[string]string{
		"plan":          `UPDATE aws_codebuild_builds SET plan='not json' WHERE number=2`,
		"short plan":    `UPDATE aws_codebuild_builds SET plan='[{"seconds":-1},{},{},{}]' WHERE number=2`,
		"snapshot":      `UPDATE aws_codebuild_builds SET snapshot='null' WHERE number=2`,
		"bad snapshot":  `UPDATE aws_codebuild_builds SET snapshot='{' WHERE number=2`,
		"end":           `UPDATE aws_codebuild_builds SET end_ms=end_ms+1 WHERE number=2`,
		"timeout":       `UPDATE aws_codebuild_builds SET timeout_min=0 WHERE number=2`,
		"negative plan": `UPDATE aws_codebuild_builds SET plan='[{"seconds":-5},{"seconds":5},{},{}]' WHERE number=2`,
	}
	for name, statement := range damage {
		t.Run(name, func(t *testing.T) {
			c := newCBTest(t)
			c.project("pj", cbSpec("build", "true"))
			fine := str(c.start("pj", nil)["id"])
			bad := str(c.start("pj", map[string]any{"idempotencyToken": "tok"})["id"])
			inject(t, c.db, statement)
			c.restart() // start-up never fails on a stored row
			before := c.dump()
			expect(t, c.call("BatchGetBuilds", map[string]any{"ids": []any{fine, bad}}), 500, "")
			expect(t, c.call("StopBuild", map[string]any{"id": bad}), 500, "")
			expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{fine, bad}}), 500, "")
			expect(t, c.call("StartBuild", map[string]any{"projectName": "pj", "idempotencyToken": "tok"}), 500, "")
			if c.dump() != before {
				t.Fatal("a damaged row must be left as it was")
			}
			if got := c.get(fine); got["buildStatus"] != "SUCCEEDED" {
				t.Fatalf("a healthy build stays readable: %v", got)
			}
			if ids := cbStrings(c.call("ListBuilds", map[string]any{}).body["ids"]); len(ids) != 2 {
				t.Fatalf("listing IDs does not read the plan: %v", ids)
			}
		})
	}
	// A project row whose timeout no write could have stored is refused by
	// naming the member (TestCodeBuildStoredProjectTimeoutDefaultsAndDamage
	// covers more values), not answered with an internal error.
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	inject(t, c.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.timeoutInMinutes',1) WHERE name='pj'`)
	before := c.dump()
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj"}), 400, "InvalidInputException")
	if c.dump() != before {
		t.Fatal("a damaged project must be left as it was")
	}
	expect(t, c.call("StartBuild", map[string]any{"projectName": "pj", "timeoutInMinutesOverride": 5}), 200, "")
}

func TestCodeBuildEveryBuildWriteIsAtomicUnderStorageFaults(t *testing.T) {
	steps := []struct {
		op    string
		input func(done, running string) map[string]any
		write bool
	}{
		{"StartBuild", func(string, string) map[string]any {
			return map[string]any{"projectName": "pj", "idempotencyToken": "new"}
		}, true},
		{"StopBuild", func(_, running string) map[string]any { return map[string]any{"id": running} }, true},
		{"BatchDeleteBuilds", func(done, running string) map[string]any { return map[string]any{"ids": []any{done, running}} }, true},
		{"BatchGetBuilds", func(done, running string) map[string]any { return map[string]any{"ids": []any{done, running}} }, false},
		{"ListBuilds", func(string, string) map[string]any { return map[string]any{} }, false},
		{"ListBuildsForProject", func(string, string) map[string]any {
			return map[string]any{"projectName": "pj", "sortOrder": "ASCENDING"}
		}, false},
	}
	for _, s := range steps {
		t.Run(s.op, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 137e6, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				engine, err := New(db, cfg, []*Service{codeBuild})
				if err != nil {
					t.Fatal(err)
				}
				c := &cbTest{&harness{t: t, db: db, engine: engine}}
				must := func(r reply) map[string]any {
					if r.status != 200 {
						t.Fatal(r.raw)
					}
					return r.body
				}
				must(c.call("CreateProject", cbProject("pj", cbSpec("build", "sleep 30"), nil)))
				done := str(must(c.call("StartBuild", map[string]any{"projectName": "pj", "idempotencyToken": "done", "buildspecOverride": cbSpec("build", "true")}))["build"].(map[string]any)["id"])
				running := str(must(c.call("StartBuild", map[string]any{"projectName": "pj"}))["build"].(map[string]any)["id"])
				return func(ctx context.Context) error {
					if r := c.sendCtx(ctx, "us-east-1", s.op, s.input(done, running)); r.status >= 400 {
						return errors.New(r.raw)
					}
					return nil
				}
			}
			if !s.write {
				sweepFaultsMode(t, faultReported, setup)
				return
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestCodeBuildACanceledRequestChangesNothing(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 30"))
	running := str(c.start("pj", nil)["id"])
	done := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "true")})["id"])
	before := c.dump()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for op, input := range map[string]map[string]any{
		"StartBuild": {"projectName": "pj"}, "StopBuild": {"id": running}, "BatchDeleteBuilds": {"ids": []any{done}}, "ListBuildsForProject": {"projectName": "pj"},
	} {
		if r := c.sendCtx(ctx, "us-east-1", op, input); r.status == 200 || c.dump() != before {
			t.Fatalf("a canceled %s must not commit: %d", op, r.status)
		}
	}
}

func TestCodeBuildProjectServiceRoleNeedsPassRoleOnCreateAndUpdate(t *testing.T) {
	other := "arn:aws:iam::000000000000:role/other"
	projects := func(c *cbTest) string {
		var out strings.Builder
		rows, err := c.db.Query("SELECT document FROM aws_catalog_resources WHERE kind='project' ORDER BY arn")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var document string
			if err := rows.Scan(&document); err != nil {
				t.Fatal(err)
			}
			out.WriteString(document + "\n")
		}
		return out.String()
	}
	// passOnly allows every action, and iam:PassRole only on the named role.
	passOnly := func(c *cbTest, role string) {
		c.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
			c.policy.calls = append(c.policy.calls, action+" "+resource)
			if action == "iam:PassRole" && resource != role {
				return "implicitDeny", nil
			}
			return "allowed", nil
		}
	}
	t.Run("the role of a create and an update is checked before anything is stored", func(t *testing.T) {
		c := newCBTest(t)
		passOnly(c, cbRole)
		c.project("pj", cbSpec("build", "true"))
		if !slices.Contains(c.policy.calls, "iam:PassRole "+cbRole) {
			t.Fatalf("CreateProject did not check iam:PassRole on the service role: %v", c.policy.calls)
		}
		before := projects(c)
		denied := c.call("CreateProject", cbProject("qj", cbSpec("build", "true"), func(p map[string]any) { p["serviceRole"] = other }))
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" || projects(c) != before {
			t.Fatalf("a refused CreateProject stored a project: %s", denied.raw)
		}
		expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "serviceRole": other}), 403, "AccessDeniedException")
		expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "serviceRole": "other"}), 403, "AccessDeniedException")
		if projects(c) != before {
			t.Fatal("a refused UpdateProject changed the project")
		}
		// An update that names no role passes no role; a role name is the account's role ARN.
		c.policy.calls = nil
		expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "description": "d"}), 200, "")
		for _, call := range c.policy.calls {
			if strings.HasPrefix(call, "iam:PassRole") {
				t.Fatalf("an update without serviceRole checked %s", call)
			}
		}
		expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "serviceRole": "codebuild-service"}), 200, "")
		// StartBuild passes no role, because serviceRoleOverride is refused.
		c.policy.calls = nil
		c.start("pj", nil)
		if slices.ContainsFunc(c.policy.calls, func(call string) bool { return strings.HasPrefix(call, "iam:PassRole") }) {
			t.Fatalf("StartBuild checked iam:PassRole: %v", c.policy.calls)
		}
	})
	t.Run("an explicit deny on the role wins", func(t *testing.T) {
		c := newCBTest(t)
		c.policy.deny["iam:PassRole "+cbRole] = true
		denied := c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), nil))
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || projects(c) != "" {
			t.Fatalf("denial %q %s", denied.header.Get("X-Simulator-IAM-Decision"), projects(c))
		}
		expect(t, c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), func(p map[string]any) { p["serviceRole"] = other })), 200, "")
		before := projects(c)
		expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "serviceRole": cbRole}), 403, "AccessDeniedException")
		if projects(c) != before {
			t.Fatal("a refused UpdateProject changed the project")
		}
	})
	t.Run("the codebuild action is still required", func(t *testing.T) {
		c := newCBTest(t)
		c.policy.deny["codebuild:CreateProject"] = true
		expect(t, c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), nil)), 403, "AccessDeniedException")
		if projects(c) != "" {
			t.Fatal("project stored")
		}
	})
}

func TestCodeBuildStoppedBuildStaysStoppedWhenTheClockStepsBack(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "sleep 100"))
	id := str(c.start("pj", nil)["id"])
	c.advance(10 * time.Second)
	expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
	stopped := c.get(id)
	before := c.dump()
	c.advance(-5 * time.Second)
	again := c.call("StopBuild", map[string]any{"id": id})
	expect(t, again, 200, "")
	got := again.body["build"].(map[string]any)
	if got["buildStatus"] != "STOPPED" || got["endTime"] != stopped["endTime"] || cbPhases(got) != cbPhases(stopped) || c.dump() != before {
		t.Fatalf("a stop read behind the clock changed: %v %s", got["buildStatus"], cbPhases(got))
	}
	if read := c.get(id); read["buildStatus"] != "STOPPED" || read["buildComplete"] != true || cbPhases(read) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=STOPPED(10) COMPLETED" {
		t.Fatalf("BatchGetBuilds reads %v %s", read["buildStatus"], cbPhases(read))
	}
	// A stopped build is not running, so it is deletable and does not count against the limit.
	expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "concurrentBuildLimit": 1}), 200, "")
	c.start("pj", nil)
	if r := c.call("BatchDeleteBuilds", map[string]any{"ids": []any{id}}); fmt.Sprint(r.body["buildsDeleted"]) != "[arn:aws:codebuild:us-east-1:000000000000:build/"+id+"]" {
		t.Fatalf("delete %s", r.raw)
	}
}

func TestCodeBuildStartRefusesControlCharacters(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	before := c.dump()
	for name, input := range map[string]map[string]any{
		"idempotencyToken": {"idempotencyToken": "a\u0000b"},
		"logsConfigOverride.cloudWatchLogs.groupName":  {"logsConfigOverride": map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED", "groupName": "a\u0000b"}}},
		"logsConfigOverride.cloudWatchLogs.streamName": {"logsConfigOverride": map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED", "streamName": "a\u001fb"}}},
		"buildspecOverride":                            {"buildspecOverride": cbSpec("build", "true") + "\u0000"},
		"projectName":                                  {"projectName": "pj\u007f"},
	} {
		input["projectName"] = cmpOr(input["projectName"], "pj")
		r := c.call("StartBuild", input)
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, name+" must not contain control characters") {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	if c.dump() != before {
		t.Fatal("a refused StartBuild stored something")
	}
	// Line breaks and tabs inside a buildspec are YAML, not control text.
	c.start("pj", map[string]any{"buildspecOverride": "version: 0.2\r\nphases:\r\n  build:\r\n    commands:\r\n      - true\t\r\n"})
}

func cmpOr(value any, fallback string) any {
	if value == nil {
		return fallback
	}
	return value
}

func TestCodeBuildCommandsTrimOnlyAsciiSpaces(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	for _, command := range []string{"true ", " true", "sleep 1", "false　"} {
		r := c.call("StartBuild", map[string]any{"projectName": "pj", "buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands:\n      - \"" + command + "\"\n"})
		expect(t, r, 400, "InvalidInputException")
	}
	build := c.start("pj", map[string]any{"buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands:\n      - \"  false  \"\n"})
	if build["buildStatus"] != "FAILED" || !strings.Contains(fmt.Sprint(build["phases"]), "Error while executing command: false. Reason") {
		t.Fatalf("spaces around a command %v %v", build["buildStatus"], build["phases"])
	}
}

func TestCodeBuildStoredProjectTimeoutDefaultsAndDamage(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	set := func(value string) {
		query := "UPDATE aws_catalog_resources SET document=json_remove(document,'$.timeoutInMinutes') WHERE kind='project'"
		if value != "" {
			query = "UPDATE aws_catalog_resources SET document=json_set(document,'$.timeoutInMinutes'," + value + ") WHERE kind='project'"
		}
		if _, err := c.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	// Without a stored timeout the documented default of 60 minutes applies.
	set("")
	if build := c.start("pj", nil); build["timeoutInMinutes"] != json.Number("60") {
		t.Fatalf("default timeout %v", build["timeoutInMinutes"])
	}
	for _, damaged := range []string{"4", "2161", "7.5", "'x'"} {
		set(damaged)
		before := c.dump()
		r := c.call("StartBuild", map[string]any{"projectName": "pj"})
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, "timeoutInMinutes") || c.dump() != before {
			t.Fatalf("%s: %s", damaged, r.raw)
		}
		// An override still runs the build.
		c.start("pj", map[string]any{"timeoutInMinutesOverride": 5})
	}
}

func TestCodeBuildZeroLengthBuildStaysEndedWhenTheClockStepsBehindItsStart(t *testing.T) {
	c := newCBTest(t)
	expect(t, c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), func(p map[string]any) {
		p["concurrentBuildLimit"] = 1
	})), 200, "")
	started := c.start("pj", nil)
	id := str(started["id"])
	if started["buildStatus"] != "SUCCEEDED" || started["buildComplete"] != true {
		t.Fatalf("a build that takes no time ends at once: %v", started["buildStatus"])
	}
	before := c.dump()
	c.advance(-5 * time.Second)
	for range 2 {
		r := c.call("StopBuild", map[string]any{"id": id})
		expect(t, r, 200, "")
		if got := r.body["build"].(map[string]any); got["buildStatus"] != "SUCCEEDED" || got["buildComplete"] != true || got["endTime"] != started["endTime"] {
			t.Fatalf("StopBuild behind the start: %v %v", got["buildStatus"], got["endTime"])
		}
		if c.dump() != before {
			t.Fatal("StopBuild of an ended build changed the store")
		}
	}
	if got := c.get(id); got["buildStatus"] != "SUCCEEDED" || cbPhases(got) != cbPhases(started) {
		t.Fatalf("read behind the start %v %s", got["buildStatus"], cbPhases(got))
	}
	// The completed build cannot occupy the project's only running slot.
	// A longer build read behind its start is at its start: running, and a stop lands at the start.
	long := str(c.start("pj", map[string]any{"buildspecOverride": cbSpec("build", "sleep 30")})["id"])
	c.advance(-5 * time.Second)
	if got := c.get(long); got["buildStatus"] != "IN_PROGRESS" {
		t.Fatalf("long build %v", got["buildStatus"])
	}
	r := c.call("StopBuild", map[string]any{"id": long})
	expect(t, r, 200, "")
	if got := r.body["build"].(map[string]any); got["buildStatus"] != "STOPPED" || cbPhases(got) != "SUBMITTED=SUCCEEDED(0) INSTALL=SUCCEEDED(0) PRE_BUILD=SUCCEEDED(0) BUILD=STOPPED(0) COMPLETED" {
		t.Fatalf("stop behind the start %v %s", got["buildStatus"], cbPhases(got))
	}
	expect(t, c.call("StopBuild", map[string]any{"id": long}), 200, "")
}

func TestCodeBuildStartRefusesASecretsManagerSourceCredential(t *testing.T) {
	c := newCBTest(t)
	expect(t, c.call("CreateProject", cbProject("pj", cbSpec("build", "true"), func(p map[string]any) {
		p["source"].(map[string]any)["auth"] = map[string]any{"type": "SECRETS_MANAGER", "resource": "arn:aws:secretsmanager:us-east-1:000000000000:secret:token-AbCdEf"}
	})), 200, "")
	before := c.dump()
	r := c.call("StartBuild", map[string]any{"projectName": "pj"})
	expect(t, r, 400, "InvalidInputException")
	if !strings.Contains(r.raw, "source.auth") || c.dump() != before {
		t.Fatalf("%s", r.raw)
	}
	// Other source credentials have nothing to act on without a source and are echoed.
	expect(t, c.call("UpdateProject", map[string]any{"name": "pj", "source": map[string]any{"type": "NO_SOURCE", "buildspec": cbSpec("build", "true"),
		"auth": map[string]any{"type": "CODECONNECTIONS", "resource": "arn:aws:codeconnections:us-east-1:000000000000:connection/x"}}}), 200, "")
	c.start("pj", nil)
}

func TestCodeBuildStartRefusesC1ControlsAndQuotedWhiteSpace(t *testing.T) {
	c := newCBTest(t)
	c.project("pj", cbSpec("build", "true"))
	before := c.dump()
	for name, input := range map[string]map[string]any{
		"idempotencyToken":  {"idempotencyToken": "a\u0085b"},
		"buildspecOverride": {"buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands:\n      - \"true\u0085\"\n"},
	} {
		input["projectName"] = "pj"
		r := c.call("StartBuild", input)
		expect(t, r, 400, "InvalidInputException")
		if !strings.Contains(r.raw, name+" must not contain control characters") {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	// A tab inside a quoted command is kept by YAML and refused; YAML drops it around an unquoted one.
	r := c.call("StartBuild", map[string]any{"projectName": "pj", "buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands:\n      - \"true\t\"\n"})
	expect(t, r, 400, "InvalidInputException")
	if c.dump() != before {
		t.Fatal("a refused StartBuild stored something")
	}
	if got := c.start("pj", map[string]any{"buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands:\n      - true\t\n"}); got["buildStatus"] != "SUCCEEDED" {
		t.Fatalf("unquoted %v", got["buildStatus"])
	}
}
