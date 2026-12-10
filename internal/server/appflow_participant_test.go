package server

import (
	"encoding/json"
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
		s.Close()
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
	done := make(chan []byte, 1)
	go func() {
		_, data := call(t, s, "POST", "/start-flow", `{"flowName":"participant-flow"}`, signed(issued.AccessToken))
		done <- data
	}()
	select {
	case data := <-done:
		if !strings.Contains(string(data), `"executionId"`) {
			t.Fatalf("start-flow: %s", data)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("StartFlow did not finish for a participant")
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
