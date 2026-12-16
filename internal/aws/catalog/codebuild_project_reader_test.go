package catalog

import (
	"context"
	"database/sql"
	"testing"
)

func TestCodeBuildDelegatedProjectGeneration(t *testing.T) {
	c := newCBTest(t)
	name := "external-project"
	c.project(name, "version: 0.2\nphases:\n  build:\n    commands: ['false']\n")
	version := 1
	calls := 0
	c.engine.cfg.BuildProject = func(ctx context.Context, region, project string) (map[string]any, error) {
		calls++
		if region != "us-east-1" || project != name {
			t.Fatal("unexpected selector")
		}
		if version == 0 {
			return nil, sql.ErrNoRows
		}
		p := cbProject(name, "version: 0.2\nphases:\n  build:\n    commands: ['true']\n", nil)
		p["arn"] = "arn:aws:codebuild:us-east-1:000000000000:project/" + project
		p["created"] = float64(version)
		if version == 3 {
			p["name"] = "unrelated"
		}
		return p, nil
	}
	request := map[string]any{"idempotencyToken": "external-1"}
	first := c.start(name, request)
	if c.start(name, request)["id"] != first["id"] || calls != 1 {
		t.Fatal("a replay queried the owner again")
	}
	second := c.start(name, nil)
	if n, _ := Number(second["buildNumber"]); n != 2 {
		t.Fatal("build number did not advance")
	}
	version = 0
	for _, op := range []string{"StartBuild", "ListBuildsForProject"} {
		expect(t, c.call(op, map[string]any{"projectName": name}), 400, "ResourceNotFoundException")
	}
	version = 2
	r := c.call("ListBuildsForProject", map[string]any{"projectName": name})
	expect(t, r, 200, "")
	if ids, _ := r.body["ids"].([]any); len(ids) > 0 {
		t.Fatal("recreated project inherited old builds")
	}
	if n, _ := Number(c.start(name, nil)["buildNumber"]); n != 1 {
		t.Fatal("recreated project reused the counter")
	}
	if c.get(str(first["id"]))["id"] != first["id"] {
		t.Fatal("old history unavailable")
	}
	version = 3
	expect(t, c.call("StartBuild", map[string]any{"projectName": name}), 400, "InvalidInputException")
}

func TestCodeBuildDelegatedNumbersSurviveHistoryDeletion(t *testing.T) {
	c := newCBTest(t)
	c.engine.cfg.BuildProject = func(_ context.Context, region, name string) (map[string]any, error) {
		p := cbProject(name, cbSpec("build", "'true'"), nil)
		p["arn"] = "arn:aws:codebuild:" + region + ":000000000000:project/" + name
		p["created"] = float64(1)
		return p, nil
	}
	a := c.start("sample-alpha", nil)
	expect(t, c.call("BatchDeleteBuilds", map[string]any{"ids": []any{a["id"]}}), 200, "")
	c.start("sample-beta", nil)
	if n, _ := Number(c.start("sample-alpha", nil)["buildNumber"]); n != 2 {
		t.Fatalf("counter after deleting history and building another project = %v", n)
	}
	// Exhaust only the delegated counter budget, not the history budget.
	if _, err := c.engine.store.db.Exec("WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?) INSERT INTO aws_codebuild_numbers(region,project_seq,next) SELECT 'us-east-1',-n,2 FROM seq", cbMaxDelegatedGenerations-2); err != nil {
		t.Fatal(err)
	}
	expect(t, c.call("StartBuild", map[string]any{"projectName": "sample-gamma"}), 400, "AccountLimitExceededException")
	if n, _ := Number(c.start("sample-beta", nil)["buildNumber"]); n != 2 {
		t.Fatalf("existing generation at capacity = %v", n)
	}
}
