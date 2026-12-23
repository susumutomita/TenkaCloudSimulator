package dataflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

// currentRun lets a cancellation stop the run of its job.
type currentRun struct {
	job  int64
	stop context.CancelFunc
}

// failure is why a pipeline failed, for the messages of its job.
type failure string

func (f failure) Error() string { return string(f) }

var errOutput = failure(fmt.Sprintf("The output is larger than the limit of the simulator, %d bytes.", maxOutput))

// Run runs the accepted jobs, one at a time, until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := e.runNext(ctx)
		if worked && err == nil {
			continue
		}
		var again <-chan time.Time
		if err != nil {
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-again:
		}
	}
}

// runNext runs the next job and reports whether there was one. No transaction
// is open while it counts.
func (e *Engine) runNext(ctx context.Context) (bool, error) {
	next, err := e.take(ctx)
	if err != nil || next == nil {
		return false, err
	}
	if next.state != running {
		return true, nil
	}
	run, stop := context.WithTimeout(ctx, runLimit)
	defer stop()
	e.current.Store(&currentRun{next.seq, stop})
	defer e.current.Store(nil)
	counted, err := e.count(run, next.spec)
	var shards [][]byte
	if err == nil {
		if shards = counted.shards(); shards == nil {
			err = errOutput
		}
	}
	if ctx.Err() != nil {
		return false, nil // The job runs again after the next start.
	}
	if errors.Is(run.Err(), context.DeadlineExceeded) {
		err = failure(fmt.Sprintf("The job ran over the limit of the simulator, %s.", runLimit))
	}
	if err == nil {
		err = e.end(ctx, next.seq, func(tx *sql.Tx, j *job) error { return e.finish(ctx, tx, j, counted, shards) })
	}
	var why failure
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &why):
	case run.Err() != nil:
		why = "The job was stopped." // end finds the cancellation first.
	default:
		return false, err // take gives up after some attempts.
	}
	return true, e.end(ctx, next.seq, func(tx *sql.Tx, j *job) error {
		return e.set(tx, j, failed, errorful, "Workflow failed. Causes: "+string(why))
	})
}

// take starts the next job: the one that a stop or a storage error
// interrupted, else the oldest one in the queue. A job that it ends instead
// has another state than RUNNING.
func (e *Engine) take(ctx context.Context) (*job, error) {
	var next *job
	err := e.transact(ctx, func(tx *sql.Tx) error {
		var seq int64
		err := tx.QueryRow("SELECT seq FROM gcp_dataflow_jobs WHERE project=? AND ended='' ORDER BY state='QUEUED', seq LIMIT 1", e.config.Project).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j, err := loadJob(tx, "seq=?", seq)
		if next = &j; errors.Is(err, errDamaged) {
			slog.Error("a stored Dataflow job is damaged and cannot run", "job", j.id, "error", err)
			j.messages, j.metrics = nil, nil
			return e.set(tx, &j, failed, errorful, "The stored job is damaged and cannot run.")
		}
		if err != nil {
			return err
		}
		j.attempts++
		switch {
		case j.state == cancelling:
			return e.set(tx, &j, cancelled, basic, "The job was cancelled. It wrote no output.")
		case j.attempts > maxAttempts:
			return e.set(tx, &j, failed, errorful, fmt.Sprintf("Workflow failed. Causes: The simulator stopped or could not store the result in each of %d runs.", maxAttempts))
		case j.state == running:
			return e.set(tx, &j, running, warning, "The simulator stopped or could not store the result during the last run, which wrote no output. The pipeline starts again.")
		}
		return e.set(tx, &j, running, basic, "The pipeline started in the simulator process. There is no worker VM.")
	})
	if err != nil {
		return nil, err
	}
	return next, nil
}

// end ends a running job by work, or as cancelled when that was requested.
func (e *Engine) end(ctx context.Context, seq int64, work func(*sql.Tx, *job) error) error {
	return e.transact(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		j, err := loadJob(tx, "seq=?", seq)
		if err != nil {
			return err
		}
		if j.state == cancelling {
			return e.set(tx, &j, cancelled, basic, "The job was cancelled. It wrote no output.")
		}
		return work(tx, &j)
	})
}

// count reads the objects of the input, each in a transaction of its own.
func (e *Engine) count(ctx context.Context, spec jobSpec) (*wordCount, error) {
	input, _ := parseLocation(spec.InputFile)
	prefix, matches, err := input.pattern()
	if err != nil {
		return nil, failure("The input is not a valid pattern: " + spec.InputFile)
	}
	objects, err := storage.ListProjectObjects(ctx, e.db, e.config.Environment, e.config.Project, input.bucket, prefix)
	if err != nil && !errors.Is(err, storage.ErrBucketNotFound) {
		return nil, err
	}
	objects = slices.DeleteFunc(objects, func(o storage.ProjectObject) bool { return !matches(o.Name) })
	if len(objects) == 0 {
		return nil, failure("No files matched spec: " + spec.InputFile + ". The simulator reads only buckets of this project in its own Cloud Storage.")
	}
	counted, left := &wordCount{words: map[string]int64{}}, int64(maxInput)
	for _, o := range objects {
		if lower := strings.ToLower(o.Name); slices.ContainsFunc(compressed, func(ending string) bool { return strings.HasSuffix(lower, ending) }) {
			return nil, failure("The simulator does not decompress the input " + o.Name + ".")
		}
		data, err := storage.ReadProjectObject(ctx, e.db, e.config.Environment, e.config.Project, input.bucket, o.Name, left)
		switch {
		case errors.Is(err, storage.ErrObjectTooLarge):
			return nil, failure(fmt.Sprintf("The input is larger than the limit of the simulator, %d bytes.", maxInput))
		case errors.Is(err, storage.ErrObjectNotFound):
			return nil, failure("The input " + o.Name + " was deleted during the run.")
		case err != nil:
			return nil, err
		}
		left -= int64(len(data))
		if !counted.add(data) {
			return nil, errOutput
		}
	}
	return counted, ctx.Err()
}

// finish writes the output and ends the job in one transaction, so that a job
// is done exactly when its output is there.
func (e *Engine) finish(ctx context.Context, tx *sql.Tx, j *job, c *wordCount, shards [][]byte) error {
	output, _ := parseLocation(j.spec.Output)
	written := 0
	for i, text := range shards {
		written += len(text)
		name := shardName(output.object, i, len(shards))
		err := storage.WriteProjectText(context.WithoutCancel(ctx), tx, e.config.Environment, e.config.Project, output.bucket, name, text)
		switch {
		case errors.Is(err, storage.ErrBucketNotFound):
			return failure("The bucket of the output does not exist in this project: " + output.bucket)
		case errors.Is(err, storage.ErrWriteRefused):
			return failure("Cloud Storage has no room for the output gs://" + output.bucket + "/" + name + ", or the name is too long.")
		case err != nil:
			return err
		}
	}
	now := e.stamp()
	j.say(now, basic, fmt.Sprintf("ReadLines read %d lines (%d bytes) from %d objects that match %s.", c.lines, c.bytes, c.objects, j.spec.InputFile))
	j.say(now, basic, fmt.Sprintf("WordCount.CountWords counted %d words, %d of them distinct, and %d empty lines.", c.tokens, len(c.words), c.empty))
	first := "gs://" + output.bucket + "/" + shardName(output.object, 0, len(shards))
	j.say(now, basic, fmt.Sprintf("WriteCounts wrote %d lines (%d bytes) to %d objects, the first of which is %s.", len(c.words), written, len(shards), first))
	add := func(origin, name string, value int64, context map[string]string) {
		m := metric{Kind: "Sum", Scalar: value, UpdateTime: now}
		m.Name.Origin, m.Name.Name, m.Name.Context = origin, name, context
		j.metrics = append(j.metrics, m)
	}
	add("user", "emptyLines", c.empty, map[string]string{"namespace": "com.google.cloud.teleport.templates.WordCount$ExtractWordsFn", "step": "WordCount.CountWords/ParDo(ExtractWords)"})
	for _, step := range []struct {
		output string
		count  int64
	}{{"ReadLines/Read.out0", c.lines}, {"WordCount.CountWords/ParDo(ExtractWords).out0", c.tokens}, {"WordCount.CountWords/Count.PerElement.out0", int64(len(c.words))}, {"MapElements/Map.out0", int64(len(c.words))}} {
		add("dataflow/v1b3", "ElementCount", step.count, map[string]string{"output_user_name": step.output, "original_name": step.output + "-ElementCount"})
	}
	add("simulator", "ObjectsRead", c.objects, nil)
	add("simulator", "BytesRead", c.bytes, nil)
	add("simulator", "ObjectsWritten", int64(len(shards)), nil)
	add("simulator", "BytesWritten", int64(written), nil)
	return e.set(tx, j, done, basic, "The job is done.")
}
