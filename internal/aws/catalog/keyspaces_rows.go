package catalog

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// The rows of the tables. owner is the sequence number of the table's catalog
// row, which no other resource ever gets, and the trigger removes the rows
// with that row, whichever operation deletes it. pk and ck are the partition
// key and the clustering columns, encoded so that their bytes compare in the
// order of the table.
const keyspacesRowSchema = `CREATE TABLE IF NOT EXISTS aws_catalog_keyspaces_rows(
 id INTEGER PRIMARY KEY, owner INTEGER NOT NULL, pk BLOB NOT NULL, ck BLOB NOT NULL,
 data BLOB NOT NULL, expires INTEGER, size INTEGER NOT NULL, UNIQUE(owner, pk, ck));
CREATE INDEX IF NOT EXISTS aws_catalog_keyspaces_rows_size ON aws_catalog_keyspaces_rows(owner, size);
CREATE INDEX IF NOT EXISTS aws_catalog_keyspaces_rows_expiry ON aws_catalog_keyspaces_rows(expires) WHERE expires IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS aws_catalog_keyspaces_rows_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='keyspaces' AND OLD.kind='table'
BEGIN DELETE FROM aws_catalog_keyspaces_rows WHERE owner=OLD.seq; END;`

// Quotas of the developer guide ("Quotas for Amazon Keyspaces" and its pages
// on batches and Time to Live).
const (
	cqlMaxRow          = 1 << 20
	cqlMaxPartitionKey = 2048
	cqlMaxClustering   = 850
	cqlMaxColumns      = 225 // regular columns that one statement writes
	cqlMaxColumnsTTL   = 166
	cqlMaxLogged       = 100 // statements of a batch
	cqlMaxUnlogged     = 30
	cqlMaxRangeDelete  = 1000 // rows
	cqlMaxTTL          = 630_720_000
	cqlPageBytes       = 1 << 20 // read for one page
)

// Simulator limits.
const (
	cqlTableRows   = 10_000
	cqlTableBytes  = 16 << 20
	cqlStoredRows  = 40_000 // all tables together
	cqlStoredBytes = 64 << 20
	cqlMaxWork     = 32 << 20 // bytes of rows that one statement or batch reads and writes
	cqlPageRows    = 5000
)

type cqlColumn struct {
	name  string
	t     *cqlType
	kind  string // partition_key, clustering, static or regular
	desc  bool
	key   int       // the position in the primary key, or -1
	index int       // the position in the stored schema, which only grows at its end
	at    *cqlTable // of a bind marker of a batch, whose statements have tables of their own
}

type cqlTable struct {
	keyspace, name  string
	row             row            // without its document
	seconds         int64          // the default Time to Live
	ttl             bool           // rows may have a Time to Live of their own
	stamped         bool           // with client-side timestamps
	columns         []cqlColumn    // as SELECT * returns them, the primary key first
	places          map[string]int // of the columns
	keys, partition int            // columns of the primary key, and of the partition key
	nodes           int            // of all types
	system          *cqlSystemTable
}

func (t *cqlTable) column(name string) (*cqlColumn, error) {
	i, ok := t.places[name]
	if !ok {
		return nil, cqlInvalid("Undefined column name %.200q in table %s.%s", name, t.keyspace, t.name)
	}
	return &t.columns[i], nil
}

// arrange puts the columns in their order.
func (t *cqlTable) arrange() {
	rank := func(c cqlColumn) int {
		switch {
		case c.key >= 0:
			return c.key
		case c.kind == "static":
			return t.keys
		}
		return t.keys + 1
	}
	if t.system == nil {
		slices.SortFunc(t.columns, func(a, b cqlColumn) int { return cmp.Or(rank(a)-rank(b), strings.Compare(a.name, b.name)) })
	}
	t.places = make(map[string]int, len(t.columns))
	for i, c := range t.columns {
		t.places[c.name] = i
	}
}

// cqlTableOf reads the schema of a stored table.
func cqlTableOf(r row, types *cqlTypes) (*cqlTable, error) {
	seconds, _ := r.Document["defaultTimeToLive"].(json.Number)
	ttl, _ := r.Document["ttl"].(map[string]any)
	stamps, _ := r.Document["clientSideTimestamps"].(map[string]any)
	schema, _ := r.Document["schemaDefinition"].(map[string]any)
	r.Document, r.Tags = nil, nil // many times the size of what a statement needs of them
	t := &cqlTable{keyspace: r.Parent, name: r.Name, row: r, stamped: stamps["status"] == "ENABLED"}
	t.seconds, _ = seconds.Int64()
	t.ttl = t.seconds > 0 || ttl["status"] == "ENABLED"
	place := map[string]cqlColumn{}
	names := func(member, kind string) {
		entries, _ := schema[member].([]any)
		for _, item := range entries {
			entry, _ := item.(map[string]any)
			c := cqlColumn{kind: kind, key: -1, desc: entry["orderBy"] == "DESC"}
			if kind != "static" {
				c.key = len(place)
			}
			place[strings.ToLower(dataText(entry["name"]))] = c
		}
	}
	names("partitionKeys", "partition_key")
	t.partition = len(place)
	names("clusteringKeys", "clustering")
	t.keys = len(place)
	names("staticColumns", "static")
	columns, _ := schema["allColumns"].([]any)
	t.columns = make([]cqlColumn, 0, len(columns))
	for i, item := range columns {
		column, _ := item.(map[string]any)
		c, placed := place[strings.ToLower(dataText(column["name"]))]
		if !placed {
			c = cqlColumn{kind: "regular", key: -1}
		}
		c.name, c.index = dataText(column["name"]), i
		var err error
		if c.t, err = types.parse(dataText(column["type"])); err != nil {
			return nil, err
		}
		if c.key >= 0 && (c.t.name == "counter" || c.t.items != nil && !c.t.frozen && c.t.id != cqlTuple) {
			return nil, cqlUnreadable("The key column %s of %s.%s has the type %s, which cannot be in a key.", c.name, t.keyspace, t.name, c.t)
		}
		t.columns = append(t.columns, c)
		if t.nodes += c.t.nodes; t.nodes > cqlMaxTypeNodes {
			break
		}
	}
	if t.nodes > cqlMaxTypeNodes || t.partition == 0 {
		return nil, cqlUnreadable("The simulator cannot read the schema of %s.%s.", t.keyspace, t.name)
	}
	t.arrange()
	return t, nil
}

// cqlPlan is a statement that was checked against the schema and that the
// identity may run.
type cqlPlan struct {
	*cqlStatement
	at    *cqlTable
	parts []*cqlPlan
	cqlNotes
	answer []cqlColumn // of the rows that a SELECT returns
	picked []cqlPicked
	key    []*cqlTerm // the values of the first columns of the primary key
	ranged [2]*cqlRelation
	back   bool         // against the order of the table
	writes []*cqlColumn // of sets
	tests  []*cqlColumn // of conditions
}

type cqlPicked struct {
	*cqlColumn
	ttl bool
}

// cqlPlanner checks the statements of one request.
type cqlPlanner struct {
	s        *cqlSession
	q        *request
	keyspace string // that the connection uses
	tables   map[string]*cqlTable
}

// table authorizes the action on a table and reads its schema, once.
func (p *cqlPlanner) table(action string, s *cqlStatement) (*cqlTable, error) {
	keyspace := cmp.Or(s.keyspace, p.keyspace)
	if keyspace == "" {
		return nil, cqlInvalid("No keyspace has been specified. USE a keyspace, or explicitly specify keyspace.tablename")
	}
	if !cqlName.MatchString(keyspace) || !cqlName.MatchString(s.table) {
		return nil, cqlInvalid("Keyspace and table names have 1 to 48 letters, digits and underscores.")
	}
	known := action + " " + keyspace + "." + s.table
	if t := p.tables[known]; t != nil {
		return t, nil
	}
	if err := cqlAllow(p.q, action, p.q.keyspacesTableARN(keyspace, s.table)); err != nil {
		return nil, err
	}
	var t *cqlTable
	if slices.Contains(keyspacesSystem, keyspace) {
		if action != "Select" {
			return nil, &cqlError{code: 0x2100, text: "The keyspace " + keyspace + " can only be read."}
		}
		t = cqlSystemTables[keyspace+"."+s.table]
	} else {
		err := p.s.look(func(tx querier, of func(string) *cqlTypes) error {
			r, err := p.s.stored(tx, "table", keyspace, s.table)
			if err != nil {
				return err
			}
			types := of(keyspace)
			types.parts = 0
			if t, err = cqlTableOf(r, types); err != nil {
				return err
			}
			return p.s.keep(types.parts * 2 * cqlPerTerm) // a column has one at least
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if t == nil {
		return nil, cqlInvalid("unconfigured table %s.%s", keyspace, s.table)
	}
	p.tables[known] = t
	return t, nil
}

// plan checks a statement on a table. marks has a place for each bind marker.
func (p *cqlPlanner) plan(s *cqlStatement, marks []cqlColumn) (*cqlPlan, error) {
	out := &cqlPlan{cqlStatement: s, cqlNotes: cqlNotes{marks: marks}}
	if s.verb == "BATCH" {
		if most := map[bool]int{true: cqlMaxUnlogged, false: cqlMaxLogged}[s.unlogged]; len(s.parts) > most {
			return nil, cqlInvalid("A batch has at most %d statements, or %d when it is unlogged.", cqlMaxLogged, cqlMaxUnlogged)
		}
		next := 0
		for _, part := range s.parts {
			planned, err := p.plan(part, marks)
			if err != nil {
				return nil, err
			}
			for ; next < len(marks) && marks[next].t != nil; next++ {
				marks[next].at = planned.at
			}
			out.parts = append(out.parts, planned)
		}
		return out, nil
	}
	action := "Modify"
	if s.verb == "SELECT" {
		action = "Select"
	}
	var err error
	if out.at, err = p.table(action, s); err != nil {
		return nil, err
	}
	steps := []func() error{out.restrict, out.pick, out.write, out.finish}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return out, p.s.keep(out.omitted * cqlPerOmitted)
}

var errCQLFilter = cqlInvalid("Cannot execute this query as it might involve data filtering and thus may have unpredictable performance: name all columns of the partition key, then clustering columns in their order, with = and at last with a range. The simulator does not support ALLOW FILTERING.")

// restrict finds the primary key that a WHERE clause names: equal values for
// its first columns, and a range of the clustering column after them.
func (p *cqlPlan) restrict() error {
	of := map[int][]*cqlRelation{}
	for i := range p.where {
		r := &p.where[i]
		c, err := p.at.column(r.column)
		if err != nil {
			return err
		}
		if c.key < 0 || r.op == "!=" {
			return errCQLFilter
		}
		if err := c.t.assign(r.term, c.name, &p.cqlNotes); err != nil {
			return err
		}
		of[c.key] = append(of[c.key], r)
	}
	used := 0
	for i := 0; i < p.at.keys && len(of[i]) == 1 && of[i][0].op == "="; i++ {
		p.key = append(p.key, of[i][0].term)
		used++
	}
	if last := len(p.key); last >= p.at.partition {
		for _, r := range of[last] {
			side := map[byte]int{'>': 0, '<': 1}[r.op[0]]
			if r.op == "=" || p.ranged[side] != nil {
				return cqlInvalid("More than one restriction was found for the same side of %s.", r.column)
			}
			p.ranged[side] = r
			used++
		}
	}
	if used != len(p.where) || used > 0 && len(p.key) < p.at.partition {
		return errCQLFilter
	}
	return nil
}

// pick resolves the columns and the order of a SELECT.
func (p *cqlPlan) pick() error {
	if p.verb != "SELECT" {
		return nil
	}
	if p.count {
		name := cmp.Or(p.selected[0].alias, "count")
		p.answer = []cqlColumn{{name: name, t: &cqlType{id: cqlScalars["bigint"], name: "bigint"}}}
	} else if len(p.selected) == 0 {
		p.answer = p.at.columns
		for i := range p.at.columns {
			p.picked = append(p.picked, cqlPicked{cqlColumn: &p.at.columns[i]})
		}
	}
	seen := map[cqlPicked]bool{}
	for _, item := range p.selected {
		if p.count {
			break
		}
		c, err := p.at.column(item.column)
		if err != nil {
			return err
		}
		picked, shown := cqlPicked{c, item.ttl}, *c
		if item.ttl {
			if c.key >= 0 || c.t.items != nil && !c.t.frozen {
				return cqlInvalid("Cannot use selection function ttl on the column %s.", c.name)
			}
			shown = cqlColumn{name: "ttl(" + c.name + ")", t: &cqlType{id: cqlScalars["int"], name: "int"}}
		}
		if seen[picked] {
			return cqlInvalid("The simulator returns the column %s once only.", c.name)
		}
		seen[picked] = true
		shown.name = cmp.Or(item.alias, shown.name)
		p.answer, p.picked = append(p.answer, shown), append(p.picked, picked)
	}
	if len(p.order) > 0 && len(p.key) < p.at.partition {
		return cqlInvalid("ORDER BY is only supported when the partition key is restricted by an EQ or an IN.")
	}
	// Columns with one value do not decide the order, as in Cassandra.
	next := p.at.partition
	for i, r := range p.order {
		c, err := p.at.column(r.column)
		if err != nil {
			return err
		}
		for next < c.key && next < len(p.key) {
			next++
		}
		// "If you don't specify the sort order in the query statement, the default
		// ordering of the clustering column is used."
		// https://docs.aws.amazon.com/keyspaces/latest/devguide/ordering-results.html
		back := r.op != "" && (r.op == "DESC") != c.desc
		if c.key != next || i > 0 && back != p.back {
			return cqlInvalid("ORDER BY follows the clustering order of the table, or its reverse for every column.")
		}
		p.back = back
		next++
	}
	return nil
}

// write resolves the columns that a statement writes.
func (p *cqlPlan) write() error {
	key := make([]*cqlTerm, p.at.keys)
	regular := 0
	for _, set := range p.sets {
		c, err := p.at.column(set.column)
		if err != nil {
			return err
		}
		switch {
		case slices.Contains(p.writes, c) || c.key >= 0 && key[c.key] != nil:
			return cqlInvalid("The column %s is written twice.", c.name)
		case c.key >= 0 && p.verb != "INSERT":
			return cqlInvalid("PRIMARY KEY part %s found in SET or DELETE part", c.name)
		case c.kind == "static" || c.t.name == "counter":
			return cqlInvalid("The simulator does not write the column %s: it has no static columns and no counters.", c.name)
		}
		if set.term != nil {
			if err := c.t.assign(set.term, c.name, &p.cqlNotes); err != nil {
				return err
			}
		}
		if c.key >= 0 {
			key[c.key] = set.term
			continue
		}
		regular++
		p.writes = append(p.writes, c)
	}
	if p.verb == "INSERT" {
		if i := slices.Index(key, nil); i >= 0 {
			return cqlInvalid("Some partition key or clustering columns are missing: %s", p.at.columns[i].name)
		}
		p.key = key
		p.sets = slices.DeleteFunc(slices.Clone(p.sets), func(r cqlRelation) bool {
			c, _ := p.at.column(r.column)
			return c.key >= 0
		})
	}
	most := cqlMaxColumns
	if p.ttl != nil || p.at.seconds > 0 {
		most = cqlMaxColumnsTTL
	}
	if p.verb != "DELETE" && regular > most {
		return cqlInvalid("One statement writes at most %d regular columns of this table.", most)
	}
	return nil
}

// finish checks what a write needs beside its columns.
func (p *cqlPlan) finish() error {
	integer := &cqlType{id: cqlScalars["int"], name: "int"}
	for _, option := range []struct {
		name string
		term *cqlTerm
	}{{"[limit]", p.limit}, {"[ttl]", p.ttl}} {
		if option.term != nil {
			if err := integer.assign(option.term, option.name, &p.cqlNotes); err != nil {
				return err
			}
		}
	}
	if p.verb == "SELECT" {
		return nil
	}
	if p.at.stamped {
		return cqlInvalid("The simulator does not write to tables with client-side timestamps.")
	}
	if p.ttl != nil && !p.at.ttl {
		return cqlInvalid("Time to Live is not enabled for %s.%s: call UpdateTable with ttl ENABLED first.", p.at.keyspace, p.at.name)
	}
	single := p.verb != "DELETE" || len(p.sets) > 0 || p.exists || len(p.conditions) > 0
	if len(p.key) < p.at.partition || single && len(p.key) < p.at.keys {
		return cqlInvalid("Some partition key or clustering columns are missing: %s", p.at.columns[len(p.key)].name)
	}
	for _, r := range p.conditions {
		c, err := p.at.column(r.column)
		if err != nil {
			return err
		}
		if c.key >= 0 || c.kind == "static" || c.t.items != nil && r.op != "=" && r.op != "!=" {
			return cqlInvalid("The simulator does not support the condition on %s.", c.name)
		}
		if err := c.t.assign(r.term, c.name, &p.cqlNotes); err != nil {
			return err
		}
		p.tests = append(p.tests, c)
	}
	return nil
}

// cqlSpan is the part of a table that a statement names: one partition and the
// clustering columns from low to high, or the whole table when pk is nil.
type cqlSpan struct {
	pk, low, high []byte
	values        [][]byte // of the primary key, as far as it is named
}

// cqlAfter is the first key behind all keys that start with key. A part of a
// key starts with 1, so such a key exists; behind the empty one there is none.
func cqlAfter(key []byte) []byte {
	key = slices.Clone(key)
	for i := len(key) - 1; i >= 0; i-- {
		if key[i]++; key[i] != 0 {
			return key[:i+1]
		}
	}
	return nil
}

// place encodes one column of a primary key.
func (c *cqlColumn) place(value []byte) []byte {
	part := c.t.order([]byte{1}, value)
	for i := 1; c.desc && i < len(part); i++ {
		part[i] = ^part[i]
	}
	return part
}

func (p *cqlPlan) span(env *cqlEnv) (*cqlSpan, error) {
	if len(p.key) == 0 {
		return &cqlSpan{}, nil
	}
	s := &cqlSpan{pk: []byte{}, low: []byte{}}
	var sizes [2]int
	// value checks the size of the key before anything is made from it.
	value := func(i int, term *cqlTerm) ([]byte, error) {
		c, side := &p.at.columns[i], 0
		if i >= p.at.partition {
			side = 1
		}
		value, err := c.t.value(term, env)
		if err == nil && value == nil {
			err = cqlInvalid("Invalid null value for the key column %s", c.name)
		}
		if sizes[side] += len(value); err == nil && (sizes[0] > cqlMaxPartitionKey || sizes[1] > cqlMaxClustering) {
			err = cqlInvalid("A partition key has at most %d bytes and the clustering columns have at most %d.", cqlMaxPartitionKey, cqlMaxClustering)
		}
		return value, err
	}
	for i, term := range p.key {
		v, err := value(i, term)
		if err != nil {
			return nil, err
		}
		s.values = append(s.values, v)
		if part := p.at.columns[i].place(v); i < p.at.partition {
			s.pk = append(s.pk, part...)
		} else {
			s.low = append(s.low, part...)
		}
	}
	if sizes[0] == 0 {
		return nil, cqlInvalid("Key may not be empty")
	}
	before, named := s.low, sizes[1]
	s.high = cqlAfter(before)
	for _, r := range p.ranged {
		if r == nil {
			continue
		}
		c := &p.at.columns[len(p.key)]
		sizes[1] = named
		v, err := value(len(p.key), r.term)
		if err != nil {
			return nil, err
		}
		edge := slices.Concat(before, c.place(v))
		// A value itself is in the range with <= and >=. A descending column
		// stores the larger values first.
		if upper := (r.op[0] == '<') != c.desc; upper == (len(r.op) == 2) {
			edge = cqlAfter(edge)
		}
		if (r.op[0] == '<') != c.desc {
			s.high = edge
		} else {
			s.low = edge
		}
	}
	return s, nil
}

// cqlRow is one row. The values of its primary key come from its keys.
type cqlRow struct {
	marked  bool  // INSERT wrote it, so it exists without a regular column
	expires int64 // when the mark ends, 0 for never
	keys    [][]byte
	cells   map[int]cqlCell // by the index of the column
}

type cqlCell struct {
	expires int64 // in seconds, 0 for never
	value   []byte
}

func cqlLive(expires, now int64) bool { return expires == 0 || expires > now }

// prune removes what expired and tells whether the row still exists.
func (r *cqlRow) prune(now int64) bool {
	r.marked = r.marked && cqlLive(r.expires, now)
	maps.DeleteFunc(r.cells, func(_ int, c cqlCell) bool { return !cqlLive(c.expires, now) })
	return r.marked || len(r.cells) > 0
}

// end is when the last part of the row expires, nil for never.
func (r *cqlRow) end() any {
	ends := []int64{}
	if r.marked {
		ends = append(ends, r.expires)
	}
	for _, cell := range r.cells {
		ends = append(ends, cell.expires)
	}
	if slices.Contains(ends, 0) {
		return nil
	}
	return slices.Max(ends)
}

func (r *cqlRow) encode() []byte {
	out := binary.AppendUvarint([]byte{map[bool]byte{true: 1}[r.marked]}, uint64(r.expires))
	add := func(b []byte) { out = append(binary.AppendUvarint(out, uint64(len(b))), b...) }
	for _, value := range r.keys {
		add(value)
	}
	for _, index := range slices.Sorted(maps.Keys(r.cells)) {
		out = binary.AppendUvarint(out, uint64(index))
		out = binary.AppendUvarint(out, uint64(r.cells[index].expires))
		add(r.cells[index].value)
	}
	return out
}

var errCQLStored = errors.New("a stored row of a table is damaged")

func (t *cqlTable) decode(data []byte) (*cqlRow, error) {
	bad := false
	number := func() int64 {
		n, width := binary.Uvarint(data)
		if width <= 0 {
			bad, data = true, nil
			return 0
		}
		data = data[width:]
		return int64(n)
	}
	value := func() []byte {
		n := number()
		if n < 0 || n > int64(len(data)) {
			bad = true
			return nil
		}
		taken := data[:n:n]
		data = data[n:]
		return taken
	}
	r := &cqlRow{cells: map[int]cqlCell{}}
	r.marked = number() == 1
	r.expires = number()
	for range t.keys {
		r.keys = append(r.keys, value())
	}
	for len(data) > 0 && !bad {
		index, expires := number(), number()
		r.cells[int(index)] = cqlCell{expires, value()}
	}
	if bad {
		return nil, errCQLStored
	}
	return r, nil
}

// cqlCursor is the last row of a page.
type cqlCursor struct {
	left   int64 // rows that LIMIT still allows, 0 without one
	pk, ck []byte
}

func (c *cqlCursor) encode() []byte {
	out := binary.AppendUvarint(nil, uint64(c.left))
	return append(append(binary.AppendUvarint(out, uint64(len(c.pk))), c.pk...), c.ck...)
}

func cqlCursorFrom(b []byte) (*cqlCursor, error) {
	left, width := binary.Uvarint(b)
	if width > 0 {
		b = b[width:]
		if size, wide := binary.Uvarint(b); wide > 0 && size <= uint64(len(b)-wide) && int64(left) >= 0 {
			return &cqlCursor{int64(left), b[wide : wide+int(size) : wide+int(size)], append([]byte{}, b[wide+int(size):]...)}, nil
		}
	}
	return nil, cqlInvalid("Invalid value for the paging state")
}

// condition is the span in SQL.
func (t *cqlTable) condition(s *cqlSpan, now int64) (string, []any) {
	where, args := "owner=? AND (expires IS NULL OR expires>?)", []any{t.row.Seq, now}
	if s.pk != nil {
		where, args = where+" AND pk=? AND ck>=?", append(args, s.pk, s.low)
		if s.high != nil {
			where, args = where+" AND ck<?", append(args, s.high)
		}
	}
	return where, args
}

// scan visits the rows of a span after the cursor, until visit says stop.
func (t *cqlTable) scan(tx *sql.Tx, late func() error, s *cqlSpan, back bool, from *cqlCursor, now int64, visit func(pk, ck []byte, size int, r *cqlRow) bool) error {
	where, args := t.condition(s, now)
	order := " ORDER BY pk, ck"
	if back {
		order = " ORDER BY pk DESC, ck DESC"
	}
	if from != nil {
		where, args = where+" AND (pk, ck) "+map[bool]string{true: "<", false: ">"}[back]+" (?, ?)", append(args, from.pk, from.ck)
	}
	rows, err := tx.Query("SELECT pk, ck, data FROM aws_catalog_keyspaces_rows WHERE "+where+order, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pk, ck, data []byte
		if err := cmp.Or(late(), rows.Scan(&pk, &ck, &data)); err != nil {
			return err
		}
		r, err := t.decode(data)
		if err != nil {
			return err
		}
		if r.prune(now) && !visit(pk, ck, len(pk)+len(ck)+len(data), r) {
			break
		}
	}
	return rows.Err()
}

// value returns what a row holds for a column.
func (r *cqlRow) value(c *cqlColumn) []byte {
	if c.key >= 0 {
		return r.keys[c.key]
	}
	return r.cells[c.index].value
}

// cqlResult is a RESULT message.
type cqlResult struct {
	kind    int // 1 nothing, 2 rows, 3 the keyspace in use, 5 a schema change
	table   *cqlTable
	columns []cqlColumn
	rows    int
	body    cqlWriter // the rows
	next    []byte    // the paging state
	names   []string
	read    bool // by a SELECT, which can still be refused
}

// read runs a SELECT and returns at most one page.
func (p *cqlPlan) read(s *cqlSession, q *request, env *cqlEnv, page int, state []byte) (*cqlResult, error) {
	out := &cqlResult{kind: 2, table: p.at, columns: p.answer, read: true}
	now := env.now.Unix()
	span, err := p.span(env)
	if err != nil {
		return nil, err
	}
	limit := int64(0)
	if p.limit != nil {
		value, err := (&cqlType{id: cqlScalars["int"], name: "int"}).value(p.limit, env)
		if err != nil {
			return nil, err
		}
		if value == nil || int32(binary.BigEndian.Uint32(value)) <= 0 {
			return nil, cqlInvalid("LIMIT must be strictly positive")
		}
		limit = int64(binary.BigEndian.Uint32(value))
	}
	if p.count {
		n, err := p.at.size(s, q, span, now)
		out.rows = 1
		out.body.bytes(binary.BigEndian.AppendUint64(nil, uint64(n)))
		return out, err
	}
	var from *cqlCursor
	if state != nil {
		if from, err = cqlCursorFrom(state); err != nil {
			return nil, err
		}
		if limit > 0 {
			limit = min(limit, max(from.left, 1))
		}
	}
	rows, bytes := cqlPageRows, cqlPageBytes
	if p.at.system != nil {
		// Some drivers name no page size when they read the schema, and then do
		// not ask for a second page.
		rows, bytes = math.MaxInt, cqlMaxAnswer-cqlMaxRow
	}
	if page <= 0 || page > rows {
		page = rows
	}
	last, read := cqlCursor{}, 0
	var refused error
	visit := func(pk, ck []byte, size int, r *cqlRow) bool {
		if limit > 0 && int64(out.rows) == limit {
			return false
		}
		if out.rows == page || read >= bytes {
			last.left = max(limit-int64(out.rows), 0)
			out.next = last.encode()
			return false
		}
		for _, c := range p.picked {
			value := r.value(c.cqlColumn)
			if expires := r.cells[c.index].expires; c.ttl && value != nil {
				if value = nil; expires > 0 {
					value = binary.BigEndian.AppendUint32(nil, uint32(expires-now))
				}
			}
			out.body.bytes(value)
		}
		out.rows++
		read += size + 4*len(p.picked)
		last.pk, last.ck = pk, ck
		refused = s.written(&out.body)
		return refused == nil
	}
	if p.at.system != nil {
		err = p.at.scanSystem(s, q, span, p.back, from, visit)
	} else {
		err = s.owned(p.at, func(tx *sql.Tx) error { return p.at.scan(tx, s.late, span, p.back, from, now, visit) })
	}
	if err = cmp.Or(err, refused); err != nil {
		return nil, err
	}
	return out, nil
}

// size counts the rows of a span.
func (t *cqlTable) size(s *cqlSession, q *request, span *cqlSpan, now int64) (n int64, err error) {
	if t.system != nil {
		err = t.scanSystem(s, q, span, false, nil, func(_, _ []byte, _ int, _ *cqlRow) bool { n++; return true })
		return n, err
	}
	where, args := t.condition(span, now)
	err = s.owned(t, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows WHERE "+where, args...).Scan(&n)
	})
	return n, err
}

// cqlChange is a write with its values, ready for the transaction.
type cqlChange struct {
	*cqlPlan
	*cqlSpan
	values  [][]byte // of writes; an unset one is not written
	unset   []bool
	tested  [][]byte // the values of conditions, as order gives them
	expires int64
}

func (p *cqlPlan) change(env *cqlEnv) (*cqlChange, error) {
	span, err := p.span(env)
	if err != nil {
		return nil, err
	}
	c := &cqlChange{cqlPlan: p, cqlSpan: span}
	seconds := p.at.seconds
	if p.ttl != nil {
		value, err := (&cqlType{id: cqlScalars["int"], name: "int"}).value(p.ttl, env)
		switch {
		case errors.Is(err, errCQLUnset): // the default of the table
		case err != nil:
			return nil, err
		case value == nil:
			seconds = 0 // null is no end, as in Cassandra
		default:
			seconds = int64(int32(binary.BigEndian.Uint32(value)))
		}
	}
	if seconds < 0 || seconds > cqlMaxTTL {
		return nil, cqlInvalid("A TTL is between 0 and %d seconds.", cqlMaxTTL)
	}
	if seconds > 0 {
		c.expires = env.now.Unix() + seconds
	}
	for i, column := range p.writes {
		var value []byte
		var err error
		if term := p.sets[i].term; term != nil {
			value, err = column.t.value(term, env)
		}
		unset := errors.Is(err, errCQLUnset)
		if err != nil && !unset {
			return nil, err
		}
		if column.t.collection() && !column.t.frozen && bytes.Equal(value, make([]byte, 4)) {
			value = nil // an empty collection is no collection
		}
		c.values, c.unset = append(c.values, value), append(c.unset, unset)
	}
	for i, column := range p.tests {
		value, err := column.t.value(p.conditions[i].term, env)
		if err != nil {
			return nil, err
		}
		if value == nil && p.conditions[i].op != "=" && p.conditions[i].op != "!=" {
			return nil, cqlInvalid("Invalid comparison with null for operator %q", p.conditions[i].op)
		}
		if value != nil {
			value = column.t.order(nil, value)
		}
		c.tested = append(c.tested, value)
	}
	return c, nil
}

// met tells whether the conditions are true for the stored row, or for nil.
func (c *cqlChange) met(r *cqlRow) bool {
	if c.absent {
		return r == nil
	}
	if r == nil {
		if c.exists {
			return false
		}
		r = &cqlRow{} // to a condition, every column of a missing row is null
	}
	ordered := map[*cqlColumn][]byte{} // once, for any number of conditions
	for i, column := range c.tests {
		if value := r.value(column); value != nil && ordered[column] == nil {
			ordered[column] = column.t.order(nil, value)
		}
		current, wanted, op := ordered[column], c.tested[i], c.conditions[i].op
		var order int
		switch {
		case current != nil && wanted != nil:
			order = bytes.Compare(current, wanted)
		case current != nil || wanted != nil:
			if op != "!=" {
				return false
			}
			order = 1
		}
		if !map[string]bool{"=": order == 0, "!=": order != 0, "<": order < 0, "<=": order <= 0, ">": order > 0, ">=": order >= 0}[op] {
			return false
		}
	}
	return true
}

func (c *cqlChange) conditional() bool { return c.absent || c.exists || len(c.tests) > 0 }

var errCQLRow = cqlInvalid("A row has at most %d bytes; nothing was changed.", cqlMaxRow)

var errCQLWork = cqlInvalid("One statement or batch reads and writes at most %d MB of rows in the simulator; nothing was changed.", cqlMaxWork>>20)

// cqlStore runs the changes of one statement or batch in a transaction.
type cqlStore struct {
	tx   *sql.Tx
	now  int64
	work int
}

func (s *cqlStore) spend(size int) error {
	if s.work += size; s.work > cqlMaxWork {
		return errCQLWork
	}
	return nil
}

func (s *cqlStore) load(c *cqlChange) (*cqlRow, error) {
	var data []byte
	err := s.tx.QueryRow("SELECT data FROM aws_catalog_keyspaces_rows WHERE owner=? AND pk=? AND ck=?", c.at.row.Seq, c.pk, c.low).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := c.at.decode(data)
	if err != nil {
		return nil, err
	}
	if !r.prune(s.now) {
		r = nil
	}
	return r, s.spend(len(data))
}

func (s *cqlStore) apply(c *cqlChange) error {
	where, args := c.at.condition(c.cqlSpan, s.now)
	if c.verb == "DELETE" && len(c.writes) == 0 {
		if len(c.key) < c.at.keys {
			var n int
			if err := s.tx.QueryRow("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows WHERE "+where, args...).Scan(&n); err != nil {
				return err
			}
			if n > cqlMaxRangeDelete {
				return cqlInvalid("A range delete removes at most %d rows; nothing was changed.", cqlMaxRangeDelete)
			}
		}
		_, err := s.tx.Exec("DELETE FROM aws_catalog_keyspaces_rows WHERE "+where, args...)
		return err
	}
	r, err := s.load(c)
	if err != nil {
		return err
	}
	if r == nil {
		r = &cqlRow{keys: c.cqlSpan.values, cells: map[int]cqlCell{}}
	}
	if c.verb == "INSERT" {
		r.marked, r.expires = true, c.expires
	}
	for i, column := range c.writes {
		switch {
		case c.unset[i]:
		case c.values[i] == nil:
			delete(r.cells, column.index)
		default:
			r.cells[column.index] = cqlCell{c.expires, c.values[i]}
		}
	}
	if !r.prune(s.now) {
		_, err := s.tx.Exec("DELETE FROM aws_catalog_keyspaces_rows WHERE "+where, args...)
		return err
	}
	data := r.encode()
	if len(data) > cqlMaxRow {
		return errCQLRow
	}
	if _, err := s.tx.Exec("INSERT INTO aws_catalog_keyspaces_rows(owner,pk,ck,data,expires,size) VALUES(?,?,?,?,?,?) ON CONFLICT(owner,pk,ck) DO UPDATE SET data=excluded.data, expires=excluded.expires, size=excluded.size",
		c.at.row.Seq, c.pk, c.low, data, r.end(), len(c.pk)+len(c.low)+len(data)); err != nil {
		return err
	}
	return s.spend(len(data))
}

// fits refuses changes after which a table, or all tables, hold too much.
func (s *cqlStore) fits(owners map[int64]*cqlTable) error {
	used := func(where string, args ...any) (rows, size int, err error) {
		err = s.tx.QueryRow("SELECT COUNT(*), COALESCE(SUM(size),0) FROM aws_catalog_keyspaces_rows"+where, args...).Scan(&rows, &size)
		return
	}
	for owner, t := range owners {
		rows, size, err := used(" WHERE owner=?", owner)
		if err != nil {
			return err
		}
		if rows > cqlTableRows || size > cqlTableBytes {
			return cqlInvalid("The simulator stores at most %d rows and %d MB in %s.%s; nothing was changed.", cqlTableRows, cqlTableBytes>>20, t.keyspace, t.name)
		}
	}
	rows, size, err := used("")
	if err == nil && (rows > cqlStoredRows || size > cqlStoredBytes) {
		err = cqlInvalid("The simulator stores at most %d rows and %d MB in all tables; nothing was changed.", cqlStoredRows, cqlStoredBytes>>20)
	}
	return err
}

// cqlWrite makes all changes or none.
func cqlWrite(s *cqlSession, changes []*cqlChange, now int64) (*cqlResult, error) {
	owners := map[int64]*cqlTable{}
	for _, c := range changes {
		owners[c.at.row.Seq] = c.at
	}
	out := &cqlResult{kind: 1}
	err := s.owned(changes[0].at, func(tx *sql.Tx) error {
		for seq, t := range owners {
			if err := s.late(); err != nil {
				return err
			}
			if current, err := findARN(tx, "keyspaces", t.row.ARN); errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != seq {
				return errPortGone
			} else if err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_keyspaces_rows WHERE expires<=?", now); err != nil {
			return err
		}
		store := &cqlStore{tx: tx, now: now}
		for _, c := range changes {
			if !c.conditional() {
				continue
			}
			if err := s.late(); err != nil {
				return err
			}
			r, err := store.load(c)
			if err != nil {
				return err
			}
			held := c.met(r)
			out = c.applied(held, r, len(changes) == 1)
			if !held {
				return s.written(&out.body)
			}
		}
		for _, c := range changes {
			if err := s.late(); err != nil {
				return err
			}
			if err := store.apply(c); err != nil {
				return err
			}
		}
		return store.fits(owners)
	})
	return out, err
}

// applied is the answer to a conditional statement. One that was not applied
// shows the row that decided.
func (c *cqlChange) applied(held bool, r *cqlRow, single bool) *cqlResult {
	out := &cqlResult{kind: 2, table: c.at, rows: 1, columns: []cqlColumn{{name: "[applied]", t: &cqlType{id: cqlScalars["boolean"], name: "boolean"}}}}
	out.body.bytes([]byte{map[bool]byte{true: 1}[held]})
	if held || r == nil || !single {
		return out
	}
	shown, seen := []*cqlColumn{}, map[*cqlColumn]bool{}
	show := func(column *cqlColumn) {
		if !seen[column] {
			seen[column], shown = true, append(shown, column)
		}
	}
	if c.absent {
		for i := range c.at.columns {
			show(&c.at.columns[i])
		}
	}
	for _, column := range c.tests {
		show(column)
	}
	for _, column := range shown {
		out.columns = append(out.columns, *column)
		out.body.bytes(r.value(column))
	}
	return out
}

// cqlBatch checks the rules between the statements of a batch.
func cqlBatch(changes []*cqlChange, unlogged bool) error {
	seen := map[string]bool{}
	conditional := slices.ContainsFunc(changes, (*cqlChange).conditional)
	for _, c := range changes {
		if unlogged {
			// The developer guide shows conditions on several partitions in a logged
			// batch. For an unlogged one it says nothing, so Cassandra's rule holds.
			if first := changes[0]; conditional && (c.at.row.Seq != first.at.row.Seq || !bytes.Equal(c.pk, first.pk)) {
				return cqlInvalid("An unlogged batch with conditions cannot span several partitions or tables.")
			}
			continue
		}
		if len(c.key) < c.at.keys {
			return cqlInvalid("A logged batch has no range delete.")
		}
		row := fmt.Sprintf("%d %x %x", c.at.row.Seq, c.pk, c.low)
		if seen[row] {
			return cqlInvalid("A logged batch changes each row in one statement only.")
		}
		seen[row] = true
	}
	return nil
}
