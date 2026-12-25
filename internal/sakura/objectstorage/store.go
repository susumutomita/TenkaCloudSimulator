// Package objectstorage serves the Sakura Object Storage management API and its
// S3-compatible data API from local SQLite rows. It shares no state, name or
// permission with the S3 of the AWS provider.
package objectstorage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/control"
)

// The counts are the documented quotas of the service. The sizes are the
// smaller ones of the simulator, and the quota operations answer with them.
const (
	maxRootKeys             = 1
	maxBuckets              = 20
	maxPermissions          = 30
	maxKeysPerPermission    = 1
	maxBucketsPerPermission = 20
	maxObjects              = core.MaxObjects     // rows of all buckets: versions, delete markers, uploads and parts
	maxStoredBytes          = core.MaxStoredBytes // of these rows, names and headers included
	maxObjectBytes          = core.MaxObjectBytes
)

type site struct {
	id, region, nameJa, nameEn string
	order                      int
}

func (s site) host() string  { return "s3." + s.id + ".sakurastorage.jp" }
func (s site) class() string { return "objectstorage/" + s.id + "/bucket" }

// sites are the standard-plan sites. The archive site is not offered.
var sites = []site{
	{"isk01", "jp-north-1", "石狩第1サイト", "Ishikari Site #1", 1},
	{"tky01", "jp-east-1", "東京第1サイト", "Tokyo Site #1", 2},
}

func findSite(match func(site) bool) (site, bool) {
	if i := slices.IndexFunc(sites, match); i >= 0 {
		return sites[i], true
	}
	return site{}, false
}

// Handler serves both APIs of one host-configured owner.
type Handler struct {
	db      *sql.DB
	owner   string
	manage  *http.ServeMux
	now     func() time.Time
	started time.Time
	held    atomic.Int64 // bytes that hold.take counts
}

// New borrows db, whose owner scope the caller has already bound.
func New(db *sql.DB, owner string) (*Handler, error) {
	for _, statement := range schema {
		if _, err := db.Exec(statement); err != nil {
			return nil, err
		}
	}
	h := &Handler{db: db, owner: owner, now: time.Now, started: time.Now()}
	h.manage = h.manageRoutes()
	return h, nil
}

// schema leaves the order of deletion to foreign keys: a bucket with an object
// or an upload cannot go, and a permission takes its controls and keys along.
// sakura_os_keys.secret is a random value of this simulator and stays readable
// here, because checking a signature needs it. A weight is what a row counts
// against the limit of the simulator: its names and headers take space, too. A
// generated column would say the same but read every row to add them up; the
// check refuses a statement that forgets the weight.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS sakura_os_accounts(site TEXT PRIMARY KEY, resource_id TEXT NOT NULL UNIQUE, created TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_buckets(name TEXT PRIMARY KEY, site TEXT NOT NULL REFERENCES sakura_os_accounts(site), resource_id TEXT NOT NULL UNIQUE, created TEXT NOT NULL, versioning TEXT NOT NULL DEFAULT '', acl TEXT NOT NULL DEFAULT 'private', cors TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS sakura_os_retired(name TEXT PRIMARY KEY, month TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_permissions(id INTEGER PRIMARY KEY AUTOINCREMENT, site TEXT NOT NULL REFERENCES sakura_os_accounts(site) ON DELETE CASCADE, display_name TEXT NOT NULL, created TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_controls(permission INTEGER NOT NULL REFERENCES sakura_os_permissions(id) ON DELETE CASCADE, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name) ON DELETE CASCADE, can_read INTEGER NOT NULL, can_write INTEGER NOT NULL, created TEXT NOT NULL, PRIMARY KEY(permission,bucket))`,
	`CREATE TABLE IF NOT EXISTS sakura_os_keys(id TEXT PRIMARY KEY, site TEXT NOT NULL REFERENCES sakura_os_accounts(site) ON DELETE CASCADE, permission INTEGER REFERENCES sakura_os_permissions(id) ON DELETE CASCADE, secret TEXT NOT NULL, created TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_objects(seq INTEGER PRIMARY KEY AUTOINCREMENT, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name), name TEXT NOT NULL, version TEXT NOT NULL, marker INTEGER NOT NULL, modified TEXT NOT NULL, etag TEXT NOT NULL, size INTEGER NOT NULL, headers TEXT NOT NULL, tags TEXT NOT NULL, acl TEXT NOT NULL, weight INTEGER NOT NULL CHECK(weight=size+octet_length(name)+octet_length(headers)+octet_length(tags)), data BLOB NOT NULL, UNIQUE(bucket,name,version))`,
	`CREATE INDEX IF NOT EXISTS sakura_os_objects_latest ON sakura_os_objects(bucket,name,seq)`,
	`CREATE INDEX IF NOT EXISTS sakura_os_objects_usage ON sakura_os_objects(bucket,size,weight)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_uploads(id TEXT PRIMARY KEY, bucket TEXT NOT NULL REFERENCES sakura_os_buckets(name), name TEXT NOT NULL, headers TEXT NOT NULL, tags TEXT NOT NULL, acl TEXT NOT NULL, created TEXT NOT NULL, weight INTEGER NOT NULL CHECK(weight=octet_length(name)+octet_length(headers)+octet_length(tags)))`,
	`CREATE INDEX IF NOT EXISTS sakura_os_uploads_usage ON sakura_os_uploads(bucket,weight)`,
	`CREATE TABLE IF NOT EXISTS sakura_os_parts(upload TEXT NOT NULL REFERENCES sakura_os_uploads(id) ON DELETE CASCADE, number INTEGER NOT NULL, etag TEXT NOT NULL, size INTEGER NOT NULL, modified TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(upload,number))`,
	`CREATE INDEX IF NOT EXISTS sakura_os_parts_usage ON sakura_os_parts(upload,size)`,
}

func (h *Handler) stamp() string { return h.now().UTC().Format("2006-01-02T15:04:05.000000Z") }

func (h *Handler) change(ctx context.Context, f func(*sql.Tx) error) error {
	return control.Change(ctx, h.db, f)
}

// newResourceID is unique in its UNIQUE column with near certainty; a clash
// fails the write.
func newResourceID() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(900_000_000_000))
	return n.Add(n, big.NewInt(100_000_000_000)).String()
}

// newKey makes a key no real service issued: both halves say what they are.
func newKey() (id, secret string) {
	return "SAKURASIM" + rand.Text()[:11], "dummy/" + (rand.Text() + rand.Text())[:34]
}

func refuse(status int, message, reason, locationType, location string) error {
	return control.Refuse(status, message, reason, locationType, location)
}

type account struct {
	ResourceID string `json:"resource_id"`
	Code       string `json:"code"`
	Created    string `json:"created_at"`
}

func readAccount(ctx context.Context, tx *sql.Tx, s site) (account, error) {
	a := account{Code: "simulator@local@" + s.id}
	err := tx.QueryRowContext(ctx, "SELECT resource_id,created FROM sakura_os_accounts WHERE site=?", s.id).Scan(&a.ResourceID, &a.Created)
	if err == sql.ErrNoRows {
		err = refuse(http.StatusNotFound, "Site account was not found", "not_found", "path_parameter", "account")
	}
	return a, err
}

type plan struct {
	Type  string `json:"type"`
	Class string `json:"service_class_path"`
}

type bucketRow struct {
	Name       string `json:"name"`
	ResourceID string `json:"resource_id"`
	Plan       plan   `json:"plan"`
	created    string
}

func listBuckets(ctx context.Context, tx *sql.Tx, s site) ([]bucketRow, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name,resource_id,created FROM sakura_os_buckets WHERE site=? ORDER BY name", s.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []bucketRow{}
	for rows.Next() {
		b := bucketRow{Plan: plan{"standard", s.class()}}
		if err = rows.Scan(&b.Name, &b.ResourceID, &b.created); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// The documented rule of the control panel is 3 to 63 characters; the pattern
// of the API definition would allow 64.
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

var tokyo = time.FixedZone("JST", 9*60*60)

func (h *Handler) createBucket(ctx context.Context, tx *sql.Tx, s site, name string) error {
	if _, err := readAccount(ctx, tx, s); err != nil {
		return err
	}
	var used, held int
	var month sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sakura_os_buckets WHERE name=?1),(SELECT count(*) FROM sakura_os_buckets),(SELECT month FROM sakura_os_retired WHERE name=?1)`, name).Scan(&used, &held, &month)
	switch {
	case err != nil:
		return err
	case used != 0:
		return refuse(http.StatusConflict, "A bucket of the name exists", "already_exists", "path_parameter", "name")
	case month.String == h.now().In(tokyo).Format("2006-01"):
		return refuse(http.StatusConflict, "The name of a deleted bucket cannot be used again in the same month", "already_exists", "path_parameter", "name")
	case held >= maxBuckets:
		return refuse(http.StatusConflict, "The number of buckets reached its limit", "quota_exceeded", "path_parameter", "name")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM sakura_os_retired WHERE name=?", name); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sakura_os_buckets(name,site,resource_id,created) VALUES(?,?,?,?)", name, s.id, newResourceID(), h.stamp())
	return err
}

func (h *Handler) deleteBucket(ctx context.Context, tx *sql.Tx, name, cluster string) error {
	var objects, uploads int
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sakura_os_objects WHERE bucket=b.name),(SELECT count(*) FROM sakura_os_uploads WHERE bucket=b.name) FROM sakura_os_buckets b WHERE b.name=? AND ? IN ('',b.site)`, name, cluster).Scan(&objects, &uploads)
	switch {
	case err == sql.ErrNoRows:
		return bucketMissing()
	case err != nil:
		return err
	case objects != 0:
		return refuse(http.StatusConflict, "Resource(including versioning) have remained, delete them beforehand.", "conflict", "path_parameter", "name")
	case uploads != 0:
		return refuse(http.StatusConflict, "MultipartUploadsRemaining, Multipart uploads remain, delete them beforehand.", "conflict", "path_parameter", "name")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM sakura_os_buckets WHERE name=?", name); err != nil {
		return err
	}
	month := h.now().In(tokyo).Format("2006-01")
	if _, err = tx.ExecContext(ctx, "DELETE FROM sakura_os_retired WHERE month<>?", month); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sakura_os_retired VALUES(?,?)", name, month)
	return err
}

func bucketMissing() error {
	return refuse(http.StatusNotFound, "Bucket was not found", "not_found", "path_parameter", "name")
}

// usage counts the versions, delete markers included, and the bytes of the
// versions and uploaded parts of a bucket.
func usage(ctx context.Context, tx *sql.Tx, name string) (count, bytes int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sakura_os_objects WHERE bucket=?1),
 (SELECT coalesce(sum(size),0) FROM sakura_os_objects WHERE bucket=?1)+
 (SELECT coalesce(sum(p.size),0) FROM sakura_os_parts p JOIN sakura_os_uploads u ON u.id=p.upload WHERE u.bucket=?1)`, name).Scan(&count, &bytes)
	return count, bytes, err
}

type bucketControl struct {
	Bucket  string `json:"bucket_name"`
	Read    bool   `json:"can_read"`
	Write   bool   `json:"can_write"`
	Created string `json:"created_at"`
}

type permission struct {
	ID       int64           `json:"id"`
	Name     string          `json:"display_name"`
	Controls []bucketControl `json:"bucket_controls"`
	Created  string          `json:"created_at"`
}

func permissionMissing() error {
	return refuse(http.StatusNotFound, "Permission was not found", "not_found", "path_parameter", "id")
}

// readPermissions returns one permission of the site, or all if id is 0.
func readPermissions(ctx context.Context, tx *sql.Tx, s site, id int64) ([]permission, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.display_name,p.created,
 (SELECT json_group_array(json_object('bucket_name',bucket,'can_read',json(iif(can_read,'true','false')),'can_write',json(iif(can_write,'true','false')),'created_at',created) ORDER BY bucket) FROM sakura_os_controls WHERE permission=p.id)
 FROM sakura_os_permissions p WHERE p.site=? AND ? IN (0,p.id) ORDER BY p.id`, s.id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []permission{}
	for rows.Next() {
		var p permission
		var controls []byte
		if err = rows.Scan(&p.ID, &p.Name, &p.Created, &controls); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(controls, &p.Controls); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err == nil && id != 0 && len(out) == 0 {
		err = permissionMissing()
	}
	return out, err
}

// writePermission creates a permission, or replaces the one of id.
func (h *Handler) writePermission(ctx context.Context, tx *sql.Tx, s site, id int64, in permission) (permission, error) {
	if len(in.Controls) > maxBucketsPerPermission {
		return in, refuse(http.StatusConflict, "The number of buckets of a permission is over its limit", "quota_exceeded", "body", "bucket_controls")
	}
	now := h.stamp()
	if id == 0 {
		if _, err := readAccount(ctx, tx, s); err != nil {
			return in, err
		}
		all, err := readPermissions(ctx, tx, s, 0)
		if err != nil {
			return in, err
		}
		if len(all) >= maxPermissions {
			return in, refuse(http.StatusConflict, "The number of permissions reached its limit", "quota_exceeded", "body", "display_name")
		}
		if err = tx.QueryRowContext(ctx, "INSERT INTO sakura_os_permissions(site,display_name,created) VALUES(?,?,?) RETURNING id", s.id, in.Name, now).Scan(&id); err != nil {
			return in, err
		}
	} else {
		if _, err := readPermissions(ctx, tx, s, id); err != nil {
			return in, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sakura_os_permissions SET display_name=? WHERE id=?", in.Name, id); err != nil {
			return in, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sakura_os_controls WHERE permission=?", id); err != nil {
			return in, err
		}
	}
	for i, c := range in.Controls {
		if slices.ContainsFunc(in.Controls[:i], func(other bucketControl) bool { return other.Bucket == c.Bucket }) {
			return in, refuse(http.StatusBadRequest, "A bucket is named twice", "invalid", "body", "bucket_controls")
		}
		result, err := tx.ExecContext(ctx, "INSERT INTO sakura_os_controls SELECT ?,name,?,?,? FROM sakura_os_buckets WHERE name=? AND site=?", id, c.Read, c.Write, now, c.Bucket, s.id)
		if err = control.OneRow(result, err, refuse(http.StatusNotFound, "Bucket was not found", "not_found", "body", "bucket_controls")); err != nil {
			return in, err
		}
	}
	out, err := readPermissions(ctx, tx, s, id)
	if err != nil {
		return in, err
	}
	return out[0], nil
}

type accessKey struct {
	ID      string `json:"id"`
	Secret  string `json:"secret,omitempty"`
	Created string `json:"created_at"`
}

// listKeys returns the keys of a permission, or the root keys if it is 0.
func listKeys(ctx context.Context, tx *sql.Tx, s site, permission int64) ([]accessKey, error) {
	var err error
	if permission == 0 {
		_, err = readAccount(ctx, tx, s)
	} else {
		_, err = readPermissions(ctx, tx, s, permission)
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,created FROM sakura_os_keys WHERE site=? AND coalesce(permission,0)=? ORDER BY created,id", s.id, permission)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []accessKey{}
	for rows.Next() {
		var k accessKey
		if err = rows.Scan(&k.ID, &k.Created); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (h *Handler) createKey(ctx context.Context, tx *sql.Tx, s site, permission int64) (accessKey, error) {
	held, err := listKeys(ctx, tx, s, permission)
	if err != nil {
		return accessKey{}, err
	}
	if limit := map[bool]int{true: maxRootKeys, false: maxKeysPerPermission}[permission == 0]; len(held) >= limit {
		return accessKey{}, refuse(http.StatusConflict, "The number of access keys reached its limit", "quota_exceeded", "path_parameter", "keys")
	}
	k := accessKey{Created: h.stamp()}
	k.ID, k.Secret = newKey()
	_, err = tx.ExecContext(ctx, "INSERT INTO sakura_os_keys VALUES(?,?,nullif(?,0),?,?)", k.ID, s.id, permission, k.Secret, k.Created)
	return k, err
}
