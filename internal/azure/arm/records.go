package arm

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// Records are the documents of handlers that are not catalog resources, such
// as deployments. A record belongs to the lower-case ID of its scope and is
// deleted with that scope. Definitions share the budget of the resources.
// History has its own budget and gives way to newer history, so finished work
// never blocks a write.
const maxHistoryBytes = 8 << 20

type record struct {
	Key      string
	Document map[string]any
	Seq      int64
}

// recordKind describes one kind of record.
type recordKind struct {
	name string
	// history names the byte budget that this kind shares with its parts, so
	// one kind of finished work never displaces another; "" marks a definition.
	history string
	// keep bounds the history entries of one scope.
	keep int
	// limit bounds the encoded document.
	limit int
	// parts are further kinds stored under the same key and removed with it.
	parts []recordKind
}

// compact encodes a document without the longer HTML-safe escapes, so its
// size stays close to that of the request it came from.
func compact(document map[string]any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(document)
	return strings.TrimSpace(out.String()), err
}

// find returns the record of a key, or sql.ErrNoRows.
func (k recordKind) find(q querier, key string) (record, error) {
	return scanRecord(q.QueryRow("SELECT key, document, seq FROM azure_arm_records WHERE kind=? AND key=?", k.name, key))
}

func scanRecord(s scanner) (record, error) {
	var r record
	var document string
	if err := s.Scan(&r.Key, &document, &r.Seq); err != nil {
		return record{}, err
	}
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	if err := decoder.Decode(&r.Document); err != nil || r.Document == nil {
		return record{}, errors.New("azure ARM record is corrupt; preserved for explicit repair")
	}
	r.Document = numbers(r.Document).(map[string]any)
	return r, nil
}

// after lists the records of a scope in creation order.
func (k recordKind) after(q querier, scope string, seq int64, limit int) ([]record, error) {
	return scanRecords(q.Query("SELECT key, document, seq FROM azure_arm_records WHERE kind=? AND scope=? AND seq>? ORDER BY seq LIMIT ?", k.name, scope, seq, limit))
}

func scanRecords(result *sql.Rows, err error) ([]record, error) {
	if err != nil {
		return nil, err
	}
	defer result.Close()
	out := []record{}
	for result.Next() {
		r, err := scanRecord(result)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, result.Err()
}

// all lists the records of every scope in creation order.
func (k recordKind) all(q querier) ([]record, error) {
	return scanRecords(q.Query("SELECT key, document, seq FROM azure_arm_records WHERE kind=? ORDER BY seq", k.name))
}

func (k recordKind) count(q querier, scope string) (int, error) {
	var n int
	err := q.QueryRow("SELECT count(*) FROM azure_arm_records WHERE kind=? AND scope=?", k.name, scope).Scan(&n)
	return n, err
}

// save creates or replaces a record inside tx. A replaced record keeps its
// place in lists; replaced history becomes the newest.
func (k recordKind) save(tx *sql.Tx, key, scope string, document map[string]any) error {
	data, err := compact(document)
	if err != nil {
		return err
	}
	if len(data) > k.limit {
		return fail(400, "InvalidRequestContent", "The %s exceeds the simulator's %d KiB limit.", k.name, k.limit>>10)
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	position := "seq"
	if k.history != "" {
		position = "excluded.seq"
	}
	if _, err := tx.Exec(`INSERT INTO azure_arm_records VALUES(?,?,?,?,?,?)
 ON CONFLICT(kind, key) DO UPDATE SET document=excluded.document, seq=`+position, k.name, key, scope, data, seq, k.history); err != nil {
		return err
	}
	if k.history == "" {
		return withinBudget(tx)
	}
	return k.trim(tx, key, scope)
}

// trim deletes the oldest history beyond the count of the scope and beyond
// its byte budget, but never the record just saved.
func (k recordKind) trim(tx *sql.Tx, key, scope string) error {
	if _, err := tx.Exec(`DELETE FROM azure_arm_records WHERE history=? AND key<>? AND key IN
 (SELECT key FROM azure_arm_records WHERE kind=? AND scope=? ORDER BY seq DESC LIMIT -1 OFFSET ?)`, k.history, key, k.name, scope, k.keep); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM azure_arm_records WHERE history=?3 AND key<>?1 AND key IN (SELECT key FROM
 (SELECT key, sum(length(CAST(document AS BLOB))) OVER (ORDER BY key=?1 DESC, seq DESC ROWS UNBOUNDED PRECEDING) AS total FROM azure_arm_records WHERE history=?3)
 WHERE total > ?2)`, key, maxHistoryBytes, k.history)
	return err
}

// remove deletes a record and its parts inside tx and reports whether it was
// there.
func (k recordKind) remove(tx *sql.Tx, key string) (bool, error) {
	result, err := tx.Exec("DELETE FROM azure_arm_records WHERE kind=? AND key=?", k.name, key)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	for _, part := range k.parts {
		if err == nil {
			_, err = part.remove(tx, key)
		}
	}
	return n > 0, err
}

// page answers a list operation of records, showing each with show. An entry
// that keep refuses is left out.
func (q *request) page(k recordKind, scope string, keep func(record) bool, show func(record) any) (int, any, error) {
	size := defaultPageSize
	if top, ok := q.params["$top"].(int64); ok {
		if top < 1 {
			return 0, nil, fail(400, "InvalidQueryParameterValue", "Query parameter '$top' must be positive.")
		}
		size = int(min(top, maxPageSize))
	}
	after, err := q.position(k.name+":"+scope, k.name)
	if err != nil {
		return 0, nil, err
	}
	items := []any{}
	out := map[string]any{}
	for {
		list, err := k.after(q.e.store.db, scope, after, size+1)
		if err != nil {
			return 0, nil, err
		}
		for _, r := range list {
			if keep != nil && !keep(r) {
				after = r.Seq
				continue
			}
			if len(items) == size {
				data, _ := json.Marshal(pageToken{k.name + ":" + scope, k.name, after})
				out[q.b.op.Pageable.NextLinkName] = q.nextLink(base64.RawURLEncoding.EncodeToString(data))
				out[q.b.op.Pageable.ItemName] = items
				return 200, out, nil
			}
			items, after = append(items, show(r)), r.Seq
		}
		if len(list) <= size {
			out[q.b.op.Pageable.ItemName] = items
			return 200, out, nil
		}
	}
}

// position reads the $skiptoken of a list, bound to its scope and type.
func (q *request) position(scope, kind string) (int64, error) {
	if q.token == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(q.token)
	var token pageToken
	if err != nil || json.Unmarshal(raw, &token) != nil || token.Scope != scope || token.Type != kind {
		return 0, fail(400, "InvalidSkipToken", "The $skiptoken is invalid for this list operation.")
	}
	return token.After, nil
}
