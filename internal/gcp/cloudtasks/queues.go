package cloudtasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// queueSpec is a Queue. The members without a use are output only: a client may
// send back what it read.
type queueSpec struct {
	Name                     string             `json:"name,omitempty"`
	AppEngineRoutingOverride *appengine.Routing `json:"appEngineRoutingOverride,omitempty"`
	RateLimits               rateLimits         `json:"rateLimits"`
	RetryConfig              retryConfig        `json:"retryConfig"`
	State                    json.RawMessage    `json:"state,omitempty"`
	PurgeTime                json.RawMessage    `json:"purgeTime,omitempty"`
}

type rateLimits struct {
	MaxDispatchesPerSecond  float64 `json:"maxDispatchesPerSecond,omitempty"`
	MaxBurstSize            int     `json:"maxBurstSize,omitempty"` // output only
	MaxConcurrentDispatches int     `json:"maxConcurrentDispatches,omitempty"`
}

type retryConfig struct {
	MaxAttempts      int            `json:"maxAttempts,omitempty"`
	MaxRetryDuration *rest.Duration `json:"maxRetryDuration,omitempty"`
	MinBackoff       *rest.Duration `json:"minBackoff,omitempty"`
	MaxBackoff       *rest.Duration `json:"maxBackoff,omitempty"`
	MaxDoublings     *int           `json:"maxDoublings,omitempty"` // 0 is linear
}

const whyQueue = "a queue of the simulator has appEngineRoutingOverride with a service and a version, rateLimits and retryConfig. It has no HTTP target and writes no logs."

// changeable are the fields of a queue that updateMask can name.
var changeable = []string{"appEngineRoutingOverride", "rateLimits", "retryConfig"}

type queue struct {
	seq, purged, refilled, served int64 // served orders the queues by their last turn
	location, id                  string
	paused                        bool
	tokens                        float64
	spec                          queueSpec
}

func (e *Engine) queueName(q *queue) string {
	return "projects/" + e.config.Project + "/locations/" + q.location + "/queues/" + q.id
}

func or[T comparable](value *T, standard T) {
	if *value == *new(T) {
		*value = standard
	}
}

// standard is or for a member of which the zero value has a meaning.
func standard[T any](value **T, given T) {
	if *value == nil {
		*value = &given
	}
}

// check checks a specification and writes in it what a member that was not
// given stands for.
func (q *queueSpec) check() error {
	r, l := &q.RetryConfig, &q.RateLimits
	q.Name, q.State, q.PurgeTime = "", nil, nil
	or(&l.MaxDispatchesPerSecond, maxRate)
	or(&l.MaxConcurrentDispatches, 1000)
	or(&r.MaxAttempts, 100)
	standard(&r.MaxDoublings, 16)
	standard(&r.MinBackoff, rest.Duration(100*time.Millisecond))
	standard(&r.MaxBackoff, rest.Duration(time.Hour))
	if r.MaxRetryDuration != nil && *r.MaxRetryDuration == 0 {
		r.MaxRetryDuration = nil // no limit
	}
	switch {
	case l.MaxDispatchesPerSecond < 0 || l.MaxDispatchesPerSecond > maxRate:
		return rest.Invalid("Queue.rateLimits.maxDispatchesPerSecond must be at most %d.", maxRate)
	case l.MaxConcurrentDispatches < 0 || l.MaxConcurrentDispatches > maxConcurrent:
		return rest.Invalid("Queue.rateLimits.maxConcurrentDispatches must be at most %d.", maxConcurrent)
	case r.MaxAttempts < -1:
		return rest.Invalid("Queue.retryConfig.maxAttempts must be at least -1.")
	case *r.MaxDoublings < 0:
		return rest.Invalid("Queue.retryConfig.maxDoublings must not be negative.")
	case *r.MinBackoff > *r.MaxBackoff:
		return rest.Invalid("Queue.retryConfig.minBackoff must not be longer than maxBackoff.")
	}
	l.MaxBurstSize = min(int(math.Ceil(l.MaxDispatchesPerSecond)), 100)
	return q.AppEngineRoutingOverride.Check("Queue.appEngineRoutingOverride")
}

// target returns the routing with the host of the application, if there is one.
func (e *Engine) target(ctx context.Context, r *appengine.Routing) (*appengine.Routing, error) {
	_, full, err := e.config.Route(ctx, r)
	if err != nil && !errors.Is(err, appengine.ErrNoApplication) {
		return nil, err
	}
	return &full, nil
}

const queueColumns = "SELECT seq, location, id, spec, paused, purged, tokens, refilled, served FROM gcp_cloudtasks_queues WHERE "

func scanQueue(scan func(...any) error) (*queue, error) {
	q, spec := &queue{}, ""
	if err := scan(&q.seq, &q.location, &q.id, &spec, &q.paused, &q.purged, &q.tokens, &q.refilled, &q.served); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(spec), &q.spec); err != nil || q.spec.RetryConfig.MinBackoff == nil || q.spec.RetryConfig.MaxBackoff == nil || q.spec.RetryConfig.MaxDoublings == nil || q.spec.RateLimits.MaxDispatchesPerSecond <= 0 {
		return nil, damaged("queue " + q.location + "/" + q.id)
	}
	return q, nil
}

// damaged is a stored queue or task that cannot be read. The queue still can
// be deleted, which deletes its tasks.
type damaged string

func (d damaged) Error() string { return "the stored " + string(d) + " is damaged" }

func (e *Engine) loadQueue(tx *sql.Tx, location, id string) (*queue, error) {
	q, err := scanQueue(tx.QueryRow(queueColumns+"project=? AND location=? AND id=?", e.config.Project, location, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingQueue(id)
	}
	return q, err
}

func missingQueue(id string) error { return rest.NotFound("Queue does not exist (queue=%s).", id) }

// queueReply writes a queue. It reads the application, so no transaction is open.
func (e *Engine) queueReply(ctx context.Context, q *queue) (map[string]any, error) {
	reply := map[string]any{"name": e.queueName(q), "rateLimits": q.spec.RateLimits, "retryConfig": q.spec.RetryConfig, "state": "RUNNING"}
	if q.paused {
		reply["state"] = "PAUSED"
	}
	if q.purged > 0 {
		reply["purgeTime"] = rest.Stamp(time.UnixMilli(q.purged))
	}
	if q.spec.AppEngineRoutingOverride != nil {
		target, err := e.target(ctx, q.spec.AppEngineRoutingOverride)
		if err != nil {
			return nil, err
		}
		reply["appEngineRoutingOverride"] = target
	}
	return reply, nil
}

func (e *Engine) insertQueue(tx *sql.Tx, q *queue, now time.Time) error {
	var stored int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_cloudtasks_queues WHERE project=?", e.config.Project).Scan(&stored); err != nil {
		return err
	}
	if stored >= maxQueues {
		return rest.Exhausted("The project already has %d queues, the most that the simulator holds.", stored)
	}
	spec, err := json.Marshal(q.spec)
	if err == nil {
		_, err = tx.Exec("INSERT INTO gcp_cloudtasks_queues(project, location, id, spec, tokens, refilled) VALUES(?,?,?,?,?,?)", e.config.Project, q.location, q.id, string(spec), q.spec.RateLimits.MaxBurstSize, now.UnixMilli())
	}
	return err
}

func (e *Engine) createQueue(r *rest.Request) (any, error) {
	q := &queue{location: r.IDs[0]}
	if err := r.Decode("Queue", whyQueue, &q.spec); err != nil {
		return nil, err
	}
	if q.id = strings.TrimPrefix(q.spec.Name, e.queueName(q)); q.spec.Name == q.id || !queueID.MatchString(q.id) {
		return nil, rest.Invalid("Queue.name must be %sQUEUE_ID. The ID has at most 100 letters, digits and hyphens.", e.queueName(&queue{location: q.location}))
	}
	if err := q.spec.check(); err != nil {
		return nil, err
	}
	if err := e.transact(r.Context, func(tx *sql.Tx) error {
		_, err := e.loadQueue(tx, q.location, q.id)
		var missing *rest.Error
		if err == nil {
			return rest.Exists("Queue already exists (queue=%s).", q.id)
		}
		if !errors.As(err, &missing) {
			return err
		}
		return e.insertQueue(tx, q, r.Now)
	}); err != nil {
		return nil, err
	}
	return e.queueReply(r.Context, q)
}

func (e *Engine) getQueue(r *rest.Request) (any, error) {
	return e.changeQueue(r, func(*sql.Tx, *queue) error { return nil })
}

// changeQueue runs work on the queue in the path and replies with it.
func (e *Engine) changeQueue(r *rest.Request, work func(*sql.Tx, *queue) error) (any, error) {
	var q *queue
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		if q, err = e.loadQueue(tx, r.IDs[0], r.IDs[1]); err != nil {
			return err
		}
		return work(tx, q)
	}); err != nil {
		return nil, err
	}
	e.notify()
	return e.queueReply(r.Context, q)
}

func (e *Engine) listQueues(r *rest.Request) (any, error) {
	found := []*queue{}
	if err := e.transact(r.Context, func(tx *sql.Tx) error {
		rows, err := tx.Query(queueColumns+"project=? AND location=? ORDER BY id", e.config.Project, r.IDs[0])
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			q, err := scanQueue(rows.Scan)
			if err != nil {
				return err
			}
			found = append(found, q)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	all := []map[string]any{}
	for _, q := range found {
		reply, err := e.queueReply(r.Context, q)
		if err != nil {
			return nil, err
		}
		all = append(all, reply)
	}
	return rest.List(r, "queues", maxPage, all, nameOf)
}

func nameOf(resource map[string]any) string { return resource["name"].(string) }

// patchQueue changes a queue, or creates it when there is none.
func (e *Engine) patchQueue(r *rest.Request) (any, error) {
	var given queueSpec
	if err := r.Decode("Queue", whyQueue, &given); err != nil {
		return nil, err
	}
	q := &queue{location: r.IDs[0], id: r.IDs[1]}
	if given.Name != "" && given.Name != e.queueName(q) {
		return nil, rest.Invalid("Queue.name differs from the name in the path.")
	}
	if err := e.transact(r.Context, func(tx *sql.Tx) error {
		found, err := e.loadQueue(tx, q.location, q.id)
		var missing *rest.Error
		if err != nil && !errors.As(err, &missing) {
			return err
		}
		if err == nil {
			q = found
		}
		spec := given
		if mask := r.Query.Get("updateMask"); mask != "" {
			spec = queueSpec{}
			if err := rest.Merge(mask, changeable, q.spec, given, &spec); err != nil {
				return err
			}
		}
		if err := spec.check(); err != nil {
			return err
		}
		q.spec = spec
		if found == nil {
			return e.insertQueue(tx, q, r.Now)
		}
		raw, err := json.Marshal(spec)
		if err == nil {
			_, err = tx.Exec("UPDATE gcp_cloudtasks_queues SET spec=?, tokens=min(tokens, ?) WHERE seq=?", string(raw), spec.RateLimits.MaxBurstSize, q.seq)
		}
		return err
	}); err != nil {
		return nil, err
	}
	e.notify()
	return e.queueReply(r.Context, q)
}

func (e *Engine) deleteQueue(r *rest.Request) (any, error) {
	return struct{}{}, e.transact(r.Context, func(tx *sql.Tx) error {
		var seq int64
		err := tx.QueryRow("DELETE FROM gcp_cloudtasks_queues WHERE project=? AND location=? AND id=? RETURNING seq", e.config.Project, r.IDs[0], r.IDs[1]).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return missingQueue(r.IDs[1])
		}
		return err
	})
}

func (e *Engine) setPaused(r *rest.Request, paused bool) (any, error) {
	if err := r.Decode("request", "it is empty.", &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeQueue(r, func(tx *sql.Tx, q *queue) error {
		q.paused = paused
		_, err := tx.Exec("UPDATE gcp_cloudtasks_queues SET paused=? WHERE seq=?", paused, q.seq)
		return err
	})
}

func (e *Engine) pauseQueue(r *rest.Request) (any, error) { return e.setPaused(r, true) }

func (e *Engine) resumeQueue(r *rest.Request) (any, error) { return e.setPaused(r, false) }

func (e *Engine) purgeQueue(r *rest.Request) (any, error) {
	if err := r.Decode("PurgeQueueRequest", "it is empty.", &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeQueue(r, func(tx *sql.Tx, q *queue) error {
		if err := endTasks(tx, q, "queue=?", q.seq, r.Now); err != nil {
			return err
		}
		q.purged = r.Now.UnixMilli()
		_, err := tx.Exec("UPDATE gcp_cloudtasks_queues SET purged=? WHERE seq=?", q.purged, q.seq)
		return err
	})
}

// endTasks removes the tasks of a queue that where selects. A name that the
// caller gave stays taken for a while.
func endTasks(tx *sql.Tx, q *queue, where string, value any, now time.Time) error {
	for _, step := range []struct {
		query  string
		values []any
	}{
		{"INSERT OR REPLACE INTO gcp_cloudtasks_names(queue, id, ended) SELECT queue, id, ? FROM gcp_cloudtasks_tasks WHERE named=1 AND queue=? AND " + where, []any{now.UnixMilli(), q.seq, value}},
		{"DELETE FROM gcp_cloudtasks_tasks WHERE queue=? AND " + where, []any{q.seq, value}},
		{"DELETE FROM gcp_cloudtasks_names WHERE queue=? AND ended<=?", []any{q.seq, now.Add(-nameWindow).UnixMilli()}},
		{"DELETE FROM gcp_cloudtasks_names WHERE queue=?1 AND seq<=(SELECT seq FROM gcp_cloudtasks_names WHERE queue=?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)", []any{q.seq, maxNames}},
	} {
		if _, err := tx.Exec(step.query, step.values...); err != nil {
			return err
		}
	}
	return nil
}
