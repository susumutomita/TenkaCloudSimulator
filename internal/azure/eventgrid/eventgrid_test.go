package eventgrid

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	api     = "2025-02-15"
	group   = "/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/rg/providers/"
	storage = group + "Microsoft.Storage/storageAccounts/tenkacloudlocal"
	basic   = "?api-version=2018-01-01"
	pulls   = "?api-version=2024-06-01"
	reader  = "/namespaces/space/topics/orders/eventsubscriptions/reader:"
)

// sent is a request to a destination.
type sent struct {
	to     string
	header http.Header
	body   string
}

type fixture struct {
	*datatest.Host
	t       *testing.T
	handler *Handler
	catalog *arm.Engine
	mu      sync.Mutex
	sent    []sent
	answer  map[string]int // the status of the storage by the start of its path
	bus     string
}

func start(t *testing.T) *fixture {
	f := &fixture{t: t, answer: map[string]int{}}
	f.Host = datatest.New(t, "Microsoft.EventGrid", func(db *sql.DB, common dataplane.Config) (http.Handler, error) {
		var err error
		f.catalog, err = arm.New(db, arm.Config{Environment: "local", Subscription: "00000000-0000-4000-8000-000000000001", Tenant: "00000000-0000-4000-8000-000000000000", Owner: "owner",
			Locations: []string{"eastus"}, BasePath: "/azure-arm", StorageAccount: "tenkacloudlocal", Subject: common.Subject, Now: common.Now}, arm.Providers())
		if err != nil {
			return nil, err
		}
		f.handler, err = New(db, Config{Config: common, Find: f.catalog.Named,
			Bus: func(_ context.Context, key string, header http.Header, body []byte) (string, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.sent = append(f.sent, sent{key, header, string(body)})
				return f.bus, nil
			},
			Storage: func(service string, r *http.Request) int {
				body, _ := io.ReadAll(r.Body)
				f.mu.Lock()
				defer f.mu.Unlock()
				f.sent = append(f.sent, sent{r.Method + " " + service + r.URL.RequestURI(), r.Header, string(body)})
				for start, status := range f.answer {
					if strings.HasPrefix(r.URL.Path, start) {
						return status
					}
				}
				return 201
			}}, nil)
		return f.handler, err
	})
	return f
}

type tree = map[string]any

// manage creates a resource below the resource group.
func (f *fixture) manage(version, path string, body tree) {
	f.t.Helper()
	data, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	f.catalog.ServeHTTP(w, httptest.NewRequest("PUT", group+path+"?api-version="+version, strings.NewReader(string(data))))
	if w.Code >= 300 {
		f.t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
}

// topic creates a topic with an event subscription that delivers to a queue.
func (f *fixture) topic(properties tree) {
	f.t.Helper()
	f.Resource(api, "topics/grid", tree{"location": "eastus"})
	all := tree{"destination": tree{"endpointType": "StorageQueue", "properties": tree{"resourceId": storage, "queueName": "events"}}}
	for name, value := range properties {
		all[name] = value
	}
	f.manage(api, "Microsoft.EventGrid/topics/grid/eventSubscriptions/sub", tree{"properties": all})
}

func (f *fixture) namespace(queue, filters tree) {
	f.t.Helper()
	f.Resource(api, "namespaces/space", tree{"location": "eastus"})
	f.Resource(api, "namespaces/space/topics/orders", tree{"properties": tree{}})
	properties := tree{"deliveryConfiguration": tree{"deliveryMode": "Queue", "queue": queue}}
	if filters != nil {
		properties["filtersConfiguration"] = filters
	}
	f.Resource(api, "namespaces/space/topics/orders/eventSubscriptions/reader", tree{"properties": properties})
}

// push runs the deliveries that are due, and returns what was sent.
func (f *fixture) push() []sent {
	f.t.Helper()
	f.sent = nil
	for {
		next, err := f.handler.push(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if next.IsZero() || next.After(f.Now) {
			return f.sent
		}
	}
}

func (f *fixture) count() (n int) {
	f.t.Helper()
	if err := f.DB().QueryRow("SELECT count(*) FROM azure_event_grid_events").Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func grid(id, more string) string {
	return `{"id":"` + id + `","subject":"orders/` + id + `","eventType":"Order.Created","eventTime":"2026-01-01T00:00:00Z","data":{"color":"red","total":10}` + more + `}`
}

func cloud(id, more string) string {
	return `{"specversion":"1.0","id":"` + id + `","source":"/shop","type":"Order.Created","subject":"orders/` + id + `","data":{"color":"red"}` + more + `}`
}

func deep(levels int) string { return strings.Repeat("[", levels) + strings.Repeat("]", levels) }

func TestSchemas(t *testing.T) {
	f := start(t)
	f.topic(nil)
	const publish = "POST /topics/grid/api/events" + basic
	for text, status := range map[string]int{
		`[` + grid("1", "") + `]`: 200, `[` + grid("1", `,"dataVersion":"1.0","metadataVersion":"1","topic":"`+group+`Microsoft.EventGrid/topics/GRID"`) + `]`: 200,
		grid("1", ""): 400, `[]`: 400, `[1]`: 400, `[` + grid("1", `,"id":"2"`) + `]`: 400, `[` + grid("1", `,"other":1`) + `]`: 400, `[` + grid("", "") + `]`: 400,
		`[` + grid("1", `,"topic":"another"`) + `]`: 400, `[` + grid("1", `,"metadataVersion":"2"`) + `]`: 400, `[` + strings.Replace(grid("1", ""), "2026-01-01T00:00:00Z", "yesterday", 1) + `]`: 400,
		`[` + strings.Replace(grid("1", ""), `"data"`, `"data1"`, 1) + `]`: 400, `[` + grid("1", "") + `,1]`: 400, "[\"\xff\"]": 400,
	} {
		if w := f.Call(publish, text); w.Code != status || status == 200 && w.Body.Len() != 0 {
			t.Errorf("%.200s: %d %s", text, w.Code, w.Body)
		}
	}
	datatest.Check(t, "a CloudEvent for the Event Grid schema", f.Call(publish, `[`+cloud("1", "")+`]`, "Content-Type: application/cloudevents-batch+json"), 400, "not CloudEvents")
	if n := f.count(); n != 2 {
		t.Fatal(n)
	}

	f.namespace(tree{}, nil)
	const send = "POST /namespaces/space/topics/orders:publish" + pulls
	one, many := "Content-Type: application/cloudevents+json; charset=utf-8", "Content-Type: application/cloudevents-batch+json"
	for _, c := range []struct {
		body    string
		status  int
		headers []string
	}{
		{cloud("a", `,"count":5,"time":"2026-01-01T00:00:00.5+09:00","nothing":null`), 200, []string{one}},
		{`[` + cloud("b", "") + `,` + cloud("c", "") + `]`, 200, []string{many}},
		{`{"n":1}`, 200, []string{"Content-Type: application/json", "Ce-Specversion: 1.0", "Ce-Id: d%20d", "Ce-Source: /shop", "Ce-Type: T"}},
		{"\x00\x01", 200, []string{"Content-Type: image/png", "Ce-Specversion: 1.0", "Ce-Id: e", "Ce-Source: /shop", "Ce-Type: T"}},
		{cloud("a", ""), 415, nil},
		{`[` + cloud("a", "") + `]`, 400, []string{one}},
		{strings.Replace(cloud("a", ""), "1.0", "0.3", 1), 400, []string{one}},
		{strings.Replace(cloud("a", ""), `"/shop"`, `""`, 1), 400, []string{one}},
		{cloud("a", `,"Upper":"x"`), 400, []string{one}},
		{cloud("a", `,"nested":{}`), 400, []string{one}},
		{cloud("a", `,"time":"now"`), 400, []string{one}},
		{cloud("a", `,"data_base64":"AA=="`), 400, []string{one}},
		{cloud("f", `,"text":"\"`+strings.Repeat("[", maxDepth+1)+`"`), 200, []string{one}}, // brackets in a text are no levels
		{strings.Replace(cloud("a", ""), `{"color":"red"}`, deep(maxDepth+1), 1), 400, []string{one}},
		{strings.Replace(cloud("a", ""), `{"color":"red"}`, deep(9999), 1), 400, []string{one}},
		{deep(9999), 400, []string{"Content-Type: application/json", "Ce-Specversion: 1.0", "Ce-Id: d", "Ce-Source: /shop", "Ce-Type: T"}},
		{`{"n":`, 400, []string{"Content-Type: application/json", "Ce-Specversion: 1.0", "Ce-Id: d", "Ce-Source: /shop", "Ce-Type: T"}},
	} {
		if w := f.Call(send, c.body, c.headers...); w.Code != c.status || c.status == 200 && w.Body.String() != "{}" {
			t.Errorf("%.200s: %d %s", c.body, w.Code, w.Body)
		}
	}
	w := f.Want("POST "+reader+"receive"+pulls+"&maxEvents=10", "", 200, `"deliveryCount":1`)
	var got struct {
		Value []struct{ Event map[string]any }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Value) != 6 {
		t.Fatal(w.Body, err)
	}
	first, third, fourth := got.Value[0].Event, got.Value[3].Event, got.Value[4].Event
	if _, set := first["nothing"]; set || first["count"] != 5.0 || first["time"] != "2026-01-01T00:00:00.5+09:00" || first["id"] != "a" {
		t.Error(first)
	}
	if third["id"] != "d d" || fmt.Sprint(third["data"]) != "map[n:1]" || third["datacontenttype"] != "application/json" {
		t.Error(third)
	}
	if fourth["data_base64"] != "AAE=" || fourth["data"] != nil {
		t.Error(fourth)
	}
}

func TestDelivery(t *testing.T) {
	f := start(t)
	f.topic(tree{"filter": tree{"advancedFilters": []any{tree{"operatorType": "StringIn", "key": "data.color", "values": []any{"RED"}}}}})
	f.manage("2026-01-01", "Microsoft.ServiceBus/namespaces/simulator-bus", tree{"location": "eastus", "sku": tree{"name": "Standard"}})
	f.manage("2026-01-01", "Microsoft.ServiceBus/namespaces/simulator-bus/queues/q", tree{"properties": tree{}})
	f.manage(api, "Microsoft.EventGrid/topics/grid/eventSubscriptions/bus", tree{"properties": tree{"eventDeliverySchema": "CloudEventSchemaV1_0", "destination": tree{"endpointType": "ServiceBusQueue",
		"properties": tree{"resourceId": group + "Microsoft.ServiceBus/namespaces/simulator-bus/queues/Q", "deliveryAttributeMappings": []any{
			tree{"name": "Color", "type": "Dynamic", "properties": tree{"sourceField": "data.color"}}, tree{"name": "none", "type": "Dynamic", "properties": tree{"sourceField": "data.none"}},
			tree{"name": "label", "type": "Dynamic", "properties": tree{"sourceField": "eventType"}}, tree{"name": "fixed", "type": "Static", "properties": tree{"value": "x"}}}}}}})
	f.Want("POST /topics/grid/api/events"+basic, `[`+grid("1", `,"dataVersion":"2"`)+`,`+strings.Replace(grid("2", ""), "red", "blue", 1)+`]`, 200)
	byTarget := map[string][]sent{}
	for _, s := range f.push() {
		byTarget[s.to] = append(byTarget[s.to], s)
	}
	queue := byTarget["POST azure-queue/tenkacloudlocal/events/messages"]
	if len(queue) != 1 {
		t.Fatal(byTarget)
	}
	text := strings.TrimSuffix(strings.TrimPrefix(queue[0].body, "<QueueMessage><MessageText>"), "</MessageText></QueueMessage>")
	body, err := base64.StdEncoding.DecodeString(text)
	var event map[string]any
	if err != nil || json.Unmarshal(body, &event) != nil || event["topic"] != group+"Microsoft.EventGrid/topics/grid" || event["metadataVersion"] != "1" || event["dataVersion"] != "2" || event["id"] != "1" {
		t.Fatal(string(body), err)
	}
	bus := byTarget[strings.ToLower(group)+"microsoft.servicebus/namespaces/simulator-bus/queues/q"]
	if len(bus) != 2 {
		t.Fatal(byTarget)
	}
	if !strings.Contains(bus[0].body, `"id":"1"`) {
		bus[0] = bus[1] // two deliveries at a time have no order
	}
	event = nil
	if json.Unmarshal([]byte(bus[0].body), &event) != nil || event["source"] != group+"Microsoft.EventGrid/topics/grid" || event["type"] != "Order.Created" || event["dataversion"] != "2" || event["specversion"] != "1.0" || event["topic"] != nil {
		t.Fatal(bus[0].body)
	}
	header := bus[0].header
	for name, want := range map[string]string{"Color": `"red"`, "None": "", "Fixed": `"x"`, "aeg-event-type": `"Notification"`, "aeg-subscription-name": `"bus"`, "aeg-output-event-id": `"1"`, "aeg-metadata-version": `"1.0"`, "aeg-data-version": "", "aeg-delivery-count": `"1"`} {
		if header.Get(name) != want {
			t.Errorf("%s: %q", name, header.Get(name))
		}
	}
	if broker := header.Get("BrokerProperties"); !strings.Contains(broker, `"Label":"Order.Created"`) || !strings.Contains(broker, `"MessageId":"`) {
		t.Error(broker)
	}
	if n := f.count(); n != 0 {
		t.Fatal(n)
	}
}

func TestRetriesAndDeadLetters(t *testing.T) {
	f := start(t)
	dead := tree{"endpointType": "StorageBlob", "properties": tree{"resourceId": storage, "blobContainerName": "dead"}}
	f.topic(tree{"retryPolicy": tree{"maxDeliveryAttempts": 3, "eventTimeToLiveInMinutes": 60}, "deadLetterDestination": dead})
	publish := func() { f.Want("POST /topics/grid/api/events"+basic, `[`+grid("1", "")+`]`, 200) }
	publish()
	f.answer["/tenkacloudlocal/events"] = 500
	for i, wait := range []time.Duration{0, 29 * time.Second, time.Second, 29 * time.Second} {
		f.Now = f.Now.Add(wait)
		if got := len(f.push()); got != 1-i%2 {
			t.Fatal(i, got)
		}
	}
	f.Restart()
	f.Now = f.Now.Add(time.Second)
	got := f.push()
	if len(got) != 2 || !strings.HasPrefix(got[1].to, "PUT azure/tenkacloudlocal/dead/SUB/2027/1/15/8/") || !strings.HasSuffix(got[1].to, ".json") || got[1].header.Get("X-Ms-Blob-Type") != "BlockBlob" {
		t.Fatal(got)
	}
	for _, part := range []string{`"deadLetterReason":"MaxDeliveryAttemptsExceeded"`, `"deliveryAttempts":3`, `"lastDeliveryOutcome":"Busy"`, `"publishTime":"2027-01-15T08:00:00.0000000Z"`, `"lastDeliveryAttemptTime":"2027-01-15T08:01:00.0000000Z"`, `"subject":"orders/1"`} {
		if !strings.Contains(got[1].body, part) {
			t.Errorf("%s is not in %s", part, got[1].body)
		}
	}
	// A missing queue has the longer delay, and the end of the time to live is
	// seen at the next attempt.
	publish()
	f.answer["/tenkacloudlocal/events"] = 404
	f.push()
	f.Now = f.Now.Add(5*time.Minute - time.Millisecond)
	if got := f.push(); len(got) != 0 {
		t.Fatal(got)
	}
	f.Now = f.Now.Add(time.Hour)
	f.answer["/tenkacloudlocal/dead"] = 503
	if got := f.push(); len(got) != 1 || !strings.Contains(got[0].body, `"deadLetterReason":"TimeToLiveExceeded"`) || !strings.Contains(got[0].body, `"deliveryAttempts":1`) {
		t.Fatal(got)
	}
	// The container is unavailable: the event waits, but not for ever.
	f.Now = f.Now.Add(time.Minute)
	if got := f.push(); len(got) != 1 || f.count() != 1 {
		t.Fatal(got)
	}
	f.Now = f.Now.Add(4 * time.Hour)
	if f.push(); f.count() != 0 {
		t.Fatal("the event is still there")
	}
	// An error that stays is not retried, and a missing container drops the event.
	f.Want("POST /topics/grid/api/events"+basic, `[`+strings.Replace(grid("1", ""), `"red"`, `"]}\\"`+`,"deep":`+deep(maxDepth-1), 1)+`]`, 200)
	f.answer = map[string]int{"/tenkacloudlocal/events": 413, "/tenkacloudlocal/dead": 404}
	if got := f.push(); len(got) != 2 || !strings.Contains(got[1].body, deep(maxDepth-1)) || !strings.Contains(got[1].body, `"lastDeliveryOutcome":"PayloadTooLarge"`) || f.count() != 0 {
		t.Fatal(got, f.count())
	}
}

// Neither an event whose delivery panics nor an event subscription that cannot
// be read holds up the others, now or after a restart.
func TestDefectiveDelivery(t *testing.T) {
	f := start(t)
	f.topic(nil)
	f.manage(api, "Microsoft.EventGrid/topics/grid/eventSubscriptions/broken", tree{"properties": tree{"destination": tree{"endpointType": "StorageQueue", "properties": tree{"resourceId": storage, "queueName": "unread"}}}})
	f.Want("POST /topics/grid/api/events"+basic, `[`+grid("1", "")+`,`+grid("2", "")+`]`, 200)
	if _, err := f.DB().Exec(`UPDATE azure_arm_resources SET document=json_remove(document,'$.properties.retryPolicy') WHERE key LIKE '%/broken'`); err != nil {
		t.Fatal(err)
	}
	whole := f.handler.cfg.Storage
	var first sync.Once
	f.handler.cfg.Storage = func(service string, r *http.Request) int {
		first.Do(func() { panic("defect") })
		return whole(service, r)
	}
	if got := f.push(); len(got) != 1 || f.count() != 2 {
		t.Fatal(got, f.count())
	}
}

// An event subscription that appears while the filters run gets the event too.
func TestChangedTopic(t *testing.T) {
	f := start(t)
	f.topic(nil)
	find := func(tx *sql.Tx) (string, map[string]any, error) {
		return f.catalog.Named(tx, "Microsoft.EventGrid/topics", "grid")
	}
	if err := f.handler.publish(t.Context(), find, func(id string, _ map[string]any) ([]event, error) {
		f.manage(api, "Microsoft.EventGrid/topics/grid/eventSubscriptions/late", tree{"properties": tree{"destination": tree{"endpointType": "StorageQueue", "properties": tree{"resourceId": storage, "queueName": "late"}}}})
		return publication(httptest.NewRequest("POST", "/", nil), []byte(`[`+grid("1", "")+`]`), id, false, 1)
	}); err != nil || f.count() != 2 {
		t.Fatal(err, f.count())
	}
}

func TestStoppedDelivery(t *testing.T) {
	f := start(t)
	f.topic(tree{"retryPolicy": tree{"maxDeliveryAttempts": 1}, "deadLetterDestination": tree{"endpointType": "StorageBlob", "properties": tree{"resourceId": storage, "blobContainerName": "dead"}}})
	f.Want("POST /topics/grid/api/events"+basic, `[`+grid("1", "")+`]`, 200)
	ctx, stop := context.WithCancel(context.Background())
	f.answer["/tenkacloudlocal"] = 500
	whole := f.handler.cfg.Storage
	f.handler.cfg.Storage = func(service string, r *http.Request) int { stop(); return whole(service, r) }
	if _, err := f.handler.push(ctx); err == nil || f.count() != 1 {
		t.Fatal(err, f.count())
	}
	// The delivery runs again when its lease ends.
	f.answer, f.handler.cfg.Storage = nil, whole
	f.Now = f.Now.Add(lease - time.Millisecond)
	if got := f.push(); len(got) != 0 {
		t.Fatal(got)
	}
	f.Now = f.Now.Add(time.Millisecond)
	if got := f.push(); len(got) != 1 || f.count() != 0 {
		t.Fatal(got, f.count())
	}
}

func TestPull(t *testing.T) {
	f := start(t)
	f.namespace(tree{"receiveLockDurationInSeconds": 60, "maxDeliveryCount": 2, "eventTimeToLive": "PT10M"}, tree{"includedEventTypes": []any{"Order.Created"}})
	send := func(events ...string) {
		t.Helper()
		datatest.Check(t, "publish", f.Call("POST /namespaces/space/topics/orders:publish"+pulls, `[`+strings.Join(events, ",")+`]`, "Content-Type: application/cloudevents-batch+json"), 200)
	}
	receive := func(limit int) (tokens []string) {
		t.Helper()
		var got struct {
			Value []struct{ BrokerProperties struct{ LockToken string } }
		}
		// A receiver without an event would wait, so the test ends the wait.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.handler.stop = ctx
		w := f.Want(fmt.Sprintf("POST %sreceive%s&maxEvents=%d&maxWaitTime=10", reader, pulls, limit), "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, v := range got.Value {
			tokens = append(tokens, v.BrokerProperties.LockToken)
		}
		return tokens
	}
	settle := func(operation string, status int, parts []string, tokens ...string) {
		t.Helper()
		data, _ := json.Marshal(tree{"lockTokens": tokens})
		name, query, _ := strings.Cut(operation, "&")
		f.Want("POST "+reader+name+pulls+"&"+query, string(data), status, parts...)
	}
	send(cloud("1", ""), cloud("2", ""), strings.Replace(cloud("3", ""), "Order.Created", "Order.Closed", 1))
	if first := receive(1); len(first) != 1 {
		t.Fatal(first)
	} else {
		settle("acknowledge", 200, []string{`"failedLockTokens":[{"lockToken":"none","error":{"code":"BadToken"`, `"succeededLockTokens":["` + first[0] + `"]`}, first[0], "none")
		settle("acknowledge", 200, []string{`"succeededLockTokens":[]`}, first[0])
	}
	second := receive(100)
	if len(second) != 1 || len(receive(1)) != 0 {
		t.Fatal(second)
	}
	// A renewed lock holds longer than the first one.
	f.Now = f.Now.Add(59 * time.Second)
	settle("renewLock", 200, []string{`"failedLockTokens":[]`}, second[0])
	f.Now = f.Now.Add(59 * time.Second)
	if got := receive(1); len(got) != 0 {
		t.Fatal(got)
	}
	settle("release&releaseDelayInSeconds=10", 200, []string{`"failedLockTokens":[]`}, second[0])
	settle("renewLock", 200, []string{"BadToken"}, second[0])
	if got := receive(1); len(got) != 0 {
		t.Fatal("the delay does not hold", got)
	}
	f.Now = f.Now.Add(10 * time.Second)
	third := receive(1)
	if len(third) != 1 || third[0] == second[0] {
		t.Fatal(third)
	}
	// The second delivery was the last one: the end of its lock ends the event.
	f.Now = f.Now.Add(time.Minute)
	settle("acknowledge", 200, []string{"BadToken"}, third[0])
	if got := receive(1); len(got) != 0 || f.count() != 0 {
		t.Fatal(got, f.count())
	}
	send(cloud("4", ""))
	settle("reject", 200, []string{`"failedLockTokens":[]`}, receive(1)[0])
	send(cloud("5", ""))
	f.Restart()
	if n := f.count(); n != 1 {
		t.Fatal(n)
	}
	f.Now = f.Now.Add(10 * time.Minute)
	if got := receive(1); len(got) != 0 || f.count() != 0 {
		t.Fatal("an expired event is there", got)
	}
	settle("release&releaseDelayInSeconds=5", 400, nil, "a")
	settle("acknowledge", 400, nil)
	send(cloud("6", ""))
	f.Delete(api, "namespaces/space")
	if n := f.count(); n != 0 {
		t.Fatal(n)
	}
}

func TestWaitingReceiver(t *testing.T) {
	f := start(t)
	f.namespace(tree{}, nil)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- f.Call("POST "+reader+"receive"+pulls, "") }()
	for len(f.handler.waiting) == 0 {
		time.Sleep(time.Millisecond)
	}
	datatest.Check(t, "publish", f.Call("POST /namespaces/space/topics/orders:publish"+pulls, cloud("1", ""), "Content-Type: application/cloudevents+json"), 200)
	select {
	case w := <-done:
		datatest.Check(t, "receive", w, 200, `"id":"1"`)
	case <-time.After(20 * time.Second):
		t.Fatal("the receiver was not woken")
	}
}

// Network settings that leave no local caller shut out everyone.
func TestClosedNetwork(t *testing.T) {
	f := start(t)
	f.topic(nil)
	f.namespace(tree{}, nil)
	rules := []any{tree{"ipMask": "198.51.100.0/24", "action": "Allow"}}
	for _, c := range []struct {
		properties tree
		status     int
		part       string
	}{
		{tree{"publicNetworkAccess": "Disabled"}, 403, "publicNetworkAccess"},
		{tree{"publicNetworkAccess": "Enabled", "inboundIpRules": rules}, 403, "inboundIpRules"},
		{tree{"inboundIpRules": []any{}}, 200, ""},
	} {
		f.Resource(api, "topics/grid", tree{"location": "eastus", "properties": c.properties})
		f.Resource(api, "namespaces/space", tree{"location": "eastus", "properties": c.properties})
		f.Want("POST /topics/grid/api/events"+basic, `[`+grid("1", "")+`]`, c.status, c.part)
		f.Want("POST "+reader+"acknowledge"+pulls, `{"lockTokens":["x"]}`, c.status, c.part)
	}
	if n := f.count(); n != 1 {
		t.Fatal(n)
	}
}

func TestRefusals(t *testing.T) {
	f := start(t)
	f.topic(nil)
	f.namespace(tree{}, nil)
	const publish = "POST /topics/grid/api/events"
	body := `[` + grid("1", "") + `]`
	for _, header := range []string{"Aeg-Sas-Key: k", "Aeg-Sas-Token: t", "Authorization: Bearer t"} {
		datatest.Check(t, header, f.Call(publish+basic, body, header), 401, `{"error":{"code":"Unauthorized","message":`)
	}
	for request, status := range map[string]int{publish: 400, publish + pulls: 400, publish + basic + "&other=1": 400, "GET /topics/grid/api/events" + basic: 405, "POST /topics/none/api/events" + basic: 404,
		"POST /topics/grid%2FeventSubscriptions%2Fsub/api/events" + basic: 404, "POST /topics/space/api/events" + basic: 404, "POST /": 404,
		"POST " + reader + "receive" + pulls + "&maxEvents=101": 400, "POST " + reader + "receive" + pulls + "&maxWaitTime=9": 400, "POST " + reader + "other" + pulls: 404,
		"POST /namespaces/space/topics/none/eventsubscriptions/reader:receive" + pulls: 404, "POST /namespaces/space/topics/orders/eventsubscriptions/none:receive" + pulls: 404} {
		if w := f.Call(request, body); w.Code != status || !strings.HasPrefix(w.Body.String(), `{"error":{"code":"`) {
			t.Errorf("%s: %d %s", request, w.Code, w.Body)
		}
	}
	f.Subject = "someone"
	f.Want("POST /topics/none/api/events"+basic, body, 403, "Forbidden")
	f.Subject = ""
	f.Want(publish+basic, body, 401, "Unauthorized")
	f.Subject = "owner"
	f.Want(publish+basic, strings.Repeat(" ", maxEvent+1), 413, "PayloadTooLarge")
	f.Want(publish+basic, `[`+strings.TrimSuffix(strings.Repeat("0,", maxTopicEvents+1), ",")+`]`, 413, "PayloadTooLarge")
	if n := f.count(); n != 0 {
		t.Fatal(n)
	}
	// A full subscription refuses the whole request.
	if _, err := f.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO azure_event_grid_events(subscription,push,id,published,expires,available,size,event)
 SELECT ?,1,'x',0,?,?,2,'{}' FROM n`, subscriptionEvents-1, strings.ToLower(group)+"microsoft.eventgrid/topics/grid/eventsubscriptions/sub", f.Now.Add(time.Hour).UnixMilli(), f.Now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	f.Want(publish+basic, `[`+grid("1", "")+`,`+grid("2", "")+`]`, 429, "The event subscription sub is full")
	f.Want(publish+basic, body, 200)
	f.Want(publish+basic, body, 429)
	if n := f.count(); n != subscriptionEvents {
		t.Fatal(n)
	}
}
