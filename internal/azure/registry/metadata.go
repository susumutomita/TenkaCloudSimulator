package registry

import (
	"encoding/json"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// catalog lists the repositories that have a manifest.
func (q *request) catalog() (*response, error) {
	n, last, err := q.page()
	if err != nil {
		return nil, err
	}
	names, err := texts(q.tx, `SELECT name FROM azure_registry_repositories r WHERE registry=? AND name>? AND attributes&? AND EXISTS(SELECT 1 FROM azure_registry_manifests WHERE repository=r.id)
 ORDER BY name LIMIT ?`, q.registry, last, canList, n+1)
	if err != nil {
		return nil, err
	}
	return q.cut(names, n, func(names []string) any { return map[string]any{"repositories": names} }), nil
}

func (q *request) tagList() (*response, error) {
	n, last, err := q.page()
	if err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	names, err := texts(q.tx, "SELECT name FROM azure_registry_tags WHERE repository=? AND name>? AND attributes&? ORDER BY name LIMIT ?", repository.id, last, canList, n+1)
	if err != nil {
		return nil, err
	}
	return q.cut(names, n, func(names []string) any { return map[string]any{"name": q.name, "tags": names} }), nil
}

// cut answers with a page of names, of which one more than n was read.
func (q *request) cut(names []string, n int, body func([]string) any) *response {
	if len(names) <= n {
		return answer(http.StatusOK, body(names))
	}
	return q.next(answer(http.StatusOK, body(names[:n])), names[n-1])
}

// order gives the condition and the order of a page: by name, or by the time of
// the last change. at finds that time for the last item of the page before.
func (q *request) order(name, updated, last string, at func() (int64, error)) (string, []any, error) {
	compare, direction := ">", ""
	switch q.query.Get("orderby") {
	case "", "none":
		return name + ">? ORDER BY " + name, []any{last}, nil
	case "timeasc":
	case "timedesc":
		compare, direction = "<", " DESC"
	default:
		return "", nil, refuse(http.StatusBadRequest, "UNSUPPORTED", "orderby must be none, timeasc or timedesc.")
	}
	by := " ORDER BY " + updated + direction + "," + name + direction
	if last == "" {
		return "1" + by, nil, nil
	}
	when, err := at()
	return "(" + updated + "," + name + ")" + compare + "(?,?)" + by, []any{when, last}, err
}

func (q *request) describeTag(t *tag) map[string]any {
	return map[string]any{"name": t.name, "digest": t.digest, "createdTime": stamp(t.created), "lastUpdateTime": stamp(t.updated), "signed": false, "changeableAttributes": t.attributes.wire()}
}

func (q *request) describe(name string, value any) map[string]any {
	return map[string]any{"registry": q.host, "imageName": q.name, name: value}
}

func (q *request) getTags() (*response, error) {
	n, last, err := q.page()
	if err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	condition, args, err := q.order("t.name", "t.updated", last, func() (int64, error) {
		t, err := q.tag(repository.id, last)
		return t.updated, err
	})
	if err != nil {
		return nil, err
	}
	digest := q.query.Get("digest")
	items, end, more := []any{}, "", false
	if err := each(q.tx, tagColumns+"(?='' OR m.digest=?) AND t.attributes&? AND "+condition, append([]any{repository.id, digest, digest, canList}, args...), func(scan func(...any) error) (bool, error) {
		var t tag
		if more = len(items) == n; more {
			return false, nil
		}
		err := t.scan(scan)
		items, end = append(items, q.describeTag(&t)), t.name
		return true, err
	}); err != nil {
		return nil, err
	}
	out := answer(http.StatusOK, q.describe("tags", items))
	if more {
		q.next(out, end)
	}
	return out, nil
}

func (q *request) namedTag() (*repository, *tag, error) {
	repository, err := q.repository()
	if err != nil {
		return nil, nil, err
	}
	t, err := q.tag(repository.id, q.reference)
	return repository, t, err
}

func (q *request) getTag() (*response, error) {
	_, t, err := q.namedTag()
	if err != nil {
		return nil, err
	}
	return answer(http.StatusOK, q.describe("tag", q.describeTag(t))), nil
}

// deleteTag leaves the manifest, as in Azure.
func (q *request) deleteTag() (*response, error) {
	repository, t, err := q.namedTag()
	if err != nil {
		return nil, err
	}
	if repository.attributes&canWrite == 0 || t.attributes&(canDelete|canWrite) != canDelete|canWrite {
		return nil, locked("the repository or the tag is locked")
	}
	if err := exec(q.tx, "DELETE FROM azure_registry_tags WHERE id=?", t.id); err != nil {
		return nil, err
	}
	return answer(http.StatusAccepted, nil), exec(q.tx, "UPDATE azure_registry_repositories SET updated=? WHERE id=?", q.now, repository.id)
}

// describeManifest is a manifest as the API for attributes shows it, with the
// members of an index when they are asked for.
func (q *request) describeManifest(m *storedManifest, whole bool) (map[string]any, error) {
	tags, err := q.names(m.id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"digest": m.digest, "imageSize": m.size, "createdTime": stamp(m.created), "lastUpdateTime": stamp(m.updated), "mediaType": m.media, "changeableAttributes": m.attributes.wire()}
	for name, value := range map[string]string{"os": m.os, "architecture": m.architecture, "configMediaType": m.config} {
		if value != "" {
			out[name] = value
		}
	}
	if len(tags) > 0 {
		out["tags"] = tags
	}
	if whole && m.children != "[]" {
		out["references"] = json.RawMessage(m.children)
	}
	return out, nil
}

func (q *request) getManifests() (*response, error) {
	n, last, err := q.page()
	if err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	condition, args, err := q.order("digest", "updated", last, func() (int64, error) {
		m, err := q.manifest(repository.id, last)
		return m.updated, err
	})
	if err != nil {
		return nil, err
	}
	found, more := []storedManifest{}, false
	if err := each(q.tx, manifestColumns+"attributes&? AND "+condition, append([]any{repository.id, canList}, args...), func(scan func(...any) error) (bool, error) {
		if more = len(found) == n; more {
			return false, nil
		}
		var m storedManifest
		err := m.scan(scan)
		m.annotations, m.children = "", ""
		found = append(found, m)
		return true, err
	}); err != nil {
		return nil, err
	}
	items := []any{}
	for i := range found {
		item, err := q.describeManifest(&found[i], false)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	out := answer(http.StatusOK, q.describe("manifests", items))
	if more {
		q.next(out, found[n-1].digest)
	}
	return out, nil
}

func (q *request) namedManifest() (*storedManifest, error) {
	if err := checkDigest(q.reference); err != nil {
		return nil, err
	}
	repository, err := q.repository()
	if err != nil {
		return nil, err
	}
	return q.manifest(repository.id, q.reference)
}

func (q *request) manifestProperties() (*response, error) {
	m, err := q.namedManifest()
	if err != nil {
		return nil, err
	}
	out, err := q.describeManifest(m, true)
	return answer(http.StatusOK, q.describe("manifest", out)), err
}

// properties shows a repository. One that has only blobs is not there yet.
func (q *request) properties() (*response, error) {
	r, err := q.repository()
	if err == nil && r.manifests == 0 {
		err = refuse(http.StatusNotFound, "NAME_UNKNOWN", "The repository is not known to the registry.")
	}
	if err != nil {
		return nil, err
	}
	return answer(http.StatusOK, map[string]any{"registry": q.host, "imageName": r.name, "createdTime": stamp(r.created), "lastUpdateTime": stamp(r.updated),
		"manifestCount": r.manifests, "tagCount": r.tags, "changeableAttributes": r.attributes.wire()}), nil
}

// deleteRepository deletes a repository with its manifests, tags and blobs,
// unless a part of it is locked.
func (q *request) deleteRepository() (*response, error) {
	r, err := q.repository()
	if err != nil {
		return nil, err
	}
	var held int
	if err := q.tx.QueryRow("SELECT (SELECT count(*) FROM azure_registry_manifests WHERE repository=?1 AND attributes&3<>3)+(SELECT count(*) FROM azure_registry_tags WHERE repository=?1 AND attributes&3<>3)", r.id).Scan(&held); err != nil {
		return nil, err
	}
	if held > 0 || r.attributes&(canDelete|canWrite) != canDelete|canWrite {
		return nil, locked("the repository or an image in it is locked")
	}
	manifests, err := texts(q.tx, "SELECT digest FROM azure_registry_manifests WHERE repository=? ORDER BY digest", r.id)
	if err != nil {
		return nil, err
	}
	tags, err := texts(q.tx, "SELECT name FROM azure_registry_tags WHERE repository=? ORDER BY name", r.id)
	if err != nil {
		return nil, err
	}
	if err := exec(q.tx, "DELETE FROM azure_registry_repositories WHERE id=?", r.id); err != nil {
		return nil, err
	}
	return answer(http.StatusAccepted, map[string]any{"manifestsDeleted": manifests, "tagsDeleted": tags}), q.sweep()
}

// change reads the attributes that a request sets, and applies them to the row
// that find returns. Attributes that the request leaves out stay.
func (q *request) change(table string, find func() (int64, attributes, error), show func() (*response, error)) (out *response, err error) {
	data, err := dataplane.Body(q.Request, 4<<10)
	var body struct{ DeleteEnabled, WriteEnabled, ListEnabled, ReadEnabled *bool }
	if err == nil {
		err = dataplane.Object(data, &body)
	}
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "UNSUPPORTED", "The body is one JSON object with deleteEnabled, writeEnabled, listEnabled and readEnabled.")
	}
	err = q.in(func() error {
		id, now, err := find()
		if err != nil {
			return err
		}
		for bit, value := range map[attributes]*bool{canDelete: body.DeleteEnabled, canWrite: body.WriteEnabled, canList: body.ListEnabled, canRead: body.ReadEnabled} {
			if value != nil && *value {
				now |= bit
			} else if value != nil {
				now &^= bit
			}
		}
		if err := exec(q.tx, "UPDATE "+table+" SET attributes=?,updated=? WHERE id=?", now, q.now, id); err != nil {
			return err
		}
		out, err = show()
		return err
	})
	return out, err
}

func (q *request) updateRepository() (*response, error) {
	return q.change("azure_registry_repositories", func() (int64, attributes, error) {
		r, err := q.repository()
		return r.id, r.attributes, err
	}, q.properties)
}

func (q *request) updateManifest() (*response, error) {
	return q.change("azure_registry_manifests", func() (int64, attributes, error) {
		m, err := q.namedManifest()
		if err != nil {
			return 0, 0, err
		}
		return m.id, m.attributes, nil
	}, q.manifestProperties)
}

func (q *request) updateTag() (*response, error) {
	return q.change("azure_registry_tags", func() (int64, attributes, error) {
		_, t, err := q.namedTag()
		if err != nil {
			return 0, 0, err
		}
		return t.id, t.attributes, nil
	}, q.getTag)
}
