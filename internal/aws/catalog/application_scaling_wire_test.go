package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApplicationScalingWireSelectors(t *testing.T) {
	h := newHarness(t, applicationScaling)
	const native = "application-autoscaling"
	calls := 0
	h.engine.cfg.ApplicationScaling = func(_ context.Context, principal, region, op string, in map[string]any) (map[string]any, string, error) {
		calls++
		if principal != "simulator-admin" || region != "us-east-1" || op != "DescribeScalableTargets" || in["ServiceNamespace"] != "dynamodb" {
			t.Fatalf("wrong composed request %s %s %s %#v", principal, region, op, in)
		}
		return map[string]any{"ScalableTargets": []any{}}, "", nil
	}
	request := func() *http.Request {
		q := httptest.NewRequest("POST", "/", strings.NewReader(`{"ServiceNamespace":"dynamodb"}`))
		q.Header.Set("X-Amz-Target", "AnyScaleFrontendService.DescribeScalableTargets")
		q.Header.Set("Content-Type", "application/x-amz-json-1.1")
		return q
	}
	for _, signed := range []bool{false, true} {
		q := request()
		q.Header.Set("X-Simulator-Service", native)
		if signed {
			sign(q, native, "us-east-1")
		}
		if got := h.do(q); got.status != 200 || got.body["ScalableTargets"] == nil {
			t.Fatal(got)
		}
	}
	for label, change := range map[string]func(*http.Request){"wrong signing service": func(q *http.Request) { sign(q, "autoscaling", "us-east-1") }, "wrong hint": func(q *http.Request) { q.Header.Set("X-Simulator-Service", "autoscaling-plans") }, "duplicate target": func(q *http.Request) { q.Header.Add("X-Amz-Target", "AnyScaleFrontendService.DescribeScalingPolicies") }, "wrong content type": func(q *http.Request) { q.Header.Set("Content-Type", "application/x-amz-json-1.0") }, "query": func(q *http.Request) { q.URL.RawQuery = "x=1" }, "unexpected encoding": func(q *http.Request) { q.Header.Set("Content-Encoding", "gzip") }, "bad local credentials": func(q *http.Request) { q.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIM") }, "two caller headers": func(q *http.Request) {
		q.Header.Add("X-Simulator-Principal", "one")
		q.Header.Add("X-Simulator-Principal", "two")
	}} {
		t.Run(label, func(t *testing.T) {
			q := request()
			change(q)
			before := calls
			if got := h.do(q); got.status < 400 || calls != before {
				t.Fatalf("invalid request dispatched: %+v", got)
			}
		})
	}
	h.engine.cfg.ApplicationScaling = nil
	if got := h.do(request()); got.status != 500 {
		t.Fatal(got)
	}
	for _, wire := range []string{"AccessDeniedException", "InvalidNextTokenException", ""} {
		h.engine.cfg.ApplicationScaling = func(context.Context, string, string, string, map[string]any) (map[string]any, string, error) {
			return nil, wire, errors.New("local backend refused request")
		}
		got := h.do(request())
		if wire == "" && got.status != 500 || wire != "" && got.code() != wire {
			t.Fatal(wire, got)
		}
	}
}
