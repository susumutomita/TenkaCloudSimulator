package cloudscheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retry"
)

// idle is the longest time without a look at the jobs.
const idle = time.Minute

// Run runs the jobs until ctx ends. The attempts of a kind of target come one
// at a time. A request to App Engine can wait for other work of the simulator,
// so the messages to Pub/Sub have a loop of their own.
func (e *Engine) Run(ctx context.Context) {
	for ; ctx.Err() == nil; e.pause(ctx, nil, time.Second) {
		err := e.resume(ctx)
		if err == nil {
			break
		}
		e.report(ctx, err)
	}
	var both sync.WaitGroup
	both.Go(func() { e.loop(ctx, toPubSub) })
	both.Go(func() { e.loop(ctx, toAppEngine) })
	both.Wait()
}

// The kinds of targets.
const (
	toPubSub = iota
	toAppEngine
	kinds
)

func (j *job) kind() int {
	if j.spec.AppEngineHTTPTarget != nil {
		return toAppEngine
	}
	return toPubSub
}

func (e *Engine) loop(ctx context.Context, kind int) {
	for ctx.Err() == nil {
		ran, wait, err := e.runNext(ctx, kind)
		if ran && err == nil {
			continue
		}
		if err != nil {
			e.report(ctx, err)
			wait = time.Second
		}
		e.pause(ctx, e.wake[kind], wait)
	}
}

func (e *Engine) report(ctx context.Context, err error) {
	if ctx.Err() == nil {
		slog.Error("Cloud Scheduler could not run a job", "error", err)
	}
}

func (e *Engine) pause(ctx context.Context, wake <-chan struct{}, wait time.Duration) {
	again := time.NewTimer(min(max(wait, time.Millisecond), idle))
	defer again.Stop()
	select {
	case <-ctx.Done():
	case <-wake:
	case <-again.C:
	}
}

// resume skips the times that passed while the simulator was stopped. An
// execution that the stop interrupted, or that a caller asked for, goes on.
func (e *Engine) resume(ctx context.Context) error {
	now := e.config.Now()
	return e.transact(ctx, func(tx *sql.Tx) error {
		missed, err := e.readJobs(tx, true, "project=? AND next<?", e.config.Project, now.UnixMilli())
		if err != nil {
			return err
		}
		for _, j := range missed {
			if j.started == 0 && !j.forced {
				j.plan(now)
			} else {
				next, _ := j.cron.next(now)
				j.next = next.UnixMilli()
			}
			if err := j.save(tx); err != nil {
				return err
			}
		}
		return nil
	})
}

// runNext makes one attempt. Without a job that is due, it returns the time
// until the next one. No transaction is open during the attempt.
func (e *Engine) runNext(ctx context.Context, kind int) (ran bool, wait time.Duration, err error) {
	j, wait, err := e.take(ctx, kind)
	if err != nil || j == nil {
		return false, wait, err
	}
	outcome, err := e.attempt(ctx, j)
	if err != nil {
		return false, 0, err // The same execution goes on with the next take.
	}
	return true, 0, e.finish(context.WithoutCancel(ctx), j, outcome)
}

func (e *Engine) take(ctx context.Context, kind int) (taken *job, wait time.Duration, err error) {
	now := e.config.Now()
	err = e.transact(ctx, func(tx *sql.Tx) error {
		const waiting = "project=? AND kind=? AND (paused=0 OR forced=1 OR started>0)"
		var due sql.NullInt64
		if err := tx.QueryRow("SELECT min(due) FROM gcp_cloudscheduler_jobs WHERE "+waiting+" AND due>?", e.config.Project, kind, now.UnixMilli()).Scan(&due); err != nil {
			return err
		}
		if wait = idle; due.Valid {
			wait = time.UnixMilli(due.Int64).Sub(now)
		}
		// Only the jobs that are due are read, with their schedules.
		ready, err := e.readJobs(tx, true, waiting+" AND due<=? ORDER BY due, seq", e.config.Project, kind, now.UnixMilli())
		if err != nil || len(ready) == 0 {
			return err
		}
		j := ready[0]
		if j.forced || j.started == 0 { // a new execution, for the time that is due
			j.started, j.planned, j.tries, j.retries = now.UnixMilli(), j.due, 0, 0
			if j.next <= now.UnixMilli() { // A run that was asked for leaves the schedule as it is.
				next, _ := j.cron.next(now)
				j.next = next.UnixMilli()
			}
			j.forced = false
		}
		j.last, j.tries, j.attempt = now.UnixMilli(), j.tries+1, j.attempt+1
		taken = j
		return j.save(tx)
	})
	if err != nil {
		return nil, 0, err
	}
	return taken, wait, nil
}

func (e *Engine) attempt(ctx context.Context, j *job) (appengine.Outcome, error) {
	if p := j.spec.PubsubTarget; p != nil {
		_, err := e.config.Publish(ctx, p.TopicName, p.Data, p.Attributes)
		var refused *rest.Error
		if errors.As(err, &refused) {
			return appengine.NewOutcome(refused.Code, refused.Message), nil
		}
		return appengine.NewOutcome(http.StatusOK, ""), err
	}
	return e.config.Send(ctx, j.spec.AppEngineHTTPTarget, [][2]string{{"X-CloudScheduler", "true"}, {"X-CloudScheduler-JobName", j.id},
		{"X-CloudScheduler-ScheduleTime", time.UnixMilli(j.planned).UTC().Format(time.RFC3339)}})
}

// finish records how an attempt ended, and plans a retry or the next
// execution. A job that was changed meanwhile keeps its new plan.
func (e *Engine) finish(ctx context.Context, done *job, outcome appengine.Outcome) error {
	now := e.config.Now()
	status, err := json.Marshal(outcome.Status)
	if err != nil {
		return err
	}
	return e.transact(ctx, func(tx *sql.Tx) error {
		j, err := scanJob(tx.QueryRow(jobColumns+"seq=? AND attempt=?", done.seq, done.attempt).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j.status = string(status)
		again, due := j.retry(now, outcome), j.next
		if !again.IsZero() {
			due = again.UnixMilli()
		} else {
			j.started = 0
		}
		if !j.forced { // A run that was asked for meanwhile comes first.
			j.due = due
		}
		return j.save(tx)
	})
}

// retry returns the time of the next attempt of the execution, zero when it
// has none. An execution ends before the next one begins.
func (j *job) retry(now time.Time, outcome appengine.Outcome) time.Time {
	r := j.spec.RetryConfig
	limit := time.Duration(*r.MaxRetryDuration)
	// App Engine itself is not ready: this attempt does not count.
	system := outcome.HTTP == http.StatusServiceUnavailable && j.spec.AppEngineHTTPTarget != nil
	if outcome.OK() || !system && j.retries >= r.RetryCount && now.Sub(time.UnixMilli(j.started)) >= limit {
		return time.Time{}
	}
	if !system {
		j.retries++
	}
	again := now.Add(retry.Backoff{Min: time.Duration(*r.MinBackoffDuration), Max: time.Duration(*r.MaxBackoffDuration), Doublings: *r.MaxDoublings}.After(j.tries))
	if again.UnixMilli() >= j.next {
		return time.Time{}
	}
	return again
}
