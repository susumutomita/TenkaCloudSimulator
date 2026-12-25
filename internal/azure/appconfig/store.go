package appconfig

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The bounds of one store and of all stores. Only maxKeyValueBytes,
// maxSnapshotBytes and the retention times are those of Azure.
const (
	maxKeyValueBytes  = 10 << 10
	maxSnapshotBytes  = 1 << 20
	maxKeyValues      = 1000
	maxHistory        = 5000
	maxHistoryBytes   = 8 << 20
	maxAllHistory     = 32 << 20
	maxSnapshots      = 100
	maxStoredBytes    = 32 << 20
	rowBytes          = 256 // is counted for every row besides its content, in the bounds of all stores
	paidRetention     = 30 * 24 * time.Hour
	freeRetention     = 7 * 24 * time.Hour
	maxPaidSnapshot   = 90 * 24 * time.Hour
	minSnapshotPeriod = time.Hour
)

// A row of azure_appconfig_revisions is one state of a key-value: current while
// until is NULL, and history after that. The state of a store at a past time is
// therefore a condition on the same rows. A label of "" is no label. Every row
// hangs on the store in the resource catalog, so nothing outlives its store.
const schema = `CREATE TABLE IF NOT EXISTS azure_appconfig_revisions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 until INTEGER, size INTEGER NOT NULL CHECK(size BETWEEN 1 AND 10240), key TEXT NOT NULL CHECK(key<>''), label TEXT NOT NULL,
 etag TEXT NOT NULL UNIQUE, locked INTEGER NOT NULL CHECK(locked IN (0,1)), modified INTEGER NOT NULL,
 content_type TEXT, value TEXT, tags TEXT NOT NULL CHECK(json_valid(tags)), description TEXT, CHECK(until>=modified));
CREATE UNIQUE INDEX IF NOT EXISTS azure_appconfig_current ON azure_appconfig_revisions(store,key,label) WHERE until IS NULL;
CREATE INDEX IF NOT EXISTS azure_appconfig_order ON azure_appconfig_revisions(store,key,label);
CREATE INDEX IF NOT EXISTS azure_appconfig_history ON azure_appconfig_revisions(store,until);
CREATE INDEX IF NOT EXISTS azure_appconfig_oldest ON azure_appconfig_revisions(until,seq,size) WHERE until IS NOT NULL;
CREATE TABLE IF NOT EXISTS azure_appconfig_snapshots(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(name<>''), etag TEXT NOT NULL, created INTEGER NOT NULL, modified INTEGER NOT NULL, expires INTEGER,
 retention INTEGER NOT NULL CHECK(retention>0), size INTEGER NOT NULL CHECK(size BETWEEN 0 AND 1048576), items INTEGER NOT NULL,
 cost INTEGER NOT NULL CHECK(cost>=size), composition TEXT NOT NULL CHECK(composition IN ('key','key_label')), filters TEXT NOT NULL CHECK(json_valid(filters)),
 tags TEXT NOT NULL CHECK(json_valid(tags)), description TEXT, UNIQUE(store,name));
CREATE TABLE IF NOT EXISTS azure_appconfig_snapshot_items(
 snapshot INTEGER NOT NULL REFERENCES azure_appconfig_snapshots(seq) ON DELETE CASCADE,
 size INTEGER NOT NULL, key TEXT NOT NULL, label TEXT NOT NULL, etag TEXT NOT NULL, locked INTEGER NOT NULL, modified INTEGER NOT NULL,
 content_type TEXT, value TEXT, tags TEXT NOT NULL, description TEXT, PRIMARY KEY(snapshot,key,label));`

// content are the columns that a revision and an item of a snapshot share.
const content = "size,key,label,etag,locked,modified,content_type,value,tags,description"

type keyValue struct {
	size        int64
	Key         string
	Label       string
	ETag        string
	Locked      bool
	Modified    int64
	ContentType *string
	Value       *string
	Tags        map[string]*string
	Description *string
}

// bytes is the size that counts for the limit of a key-value.
func (kv *keyValue) bytes() int {
	n := len(kv.Key) + len(kv.Label)
	for _, text := range []*string{kv.ContentType, kv.Value, kv.Description} {
		if text != nil {
			n += len(*text)
		}
	}
	return n + tagBytes(kv.Tags)
}

func tagBytes(tags map[string]*string) int {
	n := 0
	for name, value := range tags {
		if n += len(name); value != nil {
			n += len(*value)
		}
	}
	return n
}

func (kv *keyValue) wire() map[string]any {
	return map[string]any{"key": kv.Key, "label": optional(kv.Label), "etag": kv.ETag, "locked": kv.Locked, "last_modified": stamp(kv.Modified),
		"content_type": kv.ContentType, "value": kv.Value, "tags": kv.Tags, "description": kv.Description}
}

func scanKeyValue(scan func(...any) error) (*keyValue, error) {
	var kv keyValue
	var tags string
	err := scan(&kv.size, &kv.Key, &kv.Label, &kv.ETag, &kv.Locked, &kv.Modified, &kv.ContentType, &kv.Value, &tags, &kv.Description)
	if err == nil {
		err = json.Unmarshal([]byte(tags), &kv.Tags)
	}
	return &kv, err
}

// source is where the key-values of a request are read from: a store now or at
// a past time, its whole history, or a snapshot.
type source struct {
	from string
	args []any
}

func (q *request) current() source {
	if q.at == 0 {
		return source{"azure_appconfig_revisions WHERE store=? AND until IS NULL", []any{q.store}}
	}
	return source{"azure_appconfig_revisions WHERE store=? AND modified<=? AND (until IS NULL OR until>?)", []any{q.store, q.at, q.at}}
}

// find returns the key-value, or nil when there is none.
func (q *request) find(key, label string) (*keyValue, error) {
	from := q.current()
	kv, err := scanKeyValue(q.tx.QueryRow("SELECT "+content+" FROM "+from.from+" AND key=? AND label=?", append(from.args, key, label)...).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return kv, err
}

// scan calls visit with the key-values of a source until it returns false.
func (q *request) scan(from source, order string, visit func(*keyValue) (bool, error)) error {
	rows, err := q.tx.Query("SELECT "+content+" FROM "+from.from+" ORDER BY "+order, from.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		kv, err := scanKeyValue(rows.Scan)
		if err != nil {
			return err
		}
		if more, err := visit(kv); err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

// expire deletes the history and the archived snapshots whose time is over.
func (q *request) expire() error {
	if _, err := q.tx.Exec("DELETE FROM azure_appconfig_revisions WHERE store=? AND until<=?", q.store, q.now.Add(-q.retention()).UnixMilli()); err != nil {
		return err
	}
	_, err := q.tx.Exec("DELETE FROM azure_appconfig_snapshots WHERE store=? AND expires<=?", q.store, q.now.UnixMilli())
	return err
}

func (q *request) retention() time.Duration {
	if q.free {
		return freeRetention
	}
	return paidRetention
}

// end makes the current state of a key-value history.
func (q *request) end(kv *keyValue) error {
	kv.Modified = max(kv.Modified, q.now.UnixMilli()) // a clock that went back does not reorder the history
	return one(q.tx.Exec("UPDATE azure_appconfig_revisions SET until=? WHERE store=? AND key=? AND label=? AND until IS NULL", kv.Modified, q.store, kv.Key, kv.Label))
}

// save stores kv as the current state in the place of old, which can be nil.
func (q *request) save(old, kv *keyValue) error {
	kv.ETag, kv.Modified = newETag(), q.now.UnixMilli()
	if old == nil {
		if err := q.room("SELECT count(*) FROM azure_appconfig_revisions WHERE store=? AND until IS NULL", maxKeyValues); err != nil {
			return err
		}
	} else {
		if err := q.end(old); err != nil {
			return err
		}
		kv.Modified = old.Modified
	}
	if err := one(q.tx.Exec("INSERT INTO azure_appconfig_revisions(store,"+content+") VALUES(?,?,?,?,?,?,?,?,?,?,?)", q.store,
		kv.bytes(), kv.Key, kv.Label, kv.ETag, kv.Locked, kv.Modified, kv.ContentType, kv.Value, encode(kv.Tags), kv.Description)); err != nil {
		return err
	}
	return q.withinBudget()
}

// room refuses one more row when the count of the store is at its limit.
func (q *request) room(count string, limit int) error {
	var n int
	if err := q.tx.QueryRow(count, q.store).Scan(&n); err != nil {
		return err
	}
	if n >= limit {
		return overQuota
	}
	return nil
}

// withinBudget drops the oldest history of the store and then that of all stores
// beyond their bounds, so that history never keeps a team from writing. Then it
// refuses a write that takes the content of all stores over the budget. Its
// caller rolls back.
func (q *request) withinBudget() error {
	if _, err := q.tx.Exec(`DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
 SELECT seq, row_number() OVER newest AS n, sum(size) OVER newest AS bytes FROM azure_appconfig_revisions WHERE store=? AND until IS NOT NULL
 WINDOW newest AS (ORDER BY until DESC, seq DESC)) WHERE n>? OR bytes>?)`, q.store, maxHistory, maxHistoryBytes); err != nil {
		return err
	}
	var bytes, history int64
	if err := q.tx.QueryRow(`SELECT (SELECT coalesce(sum(size+?1),0) FROM azure_appconfig_revisions WHERE until IS NULL)+
 (SELECT coalesce(sum(cost),0) FROM azure_appconfig_snapshots), (SELECT coalesce(sum(size+?1),0) FROM azure_appconfig_revisions WHERE until IS NOT NULL)`, rowBytes).Scan(&bytes, &history); err != nil {
		return err
	}
	if history > maxAllHistory {
		// One write adds less than what 100 rows count at least.
		if _, err := q.tx.Exec(`DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
 SELECT seq, sum(size+?1) OVER (ORDER BY until,seq)-size-?1 AS older FROM (
 SELECT seq,until,size FROM azure_appconfig_revisions WHERE until IS NOT NULL ORDER BY until,seq LIMIT 100)) WHERE older<?2)`, rowBytes, history-maxAllHistory); err != nil {
			return err
		}
	}
	if bytes > maxStoredBytes {
		return overQuota
	}
	return nil
}

type snapshotFilter struct {
	Key   string   `json:"key"`
	Label *string  `json:"label"`
	Tags  []string `json:"tags,omitempty"`
}

type snapshot struct {
	seq         int64
	Name        string
	ETag        string
	Created     int64
	Modified    int64
	Expires     *int64
	Retention   int64
	Size, Items int64
	Composition string
	Filters     []snapshotFilter
	Tags        map[string]*string
	Description *string
}

const snapshotColumns = "seq,name,etag,created,modified,expires,retention,size,items,composition,filters,tags,description"

func (s *snapshot) status() string {
	if s.Expires != nil {
		return "archived"
	}
	return "ready"
}

func (s *snapshot) wire() map[string]any {
	out := map[string]any{"name": s.Name, "etag": s.ETag, "status": s.status(), "created": stamp(s.Created), "expires": nil, "retention_period": s.Retention,
		"size": s.Size, "items_count": s.Items, "composition_type": s.Composition, "filters": s.Filters, "tags": s.Tags, "description": s.Description}
	if s.Expires != nil {
		out["expires"] = stamp(*s.Expires)
	}
	return out
}

func (q *request) snapshots(where string, args ...any) ([]*snapshot, error) {
	rows, err := q.tx.Query("SELECT "+snapshotColumns+" FROM azure_appconfig_snapshots WHERE store=? AND "+where, append([]any{q.store}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*snapshot
	for rows.Next() {
		var s snapshot
		var filters, tags string
		if err := rows.Scan(&s.seq, &s.Name, &s.ETag, &s.Created, &s.Modified, &s.Expires, &s.Retention, &s.Size, &s.Items, &s.Composition, &filters, &tags, &s.Description); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(filters), &s.Filters), json.Unmarshal([]byte(tags), &s.Tags)); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

func (q *request) snapshot(name string) (*snapshot, error) {
	found, err := q.snapshots("name=?", name)
	if err == nil && len(found) == 0 {
		err = notFound
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

// capture stores the snapshot with a copy of the key-values that its filters
// select. With the composition "key", the last filter that selects a key wins.
func (q *request) capture(s *snapshot) error {
	if err := q.room("SELECT count(*) FROM azure_appconfig_snapshots WHERE store=?", maxSnapshots); err != nil {
		return err
	}
	chosen, sizes := map[string]string{}, map[string]int64{}
	for i, f := range s.Filters {
		label := ""
		if f.Label != nil {
			label = *f.Label
		}
		at := fmt.Sprintf("filters[%d].", i)
		match, err := newMatcher(at, f.Key, &label, f.Tags, false)
		if err != nil {
			return err
		}
		if s.Composition == "key" && !match.label.single() {
			return invalid(at+"label", "A filter that matches several labels needs the composition type 'key_label'.")
		}
		if err := q.scan(q.current(), "key,label", func(kv *keyValue) (bool, error) {
			if match.matches(kv) {
				id := kv.Key
				if s.Composition == "key_label" {
					id += "\x00" + kv.Label
				}
				chosen[id], sizes[id] = kv.ETag, kv.size
			}
			return true, nil
		}); err != nil {
			return err
		}
	}
	etags := []string{}
	for id, etag := range chosen {
		s.Size += sizes[id]
		etags = append(etags, etag)
	}
	if s.Items = int64(len(etags)); s.Size > maxSnapshotBytes {
		return &problem{Status: 413, Type: "about:blank", Title: "The snapshot is too large", Detail: "A snapshot holds at most 1 MB."}
	}
	filters, tags := encode(s.Filters), encode(s.Tags)
	cost := s.Size + rowBytes*(s.Items+1) + int64(len(s.Name)+len(filters)+len(tags))
	if s.Description != nil {
		cost += int64(len(*s.Description))
	}
	saved, err := q.tx.Exec("INSERT INTO azure_appconfig_snapshots(store,name,etag,created,modified,retention,size,items,cost,composition,filters,tags,description) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		q.store, s.Name, s.ETag, s.Created, s.Modified, s.Retention, s.Size, s.Items, cost, s.Composition, filters, tags, s.Description)
	if err != nil {
		return err
	}
	if s.seq, err = saved.LastInsertId(); err != nil {
		return err
	}
	if _, err := q.tx.Exec("INSERT INTO azure_appconfig_snapshot_items(snapshot,"+content+") SELECT ?,"+content+
		" FROM azure_appconfig_revisions WHERE etag IN (SELECT value FROM json_each(?))", s.seq, encode(etags)); err != nil {
		return err
	}
	return q.withinBudget()
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("an App Configuration row was not written")
	}
	return err
}

// encode never fails: it gets texts, numbers, and lists and maps of them.
func encode(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func optional(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func stamp(milliseconds int64) string {
	return strings.Replace(time.UnixMilli(milliseconds).UTC().Format(time.RFC3339), "Z", "+00:00", 1)
}
