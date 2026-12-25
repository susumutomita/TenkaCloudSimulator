// Test-only copy of the storage fault driver used by the aws package sweeps:
// it fails exactly one chosen BEGIN, statement preparation, direct execution,
// or COMMIT so every storage error path can be shown to surface.
package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

// errInjectedStorage is returned at the armed operation.
var errInjectedStorage = errors.New("injected storage fault")

type faultCounter struct {
	seen  atomic.Int64
	armed atomic.Int64
	// fresh fails one operation at a place that hasn't met this kind of fault
	// yet. outer is the end of the stack, which belongs to the test, and hit the
	// kind of the fault.
	fresh atomic.Bool
	outer []uintptr
	hit   atomic.Pointer[string]
	// refuse fails every COMMIT; refused says that there was one.
	refuse, refused atomic.Bool
}

func (c *faultCounter) step() error {
	if c.first("storage") {
		return errInjectedStorage
	}
	if c.armed.Load() == 0 {
		return nil
	}
	if c.seen.Add(1) == c.armed.Load() {
		return errInjectedStorage
	}
	return nil
}

type faultPlace struct {
	kind    string
	counter uintptr // of a call
}

var faultPlaces sync.Map // faultPlace -> true

// first reports whether a function on the way to the caller calls from a place
// where no fault of this kind has come back yet.
func (c *faultCounter) first(kind string) bool {
	if !c.fresh.Load() || c.hit.Load() != nil {
		return false
	}
	var frames [256]uintptr
	stack := frames[:runtime.Callers(2, frames[:])]
	inner := len(stack) - len(c.outer)
	if inner < 0 || !slices.Equal(stack[inner:], c.outer) {
		return false
	}
	found := false
	for _, counter := range stack[:inner] {
		if _, known := faultPlaces.LoadOrStore(faultPlace{kind, counter}, true); !known {
			found = true
		}
	}
	if !found {
		return false
	}
	// What a test puts in the place of another package may answer as it likes.
	for calls := runtime.CallersFrames(stack[:inner]); ; {
		call, more := calls.Next()
		if file := filepath.Base(call.File); strings.HasSuffix(file, "_test.go") && file != "sqlfault_test.go" && file != "engine_test.go" {
			kind = "double"
		}
		if !more {
			break
		}
	}
	c.hit.Store(&kind)
	return true
}

type faultDriver struct{ base driver.Driver }
type faultConn struct {
	base   driver.Conn
	faults *faultCounter
	// held says that one transaction around everything will be rolled back, so
	// the transactions in it are savepoints.
	held bool
}
type faultTx struct {
	base   driver.Tx
	faults *faultCounter
}

var faultCounters sync.Map // DSN -> *faultCounter
var registerFaultDriver sync.Once

const faultDriverName = "sqlite3-catalog-faults"

func (d faultDriver) Open(name string) (driver.Conn, error) {
	c, ok := faultCounters.Load(name)
	if !ok {
		return nil, errors.New("unregistered fault DSN")
	}
	base, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultConn{base: base, faults: c.(*faultCounter)}, nil
}
func (c *faultConn) Prepare(q string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), q)
}
func (c *faultConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	stmt, err := c.base.(driver.ConnPrepareContext).PrepareContext(ctx, q)
	if err != nil || !c.faults.fresh.Load() {
		return stmt, err
	}
	return faultStmt{boundStmt: stmt.(boundStmt), faults: c.faults}, nil
}

type boundStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
}

// faultStmt also fails while its rows are read: at the first one, or with a
// first one that has lost its values.
type faultStmt struct {
	boundStmt
	faults *faultCounter
}
type faultRows struct {
	driver.Rows
	faults *faultCounter
	read   bool
}

func (s faultStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.boundStmt.QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return &faultRows{Rows: rows, faults: s.faults}, nil
}
func (r *faultRows) Next(values []driver.Value) error {
	first := !r.read
	if r.read = true; first && r.faults.first("storage") {
		return errInjectedStorage
	}
	err := r.Rows.Next(values)
	if err == nil && first && r.faults.first("damage") {
		clear(values)
	}
	return err
}
func (c *faultConn) Close() error       { return c.base.Close() }
func (c *faultConn) Raw() *sqlite3.Conn { return c.base.(interface{ Raw() *sqlite3.Conn }).Raw() }
func (c *faultConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	if c.held {
		t := heldTx{conn: c}
		if opts.ReadOnly {
			t.writable = "; PRAGMA query_only=off"
			return &faultTx{base: t, faults: c.faults}, c.exec("SAVEPOINT held; PRAGMA query_only=on")
		}
		return &faultTx{base: t, faults: c.faults}, c.exec("SAVEPOINT held")
	}
	t, err := c.base.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &faultTx{base: t, faults: c.faults}, nil
}
func (c *faultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) != 0 {
		return nil, driver.ErrSkip // database/sql prepares instead; counted there
	}
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	return c.base.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c *faultConn) exec(statement string) error {
	_, err := c.base.(driver.ExecerContext).ExecContext(context.Background(), statement, nil)
	return err
}
func (c *faultConn) CheckNamedValue(v *driver.NamedValue) error {
	return c.base.(driver.NamedValueChecker).CheckNamedValue(v)
}
func (t *faultTx) Commit() error {
	err := t.faults.step()
	if held, ok := t.base.(heldTx); ok && held.writable == "" && t.faults.refuse.Load() {
		t.faults.refused.Store(true)
		err = errInjectedStorage
	}
	if err != nil {
		_ = t.base.Rollback()
		return err
	}
	return t.base.Commit()
}
func (t *faultTx) Rollback() error { return t.base.Rollback() }

// heldTx is a transaction inside the one that is rolled back in the end.
type heldTx struct {
	conn     *faultConn
	writable string
}

func (t heldTx) Commit() error   { return t.conn.exec("RELEASE held" + t.writable) }
func (t heldTx) Rollback() error { return t.conn.exec("ROLLBACK TO held; RELEASE held" + t.writable) }

// faultDB is a real file-backed SQLite database whose driver can fail one chosen
// operation. It is configured like the simulator's own state connection.
type faultDB struct {
	*sql.DB
	faults *faultCounter
}

// newFaultDB opens a fresh database file in a test temporary directory.
func newFaultDB(t testing.TB) *faultDB {
	t.Helper()
	return openFaultDB(t, filepath.Join(t.TempDir(), "state.db"))
}

func openFaultDB(t testing.TB, path string) *faultDB {
	t.Helper()
	registerFaultDriver.Do(func() {
		probe, err := sql.Open("sqlite3", "file::memory:")
		if err != nil {
			panic(err)
		}
		sql.Register(faultDriverName, faultDriver{base: probe.Driver()})
		_ = probe.Close()
	})
	// The same connection parameters as the production store
	// (internal/core/store.go), so read-only transactions behave alike.
	params := url.Values{"_txlock": {"immediate"}, "_pragma": {"busy_timeout(5000)", "foreign_keys(ON)"}}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}).String()
	c := &faultCounter{}
	faultCounters.Store(dsn, c)
	t.Cleanup(func() { faultCounters.Delete(dsn) })
	db, err := sql.Open(faultDriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec("PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;"); err != nil {
		t.Fatal(err)
	}
	return &faultDB{DB: db, faults: c}
}

// arm fails the at-th operation from now on; disarm stops injecting.
func (d *faultDB) arm(at int64) { d.faults.seen.Store(0); d.faults.armed.Store(at) }
func (d *faultDB) disarm()      { d.faults.armed.Store(0) }

// fresh runs do with a fault at a place that hasn't met one yet and returns the
// kind of the fault, or nothing when there was no such place.
func (d *faultDB) fresh(do func()) string {
	var frames [256]uintptr
	d.faults.outer = frames[:runtime.Callers(2, frames[:])]
	d.faults.hit.Store(nil)
	d.faults.fresh.Store(true)
	defer d.faults.fresh.Store(false)
	do()
	if hit := d.faults.hit.Load(); hit != nil {
		return *hit
	}
	return ""
}

// hold begins the transaction around everything that runs until the next call,
// which rolls it back. Work in the background belongs to one side of it.
func (d *faultDB) hold(begin bool) error {
	if _, used := openSearchReclaimers.Load(d.DB); used {
		openSearchReclaimWait(d.DB)
	}
	conn, err := d.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(raw any) error {
		c := raw.(*faultConn)
		if c.held == begin {
			return errors.New("the connection was replaced")
		}
		if c.held = begin; begin {
			return c.exec("BEGIN IMMEDIATE")
		}
		return c.exec("ROLLBACK")
	})
}

// dump renders every user table in a stable order so a failed operation can be
// proven to have left no partial write behind.
func (d *faultDB) dump(t testing.TB) string {
	t.Helper()
	d.disarm()
	rows, err := d.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	_ = rows.Close()
	var out strings.Builder
	for _, table := range tables {
		r, err := d.Query(`SELECT * FROM "` + table + `" ORDER BY rowid`)
		if err != nil {
			r, err = d.Query(`SELECT * FROM "` + table + `"`)
		}
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		for r.Next() {
			values := make([]any, len(cols))
			pointers := make([]any, len(cols))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err = r.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %v\n", table, values)
		}
		_ = r.Close()
	}
	return out.String()
}

// Mode selects what a failed run must preserve.
type faultMode int

const (
	// faultReported only requires the injected failure to surface as an error.
	faultReported faultMode = iota
	// faultAtomic also requires every table to be unchanged after a failed run.
	faultAtomic
	// faultRecover requires a fault-free retry of the same operation to succeed.
	faultRecover
)

// sweepFaultsMode counts the driver operations of a fault-free run of the operation
// returned by setup, then reruns it on a fresh database once per operation,
// failing a different one each time. A run may absorb a best-effort fault, but
// at least one run must fail. It returns the number of failed runs.
func sweepFaultsMode(t *testing.T, mode faultMode, setup func(t *testing.T, db *sql.DB) func(context.Context) error) int {
	t.Helper()
	clean := newFaultDB(t)
	op := setup(t, clean.DB)
	clean.arm(1 << 62)
	if err := op(context.Background()); err != nil {
		t.Fatal("fault-free run failed:", err)
	}
	total := clean.faults.seen.Load()
	clean.disarm()
	if total == 0 {
		t.Fatal("operation performed no storage work")
	}
	failed := 0
	for at := int64(1); at <= total; at++ {
		db := newFaultDB(t)
		op := setup(t, db.DB)
		before := db.dump(t)
		db.arm(at)
		err := op(context.Background())
		db.disarm()
		if err == nil {
			continue
		}
		failed++
		if mode == faultAtomic {
			if after := db.dump(t); after != before {
				t.Fatalf("fault at operation %d/%d (%v) left a partial write:\nbefore:\n%s\nafter:\n%s", at, total, err, before, after)
			}
		}
		if mode == faultRecover {
			if err := op(context.Background()); err != nil {
				t.Fatalf("retry after fault at operation %d/%d did not recover: %v", at, total, err)
			}
		}
	}
	if failed == 0 {
		t.Fatal("no injected storage fault was reported")
	}
	return failed
}
