package binaryauthorization

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// spec is a message without its name, times and etag. note, uri and digest are
// those of an occurrence. Times are microseconds.
const schema = `CREATE TABLE IF NOT EXISTS gcp_binauthz_resources(
 project TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, note TEXT NOT NULL, uri TEXT NOT NULL, digest TEXT NOT NULL,
 spec TEXT NOT NULL, size INTEGER NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(project, kind, id));
CREATE INDEX IF NOT EXISTS gcp_binauthz_digests ON gcp_binauthz_resources(project, digest) WHERE digest <> ''`

// kind is a collection of resources of the project.
type kind struct {
	name, one string
	most      int
}

var (
	projectPolicies  = kind{"policy", "policy", 1}
	attestors        = kind{"attestors", "attestor", maxAttestors}
	platformPolicies = kind{"policies", "platform policy", maxPolicies}
	notes            = kind{"notes", "note", maxNotes}
	occurrences      = kind{"occurrences", "occurrence", maxOccurrences}
)

// record is a stored resource.
type record struct {
	id, note, uri, digest, spec string
	created, updated            int64
}

func (r record) times() (created, updated string) {
	return rest.Stamp(time.UnixMicro(r.created)), rest.Stamp(time.UnixMicro(r.updated))
}

// etag is a checksum of this version of the resource.
func (r record) etag() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d %d %s", r.created, r.updated, r.spec))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// current refuses the etag of another version. An empty one is not checked.
func (r record) current(etag string) error {
	if etag != "" && etag != r.etag() {
		return &rest.Error{Code: 409, Status: "ABORTED", Message: "The etag is not the one of the current version. Read the resource again."}
	}
	return nil
}

func (e *Engine) name(k kind, id string) string {
	switch k {
	case projectPolicies:
		return "projects/" + e.config.Project + "/policy"
	case platformPolicies:
		return "projects/" + e.config.Project + "/platforms/gke/policies/" + id
	}
	return "projects/" + e.config.Project + "/" + k.name + "/" + id
}

// named checks the name in a body, which may be left out.
func (e *Engine) named(k kind, id, given string) error {
	if name := e.name(k, id); given != "" && given != name {
		return rest.Invalid("The name in the body must be the one of the request, %s.", name)
	}
	return nil
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (e *Engine) read(ctx context.Context, from querier, k kind, id string) (record, error) {
	r := record{id: id}
	err := from.QueryRowContext(ctx, "SELECT note, uri, digest, spec, created, updated FROM gcp_binauthz_resources WHERE project=? AND kind=? AND id=?", e.config.Project, k.name, id).
		Scan(&r.note, &r.uri, &r.digest, &r.spec, &r.created, &r.updated)
	if errors.Is(err, sql.ErrNoRows) {
		err = rest.NotFound("The %s %s does not exist.", k.one, e.name(k, id))
	}
	return r, err
}

// all returns the resources of a kind, sorted by ID.
func (e *Engine) all(ctx context.Context, k kind) ([]record, error) {
	rows, err := e.db.QueryContext(ctx, "SELECT id, note, uri, digest, spec, created, updated FROM gcp_binauthz_resources WHERE project=? AND kind=? ORDER BY id", e.config.Project, k.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []record{}
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.id, &r.note, &r.uri, &r.digest, &r.spec, &r.created, &r.updated); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// save stores the first version of a resource when old is nil, else the next
// one after old, which it completes. check sees the other resources.
func (e *Engine) save(q *rest.Request, k kind, r *record, message any, old *record, check func(*sql.Tx) error) error {
	spec, err := json.Marshal(message)
	if err != nil {
		return err
	}
	r.spec = string(spec)
	r.created, r.updated = q.Now.UnixMicro(), q.Now.UnixMicro()
	if old != nil {
		r.created, r.updated = old.created, max(r.updated, old.updated+1)
	}
	tx, err := e.db.BeginTx(q.Context, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if check != nil {
		if err := check(tx); err != nil {
			return err
		}
	}
	var count, others int
	size := len(spec) + len(r.uri)
	if err := tx.QueryRow("SELECT COUNT(*), COALESCE(SUM(size),0) FROM gcp_binauthz_resources WHERE project=? AND kind=? AND id<>?", e.config.Project, k.name, r.id).Scan(&count, &others); err != nil {
		return err
	}
	if count >= k.most || others+size > maxKindBytes {
		return rest.Exhausted("A project has at most %d %s with %d bytes in the simulator.", k.most, k.name, maxKindBytes)
	}
	var changed sql.Result
	if old == nil {
		changed, err = tx.Exec("INSERT OR IGNORE INTO gcp_binauthz_resources(project, kind, id, note, uri, digest, spec, size, created, updated) VALUES(?,?,?,?,?,?,?,?,?,?)",
			e.config.Project, k.name, r.id, r.note, r.uri, r.digest, r.spec, size, r.created, r.updated)
	} else {
		changed, err = tx.Exec("UPDATE gcp_binauthz_resources SET spec=?, size=?, updated=? WHERE project=? AND kind=? AND id=? AND created=? AND updated=?",
			r.spec, size, r.updated, e.config.Project, k.name, r.id, old.created, old.updated)
	}
	if err != nil {
		return err
	}
	if n, err := changed.RowsAffected(); err != nil {
		return err
	} else if n == 0 && old == nil {
		return rest.Exists("The %s %s already exists.", k.one, e.name(k, r.id))
	} else if n == 0 {
		return changedMeanwhile()
	}
	return tx.Commit()
}

func changedMeanwhile() error {
	return &rest.Error{Code: 409, Status: "ABORTED", Message: "Another request changed the resource at the same time. Try again."}
}

func (e *Engine) remove(q *rest.Request, k kind, id, etag string) (any, error) {
	r, err := e.read(q.Context, e.db, k, id)
	if err != nil {
		return nil, err
	}
	if err := r.current(etag); err != nil {
		return nil, err
	}
	deleted, err := e.db.ExecContext(q.Context, "DELETE FROM gcp_binauthz_resources WHERE project=? AND kind=? AND id=? AND (?='' OR updated=?)", e.config.Project, k.name, id, etag, r.updated)
	if err != nil {
		return nil, err
	}
	if n, err := deleted.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, changedMeanwhile()
	}
	return struct{}{}, nil
}

// page is the reply of a list method. Only the resources of the page are decoded.
func page[T any](q *rest.Request, member string, all []record, show func(record) (T, error)) (any, error) {
	some, next, err := rest.Page(q, member, maxPage, all, func(r record) string { return r.id })
	if err != nil {
		return nil, err
	}
	reply, items := map[string]any{}, make([]T, len(some))
	for i, r := range some {
		if items[i], err = show(r); err != nil {
			return nil, err
		}
	}
	if len(items) > 0 {
		reply[member] = items
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, nil
}
