package search

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// The bounds of what is stored. Those of the indexes and synonym maps in a
// service are those of Azure for a free service; the rest is lower.
const (
	maxIndexes     = 3
	maxSynonymMaps = 3
	maxDocuments   = 10000    // in one index
	maxIndexTerms  = 2000000  // in the searchable fields of one index
	maxIndexBytes  = 16 << 20 // of the documents of one index
	maxStoredBytes = 64 << 20 // of everything in all services
)

// Every row hangs on the search service in the resource catalog, so nothing
// outlives its service. size is what counts against the bounds. revision
// changes with every write to the index or to its documents.
const schema = `CREATE TABLE IF NOT EXISTS azure_search_indexes(
 id INTEGER PRIMARY KEY AUTOINCREMENT, service TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(name<>''), etag TEXT NOT NULL CHECK(etag<>''), revision INTEGER NOT NULL DEFAULT 0, size INTEGER NOT NULL CHECK(size>0),
 definition TEXT NOT NULL CHECK(json_valid(definition)), UNIQUE(service,name));
CREATE TABLE IF NOT EXISTS azure_search_documents(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL REFERENCES azure_search_indexes(id) ON DELETE CASCADE,
 key TEXT NOT NULL CHECK(key<>''), size INTEGER NOT NULL CHECK(size>0), terms INTEGER NOT NULL CHECK(terms>=0),
 body TEXT NOT NULL CHECK(json_valid(body)), UNIQUE(owner,key));
CREATE INDEX IF NOT EXISTS azure_search_sizes ON azure_search_documents(owner,size,terms);
CREATE TABLE IF NOT EXISTS azure_search_synonyms(
 id INTEGER PRIMARY KEY AUTOINCREMENT, service TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(name<>''), etag TEXT NOT NULL CHECK(etag<>''), revision INTEGER NOT NULL DEFAULT 0, size INTEGER NOT NULL CHECK(size>0),
 definition TEXT NOT NULL CHECK(json_valid(definition)), UNIQUE(service,name));`

// object is a stored definition: of an index or of a synonym map.
type object struct {
	id               int64
	name, etag, text string
}

// table is one of the two tables of definitions.
type table struct {
	name, what, set string // set is its name in a path
	most            int
}

var (
	indexTable   = table{"azure_search_indexes", "index", "indexes", maxIndexes}
	synonymTable = table{"azure_search_synonyms", "synonym map", "synonymmaps", maxSynonymMaps}
)

// objects returns the definitions of the service in the order of their names.
func (s *session) objects(t table) ([]object, error) {
	rows, err := s.tx.Query("SELECT id,name,etag,definition FROM "+t.name+" WHERE service=? ORDER BY name", s.service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []object
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.id, &o.name, &o.etag, &o.text); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// find returns a definition, or nil if there is none with the name.
func (s *session) find(t table, name string) (*object, error) {
	all, err := s.objects(t)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].name == name {
			return &all[i], nil
		}
	}
	return nil, nil
}

// save writes a definition with a new ETag, in the place of the old one or as
// a new one.
func (s *session) save(t table, old *object, name string, definition any) (*object, error) {
	text, err := json.Marshal(definition)
	if err != nil {
		return nil, err
	}
	o := &object{name: name, etag: newETag(), text: string(text)}
	size := len(text) + documentBytes
	if old != nil {
		err = one(s.tx.Exec("UPDATE "+t.name+" SET revision=revision+1,etag=?,size=?,definition=? WHERE id=?", o.etag, size, o.text, old.id))
	} else {
		all, err := s.objects(t)
		if err != nil {
			return nil, err
		}
		if len(all) >= t.most {
			return nil, full("A search service has at most %d objects of the kind %s.", t.most, t.what)
		}
		err = one(s.tx.Exec("INSERT INTO "+t.name+"(service,name,etag,size,definition) VALUES(?,?,?,?,?)", s.service, o.name, o.etag, size, o.text))
		if err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	return o, s.fits()
}

// fits refuses a write that makes the whole store too large.
func (s *session) fits() error {
	var bytes int64
	err := s.tx.QueryRow(`SELECT (SELECT coalesce(sum(size),0) FROM azure_search_documents)+(SELECT coalesce(sum(size),0) FROM azure_search_indexes)
 +(SELECT coalesce(sum(size),0) FROM azure_search_synonyms)`).Scan(&bytes)
	if err == nil && bytes > maxStoredBytes {
		err = full("The search services together have at most %d bytes.", maxStoredBytes)
	}
	return err
}

// usage is what the documents of an index take.
type usage struct{ documents, bytes, terms int }

func (s *session) usage(id int64) (usage, error) {
	var u usage
	err := s.tx.QueryRow("SELECT count(*),coalesce(sum(size),0),coalesce(sum(terms),0) FROM azure_search_documents WHERE owner=?", id).Scan(&u.documents, &u.bytes, &u.terms)
	return u, err
}

// documents returns the documents of an index, the oldest first.
func (s *session) documents(id int64) ([]string, error) {
	rows, err := s.tx.Query("SELECT body FROM azure_search_documents WHERE owner=? ORDER BY id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, rows.Err()
}

// entry is a document that a batch works on.
type entry struct {
	exists, was, changed bool // now, before the batch, and by the batch
	size, terms          int
	body                 string
}

// entry returns a document. Its body is empty if there is none.
func (s *session) entry(id int64, key string) (*entry, error) {
	e := &entry{}
	err := s.tx.QueryRow("SELECT size,terms,body FROM azure_search_documents WHERE owner=? AND key=?", id, key).Scan(&e.size, &e.terms, &e.body)
	if errors.Is(err, sql.ErrNoRows) {
		return e, nil
	}
	e.exists, e.was = err == nil, err == nil
	return e, err
}

// one checks that a statement wrote exactly one row.
func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("a row of AI Search was not written")
	}
	return err
}
