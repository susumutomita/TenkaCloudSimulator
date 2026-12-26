// Package storagefault lets a test show that a service does not answer a storage
// failure with a refusal such as 404. It serves each request of a test once more
// for every place where its storage work can fail and has not failed before in
// this process, and undoes each attempt, so the test itself still sees one
// request. An attempt that ignores the failure and answers as usual is not
// reported. A request that the service accepts is also served with its members
// and parameters changed, to show that none of them makes the service fail. No other goroutine may write to the store meanwhile: its work would
// be undone too. Only tests import it.
package storagefault

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver" // the driver that this one wraps

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

var errStorage = errors.New("injected storage fault")

const driverName = "sqlite3-storagefault"

var register = sync.OnceFunc(func() {
	probe, _ := sql.Open("sqlite3", "file::memory:")
	defer probe.Close()
	sql.Register(driverName, faultDriver{probe.Driver()})
})

var (
	injectors sync.Map // data source name -> *injector
	places    sync.Map // place -> true
	opened    sync.Map // *sql.DB -> *DB
)

// place is one call that led to storage work which failed in this way.
type place struct {
	kind    string
	counter uintptr
}

// injector decides which storage work fails.
type injector struct {
	active atomic.Bool
	outer  []uintptr // the end of the stack, which belongs to the test
	hit    atomic.Pointer[string]
}

// first reports whether a function on the way to the caller calls from a place
// where no fault of this kind has come back yet. A run has one fault at most.
func (i *injector) first(kind string) bool {
	if !i.active.Load() || i.hit.Load() != nil {
		return false
	}
	var frames [256]uintptr
	stack := frames[:runtime.Callers(2, frames[:])]
	inner := len(stack) - len(i.outer)
	if inner < 0 || !slices.Equal(stack[inner:], i.outer) {
		return false // work in the background
	}
	found := false
	for _, counter := range stack[:inner] {
		if _, known := places.LoadOrStore(place{kind, counter}, true); !known {
			found = true
		}
	}
	if found {
		i.hit.Store(&kind)
	}
	return found
}

func (i *injector) step() error {
	if i.first("storage") {
		return errStorage
	}
	return nil
}

// DB is a state database whose storage work can fail.
type DB struct {
	*sql.DB
	t      testing.TB
	faults *injector
	busy   sync.RWMutex // held by requests, and alone while faults are injected
}

// Open returns a new state database in a directory of the test.
func Open(t testing.TB) *DB {
	t.Helper()
	return OpenAt(t, filepath.Join(t.TempDir(), "state.db"))
}

// OpenAt opens the state database at path, for a test that opens it again.
func OpenAt(t testing.TB, path string) *DB {
	t.Helper()
	register()
	if path == ":memory:" {
		path = filepath.Join(t.TempDir(), "state.db")
	}
	store, err := core.New(path)
	if err == nil {
		err = store.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	// The connection parameters of internal/core/store.go.
	params := url.Values{"_txlock": {"immediate"}, "_pragma": {"busy_timeout(5000)", "foreign_keys(ON)"}}
	name := (&url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}).String()
	d := &DB{t: t, faults: &injector{}}
	injectors.Store(name, d.faults)
	d.DB, _ = sql.Open(driverName, name)
	d.SetMaxOpenConns(1)
	opened.Store(d.DB, d)
	t.Cleanup(func() {
		_ = d.Close()
		opened.Delete(d.DB)
		injectors.Delete(name)
	})
	return d
}

// Database returns the connection pool, as the store of internal/core does.
func (d *DB) Database() *sql.DB { return d.DB }

// Serve serves the request with the database of h, which it only answers when
// this package has not opened it.
func Serve(db *sql.DB, h http.Handler, w http.ResponseWriter, r *http.Request) {
	if d, ok := opened.Load(db); ok {
		d := d.(*DB)
		d.t.Helper()
		d.Serve(h, w, r)
		return
	}
	h.ServeHTTP(w, r)
}

// Serve answers a request after it has served it with every new fault, and with
// changes when it is accepted. A fault must come back as a server error, unless
// it does not change the status, and a change must not lead to one. A
// request that runs at the same time as others is only answered.
func (d *DB) Serve(h http.Handler, w http.ResponseWriter, r *http.Request) {
	d.t.Helper()
	if d.Ping() != nil { // the test has closed it
		h.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		d.t.Fatal(err)
	}
	again := func() *http.Request {
		copied := r.Clone(r.Context())
		copied.Body = io.NopCloser(bytes.NewReader(body))
		return copied
	}
	if d.busy.TryLock() {
		if d.sweep(h, again) < 300 {
			d.change(h, again, body)
		}
		d.busy.Unlock()
	}
	d.busy.RLock()
	defer d.busy.RUnlock()
	h.ServeHTTP(w, again())
}

// sweep returns the status of the request without a fault.
func (d *DB) sweep(h http.Handler, request func() *http.Request) int {
	d.t.Helper()
	misreported := map[int]string{}
	for {
		recorder := httptest.NewRecorder()
		kind := ""
		if err := d.undone(func() { kind = d.inject(func() { h.ServeHTTP(recorder, request()) }) }); err != nil {
			d.t.Fatal(err)
		}
		if kind == "storage" && recorder.Code < 500 {
			misreported[recorder.Code] = recorder.Body.String()
		}
		if kind != "" {
			continue
		}
		for code, answer := range misreported {
			if code != recorder.Code {
				r := request()
				d.t.Errorf("%s %s answers a storage fault with %d %.300s", r.Method, r.URL, code, answer)
			}
		}
		return recorder.Code
	}
}

// inject runs do with one fault at a place that has not met one yet and
// returns its kind, or nothing when there was no such place.
func (d *DB) inject(do func()) string {
	var frames [256]uintptr
	d.faults.outer = frames[:runtime.Callers(2, frames[:])]
	d.faults.hit.Store(nil)
	d.faults.active.Store(true)
	defer d.faults.active.Store(false)
	do()
	if hit := d.faults.hit.Load(); hit != nil {
		return *hit
	}
	return ""
}

// undone runs do in one transaction and rolls it back.
func (d *DB) undone(do func()) error {
	if err := d.hold(true); err != nil {
		return err
	}
	do()
	return d.hold(false)
}

func (d *DB) hold(begin bool) error {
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

type faultDriver struct{ driver.Driver }

func (d faultDriver) Open(name string) (driver.Conn, error) {
	faults, _ := injectors.Load(name)
	base, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultConn{sqliteConn: base.(sqliteConn), faults: faults.(*injector)}, nil
}

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.NamedValueChecker
	Raw() *sqlite3.Conn
}

// faultConn fails before it begins a transaction, prepares or runs a statement.
type faultConn struct {
	sqliteConn
	faults *injector
	// held says that one transaction around everything will be rolled back, so
	// the transactions in it are savepoints.
	held bool
}

func (c *faultConn) exec(statement string) error {
	_, err := c.sqliteConn.ExecContext(context.Background(), statement, nil)
	return err
}

func (c *faultConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	if !c.held {
		tx, err := c.sqliteConn.BeginTx(ctx, options)
		return faultTx{tx, c.faults}, err
	}
	if options.ReadOnly {
		return faultTx{heldTx{c, "; PRAGMA query_only=off"}, c.faults}, c.exec("SAVEPOINT held; PRAGMA query_only=on")
	}
	return faultTx{heldTx{c, ""}, c.faults}, c.exec("SAVEPOINT held")
}

func (c *faultConn) ExecContext(ctx context.Context, query string, arguments []driver.NamedValue) (driver.Result, error) {
	if len(arguments) != 0 {
		return nil, driver.ErrSkip // database/sql prepares it instead
	}
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	return c.sqliteConn.ExecContext(ctx, query, arguments)
}

func (c *faultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	statement, err := c.sqliteConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return faultStmt{statement.(sqliteStmt), c.faults}, nil
}

type sqliteStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
}

type faultStmt struct {
	sqliteStmt
	faults *injector
}

func (s faultStmt) QueryContext(ctx context.Context, arguments []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.sqliteStmt.QueryContext(ctx, arguments)
	if err != nil {
		return nil, err
	}
	return &faultRows{Rows: rows, faults: s.faults}, nil
}

// faultRows fails at the first row, or returns one that has lost its values.
type faultRows struct {
	driver.Rows
	faults *injector
	read   bool
}

func (r *faultRows) Next(values []driver.Value) error {
	first := !r.read
	if r.read = true; first && r.faults.first("storage") {
		return errStorage
	}
	err := r.Rows.Next(values)
	if err == nil && first && r.faults.first("damage") {
		clear(values)
	}
	return err
}

type faultTx struct {
	driver.Tx
	faults *injector
}

func (t faultTx) Commit() error {
	if err := t.faults.step(); err != nil {
		_ = t.Rollback()
		return err
	}
	return t.Tx.Commit()
}

// heldTx is a transaction inside the one that is rolled back in the end.
type heldTx struct {
	conn     *faultConn
	writable string
}

func (t heldTx) Commit() error   { return t.conn.exec("RELEASE held" + t.writable) }
func (t heldTx) Rollback() error { return t.conn.exec("ROLLBACK TO held; RELEASE held" + t.writable) }
