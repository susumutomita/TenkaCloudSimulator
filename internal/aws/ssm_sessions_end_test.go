package aws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// anotherParticipant signs a request with a different session of the same role.
func anotherParticipant(r *http.Request) *http.Request {
	authority, _ := STSAuthorityFromContext(r.Context())
	key, _ := r.Context().Value(sdkSessionKeyContextKey{}).(string)
	authority.mu.Lock()
	defer authority.mu.Unlock()
	other := authority.sessions[key]
	other.identity.UserID = "ROLE:bob"
	other.credentials.AccessKeyID = "TCSIM-other-session"
	authority.sessions["TCSIM-other-session"] = other
	ctx := context.WithValue(r.Context(), sdkIdentityContextKey{}, other.identity)
	return r.WithContext(context.WithValue(ctx, sdkSessionKeyContextKey{}, "TCSIM-other-session"))
}

// The relay serves one session per instance. A session that is over or that
// nobody uses any more gives way to the next one, and one in use does not.
func TestSessionNextStartOnTheSameInstance(t *testing.T) {
	open := func(t *testing.T, s *SSMSessionStore, r *http.Request, session SSMSessionResponse) *SSMSessionChannel {
		t.Helper()
		channel, err := s.OpenDataChannel(r, session.SessionID, session.TokenValue)
		if err != nil {
			t.Fatal(err)
		}
		return channel
	}
	longAgo := func(s *SSMSessionStore, session SSMSessionResponse) {
		e := s.entries[session.SessionID]
		e.mu.Lock()
		defer e.mu.Unlock()
		e.detachedAt = time.Now().Add(-ssmSessionReturnTime)
	}
	for name, c := range map[string]struct {
		before func(*testing.T, *SSMSessionStore, *http.Request, *memorySessionBackend, SSMSessionResponse)
		other  bool
		busy   bool
		state  string
	}{
		"terminal in use": {busy: true, before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			open(t, s, r, first)
		}},
		"terminal of another participant in use": {other: true, busy: true, before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			longAgo(s, first)
			open(t, s, r, first)
		}},
		"closed tab": {state: "terminated", before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			_ = open(t, s, r, first).Close()
		}},
		"closed tab, silent guest": {state: "failed", before: func(t *testing.T, s *SSMSessionStore, r *http.Request, b *memorySessionBackend, first SSMSessionResponse) {
			b.noExit.Store(true)
			_ = open(t, s, r, first).Close()
		}},
		"just closed by another participant": {other: true, busy: true, before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			_ = open(t, s, r, first).Close()
		}},
		"closed by another participant": {other: true, state: "terminated", before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			_ = open(t, s, r, first).Close()
			longAgo(s, first)
		}},
		"page left while it reconnected": {state: "terminated", before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			channel, e := open(t, s, r, first), s.entries[first.SessionID]
			authority, _ := STSAuthorityFromContext(r.Context())
			key, _ := r.Context().Value(sdkSessionKeyContextKey{}).(string)
			authority.mu.Lock()
			session := authority.sessions[key]
			session.validate = func(ctx context.Context) error { return ctx.Err() }
			authority.sessions[key] = session
			authority.mu.Unlock()
			ctx, leave := context.WithCancel(r.Context())
			e.channelGate.RLock() // Input that is still on its way.
			done := make(chan error)
			go func() {
				_, err := s.Resume(r.WithContext(ctx), "us-east-1", first.SessionID)
				done <- err
			}()
			for !e.isIn("resuming") {
				time.Sleep(time.Millisecond)
			}
			leave()
			e.channelGate.RUnlock()
			if err := <-done; err == nil {
				t.Fatal("resumed for a page that has gone")
			}
			_ = channel.Close()
		}},
		"exit in the shell": {state: "terminated", before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			channel := open(t, s, r, first)
			if err := channel.Input([]byte("exit\n")); err != nil {
				t.Fatal(err)
			}
			if _, err := channel.Next(); err == nil {
				t.Fatal("output after exit")
			}
		}},
		"expired sign-in": {before: func(t *testing.T, s *SSMSessionStore, r *http.Request, _ *memorySessionBackend, first SSMSessionResponse) {
			open(t, s, r, first)
			s.entries[first.SessionID].cancelLifetime()
			for s.entries[first.SessionID].driver.Active() {
				time.Sleep(time.Millisecond)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, r, b := memorySessionFixture(t)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
			first, err := s.Start(r, "us-east-1", "i-own", "")
			if err != nil {
				t.Fatal(err)
			}
			c.before(t, s, r, b, first)
			next := r
			if c.other {
				next = anotherParticipant(r)
			}
			second, err := s.Start(next, "us-east-1", "i-own", "")
			if c.busy {
				if !errors.Is(err, ErrSSMSessionBusy) || b.opens != 1 || !s.entries[first.SessionID].driver.Active() {
					t.Fatal("session in use was not kept", err, b.opens)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b.noExit.Store(false)
			channel := open(t, s, next, second)
			if err = channel.Input([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			if out, err := channel.Next(); err != nil || string(out) != "hello" {
				t.Fatal("new session does not work", string(out), err)
			}
			var state string
			// The guest may still confirm the end of a session that just expired.
			if err = s.db.QueryRow("SELECT state FROM aws_ssm_sessions WHERE id=?", first.SessionID).Scan(&state); err != nil || c.state != "" && state != c.state || state != "terminated" && state != "failed" {
				t.Fatal("record of the first session", state, err)
			}
			if _, err = s.Resume(r, "us-east-1", first.SessionID); err == nil {
				t.Fatal("ended session resumed")
			}
			if err = s.Shutdown(ctx); err != nil {
				t.Fatal("ended session became a debt of the shutdown", err)
			}
		})
	}
}

// Sessions that are over make room at the quota, also those of an earlier process.
func TestSessionQuotaCountsOnlyLiveSessions(t *testing.T) {
	s, r, b := memorySessionFixture(t)
	for i := range ssmSessionQuota {
		if _, err := s.db.Exec(`INSERT INTO aws_ssm_sessions VALUES(?,?,?,?,?,?,?,?)`, fmt.Sprint("old-", i), "us-east-1", "stack-one", "i-own", "ROLE:alice", "ref", "connected", i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Start(r, "us-east-1", "i-own", ""); err == nil {
		t.Fatal("quota of live sessions ignored")
	}
	s, err := NewSSMSessionStore(s.db, b, s.base)
	if err != nil {
		t.Fatal(err)
	}
	for i := range ssmSessionQuota {
		id := fmt.Sprint("over-", i)
		s.entries[id] = &ssmLiveSession{id: id, state: "terminated", deadline: time.Unix(int64(i), 0)}
	}
	if _, err = s.Start(r, "us-east-1", "i-own", ""); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err = s.db.QueryRow(`SELECT count(*) FROM aws_ssm_sessions WHERE id<>'old-0'`).Scan(&rows); err != nil || rows != ssmSessionQuota {
		t.Fatal("the oldest record was not the one removed", rows, err)
	}
	if s.entries["over-0"] != nil || len(s.entries) != ssmSessionQuota {
		t.Fatal("the oldest session was not the one forgotten", len(s.entries))
	}
	// A shell that ended itself on another instance makes room too.
	for id, e := range s.entries {
		if e.driver == nil {
			e.state = "starting"
			continue
		}
		e.driver.Revoke()
		for e.driver.Active() {
			time.Sleep(time.Millisecond)
		}
		e.target.InstanceID = "i-other"
		if _, err = s.db.Exec(`UPDATE aws_ssm_sessions SET instance_id='i-other' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Start(r, "us-east-1", "i-own", ""); err != nil {
		t.Fatal(err)
	}
}

func (e *ssmLiveSession) isIn(state string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == state
}
