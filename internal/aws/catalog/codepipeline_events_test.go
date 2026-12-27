package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodePipelineTellsOfEachChange(t *testing.T) {
	e, _, connection := newCPSourceEnv(t)
	var mu sync.Mutex
	var told []string
	var details []map[string]any
	refuse := true
	db := e.h.engine.store.db
	for _, statement := range cpEventTriggers(true) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	e.h.engine.cfg.PipelineEvents = func(_ context.Context, event PipelineEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if refuse {
			refuse = false
			return errors.New("nobody listens")
		}
		parts := strings.Fields(event.DetailType)
		told = append(told, strings.TrimSpace(fmt.Sprint(parts[1], " ", event.State, " ", cpText(event.Detail["action"]), " ", event.Category)))
		details = append(details, event.Detail)
		if event.Pipeline != "arn:aws:codepipeline:us-east-1:000000000000:p" || event.Region != "us-east-1" || len(event.ID) != 32 {
			t.Errorf("%+v", event)
		}
		return nil
	}
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": cpConnected("p", connection, cpDeclared("Ask", "Approval", "Manual", nil), nil, nil)}))
	want := []string{"Pipeline STARTED", "Stage STARTED", "Action STARTED Fetch Source", "Action SUCCEEDED Fetch Source", "Stage SUCCEEDED", "Stage STARTED", "Action STARTED Ask Approval",
		"Action ABANDONED Ask Approval", "Pipeline STOPPING", "Stage STOPPING", "Stage STOPPED", "Pipeline STOPPED"}
	until := func(count int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			e.h.engine.cpSend() // as the simulator does from time to time
			mu.Lock()
			now := len(told)
			mu.Unlock()
			if now >= count {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%q", told)
			}
		}
	}
	until(7)
	list := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "p"}))["pipelineExecutionSummaries"].([]any)
	execution := list[0].(map[string]any)["pipelineExecutionId"]
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "p", "pipelineExecutionId": execution, "abandon": true}))
	until(12)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(told, ",") != strings.Join(want, ",") {
		t.Errorf("%q", told)
	}
	first, fetched := details[0], details[3]
	if first["pipeline"] != "p" || first["execution-id"] != execution || first["version"] != int64(1) || cpObject(first["execution-trigger"])["trigger-type"] != "CreatePipeline" || first["start-time"] == nil {
		t.Errorf("%v", first)
	}
	if output := fetched["output-artifacts"].([]any); fetched["stage"] != "Source" || fetched["region"] != "us-east-1" || len(output) != 1 || cpText(cpObject(cpObject(output[0])["s3location"])["bucket"]) != "artifacts" || cpObject(fetched["type"])["provider"] != "CodeStarSourceConnection" {
		t.Errorf("%v", fetched)
	}
	var left int
	if err := db.QueryRow("SELECT count(*) FROM aws_codepipeline_events").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d events wait, %v", left, err)
	}
}

// SQLite keeps no order between two triggers for one change.
func TestAnActionStartsBeforeItEnds(t *testing.T) {
	e := newCPEnv(t)
	db := e.h.engine.store.db
	for _, statement := range cpEventTriggers(true) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	e.create(cpDeclaration("p", func(p map[string]any) {
		p["stages"] = []any{cpStageOf("Source", cpSourceAction()), cpStageOf("Release", cpDeclared("Ask", "Approval", "Manual", nil))}
	}))
	e.start("p")
	// An execution can leave the history before its events are sent.
	if _, err := db.Exec("DELETE FROM aws_codepipeline_executions"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT status FROM aws_codepipeline_events WHERE kind='Action' ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			t.Fatal(err)
		}
		got = append(got, status)
	}
	if fmt.Sprint(got) != "[InProgress Succeeded InProgress]" {
		t.Error(got)
	}
}
