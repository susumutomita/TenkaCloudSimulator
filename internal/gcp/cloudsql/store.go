package cloudsql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

// An operation without an end is PENDING. It waits for its instance or, if
// child is not 0, for that child, and ends when what it should create is
// deleted. The rows of finished operations outlive their instance.
const schema = `CREATE TABLE IF NOT EXISTS gcp_sql_instances(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL,
 spec TEXT NOT NULL, created TEXT NOT NULL, UNIQUE(project, name));
CREATE TABLE IF NOT EXISTS gcp_sql_children(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, instance INTEGER NOT NULL REFERENCES gcp_sql_instances(seq) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('databases','users','backupRuns')), key TEXT NOT NULL, spec TEXT NOT NULL, UNIQUE(instance, kind, key));
CREATE TABLE IF NOT EXISTS gcp_sql_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL UNIQUE, type TEXT NOT NULL,
 target TEXT NOT NULL, instance INTEGER NOT NULL, child INTEGER NOT NULL DEFAULT 0,
 created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '', failure TEXT NOT NULL DEFAULT '')`

const (
	maxOperations = 1000 // kept operations that have ended
	maxPage       = 100
	apiRoot       = "https://sqladmin.googleapis.com/v1/projects/"
	withdrawn     = "The request was withdrawn: its target was deleted before a database server could carry it out."
)

func stamp(now time.Time) string { return now.UTC().Format("2006-01-02T15:04:05.000Z") }

// transact runs work in one transaction. database/sql may see a cancellation
// only after the last statement, and a caller that has gone away must not
// leave a change behind.
func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) (any, error)) (any, error) {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	reply, err := work(tx)
	if err = errors.Join(err, ctx.Err()); err != nil {
		return nil, err
	}
	return reply, tx.Commit()
}

// row is a stored instance with what a request about it needs.
type row struct {
	instance
	seq     int64
	created string
	project string
	now     time.Time
	lastRun int64 // the highest ID of its backup runs
}

// names refuses another project or instance than those of the path.
func (r *row) names(project, instance string) error {
	if project != "" && project != r.project || instance != "" && instance != r.Name {
		return invalid("The project and the instance of the request body must be those of the path.")
	}
	return nil
}

func (r *row) show() *instance {
	out := r.instance
	out.Kind, out.State, out.Project, out.InstanceType, out.BackendType = "sql#instance", pendingCreate, r.project, "CLOUD_SQL_INSTANCE", "SECOND_GEN"
	out.ConnectionName, out.CreateTime, out.SelfLink = r.project+":"+r.Region+":"+r.Name, r.created, r.link()
	return &out
}

func (r *row) link() string { return apiRoot + r.project + "/instances/" + r.Name }

func (e *Engine) scanInstance(scan func(...any) error) (*row, error) {
	r := &row{project: e.config.Project, now: e.config.Now()}
	var spec string
	err := scan(&r.seq, &spec, &r.created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &apiError{404, "instanceDoesNotExist", "The Cloud SQL instance does not exist."}
	}
	if err == nil {
		err = json.Unmarshal([]byte(spec), &r.instance)
	}
	if err == nil && versionIndex(r.DatabaseVersion) < 0 {
		err = errors.New("a stored Cloud SQL instance has an unknown database version")
	}
	return r, err
}

// withInstance runs work on the instance of the path in one transaction.
func (e *Engine) withInstance(q *request, work func(*sql.Tx, *row) (any, error)) (any, error) {
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		r, err := e.scanInstance(tx.QueryRow("SELECT seq, spec, created FROM gcp_sql_instances WHERE project=? AND name=?", e.config.Project, q.ids[0]).Scan)
		if err != nil {
			return nil, err
		}
		return work(tx, r)
	})
}

// network checks that a private network that a request sets exists.
func (e *Engine) network(tx *sql.Tx, next *instance, before string) error {
	name := next.Settings.IPConfiguration.PrivateNetwork
	if name == "" || name == before {
		return nil
	}
	if found, err := e.config.Network(tx, name); err != nil || found {
		return err
	}
	return invalid("ipConfiguration.privateNetwork is not a VPC network of the simulator.")
}

func (e *Engine) insertInstance(q *request) (any, error) {
	next, err := e.readInstance(nil, q.body)
	if err != nil {
		return nil, err
	}
	spec, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		r := &row{instance: *next, project: e.config.Project, now: e.config.Now()}
		var stored, taken int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(name=?), 0) FROM gcp_sql_instances WHERE project=?", r.Name, r.project).Scan(&stored, &taken); err != nil {
			return nil, err
		}
		if taken > 0 {
			return nil, &apiError{409, "instanceAlreadyExists", "The Cloud SQL instance already exists."}
		}
		if stored >= maxInstances {
			return nil, exhausted("The simulator stores at most 50 instances. Delete an instance first.")
		}
		if err := e.network(tx, next, ""); err != nil {
			return nil, err
		}
		if err := tx.QueryRow("INSERT INTO gcp_sql_instances(project, name, spec, created) VALUES(?,?,?,?) RETURNING seq", r.project, r.Name, string(spec), stamp(r.now)).Scan(&r.seq); err != nil {
			return nil, err
		}
		return e.begin(tx, r, "CREATE", 0)
	})
}

func (e *Engine) getInstance(q *request) (any, error) {
	return e.withInstance(q, func(_ *sql.Tx, r *row) (any, error) { return r.show(), nil })
}

func (e *Engine) patchInstance(q *request) (any, error) {
	return e.withInstance(q, func(tx *sql.Tx, r *row) (any, error) {
		next, err := e.readInstance(&r.instance, q.body)
		if err != nil {
			return nil, err
		}
		if err := e.network(tx, next, r.Settings.IPConfiguration.PrivateNetwork); err != nil {
			return nil, err
		}
		spec, err := json.Marshal(next)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("UPDATE gcp_sql_instances SET spec=? WHERE seq=?", string(spec), r.seq); err != nil {
			return nil, err
		}
		return e.finish(tx, r, "UPDATE")
	})
}

func (e *Engine) deleteInstance(q *request) (any, error) {
	return e.withInstance(q, func(tx *sql.Tx, r *row) (any, error) {
		if r.Settings.DeletionProtectionEnabled {
			return nil, invalid("The instance is protected. Set settings.deletionProtectionEnabled to false before you delete it.")
		}
		if _, err := tx.Exec("DELETE FROM gcp_sql_instances WHERE seq=?", r.seq); err != nil {
			return nil, err
		}
		if err := e.withdraw(tx, r, "TRUE"); err != nil {
			return nil, err
		}
		return e.finish(tx, r, "DELETE")
	})
}

func (e *Engine) listInstances(q *request) (any, error) {
	return e.list(q, "sql#instancesList", "gcp_sql_instances", "seq, spec, created", "project=?", []any{e.config.Project}, func(scan func(...any) error) (int64, any, error) {
		r, err := e.scanInstance(scan)
		if err != nil {
			return 0, nil, err
		}
		return r.seq, r.show(), nil
	})
}

// list reads one page of a table, the newest row first. Its token is the
// position of the last row that was returned, after the name of the list and
// the values that select its rows, so no other list accepts it.
func (e *Engine) list(q *request, name, table, columns, where string, values []any, scan func(func(...any) error) (int64, any, error)) (any, error) {
	size, before := maxPage, int64(1<<62)
	scope, err := json.Marshal([]any{name, values})
	if err != nil {
		return nil, err
	}
	if text := q.query.Get("maxResults"); text != "" {
		given, err := strconv.ParseInt(text, 10, 64)
		if err != nil || given < 1 {
			return nil, invalid("maxResults must be a positive integer.")
		}
		size = int(min(given, maxPage))
	}
	if token := q.query.Get("pageToken"); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		position, same := strings.CutPrefix(string(raw), string(scope))
		if err == nil {
			before, err = strconv.ParseInt(position, 10, 64)
		}
		if err != nil || !same {
			return nil, invalid("pageToken is not a token of this list.")
		}
	}
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		items, reply := []any{}, map[string]any{"kind": name}
		rows, err := tx.Query("SELECT "+columns+" FROM "+table+" WHERE "+where+" AND seq<? ORDER BY seq DESC LIMIT ?", append(values, before, size+1)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			if len(items) == size {
				reply["nextPageToken"] = base64.RawURLEncoding.EncodeToString(strconv.AppendInt(scope, before, 10))
				break
			}
			at, item, err := scan(rows.Scan)
			if err != nil {
				return nil, err
			}
			before, items = at, append(items, item)
		}
		reply["items"] = items
		return reply, rows.Err()
	})
}

// The methods of databases, users and backup runs are the same.

func (k *kind) read(r *row, key, spec string) (child, error) {
	c := k.empty()
	if err := json.Unmarshal([]byte(spec), c); err != nil {
		return nil, err
	}
	c.show(r.project, r.Name, r.link()+"/"+k.collection+"/"+url.PathEscape(key))
	return c, nil
}

func (k *kind) insert(e *Engine, q *request) (any, error) {
	c := k.empty()
	if err := k.shape.Decode(q.body, strings.TrimSuffix(k.collection, "s"), outOfScope, c); err != nil {
		return nil, invalid(err.Error())
	}
	return e.withInstance(q, func(tx *sql.Tx, r *row) (any, error) {
		var stored int
		if err := tx.QueryRow("SELECT count(*), coalesce(max(CAST(key AS INTEGER)), 0) FROM gcp_sql_children WHERE instance=? AND kind=?", r.seq, k.collection).Scan(&stored, &r.lastRun); err != nil {
			return nil, err
		}
		if stored >= maxChildren {
			return nil, exhausted("The simulator stores at most 100 " + k.collection + " of an instance. Delete one first.")
		}
		key, err := c.accept(r)
		if err != nil {
			return nil, err
		}
		spec, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		var seq int64
		err = tx.QueryRow("INSERT INTO gcp_sql_children(instance, kind, key, spec) VALUES(?,?,?,?) ON CONFLICT DO NOTHING RETURNING seq", r.seq, k.collection, key, string(spec)).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &apiError{409, "alreadyExists", "The instance already has one of the " + k.collection + " with this name."}
		}
		if err != nil {
			return nil, err
		}
		return e.begin(tx, r, k.create, seq)
	})
}

// key is the key of the child that a request names.
func (k *kind) key(q *request) (string, error) {
	name := q.query.Get("name")
	if len(q.ids) > 1 {
		name = q.ids[1]
	}
	if k != users {
		return name, nil
	}
	if name == "" {
		return "", invalid("Name the user with the query parameter name.")
	}
	return userKey(name, q.query.Get("host")), nil
}

func (k *kind) with(e *Engine, q *request, work func(tx *sql.Tx, r *row, seq int64, key, spec string) (any, error)) (any, error) {
	key, err := k.key(q)
	if err != nil {
		return nil, err
	}
	return e.withInstance(q, func(tx *sql.Tx, r *row) (any, error) {
		var seq int64
		var spec string
		err := tx.QueryRow("SELECT seq, spec FROM gcp_sql_children WHERE instance=? AND kind=? AND key=?", r.seq, k.collection, key).Scan(&seq, &spec)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &apiError{404, "notFound", "The instance has none of the " + k.collection + " with this name."}
		}
		if err != nil {
			return nil, err
		}
		return work(tx, r, seq, key, spec)
	})
}

func (k *kind) get(e *Engine, q *request) (any, error) {
	return k.with(e, q, func(_ *sql.Tx, r *row, _ int64, key, spec string) (any, error) { return k.read(r, key, spec) })
}

func (k *kind) delete(e *Engine, q *request) (any, error) {
	return k.with(e, q, func(tx *sql.Tx, r *row, seq int64, _, _ string) (any, error) {
		if _, err := tx.Exec("DELETE FROM gcp_sql_children WHERE seq=?", seq); err != nil {
			return nil, err
		}
		if err := e.withdraw(tx, r, "child=?", seq); err != nil {
			return nil, err
		}
		return e.finish(tx, r, k.remove)
	})
}

func (k *kind) listAll(e *Engine, q *request) (any, error) {
	var r *row
	if _, err := e.withInstance(q, func(_ *sql.Tx, found *row) (any, error) { r = found; return nil, nil }); err != nil {
		return nil, err
	}
	return e.list(q, k.list, "gcp_sql_children", "seq, key, spec", "instance=? AND kind=?", []any{r.seq, k.collection}, func(scan func(...any) error) (int64, any, error) {
		var seq int64
		var key, spec string
		if err := scan(&seq, &key, &spec); err != nil {
			return 0, nil, err
		}
		c, err := k.read(r, key, spec)
		return seq, c, err
	})
}

// operation is an Operation. Its status follows from its end.
type operation struct {
	id, kind, target, created, ended, failure string
}

const operationColumns = "seq, id, type, target, created, ended, failure"

func scanOperation(scan func(...any) error) (seq int64, op operation, err error) {
	err = scan(&seq, &op.id, &op.kind, &op.target, &op.created, &op.ended, &op.failure)
	return seq, op, err
}

func (op operation) show(project string) map[string]any {
	out := map[string]any{"kind": "sql#operation", "name": op.id, "operationType": op.kind, "status": "PENDING", "insertTime": op.created,
		"targetId": op.target, "targetProject": project, "targetLink": apiRoot + project + "/instances/" + op.target, "selfLink": apiRoot + project + "/operations/" + op.id}
	warn := func(message string) {
		out["apiWarning"] = map[string]any{"code": "SQL_API_WARNING_CODE_UNSPECIFIED", "message": message}
	}
	if op.ended == "" {
		warn(noServer)
		return out
	}
	if op.kind == "UPDATE" {
		warn(storedOnly)
	}
	out["status"], out["endTime"] = "DONE", op.ended
	if op.failure == "" {
		out["startTime"] = op.created
	} else {
		out["error"] = map[string]any{"kind": "sql#operationErrors", "errors": []any{map[string]any{"kind": "sql#operationError", "code": "WITHDRAWN", "message": op.failure}}}
	}
	return out
}

func (e *Engine) record(tx *sql.Tx, r *row, kind string, child int64, ended string) (any, error) {
	op := operation{id: rand.Text(), kind: kind, target: r.Name, created: stamp(r.now), ended: ended}
	if _, err := tx.Exec("INSERT INTO gcp_sql_operations(project, id, type, target, instance, child, created, ended) VALUES(?,?,?,?,?,?,?,?)",
		r.project, op.id, op.kind, op.target, r.seq, child, op.created, op.ended); err != nil {
		return nil, err
	}
	return op.show(r.project), retention.Newest(tx, "gcp_sql_operations", r.project, maxOperations, "ended<>''")
}

// begin records an operation that needs the database server.
func (e *Engine) begin(tx *sql.Tx, r *row, kind string, child int64) (any, error) {
	return e.record(tx, r, kind, child, "")
}

// finish records an operation that the transaction has carried out.
func (e *Engine) finish(tx *sql.Tx, r *row, kind string) (any, error) {
	return e.record(tx, r, kind, 0, stamp(r.now))
}

// withdraw ends the operations that wait for something that is now deleted.
func (e *Engine) withdraw(tx *sql.Tx, r *row, where string, values ...any) error {
	_, err := tx.Exec("UPDATE gcp_sql_operations SET ended=?, failure=? WHERE ended='' AND instance=? AND "+where, append([]any{stamp(r.now), withdrawn, r.seq}, values...)...)
	return err
}

func (e *Engine) getOperation(q *request) (any, error) {
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		_, op, err := scanOperation(tx.QueryRow("SELECT "+operationColumns+" FROM gcp_sql_operations WHERE project=? AND id=?", e.config.Project, q.ids[0]).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &apiError{404, "operationDoesNotExist", "The Cloud SQL instance operation does not exist."}
		}
		return op.show(e.config.Project), err
	})
}

func (e *Engine) listOperations(q *request) (any, error) {
	name := q.query.Get("instance")
	return e.list(q, "sql#operationsList", "gcp_sql_operations", operationColumns, "project=? AND (?='' OR target=?)", []any{e.config.Project, name, name}, func(scan func(...any) error) (int64, any, error) {
		seq, op, err := scanOperation(scan)
		return seq, op.show(e.config.Project), err
	})
}
