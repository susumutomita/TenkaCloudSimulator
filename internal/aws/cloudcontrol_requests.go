package aws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

const (
	controlClientRetention = 36 * time.Hour
	controlEventRetention  = 7 * 24 * time.Hour
	controlMaxRequests     = 1024
	controlDispatchDelay   = time.Second
)

type CloudControl struct {
	db       *sql.DB
	snapshot func(context.Context, string) (func(string, string) string, error)
	now      func() time.Time
	wake     chan struct{}
	pageKey  []byte
}

func NewCloudControl(db *sql.DB, snapshot func(context.Context, string) (func(string, string) string, error)) (*CloudControl, error) {
	if db == nil || snapshot == nil {
		return nil, errors.New("Cloud Control requires a provider database and a policy evaluator")
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_cloudcontrol_requests(
		seq INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT NOT NULL UNIQUE,
		region TEXT NOT NULL, principal TEXT NOT NULL, operation TEXT NOT NULL,
		identifier TEXT NOT NULL, document TEXT NOT NULL, client TEXT, fingerprint TEXT NOT NULL,
		submitted INTEGER NOT NULL, modified INTEGER NOT NULL, status TEXT NOT NULL,
		error_code TEXT NOT NULL DEFAULT '', UNIQUE(region,principal,client));
		CREATE INDEX IF NOT EXISTS aws_cloudcontrol_pending ON aws_cloudcontrol_requests(status, seq);`)
	if err != nil {
		return nil, err
	}
	return &CloudControl{db: db, snapshot: snapshot, now: time.Now, wake: make(chan struct{}, 1), pageKey: []byte(rand.Text())}, nil
}

type controlEvent struct {
	token, region, principal, operation, identifier, status, code string
	modified                                                      int64
}

func (e controlEvent) wire() map[string]any {
	out := map[string]any{"TypeName": cloudControlParameterType, "Identifier": e.identifier, "RequestToken": e.token,
		"Operation": e.operation, "OperationStatus": e.status, "EventTime": float64(e.modified) / 1000}
	if e.code != "" {
		out["ErrorCode"] = e.code
	}
	return out
}

const controlEventColumns = "token,region,principal,operation,identifier,status,error_code,modified"

func scanControlEvent(row interface{ Scan(...any) error }) (controlEvent, error) {
	var e controlEvent
	err := row.Scan(&e.token, &e.region, &e.principal, &e.operation, &e.identifier, &e.status, &e.code, &e.modified)
	return e, err
}

func (c *CloudControl) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func controlOperationName(verb string) string {
	switch verb {
	case "CREATE":
		return "CreateResource"
	case "UPDATE":
		return "UpdateResource"
	case "DELETE":
		return "DeleteResource"
	}
	return ""
}

func checkControlResource(decide func(string, string) string, region, name, verb string) error {
	if decide == nil {
		return errors.New("empty Cloud Control policy snapshot")
	}
	action := controlOperationName(verb)
	if action == "" {
		action = verb
	}
	denied := cloudControlError{"AccessDeniedException", "The caller lacks permission for the resource operation."}
	if decide("cloudformation:"+action, "*") != "allowed" {
		return denied
	}
	target := "arn:aws:ssm:" + region + ":000000000000:parameter/" + trimParameterSlash(name)
	var actions []string
	switch verb {
	case "CREATE", "UPDATE":
		actions = []string{"ssm:PutParameter", "ssm:GetParameters"}
	case "DELETE":
		actions = []string{"ssm:DeleteParameter"}
	case "GetResource":
		actions = []string{"ssm:GetParameters", "ssm:ListTagsForResource"}
	case "ListResources":
		actions = []string{"ssm:DescribeParameters"}
		target = "*"
	}
	for _, op := range actions {
		if decide(op, target) != "allowed" {
			return denied
		}
	}
	return nil
}

func (c *CloudControl) trim(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_cloudcontrol_requests WHERE status!='PENDING' AND modified <= ?", now.Add(-controlEventRetention).UnixMilli()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE aws_cloudcontrol_requests SET client=NULL WHERE client IS NOT NULL AND status!='PENDING' AND submitted <= ?", now.Add(-controlClientRetention).UnixMilli())
	return err
}

func (c *CloudControl) submit(ctx context.Context, principal, region, verb, id, document, client string) (controlEvent, error) {
	now := c.now()
	sum := sha256.Sum256([]byte(verb + "\x00" + id + "\x00" + document))
	fingerprint := hex.EncodeToString(sum[:])
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return controlEvent{}, err
	}
	defer tx.Rollback()
	if err = c.trim(ctx, tx, now); err != nil {
		return controlEvent{}, err
	}
	if client != "" {
		var stored, token string
		err = tx.QueryRowContext(ctx, "SELECT fingerprint,token FROM aws_cloudcontrol_requests WHERE region=? AND principal=? AND client=?", region, principal, client).Scan(&stored, &token)
		if err == nil {
			if stored != fingerprint {
				return controlEvent{}, cloudControlError{"ClientTokenConflictException", "The client token already names a different resource request."}
			}
			e, err := scanControlEvent(tx.QueryRowContext(ctx, "SELECT "+controlEventColumns+" FROM aws_cloudcontrol_requests WHERE token=?", token))
			if err != nil {
				return controlEvent{}, err
			}
			return e, commitParameterTransaction(ctx, tx)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return controlEvent{}, err
		}
	}
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cloudcontrol_requests").Scan(&total); err != nil {
		return controlEvent{}, err
	}
	if total >= controlMaxRequests {
		return controlEvent{}, cloudControlError{"ServiceLimitExceededException", "The local resource request history is full."}
	}
	var clientValue any
	if client != "" {
		clientValue = client
	}
	e := controlEvent{token: rand.Text(), region: region, principal: principal, operation: verb, identifier: id, status: "PENDING", modified: now.UnixMilli()}
	_, err = tx.ExecContext(ctx, `INSERT INTO aws_cloudcontrol_requests(token,region,principal,operation,identifier,document,client,fingerprint,submitted,modified,status)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, e.token, region, principal, verb, id, document, clientValue, fingerprint, e.modified, e.modified, e.status)
	if err != nil {
		return controlEvent{}, err
	}
	if err = commitParameterTransaction(ctx, tx); err != nil {
		return controlEvent{}, err
	}
	c.signal()
	return e, nil
}

func (c *CloudControl) event(ctx context.Context, principal, region, token string, cancel bool) (controlEvent, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return controlEvent{}, err
	}
	defer tx.Rollback()
	now := c.now()
	e, err := scanControlEvent(tx.QueryRowContext(ctx, "SELECT "+controlEventColumns+" FROM aws_cloudcontrol_requests WHERE token=? AND region=? AND principal=? AND (status='PENDING' OR modified>?)", token, region, principal, now.Add(-controlEventRetention).UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return controlEvent{}, cloudControlError{"RequestTokenNotFoundException", "No such resource request."}
	}
	if err != nil {
		return controlEvent{}, err
	}
	if cancel {
		if e.status != "PENDING" {
			return controlEvent{}, cloudControlError{"ConcurrentModificationException", "Only pending operations can be cancelled."}
		}
		e.status = "CANCEL_COMPLETE"
		e.modified = now.UnixMilli()
		if _, err = tx.ExecContext(ctx, "UPDATE aws_cloudcontrol_requests SET status=?,modified=?,document='' WHERE token=?", e.status, e.modified, token); err != nil {
			return controlEvent{}, err
		}
	}
	return e, commitParameterTransaction(ctx, tx)
}

// Run resumes committed work after startup. The resource mutation and its terminal
// progress event share a SQLite transaction, including after a shutdown or retry.
func (c *CloudControl) Run(ctx context.Context) {
	for ctx.Err() == nil {
		delay := c.dispatch(ctx)
		var wakeAt <-chan time.Time
		if delay >= 0 {
			wakeAt = time.After(delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-wakeAt:
		}
	}
}

// Each pending request gets one turn per pass. A storage fault affecting one
// resource leaves its transaction available for retry while other resources run.
func (c *CloudControl) dispatch(ctx context.Context) time.Duration {
	events, err := c.pending(ctx)
	if err != nil {
		return time.Second
	}
	var wakeAt time.Time
	for _, e := range events {
		if ctx.Err() != nil {
			break
		}
		// PENDING retains its submission time across restart. Give the
		// caller a window to cancel work before any physical write.
		due := time.UnixMilli(e.modified).Add(controlDispatchDelay)
		if !due.After(c.now()) {
			if err := c.complete(ctx, e); err == nil {
				continue
			}
			due = c.now().Add(time.Second)
		}
		if wakeAt.IsZero() || due.Before(wakeAt) {
			wakeAt = due
		}
	}
	if wakeAt.IsZero() {
		return -1
	}
	return max(0, wakeAt.Sub(c.now()))
}

func (c *CloudControl) pending(ctx context.Context) ([]controlEvent, error) {
	rows, err := c.db.QueryContext(ctx, "SELECT "+controlEventColumns+" FROM aws_cloudcontrol_requests WHERE status='PENDING' ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []controlEvent
	for rows.Next() {
		e, err := scanControlEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (c *CloudControl) complete(ctx context.Context, e controlEvent) error {
	decide, err := c.snapshot(ctx, e.principal)
	if err != nil {
		return err
	}
	permission := checkControlResource(decide, e.region, e.identifier, e.operation)
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM aws_cloudcontrol_requests WHERE token=? AND status='PENDING'", e.token).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := c.now()
	result := permission
	if result == nil {
		result = applyControlParameter(ctx, tx, e.region, e.operation, e.identifier, document, now)
	}
	status, code := "SUCCESS", ""
	if result != nil {
		// Business refusals occur before any physical write. DB/driver errors
		// instead roll the transaction back and keep the intent for a later retry.
		var rejected cloudControlError
		if !errors.As(result, &rejected) {
			return result
		}
		status, code = "FAILED", controlProgressError(rejected.code)
	}
	_, err = tx.ExecContext(ctx, "UPDATE aws_cloudcontrol_requests SET status=?,error_code=?,modified=?,document='' WHERE token=?", status, code, now.UnixMilli(), e.token)
	if err != nil {
		return err
	}
	return commitParameterTransaction(ctx, tx)
}

func controlProgressError(apiCode string) string {
	switch apiCode {
	case "ResourceNotFoundException":
		return "NotFound"
	case "AlreadyExistsException":
		return "AlreadyExists"
	case "ResourceConflictException":
		return "ResourceConflict"
	case "AccessDeniedException":
		return "AccessDenied"
	case "ServiceLimitExceededException":
		return "ServiceLimitExceeded"
	case "NotUpdatableException":
		return "NotUpdatable"
	default:
		return "InvalidRequest"
	}
}
