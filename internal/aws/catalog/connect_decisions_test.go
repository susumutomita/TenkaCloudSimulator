package catalog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func TestConnectDecisionsFollowOnlyCommittedStock(t *testing.T) {
	l := newSCNLake(t)
	arn := l.dataset("default/stock_risks", map[string]any{"schema": scnTestSchema([]string{"sku"}, "sku:STRING!", "stock:INT!", "target:INT!")})
	op := provider.Actor{CredentialIdentity: "simulator-admin", CredentialRole: provider.CredentialOperator, ExerciseIdentity: "simulator-admin"}
	owner := provider.WithActor(t.Context(), op)
	list := DecisionRequest{Operation: "ListInsights", Region: "us-east-1", InstanceID: l.id}
	for _, ctx := range []context.Context{t.Context(), provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: "simulator-admin", CredentialRole: provider.CredentialOperator, ExerciseIdentity: "viewer"})} {
		if _, err := l.engine.ConnectDecisions(ctx, list); !errors.Is(err, ErrDecisionDenied) {
			t.Fatal(err)
		}
	}
	read := func(status string) stockInsight {
		t.Helper()
		got, err := l.engine.ConnectDecisions(owner, list)
		if err != nil {
			t.Fatal(err)
		}
		rows := got.(map[string]any)["insights"].([]stockInsight)
		if len(rows) != 1 || rows[0].SKU != "tea" || rows[0].Status != status {
			t.Fatalf("want %s, got %+v", status, rows)
		}
		return rows[0]
	}
	write := func(data string) {
		t.Helper()
		if status, msg := l.send(arn, "UPSERT", data); status != "SUCCEEDED" {
			t.Fatal(status, msg)
		}
	}
	const short = `[{"sku":"tea","stock":1,"target":5}]`
	const enough = `[{"sku":"tea","stock":5,"target":5}]`
	write(short)
	s := read("NotStarted")
	if s.Shortfall != 4 {
		t.Fatal(s)
	}
	update := list
	update.Operation, update.SKU, update.Revision, update.Action = "UpdateInsight", "tea", s.Revision, "Accept"
	timeout, cancel := context.WithTimeout(owner, -time.Second)
	defer cancel()
	if _, err := l.engine.ConnectDecisions(timeout, update); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if read("NotStarted") != s {
		t.Fatal("deadline changed the insight")
	}
	if _, err := l.engine.ConnectDecisions(owner, update); err != nil {
		t.Fatal(err)
	}
	acted := read("InProgress")
	write(short)
	fresh := read("InProgress")
	if acted.Revision == fresh.Revision {
		t.Fatal("reused revision")
	}
	update.Action, update.Revision = "ActionTaken", acted.Revision
	if got, err := l.engine.ConnectDecisions(owner, update); got != nil || !errors.Is(err, ErrDecisionConflict) {
		t.Fatalf("stale action: %v, %v", got, err)
	}
	// Even though the original row has already been replaced, failure to
	// carry the insight must roll the source event and stock back together.
	if _, err := l.db.Exec("CREATE TRIGGER fail_decision BEFORE INSERT ON aws_scn_insights BEGIN SELECT RAISE(ABORT,'interrupted'); END"); err != nil {
		t.Fatal(err)
	}
	sent := l.call("POST", "event", map[string]any{"eventType": scnDatasetEvent, "eventGroupId": "g", "data": enough,
		"datasetTarget": map[string]any{"datasetIdentifier": arn, "operationType": "UPSERT"}})
	if sent.status < 400 || read("InProgress") != fresh {
		t.Fatal("non-atomic replacement", sent.status)
	}
	if _, err := l.db.Exec("DROP TRIGGER fail_decision"); err != nil {
		t.Fatal(err)
	}
	update.Revision = fresh.Revision
	if _, err := l.engine.ConnectDecisions(owner, update); err != nil {
		t.Fatal(err)
	}
	read("PendingResolution")
	write(enough)
	read("Completed")
	write(short)
	read("NotStarted")
	write(enough)
	read("Completed")
	write(`[{"sku":"tea","stock":6,"target":6}]`)
	if n := l.count("aws_scn_insights"); n != 0 {
		t.Fatal("carried insight to a new target", n)
	}
	write(short)
	update.Action, update.Revision = "ActionTaken", read("NotStarted").Revision
	if _, err := l.engine.ConnectDecisions(owner, update); err != nil {
		t.Fatal(err)
	}
	l.ok("DELETE", "instance", nil)
	if n := l.count("aws_scn_insights"); n != 0 {
		t.Fatal("orphaned insight", n)
	}
}
