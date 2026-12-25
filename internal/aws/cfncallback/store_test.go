package cfncallback

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func openStore(t *testing.T, path string) (*Store, *core.Store) {
	t.Helper()
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return s, db
}

func transaction(t *testing.T, db *sql.DB, operation func(*sql.Tx) error) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = operation(tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func request(id string) Request {
	return Request{Ref: Ref{StackID: "arn:aws:cloudformation:us-east-1:000000000000:stack/Tower/57f2", RequestID: id, InvocationID: "invocation-" + id},
		Type: "Create", LogicalID: "EvidenceSeed", Deadline: time.Now().Add(10 * time.Minute).UTC()}
}

func issue(t *testing.T, s *Store, req Request) *Sink {
	t.Helper()
	var sink *Sink
	transaction(t, s.db, func(tx *sql.Tx) error {
		var err error
		sink, err = s.Issue(t.Context(), tx, req)
		return err
	})
	return sink
}

func inspect(t *testing.T, s *Store, ref Ref) Record {
	t.Helper()
	var r Record
	transaction(t, s.db, func(tx *sql.Tx) error {
		var err error
		r, err = s.Inspect(t.Context(), tx, ref)
		return err
	})
	return r
}

func response(s *Sink) map[string]any {
	return map[string]any{"StackId": s.request.StackID, "RequestId": s.request.RequestID,
		"LogicalResourceId": s.request.LogicalID, "PhysicalResourceId": "evidence/file.json", "Status": Succeeded}
}

func frame(url string, body map[string]any) []byte {
	raw, err := json.Marshal(map[string]any{"service": "cfnresponse", "operation": "Send", "responseURL": url, "response": body})
	if err != nil {
		panic(err)
	}
	return raw
}

func send(t *testing.T, s *Sink, raw []byte) bool {
	t.Helper()
	reply, err := s.Exchange(nil)(t.Context(), raw)
	if err != nil {
		t.Errorf("callback exchange: %v", err)
		return false
	}
	return bytes.Equal(reply, []byte(`{"result":{}}`))
}

func TestCallbackScopedSingleWinnerAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite")
	s, db := openStore(t, path)
	first := issue(t, s, request("request-1"))
	second := issue(t, s, request("request-2"))
	other, _ := openStore(t, "")
	foreign := issue(t, other, first.request)
	for _, pair := range [][2]*Sink{{first, second}, {first, foreign}, {foreign, first}} {
		if send(t, pair[1], frame(pair[0].ResponseURL(), response(pair[0]))) {
			t.Fatal("mismatched scoped response accepted")
		}
	}
	if inspect(t, other, foreign.request.Ref).State != Pending {
		t.Fatal("foreign row changed")
	}
	if err := db.Create("independent-while-pending", "us-east-1"); err != nil {
		t.Fatal(err)
	}

	success, failure := response(first), response(first)
	success["Data"], success["NoEcho"] = map[string]any{"written": true}, true
	failure["Status"], failure["Reason"] = Failed, "preparation failed"
	results := make(chan bool, 2)
	start := make(chan struct{})
	for _, reply := range []map[string]any{success, failure} {
		raw := frame(first.ResponseURL(), reply)
		go func() { <-start; results <- send(t, first, raw) }()
	}
	close(start)
	if a, b := <-results, <-results; a == b {
		t.Fatal("expected exactly one accepted response", a, b)
	}
	r := inspect(t, s, first.request.Ref)
	expected := success
	if r.State == Failed {
		expected = failure
	} else if r.State != Succeeded {
		t.Fatal(r.State)
	}
	body, err := json.Marshal(expected)
	if err != nil || !bytes.Equal(r.Response, body) {
		t.Fatal("winning response mismatch")
	}
	if send(t, first, frame(first.ResponseURL(), success)) {
		t.Fatal("accepted duplicate")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, _ := openStore(t, path)
	if got := inspect(t, reopened, first.request.Ref); got.State != r.State || !bytes.Equal(r.Response, got.Response) {
		t.Fatal("response lost on reopen")
	}
	if got := inspect(t, reopened, second.request.Ref); got.State != Pending || got.Response != nil || got.PhysicalID != "" || !got.Deadline.Equal(second.request.Deadline) {
		t.Fatal("wrong reopened pending request")
	}
	transaction(t, reopened.db, func(tx *sql.Tx) error { return reopened.Cancel(t.Context(), tx, second.request.Ref) })
	if inspect(t, reopened, second.request.Ref).State != Cancelled {
		t.Fatal("restart cancellation failed")
	}
}

func TestCallbackValidationRetirementAndGeneration(t *testing.T) {
	s, _ := openStore(t, "")
	req := request("r1")
	sink := issue(t, s, req)
	for name, value := range map[string]any{"StackId": "another", "RequestId": "other", "LogicalResourceId": "Other", "PhysicalResourceId": "", "Status": "PENDING", "Reason": true, "Data": []any{}, "NoEcho": "true", "Extra": 123} {
		r := response(sink)
		r[name] = value
		if send(t, sink, frame(sink.ResponseURL(), r)) {
			t.Fatalf("%s accepted", name)
		}
	}
	r := response(sink)
	r["Status"] = Failed
	if send(t, sink, frame(sink.ResponseURL(), r)) {
		t.Fatal("accepted FAILED without Reason")
	}
	for _, pid := range []string{strings.Repeat("a", 1025), "bad\x00id"} {
		r := response(sink)
		r["PhysicalResourceId"] = pid
		if send(t, sink, frame(sink.ResponseURL(), r)) {
			t.Fatal("accepted invalid physical ID")
		}
	}
	r = response(sink)
	r["Data"] = map[string]any{"padding": strings.Repeat("x", 4096)}
	if send(t, sink, frame(sink.ResponseURL(), r)) {
		t.Fatal("oversized response")
	}
	for _, raw := range [][]byte{[]byte("[]"), []byte(`{"service":"cfnresponse","service":"cfnresponse"}`),
		frame(sink.ResponseURL()+"x", response(sink)), bytes.Replace(frame(sink.ResponseURL(), response(sink)), []byte("evidence/file.json"), []byte(`bad\ud800`), 1)} {
		if send(t, sink, raw) {
			t.Fatal("invalid callback frame accepted")
		}
	}
	transaction(t, s.db, func(tx *sql.Tx) error {
		if _, err := s.Issue(t.Context(), tx, req); !errors.Is(err, ErrCannotIssue) {
			t.Fatal("duplicate issue", err)
		}
		if err := s.Retire(t.Context(), tx, req.Ref); !errors.Is(err, ErrNotTerminal) {
			t.Fatal("retired pending", err)
		}
		return nil
	})
	if inspect(t, s, req.Ref).State != Pending {
		t.Fatal("invalid request consumed capability")
	}
	if !send(t, sink, frame(sink.ResponseURL(), response(sink))) {
		t.Fatal("valid callback rejected")
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Retire(t.Context(), tx, req.Ref); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if inspect(t, s, req.Ref).State != Succeeded {
		t.Fatal("rolled-back retirement lost response")
	}
	transaction(t, s.db, func(tx *sql.Tx) error {
		if err := s.Cancel(t.Context(), tx, req.Ref); !errors.Is(err, ErrNotPending) {
			t.Fatal("cancelled completed request", err)
		}
		if err := s.Retire(t.Context(), tx, req.Ref); err != nil {
			return err
		}
		_, err := s.Inspect(t.Context(), tx, req.Ref)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("retired row still present", err)
		}
		return nil
	})
	reissued := issue(t, s, req)
	if send(t, sink, frame(sink.ResponseURL(), response(sink))) || inspect(t, s, req.Ref).State != Pending {
		t.Fatal("retired authority consumed replacement")
	}
	if !send(t, reissued, frame(reissued.ResponseURL(), response(reissued))) {
		t.Fatal("new authority rejected")
	}
}

func TestCallbackDeadlineAndCancellationRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite")
	s, db := openStore(t, path)
	a, b, c, d := issue(t, s, request("expires")), issue(t, s, request("cancel")), issue(t, s, request("race")), issue(t, s, request("inspect-expires"))
	raced := c.request.Ref
	outcomes := make(chan bool, 2)
	start := make(chan struct{})
	go func() { <-start; outcomes <- send(t, c, frame(c.ResponseURL(), response(c))) }()
	go func() {
		<-start
		tx, err := s.db.Begin()
		if err != nil {
			t.Error(err)
			outcomes <- false
			return
		}
		defer tx.Rollback()
		err = s.Cancel(t.Context(), tx, raced)
		if err == nil {
			err = tx.Commit()
		} else if !errors.Is(err, ErrNotPending) {
			t.Error(err)
		}
		outcomes <- err == nil
	}()
	close(start)
	if x, y := <-outcomes, <-outcomes; x == y {
		t.Fatal("cancel/send winners", x, y)
	}
	transaction(t, s.db, func(tx *sql.Tx) error { return s.Cancel(t.Context(), tx, b.request.Ref) })
	if send(t, b, frame(b.ResponseURL(), response(b))) {
		t.Fatal("accepted after cancellation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.Exchange(nil)(ctx, frame(a.ResponseURL(), response(a))); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored invocation cancellation", err)
	}
	s.now = func() time.Time { return d.request.Deadline }
	if send(t, a, frame(a.ResponseURL(), response(a))) {
		t.Fatal("accepted expired response")
	}
	if got := inspect(t, s, d.request.Ref); got.State != Expired || got.Response != nil {
		t.Fatal("deadline reconciliation", got.State)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, _ := openStore(t, path)
	for _, x := range []struct {
		s     *Sink
		state string
	}{{a, Expired}, {b, Cancelled}, {d, Expired}} {
		got := inspect(t, reopened, x.s.request.Ref)
		if got.State != x.state || got.Response != nil {
			t.Fatal("terminal state after restart", got.State)
		}
	}
	after := inspect(t, reopened, raced)
	if (after.State != Cancelled && after.State != Succeeded) || (after.State == Cancelled) != (after.Response == nil) {
		t.Fatal("invalid race result", after.State)
	}
}

func TestCallbackRequestBoundsAndPhysicalIdentity(t *testing.T) {
	s, _ := openStore(t, "")
	req := request("sample")
	for name, change := range map[string]func(*Request){
		"stack": func(r *Request) { r.StackID = "other" }, "logical": func(r *Request) { r.LogicalID = "1test" },
		"request": func(r *Request) { r.RequestID = "" }, "invocation": func(r *Request) { r.InvocationID = "bad scope" },
		"deadline":  func(r *Request) { r.Deadline = time.Now().Add(-time.Second) },
		"unbounded": func(r *Request) { r.Deadline = time.Now().Add(2 * time.Hour) },
		"type":      func(r *Request) { r.Type = "Unknown" }, "create-physical": func(r *Request) { r.PhysicalID = "old" },
		"delete-missing": func(r *Request) { r.Type = "Delete" },
	} {
		r := req
		change(&r)
		transaction(t, s.db, func(tx *sql.Tx) error {
			_, err := s.Issue(t.Context(), tx, r)
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s accepted: %v", name, err)
			}
			return nil
		})
	}
	req.Type, req.PhysicalID = "Delete", "old"
	sink := issue(t, s, req)
	// The deadline is first the one of the queue, then the one of the answer.
	s.now = func() time.Time { return req.Deadline.Add(-time.Second) }
	if err := s.Start(t.Context(), req.Ref, 2*time.Hour); !errors.Is(err, ErrInvalid) {
		t.Fatal("unbounded start", err)
	}
	if err := s.Start(t.Context(), req.Ref, time.Minute); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return req.Deadline.Add(time.Second) }
	r := response(sink)
	r["Reason"] = nil
	// The AWS module sends these on Delete too, with the log stream as the ID.
	r["PhysicalResourceId"], r["Data"], r["NoEcho"] = "2026/12/24/[$LATEST]stream", map[string]any{}, false
	if !send(t, sink, frame(sink.ResponseURL(), r)) {
		t.Fatal("valid Delete rejected")
	}
	if got := inspect(t, s, req.Ref); got.PhysicalID != "old" {
		t.Fatal("an answer changed the ID that is deleted", got.PhysicalID)
	}
	if err := s.Start(t.Context(), req.Ref, time.Minute); !errors.Is(err, ErrNotPending) {
		t.Fatal("started an answered request", err)
	}
	s.now = time.Now
	req = request("replace")
	req.Type, req.PhysicalID = "Update", "old"
	sink = issue(t, s, req)
	r = response(sink)
	r["PhysicalResourceId"], r["Data"] = strings.Repeat("z", 1024), nil
	r["Reason"] = ""
	base, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	r["Reason"] = strings.Repeat("x", maxResponseBytes-len(base)+1)
	if send(t, sink, frame(sink.ResponseURL(), r)) {
		t.Fatal("accepted 4097-byte response")
	}
	r["Reason"] = strings.Repeat("x", maxResponseBytes-len(base))
	if !send(t, sink, frame(sink.ResponseURL(), r)) {
		t.Fatal("refused bounded 4096-byte replacement")
	}
	if got := inspect(t, s, req.Ref); got.PhysicalID != "old" || len(got.Response) != 4096 || !bytes.Contains(got.Response, []byte(strings.Repeat("z", 1024))) {
		t.Fatal("lost original or proposed replacement physical ID")
	}
}

func TestCallbackStorageFailureAndAtomicIssue(t *testing.T) {
	s, db := openStore(t, "")
	req := request("rolled-back")
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sink, err := s.Issue(t.Context(), tx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if send(t, sink, frame(sink.ResponseURL(), response(sink))) {
		t.Fatal("uncommitted scope accepted")
	}
	transaction(t, s.db, func(tx *sql.Tx) error {
		_, err := s.Inspect(t.Context(), tx, req.Ref)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("rolled back request visible", err)
		}
		return nil
	})
	sink = issue(t, s, req)
	wrong := req.Ref
	wrong.InvocationID = "other-invocation"
	transaction(t, s.db, func(tx *sql.Tx) error {
		if err := s.Cancel(t.Context(), tx, wrong); !errors.Is(err, ErrNotPending) {
			t.Fatal("wrong invocation cancelled actual request", err)
		}
		return nil
	})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.Exchange(nil)(t.Context(), frame(sink.ResponseURL(), response(sink))); err == nil {
		t.Fatal("closed storage reported success")
	}
}
