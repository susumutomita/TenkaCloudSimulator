package aws

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const maxS3DeleteObjects = 1000

type s3DeleteRequest struct{ key, version string }

func (d s3DeleteRequest) permission(bucket string) (string, string) {
	action := "s3:DeleteObject"
	if d.version != "" {
		action = "s3:DeleteObjectVersion"
	}
	return action, "arn:aws:s3:::" + bucket + "/" + d.key
}

type s3DeletedObject struct {
	Key                   string
	VersionId             string `xml:",omitempty" json:",omitempty"`
	DeleteMarker          bool   `xml:",omitempty" json:",omitempty"`
	DeleteMarkerVersionId string `xml:",omitempty" json:",omitempty"`
}
type s3DeleteError struct {
	Key       string
	VersionId string `xml:",omitempty" json:",omitempty"`
	Code      string
	Message   string
}
type s3DeleteResult struct {
	XMLName xml.Name `xml:"DeleteResult"`
	XMLNS   string   `xml:"xmlns,attr"`
	Deleted []s3DeletedObject
	Errors  []s3DeleteError `xml:"Error"`
}

// DeleteObjects deletes every permitted key in one transaction. A key which the
// store refuses is reported alone; a storage failure deletes nothing at all.
func (s *S3Store) DeleteObjects(ctx context.Context, bucket string, objects []s3DeleteRequest) ([]s3DeletedObject, []s3DeleteError, error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	state, err := s3State(tx, bucket)
	if err != nil {
		return nil, nil, err
	}
	var deleted []s3DeletedObject
	var refused []s3DeleteError
	rows := &s3Rows{}
	for _, object := range objects {
		if _, err = tx.Exec("SAVEPOINT s3_delete"); err != nil {
			return nil, nil, err
		}
		before := *rows
		v, err := s3DeleteRequestTx(tx, bucket, state, object.key, object.version, rows)
		if err != nil {
			if core.Code(err) == "InternalError" {
				return nil, nil, err
			}
			if _, e := tx.Exec("ROLLBACK TO s3_delete"); e != nil {
				return nil, nil, e
			}
			*rows = before
			refused = append(refused, s3DeleteError{object.key, object.version, core.Code(err), err.Error()})
		} else {
			d := s3DeletedObject{Key: object.key, VersionId: object.version, DeleteMarker: v.Marker}
			if v.Marker {
				d.DeleteMarkerVersionId = v.ID
			}
			deleted = append(deleted, d)
		}
		if _, err = tx.Exec("RELEASE s3_delete"); err != nil {
			return nil, nil, err
		}
	}
	return deleted, refused, tx.Commit()
}

// s3ParseDelete reads a Delete document. Nothing is deleted if any part of it
// is invalid or asks for something this simulator does not do.
func s3ParseDelete(body []byte) (objects []s3DeleteRequest, quiet bool, err error) {
	records, options, err := s3XMLRecords(body, s3RecordShape{
		root: "Delete", record: "Object", limit: maxS3DeleteObjects, text: 1024,
		fields:  map[string]bool{"Key": true, "VersionId": true, "ETag": true, "LastModifiedTime": true, "Size": true},
		options: map[string]bool{"Quiet": true},
	})
	if err != nil {
		return nil, false, err
	}
	switch options["Quiet"] {
	case "true":
		quiet = true
	case "", "false":
	default:
		return nil, false, core.Fail("MalformedXML", "Quiet must be true or false.")
	}
	if len(records) == 0 {
		return nil, false, core.Fail("MalformedXML", "Delete needs 1–1000 Object elements.")
	}
	for _, record := range records {
		for _, name := range []string{"ETag", "LastModifiedTime", "Size"} {
			if _, ok := record[name]; ok {
				return nil, false, core.Fail("NotImplemented", "Conditional DELETE is unsupported: "+name)
			}
		}
		object := s3DeleteRequest{key: record["Key"], version: record["VersionId"]}
		if !validS3Key(object.key) {
			return nil, false, core.Fail("InvalidArgument", "Object keys must be valid printable UTF-8, at most 1024 bytes.")
		}
		if _, ok := record["VersionId"]; ok && (object.version == "" || len(object.version) > 128 || !validText(object.version)) {
			return nil, false, core.Fail("InvalidArgument", "VersionId must be printable UTF-8, 1–128 bytes.")
		}
		objects = append(objects, object)
	}
	return objects, quiet, nil
}

func (g *Gateway) deleteObjects(w http.ResponseWriter, r *http.Request, bucket string, decide func(action, resource string) (string, error)) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxObjectBytes))
	if err != nil {
		fail(w, r, "MalformedXML", "The Delete document exceeds 8 MiB.")
		return
	}
	if !s3HasChecksum(r) {
		fail(w, r, "InvalidRequest", "Missing required header for this request: Content-MD5 OR x-amz-checksum-*")
		return
	}
	if _, err = s3BodyChecksum(r, body); err != nil {
		fromError(w, r, err)
		return
	}
	requested, quiet, err := s3ParseDelete(body)
	if err != nil {
		fromError(w, r, err)
		return
	}
	// Every key has its own decision, taken before any state of the bucket is
	// read. Without one permitted key the answer does not depend on the bucket.
	var allowed []s3DeleteRequest
	var refused []s3DeleteError
	summary := "allowed"
	for _, object := range requested {
		decision, err := decide(object.permission(bucket))
		if err != nil {
			fail(w, r, "InternalError", "Identity state could not be read.")
			return
		}
		if decision == "allowed" {
			allowed = append(allowed, object)
			continue
		}
		summary = decision
		refused = append(refused, s3DeleteError{object.key, object.version, "AccessDenied", "Access Denied"})
	}
	w.Header().Set("X-Simulator-IAM-Decision", summary)
	result := s3DeleteResult{XMLNS: ns, Errors: refused}
	if len(allowed) != 0 {
		deleted, failed, err := g.S3.DeleteObjects(r.Context(), bucket, allowed)
		if err != nil {
			fromError(w, r, err)
			return
		}
		result.Errors = append(result.Errors, failed...)
		if !quiet {
			result.Deleted = deleted
		}
	}
	writeXML(w, 200, result)
}
