package catalog

import (
	"bytes"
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

// cqlSystemTable computes the rows of a table, with the values in the order of
// its columns.
type cqlSystemTable struct {
	rows func(*cqlView) ([][]any, error)
}

const cqlTableOptions = "; bloom_filter_fp_chance double; caching frozen<map<text, text>>; comment text; compaction frozen<map<text, text>>; compression frozen<map<text, text>>; crc_check_chance double; dclocal_read_repair_chance double; default_time_to_live int; extensions frozen<map<text, blob>>; flags frozen<set<text>>; gc_grace_seconds int; id uuid; max_index_interval int; memtable_flush_period_in_ms int; min_index_interval int; read_repair_chance double; speculative_retry text"

// cqlSystemTables holds the tables by keyspace and name.
var cqlSystemTables = map[string]*cqlTable{}

func init() {
	none := func(*cqlView) ([][]any, error) { return nil, nil }
	for _, d := range []struct {
		name            string
		partition, keys int
		columns         string
		rows            func(*cqlView) ([][]any, error)
	}{
		{"system.local", 1, 1, "key text; bootstrapped text; broadcast_address inet; cluster_name text; cql_version text; data_center text; gossip_generation int; host_id uuid; listen_address inet; native_protocol_version text; partitioner text; rack text; release_version text; rpc_address inet; schema_version uuid; thrift_version text; tokens set<text>; truncated_at map<uuid, blob>", (*cqlView).local},
		// The simulator is one node, which clients reach at one address.
		{"system.peers", 1, 1, "peer inet; data_center text; host_id uuid; preferred_ip inet; rack text; release_version text; rpc_address inet; schema_version uuid; tokens set<text>", none},
		{"system.peers_v2", 1, 2, "peer inet; peer_port int; data_center text; host_id uuid; native_address inet; native_port int; preferred_ip inet; preferred_port int; rack text; release_version text; schema_version uuid; tokens set<text>", none},
		{"system_schema.keyspaces", 1, 1, "keyspace_name text; durable_writes boolean; replication frozen<map<text, text>>", (*cqlView).keyspaces},
		{"system_schema.tables", 1, 2, "keyspace_name text; table_name text" + cqlTableOptions, func(v *cqlView) ([][]any, error) { return v.tables(false) }},
		{"system_schema.columns", 1, 3, "keyspace_name text; table_name text; column_name text; clustering_order text; column_name_bytes blob; kind text; position int; type text", (*cqlView).columns},
		{"system_schema.types", 1, 2, "keyspace_name text; type_name text; field_names frozen<list<text>>; field_types frozen<list<text>>", (*cqlView).types},
		{"system_schema.functions", 1, 3, "keyspace_name text; function_name text; argument_types frozen<list<text>>; argument_names frozen<list<text>>; body text; called_on_null_input boolean; language text; return_type text", none},
		{"system_schema.aggregates", 1, 3, "keyspace_name text; aggregate_name text; argument_types frozen<list<text>>; final_func text; initcond text; return_type text; state_func text; state_type text", none},
		{"system_schema.triggers", 1, 3, "keyspace_name text; table_name text; trigger_name text; options frozen<map<text, text>>", none},
		{"system_schema.indexes", 1, 3, "keyspace_name text; table_name text; index_name text; kind text; options frozen<map<text, text>>", none},
		{"system_schema.views", 1, 2, "keyspace_name text; view_name text; base_table_id uuid; base_table_name text; include_all_columns boolean; where_clause text", none},
		{"system_schema_mcs.keyspaces", 1, 1, "keyspace_name text; durable_writes boolean; replication frozen<map<text, text>>", (*cqlView).keyspaces},
		{"system_schema_mcs.tables", 1, 2, "keyspace_name text; table_name text" + cqlTableOptions + "; creation_time timestamp; status text", func(v *cqlView) ([][]any, error) { return v.tables(true) }},
		{"system_schema_mcs.columns", 1, 3, "keyspace_name text; table_name text; column_name text; clustering_order text; column_name_bytes blob; kind text; position int; type text", (*cqlView).columns},
		{"system_schema_mcs.types", 1, 2, "keyspace_name text; type_name text; field_names frozen<list<text>>; field_types frozen<list<text>>", (*cqlView).types},
	} {
		keyspace, name, _ := strings.Cut(d.name, ".")
		t := &cqlTable{keyspace: keyspace, name: name, keys: d.keys, partition: d.partition, system: &cqlSystemTable{d.rows}}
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

func (t *cqlTable) scanSystem(s *cqlSession, q *request, span *cqlSpan, back bool, from *cqlCursor, visit func(pk, ck []byte, size int, r *cqlRow) bool) error {
	rows, err := t.system.rows(&cqlView{s, q})
	if err != nil {
		return err
	}
	type entry struct {
		pk, ck []byte
		values []any
	}
	entries := []entry{}
	for _, values := range rows {
		e := entry{pk: []byte{}, ck: []byte{}, values: values}
		for i := range t.keys {
			c := &t.columns[i]
			if part := c.place(c.t.native(values[i])); i < t.partition {
				e.pk = append(e.pk, part...)
			} else {
				e.ck = append(e.ck, part...)
			}
		}
		if span.pk == nil || bytes.Equal(e.pk, span.pk) && bytes.Compare(e.ck, span.low) >= 0 && (span.high == nil || bytes.Compare(e.ck, span.high) < 0) {
			entries = append(entries, e)
		}
	}
	compare := func(a, b entry) int {
		order := bytes.Compare(a.pk, b.pk)
		if order == 0 {
			order = bytes.Compare(a.ck, b.ck)
		}
		if back {
			return -order
		}
		return order
	}
	slices.SortFunc(entries, compare)
	for _, e := range entries {
		if from != nil && compare(e, entry{pk: from.pk, ck: from.ck}) <= 0 {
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
		if !visit(e.pk, e.ck, size, r) {
			break
		}
	}
	return nil
}

// cqlView is what the computed tables show: the Region of the port.
type cqlView struct {
	s *cqlSession
	q *request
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
	if err := v.q.e.store.db.QueryRow("SELECT COUNT(*), COALESCE(SUM(generation),0), COALESCE(MAX(seq),0) FROM aws_catalog_resources WHERE service='keyspaces' AND region=?", v.q.region).Scan(&count, &generations, &last); err != nil {
		return nil, err
	}
	address := []byte{127, 0, 0, 1}
	return [][]any{{"local", "COMPLETED", address, "Amazon Keyspaces", cqlVersion, v.q.region, int64(1), cqlStableID("host", v.q.region, v.q.e.cfg.Account), address,
		"4", "org.apache.cassandra.dht.Murmur3Partitioner", v.q.region + "-1", cqlRelease, address, cqlStableID("schema", count, generations, last), nil, []string{"0"}, nil}}, nil
}

func (v *cqlView) keyspaces() ([][]any, error) {
	stored, err := listRegion(v.q.e.store.db, "keyspaces", v.q.region, "keyspace")
	if err != nil {
		return nil, err
	}
	rows := [][]any{}
	for _, name := range []string{"system", "system_schema", "system_schema_mcs"} {
		rows = append(rows, []any{name, true, map[string]string{"class": cqlLocalStrategy}})
	}
	for _, r := range stored {
		rows = append(rows, []any{r.Name, true, map[string]string{"class": cqlSingleStrategy}})
	}
	return rows, nil
}

// each visits the tables or the types of the Region, one at a time.
func (v *cqlView) each(kind string, visit func(r row, types *cqlTypes) error) error {
	rows, err := v.q.e.store.db.Query("SELECT parent, name FROM aws_catalog_resources WHERE service='keyspaces' AND region=? AND kind=?", v.q.region, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := [][2]string{}
	for rows.Next() {
		var name [2]string
		if err := rows.Scan(&name[0], &name[1]); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil { // the store has one connection, which is free from here on
		return err
	}
	for _, name := range names {
		err := v.s.look(name[0], func(tx querier, types *cqlTypes) error {
			r, err := findBy(tx, "keyspaces", v.q.region, kind, name[0], name[1], "name")
			if err != nil {
				return err
			}
			return visit(r, types)
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) { // deleted meanwhile
			return err
		}
	}
	return nil
}

// all returns the schema of every table. A table of an earlier release whose
// types cannot be read has no place here; a statement on it names the reason.
func (v *cqlView) all() ([]*cqlTable, error) {
	tables := slices.Collect(maps.Values(cqlSystemTables))
	err := v.each("table", func(r row, types *cqlTypes) error {
		t, err := cqlTableOf(r, types)
		var unread *cqlError
		if errors.As(err, &unread) && unread != errCQLTime {
			return nil
		}
		if err != nil {
			return err
		}
		tables = append(tables, t)
		return v.s.keep(t.nodes * 2 * cqlPerTerm)
	})
	return tables, err
}

func (v *cqlView) tables(states bool) ([][]any, error) {
	tables, err := v.all()
	rows := [][]any{}
	for _, t := range tables {
		class := func(name string) map[string]string {
			return map[string]string{"class": "com.amazonaws.cassandra." + name}
		}
		seconds, _ := t.lifetime()
		comment, _ := t.row.Document["comment"].(map[string]any)
		rows = append(rows, []any{t.keyspace, t.name, 0.01, class("DefaultCaching"), dataText(comment["message"]), class("DefaultCompaction"), class("DefaultCompression"), 1.0, 0.0, seconds,
			map[string]string{}, []string{"compound"}, int64(7776000), cqlStableID("table", t.keyspace, t.name, t.row.Seq), int64(2048), int64(3600000), int64(128), 0.0, "99PERCENTILE"})
		if states {
			var created any
			if at, err := timestampValue(t.row.Document["creationTimestamp"], "creationTimestamp"); err == nil {
				created = at.UnixMilli()
			}
			rows[len(rows)-1] = append(rows[len(rows)-1], created, "ACTIVE")
		}
	}
	return rows, err
}

func (v *cqlView) columns() ([][]any, error) {
	tables, err := v.all()
	rows := [][]any{}
	for _, t := range tables {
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
	}
	return rows, err
}

func (v *cqlView) types() ([][]any, error) {
	rows := [][]any{}
	err := v.each("type", func(r row, _ *cqlTypes) error {
		names, types := []string{}, []string{}
		fields, _ := r.Document["fieldDefinitions"].([]any)
		for _, item := range fields {
			field, _ := item.(map[string]any)
			names, types = append(names, dataText(field["name"])), append(types, dataText(field["type"]))
		}
		rows = append(rows, []any{r.Parent, r.Name, names, types})
		return v.s.keep(len(fields) * cqlPerTerm)
	})
	return rows, err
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
		if err := session.look(s.keyspace, func(_ querier, types *cqlTypes) error {
			_, err := cqlTableOf(row{Parent: s.keyspace, Name: s.table, Document: input}, types)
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
	if _, err := q.execute(); err != nil {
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
