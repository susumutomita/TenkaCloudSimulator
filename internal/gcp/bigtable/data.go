package bigtable

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Limits of Bigtable.
const (
	maxKey       = 4 << 10
	maxQualifier = 16 << 10
)

// Local bounds of rows. Bigtable allows 256 MB in a row.
const (
	maxRowCells  = 5_000
	maxRowBytes  = 4 << 20
	maxMutations = 5_000
	maxEntries   = 1_000    // of mutateRows
	maxLoaded    = 16 << 20 // bytes of the rows that one request changes
	maxStorage   = 32 << 20 // bytes of the cells of all tables
	maxSpans     = 2_000    // row keys and ranges of a request
	maxReply     = 8 << 20  // bytes of the reply of readRows
	readAhead    = 1 << 20  // bytes that readRows takes from the database at once
	sampleEvery  = 1 << 20  // bytes between the keys of sampleRowKeys
	cellOverhead = 128      // bytes that a cell costs beside its content
)

// cellCost is cell.cost in SQL.
var cellCost = fmt.Sprintf("(length(key)+length(family)+length(qualifier)+length(value)+%d)", cellOverhead)

// blob is a bytes value, which protobuf JSON reads from either base64 alphabet
// with or without padding.
type blob []byte

func (b *blob) UnmarshalJSON(raw []byte) error {
	var text *string
	if json.Unmarshal(raw, &text) != nil || text == nil {
		return jsonwire.Refusal("Row keys, qualifiers and values must be base64 strings.")
	}
	decoded, err := base64.RawStdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/", "\n", "!", "\r", "!").Replace(strings.TrimRight(*text, "=")))
	if err != nil {
		return jsonwire.Refusal(fmt.Sprintf("%.32q is not base64. Row keys, qualifiers and values are bytes and must be base64 strings.", *text))
	}
	*b = decoded
	return nil
}

// encode writes a bytes value.
var encode = base64.StdEncoding.EncodeToString

// cell is one version of a column. The cells of a row are sorted by compare.
type cell struct {
	family           string
	qualifier, value []byte
	stamp            int64
}

func (c cell) cost(key string) int64 {
	return int64(len(key) + len(c.family) + len(c.qualifier) + len(c.value) + cellOverhead)
}

func (c cell) sameColumn(o cell) bool {
	return c.family == o.family && bytes.Equal(c.qualifier, o.qualifier)
}

// compare is the order of cells in a row: the column, then the newest first.
func (c cell) compare(o cell) int {
	return cmp.Or(strings.Compare(c.family, o.family), bytes.Compare(c.qualifier, o.qualifier), cmp.Compare(o.stamp, c.stamp))
}

// dropCells deletes the cells of a table that meet a condition.
func dropCells(tx *sql.Tx, table int64, condition string, args ...any) error {
	if _, err := tx.Exec("DELETE FROM gcp_bigtable_cells WHERE "+condition+" AND tbl=?", append(args, table)...); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE gcp_bigtable_resources SET bytes=(SELECT coalesce(sum("+cellCost+"),0) FROM gcp_bigtable_cells WHERE tbl=seq) WHERE seq=?", table)
	return err
}

// target is what every data request names beside the path.
type target struct{ tableName, appProfileID string }

// open reads the table in the path for a request through an app profile.
func (e *Engine) open(tx *sql.Tx, q *request, t target, transactional bool) (resource[table], error) {
	if err := same("tableName", t.tableName, e.full(q.name)); err != nil {
		return resource[table]{}, err
	}
	owner, _, _ := strings.Cut(q.name, "/tables/")
	profile, err := find[appProfile](e, tx, owner+"/appProfiles/"+cmp.Or(t.appProfileID, "default"))
	if err != nil {
		return resource[table]{}, err
	}
	if single := profile.spec.SingleCluster; transactional && (single == nil || !single.AllowTransactionalWrites) {
		return resource[table]{}, failedPrecondition("The app profile does not allow single-row transactions. They need singleClusterRouting with allowTransactionalWrites.")
	}
	return find[table](e, tx, q.name)
}

func acceptKey(key string) error {
	if key == "" || len(key) > maxKey {
		return invalid("A row key must have 1 to 4096 bytes.")
	}
	return nil
}

// row is a row that a request changes.
type row struct {
	stored []cell // as in the database
	cells  []cell // without garbage, and then as changed
}

// changeRows reads the rows of the keys, lets work change their cells with no
// transaction open, and stores all changes in one transaction. The request
// holds Engine.changes, so no row can change in between.
func (e *Engine) changeRows(q *request, to target, transactional bool, keys []string, work func(*table, map[string]*row, int64) error) error {
	now := e.now()
	rows := map[string]*row{}
	var t resource[table]
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		if t, err = e.open(tx, q, to, transactional); err != nil {
			return err
		}
		loaded := 0
		for _, key := range keys {
			if err := acceptKey(key); err != nil {
				return err
			}
			if rows[key] != nil {
				continue
			}
			r := &row{}
			if _, err := scan(q.ctx, tx, t.seq, keySpan([]byte(key)), func(_ string, c cell) bool {
				r.stored = append(r.stored, c)
				loaded += int(c.cost(key))
				return loaded <= maxLoaded
			}); err != nil {
				return err
			}
			if loaded > maxLoaded {
				return exhausted("The rows of this request hold more than 16 MiB. Send fewer entries at once.")
			}
			r.cells = t.spec.live(r.stored, now)
			rows[key] = r
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := work(&t.spec, rows, now); err != nil {
		return err
	}
	return e.transact(q.ctx, func(tx *sql.Tx) error { return e.store(tx, t.seq, rows) })
}

// store writes the cells of rows that differ from the stored ones.
func (e *Engine) store(tx *sql.Tx, table int64, rows map[string]*row) error {
	drop, err := tx.Prepare("DELETE FROM gcp_bigtable_cells WHERE tbl=? AND key=? AND family=? AND qualifier=? AND stamp=?")
	if err != nil {
		return err
	}
	defer drop.Close()
	set, err := tx.Prepare("INSERT OR REPLACE INTO gcp_bigtable_cells(tbl, key, family, qualifier, stamp, value) VALUES(?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer set.Close()
	grown := int64(0)
	for key, r := range rows {
		old := r.stored
		remove := func(c cell) error {
			grown -= c.cost(key)
			_, err := drop.Exec(table, []byte(key), c.family, c.qualifier, c.stamp)
			return err
		}
		for _, c := range r.cells {
			for len(old) > 0 && old[0].compare(c) < 0 {
				if err := remove(old[0]); err != nil {
					return err
				}
				old = old[1:]
			}
			if len(old) > 0 && old[0].compare(c) == 0 {
				before := old[0]
				if old = old[1:]; bytes.Equal(before.value, c.value) {
					continue
				}
				grown -= before.cost(key)
			}
			grown += c.cost(key)
			if _, err := set.Exec(table, []byte(key), c.family, c.qualifier, c.stamp, c.value); err != nil {
				return err
			}
		}
		for _, c := range old {
			if err := remove(c); err != nil {
				return err
			}
		}
	}
	var total int64
	if _, err := tx.Exec("UPDATE gcp_bigtable_resources SET bytes=bytes+? WHERE seq=?", grown, table); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT sum(bytes) FROM gcp_bigtable_resources WHERE project=?", e.config.Project).Scan(&total); err != nil {
		return err
	}
	if grown > 0 && total > maxStorage {
		return exhausted("The simulator stores at most 32 MiB in all Bigtable tables, with 128 bytes for each cell. Delete rows or a table first.")
	}
	return nil
}

// timeRange is a TimestampRange. An end of 0 is no end.
type timeRange struct {
	Start jsonwire.Int64 `json:"startTimestampMicros,omitempty"`
	End   jsonwire.Int64 `json:"endTimestampMicros,omitempty"`
}

func (t *timeRange) accept() error {
	if t.Start < 0 || t.End < 0 || t.End != 0 && t.End < t.Start {
		return invalid("A timestamp range must not be negative or end before it starts.")
	}
	return nil
}

func (t *timeRange) holds(stamp int64) bool {
	return stamp >= int64(t.Start) && (t.End == 0 || stamp < int64(t.End))
}

// mutation is a Mutation of the kinds that change cells of raw bytes.
type mutation struct {
	SetCell *struct {
		Family    string         `json:"familyName"`
		Qualifier blob           `json:"columnQualifier"`
		Stamp     jsonwire.Int64 `json:"timestampMicros"`
		Value     blob           `json:"value"`
	} `json:"setCell"`
	DeleteFromColumn *struct {
		Family    string     `json:"familyName"`
		Qualifier blob       `json:"columnQualifier"`
		Range     *timeRange `json:"timeRange"`
	} `json:"deleteFromColumn"`
	DeleteFromFamily *struct {
		Family string `json:"familyName"`
	} `json:"deleteFromFamily"`
	DeleteFromRow *struct{} `json:"deleteFromRow"`
}

// mutate returns the cells of a row after mutations in their order, or the
// first refusal. It leaves the given cells as they are.
func (t *table) mutate(cells []cell, mutations []mutation, now int64) ([]cell, error) {
	cells = slices.Clone(cells)
	for _, m := range mutations {
		if members(m) != 1 {
			return nil, invalid("Each mutation must have one of setCell, deleteFromColumn, deleteFromFamily and deleteFromRow.")
		}
		var family string
		doomed := func(cell) bool { return true }
		switch {
		case m.SetCell != nil:
			family = m.SetCell.Family
		case m.DeleteFromFamily != nil:
			family = m.DeleteFromFamily.Family
			doomed = func(c cell) bool { return c.family == family }
		case m.DeleteFromColumn != nil:
			family = m.DeleteFromColumn.Family
			column, times := cell{family: family, qualifier: m.DeleteFromColumn.Qualifier}, m.DeleteFromColumn.Range
			if times == nil {
				times = &timeRange{}
			}
			if err := times.accept(); err != nil {
				return nil, err
			}
			doomed = func(c cell) bool { return c.sameColumn(column) && times.holds(c.stamp) }
		}
		if m.DeleteFromRow == nil {
			if err := t.family(family); err != nil {
				return nil, err
			}
		}
		if m.SetCell == nil {
			cells = slices.DeleteFunc(cells, doomed)
			continue
		}
		stamp := int64(m.SetCell.Stamp)
		if stamp == -1 {
			stamp = now
		}
		if stamp < 0 || stamp%1000 != 0 {
			return nil, invalid("timestampMicros must be -1 for the server time or a multiple of 1000, because tables keep milliseconds.")
		}
		var err error
		if cells, err = put(cells, cell{family, m.SetCell.Qualifier, m.SetCell.Value, stamp}); err != nil {
			return nil, err
		}
	}
	return cells, nil
}

// put adds a cell to sorted cells or replaces the one with its timestamp.
func put(cells []cell, c cell) ([]cell, error) {
	if len(c.qualifier) > maxQualifier {
		return nil, invalid("A column qualifier must have at most 16384 bytes.")
	}
	at, found := slices.BinarySearchFunc(cells, c, cell.compare)
	if found {
		cells[at] = c
		return cells, nil
	}
	return slices.Insert(cells, at, c), nil
}

// keep gives a row its new cells, without the garbage among them.
func (t *table) keep(r *row, key string, cells []cell, now int64) error {
	cells = t.live(cells, now)
	size := int64(0)
	for _, c := range cells {
		size += c.cost(key)
	}
	if len(cells) > maxRowCells || size > maxRowBytes {
		return exhausted("The simulator stores at most 5,000 cells and 4 MiB in a row, with 128 bytes for each cell.")
	}
	r.cells = cells
	return nil
}

func countMutations(lists ...[]mutation) error {
	total := 0
	for _, list := range lists {
		total += len(list)
	}
	if total == 0 || total > maxMutations {
		return invalid("A request must have 1 to " + strconv.Itoa(maxMutations) + " mutations.")
	}
	return nil
}

type mutateRow struct {
	TableName    string     `json:"tableName,omitempty"`
	AppProfileID string     `json:"appProfileId,omitempty"`
	RowKey       blob       `json:"rowKey"`
	Mutations    []mutation `json:"mutations"`
}

func (e *Engine) mutateRow(q *request, m mutateRow) (any, error) {
	if err := countMutations(m.Mutations); err != nil {
		return nil, err
	}
	key := string(m.RowKey)
	return map[string]any{}, e.changeRows(q, target{m.TableName, m.AppProfileID}, false, []string{key}, func(t *table, rows map[string]*row, now int64) error {
		cells, err := t.mutate(rows[key].cells, m.Mutations, now)
		if err != nil {
			return err
		}
		return t.keep(rows[key], key, cells, now)
	})
}

type mutateRows struct {
	TableName    string `json:"tableName,omitempty"`
	AppProfileID string `json:"appProfileId,omitempty"`
	Entries      []struct {
		RowKey    blob       `json:"rowKey"`
		Mutations []mutation `json:"mutations"`
	} `json:"entries"`
}

func (e *Engine) mutateRows(q *request, m mutateRows) (any, error) {
	if len(m.Entries) == 0 || len(m.Entries) > maxEntries {
		return nil, invalid("entries must hold 1 to " + strconv.Itoa(maxEntries) + " entries.")
	}
	keys, all := make([]string, len(m.Entries)), [][]mutation{}
	for i, entry := range m.Entries {
		if len(entry.Mutations) == 0 {
			return nil, invalid("Every entry must have a mutation.")
		}
		keys[i], all = string(entry.RowKey), append(all, entry.Mutations)
	}
	if err := countMutations(all...); err != nil {
		return nil, err
	}
	results := make([]any, len(m.Entries))
	err := e.changeRows(q, target{m.TableName, m.AppProfileID}, false, keys, func(t *table, rows map[string]*row, now int64) error {
		for i, entry := range m.Entries {
			r := rows[keys[i]]
			cells, err := t.mutate(r.cells, entry.Mutations, now)
			if err == nil {
				err = t.keep(r, keys[i], cells, now)
			}
			status := map[string]any{"code": 0}
			if err != nil {
				refusal := refusalOf(err)
				status = map[string]any{"code": refusal.grpc, "message": refusal.message}
			}
			results[i] = map[string]any{"index": strconv.Itoa(i), "status": status}
		}
		return nil
	})
	// The method streams its replies; the REST mapping is an array of them.
	return []any{map[string]any{"entries": results}}, err
}

type checkAndMutateRow struct {
	TableName      string     `json:"tableName,omitempty"`
	AppProfileID   string     `json:"appProfileId,omitempty"`
	RowKey         blob       `json:"rowKey"`
	Predicate      *rowFilter `json:"predicateFilter,omitempty"`
	TrueMutations  []mutation `json:"trueMutations,omitempty"`
	FalseMutations []mutation `json:"falseMutations,omitempty"`
}

func (e *Engine) checkAndMutateRow(q *request, m checkAndMutateRow) (any, error) {
	if err := countMutations(m.TrueMutations, m.FalseMutations); err != nil {
		return nil, err
	}
	key, matched := string(m.RowKey), false
	err := e.changeRows(q, target{m.TableName, m.AppProfileID}, true, []string{key}, func(t *table, rows map[string]*row, now int64) error {
		r := rows[key]
		found, err := (&evaluation{ctx: q.ctx}).row(m.Predicate, key, r.cells)
		if err != nil {
			return err
		}
		// Both lists are checked, so a wrong one does not wait for its turn.
		whenTrue, err := t.mutate(r.cells, m.TrueMutations, now)
		if err != nil {
			return err
		}
		cells, err := t.mutate(r.cells, m.FalseMutations, now)
		if err != nil {
			return err
		}
		if matched = len(found) > 0; matched {
			cells = whenTrue
		}
		return t.keep(r, key, cells, now)
	})
	return map[string]any{"predicateMatched": matched}, err
}

type readModifyWriteRow struct {
	TableName    string `json:"tableName,omitempty"`
	AppProfileID string `json:"appProfileId,omitempty"`
	RowKey       blob   `json:"rowKey"`
	Rules        []struct {
		Family    string          `json:"familyName"`
		Qualifier blob            `json:"columnQualifier"`
		Append    *blob           `json:"appendValue,omitempty"`
		Increment *jsonwire.Int64 `json:"incrementAmount,omitempty"`
	} `json:"rules"`
}

func (e *Engine) readModifyWriteRow(q *request, m readModifyWriteRow) (any, error) {
	if len(m.Rules) == 0 || len(m.Rules) > maxMutations {
		return nil, invalid("rules must hold 1 to " + strconv.Itoa(maxMutations) + " rules.")
	}
	key, changed := string(m.RowKey), []cell{}
	err := e.changeRows(q, target{m.TableName, m.AppProfileID}, true, []string{key}, func(t *table, rows map[string]*row, now int64) error {
		cells, grown := slices.Clone(rows[key].cells), 0
		for _, rule := range m.Rules {
			if (rule.Append == nil) == (rule.Increment == nil) {
				return invalid("Each rule must have either appendValue or incrementAmount.")
			}
			if err := t.family(rule.Family); err != nil {
				return err
			}
			next := cell{family: rule.Family, qualifier: rule.Qualifier, stamp: now}
			// The latest cell is the first of its column.
			at, _ := slices.BinarySearchFunc(cells, cell{family: rule.Family, qualifier: rule.Qualifier, stamp: 1<<63 - 1}, cell.compare)
			var latest []byte
			if at < len(cells) && cells[at].sameColumn(next) {
				latest, next.stamp = cells[at].value, max(now, cells[at].stamp)
			}
			if rule.Append != nil {
				if grown += len(latest) + len(*rule.Append); grown > maxLoaded {
					return exhausted("The rules of this request write more than 16 MiB.")
				}
				next.value = slices.Concat(latest, *rule.Append)
			} else {
				if len(latest) != 0 && len(latest) != 8 {
					return failedPrecondition("incrementAmount needs a value of 8 bytes, a big-endian signed integer.")
				}
				sum := uint64(*rule.Increment)
				if len(latest) == 8 {
					sum += binary.BigEndian.Uint64(latest)
				}
				next.value = binary.BigEndian.AppendUint64(nil, sum)
			}
			var err error
			if cells, err = put(cells, next); err != nil {
				return err
			}
			if changed, err = put(changed, next); err != nil {
				return err
			}
		}
		return t.keep(rows[key], key, cells, now)
	})
	return map[string]any{"row": tree(key, changed)}, err
}

// tree is a Row with sorted cells.
func tree(key string, cells []cell) map[string]any {
	type leaf = map[string]any
	families := []leaf{}
	for i, c := range cells {
		if i == 0 || c.family != cells[i-1].family {
			families = append(families, leaf{"name": c.family, "columns": []leaf{}})
		}
		family := families[len(families)-1]
		columns := family["columns"].([]leaf)
		if len(columns) == 0 || !c.sameColumn(cells[i-1]) {
			columns = append(columns, leaf{"qualifier": encode(c.qualifier), "cells": []leaf{}})
			family["columns"] = columns
		}
		column := columns[len(columns)-1]
		column["cells"] = append(column["cells"].([]leaf), leaf{"timestampMicros": strconv.FormatInt(c.stamp, 10), "value": encode(c.value)})
	}
	return leaf{"key": encode([]byte(key)), "families": families}
}

// query selects the cells of a span of rows of a table in their order. Both
// ends are bounds of the primary key, so no other row is read.
func (s span) query(table int64) (string, []any) {
	bounds, args := "key>=?", []any{table, s.low}
	if !s.endless {
		bounds, args = bounds+" AND key<?", append(args, s.high)
	}
	return "SELECT key, family, qualifier, stamp, value FROM gcp_bigtable_cells WHERE tbl=? AND " + bounds + " ORDER BY key, family, qualifier, stamp DESC", args
}

// scan gives take the cells of a span of rows in their order until it returns
// false. It reports if it reached the end of the span.
func scan(ctx context.Context, tx *sql.Tx, table int64, s span, take func(string, cell) bool) (bool, error) {
	query, args := s.query(table)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var c cell
		if err := rows.Scan(&key, &c.family, &c.qualifier, &c.stamp, &c.value); err != nil {
			return false, err
		}
		if !take(key, c) {
			return false, nil
		}
	}
	return true, rows.Err()
}

func (e *Engine) sampleRowKeys(q *request) (any, error) {
	samples := []any{}
	return &samples, e.transact(q.ctx, func(tx *sql.Tx) error {
		t, err := e.open(tx, q, target{appProfileID: q.query.Get("appProfileId")}, false)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT key, sum("+cellCost+") FROM gcp_bigtable_cells WHERE tbl=? GROUP BY key ORDER BY key", t.seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		before, last := int64(0), int64(0) // bytes before this row and before the last sample
		sample := func(key []byte) {
			samples, last = append(samples, map[string]any{"rowKey": encode(key), "offsetBytes": strconv.FormatInt(before, 10)}), before
		}
		for rows.Next() {
			var key []byte
			var size int64
			if err := rows.Scan(&key, &size); err != nil {
				return err
			}
			if before-last >= sampleEvery {
				sample(key)
			}
			before += size
		}
		sample([]byte{}) // the end of the table
		return rows.Err()
	})
}
