package storagefault

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// noted keeps what a helper reports instead of failing the test.
type noted struct {
	testing.TB
	errors []string
}

func (n *noted) Errorf(format string, arguments ...any) {
	n.errors = append(n.errors, fmt.Sprintf(format, arguments...))
}

// counter adds one to a stored number, after it has read it on its own.
func counter(db *sql.DB, failed int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := func() error {
			before, err := db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return err
			}
			var n int
			if err = before.QueryRow("SELECT n FROM counter").Scan(&n); err != nil {
				_ = before.Rollback()
				return err
			}
			if err = before.Commit(); err != nil {
				return err
			}
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err = tx.Exec("UPDATE counter SET n=?", n+1); err != nil {
				return err
			}
			return tx.Commit()
		}()
		if err != nil {
			http.Error(w, err.Error(), failed)
		}
	}
}

func TestAFaultIsFoundAndUndone(t *testing.T) {
	for failed, faults := range map[int]int{http.StatusInternalServerError: 0, http.StatusNotFound: 1} {
		db := Open(t)
		if _, err := db.Exec("CREATE TABLE counter(n INTEGER NOT NULL); INSERT INTO counter VALUES(0)"); err != nil {
			t.Fatal(err)
		}
		places.Clear()
		notes := &noted{TB: t}
		db.t = notes
		served := 0
		handler := counter(db.DB, failed)
		counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++; handler(w, r) })
		for i := range 3 {
			w := httptest.NewRecorder()
			db.Serve(counted, w, httptest.NewRequest("POST", "/count", strings.NewReader("body")))
			if w.Code != http.StatusOK {
				t.Fatalf("request %d: %d %s", i, w.Code, w.Body)
			}
		}
		var n int
		if err := db.QueryRow("SELECT n FROM counter").Scan(&n); err != nil || n != 3 {
			t.Errorf("3 requests counted %d, %v", n, err)
		}
		// Each fault once, then the attempt that finds none, and the answer.
		if served < 12 || served > 30 {
			t.Errorf("the handler served %d requests", served)
		}
		if len(notes.errors) != faults || faults > 0 && !strings.Contains(notes.errors[0], "POST /count answers a storage fault with 404 injected storage fault") {
			t.Errorf("a service that answers %d: %q", failed, notes.errors)
		}
	}
}
