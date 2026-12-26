package cloudscheduler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// jobSpec is a Job. The members without a use are output only: a client may
// send back what it read.
type jobSpec struct {
	Name                string            `json:"name,omitempty"`
	Description         string            `json:"description,omitempty"`
	PubsubTarget        *pubsubTarget     `json:"pubsubTarget,omitempty"`
	AppEngineHTTPTarget *appengine.Target `json:"appEngineHttpTarget,omitempty"`
	Schedule            string            `json:"schedule,omitempty"`
	TimeZone            string            `json:"timeZone,omitempty"`
	RetryConfig         retryConfig       `json:"retryConfig"`
	AttemptDeadline     *rest.Duration    `json:"attemptDeadline,omitempty"`
	State               json.RawMessage   `json:"state,omitempty"`
	Status              json.RawMessage   `json:"status,omitempty"`
	UserUpdateTime      json.RawMessage   `json:"userUpdateTime,omitempty"`
	ScheduleTime        json.RawMessage   `json:"scheduleTime,omitempty"`
	LastAttemptTime     json.RawMessage   `json:"lastAttemptTime,omitempty"`
}

type pubsubTarget struct {
	TopicName  string     `json:"topicName,omitempty"`
	Data       rest.Bytes `json:"data,omitempty"`
	Attributes rest.Texts `json:"attributes,omitempty"`
}

type retryConfig struct {
	RetryCount         int            `json:"retryCount,omitempty"`
	MaxRetryDuration   *rest.Duration `json:"maxRetryDuration,omitempty"`
	MinBackoffDuration *rest.Duration `json:"minBackoffDuration,omitempty"`
	MaxBackoffDuration *rest.Duration `json:"maxBackoffDuration,omitempty"`
	MaxDoublings       *int           `json:"maxDoublings,omitempty"`
}

const whyJob = "a job of the simulator has a name, a description, a schedule, a timeZone, a pubsubTarget or an appEngineHttpTarget, a retryConfig and an attemptDeadline. It has no HTTP target."

// changeable are the fields of a job that updateMask can name.
var changeable = []string{"description", "pubsubTarget", "appEngineHttpTarget", "schedule", "timeZone", "retryConfig", "attemptDeadline"}

type job struct {
	seq, updated, next, due, planned, started, attempt, last int64
	location, id                                             string
	tries, retries                                           int
	paused, forced                                           bool
	status                                                   string
	spec                                                     jobSpec
	cron                                                     *cron
}

func (e *Engine) jobName(j *job) string {
	return "projects/" + e.config.Project + "/locations/" + j.location + "/jobs/" + j.id
}

func standard[T any](value **T, given T) {
	if *value == nil {
		*value = &given
	}
}

const (
	minDeadline = 15 * time.Second
	maxDeadline = 24*time.Hour + 15*time.Second
)

// check checks a job, reads its schedule and writes in it what a member that
// was not given stands for.
func (e *Engine) check(ctx context.Context, j *job) (err error) {
	s, r := &j.spec, &j.spec.RetryConfig
	s.Name, s.State, s.Status, s.UserUpdateTime, s.ScheduleTime, s.LastAttemptTime = "", nil, nil, nil, nil, nil
	if len(s.Description) > 4*maxDescription || utf8.RuneCountInString(s.Description) > maxDescription {
		return rest.Invalid("Job.description must have at most %d characters.", maxDescription)
	}
	if j.cron, err = parseCron(s.Schedule, s.TimeZone); err != nil {
		return err
	}
	if _, comes := j.cron.next(e.config.Now()); !comes {
		return rest.Invalid("Job.schedule never comes.")
	}
	if s.TimeZone == "" {
		s.TimeZone = "UTC"
	}
	standard(&r.MaxRetryDuration, 0)
	standard(&r.MinBackoffDuration, rest.Duration(5*time.Second))
	standard(&r.MaxBackoffDuration, rest.Duration(time.Hour))
	standard(&r.MaxDoublings, 5)
	switch {
	case r.RetryCount < 0 || r.RetryCount > 5:
		return rest.Invalid("Job.retryConfig.retryCount must be from 0 to 5.")
	case *r.MaxDoublings < 0:
		return rest.Invalid("Job.retryConfig.maxDoublings must not be negative.")
	case *r.MinBackoffDuration > *r.MaxBackoffDuration:
		return rest.Invalid("Job.retryConfig.minBackoffDuration must not be longer than maxBackoffDuration.")
	case (s.PubsubTarget == nil) == (s.AppEngineHTTPTarget == nil):
		return rest.Invalid("Job must have one target, pubsubTarget or appEngineHttpTarget.")
	}
	if p := s.PubsubTarget; p != nil {
		return e.config.CheckMessage(p.TopicName, p.Data, p.Attributes)
	}
	t := s.AppEngineHTTPTarget
	if err := t.Check("Job.appEngineHttpTarget"); err != nil {
		return err
	}
	if t.HTTPMethod == "PATCH" || t.HTTPMethod == "OPTIONS" {
		return rest.Invalid("Job.appEngineHttpTarget.httpMethod must not be PATCH or OPTIONS.")
	}
	if d := s.AttemptDeadline; d != nil && *d != 0 && (*d < rest.Duration(minDeadline) || *d > rest.Duration(maxDeadline)) {
		return rest.Invalid("Job.attemptDeadline must be from 15 seconds to 24 hours and 15 seconds.")
	}
	region, _, err := e.config.Route(ctx, nil)
	if err != nil && !errors.Is(err, appengine.ErrNoApplication) {
		return err
	}
	if err != nil || region != j.location {
		return rest.FailedPrecondition("A job with an App Engine target needs an App Engine application of the project in the region of the job, %s. The region of the application is %q.", j.location, region)
	}
	return nil
}

// plan forgets the execution that is under way and waits for the next time of
// the schedule. A run that was asked for and has not begun still comes first.
func (j *job) plan(now time.Time) {
	next, _ := j.cron.next(now)
	j.next, j.started, j.tries, j.retries = next.UnixMilli(), 0, 0, 0
	if !j.forced {
		j.due = j.next
	}
	j.attempt++
}

const jobColumns = "SELECT seq, location, id, spec, updated, paused, forced, next, due, planned, started, attempt, tries, retries, last, status FROM gcp_cloudscheduler_jobs WHERE "

func scanJob(scan func(...any) error) (*job, error) {
	j, spec := &job{}, ""
	err := scan(&j.seq, &j.location, &j.id, &spec, &j.updated, &j.paused, &j.forced, &j.next, &j.due, &j.planned, &j.started, &j.attempt, &j.tries, &j.retries, &j.last, &j.status)
	if err != nil {
		return nil, err
	}
	broken := damaged(j.location + "/" + j.id)
	if err := json.Unmarshal([]byte(spec), &j.spec); err != nil {
		return nil, broken
	}
	r := j.spec.RetryConfig
	if r.MaxRetryDuration == nil || r.MinBackoffDuration == nil || r.MaxBackoffDuration == nil || r.MaxDoublings == nil || (j.spec.PubsubTarget == nil) == (j.spec.AppEngineHTTPTarget == nil) {
		return nil, broken
	}
	if j.cron, err = parseCron(j.spec.Schedule, j.spec.TimeZone); err != nil {
		return nil, broken
	}
	return j, nil
}

// damaged is a stored job that cannot be read. It still can be deleted.
type damaged string

func (d damaged) Error() string { return "the stored job " + string(d) + " is damaged" }

func (e *Engine) loadJob(tx *sql.Tx, location, id string) (*job, error) {
	j, err := scanJob(tx.QueryRow(jobColumns+"project=? AND location=? AND id=?", e.config.Project, location, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingJob(id)
	}
	return j, err
}

func missingJob(id string) error { return rest.NotFound("Job not found (job=%.80s).", id) }

// save stores all of a job that can change.
func (j *job) save(tx *sql.Tx) error {
	spec, err := json.Marshal(j.spec)
	if err == nil {
		_, err = tx.Exec("UPDATE gcp_cloudscheduler_jobs SET kind=?, spec=?, updated=?, paused=?, forced=?, next=?, due=?, planned=?, started=?, attempt=?, tries=?, retries=?, last=?, status=? WHERE seq=?",
			j.kind(), string(spec), j.updated, j.paused, j.forced, j.next, j.due, j.planned, j.started, j.attempt, j.tries, j.retries, j.last, j.status, j.seq)
	}
	return err
}

// jobReply writes a job. It reads the application, so no transaction is open.
func (e *Engine) jobReply(ctx context.Context, j *job) (map[string]any, error) {
	s := j.spec
	reply := map[string]any{"name": e.jobName(j), "schedule": s.Schedule, "timeZone": s.TimeZone, "retryConfig": s.RetryConfig, "state": "ENABLED", "userUpdateTime": rest.Stamp(time.UnixMilli(j.updated))}
	if s.Description != "" {
		reply["description"] = s.Description
	}
	if s.AttemptDeadline != nil && *s.AttemptDeadline > 0 {
		reply["attemptDeadline"] = s.AttemptDeadline
	}
	if s.PubsubTarget != nil {
		reply["pubsubTarget"] = s.PubsubTarget
	} else {
		target := *s.AppEngineHTTPTarget
		_, route, err := e.config.Route(ctx, target.AppEngineRouting)
		if err != nil && !errors.Is(err, appengine.ErrNoApplication) {
			return nil, err
		}
		target.AppEngineRouting = &route
		reply["appEngineHttpTarget"] = target
	}
	switch {
	case j.paused && !j.forced && j.started == 0:
		reply["state"] = "PAUSED"
	case j.paused:
		reply["state"], reply["scheduleTime"] = "PAUSED", rest.Stamp(time.UnixMilli(j.due))
	default:
		reply["scheduleTime"] = rest.Stamp(time.UnixMilli(j.due))
	}
	if j.last > 0 {
		reply["lastAttemptTime"] = rest.Stamp(time.UnixMilli(j.last))
	}
	if j.status != "" {
		reply["status"] = json.RawMessage(j.status)
	}
	return reply, nil
}

func (e *Engine) createJob(r *rest.Request) (any, error) {
	j := &job{location: r.IDs[0], updated: r.Now.UnixMilli()}
	if err := r.Decode("Job", whyJob, &j.spec); err != nil {
		return nil, err
	}
	if parent, name := e.jobName(j), j.spec.Name; name == "" {
		var random [8]byte
		_, _ = rand.Read(random[:])
		j.id = strconv.FormatUint(binary.BigEndian.Uint64(random[:]), 10)
	} else if j.id = strings.TrimPrefix(name, parent); j.id == name || !jobID.MatchString(j.id) {
		return nil, rest.Invalid("Job.name must be %sJOB_ID. The ID has at most 500 letters, digits, hyphens and underscores.", parent)
	}
	if err := e.check(r.Context, j); err != nil {
		return nil, err
	}
	j.plan(r.Now)
	if err := e.transact(r.Context, func(tx *sql.Tx) error {
		var stored int
		var taken bool
		if err := tx.QueryRow("SELECT count(*), coalesce(max(location=? AND id=?), 0) FROM gcp_cloudscheduler_jobs WHERE project=?", j.location, j.id, e.config.Project).Scan(&stored, &taken); err != nil {
			return err
		}
		if taken {
			return rest.Exists("Job already exists (job=%.80s).", j.id)
		}
		if stored >= maxJobs {
			return rest.Exhausted("The project already has %d jobs, the most that the simulator holds.", stored)
		}
		added, err := tx.Exec("INSERT INTO gcp_cloudscheduler_jobs(project, location, id, spec, updated, next, due) VALUES(?,?,?,'{}',?,0,0)", e.config.Project, j.location, j.id, j.updated)
		if err != nil {
			return err
		}
		if j.seq, err = added.LastInsertId(); err != nil {
			return err
		}
		return j.save(tx)
	}); err != nil {
		return nil, err
	}
	e.notify()
	return e.jobReply(r.Context, j)
}

func (e *Engine) listJobs(r *rest.Request) (any, error) {
	found := []*job{}
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		found, err = e.jobs(tx, "project=? AND location=? ORDER BY id", e.config.Project, r.IDs[0])
		return err
	}); err != nil {
		return nil, err
	}
	all := []map[string]any{}
	for _, j := range found {
		reply, err := e.jobReply(r.Context, j)
		if err != nil {
			return nil, err
		}
		all = append(all, reply)
	}
	return rest.List(r, "jobs", maxPage, all, func(j map[string]any) string { return j["name"].(string) })
}

// jobs loads the jobs that where selects.
func (e *Engine) jobs(tx *sql.Tx, where string, values ...any) ([]*job, error) {
	return e.readJobs(tx, false, where, values...)
}

// readJobs can leave out, with a line in the log, jobs that cannot be read, so
// that they do not hold back the others.
func (e *Engine) readJobs(tx *sql.Tx, leaveOut bool, where string, values ...any) ([]*job, error) {
	rows, err := tx.Query(jobColumns+where, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []*job{}
	for rows.Next() {
		j, err := scanJob(rows.Scan)
		if leaveOut && errors.As(err, new(damaged)) {
			slog.Error("Cloud Scheduler leaves out a job", "error", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		found = append(found, j)
	}
	return found, rows.Err()
}

// changeJob runs work on the job in the path, stores it and replies with it.
func (e *Engine) changeJob(r *rest.Request, work func(*job) error) (any, error) {
	var j *job
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		if j, err = e.loadJob(tx, r.IDs[0], r.IDs[1]); err != nil {
			return err
		}
		if err := work(j); err != nil {
			return err
		}
		return j.save(tx)
	}); err != nil {
		return nil, err
	}
	e.notify()
	return e.jobReply(r.Context, j)
}

func (e *Engine) getJob(r *rest.Request) (any, error) {
	var j *job
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		j, err = e.loadJob(tx, r.IDs[0], r.IDs[1])
		return err
	}); err != nil {
		return nil, err
	}
	return e.jobReply(r.Context, j)
}

func (e *Engine) patchJob(r *rest.Request) (any, error) {
	var given jobSpec
	if err := r.Decode("Job", whyJob, &given); err != nil {
		return nil, err
	}
	j := &job{location: r.IDs[0], id: r.IDs[1]}
	if given.Name != "" && given.Name != e.jobName(j) {
		return nil, rest.Invalid("Job.name differs from the name in the path.")
	}
	if err := e.transact(r.Context, func(tx *sql.Tx) (err error) {
		j, err = e.loadJob(tx, r.IDs[0], r.IDs[1])
		return err
	}); err != nil {
		return nil, err
	}
	// The check reads the application, so it is outside of the transactions.
	changed := *j
	if changed.spec = given; r.Query.Get("updateMask") != "" {
		changed.spec = jobSpec{}
		if err := rest.Merge(r.Query.Get("updateMask"), changeable, j.spec, given, &changed.spec); err != nil {
			return nil, err
		}
		// Only one target can be set: a new one replaces the other.
		if s := &changed.spec; s.PubsubTarget != nil && s.AppEngineHTTPTarget != nil {
			if j.spec.PubsubTarget != nil {
				s.PubsubTarget = nil
			} else {
				s.AppEngineHTTPTarget = nil
			}
		}
	}
	if err := e.check(r.Context, &changed); err != nil {
		return nil, err
	}
	return e.changeJob(r, func(now *job) error {
		if now.updated != j.updated {
			return &rest.Error{Code: 409, Status: "ABORTED", Message: "The job was changed at the same time. Read it and try again."}
		}
		now.spec, now.cron, now.updated = changed.spec, changed.cron, max(r.Now.UnixMilli(), now.updated+1)
		now.plan(r.Now)
		return nil
	})
}

func (e *Engine) deleteJob(r *rest.Request) (any, error) {
	return struct{}{}, e.transact(r.Context, func(tx *sql.Tx) error {
		var seq int64
		err := tx.QueryRow("DELETE FROM gcp_cloudscheduler_jobs WHERE project=? AND location=? AND id=? RETURNING seq", e.config.Project, r.IDs[0], r.IDs[1]).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return missingJob(r.IDs[1])
		}
		return err
	})
}

func (e *Engine) setPaused(r *rest.Request, name string, paused bool) (any, error) {
	if err := r.Decode(name, "it is empty.", &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeJob(r, func(j *job) error {
		if j.paused == paused {
			return rest.FailedPrecondition("The job is in the state %s.", map[bool]string{true: "PAUSED", false: "ENABLED"}[paused])
		}
		j.paused = paused
		j.plan(r.Now)
		return nil
	})
}

func (e *Engine) pauseJob(r *rest.Request) (any, error) {
	return e.setPaused(r, "PauseJobRequest", true)
}

func (e *Engine) resumeJob(r *rest.Request) (any, error) {
	return e.setPaused(r, "ResumeJobRequest", false)
}

// runJob starts an execution now, also of a job that is paused.
func (e *Engine) runJob(r *rest.Request) (any, error) {
	if err := r.Decode("RunJobRequest", "it is empty.", &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeJob(r, func(j *job) error {
		j.forced, j.due = true, r.Now.UnixMilli()
		return nil
	})
}
