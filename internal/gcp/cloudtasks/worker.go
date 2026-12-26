package cloudtasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retry"
)

// idle is the longest time without a look at the queues.
const idle = time.Minute

// Run sends the tasks that are due, one at a time, until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		sent, wait, err := e.sendNext(ctx)
		if sent && err == nil {
			continue
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("Cloud Tasks could not send a task", "error", err)
			wait = time.Second
		}
		again := time.NewTimer(min(max(wait, time.Millisecond), idle))
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-again.C:
		}
		again.Stop()
	}
}

// sendNext makes one attempt. Without a task that is due, it returns the time
// until the next one. No transaction is open while the application works.
func (e *Engine) sendNext(ctx context.Context) (sent bool, wait time.Duration, err error) {
	q, t, wait, err := e.take(ctx)
	if err != nil || t == nil {
		return false, wait, err
	}
	target := t.spec.Request
	target.AppEngineRouting = q.routed(t)
	marks := [][2]string{{"X-AppEngine-QueueName", q.id}, {"X-AppEngine-TaskName", t.id}, {"X-AppEngine-TaskRetryCount", strconv.Itoa(t.dispatches - 1)},
		{"X-AppEngine-TaskExecutionCount", strconv.Itoa(t.responses)}, {"X-AppEngine-TaskETA", fmt.Sprintf("%.6f", float64(t.due)/1000)}}
	if t.previous > 0 {
		marks = append(marks, [2]string{"X-AppEngine-TaskPreviousResponse", strconv.Itoa(t.previous)})
	}
	outcome, err := e.config.Send(ctx, &target, marks)
	if err != nil {
		return false, 0, err // The task is still due, also after a restart.
	}
	return true, 0, e.finish(context.WithoutCancel(ctx), q, t, outcome)
}

// take starts the next attempt: that of a task that was forced to run, else
// that of the oldest task that is due in the queue whose last turn is longest
// ago. So a queue full of slow tasks does not hold back the others.
func (e *Engine) take(ctx context.Context) (q *queue, t *task, wait time.Duration, err error) {
	now := e.config.Now()
	wait = idle
	err = e.transact(ctx, func(tx *sql.Tx) error {
		if err := e.expire(tx, now); err != nil {
			return err
		}
		queues, err := e.waiting(tx)
		if err != nil {
			return err
		}
		var chosen struct {
			seq, due int64
			forced   bool
		}
		for _, candidate := range queues {
			c := chosen
			if err := tx.QueryRow(`SELECT * FROM (SELECT seq, due, 1 FROM gcp_cloudtasks_tasks WHERE queue=?1 AND forced>0 ORDER BY due LIMIT 1)
 UNION ALL SELECT * FROM (SELECT seq, due, 0 FROM gcp_cloudtasks_tasks WHERE queue=?1 ORDER BY due, seq LIMIT 1) LIMIT 1`, candidate.seq).Scan(&c.seq, &c.due, &c.forced); err != nil {
				return err
			}
			if !c.forced {
				if candidate.paused {
					continue
				}
				if left := max(candidate.refill(now), time.UnixMilli(c.due).Sub(now)); left > 0 {
					wait = min(wait, left)
					continue
				}
			}
			if q == nil || c.forced && !chosen.forced || c.forced == chosen.forced && candidate.served < q.served {
				q, chosen = candidate, c
			}
		}
		if q == nil {
			return nil
		}
		if !chosen.forced {
			q.tokens--
		}
		if _, err := tx.Exec("UPDATE gcp_cloudtasks_queues SET tokens=?, refilled=?, served=(SELECT max(served)+1 FROM gcp_cloudtasks_queues) WHERE seq=?", q.tokens, q.refilled, q.seq); err != nil {
			return err
		}
		t, err = scanTask(tx.QueryRow(taskColumns+"t.seq=?", chosen.seq).Scan)
		if errors.As(err, new(damaged)) {
			// It keeps its place until its age ends it, and holds back no other.
			slog.Error("Cloud Tasks leaves out a task", "error", err)
			q, t, wait = nil, nil, 0
			_, err = tx.Exec("UPDATE gcp_cloudtasks_tasks SET forced=0, due=created+? WHERE seq=?", maxAge.Milliseconds(), chosen.seq)
		}
		if err != nil || t == nil {
			return err
		}
		if t.dispatches++; t.first == 0 {
			t.first = now.UnixMilli()
		}
		t.last = attempt{ScheduleTime: rest.Stamp(time.UnixMilli(t.due)), DispatchTime: rest.Stamp(now)}
		last, err := json.Marshal(t.last)
		if err == nil {
			_, err = tx.Exec("UPDATE gcp_cloudtasks_tasks SET forced=?, dispatches=?, first=?, last=? WHERE seq=?", map[bool]int{true: 2}[chosen.forced], t.dispatches, t.first, string(last), t.seq)
		}
		return err
	})
	if err != nil {
		return nil, nil, 0, err
	}
	return q, t, wait, nil
}

// waiting returns the queues that have a task. One that cannot be read does not
// hold back the others.
func (e *Engine) waiting(tx *sql.Tx) ([]*queue, error) {
	rows, err := tx.Query(queueColumns+"project=? AND EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks t WHERE t.queue=gcp_cloudtasks_queues.seq) ORDER BY seq", e.config.Project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []*queue{}
	for rows.Next() {
		q, err := scanQueue(rows.Scan)
		if errors.As(err, new(damaged)) {
			slog.Error("Cloud Tasks leaves out a queue", "error", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		all = append(all, q)
	}
	return all, rows.Err()
}

// expire ends the tasks that are too old.
func (e *Engine) expire(tx *sql.Tx, now time.Time) error {
	before := now.Add(-maxAge).UnixMilli()
	var old bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE created<=?)", before).Scan(&old); err != nil || !old {
		return err
	}
	queues, err := e.waiting(tx)
	if err != nil {
		return err
	}
	for _, q := range queues {
		if err := endTasks(tx, q, "created<=?", before, now); err != nil {
			return err
		}
	}
	return nil
}

// refill adds the tokens that the queue got since the last look, and returns
// the time until it has one: the bucket of RateLimits.maxBurstSize.
func (q *queue) refill(now time.Time) time.Duration {
	rate := q.spec.RateLimits.MaxDispatchesPerSecond
	if passed := now.UnixMilli() - q.refilled; passed > 0 {
		q.tokens = min(q.tokens+float64(passed)/1000*rate, float64(q.spec.RateLimits.MaxBurstSize))
	}
	if q.refilled = now.UnixMilli(); q.tokens >= 1 {
		return 0
	}
	// The slowest rates take longer than a time.Duration can say.
	return time.Duration(min(math.Ceil((1-q.tokens)/rate*1000), float64(idle.Milliseconds()))) * time.Millisecond
}

// finish records the response of an attempt. A success and the last failure
// end the task. A task that was deleted meanwhile stays deleted.
func (e *Engine) finish(ctx context.Context, q *queue, t *task, outcome appengine.Outcome) error {
	now := e.config.Now()
	return e.transact(ctx, func(tx *sql.Tx) error {
		r := q.spec.RetryConfig
		if outcome.OK() || r.over(t.dispatches, now.Sub(time.UnixMilli(t.first))) {
			return endTasks(tx, q, "seq=?", t.seq, now)
		}
		t.last.ResponseTime, t.last.ResponseStatus = rest.Stamp(now), &outcome.Status
		last, err := json.Marshal(t.last)
		if err != nil {
			return err
		}
		// A run that was asked for meanwhile stays, with its time.
		_, err = tx.Exec("UPDATE gcp_cloudtasks_tasks SET responses=responses+1, previous=?, last=?, due=CASE WHEN forced=1 THEN due ELSE ? END, forced=(forced=1) WHERE seq=?",
			outcome.HTTP, string(last), now.Add(retry.Backoff{Min: time.Duration(*r.MinBackoff), Max: time.Duration(*r.MaxBackoff), Doublings: *r.MaxDoublings}.After(t.dispatches)).UnixMilli(), t.seq)
		return err
	})
}

// over says whether there is no further attempt after so many in this time.
// Both limits have to be reached, and one that is not set does not count.
func (r *retryConfig) over(attempts int, passed time.Duration) bool {
	if r.MaxAttempts == -1 && r.MaxRetryDuration == nil {
		return false
	}
	return (r.MaxAttempts == -1 || attempts >= r.MaxAttempts) && (r.MaxRetryDuration == nil || passed >= time.Duration(*r.MaxRetryDuration))
}
