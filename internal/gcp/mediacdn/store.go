package mediacdn

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A resource that another one names cannot be deleted. The number of a
// resource is never used again, so a new service does not get the cached
// answers of a deleted one.
const schema = `CREATE TABLE IF NOT EXISTS gcp_edge_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('edgeCacheServices','edgeCacheOrigins','edgeCacheKeysets')), id TEXT NOT NULL,
 spec TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, UNIQUE(project, kind, id));
CREATE TABLE IF NOT EXISTS gcp_edge_references(
 holder INTEGER NOT NULL REFERENCES gcp_edge_resources(seq) ON DELETE CASCADE,
 target INTEGER NOT NULL REFERENCES gcp_edge_resources(seq), PRIMARY KEY(holder, target));
CREATE INDEX IF NOT EXISTS gcp_edge_references_target ON gcp_edge_references(target)`

const (
	maxPage  = 100
	typeRoot = "type.googleapis.com/google.cloud.networkservices.v1."
)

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

type rowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// scan reads a stored resource into target, which gets its output fields.
func (e *Engine) scan(k *kind, target any, row func(...any) error) (int64, error) {
	var seq int64
	var id, spec, created, updated string
	err := row(&seq, &id, &spec, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, &apiError{404, "NOT_FOUND", "The project has none of the " + k.collection + " with this name."}
	}
	if err == nil {
		err = json.Unmarshal([]byte(spec), target)
	}
	if err != nil {
		return 0, err
	}
	head := target.(resource).head()
	head.Name, head.CreateTime, head.UpdateTime = e.parent()+"/"+k.collection+"/"+id, created, updated
	return seq, nil
}

func (e *Engine) find(ctx context.Context, from rowQuery, k *kind, id string, target any) (int64, error) {
	return e.scan(k, target, from.QueryRowContext(ctx, "SELECT seq, id, spec, created, updated FROM gcp_edge_resources WHERE project=? AND kind=? AND id=?", e.config.Project, k.collection, id).Scan)
}

// read returns the number of a resource and reads it into target.
func (e *Engine) read(ctx context.Context, k *kind, id string, target any) (int64, error) {
	return e.find(ctx, e.db, k, id, target)
}

// keyset returns the public keys of a keyset by its name.
func (e *Engine) keyset(ctx context.Context, name string) ([]publicKey, error) {
	var stored keyset
	_, err := e.read(ctx, keysets, last(name), &stored)
	return stored.PublicKeys, err
}

func (e *Engine) get(q *request) (any, error) {
	out := q.kind.empty()
	_, err := e.read(q.ctx, q.kind, q.id, out)
	return out, err
}

// decode reads the resource of a request body, in which null is as good as
// absent. A name must be the one of the path.
func (e *Engine) decode(q *request) (map[string]json.RawMessage, error) {
	next, members := q.kind.empty(), map[string]json.RawMessage{}
	if err := q.kind.shape.Decode(q.body, q.kind.message, outOfScope, next); err != nil {
		return nil, invalid(err.Error())
	}
	if err := json.Unmarshal(q.body, &members); err != nil {
		return nil, err
	}
	if name := next.head().Name; name != "" && name != q.id && name != e.parent()+"/"+q.kind.collection+"/"+q.id {
		return nil, invalid("name must be the name of the resource of the request.")
	}
	for name, raw := range members {
		if string(raw) == "null" || name == "name" || name == "createTime" || name == "updateTime" {
			delete(members, name)
		}
	}
	return members, nil
}

// settle validates the members of a resource and returns it with what it names.
func (e *Engine) settle(q *request, members map[string]json.RawMessage) (resource, string, []reference, error) {
	raw, err := json.Marshal(members)
	next := q.kind.empty()
	if err == nil {
		err = json.Unmarshal(raw, next)
	}
	if err != nil {
		return nil, "", nil, err
	}
	if err := checkLabels(next.head().Labels); err != nil {
		return nil, "", nil, err
	}
	named, err := next.check(e, q.id)
	if err != nil {
		return nil, "", nil, err
	}
	spec, err := json.Marshal(next)
	return next, string(spec), named, err
}

// link replaces the references of a resource. What it names must exist.
func (e *Engine) link(tx *sql.Tx, holder int64, named []reference) error {
	if _, err := tx.Exec("DELETE FROM gcp_edge_references WHERE holder=?", holder); err != nil {
		return err
	}
	for _, r := range named {
		var target int64
		err := tx.QueryRow("SELECT seq FROM gcp_edge_resources WHERE project=? AND kind=? AND id=?", e.config.Project, r.kind.collection, r.id).Scan(&target)
		if errors.Is(err, sql.ErrNoRows) {
			return &apiError{404, "NOT_FOUND", "The resource names " + r.kind.collection + "/" + r.id + ", which does not exist."}
		}
		if err == nil {
			_, err = tx.Exec("INSERT INTO gcp_edge_references(holder, target) VALUES(?,?) ON CONFLICT DO NOTHING", holder, target)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// finish records and returns the finished operation of a change.
func (e *Engine) finish(tx *sql.Tx, q *request, verb, now string, result any) (any, error) {
	var unique [16]byte
	_, _ = rand.Read(unique[:])
	reply := map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	if result != nil {
		raw, err := json.Marshal(result)
		if err == nil {
			err = json.Unmarshal(raw, &reply)
		}
		if err != nil {
			return nil, err
		}
		reply["@type"] = typeRoot + q.kind.message
	}
	name := e.parent() + "/operations/operation-" + hex.EncodeToString(unique[:])
	operation := map[string]any{"name": name, "done": true, "response": reply,
		"metadata": map[string]any{"@type": typeRoot + "OperationMetadata", "createTime": now, "endTime": now,
			"target": e.parent() + "/" + q.kind.collection + "/" + q.id, "verb": verb, "apiVersion": "v1"}}
	return operation, e.config.Record(tx, name, e.parent(), operation)
}

func (e *Engine) now() string { return e.config.Now().UTC().Format(time.RFC3339Nano) }

func (e *Engine) create(q *request) (any, error) {
	if !idPattern.MatchString(q.id) {
		return nil, invalid(strings.TrimSuffix(q.kind.collection, "s") + "Id must have 1 to 64 letters, digits, underscores and hyphens and begin with a letter.")
	}
	members, err := e.decode(q)
	if err != nil {
		return nil, err
	}
	next, spec, named, err := e.settle(q, members)
	if err != nil {
		return nil, err
	}
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		var stored, taken int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(id=?), 0) FROM gcp_edge_resources WHERE project=? AND kind=?", q.id, e.config.Project, q.kind.collection).Scan(&stored, &taken); err != nil {
			return nil, err
		}
		if taken > 0 {
			return nil, &apiError{409, "ALREADY_EXISTS", "The resource " + e.parent() + "/" + q.kind.collection + "/" + q.id + " already exists."}
		}
		if stored >= q.kind.quota {
			return nil, &apiError{429, "RESOURCE_EXHAUSTED", fmt.Sprintf("A project has at most %d %s.", q.kind.quota, q.kind.collection)}
		}
		now := e.now()
		var seq int64
		if err := tx.QueryRow("INSERT INTO gcp_edge_resources(project, kind, id, spec, created, updated) VALUES(?,?,?,?,?,?) RETURNING seq", e.config.Project, q.kind.collection, q.id, spec, now, now).Scan(&seq); err != nil {
			return nil, err
		}
		if err := e.link(tx, seq, named); err != nil {
			return nil, err
		}
		head := next.head()
		head.Name, head.CreateTime, head.UpdateTime = e.parent()+"/"+q.kind.collection+"/"+q.id, now, now
		return e.finish(tx, q, "create", now, next)
	})
}

// patch replaces the fields that updateMask names, or every field without one.
func (e *Engine) patch(q *request) (any, error) {
	given, err := e.decode(q)
	if err != nil {
		return nil, err
	}
	mask := q.query.Get("updateMask")
	return e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		stored := q.kind.empty()
		seq, err := e.find(q.ctx, tx, q.kind, q.id, stored)
		if err != nil {
			return nil, err
		}
		members := given
		if mask != "" && mask != "*" {
			raw, err := json.Marshal(stored)
			if err == nil {
				members = nil
				err = json.Unmarshal(raw, &members)
			}
			if err != nil {
				return nil, err
			}
			for name := range strings.SplitSeq(mask, ",") {
				if _, known := q.kind.shape[name]; !known || name == "name" || name == "createTime" || name == "updateTime" {
					return nil, invalid("updateMask: " + clip(name) + " is not a field of the resource that the simulator can change. It takes only fields of the first level.")
				}
				delete(members, name)
				if value, set := given[name]; set {
					members[name] = value
				}
			}
		}
		next, spec, named, err := e.settle(q, members)
		if err != nil {
			return nil, err
		}
		now := e.now()
		if _, err := tx.Exec("UPDATE gcp_edge_resources SET spec=?, updated=? WHERE seq=?", spec, now, seq); err != nil {
			return nil, err
		}
		if err := e.link(tx, seq, named); err != nil {
			return nil, err
		}
		head := next.head()
		head.Name, head.CreateTime, head.UpdateTime = stored.head().Name, stored.head().CreateTime, now
		return e.finish(tx, q, "update", now, next)
	})
}

func (e *Engine) delete(q *request) (any, error) {
	var seq int64
	reply, err := e.transact(q.ctx, func(tx *sql.Tx) (any, error) {
		var err error
		if err = tx.QueryRow("SELECT seq FROM gcp_edge_resources WHERE project=? AND kind=? AND id=?", e.config.Project, q.kind.collection, q.id).Scan(&seq); errors.Is(err, sql.ErrNoRows) {
			return nil, &apiError{404, "NOT_FOUND", "The project has none of the " + q.kind.collection + " with this name."}
		}
		if err != nil {
			return nil, err
		}
		var holder string
		err = tx.QueryRow("SELECT r.kind||'/'||r.id FROM gcp_edge_references l JOIN gcp_edge_resources r ON r.seq=l.holder WHERE l.target=? ORDER BY r.seq LIMIT 1", seq).Scan(&holder)
		if err == nil {
			return nil, &apiError{400, "FAILED_PRECONDITION", "The resource is in use by " + e.parent() + "/" + holder + "."}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM gcp_edge_resources WHERE seq=?", seq); err != nil {
			return nil, err
		}
		return e.finish(tx, q, "delete", e.now(), nil)
	})
	if err == nil && q.kind == services {
		e.cache.drop(seq)
	}
	return reply, err
}

// list reads one page, the oldest resource first. Its token is the position of
// the last resource, after the collection that it belongs to.
func (e *Engine) list(q *request) (any, error) {
	size, after := maxPage, int64(0)
	if text := q.query.Get("pageSize"); text != "" {
		given, err := strconv.ParseInt(text, 10, 32)
		if err != nil || given < 0 {
			return nil, invalid("pageSize must not be negative.")
		}
		if given > 0 {
			size = int(min(given, maxPage))
		}
	}
	scope := e.parent() + "/" + q.kind.collection + ":"
	if token := q.query.Get("pageToken"); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		position, same := strings.CutPrefix(string(raw), scope)
		if err == nil {
			after, err = strconv.ParseInt(position, 10, 64)
		}
		if err != nil || !same {
			return nil, invalid("pageToken is not a token of this list.")
		}
	}
	rows, err := e.db.QueryContext(q.ctx, "SELECT seq, id, spec, created, updated FROM gcp_edge_resources WHERE project=? AND kind=? AND seq>? ORDER BY seq LIMIT ?", e.config.Project, q.kind.collection, after, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, reply := []any{}, map[string]any{}
	for rows.Next() {
		if len(items) == size {
			reply["nextPageToken"] = base64.RawURLEncoding.EncodeToString(strconv.AppendInt([]byte(scope), after, 10))
			break
		}
		item := q.kind.empty()
		if after, err = e.scan(q.kind, item, rows.Scan); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	reply[q.kind.collection] = items
	return reply, rows.Err()
}

// invalidateCache removes cached answers of a service.
func (e *Engine) invalidateCache(q *request) (any, error) {
	var given struct {
		Host      string   `json:"host"`
		Path      string   `json:"path"`
		CacheTags []string `json:"cacheTags"`
	}
	if err := invalidation.Decode(q.body, "InvalidateCacheRequest", outOfScope, &given); err != nil {
		return nil, invalid(err.Error())
	}
	seq, err := e.read(q.ctx, services, q.id, &service{})
	if err != nil {
		return nil, err
	}
	if given.Host == "" && given.Path == "" && len(given.CacheTags) == 0 {
		return nil, invalid("Name what to invalidate with host, path or cacheTags.")
	}
	if given.Host != "" && !validHostRule(given.Host) {
		return nil, invalid("host must be a lowercase host name, which can have a wildcard such as *.example.com.")
	}
	if given.Path != "" {
		if err := urlPath("path", strings.TrimSuffix(given.Path, "*"), 1024); err != nil {
			return nil, err
		}
	}
	if err := atMost("cacheTags", len(given.CacheTags), 0, 10); err != nil {
		return nil, err
	}
	for _, tag := range given.CacheTags {
		if name, value, _ := strings.Cut(tag, "="); value == "" || name != "status" && name != "origin" && name != "content-type" {
			return nil, invalid("cacheTags can have status=CODE, origin=NAME and content-type=TYPE. The buckets of the simulator send no Cache-Tag header, so no answer has another tag.")
		}
	}
	if !e.cache.invalidate(seq, given.Host, given.Path, given.CacheTags, e.config.Now()) {
		return nil, &apiError{429, "RESOURCE_EXHAUSTED", "A service has at most 10 invalidations per minute."}
	}
	return map[string]any{}, nil
}
