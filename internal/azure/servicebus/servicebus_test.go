package servicebus

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const management = "2026-01-01"

type object = map[string]any

type host struct {
	*datatest.Host
	t   *testing.T
	bus *Handler
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{t: t}
	h.Host = datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) {
		var err error
		h.bus, err = New(db, cfg, "/base", nil)
		return h.bus, err
	})
	h.Resource(management, "bus-one", object{"location": "eastus", "sku": object{"name": "Standard"}})
	return h
}

// add creates a queue, topic, subscription or rule in the namespace.
func (h *host) add(path string, properties object) {
	h.t.Helper()
	h.Resource(management, "bus-one/"+path, object{"properties": properties})
}

func (h *host) send(entity, body string, headers ...string) {
	h.t.Helper()
	datatest.Check(h.t, "send "+body, h.Call("POST /bus-one/"+entity+"/messages", body, headers...), 201)
}

// received is a message as its receiver sees it.
type received struct {
	body, path string
	broker     object
	header     http.Header
}

func read(t *testing.T, w *httptest.ResponseRecorder) received {
	t.Helper()
	r := received{body: w.Body.String(), header: http.Header{}, path: strings.TrimPrefix(w.Header().Get("Location"), "http://example.com/base")}
	if len(w.Header()["BrokerProperties"]) != 1 || json.Unmarshal([]byte(w.Header()["BrokerProperties"][0]), &r.broker) != nil {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	for name, values := range w.Header() {
		r.header.Set(name, values[0])
	}
	return r
}

// lock receives a message in peek-lock mode, and pop in receive-and-delete
// mode. Both fail the test when there is none.
func (h *host) lock(entity string) received {
	h.t.Helper()
	return read(h.t, h.Want("POST /bus-one/"+entity+"/messages/head?timeout=0", "", 201))
}

func (h *host) pop(entity string) received {
	h.t.Helper()
	return read(h.t, h.Want("DELETE /bus-one/"+entity+"/messages/head?timeout=0", "", 200))
}

func (h *host) none(entity string) {
	h.t.Helper()
	h.Want("DELETE /bus-one/"+entity+"/messages/head?timeout=0", "", 204)
}

func (h *host) pass(d time.Duration) { h.Now = h.Now.Add(d) }

// The properties of a message come back with their types, and headers that
// HTTP or the simulator uses do not become properties.
func TestMessageProperties(t *testing.T) {
	h := newHost(t)
	h.add("queues/Orders", object{})
	h.send("orders", "<b>1</b>", "Content-Type: text/html", `BrokerProperties: {"Label":"M1","MessageId":"m-1","CorrelationId":"c","SessionId":"s","PartitionKey":"s","ReplyTo":"r","ReplyToSessionId":"rs","To":"あ","TimeToLive":90,"State":"Active","SequenceNumber":77,"Unknown":1,"ScheduledEnqueueTimeUtc":null}`,
		`Customer: "12345,ABC \u3042 <\"x\">"`, "Price: 299.0", "Count: 7", "Rush: true", `Due: "Fri, 04 Mar 2011 08:49:37 GMT"`, "Gone: null", "X-Simulator-Token: secret", "Cookie: session", "Expect: 100-continue")
	got := h.pop("ORDERS")
	if got.body != "<b>1</b>" || got.header.Get("Content-Type") != "text/html" || got.header.Get("Content-Disposition") != "attachment" || !strings.Contains(got.header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("%v", got)
	}
	want := object{"Label": "M1", "MessageId": "m-1", "CorrelationId": "c", "SessionId": "s", "PartitionKey": "s", "ReplyTo": "r", "ReplyToSessionId": "rs", "To": "あ", "TimeToLive": 90.0,
		"DeliveryCount": 1.0, "EnqueuedSequenceNumber": 0.0, "EnqueuedTimeUtc": "Fri, 15 Jan 2027 08:00:00 GMT", "SequenceNumber": 1.0, "State": "Active"}
	if fmt.Sprint(got.broker) != fmt.Sprint(want) {
		t.Errorf("%v\n%v", got.broker, want)
	}
	for name, value := range map[string]string{"Customer": `"12345,ABC \u3042 <\"x\">"`, "Price": "299.0", "Count": "7", "Rush": "true", "Due": `"Fri, 04 Mar 2011 08:49:37 GMT"`} {
		if got.header.Get(name) != value {
			t.Errorf("%s: %q", name, got.header[name])
		}
	}
	for _, name := range []string{"Gone", "X-Simulator-Token", "Cookie", "Expect"} {
		if got.header.Get(name) != "" {
			t.Errorf("%s is a property", name)
		}
	}
	h.none("orders")
	h.send("orders", "")
	if got = h.pop("orders"); len(fmt.Sprint(got.broker["MessageId"])) != 32 || got.broker["TimeToLive"] != nil {
		t.Fatalf("%v", got.broker)
	}

	h.send("orders", `[{"Body":"a","BrokerProperties":{"Label":"M1","TimeToLiveTimeSpan":"0.00:00:40"}},{"Body":"/wA=","IsBodyBase64":true,"UserProperties":{"Priority":"Low","big-Number":9007199254740993,"none":null}}]`,
		"Content-Type: "+batchType, "Ignored: value")
	first, second := h.pop("orders"), h.pop("orders")
	if first.body != "a" || first.broker["TimeToLive"] != 40.0 || first.header.Get("Ignored") != "" || second.body != "\xff\x00" || second.header.Get("Priority") != `"Low"` || second.header.Get("big-Number") != "9007199254740993" {
		t.Fatalf("%v %v", first, second)
	}
}

// A locked message is hidden until its lock ends; after the last delivery it
// goes to the dead-letter queue with the reason.
func TestPeekLock(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{"lockDuration": "PT30S", "maxDeliveryCount": 3})
	h.send("q", "one")
	h.send("q", "two")
	first := h.lock("q")
	if first.body != "one" || first.path != "/bus-one/q/messages/1/"+first.broker["LockToken"].(string) || first.broker["LockedUntilUtc"] != "Fri, 15 Jan 2027 08:00:30 GMT" {
		t.Fatalf("%v", first)
	}
	if second := h.lock("q"); second.body != "two" {
		t.Fatal(second)
	} else {
		h.none("q")
		h.Want("DELETE "+strings.Replace(second.path, "/2/", "/1/", 1), "", 404)
		h.Want("DELETE "+second.path, "", 200)
		h.Want("DELETE "+second.path, "", 404, "<Code>404</Code>", "lock token")
	}
	h.pass(20 * time.Second)
	h.Want("POST "+first.path, "", 200) // renews
	h.pass(29 * time.Second)
	h.none("q")
	h.pass(time.Second)
	h.Want("DELETE "+first.path, "", 404)
	again := h.lock("q")
	if again.body != "one" || again.broker["DeliveryCount"] != 2.0 || again.path == first.path {
		t.Fatalf("%v", again)
	}
	h.Want("DELETE "+first.path, "", 404) // the lock of an earlier delivery
	h.Want("PUT "+again.path, "", 200)
	h.Want("PUT "+h.lock("q").path, "", 200)
	h.none("q")
	dead := h.lock("q/$DeadLetterQueue")
	if dead.body != "one" || dead.header.Get("DeadLetterReason") != `"MaxDeliveryCountExceeded"` || dead.header.Get("DeadLetterErrorDescription") == "" || !strings.HasPrefix(dead.path, "/bus-one/q/$deadletterqueue/messages/") {
		t.Fatalf("%v", dead)
	}
	h.Want("DELETE "+strings.Replace(dead.path, "/$deadletterqueue", "", 1), "", 404)
	h.pass(time.Minute)
	h.Restart()
	h.Want("DELETE "+h.lock("q/$deadletterqueue").path, "", 200)
	h.none("q/$deadletterqueue")
}

func TestExpiryAndSchedule(t *testing.T) {
	h := newHost(t)
	h.add("queues/drop", object{"defaultMessageTimeToLive": "PT1M"})
	h.add("queues/keep", object{"deadLetteringOnMessageExpiration": true, "lockDuration": "PT2M"})
	h.send("drop", "short", `BrokerProperties: {"TimeToLive":10}`)
	h.send("drop", "long", `BrokerProperties: {"TimeToLive":1000}`)
	h.send("keep", "locked", `BrokerProperties: {"TimeToLive":10}`)
	h.send("keep", "waits", `BrokerProperties: {"TimeToLive":10}`)
	locked := h.lock("keep")
	h.pass(10 * time.Second)
	if got := h.lock("drop"); got.body != "long" || got.broker["TimeToLive"] != 60.0 {
		t.Fatalf("%v", got)
	}
	// A message does not expire under a lock.
	h.none("keep")
	h.Want("DELETE "+locked.path, "", 200)
	if got := h.pop("keep/$deadletterqueue"); got.body != "waits" || got.header.Get("DeadLetterReason") != `"TTLExpiredException"` {
		t.Fatalf("%v", got)
	}
	h.none("keep/$deadletterqueue")
	h.pass(time.Minute)
	h.none("drop")
	h.none("drop/$deadletterqueue")

	at := h.Now.Add(time.Minute)
	h.send("drop", "later", `BrokerProperties: {"TimeToLive":30,"ScheduledEnqueueTimeUtc":"`+at.Format(http.TimeFormat)+`"}`)
	h.send("drop", "sooner", `BrokerProperties: {"ScheduledEnqueueTimeUtc":"`+at.Add(-time.Second).Format(http.TimeFormat)+`"}`)
	h.send("drop", "now")
	if got := h.pop("drop"); got.body != "now" {
		t.Fatal(got)
	}
	h.none("drop")
	h.pass(time.Minute)
	// The messages follow each other by their time and get new numbers.
	if got := h.pop("drop"); got.body != "sooner" {
		t.Fatal(got)
	}
	got := h.pop("drop")
	if got.body != "later" || got.broker["SequenceNumber"].(float64) <= 5 || got.broker["EnqueuedTimeUtc"] != at.Format(http.TimeFormat) || got.broker["ScheduledEnqueueTimeUtc"] != at.Format(http.TimeFormat) {
		t.Fatalf("%v", got.broker)
	}
}

func TestDuplicateDetection(t *testing.T) {
	h := newHost(t)
	h.add("queues/once", object{"requiresDuplicateDetection": true, "duplicateDetectionHistoryTimeWindow": "PT30S"})
	const id = `BrokerProperties: {"MessageId":"m"}`
	h.send("once", "1", id)
	h.pop("once")
	h.pass(29 * time.Second)
	h.send("once", "2", id)
	h.none("once")
	h.pass(time.Second)
	h.send("once", "3", id)
	h.pop("once")
}

// Each subscription gets what its rules select; a rule with an action makes a
// copy of its own.
func TestTopics(t *testing.T) {
	h := newHost(t)
	h.add("topics/orders", object{})
	h.add("topics/orders/subscriptions/all", object{})
	h.add("topics/orders/subscriptions/red", object{"deadLetteringOnFilterEvaluationExceptions": true, "defaultMessageTimeToLive": "PT1M"})
	h.Delete(management, "bus-one/topics/orders/subscriptions/red/rules/$Default")
	h.none("orders/subscriptions/red")
	h.send("orders", "unselected")
	h.none("orders/subscriptions/red")
	h.add("topics/orders/subscriptions/red/rules/color", object{"sqlFilter": object{"sqlExpression": "Color = 'red' AND Quantity / 2 > 1"}})
	h.add("topics/orders/subscriptions/red/rules/label", object{"filterType": "CorrelationFilter", "correlationFilter": object{"label": "M1"}})
	h.add("topics/orders/subscriptions/red/rules/half", object{"sqlFilter": object{"sqlExpression": "Color = 'red'"}, "action": object{"sqlExpression": "SET Quantity = Quantity / 2; REMOVE Color"}})
	h.send("orders", "x", `Color: "red"`, "Quantity: 4", `BrokerProperties: {"Label":"M1"}`)
	h.send("orders", "y", `Color: "blue"`, "Quantity: 4")
	changed, plain := h.pop("orders/Subscriptions/red"), h.pop("orders/subscriptions/red")
	if changed.header.Get("RuleName") != `"half"` || changed.header.Get("Quantity") != "2" || changed.header.Get("Color") != "" || plain.header.Get("RuleName") != "" || plain.header.Get("Color") != `"red"` || plain.broker["TimeToLive"] != 60.0 {
		t.Fatalf("%v %v", changed, plain)
	}
	h.none("orders/subscriptions/red")
	for _, want := range []string{"unselected", "x", "y"} {
		if got := h.pop("orders/subscriptions/all"); got.body != want || got.broker["TimeToLive"] != nil {
			t.Fatalf("%v, want %s", got, want)
		}
	}
	// A filter that cannot be evaluated: text is not divided. The subscription
	// says what happens then; an action that fails has no such choice.
	for name, kept := range map[string]bool{"kept": true, "passed": false} {
		h.add("topics/orders/subscriptions/"+name, object{"deadLetteringOnFilterEvaluationExceptions": kept})
		h.Delete(management, "bus-one/topics/orders/subscriptions/"+name+"/rules/$Default")
		h.add("topics/orders/subscriptions/"+name+"/rules/many", object{"sqlFilter": object{"sqlExpression": "Quantity / 2 > 1"}})
	}
	h.send("orders", "z", `Color: "red"`, `Quantity: "many"`)
	h.none("orders/subscriptions/red")
	if got := h.pop("orders/subscriptions/red/$deadletterqueue"); got.body != "z" || !strings.Contains(got.header.Get("DeadLetterErrorDescription"), "Rule") {
		t.Fatalf("%v", got)
	}
	h.pop("orders/subscriptions/all")
	h.none("orders/subscriptions/kept")
	h.pop("orders/subscriptions/kept/$deadletterqueue")
	h.none("orders/subscriptions/passed")
	h.none("orders/subscriptions/passed/$deadletterqueue")

	// The rules select a scheduled message when its time comes.
	h.send("orders", "later", `BrokerProperties: {"ScheduledEnqueueTimeUtc":"`+h.Now.Add(time.Minute).Format(http.TimeFormat)+`"}`)
	h.none("orders/subscriptions/all")
	h.add("topics/orders/subscriptions/new", object{})
	h.pass(time.Minute)
	for _, name := range []string{"new", "all"} {
		if got := h.pop("orders/subscriptions/" + name); got.body != "later" {
			t.Fatal(got)
		}
		h.none("orders/subscriptions/" + name)
	}
}

// Copies that were found with rules that changed meanwhile are not stored.
func TestChangedRules(t *testing.T) {
	h := newHost(t)
	h.add("topics/t", object{})
	h.add("topics/t/subscriptions/s", object{})
	var p *plan
	if err := h.bus.within(t.Context(), func(tx *sql.Tx) error {
		topic, _, err := h.bus.find(tx, address{namespace: "bus-one", entity: "t"})
		if err == nil {
			p, _, err = readPlan(tx, topic)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.bus.put(t.Context(), p, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	h.Delete(management, "bus-one/topics/t/subscriptions/s/rules/$Default")
	if _, err := h.bus.put(t.Context(), p, nil, nil, nil); !errors.Is(err, errChanged) {
		t.Fatal(err)
	}
}

func TestRefusals(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{})
	h.add("queues/sessions", object{"requiresSession": true})
	h.add("queues/forward", object{"forwardTo": "q"})
	h.add("queues/closed", object{"status": "SendDisabled"})
	h.add("queues/shut", object{"status": "ReceiveDisabled"})
	h.add("topics/t", object{})
	for subject, status := range map[string]int{"": 401, "other": 403} {
		h.Subject = subject
		h.Want("DELETE /bus-one/q/messages/head", "", status, fmt.Sprintf("<Error><Code>%d</Code><Detail>", status))
		h.Want("DELETE /none/q/messages/head", "", status)
	}
	h.Subject = "owner"
	for _, c := range []struct {
		request, body, header string
		status                int
		part                  string
	}{
		{"DELETE /bus-one/q/messages/head", "", "Authorization: SharedAccessSignature sr=x&sig=y&se=1&skn=z", 401, "does not verify"},
		{"DELETE /bus-one/q/messages/head", "", "ServiceBusAuthorization: x", 401, "does not verify"},
		{"POST /none/q/messages", "", "", 404, "none"},
		{"POST /bus-one/none/messages", "", "", 410, "none"},
		{"DELETE /bus-one/t/subscriptions/none/messages/head", "", "", 410, "t/subscriptions/none"},
		{"DELETE /bus-one/q/subscriptions/none/messages/head", "", "", 410, ""},
		{"POST /bus-one/sessions/messages", "", "", 501, "sessions"},
		{"DELETE /bus-one/forward/messages/head", "", "", 501, "forwarding"},
		{"POST /bus-one/closed/messages", "", "", 403, "disabled for sending"},
		{"DELETE /bus-one/shut/messages/head", "", "", 403, "disabled for receiving"},
		{"DELETE /bus-one/t/messages/head", "", "", 400, "subscription"},
		{"POST /bus-one/q/$deadletterqueue/messages", "", "", 400, "sent to a queue"},
		{"POST /bus-one/q/$Transfer/$DeadLetterQueue/messages/head", "", "", 501, "transfer"},
		{"GET /bus-one/$Resources/Queues", "", "", 501, "Resource Manager"},
		{"PUT /bus-one/q", "", "", 501, "Resource Manager"},
		{"GET /bus-one/q/messages/head", "", "", 405, "GET"},
		{"DELETE /bus-one/q/messages/head?timeout=61", "", "", 400, "timeout"},
		{"DELETE /bus-one/q/messages/head?timeout=-1", "", "", 400, "timeout"},
		{"DELETE /bus-one/q/messages/head?why=1", "", "", 400, "query"},
		{"DELETE /bus-one/q/messages/head?timeout=1&timeout=1", "", "", 400, "query"},
		{"DELETE /bus-one/q/messages/1/not-a-token", "", "", 404, ""},
		{"POST /bus-one/q/messages", "", "Priority: High", 400, "Priority"},
		{"POST /bus-one/q/messages", "", "Size: 0x10", 400, "Size"},
		{"POST /bus-one/q/messages", "", "Size: inf", 400, "Size"},
		{"POST /bus-one/q/messages", "", `Name: "open`, 400, "Name"},
		{"POST /bus-one/q/messages", "", "BrokerProperties: {", 400, "BrokerProperties"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"MessageId":"a","messageid":"b"}`, 400, "BrokerProperties"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"TimeToLive":0}`, 400, "TimeToLive"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"TimeToLive":"NaN"}`, 400, "TimeToLive"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"TimeToLiveTimeSpan":"25:00:00"}`, 400, "TimeToLiveTimeSpan"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"ScheduledEnqueueTimeUtc":"tomorrow"}`, 400, "Scheduled"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"MessageId":5}`, 400, "MessageId"},
		{"POST /bus-one/q/messages", "", `BrokerProperties: {"MessageId":"` + strings.Repeat("m", 129) + `"}`, 400, "128"},
		{"POST /bus-one/q/messages", strings.Repeat("x", 256<<10), "", 403, "256 KB"},
		{"POST /bus-one/q/messages", strings.Repeat("x", 512<<10+1), "", 403, "256 KB"},
		{"POST /bus-one/q/messages", "[]", "Content-Type: " + batchType, 400, "1 to 100"},
		{"POST /bus-one/q/messages", "[" + strings.Repeat("{},", 100) + "{}]", "Content-Type: " + batchType, 400, "1 to 100"},
		{"POST /bus-one/q/messages", `[{"Body":"a"}]}{`, "Content-Type: " + batchType, 400, "JSON array"},
		{"POST /bus-one/q/messages", `[{"Text":"a"}]`, "Content-Type: " + batchType, 400, "JSON array"},
		{"POST /bus-one/q/messages", `[{"Body":"!","IsBodyBase64":true}]`, "Content-Type: " + batchType, 400, "base64"},
		{"POST /bus-one/q/messages", `[{"UserProperties":{"a":[1]}}]`, "Content-Type: " + batchType, 400, "user property"},
		{"POST /bus-one/q/messages", `[{"UserProperties":{"Set-Cookie":"a"}}]`, "Content-Type: " + batchType, 400, "Set-Cookie"},
		{"POST /bus-one/q/messages", `[{"UserProperties":{"a\nb":"a"}}]`, "Content-Type: " + batchType, 400, "header"},
	} {
		headers := []string{"Content-Type: text/plain"}
		if c.header != "" {
			headers = append(headers, c.header)
		}
		datatest.Check(t, c.request+" "+c.header+fmt.Sprintf("%.60s", c.body), h.Call(c.request, c.body, headers...), c.status, "<Error><Code>"+fmt.Sprint(c.status), c.part)
	}
	h.none("q")
}

// A namespace without public access has no caller left, Event Grid included.
func TestClosedNamespace(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{})
	set := func(access string) {
		h.Resource(management, "bus-one", object{"location": "eastus", "sku": object{"name": "Standard"}, "properties": object{"publicNetworkAccess": access}})
	}
	var key string
	if err := h.DB().QueryRow("SELECT key FROM azure_arm_resources WHERE key LIKE '%/queues/q'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	for _, access := range []string{"Disabled", "SecuredByPerimeter"} {
		set(access)
		for _, request := range []string{"POST /bus-one/q/messages", "DELETE /bus-one/q/messages/head?timeout=0", "DELETE /bus-one/none/messages/head"} {
			h.Want(request, "", 403, "publicNetworkAccess")
		}
		if outcome, err := h.bus.Deliver(context.Background(), key, http.Header{}, nil); outcome != "Forbidden" || err != nil {
			t.Fatal(outcome, err)
		}
	}
	set("Enabled")
	h.none("q")
	if outcome, err := h.bus.Deliver(context.Background(), key, http.Header{}, []byte("x")); outcome != "" || err != nil {
		t.Fatal(outcome, err)
	}
	h.pop("q")
}

// The rules of all scheduled messages that a request moves share its budget,
// which here covers two messages, and the next request goes on with the rest.
func TestScheduledWorkIsBounded(t *testing.T) {
	h := newHost(t)
	h.add("topics/t", object{})
	h.add("topics/t/subscriptions/s", object{})
	h.add("topics/t/subscriptions/s/rules/slow", object{"sqlFilter": object{"sqlExpression": "big LIKE '%" + strings.Repeat("a", 900) + "b%'"}})
	item := `{"Body":"x","BrokerProperties":{"ScheduledEnqueueTimeUtc":"` + h.Now.Add(time.Minute).Format(http.TimeFormat) + `"},"UserProperties":{"big":"` + strings.Repeat("a", 10_000) + `"}}`
	h.send("t", "["+item+strings.Repeat(","+item, 4)+"]", "Content-Type: "+batchType+"; charset=utf-8")
	h.pass(time.Minute)
	for _, want := range []int{3, 1, 0, 0, 0} {
		h.pop("t/subscriptions/s")
		var left int
		if err := h.DB().QueryRow("SELECT count(*) FROM azure_service_bus_messages WHERE waiting=1").Scan(&left); err != nil || left != want {
			t.Fatalf("%d scheduled messages are left, want %d: %v", left, want, err)
		}
	}
	h.none("t/subscriptions/s")
}

// A full queue refuses messages. Those that expired in any queue make room.
func TestQuotas(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{})
	h.add("topics/t", object{})
	h.add("topics/t/subscriptions/s", object{})
	const batchOf = "Content-Type: " + batchType
	full := "[" + strings.TrimSuffix(strings.Repeat(`{"BrokerProperties":{"TimeToLive":60}},`, 100), ",") + "]"
	for range entityMessages / 100 {
		h.send("q", full, batchOf)
		h.send("t", full, batchOf)
	}
	datatest.Check(t, "send to a full queue", h.Call("POST /bus-one/q/messages", ""), 403, "quota of q")
	datatest.Check(t, "send to a full subscription", h.Call("POST /bus-one/t/messages", ""), 403, "quota of s")
	h.send("t", "later", `BrokerProperties: {"ScheduledEnqueueTimeUtc":"`+h.Now.Add(time.Second).Format(http.TimeFormat)+`"}`)
	h.pass(time.Second)
	h.pop("t/subscriptions/s") // the scheduled message waits in the topic while there is no room for it
	h.lock("q")
	h.pass(time.Minute)
	h.send("q", "x")
	for h.pop("t/subscriptions/s").body != "later" {
	}

	if _, err := h.DB().Exec("UPDATE azure_service_bus_messages SET size=? WHERE rowid=(SELECT min(rowid) FROM azure_service_bus_messages)", totalBytes); err != nil {
		t.Fatal(err)
	}
	h.add("queues/other", object{})
	datatest.Check(t, "send over the total", h.Call("POST /bus-one/other/messages", "x"), 403, "quota of simulator")
	h.pass(time.Hour)
	if _, err := h.DB().Exec("UPDATE azure_service_bus_messages SET expires=1"); err != nil {
		t.Fatal(err)
	}
	h.send("other", "x")
}

// A waiting receiver gets a message as soon as it is sent, and does not hold
// the state file meanwhile.
func TestWaitingReceiver(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{})
	result := make(chan string)
	go func() {
		d, err := h.bus.receive(context.Background(), address{namespace: "bus-one", entity: "q"}, false, time.Minute)
		if err != nil || d == nil {
			result <- fmt.Sprint(d, err)
			return
		}
		result <- string(d.body)
	}()
	for len(h.bus.waiting) == 0 {
		time.Sleep(time.Millisecond)
	}
	h.send("q", "hello")
	if got := <-result; got != "hello" {
		t.Fatal(got)
	}
	// A message that expires wakes the receiver of the dead-letter queue.
	h.add("queues/dying", object{"deadLetteringOnMessageExpiration": true})
	h.bus.cfg.Now = time.Now
	h.send("dying", "late", `BrokerProperties: {"TimeToLive":0.05}`)
	started := time.Now()
	if d, err := h.bus.receive(context.Background(), address{namespace: "bus-one", entity: "dying", dead: true}, false, 10*time.Second); err != nil || d == nil || time.Since(started) > 5*time.Second {
		t.Fatal("the receiver was not woken", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := h.bus.receive(ctx, address{namespace: "bus-one", entity: "q"}, false, time.Minute); err != context.Canceled {
		t.Fatal(err)
	}
	for range maxWaiting {
		h.bus.waiting <- struct{}{}
	}
	h.Want("DELETE /bus-one/q/messages/head?timeout=1", "", 403, "receivers")
	h.none("q")
}

// The counts of a resource are those of its messages, and the messages go
// with the resource.
func TestCountsAndDeletion(t *testing.T) {
	h := newHost(t)
	h.add("queues/q", object{"maxDeliveryCount": 1})
	h.add("topics/t", object{"requiresDuplicateDetection": true})
	h.add("topics/t/subscriptions/s", object{})
	later := `BrokerProperties: {"ScheduledEnqueueTimeUtc":"` + h.Now.Add(time.Minute).Format(http.TimeFormat) + `"}`
	h.send("q", "dead")
	h.Want("PUT "+h.lock("q").path, "", 200)
	h.send("q", "active")
	h.send("q", "later", later)
	h.send("t", "x")
	h.send("t", "later", later)
	const prefix = "/subscriptions/00000000-0000-4000-8000-000000000001/resourcegroups/rg/providers/microsoft.servicebus/namespaces/bus-one/"
	check := func(path, want string) {
		t.Helper()
		document := object{"properties": object{}}
		if err := h.bus.Observe(context.Background(), prefix+path, document); err != nil {
			t.Fatal(err)
		}
		p := document["properties"].(object)
		c := p["countDetails"].(object)
		if got := fmt.Sprint(p["messageCount"], c["activeMessageCount"], c["deadLetterMessageCount"], c["scheduledMessageCount"], p["subscriptionCount"], p["sizeInBytes"] != nil); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
	check("queues/q", "3 1 1 1 <nil> true")
	check("topics/t", "<nil> 0 0 1 1 true")
	check("topics/t/subscriptions/s", "1 1 0 0 <nil> false")
	h.pass(time.Minute)
	check("topics/t/subscriptions/s", "2 2 0 0 <nil> false")
	check("topics/t", "<nil> 0 0 0 1 true")
	h.Delete(management, "bus-one/queues/q")
	h.Delete(management, "bus-one/topics/t")
	var left int
	if err := h.DB().QueryRow("SELECT (SELECT count(*) FROM azure_service_bus_entities)+(SELECT count(*) FROM azure_service_bus_messages)+(SELECT count(*) FROM azure_service_bus_history)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	h.add("queues/q", object{})
	h.none("q")
}
