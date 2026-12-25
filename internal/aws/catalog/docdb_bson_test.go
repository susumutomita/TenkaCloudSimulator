package catalog

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"testing"
	"time"
)

// docdbRandom makes values that are often equal across types.
func docdbRandom(r *rand.Rand, depth int) any {
	switch n := r.IntN(17); {
	case n == 0 && depth < 4:
		d := bsonD{}
		for range r.IntN(3) {
			d = append(d, bsonE{[]string{"a", "b", ""}[r.IntN(3)], docdbRandom(r, depth+1)})
		}
		return d
	case n == 1 && depth < 4:
		list := []any{}
		for range r.IntN(3) {
			list = append(list, docdbRandom(r, depth+1))
		}
		return list
	case n < 5:
		return []any{int32(r.IntN(5) - 2), int64(r.IntN(5) - 2), int64(math.MaxInt64), int64(1) << 53}[r.IntN(4)]
	case n < 8:
		return []float64{-0.0, 0.5, 1, 1.5, 0.1, 1 << 53, 1 << 63, 1e300, 5e-324, math.NaN(), math.Inf(-1), math.Inf(1)}[r.IntN(12)]
	case n < 11: // digits and exponent, or an infinity or NaN
		high := uint64(6176+r.IntN(5)-2) << 49
		return []bsonDecimal{{high, uint64(r.IntN(30))}, {high | 1<<63, uint64(r.IntN(30))}, {0x7800 << 48, 0}, {0x7c00 << 48, 0}, {uint64(r.IntN(12287)) << 49, 7}}[r.IntN(5)]
	}
	return []any{nil, "", "a", true, bsonDate(-1), bsonStamp(1 << 63), bsonBinary{0, "x"}, bsonID{1}, bsonRegex{"a", "i"}, bsonMin{}, bsonMax{}}[r.IntN(11)]
}

func TestDocumentDBComparesAndEncodesValuesConsistently(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 30_000 {
		a, b, c := docdbRandom(r, 0), docdbRandom(r, 0), docdbRandom(r, 0)
		order := bsonCompare(a, b)
		if order != -bsonCompare(b, a) || order <= 0 && bsonCompare(b, c) <= 0 && bsonCompare(a, c) > 0 {
			t.Fatalf("no order: %#v %#v %#v", a, b, c)
		}
		if (order == 0) != bytes.Equal(bsonKey(nil, a), bsonKey(nil, b)) {
			t.Fatalf("compare says %d, and the keys do not: %#v %#v", order, a, b)
		}
		raw, err := bsonEncode(bsonD{{"v", a}, {"w", b}}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		d, err := bsonDecode(raw)
		if again, _ := bsonEncode(d, 1<<20); err != nil || !bytes.Equal(raw, again) {
			t.Fatalf("%v: %x became %x", err, raw, again)
		}
		// Damaged input is refused or read as something else, but never crashes.
		for range 3 {
			raw[r.IntN(len(raw))] = byte(r.Uint32())
		}
		_, err = docdbSections(append([]byte{byte(r.IntN(2))}, raw[:r.IntN(len(raw)+1)]...))
		if d, broken := bsonDecode(raw); broken == nil {
			_ = bsonKey(nil, d)
			_, err = bsonEncode(d, 1<<20)
		}
		if refusal := (*docdbError)(nil); err != nil && !errors.As(err, &refusal) {
			t.Fatal(err)
		}
	}
	// Names of the paths of an update, in the order that they are applied in.
	for names, i := []string{"0", "9", "10", "", "01", "1a", "a"}, 0; i < len(names)*len(names); i++ {
		a, b := i/len(names), i%len(names)
		if docdbOrder([]string{"x", names[a]}, []string{"x", names[b]}) != cmp.Compare(a, b) {
			t.Fatalf("no order: %q %q", names[a], names[b])
		}
	}
	deep := bsonD{}
	for range docdbMaxDepth {
		deep = bsonD{{"a", deep}}
	}
	if _, err := bsonEncode(deep, 1<<20); err == nil {
		t.Fatal("a document is nested too deeply")
	}
}

// What a connection cannot show in a short time: a wait, a full simulator, a
// clock that moves on and a statement that has to be interrupted.
func TestDocumentDBBoundsWaitsMessagesCursorsAndStatements(t *testing.T) {
	ports, err := NewLocalPorts()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e := &Engine{cfg: Config{Ports: ports, Now: func() time.Time { return now }}}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	s := &docdbSession{docdbServer: &docdbServer{}, c: &portClient{Conn: server, e: e, signInBy: now.Add(-time.Second)}}
	s.in = bufio.NewReader(s)

	e.docdb.watching.Store(docdbMaxWatching)
	if s.watch(true); s.watching || e.docdb.watching.Load() != docdbMaxWatching {
		t.Fatal("too many connections may wait without signing in")
	}
	if _, err := s.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("a connection has no end of the time to sign in:", err)
	}
	s.watch(false)
	e.docdb.watching.Add(-1)
	s.watch(true)
	message := make([]byte, 16+portFreeHeld+1)
	binary.LittleEndian.PutUint32(message, uint32(len(message)))
	go func() { _, _ = client.Write(message) }()
	if n, err := s.Read(message[:4]); n != 4 || err != nil {
		t.Fatal("a connection that watches cannot wait for longer:", err)
	}
	s.in = bufio.NewReader(io.MultiReader(bytes.NewReader(message[:4]), s))
	s.c.signed.Store(true)
	ports.held = portMaxHeld
	if _, err := s.message(); !errors.Is(err, errDocDBHeld) {
		t.Fatal("the simulator keeps more for its clients than it can:", err)
	}

	tx := &docdbTx{docdbSession: s}
	e.docdb.cursors = map[int64]*docdbCursor{1: {used: now}}
	if now = now.Add(docdbCursorIdle); tx.open(1) == nil {
		t.Fatal("a cursor ends too early")
	}
	if now = now.Add(time.Second); tx.open(1) != nil {
		t.Fatal("a cursor does not end")
	}
	// Those of a deleted or stopped cluster, whose port is closed, make room for others.
	ports.open = map[string]*localPort{"here": {}}
	s.c.target.id = "here"
	left := []bsonRaw{make(bsonRaw, docdbCursorBytes/2-docdbHeldEach)}
	e.docdb.cursors = map[int64]*docdbCursor{1: {port: "here", used: now, left: left}, 2: {port: "gone", used: now, left: left}}
	e.docdb.held = docdbCursorBytes
	documents := []bsonRaw{{}, make(bsonRaw, 0, 1<<10)}
	if _, err := tx.cursor("shop.c", documents, 1, false); err != nil || e.docdb.cursors[1] == nil || e.docdb.held != docdbCursorBytes/2 {
		t.Fatal("the cursors of a deleted cluster:", err, e.docdb.held)
	}
	tx.after()
	for id, c := range e.docdb.cursors {
		if id != 1 && (len(c.left) != 1 || &c.left[0] == &documents[1] || cap(c.left[0]) > docdbHeldEach) {
			t.Fatal("a cursor keeps the documents that its client has, or more room than it counts")
		}
	}
	documents = make([]bsonRaw, 4)
	c := &docdbCursor{left: documents}
	if e.docdb.drop(c, 3); len(c.left) != 1 || &c.left[0] == &documents[3] {
		t.Fatal("a cursor keeps the places of the documents that its client got")
	}

	db, err := sql.Open("sqlite3", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	transaction, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := (docdbStore{transaction, ctx}).Exec("WITH n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n"); err == nil {
		t.Fatal("a statement without end ended")
	}
	if err := errors.Join(transaction.Rollback(), db.Ping()); err != nil {
		t.Fatal(err)
	}
}

func TestADocumentDBCommandEndsWithItsTime(t *testing.T) {
	h := newDocDBHarness(t)
	h.docdbReady("app", "app-0")
	cluster, err := findARN(h.db, "rds", "arn:aws:rds:us-east-1:000000000000:cluster:app")
	if err != nil {
		t.Fatal(err)
	}
	if h.engine.cfg.Ports, err = NewLocalPorts(); err != nil {
		t.Fatal(err)
	}
	c := &portClient{e: h.engine, turn: make(chan struct{}, 1), ctx: context.Background()}
	s, now := &docdbSession{docdbServer: &docdbServer{cluster: cluster}, c: c}, h.engine.cfg.Now
	count := func() error {
		_, err := s.run(docdbCommands["count"], docdbFieldsOf("count", bsonD{{"count", "c"}, {"$db", "shop"}}))
		return err
	}
	if err := count(); err != nil {
		t.Fatal(err)
	}
	// The clock is read after the time of the transaction began, and here all of it is gone.
	h.engine.cfg.Now = func() time.Time { c.until = time.Time{}; return now() }
	if refusal := (*docdbError)(nil); !errors.As(count(), &refusal) || refusal.code != docdbTooMuch {
		t.Fatal("a command without maxTimeMS goes on after its time:", refusal)
	}
}
