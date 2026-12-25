// Package claudeplatform owns the Claude Platform on AWS workspaces and
// uploaded files of one team. The gateway in package aws owns the HTTP
// protocol, the identities and the local inference.
package claudeplatform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
)

// Service is the SigV4 service name and the namespace of the IAM actions.
const Service = "aws-external-anthropic"

// Fault is a refusal in the terms of the Claude API. Code is the optional
// error.details.error_code. Final marks a server error that a repeated request
// would only meet again.
type Fault struct {
	Status              int
	Type, Message, Code string
	Final               bool
}

func (f Fault) Error() string { return f.Message }

func Invalid(format string, args ...any) error {
	return Fault{Status: http.StatusBadRequest, Type: "invalid_request_error", Message: fmt.Sprintf(format, args...)}
}

func Missing(format string, args ...any) error {
	return Fault{Status: http.StatusNotFound, Type: "not_found_error", Message: fmt.Sprintf(format, args...)}
}

// Authorize decides an IAM action on a resource that has these tags. It returns
// a Fault when the caller may not do it.
type Authorize func(action, resource string, tags map[string]string) error

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS aws_claude_workspaces (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, region TEXT NOT NULL,
 name TEXT NOT NULL, color TEXT NOT NULL, compartment TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, archived_ms INTEGER
);
CREATE TABLE IF NOT EXISTS aws_claude_files (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, workspace TEXT NOT NULL,
 filename TEXT NOT NULL, mime TEXT NOT NULL, size INTEGER NOT NULL, content BLOB,
 created_ms INTEGER NOT NULL, expires_ms INTEGER
);
CREATE INDEX IF NOT EXISTS aws_claude_files_workspace ON aws_claude_files(workspace, seq);
CREATE INDEX IF NOT EXISTS aws_claude_files_expiry ON aws_claude_files(expires_ms) WHERE expires_ms IS NOT NULL;`

func New(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("Claude Platform on AWS requires the team database")
	}
	s := &Store{db: db}
	return s, s.transact(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(schema)
		return err
	})
}

// transact keeps the changes of run only when it returns no error.
func (s *Store) transact(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func newID(prefix string) string { return prefix + "_01" + rand.Text()[:22] }

// fixedText is the same 26 letters and digits for the same name in every process.
func fixedText(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base32.StdEncoding.EncodeToString(sum[:])[:26]
}
