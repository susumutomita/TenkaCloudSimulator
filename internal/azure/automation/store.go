package automation

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

// The bounds of what is kept. A row counts with rowBytes besides its content.
const (
	maxContent      = 64 << 10 // of one runbook
	maxContentBytes = 16 << 20 // of all runbooks, drafts included
	maxLinks        = 100      // of one account
	maxLinkBytes    = 4 << 20  // of all accounts
	maxParameters   = 50
	maxParameter    = 32 << 10 // of all parameters of one job
	maxJobs         = 100      // of one account
	maxOpenJobs     = 20       // of one account, which wait or run
	maxOpenBytes    = 8 << 20  // of all jobs that wait or run
	maxJobBytes     = 16 << 20 // of all jobs
	maxStreams      = 200      // records of one job
	rowBytes        = 512
)

// Every row hangs on a resource of the resource catalog. A job keeps the text
// with which it was created, so that a later publication does not change it.
const schema = `CREATE TABLE IF NOT EXISTS azure_automation_runbooks(
 runbook TEXT PRIMARY KEY REFERENCES azure_arm_resources(key) ON DELETE CASCADE, draft TEXT, published TEXT, size INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS azure_automation_schedules(
 schedule TEXT PRIMARY KEY REFERENCES azure_arm_resources(key) ON DELETE CASCADE, next INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS azure_automation_links(
 account TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE, id TEXT NOT NULL,
 schedule TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 runbook TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 properties TEXT NOT NULL CHECK(json_valid(properties)), size INTEGER NOT NULL, PRIMARY KEY(account,id));
CREATE INDEX IF NOT EXISTS azure_automation_links_schedule ON azure_automation_links(schedule);
CREATE INDEX IF NOT EXISTS azure_automation_links_runbook ON azure_automation_links(runbook);
CREATE TABLE IF NOT EXISTS azure_automation_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, account TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL COLLATE NOCASE, id TEXT NOT NULL UNIQUE, runbook TEXT NOT NULL, schedule TEXT NOT NULL,
 content TEXT NOT NULL, parameters TEXT NOT NULL CHECK(json_valid(parameters)), verbose INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('New','Running','Stopping','Completed','Failed','Stopped')),
 created INTEGER NOT NULL, started INTEGER NOT NULL DEFAULT 0, ended INTEGER NOT NULL DEFAULT 0, changed INTEGER NOT NULL,
 problem TEXT NOT NULL DEFAULT '', streams TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(streams)), size INTEGER NOT NULL, UNIQUE(account,name));
CREATE INDEX IF NOT EXISTS azure_automation_jobs_open ON azure_automation_jobs(seq) WHERE ended=0;`

// job is one run of a runbook, from its creation on.
type job struct {
	seq                              int64
	account                          string
	Name, ID, Runbook, Schedule      string
	Content, Status, Problem         string
	Parameters                       map[string]string
	Verbose                          bool
	Created, Started, Ended, Changed int64
	Streams                          []stream
}

// stream is a record of what a runbook wrote.
type stream struct{ Type, Text string }

// A list of jobs leaves out what can be large.
const (
	complete = "content,parameters,streams"
	summary  = "'','{}','[]'"
)

// jobs reads jobs by a condition, complete or as a summary.
func jobs(tx *sql.Tx, content, where string, args ...any) ([]*job, error) {
	rows, err := tx.Query("SELECT seq,account,name,id,runbook,schedule,status,problem,verbose,created,started,ended,changed,"+content+" FROM azure_automation_jobs "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*job{}
	for rows.Next() {
		j := &job{}
		var parameters, streams string
		if err := rows.Scan(&j.seq, &j.account, &j.Name, &j.ID, &j.Runbook, &j.Schedule, &j.Status, &j.Problem, &j.Verbose,
			&j.Created, &j.Started, &j.Ended, &j.Changed, &j.Content, &parameters, &streams); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(parameters), &j.Parameters), json.Unmarshal([]byte(streams), &j.Streams)); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// errFull says that too many jobs wait.
var errFull = arm.Refuse(429, "TooManyRequests", "Too many jobs wait or run. The simulator keeps at most %d of them in an account and 8 MiB in all accounts, and runs one at a time.", maxOpenJobs)

// create stores a job that waits. Only jobs that ended make room for others.
func (j *job) create(tx *sql.Tx) error {
	parameters := encode(j.Parameters)
	size := rowBytes + len(j.Content) + len(parameters)
	var known bool
	var open, stored int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM azure_automation_jobs WHERE account=?1 AND name=?2),
 (SELECT count(*) FROM azure_automation_jobs WHERE account=?1 AND ended=0), (SELECT coalesce(sum(size),0) FROM azure_automation_jobs WHERE ended=0)`,
		j.account, j.Name).Scan(&known, &open, &stored); err != nil {
		return err
	}
	if known {
		return arm.Refuse(409, "Conflict", "The job '%s' exists. Every job needs a name of its own.", j.Name)
	}
	if open >= maxOpenJobs || stored+size > maxOpenBytes {
		return errFull
	}
	if _, err := tx.Exec("INSERT INTO azure_automation_jobs(account,name,id,runbook,schedule,content,parameters,verbose,status,created,changed,size) VALUES(?,?,?,?,?,?,?,?,'New',?,?,?)",
		j.account, j.Name, j.ID, j.Runbook, j.Schedule, j.Content, parameters, j.Verbose, j.Created, j.Created, size); err != nil {
		return err
	}
	return trim(tx, j.account)
}

// trim removes the oldest jobs that ended: those of the account over its count,
// and those of all accounts over the storage.
func trim(tx *sql.Tx, account string) error {
	if _, err := tx.Exec("DELETE FROM azure_automation_jobs WHERE account=?1 AND ended>0 AND seq NOT IN (SELECT seq FROM azure_automation_jobs WHERE account=?1 ORDER BY seq DESC LIMIT ?2)", account, maxJobs); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM azure_automation_jobs WHERE ended>0 AND seq IN (SELECT seq FROM
 (SELECT seq,sum(size) OVER (ORDER BY ended=0 DESC,seq DESC) AS total FROM azure_automation_jobs) WHERE total>?)`, maxJobBytes)
	return err
}

// arguments are the parameters as the script finds them in sys.argv. A runbook
// in Python has no names for them. They come in the order of their names, the
// shorter first, so that "[PARAMETER 10]" follows "[PARAMETER 9]".
func (j *job) arguments() []string {
	names := make([]string, 0, len(j.Parameters))
	for name := range j.Parameters {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = j.Parameters[name]
	}
	return out
}

// prefixes mark a line for a stream other than the output.
var prefixes = map[string]string{"ERROR": "Error", "WARNING": "Warning", "DEBUG": "Debug", "VERBOSE": "Verbose"}

// split sorts the lines of a runbook into streams. Lines of one stream that
// follow each other are one record.
func (j *job) split(logs string) []stream {
	out := []stream{}
	for line := range strings.Lines(strings.ToValidUTF8(strings.ReplaceAll(logs, "\x00", ""), "\uFFFD")) {
		mark, _, _ := strings.Cut(line, ":")
		kind := prefixes[mark]
		if kind == "" {
			kind = "Output"
		}
		if kind == "Verbose" && !j.Verbose {
			continue
		}
		if last := len(out) - 1; last >= 0 && out[last].Type == kind {
			out[last].Text += line
			continue
		}
		if len(out) == maxStreams {
			return append(out, stream{"Warning", "The simulator keeps the first 200 records of a job."})
		}
		out = append(out, stream{kind, line})
	}
	return out
}
