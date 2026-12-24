package catalog

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// Every key of a cache is one row. owner is the sequence number of the cache's
// catalog row, which no other resource ever gets, and the trigger removes the
// keys with that row, whichever operation deletes it.
const redisSchema = `CREATE TABLE IF NOT EXISTS aws_catalog_redis(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL, db INTEGER NOT NULL, key BLOB NOT NULL,
 kind TEXT NOT NULL, value BLOB NOT NULL, expires_ms INTEGER, version INTEGER NOT NULL, size INTEGER NOT NULL,
 UNIQUE(owner, db, key));
CREATE INDEX IF NOT EXISTS aws_catalog_redis_size ON aws_catalog_redis(owner, size);
CREATE INDEX IF NOT EXISTS aws_catalog_redis_expiry ON aws_catalog_redis(owner, expires_ms) WHERE expires_ms IS NOT NULL;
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
// is the first failure of the store; it undoes the transaction.
type redisTx struct {
	*redisSession
	tx  *sql.Tx
	now int64
	err error

	work  int
	usage *redisUsage // read once, then kept in step with the writes
}

// redisUsage is what this cache holds, and all caches together.
type redisUsage struct{ keys, bytes, allKeys, allBytes int }

func (u *redisUsage) add(keys, bytes int) {
	u.keys, u.bytes, u.allKeys, u.allBytes = u.keys+keys, u.bytes+bytes, u.allKeys+keys, u.allBytes+bytes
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

// worked counts the bytes of values that a transaction moves, so that no
// command can keep the store, or the memory of a reply, for itself.
func (t *redisTx) worked(bytes int) {
	if t.work += bytes; t.work > redisMaxWork {
		t.fail(errRedisWork)
	}
}

const redisLive = " (expires_ms IS NULL OR expires_ms>?)"

// get returns the live value of a key, or nil.
func (t *redisTx) get(key []byte) *redisValue {
	if t.err != nil {
		return nil
	}
	var kind string
	var data []byte
	var expires sql.NullInt64
	err := t.tx.QueryRow("SELECT kind,value,expires_ms FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive, t.cache.Seq, t.db, key, t.now).Scan(&kind, &data, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	t.worked(len(data))
	if err == nil {
		var v *redisValue
		if v, err = redisDecode(kind, data); err == nil {
			v.expires = expires.Int64
			return v
		}
	}
	t.fail(err)
	return nil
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
// when a limit refuses it, and then the key keeps its former value.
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
		t.exec("DELETE FROM aws_catalog_redis WHERE owner=? AND expires_ms<=?", t.cache.Seq, t.now)
		t.usage = &redisUsage{}
		if err := t.tx.QueryRow("SELECT coalesce(sum(owner=?1),0), coalesce(sum(CASE WHEN owner=?1 THEN size END),0), count(*), coalesce(sum(size),0) FROM aws_catalog_redis", t.cache.Seq).Scan(
			&t.usage.keys, &t.usage.bytes, &t.usage.allKeys, &t.usage.allBytes); err != nil {
			t.fail(err)
		}
	}
	created, before := 0, 0
	err := t.tx.QueryRow("SELECT size FROM aws_catalog_redis WHERE owner=? AND db=? AND key=?", t.cache.Seq, t.db, key).Scan(&before)
	if errors.Is(err, sql.ErrNoRows) {
		created, err = 1, nil
	}
	if err != nil {
		t.fail(err)
		return nil
	}
	after := *t.usage
	after.add(created, size-before)
	if size > before && (after.bytes > redisCacheBytes || after.allBytes > redisStoredBytes) || created == 1 && (after.keys > redisCacheKeys || after.allKeys > redisStoredKeys) {
		return redisError("OOM command not allowed when used memory > 'maxmemory'.")
	}
	*t.usage = after
	t.worked(size)
	var expires any
	if v.expires != 0 {
		expires = v.expires
	}
	t.exec(`INSERT INTO aws_catalog_redis(owner,db,key,kind,value,expires_ms,version,size) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(owner,db,key) DO UPDATE SET kind=excluded.kind, value=excluded.value, expires_ms=excluded.expires_ms, version=excluded.version, size=excluded.size`,
		t.cache.Seq, t.db, key, v.kind, append([]byte{}, data...), expires, t.c.e.cfg.Ports.change(), size)
	return nil
}

func (t *redisTx) exec(query string, args ...any) int64 {
	if t.err != nil {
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
	t.usage = nil
	return t.exec("DELETE FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive, t.cache.Seq, t.db, key, t.now) == 1
}

// watch names a key across the databases of a connection.
func (t *redisTx) watch(key []byte) string { return fmt.Sprint(t.db, " ", string(key)) }

// stamp tells two states of a watched key apart. Every write has its own.
func (t *redisTx) stamp(watch string) int64 {
	db, key, _ := strings.Cut(watch, " ")
	var version int64
	err := t.tx.QueryRow("SELECT version FROM aws_catalog_redis WHERE owner=? AND db=? AND key=? AND"+redisLive, t.cache.Seq, db, []byte(key), t.now).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.fail(err)
	}
	return version
}

// scan returns the live keys of a database that come after a row ID, in the
// order in which they were created. That order never changes, so a client
// that scans in steps sees every key that exists throughout.
func (t *redisTx) scan(after int64, limit int, each func(id int64, key []byte, kind string)) {
	rows, err := t.tx.Query("SELECT id,key,kind FROM aws_catalog_redis WHERE owner=? AND db=? AND id>? AND"+redisLive+" ORDER BY id LIMIT ?", t.cache.Seq, t.db, after, t.now, limit)
	if err != nil {
		t.fail(err)
		return
	}
	defer rows.Close()
	for rows.Next() {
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
