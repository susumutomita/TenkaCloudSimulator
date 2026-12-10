package aws

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// An event matched by a rule really lands in the native SQS queue, and a
// delivery to a queue that does not exist is recorded as failed.
func TestEventBridgeDeliversIntoTheNativeSQSQueue(t *testing.T) {
	state, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	db := state.Database()
	queues, err := NewSQSStore(db)
	if err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(state)
	cfg := catalog.Config{DefaultPrincipal: core.Administrator, Account: "000000000000", Regions: Regions, Authorize: identities.DecisionContext,
		AuthorizeSnapshot: identities.DecisionSnapshot, EventQueueSend: LocalEventQueueSend}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "events" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(db, cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	rpc := func(op string, input map[string]any) map[string]any {
		t.Helper()
		data, _ := json.Marshal(input)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", "AWSEvents."+op)
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/events/aws4_request, SignedHeaders=host, Signature=0")
		req.Header.Set("X-Simulator-Principal", core.Administrator)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		var out map[string]any
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &out) != nil {
			t.Fatalf("%s returned %d %s", op, response.Code, response.Body.String())
		}
		return out
	}
	if _, err := queues.CreateQueue("us-east-1", SQSQueue{Name: "orders", VisibilityTimeout: 30, RetentionSeconds: 345600}); err != nil {
		t.Fatal(err)
	}
	rpc("CreateEventBus", map[string]any{"Name": "shop"})
	rpc("PutRule", map[string]any{"Name": "paid", "EventBusName": "shop", "EventPattern": `{"source":["shop"],"detail":{"status":["PAID"]}}`})
	rpc("PutTargets", map[string]any{"Rule": "paid", "EventBusName": "shop", "Targets": []any{
		map[string]any{"Id": "queue", "Arn": "arn:aws:sqs:us-east-1:000000000000:orders", "InputPath": "$.detail"},
		map[string]any{"Id": "ghost", "Arn": "arn:aws:sqs:us-east-1:000000000000:ghost"},
	}})
	put := rpc("PutEvents", map[string]any{"Entries": []any{
		map[string]any{"EventBusName": "shop", "Source": "shop", "DetailType": "Order", "Detail": `{"status":"PAID","id":7}`},
		map[string]any{"EventBusName": "shop", "Source": "shop", "DetailType": "Order", "Detail": `{"status":"NEW"}`},
	}})
	if put["FailedEntryCount"] != float64(0) {
		t.Fatalf("PutEvents %v", put)
	}
	messages, err := queues.Receive("us-east-1", SQSQueue{Name: "orders"}, 10, 30)
	if err != nil || len(messages) != 1 || messages[0].Body != `{"id":7,"status":"PAID"}` {
		t.Fatalf("queue holds %+v %v", messages, err)
	}
	deliveries, err := engine.EventDeliveries(t.Context(), "us-east-1")
	if err != nil || len(deliveries) != 2 {
		t.Fatalf("deliveries %+v %v", deliveries, err)
	}
	for _, d := range deliveries {
		switch d.TargetID {
		case "queue":
			if d.Status != "DELIVERED" || !strings.Contains(d.Detail, messages[0].ID) {
				t.Fatalf("queue delivery %+v", d)
			}
		case "ghost":
			if d.Status != "FAILED" || !strings.Contains(d.Detail, "NonExistentQueue") {
				t.Fatalf("ghost delivery %+v", d)
			}
		}
	}
}
