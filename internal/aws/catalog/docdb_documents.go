package catalog

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// The databases of Amazon DocumentDB clusters and of their snapshots. owner is
// the docdbOwner of the catalog row, which no other resource ever gets. The
// triggers remove everything below a row with it, whichever operation deletes
// the row.
//
// key is the bsonKey of a document's _id, and in aws_docdb_keys that of the
// values which a unique index holds for a document, so SQLite itself refuses a
// second document with an equal value.
const docdbSchema = `CREATE TABLE IF NOT EXISTS aws_docdb_collections(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, db TEXT NOT NULL, name TEXT NOT NULL, UNIQUE(owner, db, name));
CREATE TABLE IF NOT EXISTS aws_docdb_indexes(
 id INTEGER PRIMARY KEY AUTOINCREMENT, collection INTEGER NOT NULL, name TEXT NOT NULL, spec BLOB NOT NULL, UNIQUE(collection, name));
CREATE TABLE IF NOT EXISTS aws_docdb_documents(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, collection INTEGER NOT NULL, key BLOB NOT NULL, size INTEGER NOT NULL, document BLOB NOT NULL,
 UNIQUE(collection, key));
CREATE INDEX IF NOT EXISTS aws_docdb_documents_size ON aws_docdb_documents(owner, size);
CREATE TABLE IF NOT EXISTS aws_docdb_keys(
 idx INTEGER NOT NULL, key BLOB NOT NULL, document INTEGER NOT NULL, PRIMARY KEY(idx, key)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_docdb_keys_document ON aws_docdb_keys(document);
CREATE TABLE IF NOT EXISTS aws_docdb_writes(
 owner INTEGER NOT NULL, session BLOB NOT NULL, number INTEGER NOT NULL, at_ms INTEGER NOT NULL, reply BLOB NOT NULL, PRIMARY KEY(owner, session));
CREATE TRIGGER IF NOT EXISTS aws_docdb_cluster_removed AFTER DELETE ON aws_catalog_resources WHEN OLD.service='rds' AND OLD.kind='dbCluster'
BEGIN DELETE FROM aws_docdb_collections WHERE owner=OLD.seq; DELETE FROM aws_docdb_writes WHERE owner=OLD.seq; END;
CREATE TRIGGER IF NOT EXISTS aws_docdb_snapshot_removed AFTER DELETE ON aws_catalog_resources WHEN OLD.service='rds' AND OLD.kind='dbClusterSnapshot'
BEGIN DELETE FROM aws_docdb_collections WHERE owner=-OLD.seq; END;
CREATE TRIGGER IF NOT EXISTS aws_docdb_collection_removed AFTER DELETE ON aws_docdb_collections
BEGIN DELETE FROM aws_docdb_indexes WHERE collection=OLD.id; DELETE FROM aws_docdb_documents WHERE collection=OLD.id; END;
CREATE TRIGGER IF NOT EXISTS aws_docdb_index_removed AFTER DELETE ON aws_docdb_indexes
BEGIN DELETE FROM aws_docdb_keys WHERE idx=OLD.id; END;
CREATE TRIGGER IF NOT EXISTS aws_docdb_document_removed AFTER DELETE ON aws_docdb_documents
BEGIN DELETE FROM aws_docdb_keys WHERE document=OLD.id; END;`

const (
	// Simulator limits.
	docdbClusterDocuments = 10_000
	docdbClusterBytes     = 16 << 20 // documents with the keys of their unique indexes
	docdbKeyHeld          = 64       // counts for each key beside its bytes; it bounds the rows that dropping an index deletes
	docdbStoredDocuments  = 40_000   // all clusters together, and all snapshots together
	docdbStoredBytes      = 64 << 20
	docdbCollections      = 200      // of a cluster
	docdbClusterIndexes   = 1000     // of a cluster, without those of _id
	docdbIndexBytes       = 4096     // the definition of one index
	docdbCursors          = 30       // of a cluster, the quota of a db.t3.medium instance
	docdbCursorBytes      = 32 << 20 // of all clusters, with docdbHeldEach for each document
	docdbHeldEach         = 64
	docdbCursorIdle       = 10 * time.Minute
	docdbRetries          = 100 // sessions of a cluster whose last write is remembered
	docdbRetryReply       = 64 << 10
	// docdbMaxWork bounds what a command reads, compares and keeps in memory. A
	// byte of a document that is read and a field that is looked at each count
	// as 1. The time that portClient gives a transaction can end it earlier.
	docdbMaxWork   = 64 << 20
	docdbReadWork  = 500  // for each document
	docdbEntryWork = 1000 // for each key that a unique index stores
	docdbPutWork   = 32   // for each element of a list that a command builds
	// docdbElementName is what the position of an element adds to an encoded array.
	docdbElementName = 8
	docdbWorkCheck   = 1 << 16

	// Quotas of Amazon DocumentDB.
	docdbIndexes     = 64 // of a collection
	docdbIndexFields = 32
	docdbIndexKey    = 2048

	docdbFirstBatch = 101 // documents, unless the client asks for another number
)

// docdbFields reads the fields of a command, or of a document in one. A field
// that nothing read is an option that the simulator does not have, and done
// refuses it: no option can be dropped in silence.
type docdbFields struct {
	of   string
	d    bsonD
	read []bool
	err  error
}

func (f *docdbFields) any(name string) any {
	if i := f.d.index(name); i >= 0 {
		f.read[i] = true
		return f.d[i].value
	}
	return nil
}

func (f *docdbFields) fail(name string) {
	if f.err == nil {
		f.err = docdbFail(docdbTypeMismatch, "The field '%s' of %s has the wrong type.", name, f.of)
	}
}

// docdbField returns a field, or the zero value when there is none.
func docdbField[T any](f *docdbFields, name string) T {
	value := f.any(name)
	typed, ok := value.(T)
	if !ok && value != nil {
		f.fail(name)
	}
	return typed
}

// docdbRequired is docdbField for a field that MongoDB requires, where null is
// as good as none. Its zero value would often mean everything: no filter, no
// limit, no pipeline.
func docdbRequired[T any](f *docdbFields, name string) T {
	value := docdbField[T](f, name)
	if f.err == nil && f.any(name) == nil {
		f.err = docdbFail(docdbMissing, "BSON field '%s.%s' is missing but a required field", f.of, name)
	}
	return value
}

func (f *docdbFields) document(name string) *docdbFields {
	return docdbFieldsOf(f.of+"."+name, docdbField[bsonD](f, name))
}

func docdbFieldsOf(of string, d bsonD) *docdbFields {
	return &docdbFields{of: of, d: d, read: make([]bool, len(d))}
}

// number returns a whole number that is not negative.
func (f *docdbFields) number(name string, missing int64) int64 {
	value := f.any(name)
	if value == nil {
		return missing
	}
	n, ok := bsonWhole(value)
	if !ok {
		f.fail(name)
	} else if n < 0 && f.err == nil {
		f.err = docdbFail(docdbBadValue, "The field '%s' of %s must not be negative.", name, f.of)
	}
	return n
}

func bsonWhole(v any) (int64, bool) {
	switch v.(type) {
	case int32, int64, float64:
		return bsonNumberOf(v).integer()
	}
	return 0, false
}

func (f *docdbFields) flag(name string) bool {
	switch v := f.any(name).(type) {
	case nil:
		return false
	case bool:
		return v
	default:
		n, ok := bsonWhole(v)
		if !ok {
			f.fail(name)
		}
		return n != 0
	}
}

func (f *docdbFields) done() error {
	if i := slices.Index(f.read, false); i >= 0 && f.err == nil {
		return docdbFail(docdbUnsupported, "Feature not supported: %s option '%.128s'", f.of, f.d[i].name)
	}
	return f.err
}

// docdbWork is what a command may still do. Every loop over documents, values
// or conditions calls spend, which also looks at the clock.
type docdbWork struct {
	left    int
	checked int // the value of left when the clock was read
	ended   func() bool
}

// spend reports whether the command may go on.
func (w *docdbWork) spend(n int) bool {
	if w.left -= n; w.left >= 0 && w.checked-w.left > docdbWorkCheck {
		if w.checked = w.left; w.ended() {
			w.left = -1
		}
	}
	return w.left >= 0
}

// weigh pays for every byte of a value that a command built, before anything
// copies or compares it. Such a value can hold one long string of a document
// thousands of times and so be far larger than the memory it takes.
func (w *docdbWork) weigh(v any) bool {
	switch v := v.(type) {
	case string:
		return w.spend(1 + len(v))
	case bsonBinary:
		return w.spend(1 + len(v.data))
	case bsonRegex:
		return w.spend(1 + len(v.pattern))
	case bsonD:
		return w.spend(1) && !slices.ContainsFunc(v, func(e bsonE) bool { return !w.spend(len(e.name)) || !w.weigh(e.value) })
	case []any:
		return w.spend(1) && !slices.ContainsFunc(v, func(item any) bool { return !w.weigh(item) })
	}
	return w.spend(1)
}

// docdbPut adds an element to a list that a command builds, unless the command
// has no work left to pay for the memory.
func docdbPut[T any](w *docdbWork, list []T, item T) []T {
	if !w.spend(docdbPutWork) {
		return list
	}
	return append(list, item)
}

var errDocDBWork = errors.New("too much work")

// docdbStore is the transaction of a command. The end of ctx, when the time of
// the command is over, also interrupts a statement that is running.
type docdbStore struct {
	tx  *sql.Tx
	ctx context.Context
}

func (s docdbStore) QueryRow(query string, args ...any) *sql.Row {
	return s.tx.QueryRowContext(s.ctx, query, args...)
}

func (s docdbStore) Query(query string, args ...any) (*sql.Rows, error) {
	return s.tx.QueryContext(s.ctx, query, args...)
}

func (s docdbStore) Exec(query string, args ...any) (sql.Result, error) {
	return s.tx.ExecContext(s.ctx, query, args...)
}

// docdbTx is one command in its transaction.
type docdbTx struct {
	*docdbSession
	docdbWork
	tx       docdbStore
	db       string
	retrying bool // the write has a transaction number
	usage    *docdbUsage
	after    func() // changes the cursors, once the transaction is committed
}

// docdbUsage is what this cluster holds, and all clusters together. It is read
// once and then kept in step with the writes.
type docdbUsage struct{ documents, bytes, allDocuments, allBytes int }

type docdbCommand struct {
	run    func(t *docdbTx, f *docdbFields) (bsonD, error)
	writes bool
}

var docdbCommands map[string]docdbCommand

func init() {
	docdbCommands = map[string]docdbCommand{
		"ping":            {run: docdbPing},
		"endSessions":     {run: docdbEndSessions},
		"listDatabases":   {run: docdbListDatabases},
		"listCollections": {run: docdbListCollections},
		"create":          {run: docdbCreate, writes: true},
		"drop":            {run: docdbDrop, writes: true},
		"dropDatabase":    {run: docdbDropDatabase, writes: true},
		"createIndexes":   {run: docdbCreateIndexes, writes: true},
		"listIndexes":     {run: docdbListIndexes},
		"dropIndexes":     {run: docdbDropIndexes, writes: true},
		"insert":          {run: docdbInsert, writes: true},
		"update":          {run: docdbUpdate, writes: true},
		"delete":          {run: docdbDelete, writes: true},
		"findAndModify":   {run: docdbFindAndModify, writes: true},
		"findandmodify":   {run: docdbFindAndModify, writes: true},
		"find":            {run: docdbFind},
		"aggregate":       {run: docdbAggregate},
		"count":           {run: docdbCount},
		"distinct":        {run: docdbDistinct},
		"getMore":         {run: docdbGetMore},
		"killCursors":     {run: docdbKillCursors},
	}
}

// run executes a command in one transaction: an error undoes all of it.
func (s *docdbSession) run(command docdbCommand, f *docdbFields) ([]byte, error) {
	t := &docdbTx{docdbSession: s, docdbWork: docdbWork{left: docdbMaxWork, checked: docdbMaxWork}, db: docdbField[string](f, "$db"), after: func() {}}
	session := f.document("lsid")
	id := docdbField[bsonBinary](session, "id")
	_ = f.any("comment")
	_ = f.any("$readPreference") // every read is from the primary
	transaction := f.any("txnNumber")
	number, numbered := bsonWhole(transaction)
	if transaction != nil && !numbered {
		f.fail("txnNumber")
	}
	limit := f.number("maxTimeMS", 0)
	if limit == 0 {
		limit = math.MaxInt32
	}
	until := time.Now().Add(time.Duration(min(limit, math.MaxInt32)) * time.Millisecond)
	if err := cmp.Or(f.err, session.done(), docdbConcerns(f, command.writes)); err != nil {
		return nil, err
	}
	if (numbered || f.d.index("lsid") >= 0) && len(id.data) != 16 {
		return nil, docdbFail(docdbBadValue, "The field 'lsid' needs an id that is a UUID.")
	}
	for _, option := range []string{"startTransaction", "autocommit"} {
		if f.any(option) != nil {
			return nil, docdbFail(docdbUnsupported, "Feature not supported: transactions")
		}
	}
	if t.retrying = numbered; numbered && (!command.writes || !s.release.retries) {
		return nil, docdbFail(docdbNoRetry, "Retryable writes are not supported")
	}
	if t.db == "" || len(t.db) > 63 || strings.ContainsAny(t.db, "/\\. \"$\x00") {
		return nil, docdbFail(docdbBadNamespace, "Invalid database name: '%.128s'", t.db)
	}
	if command.writes && (t.db == "admin" || t.db == "local" || t.db == "config") {
		return nil, docdbFail(docdbBadNamespace, "The simulator has no database '%s' to write to.", t.db)
	}
	var answer []byte
	perform := func() error {
		key := append([]byte(s.c.identity.Principal+"\x00"), id.data...)
		if numbered {
			var again bool
			var err error
			if answer, again, err = t.repeated(key, number); again || err != nil {
				return err
			}
		}
		reply, err := command.run(t, f)
		if err := cmp.Or(err, f.done()); err != nil {
			return err
		}
		// The reply has to be fit to send before anything is committed.
		if answer, err = bsonEncodeReply(append(reply, bsonE{"ok", 1.0})); err != nil {
			return err
		}
		if t.left < 0 {
			return errDocDBWork
		}
		if !s.c.holds(s.request + len(answer)) {
			return errDocDBHeld
		}
		if numbered {
			return t.remember(key, number, answer)
		}
		return nil
	}
	err := s.inCluster(func(tx *sql.Tx) error {
		if s.c.until.Before(until) {
			until = s.c.until
		}
		ctx, cancel := context.WithDeadline(s.c.ctx, until)
		defer cancel()
		t.tx, t.ended = docdbStore{tx, ctx}, func() bool { return ctx.Err() != nil }
		err := perform()
		if err != nil && ctx.Err() != nil {
			return errDocDBWork // whatever the statement that was interrupted says
		}
		return err
	})
	if errors.Is(err, errDocDBWork) {
		err = docdbFail(docdbTooMuch, "The simulator ended the command and changed nothing, because it reads or compares too much or takes too long. Select documents by _id, or send fewer operations at once.")
	}
	if err == nil {
		t.after()
	}
	return answer, err
}

// docdbConcerns accepts the concerns that a cluster with one copy keeps: a
// write is on disk before its reply, whatever j says, and nothing waits for
// other copies as long as wtimeout. A write has no read concern.
func docdbConcerns(f *docdbFields, writes bool) error {
	if !writes {
		read := f.document("readConcern")
		if level := docdbField[string](read, "level"); !slices.Contains([]string{"", "local", "available", "majority"}, level) {
			return docdbFail(docdbUnsupported, "Feature not supported: read concern '%.64s'", level)
		}
		return cmp.Or(f.err, read.done())
	}
	write := f.document("writeConcern")
	w := write.any("w")
	_, _ = write.flag("j"), write.number("wtimeout", 0)
	if n, whole := bsonWhole(w); w != nil && w != "majority" && (!whole || n < 0 || n > 1) {
		return docdbFail(docdbBadConcern, "The 'writeConcern' can be 0, 1 or \"majority\": the simulator keeps one copy.")
	}
	return cmp.Or(f.err, write.done())
}

// repeated returns the reply of a write that a driver sends for the second time.
func (t *docdbTx) repeated(session []byte, number int64) ([]byte, bool, error) {
	var last, at int64
	var reply []byte
	err := t.tx.QueryRow("SELECT number,at_ms,reply FROM aws_docdb_writes WHERE owner=? AND session=?", t.cluster.Seq, session).Scan(&last, &at, &reply)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case number > last || t.c.e.cfg.Now().UnixMilli()-at > time.Hour.Milliseconds():
		return nil, false, nil
	case number < last:
		return nil, false, docdbFail(docdbOldTransaction, "A newer write of the session was already executed.")
	case len(reply) == 0:
		return nil, false, docdbFail(docdbForgotten, "The write was already executed, but its reply is larger than the %d bytes that the simulator remembers.", docdbRetryReply)
	}
	return reply, true, nil
}

func (t *docdbTx) remember(session []byte, number int64, answer []byte) error {
	if len(answer) > docdbRetryReply {
		answer = []byte{}
	}
	now := t.c.e.cfg.Now().UnixMilli()
	if _, err := t.tx.Exec("INSERT INTO aws_docdb_writes(owner,session,number,at_ms,reply) VALUES(?,?,?,?,?) ON CONFLICT(owner,session) DO UPDATE SET number=excluded.number, at_ms=excluded.at_ms, reply=excluded.reply",
		t.cluster.Seq, session, number, now, answer); err != nil {
		return err
	}
	_, err := t.tx.Exec("DELETE FROM aws_docdb_writes WHERE owner=?1 AND session<>?4 AND session NOT IN (SELECT session FROM aws_docdb_writes WHERE owner=?1 AND at_ms>=?2 ORDER BY at_ms DESC LIMIT ?3)",
		t.cluster.Seq, now-time.Hour.Milliseconds(), docdbRetries, session)
	return err
}

type docdbCollection struct {
	id      int64
	ns      string
	indexes []docdbIndex // without the one of _id
}

type docdbIndex struct {
	id             int64
	name           string
	keys           bsonD
	paths          [][]string
	unique, sparse bool
	spec           bsonD
}

// collection reads the collection that a command names. It is nil when there
// is none and the command does not create it.
func (t *docdbTx) collection(name string, create bool) (*docdbCollection, error) {
	ns := t.db + "." + name
	if name == "" || len(ns) > 255 || strings.ContainsAny(name, "$\x00") || strings.HasPrefix(name, "system.") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return nil, docdbFail(docdbBadNamespace, "Invalid namespace specified '%.300s'", ns)
	}
	c := &docdbCollection{ns: ns}
	err := t.tx.QueryRow("SELECT id FROM aws_docdb_collections WHERE owner=? AND db=? AND name=?", t.cluster.Seq, t.db, name).Scan(&c.id)
	if errors.Is(err, sql.ErrNoRows) {
		if !create {
			return nil, nil
		}
		var held int
		if err := t.tx.QueryRow("SELECT count(*) FROM aws_docdb_collections WHERE owner=?", t.cluster.Seq).Scan(&held); err != nil {
			return nil, err
		}
		if held >= docdbCollections {
			return nil, docdbFail(docdbFull, "The simulator holds at most %d collections in a cluster.", docdbCollections)
		}
		var other string
		err := t.tx.QueryRow("SELECT db FROM aws_docdb_collections WHERE owner=? AND db=? COLLATE NOCASE AND db<>? LIMIT 1", t.cluster.Seq, t.db, t.db).Scan(&other)
		if err == nil {
			return nil, docdbFail(docdbDatabaseCase, "db already exists with different case already have: [%s] trying to create [%s]", other, t.db)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return c, t.tx.QueryRow("INSERT INTO aws_docdb_collections(owner,db,name) VALUES(?,?,?) RETURNING id", t.cluster.Seq, t.db, name).Scan(&c.id)
	}
	if err != nil {
		return nil, err
	}
	rows, err := t.tx.Query("SELECT id,spec FROM aws_docdb_indexes WHERE collection=? ORDER BY id", c.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		spec, err := bsonDecode(data)
		if err != nil {
			return nil, err
		}
		c.indexes = append(c.indexes, docdbIndexOf(id, spec))
	}
	return c, rows.Err()
}

func docdbIndexOf(id int64, spec bsonD) docdbIndex {
	index := docdbIndex{id: id, spec: spec, unique: spec.get("unique") == true, sparse: spec.get("sparse") == true}
	index.name, _ = spec.get("name").(string)
	index.keys, _ = spec.get("key").(bsonD)
	for _, key := range index.keys {
		index.paths = append(index.paths, strings.Split(key.name, "."))
	}
	return index
}

type docdbRow struct {
	id  int64
	raw []byte
	d   bsonD
}

var errDocDBStop = errors.New("enough documents")

// scan calls each for the documents that match, in the order in which they
// were stored. each ends the scan with errDocDBStop.
func (t *docdbTx) scan(c *docdbCollection, query *docdbQuery, each func(docdbRow) error) error {
	if c == nil {
		return nil
	}
	where, args := "", []any{c.id}
	if query.ids != nil {
		where = " AND key IN (" + strings.TrimSuffix(strings.Repeat("?,", len(query.ids)), ",") + ")"
		for _, key := range query.ids {
			args = append(args, key)
		}
	}
	rows, err := t.tx.Query("SELECT id,document FROM aws_docdb_documents WHERE collection=?"+where+" ORDER BY id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r docdbRow
		if err := rows.Scan(&r.id, &r.raw); err != nil {
			return err
		}
		t.spend(docdbReadWork + len(r.raw))
		if r.d, err = bsonDecode(r.raw); err != nil {
			return err
		}
		matched := query.match(&t.docdbWork, r.d)
		if t.left < 0 {
			return errDocDBWork
		}
		if matched {
			if err := each(r); errors.Is(err, errDocDBStop) {
				return nil
			} else if err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

var errDocDBImmutable = docdbFail(docdbImmutable, "Performing an update on the path '_id' would modify the immutable field '_id'")

var errDocDBFull = docdbFail(docdbFull, "The simulator holds at most %d documents and %d MB in a cluster, and %d and %d MB in all.", docdbClusterDocuments, docdbClusterBytes>>20, docdbStoredDocuments, docdbStoredBytes>>20)

// room counts a change of the stored documents and refuses it when a limit
// does not allow it.
func (t *docdbTx) room(documents, bytes int) error {
	if t.usage == nil {
		u := &docdbUsage{}
		if err := t.tx.QueryRow("SELECT coalesce(sum(owner=?1),0), coalesce(sum(CASE WHEN owner=?1 THEN size END),0), count(*), coalesce(sum(size),0) FROM aws_docdb_documents WHERE owner>0", t.cluster.Seq).Scan(
			&u.documents, &u.bytes, &u.allDocuments, &u.allBytes); err != nil {
			return err
		}
		t.usage = u
	}
	u := *t.usage
	u.documents, u.bytes, u.allDocuments, u.allBytes = u.documents+documents, u.bytes+bytes, u.allDocuments+documents, u.allBytes+bytes
	if documents > 0 && (u.documents > docdbClusterDocuments || u.allDocuments > docdbStoredDocuments) || bytes > 0 && (u.bytes > docdbClusterBytes || u.allBytes > docdbStoredBytes) {
		return errDocDBFull
	}
	*t.usage = u
	return nil
}

// docdbOwner is the owner of the databases of a cluster or snapshot. That of a
// snapshot is negative, so no command of a client reaches its documents and
// they do not count for the limits of clusters.
func docdbOwner(r row) int64 {
	if r.Kind == "dbClusterSnapshot" {
		return -r.Seq
	}
	return r.Seq
}

// docdbCopies give the owner ?1 what ?2 has. A collection is found by its name,
// an index by its name in the collection and a document by its _id. The replies
// to retried writes stay with the cluster that a client sent them to.
var docdbCopies = []string{
	"INSERT INTO aws_docdb_collections(owner,db,name) SELECT ?1,db,name FROM aws_docdb_collections WHERE owner=?2 ORDER BY id",
	`INSERT INTO aws_docdb_indexes(collection,name,spec) SELECT n.id,i.name,i.spec FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_indexes i ON i.collection=o.id WHERE o.owner=?2 ORDER BY i.id`,
	`INSERT INTO aws_docdb_documents(owner,collection,key,size,document) SELECT ?1,n.id,d.key,d.size,d.document FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_documents d ON d.collection=o.id WHERE o.owner=?2 ORDER BY d.id`,
	`INSERT INTO aws_docdb_keys(idx,key,document) SELECT ni.id,k.key,nd.id FROM aws_docdb_collections o
 JOIN aws_docdb_collections n ON n.owner=?1 AND n.db=o.db AND n.name=o.name JOIN aws_docdb_indexes i ON i.collection=o.id
 JOIN aws_docdb_indexes ni ON ni.collection=n.id AND ni.name=i.name JOIN aws_docdb_keys k ON k.idx=i.id
 JOIN aws_docdb_documents d ON d.id=k.document JOIN aws_docdb_documents nd ON nd.collection=n.id AND nd.key=d.key WHERE o.owner=?2`,
}

// docdbCopy gives a new cluster or snapshot the databases of another, in the
// transaction that stores its row. The limits of one cluster also bound how
// long that takes, and a copy over the limit of all is refused before it starts.
func docdbCopy(tx *sql.Tx, to, from row) error {
	var documents, bytes int64
	if err := tx.QueryRow(`SELECT sum(documents), sum(bytes) FROM (
 SELECT count(*) AS documents, coalesce(sum(size),0) AS bytes FROM aws_docdb_documents WHERE (owner<0)=(?1<0)
 UNION ALL SELECT count(*), coalesce(sum(size),0) FROM aws_docdb_documents WHERE owner=?2)`, docdbOwner(to), docdbOwner(from)).Scan(&documents, &bytes); err != nil {
		return err
	}
	if documents > docdbStoredDocuments || bytes > docdbStoredBytes {
		code, all := "StorageQuotaExceededFault", "docdb clusters"
		if docdbOwner(to) < 0 {
			code, all = "SnapshotQuotaExceededFault", "snapshots of docdb clusters"
		}
		return &fault{kind: "limit", code: code, message: fmt.Sprintf("The simulator keeps at most %d documents and %d MB in all %s.", docdbStoredDocuments, docdbStoredBytes>>20, all)}
	}
	for _, statement := range docdbCopies {
		if _, err := tx.Exec(statement, docdbOwner(to), docdbOwner(from)); err != nil {
			return err
		}
	}
	return nil
}

func docdbStorable(d bsonD) error {
	for _, e := range d {
		if strings.HasPrefix(e.name, "$") {
			return docdbFail(docdbDollarName, "The dollar ($) prefixed field '%.128s' is not valid for storage.", e.name)
		}
		if err := docdbStorableValue(e.value); err != nil {
			return err
		}
	}
	return nil
}

func docdbStorableValue(v any) error {
	switch v := v.(type) {
	case bsonD:
		return docdbStorable(v)
	case []any:
		for _, item := range v {
			if err := docdbStorableValue(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// put stores a document: a new one, or in place of old. It returns the document
// with _id as the first field.
func (t *docdbTx) put(c *docdbCollection, old *docdbRow, d bsonD) (bsonD, error) {
	if err := docdbStorable(d); err != nil {
		return nil, err
	}
	switch at := d.index("_id"); {
	case at < 0:
		var id bsonID
		binary.BigEndian.PutUint32(id[:], uint32(t.c.e.cfg.Now().Unix()))
		_, _ = rand.Read(id[4:])
		d = append(bsonD{{"_id", id}}, d...)
	case at > 0:
		d = slices.Concat(bsonD{d[at]}, d[:at], d[at+1:])
	}
	if d[1:].index("_id") >= 0 {
		return nil, docdbFail(docdbBadValue, "can't have multiple _id fields in one document")
	}
	switch d[0].value.(type) {
	case []any, bsonRegex:
		return nil, docdbFail(docdbBadID, "The '_id' of a document must not be an array or a regular expression.")
	}
	raw, err := bsonEncode(d, docdbMaxDocument)
	if err != nil {
		return nil, err
	}
	if !t.spend(len(raw)) {
		return nil, errDocDBWork
	}
	key := bsonKey(nil, d[0].value)
	if len(key) > docdbIndexKey {
		return nil, docdbLongKeyIn(c, "_id_")
	}
	size, held := len(raw), 0
	var entries []docdbEntry
	for i := range c.indexes {
		found, err := t.entries(c, &c.indexes[i], d)
		if err != nil {
			return nil, err
		}
		for _, entry := range found {
			size += len(entry.key) + docdbKeyHeld
		}
		if size > docdbClusterBytes {
			return nil, errDocDBFull
		}
		entries = append(entries, found...)
	}
	var id int64
	if old == nil {
		if err := t.room(1, size); err != nil {
			return nil, err
		}
		err = t.tx.QueryRow("INSERT INTO aws_docdb_documents(owner,collection,key,size,document) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id", t.cluster.Seq, c.id, key, size, raw).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, docdbDuplicateIn(c, "_id_", bsonD{{"_id", int32(1)}}, []any{d[0].value})
		}
	} else {
		id = old.id
		if err := t.tx.QueryRow("SELECT size FROM aws_docdb_documents WHERE id=?", id).Scan(&held); err != nil {
			return nil, err
		}
		if err := t.room(0, size-held); err != nil {
			return nil, err
		}
		if _, err = t.tx.Exec("UPDATE aws_docdb_documents SET size=?, document=? WHERE id=?", size, raw, id); err == nil {
			_, err = t.tx.Exec("DELETE FROM aws_docdb_keys WHERE document=?", id)
		}
	}
	if err != nil {
		return nil, err
	}
	return d, t.hold(c, id, entries)
}

// docdbEntry is one key of a unique index.
type docdbEntry struct {
	index *docdbIndex
	key   []byte
	tuple []any
}

func (t *docdbTx) hold(c *docdbCollection, id int64, entries []docdbEntry) error {
	for _, entry := range entries {
		stored, err := t.tx.Exec("INSERT INTO aws_docdb_keys(idx,key,document) VALUES(?,?,?) ON CONFLICT DO NOTHING", entry.index.id, entry.key, id)
		if err != nil {
			return err
		}
		if n, err := stored.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, docdbDuplicateIn(c, entry.index.name, entry.index.keys, entry.tuple))
		}
	}
	return nil
}

// entries returns the keys that a unique index holds for a document, and
// checks what every index asks of a document.
func (t *docdbTx) entries(c *docdbCollection, index *docdbIndex, d bsonD) ([]docdbEntry, error) {
	tuples, err := docdbTuples(&t.docdbWork, d, index.paths)
	if err != nil {
		return nil, err
	}
	if index.unique && !t.spend(docdbEntryWork*len(tuples)) {
		return nil, errDocDBWork
	}
	keys, size := map[string]docdbEntry{}, 0 // an array can hold a value twice
	for _, tuple := range tuples {
		if index.sparse && !slices.ContainsFunc(tuple, func(v any) bool { return v != bsonNone{} }) {
			continue
		}
		var key []byte
		for i, v := range tuple {
			if v == (bsonNone{}) {
				v = nil // an index takes a missing field for null
			}
			key = bsonKey(key, v)
			if tuple[i] = v; v == (bsonEmpty{}) {
				tuple[i] = nil // MongoDB shows Undefined, which DocumentDB does not have
			}
		}
		if len(key) > docdbIndexKey {
			return nil, docdbLongKeyIn(c, index.name)
		}
		if size += len(key) + docdbKeyHeld; size > docdbClusterBytes {
			return nil, errDocDBFull
		}
		keys[string(key)] = docdbEntry{index, key, tuple}
	}
	if !index.unique {
		return nil, nil
	}
	return slices.Collect(maps.Values(keys)), nil
}

func docdbLongKeyIn(c *docdbCollection, index string) error {
	return docdbFail(docdbLongKey, "A key of the index '%s' of %s is longer than %d bytes.", index, c.ns, docdbIndexKey)
}

func docdbDuplicateIn(c *docdbCollection, index string, keys bsonD, tuple []any) error {
	value := bsonD{}
	for i, key := range keys {
		value = append(value, bsonE{key.name, tuple[i]})
	}
	return &docdbError{code: docdbDuplicate, message: fmt.Sprintf("E11000 duplicate key error collection: %s index: %s", c.ns, index),
		more: bsonD{{"keyPattern", keys}, {"keyValue", value}}}
}

func (t *docdbTx) remove(r docdbRow) error {
	var size int
	err := t.tx.QueryRow("DELETE FROM aws_docdb_documents WHERE id=? RETURNING size", r.id).Scan(&size)
	if err == nil && t.usage != nil {
		err = t.room(-1, -size)
	}
	return err
}

// statement runs one write of a command. A refusal undoes the write alone.
func (t *docdbTx) statement(write func() error) error {
	if _, err := t.tx.Exec("SAVEPOINT docdb"); err != nil {
		return err
	}
	var before docdbUsage
	if t.usage != nil {
		before = *t.usage
	}
	held := t.usage
	err := write()
	var refusal *docdbError
	if errors.As(err, &refusal) {
		if t.usage = held; held != nil {
			*held = before
		}
		if _, undo := t.tx.Exec("ROLLBACK TO docdb; RELEASE docdb"); undo != nil {
			return undo // which undoes the command
		}
		return refusal
	}
	if err == nil {
		_, err = t.tx.Exec("RELEASE docdb")
	}
	return err
}

// batch runs the writes of a command, by default until the first refusal.
func (t *docdbTx) batch(f *docdbFields, name string, write func(i int, item bsonD) error) (failed []any, err error) {
	items := docdbRequired[[]any](f, name)
	ordered := f.any("ordered") == nil || f.flag("ordered")
	if err := f.done(); err != nil {
		return nil, err
	}
	if len(items) == 0 || len(items) > docdbMaxBatch {
		return nil, docdbFail(docdbBadBatch, "Write batch sizes must be between 1 and %d. Got %d operations.", docdbMaxBatch, len(items))
	}
	for i, item := range items {
		if !t.spend(docdbReadWork) {
			return nil, errDocDBWork
		}
		err := t.statement(func() error {
			d, ok := item.(bsonD)
			if !ok {
				return docdbFail(docdbTypeMismatch, "An element of '%s' is not a document.", name)
			}
			return write(i, d)
		})
		var refusal *docdbError
		if errors.As(err, &refusal) {
			failed = append(failed, append(bsonD{{"index", int32(i)}, {"code", refusal.code}, {"errmsg", refusal.message}}, refusal.more...))
			if ordered {
				break
			}
		} else if err != nil {
			return nil, err
		}
	}
	return failed, nil
}

func docdbBatchReply(reply bsonD, failed []any) bsonD {
	if len(failed) > 0 {
		reply = append(reply, bsonE{"writeErrors", failed})
	}
	return reply
}

func docdbInsert(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), true)
	if err != nil {
		return nil, err
	}
	n := int32(0)
	failed, err := t.batch(f, "documents", func(_ int, d bsonD) error {
		_, err := t.put(c, nil, d)
		if err == nil {
			n++
		}
		return err
	})
	return docdbBatchReply(bsonD{{"n", n}}, failed), err
}

func docdbDelete(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	n := int32(0)
	failed, err := t.batch(f, "deletes", func(_ int, item bsonD) error {
		options := docdbFieldsOf("delete", item)
		filter, _ := docdbRequired[bsonD](options, "q"), docdbRequired[any](options, "limit")
		limit := options.number("limit", 0)
		if err := options.done(); err != nil {
			return err
		}
		if limit > 1 {
			return docdbFail(docdbBadValue, "The limit field in delete objects must be 0 or 1. Got %d", limit)
		}
		if t.retrying && limit != 1 {
			return docdbFail(docdbNoRetry, "Retryable writes are not supported for deletes of many documents")
		}
		query, err := docdbQueryOf(&t.docdbWork, filter)
		if err != nil {
			return err
		}
		found, err := t.matching(c, query, nil, int(limit))
		for _, r := range found {
			if err := t.remove(r); err != nil {
				return err
			}
		}
		n += int32(len(found))
		return err
	})
	return docdbBatchReply(bsonD{{"n", n}}, failed), err
}

// matching reads the documents of a write before it changes any.
func (t *docdbTx) matching(c *docdbCollection, query *docdbQuery, sort *docdbSort, limit int) ([]docdbRow, error) {
	if sort != nil {
		return t.sorted(c, query, sort, 0, limit)
	}
	var found []docdbRow
	err := t.scan(c, query, func(r docdbRow) error {
		if found = append(found, r); len(found) == limit {
			return errDocDBStop
		}
		return nil
	})
	return found, err
}

// sorted returns the documents from skip on, at most limit unless it is 0.
func (t *docdbTx) sorted(c *docdbCollection, query *docdbQuery, sort *docdbSort, skip, limit int) ([]docdbRow, error) {
	var found []docdbSorted[docdbRow]
	err := t.scan(c, query, func(r docdbRow) error {
		key, err := sort.key(&t.docdbWork, r.d)
		r.d = nil
		found = append(found, docdbSorted[docdbRow]{key: key, value: r})
		return err
	})
	if err != nil {
		return nil, err
	}
	rows, err := docdbInOrder(&t.docdbWork, sort, found)
	rows = rows[min(skip, len(rows)):]
	if limit > 0 {
		rows = rows[:min(limit, len(rows))]
	}
	for i := range rows {
		if !t.spend(len(rows[i].raw)) {
			return nil, errDocDBWork
		}
		if rows[i].d, err = bsonDecode(rows[i].raw); err != nil {
			return nil, err
		}
	}
	return rows, err
}

// change applies an update to the documents it selects, or inserts one when it
// may and there is none. before and after are of the last document.
func (t *docdbTx) change(name string, filter bsonD, update *docdbUpdateSpec, sort *docdbSort, many, upsert bool) (matched, modified int32, before, after, inserted bsonD, err error) {
	c, err := t.collection(name, upsert)
	if err != nil {
		return
	}
	query, err := docdbQueryOf(&t.docdbWork, filter)
	if err != nil {
		return
	}
	limit := 1
	if many {
		limit = 0
	}
	found, err := t.matching(c, query, sort, limit)
	if err != nil {
		return
	}
	for _, r := range found {
		if !t.spend(len(r.raw)) {
			err = errDocDBWork
			return
		}
		before, _ = bsonDecode(r.raw) // apply changes the document in place
		if after, err = update.apply(&t.docdbWork, r.d, false); err != nil {
			return
		}
		if bsonCompare(after.get("_id"), before.get("_id")) != 0 {
			err = errDocDBImmutable
			return
		}
		var raw []byte
		if raw, err = bsonEncode(after, docdbMaxDocument); err != nil {
			return
		}
		if string(raw) != string(r.raw) {
			if after, err = t.put(c, &r, after); err != nil {
				return
			}
			modified++
		}
	}
	if matched = int32(len(found)); matched > 0 || !upsert {
		return
	}
	seed := bsonD{}
	if err = docdbSeed(&t.docdbWork, &seed, filter, update.replaces); err != nil {
		return
	}
	named, id := seed.index("_id") >= 0, bsonKey(nil, seed.get("_id")) // apply changes the document in place
	if after, err = update.apply(&t.docdbWork, seed, true); err != nil {
		return
	}
	if named && !bytes.Equal(id, bsonKey(nil, after.get("_id"))) {
		err = errDocDBImmutable
		return
	}
	after, err = t.put(c, nil, after)
	inserted = after
	return
}

func docdbUpdate(t *docdbTx, f *docdbFields) (bsonD, error) {
	name := docdbField[string](f, f.of)
	n, modified, upserted := int32(0), int32(0), []any{}
	failed, err := t.batch(f, "updates", func(i int, item bsonD) error {
		options := docdbFieldsOf("update", item)
		filter, change := docdbRequired[bsonD](options, "q"), docdbRequired[any](options, "u")
		many, upsert := options.flag("multi"), options.flag("upsert")
		if err := options.done(); err != nil {
			return err
		}
		update, err := docdbUpdateOf(&t.docdbWork, change)
		if err != nil {
			return err
		}
		if many && update.replaces {
			return docdbFail(9, "multi update is not supported for replacement-style update")
		}
		if t.retrying && many {
			return docdbFail(docdbNoRetry, "Retryable writes are not supported for updates of many documents")
		}
		found, changed, _, _, inserted, err := t.change(name, filter, update, nil, many, upsert)
		if err != nil {
			return err
		}
		if n, modified = n+found, modified+changed; inserted != nil {
			n++
			upserted = append(upserted, bsonD{{"index", int32(i)}, {"_id", inserted.get("_id")}})
		}
		return nil
	})
	reply := bsonD{{"n", n}, {"nModified", modified}}
	if len(upserted) > 0 {
		reply = append(reply, bsonE{"upserted", upserted})
	}
	return docdbBatchReply(reply, failed), err
}

func docdbFindAndModify(t *docdbTx, f *docdbFields) (bsonD, error) {
	name, filter := docdbField[string](f, f.of), docdbField[bsonD](f, "query")
	change, remove, after, upsert := f.any("update"), f.flag("remove"), f.flag("new"), f.flag("upsert")
	sort, err := docdbSortOf(docdbField[bsonD](f, "sort"))
	if err != nil {
		return nil, err
	}
	shown, err := docdbProjectionOf(&t.docdbWork, docdbField[bsonD](f, "fields"), false)
	if err := cmp.Or(f.done(), err); err != nil {
		return nil, err
	}
	if remove == (change != nil) || remove && (after || upsert) {
		return nil, docdbFail(docdbBadValue, "findAndModify needs either an update or remove, and remove has neither new nor upsert.")
	}
	last := bsonD{{"n", int32(0)}}
	var value bsonD
	if remove {
		c, err := t.collection(name, false)
		if err != nil {
			return nil, err
		}
		query, err := docdbQueryOf(&t.docdbWork, filter)
		if err != nil {
			return nil, err
		}
		found, err := t.matching(c, query, sort, 1)
		if err != nil {
			return nil, err
		}
		for _, r := range found {
			value, last = r.d, bsonD{{"n", int32(1)}}
			if err := t.remove(r); err != nil {
				return nil, err
			}
		}
	} else {
		update, err := docdbUpdateOf(&t.docdbWork, change)
		if err != nil {
			return nil, err
		}
		matched, _, before, changed, inserted, err := t.change(name, filter, update, sort, false, upsert)
		if err != nil {
			return nil, err
		}
		if value = before; after {
			value = changed
		}
		last = bsonD{{"n", matched}, {"updatedExisting", matched > 0}}
		if inserted != nil {
			last = bsonD{{"n", int32(1)}, {"updatedExisting", false}, {"upserted", inserted.get("_id")}}
		}
	}
	reply := bsonD{{"lastErrorObject", last}, {"value", nil}}
	if value != nil {
		reply[1].value = shown.apply(&t.docdbWork, value)
	}
	return reply, nil
}

func docdbPing(_ *docdbTx, f *docdbFields) (bsonD, error) {
	_ = f.any(f.of)
	return bsonD{}, nil
}

// docdbEndSessions has nothing to end: a session only marks the last write of
// a driver, which is forgotten after an hour.
func docdbEndSessions(_ *docdbTx, f *docdbFields) (bsonD, error) {
	_ = docdbField[[]any](f, f.of)
	return bsonD{}, nil
}

func docdbListDatabases(t *docdbTx, f *docdbFields) (bsonD, error) {
	_, names := f.any(f.of), f.flag("nameOnly")
	query, err := docdbQueryOf(&t.docdbWork, docdbField[bsonD](f, "filter"))
	if err != nil {
		return nil, err
	}
	if t.db != "admin" {
		return nil, docdbFail(docdbUnauthorized, "listDatabases may only be run against the admin database.")
	}
	rows, err := t.tx.Query("SELECT c.db, coalesce(sum(d.size),0) FROM aws_docdb_collections c LEFT JOIN aws_docdb_documents d ON d.collection=c.id WHERE c.owner=? GROUP BY c.db ORDER BY c.db", t.cluster.Seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	listed, total := []any{}, int64(0)
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return nil, err
		}
		database := bsonD{{"name", name}, {"sizeOnDisk", size}, {"empty", size == 0}}
		if !query.match(&t.docdbWork, database) {
			continue
		}
		if total += size; names {
			database = database[:1]
		}
		listed = append(listed, database)
	}
	reply := bsonD{{"databases", listed}}
	if !names {
		reply = append(reply, bsonE{"totalSize", total})
	}
	return reply, rows.Err()
}

const docdbIndexVersion = 3 // the one that every index is listed with

func docdbIDIndex() bsonD {
	return bsonD{{"v", int32(docdbIndexVersion)}, {"key", bsonD{{"_id", int32(1)}}}, {"name", "_id_"}}
}

func docdbListCollections(t *docdbTx, f *docdbFields) (bsonD, error) {
	_, names, size := f.any(f.of), f.flag("nameOnly"), f.document("cursor")
	batch := size.number("batchSize", docdbCollections)
	query, err := docdbQueryOf(&t.docdbWork, docdbField[bsonD](f, "filter"))
	if err := cmp.Or(err, size.done()); err != nil {
		return nil, err
	}
	rows, err := t.tx.Query("SELECT name FROM aws_docdb_collections WHERE owner=? AND db=? ORDER BY name", t.cluster.Seq, t.db)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var listed []bsonRaw
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		collection := bsonD{{"name", name}, {"type", "collection"}, {"options", bsonD{}}, {"info", bsonD{{"readOnly", false}}}, {"idIndex", docdbIDIndex()}}
		if !query.match(&t.docdbWork, collection) {
			continue
		}
		if names {
			collection = collection[:2]
		}
		raw, err := bsonEncode(collection, docdbMaxDocument)
		if err != nil {
			return nil, err
		}
		listed = append(listed, raw)
	}
	if err := cmp.Or(rows.Err(), f.done()); err != nil {
		return nil, err
	}
	return t.cursor(t.db+".$cmd.listCollections", listed, batch, false)
}

func docdbCreate(t *docdbTx, f *docdbFields) (bsonD, error) {
	name := docdbField[string](f, f.of)
	c, err := t.collection(name, false)
	if err != nil {
		return nil, err
	}
	if c != nil {
		return nil, docdbFail(docdbExists, "Collection %s already exists.", c.ns)
	}
	_, err = t.collection(name, true)
	return bsonD{}, err
}

func docdbDrop(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, docdbFail(docdbNoNamespace, "ns not found")
	}
	t.after = func() { t.c.e.docdb.dropped(t.cluster.Seq, c.ns, "") }
	_, err = t.tx.Exec("DELETE FROM aws_docdb_collections WHERE id=?", c.id)
	return bsonD{{"nIndexesWas", int32(len(c.indexes) + 1)}, {"ns", c.ns}}, err
}

func docdbDropDatabase(t *docdbTx, f *docdbFields) (bsonD, error) {
	_ = f.any(f.of)
	t.after = func() { t.c.e.docdb.dropped(t.cluster.Seq, "", t.db+".") }
	_, err := t.tx.Exec("DELETE FROM aws_docdb_collections WHERE owner=? AND db=?", t.cluster.Seq, t.db)
	return bsonD{{"dropped", t.db}}, err
}

// docdbIndexSpec checks what createIndexes is asked for. An index other than a
// unique one changes no result here; what it asks of documents is still checked.
func docdbIndexSpec(item any) (bsonD, error) {
	d, _ := item.(bsonD)
	f := docdbFieldsOf("index", d)
	keys, name := docdbField[bsonD](f, "key"), docdbField[string](f, "name")
	unique, sparse, version := f.flag("unique"), f.flag("sparse"), f.number("v", docdbIndexVersion)
	_ = f.flag("background") // every index is built at once
	if err := f.done(); err != nil {
		return nil, err
	}
	if version < 1 || version > docdbIndexVersion {
		return nil, docdbFail(docdbBadIndex, "The simulator takes the index versions 1 to %d, which all make the same index.", docdbIndexVersion)
	}
	if len(keys) == 0 || len(keys) > docdbIndexFields || name == "" || len(name) > 255 {
		return nil, docdbFail(docdbBadIndex, "An index needs a name of 1 to 255 characters and 1 to %d fields.", docdbIndexFields)
	}
	for i, key := range keys {
		if direction, ok := bsonWhole(key.value); !ok || direction != 1 && direction != -1 {
			return nil, docdbFail(docdbBadIndex, "The simulator has indexes with the values 1 and -1 only; '%.128s' has another.", key.name)
		}
		if keys.index(key.name) != i || slices.ContainsFunc(strings.Split(key.name, "."), func(part string) bool { return part == "" || part[0] == '$' }) {
			return nil, docdbFail(docdbBadIndex, "'%.128s' is not a field that an index can have.", key.name)
		}
	}
	spec := bsonD{{"v", int32(docdbIndexVersion)}, {"key", keys}, {"name", name}}
	if unique {
		spec = append(spec, bsonE{"unique", true})
	}
	if sparse {
		spec = append(spec, bsonE{"sparse", true})
	}
	return spec, nil
}

func docdbCreateIndexes(t *docdbTx, f *docdbFields) (bsonD, error) {
	name, items := docdbField[string](f, f.of), docdbRequired[[]any](f, "indexes")
	if err := f.done(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, docdbFail(docdbBadValue, "Must specify at least one index to create")
	}
	c, err := t.collection(name, false)
	if err != nil {
		return nil, err
	}
	created := c == nil
	if created {
		if c, err = t.collection(name, true); err != nil {
			return nil, err
		}
	}
	var held int
	if err := t.tx.QueryRow("SELECT count(*) FROM aws_docdb_indexes WHERE collection IN (SELECT id FROM aws_docdb_collections WHERE owner=?)", t.cluster.Seq).Scan(&held); err != nil {
		return nil, err
	}
	before := int32(len(c.indexes) + 1)
	for _, item := range items {
		if !t.spend(docdbReadWork) {
			return nil, errDocDBWork
		}
		spec, err := docdbIndexSpec(item)
		if err != nil {
			return nil, err
		}
		index := docdbIndexOf(0, spec)
		if len(index.keys) == 1 && index.keys[0].name == "_id" {
			for _, e := range item.(bsonD) {
				if e.name != "key" && e.name != "name" && e.name != "v" {
					return nil, docdbFail(docdbBadIndexOption, "The field '%s' is not valid for an _id index specification.", e.name)
				}
			}
			if bsonCompare(index.keys[0].value, int32(1)) != 0 {
				return nil, docdbFail(docdbBadValue, "The field 'key' for an _id index must be {_id: 1}")
			}
			continue // every collection has it
		}
		switch index.name {
		case "_id_":
			return nil, docdbFail(docdbBadValue, "The index name '_id_' is reserved for the _id index, which must have key pattern {_id: 1}")
		case "*": // dropIndexes takes it for all of them
			return nil, docdbFail(docdbBadValue, "The index name '*' is not valid.")
		}
		same := false
		for _, held := range c.indexes {
			switch equal := bsonCompare(held.keys, index.keys) == 0; {
			case equal && held.name == index.name && held.unique == index.unique && held.sparse == index.sparse:
				same = true
			case held.name == index.name:
				return nil, docdbFail(docdbSameIndexName, "An existing index has the same name as the requested index: %s", index.name)
			case equal:
				return nil, docdbFail(docdbSameIndexKeys, "Index already exists with a different name or options: %s", held.name)
			}
		}
		if same {
			continue
		}
		if len(c.indexes)+1 >= docdbIndexes {
			return nil, docdbFail(docdbBadIndex, "A collection has at most %d indexes.", docdbIndexes)
		}
		if held++; held > docdbClusterIndexes {
			return nil, docdbFail(docdbFull, "The simulator holds at most %d indexes in a cluster.", docdbClusterIndexes)
		}
		data, err := bsonEncode(spec, docdbIndexBytes)
		if err != nil {
			return nil, docdbFail(docdbBadIndex, "The definition of an index can have at most %d bytes in the simulator.", docdbIndexBytes)
		}
		if err := t.tx.QueryRow("INSERT INTO aws_docdb_indexes(collection,name,spec) VALUES(?,?,?) RETURNING id", c.id, index.name, data).Scan(&index.id); err != nil {
			return nil, err
		}
		if err := t.build(c, &index); err != nil {
			return nil, err
		}
		c.indexes = append(c.indexes, index)
	}
	return bsonD{{"numIndexesBefore", before}, {"numIndexesAfter", int32(len(c.indexes) + 1)}, {"createdCollectionAutomatically", created}}, nil
}

func (t *docdbTx) build(c *docdbCollection, index *docdbIndex) error {
	type indexed struct {
		id      int64
		size    int
		entries []docdbEntry
	}
	var found []indexed
	if err := t.room(0, 0); err != nil { // reads the usage before the scan
		return err
	}
	if err := t.scan(c, docdbEverything, func(r docdbRow) error {
		entries, err := t.entries(c, index, r.d)
		size := 0
		for _, entry := range entries {
			size += len(entry.key) + docdbKeyHeld
		}
		found = append(found, indexed{r.id, size, entries})
		return cmp.Or(err, t.room(0, size))
	}); err != nil {
		return err
	}
	for _, r := range found {
		if len(r.entries) == 0 {
			continue
		}
		if err := t.hold(c, r.id, r.entries); err != nil {
			return err
		}
		if _, err := t.tx.Exec("UPDATE aws_docdb_documents SET size=size+? WHERE id=?", r.size, r.id); err != nil {
			return err
		}
	}
	return nil
}

func docdbListIndexes(t *docdbTx, f *docdbFields) (bsonD, error) {
	size := f.document("cursor")
	batch := size.number("batchSize", docdbIndexes)
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err := cmp.Or(err, size.done(), f.done()); err != nil {
		return nil, err
	}
	if c == nil {
		return nil, docdbFail(docdbNoNamespace, "ns does not exist")
	}
	specs := []bsonD{docdbIDIndex()}
	for _, index := range c.indexes {
		specs = append(specs, index.spec)
	}
	var listed []bsonRaw
	for _, spec := range specs {
		raw, err := bsonEncode(spec, docdbMaxDocument)
		if err != nil {
			return nil, err
		}
		listed = append(listed, raw)
	}
	return t.cursor(c.ns, listed, batch, false)
}

func docdbDropIndexes(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, docdbFail(docdbNoNamespace, "ns not found")
	}
	named := docdbRequired[any](f, "index")
	if err := f.done(); err != nil {
		return nil, err
	}
	names, listed := named.([]any)
	if !listed {
		names = []any{named}
	}
	before := int32(len(c.indexes) + 1)
	for i, name := range names {
		if !t.spend(docdbReadWork) {
			return nil, errDocDBWork
		}
		keys, byKeys := name.(bsonD)
		if _, text := name.(string); !text && (listed || !byKeys) {
			return nil, docdbFail(docdbTypeMismatch, "'dropIndexes.index' must be a name, a list of names or the keys of an index")
		}
		if name == any("_id_") || byKeys && bsonCompare(keys, bsonD{{"_id", int32(1)}}) == 0 {
			return nil, docdbFail(docdbInvalidOptions, "cannot drop _id index")
		}
		all := i == 0 && name == any("*")
		var kept []docdbIndex
		for _, index := range c.indexes {
			if !all && name != any(index.name) && !(byKeys && bsonCompare(keys, index.keys) == 0) {
				kept = append(kept, index)
				continue
			}
			// The keys of a unique index count for the size of its documents.
			if index.unique {
				if _, err := t.tx.Exec("UPDATE aws_docdb_documents SET size=size-(SELECT coalesce(sum(length(key)+?),0) FROM aws_docdb_keys WHERE document=aws_docdb_documents.id AND idx=?) WHERE collection=?", docdbKeyHeld, index.id, c.id); err != nil {
					return nil, err
				}
			}
			if _, err := t.tx.Exec("DELETE FROM aws_docdb_indexes WHERE id=?", index.id); err != nil {
				return nil, err
			}
		}
		if all {
			break
		}
		if len(kept) == len(c.indexes) {
			return nil, docdbFail(docdbNoIndex, "index not found with the given name or keys")
		}
		c.indexes = kept
	}
	return bsonD{{"nIndexesWas", before}}, nil
}

// docdbCursor holds the documents that a client did not fetch yet.
type docdbCursor struct {
	owner     int64
	port      string // where clients can read it, while that is open
	principal string
	ns        string
	left      []bsonRaw
	gone      int // documents before left in the same array
	used      time.Time
}

// cursor replies with the first documents, and keeps the others for getMore.
func (t *docdbTx) cursor(ns string, documents []bsonRaw, batch int64, single bool) (bsonD, error) {
	cursor := &docdbCursor{owner: t.cluster.Seq, port: t.c.target.id, principal: t.c.identity.Principal, ns: ns, left: documents}
	first := cursor.take(batch)
	cursor.left = documents[len(first):]
	id := int64(0)
	if len(cursor.left) > 0 && !single {
		cursor.left = slices.Clone(cursor.left) // or it keeps the first documents, too
		shared := &t.c.e.docdb
		size, open := 0, 0
		for _, raw := range cursor.left {
			size += len(raw) + docdbHeldEach
		}
		cursor.used = t.c.e.cfg.Now()
		for id, held := range shared.cursors {
			// Nobody can read or close those of a cluster that was deleted or stopped.
			if _, served := t.c.e.cfg.Ports.endpoint(held.port); !served || cursor.used.Sub(held.used) > docdbCursorIdle {
				shared.forget(id)
			} else if held.owner == cursor.owner {
				open++
			}
		}
		if open >= docdbCursors || shared.held+size > docdbCursorBytes {
			return nil, docdbFail(docdbTooMuch, "The simulator keeps at most %d cursors of a cluster, and %d MB in all. Read or close one first.", docdbCursors, docdbCursorBytes>>20)
		}
		for i, raw := range cursor.left {
			cursor.left[i] = bytes.Clone(raw) // an encoded document has room for more, which size does not count
		}
		var random [8]byte
		_, _ = rand.Read(random[:])
		id = int64(binary.LittleEndian.Uint64(random[:])>>1) | 1
		t.after = func() {
			if shared.cursors == nil {
				shared.cursors = map[int64]*docdbCursor{}
			}
			shared.cursors[id] = cursor
			shared.held += size
		}
	}
	return bsonD{{"cursor", bsonD{{"firstBatch", first}, {"id", id}, {"ns", ns}}}}, nil
}

// take returns the next documents, at most n and no more than a reply holds.
func (c *docdbCursor) take(n int64) []any {
	batch, size := []any{}, 0
	for _, raw := range c.left[:min(n, int64(len(c.left)))] {
		if size += len(raw) + 16; size > docdbMaxReply {
			break
		}
		batch = append(batch, raw)
	}
	return batch
}

// drop forgets the first n documents of a cursor.
func (shared *docdbShared) drop(c *docdbCursor, n int) {
	for i, raw := range c.left[:n] {
		shared.held -= len(raw) + docdbHeldEach
		c.left[i] = nil
	}
	c.left, c.gone = c.left[n:], c.gone+n
	if c.gone > len(c.left) {
		c.left, c.gone = slices.Clone(c.left), 0 // or the places of the gone ones stay, too
	}
}

// dropped forgets the cursors of a collection, or of the namespaces that start
// with prefix, so that no document outlives its collection.
func (shared *docdbShared) dropped(owner int64, ns, prefix string) {
	for id, c := range shared.cursors {
		if c.owner == owner && (c.ns == ns || prefix != "" && strings.HasPrefix(c.ns, prefix)) {
			shared.forget(id)
		}
	}
}

func (shared *docdbShared) forget(id int64) {
	if c := shared.cursors[id]; c != nil {
		shared.drop(c, len(c.left))
		delete(shared.cursors, id)
	}
}

// open returns a cursor of this user in this cluster.
func (t *docdbTx) open(id int64) *docdbCursor {
	c := t.c.e.docdb.cursors[id]
	if c == nil || c.owner != t.cluster.Seq || c.principal != t.c.identity.Principal || t.c.e.cfg.Now().Sub(c.used) > docdbCursorIdle {
		return nil
	}
	return c
}

func docdbGetMore(t *docdbTx, f *docdbFields) (bsonD, error) {
	id, ns := docdbField[int64](f, f.of), t.db+"."+docdbRequired[string](f, "collection")
	batch := f.number("batchSize", 0)
	if err := f.done(); err != nil {
		return nil, err
	}
	shared, c := &t.c.e.docdb, t.open(id)
	if c == nil || c.ns != ns {
		return nil, docdbFail(docdbNoCursor, "cursor id %d not found", id)
	}
	if batch == 0 {
		batch = math.MaxInt64
	}
	next, open := c.take(batch), id
	if len(next) == len(c.left) {
		open = 0
	}
	t.after = func() {
		if c.used = t.c.e.cfg.Now(); open == 0 {
			shared.forget(id)
		} else {
			shared.drop(c, len(next))
		}
	}
	return bsonD{{"cursor", bsonD{{"nextBatch", next}, {"id", open}, {"ns", ns}}}}, nil
}

func docdbKillCursors(t *docdbTx, f *docdbFields) (bsonD, error) {
	_, ids := docdbField[string](f, f.of), docdbRequired[[]any](f, "cursors")
	killed, missing := []any{}, []any{}
	for _, id := range ids {
		if n, ok := id.(int64); ok && t.open(n) != nil && !slices.Contains(killed, id) {
			killed = append(killed, id)
		} else {
			missing = append(missing, id)
		}
	}
	t.after = func() {
		for _, id := range killed {
			t.c.e.docdb.forget(id.(int64))
		}
	}
	return bsonD{{"cursorsKilled", killed}, {"cursorsNotFound", missing}, {"cursorsAlive", []any{}}, {"cursorsUnknown", []any{}}}, nil
}

func docdbFind(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	filter, order, fields := docdbField[bsonD](f, "filter"), docdbField[bsonD](f, "sort"), docdbField[bsonD](f, "projection")
	skip, limit, batch, single := f.number("skip", 0), f.number("limit", 0), f.number("batchSize", docdbFirstBatch), f.flag("singleBatch")
	if err := f.done(); err != nil {
		return nil, err
	}
	sort, err := docdbSortOf(order)
	if err != nil {
		return nil, err
	}
	shown, err := docdbProjectionOf(&t.docdbWork, fields, false)
	if err != nil {
		return nil, err
	}
	query, err := docdbQueryOf(&t.docdbWork, filter)
	if err != nil {
		return nil, err
	}
	var found []bsonRaw
	add := func(r docdbRow) error {
		if shown != nil {
			if r.raw, err = bsonEncode(shown.apply(&t.docdbWork, r.d), docdbMaxDocument); err != nil {
				return err
			}
			if !t.spend(len(r.raw)) {
				return errDocDBWork
			}
		}
		if found = append(found, r.raw); int64(len(found)) == limit {
			return errDocDBStop
		}
		return nil
	}
	if sort != nil {
		rows, err := t.sorted(c, query, sort, int(min(skip, math.MaxInt32)), int(min(limit, math.MaxInt32)))
		for i := 0; i < len(rows) && err == nil; i++ {
			err = add(rows[i])
		}
		if err != nil && !errors.Is(err, errDocDBStop) {
			return nil, err
		}
	} else if err := t.scan(c, query, func(r docdbRow) error {
		if skip > 0 {
			skip--
			return nil
		}
		return add(r)
	}); err != nil {
		return nil, err
	}
	if t.left < 0 {
		return nil, errDocDBWork
	}
	return t.cursor(t.db+"."+f.d[0].value.(string), found, batch, single)
}

func docdbCount(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	filter, skip, limit := docdbField[bsonD](f, "query"), f.number("skip", 0), f.number("limit", 0)
	query, err := docdbQueryOf(&t.docdbWork, filter)
	if err := cmp.Or(f.done(), err); err != nil {
		return nil, err
	}
	n := int64(0)
	if len(filter) == 0 && c != nil {
		err = t.tx.QueryRow("SELECT count(*) FROM aws_docdb_documents WHERE collection=?", c.id).Scan(&n)
	} else {
		err = t.scan(c, query, func(docdbRow) error { n++; return nil })
	}
	if n = max(0, n-skip); limit > 0 {
		n = min(n, limit)
	}
	return bsonD{{"n", int32(n)}}, err
}

func docdbDistinct(t *docdbTx, f *docdbFields) (bsonD, error) {
	c, err := t.collection(docdbField[string](f, f.of), false)
	if err != nil {
		return nil, err
	}
	path := docdbRequired[string](f, "key")
	query, err := docdbQueryOf(&t.docdbWork, docdbField[bsonD](f, "query"))
	if err := cmp.Or(f.done(), err); err != nil {
		return nil, err
	}
	values, seen, size, full := []any{}, map[string]bool{}, 0, false
	err = t.scan(c, query, func(r docdbRow) error {
		t.walk(r.d, strings.Split(path, "."), true, func(v any) bool {
			list, ok := v.([]any)
			if !ok && v != any(bsonNone{}) {
				list = []any{v}
			}
			for _, item := range list {
				key := string(bsonKey(nil, item))
				if !t.spend(len(key)) || seen[key] {
					continue
				}
				raw, err := bsonEncode(bsonD{{"", item}}, docdbMaxReply)
				if size += len(raw) + docdbElementName; err != nil || size > docdbMaxReply {
					full = true
					return true
				}
				seen[key] = true
				values = append(values, item)
			}
			return false
		})
		if full {
			return docdbFail(docdbTooLarge, "distinct returns at most %d MB in the simulator.", docdbMaxReply>>20)
		}
		return nil
	})
	return bsonD{{"values", values}}, err
}
