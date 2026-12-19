package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// emrFaulty returns a caller of the EMR operations over a database whose
// driver can fail one operation, and the clock that moves the cluster forward.
func emrFaulty(t *testing.T, db *sql.DB) (func(context.Context, string, any) (map[string]any, error), *time.Time) {
	t.Helper()
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS emr_fake_output(note TEXT)"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	fake := &fakeEMR{}
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }, EMR: fake.bridge()}, []*Service{emr})
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, op string, input any) (map[string]any, error) {
		raw, _ := json.Marshal(input)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(raw)).WithContext(ctx)
		req.Header.Set("X-Amz-Target", "ElasticMapReduce."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "elasticmapreduce", "us-east-1")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, req)
		if recorder.Code != 200 {
			return nil, fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &body)
		return body, nil
	}, &now
}

func TestEMROperationsAreAtomicUnderStorageFaults(t *testing.T) {
	step := emrStepConfig("copy", "inbkt/a/", "outbkt/a/")
	cases := map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"RunJobFlow": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, _ := emrFaulty(t, db)
			return func(ctx context.Context) error {
				_, err := call(ctx, "RunJobFlow", emrRun("x", false, step, step))
				return err
			}
		},
		"execution and auto termination": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, now := emrFaulty(t, db)
			created, err := call(context.Background(), "RunJobFlow", emrRun("x", false, step))
			if err != nil {
				t.Fatal(err)
			}
			*now = now.Add(emrStartDelay + emrStepDelay)
			return func(ctx context.Context) error {
				_, err := call(ctx, "ListSteps", map[string]any{"ClusterId": created["JobFlowId"]})
				return err
			}
		},
		"AddJobFlowSteps": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, now := emrFaulty(t, db)
			created, err := call(context.Background(), "RunJobFlow", emrRun("x", true))
			if err != nil {
				t.Fatal(err)
			}
			*now = now.Add(emrStartDelay)
			return func(ctx context.Context) error {
				_, err := call(ctx, "AddJobFlowSteps", map[string]any{"JobFlowId": created["JobFlowId"], "Steps": []any{step, step}})
				return err
			}
		},
		"CancelSteps": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, _ := emrFaulty(t, db)
			created, err := call(context.Background(), "RunJobFlow", emrRun("x", true, step))
			if err != nil {
				t.Fatal(err)
			}
			steps, err := call(context.Background(), "ListSteps", map[string]any{"ClusterId": created["JobFlowId"]})
			if err != nil {
				t.Fatal(err)
			}
			id := steps["Steps"].([]any)[0].(map[string]any)["Id"]
			return func(ctx context.Context) error {
				_, err := call(ctx, "CancelSteps", map[string]any{"ClusterId": created["JobFlowId"], "StepIds": []any{id}})
				return err
			}
		},
		"TerminateJobFlows": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, _ := emrFaulty(t, db)
			a, err := call(context.Background(), "RunJobFlow", emrRun("a", true, step))
			if err != nil {
				t.Fatal(err)
			}
			b, err := call(context.Background(), "RunJobFlow", emrRun("b", true))
			if err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error {
				_, err := call(ctx, "TerminateJobFlows", map[string]any{"JobFlowIds": []any{a["JobFlowId"], b["JobFlowId"]}})
				return err
			}
		},
		"ListClusters": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, now := emrFaulty(t, db)
			if _, err := call(context.Background(), "RunJobFlow", emrRun("a", true, step)); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(emrStartDelay + emrStepDelay)
			return func(ctx context.Context) error { _, err := call(ctx, "ListClusters", map[string]any{}); return err }
		},
		"DescribeStep and DescribeCluster": func(t *testing.T, db *sql.DB) func(context.Context) error {
			call, now := emrFaulty(t, db)
			created, err := call(context.Background(), "RunJobFlow", emrRun("a", true, step))
			if err != nil {
				t.Fatal(err)
			}
			steps, _ := call(context.Background(), "ListSteps", map[string]any{"ClusterId": created["JobFlowId"]})
			id := steps["Steps"].([]any)[0].(map[string]any)["Id"]
			*now = now.Add(emrStartDelay + emrStepDelay)
			return func(ctx context.Context) error {
				if _, err := call(ctx, "DescribeStep", map[string]any{"ClusterId": created["JobFlowId"], "StepId": id}); err != nil {
					return err
				}
				_, err := call(ctx, "DescribeCluster", map[string]any{"ClusterId": created["JobFlowId"]})
				return err
			}
		},
	}
	// A read that executes a due step commits it before it answers, so a fault
	// while answering leaves the executed step; only a retry is required.
	readers := map[string]bool{"execution and auto termination": true, "ListClusters": true, "DescribeStep and DescribeCluster": true}
	for name, setup := range cases {
		if !readers[name] {
			t.Run(name+" is atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		}
		t.Run(name+" can be retried", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
}
