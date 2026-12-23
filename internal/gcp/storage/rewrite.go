package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// outputOnly are the members of an object that Google sets: its reference does
// not mark them as writable. A client that sends back an object that it has
// read sends them too, and they change nothing. kmsKeyName is not among them,
// because Google refuses it.
var outputOnly = map[string]bool{
	"bucket": true, "componentCount": true, "customerEncryption": true, "etag": true, "generation": true,
	"hardDeleteTime": true, "id": true, "kind": true, "mediaLink": true, "metageneration": true, "owner": true,
	"restoreToken": true, "retentionExpirationTime": true, "selfLink": true, "size": true, "softDeleteTime": true,
	"timeCreated": true, "timeDeleted": true, "timeFinalized": true, "timeStorageClassUpdated": true, "updated": true,
}

// unset are the writable members that the simulator does not support. Null says
// that they have no value, which is so. google-cloud-storage takes them from
// the headers of a download and sends them in a rewrite, so that there
// cacheControl can also be the Cache-Control of the simulator itself.
func unset(cacheControl any) map[string]any {
	return map[string]any{
		"acl": nil, "cacheControl": cacheControl, "contentDisposition": nil, "contentEncoding": nil, "contentLanguage": nil,
		"contexts": nil, "customTime": nil, "eventBasedHold": nil, "retention": nil, "temporaryHold": nil,
	}
}

// objectPatch is a JSON merge patch of the members that can be changed, and of
// writable ones that have to stay as they are.
type objectPatch struct {
	ContentType  json.RawMessage `json:"contentType"`
	Metadata     json.RawMessage `json:"metadata"`
	Name         json.RawMessage `json:"name"`
	StorageClass json.RawMessage `json:"storageClass"`
	CRC32C       json.RawMessage `json:"crc32c"`
	MD5          json.RawMessage `json:"md5Hash"`
}

// keeps refuses another value of a member that a patch cannot change.
func (p objectPatch) keeps(o storedObject) error {
	for _, member := range []struct {
		name string
		sent json.RawMessage
		now  string
	}{{"name", p.Name, o.Name}, {"storageClass", p.StorageClass, "STANDARD"}, {"crc32c", p.CRC32C, o.CRC32C}, {"md5Hash", p.MD5, o.MD5}} {
		var value any
		if member.sent != nil && (json.Unmarshal(member.sent, &value) != nil || value != member.now) {
			return invalid(fmt.Sprintf("The simulator does not support a change of the field %q.", member.name))
		}
	}
	return nil
}

// apply changes a type and custom metadata. Null removes a value.
func (p objectPatch) apply(contentType string, metadata map[string]string) (string, map[string]string, error) {
	if p.ContentType != nil {
		var value *string
		if json.Unmarshal(p.ContentType, &value) != nil {
			return "", nil, invalid("contentType must be a string or null.")
		}
		contentType = defaultContentType
		if value != nil {
			contentType = *value
		}
		if !validContentType(contentType) {
			return "", nil, invalid("Invalid media content type.")
		}
	}
	if p.Metadata != nil {
		var entries map[string]*string
		if json.Unmarshal(p.Metadata, &entries) != nil {
			return "", nil, invalid("metadata must be null or an object of strings and nulls.")
		}
		if entries == nil {
			metadata = map[string]string{}
		}
		for key, value := range entries {
			if value == nil {
				delete(metadata, key)
			} else {
				metadata[key] = *value
			}
		}
	}
	return contentType, metadata, validateMetadata(metadata)
}

// servePatch answers objects.patch.
func (s *Store) servePatch(w http.ResponseWriter, r *http.Request, q url.Values, bucket, name string, match condition, selected *int64) {
	var patch objectPatch
	data, err := readBounded(r.Body, 64<<10)
	if err == nil && len(data) > 0 { // A client without changes sends no body.
		err = decodeJSON(data, &patch, 2, passedMembers{outputOnly, unset(nil)})
	}
	if err != nil {
		writeError(w, err)
		return
	}
	out, err := s.transaction(r.Context(), func(tx *sql.Tx, actor Actor) (any, error) {
		return s.patchObject(r.Context(), tx, actor, bucket, name, patch, match, selected)
	})
	writeResult(w, q, out, err)
}
func (s *Store) patchObject(ctx context.Context, tx *sql.Tx, actor Actor, bucket, name string, patch objectPatch, match condition, selected *int64) (any, error) {
	if _, err := s.loadBucket(ctx, tx, actor, "storage.objects.update", bucket, name); err != nil {
		return nil, err
	}
	o, err := s.readObject(ctx, tx, bucket, name)
	if err != nil {
		return nil, err
	}
	if selected != nil && o.Generation != *selected {
		return nil, absent()
	}
	if err = match.check(&o); err != nil {
		return nil, err
	}
	if err = patch.keeps(o); err != nil {
		return nil, err
	}
	before, metadata := o.stored(), map[string]string{}
	if err = json.Unmarshal([]byte(o.Metadata), &metadata); err != nil {
		return nil, err
	}
	if o.ContentType, metadata, err = patch.apply(o.ContentType, metadata); err != nil {
		return nil, err
	}
	changed, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	o.Metadata = string(changed)
	if _, err = s.reserve(ctx, tx, o.stored()-before); err != nil {
		return nil, err
	}
	o.Metageneration++
	o.Updated = time.Now().UTC().Format(time.RFC3339Nano)
	if err = requireOne(tx.ExecContext(ctx, "UPDATE gcp_storage_objects SET content_type=?,metadata=?,metageneration=?,updated=? WHERE environment=? AND bucket=? AND name=?", o.ContentType, o.Metadata, o.Metageneration, o.Updated, s.environment, bucket, name)); err != nil {
		return nil, err
	}
	return o.dto(), nil
}

// objectCopy is a request of objects.copy or objects.rewrite.
type objectCopy struct {
	bucket, name  string // of the source
	target        string // the bucket of the destination
	input         objectInput
	selected      *int64
	source, match condition
}

// serveCopy answers objects.copy and objects.rewrite, which differ in the
// response only: an object here is always small enough for one call.
func (s *Store) serveCopy(w http.ResponseWriter, r *http.Request, q url.Values, bucket, object string, segments []string) {
	if r.Method != http.MethodPost {
		writeError(w, &apiError{405, "methodNotAllowed", "Copy and rewrite require POST."})
		return
	}
	c := objectCopy{bucket: bucket, name: object}
	err := queries(q, "sourceGeneration", "ifGenerationMatch", "ifMetagenerationMatch", "ifSourceGenerationMatch", "ifSourceMetagenerationMatch")
	if err == nil {
		if c.target, err = url.PathUnescape(segments[3]); err != nil || !validBucket(c.target) {
			err = invalid("Invalid bucket name.")
		}
	}
	var name string
	if err == nil {
		name, err = objectSegment(segments[5])
	}
	if err == nil {
		c.match, err = conditions(q, "")
	}
	if err == nil {
		c.source, err = conditions(q, "Source")
	}
	if err == nil {
		c.selected, err = generationSelection(q, "sourceGeneration")
	}
	var data []byte
	if err == nil {
		data, err = readBounded(r.Body, 64<<10)
	}
	if err == nil && len(data) > 0 {
		err = decodeJSON(data, &c.input, 1, passedMembers{outputOnly, unset("no-store")})
	}
	// Without a type or metadata of its own the copy keeps those of the source.
	keep := c.input.ContentType == "" && c.input.Metadata == nil
	c.input.Name = name // The path names the destination, not the body.
	// The content is that of the source. A client that has read the destination
	// sends the checksums of what the copy replaces.
	c.input.CRC32C, c.input.MD5 = "", ""
	if err == nil {
		err = c.input.normalize()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	out, err := s.transaction(r.Context(), func(tx *sql.Tx, actor Actor) (any, error) {
		return s.copyObject(r.Context(), tx, actor, c, keep)
	})
	if o, ok := out.(storedObject); ok && err == nil {
		out = o.dto()
		if segments[1] == "rewriteTo" {
			size := strconv.Itoa(len(o.Data))
			out = map[string]any{"kind": "storage#rewriteResponse", "totalBytesRewritten": size, "objectSize": size, "done": true, "resource": o.dto()}
		}
	}
	writeResult(w, q, out, err)
}
func (s *Store) copyObject(ctx context.Context, tx *sql.Tx, actor Actor, c objectCopy, keep bool) (any, error) {
	_, sourceErr := s.loadBucket(ctx, tx, actor, "storage.objects.get", c.bucket, c.name)
	target, err := s.loadBucket(ctx, tx, actor, "storage.objects.create", c.target, c.input.Name)
	// A denial of one bucket comes before the absence of the other.
	var refused *apiError
	if sourceErr != nil && !(errors.As(err, &refused) && refused.status == http.StatusForbidden) {
		return nil, sourceErr
	}
	if err != nil {
		return nil, err
	}
	source, err := s.readObject(ctx, tx, c.bucket, c.name)
	if err != nil {
		return nil, err
	}
	if c.selected != nil && source.Generation != *c.selected {
		return nil, absent()
	}
	if err = c.source.check(&source); err != nil {
		return nil, err
	}
	o, err := newObject(c.target, c.input, source.Data)
	if err != nil {
		return nil, err
	}
	if keep {
		o.ContentType, o.Metadata = source.ContentType, source.Metadata
	}
	old, err := s.replaceable(ctx, tx, actor, target, o.Name, c.match)
	if err != nil {
		return nil, err
	}
	return s.writeObject(ctx, tx, old, o)
}
