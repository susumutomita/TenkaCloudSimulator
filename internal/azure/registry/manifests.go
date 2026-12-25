package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// maxSize is the largest size that is shown for an index, whose members can be
// indexes too.
const maxSize = 1 << 50

// maxAnswer bounds the content of a page of referrers, whose annotations come
// from the manifests.
const maxAnswer = 4 << 20

// found is the manifest that the path names by its digest or by a tag, for a
// caller that wants to read it.
func (q *request) found() (*storedManifest, error) {
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	digest, allowed := q.reference, repository.attributes
	if checkDigest(digest) != nil {
		if !tagForm.MatchString(digest) {
			return nil, refuse(http.StatusBadRequest, "TAG_INVALID", "A reference is a tag or a sha256 digest.")
		}
		t, err := q.tag(repository.id, q.reference)
		if err != nil {
			var p *problem
			if errors.As(err, &p) {
				err = refuse(p.status, "MANIFEST_UNKNOWN", "The repository has no manifest with this tag.")
			}
			return nil, err
		}
		digest, allowed = t.digest, allowed&t.attributes
	}
	m, err := q.manifest(repository.id, digest)
	if err == nil && allowed&m.attributes&canRead == 0 {
		err = locked("reading of the image is disabled")
	}
	return m, err
}

func (q *request) getManifest() (*response, error) {
	m, err := q.found()
	if err != nil {
		return nil, err
	}
	var data []byte
	if err := q.tx.QueryRow("SELECT data FROM azure_registry_manifests WHERE id=?", m.id).Scan(&data); err != nil {
		return nil, err
	}
	return answer(http.StatusOK, data).with("Content-Type", m.media).with("Docker-Content-Digest", m.digest).with("ETag", `"`+m.digest+`"`), nil
}

func (q *request) putManifest() (*response, error) {
	byDigest := checkDigest(q.reference) == nil
	if !byDigest && !tagForm.MatchString(q.reference) {
		return nil, refuse(http.StatusBadRequest, "TAG_INVALID", "A reference is a sha256 digest or a tag of at most 128 letters, digits, dots, dashes and underscores.")
	}
	data, err := dataplane.Body(q.Request, maxManifest)
	if errors.Is(err, dataplane.ErrTooLarge) {
		return nil, refuse(http.StatusRequestEntityTooLarge, "SIZE_INVALID", "A manifest has at most %d MiB.", maxManifest>>20)
	}
	if err != nil {
		return nil, badManifest("The content of the request ended too early.")
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if byDigest && digest != q.reference {
		return nil, refuse(http.StatusBadRequest, "DIGEST_INVALID", "The digest is not that of the manifest.")
	}
	m, err := readManifest(q.Header.Get("Content-Type"), data)
	if err != nil {
		return nil, err
	}
	out := answer(http.StatusCreated, nil).with("Location", "/v2/"+q.name+"/manifests/"+digest).with("Docker-Content-Digest", digest)
	if m.Subject != nil {
		out.with("OCI-Subject", m.Subject.Digest)
	}
	return out, q.in(func() error {
		repository, err := q.writable()
		if err != nil {
			return err
		}
		id, err := q.keep(repository, m, q.Header.Get("Content-Type"), digest, data)
		if err == nil && !byDigest {
			err = q.point(repository, id)
		}
		if err == nil {
			err = exec(q.tx, "UPDATE azure_registry_repositories SET updated=? WHERE id=?", q.now, repository.id)
		}
		if err != nil {
			return err
		}
		return stored(q.tx)
	})
}

// child is a manifest of an index, as the API for attributes shows it.
type child struct {
	Digest       string `json:"digest"`
	Architecture string `json:"architecture,omitempty"`
	OS           string `json:"os,omitempty"`
}

// keep stores the manifest, unless the repository has it, and returns its row.
// Everything it refers to must be in the repository, except its subject.
func (q *request) keep(repository *repository, m *manifest, media, digest string, data []byte) (int64, error) {
	old, err := q.manifest(repository.id, digest)
	var p *problem
	if err == nil && old.media != media {
		return 0, badManifest("The repository has this manifest with another media type.")
	}
	if err == nil {
		return old.id, exec(q.tx, "UPDATE azure_registry_manifests SET updated=? WHERE id=?", q.now, old.id)
	}
	if !errors.As(err, &p) {
		return 0, err
	}
	var count int
	if err := q.tx.QueryRow("SELECT count(*) FROM azure_registry_manifests").Scan(&count); err != nil {
		return 0, err
	}
	if count >= maxManifests {
		return 0, full("%d manifests", maxManifests)
	}
	size, children, os, architecture := int64(0), []child{}, "", ""
	for _, d := range m.references() {
		if m.Config == nil {
			part, err := q.manifest(repository.id, d.Digest)
			if err != nil {
				return 0, unknownPart(err, d)
			}
			if part.bytes != d.Size {
				return 0, badManifest("The size of %s is %d.", d.Digest, part.bytes)
			}
			one := child{d.Digest, part.architecture, part.os}
			if d.Platform != nil {
				one.Architecture, one.OS = d.Platform.Architecture, d.Platform.OS
			}
			size, children = min(size+part.size, maxSize), append(children, one)
			continue
		}
		if len(d.URLs) > 0 && d.Digest != m.Config.Digest {
			continue // a layer that clients fetch from elsewhere
		}
		blob, bytes, err := q.blob(repository.id, d.Digest)
		if err != nil {
			return 0, unknownPart(err, d)
		}
		if bytes != d.Size {
			return 0, badManifest("The size of %s is %d.", d.Digest, bytes)
		}
		size += bytes
		if d.Digest == m.Config.Digest && configs[m.Config.MediaType] {
			if os, architecture, err = q.platform(blob, bytes); err != nil {
				return 0, err
			}
		}
	}
	subject := ""
	if m.Subject != nil {
		subject = m.Subject.Digest
	}
	list, err := json.Marshal(children)
	if err != nil {
		return 0, err
	}
	kind, config := m.kind()
	cost := len(data) + len(m.Annotations) + len(list) + rowBytes*(1+len(m.references()))
	result, err := q.tx.Exec("INSERT INTO azure_registry_manifests(repository,digest,media,size,created,updated,os,architecture,kind,config,subject,annotations,children,bytes,cost,data) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		repository.id, digest, media, size, q.now, q.now, os, architecture, kind, config, subject, string(m.Annotations), string(list), len(data), cost, data)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, d := range m.references() {
		if err := exec(q.tx, "INSERT OR IGNORE INTO azure_registry_layers VALUES(?,?,?)", id, repository.id, d.Digest); err != nil {
			return 0, err
		}
	}
	return id, nil
}

func unknownPart(err error, d descriptor) error {
	var p *problem
	if errors.As(err, &p) {
		return refuse(http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "The manifest refers to %s, which is not in the repository.", d.Digest)
	}
	return err
}

// point sets the tag in the path to the manifest.
func (q *request) point(repository *repository, manifest int64) error {
	t, err := q.tag(repository.id, q.reference)
	var p *problem
	if err == nil {
		if t.attributes&canWrite == 0 {
			return locked("the tag is locked against changes")
		}
		return exec(q.tx, "UPDATE azure_registry_tags SET manifest=?,updated=? WHERE id=?", manifest, q.now, t.id)
	}
	if !errors.As(err, &p) {
		return err
	}
	var count int
	if err := q.tx.QueryRow("SELECT count(*) FROM azure_registry_tags").Scan(&count); err != nil {
		return err
	}
	if count >= maxTags {
		return full("%d tags", maxTags)
	}
	return exec(q.tx, "INSERT INTO azure_registry_tags(repository,name,manifest,created,updated) VALUES(?,?,?,?,?)", repository.id, q.reference, manifest, q.now, q.now)
}

func (q *request) deleteManifest() (*response, error) {
	if err := checkDigest(q.reference); err != nil {
		return nil, refuse(http.StatusMethodNotAllowed, "UNSUPPORTED", "A manifest is deleted by its digest. The API /acr/v1/ deletes a tag.")
	}
	repository, err := q.unlocked()
	if err != nil {
		return nil, err
	}
	if err := q.dropManifest(repository.id, q.reference); err != nil {
		return nil, err
	}
	if err := exec(q.tx, "UPDATE azure_registry_repositories SET updated=? WHERE id=?", q.now, repository.id); err != nil {
		return nil, err
	}
	return answer(http.StatusAccepted, nil), q.sweep()
}

// unlocked is the repository in the path, if its content may be changed.
func (q *request) unlocked() (*repository, error) {
	repository, err := q.repository()
	if err == nil && repository.attributes&canWrite == 0 {
		err = locked("the repository is locked against changes")
	}
	return repository, err
}

// referrers lists the manifests that have the digest as their subject. A digest
// without referrers has an empty list, whether or not it exists.
func (q *request) referrers() (*response, error) {
	if err := checkDigest(q.reference); err != nil {
		return nil, err
	}
	_, last, err := q.page()
	if err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	kind := q.query.Get("artifactType")
	items, size, more := []descriptor{}, 0, false
	if err := each(q.tx, manifestColumns+"subject=? AND digest>? AND (?='' OR kind=?) AND attributes&? ORDER BY digest", []any{repository.id, q.reference, last, kind, kind, canList}, func(scan func(...any) error) (bool, error) {
		var m storedManifest
		if err := m.scan(scan); err != nil {
			return false, err
		}
		if size += len(m.annotations); len(items) == defaultPage || len(items) > 0 && size > maxAnswer {
			more = true
			return false, nil
		}
		items = append(items, descriptor{MediaType: m.media, Digest: m.digest, Size: m.bytes, ArtifactType: m.kind, Annotations: json.RawMessage(m.annotations)})
		return true, nil
	}); err != nil {
		return nil, err
	}
	out := answer(http.StatusOK, map[string]any{"schemaVersion": 2, "mediaType": ociIndex, "manifests": items}).with("Content-Type", ociIndex)
	if kind != "" {
		out.with("OCI-Filters-Applied", "artifactType")
	}
	if more {
		q.next(out, items[len(items)-1].Digest)
	}
	return out, nil
}
