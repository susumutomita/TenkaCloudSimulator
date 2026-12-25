package firestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// A database has a row here from its first document on. Both rows go when the
// catalog deletes the database. stamp is the time of its last commit. The
// update time of a document is that of its commit, and no two commits of a
// database have the same one, so it is the version of the document as well.
// kind is the ID of the collection, which a collection group is known by.
const schema = `CREATE TABLE IF NOT EXISTS gcp_firestore_databases(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, api TEXT NOT NULL CHECK(api='firestore'), name TEXT NOT NULL UNIQUE,
 stamp INTEGER NOT NULL, documents INTEGER NOT NULL DEFAULT 0 CHECK(documents>=0), bytes INTEGER NOT NULL DEFAULT 0 CHECK(bytes>=0),
 FOREIGN KEY(api, name) REFERENCES gcp_catalog_resources(api, name) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS gcp_firestore_documents(
 base INTEGER NOT NULL REFERENCES gcp_firestore_databases(seq) ON DELETE CASCADE,
 path BLOB NOT NULL, parent BLOB NOT NULL, kind BLOB NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, fields BLOB NOT NULL, PRIMARY KEY(base, path));
CREATE INDEX IF NOT EXISTS gcp_firestore_documents_parent ON gcp_firestore_documents(base, parent, path, updated);
CREATE INDEX IF NOT EXISTS gcp_firestore_documents_kind ON gcp_firestore_documents(base, kind, path, updated)`

// Local bounds of what is stored, in all databases together. The bytes are
// those of the JSON text of the documents, with their names.
const (
	maxDocuments   = 10_000
	maxStoredBytes = 64 << 20
	maxStoredOne   = 4 << 20
	rowBytes       = 128 // what a document takes besides its text
)

// maxDocumentSize is the limit of Firestore for a document, in storage size.
const maxDocumentSize = 1 << 20

// store is a database inside a SQLite transaction.
type store struct {
	*sql.Tx
	name       string // projects/{project}/databases/{database}
	uid        string // differs from that of a deleted database with the same name
	seq, stamp int64  // 0 before the first document
}

// inside opens the database that a request names in a SQLite transaction.
func (e *Engine) inside(ctx context.Context, id string, work func(*store) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s := &store{Tx: tx, name: e.databaseName(id)}
	resource, err := catalog.Resource(tx, "firestore", s.name)
	if err != nil {
		return err
	}
	if resource == nil {
		return rest.NotFound("The database %s does not exist. Create it with projects.databases.create.", s.name)
	}
	if resource["type"] != "FIRESTORE_NATIVE" || resource["databaseEdition"] == "ENTERPRISE" {
		return rest.FailedPrecondition("The simulator serves documents only of a database of the type FIRESTORE_NATIVE in the Standard edition.")
	}
	s.uid, _ = resource["uid"].(string)
	err = tx.QueryRow("SELECT seq, stamp FROM gcp_firestore_databases WHERE name=?", s.name).Scan(&s.seq, &s.stamp)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := work(s); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *Engine) databaseName(id string) string {
	return "projects/" + e.api.Config.Project + "/databases/" + id
}

// now is the time of a read or a commit: not before the last commit.
func (s *store) now(clock time.Time) int64 { return max(clock.UnixMicro(), s.stamp) }

// row is a stored document. updated is 0 when there is none with this path.
type row struct {
	path             string
	created, updated int64
	fields           []byte
}

func (r row) cost() int {
	if r.updated == 0 {
		return 0
	}
	return len(r.path) + len(r.fields) + rowBytes
}

func (s *store) find(path string) (row, error) {
	r := row{path: path}
	err := s.QueryRow("SELECT created, updated, fields FROM gcp_firestore_documents WHERE base=? AND path=?", s.seq, []byte(path)).Scan(&r.created, &r.updated, &r.fields)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

// scope is a set of documents that a query or a list reads.
type scope struct {
	above       string // the document that they are below, "" for the root
	collection  string // the ID of their collection, "" for all
	descendants bool   // also those further below
}

// where is the scope as a condition. It uses one of the indexes of the table.
func (c scope) where(seq int64) (string, []any) {
	low, high := []byte{}, []byte{0xff} // no UTF-8 text has this byte
	if c.above != "" {
		low, high = []byte(c.above+separator), append([]byte(c.above), 1)
	}
	switch {
	case !c.descendants:
		return "base=? AND parent=?", []any{seq, []byte(below(c.above, c.collection))}
	case c.collection == "":
		return "base=? AND path>=? AND path<?", []any{seq, low, high}
	}
	return "base=? AND kind=? AND path>=? AND path<?", []any{seq, []byte(c.collection), low, high}
}

// version tells whether a scope changed. A write raises the update time to one
// that was not there before, and only a deletion lowers the count without one.
type version struct {
	scope
	count, newest int64
}

func (s *store) version(c scope) (version, error) {
	v := version{scope: c}
	where, args := c.where(s.seq)
	err := s.QueryRow("SELECT count(*), coalesce(max(updated), 0) FROM gcp_firestore_documents WHERE "+where, args...).Scan(&v.count, &v.newest)
	return v, err
}

// scan reads the documents of a scope whose path follows after, in the order of
// their names, at most limit of them unless that is negative.
func (s *store) scan(ctx context.Context, c scope, after string, limit int) ([]row, error) {
	where, args := c.where(s.seq)
	rows, err := s.QueryContext(ctx, "SELECT path, created, updated, fields FROM gcp_firestore_documents WHERE "+where+" AND path>? ORDER BY path LIMIT ?", append(args, []byte(after), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []row{}
	for rows.Next() {
		var r row
		var path []byte
		if err := rows.Scan(&path, &r.created, &r.updated, &r.fields); err != nil {
			return nil, err
		}
		r.path = string(path)
		found = append(found, r)
	}
	return found, rows.Err()
}

// ids lists the IDs that follow a beginning of stored paths, each once and in
// their order, at most limit of those after the given one.
func (s *store) ids(ctx context.Context, from, after string, limit int) ([]string, error) {
	next, end, found := []byte(from), append([]byte(from), 0xff), []string{}
	if after != "" {
		next = append([]byte(from+after), 1)
	}
	for len(found) < limit {
		// Each step looks up the first document that is not below the ID before.
		var path []byte
		err := s.QueryRowContext(ctx, "SELECT path FROM gcp_firestore_documents WHERE base=? AND path>=? AND path<? ORDER BY path LIMIT 1", s.seq, next, end).Scan(&path)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		id, _, _ := strings.Cut(string(path[len(from):]), separator)
		found, next = append(found, id), append([]byte(from+id), 1)
	}
	return found, nil
}

// save stores the changed documents of a commit at its time.
func (s *store) save(changed []*draft, stamp int64) error {
	documents, size := 0, 0
	for _, d := range changed {
		size += d.row.cost() - d.stored.cost()
		if d.row.updated != 0 {
			documents++
		}
		if d.stored.updated != 0 {
			documents--
		}
	}
	var allDocuments, allBytes int
	if err := s.QueryRow("SELECT coalesce(sum(documents), 0), coalesce(sum(bytes), 0) FROM gcp_firestore_databases").Scan(&allDocuments, &allBytes); err != nil {
		return err
	}
	if documents > 0 && allDocuments+documents > maxDocuments || size > 0 && allBytes+size > maxStoredBytes {
		return rest.Exhausted("The simulator stores at most %d documents and %d MiB of them. Delete some first.", maxDocuments, maxStoredBytes>>20)
	}
	if s.seq == 0 {
		if err := s.QueryRow("INSERT INTO gcp_firestore_databases(api, name, stamp) VALUES('firestore',?,?) RETURNING seq", s.name, stamp).Scan(&s.seq); err != nil {
			return err
		}
	}
	if _, err := s.Exec("UPDATE gcp_firestore_databases SET stamp=?, documents=documents+?, bytes=bytes+? WHERE seq=?", stamp, documents, size, s.seq); err != nil {
		return err
	}
	for _, d := range changed {
		var err error
		path := []byte(d.path)
		if d.row.updated == 0 {
			_, err = s.Exec("DELETE FROM gcp_firestore_documents WHERE base=? AND path=?", s.seq, path)
		} else {
			_, err = s.Exec("INSERT INTO gcp_firestore_documents(base, path, parent, kind, created, updated, fields) VALUES(?1,?2,?3,?4,?5,?6,?7) "+
				"ON CONFLICT(base, path) DO UPDATE SET created=?5, updated=?6, fields=?7",
				s.seq, path, []byte(above(d.path)), []byte(lastID(above(d.path))), d.row.created, d.row.updated, d.row.fields)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// document is a Document message. Its times are only for replies; those that a
// request gives have no effect, as the reference says.
type document struct {
	Name       string `json:"name,omitempty"`
	Fields     fields `json:"fields,omitempty"`
	CreateTime any    `json:"createTime,omitempty"`
	UpdateTime any    `json:"updateTime,omitempty"`
}

// reply is a Document message with the stored text of its fields.
type reply struct {
	Name       string          `json:"name"`
	Fields     json.RawMessage `json:"fields,omitempty"`
	CreateTime string          `json:"createTime,omitempty"`
	UpdateTime string          `json:"updateTime,omitempty"`
}

// documentName is the full name of a stored path.
func (e *Engine) documentName(database, path string) string {
	return e.databaseName(database) + documentsPart + strings.ReplaceAll(path, separator, "/")
}

// pathOf returns the stored path of a document that a message names.
func (e *Engine) pathOf(database, member, name string) (string, error) {
	relative, ours := strings.CutPrefix(name, e.databaseName(database)+documentsPart)
	path, ok := parsePath(relative)
	if !ours || !ok || !isDocumentPath(path) {
		return "", rest.Invalid("%s must name a document of this database, %s%s{collection}/{document}.", member, e.databaseName(database), documentsPart)
	}
	return path, nil
}

func stamped(micros int64) string { return rest.Stamp(time.UnixMicro(micros)) }

// reply returns a document of the database, only with the fields of the mask if
// there is one.
func (e *Engine) reply(database string, r row, wanted mask) (*reply, error) {
	out := &reply{Name: e.documentName(database, r.path), Fields: r.fields}
	if r.updated != 0 {
		out.CreateTime, out.UpdateTime = stamped(r.created), stamped(r.updated)
	}
	if wanted != nil && len(r.fields) > 0 {
		all, err := decodeFields(r.fields)
		if err != nil {
			return nil, err
		}
		out.Fields = wanted.pick(all).json(nil)
	}
	if bytes.Equal(out.Fields, []byte("{}")) {
		out.Fields = nil
	}
	return out, nil
}
