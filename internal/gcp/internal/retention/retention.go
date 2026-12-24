// Package retention bounds the history that every change of a service adds to.
package retention

import "database/sql"

// Newest deletes the rows of a project in table beyond its newest keep rows.
// The table orders its rows by seq. Rows for which done, an SQL condition, is
// false stay as well. A state database can hold several projects, so the
// history of one never makes room for another.
func Newest(tx *sql.Tx, table, project string, keep int, done string) error {
	_, err := tx.Exec("DELETE FROM "+table+" WHERE project=? AND ("+done+") AND seq<=(SELECT seq FROM "+table+" WHERE project=? ORDER BY seq DESC LIMIT 1 OFFSET ?)", project, project, keep)
	return err
}
