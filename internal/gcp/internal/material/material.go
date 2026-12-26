// Package material keeps the key material and the secret values of the Google
// services. Each is a row of its own, in plaintext in the state file, which only
// the user who runs the simulator can read. AWS KMS and Secrets Manager of the
// simulator keep theirs in the same way.
package material

import (
	"context"
	"database/sql"
)

// Transact runs work in a transaction that overwrites what it deletes. SQLite
// otherwise leaves the bytes of a deleted row in the free room of the file.
// Every transaction of a service with material is one of these, because any
// change of a table can move a row and free the place where it was.
func Transact(ctx context.Context, db *sql.DB, work func(*sql.Tx) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA secure_delete=ON"); err != nil {
		return err
	}
	// The other services share this connection and do not need the extra writes.
	// Should this fail, they only do them.
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA secure_delete=OFF")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Table is the table with the material of one service.
type Table string

// Schema creates the table. A row belongs to one of versions, a table with an
// AUTOINCREMENT key named seq, and goes with it.
func (t Table) Schema(versions string) string {
	return "CREATE TABLE IF NOT EXISTS " + string(t) + "(version INTEGER PRIMARY KEY REFERENCES " + versions + "(seq) ON DELETE CASCADE, data BLOB NOT NULL)"
}

// Put stores the material of a new version. Nothing changes it later.
func (t Table) Put(tx *sql.Tx, version int64, data []byte) error {
	if data == nil {
		data = []byte{} // nil is NULL
	}
	_, err := tx.Exec("INSERT INTO "+string(t)+"(version, data) VALUES(?,?)", version, data)
	return err
}

// Get reads the material of a version that has not been destroyed.
func (t Table) Get(tx *sql.Tx, version int64) ([]byte, error) {
	var data []byte
	err := tx.QueryRow("SELECT data FROM "+string(t)+" WHERE version=?", version).Scan(&data)
	return data, err
}

// Erase destroys the material of a version.
func (t Table) Erase(tx *sql.Tx, version int64) error {
	_, err := tx.Exec("DELETE FROM "+string(t)+" WHERE version=?", version)
	return err
}
