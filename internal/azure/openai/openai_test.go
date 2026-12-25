package openai

import (
	"context"
	"database/sql"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

const (
	version = "2025-09-01"
	path    = "POST /Acct/openai/deployments/Chat/chat/completions?api-version=2024-10-21"
	hello   = `{"messages":[{"role":"user","content":"hello"}]}`
)

// backend stands for the mapped local model. It keeps the requests.
type backend struct {
	asked  []inference.Request
	result inference.Result
	err    error
}

func (b *backend) generate(_ context.Context, _ http.ResponseWriter, r inference.Request) (inference.Result, error) {
	b.asked = append(b.asked, r)
	return b.result, b.err
}

func open(t *testing.T, model func(string) Generate) *datatest.Host {
	t.Helper()
	h := datatest.NewIn(t, ResourceType, func(db *sql.DB, cfg dataplane.Config, catalog *arm.Engine) (http.Handler, error) {
		return New(db, Config{Config: cfg, Catalog: catalog, Model: model})
	})
	h.Resource(version, "acct", map[string]any{"location": "eastus", "kind": "OpenAI", "sku": map[string]any{"name": "S0"}, "properties": map[string]any{}})
	deploy(t, h, "chat", "GPT-4.1-mini", 201)
	return h
}

func deploy(t *testing.T, h *datatest.Host, name, model string, status int) {
	t.Helper()
	w := h.Manage("PUT", datatest.Group+"/providers/"+ResourceType+"/acct/deployments/"+name+"?api-version="+version, map[string]any{"sku": map[string]any{"name": "Standard"},
		"properties": map[string]any{"model": map[string]any{"format": "OpenAI", "name": model, "version": "1"}}})
	datatest.Check(t, name, w, status)
}

func TestChatCompletions(t *testing.T) {
	b := &backend{result: inference.Result{Text: "hi <there>", Stop: inference.StopLength, InputTokens: 7, OutputTokens: 3}}
	h := open(t, func(key string) Generate {
		if key != "local.azure-openai.gpt-4.1-mini" {
			return nil
		}
		return b.generate
	})
	w := h.Want(path, `{"model":"chat","user":"u","n":1,"stream":false,"stop":null,"temperature":0.5,"top_p":1,"max_completion_tokens":20,"response_format":{"type":"text"},"messages":[
		{"role":"system","content":"one"},{"role":"system","content":[{"type":"text","text":"tw"},{"type":"text","text":"o"}]},
		{"role":"user","content":"a"},{"role":"assistant","content":"b","refusal":null,"annotations":[],"tool_calls":null},{"role":"user","content":"c"}]}`, 200,
		`"finish_reason":"length"`, `"logprobs":null`, `"content":"hi \u003cthere\u003e"`, `"created":1800000000`, `"id":"chatcmpl-`, `"model":"GPT-4.1-mini-1"`, `"object":"chat.completion"`, `"completion_tokens":3,"prompt_tokens":7,"total_tokens":10`)
	if w.Header().Get("X-Simulator-Inference") != "local-model" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers %v", w.Header())
	}
	half, one := 0.5, 1.0
	want := inference.Request{System: "one\n\ntwo", MaxTokens: 20, Temperature: &half, TopP: &one, Messages: []inference.Message{
		{Role: "user", Text: "a"}, {Role: "assistant", Text: "b"}, {Role: "user", Text: "c"}}}
	if len(b.asked) != 1 || !reflect.DeepEqual(b.asked[0], want) {
		t.Fatalf("asked %+v", b.asked)
	}
	h.Want(path, hello, 200)
	if b.asked[1].MaxTokens != defaultTokens || b.asked[1].Temperature != nil {
		t.Fatalf("defaults %+v", b.asked[1])
	}
	// What a client sees of each failure of the backend.
	for kind, status := range map[inference.Kind]int{inference.Unavailable: 503, inference.ModelMissing: 503, inference.Canceled: 503, inference.Timeout: 408,
		inference.Busy: 429, inference.TooLarge: 400, inference.BackendFailure: 500, inference.Unrepresentable: 500} {
		b.err = &inference.Error{Kind: kind, Message: "why"}
		if w := h.Want(path, hello, status, `"message":"why"`); (w.Header().Get("Retry-After") != "") != (status == 429) || w.Header().Get("X-Simulator-Inference") != "" {
			t.Fatalf("%d headers %v", kind, w.Header())
		}
	}
	// Nothing of a conversation is in the state file.
	var tables int
	if err := h.DB().QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE '%openai%'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("tables %d %v", tables, err)
	}
}

func TestRefusals(t *testing.T) {
	b := &backend{}
	h := open(t, func(string) Generate { return b.generate })
	h.Want(path, hello, 200)
	turn := func(message string) string { return `{"messages":[` + message + `]}` }
	with := func(member string) string { return strings.Replace(hello, "{", "{"+member+",", 1) }
	for body, part := range map[string]string{
		"": "JSON object", "[]": "JSON object", hello + "{}": "JSON object", with(`"secret-word":1`): "JSON object", with(`"n":1,"N":1`): "JSON object",
		`{}`: "messages must be a list", turn(""): "messages must be a list", `{"messages":{}}`: "messages must be a list",
		turn(strings.Repeat(`{"role":"user","content":"x"},`, maxMessages) + `{"role":"user","content":"x"}`): "messages must be a list",
		turn(`"x"`): "messages[0] must be an object", turn(`{"role":"user","content":"x","name":"n"}`): "besides role and content",
		turn(`{"role":"user","content":""}`): "content of messages[0]", turn(`{"role":"user"}`): "content of messages[0]", turn(`{"role":"user","content":[]}`): "content of messages[0]",
		turn(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}`):                                              "content of messages[0]",
		turn(`{"role":"user","content":[` + strings.Repeat(`{"type":"text","text":"x"},`, maxParts) + `{"type":"text","text":"x"}]}`): "content of messages[0]",
		turn(`{"role":"tool","content":"x"}`): "role of messages[0]", turn(`{"role":"system","content":"x"}`): "last message",
		turn(`{"role":"user","content":"x"},{"role":"assistant","content":"y"}`): "last message", turn(`{"role":"user","content":"x"},{"role":"system","content":"y"}`): "messages[1] is a system message",
		with(`"stream":true`): "member stream", with(`"n":2`): "member n", with(`"stop":"x"`): "member stop", with(`"seed":1`): "member seed", with(`"tools":[]`): "member tools",
		with(`"tool_choice":"none"`): "member tool_choice", with(`"functions":[]`): "member functions", with(`"function_call":"none"`): "member function_call",
		with(`"parallel_tool_calls":true`): "member parallel_tool_calls", with(`"data_sources":[]`): "member data_sources", with(`"stream_options":{}`): "member stream_options",
		with(`"logit_bias":{}`): "member logit_bias", with(`"logprobs":true`): "member logprobs", with(`"top_logprobs":1`): "member top_logprobs",
		with(`"presence_penalty":1`): "member presence_penalty", with(`"frequency_penalty":-1`): "member frequency_penalty", with(`"response_format":{"type":"json_object"}`): "member response_format",
		with(`"max_tokens":0`): "between 1 and", with(`"max_tokens":8193`): "between 1 and", with(`"max_tokens":1,"max_completion_tokens":1`): "not both",
		with(`"temperature":2.1`): "temperature must", with(`"temperature":-1`): "temperature must", with(`"top_p":1.1`): "top_p must", with(`"user":"` + strings.Repeat("u", maxUser+1) + `"`): "member user",
	} {
		if w := h.Want(path, body, 400, part); strings.Contains(w.Body.String(), "secret-word") {
			t.Fatalf("the error quotes the request: %s", w.Body)
		}
	}
	h.Want(path, with(`"user":"`+strings.Repeat("u", maxBody)+`"`), 413, "1 MiB")
	h.Want("GET"+strings.TrimPrefix(path, "POST"), "", 405)
	h.Want(strings.Replace(path, "chat/completions", "embeddings", 1), hello, 501, "no embeddings")
	h.Want("POST /acct/openai/v1/chat/completions", hello, 501)
	h.Want("POST /acct/openai/"+strings.Repeat("x", maxURL), hello, 414)
	h.Want(strings.Replace(path, "2024-10-21", "2024-06-01", 1), hello, 400, "api-version=2024-10-21")
	h.Want(path+"&x=1", hello, 400)
	h.Want(strings.Replace(path, "/Acct/", "/other/", 1), hello, 404, "account does not exist")
	h.Want(strings.Replace(path, "/Chat/", "/other/", 1), hello, 404, "DeploymentNotFound")
	h.Want(strings.Replace(path, "/Chat/", "/chat%2F..%2Fchat/", 1), hello, 404, "DeploymentNotFound")
	datatest.Check(t, "key", h.Call(path, hello, "api-key: real-key"), 401, "Do not send a real key")
	for subject, status := range map[string]int{"": 401, "intruder": 403} {
		h.Subject = subject
		h.Want(path, hello, status)
	}
	h.Subject = "owner"
	if len(b.asked) != 1 {
		t.Fatalf("a refused request reached the model: %+v", b.asked[1:])
	}

	h.Restart()
	h.Want(path, hello, 200)
	h.Resource(version, "acct", map[string]any{"location": "eastus", "kind": "OpenAI", "sku": map[string]any{"name": "S0"}, "properties": map[string]any{"publicNetworkAccess": "Disabled"}})
	h.Want(path, hello, 403)
	h.Delete(version, "acct")
	h.Resource(version, "acct", map[string]any{"location": "eastus", "kind": "OpenAI", "sku": map[string]any{"name": "S0"}, "properties": map[string]any{}})
	h.Want(path, hello, 404, "DeploymentNotFound")
}

func TestWithoutModel(t *testing.T) {
	open(t, nil).Want(path, hello, 503, "No model runs")
	h := open(t, func(string) Generate { return nil })
	h.Want(path, hello, 503, "mapped no local model", "local.azure-openai.gpt-4.1-mini=")
	for _, change := range []func(sku, properties, model map[string]any){
		func(_, _, model map[string]any) { model["format"] = "Meta" },
		func(_, _, model map[string]any) { model["name"] = "a.b.c" },
		func(_, _, model map[string]any) { model["source"] = "x" },
		func(sku, _, _ map[string]any) { sku["name"] = "ProvisionedManaged" },
		func(sku, _, _ map[string]any) { sku["capacity"] = 0 },
		func(_, properties, _ map[string]any) { properties["raiPolicyName"] = "x" },
	} {
		sku, model := map[string]any{"name": "Standard"}, map[string]any{"format": "OpenAI", "name": "gpt-4o"}
		properties := map[string]any{"model": model}
		change(sku, properties, model)
		w := h.Manage("PUT", datatest.Group+"/providers/"+ResourceType+"/acct/deployments/bad?api-version="+version, map[string]any{"sku": sku, "properties": properties})
		datatest.Check(t, "deployment", w, 400, "InvalidRequestContent")
	}
	for member, value := range map[string]any{"kind": "SpeechServices", "sku": map[string]any{"name": "F0"}, "properties": map[string]any{"customSubDomainName": "other"}} {
		body := map[string]any{"location": "eastus", "kind": "OpenAI", "sku": map[string]any{"name": "S0"}, "properties": map[string]any{}}
		body[member] = value
		datatest.Check(t, member, h.Manage("PUT", datatest.Group+"/providers/"+ResourceType+"/bad?api-version="+version, body), 400, "InvalidRequestContent")
	}
}
