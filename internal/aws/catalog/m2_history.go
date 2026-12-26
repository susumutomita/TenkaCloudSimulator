package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// m2Entry is one entry in the history of an application: a deployment, a batch
// job execution, or an import or export of data sets. Document has its official
// members, and Work what the worker needs to run a job.
type m2Entry struct {
	Seq            int64
	App, Kind, ID  string
	Name, Status   string
	Work, Document map[string]any
}

const m2EntryColumns = "seq, application_arn, kind, id, name, status, work, document"

// m2Unfinished selects the job executions that did not end.
const m2Unfinished = "kind='job' AND status IN ('Submitting','Running')"

// m2Started is when a job execution began to run, or was submitted before that.
const m2Started = "coalesce(json_extract(work,'$.started'),created)"

func m2ScanEntry(from interface{ Scan(...any) error }) (m2Entry, error) {
	var e m2Entry
	var work, document string
	if err := from.Scan(&e.Seq, &e.App, &e.Kind, &e.ID, &e.Name, &e.Status, &work, &document); err != nil {
		return e, err
	}
	err := errors.Join(json.Unmarshal([]byte(work), &e.Work), json.Unmarshal([]byte(document), &e.Document))
	if err == nil && (e.Work == nil || e.Document == nil) {
		err = errors.New("the entry is empty")
	}
	return e, err
}

// m2Change changes the application of the request, or something that belongs to
// it, in one transaction.
func (q *request) m2Change(change func(*sql.Tx, *row) error) error {
	arn, err := q.m2Authorize()
	if err != nil {
		return err
	}
	return q.commit(func(tx *sql.Tx) error {
		app, err := q.m2Application(tx, arn)
		if err != nil {
			return err
		}
		return change(tx, &app)
	})
}

// m2Replayed answers a client token that created an entry within the last hour,
// which is the documented lifetime.
func (q *request) m2Replayed(tx *sql.Tx, app row, kind string) (string, error) {
	token := dataText(q.input["clientToken"])
	if token == "" {
		return "", nil
	}
	var id, fingerprinted string
	err := tx.QueryRowContext(q.ctx, "SELECT id, fingerprint FROM aws_m2_history WHERE application_arn=? AND kind=? AND token=? AND created>?",
		app.ARN, kind, token, q.now().Add(-time.Hour).UnixMilli()).Scan(&id, &fingerprinted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && fingerprinted != fingerprint(q.input, "clientToken") {
		return "", &fault{kind: "conflict", message: "The clientToken was used with other parameters."}
	}
	return id, err
}

// m2Record adds an entry. It drops the oldest finished ones over the limit of
// the application, and over the bytes that all applications have together.
func (q *request) m2Record(tx *sql.Tx, app row, e *m2Entry, limit int) error {
	if e.Work == nil {
		e.Work = map[string]any{}
	}
	work, err := json.Marshal(e.Work)
	if err != nil {
		return err
	}
	document, err := json.Marshal(stored(e.Document))
	if err != nil {
		return err
	}
	added, err := tx.ExecContext(q.ctx, "INSERT INTO aws_m2_history(application_arn, kind, id, token, fingerprint, created, name, status, work, document) VALUES(?,?,?,?,?,?,?,?,?,?)",
		app.ARN, e.Kind, e.ID, dataText(q.input["clientToken"]), fingerprint(q.input, "clientToken"), q.now().UnixMilli(), e.Name, e.Status, string(work), string(document))
	if err != nil {
		return err
	}
	if e.Seq, err = added.LastInsertId(); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_m2_history WHERE application_arn=? AND kind=? AND NOT ("+m2Unfinished+`)
 AND seq NOT IN (SELECT seq FROM aws_m2_history WHERE application_arn=? AND kind=? ORDER BY seq DESC LIMIT ?)`, app.ARN, e.Kind, app.ARN, e.Kind, limit)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_m2_history WHERE seq<? AND NOT ("+m2Unfinished+`) AND seq IN (SELECT seq FROM
 (SELECT seq, sum(length(CAST(work AS BLOB))+length(CAST(document AS BLOB))) OVER (ORDER BY seq DESC) AS bytes FROM aws_m2_history) WHERE bytes>?)`, e.Seq, m2MaxHistory)
	return err
}

// end records how a job execution ended.
func (e *m2Entry) end(tx *sql.Tx, status string, at time.Time, reason string) error {
	e.Status, e.Document["status"], e.Document["endTime"] = status, status, at.UTC().Format(time.RFC3339Nano)
	if delete(e.Document, "statusReason"); reason != "" {
		e.Document["statusReason"] = m2Reason(reason)
	}
	return e.save(tx)
}

func m2Reason(text string) string {
	runes := []rune(text)
	return string(runes[:min(len(runes), 1000)])
}

func (e *m2Entry) save(tx *sql.Tx) error {
	work, err := json.Marshal(e.Work)
	if err != nil {
		return err
	}
	document, err := json.Marshal(e.Document)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_m2_history SET status=?, work=?, document=? WHERE seq=?", e.Status, string(work), string(document), e.Seq))
}

// m2Find reads one entry of the application.
func (q *request) m2Find(tx *sql.Tx, app row, kind, id string) (m2Entry, error) {
	e, err := m2ScanEntry(tx.QueryRowContext(q.ctx, "SELECT "+m2EntryColumns+" FROM aws_m2_history WHERE application_arn=? AND kind=? AND id=?", app.ARN, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return e, &fault{kind: "notfound", message: fmt.Sprintf("The application %s has no %s %s.", app.ID, m2Nouns[kind], id)}
	}
	return e, err
}

var m2Nouns = map[string]string{"deployment": "deployment", "job": "batch job execution", "import": "data set import task", "export": "data set export task"}

// m2Get answers with the entry that an input member identifies.
func m2Get(kind, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		return q.m2Show(func(tx *sql.Tx, app row) (map[string]any, error) {
			e, err := q.m2Find(tx, app, kind, dataText(q.input[member]))
			return e.Document, err
		})
	}
}

// m2Show answers a read of something that belongs to the application.
func (q *request) m2Show(show func(*sql.Tx, row) (map[string]any, error)) (map[string]any, error) {
	arn, err := q.m2Authorize()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.m2Read(func(tx *sql.Tx) error {
		app, err := q.m2Application(tx, arn)
		if err == nil {
			out, err = show(tx, app)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(out)
}

// m2NameToken is the position behind a name in a list that is ordered by names.
// Its digest tells it from text that no list returned.
func m2NameToken(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base64.RawURLEncoding.EncodeToString(append(sum[:4], name...))
}

func (q *request) m2AfterName() (string, error) {
	token := dataText(q.input["nextToken"])
	if token == "" {
		return "", nil
	}
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(data) < 5 || m2NameToken(string(data[4:])) != token {
		return "", invalid("The nextToken was not returned by %s.", q.op.Name)
	}
	return string(data[4:]), nil
}

func (q *request) m2PageSize() int {
	if n, ok := Number(q.input["maxResults"]); ok {
		return int(n)
	}
	return m2DefaultPage
}

// m2List answers with the entries of a kind, the newest first. The token is the
// position of the last one.
func m2List(kind, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		before := int64(1) << 62
		if token, ok := q.input["nextToken"].(string); ok {
			n, err := strconv.ParseInt(token, 10, 64)
			if err != nil || n < 1 || strconv.FormatInt(n, 10) != token {
				return nil, invalid("The nextToken was not returned by %s.", q.op.Name)
			}
			before = n
		}
		return q.m2Show(func(tx *sql.Tx, app row) (map[string]any, error) {
			where, args := "application_arn=? AND kind=? AND seq<?", []any{app.ARN, kind, before}
			if kind == "job" {
				where, args = q.m2JobFilters(where, args)
			}
			size := q.m2PageSize()
			rows, err := tx.QueryContext(q.ctx, "SELECT "+m2EntryColumns+" FROM aws_m2_history WHERE "+where+" ORDER BY seq DESC LIMIT ?", append(args, size+1)...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			items, out, last := []any{}, map[string]any{}, int64(0)
			for rows.Next() {
				e, err := m2ScanEntry(rows)
				if err != nil {
					return nil, err
				}
				if len(items) == size {
					out["nextToken"] = strconv.FormatInt(last, 10)
					break
				}
				items, last = append(items, e.Document), e.Seq
			}
			out[member] = items
			return out, rows.Err()
		})
	}
}

func (q *request) m2JobFilters(where string, args []any) (string, []any) {
	for member, column := range map[string]string{"jobName": "name=?", "status": "status=?"} {
		if value := dataText(q.input[member]); value != "" {
			where, args = where+" AND "+column, append(args, value)
		}
	}
	for member, column := range map[string]string{"startedAfter": m2Started + ">?", "startedBefore": m2Started + "<?"} {
		if at, ok := q.input[member].(time.Time); ok {
			where, args = where+" AND "+column, append(args, at.UnixMilli())
		}
	}
	if ids := m2Strings(q.input["executionIds"]); len(ids) > 0 {
		listed, _ := json.Marshal(ids)
		where, args = where+" AND id IN (SELECT value FROM json_each(?))", append(args, string(listed))
	}
	return where, args
}
