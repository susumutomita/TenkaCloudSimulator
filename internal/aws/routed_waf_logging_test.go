package aws

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	routedTestACL   = "arn:aws:wafv2:us-east-1:123456789012:regional/webacl/TrafficAudit/12345678-1234-1234-1234-123456789abc"
	routedTestGroup = "arn:aws:logs:us-east-1:123456789012:log-group:aws-waf-logs-traffic"
)

func routedTestHeader(name string) any {
	return map[string]any{"SingleHeader": map[string]any{"Name": name}}
}

func routedTestWAFConfig() map[string]any {
	return map[string]any{
		"ResourceArn": routedTestACL, "LogDestinationConfigs": []any{routedTestGroup},
		"RedactedFields": []any{routedTestHeader("x-trace")},
	}
}

func TestRoutedWAFLoggingBounds(t *testing.T) {
	config := routedTestWAFConfig()
	if !validRoutedWAFLog("us-east-1", config) {
		t.Fatal("valid regional ACL rejected")
	}
	global := map[string]any{
		"ResourceArn":           strings.Replace(routedTestACL, ":regional/", ":global/", 1),
		"LogDestinationConfigs": []any{routedTestGroup + ":*"},
	}
	if !validRoutedWAFLog("us-east-1", global) {
		t.Fatal("valid global ACL or CloudFormation log group ARN rejected")
	}
	for _, region := range []string{"us-west-2", "unknown"} {
		cfg := map[string]any{
			"ResourceArn":           strings.Replace(stringValue(global["ResourceArn"]), "us-east-1", region, 1),
			"LogDestinationConfigs": []any{strings.Replace(routedTestGroup, "us-east-1", region, 1)},
		}
		if validRoutedWAFLog(region, cfg) {
			t.Errorf("invalid global region %s", region)
		}
	}
	fields := make([]any, 100)
	for i := range fields {
		fields[i] = routedTestHeader("x-traffic-" + strconv.Itoa(i))
	}
	if !validRoutedWAFRedactions(fields) || !validRoutedWAFRedactions([]any{routedTestHeader(strings.Repeat("x", 64))}) {
		t.Fatal("valid header boundary rejected")
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"ResourceArn", nil},
		{"ResourceArn", strings.Replace(routedTestACL, "arn:aws:", "arn:aws-cn:", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "us-east-1", "eu-west-1", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "regional", "other", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "webacl", "rulegroup", 1)},
		{"ResourceArn", strings.Replace(routedTestACL, "TrafficAudit", "bad name", 1)},
		{"ResourceArn", routedTestACL + "/other"},
		{"ResourceArn", routedTestACL[:len(routedTestACL)-1]},
		{"LogDestinationConfigs", nil},
		{"LogDestinationConfigs", []any{routedTestGroup, routedTestGroup}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "123456789012", "000000000000", 1)}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "us-east-1", "us-west-2", 1)}},
		{"LogDestinationConfigs", []any{strings.Replace(routedTestGroup, "aws-waf-logs-", "", 1)}},
		{"LogDestinationConfigs", []any{routedTestGroup + ":log-stream:test"}},
		{"LogDestinationConfigs", []any{routedTestGroup + "*"}},
		{"LogDestinationConfigs", []any{routedTestGroup + strings.Repeat("x", 512)}},
		{"RedactedFields", []any{}},
		{"RedactedFields", append(fields, routedTestHeader("other"))},
		{"RedactedFields", []any{routedTestHeader("x-id"), routedTestHeader("X-ID")}},
		{"RedactedFields", []any{routedTestHeader("bad name")}},
		{"RedactedFields", []any{routedTestHeader(strings.Repeat("z", 65))}},
		{"RedactedFields", []any{map[string]any{"SingleHeader": map[string]any{"Name": "ok", "Other": true}}}},
		{"RedactedFields", []any{map[string]any{"UriPath": map[string]any{}}}},
		{"ManagedByFirewallManager", false},
		{"LoggingFilter", map[string]any{}},
	} {
		cfg := maps.Clone(config)
		cfg[tc.field] = tc.value
		if validRoutedWAFLog("us-east-1", cfg) {
			t.Errorf("invalid %s accepted", tc.field)
		}
	}
}

type routedWAFStep struct {
	op     string
	status int
	body   string
}

// Script the owner, checking every wire operation and forbidding extra calls.
func routedTestWAFOwner(t *testing.T, config map[string]any, steps ...routedWAFStep) *localEmulator {
	t.Helper()
	var count atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) {
			t.Error("unexpected extra WAF operation")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := steps[i]
		auth := r.Header.Get("Authorization")
		if r.Method != "POST" || r.RequestURI != "/" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" ||
			r.Header.Get("X-Amz-Target") != "AWSWAF_20190729."+step.op+"LoggingConfiguration" ||
			!strings.Contains(auth, "Credential=LOCALTEST/") || !strings.Contains(auth, "/us-east-1/wafv2/aws4_request") ||
			r.Header.Get("X-Amz-Security-Token") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected WAF request at step %d", i)
		}
		want := map[string]any{"ResourceArn": config["ResourceArn"]}
		if step.op == "Put" {
			want = map[string]any{"LoggingConfiguration": config}
		}
		var input map[string]any
		if json.NewDecoder(r.Body).Decode(&input) != nil || !reflect.DeepEqual(want, input) {
			t.Errorf("unexpected WAF operation body at step %d", i)
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(step.status)
		_, _ = io.WriteString(w, step.body)
	}))
	e := &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport),
		key: "LOCALTEST", secret: "test-only-synthetic-owner"}
	t.Cleanup(func() {
		e.transport.CloseIdleConnections()
		server.Close()
		if got := int(count.Load()); got != len(steps) {
			t.Errorf("WAF owner received %d requests, want %d", got, len(steps))
		}
	})
	return e
}

func TestRoutedWAFLoggingLifecycle(t *testing.T) {
	config := routedTestWAFConfig()
	current := maps.Clone(config)
	current["ManagedByFirewallManager"] = false
	current["LogType"] = "WAF_LOGS"
	current["LogScope"] = "CUSTOMER"
	wire, err := json.Marshal(map[string]any{"LoggingConfiguration": current})
	if err != nil {
		t.Fatal(err)
	}
	absent := routedWAFStep{"Get", 400, "{\"__type\":\"WAFNonexistentItemException\"}"}
	present := routedWAFStep{"Get", 200, string(wire)}
	put := routedWAFStep{"Put", 200, string(wire)}
	del := routedWAFStep{"Delete", 200, "{}"}
	denied := routedWAFStep{"Get", 403, "{\"__type\":\"AccessDeniedException\",\"message\":\"private-detail\"}"}
	changed := routedWAFStep{"Get", 200, strings.Replace(string(wire), "x-trace", "x-other", 1)}
	t.Run("only the acknowledged write survives failed cleanup", func(t *testing.T) {
		owner := routedTestWAFOwner(t, config, present, absent, put, denied, denied, changed, present, del, absent)
		p := &routedPlan{region: "us-east-1"}
		if err := p.createLog(t.Context(), owner, config); !errors.Is(err, errRoutedWAFLogConflict) || len(p.owned) != 0 {
			t.Fatal("adopted a pre-existing log configuration")
		}
		if err := p.createLog(t.Context(), owner, config); !errors.Is(err, errRoutedWAFLogPending) || len(p.owned) != 1 {
			t.Fatal("lost acknowledged write after unreadable verification and rollback")
		}
		if err := p.cleanup(t.Context(), owner); !errors.Is(err, errRoutedWAFLogConflict) || len(p.owned) != 1 {
			t.Fatal("failed to keep changed resource fenced")
		}
		if err := p.cleanup(t.Context(), owner); err != nil || len(p.owned) != 0 {
			t.Fatal("cleanup did not finish after exact owner readback")
		}
	})
	t.Run("optional fields and empty delete response", func(t *testing.T) {
		plain := routedTestWAFConfig()
		delete(plain, "RedactedFields")
		stored := maps.Clone(plain)
		stored["RedactedFields"] = []any{}
		data, err := json.Marshal(map[string]any{"LoggingConfiguration": stored})
		if err != nil {
			t.Fatal(err)
		}
		e := routedTestWAFOwner(t, plain, routedWAFStep{"Get", 200, string(data)}, routedWAFStep{"Delete", 200, ""}, absent)
		if err := e.deleteRoutedWAFLog(t.Context(), "us-east-1", plain); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("create read back refuse adoption and delete once", func(t *testing.T) {
		e := routedTestWAFOwner(t, config, absent, put, present, present, present, del, absent, absent)
		if err := e.createRoutedWAFLog(t.Context(), "us-east-1", config); err != nil {
			t.Fatal(err)
		}
		if err := e.createRoutedWAFLog(t.Context(), "us-east-1", config); err == nil {
			t.Fatal("adopted existing configuration")
		}
		for range 2 {
			if err := e.deleteRoutedWAFLog(t.Context(), "us-east-1", config); err != nil {
				t.Fatal(err)
			}
		}
	})
	for _, tc := range []struct {
		name     string
		deleting bool
		steps    []routedWAFStep
	}{
		{"read denied", false, []routedWAFStep{denied}},
		{"plain 404", false, []routedWAFStep{{"Get", 404, "{}"}}},
		{"misleading failure text", false, []routedWAFStep{{"Get", 400, "{\"message\":\"WAFNonexistentItemException\"}"}}},
		{"duplicate member", false, []routedWAFStep{{"Get", 400, "{\"__type\":\"Denied\",\"__type\":\"WAFNonexistentItemException\"}"}}},
		{"large error", false, []routedWAFStep{{"Get", 400, strings.Repeat("z", (64<<10)+1)}}},
		{"empty success", false, []routedWAFStep{{"Get", 200, "{}"}}},
		{"create denied", false, []routedWAFStep{absent, {"Put", 403, denied.body}}},
		{"conflicting create response", false, []routedWAFStep{absent, {"Put", 200, changed.body}}},
		{"missing after create", false, []routedWAFStep{absent, put, absent}},
		{"changed after create", false, []routedWAFStep{absent, put, changed}},
		{"cleanup after failed verification", false, []routedWAFStep{absent, put, denied, present, del, absent}},
		{"cleanup ownership lost", false, []routedWAFStep{absent, put, denied, changed}},
		{"changed redaction", true, []routedWAFStep{changed}},
		{"changed destination", true, []routedWAFStep{{"Get", 200, strings.Replace(present.body, routedTestGroup, routedTestGroup+"-other", 1)}}},
		{"different manager", true, []routedWAFStep{{"Get", 200, strings.Replace(present.body, "false", "true", 1)}}},
		{"different scope", true, []routedWAFStep{{"Get", 200, strings.Replace(present.body, "CUSTOMER", "SECURITY_LAKE", 1)}}},
		{"different log type", true, []routedWAFStep{{"Get", 200, strings.Replace(present.body, "WAF_LOGS", "OTHER", 1)}}},
		{"unowned settings", true, []routedWAFStep{{"Get", 200, strings.Replace(present.body, `"LogScope"`, `"LoggingFilter":{},"LogScope"`, 1)}}},
		{"delete denied", true, []routedWAFStep{present, {"Delete", 403, denied.body}}},
		{"delete ignored", true, []routedWAFStep{present, del, present}},
		{"delete not verified", true, []routedWAFStep{present, del, denied}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := routedTestWAFOwner(t, config, tc.steps...)
			apply := e.createRoutedWAFLog
			if tc.deleting {
				apply = e.deleteRoutedWAFLog
			}
			err := apply(t.Context(), "us-east-1", config)
			if err == nil || len(err.Error()) > 128 || strings.Contains(err.Error(), "private-detail") {
				t.Fatal("expected bounded failure")
			}
		})
	}
}

func TestRoutedWAFLoggingConcurrentChange(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("second mutation reached the owner")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		close(entered)
		select {
		case <-release:
			w.Header().Set("X-Amzn-Errortype", "WAFNonexistentItemException")
			w.WriteHeader(http.StatusBadRequest)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	e := &localEmulator{host: server.Listener.Addr().String(), transport: server.Client().Transport.(*http.Transport),
		key: "LOCALTEST", secret: "test-only-synthetic-owner"}
	defer e.transport.CloseIdleConnections()
	done := make(chan error, 1)
	go func() {
		done <- e.deleteRoutedWAFLog(t.Context(), "us-east-1", routedTestWAFConfig())
	}()
	select {
	case err := <-done:
		t.Fatalf("first mutation ended before owner read: %v", err)
	case <-entered:
	}
	err := e.createRoutedWAFLog(t.Context(), "us-east-1", routedTestWAFConfig())
	close(release)
	if first := <-done; first != nil || err == nil || calls.Load() != 1 {
		t.Fatal("overlapping requests were not isolated")
	}
}
