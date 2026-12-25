package keyvault

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// The operations that secrets and keys share, and those of secrets.

func (q *request) read(target any) error {
	if err := dataplane.Object(q.body, target); err != nil {
		return bad("The request body cannot be read: %s.", err)
	}
	return nil
}

func checkContentType(value *string) error {
	if value != nil && utf8.RuneCountInString(*value) > maxContentType {
		return bad("A content type has at most %d characters.", maxContentType)
	}
	return nil
}

func (q *request) setSecret() (*response, error) {
	var body struct {
		Value, ContentType *string
		Attributes         *attributes
		Tags               map[string]*string
	}
	if err := q.read(&body); err != nil {
		return nil, err
	}
	if body.Value == nil {
		return nil, bad("The value of the secret is missing.")
	}
	if len(*body.Value) > maxValue {
		return nil, bad("The value of a secret has at most 25 KB.")
	}
	e := &entry{enabled: true, contentType: body.ContentType, operations: []string{}, tags: map[string]*string{}}
	if err := checkContentType(body.ContentType); err != nil {
		return nil, err
	}
	if err := q.apply(e, body.Attributes, body.Tags); err != nil {
		return nil, err
	}
	object, err := q.room()
	if err == nil {
		err = q.add(object, e, []byte(*body.Value))
	}
	if err != nil {
		return nil, err
	}
	out := q.describe(e, true)
	out["value"] = *body.Value
	return &response{200, out}, nil
}

// getSecret returns the value, also before nbf and after exp, which only inform.
func (q *request) getSecret() (*response, error) {
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	if !e.enabled {
		return nil, forbidden("SecretDisabled", "Operation get is not allowed on a disabled secret.")
	}
	value, err := q.material(e)
	if err != nil {
		return nil, err
	}
	out := q.describe(e, true)
	out["value"] = string(value)
	return &response{200, out}, nil
}

// update changes a version of a secret or a key, but never its material.
func (q *request) update() (*response, error) {
	var body struct {
		ContentType   *string
		KeyOps        []string `json:"key_ops"`
		ReleasePolicy any      `json:"release_policy"`
		Attributes    *attributes
		Tags          map[string]*string
	}
	if err := q.read(&body); err != nil {
		return nil, err
	}
	if q.kind == "keys" && body.ContentType != nil || q.kind != "keys" && body.KeyOps != nil || body.ReleasePolicy != nil {
		return nil, bad("The operation %s does not have one of the members.", q.ID)
	}
	if err := checkContentType(body.ContentType); err != nil {
		return nil, err
	}
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	if err := q.apply(e, body.Attributes, body.Tags); err != nil {
		return nil, err
	}
	if body.ContentType != nil {
		e.contentType = body.ContentType
	}
	if body.KeyOps != nil {
		key, err := q.private(e)
		if err != nil {
			return nil, err
		}
		if e.operations, err = keyOperations(body.KeyOps, specOf(key)); err != nil {
			return nil, err
		}
	}
	if err := q.save(e); err != nil {
		return nil, err
	}
	return q.bundle(e)
}

func (q *request) list() (*response, error) {
	return q.pageOf("o.id", " AND (o.deleted IS NOT NULL)=?"+latest, false, strings.HasPrefix(q.Path, "/deleted"))
}

func (q *request) listVersions() (*response, error) {
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	return q.pageOf("v.seq", " AND o.id=?", true, e.object)
}

// remove deletes an object with all its versions. With soft delete it stays,
// out of reach, until the end of the retention period of the vault.
func (q *request) remove() (*response, error) {
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	if !q.vault.soft {
		out, err := q.bundle(e)
		if err == nil {
			err = q.erase(e)
		}
		return out, err
	}
	e.deleted, e.purge = new(q.now), new(q.now+q.vault.days*24*60*60)
	if err := one(q.tx.Exec("UPDATE azure_keyvault_objects SET deleted=?,purge=? WHERE id=?", *e.deleted, *e.purge, e.object)); err != nil {
		return nil, err
	}
	return q.bundle(e)
}

func (q *request) erase(e *entry) error {
	return one(q.tx.Exec("DELETE FROM azure_keyvault_objects WHERE id=?", e.object))
}

func (q *request) getDeleted() (*response, error) {
	e, err := q.find(true)
	if err != nil {
		return nil, err
	}
	return q.bundle(e)
}

func (q *request) purge() (*response, error) {
	e, err := q.find(true)
	if err != nil {
		return nil, err
	}
	if q.vault.protected {
		return nil, forbidden("PurgeProtected", "The vault has purge protection. The object is purged at the end of its retention period.")
	}
	return &response{status: 204}, q.erase(e)
}

func (q *request) restore() (*response, error) {
	e, err := q.find(true)
	if err == nil {
		err = one(q.tx.Exec("UPDATE azure_keyvault_objects SET deleted=NULL,purge=NULL WHERE id=?", e.object))
	}
	if err != nil {
		return nil, err
	}
	e.deleted, e.purge = nil, nil
	return q.bundle(e)
}

// usable tells whether a key may do the operation now. What an expired key
// protected can still be read and checked with it, as Azure documents.
func (e *entry) usable(operation string, now int64) error {
	switch {
	case !e.enabled:
		return forbidden("KeyDisabled", "Operation "+operation+" is not allowed on a disabled key.")
	case !slices.Contains(e.operations, operation):
		return forbidden("KeyOperationForbidden", "Operation "+operation+" is not permitted on this key.")
	case operation == "decrypt" || operation == "unwrapKey" || operation == "verify":
	case e.nbf != nil && now < *e.nbf:
		return forbidden("KeyNotYetValid", "Operation "+operation+" is not allowed on a key that is not yet valid.")
	case e.exp != nil && now >= *e.exp:
		return forbidden("KeyExpired", "Operation "+operation+" is not allowed on an expired key.")
	}
	return nil
}
