package keyvault

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"unicode/utf8"
)

// The bounds. Only maxValue, maxTags and the lengths of a tag and a content
// type are those of Azure, which counts neither objects nor versions.
const (
	maxValue       = 25 << 10
	maxContentType = 255
	maxTags        = 15
	maxObjects     = 100 // of one kind in one vault, with the deleted ones
	maxVersions    = 100
	maxVaultBytes  = 8 << 20
	maxStoredBytes = 32 << 20
	rowBytes       = 256 // is counted for every version besides its content
	maxPage        = 25
)

// An object is a secret or a key; the version with the highest number is the
// latest one. material is the secret value, or the private key as PKCS #8. It
// is not encrypted, and only the function material reads it. public is the
// public part of a key. Every row hangs on the vault in the resource catalog, so
// nothing outlives its vault.
const schema = `CREATE TABLE IF NOT EXISTS azure_keyvault_objects(
 id INTEGER PRIMARY KEY AUTOINCREMENT, vault TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('secrets','keys')), name TEXT NOT NULL COLLATE NOCASE CHECK(name<>''),
 deleted INTEGER, purge INTEGER, UNIQUE(vault,kind,name), CHECK((deleted IS NULL)=(purge IS NULL)));
CREATE INDEX IF NOT EXISTS azure_keyvault_due ON azure_keyvault_objects(purge) WHERE purge IS NOT NULL;
CREATE TABLE IF NOT EXISTS azure_keyvault_versions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, object INTEGER NOT NULL REFERENCES azure_keyvault_objects(id) ON DELETE CASCADE,
 size INTEGER NOT NULL CHECK(size>0), version TEXT NOT NULL UNIQUE CHECK(length(version)=32), enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 nbf INTEGER, exp INTEGER, created INTEGER NOT NULL, updated INTEGER NOT NULL, content_type TEXT,
 operations TEXT NOT NULL CHECK(json_valid(operations)), tags TEXT NOT NULL CHECK(json_valid(tags)), public TEXT NOT NULL CHECK(json_valid(public)),
 material BLOB NOT NULL CHECK(typeof(material)='blob'));
CREATE INDEX IF NOT EXISTS azure_keyvault_order ON azure_keyvault_versions(object,seq);`

// expire purges the deleted objects whose retention period is over.
const expire = "DELETE FROM azure_keyvault_objects WHERE purge<=?"

// entry is one version of an object without its material.
type entry struct {
	object, seq      int64
	name, version    string
	deleted, purge   *int64
	enabled          bool
	nbf, exp         *int64
	created, updated int64
	contentType      *string
	operations       []string
	tags             map[string]*string
	public           map[string]any // the public part of a key, as a JSON Web Key
}

const (
	columns = "o.id,v.seq,o.name,v.version,o.deleted,o.purge,v.enabled,v.nbf,v.exp,v.created,v.updated,v.content_type,v.operations,v.tags,v.public"
	latest  = " AND v.seq=(SELECT max(seq) FROM azure_keyvault_versions WHERE object=o.id)"
)

func (q *request) entries(where string, args ...any) ([]*entry, error) {
	rows, err := q.tx.Query("SELECT "+columns+" FROM azure_keyvault_objects o JOIN azure_keyvault_versions v ON v.object=o.id WHERE o.vault=? AND o.kind=?"+where,
		append([]any{q.vault.key, q.kind}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*entry
	for rows.Next() {
		var e entry
		var operations, tags, public string
		if err := rows.Scan(&e.object, &e.seq, &e.name, &e.version, &e.deleted, &e.purge, &e.enabled, &e.nbf, &e.exp, &e.created, &e.updated, &e.contentType, &operations, &tags, &public); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal([]byte(operations), &e.operations), json.Unmarshal([]byte(tags), &e.tags), json.Unmarshal([]byte(public), &e.public)); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// find returns the version that the request names, or the latest one. The
// object must be deleted, or must not be.
func (q *request) find(deleted bool) (*entry, error) {
	where, args := latest, []any{q.name, deleted}
	if q.version != "" {
		if len(q.version) != 32 {
			return nil, q.missing(deleted)
		}
		where, args = " AND v.version=?", append(args, q.version)
	}
	found, err := q.entries(" AND o.name=? AND (o.deleted IS NOT NULL)=?"+where, args...)
	if err == nil && len(found) == 0 {
		err = q.missing(deleted)
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

func (q *request) missing(deleted bool) error {
	code, what := "SecretNotFound", "secret"
	if q.kind == "keys" {
		code, what = "KeyNotFound", "key"
	}
	if deleted {
		what = "deleted " + what
	}
	return &failure{status: 404, code: code, message: "A " + what + " with this name or version was not found in this key vault."}
}

// material reads the secret value or the private key of a version.
func (q *request) material(e *entry) ([]byte, error) {
	var out []byte
	err := q.tx.QueryRow("SELECT material FROM azure_keyvault_versions WHERE seq=?", e.seq).Scan(&out)
	return out, err
}

// room says where a new version goes: the object with this name, or 0 for a
// new object. It refuses a deleted object and one more than the bounds allow.
func (q *request) room() (int64, error) {
	found, err := q.entries(" AND o.name=?"+latest, q.name)
	if err != nil {
		return 0, err
	}
	count, args, limit, message := "SELECT count(*) FROM azure_keyvault_objects WHERE vault=? AND kind=?", []any{q.vault.key, q.kind}, maxObjects,
		"The simulator keeps at most %d "+q.kind+" in a vault, with the deleted ones. Purge one."
	object := int64(0)
	if len(found) > 0 {
		if found[0].deleted != nil {
			return 0, &failure{status: 409, code: "Conflict", inner: "ObjectIsDeletedButRecoverable", message: "An object with this name is deleted but recoverable. Its name can be used again after it was recovered or purged."}
		}
		object = found[0].object
		count, args, limit, message = "SELECT count(*) FROM azure_keyvault_versions WHERE object=?", []any{object}, maxVersions, "The simulator keeps at most %d versions of an object."
	}
	var n int
	if err := q.tx.QueryRow(count, args...).Scan(&n); err != nil {
		return 0, err
	}
	if n >= limit {
		return 0, full(fmt.Sprintf(message, limit))
	}
	return object, nil
}

// add stores a new version, which is then the latest one.
func (q *request) add(object int64, e *entry, material []byte) error {
	if object == 0 {
		saved, err := q.tx.Exec("INSERT INTO azure_keyvault_objects(vault,kind,name) VALUES(?,?,?)", q.vault.key, q.kind, q.name)
		if err == nil {
			object, err = saved.LastInsertId()
		}
		if err != nil {
			return err
		}
	}
	e.version, e.created, e.updated = newID(), q.now, q.now
	saved, err := q.tx.Exec("INSERT INTO azure_keyvault_versions(object,size,version,enabled,nbf,exp,created,updated,content_type,operations,tags,public,material) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		object, len(material)+e.bytes(), e.version, e.enabled, e.nbf, e.exp, e.created, e.updated, e.contentType, encode(e.operations), encode(e.tags), encode(e.public), material)
	if err != nil {
		return err
	}
	if e.seq, err = saved.LastInsertId(); err != nil {
		return err
	}
	// The object keeps the letter case of its first name.
	if err := q.tx.QueryRow("SELECT id,name FROM azure_keyvault_objects WHERE id=?", object).Scan(&e.object, &e.name); err != nil {
		return err
	}
	return q.withinBudget()
}

// save stores the changed attributes, tags, content type and key operations.
func (q *request) save(e *entry) error {
	e.updated = q.now
	if err := one(q.tx.Exec("UPDATE azure_keyvault_versions SET size=length(material)+?,enabled=?,nbf=?,exp=?,updated=?,content_type=?,operations=?,tags=? WHERE seq=?",
		e.bytes(), e.enabled, e.nbf, e.exp, e.updated, e.contentType, encode(e.operations), encode(e.tags), e.seq)); err != nil {
		return err
	}
	return q.withinBudget()
}

func (e *entry) bytes() int {
	n := rowBytes + len(encode(e.tags)) + len(encode(e.public))
	if e.contentType != nil {
		n += len(*e.contentType)
	}
	return n
}

// withinBudget refuses a write that takes the vault or all vaults over their
// budget. One vault cannot use up the budget of all. Its caller rolls back.
func (q *request) withinBudget() error {
	var here, all int64
	if err := q.tx.QueryRow(`SELECT coalesce(sum(v.size) FILTER (WHERE o.vault=?),0),coalesce(sum(v.size),0)
 FROM azure_keyvault_versions v JOIN azure_keyvault_objects o ON o.id=v.object`, q.vault.key).Scan(&here, &all); err != nil {
		return err
	}
	if here > maxVaultBytes || all > maxStoredBytes {
		return full("The simulator keeps at most 8 MiB in a vault and 32 MiB in all vaults, with the deleted objects.")
	}
	return nil
}

// attributes are those that a request can set. The others are only shown; they
// are accepted and ignored, so that a client can send back what it read.
type attributes struct {
	Enabled    *bool
	Nbf, Exp   *int64
	Exportable *bool

	Created, Updated, RecoverableDays *int64
	RecoveryLevel                     *string
}

// maxTime is the end of the year 9999.
const maxTime = 253402300799

// apply changes the attributes and tags that a request names, and no others.
// Tags are replaced as a whole.
func (q *request) apply(e *entry, a *attributes, tags map[string]*string) error {
	if a != nil {
		if a.Exportable != nil && (*a.Exportable || q.kind != "keys") {
			return bad("The simulator has no exportable keys.")
		}
		for _, at := range []*int64{a.Nbf, a.Exp} {
			if at != nil && (*at < 0 || *at > maxTime) {
				return bad("The times nbf and exp are seconds since 1970.")
			}
		}
		if a.Enabled != nil {
			e.enabled = *a.Enabled
		}
		if a.Nbf != nil {
			e.nbf = a.Nbf
		}
		if a.Exp != nil {
			e.exp = a.Exp
		}
	}
	if tags == nil {
		return nil
	}
	limit := 512
	if q.kind == "keys" {
		limit = 256
	}
	if len(tags) > maxTags {
		return bad("There are at most %d tags.", maxTags)
	}
	for name, value := range tags {
		if name == "" || value == nil || utf8.RuneCountInString(name) > limit || utf8.RuneCountInString(*value) > limit {
			return bad("The name and the value of a tag are texts of at most %d characters.", limit)
		}
	}
	e.tags = tags
	return nil
}

// level is the recovery level of the objects of the vault.
func (v vault) level() (string, int64) {
	if !v.soft {
		return "Purgeable", 0
	}
	level := "Recoverable"
	if v.days < 90 {
		level = "CustomizedRecoverable"
	}
	if !v.protected {
		level += "+Purgeable"
	}
	return level, v.days
}

// describe is a version as the protocol shows it. It holds no secret value and
// no key. Lists of objects have identifiers without a version.
func (q *request) describe(e *entry, versioned bool) map[string]any {
	level, days := q.vault.level()
	shown := map[string]any{"enabled": e.enabled, "created": e.created, "updated": e.updated, "recoveryLevel": level, "recoverableDays": days}
	for name, at := range map[string]*int64{"nbf": e.nbf, "exp": e.exp} {
		if at != nil {
			shown[name] = *at
		}
	}
	id, member := q.vault.url+"/"+q.kind+"/"+e.name, "id"
	if versioned {
		id += "/" + e.version
	}
	if q.kind == "keys" {
		member, shown["exportable"] = "kid", false
	}
	out := map[string]any{member: id, "attributes": shown}
	if len(e.tags) > 0 {
		out["tags"] = e.tags
	}
	if e.contentType != nil {
		out["contentType"] = *e.contentType
	}
	if e.deleted != nil {
		out["recoveryId"], out["deletedDate"], out["scheduledPurgeDate"] = q.vault.url+"/deleted"+q.kind+"/"+e.name, *e.deleted, *e.purge
	}
	return out
}

// bundle is the whole answer about one version: for a key with its public part,
// for a secret without its value.
func (q *request) bundle(e *entry) *response {
	out := q.describe(e, true)
	if q.kind == "keys" {
		key := maps.Clone(e.public)
		key["kid"], key["key_ops"] = out["kid"], e.operations
		delete(out, "kid")
		out["key"] = key
	}
	return &response{status: 200, body: out}
}

// pageOf answers with one page of versions in the order of the column. The link
// to the next page has the form of Azure, as every identifier has.
func (q *request) pageOf(column, where string, versioned bool, args ...any) (*response, error) {
	size, after := maxPage, int64(0)
	if text := q.query.Get("maxresults"); q.query.Has("maxresults") {
		n, err := strconv.Atoi(text)
		if err != nil || n < 1 || n > maxPage {
			return nil, bad("The query parameter maxresults is 1 to %d.", maxPage)
		}
		size = n
	}
	if text := q.query.Get("$skiptoken"); q.query.Has("$skiptoken") {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n < 0 {
			return nil, bad("The query parameter $skiptoken must be that of a nextLink.")
		}
		after = n
	}
	found, err := q.entries(where+" AND "+column+">? ORDER BY "+column+" LIMIT ?", append(args, after, size+1)...)
	if err != nil {
		return nil, err
	}
	items, next := []any{}, any(nil)
	for i, e := range found {
		if i == size {
			last := found[i-1].object
			path := q.Path
			if versioned {
				last, path = found[i-1].seq, "/"+q.kind+"/"+e.name+"/versions"
			}
			next = q.vault.url + path + "?" + url.Values{"api-version": {q.query.Get("api-version")}, "maxresults": {strconv.Itoa(size)}, "$skiptoken": {strconv.FormatInt(last, 10)}}.Encode()
			break
		}
		items = append(items, q.describe(e, versioned))
	}
	return &response{status: 200, body: map[string]any{"value": items, "nextLink": next}}, nil
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("a Key Vault row was not written")
	}
	return err
}

// encode never fails: it gets texts and lists and maps of them.
func encode(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}
