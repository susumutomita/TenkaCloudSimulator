package registry

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
)

// The bounds of all registries. Only maxManifest is that of Azure.
const (
	maxManifest     = 4 << 20
	maxBlob         = 64 << 20
	maxStored       = 256 << 20
	maxBlobs        = 5000
	maxUploads      = 50
	maxRepositories = 100
	maxManifests    = 2000
	maxTags         = 5000
	maxReferences   = 1000
	maxAnnotations  = 64 << 10
	maxConfig       = 1 << 20
	rowBytes        = 256 // counts for every piece of a blob, manifest and reference besides its content
	uploadLife      = 24 * 60 * 60 * 1000
)

// A blob belongs to a registry and is stored once in it; a link makes it
// visible in a repository. A blob without a digest is an upload that is still
// open, with the state of its hash. Every row hangs on the registry in the
// resource catalog, so nothing outlives its registry.
const schema = `CREATE TABLE IF NOT EXISTS azure_registry_repositories(
 id INTEGER PRIMARY KEY AUTOINCREMENT, registry TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(name<>''), created INTEGER NOT NULL, updated INTEGER NOT NULL, attributes INTEGER NOT NULL DEFAULT 15 CHECK(attributes BETWEEN 0 AND 15),
 UNIQUE(registry,name));
CREATE TABLE IF NOT EXISTS azure_registry_blobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, registry TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 digest TEXT, size INTEGER NOT NULL CHECK(size>=0), cost INTEGER NOT NULL CHECK(cost>=size),
 upload TEXT UNIQUE, repository TEXT, state BLOB, touched INTEGER NOT NULL, CHECK((digest IS NULL)<>(upload IS NULL)), UNIQUE(registry,digest));
CREATE TABLE IF NOT EXISTS azure_registry_pieces(
 blob INTEGER NOT NULL REFERENCES azure_registry_blobs(id) ON DELETE CASCADE, start INTEGER NOT NULL, data BLOB NOT NULL, UNIQUE(blob,start));
CREATE TABLE IF NOT EXISTS azure_registry_links(
 repository INTEGER NOT NULL REFERENCES azure_registry_repositories(id) ON DELETE CASCADE, blob INTEGER NOT NULL REFERENCES azure_registry_blobs(id) ON DELETE CASCADE,
 PRIMARY KEY(repository,blob)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS azure_registry_linked ON azure_registry_links(blob);
CREATE TABLE IF NOT EXISTS azure_registry_manifests(
 id INTEGER PRIMARY KEY AUTOINCREMENT, repository INTEGER NOT NULL REFERENCES azure_registry_repositories(id) ON DELETE CASCADE,
 digest TEXT NOT NULL, media TEXT NOT NULL, size INTEGER NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, attributes INTEGER NOT NULL DEFAULT 15 CHECK(attributes BETWEEN 0 AND 15),
 os TEXT NOT NULL, architecture TEXT NOT NULL, kind TEXT NOT NULL, config TEXT NOT NULL, subject TEXT NOT NULL, annotations TEXT NOT NULL, children TEXT NOT NULL CHECK(json_valid(children)),
 bytes INTEGER NOT NULL, cost INTEGER NOT NULL CHECK(cost>=bytes), data BLOB NOT NULL, UNIQUE(repository,digest));
CREATE INDEX IF NOT EXISTS azure_registry_subjects ON azure_registry_manifests(repository,subject);
CREATE INDEX IF NOT EXISTS azure_registry_costs ON azure_registry_manifests(cost);
CREATE TABLE IF NOT EXISTS azure_registry_layers(
 manifest INTEGER NOT NULL REFERENCES azure_registry_manifests(id) ON DELETE CASCADE, repository INTEGER NOT NULL, digest TEXT NOT NULL, PRIMARY KEY(manifest,digest)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS azure_registry_layered ON azure_registry_layers(repository,digest);
CREATE TABLE IF NOT EXISTS azure_registry_tags(
 id INTEGER PRIMARY KEY AUTOINCREMENT, repository INTEGER NOT NULL REFERENCES azure_registry_repositories(id) ON DELETE CASCADE, name TEXT NOT NULL,
 manifest INTEGER NOT NULL REFERENCES azure_registry_manifests(id) ON DELETE CASCADE, created INTEGER NOT NULL, updated INTEGER NOT NULL,
 attributes INTEGER NOT NULL DEFAULT 15 CHECK(attributes BETWEEN 0 AND 15), UNIQUE(repository,name));
CREATE INDEX IF NOT EXISTS azure_registry_tagged ON azure_registry_tags(manifest);`

// attributes are what may be done with a repository, a manifest or a tag.
type attributes int

const (
	canDelete attributes = 1 << iota
	canWrite
	canList
	canRead
)

func (a attributes) wire() map[string]bool {
	return map[string]bool{"deleteEnabled": a&canDelete != 0, "writeEnabled": a&canWrite != 0, "listEnabled": a&canList != 0, "readEnabled": a&canRead != 0}
}

// repository is a repository of the registry of the request.
type repository struct {
	id               int64
	name             string
	created, updated int64
	attributes       attributes
	manifests, tags  int64
}

const repositoryColumns = `SELECT id,name,created,updated,attributes,(SELECT count(*) FROM azure_registry_manifests WHERE repository=r.id),
 (SELECT count(*) FROM azure_registry_tags WHERE repository=r.id) FROM azure_registry_repositories r WHERE registry=? AND `

func (r *repository) scan(scan func(...any) error) error {
	return scan(&r.id, &r.name, &r.created, &r.updated, &r.attributes, &r.manifests, &r.tags)
}

func missing(err error, status int, code, format string, args ...any) error {
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(status, code, format, args...)
	}
	return err
}

// repository finds the repository in the path of the request. It exists from
// its first blob on.
func (q *request) repository() (*repository, error) {
	var r repository
	err := r.scan(q.tx.QueryRow(repositoryColumns+"name=?", q.registry, q.name).Scan)
	return &r, missing(err, http.StatusNotFound, "NAME_UNKNOWN", "The repository is not known to the registry.")
}

// writable finds the repository, or creates it, for a push.
func (q *request) writable() (*repository, error) {
	r, err := q.repository()
	var p *problem
	if errors.As(err, &p) {
		var n int
		if err := q.tx.QueryRow("SELECT count(*) FROM azure_registry_repositories").Scan(&n); err != nil {
			return nil, err
		}
		if n >= maxRepositories {
			return nil, full("%d repositories", maxRepositories)
		}
		if _, err := q.tx.Exec("INSERT INTO azure_registry_repositories(registry,name,created,updated) VALUES(?,?,?,?)", q.registry, q.name, q.now, q.now); err != nil {
			return nil, err
		}
		r, err = q.repository()
		return r, err
	}
	if err == nil && r.attributes&canWrite == 0 {
		err = locked("the repository is locked against changes")
	}
	return r, err
}

func full(format string, args ...any) error {
	return refuse(http.StatusTooManyRequests, "TOOMANYREQUESTS", "All registries of the simulator together hold at most "+format+".", args...)
}

// stored checks the bounds that count bytes. It is asked after the change, whose
// transaction a refusal takes back.
func stored(tx *sql.Tx) error {
	var total, blobs int64
	if err := tx.QueryRow(`SELECT (SELECT coalesce(sum(cost),0) FROM azure_registry_blobs)+(SELECT coalesce(sum(cost),0) FROM azure_registry_manifests),
 (SELECT count(*) FROM azure_registry_blobs)`).Scan(&total, &blobs); err != nil {
		return err
	}
	if total > maxStored || blobs > maxBlobs {
		return full("%d MiB in %d blobs", maxStored>>20, maxBlobs)
	}
	return nil
}

type storedManifest struct {
	id               int64
	digest, media    string
	size             int64
	created, updated int64
	attributes       attributes
	os, architecture string
	kind, config     string
	annotations      string
	children         string
	bytes            int64
}

const manifestColumns = "SELECT id,digest,media,size,created,updated,attributes,os,architecture,kind,config,annotations,children,bytes FROM azure_registry_manifests WHERE repository=? AND "

func (m *storedManifest) scan(scan func(...any) error) error {
	return scan(&m.id, &m.digest, &m.media, &m.size, &m.created, &m.updated, &m.attributes, &m.os, &m.architecture, &m.kind, &m.config, &m.annotations, &m.children, &m.bytes)
}

func (q *request) manifest(repository int64, digest string) (*storedManifest, error) {
	var m storedManifest
	err := m.scan(q.tx.QueryRow(manifestColumns+"digest=?", repository, digest).Scan)
	return &m, missing(err, http.StatusNotFound, "MANIFEST_UNKNOWN", "The manifest is not known to the repository.")
}

type tag struct {
	id               int64
	name, digest     string
	created, updated int64
	attributes       attributes
}

const tagColumns = "SELECT t.id,t.name,m.digest,t.created,t.updated,t.attributes FROM azure_registry_tags t JOIN azure_registry_manifests m ON m.id=t.manifest WHERE t.repository=? AND "

func (t *tag) scan(scan func(...any) error) error {
	return scan(&t.id, &t.name, &t.digest, &t.created, &t.updated, &t.attributes)
}

func (q *request) tag(repository int64, name string) (*tag, error) {
	var t tag
	err := t.scan(q.tx.QueryRow(tagColumns+"t.name=?", repository, name).Scan)
	return &t, missing(err, http.StatusNotFound, "TAG_UNKNOWN", "The tag is not known to the repository.")
}

// names are the tags of a manifest that a list may show.
func (q *request) names(manifest int64) ([]string, error) {
	return texts(q.tx, "SELECT name FROM azure_registry_tags WHERE manifest=? AND attributes&? ORDER BY name", manifest, canList)
}

func texts(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	list := []string{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		list = append(list, text)
	}
	return list, rows.Err()
}

// each reads the rows of a query one by one until read says that it has enough.
func each(tx *sql.Tx, query string, args []any, read func(scan func(...any) error) (bool, error)) error {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if more, err := read(rows.Scan); err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

// doomed are the manifest ?2 of the repository ?1 and everything that has it, or
// a manifest that goes with it, as its subject.
const doomed = `WITH RECURSIVE doomed(id,digest) AS (SELECT id,digest FROM azure_registry_manifests WHERE repository=?1 AND digest=?2
 UNION SELECT m.id,m.digest FROM doomed d JOIN azure_registry_manifests m ON m.repository=?1 AND m.subject=d.digest) `

// dropManifest deletes a manifest with its tags, with the manifests that refer to
// it as their subject, and with the blobs that only these needed. It refuses when
// one of them is locked.
func (q *request) dropManifest(repository int64, digest string) error {
	if _, err := q.manifest(repository, digest); err != nil {
		return err
	}
	var held int
	if err := q.tx.QueryRow(doomed+`SELECT (SELECT count(*) FROM azure_registry_manifests WHERE id IN (SELECT id FROM doomed) AND attributes&3<>3)
 +(SELECT count(*) FROM azure_registry_tags WHERE manifest IN (SELECT id FROM doomed) AND attributes&3<>3)`, repository, digest).Scan(&held); err != nil {
		return err
	}
	if held > 0 {
		return locked("the manifest, one of its tags or a manifest that refers to it is locked")
	}
	if err := exec(q.tx, doomed+`DELETE FROM azure_registry_links WHERE repository=?1 AND blob IN (
 SELECT b.id FROM azure_registry_layers l JOIN azure_registry_blobs b ON b.registry=?3 AND b.digest=l.digest WHERE l.repository=?1
 GROUP BY b.id HAVING min(l.manifest IN (SELECT id FROM doomed)))`, repository, digest, q.registry); err != nil {
		return err
	}
	return exec(q.tx, doomed+"DELETE FROM azure_registry_manifests WHERE id IN (SELECT id FROM doomed)", repository, digest)
}

// sweep deletes the blobs that no repository shows any more, and a repository
// that has nothing left.
func (q *request) sweep() error {
	if err := exec(q.tx, `DELETE FROM azure_registry_repositories WHERE registry=? AND NOT EXISTS(SELECT 1 FROM azure_registry_manifests WHERE repository=azure_registry_repositories.id)
 AND NOT EXISTS(SELECT 1 FROM azure_registry_links WHERE repository=azure_registry_repositories.id)`, q.registry); err != nil {
		return err
	}
	return exec(q.tx, "DELETE FROM azure_registry_blobs WHERE registry=? AND digest IS NOT NULL AND NOT EXISTS(SELECT 1 FROM azure_registry_links WHERE blob=azure_registry_blobs.id)", q.registry)
}

func exec(tx *sql.Tx, query string, args ...any) error {
	_, err := tx.Exec(query, args...)
	return err
}

// one is the refusal unless the statement changed exactly one row.
func one(result sql.Result, refusal *problem) error {
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return refusal
	}
	return err
}

// platform reads which system an image runs on from its configuration. A
// configuration that does not say it is no error.
func (q *request) platform(blob int64, size int64) (os, architecture string, err error) {
	if size > maxConfig {
		return "", "", nil
	}
	data := []byte{}
	err = each(q.tx, "SELECT data FROM azure_registry_pieces WHERE blob=? ORDER BY start", []any{blob}, func(scan func(...any) error) (bool, error) {
		var piece []byte
		err := scan(&piece)
		data = append(data, piece...)
		return true, err
	})
	var config struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	}
	if err != nil || json.Unmarshal(data, &config) != nil || len(config.OS) > maxSystem || len(config.Architecture) > maxSystem {
		return "", "", err
	}
	return config.OS, config.Architecture, nil
}
