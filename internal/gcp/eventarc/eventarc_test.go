package eventarc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

const (
	base      = Prefix + "projects/demo-shop/locations/us/"
	finalized = typePrefix + "finalized"
)

type dict = map[string]any

type fixture struct {
	*testing.T
	db      *sql.DB
	subject string
	now     time.Time
	objects http.Handler
	events  []string                  // that workflows got
	refuse  error                     // what starting a workflow answers
	called  func(event Event) Outcome // the function
	*Engine
}

func newFixture(t *testing.T) *fixture {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f := &fixture{T: t, db: store.Database(), subject: "owner", now: time.Now()}
	f.objects, err = storage.NewProjectHandler(f.db, storage.FactoryConfig{Environment: "test", ExtractSubject: func(context.Context) (string, bool) { return "owner", true },
		Projects: []storage.ProjectBinding{{Project: storage.Project{ID: "demo-shop", Number: "100000000001"}, OwnerSubject: "owner"},
			{Project: storage.Project{ID: "demo-other", Number: "100000000002"}, OwnerSubject: "owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.send(200, f.objects, "POST", "/storage/v1/b?project=demo-shop", `{"name": "uploads"}`)
	f.send(200, f.objects, "POST", "/storage/v1/b?project=demo-shop", `{"name": "others", "location": "us-east1"}`)
	f.send(200, f.objects, "POST", "/storage/v1/b?project=demo-other", `{"name": "theirs"}`)
	f.restart()
	return f
}

// restart makes the engine of a new process with the same state.
func (f *fixture) restart() {
	f.Helper()
	var err error
	f.Engine, err = New(f.db, Config{Environment: "test", Started: func() {},
		Project: "demo-shop", Owner: "owner", Locations: []string{"us", "us-east1"}, Now: func() time.Time { return f.now },
		Subject: func(context.Context) (string, bool) { return f.subject, true },
		Exists:  func(_ *sql.Tx, location, id string) (bool, error) { return location+id == "us-central1greet", nil },
		Start: func(_ *sql.Tx, location, id, event string) error {
			if f.refuse == nil {
				f.events = append(f.events, event)
			}
			return f.refuse
		},
		Call: func(_ context.Context, _, _ string, event Event) Outcome { return f.called(event) }})
	if err == nil {
		err = f.Watch()
	}
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) send(code int, to http.Handler, method, path, body string) string {
	f.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	to.ServeHTTP(w, r)
	if w.Code != code {
		f.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
	}
	return w.Body.String()
}

func (f *fixture) call(code int, method, path string, body dict) dict {
	f.Helper()
	text := ""
	if body != nil {
		raw, _ := json.Marshal(body)
		text = string(raw)
	}
	var reply dict
	if err := json.Unmarshal([]byte(f.send(code, f.Handler(path), method, path, text)), &reply); err != nil {
		f.Fatal(err)
	}
	return reply
}

func (f *fixture) upload(name, data string) {
	f.Helper()
	f.send(200, f.objects, "POST", "/upload/storage/v1/b/uploads/o?uploadType=media&name="+name, data)
}

// drain delivers what is due and returns how many deliveries there were.
func (f *fixture) drain(kind string) (count int) {
	f.Helper()
	for {
		delivered, err := f.deliver(f.Context(), kind)
		if err != nil {
			f.Fatal(err)
		}
		if !delivered {
			return count
		}
		count++
	}
}

func (f *fixture) waiting() (count int) {
	f.Helper()
	if err := f.db.QueryRow("SELECT COUNT(*) FROM gcp_eventarc_deliveries").Scan(&count); err != nil {
		f.Fatal(err)
	}
	return count
}

func trigger1(eventType, bucket string) dict {
	return dict{"eventFilters": []dict{{"attribute": "type", "value": eventType}, {"attribute": "bucket", "value": bucket}},
		"destination": dict{"workflow": "projects/demo-shop/locations/us-central1/workflows/greet"}, "labels": dict{"team": "a"}}
}

func TestChangesOfObjectsReachAWorkflow(t *testing.T) {
	f := newFixture(t)
	f.upload("before.txt", "x")
	for id, eventType := range map[string]string{"made": finalized, "gone": typePrefix + "deleted", "marked": typePrefix + "metadataUpdated"} {
		reply := f.call(200, "POST", base+"triggers?triggerId="+id, trigger1(eventType, "uploads"))
		if made := reply["response"].(dict); reply["done"] != true || made["uid"] == nil || made["etag"] == nil || made["destination"].(dict)["workflow"] == nil {
			t.Fatal(reply)
		}
	}
	f.upload("a%2Fb%20%C3%A9.txt", "one")
	f.send(200, f.objects, "PATCH", "/storage/v1/b/uploads/o/a%2Fb%20%C3%A9.txt", `{"metadata": {"k": "v"}}`)
	f.upload("a%2Fb%20%C3%A9.txt", "three")
	f.send(204, f.objects, "DELETE", "/storage/v1/b/uploads/o/a%2Fb%20%C3%A9.txt", "")
	// A change that fails leaves no event.
	f.send(412, f.objects, "POST", "/upload/storage/v1/b/uploads/o?uploadType=media&name=before.txt&ifGenerationMatch=0", "x")
	// The events wait for the next process.
	f.restart()
	if n := f.drain("workflows"); n != 5 || f.waiting() != 0 {
		t.Fatal(n, f.waiting())
	}
	got := []string{}
	for _, text := range f.events {
		var event struct {
			Data                                                                  map[string]any
			ID, Source, Specversion, Subject, Type, Time, Bucket, DataContentType string
		}
		if err := json.Unmarshal([]byte(text), &event); err != nil {
			t.Fatal(err)
		}
		if event.Source != "//storage.googleapis.com/projects/_/buckets/uploads" || event.Subject != "objects/a/b é.txt" || event.Specversion != "1.0" || event.ID == "" ||
			event.DataContentType != "application/json" || event.Bucket != "uploads" || event.Data["name"] != "a/b é.txt" || event.Data["bucket"] != "uploads" {
			t.Error(text)
		}
		if _, err := time.Parse(time.RFC3339Nano, event.Time); err != nil {
			t.Error(err)
		}
		got = append(got, fmt.Sprint(strings.TrimPrefix(event.Type, typePrefix), event.Data["size"], event.Data["metageneration"], event.Data["metadata"], event.Data["timeDeleted"] != nil))
	}
	if want := "[finalized31<nil> false metadataUpdated32map[k:v] false deleted32map[k:v] true finalized51<nil> false deleted51<nil> true]"; fmt.Sprint(got) != want {
		t.Errorf("%v, want %s", got, want)
	}
}

func TestTriggers(t *testing.T) {
	f := newFixture(t)
	path := base + "triggers?triggerId=made"
	with := func(change func(t dict)) dict {
		body := trigger1(finalized, "uploads")
		change(body)
		return body
	}
	filters := func(all ...dict) dict { return with(func(t dict) { t["eventFilters"] = all }) }
	kind, bucket := dict{"attribute": "type", "value": finalized}, dict{"attribute": "bucket", "value": "uploads"}
	for want, body := range map[string]dict{
		"filter for the attribute type":       filters(bucket),
		"filter for the attribute bucket":     filters(kind),
		"needs one value":                     filters(kind, bucket, bucket),
		`no filter for the attribute "name"`:  filters(kind, bucket, dict{"attribute": "name", "value": "x"}),
		"a filter has no operator":            filters(kind, dict{"attribute": "bucket", "value": "up*", "operator": "match-path-pattern"}),
		"does not deliver events of the type": trigger1("google.cloud.pubsub.topic.v1.messagePublished", "uploads"),
		"keep no older versions":              trigger1(typePrefix+"archived", "uploads"),
		"There is no event type":              trigger1("google.storage.object.finalize", "uploads"),
		`bucket "missing" does not exist`:     trigger1(finalized, "missing"),
		`bucket "theirs" does not exist`:      trigger1(finalized, "theirs"),
		`"others" is in us-east1`:             trigger1(finalized, "others"),
		"destination.workflow must be":        with(func(t dict) { t["destination"] = dict{} }),
		"locations/us-central1/workflows/absent": with(func(t dict) {
			t["destination"] = dict{"workflow": "projects/demo-shop/locations/us-central1/workflows/absent"}
		}),
		"Give the function an eventTrigger": with(func(t dict) {
			t["destination"] = dict{"cloudFunction": "projects/demo-shop/locations/us-central1/functions/f"}
		}),
		"destination.cloudRun":            with(func(t dict) { t["destination"] = dict{"cloudRun": dict{"service": "s"}} }),
		"destination.httpEndpoint":        with(func(t dict) { t["destination"] = dict{"httpEndpoint": dict{"uri": "http://10.0.0.1"}} }),
		"serviceAccount":                  with(func(t dict) { t["serviceAccount"] = "a@example.com" }),
		"only for Cloud Run destinations": with(func(t dict) { t["retryPolicy"] = dict{"maxAttempts": 1} }),
		"only as application/json":        with(func(t dict) { t["eventDataContentType"] = "application/protobuf" }),
	} {
		if reply := f.call(400, "POST", path, body)["error"].(dict); reply["status"] != "INVALID_ARGUMENT" || !strings.Contains(reply["message"].(string), want) {
			t.Errorf("%v, want %s", reply, want)
		}
	}
	f.call(400, "POST", base+"triggers?triggerId=Upper", trigger1(finalized, "uploads"))
	f.call(200, "POST", path, trigger1(finalized, "uploads"))
	f.call(409, "POST", path, trigger1(finalized, "uploads"))
	f.call(501, "GET", base+"channels", nil)
	f.call(501, "GET", base+"pipelines", nil)

	name := base + "triggers/made"
	before := f.call(200, "GET", name, nil)
	delete(before, "etag")
	f.now = f.now.Add(time.Second)
	f.call(400, "PATCH", name, dict{"name": before["name"]})
	f.call(400, "PATCH", name, dict{"eventFilters": trigger1(typePrefix+"deleted", "uploads")["eventFilters"]})
	f.call(200, "PATCH", name, before) // What get returns can be sent back.
	after := f.call(200, "PATCH", name, dict{"labels": dict{"team": "b"}})["response"].(dict)
	if after["labels"].(dict)["team"] != "b" || fmt.Sprint(after["eventFilters"]) != fmt.Sprint(before["eventFilters"]) || after["updateTime"] == before["updateTime"] || after["uid"] != before["uid"] {
		t.Error(after, before)
	}
	f.call(409, "DELETE", name+"?etag=old", nil)
	f.upload("a", "x")
	f.call(200, "DELETE", name+"?etag="+after["etag"].(string), nil)
	if f.waiting() != 0 {
		t.Error("deliveries of a deleted trigger wait")
	}
	f.call(404, "GET", name, nil)

	if all := f.call(200, "GET", base+"providers", nil)["providers"].([]any); len(all) != 1 || len(all[0].(dict)["eventTypes"].([]any)) != 3 {
		t.Error(all)
	}
	f.call(404, "GET", base+"providers/pubsub.googleapis.com", nil)
	if got := f.call(200, "GET", base+"operations", nil)["operations"].([]any); len(got) != 4 || got[0].(dict)["metadata"].(dict)["verb"] != "delete" {
		t.Error(got)
	}
	for i := range maxTriggers {
		f.call(200, "POST", fmt.Sprintf("%striggers?triggerId=t%d", base, i), trigger1(finalized, "uploads"))
	}
	f.call(429, "POST", path, trigger1(finalized, "uploads"))
	f.subject = "someone"
	f.call(403, "GET", name, nil)
}

// A delivery that fails is repeated with growing delays for a day. One for a
// function without retries is not.
func TestRetries(t *testing.T) {
	f := newFixture(t)
	f.call(200, "POST", base+"triggers?triggerId=made", trigger1(finalized, "uploads"))
	f.refuse = rest.Exhausted("too many")
	f.upload("a", "x")
	start := f.now
	delays := []string{}
	for f.waiting() == 1 && len(delays) < 1000 {
		if f.drain("workflows") != 1 {
			t.Fatal("nothing is due")
		}
		var due int64
		if err := f.db.QueryRow("SELECT COALESCE(MAX(due),0) FROM gcp_eventarc_deliveries").Scan(&due); err != nil {
			t.Fatal(err)
		}
		if due == 0 {
			break
		}
		if got := f.call(200, "GET", base+"triggers/made", nil)["conditions"].(dict)["delivery"].(dict); got["code"] != "RESOURCE_EXHAUSTED" || !strings.Contains(got["message"].(string), "is delivered again at") {
			t.Fatal(got)
		}
		next := time.UnixMilli(due + 1)
		delays, f.now = append(delays, next.Sub(f.now).Round(time.Second).String()), next
	}
	if got := strings.Join(delays[:8], " "); got != "10s 20s 40s 1m20s 2m40s 5m20s 10m0s 10m0s" || f.now.Sub(start) < 23*time.Hour || f.now.Sub(start) > 24*time.Hour || f.waiting() != 0 {
		t.Error(got, f.now.Sub(start), f.waiting())
	}

	bind := func(once bool) string {
		var name string
		err := f.region.Transact(t.Context(), func(tx *sql.Tx) (err error) {
			if err = f.Unbind(tx, "us-central1", "seen"); err == nil {
				name, err = f.Bind(tx, Binding{Location: "us", Bucket: "uploads", Type: finalized, At: "us-central1", Function: "seen", Once: once})
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return Prefix + name
	}
	f.call(200, "DELETE", base+"triggers/made", nil)
	calls, how := 0, Outcome{Busy: true}
	f.called = func(event Event) Outcome { calls++; return how }
	name := bind(true)
	f.upload("b", "x")
	f.drain("functions")
	f.now = f.now.Add(time.Minute)
	if calls != 1 || f.waiting() != 1 || f.call(200, "GET", name, nil)["conditions"] != nil {
		t.Error("a busy function lost its event", calls, f.waiting())
	}
	how = Outcome{Code: "UNKNOWN", Problem: "500"}
	f.drain("functions")
	if got := fmt.Sprint(f.call(200, "GET", name, nil)["conditions"]); calls != 2 || f.waiting() != 0 || !strings.Contains(got, "was not delivered: 500") {
		t.Error(calls, f.waiting(), got)
	}
	// A crash during the only attempt does not repeat it.
	f.upload("c", "x")
	if err := f.region.Transact(t.Context(), func(tx *sql.Tx) error { _, _, err := f.take(tx, "functions"); return err }); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.drain("functions")
	if calls != 2 || f.waiting() != 0 {
		t.Error(calls, f.waiting())
	}
	// A stop during the call does.
	name = bind(true)
	f.upload("d", "x")
	ctx, cancel := context.WithCancel(t.Context())
	f.called = func(Event) Outcome { cancel(); return how }
	if _, err := f.deliver(ctx, "functions"); err != nil {
		t.Fatal(err)
	}
	how, f.now = Outcome{}, f.now.Add(time.Minute)
	f.called = func(event Event) Outcome { calls++; return how }
	f.drain("functions")
	if calls != 3 || f.waiting() != 0 || f.call(200, "GET", name, nil)["conditions"] != nil {
		t.Error(calls, f.waiting())
	}
	// A call that succeeded before the stop is not repeated.
	f.upload("e", "x")
	ctx, cancel = context.WithCancel(t.Context())
	f.called = func(Event) Outcome { calls++; cancel(); return how }
	if _, err := f.deliver(ctx, "functions"); err != nil || calls != 4 || f.waiting() != 0 {
		t.Error(calls, f.waiting(), err)
	}
	// A row that cannot be read goes away and does not hold up the next one.
	f.upload("damaged", "x")
	if _, err := f.db.Exec("UPDATE gcp_eventarc_deliveries SET object='{'"); err != nil {
		t.Fatal(err)
	}
	f.called = func(event Event) Outcome { calls++; return Outcome{Busy: true} }
	f.upload("next", "x")
	if _, err := f.deliver(t.Context(), "functions"); err != nil || calls != 4 || f.waiting() != 1 {
		t.Error(calls, f.waiting(), err)
	}
	if got := fmt.Sprint(f.call(200, "GET", name, nil)["conditions"]); !strings.Contains(got, "cannot read the stored event") {
		t.Error(got)
	}
	f.drain("functions")
	if calls != 5 || f.waiting() != 1 {
		t.Error(calls, f.waiting())
	}
	// Those that waited too long while the simulator was off are not delivered,
	// and the next one is looked for at once.
	f.upload("old", "x")
	f.now = f.now.Add(25 * time.Hour)
	f.drain("functions")
	if got := fmt.Sprint(f.call(200, "GET", name, nil)["conditions"]); calls != 5 || f.waiting() != 0 || !strings.Contains(got, "older than 24 hours") {
		t.Error(calls, f.waiting(), got)
	}
}

// Events that find no room are counted, and the object is stored all the same.
// The last place goes to one of two triggers for the same change.
func TestTheQueueIsBounded(t *testing.T) {
	f := newFixture(t)
	f.call(200, "POST", base+"triggers?triggerId=made", trigger1(finalized, "uploads"))
	f.call(200, "POST", base+"triggers?triggerId=second", trigger1(finalized, "uploads"))
	if _, err := f.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at)
		SELECT (SELECT MAX(seq) FROM gcp_eventarc_triggers),'','','','','' FROM n`, maxDeliveries-1); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		f.upload(fmt.Sprintf("o%d", i), "x")
	}
	for id, lost := range map[string]string{"made": "2 events were lost", "second": "3 events were lost"} {
		if got := fmt.Sprint(f.call(200, "GET", base+"triggers/"+id, nil)["conditions"]); f.waiting() != maxDeliveries || !strings.Contains(got, lost) {
			t.Error(id, f.waiting(), got)
		}
	}
}
