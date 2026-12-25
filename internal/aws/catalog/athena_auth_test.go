package catalog

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestAthenaEveryQueryOperationIsAuthorizedOnItsWorkGroup(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "open")
	id := h.athenaStarted("wg", athenaTestSQL)
	free := h.athenaStarted("open", athenaTestSQL)
	h.wait(2 * time.Second)
	missing := "00000000-0000-4000-8000-000000000000"
	operations := map[string]map[string]any{
		"StartQueryExecution": {"WorkGroup": "wg", "QueryString": athenaTestSQL},
		"GetQueryExecution":   {"QueryExecutionId": id},
		"StopQueryExecution":  {"QueryExecutionId": id},
		"GetQueryResults":     {"QueryExecutionId": id},
		"ListQueryExecutions": {"WorkGroup": "wg"},
	}
	for op, input := range operations {
		// Allowed: exactly one decision, for this action on the workgroup.
		h.policy.calls = nil
		expect(t, h.athena(op, input), 200, "")
		if want := []string{"simulator-admin athena:" + op + " " + athenaTestWG + "wg"}; !reflect.DeepEqual(h.policy.calls, want) {
			t.Fatalf("%s decisions %v", op, h.policy.calls)
		}
		// Denied on this workgroup only.
		before := athenaStored(t, h.db)
		h.policy.deny["athena:"+op+" "+athenaTestWG+"wg"] = true
		h.policy.calls = nil
		denied := h.athena(op, input)
		if _, byGroup := input["WorkGroup"]; byGroup {
			expect(t, denied, 403, "AccessDeniedException")
			if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s decision header %q", op, denied.header.Get("X-Simulator-IAM-Decision"))
			}
		} else {
			expect(t, denied, 400, "InvalidRequestException")
			deniedChecks := len(h.policy.calls)
			h.policy.calls = nil
			unknown := h.athena(op, map[string]any{"QueryExecutionId": missing})
			if deniedChecks != len(h.policy.calls) {
				t.Fatalf("%s IAM checks: denied %d, missing %d", op, deniedChecks, len(h.policy.calls))
			}
			expect(t, unknown, 400, "InvalidRequestException")
			if denied.header.Get("X-Simulator-IAM-Decision") != unknown.header.Get("X-Simulator-IAM-Decision") {
				t.Fatalf("%s exposed the denied execution through its decision header", op)
			}
		}
		if after := athenaStored(t, h.db); after != before {
			t.Fatalf("a denied %s changed the store", op)
		}
		elsewhere := map[string]any{"QueryExecutionId": free}
		if _, byGroup := input["WorkGroup"]; byGroup {
			elsewhere = map[string]any{"WorkGroup": "open", "QueryString": athenaTestSQL}
			if op == "ListQueryExecutions" {
				delete(elsewhere, "QueryString")
			}
		}
		expect(t, h.athena(op, elsewhere), 200, "")
		delete(h.policy.deny, "athena:"+op+" "+athenaTestWG+"wg")
		// Another action on the same workgroup does not stand in for this one.
		h.policy.deny["athena:"+op] = true
		expect(t, h.athena(op, input), 403, "AccessDeniedException")
		delete(h.policy.deny, "athena:"+op)
	}
	// A missing workgroup or execution is disclosed only after authorization.
	for op, input := range map[string]map[string]any{
		"StartQueryExecution": {"WorkGroup": "ghost", "QueryString": athenaTestSQL}, "ListQueryExecutions": {"WorkGroup": "ghost"},
	} {
		h.policy.deny["athena:"+op+" "+athenaTestWG+"ghost"] = true
		expect(t, h.athena(op, input), 403, "AccessDeniedException")
		delete(h.policy.deny, "athena:"+op+" "+athenaTestWG+"ghost")
		expect(t, h.athena(op, input), 400, "InvalidRequestException")
	}
	for _, op := range []string{"GetQueryExecution", "StopQueryExecution", "GetQueryResults"} {
		h.policy.calls = nil
		expect(t, h.athena(op, map[string]any{"QueryExecutionId": missing}), 400, "InvalidRequestException")
		if want := []string{"simulator-admin athena:" + op + " " + athenaTestWG + missing, "simulator-admin athena:" + op + " " + athenaTestWG + "*"}; !reflect.DeepEqual(h.policy.calls, want) {
			t.Fatalf("%s decisions for a missing execution %v", op, h.policy.calls)
		}
		h.policy.deny["athena:"+op+" "+athenaTestWG+"*"] = true
		expect(t, h.athena(op, map[string]any{"QueryExecutionId": missing}), 403, "AccessDeniedException")
		// An existing execution of a permitted workgroup is still served.
		if op != "GetQueryResults" {
			expect(t, h.athena(op, map[string]any{"QueryExecutionId": free}), 200, "")
		}
		delete(h.policy.deny, "athena:"+op+" "+athenaTestWG+"*")
	}
	// A denied start is refused before the statement's table is examined, and
	// an invalid statement is input validation that discloses no state.
	h.policy.deny["athena:StartQueryExecution"] = true
	expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": "SELECT a FROM SimulatorLocal.demo.missing"}), 403, "AccessDeniedException")
}

// athenaDecisions serves Athena with an authorizer the test controls.
func athenaDecisions(t *testing.T, decide func(action, resource string) string) *harness {
	t.Helper()
	h := newAthenaLab(t)
	h.faults = nil // A decision may change the state.
	engine, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return h.now },
		Authorize: func(_ context.Context, _, action, resource string) (string, error) {
			return decide(action, resource), nil
		}}, []*Service{athena})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func TestAthenaImplicitAndExplicitDenyBothRefuse(t *testing.T) {
	decision := "allowed"
	h := athenaDecisions(t, func(action, resource string) string {
		if action == "athena:CreateWorkGroup" {
			return "allowed"
		}
		return decision
	})
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	before := athenaStored(t, h.db)
	for _, decision = range []string{"implicitDeny", "explicit-deny"} {
		for op, input := range map[string]map[string]any{
			"StartQueryExecution": {"WorkGroup": "wg", "QueryString": athenaTestSQL}, "GetQueryExecution": {"QueryExecutionId": id}, "StopQueryExecution": {"QueryExecutionId": id},
			"GetQueryResults": {"QueryExecutionId": id}, "ListQueryExecutions": {"WorkGroup": "wg"},
		} {
			r := h.athena(op, input)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != decision {
				t.Fatalf("%s: decision %q", op, r.header.Get("X-Simulator-IAM-Decision"))
			}
		}
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatal("denied calls changed the store")
	}
	decision = "allowed"
	if h.athenaState(id) != "QUEUED" {
		t.Fatal("a denied stop cancelled the execution")
	}
}

func TestAthenaStopAnswersNotFoundWhenTheExecutionLeavesDuringAuthorization(t *testing.T) {
	var h *harness
	var once sync.Once
	h = athenaDecisions(t, func(action, resource string) string {
		if action == "athena:StopQueryExecution" {
			// The workgroup and its executions are deleted while the caller is being authorized.
			once.Do(func() { inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE arn='"+resource+"'") })
		}
		return "allowed"
	})
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": id}), 400, "InvalidRequestException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_athena_executions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("executions %d %v", n, err)
	}
}

func TestAthenaStartAnswersNotFoundWhenTheWorkGroupLeavesDuringAuthorization(t *testing.T) {
	var h *harness
	h = athenaDecisions(t, func(action, resource string) string {
		if action == "athena:StartQueryExecution" || action == "athena:ListQueryExecutions" {
			inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE arn='"+resource+"'")
		}
		return "allowed"
	})
	h.athenaGroup("us-east-1", "wg")
	expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL}), 400, "InvalidRequestException")
	h.athenaGroup("us-east-1", "wg")
	expect(t, h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}), 400, "InvalidRequestException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_athena_executions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("executions %d %v", n, err)
	}
}

func TestAthenaStopPreservesResultsWhenExecutionFinishesDuringAuthorization(t *testing.T) {
	var h *harness
	h = athenaDecisions(t, func(action, resource string) string {
		if action == "athena:StopQueryExecution" {
			h.wait(time.Minute)
		}
		return "allowed"
	})
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": id}), 200, "")
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id}), 200, "")
}
