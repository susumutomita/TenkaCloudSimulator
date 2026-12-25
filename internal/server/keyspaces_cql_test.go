package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// cqlClient speaks version 4 of the native protocol, with LOCAL_QUORUM.
type cqlClient struct {
	t *testing.T
	net.Conn
	next           []byte // the paging state of the last answer
	version, level byte
}

func (h *portHost) cql() *cqlClient {
	return &cqlClient{t: h.t, Conn: h.dial(h.port("/keyspace/system/table/local")), version: 4, level: 6}
}

func cqlText(s string) string { return string(binary.BigEndian.AppendUint16(nil, uint16(len(s)))) + s }
func cqlLong(s string) string { return string(binary.BigEndian.AppendUint32(nil, uint32(len(s)))) + s }

const cqlNull, cqlUnset = "\xff\xff\xff\xff", "\xff\xff\xff\xfe" // instead of cqlLong(value)

func cqlInt(n int) string { return cqlLong(string(binary.BigEndian.AppendUint32(nil, uint32(n)))) }

// begin sends a message without the last bytes of its body.
func (c *cqlClient) begin(opcode byte, body string, missing int) error {
	head := binary.BigEndian.AppendUint32([]byte{c.version, 0, 0, 7, opcode}, uint32(len(body)+missing))
	_, err := io.WriteString(c, string(head)+body)
	return err
}

// send returns the opcode and the body of the answer, 0xff when there is none.
func (c *cqlClient) send(opcode byte, body string) (byte, []byte) {
	if c.begin(opcode, body, 0) != nil {
		return 0xff, nil
	}
	return c.receive()
}

func (c *cqlClient) receive() (byte, []byte) {
	head := make([]byte, 9)
	if _, err := io.ReadFull(c, head); err != nil {
		return 0xff, nil
	}
	answer := make([]byte, binary.BigEndian.Uint32(head[5:]))
	if _, err := io.ReadFull(c, answer); err != nil || head[3] != 7 {
		return 0xff, nil
	}
	return head[4], answer
}

// signIn returns the opcode of the answer to the last token.
func (c *cqlClient) signIn(token string) (byte, []byte) {
	if opcode, _ := c.send(0x01, "\x00\x01"+cqlText("CQL_VERSION")+cqlText("3.4.4")); opcode != 0x03 {
		c.t.Fatalf("STARTUP answered 0x%02x", opcode)
	}
	return c.send(0x0F, cqlLong(token))
}

func (h *portHost) cqlAs(token string) *cqlClient {
	h.t.Helper()
	c := h.cql()
	if opcode, _ := c.signIn("\x00user\x00" + token); opcode != 0x10 {
		h.t.Fatalf("sign-in answered 0x%02x", opcode)
	}
	return c
}

// query returns the rows as text, or the code of the error.
func (c *cqlClient) query(text string) string { return c.page(text, 100, nil) }

func (c *cqlClient) page(text string, size int, state []byte) string {
	flags, options := byte(0x04), string(binary.BigEndian.AppendUint32(nil, uint32(size)))
	if state != nil {
		flags, options = 0x0C, options+cqlLong(string(state))
	}
	opcode, b := c.send(0x07, cqlLong(text)+string([]byte{0, c.level, flags})+options)
	return c.answer(opcode, b)
}

// bind runs a statement, or a prepared one, with encoded values.
func (c *cqlClient) bind(opcode byte, statement string, values ...string) string {
	opcode, b := c.send(opcode, statement+string([]byte{0, c.level, 1, 0, byte(len(values))})+strings.Join(values, ""))
	return c.answer(opcode, b)
}

// batch sends a BATCH message, of kind 0 for a logged one.
func (c *cqlClient) batch(kind byte, statements ...string) string {
	body := string([]byte{kind, 0, byte(len(statements))})
	for _, statement := range statements {
		body += "\x00" + cqlLong(statement) + "\x00\x00"
	}
	opcode, b := c.send(0x0D, body+string([]byte{0, c.level, 0}))
	return c.answer(opcode, b)
}

func (c *cqlClient) answer(opcode byte, b []byte) string {
	number := func() int {
		n := int(int32(binary.BigEndian.Uint32(b)))
		b = b[4:]
		return n
	}
	short := func() int {
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		return n
	}
	name := func() string {
		n := short()
		s := string(b[:n])
		b = b[n:]
		return s
	}
	c.next = nil
	if opcode == 0xff {
		return "closed"
	}
	if opcode == 0 {
		return fmt.Sprintf("error %04x", number())
	}
	if kind := number(); opcode != 8 || kind != 2 {
		return "ok"
	}
	flags, columns := number(), number()
	if flags&2 != 0 {
		n := number()
		c.next, b = b[:n:n], b[n:]
	}
	name()
	name()
	types := make([]int, columns)
	for i := range types {
		name()
		types[i] = short()
	}
	rows := make([]string, number())
	for r := range rows {
		values := make([]string, columns)
		for i := range values {
			n := number()
			if n < 0 {
				values[i] = "null"
				continue
			}
			values[i] = string(b[:n])
			if types[i] == 0x09 {
				values[i] = fmt.Sprint(int32(binary.BigEndian.Uint32(b)))
			} else if types[i] != 0x0D {
				values[i] = fmt.Sprintf("%x", b[:n])
			}
			b = b[n:]
		}
		rows[r] = strings.Join(values, " ")
	}
	return strings.Join(rows, ", ")
}

func (h *portHost) keyspaces(token, operation, body string, want int) {
	h.t.Helper()
	h.json(token, "cassandra", "KeyspacesService."+operation, body, want)
}

func TestCQLClientsReadAndWriteRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	h.keyspaces(h.token, "CreateKeyspace", `{"keyspaceName":"shop"}`, 200)
	c := h.cqlAs(h.token)
	check := func(statement, want string) {
		t.Helper()
		if got := c.query(statement); got != want {
			t.Fatalf("%s\n got %s\nwant %s", statement, got, want)
		}
	}
	check("CREATE TABLE shop.t (p text, c int, d text, v text, n int, PRIMARY KEY (p, c, d)) WITH CLUSTERING ORDER BY (c DESC, d ASC)", "ok")
	check("USE shop", "ok")
	for _, row := range []string{"-5, 'x'", "0, 'a'", "0, 'ab'", "7, ''", "300, 'z'"} {
		check("INSERT INTO t (p, c, d, v) VALUES ('p', "+row+", 'v')", "ok")
	}
	check("INSERT INTO t (p, c, d) VALUES ('q', 1, 'one')", "ok")
	check("SELECT c, d FROM t WHERE p = 'p'", "300 z, 7 , 0 a, 0 ab, -5 x")
	check("SELECT c, d FROM t WHERE p = 'p' ORDER BY c ASC", "-5 x, 0 ab, 0 a, 7 , 300 z")
	check("SELECT c FROM t WHERE p = 'p' AND c <= 7 AND c > -5", "7, 0, 0")
	check("SELECT d FROM t WHERE p = 'p' AND c = 0 AND d > 'a'", "ab")
	check("SELECT c FROM t WHERE c = 0", "error 2200")
	check("SELECT c FROM t WHERE p = 'p' AND v = 'v'", "error 2200")

	// Pages continue behind the last row, in both directions, and keep LIMIT.
	for order, want := range map[string]string{"": "300 7|0 0|-5", " ORDER BY c ASC": "-5 0|0 7|300", " LIMIT 3": "300 7|0"} {
		statement, pages := "SELECT c FROM t WHERE p = 'p'"+order, []string{}
		for state := []byte(nil); len(pages) == 0 || state != nil; state = c.next {
			pages = append(pages, strings.ReplaceAll(c.page(statement, 2, state), ",", ""))
		}
		if got := strings.Join(pages, "|"); got != want {
			t.Fatalf("pages%s: got %s, want %s", order, got, want)
		}
	}

	// Conditions decide before anything of a batch is written.
	check("UPDATE t SET n = 1 WHERE p = 'q' AND c = 1 AND d = 'one' IF n = null", "01")
	check("UPDATE t SET n = 2 WHERE p = 'q' AND c = 1 AND d = 'one' IF n > 1", "00 1")
	check("BEGIN BATCH INSERT INTO t (p, c, d) VALUES ('r', 1, 'r'); UPDATE t SET n = 2 WHERE p = 'q' AND c = 1 AND d = 'one' IF n = 5; APPLY BATCH", "00")
	check("SELECT COUNT(*) FROM t WHERE p = 'r'", "0000000000000000")
	check("BEGIN BATCH DELETE FROM t WHERE p = 'p' AND c = 7 AND d = ''; DELETE v FROM t WHERE p = 'p' AND c = 7 AND d = ''; APPLY BATCH", "error 2200")
	check("DELETE FROM t WHERE p = 'p' AND c >= 0", "ok")

	// A statement that is refused late undoes the ones before it, and a name
	// that stands for many markers does not multiply its value.
	large := strings.Repeat("x", 1<<20)
	check("BEGIN BATCH INSERT INTO t (p, c, d) VALUES ('w', 1, 'w'); INSERT INTO t (p, c, d, v) VALUES ('w', 2, 'w', '"+large+"'); APPLY BATCH", "error 2200")
	check("SELECT COUNT(*) FROM t WHERE p = 'w'", "0000000000000000")
	if opcode, b := c.send(0x07, cqlLong("UPDATE t SET n = 1 WHERE p = 'q' AND c = 1 AND d = 'one' IF v = :a AND v = :a AND v = :a")+"\x00\x06\x41\x00\x01"+cqlText("a")+cqlLong(large)); c.answer(opcode, b) != "error 2200" {
		t.Error("a value was used without limit")
	}
	// Every marker of a list is described with the name of its column.
	name := strings.Repeat("n", 200)
	check("CREATE TABLE shop.m (p text PRIMARY KEY, "+name+" list<int>)", "ok")
	if opcode, b := c.send(0x09, cqlLong("INSERT INTO shop.m (p, "+name+") VALUES ('p', [?"+strings.Repeat(",?", 32000)+"])")); c.answer(opcode, b) != "error 2200" {
		t.Error("an answer has no limit")
	}
	check("SELECT c, v FROM t WHERE p = 'p'", "-5 v")
	c.checkMeaning(h, check)
	c.checkLimits(h, check)

	// A row that only UPDATE wrote ends with its last column.
	check("UPDATE t SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("DELETE v FROM t WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("DELETE v FROM t WHERE p = 'q' AND c = 1 AND d = 'one'", "ok")
	check("SELECT p FROM t WHERE p = 'u'", "")
	check("SELECT p, n FROM t WHERE p = 'q'", "q 1")
	check("UPDATE t USING TTL 1 SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "error 2200")
	h.keyspaces(h.token, "UpdateTable", `{"keyspaceName":"shop","tableName":"t","ttl":{"status":"ENABLED"}}`, 200)
	// A Time to Live counts whole seconds, so one second can be over at once.
	check("UPDATE t USING TTL 3 SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("UPDATE t USING TTL 3 SET v = 'x' WHERE p = 'q' AND c = 1 AND d = 'one'", "ok")
	check("SELECT v, n FROM t WHERE p = 'q'", "x 1")
	time.Sleep(3 * time.Second)
	check("SELECT p FROM brief", "b, d")
	check("SELECT COUNT(*) FROM t WHERE p = 'u'", "0000000000000000")
	check("SELECT v, n FROM t WHERE p = 'q'", "null 1")

	h.stop()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for table, size := range map[string]int{"u": 17 << 20, "wide": 48 << 20} {
		if _, err := db.Exec("UPDATE aws_catalog_keyspaces_rows SET size=? WHERE id=(SELECT MIN(r.id) FROM aws_catalog_keyspaces_rows r JOIN aws_catalog_resources c ON r.owner=c.seq WHERE c.service='keyspaces' AND c.name=?)", size, table); err != nil {
			t.Fatal(err)
		}
	}
	h = startPorts(t, path)
	c = h.cqlAs(h.token)
	check("SELECT n FROM shop.t WHERE p = 'q'", "1")
	check("INSERT INTO shop.t (p, c, d) VALUES ('new', 1, '')", "error 2200") // all tables hold too much
	check("DELETE FROM shop.wide WHERE p = 1", "ok")
	check("INSERT INTO shop.t (p, c, d) VALUES ('new', 1, '')", "ok")
	check("INSERT INTO shop.u (p) VALUES (9)", "error 2200") // one table does
	check("DROP TABLE shop.t", "ok")
	check("CREATE TABLE shop.t (p text PRIMARY KEY, n int)", "ok")
	check("SELECT * FROM shop.t", "")
	h.keyspaces(h.token, "DeleteKeyspace", `{"keyspaceName":"shop"}`, 200)
	for deadline := time.Now().Add(20 * time.Second); c.query("SELECT key FROM system.local") != "closed"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection outlives the last keyspace")
		}
	}

	h.stop()
	var left int
	if err := db.QueryRow("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows of deleted tables are left: %v", left, err)
	}
}

// checkMeaning checks what the developer guide, or else Cassandra, says about
// statements that a client could also expect to mean something else.
func (c *cqlClient) checkMeaning(h *portHost, check func(statement, want string)) {
	h.t.Helper()
	for _, step := range [][2]string{
		{`CREATE TYPE "Mixed" (a int)`, "error 2200"},
		{`DROP TYPE IF EXISTS "Mixed"`, "error 2200"},
		{`CREATE TYPE place (Street text, "City" text, n int)`, "ok"},
		{"CREATE TABLE u (p int PRIMARY KEY, a frozen<place>, v text)", "ok"},
		{"CREATE TABLE brief (p text PRIMARY KEY, v text) WITH default_time_to_live = 1", "ok"},
		{"CREATE TABLE s (p int, c int, s text STATIC, v smallint, PRIMARY KEY (p, c))", "ok"},

		{`INSERT INTO u (p, a) VALUES (1, {STREET: 's', "City": 'c'})`, "ok"},
		{"INSERT INTO u (p, a) VALUES (1, {street: 's', city: 'c'})", "error 2200"},
		{`INSERT INTO u (p, a) VALUES (1, {"Street": 's'})`, "error 2200"},
		{"INSERT INTO u (p, a) VALUES (1, {street: 's', STREET: 's'})", "error 2200"},
		{`UPDATE u SET v = 'x' WHERE p = 1 IF a = {"City": 'c', street: 's', n: null}`, "01"},

		{"UPDATE u SET v = 'x' WHERE p = 2 IF v = 'y'", "00"},
		{"UPDATE u SET v = 'x' WHERE p = 2 IF EXISTS", "00"},
		{"UPDATE u SET v = 'x' WHERE p = 2 IF v = null AND v != 'y'", "01"},
		{"INSERT INTO t (p, c, d) VALUES ('q', 1, 'one') IF NOT EXISTS", "00 q 1 one 1 null"},

		{"BEGIN BATCH UPDATE u SET v = 'a' WHERE p = 2 IF v = 'x'; UPDATE u SET v = 'a' WHERE p = 3 IF v = null; APPLY BATCH", "01"},
		{"BEGIN UNLOGGED BATCH UPDATE u SET v = 'b' WHERE p = 2 IF v = 'a'; UPDATE u SET v = 'b' WHERE p = 3; APPLY BATCH", "error 2200"},
		{"BEGIN UNLOGGED BATCH UPDATE u SET v = 'b' WHERE p = 2 IF v = 'a'; UPDATE s SET v = 1 WHERE p = 2 AND c = 1; APPLY BATCH", "error 2200"},
		{"BEGIN UNLOGGED BATCH UPDATE u SET v = 'a' WHERE p = 2; INSERT INTO s (p, c) VALUES (3, 1); APPLY BATCH", "ok"},
		{"BEGIN UNLOGGED BATCH UPDATE t SET n = 1 WHERE p = 'k' AND c = 1 AND d = '' IF n = null; UPDATE t SET n = 1 WHERE p = 'k' AND c = 2 AND d = ''; APPLY BATCH", "01"},
		{"BEGIN BATCH DELETE FROM t WHERE p = 'k'; APPLY BATCH", "error 2200"},
		{"SELECT c FROM t WHERE p = 'k' ORDER BY c", "2, 1"},
		{"SELECT c FROM t WHERE p = 'k' ORDER BY c ASC, d", "error 2200"},
		{"SELECT c FROM t WHERE p = 'k' LIMIT 0", "error 2200"},

		{"INSERT INTO brief (p, v) VALUES ('a', 'v')", "ok"},
		{"INSERT INTO brief (p, v) VALUES ('b', 'v') USING TTL null", "ok"},
		{"INSERT INTO brief (p, v) VALUES ('d', 'v') USING TTL 0", "ok"},
		{"INSERT INTO brief (p, v) VALUES ('e', 'v') USING TTL -1", "error 2200"},
		{"INSERT INTO brief (p, v) VALUES ('e', 'v') USING TTL 630720001", "error 2200"},
		{"INSERT INTO s (p, c, s) VALUES (1, 1, 's')", "error 2200"},
	} {
		check(step[0], step[1])
	}
	h.keyspaces(h.token, "UpdateTable", `{"keyspaceName":"shop","tableName":"s","clientSideTimestamps":{"status":"ENABLED"}}`, 200)
	check("INSERT INTO s (p, c) VALUES (1, 1)", "error 2200")

	// A value that is not set changes nothing.
	for _, got := range []string{
		c.bind(0x07, cqlLong("INSERT INTO brief (p, v) VALUES ('c', 'v') USING TTL ?"), cqlUnset),
		c.bind(0x07, cqlLong("UPDATE u SET v = 'set' WHERE p = ?"), cqlInt(4)),
		c.bind(0x07, cqlLong("INSERT INTO u (p, v) VALUES (?, ?)"), cqlInt(4), cqlUnset),
	} {
		if got != "ok" {
			h.t.Errorf("a statement with values: %s", got)
		}
	}
	check("SELECT v FROM u WHERE p = 4", "set")

	// A prepared statement keeps its keyspace, and a batch names the table of
	// each marker.
	prepare := func(text, described string) string {
		h.t.Helper()
		opcode, b := c.send(0x09, cqlLong(text))
		if opcode != 8 || !strings.Contains(string(b), described) {
			h.t.Fatalf("PREPARE %s: 0x%02x %q", text, opcode, b)
		}
		id, flags, _ := strings.Cut(string(b[6:]), text)
		if one := flags[3] == 1; one == strings.HasPrefix(text, "BEGIN") {
			h.t.Errorf("PREPARE %s: one table for all markers is %v", text, one)
		}
		return cqlText(id + text)
	}
	one := prepare("SELECT v FROM u WHERE p = ?", cqlText("shop")+cqlText("u")+cqlText("p"))
	batch := prepare("BEGIN BATCH INSERT INTO u (p, v) VALUES (?, ?); INSERT INTO brief (p) VALUES (?); APPLY BATCH", cqlText("shop")+cqlText("brief")+cqlText("p"))
	check("USE system", "ok")
	if got := c.bind(0x0A, batch, cqlInt(5), cqlLong("five"), cqlLong("f")); got != "ok" {
		h.t.Errorf("a prepared batch: %s", got)
	}
	if got := c.bind(0x0A, one, cqlInt(5)); got != "five" {
		h.t.Errorf("a prepared SELECT: %s", got)
	}
	if got := c.bind(0x0A, cqlText("unknown")); got != "error 2500" {
		h.t.Errorf("a statement that was not prepared: %s", got)
	}
	check("USE shop", "ok")

	c.level = 1 // ONE
	check("SELECT v FROM u WHERE p = 5", "five")
	check("UPDATE u SET v = 'x' WHERE p = 5", "error 2200")
	if got := c.batch(0, "UPDATE shop.u SET v = 'x' WHERE p = 5"); got != "error 2200" {
		h.t.Errorf("a batch with ONE: %s", got)
	}
	c.level = 4 // QUORUM
	check("SELECT v FROM u WHERE p = 5", "error 2200")
	c.level = 6

	old := h.cqlAs(h.token)
	old.version = 3
	if _, b := old.send(0x07, cqlLong("SELECT v FROM shop.s")+"\x00\x06\x00"); !strings.Contains(string(b), cqlText("org.apache.cassandra.db.marshal.ShortType")) {
		h.t.Errorf("version 3 has no smallint: %q", b)
	}
}

// checkLimits checks the quotas of a statement, and that no client can keep
// the memory of all by announcing messages.
func (c *cqlClient) checkLimits(h *portHost, check func(statement, want string)) {
	h.t.Helper()
	text := func(n int) string { return "'" + strings.Repeat("x", n) + "'" }
	columns := func(n int) (names, values string) {
		for i := range n {
			names, values = names+fmt.Sprintf(", c%d", i), values+", 1"
		}
		return names, values
	}
	batch := func(kind string, n int, statement func(i int) string) string {
		out := "BEGIN " + kind + " "
		for i := range n {
			out += statement(i) + "; "
		}
		return out + "APPLY BATCH"
	}
	many := func(from int) func(int) string {
		return func(i int) string { return fmt.Sprintf("INSERT INTO t (p, c, d) VALUES ('many', %d, '')", from+i) }
	}
	all, _ := columns(226)
	check("CREATE TABLE wide (p int PRIMARY KEY"+strings.ReplaceAll(all, ",", " int,")[4:]+" int)", "ok")
	for _, step := range []struct {
		columns int
		want    string
	}{{225, "ok"}, {226, "error 2200"}, {0, "ok"}, {166, "ok"}, {167, "error 2200"}} {
		if step.columns == 0 {
			check("ALTER TABLE wide WITH default_time_to_live = 1000", "ok")
			continue
		}
		names, values := columns(step.columns)
		check("INSERT INTO wide (p"+names+") VALUES (1"+values+")", step.want)
	}
	for _, step := range [][2]string{
		{"INSERT INTO brief (p) VALUES (" + text(2048) + ")", "ok"},
		{"INSERT INTO brief (p) VALUES (" + text(2049) + ")", "error 2200"},
		{"INSERT INTO t (p, c, d) VALUES ('k', 1, " + text(846) + ")", "ok"},
		{"INSERT INTO t (p, c, d) VALUES ('k', 1, " + text(847) + ")", "error 2200"},
		{"SELECT c FROM t WHERE p = 'k' AND c = 1 AND d > " + text(847), "error 2200"},
		{"SELECT c FROM t WHERE p = 'k' AND c = 1 AND d > " + text(500) + " AND d < " + text(501), ""},
		{batch("BATCH", 101, many(0)), "error 2200"},
		{batch("UNLOGGED BATCH", 31, many(0)), "error 2200"},
		{batch("UNLOGGED BATCH", 30, func(int) string { return "UPDATE t SET n = 1 WHERE p = 'large' AND c = 1 AND d = ''" }), "ok"},
	} {
		check(step[0], step[1])
	}
	for i := range 11 {
		check(batch("BATCH", 100, many(100*i)), "ok")
	}
	check("DELETE FROM t WHERE p = 'many'", "error 2200")
	check("DELETE FROM t WHERE p = 'many' AND c >= 100", "ok")
	check("SELECT COUNT(*) FROM t WHERE p = 'many'", "0000000000000064")
	if got := c.batch(1, make([]string, 31)...); got != "error 2200" {
		h.t.Errorf("an unlogged batch of 31 statements: %s", got)
	}
	for i := range 3 {
		check(fmt.Sprintf("INSERT INTO t (p, c, d, v) VALUES ('large', %d, '', %s)", i, text(600_000)), "ok")
	}
	if check("SELECT c FROM t WHERE p = 'large'", "2, 1"); c.next == nil {
		h.t.Error("a page has more than 1 MB")
	}
	check(batch("UNLOGGED BATCH", 30, func(int) string { return "UPDATE t SET n = 1 WHERE p = 'large' AND c = 1 AND d = ''" }), "error 2200")

	large, slow := "SELECT p FROM t WHERE p = 'k' AND c = 1 AND d = '' // "+text(100_000), []*cqlClient{}
	for range 33 {
		slow = append(slow, h.cqlAs(h.token))
		if err := slow[len(slow)-1].begin(0x07, "", 2<<20); err != nil {
			h.t.Fatal(err)
		}
	}
	check(large, "k")
	for _, one := range slow {
		if _, err := io.WriteString(one, strings.Repeat("x", 2<<20-1)); err != nil {
			h.t.Fatal(err)
		}
	}
	got := ""
	for deadline := time.Now().Add(5 * time.Second); got != "error 1001" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got = c.query(large)
	}
	if got != "error 1001" {
		h.t.Errorf("messages of 66 MB have no limit: %s", got)
	}
	for _, one := range slow {
		_ = one.Close()
	}
	for deadline := time.Now().Add(5 * time.Second); c.query(large) != "k"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatal("the memory of clients that left is not free")
		}
	}
}

// signNonce signs a canonical request whose body is the nonce.
func signNonce(secret, now, scope, canonical, nonce string) string {
	hash := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	key := []byte("AWS4" + secret)
	for _, part := range append(strings.Split(scope, "/"), "AWS4-HMAC-SHA256\n"+now+"\n"+scope+"\n"+hash(canonical+hash(nonce))) {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return fmt.Sprintf("%x", key)
}

func TestCQLClientsAreAuthorized(t *testing.T) {
	h := startPorts(t, ":memory:")
	h.keyspaces(h.token, "CreateKeyspace", `{"keyspaceName":"shop"}`, 200)
	operator := h.cqlAs(h.token)
	if got := operator.query("CREATE TABLE shop.t (p text PRIMARY KEY, n int)"); got != "ok" {
		t.Fatal(got)
	}
	if got := operator.query("CREATE TABLE shop.other (p text PRIMARY KEY)"); got != "ok" {
		t.Fatal(got)
	}
	arn := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/"
	reading := h.participant("reader", `{"Effect":"Allow","Action":"cassandra:Select","Resource":["`+arn+`system*","`+arn+`shop/table/t"]}`)
	writing := h.participant("writer", `{"Effect":"Allow","Action":"cassandra:Modify","Resource":"`+arn+`shop/table/t"}`)
	reader, writer := h.cqlAs(reading), h.cqlAs(writing)
	for _, step := range []struct {
		client          *cqlClient
		statement, want string
	}{
		{reader, "SELECT p FROM shop.t", ""},
		{reader, "SELECT key FROM system.local", "local"},
		{reader, "USE shop", "ok"},
		{reader, "INSERT INTO shop.t (p) VALUES ('x')", "error 2100"},
		{reader, "SELECT * FROM shop.missing", "error 2100"},
		{reader, "DROP TABLE shop.t", "error 2100"},
		{reader, "INSERT INTO system.local (key) VALUES ('x')", "error 2100"},
		{reader, "CREATE TABLE shop.n (p int PRIMARY KEY, v frozen<missing>)", "error 2100"},
		{operator, "CREATE TABLE shop.n (p int PRIMARY KEY, v frozen<missing>)", "error 2200"},
		{writer, "BEGIN BATCH INSERT INTO shop.t (p) VALUES ('x'); INSERT INTO shop.other (p) VALUES ('x'); APPLY BATCH", "error 2100"},
		{writer, "SELECT p FROM shop.t", "error 2100"},
		{writer, "USE shop", "error 2100"},
	} {
		if got := step.client.query(step.statement); got != step.want {
			t.Errorf("%s: got %s, want %s", step.statement, got, step.want)
		}
	}
	if got := writer.batch(0, "INSERT INTO shop.t (p) VALUES ('x')", "INSERT INTO shop.other (p) VALUES ('x')"); got != "error 2100" {
		t.Errorf("the permission for one table of a batch: %s", got)
	}
	if seen, hidden := h.list(reading), h.list(writing); len(seen) != 1 || len(hidden) != 0 {
		t.Errorf("the reader sees %v and the writer %v", seen, hidden)
	}
	// PREPARE describes the columns, so it needs the action as well.
	if opcode, b := reader.send(0x09, cqlLong("UPDATE shop.t SET n = ? WHERE p = ?")); reader.answer(opcode, b) != "error 2100" {
		t.Error("PREPARE was not authorized")
	}

	unsigned := h.cql()
	if got := unsigned.query("SELECT key FROM system.local"); got != "error 000a" {
		t.Errorf("a query before sign-in: %s", got)
	}
	if got := unsigned.query("SELECT key FROM system.local"); got != "closed" {
		t.Errorf("after it: %s", got)
	}
	for _, token := range []string{"\x00user\x00" + h.token[1:], "admin\x00user\x00" + h.token} {
		if opcode, b := h.cql().signIn(token); unsigned.answer(opcode, b) != "error 0100" {
			t.Errorf("%q was accepted", token[:12])
		}
	}
	unsigned = h.cql()
	if err := errors.Join(unsigned.begin(0x0F, "", 64<<10+1), unsigned.SetReadDeadline(time.Now().Add(3*time.Second))); err != nil {
		t.Fatal(err)
	}
	if got := unsigned.answer(unsigned.receive()); got != "error 000a" {
		t.Errorf("a long message before sign-in: %s", got)
	}

	credentials, err := h.access.sdk.Issue(aws.STSSessionRequest{Principal: "app", RoleARN: "arn:aws:iam::000000000000:role/app", RoleID: "AROA-app", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil },
		Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: []core.Statement{{Effect: "Allow", Action: core.StringList{"cassandra:Select"}, Resource: core.StringList{arn + "*"}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	// The answer of the SigV4 plugin to a nonce.
	sign := func(nonce, region string, age time.Duration) string {
		now := time.Now().UTC().Add(-age).Format("2006-01-02T15:04:05.000Z")
		scope := strings.ReplaceAll(now[:10], "-", "") + "/" + region + "/cassandra/aws4_request"
		canonical := "PUT\n/authenticate\nX-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(credentials.AccessKeyID+"/"+scope) + "&X-Amz-Date=" + url.QueryEscape(now) + "&X-Amz-Expires=900\nhost:cassandra\n\nhost\n"
		return "signature=" + signNonce(credentials.SecretAccessKey, now, scope, canonical, nonce) + ",access_key=" + credentials.AccessKeyID + ",amzdate=" + now + ",session_token=" + credentials.SessionToken
	}
	old := ""
	for _, attempt := range []struct {
		region, nonce string
		age           time.Duration
		want          byte
	}{{"us-east-1", "", 0, 0x10}, {"us-west-2", "", 0, 0}, {"us-east-1", "old", 0, 0},
		{"us-east-1", "", 14 * time.Minute, 0x10}, {"us-east-1", "", 16 * time.Minute, 0}, {"us-east-1", "", -6 * time.Minute, 0}} {
		c := h.cql()
		opcode, challenge := c.signIn("SigV4\x00\x00")
		if opcode != 0x0E || !strings.HasPrefix(string(challenge[4:]), "nonce=") {
			t.Fatalf("no challenge: 0x%02x %q", opcode, challenge)
		}
		nonce := string(challenge[10:])
		if attempt.nonce == "old" {
			nonce = old
		}
		old = nonce
		if opcode, _ = c.send(0x0F, cqlLong(sign(nonce, attempt.region, attempt.age))); opcode != attempt.want {
			t.Errorf("%+v answered 0x%02x", attempt, opcode)
		}
		if got := c.query("SELECT p FROM shop.t"); attempt.want == 0x10 && got != "" || attempt.want == 0 && got != "closed" {
			t.Errorf("%+v then read %q", attempt, got)
		}
	}
}
