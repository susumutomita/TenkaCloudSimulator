package catalog

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The system keyspaces, from which drivers learn the cluster and the schema,
// and the statements that change the schema. The tables are computed from the
// catalog at every read and never stored.

const (
	cqlVersion        = "3.4.4"
	cqlRelease        = "3.11.2" // what makes drivers read system_schema as Keyspaces has it
	cqlLocalStrategy  = "org.apache.cassandra.locator.LocalStrategy"
	cqlSingleStrategy = "SingleRegionStrategy"
)

// cqlSystemTable computes the rows of a table from the resources of a kind, one
// after the other, with the values in the order of the columns. The key of a
// row starts with that of its resource.
type cqlSystemTable struct {
	kind string // empty for a table that has no rows
	rows func(*cqlView) ([][]any, error)
}

const cqlTableOptions = "; bloom_filter_fp_chance double; caching frozen<map<text, text>>; comment text; compaction frozen<map<text, text>>; compression frozen<map<text, text>>; crc_check_chance double; dclocal_read_repair_chance double; default_time_to_live int; extensions frozen<map<text, blob>>; flags frozen<set<text>>; gc_grace_seconds int; id uuid; max_index_interval int; memtable_flush_period_in_ms int; min_index_interval int; read_repair_chance double; speculative_retry text"

// cqlSystemTables holds the tables by keyspace and name.
var cqlSystemTables = map[string]*cqlTable{}

func init() {
	for _, d := range []struct {
		name            string
		partition, keys int
		columns         string
		kind            string
		rows            func(*cqlView) ([][]any, error)
	}{
		{"system.local", 1, 1, "key text; bootstrapped text; broadcast_address inet; cluster_name text; cql_version text; data_center text; gossip_generation int; host_id uuid; listen_address inet; native_protocol_version text; partitioner text; rack text; release_version text; rpc_address inet; schema_version uuid; thrift_version text; tokens set<text>; truncated_at map<uuid, blob>", "node", (*cqlView).local},
		// The simulator is one node, which clients reach at one address.
		{"system.peers", 1, 1, "peer inet; data_center text; host_id uuid; preferred_ip inet; rack text; release_version text; rpc_address inet; schema_version uuid; tokens set<text>", "", nil},
		{"system.peers_v2", 1, 2, "peer inet; peer_port int; data_center text; host_id uuid; native_address inet; native_port int; preferred_ip inet; preferred_port int; rack text; release_version text; schema_version uuid; tokens set<text>", "", nil},
		{"system_schema.keyspaces", 1, 1, "keyspace_name text; durable_writes boolean; replication frozen<map<text, text>>", "keyspace", (*cqlView).keyspaces},
		{"system_schema.tables", 1, 2, "keyspace_name text; table_name text" + cqlTableOptions, "table", func(v *cqlView) ([][]any, error) { return v.tables(false) }},
		{"system_schema.columns", 1, 3, "keyspace_name text; table_name text; column_name text; clustering_order text; column_name_bytes blob; kind text; position int; type text", "table", (*cqlView).columns},
		{"system_schema.types", 1, 2, "keyspace_name text; type_name text; field_names frozen<list<text>>; field_types frozen<list<text>>", "type", (*cqlView).defined},
		{"system_schema.functions", 1, 3, "keyspace_name text; function_name text; argument_types frozen<list<text>>; argument_names frozen<list<text>>; body text; called_on_null_input boolean; language text; return_type text", "", nil},
		{"system_schema.aggregates", 1, 3, "keyspace_name text; aggregate_name text; argument_types frozen<list<text>>; final_func text; initcond text; return_type text; state_func text; state_type text", "", nil},
		{"system_schema.triggers", 1, 3, "keyspace_name text; table_name text; trigger_name text; options frozen<map<text, text>>", "", nil},
		{"system_schema.indexes", 1, 3, "keyspace_name text; table_name text; index_name text; kind text; options frozen<map<text, text>>", "", nil},
		{"system_schema.views", 1, 2, "keyspace_name text; view_name text; base_table_id uuid; base_table_name text; include_all_columns boolean; where_clause text", "", nil},
		{"system_schema_mcs.keyspaces", 1, 1, "keyspace_name text; durable_writes boolean; replication frozen<map<text, text>>", "keyspace", (*cqlView).keyspaces},
		{"system_schema_mcs.tables", 1, 2, "keyspace_name text; table_name text" + cqlTableOptions + "; creation_time timestamp; status text", "table", func(v *cqlView) ([][]any, error) { return v.tables(true) }},
		{"system_schema_mcs.columns", 1, 3, "keyspace_name text; table_name text; column_name text; clustering_order text; column_name_bytes blob; kind text; position int; type text", "table", (*cqlView).columns},
		{"system_schema_mcs.types", 1, 2, "keyspace_name text; type_name text; field_names frozen<list<text>>; field_types frozen<list<text>>", "type", (*cqlView).defined},
	} {
		keyspace, name, _ := strings.Cut(d.name, ".")
		t := &cqlTable{keyspace: keyspace, name: name, keys: d.keys, partition: d.partition, system: &cqlSystemTable{d.kind, d.rows}}
		for i, column := range strings.Split(d.columns, "; ") {
			name, text, _ := strings.Cut(column, " ")
			made, err := (&cqlTypes{}).parse(text)
			if err != nil {
				panic(err)
			}
			c := cqlColumn{name: name, t: made, kind: "regular", key: -1, index: i}
			if i < d.keys {
				c.key, c.kind = i, "clustering"
			}
			if i < d.partition {
				c.kind = "partition_key"
			}
			t.columns = append(t.columns, c)
		}
		t.arrange()
		cqlSystemTables[d.name] = t
	}
}

// native encodes a value of a computed row.
func (t *cqlType) native(value any) []byte {
	texts := func(items []string) []byte {
		parts := make([][]byte, len(items))
		for i, item := range items {
			parts[i] = []byte(item)
		}
		b, _ := t.check(t.join(parts)) // sorts a set or a map
		return b
	}
	switch v := value.(type) {
	case string:
		return []byte(v)
	case []byte:
		return v
	case bool:
		return []byte{map[bool]byte{true: 1}[v]}
	case int64:
		return binary.BigEndian.AppendUint64(nil, uint64(v))[8-cqlWidths[t.name]:]
	case float64:
		return binary.BigEndian.AppendUint64(nil, math.Float64bits(v))
	case []string:
		return texts(v)
	case map[string]string:
		items := []string{}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			items = append(items, key, v[key])
		}
		return texts(items)
	}
	return nil
}

// scanSystem visits the rows of a span after the cursor, until visit says stop.
// Only the resources that can have such rows are read, and the rows of each are
// gone before the next one is. A look at the store waits for every other busy
// client, and drivers wait two seconds for a table of the schema. So one look
// reads many resources, and ends before inTurn makes all of them pause.
func (t *cqlTable) scanSystem(s *cqlSession, q *request, span *cqlSpan, back bool, from *cqlCursor, visit func(pk, ck []byte, size int, r *cqlRow) bool) error {
	if t.system.kind == "" {
		return nil
	}
	names, err := s.names(t.system.kind)
	if err != nil {
		return err
	}
	type entry struct {
		pk, ck []byte
		values []any
	}
	key := func(values []any) entry {
		e := entry{pk: []byte{}, ck: []byte{}, values: values}
		for i := range min(len(values), t.keys) {
			c := &t.columns[i]
			if part := c.place(c.t.native(values[i])); i < t.partition {
				e.pk = append(e.pk, part...)
			} else {
				e.ck = append(e.ck, part...)
			}
		}
		return e
	}
	way := 1
	if back {
		slices.Reverse(names)
		way = -1
	}
	names = slices.DeleteFunc(names, func(name []string) bool {
		values := []any{}
		for _, word := range name {
			values = append(values, word)
		}
		// The start of a key decides unless it is that of the other key as well.
		start := key(values)
		against := func(ck []byte) int { return bytes.Compare(start.ck, ck[:min(len(ck), len(start.ck))]) }
		return span.pk != nil && (!bytes.Equal(start.pk, span.pk) || against(span.low) < 0 || span.high != nil && against(span.high) > 0) ||
			from != nil && way*cmp.Or(bytes.Compare(start.pk, from.pk), against(from.ck)) < 0
	})
	stop := false
	next := func(tx querier, types func(string) *cqlTypes) error {
		name := names[0]
		names = names[1:]
		rows, err := t.system.rows(&cqlView{q: q, tx: tx, types: types, keyspace: name[0], name: name[len(name)-1]})
		if errors.Is(err, sql.ErrNoRows) { // deleted meanwhile
			return nil
		}
		if err != nil {
			return err
		}
		entries := []entry{}
		for _, values := range rows {
			entries = append(entries, key(values))
		}
		slices.SortFunc(entries, func(a, b entry) int { return way * bytes.Compare(a.ck, b.ck) })
		for _, e := range entries {
			if span.pk != nil && (bytes.Compare(e.ck, span.low) < 0 || span.high != nil && bytes.Compare(e.ck, span.high) >= 0) ||
				from != nil && way*cmp.Or(bytes.Compare(e.pk, from.pk), bytes.Compare(e.ck, from.ck)) <= 0 {
				continue
			}
			r, size := &cqlRow{cells: map[int]cqlCell{}}, 0
			for i := range t.columns {
				value := t.columns[i].t.native(e.values[i])
				if size += len(value); i < t.keys {
					r.keys = append(r.keys, value)
				} else if value != nil {
					r.cells[i] = cqlCell{0, value}
				}
			}
			if stop = !visit(e.pk, e.ck, size, r); stop {
				break
			}
		}
		return nil
	}
	for len(names) > 0 && !stop && err == nil {
		if t.system.kind == "keyspace" || cqlSystemTables[strings.Join(names[0], ".")] != nil {
			err = next(nil, nil) // the name is enough
			continue
		}
		err = s.look(func(tx querier, types func(string) *cqlTypes) error {
			began := time.Now()
			err := next(tx, types)
			for err == nil && len(names) > 0 && !stop && time.Since(began) < portQuick/2 {
				if err = s.late(); err == nil {
					err = next(tx, types)
				}
			}
			return err
		})
	}
	return err
}

// cqlView is what the computed tables show of one resource.
type cqlView struct {
	q              *request
	tx             querier
	types          func(keyspace string) *cqlTypes
	keyspace, name string
}

// cqlStableID is the same UUID for the same words.
func cqlStableID(words ...any) []byte {
	sum := sha256.Sum256(fmt.Appendln(nil, words...))
	id := sum[:16]
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	return id
}

func (v *cqlView) local() ([][]any, error) {
	var count, generations, last int64
	if err := v.tx.QueryRow("SELECT COUNT(*), COALESCE(SUM(generation),0), COALESCE(MAX(seq),0) FROM aws_catalog_resources WHERE service='keyspaces' AND region=?", v.q.region).Scan(&count, &generations, &last); err != nil {
		return nil, err
	}
	address := []byte{127, 0, 0, 1}
	return [][]any{{"local", "COMPLETED", address, "Amazon Keyspaces", cqlVersion, v.q.region, int64(1), cqlStableID("host", v.q.region, v.q.e.cfg.Account), address,
		"4", "org.apache.cassandra.dht.Murmur3Partitioner", v.q.region + "-1", cqlRelease, address, cqlStableID("schema", count, generations, last), nil, []string{"0"}, nil}}, nil
}

func (v *cqlView) keyspaces() ([][]any, error) {
	class := cqlSingleStrategy
	if slices.Contains(keyspacesSystem, v.name) {
		class = cqlLocalStrategy
	}
	return [][]any{{v.name, true, map[string]string{"class": class}}}, nil
}

func (v *cqlView) stored(kind string) (row, error) {
	return findBy(v.tx, "keyspaces", v.q.region, kind, v.keyspace, v.name, "name")
}

// table returns the schema of the table. One that statements cannot use is like
// a table that does not exist; a statement on it says why.
func (v *cqlView) table() (*cqlTable, map[string]any, error) {
	if t := cqlSystemTables[v.keyspace+"."+v.name]; t != nil {
		return t, nil, nil
	}
	r, err := v.stored("table")
	if err != nil {
		return nil, nil, err
	}
	t, err := cqlTableOf(r, v.types(v.keyspace))
	var known *cqlError
	if errors.As(err, &known) && known.schema {
		err = sql.ErrNoRows
	}
	return t, r.Document, err
}

func (v *cqlView) tables(states bool) ([][]any, error) {
	t, document, err := v.table()
	if err != nil {
		return nil, err
	}
	class := func(name string) map[string]string {
		return map[string]string{"class": "com.amazonaws.cassandra." + name}
	}
	comment, _ := document["comment"].(map[string]any)
	values := []any{t.keyspace, t.name, 0.01, class("DefaultCaching"), dataText(comment["message"]), class("DefaultCompaction"), class("DefaultCompression"), 1.0, 0.0, t.seconds,
		map[string]string{}, []string{"compound"}, int64(7776000), cqlStableID("table", t.keyspace, t.name, t.row.Seq), int64(2048), int64(3600000), int64(128), 0.0, "99PERCENTILE"}
	if states {
		var created any
		if at, err := timestampValue(document["creationTimestamp"], "creationTimestamp"); err == nil {
			created = at.UnixMilli()
		}
		values = append(values, created, "ACTIVE")
	}
	return [][]any{values}, nil
}

func (v *cqlView) columns() ([][]any, error) {
	t, _, err := v.table()
	if err != nil {
		return nil, err
	}
	rows := [][]any{}
	for _, c := range t.columns {
		order, position := "none", int64(-1)
		if c.key >= 0 {
			position = int64(c.key)
		}
		if c.kind == "clustering" {
			position -= int64(t.partition)
			order = map[bool]string{true: "desc", false: "asc"}[c.desc]
		}
		rows = append(rows, []any{t.keyspace, t.name, c.name, order, []byte(c.name), c.kind, position, c.t.String()})
	}
	return rows, nil
}

func (v *cqlView) defined() ([][]any, error) {
	r, err := v.stored("type")
	if err != nil {
		return nil, err
	}
	names, types := []string{}, []string{}
	fields, _ := r.Document["fieldDefinitions"].([]any)
	for _, item := range fields {
		field, _ := item.(map[string]any)
		names, types = append(names, dataText(field["name"])), append(types, dataText(field["type"]))
	}
	return [][]any{{r.Parent, r.Name, names, types}}, nil
}

// cqlChangeSchema runs a schema statement as the operation of the control
// plane that does the same, with its checks, quotas and authorization.
func cqlChangeSchema(session *cqlSession, q *request, s *cqlStatement, inUse string) (*cqlResult, error) {
	verb, kind, _ := strings.Cut(s.verb, " ")
	if kind != "KEYSPACE" && s.keyspace == "" {
		s.keyspace = inUse
	}
	if s.keyspace == "" {
		return nil, cqlInvalid("No keyspace has been specified. USE a keyspace, or explicitly specify keyspace.tablename")
	}
	if s.markers > 0 {
		return nil, cqlInvalid("Bind variables cannot be used in a statement that changes the schema.")
	}
	input := map[string]any{"keyspaceName": s.keyspace}
	defined := []any{}
	for _, column := range s.defined {
		defined = append(defined, map[string]any{"name": column.name, "type": column.text})
	}
	if s.lifetime != nil {
		seconds, ok := s.lifetime.integer()
		if !ok {
			return nil, cqlInvalid("default_time_to_live is a number of seconds.")
		}
		input["defaultTimeToLive"] = json.Number(strconv.FormatInt(seconds, 10))
	}
	operation := map[string]string{"CREATE KEYSPACE": "CreateKeyspace", "DROP KEYSPACE": "DeleteKeyspace", "CREATE TABLE": "CreateTable", "ALTER TABLE": "UpdateTable",
		"DROP TABLE": "DeleteTable", "CREATE TYPE": "CreateType", "DROP TYPE": "DeleteType"}[s.verb]
	named := []string{s.keyspace, s.table}
	switch kind {
	case "KEYSPACE":
		named = named[:1]
	case "TYPE":
		input["typeName"] = s.table
		if verb == "CREATE" {
			input["fieldDefinitions"] = defined
		}
	case "TABLE":
		input["tableName"] = s.table
	}
	switch s.verb {
	case "ALTER TABLE":
		if len(defined) > 0 {
			input["addColumns"] = defined
		}
	case "CREATE TABLE":
		list := func(names []string) []any {
			out := []any{}
			for _, name := range names {
				out = append(out, map[string]any{"name": name})
			}
			return out
		}
		schema := map[string]any{"allColumns": defined, "partitionKeys": list(s.partition)}
		if len(s.static) > 0 {
			schema["staticColumns"] = list(s.static)
		}
		if len(s.clustering) > 0 {
			keys := []any{}
			for _, r := range s.clustering {
				keys = append(keys, map[string]any{"name": r.column, "orderBy": r.op})
			}
			schema["clusteringKeys"] = keys
		}
		input["schemaDefinition"] = schema
		if s.lifetime != nil {
			input["ttl"] = map[string]any{"status": "ENABLED"}
		}
		if s.comment != nil {
			if s.comment.kind != 's' {
				return nil, cqlInvalid("comment is a string.")
			}
			input["comment"] = map[string]any{"message": s.comment.text}
		}
	}
	if s.verb == "CREATE TABLE" {
		// The API stores any type for a key column. A table that is made here is
		// one that statements can use.
		if err := cqlAllow(q, "Create", q.keyspacesTableARN(s.keyspace, s.table)); err != nil {
			return nil, err
		}
		if err := session.look(func(_ querier, types func(string) *cqlTypes) error {
			_, err := cqlTableOf(row{Parent: s.keyspace, Name: s.table, Document: input}, types(s.keyspace))
			return err
		}); err != nil {
			return nil, err
		}
	}
	q.op, q.official = q.b.ops[operation], q.b.model.Operations[operation]
	decoded, err := (&decoder{model: q.b.model}).decode(q.official.Input, input, q.official.Input, 0)
	if err != nil {
		return nil, err
	}
	q.input = decoded.(map[string]any)
	if err := session.c.inTurn(func(begin func()) error {
		begin()
		_, err := q.execute()
		return err
	}); err != nil {
		var f *fault
		if errors.As(err, &f) && (s.absent && f.kind == "conflict" || s.exists && f.kind == "notfound") {
			return &cqlResult{kind: 1}, nil
		}
		if errors.As(err, &f) && f.kind == "conflict" && verb == "CREATE" && kind != "TYPE" {
			after := &cqlWriter{}
			after.string(s.keyspace)
			after.string(s.table)
			return nil, &cqlError{code: 0x2400, text: f.message, after: after.b}
		}
		return nil, err
	}
	change := map[string]string{"CREATE": "CREATED", "ALTER": "UPDATED", "DROP": "DROPPED"}[verb]
	return &cqlResult{kind: 5, names: append([]string{change, kind}, named...)}, nil
}
