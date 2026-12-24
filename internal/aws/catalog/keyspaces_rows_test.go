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

// The work and the memory of a statement follow its size and that of the rows,
// whatever its types are, and its time ends. The rest of the limits is tested
// with clients.
func TestCQLStatementsStopAtTheirLimits(t *testing.T) {
	l := newKsLab(t)
	l.ok("CreateKeyspace", map[string]any{"keyspaceName": "shop"})
	l.engine.cfg.Ports = &LocalPorts{turn: make(chan struct{}, 1)}
	client := &portClient{e: l.engine, b: l.engine.bindings[0], turn: make(chan struct{}, 1), ctx: context.Background(), target: portTarget{region: "us-east-1"}}
	s := &cqlSession{c: &cqlConn{portClient: client}, terms: cqlMaxTerms, types: map[string]*cqlTypes{}}
	q := &request{e: l.engine, b: client.b, region: "us-east-1", principal: "simulator-admin", ctx: client.ctx, w: noReply{}}
	changes := func(text string) (out []*cqlChange, err error) {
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
		{"CREATE TYPE many (" + fields + ")", nil},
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
	// Drivers that name no page size get the whole schema.
	for i := range 5 {
		if _, err := changes(fmt.Sprintf("CREATE TABLE wide%d (p int PRIMARY KEY, %s)", i, fields)); err != nil {
			t.Fatal(err)
		}
	}
	stmt, _, _ := cqlParse("SELECT column_name FROM system_schema.columns", cqlMaxTerms)
	schema, err := s.planner(q, "").plan(stmt, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := schema.read(s, q, &cqlEnv{now: l.now}, 0, nil); err != nil || page.rows < 5005 || page.next != nil {
		t.Errorf("a page of the schema: %+v %v", page, err)
	}
	s.looked = portTransaction
	if _, err := changes("INSERT INTO a (p) VALUES (1)"); !errors.Is(err, errCQLTime) {
		t.Errorf("reading the schema for too long: %v", err)
	}

	half := &halfMessage{sent: strings.NewReader("\x04\x00\x00\x07\x07\x00\x10\x00\x00text")}
	client.Conn, s.in, s.signed = half, bufio.NewReader(s.c), true
	client.signed.Store(true)
	if _, err := s.receive(); err == nil || time.Until(half.by) > cqlMessageTime {
		t.Errorf("half a message may wait until %v: %v", half.by, err)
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
