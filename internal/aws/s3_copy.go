package aws

import (
	"context"
	"database/sql"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// s3CopySource is the object version which x-amz-copy-source names.
type s3CopySource struct{ bucket, key, version string }

// s3ParseCopySource reads [/]bucket/key[?versionId=id], whose key is
// URL-encoded. It looks at the header only, never at saved state.
func s3ParseCopySource(raw string) (s3CopySource, error) {
	invalid := core.Fail("InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey, URL-encoded, with an optional ?versionId=.")
	path, query, versioned := strings.Cut(strings.TrimPrefix(raw, "/"), "?")
	path, err := url.PathUnescape(path)
	if err != nil {
		return s3CopySource{}, invalid
	}
	if strings.HasPrefix(path, "arn:") {
		return s3CopySource{}, core.Fail("NotImplemented", "Access points are not supported as a copy source.")
	}
	var source s3CopySource
	source.bucket, source.key, _ = strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if versioned {
		id, ok := strings.CutPrefix(query, "versionId=")
		source.version, err = url.QueryUnescape(id)
		if !ok || err != nil || source.version == "" || len(source.version) > 128 || !validText(source.version) {
			return s3CopySource{}, invalid
		}
	}
	if !ValidBucket(source.bucket) || !validS3Key(source.key) {
		return s3CopySource{}, invalid
	}
	return source, nil
}

// permission is the read permission a copy needs besides s3:PutObject.
func (s s3CopySource) permission() (string, string) {
	action := "s3:GetObject"
	if s.version != "" {
		action = "s3:GetObjectVersion"
	}
	return action, "arn:aws:s3:::" + s.bucket + "/" + s.key
}

// s3Copy is one CopyObject. target carries the destination conditions, the
// explicit class and, with replace, the Content-Type and metadata to save.
type s3Copy struct {
	source    s3CopySource
	condition func(S3Version) error
	replace   bool
	algorithm string
	target    s3Write
}

// CopyObject reads the source and writes the destination in one transaction.
// The returned source has an ID only if it is a version of a versioned bucket.
func (s *S3Store) CopyObject(ctx context.Context, bucket, key string, c s3Copy) (source, copied S3Version, err error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return source, copied, err
	}
	defer tx.Rollback()
	if err = s3BucketExists(tx, bucket); err != nil {
		return source, copied, err
	}
	if source, err = s3CopyRead(tx, c.source); err != nil {
		return source, copied, err
	}
	if err = c.condition(source); err != nil {
		return source, copied, err
	}
	write := c.target
	if c.source == (s3CopySource{bucket: bucket, key: key}) && !c.replace && write.Class == "" {
		return source, copied, core.Fail("InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.")
	}
	if !c.replace {
		write.ContentType, write.Attributes = source.ContentType, source.Attributes
	}
	// A copy is a single-part object: its ETag and checksum cover the body even
	// if the source was completed from parts.
	write.Data, write.ETag = source.Data, s3BodyETag(source.Data)
	checksum := source.Attributes.Checksum
	if checksum != nil && c.algorithm == "" {
		c.algorithm = checksum.Algorithm
	}
	if c.algorithm != "" && (checksum == nil || checksum.Algorithm != c.algorithm || checksum.Type != s3FullObject) {
		if checksum, err = s3FullChecksum(c.algorithm, write.Data); err != nil {
			return source, copied, err
		}
	}
	write.Attributes.Checksum = checksum
	if copied, err = s3WriteTx(tx, bucket, key, write); err == nil {
		err = tx.Commit()
	}
	return source, copied, err
}

func s3CopyRead(tx s3Query, source s3CopySource) (S3Version, error) {
	state, err := s3State(tx, source.bucket)
	if err != nil {
		return S3Version{}, err
	}
	if err = s3Import(tx, source.bucket, source.key); err != nil {
		return S3Version{}, err
	}
	v, err := s3Version(tx, source.bucket, source.key, source.version)
	if err != nil {
		return v, err
	}
	if v.Marker {
		if source.version != "" {
			return v, core.Fail("InvalidRequest", "The source of a copy request may not specifically refer to a delete marker by version id.")
		}
		return v, core.Fail("NoSuchKey", "The current version of the copy source is a delete marker.")
	}
	if state == "" && source.version == "" {
		v.ID = ""
	}
	return v, nil
}

// s3Version reads one version, or the latest one when id is empty.
func s3Version(tx s3Query, bucket, key, id string) (S3Version, error) {
	var v S3Version
	var err error
	code := "NoSuchKey"
	if id == "" {
		v, err = s3Latest(tx, bucket, key)
	} else {
		code = "NoSuchVersion"
		v, err = s3Scan(tx.QueryRow("SELECT "+s3VersionColumns+" FROM aws_s3_versions WHERE bucket=? AND key=? AND version=?", bucket, key, id), key)
	}
	if err == sql.ErrNoRows {
		err = core.Fail(code, "The specified object or version does not exist.")
	}
	return v, err
}

// s3CopyCondition reads the x-amz-copy-source-if- headers. A matching ETag
// wins over the date it is paired with, as in an HTTP conditional read.
func s3CopyCondition(h http.Header) (func(S3Version) error, error) {
	const prefix = "x-amz-copy-source-if-"
	match, none := h.Values(prefix+"match"), h.Values(prefix+"none-match")
	var modified, unmodified time.Time
	for name, at := range map[string]*time.Time{"modified-since": &modified, "unmodified-since": &unmodified} {
		if value := h.Get(prefix + name); value != "" {
			var err error
			if *at, err = http.ParseTime(value); err != nil {
				return nil, core.Fail("InvalidArgument", prefix+name+" must be an HTTP date.")
			}
		}
	}
	return func(v S3Version) error {
		// HTTP dates have no fraction of a second.
		saved := v.Modified.Truncate(time.Second)
		ok := true
		if len(match) != 0 {
			ok = s3ReadIfMatch(match, v.ETag)
		} else if !unmodified.IsZero() {
			ok = !saved.After(unmodified)
		}
		if len(none) != 0 {
			ok = ok && !s3ReadIfMatch(none, v.ETag)
		} else if !modified.IsZero() {
			ok = ok && saved.After(modified)
		}
		if !ok {
			return core.Fail("PreconditionFailed", "At least one of the copy source preconditions did not hold.")
		}
		return nil
	}, nil
}

func (g *Gateway) copyObject(w http.ResponseWriter, r *http.Request, bucket, key string, source s3CopySource) {
	if body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1)); err != nil || len(body) != 0 {
		fail(w, r, "InvalidArgument", "CopyObject requires an empty body.")
		return
	}
	c := s3Copy{source: source, algorithm: r.Header.Get("x-amz-checksum-algorithm"), target: s3Write{
		Class: r.Header.Get("X-Amz-Storage-Class"), Match: r.Header.Get("If-Match"), None: r.Header.Get("If-None-Match"),
	}}
	if _, ok := s3FindAlgorithm(c.algorithm); c.algorithm != "" && !ok {
		fail(w, r, "NotImplemented", "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.")
		return
	}
	var err error
	if c.condition, err = s3CopyCondition(r.Header); err != nil {
		fromError(w, r, err)
		return
	}
	switch r.Header.Get("x-amz-metadata-directive") {
	case "", "COPY":
		// AWS copies the metadata of the source and ignores any in the request.
	case "REPLACE":
		c.replace = true
		c.target.ContentType = s3ContentType(r.Header)
		if c.target.Attributes, err = s3RequestMetadata(r.Header); err == nil && len(c.target.ContentType) > 1024 {
			err = core.Fail("InvalidArgument", "Content-Type exceeds the 1024-byte simulator limit.")
		}
		if err != nil {
			fromError(w, r, err)
			return
		}
	default:
		fail(w, r, "InvalidArgument", "Unknown metadata directive.")
		return
	}
	from, copied, err := g.S3.CopyObject(r.Context(), bucket, key, c)
	if err != nil {
		fromError(w, r, err)
		return
	}
	if copied.ID != "" {
		w.Header().Set("x-amz-version-id", copied.ID)
	}
	if from.ID != "" {
		w.Header().Set("x-amz-copy-source-version-id", from.ID)
	}
	result := struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		XMLNS        string   `xml:"xmlns,attr"`
		LastModified string
		ETag         string
		ChecksumType string `xml:",omitempty"`
		s3ChecksumFields
	}{XMLNS: ns, LastModified: copied.Modified.Format(time.RFC3339), ETag: copied.ETag, s3ChecksumFields: s3ChecksumXML(copied.Attributes.Checksum)}
	if copied.Attributes.Checksum != nil {
		result.ChecksumType = copied.Attributes.Checksum.Type
	}
	writeXML(w, 200, result)
}

func s3ContentType(h http.Header) string {
	if ct := h.Get("Content-Type"); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
