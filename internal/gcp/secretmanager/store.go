package secretmanager

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/material"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	secretValues    material.Table = "gcp_secret_values"
	parameterValues material.Table = "gcp_parameter_values"
)

// A name is the one of the API without the project. Times are microseconds. The
// value of a version is not in the row of the version: it goes while the version
// of a secret stays.
var schema = `CREATE TABLE IF NOT EXISTS gcp_secrets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL, spec TEXT NOT NULL,
 created INTEGER NOT NULL, expires INTEGER, etag TEXT NOT NULL, last_number INTEGER NOT NULL DEFAULT 0, UNIQUE(project, name));
CREATE INDEX IF NOT EXISTS gcp_secrets_expiry ON gcp_secrets(expires) WHERE expires IS NOT NULL;
CREATE TABLE IF NOT EXISTS gcp_secret_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, secret INTEGER NOT NULL REFERENCES gcp_secrets(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DESTROYED')), created INTEGER NOT NULL,
 destroy_at INTEGER, destroyed INTEGER, checked INTEGER NOT NULL, etag TEXT NOT NULL, UNIQUE(secret, number));
CREATE INDEX IF NOT EXISTS gcp_secret_versions_due ON gcp_secret_versions(destroy_at) WHERE destroy_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS gcp_parameters(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, name TEXT NOT NULL, spec TEXT NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(project, name));
CREATE TABLE IF NOT EXISTS gcp_parameter_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, parameter INTEGER NOT NULL REFERENCES gcp_parameters(seq) ON DELETE CASCADE,
 id TEXT NOT NULL, disabled INTEGER NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(parameter, id));
` + secretValues.Schema("gcp_secret_versions") + ";\n" + parameterValues.Schema("gcp_parameter_versions")

// secretRow is a stored secret. Its message has only the members that a caller
// sets, with the time of the expiry in place of a TTL.
type secretRow struct {
	seq     int64
	name    string
	spec    secret
	created int64
	etag    string
	last    int
}

type versionRow struct {
	seq                  int64
	number               int
	state                string
	created              int64
	destroyAt, destroyed sql.NullInt64
	checked              bool
	etag                 string
}

// newEtag has the quotes that belong to an etag.
func newEtag() string { return `"` + rand.Text()[:14] + `"` }

// transact runs work after what has become due since the last request. That is a
// transaction of its own: a refusal in work must not bring a value back.
func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	if err := material.Transact(ctx, e.db, e.settle); err != nil {
		return err
	}
	return material.Transact(ctx, e.db, work)
}

// settle deletes the secrets that have expired, with their versions and values,
// and destroys the versions whose delay has passed.
func (e *Engine) settle(tx *sql.Tx) error {
	now := e.config.Now().UnixMicro()
	if _, err := tx.Exec("DELETE FROM gcp_secrets WHERE expires<=?", now); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM "+string(secretValues)+" WHERE version IN (SELECT seq FROM gcp_secret_versions WHERE destroy_at<=?)", now); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE gcp_secret_versions SET state='DESTROYED', destroyed=?1, destroy_at=NULL, etag=?2 WHERE destroy_at<=?1", now, newEtag())
	return err
}

func (e *Engine) readSecrets(tx *sql.Tx, where string, args ...any) ([]secretRow, error) {
	rows, err := tx.Query("SELECT seq, name, spec, created, etag, last_number FROM gcp_secrets WHERE project=? "+where, append([]any{e.config.Project}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []secretRow{}
	for rows.Next() {
		var s secretRow
		var spec []byte
		if err := rows.Scan(&s.seq, &s.name, &spec, &s.created, &s.etag, &s.last); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(spec, &s.spec); err != nil {
			return nil, err
		}
		found = append(found, s)
	}
	return found, rows.Err()
}

func (e *Engine) secret(tx *sql.Tx, name string) (secretRow, error) {
	found, err := e.readSecrets(tx, "AND name=?", name)
	if err != nil {
		return secretRow{}, err
	}
	if len(found) == 0 {
		return secretRow{}, rest.NotFound("Secret [%s] not found.", e.full(name))
	}
	return found[0], nil
}

// saveSecret writes what can change of a secret, with a new etag.
func saveSecret(tx *sql.Tx, s *secretRow) error {
	spec, err := json.Marshal(s.spec)
	if err != nil {
		return err
	}
	var expires any
	if at := s.spec.ExpireTime; at != nil {
		expires = at.UnixMicro()
	}
	s.etag = newEtag()
	_, err = tx.Exec("UPDATE gcp_secrets SET spec=?, expires=?, etag=? WHERE seq=?", string(spec), expires, s.etag, s.seq)
	return err
}

func readVersions(tx *sql.Tx, secret int64, where string, args ...any) ([]versionRow, error) {
	rows, err := tx.Query("SELECT seq, number, state, created, destroy_at, destroyed, checked, etag FROM gcp_secret_versions WHERE secret=? "+where, append([]any{secret}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []versionRow{}
	for rows.Next() {
		var v versionRow
		if err := rows.Scan(&v.seq, &v.number, &v.state, &v.created, &v.destroyAt, &v.destroyed, &v.checked, &v.etag); err != nil {
			return nil, err
		}
		found = append(found, v)
	}
	return found, rows.Err()
}

// version finds a version by its number, as the latest one or, where aliased is
// true, by an alias of the secret.
func (e *Engine) version(tx *sql.Tx, name, id string, aliased bool) (secretRow, versionRow, error) {
	s, err := e.secret(tx, name)
	if err != nil {
		return s, versionRow{}, err
	}
	number, err := strconv.Atoi(id)
	if err != nil { // The path allows only numbers and names.
		number = 0
		if id == latest {
			number = s.last
		} else if aliased {
			number = int(s.spec.VersionAliases[id])
		}
	}
	found, err := readVersions(tx, s.seq, "AND number=?", number)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("Secret Version [%s/versions/%s] not found.", e.full(name), id)
	}
	if err != nil {
		return s, versionRow{}, err
	}
	return s, found[0], nil
}

// room refuses a value when those of its owner, a secret or a parameter, or all
// of them are at their bound.
func room(tx *sql.Tx, values material.Table, versions, parent string, owner int64, size int) error {
	var own, bytes int
	if err := tx.QueryRow("SELECT coalesce(sum(o."+parent+"=?), 0), coalesce(sum(length(v.data)), 0) FROM "+string(values)+" v JOIN "+versions+" o ON o.seq=v.version", owner).Scan(&own, &bytes); err != nil {
		return err
	}
	if own >= maxValues {
		return rest.Exhausted("The simulator stores at most %d versions with a value of one %s. Destroy or delete one first.", maxValues, parent)
	}
	if bytes+size > maxBytes {
		return rest.Exhausted("The simulator stores at most %d bytes in the values of all versions. Destroy or delete one first.", maxBytes)
	}
	return nil
}

// insertNamed stores a new secret or parameter within its bound.
func (e *Engine) insertNamed(tx *sql.Tx, table, kind, name string, most int, columns string, values ...any) (seq int64, err error) {
	var stored, taken int
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(name=?), 0) FROM "+table+" WHERE project=?", name, e.config.Project).Scan(&stored, &taken); err != nil {
		return 0, err
	}
	if taken > 0 {
		return 0, rest.Exists("%s [%s] already exists.", kind, e.full(name))
	}
	if stored >= most {
		return 0, rest.Exhausted("The simulator stores at most %d of these. Delete one first.", most)
	}
	err = tx.QueryRow("INSERT INTO "+table+"(project, name, spec, "+columns+") VALUES(?,?,'{}',?,?) RETURNING seq", append([]any{e.config.Project, name}, values...)...).Scan(&seq)
	return seq, err
}

type parameterRow struct {
	seq              int64
	name             string
	spec             parameter
	created, updated int64
}

func (e *Engine) readParameters(tx *sql.Tx, where string, args ...any) ([]parameterRow, error) {
	rows, err := tx.Query("SELECT seq, name, spec, created, updated FROM gcp_parameters WHERE project=? "+where, append([]any{e.config.Project}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []parameterRow{}
	for rows.Next() {
		var p parameterRow
		var spec []byte
		if err := rows.Scan(&p.seq, &p.name, &spec, &p.created, &p.updated); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(spec, &p.spec); err != nil {
			return nil, err
		}
		found = append(found, p)
	}
	return found, rows.Err()
}

func (e *Engine) parameter(tx *sql.Tx, name string) (parameterRow, error) {
	found, err := e.readParameters(tx, "AND name=?", name)
	if err != nil {
		return parameterRow{}, err
	}
	if len(found) == 0 {
		return parameterRow{}, rest.NotFound("Parameter [%s] not found.", e.full(name))
	}
	return found[0], nil
}

func saveParameter(tx *sql.Tx, p parameterRow) error {
	spec, err := json.Marshal(p.spec)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE gcp_parameters SET spec=?, updated=? WHERE seq=?", string(spec), p.updated, p.seq)
	return err
}

type parameterVersionRow struct {
	seq              int64
	id               string
	disabled         bool
	created, updated int64
}

func readParameterVersions(tx *sql.Tx, parameter int64, where string, args ...any) ([]parameterVersionRow, error) {
	rows, err := tx.Query("SELECT seq, id, disabled, created, updated FROM gcp_parameter_versions WHERE parameter=? "+where, append([]any{parameter}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []parameterVersionRow{}
	for rows.Next() {
		var v parameterVersionRow
		if err := rows.Scan(&v.seq, &v.id, &v.disabled, &v.created, &v.updated); err != nil {
			return nil, err
		}
		found = append(found, v)
	}
	return found, rows.Err()
}

func (e *Engine) parameterVersion(tx *sql.Tx, name, id string) (parameterRow, parameterVersionRow, error) {
	p, err := e.parameter(tx, name)
	if err != nil {
		return p, parameterVersionRow{}, err
	}
	where, args := "AND id=?", []any{id}
	if id == latest {
		where, args = "ORDER BY seq DESC LIMIT 1", nil
	}
	found, err := readParameterVersions(tx, p.seq, where, args...)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("Parameter Version [%s/versions/%s] not found.", e.full(name), id)
	}
	if err != nil {
		return p, parameterVersionRow{}, err
	}
	return p, found[0], nil
}
