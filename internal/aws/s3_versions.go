package aws

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// S3Store owns version history. objects remains the shared current-object view;
// history and that view change in the same immediate SQLite transaction.
type S3Store struct{ db *sql.DB }
type S3Version struct {
	core.Object
	ID       string
	Marker   bool
	Sequence int64
	Latest   bool
	// StorageClass is the class chosen when this version was written. A delete
	// marker and a legacy object written before classes were saved are STANDARD.
	StorageClass string
	// Attributes are the checksum and metadata saved with this version.
	Attributes s3Attributes
}

// Storage classes this simulator saves. The label is metadata only: no
// lifecycle transition, access tier, retrieval or pricing behavior is modeled.
const (
	s3StandardClass           = "STANDARD"
	s3IntelligentTieringClass = "INTELLIGENT_TIERING"
)

func s3SavedStorageClass(class string) bool {
	return class == s3StandardClass || class == s3IntelligentTieringClass
}

func NewS3Store(db *sql.DB) (*S3Store, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_s3_config(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,status TEXT NOT NULL CHECK(status IN ('','Enabled','Suspended')),public_access TEXT,default_storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(default_storage_class IN ('STANDARD','INTELLIGENT_TIERING')),lifecycle TEXT);
 CREATE TABLE IF NOT EXISTS aws_s3_versions(seq INTEGER PRIMARY KEY AUTOINCREMENT,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,version TEXT NOT NULL,marker INTEGER NOT NULL CHECK(marker IN (0,1)),content_type TEXT NOT NULL,etag TEXT NOT NULL,modified TEXT NOT NULL,data BLOB NOT NULL,storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),attributes TEXT NOT NULL DEFAULT '{}',UNIQUE(bucket,key,version));
 CREATE TABLE IF NOT EXISTS aws_s3_bucket_generations(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,generation TEXT NOT NULL UNIQUE CHECK(length(generation)=32));
 CREATE TABLE IF NOT EXISTS aws_s3_tags(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,document TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_s3_version_keys ON aws_s3_versions(bucket,key,seq DESC);
 CREATE TABLE IF NOT EXISTS aws_s3_uploads(id TEXT PRIMARY KEY,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,content_type TEXT NOT NULL,initiated TEXT NOT NULL,storage_class TEXT NOT NULL DEFAULT 'STANDARD' CHECK(storage_class IN ('STANDARD','INTELLIGENT_TIERING')),attributes TEXT NOT NULL DEFAULT '{}');
 CREATE INDEX IF NOT EXISTS aws_s3_upload_keys ON aws_s3_uploads(bucket,key,id);
 CREATE TABLE IF NOT EXISTS aws_s3_parts(upload TEXT NOT NULL REFERENCES aws_s3_uploads(id) ON DELETE CASCADE,number INTEGER NOT NULL CHECK(number BETWEEN 1 AND 10000),etag TEXT NOT NULL,modified TEXT NOT NULL,data BLOB NOT NULL,checksum TEXT NOT NULL DEFAULT '',PRIMARY KEY(upload,number));`)
	if err == nil {
		err = s3AddColumns(db)
	}
	return &S3Store{db}, err
}

// Databases of older releases lack these columns. Every earlier bucket default,
// version and multipart upload was STANDARD and had no checksum or metadata, so
// each default is the exact prior state. One transaction adds them all.
func s3AddColumns(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const class, attributes = "TEXT NOT NULL DEFAULT 'STANDARD' CHECK(%s IN ('STANDARD','INTELLIGENT_TIERING'))", "TEXT NOT NULL DEFAULT '{}'"
	for _, change := range []struct{ table, column, definition string }{
		{"aws_s3_config", "default_storage_class", class},
		{"aws_s3_versions", "storage_class", class},
		{"aws_s3_uploads", "storage_class", class},
		{"aws_s3_versions", "attributes", attributes},
		{"aws_s3_uploads", "attributes", attributes},
		{"aws_s3_parts", "checksum", "TEXT NOT NULL DEFAULT ''"},
		{"aws_s3_config", "lifecycle", "TEXT"},
	} {
		var present bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)`, change.table, change.column).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err = tx.Exec("ALTER TABLE " + change.table + " ADD COLUMN " + change.column + " " + strings.ReplaceAll(change.definition, "%s", change.column)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// s3BucketDefaultStorageClass reads the class that omitted-class writes use.
// The caller has already proved the bucket exists in the same transaction; a
// bucket without a configuration row has never changed its STANDARD default.
func s3BucketDefaultStorageClass(tx s3Query, bucket string) (string, error) {
	var class string
	err := tx.QueryRow("SELECT default_storage_class FROM aws_s3_config WHERE bucket=?", bucket).Scan(&class)
	if err == sql.ErrNoRows {
		return s3StandardClass, nil
	}
	if err == nil && !s3SavedStorageClass(class) {
		err = core.Fail("InternalError", "Saved S3 default storage class is invalid.")
	}
	return class, err
}

// s3WriteStorageClass resolves an explicit class or, when omitted, the bucket
// default at the moment of this write. Later default changes never rewrite it.
func s3WriteStorageClass(tx s3Query, bucket, explicit string) (string, error) {
	if explicit != "" {
		if !s3SavedStorageClass(explicit) {
			return "", core.Fail("InvalidStorageClass", "The storage class you specified is not valid.")
		}
		return explicit, nil
	}
	return s3BucketDefaultStorageClass(tx, bucket)
}

// s3BucketGeneration binds a caller to this incarnation of a native bucket.
// The foreign key retires the identifier with the bucket, including when a
// replacement has the same name, region and creation time.
func s3BucketGeneration(ctx context.Context, tx *sql.Tx, region, bucket string) (string, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO aws_s3_bucket_generations(bucket,generation)
 SELECT name,lower(hex(randomblob(16))) FROM buckets WHERE name=? AND region=?
 ON CONFLICT(bucket) DO NOTHING`, bucket, region); err != nil {
		return "", err
	}
	var generation string
	err := tx.QueryRowContext(ctx, `SELECT g.generation FROM buckets b
 LEFT JOIN aws_s3_bucket_generations g ON g.bucket=b.name WHERE b.name=? AND b.region=?`, bucket, region).Scan(&generation)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return generation, err
}

func s3BucketExists(tx s3Query, bucket string) error {
	var n int
	err := tx.QueryRow("SELECT 1 FROM buckets WHERE name=?", bucket).Scan(&n)
	if err == sql.ErrNoRows {
		return core.Fail("NoSuchBucket", "The specified bucket does not exist.")
	}
	return err
}
func s3State(tx s3Query, bucket string) (string, error) {
	if err := s3BucketExists(tx, bucket); err != nil {
		return "", err
	}
	var state string
	err := tx.QueryRow("SELECT status FROM aws_s3_config WHERE bucket=?", bucket).Scan(&state)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return state, err
}

// Import the original unversioned object lazily, preserving existing state files.
func s3Import(tx s3Query, bucket, key string) error {
	var expected int64
	if err := tx.QueryRow(`SELECT count(*) FROM objects o WHERE bucket=? AND key=? AND NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)`, bucket, key).Scan(&expected); err != nil {
		return err
	}
	result, err := tx.Exec(`INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
 SELECT bucket,key,'null',0,content_type,etag,modified,data FROM objects o WHERE bucket=? AND key=? AND NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)`, bucket, key)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != expected {
		return core.Fail("InternalError", "Legacy S3 history import was not acknowledged.")
	}
	return err
}
func s3Scan(row interface{ Scan(...any) error }, key string) (S3Version, error) {
	v := S3Version{Object: core.Object{Key: key}}
	var modified, attributes string
	err := row.Scan(&v.Sequence, &v.ID, &v.Marker, &v.ContentType, &v.ETag, &modified, &v.Data, &v.StorageClass, &attributes)
	if err != nil {
		return v, err
	}
	if v.Attributes, err = s3LoadAttributes(attributes); err != nil {
		return v, err
	}
	v.Size = len(v.Data)
	v.Modified, err = time.Parse(time.RFC3339Nano, modified)
	return v, err
}

const s3VersionColumns = "seq,version,marker,content_type,etag,modified,data,storage_class,attributes"

func s3Latest(tx s3Query, bucket, key string) (S3Version, error) {
	return s3Scan(tx.QueryRow("SELECT "+s3VersionColumns+" FROM aws_s3_versions WHERE bucket=? AND key=? ORDER BY seq DESC LIMIT 1", bucket, key), key)
}
func s3Refresh(tx s3Query, bucket, key string) error {
	v, err := s3Latest(tx, bucket, key)
	if err == sql.ErrNoRows || (err == nil && v.Marker) {
		_, err = tx.Exec("DELETE FROM objects WHERE bucket=? AND key=?", bucket, key)
		return err
	}
	if err != nil {
		return err
	}
	err = mpWrite(tx, `INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?) ON CONFLICT(bucket,key) DO UPDATE SET content_type=excluded.content_type,etag=excluded.etag,modified=excluded.modified,data=excluded.data`, bucket, key, v.ContentType, v.ETag, v.Modified.Format(time.RFC3339Nano), v.Data)
	return err
}

// Logical quota counts every retained version/marker and untouched legacy object,
// excluding the duplicate current-object view. Replacement frees its null version.
func s3Quota(tx s3Query, bytes, count int) error {
	stored, versions, err := s3Usage(tx)
	if err != nil {
		return err
	}
	if stored+bytes > core.MaxStoredBytes || versions+count > core.MaxObjects {
		return core.Fail("ServiceUnavailable", "Simulator retained-version storage limit reached.")
	}
	return nil
}
func s3Usage(tx s3Query) (stored, versions int, err error) {
	err = tx.QueryRow(`SELECT
 (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)+(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)+(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)),
 (SELECT count(*) FROM aws_s3_parts)+(SELECT count(*) FROM aws_s3_versions)+(SELECT count(*) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`).Scan(&stored, &versions)
	return stored, versions, err
}
func s3NewID() (string, error) {
	var b [16]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}
func (s *S3Store) Put(bucket, key, contentType string, data []byte, match, none string) (S3Version, error) {
	return s.PutContext(context.Background(), bucket, key, contentType, data, match, none)
}

// PutContext writes with the bucket default storage class.
func (s *S3Store) PutContext(ctx context.Context, bucket, key, contentType string, data []byte, match, none string) (S3Version, error) {
	return s.PutClassContext(ctx, bucket, key, contentType, data, match, none, "")
}

// PutClassContext writes with an explicit storage class, or the bucket default
// when class is empty. The default is read in the write transaction.
func (s *S3Store) PutClassContext(ctx context.Context, bucket, key, contentType string, data []byte, match, none, class string) (S3Version, error) {
	return s.PutObjectContext(ctx, bucket, key, s3Write{ContentType: contentType, Data: data, Match: match, None: none, Class: class})
}

// s3Write is a new object version. The conditions apply to the current object
// and an empty Class is the bucket default. The caller of s3WriteTx names the
// ETag, which is the MD5 of the body unless the object was made from parts.
type s3Write struct {
	ContentType, ETag, Class, Match, None string
	Data                                  []byte
	Attributes                            s3Attributes
}

// PutObjectContext writes an object with its checksum and metadata.
func (s *S3Store) PutObjectContext(ctx context.Context, bucket, key string, write s3Write) (S3Version, error) {
	if len(write.ContentType) > 1024 {
		return S3Version{}, core.Fail("InvalidArgument", "Content-Type exceeds the 1024-byte simulator limit.")
	}
	if len(write.Data) > core.MaxObjectBytes {
		return S3Version{}, core.Fail("EntityTooLarge", "Object exceeds the 8 MiB simulator limit.")
	}
	write.ETag = s3BodyETag(write.Data)
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return S3Version{}, err
	}
	defer tx.Rollback()
	writer, err := stackS3Writer(tx, bucket, key, "", false)
	if err != nil {
		return S3Version{}, err
	}
	v, err := s3WriteTx(tx, bucket, key, write)
	if err == nil {
		err = claimStackS3Version(tx, writer, bucket, key, v)
	}
	if err == nil {
		err = tx.Commit()
	}
	return v, err
}
func s3BodyETag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// Writers that do not choose a class (service deliveries) use the bucket
// default. Their objects have no checksum or metadata, like a PUT without any.
func s3PutTx(tx s3Query, bucket, key, contentType string, data []byte, match, none, etag string) (S3Version, error) {
	return s3PutClassTx(tx, bucket, key, contentType, data, match, none, etag, "")
}
func s3PutClassTx(tx s3Query, bucket, key, contentType string, data []byte, match, none, etag, explicitClass string) (S3Version, error) {
	return s3WriteTx(tx, bucket, key, s3Write{ContentType: contentType, Data: data, Match: match, None: none, ETag: etag, Class: explicitClass})
}

// The native PUT, the copy and the multipart completion share the version,
// quota and current-view logic. The caller owns the transaction, so part
// release or the read of a source and the new object are atomic.
func s3WriteTx(tx s3Query, bucket, key string, write s3Write) (S3Version, error) {
	state, err := s3State(tx, bucket)
	if err != nil {
		return S3Version{}, err
	}
	class, err := s3WriteStorageClass(tx, bucket, write.Class)
	if err != nil {
		return S3Version{}, err
	}
	if err = s3Import(tx, bucket, key); err != nil {
		return S3Version{}, err
	}
	old, err := s3Latest(tx, bucket, key)
	found := err == nil && !old.Marker
	if err != nil && err != sql.ErrNoRows {
		return S3Version{}, err
	}
	if (write.Match != "" && (!found || (write.Match != "*" && write.Match != old.ETag))) || (write.None != "" && found && (write.None == "*" || write.None == old.ETag)) {
		return S3Version{}, core.Fail("PreconditionFailed", "An object precondition failed.")
	}
	id := "null"
	if state == "Enabled" {
		id, err = s3NewID()
		if err != nil {
			return S3Version{}, err
		}
	} else {
		if _, err = tx.Exec("DELETE FROM aws_s3_versions WHERE bucket=? AND key=? AND version='null'", bucket, key); err != nil {
			return S3Version{}, err
		}
		// Remove the replaced current view before quota accounting; otherwise a
		// last null version looks like an untouched legacy object and is counted
		// twice. The transaction restores both tables if the new write fails.
		if _, err = tx.Exec("DELETE FROM objects WHERE bucket=? AND key=?", bucket, key); err != nil {
			return S3Version{}, err
		}
	}
	if err = s3Quota(tx, len(write.Data), 1); err != nil {
		return S3Version{}, err
	}
	v := S3Version{Object: core.Object{Key: key, Size: len(write.Data), ETag: write.ETag, Modified: time.Now().UTC(), ContentType: write.ContentType, Data: write.Data}, ID: id, Latest: true, StorageClass: class, Attributes: write.Attributes}
	if v.Data == nil {
		v.Data = []byte{}
	}
	attributes, err := write.Attributes.save()
	if err != nil {
		return S3Version{}, err
	}
	if err = mpWrite(tx, "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data,storage_class,attributes) VALUES(?,?,?,0,?,?,?,?,?,?)", bucket, key, id, v.ContentType, v.ETag, v.Modified.Format(time.RFC3339Nano), v.Data, class, attributes); err != nil {
		return S3Version{}, err
	}
	if err = s3Refresh(tx, bucket, key); err != nil {
		return S3Version{}, err
	}
	if state == "" {
		v.ID = ""
	}
	return v, nil
}
func (s *S3Store) Get(bucket, key, id string) (S3Version, error) {
	return s.GetContext(context.Background(), bucket, key, id)
}
func (s *S3Store) GetContext(ctx context.Context, bucket, key, id string) (S3Version, error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return S3Version{}, err
	}
	defer tx.Rollback()
	state, err := s3State(tx, bucket)
	if err != nil {
		return S3Version{}, err
	}
	if err = s3Import(tx, bucket, key); err != nil {
		return S3Version{}, err
	}
	v, err := s3Version(tx, bucket, key, id)
	if err != nil {
		return v, err
	}
	if err = tx.Commit(); err != nil {
		return S3Version{}, err
	}
	if state == "" && id == "" {
		v.ID = ""
	}
	return v, nil
}
func (s *S3Store) Delete(bucket, key, id string) (S3Version, error) {
	return s.DeleteContext(context.Background(), bucket, key, id)
}
func (s *S3Store) DeleteContext(ctx context.Context, bucket, key, id string) (S3Version, error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return S3Version{}, err
	}
	defer tx.Rollback()
	state, err := s3State(tx, bucket)
	if err != nil {
		return S3Version{}, err
	}
	v, err := s3DeleteRequestTx(tx, bucket, state, key, id, &s3Rows{})
	if err != nil {
		return v, err
	}
	return v, tx.Commit()
}

// s3DeleteRequestTx deletes for one request, and records the delete marker of a
// custom resource as its own.
func s3DeleteRequestTx(tx *s3RequestTx, bucket, state, key, id string, rows *s3Rows) (S3Version, error) {
	writer, err := stackS3Writer(tx, bucket, key, id, true)
	if err != nil {
		return S3Version{}, err
	}
	v, err := s3DeleteTx(tx, bucket, state, key, id, rows)
	if err == nil && id == "" && v.Marker {
		err = claimStackS3Version(tx, writer, bucket, key, v)
	}
	return v, err
}

// s3Rows is the number of saved versions, counted when a transaction adds its
// first delete marker and then followed, so a batch does not count per key.
type s3Rows struct {
	counted bool
	n       int
}

func (rows *s3Rows) remove(tx s3Query, query string, args ...any) error {
	result, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	rows.n -= int(n)
	return err
}
func (rows *s3Rows) add(tx s3Query) error {
	if !rows.counted {
		_, n, err := s3Usage(tx)
		if err != nil {
			return err
		}
		rows.counted, rows.n = true, n
	}
	if rows.n++; rows.n > core.MaxObjects {
		return core.Fail("ServiceUnavailable", "Simulator retained-version storage limit reached.")
	}
	return nil
}

// s3DeleteTx removes a version, or hides or removes the current object. The
// result names the version that was removed or the delete marker that was added.
func s3DeleteTx(tx s3Query, bucket, state, key, id string, rows *s3Rows) (S3Version, error) {
	if err := s3Import(tx, bucket, key); err != nil {
		return S3Version{}, err
	}
	v := S3Version{ID: id}
	if id != "" {
		// The body of the removed version is not read, but its row must be sound.
		var latest bool
		var modified string
		err := tx.QueryRow("SELECT marker,modified,seq=(SELECT max(seq) FROM aws_s3_versions WHERE bucket=? AND key=?) FROM aws_s3_versions WHERE bucket=? AND key=? AND version=?", bucket, key, bucket, key, id).Scan(&v.Marker, &modified, &latest)
		if err == sql.ErrNoRows {
			return v, nil
		}
		if err == nil {
			_, err = time.Parse(time.RFC3339Nano, modified)
		}
		if err == nil {
			err = rows.remove(tx, "DELETE FROM aws_s3_versions WHERE bucket=? AND key=? AND version=?", bucket, key, id)
		}
		if err == nil && latest {
			err = s3Refresh(tx, bucket, key)
		}
		return v, err
	}
	if state == "" {
		if err := rows.remove(tx, "DELETE FROM aws_s3_versions WHERE bucket=? AND key=?", bucket, key); err != nil {
			return v, err
		}
		return v, s3Refresh(tx, bucket, key)
	}
	v.ID = "null"
	v.Marker = true
	var err error
	if state == "Enabled" {
		if v.ID, err = s3NewID(); err != nil {
			return v, err
		}
	} else {
		if err = rows.remove(tx, "DELETE FROM aws_s3_versions WHERE bucket=? AND key=? AND version='null'", bucket, key); err != nil {
			return v, err
		}
		if _, err = tx.Exec("DELETE FROM objects WHERE bucket=? AND key=?", bucket, key); err != nil {
			return v, err
		}
	}
	if err = rows.add(tx); err != nil {
		return v, err
	}
	if _, err = tx.Exec("INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES(?,?,?,1,'','',?,X'')", bucket, key, v.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return v, err
	}
	return v, s3Refresh(tx, bucket, key)
}
func (s *S3Store) DeleteBucket(bucket string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s3DeleteBucket(tx, bucket); err != nil {
		return err
	}
	return tx.Commit()
}
func s3DeleteBucket(tx s3Query, bucket string) error {
	if err := s3BucketExists(tx, bucket); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRow("SELECT (SELECT count(*) FROM objects WHERE bucket=?)+(SELECT count(*) FROM aws_s3_versions WHERE bucket=?)+(SELECT count(*) FROM aws_s3_uploads WHERE bucket=?)", bucket, bucket, bucket).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return core.Fail("BucketNotEmpty", "Delete all objects, versions, delete markers and abort multipart uploads first.")
	}
	if _, err := tx.Exec("DELETE FROM buckets WHERE name=?", bucket); err != nil {
		return err
	}
	return nil
}

func (s *S3Store) Versions(bucket string) ([]S3Version, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s3BucketExists(tx, bucket); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) SELECT bucket,key,'null',0,content_type,etag,modified,data FROM objects o WHERE bucket=? AND NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)`, bucket); err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT key,seq,version,marker,content_type,etag,modified,length(data),storage_class FROM aws_s3_versions WHERE bucket=? ORDER BY key,seq DESC", bucket)
	if err != nil {
		return nil, err
	}
	result := []S3Version{}
	last := ""
	for rows.Next() {
		v := S3Version{}
		var modified string
		if err = rows.Scan(&v.Key, &v.Sequence, &v.ID, &v.Marker, &v.ContentType, &v.ETag, &modified, &v.Size, &v.StorageClass); err != nil {
			_ = rows.Close()
			return nil, err
		}
		v.Modified, err = time.Parse(time.RFC3339Nano, modified)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		v.Latest = len(result) == 0 || v.Key != last
		last = v.Key
		result = append(result, v)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

// CurrentObjectsContext returns the shared current-object view and the class
// of each object's current version, read in one transaction so a concurrent
// replacement cannot pair one write's ETag with another write's class. Only
// classes other than STANDARD are returned; a legacy object without retained
// history is STANDARD, the only class that existed when it was written.
func (s *S3Store) CurrentObjectsContext(ctx context.Context, bucket string) (core.Bucket, map[string]string, error) {
	b := core.Bucket{Name: bucket, Objects: []core.Object{}}
	classes := map[string]string{}
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return b, nil, err
	}
	defer tx.Rollback()
	var created string
	err = tx.QueryRow("SELECT region,created FROM buckets WHERE name=?", bucket).Scan(&b.Region, &created)
	if err == sql.ErrNoRows {
		return b, nil, core.Fail("NoSuchBucket", "The specified bucket does not exist.")
	}
	if err != nil {
		return b, nil, err
	}
	if b.Created, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return b, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.key,length(o.data),o.etag,o.modified,o.content_type,
 coalesce((SELECT v.storage_class FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key ORDER BY v.seq DESC LIMIT 1),'STANDARD')
 FROM objects o WHERE o.bucket=? ORDER BY o.key`, bucket)
	if err != nil {
		return b, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o core.Object
		var modified, class string
		if err = rows.Scan(&o.Key, &o.Size, &o.ETag, &modified, &o.ContentType, &class); err != nil {
			return b, nil, err
		}
		if o.Modified, err = time.Parse(time.RFC3339Nano, modified); err != nil {
			return b, nil, err
		}
		if !s3SavedStorageClass(class) {
			return b, nil, core.Fail("InternalError", "Saved S3 storage class is invalid.")
		}
		if class != s3StandardClass {
			classes[o.Key] = class
		}
		b.Objects = append(b.Objects, o)
	}
	if err = rows.Err(); err != nil {
		return b, nil, err
	}
	if err = rows.Close(); err != nil {
		return b, nil, err
	}
	return b, classes, tx.Commit()
}

func (s *S3Store) Create(bucket, region string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s3CreateBucket(tx, bucket, region); err != nil {
		return err
	}
	return tx.Commit()
}
func s3CreateBucket(tx s3Query, bucket, region string) error {
	var existing string
	err := tx.QueryRow("SELECT region FROM buckets WHERE name=?", bucket).Scan(&existing)
	if err == nil {
		if existing == region {
			return core.Fail("BucketAlreadyOwnedByYou", "The bucket already exists in this simulator.")
		}
		return core.Fail("BucketAlreadyExists", "A bucket with this name already exists.")
	}
	if err != sql.ErrNoRows {
		return err
	}
	var count int
	if err = tx.QueryRow("SELECT count(*) FROM buckets").Scan(&count); err != nil {
		return err
	}
	if count >= core.MaxBuckets {
		return core.Fail("ServiceUnavailable", "Simulator bucket limit reached.")
	}
	if _, err = tx.Exec("INSERT INTO buckets VALUES(?,?,?)", bucket, region, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO aws_s3_config(bucket,status,public_access) VALUES(?,'','{"BlockPublicAcls":true,"IgnorePublicAcls":true,"BlockPublicPolicy":true,"RestrictPublicBuckets":true}')`, bucket); err != nil {
		return err
	}
	return nil
}
