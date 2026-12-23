package catalog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// nativeCall runs a handler as a natively served service does.
func nativeCall(h *harness, handler func(http.ResponseWriter)) *httptest.ResponseRecorder {
	h.t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("PUT", "/practice", nil)
	func() {
		w, done := h.engine.AuditNative(recorder, request, "defender", NativeCall{Source: "s3.amazonaws.com", Name: "PutBucketPublicAccessBlock", Region: "us-east-1",
			Resources: []NativeResource{{Type: "AWS::S3::Bucket", Name: "practice"}}})
		defer done()
		handler(w)
	}()
	return recorder
}

// The database has one connection: an event that did not wait for the open
// transaction of its handler would stop the request forever.
func TestCloudTrailStoresANativeEventAfterTheHandlerTransaction(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	recorder := nativeCall(h, func(w http.ResponseWriter) {
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		w.Header().Set("X-Amz-Request-Id", "request-1")
		w.WriteHeader(http.StatusAccepted)
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("first "))
		_, _ = w.Write([]byte("second"))
		if n := recorderBytes(w); n != 0 {
			t.Errorf("%d bytes were sent before the event was stored", n)
		}
	})
	if recorder.Code != http.StatusAccepted || recorder.Body.String() != "first second" || recorder.Header().Get("X-Amz-Request-Id") != "request-1" || recorder.Header().Get("X-Amzn-RequestId") != "" {
		t.Fatalf("response %d %q %v", recorder.Code, recorder.Body, recorder.Header())
	}
	events := lookup(h, map[string]any{})
	if len(events) != 1 {
		t.Fatalf("events %v", events)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(str(events[0]["CloudTrailEvent"])), &record); err != nil || record["requestID"] != "request-1" || record["requestParameters"] != nil {
		t.Fatalf("record %v %v", record, err)
	}
}

func recorderBytes(w http.ResponseWriter) int {
	return w.(*nativeAuditWriter).ResponseWriter.(*httptest.ResponseRecorder).Body.Len()
}

func TestCloudTrailDoesNotRecordAFailedNativeCall(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	for _, status := range []int{500, 501, 503} {
		if got := nativeCall(h, func(w http.ResponseWriter) { w.WriteHeader(status) }); got.Code != status {
			t.Fatalf("status %d, want %d", got.Code, status)
		}
	}
	func() {
		defer func() {
			if recover() != "broken handler" {
				t.Error("the panic of the handler was lost")
			}
		}()
		nativeCall(h, func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			panic("broken handler")
		})
	}()
	if n := eventRows(t, h.db); n != 0 {
		t.Fatalf("%d events", n)
	}
	// An event that cannot be stored leaves the response as it is.
	if _, err := h.db.Exec("DROP TABLE aws_cloudtrail_events"); err != nil {
		t.Fatal(err)
	}
	if got := nativeCall(h, func(w http.ResponseWriter) { _, _ = w.Write([]byte("done")) }); got.Code != http.StatusOK || got.Body.String() != "done" {
		t.Fatalf("response %d %q", got.Code, got.Body)
	}
}

// Without an event history the handler writes to the client directly, and the
// notes about its request are ignored.
func TestCloudTrailLeavesNativeCallsAloneWithoutAHistory(t *testing.T) {
	h := newHarness(t, awsConfig)
	for name, engine := range map[string]*Engine{"no engine": nil, "no CloudTrail": h.engine} {
		recorder := httptest.NewRecorder()
		w, done := engine.AuditNative(recorder, httptest.NewRequest("PUT", "/", nil), "defender", NativeCall{})
		if w != http.ResponseWriter(recorder) {
			t.Errorf("%s: the response is wrapped", name)
		}
		NoteError(w, "Code", "message")
		NoteParameter(w, "name", "value")
		done()
		if len(recorder.Header()) != 0 {
			t.Errorf("%s: headers %v", name, recorder.Header())
		}
	}
}

// A database of the previous release has no column for the resources. Its
// events stay readable, and new events are stored next to them.
func TestCloudTrailReadsEventsStoredBeforeResourcesWereRecorded(t *testing.T) {
	h := newTrailHarness(t, cloudTrail)
	expect(t, h.json1("cloudtrail", "ListTrails", map[string]any{}), 200, "")
	if _, err := h.db.Exec("ALTER TABLE aws_cloudtrail_events DROP COLUMN resources"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		engine, err := New(h.db, h.engine.cfg, []*Service{cloudTrail})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	nativeCall(h, func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) })
	events := lookup(h, map[string]any{})
	if got := eventNames(events); got != "PutBucketPublicAccessBlock,ListTrails" {
		t.Fatalf("events %s", got)
	}
	if len(events[1]["Resources"].([]any)) != 0 || len(events[0]["Resources"].([]any)) != 1 {
		t.Fatalf("resources %v and %v", events[1]["Resources"], events[0]["Resources"])
	}
}
