package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// The images of Amazon ECR. A layer is stored once for the whole simulator, in
// parts, and each repository that has it links to it. A client sends layers and
// manifests through the registry in ecr_registry.go; the operations here list,
// hand out and delete what arrived.

const (
	ecrModel         = "ecr"
	ecrPart          = 1 << 20
	ecrStoredBytes   = 4 << 30
	ecrMemoryBytes   = 512 << 20 // without a state file
	ecrManifestBytes = 4 << 20
	ecrImages        = 1000 // per repository
	ecrUploads       = 100  // that have not ended
	ecrUploadLife    = 24 * time.Hour
)

// The rows of a repository go with it. A blob without a repository goes too: the
// trigger removes it with its last link.
const ecrSchema = `CREATE TABLE IF NOT EXISTS aws_ecr_blobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT, digest TEXT UNIQUE, size INTEGER NOT NULL CHECK(size >= 0),
 upload TEXT UNIQUE, repository TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, started INTEGER,
 CHECK((digest IS NULL) = (upload IS NOT NULL)), CHECK((upload IS NULL) = (repository IS NULL)));
CREATE TABLE IF NOT EXISTS aws_ecr_parts(
 blob INTEGER NOT NULL REFERENCES aws_ecr_blobs(id) ON DELETE CASCADE, start INTEGER NOT NULL, data BLOB NOT NULL,
 PRIMARY KEY(blob, start)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS aws_ecr_layers(
 repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 blob INTEGER NOT NULL REFERENCES aws_ecr_blobs(id), PRIMARY KEY(repository, blob)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_ecr_layers_blob ON aws_ecr_layers(blob);
CREATE TRIGGER IF NOT EXISTS aws_ecr_last_link AFTER DELETE ON aws_ecr_layers
 WHEN NOT EXISTS(SELECT 1 FROM aws_ecr_layers WHERE blob=OLD.blob)
 BEGIN DELETE FROM aws_ecr_blobs WHERE id=OLD.blob; END;
CREATE TABLE IF NOT EXISTS aws_ecr_manifests(
 digest TEXT PRIMARY KEY, manifest BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS aws_ecr_images(
 id INTEGER PRIMARY KEY AUTOINCREMENT, repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 digest TEXT NOT NULL REFERENCES aws_ecr_manifests(digest), media TEXT NOT NULL, artifact TEXT NOT NULL, pushed INTEGER NOT NULL,
 UNIQUE(repository, digest));
CREATE INDEX IF NOT EXISTS aws_ecr_images_digest ON aws_ecr_images(digest);
CREATE TRIGGER IF NOT EXISTS aws_ecr_last_image AFTER DELETE ON aws_ecr_images
 WHEN NOT EXISTS(SELECT 1 FROM aws_ecr_images WHERE digest=OLD.digest)
 BEGIN DELETE FROM aws_ecr_manifests WHERE digest=OLD.digest; END;
CREATE TABLE IF NOT EXISTS aws_ecr_image_layers(
 image INTEGER NOT NULL REFERENCES aws_ecr_images(id) ON DELETE CASCADE,
 repository TEXT NOT NULL, blob INTEGER NOT NULL, PRIMARY KEY(image, blob),
 FOREIGN KEY(repository, blob) REFERENCES aws_ecr_layers(repository, blob)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_ecr_image_layers_blob ON aws_ecr_image_layers(repository, blob);
CREATE TABLE IF NOT EXISTS aws_ecr_tags(
 repository TEXT NOT NULL, tag TEXT NOT NULL, digest TEXT NOT NULL, PRIMARY KEY(repository, tag),
 FOREIGN KEY(repository, digest) REFERENCES aws_ecr_images(repository, digest) ON DELETE CASCADE) WITHOUT ROWID;`

// InitECRStorage makes the same image tables available to the stack store and the registry.
func InitECRStorage(db *sql.DB) error {
	_, err := db.Exec(ecrSchema)
	return err
}

// ecrRoom refuses size more bytes when the images of the simulator are full.
func ecrRoom(tx *sql.Tx, size int64) error {
	var file string
	var stored int64
	if err := tx.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT (SELECT COALESCE(SUM(size), 0) FROM aws_ecr_blobs)
		+ (SELECT COALESCE(SUM(length(manifest)), 0) FROM aws_ecr_manifests)`).Scan(&stored); err != nil {
		return err
	}
	limit := int64(ecrStoredBytes)
	if _, err := os.Stat(file); file == "" || err != nil {
		limit = ecrMemoryBytes
	}
	if stored+size > limit {
		return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The simulator stores at most %d MiB of layers and manifests. Delete images that you no longer need.", limit>>20)}
	}
	return nil
}

func ecrARN(account, region, name string) string {
	return "arn:aws:ecr:" + region + ":" + account + ":repository/" + name
}

func ecrDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ecrAllow authorizes the action on the repository, whether or not it exists. It
// comes before the transaction: the store has one connection, and the policy of
// a participant is read with it.
func (q *request) ecrAllow(action, name string) error {
	r, err := find(q.e.store.db, ecrModel, q.region, "repository", "", name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return q.authorizeTagged("ecr:"+action, ecrARN(q.e.cfg.Account, q.region, name), r.Tags)
}

func (q *request) ecrRow(tx querier, name string) (row, error) {
	r, err := find(tx, ecrModel, q.region, "repository", "", name)
	if errors.Is(err, sql.ErrNoRows) {
		return r, &fault{kind: "notfound", code: "RepositoryNotFoundException", message: fmt.Sprintf("The repository with name '%s' does not exist in the registry with id '%s'", name, q.e.cfg.Account)}
	}
	return r, err
}

// ecrRepository is ecrAllow for an operation with the usual two members. It
// returns the name of the repository.
func (q *request) ecrRepository() (string, error) {
	name := dataText(q.input["repositoryName"])
	if id, given := q.input["registryId"]; given && id != q.e.cfg.Account {
		return name, &fault{kind: "notfound", code: "RepositoryNotFoundException", message: fmt.Sprintf("The repository with name '%s' does not exist in the registry with id '%s'", name, id)}
	}
	return name, q.ecrAllow(q.op.Name, name)
}

type ecrImage struct {
	id              int64
	digest          string
	media, artifact string
	manifest        []byte
	pushed          int64
	tags            []string
}

// ecrManifest is what the simulator reads of a manifest. Images lists the
// manifests of an index.
type ecrManifest struct {
	SchemaVersion int    `json:"schemaVersion"`
	MediaType     string `json:"mediaType"`
	Config        *ecrDescriptor
	Layers        []ecrDescriptor
	Manifests     []ecrDescriptor
}

type ecrDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

func (m *ecrManifest) blobs() []ecrDescriptor {
	if m.Config == nil {
		return nil
	}
	return append(m.Layers, *m.Config)
}

const ecrImageColumns = "id, digest, media, artifact, pushed"

// ecrFind reads one image by its digest, its tag or both. A tag of another image
// than the digest gives no image and says so.
func ecrFind(tx querier, repository, digest, tag string) (image ecrImage, mismatch bool, err error) {
	if tag != "" {
		var tagged string
		if err = tx.QueryRow("SELECT digest FROM aws_ecr_tags WHERE repository=? AND tag=?", repository, tag).Scan(&tagged); err != nil {
			return image, false, err
		}
		if digest != "" && digest != tagged {
			return image, true, nil
		}
		digest = tagged
	}
	err = tx.QueryRow("SELECT "+ecrImageColumns+", manifest FROM aws_ecr_images JOIN aws_ecr_manifests USING(digest) WHERE repository=? AND digest=?", repository, digest).
		Scan(&image.id, &image.digest, &image.media, &image.artifact, &image.pushed, &image.manifest)
	return image, false, err
}

// ecrList reads the images of a repository in the order of their arrival.
func ecrList(tx *sql.Tx, repository string) ([]ecrImage, error) {
	tags := map[string][]string{}
	if err := eachRow(tx, func(s scanner) error {
		var tag, digest string
		err := s.Scan(&tag, &digest)
		tags[digest] = append(tags[digest], tag)
		return err
	}, "SELECT tag, digest FROM aws_ecr_tags WHERE repository=? ORDER BY tag", repository); err != nil {
		return nil, err
	}
	var images []ecrImage
	err := eachRow(tx, func(s scanner) error {
		var i ecrImage
		err := s.Scan(&i.id, &i.digest, &i.media, &i.artifact, &i.pushed)
		i.tags = tags[i.digest]
		images = append(images, i)
		return err
	}, "SELECT "+ecrImageColumns+" FROM aws_ecr_images WHERE repository=? ORDER BY id", repository)
	return images, err
}

func eachRow(tx *sql.Tx, read func(scanner) error, query string, args ...any) error {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ecrAuthorizationToken gives the password of the registry. It stands for the
// session that asked, so what it may do follows the role of that session.
func ecrAuthorizationToken(q *request) (map[string]any, error) {
	if err := q.authorizeAction("ecr:GetAuthorizationToken", "*"); err != nil {
		return nil, err
	}
	ids, _ := q.input["registryIds"].([]any)
	if len(ids) == 0 {
		ids = []any{q.e.cfg.Account}
	}
	var data []any
	for _, id := range ids {
		if id != q.e.cfg.Account {
			return nil, invalid("The simulator has only the registry of the account %s.", q.e.cfg.Account)
		}
		if q.e.cfg.RegistryPassword == nil {
			return nil, &fault{kind: "unsupported", message: "This simulator has no sign-in for the registry."}
		}
		password, expires, err := q.e.cfg.RegistryPassword(q.ctx, q.region)
		if err != nil {
			return nil, &fault{kind: "unsupported", message: "The registry needs a request that is signed with local credentials."}
		}
		data = append(data, map[string]any{
			"authorizationToken": base64.StdEncoding.EncodeToString([]byte("AWS:" + password)), "expiresAt": expires.Unix(),
			"proxyEndpoint": "https://" + id.(string) + ".dkr.ecr." + q.region + ".amazonaws.com"})
	}
	return map[string]any{"authorizationData": data}, nil
}

// ecrPage cuts one page out of items. The token names the last item before it.
func (q *request) ecrPage(repository string, items []any, key string) (map[string]any, error) {
	scope := repository + fingerprint(q.input, "nextToken", "maxResults")
	var after int64
	if token, given := q.input["nextToken"]; given {
		var ok bool
		if after, ok = pageAfter(dataText(token), q.op.Name, q.region, scope); !ok || after > int64(len(items)) {
			return nil, invalid("Invalid parameter at 'nextToken' failed to satisfy constraint: 'it must be the token of the same request'")
		}
	}
	limit := int64(100)
	if n, given := q.input["maxResults"].(int64); given {
		limit = n
	}
	out := map[string]any{}
	end := min(after+limit, int64(len(items)))
	if end < int64(len(items)) {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, end)
	}
	out[key] = append([]any{}, items[after:end]...)
	return out, nil
}

// ecrWanted reports whether the filter of the request takes an image. Images are
// never archived here.
func (q *request) ecrWanted(tagged bool) bool {
	filter, _ := q.input["filter"].(map[string]any)
	if status := filter["imageStatus"]; status != nil && status != "ACTIVE" && status != "ANY" {
		return false
	}
	switch filter["tagStatus"] {
	case "TAGGED":
		return tagged
	case "UNTAGGED":
		return !tagged
	}
	return true
}

func ecrListImages(q *request) (out map[string]any, err error) {
	name, err := q.ecrRepository()
	if err != nil {
		return nil, err
	}
	err = q.readTogether(func(tx *sql.Tx) error {
		repository, err := q.ecrRow(tx, name)
		if err != nil {
			return err
		}
		images, err := ecrList(tx, repository.ARN)
		if err != nil {
			return err
		}
		ids := []any{}
		for _, image := range images {
			if !q.ecrWanted(len(image.tags) > 0) {
				continue
			}
			for _, tag := range image.tags {
				ids = append(ids, map[string]any{"imageDigest": image.digest, "imageTag": tag})
			}
			if len(image.tags) == 0 {
				ids = append(ids, map[string]any{"imageDigest": image.digest})
			}
		}
		out, err = q.ecrPage(repository.ARN, ids, "imageIds")
		return err
	})
	return out, err
}

func ecrDescribeImages(q *request) (out map[string]any, err error) {
	ids, chosen := q.input["imageIds"].([]any)
	if chosen && (q.input["maxResults"] != nil || q.input["nextToken"] != nil) {
		return nil, invalid("maxResults and nextToken cannot be used with imageIds.")
	}
	name, err := q.ecrRepository()
	if err != nil {
		return nil, err
	}
	err = q.readTogether(func(tx *sql.Tx) error {
		repository, err := q.ecrRow(tx, name)
		if err != nil {
			return err
		}
		images, err := ecrList(tx, repository.ARN)
		if err != nil {
			return err
		}
		if chosen {
			var found []ecrImage
			for _, raw := range ids {
				digest, tag := ecrImageID(raw)
				i := slices.IndexFunc(images, func(i ecrImage) bool {
					return (digest != "" || tag != "") && (digest == "" || i.digest == digest) && (tag == "" || slices.Contains(i.tags, tag))
				})
				if i < 0 {
					return &fault{kind: "notfound", code: "ImageNotFoundException", message: fmt.Sprintf("The image with imageId {imageDigest:'%s', imageTag:'%s'} does not exist within the repository with name '%s' in the registry with id '%s'", orNull(digest), orNull(tag), repository.Name, q.e.cfg.Account)}
				}
				if !slices.ContainsFunc(found, func(f ecrImage) bool { return f.id == images[i].id }) {
					found = append(found, images[i])
				}
			}
			images = found
		}
		sizes := map[string]int64{}
		if err = eachRow(tx, func(s scanner) error {
			var digest string
			var size int64
			err := s.Scan(&digest, &size)
			sizes[digest] = size
			return err
		}, `SELECT i.digest, SUM(b.size) FROM aws_ecr_image_layers l
			JOIN aws_ecr_blobs b ON b.id=l.blob JOIN aws_ecr_images i ON i.id=l.image
			WHERE l.repository=? GROUP BY l.image`, repository.ARN); err != nil {
			return err
		}
		// A manifest list reports the largest child, even when only the list
		// was requested. Children are always stored before their parent.
		if err = ecrIndexes(tx, repository.ARN, func(index string, children []ecrDescriptor) {
			for _, child := range children {
				sizes[index] = max(sizes[index], sizes[child.Digest])
			}
		}); err != nil {
			return err
		}
		details := []any{}
		for _, image := range images {
			if !q.ecrWanted(len(image.tags) > 0) {
				continue
			}
			detail := map[string]any{"registryId": q.e.cfg.Account, "repositoryName": repository.Name, "imageDigest": image.digest,
				"imageSizeInBytes": sizes[image.digest], "imagePushedAt": float64(image.pushed) / 1000, "imageManifestMediaType": image.media}
			if image.artifact != "" {
				detail["artifactMediaType"] = image.artifact
			}
			if len(image.tags) > 0 {
				detail["imageTags"] = anyStrings(image.tags)
			}
			details = append(details, detail)
		}
		if chosen {
			out = map[string]any{"imageDetails": details}
			return nil
		}
		out, err = q.ecrPage(repository.ARN, details, "imageDetails")
		return err
	})
	return out, err
}

func anyStrings(texts []string) []any {
	out := make([]any, len(texts))
	for i, text := range texts {
		out[i] = text
	}
	return out
}

func orNull(text string) string {
	if text == "" {
		return "null"
	}
	return text
}

func ecrImageID(raw any) (digest, tag string) {
	id, _ := raw.(map[string]any)
	return dataText(id["imageDigest"]), dataText(id["imageTag"])
}

func ecrFailure(id any, code, reason string) map[string]any {
	return map[string]any{"imageId": id, "failureCode": code, "failureReason": reason}
}

// ecrResolve finds the image of one entry of a batch, or its failure.
func ecrResolve(tx querier, repository string, id any) (image ecrImage, failure map[string]any, err error) {
	digest, tag := ecrImageID(id)
	if digest == "" && tag == "" {
		return image, ecrFailure(id, "MissingDigestAndTag", "Invalid request parameters: both tag and digest cannot be null"), nil
	}
	if digest != "" && !ecrDigestForm.MatchString(digest) {
		return image, ecrFailure(id, "InvalidImageDigest", "Invalid request parameters: image digest should satisfy the regex '[a-zA-Z0-9-_+.]+:[a-fA-F0-9]+'"), nil
	}
	image, mismatch, err := ecrFind(tx, repository, digest, tag)
	if errors.Is(err, sql.ErrNoRows) {
		return image, ecrFailure(id, "ImageNotFound", "Requested image not found"), nil
	}
	if mismatch {
		return image, ecrFailure(id, "ImageTagDoesNotMatchDigest", "Requested image tag does not match digest"), nil
	}
	return image, nil, err
}

func ecrBatchGetImage(q *request) (map[string]any, error) {
	images, failures := []any{}, []any{}
	name, err := q.ecrRepository()
	if err != nil {
		return nil, err
	}
	err = q.readTogether(func(tx *sql.Tx) error {
		repository, err := q.ecrRow(tx, name)
		if err != nil {
			return err
		}
		accepted, _ := q.input["acceptedMediaTypes"].([]any)
		for _, id := range q.input["imageIds"].([]any) {
			image, failure, err := ecrResolve(tx, repository.ARN, id)
			if err != nil {
				return err
			}
			if failure == nil && len(accepted) > 0 && !slices.Contains(accepted, any(image.media)) {
				failure = ecrFailure(id, "ImageNotFound", "The image has the media type "+image.media+", which acceptedMediaTypes does not name. The simulator does not convert manifests.")
			}
			if failure != nil {
				failures = append(failures, failure)
				continue
			}
			full := map[string]any{"imageDigest": image.digest}
			if _, tag := ecrImageID(id); tag != "" {
				full["imageTag"] = tag
			}
			images = append(images, map[string]any{"registryId": q.e.cfg.Account, "repositoryName": repository.Name, "imageId": full,
				"imageManifest": string(image.manifest), "imageManifestMediaType": image.media})
		}
		return nil
	})
	return map[string]any{"images": images, "failures": failures}, err
}

func ecrBatchDeleteImage(q *request) (map[string]any, error) {
	deleted, failures := []any{}, []any{}
	name, err := q.ecrRepository()
	if err != nil {
		return nil, err
	}
	tx, err := q.beginMutation()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := q.ecrRow(tx, name)
	if err != nil {
		return nil, err
	}
	for _, id := range q.input["imageIds"].([]any) {
		image, failure, err := ecrResolve(tx, repository.ARN, id)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			failures = append(failures, failure)
			continue
		}
		var tags []string
		if err = eachRow(tx, func(s scanner) error {
			var tag string
			err := s.Scan(&tag)
			tags = append(tags, tag)
			return err
		}, "SELECT tag FROM aws_ecr_tags WHERE repository=? AND digest=? ORDER BY tag", repository.ARN, image.digest); err != nil {
			return nil, err
		}
		// A tag alone removes that tag, and the image with its last one.
		if digest, tag := ecrImageID(id); digest == "" && len(tags) > 1 {
			if _, err = tx.Exec("DELETE FROM aws_ecr_tags WHERE repository=? AND tag=?", repository.ARN, tag); err != nil {
				return nil, err
			}
			deleted = append(deleted, map[string]any{"imageDigest": image.digest, "imageTag": tag})
			continue
		}
		parent, err := ecrIndexOf(tx, repository.ARN, image.digest)
		if err != nil {
			return nil, err
		}
		if parent != "" {
			failures = append(failures, ecrFailure(id, "ImageReferencedByManifestList", "Requested image referenced by manifest list: ["+parent+"]"))
			continue
		}
		if err = ecrDelete(tx, repository.ARN, image); err != nil {
			return nil, err
		}
		for _, tag := range tags {
			deleted = append(deleted, map[string]any{"imageDigest": image.digest, "imageTag": tag})
		}
		if len(tags) == 0 {
			deleted = append(deleted, map[string]any{"imageDigest": image.digest})
		}
	}
	return map[string]any{"imageIds": deleted, "failures": failures}, q.commitMutation(tx)
}

// ecrIndexOf names an index of the repository that lists the image, or none.
func ecrIndexOf(tx *sql.Tx, repository, digest string) (parent string, err error) {
	err = ecrIndexes(tx, repository, func(index string, children []ecrDescriptor) {
		if slices.ContainsFunc(children, func(d ecrDescriptor) bool { return d.Digest == digest }) {
			parent = index
		}
	})
	return parent, err
}

func ecrIndexes(tx *sql.Tx, repository string, visit func(string, []ecrDescriptor)) error {
	return eachRow(tx, func(s scanner) error {
		var index string
		var body []byte
		if err := s.Scan(&index, &body); err != nil {
			return err
		}
		var m ecrManifest
		if err := json.Unmarshal(body, &m); err != nil {
			return err
		}
		visit(index, m.Manifests)
		return nil
	}, "SELECT digest, manifest FROM aws_ecr_images JOIN aws_ecr_manifests USING(digest) WHERE repository=? AND media IN (?, ?) ORDER BY id", repository, ecrDockerList, ecrOCIIndex)
}

// ecrDelete removes an image, and the layers that no other image of the
// repository has.
func ecrDelete(tx *sql.Tx, repository string, image ecrImage) error {
	var blobs []int64
	err := eachRow(tx, func(s scanner) error {
		var blob int64
		err := s.Scan(&blob)
		blobs = append(blobs, blob)
		return err
	}, "SELECT blob FROM aws_ecr_image_layers WHERE image=?", image.id)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM aws_ecr_images WHERE id=?", image.id); err != nil {
		return err
	}
	for _, blob := range blobs {
		if _, err = tx.Exec(`DELETE FROM aws_ecr_layers WHERE repository=?1 AND blob=?2
 AND NOT EXISTS(SELECT 1 FROM aws_ecr_image_layers WHERE repository=?1 AND blob=?2)`, repository, blob); err != nil {
			return err
		}
	}
	return nil
}

// ecrRepositoryEmpty refuses to delete a repository with images without force.
func ecrRepositoryEmpty(tx querier, arn, name, account string, force bool) error {
	var images int
	if err := tx.QueryRow("SELECT count(*) FROM aws_ecr_images WHERE repository=?", arn).Scan(&images); err != nil {
		return err
	}
	if images > 0 && !force {
		return &fault{kind: "conflict", code: "RepositoryNotEmptyException", message: fmt.Sprintf("The repository with name '%s' in registry with id '%s' cannot be deleted because it still contains images", name, account)}
	}
	return nil
}

func ecrDeleteRepository(q *request, tx *sql.Tx, r *row) error {
	return ecrRepositoryEmpty(tx, r.ARN, r.Name, q.e.cfg.Account, q.input["force"] == true)
}

// ecrTagFixed reports whether the settings of the repository forbid that a tag
// moves to another image.
func ecrTagFixed(document map[string]any, tag string) bool {
	mode := dataText(document["imageTagMutability"])
	filters, _ := document["imageTagMutabilityExclusionFilters"].([]any)
	excluded := slices.ContainsFunc(filters, func(raw any) bool {
		filter, _ := raw.(map[string]any)
		matched, _ := path.Match(dataText(filter["filter"]), tag)
		return matched
	})
	return strings.HasPrefix(mode, "IMMUTABLE") != (strings.HasSuffix(mode, "_WITH_EXCLUSION") && excluded)
}
