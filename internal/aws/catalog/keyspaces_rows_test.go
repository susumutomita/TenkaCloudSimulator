package catalog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Stored keys compare as bytes, so the bytes of each type have to follow the
// order that Cassandra gives its values.
func TestCQLKeysFollowTheOrderOfTheirValues(t *testing.T) {
	for name, values := range map[string][]string{
		"int":                        {"-2147483648", "-1", "0", "1", "2147483647"},
		"text":                       {"''", "'a'", "'a\x00'", "'a\x00b'", "'aa'", "'b'"},
		"double":                     {"-Infinity", "-1.5", "-0.0", "0.0", "1e-300", "2", "Infinity", "NaN"},
		"varint":                     {"-100000000000000000000", "-256", "-255", "-1", "0", "1", "255", "256", "100000000000000000000"},
		"decimal":                    {"-1e20", "-12.5", "-12", "-0.001", "0", "0.001", "0.01", "12", "12.5", "1e20"},
		"date":                       {"'1969-12-31'", "'1970-01-01'", "'2026-12-24'"},
		"timestamp":                  {"'1969-12-31'", "0", "'2026-12-24 10:00:00.001+0000'"},
		"timeuuid":                   {"00000000-0001-1000-8000-000000000000", "ffffffff-0001-1000-8000-000000000000", "00000000-0002-1000-8080-000000000000", "00000000-0002-1000-8000-000000000000"},
		"uuid":                       {"00000002-0000-1000-ffff-000000000000", "00000001-0001-1000-8000-000000000000", "00000001-0001-1000-8000-000000000001", "00000000-0000-4000-8000-000000000000", "00000001-0000-4000-8000-000000000000"},
		"frozen<list<int>>":          {"[]", "[-1]", "[-1, 5]", "[0]"},
		"frozen<set<text>>":          {"{'a'}", "{'b', 'a'}", "{'b'}"},
		"tuple<int, text>":           {"(null, null)", "(null, 'b')", "(1)", "(1, 'a')", "(2, null)"},
		"frozen<map<text, tinyint>>": {"{}", "{'a': -1}", "{'a': 1}", "{'b': -1}"},
	} {
		typ, err := (&cqlTypes{}).parse(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, desc := range []bool{false, true} {
			column, last := &cqlColumn{name: "k", t: typ, desc: desc}, []byte(nil)
			for i, text := range values {
				p := &cqlParser{text: text, terms: cqlMaxTerms, stmt: &cqlStatement{}}
				p.next()
				value, err := typ.value(p.term(), &cqlEnv{now: time.Unix(0, 0)})
				if err != nil || p.err != nil {
					t.Fatalf("%s %s: %v %v", name, text, err, p.err)
				}
				part := column.place(value)
				if order := bytes.Compare(last, part); i > 0 && (order >= 0) != desc || bytes.HasPrefix(part, last) && i > 0 {
					t.Errorf("%s: %s and %s compare as %d, descending %v", name, values[i-1], text, order, desc)
				}
				last = part
			}
		}
	}
}

// halfMessage is a connection on which a message begins and does not end.
type halfMessage struct {
	net.Conn
	sent io.Reader
	by   time.Time // when the last read has to end
}

func (c *halfMessage) SetReadDeadline(by time.Time) error { c.by = by; return nil }
func (c *halfMessage) Read(b []byte) (int, error)         { return c.sent.Read(b) }

// checkSchema checks that a message reads the schema once, in its turn and in
// its time, and that what stays of it is counted.
func (s *cqlSession) checkSchema(t *testing.T, q *request, l *ksLab, ports *LocalPorts) {
	t.Helper()
	plan := func(text string) (*cqlPlan, error) {
		stmt, _, err := cqlParse(text, cqlMaxTerms)
		if err != nil {
			t.Fatal(err)
		}
		return s.planner(q, "shop").plan(stmt, nil)
	}
	kept := func(least int, text string) {
		t.Helper()
		s.reset()
		if p, err := plan(text); err != nil || s.kept < least || p.at.row.Document != nil {
			t.Errorf("%.60s: %d bytes are counted, or the document stays, %v", text, s.kept, err)
		}
	}
	kept(250*999*cqlPerOmitted, "INSERT INTO a (p, l) VALUES (1, ["+strings.Repeat("{f999: 1},", 249)+"{f999: 1}])")
	kept(1000*cqlPerTerm, "SELECT p FROM a")
	name := strings.Repeat("n", 50_000)
	expect(t, l.table("shop", "long0", ksColumn(name, "int")), 200, "")
	kept(len(name), "SELECT id FROM long0")
	text := "SELECT * FROM shop.a" // the answer describes each use of the type
	message := func() *cqlReader { return &cqlReader{b: []byte("\x00\x00\x00\x14" + text + "\x00\x06\x00")} }
	s.reset()
	r := message()
	if _, err := s.run(q, "", string(r.take(r.int())), r); err != nil {
		t.Fatal(err)
	}
	planned, w := s.kept, &cqlWriter{version: 4}
	s.reset()
	s.started, s.signed, s.c.identity = true, true, PortIdentity{Context: s.c.ctx, Principal: q.principal}
	if _, err := s.answer(&cqlMessage{opcode: cqlOpQuery, body: message().b}, w); err != nil || s.kept-planned < len(w.b)/2 {
		t.Errorf("a description of %d bytes is counted as %d: %v", len(w.b), s.kept-planned, err)
	}
	s.started, s.signed = false, false

	// The time and the types of a message are those of all its statements.
	s.reset()
	once := func(_ querier, types func(string) *cqlTypes) error { _, err := types("shop").parse("many"); return err }
	if err := s.look(once); err != nil {
		t.Fatal(err)
	}
	first, looked := s.types["shop"].made["many"], s.looked
	if _, err := plan("SELECT p FROM a"); err != nil || first == nil || s.types["shop"].made["many"] != first || s.looked <= looked {
		t.Errorf("a type was read again, or its time is not counted: %v after %v, %v", s.looked, looked, err)
	}
	s.looked = portTransaction
	if _, err := plan("SELECT p FROM b"); err != errCQLTime {
		t.Errorf("reading the schema for too long: %v", err)
	}
	s.reset()
	for _, view := range []func(*cqlView) ([][]any, error){(*cqlView).columns, func(v *cqlView) ([][]any, error) { return v.tables(true) }} {
		err := s.look(func(tx querier, types func(string) *cqlTypes) error {
			s.c.until = time.Time{}
			_, err := view(&cqlView{q: q, tx: tx, types: types, keyspace: "shop", name: "a"})
			return err
		})
		if err != errCQLTime {
			t.Errorf("a type is read after the time is over, or its table left out: %v", err)
		}
	}
	for name, step := range map[string]func() error{
		"read": func() error { return s.look(once) },
		"changed": func() error {
			_, err := cqlChangeSchema(s, q, &cqlStatement{verb: "DROP TYPE", table: "missing", exists: true}, "shop")
			return err
		},
	} {
		s.reset()
		ports.turn <- struct{}{}
		waited := make(chan error, 1)
		go func() { waited <- step() }()
		select {
		case err := <-waited:
			t.Errorf("the schema was %s without the turn: %v", name, err)
		case <-time.After(20 * time.Millisecond):
		}
		<-ports.turn
		if err := <-waited; err != nil {
			t.Error(err)
		}
	}

	// The computed tables hold one table at a time, and count their answer. The
	// pages have 3 MB of it, and together every row once.
	if _, err := l.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<80)
		INSERT INTO aws_catalog_resources SELECT service, region, kind, parent, 'long'||i, 'long'||i, arn||i, replace(document, 'long0', 'long'||i), tags, seq+1000+i, generation
		FROM aws_catalog_resources, n WHERE name='long0'`); err != nil {
		t.Fatal(err)
	}
	// A read waits for the other clients to read the names, and again whenever
	// it has used the store for a while. The first one loses its last table
	// between the two.
	turns := func(read func()) (n int) {
		turn, done := make(chan struct{}), make(chan struct{})
		s.reset()
		s.c.turn = turn
		go func() {
			defer close(done)
			for range turn {
				n++
				turn <- struct{}{}
				if _, err := l.db.Exec("DELETE FROM aws_catalog_resources WHERE name='long80'"); err != nil {
					t.Error(err)
				}
			}
		}()
		read()
		close(turn)
		<-done
		s.c.turn = make(chan struct{}, 1)
		return n
	}
	for _, read := range []struct {
		text        string
		rows, turns int
	}{
		{"SELECT table_name FROM system_schema.tables", 81 + len(cqlSystemTables), 2},
		{"SELECT table_name FROM system_schema.tables WHERE keyspace_name = 'system'", 3, 1},
		{"SELECT keyspace_name FROM system_schema.keyspaces", 4, 1},
		{"SELECT peer FROM system.peers", 0, 0},
	} {
		p, err := plan(read.text)
		if err != nil {
			t.Fatal(err)
		}
		var page *cqlResult
		n := turns(func() { page, err = p.read(s, q, &cqlEnv{now: l.now}, 0, nil) })
		if most := read.turns + int(s.looked/(portQuick/2)); err != nil || page.rows != read.rows || n > most {
			t.Errorf("%s: %+v in %d turns, not %d, %v", read.text, page, n, most, err)
		}
	}
	rows, stored := 0, cqlSystemTables["system_schema.tables"]
	if n := turns(func() {
		_ = stored.scanSystem(s, q, &cqlSpan{}, false, nil, func(_, _ []byte, _ int, _ *cqlRow) bool {
			time.Sleep(portQuick / 2)
			rows++
			return rows < 3
		})
	}); n != 1+3 {
		t.Errorf("three slow tables were read in %d turns", n)
	}
	rows = 0
	var err error
	if n := turns(func() {
		err = stored.scanSystem(s, q, &cqlSpan{}, false, nil, func(_, _ []byte, _ int, _ *cqlRow) bool {
			s.c.until = time.Time{}
			rows++
			return true
		})
	}); err != errCQLTime || rows != n-1 {
		t.Errorf("%d tables were read in %d turns, whose time was over after one: %v", rows, n, err)
	}
	for _, order := range []string{"ASC", "DESC"} {
		s.reset()
		p, err := plan("SELECT table_name, column_name FROM system_schema.columns WHERE keyspace_name = 'shop' ORDER BY table_name " + order)
		if err != nil {
			t.Fatal(err)
		}
		seen, pages := 0, 0
		for state := []byte(nil); pages == 0 || state != nil; pages++ {
			s.reset()
			page, err := p.read(s, q, &cqlEnv{now: l.now}, 0, state)
			if err != nil {
				t.Fatal(err)
			}
			if answer := len(page.body.b); s.kept < 2*answer || s.kept > 2*answer+1<<20 {
				t.Errorf("a page of %d bytes is counted as %d", answer, s.kept)
			}
			seen, state = seen+page.rows, page.next
		}
		if seen != 3+2*80 || pages != 3 {
			t.Errorf("%s: %d columns on %d pages", order, seen, pages)
		}
	}
	// A type that is too deep in one table is not in the next one.
	for i, tuples := range []int{63, 62, 63} {
		expect(t, l.table("shop", fmt.Sprintf("deep%d", i), ksColumn("v", strings.Repeat("tuple<", tuples)+"frozen<one>"+strings.Repeat(">", tuples))), 200, "")
	}
	for text, want := range map[string]string{
		"SELECT table_name FROM system_schema.tables WHERE keyspace_name = 'shop' AND table_name > 'd' AND table_name < 'e'":                          "\x00\x00\x00\x05deep1",
		"SELECT table_name FROM system_schema.columns LIMIT 1":                                                                                        "\x00\x00\x00\x01a",
		"SELECT column_name FROM system_schema.columns WHERE keyspace_name = 'shop' AND table_name = 'a' AND column_name > 'l' AND column_name < 'p'": "\x00\x00\x00\x01m",
		"SELECT replication FROM system_schema.keyspaces WHERE keyspace_name = 'system'":                                                              cqlLocalStrategy,
		"SELECT replication FROM system_schema.keyspaces WHERE keyspace_name = 'shop'":                                                                cqlSingleStrategy,
	} {
		s.reset()
		p, err := plan(text)
		if err != nil {
			t.Fatal(err)
		}
		if page, err := p.read(s, q, &cqlEnv{now: l.now}, 0, nil); err != nil || page.rows != 1 || !strings.HasSuffix(string(page.body.b), want) || s.kept > 1<<20 {
			t.Errorf("%s: %+v, %d bytes are counted, %v", text, page, s.kept, err)
		}
	}
	for _, text := range []string{"SELECT id FROM long0", "SELECT p FROM a"} {
		s.reset()
		s.kept, ports.held = portFreeHeld, portMaxHeld
		if _, err := plan(text); err != errCQLKept {
			t.Errorf("%s without memory: %v", text, err)
		}
	}
	s.reset()
	ports.held = 0
	for i := range 80 {
		l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": fmt.Sprintf("long%d", i)})
	}
}

// The work and the memory of a statement follow its size and that of the rows,
// whatever its types are, and its time ends. The rest of the limits is tested
// with clients.
func TestCQLStatementsStopAtTheirLimits(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	ports := &LocalPorts{turn: make(chan struct{}, 1)}
	l.engine.cfg.Ports = ports
	client := &portClient{e: l.engine, b: l.engine.bindings[0], turn: make(chan struct{}, 1), ctx: context.Background(), target: portTarget{region: "us-east-1"}}
	s := &cqlSession{c: &cqlConn{portClient: client}}
	q := &request{e: l.engine, b: client.b, region: "us-east-1", principal: "simulator-admin", ctx: client.ctx, w: noReply{}}
	changes := func(text string) (out []*cqlChange, err error) {
		s.reset()
		stmt, _, err := cqlParse(text, cqlMaxTerms)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(stmt.verb, "CREATE") {
			_, err = cqlChangeSchema(s, q, stmt, "shop")
			return nil, err
		}
		p, err := s.planner(q, "shop").plan(stmt, nil)
		if err != nil {
			return nil, err
		}
		for _, part := range p.parts {
			change, err := part.change(&cqlEnv{now: l.now})
			if err != nil {
				return nil, err
			}
			out = append(out, change)
		}
		return out, nil
	}
	fields := "f0 int"
	for i := range 999 {
		fields += fmt.Sprintf(", f%d int", i+1)
	}
	last := "{f999: 1}" // 4 KB of value
	for _, step := range []struct {
		text string
		want error
	}{
		{"CREATE TYPE one (a int)", nil},
		{"CREATE TYPE many (" + fields + ", other frozen<one>)", nil},
		{"CREATE TABLE a (p int PRIMARY KEY, l list<frozen<many>>, m list<frozen<many>>)", nil},
		{"CREATE TABLE b (p int PRIMARY KEY)", nil},
		{"BEGIN BATCH INSERT INTO a (p, l) VALUES (1, [" + strings.Repeat(last+",", 249) + last + "]); APPLY BATCH", nil},
		{"BEGIN BATCH INSERT INTO a (p, l, m) VALUES (1, [" + strings.Repeat(last+",", 199) + last + "], [" + strings.Repeat(last+",", 99) + last + "]); APPLY BATCH", errCQLRow},
		{"INSERT INTO a (p) VALUES (" + strings.Repeat("[", cqlMaxNests+1) + strings.Repeat("]", cqlMaxNests+1) + ")", errCQLNests},
	} {
		if _, err := changes(step.text); !errors.Is(err, step.want) {
			t.Errorf("%.60s: %v", step.text, err)
		}
	}

	// A table that is deleted between the check and the write gets no row.
	both, err := changes("BEGIN BATCH INSERT INTO a (p) VALUES (1); INSERT INTO b (p) VALUES (1); APPLY BATCH")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cqlWrite(s, both, l.now.Unix()); err != nil {
		t.Fatal(err)
	}
	l.ok("DeleteTable", map[string]any{"keyspaceName": "shop", "tableName": "b"})
	if _, err := cqlWrite(s, both, l.now.Unix()); err == nil || !strings.Contains(err.Error(), "unconfigured table") {
		t.Errorf("a batch on a deleted table: %v", err)
	}
	s.checkSchema(t, q, l, ports)

	// Drivers that name no page size get the whole schema.
	for i := range 5 {
		if _, err := changes(fmt.Sprintf("CREATE TABLE wide%d (p int PRIMARY KEY, %s)", i, fields)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := changes("BEGIN BATCH INSERT INTO wide0 (p) VALUES (1); APPLY BATCH"); err != nil || s.kept < 1001*2*cqlPerTerm {
		t.Errorf("a table of 1,001 columns is counted as %d bytes: %v", s.kept, err)
	}
	stmt, _, _ := cqlParse("SELECT column_name FROM system_schema.columns", cqlMaxTerms)
	schema, err := s.planner(q, "").plan(stmt, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := schema.read(s, q, &cqlEnv{now: l.now}, 0, nil); err != nil || page.rows < 5005 || page.next != nil {
		t.Errorf("a page of the schema: %+v %v", page, err)
	}

	half := &halfMessage{sent: strings.NewReader("\x04\x00\x00\x07\x07\x00\x10\x00\x00text")}
	client.Conn, s.in, s.signed = half, bufio.NewReader(s.c), true
	client.signed.Store(true)
	if _, err := s.receive(); err == nil || time.Until(half.by) > cqlMessageTime {
		t.Errorf("half a message may wait until %v: %v", half.by, err)
	}
	s.reset()
	half.sent, ports.held = strings.NewReader("\x04\x00\x00\x07\x07\x00\x02\x00\x00"+strings.Repeat("x", 128<<10)), portMaxHeld-3*cqlPiece
	s.in.Reset(s.c)
	if _, err := s.receive(); err != errCQLKept || client.held != 0 || time.Until(half.by) > cqlMessageTime || !s.c.by.IsZero() {
		t.Errorf("a refused message keeps %d bytes and may arrive until %v: %v", client.held, half.by, err)
	}

	// Lists of 20,000 elements: uuids, and tuples without any of their fields.
	for name, element := range map[string]string{"uuid": "\x00\x00\x00\x10" + strings.Repeat("\x40", 16), "tuple<" + strings.Repeat("int, ", 999) + "int>": "\x00\x00\x00\x00"} {
		typ, err := (&cqlTypes{}).parse("list<" + name + ">")
		if err != nil {
			t.Fatal(err)
		}
		value := []byte("\x00\x00\x4e\x20" + strings.Repeat(element, 20_000))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		checked, err := typ.check(value)
		if err != nil {
			t.Fatal(err)
		}
		typ.order(nil, checked)
		runtime.ReadMemStats(&after)
		if taken := after.TotalAlloc - before.TotalAlloc; taken > uint64(40*len(value)) {
			t.Errorf("%.10s: a value of %d bytes took %d", name, len(value), taken)
		}
	}
}
