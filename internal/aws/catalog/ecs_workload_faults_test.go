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

// ecsFaultSetup builds a fresh engine on db, prepares the ECS state with
// fault-free requests and returns the operation whose storage work is swept.
func ecsFaultSetup(op string, input func(*sql.DB) map[string]any, prepare func(call func(string, map[string]any) int, clock *time.Time)) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		clock := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return clock }}, []*Service{ecs})
		if err != nil {
			t.Fatal(err)
		}
		send := func(ctx context.Context, name string, in map[string]any) (int, string) {
			data, _ := json.Marshal(in)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "AmazonEC2ContainerServiceV20141113."+name)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "ecs", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			return recorder.Code, recorder.Body.String()
		}
		call := func(name string, in map[string]any) int {
			code, body := send(context.Background(), name, in)
			if code != 200 {
				t.Fatalf("setup %s: %d %s", name, code, body)
			}
			return code
		}
		call("CreateCluster", map[string]any{"clusterName": "c1", "capacityProviders": []any{"FARGATE"}})
		call("RegisterTaskDefinition", revisionInput("web", "i"))
		if prepare != nil {
			prepare(call, &clock)
		}
		request := input(db)
		return func(ctx context.Context) error {
			code, body := send(ctx, op, request)
			if code != 200 {
				return fmt.Errorf("status %d: %s", code, body)
			}
			return nil
		}
	}
}

func TestECSWorkloadWritesAreAtomicUnderStorageFaults(t *testing.T) {
	fixed := func(in map[string]any) func(*sql.DB) map[string]any {
		return func(*sql.DB) map[string]any { return in }
	}
	withService := func(call func(string, map[string]any) int, _ *time.Time) { call("CreateService", ecsService(nil)) }
	expired := func(call func(string, map[string]any) int, clock *time.Time) {
		call("CreateService", ecsService(nil))
		call("DeleteService", map[string]any{"cluster": "c1", "service": "api"})
		call("CreateService", ecsService(map[string]any{"serviceName": "old"}))
		call("DeleteService", map[string]any{"cluster": "c1", "service": "old"})
		call("RunTask", ecsRun(nil))
		*clock = clock.Add(2*time.Hour + 3*time.Second)
	}
	storedTask := func(db *sql.DB) map[string]any {
		var arn string
		if err := db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE service='ecs' AND kind='task'").Scan(&arn); err != nil {
			panic(err)
		}
		return map[string]any{"cluster": "c1", "task": arn}
	}
	cases := map[string]struct {
		op      string
		input   func(*sql.DB) map[string]any
		prepare func(func(string, map[string]any) int, *time.Time)
	}{
		"CreateService":                    {"CreateService", fixed(ecsService(nil)), nil},
		"CreateService replacing INACTIVE": {"CreateService", fixed(ecsService(nil)), expired},
		"UpdateService":                    {"UpdateService", fixed(map[string]any{"cluster": "c1", "service": "api", "forceNewDeployment": true}), withService},
		"DeleteService":                    {"DeleteService", fixed(map[string]any{"cluster": "c1", "service": "api"}), withService},
		"RunTask with token":               {"RunTask", fixed(ecsRun(map[string]any{"clientToken": "tok", "count": 2})), nil},
		"RunTask purging expired tasks":    {"RunTask", fixed(ecsRun(nil)), expired},
		"StopTask":                         {"StopTask", storedTask, func(call func(string, map[string]any) int, _ *time.Time) { call("RunTask", ecsRun(nil)) }},
		"DeleteCluster with retained rows": {"DeleteCluster", fixed(map[string]any{"cluster": "c1"}), expired},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, ecsFaultSetup(c.op, c.input, c.prepare)) })
	}
}

func TestECSWorkloadReadsReportStorageFaults(t *testing.T) {
	prepare := func(call func(string, map[string]any) int, _ *time.Time) {
		call("CreateService", ecsService(nil))
		call("RunTask", ecsRun(nil))
	}
	for name, c := range map[string]struct {
		op    string
		input map[string]any
	}{
		"DescribeServices": {"DescribeServices", map[string]any{"cluster": "c1", "services": []any{"api"}}},
		"ListServices":     {"ListServices", map[string]any{"cluster": "c1"}},
		"DescribeClusters": {"DescribeClusters", map[string]any{"clusters": []any{"c1"}}},
		"ListTasks":        {"ListTasks", map[string]any{"cluster": "c1", "serviceName": "api"}},
		"ListTasks all":    {"ListTasks", map[string]any{"cluster": "c1"}},
		"DescribeTasks":    {"DescribeTasks", map[string]any{"cluster": "c1", "tasks": []any{"0123456789abcdef0123456789abcdef"}}},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, ecsFaultSetup(c.op, func(*sql.DB) map[string]any { return c.input }, prepare))
		})
	}
}
