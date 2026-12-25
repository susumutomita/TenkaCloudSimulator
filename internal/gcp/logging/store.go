package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const schema = `CREATE TABLE IF NOT EXISTS gcp_log_entries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, stamp INTEGER NOT NULL, insert_id TEXT NOT NULL,
 log TEXT NOT NULL, size INTEGER NOT NULL, entry BLOB NOT NULL, UNIQUE(project, stamp, insert_id));
CREATE INDEX IF NOT EXISTS gcp_log_entries_size ON gcp_log_entries(project, seq, size);
CREATE INDEX IF NOT EXISTS gcp_log_entries_log ON gcp_log_entries(project, log, stamp)`

// Local bounds of what is stored. The oldest entries make room for new ones.
const (
	maxEntries = 100_000
	maxBytes   = 64 << 20
	rowBytes   = 256 // what an entry takes besides its text
)

// inside runs work in a SQLite transaction.
func (e *Engine) inside(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type writeRequest struct {
	LogName        string     `json:"logName"`
	Resource       *resource  `json:"resource"`
	Labels         rest.Texts `json:"labels"`
	Entries        []entry    `json:"entries"`
	PartialSuccess bool       `json:"partialSuccess"`
	DryRun         bool       `json:"dryRun"`
	// Protobuf JSON has two names for a field. The Python library gives this one.
	DryRunToo bool `json:"dry_run"`
}

const unread = "the simulator reads only the members in its Cloud Logging reference."

// statusNumbers are the numbers in google.rpc.Code of what complete refuses.
var statusNumbers = map[string]int{"INVALID_ARGUMENT": 3, "PERMISSION_DENIED": 7}

func (e *Engine) write(q *rest.Request) (any, error) {
	var body writeRequest
	if err := q.Decode("WriteLogEntriesRequest", unread, &body); err != nil {
		return nil, err
	}
	if len(body.Entries) == 0 {
		return nil, rest.Invalid("entries must have at least one entry.")
	}
	records, failures := []record{}, map[int]any{}
	var first *rest.Error
	for i, given := range body.Entries {
		r, err := e.complete(given, &body, q.Now, i)
		var refusal *rest.Error
		switch {
		case errors.As(err, &refusal):
			if first == nil {
				first = refusal
			}
			failures[i] = map[string]any{"code": statusNumbers[refusal.Status], "message": refusal.Message}
		case err != nil:
			return nil, err
		case r != nil:
			records = append(records, *r)
		}
	}
	if first != nil && !body.PartialSuccess {
		return nil, first
	}
	if len(records) > 0 && !body.DryRun && !body.DryRunToo {
		if err := e.inside(q.Context, func(tx *sql.Tx) error { return e.save(tx, records, q.Now) }); err != nil {
			return nil, err
		}
	}
	if first != nil {
		failed := *first
		if len(failures) < len(body.Entries) {
			failed.Details = []any{map[string]any{"@type": "type.googleapis.com/google.logging.v2.WriteLogEntriesPartialErrors", "logEntryErrors": failures}}
		}
		return nil, &failed
	}
	return struct{}{}, nil
}

// save stores entries, except those that are there already, and forgets old ones.
func (e *Engine) save(tx *sql.Tx, records []record, now time.Time) error {
	project := e.api.Config.Project
	insert, err := tx.Prepare("INSERT INTO gcp_log_entries(project, stamp, insert_id, log, size, entry) VALUES(?,?,?,?,?,?) ON CONFLICT(project, stamp, insert_id) DO NOTHING")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, r := range records {
		if _, err := insert.Exec(project, r.stamp, r.id, r.log, len(r.data)+rowBytes, r.data); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM gcp_log_entries WHERE project=? AND stamp<?", project, now.Add(-retention).UnixNano()); err != nil {
		return err
	}
	for {
		var entries, bytes int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(size), 0) FROM gcp_log_entries WHERE project=?", project).Scan(&entries, &bytes); err != nil {
			return err
		}
		if entries <= maxEntries && bytes <= maxBytes {
			return nil
		}
		// A tenth at a time, so that not every request has to make room.
		if _, err := tx.Exec("DELETE FROM gcp_log_entries WHERE project=?1 AND seq<=(SELECT seq FROM gcp_log_entries WHERE project=?1 ORDER BY seq LIMIT 1 OFFSET ?2)", project, entries/10); err != nil {
			return err
		}
	}
}

// fromSources returns the entries that other services keep.
func (e *Engine) fromSources(ctx context.Context, tx *sql.Tx, now time.Time) ([]record, error) {
	records := []record{}
	for _, source := range e.sources {
		entries, err := source.LogEntries(ctx, tx, now.Add(-retention))
		if err != nil {
			return nil, err
		}
		for _, raw := range entries {
			var known struct {
				LogName   string    `json:"logName"`
				InsertID  string    `json:"insertId"`
				Timestamp time.Time `json:"timestamp"`
			}
			if err := json.Unmarshal(raw, &known); err != nil {
				return nil, err
			}
			id, err := e.parseLog(known.LogName)
			if err != nil {
				return nil, err
			}
			records = append(records, record{key{known.Timestamp.UnixNano(), known.InsertID}, id, raw})
		}
	}
	return records, nil
}

func (e *Engine) listLogs(q *rest.Request) (any, error) {
	names := map[string]bool{}
	if err := e.inside(q.Context, func(tx *sql.Tx) error {
		others, err := e.fromSources(q.Context, tx, q.Now)
		if err != nil {
			return err
		}
		for _, r := range others {
			names[e.logNameOf(r.log)] = true
		}
		rows, err := tx.QueryContext(q.Context, "SELECT DISTINCT log FROM gcp_log_entries WHERE project=? AND stamp>=?", e.api.Config.Project, q.Now.Add(-retention).UnixNano())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			names[e.logNameOf(id)] = true
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	sorted := []string{}
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.SortFunc(sorted, strings.Compare)
	return rest.List(q, "logNames", 1000, sorted, func(name string) string { return name })
}

func (e *Engine) deleteLog(q *rest.Request) (any, error) {
	return struct{}{}, e.inside(q.Context, func(tx *sql.Tx) error {
		others, err := e.fromSources(q.Context, tx, q.Now)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(others, func(r record) bool { return r.log == q.IDs[0] }) {
			return rest.FailedPrecondition("Another service of the simulator keeps entries of this log, and drops them after 30 days. They cannot be deleted here.")
		}
		result, err := tx.ExecContext(q.Context, "DELETE FROM gcp_log_entries WHERE project=? AND log=?", e.api.Config.Project, q.IDs[0])
		if err != nil {
			return err
		}
		if deleted, err := result.RowsAffected(); err != nil || deleted > 0 {
			return err
		}
		return rest.NotFound("The log %s has no entries.", e.logNameOf(q.IDs[0]))
	})
}
