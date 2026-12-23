package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// objectPatch is a JSON merge patch of the members that can be changed.
type objectPatch struct {
	ContentType json.RawMessage `json:"contentType"`
	Metadata    json.RawMessage `json:"metadata"`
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
		err = decodeJSON(data, &patch, true)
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
		err = strictJSON(data, &c.input)
	}
	// Without a type or metadata of its own the copy keeps those of the source.
	keep := c.input.ContentType == "" && c.input.Metadata == nil
	c.input.Name = name // The path names the destination, not the body.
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
