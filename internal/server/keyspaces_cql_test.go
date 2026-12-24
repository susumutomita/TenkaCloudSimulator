package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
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

// cqlClient speaks version 4 of the native protocol.
type cqlClient struct {
	t *testing.T
	net.Conn
	next []byte // the paging state of the last answer
}

func (h *portHost) cql() *cqlClient {
	return &cqlClient{t: h.t, Conn: h.dial(h.port("/keyspace/system/table/local"))}
}

func cqlText(s string) string { return string(binary.BigEndian.AppendUint16(nil, uint16(len(s)))) + s }
func cqlLong(s string) string { return string(binary.BigEndian.AppendUint32(nil, uint32(len(s)))) + s }

// send returns the opcode and the body of the answer, 0xff when there is none.
func (c *cqlClient) send(opcode byte, body string) (byte, []byte) {
	if _, err := io.WriteString(c, "\x04\x00\x00\x07"+string(opcode)+cqlLong(body)); err != nil {
		return 0xff, nil
	}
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
	opcode, b := c.send(0x07, cqlLong(text)+"\x00\x06"+string([]byte{flags})+options)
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

	// A row that only UPDATE wrote ends with its last column.
	check("UPDATE t SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("DELETE v FROM t WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("DELETE v FROM t WHERE p = 'q' AND c = 1 AND d = 'one'", "ok")
	check("SELECT p FROM t WHERE p = 'u'", "")
	check("SELECT p, n FROM t WHERE p = 'q'", "q 1")
	check("UPDATE t USING TTL 1 SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "error 2200")
	h.keyspaces(h.token, "UpdateTable", `{"keyspaceName":"shop","tableName":"t","ttl":{"status":"ENABLED"}}`, 200)
	check("UPDATE t USING TTL 1 SET v = 'x' WHERE p = 'u' AND c = 1 AND d = 'u'", "ok")
	check("UPDATE t USING TTL 1 SET v = 'x' WHERE p = 'q' AND c = 1 AND d = 'one'", "ok")
	check("SELECT v, n FROM t WHERE p = 'q'", "x 1")
	time.Sleep(2 * time.Second)
	check("SELECT COUNT(*) FROM t WHERE p = 'u'", "0000000000000000")
	check("SELECT v, n FROM t WHERE p = 'q'", "null 1")

	h.stop()
	h = startPorts(t, path)
	c = h.cqlAs(h.token)
	check("SELECT n FROM shop.t WHERE p = 'q'", "1")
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
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var left int
	if err := db.QueryRow("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows of deleted tables are left: %v", left, err)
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
	arn := "arn:aws:cassandra:us-east-1:000000000000:/keyspace/"
	reader := h.cqlAs(h.participant("reader", `{"Effect":"Allow","Action":"cassandra:Select","Resource":["`+arn+`system*","`+arn+`shop/table/t"]}`))
	for statement, want := range map[string]string{
		"SELECT p FROM shop.t": "", "SELECT key FROM system.local": "local",
		"INSERT INTO shop.t (p) VALUES ('x')":         "error 2100",
		"SELECT * FROM shop.missing":                  "error 2100",
		"DROP TABLE shop.t":                           "error 2100",
		"INSERT INTO system.local (key) VALUES ('x')": "error 2100",
	} {
		if got := reader.query(statement); got != want {
			t.Errorf("%s: got %s, want %s", statement, got, want)
		}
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
	if opcode, b := h.cql().signIn("\x00user\x00" + h.token[1:]); unsigned.answer(opcode, b) != "error 0100" {
		t.Error("a wrong password was accepted")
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
	sign := func(nonce, region string) string {
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		scope := strings.ReplaceAll(now[:10], "-", "") + "/" + region + "/cassandra/aws4_request"
		canonical := "PUT\n/authenticate\nX-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(credentials.AccessKeyID+"/"+scope) + "&X-Amz-Date=" + url.QueryEscape(now) + "&X-Amz-Expires=900\nhost:cassandra\n\nhost\n"
		return "signature=" + signNonce(credentials.SecretAccessKey, now, scope, canonical, nonce) + ",access_key=" + credentials.AccessKeyID + ",amzdate=" + now + ",session_token=" + credentials.SessionToken
	}
	old := ""
	for _, attempt := range []struct {
		region, nonce string
		want          byte
	}{{"us-east-1", "", 0x10}, {"us-west-2", "", 0}, {"us-east-1", "old", 0}} {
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
		if opcode, _ = c.send(0x0F, cqlLong(sign(nonce, attempt.region))); opcode != attempt.want {
			t.Errorf("%+v answered 0x%02x", attempt, opcode)
		}
		if got := c.query("SELECT p FROM shop.t"); attempt.want == 0x10 && got != "" || attempt.want == 0 && got != "closed" {
			t.Errorf("%+v then read %q", attempt, got)
		}
	}
}
