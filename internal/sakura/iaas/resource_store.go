package iaas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// One link table carries every reference between resources. SQLite itself therefore
// refuses a missing or wrong-kind target, a second connection of the same kind, and the
// deletion of a target in use. Nothing cascades: a forgotten cleanup fails, not dangles.
const resourceSchema = `
CREATE TABLE IF NOT EXISTS sakura_resources (
 id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL,
 tags TEXT NOT NULL, spec TEXT NOT NULL,
 server INTEGER REFERENCES sakura_servers(id) CHECK(server IS NULL OR kind='interface'),
 created TEXT NOT NULL, modified TEXT NOT NULL, UNIQUE(id,kind));
CREATE TABLE IF NOT EXISTS sakura_links (
 id INTEGER NOT NULL REFERENCES sakura_resources(id), kind TEXT NOT NULL,
 target INTEGER CHECK(target IS NOT NULL OR kind='switch'),
 PRIMARY KEY(id,kind), FOREIGN KEY(target,kind) REFERENCES sakura_resources(id,kind));
CREATE UNIQUE INDEX IF NOT EXISTS sakura_links_bridge ON sakura_links(target) WHERE kind='bridge';
CREATE TABLE IF NOT EXISTS sakura_server_labels (
 id INTEGER PRIMARY KEY REFERENCES sakura_servers(id), tags TEXT NOT NULL, icon INTEGER,
 kind TEXT NOT NULL DEFAULT 'icon' CHECK(kind='icon'), FOREIGN KEY(icon,kind) REFERENCES sakura_resources(id,kind));
CREATE TABLE IF NOT EXISTS sakura_disk_labels (
 id INTEGER PRIMARY KEY REFERENCES sakura_disks(id), tags TEXT NOT NULL, icon INTEGER,
 kind TEXT NOT NULL DEFAULT 'icon' CHECK(kind='icon'), FOREIGN KEY(icon,kind) REFERENCES sakura_resources(id,kind));
CREATE TABLE IF NOT EXISTS sakura_attachments (
 position INTEGER PRIMARY KEY AUTOINCREMENT, disk INTEGER NOT NULL UNIQUE REFERENCES sakura_disks(id),
 server INTEGER NOT NULL REFERENCES sakura_servers(id));
INSERT INTO sqlite_sequence(name,seq) SELECT 'sakura_resources',100000000000
 WHERE NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='sakura_resources');`

const (
	maxServerInterfaces = 10
	maxServerDisks      = 3
	maxTags             = 10
)

// spec is everything beyond the name, description and tags. A kind sets only its own fields.
type spec struct {
	DefaultRoute   string       `json:",omitempty"`
	NetworkMaskLen int64        `json:",omitempty"`
	UserIPAddress  string       `json:",omitempty"`
	Expression     []expression `json:",omitempty"`
	Class          string       `json:",omitempty"`
	Content        string       `json:",omitempty"`
	// Images are the three PNG sizes of an icon by name. JSON keeps them as Base64.
	Images    map[string][]byte `json:",omitempty"`
	PublicKey string            `json:",omitempty"`
}
type resource struct {
	id                      int64
	kind, name, description string
	tags                    []string
	spec                    spec
	server                  link            // the server that holds an interface
	links                   map[string]link // by the kind of the target
	created, modified       string
}

// link names what a resource refers to. ID 0 is nothing or, for a switch, the shared segment.
type link struct {
	ID   int64
	Name string
	Spec spec // of a switch only
}

func (l link) ref() *ref {
	if l.ID == 0 {
		return nil
	}
	return &ref{idText(l.ID), l.Name}
}

// unit is one transaction whose namespace binding is already checked.
type unit struct {
	ctx  context.Context
	tx   *sql.Tx
	next int64 // the next ID of the store that began it
	zone string
}

type beginner interface {
	begin(context.Context) (unit, error)
}

// transact runs f in one transaction, so an answer that f builds belongs to the same state as its change.
func transact[T any](ctx context.Context, s beginner, f func(unit) (T, error)) (out T, e error) {
	u, e := s.begin(ctx)
	if e != nil {
		return out, e
	}
	defer u.tx.Rollback()
	result, e := f(u)
	if e == nil {
		e = u.tx.Commit()
	}
	if e != nil {
		return out, e
	}
	return result, nil
}

// exec maps the constraint that SQLite refused to the answer that the caller chose for it.
func (u unit) exec(onForeignKey, onUnique error, query string, args ...any) (sql.Result, error) {
	r, e := u.tx.ExecContext(u.ctx, query, args...)
	switch {
	case onForeignKey != nil && errors.Is(e, sqlite3.CONSTRAINT_FOREIGNKEY):
		return nil, onForeignKey
	case onUnique != nil && (errors.Is(e, sqlite3.CONSTRAINT_UNIQUE) || errors.Is(e, sqlite3.CONSTRAINT_PRIMARYKEY)):
		return nil, onUnique
	}
	return r, e
}
func (u unit) number(query string, args ...any) (n int64, e error) {
	e = u.tx.QueryRowContext(u.ctx, query, args...).Scan(&n)
	return n, e
}

// resources reads the rows of a kind in creation order, narrowed by a condition on r. One
// statement also reads the names of what they refer to, however many rows there are.
func (u unit) resources(kind, where string, args ...any) ([]resource, error) {
	rows, e := u.tx.QueryContext(u.ctx, `SELECT r.id,r.name,r.description,r.tags,r.spec,COALESCE(r.server,0),COALESCE(s.name,''),r.created,r.modified,
 (SELECT json_group_object(l.kind,json_object('ID',COALESCE(l.target,0),'Name',COALESCE(t.name,''),
   'Spec',CASE t.kind WHEN 'switch' THEN json(CAST(t.spec AS TEXT)) END))
  FROM sakura_links l LEFT JOIN sakura_resources t ON t.id=l.target WHERE l.id=r.id)
 FROM sakura_resources r LEFT JOIN sakura_servers s ON s.id=r.server WHERE r.kind=?`+where+` ORDER BY r.id`, append([]any{kind}, args...)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var all []resource
	for rows.Next() {
		r := resource{kind: kind}
		var tags, spec, links []byte
		if e = rows.Scan(&r.id, &r.name, &r.description, &tags, &spec, &r.server.ID, &r.server.Name, &r.created, &r.modified, &links); e != nil {
			return nil, e
		}
		if json.Unmarshal(tags, &r.tags) != nil || json.Unmarshal(spec, &r.spec) != nil || json.Unmarshal(links, &r.links) != nil {
			return nil, ErrCorrupt
		}
		all = append(all, r)
	}
	return all, rows.Err()
}
func (u unit) resource(kind string, id int64) (resource, error) {
	found, e := u.resources(kind, " AND r.id=?", id)
	if e != nil {
		return resource{}, e
	}
	if len(found) == 0 {
		return resource{}, missing("%s %d not found", kinds[kind].one, id)
	}
	return found[0], nil
}

func (u unit) create(r *resource) error {
	k := kinds[r.kind]
	n, e := u.number("SELECT count(*) FROM sakura_resources WHERE kind=?", r.kind)
	if e != nil {
		return e
	}
	if n >= k.limit {
		return overQuota("The local limit of %d %s is reached", k.limit, k.many)
	}
	if r.server.ID != 0 {
		if n, e = u.number("SELECT count(*) FROM sakura_resources WHERE server=?", r.server.ID); e != nil {
			return e
		}
		if n >= maxServerInterfaces {
			return overQuota("A server holds at most %d interfaces", maxServerInterfaces)
		}
	}
	tags, spec, e := r.encode()
	if e != nil {
		return e
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	done, e := u.exec(invalid("Server %d does not exist", r.server.ID), nil,
		"INSERT INTO sakura_resources(kind,name,description,tags,spec,server,created,modified) VALUES(?,?,?,?,?,NULLIF(?,0),?,?)",
		r.kind, r.name, r.description, tags, spec, r.server.ID, now, now)
	if e != nil {
		return e
	}
	if r.id, e = done.LastInsertId(); e != nil {
		return e
	}
	return u.setIcon(*r)
}
func (u unit) update(r resource) error {
	tags, spec, e := r.encode()
	if e != nil {
		return e
	}
	if e = ack(u.exec(nil, nil, "UPDATE sakura_resources SET name=?,description=?,tags=?,spec=?,modified=? WHERE id=? AND kind=?",
		r.name, r.description, tags, spec, time.Now().UTC().Format(time.RFC3339Nano), r.id, r.kind)); e != nil {
		return e
	}
	return u.setIcon(r)
}
func (r resource) encode() (tags, spec []byte, e error) {
	if tags, e = json.Marshal(append([]string{}, r.tags...)); e == nil {
		spec, e = json.Marshal(r.spec)
	}
	return tags, spec, e
}
func (u unit) setIcon(r resource) error {
	if _, e := u.exec(nil, nil, "DELETE FROM sakura_links WHERE id=? AND kind='icon'", r.id); e != nil {
		return e
	}
	icon := r.links["icon"].ID
	if icon == 0 {
		return nil
	}
	return ack(u.exec(invalid("Icon %d does not exist", icon), nil, "INSERT INTO sakura_links VALUES(?,'icon',?)", r.id, icon))
}

// remove deletes a resource with the connections that it owns. A bridge connection stays,
// so that the foreign key refuses a connected switch from both of its ends.
func (u unit) remove(kind string, id int64) error {
	if _, e := u.resource(kind, id); e != nil {
		return e
	}
	if _, e := u.exec(nil, nil, "DELETE FROM sakura_links WHERE id=? AND kind<>'bridge'", id); e != nil {
		return e
	}
	return ack(u.exec(conflict("%s %d is still in use", kinds[kind].one, id), nil, "DELETE FROM sakura_resources WHERE id=?", id))
}

// connect links a resource to one target. Target 0 is the shared segment, which only the
// first interface of a server can use. absent is the answer when the target does not exist.
func (u unit) connect(kind string, id int64, to string, target int64, absent error) error {
	r, e := u.resource(kind, id)
	if e != nil {
		return e
	}
	if to == "switch" && target == 0 {
		first, e := u.number("SELECT COALESCE(MIN(id),0) FROM sakura_resources WHERE server=?", r.server.ID)
		if e != nil {
			return e
		}
		if first != id {
			return conflict("Only the first interface of a server connects to the shared segment")
		}
	}
	return ack(u.exec(absent,
		conflict("%s %d or its target already has a %s connection", kinds[kind].one, id, to),
		"INSERT INTO sakura_links VALUES(?,?,NULLIF(?,0))", id, to, target))
}
func (u unit) disconnect(kind string, id int64, to string) error {
	if _, e := u.resource(kind, id); e != nil {
		return e
	}
	done, e := u.exec(nil, nil, "DELETE FROM sakura_links WHERE id=? AND kind=?", id, to)
	if e != nil {
		return e
	}
	if n, e := done.RowsAffected(); e != nil || n == 1 {
		return e
	}
	return conflict("%s %d has no %s connection", kinds[kind].one, id, to)
}
