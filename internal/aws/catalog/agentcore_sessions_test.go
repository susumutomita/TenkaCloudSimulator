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
			if string(run.Payload) == `"raise"` {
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
	created := h.call("PUT", "/runtimes/", input)
	expect(t, created, 202, "")
	id := str(created.body["agentRuntimeId"])
	h.settle()

	// A package that is missing does not fail the request, as before agents
	// ran; the endpoint says so until an invocation has read the package.
	reason := func(id string) string {
		return str(h.call("GET", agcPath(id, "runtime-endpoints/DEFAULT/"), nil).body["failureReason"])
	}
	expect(t, post(id, "invocations", `{}`), 424, "RuntimeClientError")
	if !strings.Contains(reason(id), "No package.") {
		t.Fatalf("failureReason %q", reason(id))
	}
	object = "one"
	want := func(code string) {
		t.Helper()
		if r := post(id, "invocations", `{"prompt":"private text"}`); r.status != 200 || r.raw != `{"code":"main.py:`+code+`","session":"`+session+`"}` ||
			r.header.Get("Content-Type") != "application/json" || r.header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id") != session {
			t.Fatalf("want code %s: %d %s", code, r.status, r.raw)
		}
	}
	want("one")
	if reason(id) != "" {
		t.Fatalf("failureReason after the code was read: %q", reason(id))
	}
	// A version keeps the code it was made with, and a session keeps its version
	// until it has been idle for 15 minutes.
	object = "two"
	want("one")
	delete(input, "agentRuntimeName")
	expect(t, h.call("PUT", agcPath(id), input), 202, "")
	h.settle()
	want("one")
	h.now = h.now.Add(agcIdleDefault * 1e9)
	want("two")

	// The agent's own error text reaches the caller.
	raised := post(id, "invocations", `"raise"`)
	expect(t, raised, 424, "RuntimeClientError")
	if !strings.Contains(raised.raw, "ValueError: private text") {
		t.Fatalf("the caller does not see the agent's error: %s", raised.raw)
	}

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
	if reason(container) == "" || reason(container) != refused.body["message"] {
		t.Fatalf("endpoint of a container: %q, invocation: %v", reason(container), refused.body)
	}
	if bad := post(id, "invocations?qualifier=1", `{}`); bad.status != 400 || bad.body["reason"] != "FieldValidationFailed" {
		t.Fatalf("a version as qualifier: %d %s", bad.status, bad.raw)
	}

	// A run longer than the listener's own limits still answers, with the event
	// history on, which holds no text of a request, an answer or an agent.
	if err := initCloudTrailEvents(h.db); err != nil {
		t.Fatal(err)
	}
	h.engine.cloudTrailEvents = true
	during = func(context.Context) { time.Sleep(150 * time.Millisecond) }
	server := httptest.NewUnstartedServer(h.engine)
	server.Config.ReadTimeout, server.Config.WriteTimeout = 50*time.Millisecond, 50*time.Millisecond
	server.Start()
	defer server.Close()
	for body, status := range map[string]int{`{"prompt":"private text"}`: 200, `"raise"`: 424} {
		req, _ := http.NewRequest("POST", server.URL+"/runtimes/"+url.PathEscape("arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/"+id)+"/invocations", strings.NewReader(body))
		sign(req, "bedrock-agentcore", "us-east-1")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if r.StatusCode != status {
			t.Fatalf("long run: %d, want %d", r.StatusCode, status)
		}
	}
	var events, private int
	if err := h.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE record LIKE '%private text%') FROM aws_cloudtrail_events").Scan(&events, &private); err != nil || events != 2 || private != 0 {
		t.Fatalf("event history: %d events, %d with private text, %v", events, private, err)
	}

	h.policy.deny["bedrock-agentcore:InvokeAgentRuntime"] = true
	expect(t, post(id, "invocations", `{}`), 403, "AccessDeniedException")
	expect(t, post(id, "stopruntimesession", `{}`), 404, "ResourceNotFoundException")
}
