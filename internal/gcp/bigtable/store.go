package bigtable

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

// gcp_bigtable_resources holds instances and their clusters, app profiles and
// tables under their names without the project. bytes is what the cells of a
// table cost. The primary key of gcp_bigtable_cells is the order in which
// Bigtable reads cells: bytes of the row key, then the column, newest first.
// An operation is stored with its result, because it ends in the transaction
// that starts it.
const schema = `CREATE TABLE IF NOT EXISTS gcp_bigtable_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL,
 parent INTEGER REFERENCES gcp_bigtable_resources(seq) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('instances','clusters','appProfiles','tables')),
 name TEXT NOT NULL, spec TEXT NOT NULL, bytes INTEGER NOT NULL DEFAULT 0 CHECK(bytes>=0),
 UNIQUE(project, name), CHECK((parent IS NULL)=(kind='instances')));
CREATE INDEX IF NOT EXISTS gcp_bigtable_resources_parent ON gcp_bigtable_resources(parent);
CREATE TABLE IF NOT EXISTS gcp_bigtable_cells(
 tbl INTEGER NOT NULL REFERENCES gcp_bigtable_resources(seq) ON DELETE CASCADE,
 key BLOB NOT NULL, family TEXT NOT NULL, qualifier BLOB NOT NULL, stamp INTEGER NOT NULL, value BLOB NOT NULL,
 PRIMARY KEY(tbl, key, family, qualifier, stamp DESC)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS gcp_bigtable_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL UNIQUE, body TEXT NOT NULL)`

// Local bounds of what is stored. Bigtable allows 1,000 tables and 2,000 app
// profiles in an instance.
var maxStored = map[string]int{"instances": 20, "clusters": 20, "appProfiles": 100, "tables": 100}

const maxOperations = 500 // kept operations

// message is the API message of one kind of resource.
type message interface {
	// named returns the message for a reply, with its output-only members.
	named(name string) any
}

// resource is a stored message.
type resource[T message] struct {
	seq, bytes int64
	name       string
	spec       T
}

func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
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

// full is the API name of a resource.
func (e *Engine) full(name string) string { return "projects/" + e.config.Project + "/" + name }

func (e *Engine) stamp() string { return e.config.Now().UTC().Format("2006-01-02T15:04:05.000000Z") }

func find[T message](e *Engine, tx *sql.Tx, name string) (resource[T], error) {
	r := resource[T]{name: name}
	var spec []byte
	err := tx.QueryRow("SELECT seq, bytes, spec FROM gcp_bigtable_resources WHERE project=? AND name=?", e.config.Project, name).Scan(&r.seq, &r.bytes, &spec)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound(e.full(name))
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(spec, &r.spec)
}

// list reads resources of one parent, or of every parent if that is 0, in the
// order of their names.
func list[T message](e *Engine, tx *sql.Tx, kind string, parent int64, after string, limit int) ([]resource[T], error) {
	rows, err := tx.Query("SELECT seq, bytes, name, spec FROM gcp_bigtable_resources WHERE project=? AND kind=? AND (?=0 OR parent=?) AND name>? ORDER BY name LIMIT ?",
		e.config.Project, kind, parent, parent, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []resource[T]{}
	for rows.Next() {
		var r resource[T]
		var spec []byte
		if err := rows.Scan(&r.seq, &r.bytes, &r.name, &spec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(spec, &r.spec); err != nil {
			return nil, err
		}
		found = append(found, r)
	}
	return found, rows.Err()
}

// insert stores a new resource below parent, or an instance if that is 0.
func insert[T message](e *Engine, tx *sql.Tx, parent int64, name string, spec T) (resource[T], error) {
	r := resource[T]{name: name, spec: spec}
	kind := path.Base(path.Dir(name))
	var stored, taken int
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(name=?), 0) FROM gcp_bigtable_resources WHERE project=? AND kind=? AND (?=0 OR parent=?)",
		name, e.config.Project, kind, parent, parent).Scan(&stored, &taken); err != nil {
		return r, err
	}
	if taken > 0 {
		return r, alreadyExists(e.full(name))
	}
	if stored >= maxStored[kind] {
		return r, exhausted("The simulator stores at most " + strconv.Itoa(maxStored[kind]) + " " + kind + " here. Delete one first.")
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return r, err
	}
	err = tx.QueryRow("INSERT INTO gcp_bigtable_resources(project, parent, kind, name, spec) VALUES(?,nullif(?,0),?,?,?) RETURNING seq",
		e.config.Project, parent, kind, name, string(raw)).Scan(&r.seq)
	return r, err
}

func update[T message](tx *sql.Tx, r resource[T]) error {
	raw, err := json.Marshal(r.spec)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE gcp_bigtable_resources SET spec=? WHERE seq=?", string(raw), r.seq)
	return err
}

func remove[T message](tx *sql.Tx, r resource[T]) error {
	_, err := tx.Exec("DELETE FROM gcp_bigtable_resources WHERE seq=?", r.seq)
	return err
}

func get[T message](e *Engine, q *request) (any, error) {
	var r resource[T]
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		r, err = find[T](e, tx, q.name)
		return err
	})
	return r.spec.named(e.full(r.name)), err
}

// parentOf reads the instance of a list. The reference allows "-" for every
// instance in the lists of clusters and app profiles.
func (e *Engine) parentOf(tx *sql.Tx, q *request, kind string) (int64, error) {
	if q.name == "" || q.name == "instances/-" && kind != "tables" {
		return 0, nil
	}
	parent, err := find[instance](e, tx, q.name)
	return parent.seq, err
}

func listAll[T message](kind string) handler {
	return func(e *Engine, q *request) (any, error) {
		return listPage[T](e, q, kind, page{size: 1 << 10})
	}
}

func listPage[T message](e *Engine, q *request, kind string, p page) (map[string]any, error) {
	items := []any{}
	reply := map[string]any{}
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		parent, err := e.parentOf(tx, q, kind)
		if err != nil {
			return err
		}
		found, err := list[T](e, tx, kind, parent, p.after, p.size+1)
		if err != nil {
			return err
		}
		if len(found) > p.size {
			found = found[:p.size]
			reply["nextPageToken"] = p.next(found[p.size-1].name)
		}
		for _, r := range found {
			items = append(items, r.spec.named(e.full(r.name)))
		}
		return nil
	})
	reply[kind] = items
	return reply, err
}

const typePrefix = "type.googleapis.com/google.bigtable.admin.v2."

// typed is a message in a google.protobuf.Any.
func typed(kind string, message any) (json.RawMessage, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	head := `{"@type":"` + typePrefix + kind + `"`
	if len(raw) > len("{}") {
		head += ","
	}
	return append([]byte(head), raw[1:]...), nil
}

// finish records an operation that has changed the resource name. Its kind is
// the name of the response message.
func finish[T message](e *Engine, tx *sql.Tx, r resource[T], kind, metadataKind string, metadata map[string]any) (any, error) {
	response, err := typed(kind, r.spec.named(e.full(r.name)))
	if err != nil {
		return nil, err
	}
	about, err := typed(metadataKind, metadata)
	if err != nil {
		return nil, err
	}
	instance := strings.Join(strings.SplitN(r.name, "/", 3)[:2], "/")
	name := "operations/" + e.full(instance) + "/operations/" + strings.ToLower(rand.Text())
	body, err := json.Marshal(map[string]any{"name": name, "metadata": about, "done": true, "response": response})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec("INSERT INTO gcp_bigtable_operations(project, name, body) VALUES(?,?,?)", e.config.Project, name, string(body)); err != nil {
		return nil, err
	}
	return json.RawMessage(body), retention.Newest(tx, "gcp_bigtable_operations", e.config.Project, maxOperations, "true")
}

// times are the members of every operation metadata here. The work is over
// when the request is answered.
func (e *Engine) times(request any) map[string]any {
	now := e.stamp()
	return map[string]any{"originalRequest": request, "requestTime": now, "finishTime": now}
}

func (e *Engine) getOperation(q *request) (any, error) {
	var body []byte
	name := "operations/" + e.full(q.name)
	err := e.db.QueryRowContext(q.ctx, "SELECT body FROM gcp_bigtable_operations WHERE project=? AND name=?", e.config.Project, name).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound(name)
	}
	return json.RawMessage(body), err
}

func (e *Engine) listOperations(q *request) (any, error) {
	p, err := q.page("operations")
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(q.ctx, "SELECT seq, body FROM gcp_bigtable_operations WHERE project=? AND (?='' OR seq<?) ORDER BY seq DESC LIMIT ?", e.config.Project, p.after, p.after, p.size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, reply, last := []any{}, map[string]any{}, ""
	for rows.Next() {
		var seq string
		var body []byte
		if err := rows.Scan(&seq, &body); err != nil {
			return nil, err
		}
		if len(items) == p.size {
			reply["nextPageToken"] = p.next(last)
			break
		}
		items, last = append(items, json.RawMessage(body)), seq
	}
	reply["operations"] = items
	return reply, rows.Err()
}

// now is the server time in microseconds. Tables keep milliseconds.
func (e *Engine) now() int64 {
	return e.config.Now().UnixMilli() * int64(time.Millisecond/time.Microsecond)
}
