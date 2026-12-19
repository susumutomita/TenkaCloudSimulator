package catalog

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const cbNodeSpec = `version: 0.2
phases:
  install:
    runtime-versions:
      nodejs: 24
  build:
    commands:
      - cd dist
      - node bundle.js
`

func nodeProject(t *testing.T, runner BuildRunner) *cbTest {
	t.Helper()
	c := newCBTest(t)
	source := sourceArchive(t, "nested/spec.yml", cbNodeSpec, "dist/bundle.js", "process.exit(7)", "build.sh", "source")
	c.engine.cfg.CodeBuildSource = func(context.Context, *sql.Tx, string, string, string, string) ([]byte, bool, error) {
		return source, true, nil
	}
	c.engine.cfg.BuildRunner = runner
	p := cbProject("worker-test", "", func(p map[string]any) {
		p["source"] = map[string]any{"type": "S3", "location": "example/source.zip", "buildspec": "nested/spec.yml"}
		p["environment"].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "LABEL", "value": "default"}}
	})
	expect(t, c.call("CreateProject", p), 200, "")
	return c
}

func TestCodeBuildWorkerAdmissionAndHistory(t *testing.T) {
	calls := 0
	c := nodeProject(t, func(ctx context.Context, job BuildJob) (int, error) {
		archive := job.Archive
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded job")
		}
		files := map[string]string{}
		tr := tar.NewReader(bytes.NewReader(archive))
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(tr)
			if err != nil || hdr.Mode != 0600 || hdr.Typeflag != tar.TypeReg {
				t.Fatal("unexpected tar entry")
			}
			files[hdr.Name] = string(data)
		}
		script := files["build.sh"]
		// Only the runtime contract and the project-supplied LABEL belong
		// here. Other workloads must not inherit application defaults.
		allowed := map[string]bool{"AWS_REGION": true, "AWS_DEFAULT_REGION": true, "AWS_EC2_METADATA_DISABLED": true,
			"CODEBUILD_BUILD_ID": true, "CODEBUILD_BUILD_ARN": true, "CODEBUILD_BUILD_NUMBER": true, "CODEBUILD_SRC_DIR": true, "LABEL": true}
		for line := range strings.SplitSeq(script, "\n") {
			if decl, ok := strings.CutPrefix(line, "export "); ok {
				name, _, _ := strings.Cut(decl, "=")
				if !allowed[name] {
					t.Errorf("undeclared environment field %s", name)
				}
				delete(allowed, name)
			}
		}
		if len(allowed) != 0 {
			t.Errorf("missing fields %v", allowed)
		}
		if files["src/build.sh"] != "source" || files["src/dist/bundle.js"] != "process.exit(7)" ||
			!strings.Contains(script, `export LABEL='quoted'"'"' $HOME'`) ||
			!strings.Contains(script, "CODEBUILD_BUILD_ARN='arn:aws:codebuild:us-east-1:000000000000:build/worker-test:") ||
			!strings.HasSuffix(script, "cd dist\nnode bundle.js\n") {
			t.Fatal("worker received the wrong source, environment or commands")
		}
		return 7, nil
	})
	args := map[string]any{"idempotencyToken": "run-once", "environmentVariablesOverride": []any{map[string]any{"name": "LABEL", "value": "quoted' $HOME"}}}
	b := c.start("worker-test", args)
	id := str(b["id"])
	if b["buildStatus"] != "FAILED" || !strings.Contains(cbPhases(b), "BUILD=FAILED") || !strings.Contains(c.dump(), "exit 7") {
		t.Fatal(cbPhases(b))
	}
	if strings.Contains(c.dump(), "quoted") || strings.Contains(c.dump(), "process.exit") {
		t.Fatal("job leaked into build history")
	}
	if c.start("worker-test", args)["id"] != id || calls != 1 {
		t.Fatal("duplicate execution")
	}
	c.restart()
	if c.get(id)["buildStatus"] != "FAILED" {
		t.Fatal("lost result on restart")
	}
}

func TestCodeBuildDeclaredHistoryFields(t *testing.T) {
	c := nodeProject(t, func(context.Context, BuildJob) (int, error) { return 7, nil })
	c.engine.cfg.BuildHistoryEnv = map[string]bool{"LABEL": true, "REQUEST_ID": true}
	args := map[string]any{"idempotencyToken": "history", "environmentVariablesOverride": []any{
		map[string]any{"name": "LABEL", "value": "job-12"},
		map[string]any{"name": "REQUEST_ID", "value": "abc.12_3", "type": "PLAINTEXT"},
		map[string]any{"name": "BODY", "value": "private-input"},
	}}
	check := func(b map[string]any) {
		t.Helper()
		values := b["environment"].(map[string]any)["environmentVariables"].([]any)
		if len(values) != 2 || values[0].(map[string]any)["value"] != "job-12" ||
			values[1].(map[string]any)["name"] != "REQUEST_ID" || values[1].(map[string]any)["value"] != "abc.12_3" ||
			values[1].(map[string]any)["type"] != "PLAINTEXT" || strings.Contains(c.dump(), "private-input") {
			t.Fatal("unexpected effective build fields")
		}
	}
	first := c.start("worker-test", args)
	check(first)
	check(c.start("worker-test", args))
	check(c.get(str(first["id"])))
	baseline := c.start("worker-test", nil)
	fields := baseline["environment"].(map[string]any)["environmentVariables"].([]any)
	if len(fields) != 1 || fields[0].(map[string]any)["value"] != "default" {
		t.Fatal("history override changed project defaults")
	}
	for _, value := range []string{"", "free text", strings.Repeat("a", 129)} {
		expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "environmentVariablesOverride": []any{
			map[string]any{"name": "REQUEST_ID", "value": value},
		}}), 400, "InvalidInputException")
	}
	c.restart()
	check(c.get(str(first["id"])))
}

func TestCodeBuildReadTiedToRunningBuild(t *testing.T) {
	var c *cbTest
	var calls int
	args := map[string]any{"idempotencyToken": "one-build"}
	c = nodeProject(t, func(ctx context.Context, job BuildJob) (int, error) {
		session := job.Session
		id := c.start("worker-test", args)["id"]
		var snapshot *sql.Tx
		check := func(tx *sql.Tx, who BuildIdentity) error {
			calls++
			snapshot = tx
			if who.Project != "worker-test" || who.Role != cbRole || who.Region != "us-east-1" {
				t.Fatal("wrong execution authority")
			}
			return nil
		}
		if err := session(ctx, check); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.Exec("SELECT 1"); err != sql.ErrTxDone {
			t.Fatal("snapshot outlived build check")
		}
		expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
		if session(ctx, check) == nil {
			t.Fatal("read after stop")
		}
		return 0, nil
	})
	if c.start("worker-test", args)["buildStatus"] != "STOPPED" || calls != 1 {
		t.Fatal("expected one authorized read")
	}
}

func TestCodeBuildWorkerFailureAndStop(t *testing.T) {
	for _, name := range []string{"error", "invalid", "late", "stop", "success"} {
		t.Run(name, func(t *testing.T) {
			var c *cbTest
			args := map[string]any{"idempotencyToken": "same-request"}
			c = nodeProject(t, func(ctx context.Context, _ BuildJob) (int, error) {
				switch name {
				case "error":
					return 0, errors.New("internal failure")
				case "invalid":
					return 256, nil
				case "late":
					c.advance(21 * time.Second)
				case "stop":
					b := c.start("worker-test", args)
					if b["buildStatus"] != "IN_PROGRESS" {
						t.Fatal("admission was not committed")
					}
					expect(t, c.call("StopBuild", map[string]any{"id": b["id"]}), 200, "")
				}
				return 0, nil
			})
			b := c.start("worker-test", args)
			want := "FAILED"
			if name == "stop" {
				want = "STOPPED"
			}
			if name == "success" {
				want = "SUCCEEDED"
			}
			if b["buildStatus"] != want || c.get(str(b["id"]))["buildStatus"] != want {
				t.Fatal(cbPhases(b))
			}
			if want == "FAILED" && (!strings.Contains(c.dump(), cbWorkerFailure) || strings.Contains(c.dump(), "internal failure")) {
				t.Fatal("worker failure was not redacted")
			}
		})
	}
}

func TestCodeBuildWorkerRejectsUnsupportedInputs(t *testing.T) {
	c := nodeProject(t, func(context.Context, BuildJob) (int, error) { t.Fatal("ran refused job"); return 0, nil })
	for _, s := range []string{
		strings.Replace(cbNodeSpec, "nodejs: 24", "nodejs: 22", 1),
		cbNodeSpec + "  post_build:\n    commands: [echo]\n",
		cbNodeSpec + "artifacts: {}\n",
		strings.Replace(cbNodeSpec, "cd dist", "&alias abc", 1),
		strings.Replace(cbNodeSpec, "cd dist", "false", 1),
	} {
		expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "buildspecOverride": s}), 400, "InvalidInputException")
	}
	// Duplicate keys fail as malformed source documents, before runtime selection.
	invalid := c.start("worker-test", map[string]any{"buildspecOverride": cbNodeSpec + "version: 0.2\n"})
	if !strings.Contains(cbPhases(invalid), "DOWNLOAD_SOURCE=FAILED") {
		t.Fatal(cbPhases(invalid))
	}
	for _, key := range []string{"CODEBUILD_SRC_DIR", "AWS_REGION", "AWS_SECRET_ACCESS_KEY", "LD_PRELOAD", "PATH", "NODE_OPTIONS", "BASH_ENV", "bad-key"} {
		expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "environmentVariablesOverride": []any{map[string]any{"name": key, "value": "blocked"}}}), 400, "InvalidInputException")
	}
	expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "environmentVariablesOverride": []any{map[string]any{"type": "PARAMETER_STORE", "name": "OPTION", "value": "test"}}}), 400, "InvalidInputException")
}

func TestCodeBuildWorkerProjectRegionAndAccount(t *testing.T) {
	calls := 0
	c := nodeProject(t, func(_ context.Context, job BuildJob) (int, error) {
		archive := job.Archive
		calls++
		tr := tar.NewReader(bytes.NewReader(archive))
		h, err := tr.Next()
		if err != nil || h.Name != "build.sh" {
			t.Fatal("missing worker script")
		}
		script, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{"export AWS_REGION='us-east-1'", "export AWS_DEFAULT_REGION='us-east-1'", "export AWS_ACCOUNT_ID='012345678901'"} {
			if bytes.Count(script, []byte(line+"\n")) != 1 {
				t.Fatalf("expected exactly one %s", line)
			}
		}
		return 0, nil
	})
	p := cbProject("worker-test", "", nil)
	env := p["environment"].(map[string]any)
	env["environmentVariables"] = []any{
		map[string]any{"name": "AWS_REGION", "value": "us-east-1", "type": "PLAINTEXT"},
		map[string]any{"name": "AWS_ACCOUNT_ID", "value": "012345678901"},
	}
	expect(t, c.call("UpdateProject", map[string]any{"name": "worker-test", "environment": env}), 200, "")
	for key, value := range map[string]string{
		"AWS_REGION": "eu-west-1", "AWS_DEFAULT_REGION": "eu-west-1",
		"AWS_ACCOUNT_ID": "01234567890x", "AWS_ENDPOINT_URL": "https://example.invalid",
		"AWS_ACCESS_KEY_ID": "not-a-key", "AWS_PROFILE": "test", "AWS_SESSION_TOKEN": "test",
	} {
		expect(t, c.call("StartBuild", map[string]any{
			"projectName": "worker-test", "environmentVariablesOverride": []any{map[string]any{"name": key, "value": value}},
		}), 400, "InvalidInputException")
	}
	b := c.start("worker-test", nil)
	if calls != 1 || b["buildStatus"] != "SUCCEEDED" {
		t.Fatal(cbPhases(b))
	}
}

func TestCodeBuildWorkerReorderedPhases(t *testing.T) {
	calls := 0
	c := nodeProject(t, func(context.Context, BuildJob) (int, error) { calls++; return 0, nil })
	spec := `version: 0.2
phases:
  build:
    commands: ["node dist/bundle.js"]
  install:
    runtime-versions: {nodejs: 24}
`
	b := c.start("worker-test", map[string]any{"buildspecOverride": spec})
	if calls != 1 || b["buildStatus"] != "SUCCEEDED" {
		t.Fatal(cbPhases(b))
	}
}

func TestCodeBuildWorkerDeletedTokenExpiresAtOriginalDeadline(t *testing.T) {
	calls := 0
	c := nodeProject(t, func(context.Context, BuildJob) (int, error) { calls++; return 0, nil })
	args := map[string]any{"projectName": "worker-test", "idempotencyToken": "deleted"}
	id := str(c.start("worker-test", args)["id"])
	c.advance(2 * time.Minute)
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{id}}), 200, "")
	c.restart()
	c.advance(3*time.Minute - time.Millisecond)
	expect(t, c.call("StartBuild", args), 400, "InvalidInputException")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "idempotencyToken": "deleted", "timeoutInMinutesOverride": 10}), 400, "InvalidInputException")
	if calls != 1 {
		t.Fatal("repeated an already deleted job")
	}
	c.advance(time.Millisecond)
	if c.start("worker-test", args)["id"] == id || calls != 2 {
		t.Fatal("token did not expire five minutes after start")
	}
}

func TestCodeBuildWorkerStoppedAndDeletedBeforeReply(t *testing.T) {
	var c *cbTest
	calls := 0
	args := map[string]any{"projectName": "worker-test", "idempotencyToken": "stopped-and-deleted"}
	c = nodeProject(t, func(context.Context, BuildJob) (int, error) {
		calls++
		id := str(c.start("worker-test", args)["id"])
		expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
		expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{id}}), 200, "")
		return 0, nil
	})
	expect(t, c.call("StartBuild", args), 400, "ResourceNotFoundException")
	expect(t, c.call("StartBuild", args), 400, "InvalidInputException")
	if calls != 1 {
		t.Fatal("reissued a stopped job")
	}
	if ids := cbStrings(c.call("ListBuilds", map[string]any{}).body["ids"]); len(ids) != 0 {
		t.Fatal("late result restored a deleted build")
	}
}

func TestCodeBuildWorkerDefaultLogsStopWins(t *testing.T) {
	var c *cbTest
	var events []string
	c = nodeProject(t, func(context.Context, BuildJob) (int, error) {
		id := c.start("logged-test", map[string]any{"idempotencyToken": "test"})["id"]
		expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
		return 0, nil
	})
	p := cbProject("logged-test", "", func(p map[string]any) {
		p["source"] = map[string]any{"type": "S3", "location": "example/source.zip", "buildspec": "nested/spec.yml", "insecureSsl": false}
		delete(p, "logsConfig")
	})
	expect(t, c.call("CreateProject", p), 200, "")
	args := map[string]any{"projectName": "logged-test", "idempotencyToken": "test"}
	expect(t, c.call("StartBuild", args), 400, "InvalidInputException")
	c.engine.cfg.CodeBuildLogs = func(_ context.Context, tx *sql.Tx, event BuildLogEvent) (func(context.Context), error) {
		if tx == nil || event.Group != "/aws/codebuild/logged-test" || event.Role != cbRole || event.Region != "us-east-1" || event.Stream == "" {
			t.Fatal("unexpected worker log destination")
		}
		return func(context.Context) { events = append(events, event.Status) }, nil
	}
	b := c.start("logged-test", args)
	if b["buildStatus"] != "STOPPED" || strings.Join(events, " ") != "IN_PROGRESS STOPPED" {
		t.Fatalf("stop lost: %v", events)
	}
	p["source"].(map[string]any)["insecureSsl"] = true
	p["name"] = "invalid-tls"
	expect(t, c.call("CreateProject", p), 200, "")
	expect(t, c.call("StartBuild", map[string]any{"projectName": "invalid-tls"}), 400, "InvalidInputException")
}

func TestCodeBuildInstallCommands(t *testing.T) {
	c := nodeProject(t, func(ctx context.Context, job BuildJob) (int, error) {
		archive := job.Archive
		if !job.HasInstall || !bytes.Contains(archive, []byte("export STEP=install\nexit 9\n: > /job/build.ready\ncd dist\n")) {
			t.Fatal("missing ordered install actions")
		}
		return 9, ErrBuildInstall
	})
	spec := strings.Replace(cbNodeSpec, "nodejs: 24", "nodejs: 24\n    commands: [export STEP=install, exit 9]", 1)
	b := c.start("worker-test", map[string]any{"buildspecOverride": spec})
	for _, v := range []map[string]any{b, c.get(str(b["id"]))} {
		if v["buildStatus"] != "FAILED" || !strings.Contains(cbPhases(v), "INSTALL=FAILED") || strings.Contains(cbPhases(v), "BUILD=") {
			t.Fatal(cbPhases(v))
		}
	}
	for _, invalid := range []string{"[]", "true", "[false]", "[null]", "[echo, {}]"} {
		bad := strings.Replace(spec, "[export STEP=install, exit 9]", invalid, 1)
		expect(t, c.call("StartBuild", map[string]any{"projectName": "worker-test", "buildspecOverride": bad}), 400, "InvalidInputException")
	}
}

func TestCodeBuildInstallBelongsToOneJob(t *testing.T) {
	var c *cbTest
	calls := 0
	c = nodeProject(t, func(ctx context.Context, job BuildJob) (int, error) {
		calls++
		if job.HasInstall != (calls == 1) {
			t.Fatal("install phase crossed a job boundary")
		}
		if calls == 1 {
			r := c.sendCtx(ctx, "us-east-1", "StartBuild", map[string]any{"projectName": "worker-test"})
			expect(t, r, 200, "")
		}
		return 0, nil
	})
	spec := strings.Replace(cbNodeSpec, "nodejs: 24", "nodejs: 24\n    commands: [echo install]", 1)
	c.start("worker-test", map[string]any{"buildspecOverride": spec})
	if calls != 2 {
		t.Fatal("missing nested worker invocation")
	}
}

func TestCodeBuildLogFailurePreservesResult(t *testing.T) {
	for _, want := range []string{"SUCCEEDED", "FAILED", "STOPPED"} {
		t.Run(want, func(t *testing.T) {
			var c *cbTest
			args := map[string]any{"idempotencyToken": "log-error"}
			c = nodeProject(t, func(context.Context, BuildJob) (int, error) {
				if want == "STOPPED" {
					id := c.start("logged-build", args)["id"]
					expect(t, c.call("StopBuild", map[string]any{"id": id}), 200, "")
				}
				if want == "FAILED" {
					return 1, nil
				}
				return 0, nil
			})
			p := cbProject("logged-build", "", func(p map[string]any) {
				p["source"] = map[string]any{"type": "S3", "location": "example/source.zip", "buildspec": "nested/spec.yml"}
				delete(p, "logsConfig")
			})
			expect(t, c.call("CreateProject", p), 200, "")
			var checks []string
			c.engine.cfg.CodeBuildLogs = func(_ context.Context, _ *sql.Tx, event BuildLogEvent) (func(context.Context), error) {
				checks = append(checks, event.Status)
				if event.Status == "IN_PROGRESS" {
					return func(context.Context) {}, nil
				}
				return nil, context.DeadlineExceeded
			}
			b := c.start("logged-build", args)
			if b["buildStatus"] != want || c.get(str(b["id"]))["buildStatus"] != want || strings.Join(checks, " ") != "IN_PROGRESS "+want {
				t.Fatalf("terminal log error changed %s, checks = %v", want, checks)
			}
		})
	}
}
