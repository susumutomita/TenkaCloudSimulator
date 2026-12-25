// Package cfncallback stores local CloudFormation custom-resource callbacks in
// the simulator database belonging to a single team.
package cfncallback

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	Pending   = "PENDING"
	Succeeded = "SUCCESS"
	Failed    = "FAILED"
	Expired   = "EXPIRED"
	Cancelled = "CANCELLED"

	maxCallbacks = 1024
)

var (
	ErrInvalid       = errors.New("invalid custom resource callback")
	ErrCannotIssue   = errors.New("callback request already exists or team callback limit reached")
	ErrNotPending    = errors.New("callback is absent or no longer pending")
	ErrNotTerminal   = errors.New("callback is absent or has not reached a terminal state")
	stackIDPattern   = regexp.MustCompile(`^arn:aws:cloudformation:[a-z][a-z0-9-]{0,62}-[0-9]+:000000000000:stack/[A-Za-z][A-Za-z0-9-]{0,127}/[A-Za-z0-9-]{1,128}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
	logicalIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,254}$`)
)

// Ref identifies the host's request and the individual function invocation
// allowed to answer it. The team is selected by the database, never by a guest.
type Ref struct {
	StackID, RequestID, InvocationID string
}

type Request struct {
	Ref
	Type, LogicalID, PhysicalID string
	// Deadline is the latest time to start the function, and after Start the
	// latest time for its answer.
	Deadline time.Time
}

// Record is private to the orchestrator. Response may contain NoEcho data and
// must never be copied wholesale into stack events, logs or public APIs.
type Record struct {
	Request
	State    string
	Response json.RawMessage
}

type Store struct {
	db  *sql.DB
	now func() time.Time
}

func New(db *sql.DB) (*Store, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_cfn_custom_callbacks(
		stack_id TEXT NOT NULL, request_id TEXT NOT NULL, invocation_id TEXT NOT NULL,
		request_type TEXT NOT NULL, logical_id TEXT NOT NULL, physical_id TEXT NOT NULL,
		deadline INTEGER NOT NULL, nonce_hash BLOB NOT NULL, state TEXT NOT NULL, response BLOB,
		PRIMARY KEY(stack_id, request_id)
	)`)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, now: time.Now}, nil
}

func validPhysicalID(value string) bool {
	return len(value) <= 1024 && strings.TrimSpace(value) != "" && utf8.ValidString(value) &&
		strings.IndexFunc(value, unicode.IsControl) < 0
}

// Issue records the pending callback in the same transaction as the host
// checkpoint. Commit before dispatching the guest.
func (s *Store) Issue(ctx context.Context, tx *sql.Tx, req Request) (*Sink, error) {
	now := s.now()
	if !stackIDPattern.MatchString(req.StackID) || !requestIDPattern.MatchString(req.RequestID) ||
		!requestIDPattern.MatchString(req.InvocationID) || !logicalIDPattern.MatchString(req.LogicalID) ||
		!req.Deadline.After(now) || req.Deadline.After(now.Add(time.Hour)) {
		return nil, ErrInvalid
	}
	switch req.Type {
	case "Create":
		if req.PhysicalID != "" {
			return nil, ErrInvalid
		}
	case "Update", "Delete":
		if !validPhysicalID(req.PhysicalID) {
			return nil, ErrInvalid
		}
	default:
		return nil, ErrInvalid
	}
	// Handlers PUT to an https URL. Nothing connects to it: only the exchange of
	// this invocation knows the host, and compares the whole URL.
	host := "cloudformation-custom-resource-response.s3." + strings.Split(req.StackID, ":")[3] + ".amazonaws.com"
	url := "https://" + host + "/" + rand.Text()
	digest := sha256.Sum256([]byte(url))
	res, err := tx.ExecContext(ctx, `INSERT INTO aws_cfn_custom_callbacks
		(stack_id, request_id, invocation_id, request_type, logical_id, physical_id, deadline, nonce_hash, state)
		SELECT ?,?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM aws_cfn_custom_callbacks) < ?
		ON CONFLICT(stack_id, request_id) DO NOTHING`,
		req.StackID, req.RequestID, req.InvocationID, req.Type, req.LogicalID, req.PhysicalID,
		req.Deadline.UnixNano(), digest[:], Pending, maxCallbacks)
	if err := changed(res, err, ErrCannotIssue); err != nil {
		return nil, err
	}
	return &Sink{store: s, request: req, host: host, url: url, digest: digest}, nil
}

func changed(result sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return missing
	}
	return err
}

// Start gives a pending request its time to answer. Call it when the function
// has its sandbox and before any of its code runs.
func (s *Store) Start(ctx context.Context, ref Ref, limit time.Duration) error {
	if limit <= 0 || limit > time.Hour {
		return ErrInvalid
	}
	// As in accept: sample the time after the wait for the write lock.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	res, err := tx.ExecContext(ctx, `UPDATE aws_cfn_custom_callbacks SET deadline=?
		WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=? AND deadline>?`,
		now.Add(limit).UnixNano(), ref.StackID, ref.RequestID, ref.InvocationID, Pending, now.UnixNano())
	if err = changed(res, err, ErrNotPending); err != nil {
		return err
	}
	return tx.Commit()
}

// Inspect reconciles an elapsed deadline in the host's checkpoint transaction.
// After restart an outstanding request can be inspected and cancelled without
// recreating its response authority or replaying function side effects.
func (s *Store) Inspect(ctx context.Context, tx *sql.Tx, ref Ref) (Record, error) {
	_, err := tx.ExecContext(ctx, `UPDATE aws_cfn_custom_callbacks SET state=?
		WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=? AND deadline<=?`,
		Expired, ref.StackID, ref.RequestID, ref.InvocationID, Pending, s.now().UnixNano())
	if err != nil {
		return Record{}, err
	}
	r := Record{Request: Request{Ref: ref}}
	var nanos int64
	var body []byte
	err = tx.QueryRowContext(ctx, `SELECT request_type,logical_id,physical_id,deadline,state,response
		FROM aws_cfn_custom_callbacks WHERE stack_id=? AND request_id=? AND invocation_id=?`,
		ref.StackID, ref.RequestID, ref.InvocationID).Scan(&r.Type, &r.LogicalID, &r.PhysicalID, &nanos, &r.State, &body)
	if err != nil {
		return Record{}, err
	}
	r.Deadline, r.Response = time.Unix(0, nanos).UTC(), body
	return r, nil
}

// Cancel retires an invocation in the same transaction as cancellation of its
// host checkpoint. A previously accepted response remains available to Inspect.
func (s *Store) Cancel(ctx context.Context, tx *sql.Tx, ref Ref) error {
	res, err := tx.ExecContext(ctx, `UPDATE aws_cfn_custom_callbacks
		SET state=CASE WHEN deadline<=? THEN ? ELSE ? END
		WHERE stack_id=? AND request_id=? AND invocation_id=? AND state=?`,
		s.now().UnixNano(), Expired, Cancelled, ref.StackID, ref.RequestID, ref.InvocationID, Pending)
	return changed(res, err, ErrNotPending)
}

// Retire removes only the exact terminal record. Commit the consuming graph
// checkpoint and this deletion together; a rollback preserves the response.
func (s *Store) Retire(ctx context.Context, tx *sql.Tx, ref Ref) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM aws_cfn_custom_callbacks
		WHERE stack_id=? AND request_id=? AND invocation_id=? AND state<>?`,
		ref.StackID, ref.RequestID, ref.InvocationID, Pending)
	return changed(res, err, ErrNotTerminal)
}
