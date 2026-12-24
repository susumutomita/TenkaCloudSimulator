package aws

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const maxS3Uploads = 1000
const s3MinPart = 5 << 20

type multipartBucketScope struct{ region, created string }
type multipartScopeKey struct{}

func multipartBucket(tx s3Query, ctx context.Context, bucket string) error {
	var region, created string
	err := tx.QueryRow("SELECT region,created FROM buckets WHERE name=?", bucket).Scan(&region, &created)
	if err == sql.ErrNoRows {
		return core.Fail("NoSuchBucket", "The specified bucket does not exist.")
	}
	if err != nil {
		return err
	}
	if expected, ok := ctx.Value(multipartScopeKey{}).(multipartBucketScope); ok {
		if region != expected.region {
			return core.Fail("IllegalLocationConstraintException", "Multipart bucket region changed; refresh before retrying.")
		}
		if created != expected.created {
			return core.Fail("ConditionalRequestConflict", "The multipart bucket was replaced; refresh before retrying.")
		}
	}
	return nil
}

type S3Upload struct {
	Key       string
	ID        string `xml:"UploadId"`
	Initiated string
	// StorageClass was resolved at initiation and is the completed object's
	// class even if the bucket default changes before completion.
	StorageClass string
	// The checksum algorithm and type apply to the parts and to the completed
	// object, whose metadata was also chosen at initiation.
	ChecksumAlgorithm string       `xml:",omitempty"`
	ChecksumType      string       `xml:",omitempty"`
	ContentType       string       `xml:"-"`
	Attributes        s3Attributes `xml:"-"`
}
type S3Part struct {
	Number   int `xml:"PartNumber"`
	ETag     string
	Modified string `xml:"LastModified,omitempty"`
	Size     int
	s3ChecksumFields
}

// Check affected rows as well as SQL errors: SQLite IGNORE is not an acknowledgement.
func mpWrite(tx s3Query, query string, args ...any) error {
	result, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return core.Fail("InternalError", "Multipart state write was not acknowledged.")
	}
	return err
}
func validS3Key(key string) bool { return key != "" && len(key) <= 1024 && validText(key) }

// CreateUpload initiates an upload with the bucket default storage class.
func (s *S3Store) CreateUpload(ctx context.Context, bucket, key, contentType string) (S3Upload, error) {
	return s.CreateUploadClass(ctx, bucket, key, contentType, "")
}

// CreateUploadClass initiates an upload with an explicit storage class, or the
// bucket default read in the same transaction when class is empty.
func (s *S3Store) CreateUploadClass(ctx context.Context, bucket, key, contentType, class string) (S3Upload, error) {
	return s.CreateUploadAttributes(ctx, bucket, key, contentType, class, s3Attributes{})
}

// CreateUploadAttributes also saves the metadata of the completed object and
// the checksum algorithm its parts must use.
func (s *S3Store) CreateUploadAttributes(ctx context.Context, bucket, key, contentType, class string, attributes s3Attributes) (S3Upload, error) {
	u := S3Upload{Key: key, ContentType: contentType, Initiated: time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")}
	u.setAttributes(attributes)
	saved, err := attributes.save()
	if err != nil {
		return u, err
	}
	if !validS3Key(key) || len(contentType) > 1024 || !validText(contentType) {
		return u, core.Fail("InvalidArgument", "Invalid multipart key or Content-Type.")
	}
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return u, err
	}
	defer tx.Rollback()
	if err = multipartBucket(tx, ctx, bucket); err != nil {
		return u, err
	}
	if u.StorageClass, err = s3WriteStorageClass(tx, bucket, class); err != nil {
		return u, err
	}
	var count int
	if err = tx.QueryRow("SELECT count(*) FROM aws_s3_uploads").Scan(&count); err != nil {
		return u, err
	}
	if count >= maxS3Uploads {
		return u, core.Fail("ServiceUnavailable", "Simulator multipart upload limit reached.")
	}
	u.ID, err = s3NewID()
	if err != nil {
		return u, err
	}
	if err = mpWrite(tx, "INSERT INTO aws_s3_uploads(id,bucket,key,content_type,initiated,storage_class,attributes) VALUES(?,?,?,?,?,?,?)", u.ID, bucket, key, contentType, u.Initiated, u.StorageClass, saved); err == nil {
		err = tx.Commit()
	}
	return u, err
}
func (u *S3Upload) setAttributes(attributes s3Attributes) {
	u.Attributes = attributes
	if c := attributes.Checksum; c != nil {
		u.ChecksumAlgorithm, u.ChecksumType = c.Algorithm, c.Type
	}
}

const s3UploadColumns = "key,id,initiated,content_type,storage_class,attributes"

func s3ScanUpload(row interface{ Scan(...any) error }) (S3Upload, error) {
	var u S3Upload
	var saved string
	err := row.Scan(&u.Key, &u.ID, &u.Initiated, &u.ContentType, &u.StorageClass, &saved)
	if err != nil {
		return u, err
	}
	attributes, err := s3LoadAttributes(saved)
	if err == nil {
		u.setAttributes(attributes)
		_, err = time.Parse(time.RFC3339Nano, u.Initiated)
	}
	return u, err
}
func mpUpload(tx s3Query, bucket, key, id string) (S3Upload, error) {
	u, err := s3ScanUpload(tx.QueryRow("SELECT "+s3UploadColumns+" FROM aws_s3_uploads WHERE bucket=? AND key=? AND id=?", bucket, key, id))
	if err == sql.ErrNoRows {
		return u, core.Fail("NoSuchUpload", "The specified multipart upload does not exist.")
	}
	return u, err
}
func (s *S3Store) withUpload(ctx context.Context, bucket, key, id string, work func(*s3RequestTx, S3Upload) error) error {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = multipartBucket(tx, ctx, bucket); err != nil {
		return err
	}
	u, err := mpUpload(tx, bucket, key, id)
	if err != nil {
		return err
	}
	if err = work(tx, u); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *S3Store) UploadPart(ctx context.Context, bucket, key, id string, number int, data []byte) (S3Part, error) {
	return s.UploadPartChecksum(ctx, bucket, key, id, number, data, nil)
}

// UploadPartChecksum saves a part whose sent checksum the caller has verified.
func (s *S3Store) UploadPartChecksum(ctx context.Context, bucket, key, id string, number int, data []byte, sent *s3Checksum) (S3Part, error) {
	sum := md5.Sum(data)
	p := S3Part{Number: number, ETag: `"` + hex.EncodeToString(sum[:]) + `"`, Modified: time.Now().UTC().Format(time.RFC3339Nano), Size: len(data)}
	if number < 1 || number > 10000 {
		return p, core.Fail("InvalidArgument", "Part number must be 1–10000.")
	}
	if len(data) > core.MaxObjectBytes {
		return p, core.Fail("EntityTooLarge", "Part exceeds the 8 MiB simulator limit.")
	}
	err := s.withUpload(ctx, bucket, key, id, func(tx *s3RequestTx, u S3Upload) error {
		checksum, err := s3PartChecksum(u.Attributes.Checksum, sent, data)
		if err != nil {
			return err
		}
		p.s3ChecksumFields = s3ChecksumXML(checksum)
		saved := ""
		if u.Attributes.Checksum != nil {
			saved = checksum.Value
		}
		// Replace before quota accounting; rollback restores the old part on refusal.
		if _, err := tx.Exec("DELETE FROM aws_s3_parts WHERE upload=? AND number=?", id, number); err != nil {
			return err
		}
		if err := s3Quota(tx, len(data), 1); err != nil {
			return err
		}
		if data == nil {
			data = []byte{}
		}
		return mpWrite(tx, "INSERT INTO aws_s3_parts(upload,number,etag,modified,data,checksum) VALUES(?,?,?,?,?,?)", id, number, p.ETag, p.Modified, data, saved)
	})
	return p, err
}
func (s *S3Store) AbortUpload(ctx context.Context, bucket, key, id string) error {
	return s.withUpload(ctx, bucket, key, id, func(tx *s3RequestTx, _ S3Upload) error {
		// Cascading part deletion belongs to the same acknowledged transaction.
		return mpWrite(tx, "DELETE FROM aws_s3_uploads WHERE id=?", id)
	})
}
func (s *S3Store) Uploads(ctx context.Context, bucket string) ([]S3Upload, error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = multipartBucket(tx, ctx, bucket); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+s3UploadColumns+" FROM aws_s3_uploads WHERE bucket=? ORDER BY key,initiated,id", bucket)
	if err != nil {
		return nil, err
	}
	result := []S3Upload{}
	for rows.Next() {
		var u S3Upload
		if u, err = s3ScanUpload(rows); err != nil {
			break
		}
		result = append(result, u)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err == nil {
		err = tx.Commit()
	}
	return result, err
}
func (s *S3Store) Parts(ctx context.Context, bucket, key, id string) ([]S3Part, error) {
	_, parts, err := s.UploadParts(ctx, bucket, key, id)
	return parts, err
}

// UploadParts reads an upload and its parts in one transaction.
func (s *S3Store) UploadParts(ctx context.Context, bucket, key, id string) (S3Upload, []S3Part, error) {
	result := []S3Part{}
	var upload S3Upload
	err := s.withUpload(ctx, bucket, key, id, func(tx *s3RequestTx, u S3Upload) error {
		upload = u
		rows, err := tx.QueryContext(ctx, "SELECT number,etag,modified,length(data),checksum FROM aws_s3_parts WHERE upload=? ORDER BY number", id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p S3Part
			var checksum string
			if err = rows.Scan(&p.Number, &p.ETag, &p.Modified, &p.Size, &checksum); err == nil {
				_, err = time.Parse(time.RFC3339Nano, p.Modified)
			}
			if u.Attributes.Checksum != nil {
				*p.value(u.Attributes.Checksum.Algorithm) = checksum
			}
			if err != nil {
				return err
			}
			result = append(result, p)
		}
		return rows.Err()
	})
	return upload, result, err
}
func (s *S3Store) CompleteUpload(ctx context.Context, bucket, key, id string, parts []S3Part) (S3Version, error) {
	return s.CompleteUploadExpecting(ctx, bucket, key, id, parts, s3Expected{})
}

// CompleteUploadExpecting also compares the completed object with the checksum,
// checksum type and size that the caller expects.
func (s *S3Store) CompleteUploadExpecting(ctx context.Context, bucket, key, id string, parts []S3Part, expected s3Expected) (S3Version, error) {
	var v S3Version
	if len(parts) == 0 || len(parts) > 10000 {
		return v, core.Fail("MalformedXML", "Complete requires 1–10000 ordered parts.")
	}
	previous := 0
	for _, p := range parts {
		if p.Number <= previous || p.Number > 10000 {
			return v, core.Fail("InvalidPartOrder", "Part numbers must be strictly increasing within 1–10000.")
		}
		previous = p.Number
		if len(p.ETag) != 34 || !strings.HasPrefix(p.ETag, `"`) || !strings.HasSuffix(p.ETag, `"`) {
			return v, core.Fail("InvalidPart", "Part ETag must match the stored quoted MD5.")
		}
	}
	err := s.withUpload(ctx, bucket, key, id, func(tx *s3RequestTx, u S3Upload) error {
		var data, hashes bytes.Buffer
		digests, err := s3NewCompletion(u.Attributes.Checksum, parts, expected)
		if err != nil {
			return err
		}
		for i, p := range parts {
			var raw []byte
			var etag string
			err := tx.QueryRow("SELECT etag,data FROM aws_s3_parts WHERE upload=? AND number=?", id, p.Number).Scan(&etag, &raw)
			if err == sql.ErrNoRows || err == nil && etag != p.ETag {
				return core.Fail("InvalidPart", "A requested part or its ETag does not match.")
			}
			if err != nil {
				return err
			}
			digest := md5.Sum(raw)
			if etag != `"`+hex.EncodeToString(digest[:])+`"` {
				return core.Fail("InternalError", "Stored multipart data failed integrity validation.")
			}
			if err = digests.part(p, raw); err != nil {
				return err
			}
			if i < len(parts)-1 && len(raw) < s3MinPart {
				return core.Fail("EntityTooSmall", "Every part except the final part must be at least 5 MiB.")
			}
			if data.Len()+len(raw) > core.MaxObjectBytes {
				return core.Fail("EntityTooLarge", "Completed object exceeds the 8 MiB simulator limit.")
			}
			data.Write(raw)
			hashes.Write(digest[:])
		}
		attributes := u.Attributes
		if attributes.Checksum, err = digests.object(data.Bytes()); err != nil {
			return err
		}
		sum := md5.Sum(hashes.Bytes())
		etag := fmt.Sprintf(`"%x-%d"`, sum, len(parts))
		// Release all parts, including omitted ones, before shared quota accounting.
		if err := mpWrite(tx, "DELETE FROM aws_s3_uploads WHERE id=?", id); err != nil {
			return err
		}
		v, err = s3WriteTx(tx, bucket, key, s3Write{ContentType: u.ContentType, Data: data.Bytes(), ETag: etag, Class: u.StorageClass, Attributes: attributes})
		return err
	})
	return v, err
}
