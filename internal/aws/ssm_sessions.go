package aws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

// Target and private channel are supplied only by the retained VM owner, never
// by request properties. Resolve must bind the current stack/instance incarnation.
type SSMSessionTarget struct{ Region, StackID, InstanceID string }
type SSMSessionBackend interface {
	ResolveSessionTarget(context.Context, string, string) (SSMSessionTarget, error)
	OpenSessionChannel(context.Context, SSMSessionTarget) (*guestsession.Driver, error)
}
type SSMSessionStore struct {
	db      *sql.DB
	backend SSMSessionBackend
	base    string
	mu      sync.Mutex
	entries map[string]*ssmLiveSession
	closed  bool
}
type ssmLiveSession struct {
	mu             sync.Mutex
	channelGate    sync.RWMutex
	id, region     string
	owner          ssmSessionCaller
	target         SSMSessionTarget
	driver         *guestsession.Driver
	cancelLifetime context.CancelFunc
	deadline       time.Time
	token          [32]byte
	tokenExpires   time.Time
	tokenUsed      bool
	generation     uint64
	channelCancel  context.CancelFunc
	attached       bool      // A browser or an SDK client holds the data channel.
	detachedAt     time.Time // Since when nobody holds it.
	stream         SSMDataStream
	taking         chan ssmOutput // what the driver gives next; used under channelGate
	state          string
}
type SSMSessionResponse struct {
	SessionID  string `json:"SessionId"`
	StreamURL  string `json:"StreamUrl"`
	TokenValue string `json:"TokenValue"`
}

func NewSSMSessionStore(db *sql.DB, backend SSMSessionBackend, streamBaseURL string) (*SSMSessionStore, error) {
	u, err := url.Parse(streamBaseURL)
	if db == nil || backend == nil || err != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("configured private guest backend and channel URL required")
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS aws_ssm_sessions(id TEXT PRIMARY KEY,region TEXT NOT NULL,stack_id TEXT NOT NULL,instance_id TEXT NOT NULL,owner_tag TEXT NOT NULL,owner_ref TEXT NOT NULL,state TEXT NOT NULL,expires INTEGER NOT NULL)`); err != nil {
		return nil, err
	}
	// The channels of an earlier process ended with it.
	if _, err = db.Exec(`UPDATE aws_ssm_sessions SET state='failed' WHERE state NOT IN ('terminated','failed')`); err != nil {
		return nil, err
	}
	return &SSMSessionStore{db: db, backend: backend, base: strings.TrimRight(streamBaseURL, "/"), entries: map[string]*ssmLiveSession{}}, nil
}

// Connectable reports whether the retained guest relay for the target can be
// opened now. It never starts a session or contacts the guest.
func (s *SSMSessionStore) Connectable(ctx context.Context, region, targetID string) bool {
	target, err := s.backend.ResolveSessionTarget(ctx, region, targetID)
	return err == nil && target.Region == region && target.InstanceID == targetID && target.StackID != ""
}
func sessionARN(region, id string) string {
	return "arn:aws:ssm:" + region + ":000000000000:session/" + id
}
func (s *SSMSessionStore) Start(r *http.Request, region, targetID, document string) (SSMSessionResponse, error) {
	var out SSMSessionResponse
	caller, err := bindSSMSessionCaller(r)
	if err != nil {
		return out, err
	}
	if err = checkTerminalBoundary(r, region, targetID); err != nil {
		return out, err
	}
	if caller.identity.Account != "000000000000" || len(caller.identity.UserID) > 79 {
		return out, fmt.Errorf("unsupported local session identity")
	}
	if document != "" && document != "SSM-SessionManagerRunShell" {
		return out, ssmFailure{"InvalidDocument", "Only the local shell session document is supported."}
	}
	permissions := []ssmSessionPermission{{"ssm:StartSession", networkARN(region, "instance", targetID)}, {"ssm:StartSession", "arn:aws:ssm:" + region + "::document/SSM-SessionManagerRunShell"}}
	if err = caller.authorizeAll(r.Context(), permissions, ""); err != nil {
		return out, err
	}
	target, err := s.backend.ResolveSessionTarget(r.Context(), region, targetID)
	if err != nil || target.Region != region || target.InstanceID != targetID || target.StackID == "" {
		return out, ssmFailure{"TargetNotConnected", "No retained interactive guest target."}
	}
	var id guestsession.ID
	_, _ = rand.Read(id[:])
	sid := caller.identity.UserID + "-" + hex.EncodeToString(id[:8])
	// Session Manager sets no maximum duration of its own by default, so the
	// session lasts as long as the sign-in that opened it.
	deadline := time.Now().Add(guestsession.MaxLifetime)
	if caller.identity.Expires.Before(deadline) {
		deadline = caller.identity.Expires
	}
	lifetime, cancel := context.WithDeadline(context.Background(), deadline)
	entry := &ssmLiveSession{id: sid, region: region, owner: caller, target: target, cancelLifetime: cancel, deadline: deadline, stream: SSMDataStream{Held: make(chan struct{}, 1)}, state: "starting"}
	if err = s.admit(entry); err != nil {
		cancel()
		return out, err
	}
	err = s.reserve(r.Context(), entry)
	if err != nil {
		cancel()
		s.mu.Lock()
		delete(s.entries, sid)
		s.mu.Unlock()
		return out, err
	}
	driver, err := s.backend.OpenSessionChannel(lifetime, target)
	if err == nil && driver == nil {
		err = fmt.Errorf("backend supplied no retained guest channel")
	}
	entry.mu.Lock()
	entry.driver = driver
	entry.mu.Unlock()
	if err == nil {
		err = driver.Open(r.Context(), id, 24, 80)
	}
	if err == nil {
		err = caller.authorizeAll(r.Context(), permissions, "")
	}
	if err == nil {
		out, err = s.connect(r.Context(), entry)
	}
	if err != nil {
		// What is left of a start that failed must not keep the instance busy. An
		// end that cannot be confirmed now is tried again by the next start.
		entry.mu.Lock()
		if entry.state != "shutdown" {
			entry.close()
		}
		entry.mu.Unlock()
		_ = s.end(entry)
		return SSMSessionResponse{}, err
	}
	return out, nil
}

// connect publishes a session whose guest shell is ready.
func (s *SSMSessionStore) connect(ctx context.Context, entry *ssmLiveSession) (SSMSessionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return SSMSessionResponse{}, fmt.Errorf("session store shutting down")
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !entry.driver.Active() {
		return SSMSessionResponse{}, fmt.Errorf("guest session ended during start")
	}
	if err := s.transition(ctx, entry, "starting", "connected"); err != nil {
		return SSMSessionResponse{}, err
	}
	entry.state = "connected"
	return s.rotateToken(entry)
}
func (s *SSMSessionStore) rotateToken(entry *ssmLiveSession) (SSMSessionResponse, error) {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	entry.token = sha256.Sum256([]byte(token))
	entry.tokenUsed = false
	entry.tokenExpires = time.Now().Add(time.Minute)
	if entry.deadline.Before(entry.tokenExpires) {
		entry.tokenExpires = entry.deadline
	}
	entry.attached, entry.detachedAt = false, time.Now()
	return SSMSessionResponse{SessionID: entry.id, StreamURL: s.base + "/" + url.PathEscape(entry.id), TokenValue: token}, nil
}
func (s *SSMSessionStore) owned(r *http.Request, region, id, action string) (*ssmLiveSession, error) {
	caller, err := bindSSMSessionCaller(r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	entry := s.entries[id]
	s.mu.Unlock()
	if entry == nil || entry.region != region || !caller.owns(entry.owner) {
		return nil, ssmFailure{"AccessDeniedException", "The session is not owned by this participant credential."}
	}
	if err = checkTerminalBoundary(r, region, entry.target.InstanceID); err != nil {
		return nil, err
	}
	if err = caller.authorize(r.Context(), action, sessionARN(region, id), entry.owner.identity.UserID); err != nil {
		return nil, err
	}
	return entry, nil
}
func (s *SSMSessionStore) Resume(r *http.Request, region, id string) (SSMSessionResponse, error) {
	entry, err := s.owned(r, region, id, "ssm:ResumeSession")
	if err != nil {
		return SSMSessionResponse{}, err
	}
	entry.mu.Lock()
	if entry.state != "connected" {
		entry.mu.Unlock()
		return SSMSessionResponse{}, fmt.Errorf("session cannot be resumed")
	}
	// Close admission before joining the old reader. Otherwise a new token user
	// could enter after cancellation and indefinitely hold the reader gate.
	entry.state = "resuming"
	entry.revokeChannel()
	entry.mu.Unlock()
	entry.channelGate.Lock()
	defer entry.channelGate.Unlock()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.state != "resuming" {
		return SSMSessionResponse{}, fmt.Errorf("session admission revoked during resume")
	}
	if entry.driver == nil || !entry.driver.Active() {
		entry.state = "connected"
		return SSMSessionResponse{}, fmt.Errorf("session cannot be resumed")
	}
	if err = entry.owner.authorize(r.Context(), "ssm:ResumeSession", sessionARN(region, id), entry.owner.identity.UserID); err != nil {
		entry.state = "connected"
		return SSMSessionResponse{}, err
	}
	entry.state = "connected"
	return s.rotateToken(entry)
}
func (s *SSMSessionStore) Terminate(r *http.Request, region, id string) error {
	entry, err := s.owned(r, region, id, "ssm:TerminateSession")
	if err != nil {
		return err
	}
	entry.mu.Lock()
	if entry.state != "connected" && entry.state != "closing" { // "closing": an end that was not completed.
		entry.mu.Unlock()
		return fmt.Errorf("session is not connected")
	}
	entry.close()
	entry.mu.Unlock()
	return s.finish(r.Context(), entry)
}

// Channel is authenticated by a single-use short-lived token and then checks the
// original native role generation/policy on every operation. Server code may not
// bypass this wrapper by returning the underlying Driver to an unauthenticated UI.
type SSMSessionChannel struct {
	entry      *ssmLiveSession
	generation uint64
	ctx        context.Context
}

func (s *SSMSessionStore) OpenDataChannel(r *http.Request, id, token string) (*SSMSessionChannel, error) {
	ctx := r.Context()
	caller, err := bindSSMSessionCaller(r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	entry := s.entries[id]
	s.mu.Unlock()
	if entry == nil || !caller.owns(entry.owner) {
		return nil, fmt.Errorf("unknown or foreign session")
	}
	if err := checkTerminalBoundary(r, entry.region, entry.target.InstanceID); err != nil {
		return nil, err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	hash := sha256.Sum256([]byte(token))
	if entry.state != "connected" || entry.tokenUsed || !time.Now().Before(entry.tokenExpires) || len(token) != 64 || subtle.ConstantTimeCompare(hash[:], entry.token[:]) != 1 {
		return nil, fmt.Errorf("invalid session channel token")
	}
	if err := entry.owner.authorize(ctx, "ssmmessages:OpenDataChannel", sessionARN(entry.region, id), entry.owner.identity.UserID); err != nil {
		return nil, err
	}
	if entry.driver == nil || !entry.driver.Active() {
		return nil, fmt.Errorf("guest channel is not active")
	}
	entry.tokenUsed = true
	channelCtx, cancel := context.WithCancel(ctx)
	entry.channelCancel = cancel
	entry.attached = true
	return &SSMSessionChannel{entry: entry, generation: entry.generation, ctx: channelCtx}, nil
}

// Context ends with the connection, with the session, and when a newer connection
// replaces this one.
func (c *SSMSessionChannel) Context() context.Context { return c.ctx }

func (c *SSMSessionChannel) checked(action func(*guestsession.Driver) error) error {
	e := c.entry
	e.channelGate.RLock()
	defer e.channelGate.RUnlock()
	if err := c.ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	valid := e.state == "connected" && e.generation == c.generation
	driver := e.driver
	e.mu.Unlock()
	if !valid || driver == nil {
		return fmt.Errorf("channel generation revoked")
	}
	if err := e.owner.authorize(c.ctx, "ssmmessages:OpenDataChannel", sessionARN(e.region, e.id), e.owner.identity.UserID); err != nil {
		return err
	}
	return action(driver)
}
func (c *SSMSessionChannel) Input(b []byte) error {
	return c.checked(func(d *guestsession.Driver) error { return d.Input(b) })
}
func (c *SSMSessionChannel) Resize(rows, cols uint16) error {
	return c.checked(func(d *guestsession.Driver) error { return d.Resize(rows, cols) })
}
func (c *SSMSessionChannel) Next() ([]byte, error) {
	var out ssmOutput
	err := c.checked(func(d *guestsession.Driver) error {
		e := c.entry
		// The wait goes on when the connection ends. What arrives is for the next one.
		if e.taking == nil {
			taking := make(chan ssmOutput, 1)
			go func() {
				data, err := d.Next(context.Background())
				taking <- ssmOutput{data, err}
			}()
			e.taking = taking
		}
		select {
		case out = <-e.taking:
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
		err := c.ctx.Err()
		if err == nil {
			err = e.owner.authorize(c.ctx, "ssmmessages:OpenDataChannel", sessionARN(e.region, e.id), e.owner.identity.UserID)
		}
		if err != nil {
			e.taking <- out
			return err
		}
		e.taking = nil
		return out.err
	})
	if err != nil {
		return nil, err
	}
	return out.data, nil
}

// ssmOutput is what the shell printed, or why nothing more comes.
type ssmOutput struct {
	data []byte
	err  error
}

// Close detaches this consumer without terminating its retained guest PTY.
func (c *SSMSessionChannel) Close() error {
	e := c.entry
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.generation == c.generation && e.attached {
		e.channelCancel()
		e.attached, e.detachedAt = false, time.Now()
	}
	return nil
}
