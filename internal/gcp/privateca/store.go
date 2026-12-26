package privateca

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/material"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

const authorityKeys material.Table = "gcp_ca_keys"

// Documents are pools and templates. Times are microseconds. A chain is the
// certificates in DER, that of the authority first and the root last. All that
// belongs to an authority goes with its row.
var schema = `CREATE TABLE IF NOT EXISTS gcp_ca_documents(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, kind TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 spec TEXT NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, UNIQUE(project, kind, location, id));
CREATE TABLE IF NOT EXISTS gcp_ca_authorities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, pool INTEGER NOT NULL REFERENCES gcp_ca_documents(seq), id TEXT NOT NULL, spec TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('ENABLED','DISABLED','STAGED','AWAITING_USER_ACTIVATION','DELETED')),
 created INTEGER NOT NULL, updated INTEGER NOT NULL, deleted INTEGER, purge_at INTEGER, request BLOB, chain BLOB,
 issued INTEGER NOT NULL DEFAULT 0, last_crl INTEGER NOT NULL DEFAULT 0, UNIQUE(pool, id));
CREATE TABLE IF NOT EXISTS gcp_ca_certificates(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, authority INTEGER NOT NULL REFERENCES gcp_ca_authorities(seq) ON DELETE CASCADE,
 pool INTEGER NOT NULL, id TEXT NOT NULL, serial TEXT NOT NULL, spec TEXT NOT NULL, certificate BLOB NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, expires INTEGER NOT NULL, revoked INTEGER, reason TEXT, UNIQUE(pool, id));
CREATE INDEX IF NOT EXISTS gcp_ca_certificates_authority ON gcp_ca_certificates(authority);
CREATE TABLE IF NOT EXISTS gcp_ca_crls(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, authority INTEGER NOT NULL REFERENCES gcp_ca_authorities(seq) ON DELETE CASCADE,
 number INTEGER NOT NULL, list BLOB NOT NULL, created INTEGER NOT NULL, UNIQUE(authority, number));
CREATE TABLE IF NOT EXISTS gcp_ca_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, document TEXT NOT NULL,
 UNIQUE(project, location, id));
` + authorityKeys.Schema("gcp_ca_authorities")

// transact runs work after the authorities whose grace period has ended are
// gone. That is a transaction of its own: a refusal in work must not bring a key back.
func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	if err := material.Transact(ctx, e.db, e.settle); err != nil {
		return err
	}
	return material.Transact(ctx, e.db, work)
}

func (e *Engine) settle(tx *sql.Tx) error {
	_, err := tx.Exec("DELETE FROM gcp_ca_authorities WHERE purge_at<=?", e.config.Now().UnixMicro())
	return err
}

func at(micros int64) *rest.Time { return &rest.Time{Time: time.UnixMicro(micros)} }

// document is a stored pool or template.
type document struct {
	seq              int64
	location, id     string
	spec             []byte
	created, updated int64
}

func (e *Engine) readDocuments(tx *sql.Tx, k kind, where string, args ...any) ([]document, error) {
	rows, err := tx.Query("SELECT seq, location, id, spec, created, updated FROM gcp_ca_documents WHERE project=? AND kind=? "+where, append([]any{e.config.Project, k.collection}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []document{}
	for rows.Next() {
		var d document
		if err := rows.Scan(&d.seq, &d.location, &d.id, &d.spec, &d.created, &d.updated); err != nil {
			return nil, err
		}
		found = append(found, d)
	}
	return found, rows.Err()
}

func (e *Engine) document(tx *sql.Tx, k kind, location, id string) (document, error) {
	found, err := e.readDocuments(tx, k, "AND location=? AND id=?", location, id)
	if err != nil {
		return document{}, err
	}
	if len(found) == 0 {
		return document{}, rest.NotFound("Resource '%s' was not found.", e.name("locations", location, k.collection, id))
	}
	return found[0], nil
}

func (e *Engine) insertDocument(tx *sql.Tx, k kind, location, id string, message any, now time.Time) (document, error) {
	d := document{location: location, id: id, created: now.UnixMicro(), updated: now.UnixMicro()}
	stored, err := e.readDocuments(tx, k, "")
	if err != nil {
		return d, err
	}
	for _, other := range stored {
		if other.location == location && other.id == id {
			return d, rest.Exists("Resource '%s' already exists.", e.name("locations", location, k.collection, id))
		}
	}
	if len(stored) >= k.most {
		return d, rest.Exhausted("The simulator stores at most %d %s. Delete one first.", k.most, k.collection)
	}
	if d.spec, err = json.Marshal(message); err != nil {
		return d, err
	}
	_, err = tx.Exec("INSERT INTO gcp_ca_documents(project, kind, location, id, spec, created, updated) VALUES(?,?,?,?,?,?,?)", e.config.Project, k.collection, location, id, string(d.spec), d.created, d.updated)
	return d, err
}

// authority is a stored certificate authority with its pool.
type authority struct {
	seq, pool        int64
	location, poolID string
	id, state        string
	spec             certificateAuthority
	tier             tier
	publishes        bool
	created, updated int64
	deleted, purgeAt sql.NullInt64
	request          []byte
	chain            []*x509.Certificate // empty until it is activated
	issued, lastCRL  int
}

func (e *Engine) readAuthorities(tx *sql.Tx, where string, args ...any) ([]authority, error) {
	rows, err := tx.Query(`SELECT a.seq, d.seq, d.location, d.id, d.spec, a.id, a.state, a.spec, a.created, a.updated, a.deleted, a.purge_at, a.request, a.chain, a.issued, a.last_crl
 FROM gcp_ca_authorities a JOIN gcp_ca_documents d ON d.seq=a.pool WHERE d.project=? `+where, append([]any{e.config.Project}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []authority{}
	for rows.Next() {
		var a authority
		var pool caPool
		var poolSpec, spec, chain []byte
		if err := rows.Scan(&a.seq, &a.pool, &a.location, &a.poolID, &poolSpec, &a.id, &a.state, &spec, &a.created, &a.updated, &a.deleted, &a.purgeAt, &a.request, &chain, &a.issued, &a.lastCRL); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal(poolSpec, &pool), json.Unmarshal(spec, &a.spec)); err != nil {
			return nil, err
		}
		a.tier, a.publishes = pool.Tier, pool.PublishingOptions != nil && pool.PublishingOptions.PublishCRL
		if a.chain, err = x509.ParseCertificates(chain); err != nil {
			return nil, err
		}
		found = append(found, a)
	}
	return found, rows.Err()
}

// authority reads the one with these IDs in a path.
func (e *Engine) authority(tx *sql.Tx, ids []string) (authority, error) {
	found, err := e.readAuthorities(tx, "AND d.location=? AND d.id=? AND a.id=?", ids[0], ids[1], ids[2])
	if err != nil {
		return authority{}, err
	}
	if len(found) == 0 {
		return authority{}, rest.NotFound("Resource '%s' was not found.", e.authorityName(ids[0], ids[1], ids[2]))
	}
	return found[0], nil
}

func (e *Engine) authorityName(location, pool, id string) string {
	return e.name("locations", location, "caPools", pool, "certificateAuthorities", id)
}

// save writes what can change of an authority.
func (a *authority) save(tx *sql.Tx) error {
	spec, err := json.Marshal(a.spec)
	if err != nil {
		return err
	}
	var chain []byte
	for _, cert := range a.chain {
		chain = append(chain, cert.Raw...)
	}
	_, err = tx.Exec("UPDATE gcp_ca_authorities SET spec=?, state=?, updated=?, deleted=?, purge_at=?, chain=?, issued=?, last_crl=? WHERE seq=?",
		string(spec), a.state, a.updated, a.deleted, a.purgeAt, chain, a.issued, a.lastCRL, a.seq)
	return err
}

func (a *authority) signer(tx *sql.Tx) (crypto.Signer, error) {
	raw, err := authorityKeys.Get(tx, a.seq)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKCS8PrivateKey(raw)
	if err != nil {
		return nil, err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, errors.New("the material is not that of a private key")
	}
	return signer, nil
}

const typeName = "type.googleapis.com/google.cloud.security.privateca.v1."

// typed is a message as protobuf JSON writes it in an Any.
func typed(name string, message any) (map[string]any, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["@type"] = name
	return fields, nil
}

// operate runs a change whose API method returns a long-running operation. Here
// it is done at once. work returns the name of its target and the new state of
// it, or nil after the target is gone.
func (e *Engine) operate(q *rest.Request, verb string, work func(*sql.Tx) (string, any, error)) (any, error) {
	var operation map[string]any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		target, reply, err := work(tx)
		if err != nil {
			return err
		}
		name := "type.googleapis.com/google.protobuf.Empty"
		switch reply.(type) {
		case *caPool:
			name = typeName + "CaPool"
		case *certificateTemplate:
			name = typeName + "CertificateTemplate"
		case *certificateAuthority:
			name = typeName + "CertificateAuthority"
		default:
			reply = struct{}{}
		}
		response, err := typed(name, reply)
		if err != nil {
			return err
		}
		id := "operation-" + rand.Text()
		operation = map[string]any{"name": e.name("locations", q.IDs[0], "operations", id), "done": true, "response": response,
			"metadata": map[string]any{"@type": typeName + "OperationMetadata", "createTime": rest.Stamp(q.Now), "endTime": rest.Stamp(q.Now), "target": target, "verb": verb, "apiVersion": "v1"}}
		document, err := json.Marshal(operation)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO gcp_ca_operations(project, location, id, document) VALUES(?,?,?,?)", e.config.Project, q.IDs[0], id, string(document)); err != nil {
			return err
		}
		return retention.Newest(tx, "gcp_ca_operations", e.config.Project, keptOperations, "1")
	})
	return operation, err
}

type operation struct {
	id       string
	document json.RawMessage
}

func (e *Engine) readOperations(q *rest.Request) ([]operation, error) {
	found := []operation{}
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id, document FROM gcp_ca_operations WHERE project=? AND location=? ORDER BY id", e.config.Project, q.IDs[0])
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o operation
			var document []byte
			if err := rows.Scan(&o.id, &document); err != nil {
				return err
			}
			o.document = document
			found = append(found, o)
		}
		return rows.Err()
	})
	return found, err
}

func (e *Engine) getOperation(q *rest.Request) (any, error) {
	all, err := e.readOperations(q)
	if err != nil {
		return nil, err
	}
	for _, o := range all {
		if o.id == q.IDs[1] {
			return o.document, nil
		}
	}
	return nil, rest.NotFound("Resource '%s' was not found.", e.name("locations", q.IDs[0], "operations", q.IDs[1]))
}

func (e *Engine) listOperations(q *rest.Request) (any, error) {
	all, err := e.readOperations(q)
	if err != nil {
		return nil, err
	}
	return listOf(q, "operations", all, func(o operation) string { return o.id }, func(o operation) (any, error) { return o.document, nil })
}

// listOf is the reply of a list method that shows an item in another form than
// it is stored.
func listOf[T any](q *rest.Request, member string, all []T, id func(T) string, show func(T) (any, error)) (any, error) {
	page, next, err := rest.Page(q, member, maxPage, all, id)
	if err != nil {
		return nil, err
	}
	reply := map[string]any{}
	if len(page) > 0 {
		items := []any{}
		for _, item := range page {
			shown, err := show(item)
			if err != nil {
				return nil, err
			}
			items = append(items, shown)
		}
		reply[member] = items
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, nil
}
