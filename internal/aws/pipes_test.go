package aws

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A pipe really moves messages: the filter drops one, the enrichment function
// changes the other and the target queue receives it. A batch larger than the
// event of one call is cut, so no message is lost to it. When the target is gone,
// the message stays in the source queue until its redrive policy moves it.
func TestPipesRelayQueueMessagesOrLeaveThemToTheDeadLetterQueue(t *testing.T) {
	db, functions, identities := lambdaState(t)
	queues, err := NewSQSStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	roles, err := NewIAMRoleStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	var gateway *Gateway
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "pipes" })
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: identities.DecisionContext, EventQueueSend: LocalEventQueueSend, Pipes: LocalPipes(func() *Gateway { return gateway })}, services)
	if err != nil {
		t.Fatal(err)
	}
	gateway = &Gateway{Store: db, Identities: identities, Lambdas: functions, Catalog: engine, CatalogOwns: engine.Owns}
	builder, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pipes:*","Resource":"*"}]}`))
	if err != nil || identities.Set("builder", builder) != nil {
		t.Fatal("builder identity", err)
	}
	call := func(principal string, status int, method, name, body string) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1/v1/pipes/"+name, strings.NewReader(body))
		for header, value := range map[string]string{"X-Simulator-Service": "pipes", "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": principal, "Content-Type": "application/json"} {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %s", method, name, status, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, q := range []SQSQueue{{Name: "dead", VisibilityTimeout: 30, RetentionSeconds: 345600}, {Name: "done", VisibilityTimeout: 30, RetentionSeconds: 345600},
		{Name: "orders", RetentionSeconds: 345600, Redrive: SQSRedrive{DeadLetterQueue: "dead", MaxReceiveCount: 2}}} {
		if _, err := queues.CreateQueue("us-east-1", q); err != nil {
			t.Fatal(err)
		}
	}
	function := LambdaFunction{Name: "price", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Handler: "app.handler", Timeout: 10,
		Code: elbZIP(t, "def handler(event, context):\n    return [{'id': item['id'], 'total': 42} for item in event]\n")}
	if err := functions.save(&function, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := roles.Create(t.Context(), "relay", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"pipes.amazonaws.com"}}]}`, "", 3600); err != nil {
		t.Fatal(err)
	}
	if err := roles.PutPolicy(t.Context(), "relay", "relay", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:*","lambda:InvokeFunction"],"Resource":"*"}]}`); err != nil {
		t.Fatal(err)
	}
	const sqs = "arn:aws:sqs:us-east-1:000000000000:"
	role := `"RoleArn":"arn:aws:iam::000000000000:role/relay"`
	definition := role + `,"Source":"` + sqs + `orders","Target":"` + sqs + `done"`
	call("builder", 403, "POST", "orders", `{`+definition+`}`)
	if refused := call(core.Administrator, 400, "POST", "orders", `{`+definition+`,"LogConfiguration":{"RoleArn":"arn:aws:iam::000000000000:role/relay","Level":"ERROR"}}`); !strings.Contains(refused, "LogConfiguration") {
		t.Fatal("log destination refused without its name", refused)
	}
	call(core.Administrator, 200, "POST", "orders", `{`+definition+`,"SourceParameters":{"FilterCriteria":{"Filters":[{"Pattern":"{\"body\":{\"status\":[\"PAID\"]}}"}]}},
		"Enrichment":"arn:aws:lambda:us-east-1:000000000000:function:price","EnrichmentParameters":{"InputTemplate":"{\"id\": <$.body.id>, \"note\": \"<$.body.note>\"}"}}`)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); engine.RunPipes(ctx) }()
	defer func() { stop(); <-done }()
	arrives := func(queue, body string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			messages, err := queues.Receive("us-east-1", SQSQueue{Name: queue}, 10, 30)
			if err != nil {
				t.Fatal(err)
			}
			if len(messages) > 0 {
				if waiting, held, err := queues.Counts("us-east-1", SQSQueue{Name: "orders"}); err != nil || waiting+held != 0 || len(messages) != 1 || messages[0].Body != body {
					t.Fatalf("%s holds %+v, orders %d %d %v", queue, messages, waiting, held, err)
				}
				return
			}
		}
		t.Fatalf("nothing arrived in %s: %s", queue, call(core.Administrator, 200, "GET", "orders", ""))
	}
	send := func(body string) {
		t.Helper()
		if _, err := queues.Send("us-east-1", SQSQueue{Name: "orders"}, body, nil, -1); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"status":"NEW","id":6}`)
	send(`{"status":"PAID","id":7}`)
	arrives("done", `{"id":7,"total":42}`)

	call(core.Administrator, 200, "POST", "orders/stop", "")
	for range 10 {
		send(`{"status":"PAID","id":9,"note":"` + strings.Repeat("x", 30<<10) + `"}`)
	}
	call(core.Administrator, 200, "POST", "orders/start", "")
	count := func(queue string) int {
		waiting, held, err := queues.Counts("us-east-1", SQSQueue{Name: queue})
		if err != nil {
			t.Fatal(err)
		}
		return int(waiting + held)
	}
	for deadline := time.Now().Add(20 * time.Second); count("orders") > 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	if done, dead := count("done"), count("dead"); done != 11 || dead != 0 {
		t.Fatalf("a batch over the limit: %d done, %d dead", done, dead)
	}

	call(core.Administrator, 200, "PUT", "orders", `{`+role+`,"Enrichment":"","Target":"`+sqs+`gone"}`)
	send(`{"status":"PAID","id":8}`)
	arrives("dead", `{"status":"PAID","id":8}`)
	var pipe struct{ CurrentState, StateReason string }
	if text := call(core.Administrator, 200, "GET", "orders", ""); json.Unmarshal([]byte(text), &pipe) != nil || pipe.CurrentState != "RUNNING" || !strings.Contains(pipe.StateReason, "NonExistentQueue") {
		t.Fatal("the failure is not visible on the pipe", text)
	}
}
