package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The registry of Amazon ECR: the part of the OCI Distribution API that docker
// push and docker pull use. https://github.com/opencontainers/distribution-spec
//
// Each request is one ECR action of the role that asked for the password:
// https://docs.aws.amazon.com/AmazonECR/latest/userguide/image-push-iam.html

const (
	ecrDockerImage = "application/vnd.docker.distribution.manifest.v2+json"
	ecrDockerList  = "application/vnd.docker.distribution.manifest.list.v2+json"
	ecrOCIImage    = "application/vnd.oci.image.manifest.v1+json"
	ecrOCIIndex    = "application/vnd.oci.image.index.v1+json"

	registryIdle = time.Minute // for the next part of a body
)

var (
	ecrDigestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	ecrTagForm    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	registryHost  = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]{1,32})\.amazonaws\.com$`)
	registryPath  = regexp.MustCompile(`^/v2/([a-z0-9]+(?:[._/-]+[a-z0-9]+)*)/(blobs/uploads|blobs|manifests)/([^/]*)$`)
)

// RegistryRegion reads the Region from the host name of a registry.
func RegistryRegion(host string) (string, bool) {
	name, _, _ := strings.Cut(strings.ToLower(host), ":")
	parts := registryHost.FindStringSubmatch(name)
	if parts == nil {
		return "", false
	}
	return parts[2], true
}

// registryFault is a refusal in the form of the OCI Distribution API.
type registryFault struct {
	status        int
	code, message string
}

func (f *registryFault) Error() string { return f.message }

func registryRefuse(status int, code, format string, args ...any) error {
	return &registryFault{status, code, fmt.Sprintf(format, args...)}
}

// RefuseRegistry asks a client for the password of the registry.
func RefuseRegistry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", `Basic realm="https://`+strings.ToLower(r.Host)+`/",service="ecr.amazonaws.com"`)
	writeRegistryFault(w, &registryFault{http.StatusUnauthorized, "UNAUTHORIZED", "Not Authorized"})
}

func writeRegistryFault(w http.ResponseWriter, f *registryFault) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(f.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]string{"code": f.code, "message": f.message}}})
}

// registryCall is one request about one repository.
type registryCall struct {
	*request
	r         *http.Request
	name      string
	reference string // what follows blobs/, uploads/ or manifests/
}

// ServeRegistry answers a request whose password was verified.
func (e *Engine) ServeRegistry(w http.ResponseWriter, r *http.Request, region string) {
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	err := e.registry(w, r, region)
	if err == nil {
		return
	}
	var refused *registryFault
	var f *fault
	switch {
	case errors.As(err, &refused):
	case errors.As(err, &f) && f.kind == "denied":
		refused = &registryFault{http.StatusForbidden, "DENIED", f.message}
	case errors.As(err, &f) && f.kind == "notfound":
		refused = &registryFault{http.StatusNotFound, "NAME_UNKNOWN", f.message}
	case errors.As(err, &f) && f.kind == "limit":
		refused = &registryFault{http.StatusForbidden, "DENIED", f.message}
	default:
		slog.Error("The image registry failed", "method", r.Method, "error", err)
		refused = &registryFault{http.StatusInternalServerError, "UNKNOWN", "The simulator could not read or store its state."}
	}
	writeRegistryFault(w, refused)
}

func (e *Engine) registry(w http.ResponseWriter, r *http.Request, region string) error {
	if r.URL.Path == "/v2/" || r.URL.Path == "/v2" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return registryRefuse(http.StatusMethodNotAllowed, "UNSUPPORTED", "The operation is unsupported.")
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	parts := registryPath.FindStringSubmatch(r.URL.Path)
	if parts == nil {
		return registryRefuse(http.StatusNotFound, "UNSUPPORTED", "The simulator's registry has blobs and manifests only.")
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	call := &registryCall{request: &request{e: e, region: region, principal: principal, ctx: r.Context(), w: w}, r: r, name: parts[1], reference: parts[3]}
	switch r.Method + " " + parts[2] {
	case "HEAD blobs":
		return call.layer("BatchCheckLayerAvailability")
	case "GET blobs":
		return call.layer("GetDownloadUrlForLayer")
	case "POST blobs/uploads":
		if call.reference == "" {
			return call.startUpload()
		}
	case "GET blobs/uploads":
		return call.uploadStatus()
	case "PATCH blobs/uploads":
		return call.upload(false)
	case "PUT blobs/uploads":
		return call.upload(true)
	case "DELETE blobs/uploads":
		return call.cancelUpload()
	case "HEAD manifests", "GET manifests":
		return call.manifest()
	case "PUT manifests":
		return call.putManifest()
	}
	return registryRefuse(http.StatusMethodNotAllowed, "UNSUPPORTED", "The operation is unsupported.")
}

func (c *registryCall) unknownBlob() error {
	return registryRefuse(http.StatusNotFound, "BLOB_UNKNOWN", "The layer %s does not exist in the repository with name '%s'.", c.reference, c.name)
}

func (c *registryCall) unknownUpload() error {
	return registryRefuse(http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "The upload of the layer does not exist or has ended.")
}

// layer sends a stored blob, or a part of it for a client that resumes.
func (c *registryCall) layer(action string) error {
	if !ecrDigestForm.MatchString(c.reference) {
		return registryRefuse(http.StatusBadRequest, "DIGEST_INVALID", "The digest must have the form sha256:<64 hexadecimal digits>.")
	}
	reader := &blobReader{ctx: c.ctx, db: c.e.store.db, progress: c.progress()}
	if err := c.ecrAllow(action, c.name); err != nil {
		return err
	}
	if err := c.readTogether(func(tx *sql.Tx) error {
		repository, err := c.ecrRow(tx, c.name)
		if err != nil {
			return err
		}
		reader.blob, reader.size, err = ecrBlob(tx, repository.ARN, c.reference)
		return err
	}); errors.Is(err, sql.ErrNoRows) {
		return c.unknownBlob()
	} else if err != nil {
		return err
	}
	c.w.Header().Set("Docker-Content-Digest", c.reference)
	c.w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(c.w, c.r, "", time.Time{}, reader)
	if reader.err != nil {
		slog.Error("An image layer could not be read", "digest", c.reference, "error", reader.err)
	}
	return nil
}

func ecrBlob(tx querier, repository, digest string) (id, size int64, err error) {
	err = tx.QueryRow("SELECT b.id, b.size FROM aws_ecr_blobs b JOIN aws_ecr_layers l ON l.blob=b.id WHERE l.repository=? AND b.digest=?", repository, digest).Scan(&id, &size)
	return id, size, err
}

// progress extends the deadline of the connection with every part of a body, so
// that a slow machine can send and fetch a large layer.
func (c *registryCall) progress() func() {
	control := http.NewResponseController(c.w)
	return func() {
		deadline := time.Now().Add(registryIdle)
		_, _ = control.SetReadDeadline(deadline), control.SetWriteDeadline(deadline)
	}
}

// blobReader reads the parts of a blob one by one. It holds no transaction, so
// other requests go on between two parts.
type blobReader struct {
	ctx      context.Context
	db       *sql.DB
	blob     int64
	size, at int64
	part     []byte
	progress func()
	err      error
}

func (b *blobReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += b.at
	case io.SeekEnd:
		offset += b.size
	}
	if offset < 0 {
		return b.at, errors.New("negative position")
	}
	b.at, b.part = offset, nil
	return offset, nil
}

func (b *blobReader) Read(p []byte) (int, error) {
	if b.at >= b.size {
		return 0, io.EOF
	}
	if len(b.part) == 0 {
		b.progress()
		var start int64
		if b.err = b.db.QueryRowContext(b.ctx, "SELECT start, data FROM aws_ecr_parts WHERE blob=? AND start<=? ORDER BY start DESC LIMIT 1", b.blob, b.at).Scan(&start, &b.part); b.err != nil {
			return 0, b.err
		}
		if b.at-start >= int64(len(b.part)) {
			b.err = errors.New("a part of the layer is missing")
			return 0, b.err
		}
		b.part = b.part[b.at-start:]
	}
	n := copy(p, b.part)
	b.part, b.at = b.part[n:], b.at+int64(n)
	return n, nil
}

// startUpload opens an upload. A request to take a blob from another repository
// gets an upload too, as the specification allows.
func (c *registryCall) startUpload() error {
	if c.r.URL.Query().Has("digest") {
		return registryRefuse(http.StatusBadRequest, "UNSUPPORTED", "The simulator takes a layer in an upload of its own: POST, then PATCH and PUT.")
	}
	if err := c.ecrAllow("InitiateLayerUpload", c.name); err != nil {
		return err
	}
	tx, err := c.beginMutation()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := c.ecrRow(tx, c.name)
	if err != nil {
		return err
	}
	now := c.e.cfg.Now()
	if _, err = tx.Exec("DELETE FROM aws_ecr_blobs WHERE upload IS NOT NULL AND started<?", now.Add(-ecrUploadLife).UnixMilli()); err != nil {
		return err
	}
	var open int
	if err = tx.QueryRow("SELECT count(*) FROM aws_ecr_blobs WHERE upload IS NOT NULL").Scan(&open); err != nil {
		return err
	}
	if open >= ecrUploads {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator holds at most %d uploads that have not ended.", ecrUploads)}
	}
	c.reference = newID("uuid", "")
	if _, err = tx.Exec("INSERT INTO aws_ecr_blobs(size, upload, repository, started) VALUES(0, ?, ?, ?)", c.reference, repository.ARN, now.UnixMilli()); err != nil {
		return err
	}
	if err = c.commitMutation(tx); err != nil {
		return err
	}
	c.answerUpload(http.StatusAccepted, 0)
	return nil
}

func (c *registryCall) answerUpload(status int, size int64) {
	c.w.Header().Set("Location", "/v2/"+c.name+"/blobs/uploads/"+c.reference)
	c.w.Header().Set("Docker-Upload-UUID", c.reference)
	c.w.Header().Set("Range", "0-"+strconv.FormatInt(max(size-1, 0), 10))
	c.w.Header().Set("Content-Length", "0")
	c.w.WriteHeader(status)
}

// openUpload reads the upload that the path names.
func (c *registryCall) openUpload(tx querier) (repository row, blob, size int64, err error) {
	if repository, err = c.ecrRow(tx, c.name); err != nil {
		return repository, 0, 0, err
	}
	err = tx.QueryRow("SELECT id, size FROM aws_ecr_blobs WHERE upload=? AND repository=?", c.reference, repository.ARN).Scan(&blob, &size)
	if errors.Is(err, sql.ErrNoRows) {
		err = c.unknownUpload()
	}
	return repository, blob, size, err
}

func (c *registryCall) uploadStatus() error {
	var size int64
	if err := c.ecrAllow("UploadLayerPart", c.name); err != nil {
		return err
	}
	if err := c.readTogether(func(tx *sql.Tx) (err error) {
		_, _, size, err = c.openUpload(tx)
		return err
	}); err != nil {
		return err
	}
	c.answerUpload(http.StatusNoContent, size)
	return nil
}

func (c *registryCall) cancelUpload() error {
	if err := c.ecrAllow("UploadLayerPart", c.name); err != nil {
		return err
	}
	tx, err := c.beginMutation()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, blob, _, err := c.openUpload(tx)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM aws_ecr_blobs WHERE id=?", blob); err != nil {
		return err
	}
	if err = c.commitMutation(tx); err == nil {
		c.w.WriteHeader(http.StatusNoContent)
	}
	return err
}

// upload appends the body to an upload. The last request names the digest, which
// the stored bytes must have.
func (c *registryCall) upload(last bool) error {
	action := "UploadLayerPart"
	digest := c.r.URL.Query().Get("digest")
	if last {
		action = "CompleteLayerUpload"
		if !ecrDigestForm.MatchString(digest) {
			return registryRefuse(http.StatusBadRequest, "DIGEST_INVALID", "The digest must have the form sha256:<64 hexadecimal digits>.")
		}
	}
	var blob, size int64
	if err := c.ecrAllow(action, c.name); err != nil {
		return err
	}
	if err := c.readTogether(func(tx *sql.Tx) (err error) {
		_, blob, size, err = c.openUpload(tx)
		return err
	}); err != nil {
		return err
	}
	if ranges := c.r.Header.Values("Content-Range"); len(ranges) > 0 {
		start, end, _ := strings.Cut(strings.TrimPrefix(ranges[0], "bytes "), "-")
		first, errStart := strconv.ParseUint(start, 10, 63)
		last, errEnd := strconv.ParseUint(end, 10, 63)
		if len(ranges) != 1 || errStart != nil || errEnd != nil || int64(first) != size ||
			last < first || c.r.ContentLength <= 0 || last-first != uint64(c.r.ContentLength-1) {
			c.answerUpload(http.StatusRequestedRangeNotSatisfiable, size)
			return nil
		}
	}
	size, err := c.appendParts(blob, size)
	if err != nil {
		return err
	}
	if !last {
		c.answerUpload(http.StatusAccepted, size)
		return nil
	}
	return c.finishUpload(blob, size, digest)
}

func (c *registryCall) appendParts(blob, size int64) (int64, error) {
	progress := c.progress()
	for {
		progress()
		// A part of the exact size of the last bytes: SQLite keeps what it is given.
		part, err := io.ReadAll(io.LimitReader(c.r.Body, ecrPart))
		if err != nil {
			return size, registryRefuse(http.StatusBadRequest, "BLOB_UPLOAD_INVALID", "The layer did not arrive completely.")
		}
		if len(part) == 0 {
			return size, nil
		}
		if err = c.appendPart(blob, size, part); err != nil {
			return size, err
		}
		size += int64(len(part))
	}
}

func (c *registryCall) appendPart(blob, size int64, part []byte) error {
	tx, err := c.beginMutation()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = ecrRoom(tx, int64(len(part))); err != nil {
		return err
	}
	changed, err := tx.Exec("UPDATE aws_ecr_blobs SET size=size+? WHERE id=? AND size=? AND upload IS NOT NULL", len(part), blob, size)
	if err != nil {
		return err
	}
	if n, err := changed.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, c.unknownUpload()) // Another request ended or continued it.
	}
	if _, err = tx.Exec("INSERT INTO aws_ecr_parts VALUES(?, ?, ?)", blob, size, part); err != nil {
		return err
	}
	return c.commitMutation(tx)
}

func (c *registryCall) finishUpload(blob, size int64, digest string) error {
	sum := sha256.New()
	reader := &blobReader{ctx: c.ctx, db: c.e.store.db, blob: blob, size: size, progress: c.progress()}
	if _, err := io.Copy(sum, reader); err != nil {
		return err
	}
	tx, err := c.beginMutation()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	repository, current, stored, err := c.openUpload(tx)
	if err != nil {
		return err
	}
	if current != blob || stored != size {
		return c.unknownUpload()
	}
	matches := "sha256:"+hex.EncodeToString(sum.Sum(nil)) == digest
	var same int64
	err = tx.QueryRow("SELECT id FROM aws_ecr_blobs WHERE digest=?", digest).Scan(&same)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !matches || err == nil { // Wrong bytes, or bytes that are stored already.
		if _, err = tx.Exec("DELETE FROM aws_ecr_blobs WHERE id=?", blob); err != nil {
			return err
		}
		blob = same
	} else if _, err = tx.Exec("UPDATE aws_ecr_blobs SET digest=?, upload=NULL, repository=NULL, started=NULL WHERE id=?", digest, blob); err != nil {
		return err
	}
	if matches {
		if _, err = tx.Exec("INSERT OR IGNORE INTO aws_ecr_layers VALUES(?, ?)", repository.ARN, blob); err != nil {
			return err
		}
	}
	if err = c.commitMutation(tx); err != nil {
		return err
	}
	if !matches {
		return registryRefuse(http.StatusBadRequest, "DIGEST_INVALID", "The layer does not have the digest %s.", digest)
	}
	c.w.Header().Set("Location", "/v2/"+c.name+"/blobs/"+digest)
	c.w.Header().Set("Docker-Content-Digest", digest)
	c.w.Header().Set("Content-Length", "0")
	c.w.WriteHeader(http.StatusCreated)
	return nil
}

// manifest sends the manifest of an image as it was stored.
func (c *registryCall) manifest() error {
	digest, tag := c.reference, ""
	if !ecrDigestForm.MatchString(digest) {
		digest, tag = "", c.reference
	}
	var image ecrImage
	if err := c.ecrAllow("BatchGetImage", c.name); err != nil {
		return err
	}
	if err := c.readTogether(func(tx *sql.Tx) error {
		repository, err := c.ecrRow(tx, c.name)
		if err != nil {
			return err
		}
		image, _, err = ecrFind(tx, repository.ARN, digest, tag)
		return err
	}); errors.Is(err, sql.ErrNoRows) {
		return registryRefuse(http.StatusNotFound, "MANIFEST_UNKNOWN", "Requested image not found")
	} else if err != nil {
		return err
	}
	c.w.Header().Set("Content-Type", image.media)
	c.w.Header().Set("Docker-Content-Digest", image.digest)
	c.w.Header().Set("Content-Length", strconv.Itoa(len(image.manifest)))
	c.w.WriteHeader(http.StatusOK)
	if c.r.Method == http.MethodGet {
		_, _ = c.w.Write(image.manifest)
	}
	return nil
}

func registryManifest(contentType string, body []byte) (m ecrManifest, media string, err error) {
	media, _, _ = mime.ParseMediaType(contentType)
	bad := registryRefuse(http.StatusBadRequest, "MANIFEST_INVALID", "The simulator takes image manifests and indexes of Docker (schema 2) and OCI, with sha256 digests.")
	if json.Unmarshal(body, &m) != nil || m.SchemaVersion != 2 || m.MediaType != "" && m.MediaType != media {
		return m, media, bad
	}
	switch media {
	case ecrDockerImage, ecrOCIImage:
		if m.Config == nil || len(m.Manifests) > 0 {
			return m, media, bad
		}
	case ecrDockerList, ecrOCIIndex:
		if m.Config != nil || len(m.Layers) > 0 {
			return m, media, bad
		}
	default:
		return m, media, bad
	}
	for _, blob := range m.blobs() {
		if !ecrDigestForm.MatchString(blob.Digest) {
			return m, media, bad
		}
	}
	return m, media, nil
}

// putManifest stores an image whose layers have arrived, and moves the tag to it.
func (c *registryCall) putManifest() error {
	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, ecrManifestBytes))
	if err != nil {
		return registryRefuse(http.StatusBadRequest, "SIZE_INVALID", "The manifest did not arrive, or has more than %d bytes.", ecrManifestBytes)
	}
	digest, tag := ecrDigest(body), ""
	if ecrTagForm.MatchString(c.reference) {
		tag = c.reference
	} else if c.reference != digest {
		return registryRefuse(http.StatusBadRequest, "DIGEST_INVALID", "The manifest does not have the digest %s.", c.reference)
	}
	manifest, media, err := registryManifest(c.r.Header.Get("Content-Type"), body)
	if err != nil {
		return err
	}
	if err := c.ecrAllow("PutImage", c.name); err != nil {
		return err
	}
	tx, err := c.beginMutation()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := c.ecrRow(tx, c.name)
	if err != nil {
		return err
	}
	if err = c.storeImage(tx, repository, manifest, ecrImage{digest: digest, media: media, manifest: body}, tag); err != nil {
		return err
	}
	if err = c.commitMutation(tx); err != nil {
		return err
	}
	c.w.Header().Set("Location", "/v2/"+c.name+"/manifests/"+digest)
	c.w.Header().Set("Docker-Content-Digest", digest)
	c.w.Header().Set("Content-Length", "0")
	c.w.WriteHeader(http.StatusCreated)
	return nil
}

func (c *registryCall) storeImage(tx *sql.Tx, repository row, manifest ecrManifest, image ecrImage, tag string) error {
	known, _, err := ecrFind(tx, repository.ARN, image.digest, "")
	if errors.Is(err, sql.ErrNoRows) {
		known.id, err = c.insertImage(tx, repository, manifest, image)
	}
	if err != nil || tag == "" {
		return err
	}
	var tagged string
	err = tx.QueryRow("SELECT digest FROM aws_ecr_tags WHERE repository=? AND tag=?", repository.ARN, tag).Scan(&tagged)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && tagged != image.digest && ecrTagFixed(repository.Document, tag) {
		return registryRefuse(http.StatusBadRequest, "TAG_INVALID", "The image tag '%s' already exists in the '%s' repository and cannot be overwritten because the tag is immutable.", tag, c.name)
	}
	_, err = tx.Exec("INSERT INTO aws_ecr_tags VALUES(?, ?, ?) ON CONFLICT(repository, tag) DO UPDATE SET digest=excluded.digest", repository.ARN, tag, image.digest)
	return err
}

func (c *registryCall) insertImage(tx *sql.Tx, repository row, manifest ecrManifest, image ecrImage) (int64, error) {
	var images int
	if err := tx.QueryRow("SELECT count(*) FROM aws_ecr_images WHERE repository=?", repository.ARN).Scan(&images); err != nil {
		return 0, err
	}
	if images >= ecrImages {
		return 0, &fault{kind: "limit", message: fmt.Sprintf("The simulator stores at most %d images in a repository.", ecrImages)}
	}
	var blobs []int64
	sizes := map[string]int64{}
	for _, descriptor := range manifest.blobs() {
		digest := descriptor.Digest
		if size, seen := sizes[digest]; seen {
			if size != descriptor.Size {
				return 0, registryRefuse(http.StatusBadRequest, "MANIFEST_INVALID", "Conflicting sizes for %s.", digest)
			}
			continue
		}
		blob, size, err := ecrBlob(tx, repository.ARN, digest)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, registryRefuse(http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "Layers with digests '[%s]' required for pushing image into repository with name '%s' in the registry with id '%s' do not exist", digest, c.name, c.e.cfg.Account)
		}
		if err != nil {
			return 0, err
		}
		if descriptor.Size != size {
			return 0, registryRefuse(http.StatusBadRequest, "MANIFEST_INVALID", "The size of %s does not match the stored content.", digest)
		}
		sizes[digest] = size
		blobs = append(blobs, blob)
	}
	for _, child := range manifest.Manifests {
		if stored, _, err := ecrFind(tx, repository.ARN, child.Digest, ""); errors.Is(err, sql.ErrNoRows) {
			return 0, registryRefuse(http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "Images with digests '[%s]' required for pushing image into repository with name '%s' in the registry with id '%s' do not exist", child.Digest, c.name, c.e.cfg.Account)
		} else if err != nil {
			return 0, err
		} else if int64(len(stored.manifest)) != child.Size {
			return 0, registryRefuse(http.StatusBadRequest, "MANIFEST_INVALID", "The size of %s does not match the stored manifest.", child.Digest)
		}
	}
	if manifest.Config != nil {
		image.artifact = manifest.Config.MediaType
	}
	added, err := tx.Exec("INSERT INTO aws_ecr_manifests VALUES(?, ?) ON CONFLICT(digest) DO NOTHING", image.digest, image.manifest)
	if err != nil {
		return 0, err
	}
	if n, err := added.RowsAffected(); err != nil {
		return 0, err
	} else if n != 0 {
		if err = ecrRoom(tx, 0); err != nil {
			return 0, err
		}
	}
	stored, err := tx.Exec("INSERT INTO aws_ecr_images(repository, digest, media, artifact, pushed) VALUES(?, ?, ?, ?, ?)",
		repository.ARN, image.digest, image.media, image.artifact, c.e.cfg.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	id, err := stored.LastInsertId()
	for _, blob := range blobs {
		if err == nil {
			_, err = tx.Exec("INSERT INTO aws_ecr_image_layers VALUES(?, ?, ?)", id, repository.ARN, blob)
		}
	}
	return id, err
}
