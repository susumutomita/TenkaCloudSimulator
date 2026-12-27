package codecatalyst

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCodeCatalystAtomicImportAndDeletion(t *testing.T) {
	team, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer team.Close()
	db := team.Database()
	var f Fixture
	const data = `{"spaces":[{"name":"demo","displayName":"Demo","regionName":"eu-west-1","projects":[{"displayName":"Team Site","workflows":[{"id":"12cd5678-1234-5678-9012-abcdef123456","name":"Tests","sourceRepositoryName":"repo","sourceBranchName":"main","definition":{"path":".codecatalyst/workflows/tests.yaml"},"runMode":"QUEUED","status":"INVALID"}]}]}]}`
	if err = json.Unmarshal([]byte(data), &f); err != nil {
		t.Fatal(err)
	}
	// An invalid nested record must not leave the project, space or receipt behind.
	w := &f.Spaces[0].Projects[0].Workflows[0]
	w.Definition.Path = ".codecatalyst/workflows/../other.yaml"
	if _, err = New(db, &f); err == nil {
		t.Fatal("accepted a traversing workflow path")
	}
	w.Definition.Path = ".codecatalyst/workflows/tests.yaml"
	s, err := New(db, &f)
	if err != nil {
		t.Fatal(err)
	}
	f.Spaces[0].Description = "Replacement"
	if _, err = New(db, &f); err == nil {
		t.Fatal("allowed replacement import")
	}
	in := Input{Space: "demo", Project: "team-site", ID: w.ID}
	ctx := t.Context()
	if _, err = db.Exec(`CREATE TRIGGER cc_interrupt AFTER DELETE ON aws_cc_projects BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(ctx, "DeleteProject", in); err == nil {
		t.Fatal("accepted failed delete")
	}
	if _, err = db.Exec("DROP TRIGGER cc_interrupt"); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.Execute(canceled, "DeleteProject", in); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	timeout, stop := context.WithTimeout(ctx, -time.Second)
	defer stop()
	if _, err = s.Execute(timeout, "DeleteProject", in); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	s, err = New(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.Execute(ctx, "ListWorkflows", in)
	if err != nil || len(page.(map[string]any)["items"].([]workflow)) != 1 {
		t.Fatalf("list imported workflow: %v, %v", page, err)
	}
	result, err := s.Execute(ctx, "GetWorkflow", in)
	if err != nil || result.(workflow).Status != "INVALID" {
		t.Fatalf("lost imported state: %v %v", result, err)
	}
	if _, err = s.Execute(ctx, "DeleteProject", in); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(ctx, "CreateProject", Input{Space: "demo", Display: "Team Site"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(ctx, "GetWorkflow", in); err != missing() {
		t.Fatal("workflow survived parent deletion", err)
	}
}

func TestCodeCatalystScopedPagesAndProjectQuota(t *testing.T) {
	team, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer team.Close()
	var fixture Fixture
	for i := range 26 {
		var row fixtureSpace
		row.Space = Space{Name: fmt.Sprintf("org%02d", i), Display: "Space", Region: "us-west-2"}
		fixture.Spaces = append(fixture.Spaces, row)
	}
	s, err := New(team.Database(), &fixture)
	if err != nil {
		t.Fatal(err)
	}
	call := func(op string, in Input, status int) any {
		t.Helper()
		result, err := s.Execute(t.Context(), op, in)
		var fault Fault
		if status == 0 && err != nil || status != 0 && (!errors.As(err, &fault) || fault.Status != status) {
			t.Fatalf("%s want fault %d got %v", op, status, err)
		}
		return result
	}
	page := call("ListSpaces", Input{}, 0).(map[string]any)
	cursor := page["nextToken"].(string)
	if len(page["items"].([]Space)) != 25 {
		t.Fatal(page)
	}
	page = call("ListSpaces", Input{NextToken: &cursor}, 0).(map[string]any)
	if spaces := page["items"].([]Space); len(spaces) != 1 || spaces[0].Name != "org25" || page["nextToken"] != nil {
		t.Fatal(page)
	}
	for i := range 99 {
		call("CreateProject", Input{Space: "org00", Display: fmt.Sprintf("Team %02d", i)}, 0)
	}
	// Competing writers must not both claim the last available project.
	results := make(chan error, 2)
	for _, display := range []string{"One more", "Another"} {
		go func() {
			_, err := s.Execute(t.Context(), "CreateProject", Input{Space: "org00", Display: display})
			results <- err
		}()
	}
	var success, full int
	for range 2 {
		var fault Fault
		if err := <-results; err == nil {
			success++
		} else if errors.As(err, &fault) && fault.Status == 402 {
			full++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || full != 1 {
		t.Fatalf("last slot: %d writes, %d refusals", success, full)
	}
	call("CreateProject", Input{Space: "org00", Display: "Team-00"}, 409)
	call("CreateProject", Input{Space: "org00", Display: "Overflow"}, 402)
	call("CreateProject", Input{Space: "org01", Display: "Team 00"}, 0)
	description := "Private"
	scoped := Input{Space: "org01", Project: "team-00", Description: &description}
	call("UpdateSpace", scoped, 0)
	call("UpdateProject", scoped, 0)
	scoped.Space = "org00"
	if call("GetSpace", scoped, 0).(Space).Description != "" || call("GetProject", scoped, 0).(Project).Description != "" {
		t.Fatal("cross-space update")
	}
	scoped.Space = "org01"
	call("DeleteSpace", scoped, 409)
	call("DeleteProject", scoped, 0)
	call("DeleteSpace", scoped, 0)
	call("GetSpace", scoped, 404)
	call("ListProjects", Input{Space: "org00", NextToken: &cursor}, 400)
	page = call("ListProjects", Input{Space: "org00"}, 0).(map[string]any)
	cursor = page["nextToken"].(string)
	call("ListProjects", Input{Space: "org02", NextToken: &cursor}, 400)
	end := page["items"].([]Project)[24]
	call("DeleteProject", Input{Space: "org00", Project: end.Name}, 0)
	call("CreateProject", Input{Space: "org00", Display: end.Display}, 0)
	call("ListProjects", Input{Space: "org00", NextToken: &cursor}, 400)
}
