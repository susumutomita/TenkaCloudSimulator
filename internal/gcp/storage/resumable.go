package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// An upload session keeps the received part of an object until the client has
// sent all of it. The part is no object: nothing lists or reads it. It takes
// from the same byte budget. After the last part the session keeps the answer,
// so that a client that lost it can ask again.
const (
	uploadTable = `
CREATE TABLE IF NOT EXISTS gcp_storage_uploads(environment TEXT NOT NULL,id TEXT NOT NULL,bucket TEXT NOT NULL,subject TEXT NOT NULL,request TEXT NOT NULL,data BLOB NOT NULL,result TEXT NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(environment,id),FOREIGN KEY(environment,bucket) REFERENCES gcp_storage_buckets(environment,name) ON DELETE CASCADE);`
	maxUploads     = 100
	uploadLifetime = 7 * 24 * time.Hour
	chunkUnit      = 256 << 10
	unknownSize    = -1

	statusResumeIncomplete = 308
	statusUploadCancelled  = 499
)

// uploadRequest is what the request that began a session said of the object.
type uploadRequest struct {
	Input objectInput
	Match condition
	Total int64 // unknownSize if it was not said
}
type uploadSession struct {
	uploadRequest
	id     string
	data   []byte
	result string // the answer to the last part, once it was received
}

// serveUpload answers requests on /upload/storage/v1/b/BUCKET/o.
func (s *Store) serveUpload(w http.ResponseWriter, r *http.Request, q url.Values, bucket string) {
	if q.Has("upload_id") {
		s.serveSession(w, r, q, bucket)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, &apiError{405, "methodNotAllowed", "Uploads require POST. PUT and DELETE need the upload_id of a resumable upload."})
		return
	}
	err := queries(q, "uploadType", "name", "ifGenerationMatch", "ifMetagenerationMatch")
	if err != nil {
		writeError(w, err)
		return
	}
	match, err := conditions(q, "")
	if err != nil {
		writeError(w, err)
		return
	}
	if q.Get("uploadType") == "resumable" {
		s.beginUpload(w, r, q, bucket, match)
		return
	}
	input, data, err := s.upload(r, q)
	if err != nil {
		writeError(w, err)
		return
	}
	out, err := s.putObject(r.Context(), bucket, input, data, match)
	writeResult(w, q, out, err)
}

// beginUpload saves a session and answers with the URL that takes the content.
func (s *Store) beginUpload(w http.ResponseWriter, r *http.Request, q url.Values, bucket string, match condition) {
	request := uploadRequest{Match: match, Total: unknownSize}
	data, err := readBounded(r.Body, 64<<10)
	if err == nil && len(data) > 0 {
		err = strictJSON(data, &request.Input)
	}
	if err == nil {
		if q.Has("name") {
			request.Input.Name = q.Get("name")
		}
		if request.Input.ContentType == "" {
			request.Input.ContentType = r.Header.Get("X-Upload-Content-Type")
		}
		err = request.Input.normalize()
	}
	if size := r.Header.Get("X-Upload-Content-Length"); err == nil && size != "" {
		request.Total, err = strconv.ParseInt(size, 10, 64)
		if err != nil || request.Total < 0 {
			err = invalid("X-Upload-Content-Length must be the size of the content in bytes.")
		} else if request.Total > s.limits.ObjectBytes {
			err = tooLarge()
		}
	}
	if err != nil {
		writeError(w, err)
		return
	}
	id := rand.Text()
	if _, err = s.transaction(r.Context(), func(tx *sql.Tx, actor Actor) (any, error) {
		return nil, s.saveSession(r.Context(), tx, actor, bucket, id, request)
	}); err != nil {
		writeError(w, err)
		return
	}
	link := url.Values{"uploadType": {"resumable"}, "upload_id": {id}}
	for _, name := range []string{"alt", "fields", "prettyPrint", "projection"} {
		if q.Has(name) {
			link.Set(name, q.Get(name))
		}
	}
	// The mount removed the prefix of this provider from r.URL only. The
	// accepted connection determines the scheme, never a forwarded header.
	prefix, scheme := "", "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if sent, err := url.ParseRequestURI(r.RequestURI); err == nil {
		prefix, _, _ = strings.Cut(sent.EscapedPath(), "/upload/storage/v1/")
	}
	w.Header().Set("Location", scheme+"://"+r.Host+prefix+"/upload/storage/v1/b/"+url.PathEscape(bucket)+"/o?"+link.Encode())
	w.Header().Set("X-GUploader-UploadID", id)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}
func (s *Store) saveSession(ctx context.Context, tx *sql.Tx, actor Actor, bucket, id string, request uploadRequest) error {
	b, err := s.loadBucket(ctx, tx, actor, "storage.objects.create", bucket, request.Input.Name)
	if err != nil {
		return err
	}
	if _, err = s.replaceable(ctx, tx, actor, b, request.Input.Name, request.Match); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM gcp_storage_uploads WHERE environment=? AND created<=?", s.environment, oldestUpload()); err != nil {
		return err
	}
	// Finished sessions make room for new ones, the oldest first.
	if _, err = tx.ExecContext(ctx, "DELETE FROM gcp_storage_uploads WHERE environment=? AND id IN (SELECT id FROM gcp_storage_uploads WHERE environment=? AND result<>'' ORDER BY created,id LIMIT max(0,(SELECT count(*) FROM gcp_storage_uploads WHERE environment=?)-?))", s.environment, s.environment, s.environment, maxUploads-1); err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM gcp_storage_uploads WHERE environment=?", s.environment).Scan(&count); err != nil {
		return err
	}
	if count >= maxUploads {
		return &apiError{429, "rateLimitExceeded", fmt.Sprintf("At most %d resumable uploads can be open. Finish or cancel one.", maxUploads)}
	}
	saved, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return requireOne(tx.ExecContext(ctx, "INSERT INTO gcp_storage_uploads(environment,id,bucket,subject,request,data,result,created) VALUES(?,?,?,?,?,X'','',?)", s.environment, id, bucket, actor.Subject, string(saved), time.Now().Unix()))
}

// oldestUpload is the time in seconds up to which sessions have expired.
func oldestUpload() int64 { return time.Now().Add(-uploadLifetime).Unix() }

// contentPart is a request on the URL of a session.
type contentPart struct {
	data        []byte
	first       int64 // of the content, where data begins
	total       int64 // of the content, or unknownSize
	status      bool  // asks how much was received and carries no data
	crc32c, md5 string
	metadata    map[string]string // only the last request can carry it
}

// metadataHeaders reads the X-Goog-Meta-KEY headers. Their keys are "always added
// to the object's metadata using lowercase characters":
// https://docs.cloud.google.com/storage/docs/json_api/v1/parameters#xgoogmeta
func metadataHeaders(h http.Header) map[string]string {
	metadata := map[string]string{}
	for name, values := range h {
		if key, found := strings.CutPrefix(strings.ToLower(name), "x-goog-meta-"); found {
			metadata[key] = strings.Join(values, ",")
		}
	}
	return metadata
}

var contentRangePattern = regexp.MustCompile(`^bytes (?:\*|([0-9]{1,18})-([0-9]{1,18}))/(\*|[0-9]{1,18})$`)

func (s *Store) readPart(r *http.Request) (contentPart, error) {
	p := contentPart{total: unknownSize, metadata: metadataHeaders(r.Header)}
	var err error
	if p.data, err = readBounded(r.Body, s.limits.ObjectBytes); err != nil {
		return p, err
	}
	for _, value := range strings.Split(strings.Join(r.Header.Values("X-Goog-Hash"), ","), ",") {
		switch kind, sum, _ := strings.Cut(strings.TrimSpace(value), "="); kind {
		case "":
		case "crc32c":
			p.crc32c = sum
		case "md5":
			p.md5 = sum
		default:
			return p, invalid("X-Goog-Hash must hold crc32c or md5 checksums.")
		}
	}
	value := r.Header.Get("Content-Range")
	if value == "" { // All of the content in one request.
		p.total = int64(len(p.data))
		return p, nil
	}
	parts := contentRangePattern.FindStringSubmatch(value)
	if parts == nil {
		return p, invalid("Content-Range must have the form bytes FIRST-LAST/TOTAL or bytes */TOTAL, where TOTAL can be *.")
	}
	if parts[3] != "*" {
		p.total, _ = strconv.ParseInt(parts[3], 10, 64)
	}
	if p.status = parts[1] == ""; p.status {
		if len(p.data) != 0 {
			return p, invalid("A request with Content-Range bytes */TOTAL carries no content.")
		}
		return p, nil
	}
	p.first, _ = strconv.ParseInt(parts[1], 10, 64)
	last, _ := strconv.ParseInt(parts[2], 10, 64)
	if last-p.first+1 != int64(len(p.data)) || p.total != unknownSize && last >= p.total {
		return p, invalid("Content-Range does not match the length of the content.")
	}
	return p, nil
}

// serveSession takes a part of the content, answers how much was received or
// cancels the upload.
func (s *Store) serveSession(w http.ResponseWriter, r *http.Request, q url.Values, bucket string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeError(w, &apiError{405, "methodNotAllowed", "A resumable upload supports PUT and DELETE."})
		return
	}
	err := queries(q, "uploadType", "upload_id")
	if err == nil && q.Get("uploadType") != "resumable" {
		err = invalid("upload_id belongs to uploadType=resumable.")
	}
	var part contentPart
	if err == nil && r.Method != http.MethodDelete {
		part, err = s.readPart(r)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	received := 0
	out, err := s.transaction(r.Context(), func(tx *sql.Tx, actor Actor) (any, error) {
		session, b, err := s.loadSession(r.Context(), tx, actor, bucket, q.Get("upload_id"))
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodDelete {
			if session.result != "" {
				return nil, invalid("The upload is complete. Delete the object instead.")
			}
			return nil, requireOne(tx.ExecContext(r.Context(), "DELETE FROM gcp_storage_uploads WHERE environment=? AND id=?", s.environment, session.id))
		}
		out, err := s.receive(r.Context(), tx, actor, b, session, part)
		received = len(session.data)
		return out, err
	})
	switch {
	case err != nil || out != nil:
		writeResult(w, q, out, err)
	case r.Method == http.MethodDelete:
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(statusUploadCancelled)
	default:
		if received > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(statusResumeIncomplete)
	}
}

// loadSession finds a session of the actor. A session of another identity or
// bucket and an expired one read as not found.
func (s *Store) loadSession(ctx context.Context, tx *sql.Tx, actor Actor, bucketName, id string) (*uploadSession, bucket, error) {
	session := &uploadSession{id: id}
	var request string
	found := tx.QueryRowContext(ctx, "SELECT request,data,result FROM gcp_storage_uploads WHERE environment=? AND id=? AND bucket=? AND subject=? AND created>?", s.environment, id, bucketName, actor.Subject, oldestUpload()).Scan(&request, &session.data, &session.result)
	if found != nil && !errors.Is(found, sql.ErrNoRows) {
		return nil, bucket{}, found
	}
	if found == nil {
		if err := json.Unmarshal([]byte(request), &session.uploadRequest); err != nil {
			return nil, bucket{}, err
		}
	}
	b, err := s.loadBucket(ctx, tx, actor, "storage.objects.create", bucketName, session.Input.Name)
	if err == nil && found != nil {
		err = &apiError{404, "notFound", "The resumable upload was not found. It may be cancelled or older than a week. Begin a new one."}
	}
	return session, b, err
}

// receive adds a part to a session. It returns the object after the last part
// and nil before it.
func (s *Store) receive(ctx context.Context, tx *sql.Tx, actor Actor, b bucket, session *uploadSession, p contentPart) (any, error) {
	if session.result != "" {
		var saved map[string]any
		err := json.Unmarshal([]byte(session.result), &saved)
		metadata, _ := saved["metadata"].(map[string]any)
		for key, value := range p.metadata {
			if err == nil && metadata[key] != value {
				err = invalid("The upload is complete. Patch the object to change its metadata.")
			}
		}
		return saved, err
	}
	if p.total != unknownSize && session.Total != unknownSize && p.total != session.Total {
		return nil, invalid("The size of the content differs from the size that this upload began with.")
	}
	if p.total > s.limits.ObjectBytes {
		return nil, tooLarge()
	}
	had, end := int64(len(session.data)), p.first+int64(len(p.data))
	last := !p.status && p.total == end || p.status && p.total == had
	switch {
	case !last && len(p.metadata) > 0:
		return nil, invalid("X-Goog-Meta headers belong to the last request of a resumable upload.")
	case p.status:
	case p.first > had:
		return nil, invalid(fmt.Sprintf("The upload has received %d bytes. Continue from there.", had))
	case !last && len(p.data)%chunkUnit != 0:
		return nil, invalid("Every part but the last must be a multiple of 262144 bytes (256 KiB).")
	case end > s.limits.ObjectBytes:
		return nil, tooLarge()
	case p.total != unknownSize && had > p.total:
		return nil, invalid("The upload has received more bytes than the size of the content.")
	case end > had: // The bytes received before are kept as they are.
		session.data = append(session.data, p.data[had-p.first:]...)
	}
	if !last {
		if int64(len(session.data)) == had {
			return nil, nil
		}
		if _, err := s.reserve(ctx, tx, int64(len(session.data))-had); err != nil {
			return nil, err
		}
		return nil, requireOne(tx.ExecContext(ctx, "UPDATE gcp_storage_uploads SET data=? WHERE environment=? AND id=?", session.data, s.environment, session.id))
	}
	// The headers of the last request add to the metadata of the first one.
	if session.Input.Metadata == nil {
		session.Input.Metadata = map[string]string{}
	}
	maps.Copy(session.Input.Metadata, p.metadata)
	if err := validateMetadata(session.Input.Metadata); err != nil {
		return nil, err
	}
	o, err := newObject(b.Name, session.Input, session.data)
	if err != nil {
		return nil, err
	}
	if p.crc32c != "" && p.crc32c != o.CRC32C || p.md5 != "" && p.md5 != o.MD5 {
		return nil, invalid("The content does not match the supplied checksum.")
	}
	old, err := s.replaceable(ctx, tx, actor, b, o.Name, session.Match)
	if err != nil {
		return nil, err
	}
	// The received bytes move to the object.
	if err = requireOne(tx.ExecContext(ctx, "UPDATE gcp_storage_uploads SET data=X'' WHERE environment=? AND id=?", s.environment, session.id)); err != nil {
		return nil, err
	}
	if o, err = s.writeObject(ctx, tx, old, o); err != nil {
		return nil, err
	}
	result, err := json.Marshal(o.dto())
	if err != nil {
		return nil, err
	}
	return o.dto(), requireOne(tx.ExecContext(ctx, "UPDATE gcp_storage_uploads SET result=? WHERE environment=? AND id=?", string(result), s.environment, session.id))
}
