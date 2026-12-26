package aws

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

const claudeTestModel = "claude-sonnet-4-6"

func newClaudeInferenceHarness(t *testing.T, backend inference.Backend, timeout time.Duration) claudeHarness {
	h := newClaudeHarness(t)
	runtime, err := NewBedrockRuntime(BedrockRuntimeConfig{Backend: backend, ClaudeModels: map[string]string{claudeTestModel: "local-a"}, Timeout: timeout, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	h.gateway.BedrockRuntime = runtime
	return h
}

func claudePrompt(members string) string {
	return `{"model":"` + claudeTestModel + `","max_tokens":9,"messages":[{"role":"user","content":"synthetic-claude-prompt"}]` + members + `}`
}

func TestClaudePlatformAnswersWithTheMappedLocalModel(t *testing.T) {
	backend := &recordingBackend{result: inference.Result{Text: "synthetic-claude-reply", Stop: inference.StopLength, InputTokens: 3, OutputTokens: 9}}
	h := newClaudeInferenceHarness(t, backend, time.Second)
	out := h.send(200, core.Administrator, "POST", "/v1/messages", claudePrompt(`,"system":"short","stream":false`))
	content := out["content"].([]any)[0].(map[string]any)
	if out["model"] != claudeTestModel || out["stop_reason"] != "max_tokens" || content["text"] != "synthetic-claude-reply" || out["usage"].(map[string]any)["input_tokens"] != 3.0 {
		t.Fatalf("message: %v", out)
	}
	if calls := backend.calls(); len(calls) != 1 || calls[0].Model != "local-a" || calls[0].System != "short" || calls[0].MaxTokens != 9 || calls[0].Messages[0].Text != "synthetic-claude-prompt" {
		t.Fatalf("backend: %+v", backend.calls())
	}
	model := h.send(200, core.Administrator, "GET", "/v1/models", "")["data"].([]any)[0].(map[string]any)
	if model["id"] != claudeTestModel || !strings.Contains(model["display_name"].(string), "not Claude") {
		t.Fatalf("model: %v", model)
	}
	h.send(200, core.Administrator, "GET", "/v1/models/"+claudeTestModel, "")
	h.send(404, core.Administrator, "GET", "/v1/models/claude-opus-4-6", "")

	// The other API of the same runtime has no mapping, so it stays disabled.
	w, r := httptest.NewRecorder(), httptest.NewRequest("POST", bedrockTestPath+"invoke", strings.NewReader("{}"))
	r.Header.Set("X-Simulator-Service", "bedrock-runtime")
	if h.gateway.ServeHTTP(w, r); w.Code != 501 {
		t.Fatalf("Bedrock Runtime: %d %s", w.Code, w.Body)
	}
	h.send(200, core.Administrator, "POST", "/v1/messages", claudePrompt(`,"temperature":0.5`), "Anthropic-Version", claudeVersions[1])
	if n := len(backend.calls()); n != 2 {
		t.Fatalf("%d backend calls", n)
	}
	files, err := filepath.Glob(h.database + "*")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, name := range files {
		if data, err := os.ReadFile(name); err != nil || bytes.Contains(data, []byte("synthetic-claude-")) {
			t.Fatalf("%s holds a prompt or an answer: %v", name, err)
		}
	}
}

func TestClaudePlatformInferenceRefusals(t *testing.T) {
	backend := &recordingBackend{}
	h := newClaudeInferenceHarness(t, backend, time.Second)
	h.allow("reader", `{"Effect":"Allow","Action":["aws-external-anthropic:Get*","aws-external-anthropic:List*"],"Resource":"*"}`)
	h.send(200, "reader", "GET", "/v1/models", "")
	h.send(403, "reader", "POST", "/v1/messages", "not JSON")
	h.send(403, "nobody", "GET", "/v1/models", "")
	h.send(403, "nobody", "GET", "/v1/models/"+claudeTestModel, "")
	h.send(404, core.Administrator, "POST", "/v1/messages", strings.Replace(claudePrompt(""), claudeTestModel, "claude-opus-4-6", 1))
	h.send(501, core.Administrator, "POST", "/v1/messages/count_tokens", claudePrompt(""))
	for _, members := range []string{`,"stream":true`, `,"stream":null`, `,"temperature":0.5`, `,"tools":[]`, `,"thinking":{"type":"adaptive"}`, `,"metadata":{}`, `,"max_tokens":1`, `} {`} {
		h.send(400, core.Administrator, "POST", "/v1/messages", claudePrompt(members))
	}
	h.send(400, core.Administrator, "POST", "/v1/messages", `{"model":"`+claudeTestModel+`","max_tokens":9,"messages":[{"role":"user","content":[{"type":"image"}]}]}`)
	h.send(413, core.Administrator, "POST", "/v1/messages", claudePrompt(strings.Repeat(" ", BedrockRuntimeRequestBytes)))
	if n := len(backend.calls()); n != 0 {
		t.Fatalf("%d refused requests reached the backend", n)
	}
	if _, err := NewBedrockRuntime(BedrockRuntimeConfig{Backend: backend, ClaudeModels: map[string]string{bedrockTestModel: "local-a"}, Timeout: time.Second, Concurrency: 1}); err == nil {
		t.Fatal("a Bedrock model ID was accepted as a Claude model ID")
	}
	h.gateway.BedrockRuntime = nil
	h.send(501, core.Administrator, "POST", "/v1/messages", claudePrompt(""))
	if models := h.send(200, core.Administrator, "GET", "/v1/models", "")["data"].([]any); len(models) != 0 {
		t.Fatalf("models without inference: %v", models)
	}
}

func TestClaudePlatformInferenceFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   inference.Kind
		final  bool
	}{
		{529, inference.Busy, false}, {404, inference.ModelMissing, false}, {413, inference.TooLarge, false}, {500, inference.Unavailable, false},
		{504, inference.Timeout, true}, {500, inference.Unrepresentable, true},
	} {
		h := newClaudeInferenceHarness(t, &recordingBackend{err: &inference.Error{Kind: tc.kind, Message: "synthetic failure"}}, time.Second)
		w := h.call(core.Administrator, "POST", "/v1/messages", claudePrompt(""))
		if w.Code != tc.status || (w.Header().Get("X-Should-Retry") == "false") != tc.final || w.Header().Get("X-Simulator-Inference") != "" {
			t.Fatalf("%v: %d %v", tc.kind, w.Code, w.Header())
		}
	}
	// Bedrock Runtime and Claude Platform on AWS share the only slot.
	backend := &recordingBackend{started: make(chan struct{}, 1), release: make(chan struct{})}
	h := newClaudeInferenceHarness(t, backend, time.Second)
	done := make(chan error)
	go func() {
		_, err := h.gateway.BedrockRuntime.generate(context.Background(), httptest.NewRecorder(), inference.Request{Model: "local-b", MaxTokens: 1})
		done <- err
	}()
	<-backend.started
	h.send(529, core.Administrator, "POST", "/v1/messages", claudePrompt(""))
	if err := <-done; inference.KindOf(err) != inference.Timeout {
		t.Fatal(err)
	}
	h.send(504, core.Administrator, "POST", "/v1/messages", claudePrompt(""))
	h.gateway.BedrockRuntime.Close()
	h.send(500, core.Administrator, "POST", "/v1/messages", claudePrompt(""))
}
