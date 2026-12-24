package retention

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

func TestNewestKeepsTheHistoryOfOtherProjectsAndWaitingWork(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE history(seq INTEGER PRIMARY KEY, project TEXT, ended TEXT)"); err != nil {
		t.Fatal(err)
	}
	// Project a has one row, then b adds five, of which the oldest still waits.
	for _, row := range [][2]string{{"a", "x"}, {"b", ""}, {"b", "x"}, {"b", "x"}, {"b", "x"}, {"b", "x"}} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO history(project, ended) VALUES(?,?)", row[0], row[1]); err != nil {
			t.Fatal(err)
		}
		if err := Newest(tx, "history", row[0], 2, "ended<>''"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var kept string
	if err := db.QueryRow("SELECT group_concat(project||seq, ' ') FROM (SELECT * FROM history ORDER BY seq)").Scan(&kept); err != nil || kept != "a1 b2 b5 b6" {
		t.Fatalf("kept %q (%v)", kept, err)
	}
}
