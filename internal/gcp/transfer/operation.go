package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

const (
	queued    = "QUEUED"
	inProcess = "IN_PROGRESS"
	paused    = "PAUSED"
	success   = "SUCCESS"
	failed    = "FAILED"
	aborted   = "ABORTED"

	maxOperations = 1000 // finished ones that are kept, a local bound
	maxSamples    = 5    // of an error, a limit of Storage Transfer
	lookAgain     = time.Minute
)

// counters are the TransferCounters that a transfer between buckets has.
type counters struct {
	Found                jsonwire.Int64 `json:"objectsFoundFromSource,omitempty"`
	FoundBytes           jsonwire.Int64 `json:"bytesFoundFromSource,omitempty"`
	Unique               jsonwire.Int64 `json:"objectsFoundOnlyFromSink,omitempty"`
	UniqueBytes          jsonwire.Int64 `json:"bytesFoundOnlyFromSink,omitempty"`
	Skipped              jsonwire.Int64 `json:"objectsFromSourceSkippedBySync,omitempty"`
	SkippedBytes         jsonwire.Int64 `json:"bytesFromSourceSkippedBySync,omitempty"`
	Copied               jsonwire.Int64 `json:"objectsCopiedToSink,omitempty"`
	CopiedBytes          jsonwire.Int64 `json:"bytesCopiedToSink,omitempty"`
	DeletedAtSource      jsonwire.Int64 `json:"objectsDeletedFromSource,omitempty"`
	DeletedAtSourceBytes jsonwire.Int64 `json:"bytesDeletedFromSource,omitempty"`
	DeletedAtSink        jsonwire.Int64 `json:"objectsDeletedFromSink,omitempty"`
	DeletedAtSinkBytes   jsonwire.Int64 `json:"bytesDeletedFromSink,omitempty"`
	Failed               jsonwire.Int64 `json:"objectsFromSourceFailed,omitempty"`
	FailedBytes          jsonwire.Int64 `json:"bytesFromSourceFailed,omitempty"`
	FailedAtSink         jsonwire.Int64 `json:"objectsFailedToDeleteFromSink,omitempty"`
	FailedAtSinkBytes    jsonwire.Int64 `json:"bytesFailedToDeleteFromSink,omitempty"`
}

type sampleError struct {
	URL     string   `json:"url"`
	Details []string `json:"errorDetails"`
}

type breakdown struct {
	Code    string         `json:"errorCode"`
	Count   jsonwire.Int64 `json:"errorCount"`
	Samples []sampleError  `json:"errorLogEntries"`
}

// progress is what an operation has done, and what went wrong.
type progress struct {
	Counters counters    `json:"counters"`
	Errors   []breakdown `json:"errorBreakdowns,omitempty"`
}

// problem is an error of a transfer that its operation tells the client.
type problem struct{ code, url, text string }

func (p *problem) Error() string { return p.text }

func (p *progress) add(wrong *problem) {
	i := slices.IndexFunc(p.Errors, func(b breakdown) bool { return b.Code == wrong.code })
	if i < 0 {
		i, p.Errors = len(p.Errors), append(p.Errors, breakdown{Code: wrong.code})
	}
	b := &p.Errors[i]
	if b.Count++; len(b.Samples) < maxSamples {
		b.Samples = append(b.Samples, sampleError{wrong.url, []string{wrong.text}})
	}
}

// operation is a stored operation.
type operation struct {
	seq                   int64
	job, state, place     string
	created, began, ended int64
	spec                  json.RawMessage
	progress
}

const columns = "seq, job, state, place, created, began, ended, spec, progress"

func scan(row interface{ Scan(...any) error }) (*operation, error) {
	o, raw := &operation{}, []byte{}
	if err := row.Scan(&o.seq, &o.job, &o.state, &o.place, &o.created, &o.began, &o.ended, (*[]byte)(&o.spec), &raw); err != nil {
		return nil, err
	}
	return o, json.Unmarshal(raw, &o.progress)
}

func (o *operation) id() string { return fmt.Sprintf("transferJobs-%s-%d", o.job, o.seq) }

// reply is the Operation message, with a TransferOperation as its metadata.
func (o *operation) reply() any {
	name := "transferOperations/" + o.id()
	metadata := struct {
		Type   string          `json:"@type"`
		Name   string          `json:"name"`
		Job    string          `json:"transferJobName"`
		Spec   json.RawMessage `json:"transferSpec"`
		Status string          `json:"status"`
		Start  *rest.Time      `json:"startTime,omitempty"`
		End    *rest.Time      `json:"endTime,omitempty"`
		progress
	}{"type.googleapis.com/google.storagetransfer.v1.TransferOperation", name, "transferJobs/" + o.job, o.spec, o.state, stamp(o.began), stamp(o.ended), o.progress}
	reply := map[string]any{"name": name, "metadata": metadata}
	switch o.state {
	case success:
		reply["response"] = map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	case failed:
		code := 13 // INTERNAL
		if len(o.Errors) > 0 {
			code = codes[o.Errors[0].Code]
		}
		reply["error"] = map[string]any{"code": code, "message": "The transfer did not complete. The metadata has errorBreakdowns."}
	case aborted:
		reply["error"] = map[string]any{"code": 1, "message": "The operation was cancelled."}
	}
	if o.ended > 0 {
		reply["done"] = true
	}
	return reply
}

var codes = map[string]int{"NOT_FOUND": 5, "RESOURCE_EXHAUSTED": 8, "INTERNAL": 13}

func stamp(at int64) *rest.Time {
	if at == 0 {
		return nil
	}
	return &rest.Time{Time: time.UnixMicro(at)}
}

// start makes an operation of a job, or nil if one is active.
func (e *Engine) start(tx *sql.Tx, j *job, now time.Time) (*operation, error) {
	given, err := json.Marshal(j.Spec)
	if err != nil {
		return nil, err
	}
	row := tx.QueryRow("INSERT INTO gcp_transfer_operations(project, job, spec, state, created) VALUES(?,?,?,?,?) ON CONFLICT(project, job) WHERE ended=0 DO NOTHING RETURNING "+columns,
		e.api.Config.Project, j.id(), given, queued, now.UnixMicro())
	o, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.Latest = "transferOperations/" + o.id()
	return o, retention.Newest(tx, "gcp_transfer_operations", e.api.Config.Project, maxOperations, "ended>0")
}

var operationID = regexp.MustCompile(`^transferJobs-(.+)-([0-9]{1,18})$`)

// find reads the operation that the path of a request names.
func (e *Engine) find(tx *sql.Tx, id string) (*operation, error) {
	missing := rest.NotFound("There is no transfer operation transferOperations/%s.", id)
	parts := operationID.FindStringSubmatch(id)
	if parts == nil {
		return nil, missing
	}
	seq, _ := strconv.ParseInt(parts[2], 10, 64) // has at most 18 digits
	o, err := scan(tx.QueryRow("SELECT "+columns+" FROM gcp_transfer_operations WHERE project=? AND seq=? AND job=?", e.api.Config.Project, seq, parts[1]))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing
	}
	return o, err
}

func (e *Engine) getOperation(q *rest.Request) (any, error) {
	var o *operation
	err := e.inside(q.Context, func(tx *sql.Tx) (err error) {
		o, err = e.find(tx, q.IDs[0])
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.reply(), nil
}

func (e *Engine) listOperations(q *rest.Request) (any, error) {
	var filter struct {
		ProjectID string     `json:"projectId"`
		Jobs      []string   `json:"jobNames"`
		Names     []string   `json:"operationNames"`
		Statuses  []string   `json:"transferStatuses"`
		Since     *rest.Time `json:"minCreationTime"`
		Until     *rest.Time `json:"maxCreationTime"`
	}
	if err := e.filterOf(q, &filter, &filter.ProjectID); err != nil {
		return nil, err
	}
	all := []*operation{}
	err := e.inside(q.Context, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.Context, "SELECT "+columns+" FROM gcp_transfer_operations WHERE project=? ORDER BY seq DESC", e.api.Config.Project)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			o, err := scan(rows)
			if err != nil {
				return err
			}
			if among(filter.Jobs, o.job) && among(filter.Names, o.id()) && hasStatus(filter.Statuses, o.state) &&
				(filter.Since == nil || o.created >= filter.Since.UnixMicro()) && (filter.Until == nil || o.created <= filter.Until.UnixMicro()) {
				all = append(all, o)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	// The latest one comes first, so the key falls while seq grows.
	page, next, err := rest.Page(q, "operations", 256, all, func(o *operation) string { return fmt.Sprintf("%019d", math.MaxInt64-o.seq) })
	reply := struct {
		Operations []any  `json:"operations,omitempty"`
		Next       string `json:"nextPageToken,omitempty"`
	}{Next: next}
	for _, o := range page {
		reply.Operations = append(reply.Operations, o.reply())
	}
	return reply, err
}

// steer changes the state of an operation that has not ended.
func (e *Engine) steer(q *rest.Request, from []string, to string, ended bool) (any, error) {
	var body struct{}
	if err := q.Decode("request", "the simulator reads no members here.", &body); err != nil {
		return nil, err
	}
	defer e.poke()
	return struct{}{}, e.inside(q.Context, func(tx *sql.Tx) error {
		o, err := e.find(tx, q.IDs[0])
		if err != nil {
			return err
		}
		if !slices.Contains(from, o.state) {
			if to == aborted || to == o.state { // the reference: cancel does nothing then
				return nil
			}
			return rest.FailedPrecondition("The operation is %s.", o.state)
		}
		at := int64(0)
		if ended {
			at = q.Now.UnixMicro()
		}
		_, err = tx.Exec("UPDATE gcp_transfer_operations SET state=?, ended=? WHERE seq=?", to, at, o.seq)
		return err
	})
}

func (e *Engine) pause(q *rest.Request) (any, error) {
	return e.steer(q, []string{queued, inProcess}, paused, false)
}

func (e *Engine) resume(q *rest.Request) (any, error) {
	return e.steer(q, []string{paused}, queued, false)
}

func (e *Engine) cancel(q *rest.Request) (any, error) {
	return e.steer(q, []string{queued, inProcess, paused}, aborted, true)
}

// Run makes the operations that are due and runs them until ctx ends. What it
// has not done then goes on after the next start.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wait, err := e.turn(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("a transfer waits after a storage error", "error", err)
			wait = time.Second
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-time.After(wait):
		}
	}
}

// turn runs at most one operation and returns how long to wait for the next.
func (e *Engine) turn(ctx context.Context) (time.Duration, error) {
	wait, err := e.due(ctx)
	if err != nil {
		return wait, err
	}
	o, err := e.take(ctx)
	if err != nil || o == nil {
		return wait, err
	}
	return 0, e.run(ctx, o)
}

// due makes an operation for each job whose time has come, forgets the jobs that
// were deleted long ago, and returns how long to wait for the next one.
func (e *Engine) due(ctx context.Context) (time.Duration, error) {
	wait, now := lookAgain, e.api.Config.Now()
	err := e.inside(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM gcp_transfer_jobs WHERE deleted>0 AND deleted<?", now.Add(-forgotten).UnixMicro()); err != nil {
			return err
		}
		for {
			var id string
			var next int64
			err := tx.QueryRow("SELECT id, next FROM gcp_transfer_jobs WHERE project=? AND next>0 ORDER BY next LIMIT 1", e.api.Config.Project).Scan(&id, &next)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if left := time.UnixMicro(next).Sub(now); left > 0 {
				wait = min(wait, left)
				return nil
			}
			j, _, err := e.load(tx, id)
			if j == nil {
				return err
			}
			if err != nil {
				slog.Error("a stored transfer job is damaged and its schedule ends", "job", id, "error", err)
				if _, err := tx.Exec("UPDATE gcp_transfer_jobs SET next=0 WHERE project=? AND id=?", e.api.Config.Project, id); err != nil {
					return err
				}
				continue
			}
			// While an operation is active, the next one is left out.
			if _, err := e.start(tx, j, now); err != nil {
				return err
			}
			if err := e.keep(tx, j, j.due(now, false)); err != nil {
				return err
			}
		}
	})
	return wait, err
}

// take begins or goes on with the oldest operation that waits.
func (e *Engine) take(ctx context.Context) (*operation, error) {
	var o *operation
	err := e.inside(ctx, func(tx *sql.Tx) (err error) {
		o, err = scan(tx.QueryRow("SELECT "+columns+" FROM gcp_transfer_operations WHERE project=? AND ended=0 AND state<>? ORDER BY state=?, seq LIMIT 1", e.api.Config.Project, paused, queued))
		if errors.Is(err, sql.ErrNoRows) {
			o = nil
			return nil
		}
		if o != nil && err != nil {
			slog.Error("a stored transfer operation is damaged and ends", "operation", o.id(), "error", err)
			_, err = tx.Exec("UPDATE gcp_transfer_operations SET state=?, ended=?, progress='{}' WHERE seq=?", failed, e.api.Config.Now().UnixMicro(), o.seq)
			o = nil
			return err
		}
		if err != nil {
			return err
		}
		if o.began == 0 {
			o.began = e.api.Config.Now().UnixMicro()
		}
		_, err = tx.Exec("UPDATE gcp_transfer_operations SET state=?, began=? WHERE seq=?", inProcess, o.began, o.seq)
		return err
	})
	return o, err
}

var errStopped = errors.New("the operation was paused or cancelled")

// step changes a running operation in one transaction with the objects.
func (e *Engine) step(ctx context.Context, seq int64, place string, work func(*sql.Tx, *progress) error) error {
	return e.inside(ctx, func(tx *sql.Tx) error {
		var state string
		var raw []byte
		if err := tx.QueryRow("SELECT state, progress FROM gcp_transfer_operations WHERE seq=?", seq).Scan(&state, &raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if state != inProcess {
			return errStopped
		}
		p := progress{}
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		if err := work(tx, &p); err != nil {
			return err
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE gcp_transfer_operations SET place=?, progress=? WHERE seq=?", place, raw, seq)
		return err
	})
}

// item is an object to copy, or one to delete from the sink.
type item struct {
	place string // where the operation is after it
	name  string // relative to the path
	size  jsonwire.Int64
	only  bool // in the sink
}

// run does the work of an operation from the place that it has reached.
func (e *Engine) run(ctx context.Context, o *operation) error {
	s := &spec{}
	var items []item
	err := json.Unmarshal(o.spec, s)
	if err == nil {
		items, err = e.items(ctx, s, time.UnixMicro(o.began))
	}
	var wrong *problem
	if err != nil && !errors.As(err, &wrong) {
		if ctx.Err() != nil {
			return nil
		}
		wrong = &problem{"INTERNAL", "", "The simulator could not read the objects of the transfer."}
		slog.Error("a transfer failed", "operation", o.id(), "error", err)
	}
	if wrong != nil {
		return e.end(ctx, o, wrong)
	}
	for _, i := range items {
		if i.place <= o.place {
			continue
		}
		err := e.step(ctx, o.seq, i.place, func(tx *sql.Tx, p *progress) error { return e.move(ctx, tx, s, i, &p.Counters) })
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			err = e.step(ctx, o.seq, i.place, func(_ *sql.Tx, p *progress) error { p.fail(o, s, i, err); return nil })
		}
		if err != nil && !errors.Is(err, errStopped) {
			return err
		}
	}
	return e.end(ctx, o, nil)
}

// end ends an operation. It failed if anything went wrong.
func (e *Engine) end(ctx context.Context, o *operation, wrong *problem) error {
	err := e.step(ctx, o.seq, o.place, func(tx *sql.Tx, p *progress) error {
		if wrong != nil {
			p.add(wrong)
		}
		state := success
		if len(p.Errors) > 0 {
			state = failed
		}
		_, err := tx.Exec("UPDATE gcp_transfer_operations SET state=?, ended=? WHERE seq=?", state, e.api.Config.Now().UnixMicro(), o.seq)
		return err
	})
	if errors.Is(err, errStopped) {
		return nil
	}
	return err
}

// items lists the objects that an operation has to look at, in the order of
// their places. The list is of one moment for each bucket, so an operation ends
// also when it writes into its own source.
func (e *Engine) items(ctx context.Context, s *spec, began time.Time) ([]item, error) {
	list := func(from *gcsData) ([]storage.ProjectObject, error) {
		objects, err := storage.ListProjectObjects(ctx, e.db, e.environment, e.api.Config.Project, from.Bucket, from.Path)
		if errors.Is(err, storage.ErrBucketNotFound) {
			return nil, &problem{"NOT_FOUND", "gs://" + from.Bucket + "/", "The bucket does not exist in the local project."}
		}
		return slices.DeleteFunc(objects, func(o storage.ProjectObject) bool {
			name := strings.TrimPrefix(o.Name, from.Path)
			return name == "" || !s.Conditions.names(name)
		}), err
	}
	source, err := list(s.Source)
	if err != nil {
		return nil, err
	}
	sink, err := list(s.Sink)
	if err != nil {
		return nil, err
	}
	items, names := []item{}, map[string]bool{}
	for _, o := range source {
		name := strings.TrimPrefix(o.Name, s.Source.Path)
		if names[name] = true; s.Conditions.times(o.Updated, began) {
			items = append(items, item{"1" + name, name, jsonwire.Int64(o.Size), false})
		}
	}
	for _, o := range sink {
		if name := strings.TrimPrefix(o.Name, s.Sink.Path); s.Options.DeleteUnique && !names[name] {
			items = append(items, item{"2" + name, name, jsonwire.Int64(o.Size), true})
		}
	}
	return items, nil
}

// move copies or deletes one object and counts it.
func (e *Engine) move(ctx context.Context, tx *sql.Tx, s *spec, i item, c *counters) error {
	project := e.api.Config.Project
	if i.only {
		c.Unique++
		c.UniqueBytes += i.size
		c.DeletedAtSink++
		c.DeletedAtSinkBytes += i.size
		return storage.DeleteProjectObject(ctx, tx, e.environment, project, s.Sink.Bucket, s.Sink.Path+i.name)
	}
	size, copied, err := storage.CopyProjectObject(ctx, tx, e.environment, project, s.Source.Bucket, s.Source.Path+i.name, s.Sink.Bucket, s.Sink.Path+i.name, s.Options.overwrites)
	if err != nil {
		return err
	}
	n := jsonwire.Int64(size)
	if !copied {
		c.Skipped++
		c.SkippedBytes += n
		return nil
	}
	c.Found++
	c.FoundBytes += n
	c.Copied++
	c.CopiedBytes += n
	if !s.Options.DeleteSource {
		return nil
	}
	c.DeletedAtSource++
	c.DeletedAtSourceBytes += n
	return storage.DeleteProjectObject(ctx, tx, e.environment, project, s.Source.Bucket, s.Source.Path+i.name)
}

// fail counts an object that move could not move.
func (p *progress) fail(o *operation, s *spec, i item, err error) {
	at := s.Source
	if i.only {
		at = s.Sink
		p.Counters.FailedAtSink++
		p.Counters.FailedAtSinkBytes += i.size
	} else {
		p.Counters.Found++
		p.Counters.FoundBytes += i.size
		p.Counters.Failed++
		p.Counters.FailedBytes += i.size
	}
	wrong := &problem{url: "gs://" + at.Bucket + "/" + at.Path + i.name}
	switch {
	case errors.Is(err, storage.ErrObjectNotFound):
		wrong.code, wrong.text = "NOT_FOUND", "The object was deleted during the transfer."
	case errors.Is(err, storage.ErrBucketNotFound):
		wrong.code, wrong.text = "NOT_FOUND", "A bucket of the transfer was deleted."
	case errors.Is(err, storage.ErrWriteRefused):
		wrong.code, wrong.text = "RESOURCE_EXHAUSTED", "Cloud Storage has no room for the object, or its new name is too long."
	default:
		slog.Error("a transfer could not move an object", "operation", o.id(), "error", err)
		wrong.code, wrong.text = "INTERNAL", "The simulator could not move the object."
	}
	p.add(wrong)
}
