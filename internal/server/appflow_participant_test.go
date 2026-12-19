package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// StartFlow reads the caller's policy while it holds the provider database.
// A participant with a real policy must get an answer, and the server must
// keep serving the administrator meanwhile.
func TestAppFlowStartFlowRunsForAParticipantWithoutStallingTheServer(t *testing.T) {
	token := strings.Repeat("a", 64)
	h, closeState, err := NewWithProviders(":memory:", ProviderConfig{CloudStorage: DefaultCloudStorageConfig()})
	if err != nil {
		t.Fatal(err)
	}
	access, err := NewAccess(h, token, false)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(access)
	t.Cleanup(func() {
		// A stalled request would keep Close waiting forever, so the test
		// would hang instead of failing; the wait is bounded.
		closed := make(chan struct{})
		go func() { s.CloseClientConnections(); s.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Error("the server did not stop within 5 s: a request is still stalled")
			return
		}
		if err := closeState(); err != nil {
			t.Error(err)
		}
	})
	admin := map[string]string{"X-Simulator-Token": token}
	status(t, s, "PUT", "/flow-in", "", 200, admin)
	status(t, s, "PUT", "/flow-out", "", 200, admin)
	status(t, s, "PUT", "/flow-in/in/a.json", `{"a":1}`, 200, admin)
	signed := func(token string) map[string]string {
		return map[string]string{"X-Simulator-Token": token, "Content-Type": "application/json",
			"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20260315/us-east-1/appflow/aws4_request, SignedHeaders=host, Signature=0"}
	}
	flow := `{"flowName":"participant-flow","triggerConfig":{"triggerType":"OnDemand"},
	"sourceFlowConfig":{"connectorType":"S3","sourceConnectorProperties":{"S3":{"bucketName":"flow-in","bucketPrefix":"in/","s3InputFormatConfig":{"s3InputFileType":"JSON"}}}},
	"destinationFlowConfigList":[{"connectorType":"S3","destinationConnectorProperties":{"S3":{"bucketName":"flow-out","bucketPrefix":"out/","s3OutputFormatConfig":{"fileType":"JSON"}}}}],
	"tasks":[{"taskType":"Map_all","sourceFields":[],"connectorOperator":{"S3":"NO_OP"}}]}`
	status(t, s, "POST", "/create-flow", flow, 200, signed(token))
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["appflow:*","s3:*"],"Resource":"*"}]}`
	status(t, s, "PUT", "/_simulator/v1/iam/principals/flow-user/policy", policy, 200, admin)
	var issued struct{ AccessToken string }
	if err := json.Unmarshal(status(t, s, "POST", "/_simulator/v1/access", `{"Principal":"flow-user"}`, 200, admin), &issued); err != nil || issued.AccessToken == "" {
		t.Fatal("no participant token", err)
	}
	// send runs one request on its own goroutine and never touches t, so a
	// request still stalled when the test fails cannot fail it again later.
	type answer struct {
		code int
		data []byte
		err  error
	}
	send := func(method, path, body string, headers map[string]string) <-chan answer {
		out := make(chan answer, 1)
		go func() {
			r, err := http.NewRequest(method, s.URL+path, strings.NewReader(body))
			if err != nil {
				out <- answer{err: err}
				return
			}
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			resp, err := s.Client().Do(r)
			if err != nil {
				out <- answer{err: err}
				return
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			out <- answer{resp.StatusCode, data, err}
		}()
		return out
	}
	started := send("POST", "/start-flow", `{"flowName":"participant-flow"}`, signed(issued.AccessToken))
	// The administrator is served while the participant's run is in flight.
	served := send("GET", "/flow-in/in/a.json", "", admin)
	deadline := time.After(20 * time.Second)
	for _, wait := range []struct {
		what string
		ch   <-chan answer
		want func(answer) bool
	}{
		{"StartFlow for a participant", started, func(a answer) bool { return a.code == 200 && strings.Contains(string(a.data), `"executionId"`) }},
		{"an administrator read during the run", served, func(a answer) bool { return a.code == 200 && string(a.data) == `{"a":1}` }},
	} {
		select {
		case a := <-wait.ch:
			if a.err != nil || !wait.want(a) {
				t.Fatalf("%s: %d %s %v", wait.what, a.code, a.data, a.err)
			}
		case <-deadline:
			t.Fatalf("%s did not finish within 20 s", wait.what)
		}
	}
	copied := status(t, s, "GET", "/flow-out/out/a.json", "", 200, admin)
	if string(copied) != `{"a":1}` {
		t.Fatalf("copied %q", copied)
	}
	records := status(t, s, "POST", "/describe-flow-execution-records", `{"flowName":"participant-flow"}`, 200, signed(issued.AccessToken))
	var parsed struct {
		FlowExecutions []struct{ StartedAt json.Number }
	}
	if err := json.Unmarshal(records, &parsed); err != nil || len(parsed.FlowExecutions) != 1 {
		t.Fatalf("records %s %v", records, err)
	}
	if _, err := parsed.FlowExecutions[0].StartedAt.Float64(); err != nil {
		t.Fatalf("startedAt is not epoch seconds: %s", records)
	}
}
