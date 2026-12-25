package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strconv"
)

// pieceBytes is how much of a blob is in memory at a time.
const pieceBytes = 1 << 20

// content is a part of a blob.
type content struct{ blob, at, end int64 }

// send reads a blob piece by piece, so that a slow client does not hold the
// state file.
func (h *Handler) send(ctx context.Context, w io.Writer, c *content) error {
	for c.at < c.end {
		var start int64
		var data []byte
		if err := h.db.QueryRowContext(ctx, "SELECT start,data FROM azure_registry_pieces WHERE blob=? AND start<=? ORDER BY start DESC LIMIT 1", c.blob, c.at).Scan(&start, &data); err != nil {
			return err
		}
		if c.at-start >= int64(len(data)) {
			return io.ErrUnexpectedEOF
		}
		data = data[c.at-start:]
		n, err := w.Write(data[:min(int64(len(data)), c.end-c.at)])
		if err != nil {
			return err
		}
		c.at += int64(n)
	}
	return nil
}

// blob finds a blob that the repository shows.
func (q *request) blob(repository int64, digest string) (id, size int64, err error) {
	err = q.tx.QueryRow("SELECT b.id,b.size FROM azure_registry_blobs b JOIN azure_registry_links l ON l.blob=b.id WHERE l.repository=? AND b.registry=? AND b.digest=?", repository, q.registry, digest).Scan(&id, &size)
	return id, size, missing(err, http.StatusNotFound, "BLOB_UNKNOWN", "The blob is not known to the repository.")
}

func (q *request) getBlob() (*response, error) {
	if err := checkDigest(q.reference); err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	if repository.attributes&canRead == 0 {
		return nil, locked("reading from the repository is disabled")
	}
	id, size, err := q.blob(repository.id, q.reference)
	if err != nil {
		return nil, err
	}
	out := answer(http.StatusOK, nil).with("Docker-Content-Digest", q.reference).with("Content-Type", "application/octet-stream").with("Accept-Ranges", "bytes").with("ETag", `"`+q.reference+`"`)
	out.content = &content{id, 0, size}
	// A range that cannot be read, or a list of ranges, is answered with the whole.
	if first, last, open, ok := readSpan(q.Header.Get("Range")); ok {
		if first >= size {
			p := refuse(http.StatusRequestedRangeNotSatisfiable, "SIZE_INVALID", "The range begins after the end of the blob.")
			p.header = map[string]string{"Content-Range": "bytes */" + strconv.FormatInt(size, 10)}
			return nil, p
		}
		if open || last >= size {
			last = size - 1
		}
		out.content.at, out.content.end, out.status = first, last+1, http.StatusPartialContent
		out.with("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, size))
	}
	return out, nil
}

// deleteBlob takes the blob out of the repository. A manifest that refers to it
// stays, unless it is locked.
func (q *request) deleteBlob() (*response, error) {
	if err := checkDigest(q.reference); err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	id, _, err := q.blob(repository.id, q.reference)
	if err != nil {
		return nil, err
	}
	var held int
	if err := q.tx.QueryRow("SELECT count(*) FROM azure_registry_layers l JOIN azure_registry_manifests m ON m.id=l.manifest WHERE l.digest=? AND m.repository=? AND m.attributes&3<>3", q.reference, repository.id).Scan(&held); err != nil {
		return nil, err
	}
	if held > 0 || repository.attributes&canWrite == 0 {
		return nil, locked("the repository, or a manifest that refers to the blob, is locked")
	}
	if err := exec(q.tx, "DELETE FROM azure_registry_links WHERE repository=? AND blob=?", repository.id, id); err != nil {
		return nil, err
	}
	return answer(http.StatusAccepted, nil).with("Docker-Content-Digest", q.reference), q.sweep()
}

// upload is a blob whose content is still coming.
type upload struct {
	id, size int64
	name     string
	hash     hash.Hash
}

func (q *request) uploadPath(name string) string { return "/v2/" + q.name + "/blobs/uploads/" + name }

func (q *request) progress(status int, u *upload) *response {
	return answer(status, nil).with("Location", q.uploadPath(u.name)).with("Docker-Upload-UUID", u.name).with("Range", "0-"+strconv.FormatInt(max(u.size-1, 0), 10))
}

// upload finds the upload in the path of the request.
func (q *request) upload() (*upload, error) {
	u := &upload{name: q.reference, hash: sha256.New()}
	var state []byte
	err := q.tx.QueryRow("SELECT id,size,state FROM azure_registry_blobs WHERE registry=? AND upload=? AND repository=?", q.registry, q.reference, q.name).Scan(&u.id, &u.size, &state)
	if err == nil {
		err = u.hash.(encoding.BinaryUnmarshaler).UnmarshalBinary(state)
	}
	return u, missing(err, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "The upload is not known to the registry. It ends when it is complete, and 24 hours after its last change.")
}

func (u *upload) state() ([]byte, error) { return u.hash.(encoding.BinaryMarshaler).MarshalBinary() }

// pushable refuses a push to a locked repository. The repository need not exist.
func (q *request) pushable() error {
	repository, err := q.repository()
	var p *problem
	if errors.As(err, &p) {
		return nil
	}
	if err == nil && repository.attributes&canWrite == 0 {
		err = locked("the repository is locked against changes")
	}
	return err
}

func (q *request) startUpload() (*response, error) {
	mount, digest := q.query.Get("mount"), q.query.Get("digest")
	for _, text := range []string{mount, digest} {
		if text != "" {
			if err := checkDigest(text); err != nil {
				return nil, err
			}
		}
	}
	if digest == "" && q.ContentLength > 0 {
		return nil, refuse(http.StatusBadRequest, "BLOB_UPLOAD_INVALID", "An upload begins without content, unless the query has the digest of the whole blob.")
	}
	u := &upload{name: newID(), hash: sha256.New()}
	mounted := false
	if err := q.in(func() error {
		var err error
		if mounted, err = q.mount(mount, q.query.Get("from")); err != nil || mounted {
			return err
		}
		if err := q.pushable(); err != nil {
			return err
		}
		if err := exec(q.tx, "DELETE FROM azure_registry_blobs WHERE upload IS NOT NULL AND touched<?", q.now-uploadLife); err != nil {
			return err
		}
		var n int
		if err := q.tx.QueryRow("SELECT count(*) FROM azure_registry_blobs WHERE upload IS NOT NULL").Scan(&n); err != nil {
			return err
		}
		if n >= maxUploads {
			return full("%d open uploads", maxUploads)
		}
		state, err := u.state()
		if err != nil {
			return err
		}
		result, err := q.tx.Exec("INSERT INTO azure_registry_blobs(registry,size,cost,upload,repository,state,touched) VALUES(?,0,?,?,?,?,?)", q.registry, rowBytes, u.name, q.name, state, q.now)
		if err != nil {
			return err
		}
		if u.id, err = result.LastInsertId(); err != nil {
			return err
		}
		return stored(q.tx)
	}); err != nil {
		return nil, err
	}
	if mounted {
		return q.complete(mount), nil
	}
	if digest == "" {
		return q.progress(http.StatusAccepted, u), nil
	}
	q.reference = u.name
	out, err := q.finish(u, digest)
	if err != nil {
		// Nobody knows this upload and could go on with it. The client can be gone.
		q.Request = q.WithContext(context.WithoutCancel(q.Context()))
		err = errors.Join(err, q.in(func() error {
			return exec(q.tx, "DELETE FROM azure_registry_blobs WHERE id=? AND upload=?", u.id, u.name)
		}))
	}
	return out, err
}

// mount shows a blob of another repository in this one. When that is not
// possible, the client uploads the blob.
func (q *request) mount(digest, from string) (bool, error) {
	if digest == "" || from == "" || checkRepository(from) != nil {
		return false, nil
	}
	var id int64
	err := q.tx.QueryRow(`SELECT b.id FROM azure_registry_blobs b JOIN azure_registry_links l ON l.blob=b.id JOIN azure_registry_repositories r ON r.id=l.repository
 WHERE r.registry=? AND r.name=? AND b.digest=? AND r.attributes&?`, q.registry, from, digest, canRead).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	repository, err := q.writable()
	if err != nil {
		return false, err
	}
	return true, exec(q.tx, "INSERT OR IGNORE INTO azure_registry_links VALUES(?,?)", repository.id, id)
}

func (q *request) uploadStatus() (*response, error) {
	u, err := q.upload()
	if err != nil {
		return nil, err
	}
	return q.progress(http.StatusNoContent, u), nil
}

func (q *request) cancelUpload() (*response, error) {
	u, err := q.upload()
	if err != nil {
		return nil, err
	}
	return answer(http.StatusNoContent, nil), exec(q.tx, "DELETE FROM azure_registry_blobs WHERE id=?", u.id)
}

// opened finds the upload of a request with content, and checks where the
// content begins.
func (q *request) opened() (u *upload, err error) {
	if err := q.in(func() error {
		if u, err = q.upload(); err == nil {
			err = q.pushable()
		}
		return err
	}); err != nil {
		return nil, err
	}
	if text := q.Header.Get("Content-Range"); text != "" {
		first, last, open, ok := readSpan(text)
		if !ok || open || last-first+1 != q.ContentLength {
			return nil, refuse(http.StatusBadRequest, "SIZE_INVALID", "Content-Range must be the first and the last byte of the content, whose length is in Content-Length.")
		}
		if first != u.size {
			p := refuse(http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID", "The upload has %d bytes, and the next chunk must begin there.", u.size)
			p.header = q.progress(0, u).header
			return nil, p
		}
	}
	return u, nil
}

func (q *request) uploadChunk() (*response, error) {
	u, err := q.opened()
	if err == nil {
		err = q.receive(u)
	}
	if err != nil {
		return nil, err
	}
	return q.progress(http.StatusAccepted, u), nil
}

func (q *request) completeUpload() (*response, error) {
	digest := q.query.Get("digest")
	if err := checkDigest(digest); err != nil {
		return nil, err
	}
	u, err := q.opened()
	if err != nil {
		return nil, err
	}
	return q.finish(u, digest)
}

func (q *request) complete(digest string) *response {
	return answer(http.StatusCreated, nil).with("Location", "/v2/"+q.name+"/blobs/"+digest).with("Docker-Content-Digest", digest)
}

// receive adds the content of the request to the upload, piece by piece.
func (q *request) receive(u *upload) error {
	buffer := make([]byte, pieceBytes)
	for {
		n, err := 0, error(nil)
		for n < len(buffer) && err == nil {
			var more int
			more, err = q.Body.Read(buffer[n:])
			n += more
		}
		if err != nil && err != io.EOF {
			return refuse(http.StatusBadRequest, "BLOB_UPLOAD_INVALID", "The content of the request ended too early.")
		}
		if n > 0 {
			if err := q.add(u, buffer[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func (q *request) add(u *upload, piece []byte) error {
	size := u.size + int64(len(piece))
	if size > maxBlob {
		return refuse(http.StatusRequestEntityTooLarge, "SIZE_INVALID", "The simulator stores at most %d MiB in a blob.", maxBlob>>20)
	}
	_, _ = u.hash.Write(piece)
	state, err := u.state()
	if err != nil {
		return err
	}
	if err := q.in(func() error {
		result, err := q.tx.Exec("UPDATE azure_registry_blobs SET size=?,cost=cost+?,state=?,touched=? WHERE id=? AND upload=? AND size=?", size, len(piece)+rowBytes, state, q.now, u.id, u.name, u.size)
		if err != nil {
			return err
		}
		if err := one(result, refuse(http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID", "The upload was changed by another request.")); err != nil {
			return err
		}
		if err := exec(q.tx, "INSERT INTO azure_registry_pieces VALUES(?,?,?)", u.id, u.size, piece); err != nil {
			return err
		}
		return stored(q.tx)
	}); err != nil {
		return err
	}
	u.size = size
	return nil
}

// finish adds what the request still brings, checks the digest and makes the
// upload a blob of the repository.
func (q *request) finish(u *upload, digest string) (*response, error) {
	if err := q.receive(u); err != nil {
		return nil, err
	}
	if "sha256:"+hex.EncodeToString(u.hash.Sum(nil)) != digest {
		return nil, refuse(http.StatusBadRequest, "DIGEST_INVALID", "The digest is not that of the uploaded content.")
	}
	return q.complete(digest), q.in(func() error {
		repository, err := q.writable()
		if err != nil {
			return err
		}
		id, query := u.id, "UPDATE azure_registry_blobs SET digest=?3,upload=NULL,repository=NULL,state=NULL WHERE id=?1 AND upload=?2 AND size=?4"
		switch err := q.tx.QueryRow("SELECT id FROM azure_registry_blobs WHERE registry=? AND digest=?", q.registry, digest).Scan(&id); {
		case err == nil: // another repository has the same blob
			query = "DELETE FROM azure_registry_blobs WHERE id=?1 AND upload=?2 AND size=?4 AND ?3<>''"
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		result, err := q.tx.Exec(query, u.id, u.name, digest, u.size)
		if err != nil {
			return err
		}
		if err := one(result, refuse(http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "The upload was completed or canceled by another request.")); err != nil {
			return err
		}
		return exec(q.tx, "INSERT OR IGNORE INTO azure_registry_links VALUES(?,?)", repository.id, id)
	})
}
