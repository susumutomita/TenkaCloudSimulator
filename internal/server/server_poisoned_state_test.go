package server

import (
	"database/sql"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A state file can have a foreign table in the place of one of the simulator.
// Composition either refuses the file, releasing everything it opened, or never
// touches that name during startup. Every refusal must leave the file reopenable
// once repaired. core.New refuses a view, whatever its name.
func TestCompositionRefusesStateWithForeignObjectsInPlaceOfTables(t *testing.T) {
	sweepPoisonedState(t, 0)
}

func TestCompositionRefusesStateWithForeignObjectsInPlaceOfTablesRemaining(t *testing.T) {
	sweepPoisonedState(t, 1)
}

func TestCompositionRefusesStateWithForeignObjectsInPlaceOfTablesThird(t *testing.T) {
	sweepPoisonedState(t, 2)
}

func TestCompositionRefusesStateWithForeignObjectsInPlaceOfTablesFourth(t *testing.T) {
	sweepPoisonedState(t, 3)
}

func sweepPoisonedState(t *testing.T, part int) {
	t.Helper()
	base := filepath.Join(t.TempDir(), "reference.db")
	_, closeAll, err := NewWithProviders(base, DefaultProviderConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err = closeAll(); err != nil {
		t.Fatal(err)
	}
	reference, err := sql.Open("sqlite3", "file:"+base)
	if err != nil {
		t.Fatal(err)
	}
	// Each CI shard creates its own reference database. Table names give all shards the same ordering.
	rows, err := reference.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT IN ('buckets','objects','identity_policies') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	reference.Close()
	if len(names) < 40 {
		t.Fatalf("reference composition created only %d tables", len(names))
	}
	// The compositions share no state, so the tables are checked in parallel.
	checked := 0
	var refusals atomic.Int64
	t.Run("tables", func(t *testing.T) {
		for i := part; i < len(names); i += 4 {
			checked++
			t.Run(names[i], func(t *testing.T) {
				t.Parallel()
				if refusesForeignObject(t, names[i]) {
					refusals.Add(1)
				}
			})
		}
	})
	refused := int(refusals.Load())
	t.Logf("checked %d of %d tables; refused %d", checked, len(names), refused)
	// Without a refusal, nothing above has checked that one releases the file.
	if refused == 0 {
		t.Fatal("no foreign object was refused at startup in this shard")
	}
}

// refusesForeignObject composes a state file in which a foreign table has the
// name of the table. It reports whether the composition refused the file.
func refusesForeignObject(t *testing.T, name string) bool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "poisoned.db")
	state, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = state.Database().Exec(`CREATE TABLE "` + name + `"(foreign_object)`); err != nil {
		t.Fatal(err)
	}
	if err = state.Close(); err != nil {
		t.Fatal(err)
	}
	h, closeState, err := NewWithProviders(path, DefaultProviderConfig())
	if err == nil {
		if err = closeState(); err != nil {
			t.Fatal(err)
		}
		return false
	}
	if h != nil || closeState != nil {
		t.Fatalf("refused composition for %s still returned a handler", name)
	}
	// The refusal released the database: it can be repaired and composed.
	repair, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repair.Exec(`DROP TABLE "` + name + `"`); err != nil {
		t.Fatalf("refused state for %s is still held open: %v", name, err)
	}
	repair.Close()
	_, closeState, err = NewWithProviders(path, DefaultProviderConfig())
	if err != nil {
		t.Fatalf("repaired state for %s refused: %v", name, err)
	}
	if err = closeState(); err != nil {
		t.Fatal(err)
	}
	return true
}
