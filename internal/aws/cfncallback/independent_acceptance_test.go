package cfncallback

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The complete encoded response (including UTF-8) determines the 4096-byte
// bound. A rejected larger message must leave the sole valid send available.
func TestIndependentCallbackExactWireBoundary(t *testing.T) {
	store, _ := openStore(t, "")
	sink := issue(t, store, request("boundary"))
	body := response(sink)
	body["NoEcho"] = true
	body["Data"] = map[string]any{"text": "京都"}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	exact := "京都" + strings.Repeat("x", 4096-len(raw))
	body["Data"] = map[string]any{"text": exact + "x"}
	if send(t, sink, frame(sink.ResponseURL(), body)) {
		t.Fatal("4097 encoded response bytes accepted")
	}
	if inspect(t, store, sink.request.Ref).State != Pending {
		t.Fatal("oversize response consumed request")
	}
	body["Data"] = map[string]any{"text": exact}
	raw, err = json.Marshal(body)
	if err != nil || len(raw) != 4096 {
		t.Fatal("independent fixture length", len(raw), err)
	}
	if !send(t, sink, frame(sink.ResponseURL(), body)) {
		t.Fatal("4096 encoded response bytes refused")
	}
	got := inspect(t, store, sink.request.Ref)
	if got.State != Succeeded || !bytes.Equal(got.Response, raw) {
		t.Fatal("accepted private response changed")
	}
}

// The host's one actual SQLite connection is occupied until after the issued
// deadline. A send already waiting for the connection must be rejected.
func TestIndependentCallbackDeadlineDuringWriterWait(t *testing.T) {
	store, _ := openStore(t, "")
	req := request("waiting")
	sink := issue(t, store, req)
	holding, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holding.Rollback()
	oldWaits := store.db.Stats().WaitCount
	result := make(chan []byte, 1)
	fail := make(chan error, 1)
	go func() {
		r, err := sink.Exchange(nil)(context.Background(), frame(sink.ResponseURL(), response(sink)))
		if err != nil {
			fail <- err
			return
		}
		result <- r
	}()
	stop := time.Now().Add(2 * time.Second)
	for store.db.Stats().WaitCount == oldWaits && time.Now().Before(stop) {
		time.Sleep(time.Millisecond)
	}
	if store.db.Stats().WaitCount == oldWaits {
		t.Fatal("test failed to observe waiting native SQLite send")
	}
	store.now = func() time.Time { return req.Deadline.Add(time.Nanosecond) }
	if err := holding.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case reply := <-result:
		if !bytes.Contains(reply, []byte("CallbackClosed")) {
			t.Fatal("late waiting send returned success")
		}
	case e := <-fail:
		t.Fatal(e)
	case <-time.After(2 * time.Second):
		t.Fatal("send stayed blocked after database became available")
	}
	transaction(t, store.db, func(tx *sql.Tx) error {
		record, err := store.Inspect(t.Context(), tx, req.Ref)
		if err != nil || record.State != Expired || len(record.Response) != 0 {
			t.Fatal("late send populated response", record.State, err)
		}
		return nil
	})
}
