package catalog

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A runtime with a Python ZIP package answers invocations in sessions that pin
// their version, go idle and can be stopped; what cannot run says why.
func TestAgentCoreSessionsRunTheStoredCode(t *testing.T) {
	h := agcHarness{newHarness(t, bedrockAgentCore, bedrockAgentCoreData)}
	object, during := "", func(context.Context) {}
	h.engine.cfg.AgentCore = &AgentCoreRunner{
		Role: func(context.Context, *sql.Tx, string) error { return nil },
		Code: func(_ context.Context, _ *sql.Tx, req AgentCoreCode) ([]byte, error) {
			if object == "" || req != (AgentCoreCode{"us-east-1", agcRole, "agent-code", "agent.zip", ""}) {
				return nil, &AgentCoreRefusal{"No package."}
			}
			return []byte(object), nil
		},
		Bundle: func(code []byte, entry string) ([]byte, error) { return []byte(entry + ":" + string(code)), nil },
		Ready:  func(context.Context) error { return nil },
		Run: func(ctx context.Context, run AgentCoreRun) (AgentCoreAnswer, error) {
			during(ctx)
			if strings.Contains(string(run.Payload), "raise") {
				return AgentCoreAnswer{Raised: "ValueError: private text"}, ctx.Err()
			}
			body := `{"code":"` + string(run.Bundle) + `","session":"` + run.Session + `"}`
			return AgentCoreAnswer{Body: &body}, ctx.Err()
		},
	}
	session := strings.Repeat("s", 33)
	post := func(id, action, body string) reply {
		req := httptest.NewRequest("POST", "/runtimes/"+url.PathEscape("arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/"+id)+"/"+action, strings.NewReader(body))
		req.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id", session)
		sign(req, "bedrock-agentcore", "us-east-1")
		return h.do(req)
	}
	input := agcRuntimeInput("agent")
	input["agentRuntimeArtifact"] = map[string]any{"codeConfiguration": map[string]any{"runtime": "PYTHON_3_12", "entryPoint": []any{"main.py"},
		"code": map[string]any{"s3": map[string]any{"bucket": "agent-code", "prefix": "agent.zip"}}}}
	id := ""
	deploy := func(method, path, status, live, reason string) {
		t.Helper()
		sent := h.call(method, path, input)
		expect(t, sent, 202, "")
		h.settle()
		id = str(sent.body["agentRuntimeId"])
		version, endpoint := h.call("GET", agcPath(id), nil).body, h.call("GET", agcPath(id, "runtime-endpoints/DEFAULT/"), nil).body
		if version["status"] != status || endpoint["status"] != status || str(endpoint["liveVersion"]) != live || str(endpoint["failureReason"]) != reason {
			t.Fatalf("want %s, live version %q, %q: %v %v", status, live, reason, version, endpoint)
		}
	}
	want := func(code string) {
		t.Helper()
		if r := post(id, "invocations", `{"prompt":"private text"}`); r.status != 200 || r.raw != `{"code":"main.py:`+code+`","session":"`+session+`"}` ||
			r.header.Get("Content-Type") != "application/json" || r.header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id") != session {
			t.Fatalf("want code %s: %d %s", code, r.status, r.raw)
		}
	}
	// A deployment without its package is accepted and fails. A later upload does
	// not repair the version; an update does.
	deploy("PUT", "/runtimes/", "CREATE_FAILED", "", "No package.")
	delete(input, "agentRuntimeName")
	object = "one"
	if r := post(id, "invocations", `{}`); r.status != 424 || !strings.Contains(r.raw, "No package.") {
		t.Fatalf("invocation of a failed runtime: %d %s", r.status, r.raw)
	}
	deploy("PUT", agcPath(id), "READY", "2", "")
	// A failed update leaves the last healthy version in service.
	object = ""
	deploy("PUT", agcPath(id), "UPDATE_FAILED", "2", "No package.")
	object = "two"
	want("one")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 409, "ConflictException")
	// A version made before the simulator ran agents has no code row: it is READY
	// and reads its package at its first invocation.
	inject(t, h.db, "DELETE FROM aws_agentcore_code WHERE version=2")
	want("two")
	// A session keeps its version until it has been idle for 15 minutes.
	object = "three"
	deploy("PUT", agcPath(id), "READY", "4", "")
	want("two")
	h.now = h.now.Add(agcIdleDefault * 1e9)
	want("three")

	// A stop ends the running request and the session.
	during = func(ctx context.Context) {
		during = func(context.Context) {}
		expect(t, post(id, "stopruntimesession", `{}`), 200, "")
		if ctx.Err() == nil {
			t.Error("the running request was not stopped")
		}
	}
	expect(t, post(id, "invocations", `{}`), 424, "RuntimeClientError")
	expect(t, post(id, "stopruntimesession", `{}`), 404, "ResourceNotFoundException")

	// A container never runs, and its READY endpoint says so.
	container := h.readyRuntime("container")
	refused := post(container, "invocations", `{}`)
	expect(t, refused, 424, "RuntimeClientError")
	if e := h.call("GET", agcPath(container, "runtime-endpoints/DEFAULT/"), nil).body; e["status"] != "READY" || e["failureReason"] != refused.body["message"] {
		t.Fatalf("endpoint of a container: %v, invocation: %v", e, refused.body)
	}
	if bad := post(id, "invocations?qualifier=1", `{}`); bad.status != 400 || bad.body["reason"] != "FieldValidationFailed" {
		t.Fatalf("a version as qualifier: %d %s", bad.status, bad.raw)
	}

	// A run longer than the listener's own limits still answers. The agent's own
	// error text reaches the caller, and no text of the request or the agent
	// reaches the event history.
	if err := initCloudTrailEvents(h.db); err != nil {
		t.Fatal(err)
	}
	h.engine.cloudTrailEvents = true
	during = func(context.Context) { time.Sleep(150 * time.Millisecond) }
	server := httptest.NewUnstartedServer(h.engine)
	server.Config.ReadTimeout, server.Config.WriteTimeout = 50*time.Millisecond, 50*time.Millisecond
	server.Start()
	defer server.Close()
	req, _ := http.NewRequest("POST", server.URL+"/runtimes/"+url.PathEscape("arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/"+id)+"/invocations", strings.NewReader(`{"raise":"private text"}`))
	sign(req, "bedrock-agentcore", "us-east-1")
	raised, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer raised.Body.Close()
	if text, err := io.ReadAll(raised.Body); err != nil || raised.StatusCode != 424 || !strings.Contains(string(text), "ValueError: private text") {
		t.Fatalf("long run: %d %s %v", raised.StatusCode, text, err)
	}
	var events, private int
	if err := h.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE record LIKE '%private text%') FROM aws_cloudtrail_events").Scan(&events, &private); err != nil || events != 1 || private != 0 {
		t.Fatalf("event history: %d events, %d with private text, %v", events, private, err)
	}
	during = func(context.Context) {}

	h.policy.deny["bedrock-agentcore:InvokeAgentRuntime"] = true
	expect(t, post(id, "invocations", `{}`), 403, "AccessDeniedException")
	expect(t, post(id, "stopruntimesession", `{}`), 404, "ResourceNotFoundException")

	object = ""
	deploy("PUT", agcPath(id), "UPDATE_FAILED", "4", "No package.")
	expect(t, h.call("DELETE", agcPath(id), nil), 202, "")
}
