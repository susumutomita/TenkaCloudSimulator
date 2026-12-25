package kms

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/material"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const keyMaterial material.Table = "gcp_kms_material"

// The spec of a key is its message without the members that columns hold. Times
// are microseconds. The material of a version is not in the row of the version:
// it goes while the version stays.
var schema = `CREATE TABLE IF NOT EXISTS gcp_kms_rings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 created INTEGER NOT NULL, UNIQUE(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_kms_keys(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, ring INTEGER NOT NULL REFERENCES gcp_kms_rings(seq) ON DELETE CASCADE,
 id TEXT NOT NULL, spec TEXT NOT NULL, created INTEGER NOT NULL, next_rotation INTEGER,
 primary_number INTEGER NOT NULL DEFAULT 0, last_number INTEGER NOT NULL DEFAULT 0, UNIQUE(ring, id));
CREATE INDEX IF NOT EXISTS gcp_kms_keys_rotation ON gcp_kms_keys(next_rotation) WHERE next_rotation IS NOT NULL;
CREATE TABLE IF NOT EXISTS gcp_kms_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, key INTEGER NOT NULL REFERENCES gcp_kms_keys(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, algorithm TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','DESTROY_SCHEDULED','DESTROYED')),
 created INTEGER NOT NULL, destroy_at INTEGER, destroyed INTEGER, UNIQUE(key, number));
CREATE INDEX IF NOT EXISTS gcp_kms_versions_due ON gcp_kms_versions(destroy_at) WHERE state='DESTROY_SCHEDULED';
` + keyMaterial.Schema("gcp_kms_versions")

// key is a stored key. Its message has only the members that a caller sets.
type key struct {
	seq           int64
	id            string
	spec          cryptoKey
	created       int64
	primary, last int
}

// version is a stored version of a key.
type version struct {
	seq                  int64
	number               int
	algorithm, state     string
	created              int64
	destroyAt, destroyed sql.NullInt64
}

// transact runs work after what has become due since the last request. That is a
// transaction of its own: a refusal in work must not bring material back.
func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	if err := material.Transact(ctx, e.db, e.settle); err != nil {
		return err
	}
	return material.Transact(ctx, e.db, work)
}

// settle erases the material of the versions whose time has come, and rotates
// the keys whose time has come.
func (e *Engine) settle(tx *sql.Tx) error {
	now := e.config.Now()
	if _, err := tx.Exec("DELETE FROM "+string(keyMaterial)+" WHERE version IN (SELECT seq FROM gcp_kms_versions WHERE state='DESTROY_SCHEDULED' AND destroy_at<=?)", now.UnixMicro()); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE gcp_kms_versions SET state='DESTROYED', destroyed=?1 WHERE state='DESTROY_SCHEDULED' AND destroy_at<=?1", now.UnixMicro()); err != nil {
		return err
	}
	due, err := readKeys(tx, "WHERE k.next_rotation<=? ORDER BY k.seq", now.UnixMicro())
	if err != nil {
		return err
	}
	for _, k := range due {
		if err := e.rotate(tx, k, now); err != nil {
			return err
		}
	}
	return nil
}

// rotate makes one new primary version, also when several times have passed
// while nobody called. A key without room keeps its primary version.
func (e *Engine) rotate(tx *sql.Tx, k key, now time.Time) error {
	secret, err := algorithms[k.spec.VersionTemplate.Algorithm.name()].generate()
	if err != nil {
		return err
	}
	next := k.spec.NextRotationTime
	k.spec.NextRotationTime = nil
	if period := k.spec.RotationPeriod; period != nil {
		missed := now.Sub(next.Time) / time.Duration(*period)
		k.spec.NextRotationTime = &rest.Time{Time: next.Add((missed + 1) * time.Duration(*period))}
	}
	v, err := e.addVersion(tx, &k, k.spec.VersionTemplate.Algorithm.name(), "ENABLED", secret, now)
	var full *rest.Error
	if err != nil && !errors.As(err, &full) {
		return err
	}
	if err == nil {
		k.primary = v.number
	}
	return saveKey(tx, k)
}

func (e *Engine) ring(tx *sql.Tx, ids []string) (seq, created int64, err error) {
	err = tx.QueryRow("SELECT seq, created FROM gcp_kms_rings WHERE project=? AND location=? AND id=?", e.config.Project, ids[0], ids[1]).Scan(&seq, &created)
	if errors.Is(err, sql.ErrNoRows) {
		err = rest.NotFound("KeyRing %s not found.", e.name(ids[:2]...))
	}
	return seq, created, err
}

func readKeys(tx *sql.Tx, where string, args ...any) ([]key, error) {
	rows, err := tx.Query("SELECT k.seq, k.id, k.spec, k.created, k.primary_number, k.last_number FROM gcp_kms_keys k "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []key{}
	for rows.Next() {
		var k key
		var spec []byte
		if err := rows.Scan(&k.seq, &k.id, &spec, &k.created, &k.primary, &k.last); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(spec, &k.spec); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (e *Engine) key(tx *sql.Tx, ids []string) (key, error) {
	found, err := readKeys(tx, "JOIN gcp_kms_rings r ON r.seq=k.ring WHERE r.project=? AND r.location=? AND r.id=? AND k.id=?", e.config.Project, ids[0], ids[1], ids[2])
	if err != nil {
		return key{}, err
	}
	if len(found) == 0 {
		return key{}, rest.NotFound("CryptoKey %s not found.", e.name(ids[:3]...))
	}
	return found[0], nil
}

// saveKey writes what can change of a key.
func saveKey(tx *sql.Tx, k key) error {
	spec, err := json.Marshal(k.spec)
	if err != nil {
		return err
	}
	var next any
	if at := k.spec.NextRotationTime; at != nil {
		next = at.UnixMicro()
	}
	_, err = tx.Exec("UPDATE gcp_kms_keys SET spec=?, next_rotation=?, primary_number=? WHERE seq=?", string(spec), next, k.primary, k.seq)
	return err
}

func readVersions(tx *sql.Tx, key int64, where string, args ...any) ([]version, error) {
	rows, err := tx.Query("SELECT seq, number, algorithm, state, created, destroy_at, destroyed FROM gcp_kms_versions WHERE key=? "+where, append([]any{key}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []version{}
	for rows.Next() {
		var v version
		if err := rows.Scan(&v.seq, &v.number, &v.algorithm, &v.state, &v.created, &v.destroyAt, &v.destroyed); err != nil {
			return nil, err
		}
		found = append(found, v)
	}
	return found, rows.Err()
}

// errNoVersion tells a missing version from a missing key.
var errNoVersion = errors.New("no such version")

func (e *Engine) version(tx *sql.Tx, ids []string) (key, version, error) {
	k, err := e.key(tx, ids)
	if err != nil {
		return k, version{}, err
	}
	number, err := strconv.Atoi(ids[3])
	if err != nil {
		return k, version{}, err
	}
	found, err := readVersions(tx, k.seq, "AND number=?", number)
	if err == nil && len(found) == 0 {
		err = errors.Join(errNoVersion, rest.NotFound("CryptoKeyVersion %s not found.", e.name(ids...)))
	}
	if err != nil {
		return k, version{}, err
	}
	return k, found[0], nil
}

// room refuses a new version when the versions with material are at their bound.
func room(tx *sql.Tx, key int64) error {
	var all, own int
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(v.key=?), 0) FROM "+string(keyMaterial)+" m JOIN gcp_kms_versions v ON v.seq=m.version", key).Scan(&all, &own); err != nil {
		return err
	}
	if all >= maxLive || own >= maxKeyLive {
		return rest.Exhausted("The simulator stores at most %d versions with key material, and %d of one key. Destroy one first.", maxLive, maxKeyLive)
	}
	return nil
}

// addVersion stores the next version of a key with its material.
func (e *Engine) addVersion(tx *sql.Tx, k *key, algorithm, state string, secret []byte, now time.Time) (version, error) {
	if err := room(tx, k.seq); err != nil {
		return version{}, err
	}
	k.last++
	v := version{number: k.last, algorithm: algorithm, state: state, created: now.UnixMicro()}
	if err := tx.QueryRow("INSERT INTO gcp_kms_versions(key, number, algorithm, state, created) VALUES(?,?,?,?,?) RETURNING seq",
		k.seq, v.number, algorithm, state, v.created).Scan(&v.seq); err != nil {
		return v, err
	}
	if err := keyMaterial.Put(tx, v.seq, secret); err != nil {
		return v, err
	}
	if _, err := tx.Exec("UPDATE gcp_kms_keys SET last_number=? WHERE seq=?", k.last, k.seq); err != nil {
		return v, err
	}
	// The API keeps every version. Here the oldest destroyed ones go, so that a
	// key that rotates for years does not fill the file.
	_, err := tx.Exec("DELETE FROM gcp_kms_versions WHERE key=? AND state='DESTROYED' AND number<=? AND number<>?", k.seq, k.last-keptNumbers, k.primary)
	return v, err
}

func setState(tx *sql.Tx, v version) error {
	_, err := tx.Exec("UPDATE gcp_kms_versions SET state=?, destroy_at=? WHERE seq=?", v.state, v.destroyAt, v.seq)
	return err
}
