package transfer

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

// next is when the schedule makes the next operation, in microseconds since
// 1970, or 0. An operation that has not ended is the active one of its job.
const schema = `CREATE TABLE IF NOT EXISTS gcp_transfer_jobs(
 project TEXT NOT NULL, id TEXT NOT NULL, document BLOB NOT NULL, next INTEGER NOT NULL, deleted INTEGER NOT NULL, PRIMARY KEY(project, id));
CREATE TABLE IF NOT EXISTS gcp_transfer_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, job TEXT NOT NULL, spec BLOB NOT NULL,
 state TEXT NOT NULL, created INTEGER NOT NULL, began INTEGER NOT NULL DEFAULT 0, ended INTEGER NOT NULL DEFAULT 0, place TEXT NOT NULL DEFAULT '', progress BLOB NOT NULL DEFAULT '{}',
 FOREIGN KEY(project, job) REFERENCES gcp_transfer_jobs(project, id) ON DELETE CASCADE);
CREATE UNIQUE INDEX IF NOT EXISTS gcp_transfer_active ON gcp_transfer_operations(project, job) WHERE ended=0`

const (
	maxJobs   = 100                 // a local bound
	forgotten = 30 * 24 * time.Hour // after which Google forgets a deleted job
	enabled   = "ENABLED"
	disabled  = "DISABLED"
	deleted   = "DELETED"
)

// jobName is the rule of the reference. Names that begin with OPI are for file systems.
var jobName = regexp.MustCompile(`^transferJobs/([A-Za-z0-9._~-]{0,114}[A-Za-z0-9])$`)

type jobStatus string

func (s *jobStatus) UnmarshalJSON(raw []byte) error {
	return readEnum(s, raw, "status", []string{"STATUS_UNSPECIFIED", enabled, disabled, deleted})
}

// readEnum reads an enum value, and leaves the first one, which is the default,
// as an empty text.
func readEnum[T ~string](to *T, raw []byte, member string, names []string) error {
	name, err := rest.Enum(raw, member, names)
	if *to = T(name); name == names[0] {
		*to = ""
	}
	return err
}

// job is a TransferJob message.
type job struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	ProjectID   string     `json:"projectId"`
	Spec        *spec      `json:"transferSpec,omitempty"`
	Schedule    *schedule  `json:"schedule,omitempty"`
	Status      jobStatus  `json:"status,omitempty"`
	Created     *rest.Time `json:"creationTime,omitempty"`
	Modified    *rest.Time `json:"lastModificationTime,omitempty"`
	Deleted     *rest.Time `json:"deletionTime,omitempty"`
	Latest      string     `json:"latestOperationName,omitempty"`
}

func (j *job) id() string { return strings.TrimPrefix(j.Name, "transferJobs/") }

const unread = "the simulator copies only between Cloud Storage buckets of its project, with the members in its Storage Transfer reference."

// check checks what a client can set, and that the buckets exist.
func (e *Engine) check(ctx context.Context, tx *sql.Tx, j *job) error {
	if len(j.Description) > 1024 {
		return rest.Invalid("The description can have at most 1024 bytes.")
	}
	if j.Schedule != nil {
		if err := j.Schedule.check(); err != nil {
			return err
		}
	}
	if err := j.Spec.check(); err != nil {
		return err
	}
	for _, bucket := range []string{j.Spec.Source.Bucket, j.Spec.Sink.Bucket} {
		if exists, err := storage.HasProjectBucket(ctx, tx, e.environment, e.api.Config.Project, bucket); err != nil {
			return err
		} else if !exists {
			return rest.FailedPrecondition("Failed to obtain the location of the Cloud Storage bucket %s: it does not exist in the local project.", bucket)
		}
	}
	return nil
}

func (e *Engine) createJob(q *rest.Request) (any, error) {
	j := &job{}
	if err := q.Decode("TransferJob", unread, j); err != nil {
		return nil, err
	}
	if err := e.mine(j.ProjectID); err != nil {
		return nil, err
	}
	if j.Status != enabled && j.Status != disabled {
		return nil, rest.Invalid("status must be ENABLED or DISABLED.")
	}
	if j.Name == "" {
		var number [8]byte
		_, _ = rand.Read(number[:]) // never fails
		j.Name = "transferJobs/" + strconv.FormatUint(binary.BigEndian.Uint64(number[:]), 10)
	} else if !jobName.MatchString(j.Name) || strings.HasPrefix(j.id(), "OPI") {
		return nil, rest.Invalid("name must be transferJobs/ and an ID that ends with a letter or a digit, does not begin with OPI and has letters, digits, hyphens, periods, underscores and tildes, at most 128 characters in all.")
	}
	now := &rest.Time{Time: q.Now}
	j.Created, j.Modified, j.Deleted, j.Latest = now, now, nil, ""
	defer e.poke()
	return j, e.inside(q.Context, func(tx *sql.Tx) error {
		if err := e.check(q.Context, tx, j); err != nil {
			return err
		}
		var same bool
		var others int
		if err := tx.QueryRow("SELECT coalesce(max(id=?2), 0), count(*) FROM gcp_transfer_jobs WHERE project=?1", e.api.Config.Project, j.id()).Scan(&same, &others); err != nil {
			return err
		}
		if same {
			return rest.Exists("The name %s is in use, also for 30 days after its job is deleted.", j.Name)
		}
		if others >= maxJobs { // a deleted job makes room
			result, err := tx.Exec("DELETE FROM gcp_transfer_jobs WHERE rowid=(SELECT rowid FROM gcp_transfer_jobs WHERE project=? AND deleted>0 ORDER BY deleted LIMIT 1)", e.api.Config.Project)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				return rest.Exhausted("The simulator stores at most %d transfer jobs. Delete one.", maxJobs)
			}
		}
		return e.keep(tx, j, j.due(q.Now, true))
	})
}

// due is when the job makes the next operation by itself.
func (j *job) due(now time.Time, isNew bool) int64 {
	if j.Status != enabled {
		return 0
	}
	return j.Schedule.next(now, isNew)
}

// keep stores a job.
func (e *Engine) keep(tx *sql.Tx, j *job, next int64) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	gone := int64(0)
	if j.Deleted != nil {
		gone = j.Deleted.UnixMicro()
	}
	_, err = tx.Exec("INSERT INTO gcp_transfer_jobs(project, id, document, next, deleted) VALUES(?,?,?,?,?) ON CONFLICT(project, id) DO UPDATE SET document=excluded.document, next=excluded.next, deleted=excluded.deleted",
		e.api.Config.Project, j.id(), raw, next, gone)
	return err
}

// load reads a job and when it is due.
func (e *Engine) load(tx *sql.Tx, id string) (*job, int64, error) {
	var raw []byte
	var next int64
	err := tx.QueryRow("SELECT document, next FROM gcp_transfer_jobs WHERE project=? AND id=?", e.api.Config.Project, id).Scan(&raw, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, rest.NotFound("There is no transfer job transferJobs/%s.", id)
	}
	if err != nil {
		return nil, 0, err
	}
	j := &job{}
	return j, next, json.Unmarshal(raw, j)
}

func (e *Engine) getJob(q *rest.Request) (any, error) {
	if err := e.mine(q.Query.Get("projectId")); err != nil {
		return nil, err
	}
	var j *job
	err := e.inside(q.Context, func(tx *sql.Tx) (err error) {
		j, _, err = e.load(tx, q.IDs[0])
		return err
	})
	return j, err
}

// change changes a stored job that is not deleted.
func (e *Engine) change(q *rest.Request, work func(tx *sql.Tx, j *job, next *int64) error) (any, error) {
	defer e.poke()
	var j *job
	err := e.inside(q.Context, func(tx *sql.Tx) (err error) {
		var next int64
		if j, next, err = e.load(tx, q.IDs[0]); err != nil {
			return err
		}
		if j.Status == deleted {
			return rest.FailedPrecondition("The transfer job is deleted.")
		}
		if err := work(tx, j, &next); err != nil {
			return err
		}
		return e.keep(tx, j, next)
	})
	return j, err
}

func (e *Engine) patchJob(q *rest.Request) (any, error) {
	var body struct {
		ProjectID string `json:"projectId"`
		Job       *job   `json:"transferJob"`
		Mask      string `json:"updateTransferJobFieldMask"`
	}
	if err := q.Decode("UpdateTransferJobRequest", unread, &body); err != nil {
		return nil, err
	}
	if err := e.mine(body.ProjectID); err != nil {
		return nil, err
	}
	given := body.Job
	if given == nil {
		return nil, rest.Invalid("transferJob is missing.")
	}
	mask := strings.Split(body.Mask, ",")
	if body.Mask == "" { // then what the job has
		for field, has := range map[string]bool{"description": given.Description != "", "schedule": given.Schedule != nil, "transferSpec": given.Spec != nil, "status": given.Status != ""} {
			if has {
				mask = append(mask, field)
			}
		}
		mask = mask[1:]
	}
	return e.change(q, func(tx *sql.Tx, j *job, next *int64) error {
		isNew, isTimed := false, false
		for _, field := range mask[:min(len(mask), 10)] {
			switch field {
			case "description":
				j.Description = given.Description
			case "schedule":
				j.Schedule, isNew = given.Schedule, true
			case "transferSpec", "transfer_spec":
				j.Spec = given.Spec
			case "status":
				if j.Status, isTimed = given.Status, true; given.Status == "" {
					return rest.Invalid("status must be ENABLED, DISABLED or DELETED.")
				}
			default:
				return rest.Invalid("updateTransferJobFieldMask can name description, schedule, transferSpec and status in the simulator, not %.64q.", field)
			}
		}
		if j.Status == deleted {
			*next = 0
			return e.drop(tx, j, q.Now)
		}
		if err := e.check(q.Context, tx, j); err != nil {
			return err
		}
		j.Modified = &rest.Time{Time: q.Now}
		if isNew || isTimed {
			*next = j.due(q.Now, isNew)
		}
		return nil
	})
}

// drop deletes a job, which ends its active operation. Its name stays for a while.
func (e *Engine) drop(tx *sql.Tx, j *job, now time.Time) error {
	j.Status, j.Modified, j.Deleted = deleted, &rest.Time{Time: now}, &rest.Time{Time: now}
	_, err := tx.Exec("UPDATE gcp_transfer_operations SET state=?, ended=? WHERE project=? AND job=? AND ended=0", aborted, now.UnixMicro(), e.api.Config.Project, j.id())
	return err
}

func (e *Engine) deleteJob(q *rest.Request) (any, error) {
	if err := e.mine(q.Query.Get("projectId")); err != nil {
		return nil, err
	}
	_, err := e.change(q, func(tx *sql.Tx, j *job, next *int64) error {
		*next = 0
		return e.drop(tx, j, q.Now)
	})
	return struct{}{}, err
}

func (e *Engine) runJob(q *rest.Request) (any, error) {
	var body struct {
		ProjectID string `json:"projectId"`
	}
	if err := q.Decode("RunTransferJobRequest", unread, &body); err != nil {
		return nil, err
	}
	if err := e.mine(body.ProjectID); err != nil {
		return nil, err
	}
	var o *operation
	_, err := e.change(q, func(tx *sql.Tx, j *job, _ *int64) (err error) {
		o, err = e.start(tx, j, q.Now)
		if err == nil && o == nil {
			err = rest.FailedPrecondition("The transfer job has an active operation, %s.", j.Latest)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return o.reply(), nil
}

// filterOf reads the filter of a list, which is a message in a query parameter.
func (e *Engine) filterOf(q *rest.Request, target any, project *string) error {
	filter := &rest.Request{Body: []byte(q.Query.Get("filter"))}
	if err := filter.Decode("filter", "the simulator reads only the members in its Storage Transfer reference.", target); err != nil {
		return err
	}
	return e.mine(*project)
}

// among reports whether a list of a filter is empty or has the ID of a
// resource, with or without its collection.
func among(names []string, id string) bool {
	return len(names) == 0 || slices.ContainsFunc(names, func(name string) bool { return name[strings.LastIndexByte(name, '/')+1:] == id })
}

func hasStatus(list []string, status string) bool {
	return len(list) == 0 || slices.ContainsFunc(list, func(given string) bool { return strings.EqualFold(given, status) })
}

func (e *Engine) listJobs(q *rest.Request) (any, error) {
	var filter struct {
		ProjectID string   `json:"projectId"`
		Names     []string `json:"jobNames"`
		Statuses  []string `json:"jobStatuses"`
		Source    string   `json:"sourceBucket"`
		Sink      string   `json:"sinkBucket"`
	}
	if err := e.filterOf(q, &filter, &filter.ProjectID); err != nil {
		return nil, err
	}
	all := []*job{}
	err := e.inside(q.Context, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.Context, "SELECT document FROM gcp_transfer_jobs WHERE project=? ORDER BY id", e.api.Config.Project)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			j := &job{}
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, j); err != nil {
				return err
			}
			if among(filter.Names, j.id()) && hasStatus(filter.Statuses, string(j.Status)) && (j.Status != deleted || len(filter.Statuses) > 0) &&
				cmp.Or(filter.Source, j.Spec.Source.Bucket) == j.Spec.Source.Bucket && cmp.Or(filter.Sink, j.Spec.Sink.Bucket) == j.Spec.Sink.Bucket {
				all = append(all, j)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "transferJobs", 256, all, (*job).id)
}
