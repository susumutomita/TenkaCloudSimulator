package catalog

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"slices"
	"sync"
)

// Every key of a cache is one row. owner is the sequence number of the cache's
// catalog row, which no other resource ever gets, and the trigger removes the
// keys with that row, whichever operation deletes it.
const redisSchema = `CREATE TABLE IF NOT EXISTS aws_catalog_redis(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, db INTEGER NOT NULL, key BLOB NOT NULL,
 kind TEXT NOT NULL, value BLOB NOT NULL, expires_ms INTEGER, size INTEGER NOT NULL,
 UNIQUE(owner, db, key));
CREATE INDEX IF NOT EXISTS aws_catalog_redis_size ON aws_catalog_redis(owner, size);
CREATE INDEX IF NOT EXISTS aws_catalog_redis_expiry ON aws_catalog_redis(expires_ms) WHERE expires_ms IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS aws_catalog_redis_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service IN ('elasticache','memorydb')
BEGIN DELETE FROM aws_catalog_redis WHERE owner=OLD.seq; END;`

// Simulator limits.
const (
	redisMaxValue    = 1 << 20 // one key with its value
	redisCacheKeys   = 10_000
	redisCacheBytes  = 16 << 20
	redisStoredKeys  = 40_000 // all caches together
	redisStoredBytes = 64 << 20
	redisMaxWork     = 32 << 20 // bytes of values that one transaction reads and writes
)

// redisTx is one command, or the commands of one EXEC, in a transaction. err
// is the first failure of the store or of a limit; it undoes the transaction.
type redisTx struct {
	*redisSession
	tx     *sql.Tx
	now    int64
	access *redisAccess
	err    error

	writer *redisWriter

	work  int
	usage *redisUsage // read once, then replaced with every write

	written []redisKey // what transact tells the connections that watch
}

// redisUsage is what this cache holds, and all caches together.
type redisUsage struct{ keys, bytes, allKeys, allBytes int }

func (t *redisTx) used(keys, bytes int) *redisUsage {
	u := t.usage
	return &redisUsage{u.keys + keys, u.bytes + bytes, u.allKeys + keys, u.allBytes + bytes}
}

// redisKey is a key of a cache.
type redisKey struct {
	owner int64
	db    int
	name  string
}

func (t *redisTx) key(name []byte) redisKey { return redisKey{t.cache.Seq, t.db, string(name)} }

// redisWatched knows the connections that watch a key. Every client of a cache
// is a connection of this process, so nothing of it is stored. Writes and WATCH
// happen in transactions, which never overlap.
type redisWatched struct {
	mu   sync.Mutex
	keys map[redisKey]map[*redisSession]struct{}
}

func (t *redisTx) watch(key redisKey) {
	w := &t.c.e.cfg.Ports.watched
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keys == nil {
		w.keys = map[redisKey]map[*redisSession]struct{}{}
	}
	if w.keys[key] == nil {
		w.keys[key] = map[*redisSession]struct{}{}
	}
	w.keys[key][t.redisSession] = struct{}{}
}

// tell lets the connections that watch a written key know. It comes at the end
// of the transaction, when nothing is undone any more, but before the commit,
// after which such a connection may run its EXEC.
func (t *redisTx) tell() {
	w := &t.c.e.cfg.Ports.watched
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range t.written {
		for s := range w.keys[key] {
			s.touched.Store(true)
		}
	}
}

func (s *redisSession) unwatch() {
	w := &s.c.e.cfg.Ports.watched
	w.mu.Lock()
	defer w.mu.Unlock()
	for key := range s.watched {
		delete(w.keys[key], s)
		if len(w.keys[key]) == 0 {
			delete(w.keys, key)
		}
	}
	s.watched = nil
	s.touched.Store(false)
}

type redisValue struct {
	kind    string // string, list, hash, set or zset
	stored  bool
	expires int64 // in ms, 0 for never
	text    []byte
	list    [][]byte
	hash    map[string][]byte // of a set the keys only
	scores  map[string]float64
}

func (v *redisValue) empty() bool {
	return v.kind != "string" && len(v.list)+len(v.hash)+len(v.scores) == 0
}

func (v *redisValue) encode() []byte {
	if v.kind == "string" {
		return v.text
	}
	var out []byte
	add := func(item string) { out = append(binary.AppendUvarint(out, uint64(len(item))), item...) }
	for _, item := range v.list {
		add(string(item))
	}
	for _, field := range slices.Sorted(maps.Keys(v.hash)) {
		add(field)
		if v.kind == "hash" {
			add(string(v.hash[field]))
		}
	}
	for _, member := range slices.Sorted(maps.Keys(v.scores)) {
		add(member)
		out = binary.BigEndian.AppendUint64(out, math.Float64bits(v.scores[member]))
	}
	return out
}

var errRedisStored = errors.New("a stored value of a cache is damaged")

func redisDecode(kind string, data []byte) (*redisValue, error) {
	v := &redisValue{kind: kind, stored: true, hash: map[string][]byte{}, scores: map[string]float64{}}
	if kind == "string" {
		v.text = data
		return v, nil
	}
	take := func(n uint64) []byte {
		if n > uint64(len(data)) {
			data = nil
			return nil
		}
		taken := data[:n:n]
		data = data[n:]
		return taken
	}
	next := func() ([]byte, bool) {
		n, width := binary.Uvarint(data)
		if width <= 0 || n > uint64(len(data)-width) {
			return nil, false
		}
		data = data[width:]
		return take(n), true
	}
	for len(data) > 0 {
		item, ok := next()
		switch {
		case !ok:
		case kind == "list":
			v.list = append(v.list, item)
		case kind == "set":
			v.hash[string(item)] = nil
		case kind == "hash":
			v.hash[string(item)], ok = next()
		case kind == "zset":
			if ok = len(data) >= 8; ok {
				v.scores[string(item)] = math.Float64frombits(binary.BigEndian.Uint64(take(8)))
			}
		default:
			ok = false
		}
		if !ok {
			return nil, errRedisStored
		}
	}
	return v, nil
}

func (t *redisTx) fail(err error) {
	if t.err == nil {
		t.err = err
	}
}

// over ends a transaction whose time is up. Every statement asks it, and every
// loop whose length the arguments decide.
func (t *redisTx) over() bool {
	if t.err == nil && t.c.spent() {
		t.fail(errRedisTime)
	}
	return t.err != nil
}

// worked counts the bytes of values that a transaction reads and writes.
func (t *redisTx) worked(bytes int) {
	if t.work += bytes; t.work > redisMaxWork {
		t.fail(errRedisWork)
	}
}

const redisLive = " (expires_ms IS NULL OR expires_ms>?)"

// row reads one row into to and reports whether there was one.
func (t *redisTx) row(query string, args []any, to ...any) bool {
	if t.over() {
		return false
	}
	err := t.tx.QueryRow(query, args...).Scan(to...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.fail(err)
	}
	return err == nil
}

// look returns a live key without its value, or nil.
func (t *redisTx) look(key redisKey) *redisValue {
	var expires sql.NullInt64
	v := &redisValue{stored: true}
	if !t.row("SELECT kind,expires_ms FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive, []any{key.owner, key.db, []byte(key.name), t.now}, &v.kind, &expires) {
		return nil
	}
	v.expires = expires.Int64
	return v
}

// get returns the live value of a key, or nil.
func (t *redisTx) get(key []byte) *redisValue {
	var kind string
	var data []byte
	var expires sql.NullInt64
	if !t.row("SELECT kind,value,expires_ms FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive, []any{t.cache.Seq, t.db, key, t.now}, &kind, &data, &expires) {
		return nil
	}
	t.worked(len(data))
	v, err := redisDecode(kind, data)
	if err != nil {
		t.fail(err)
		return nil
	}
	v.expires = expires.Int64
	return v
}

const redisWrongType = redisError("WRONGTYPE Operation against a key holding the wrong kind of value")

// typed returns the value of a key for a command of one type: an empty one
// when the key does not exist. The reply is not nil when it holds another type.
func (t *redisTx) typed(key []byte, kind string) (*redisValue, any) {
	v := t.get(key)
	if v == nil {
		return &redisValue{kind: kind, hash: map[string][]byte{}, scores: map[string]float64{}}, nil
	}
	if v.kind != kind {
		return nil, redisWrongType
	}
	return v, nil
}

// put stores a value; an empty collection has no key. The reply is not nil
// when a limit refuses it.
func (t *redisTx) put(key []byte, v *redisValue) any {
	if v.empty() {
		t.remove(key)
		return nil
	}
	data := v.encode()
	size := len(key) + len(data)
	if size > redisMaxValue {
		return redisError("ERR The simulator holds at most 1 MB per key.")
	}
	if t.usage == nil {
		t.exec("DELETE FROM aws_catalog_redis WHERE expires_ms<=?", t.now) // of all caches, because one that is not used would keep its share
		t.usage = &redisUsage{}
		t.row("SELECT coalesce(sum(owner=?1),0), coalesce(sum(CASE WHEN owner=?1 THEN size END),0), count(*), coalesce(sum(size),0) FROM aws_catalog_redis",
			[]any{t.cache.Seq}, &t.usage.keys, &t.usage.bytes, &t.usage.allKeys, &t.usage.allBytes)
	}
	created, before := 1, 0
	if t.row("SELECT size FROM aws_catalog_redis WHERE owner=? AND db=? AND key=?", []any{t.cache.Seq, t.db, key}, &before) {
		created = 0
	}
	after := t.used(created, size-before)
	if size > before && (after.bytes > redisCacheBytes || after.allBytes > redisStoredBytes) || created == 1 && (after.keys > redisCacheKeys || after.allKeys > redisStoredKeys) {
		return redisError("OOM command not allowed when used memory > 'maxmemory'.")
	}
	t.usage = after
	t.worked(size)
	var expires any
	if v.expires != 0 {
		expires = v.expires
	}
	t.exec(`INSERT INTO aws_catalog_redis(owner,db,key,kind,value,expires_ms,size) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(owner,db,key) DO UPDATE SET kind=excluded.kind, value=excluded.value, expires_ms=excluded.expires_ms, size=excluded.size`,
		t.cache.Seq, t.db, key, v.kind, append([]byte{}, data...), expires, size)
	t.written = append(t.written, t.key(key))
	return nil
}

func (t *redisTx) exec(query string, args ...any) int64 {
	if t.over() {
		return 0
	}
	done, err := t.tx.Exec(query, args...)
	if err != nil {
		t.fail(err)
		return 0
	}
	n, err := done.RowsAffected()
	if err != nil {
		t.fail(err)
	}
	return n
}

// remove deletes a live key and reports whether there was one.
func (t *redisTx) remove(key []byte) bool {
	size := 0
	if !t.row("DELETE FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive+" RETURNING size", []any{t.cache.Seq, t.db, key, t.now}, &size) {
		return false
	}
	if t.usage != nil {
		t.usage = t.used(-1, -size)
	}
	t.written = append(t.written, t.key(key))
	return true
}

// flush deletes every key of the database, or of all databases.
func (t *redisTx) flush(everything bool) {
	t.usage = nil
	t.exec("DELETE FROM aws_catalog_redis WHERE owner=? AND (db=? OR ?)", t.cache.Seq, t.db, everything)
}

// scan returns the live keys of a database that come after a row ID, in the
// order in which they were created. That order never changes, so a client
// that scans in steps sees every key that exists throughout.
func (t *redisTx) scan(after int64, limit int, each func(id int64, key []byte, kind string)) {
	if t.over() {
		return
	}
	rows, err := t.tx.Query("SELECT id,key,kind FROM aws_catalog_redis WHERE owner=? AND db=? AND id>? AND"+redisLive+" ORDER BY id LIMIT ?", t.cache.Seq, t.db, after, t.now, limit)
	if err != nil {
		t.fail(err)
		return
	}
	defer rows.Close()
	for rows.Next() && !t.over() {
		var id int64
		var key []byte
		var kind string
		if err := rows.Scan(&id, &key, &kind); err != nil {
			t.fail(err)
			return
		}
		each(id, key, kind)
	}
	if err := rows.Err(); err != nil {
		t.fail(err)
	}
}
