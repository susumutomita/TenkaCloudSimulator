// Package keyvault serves the data plane of Azure Key Vault: the secrets and
// the software keys of the vaults that the resource catalog holds. Only the
// configured local owner may call it. No Microsoft Entra token, role or access
// policy is checked.
//
// Secret values and private keys lie unencrypted in the state file of the
// simulator. They are in no error, no log and no list.
package keyvault

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// ResourceType is the type of a vault in the resource catalog.
const ResourceType = "Microsoft.KeyVault/vaults"

// APIVersion is the newest served version of the protocol.
const APIVersion = "2026-04-01"

// versions are the served versions. Their operations and members are the same
// here: they differ in certificates, symmetric keys and external keys only.
var versions = []string{APIVersion, "2025-07-01", "7.6"}

// maxRequest holds a secret and its tags of the largest size in the longest
// JSON spelling.
const maxRequest = 256 << 10

// Config names the owner, and how a vault is found in the resource catalog.
type Config = dataplane.Config

// Handler serves the vaults below "/<vault>/".
type Handler struct {
	db  *sql.DB
	cfg Config
	// making is held while a key is made, so that one core at most does it.
	making chan struct{}
}

// New creates the tables. The tables of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err == nil && cfg.Resource == nil {
		err = errors.New("the vaults of Key Vault are in the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err == nil {
		_, err = db.Exec(expire, cfg.Now().Unix())
	}
	return &Handler{db, cfg, make(chan struct{}, 1)}, err
}

// failure is an answer other than success. Its message never holds a part of a
// request body.
type failure struct {
	status               int
	code, inner, message string
	challenge            string
}

func (f *failure) Error() string { return f.code + ": " + f.message }

func bad(format string, args ...any) error {
	return &failure{status: 400, code: "BadParameter", message: fmt.Sprintf(format, args...)}
}

func forbidden(inner, message string) error {
	return &failure{status: 403, code: "Forbidden", inner: inner, message: message}
}

func full(message string) error {
	return &failure{status: 409, code: "QuotaExceeded", message: message}
}

// failureOf turns every other error into a failure of the simulator, without
// its text. A failure of the storage is never "not found".
func failureOf(err error) *failure {
	var f *failure
	switch {
	case errors.As(err, &f):
		return f
	case errors.Is(err, dataplane.ErrTooLarge):
		return &failure{status: 413, code: "RequestEntityTooLarge", message: "The request body is too large."}
	}
	return &failure{status: 500, code: "InternalServerError", message: "Local storage operation failed."}
}

// request is one operation in its transaction.
type request struct {
	*operation
	tx            *sql.Tx
	vault         vault
	kind          string // "secrets" or "keys"
	name, version string // the version is "" for the latest one
	query         url.Values
	body          []byte
	now           int64
	made          *madeKey
}

type response struct {
	status int
	body   any
	// finish makes the body after the transaction. Work with a key belongs
	// there: the one connection to the state file must not wait for it.
	finish func() (map[string]any, error)
}

type operation struct {
	dataplane.Operation
	run func(*request) (*response, error)
}

// vault is a vault of the resource catalog, with the settings that its data
// plane follows.
type vault struct {
	key, url  string
	soft      bool // deleted objects are kept
	protected bool // and cannot be purged
	days      int64
	tenant    string
}

func newVault(key, name string, document map[string]any) (vault, error) {
	var stored struct {
		Properties struct {
			TenantID                  string
			EnableSoftDelete          *bool
			SoftDeleteRetentionInDays *int64
			EnablePurgeProtection     bool
		}
	}
	data, err := json.Marshal(document)
	if err == nil {
		err = json.Unmarshal(data, &stored)
	}
	p := stored.Properties
	v := vault{key: key, url: "https://" + strings.ToLower(name) + ".vault.azure.net", soft: true, protected: p.EnablePurgeProtection, days: 90, tenant: p.TenantID}
	// An earlier version stored vaults with purge protection and without soft
	// delete. The protection counts.
	if p.EnableSoftDelete != nil && !v.protected {
		v.soft = *p.EnableSoftDelete
	}
	if p.SoftDeleteRetentionInDays != nil {
		v.days = *p.SoftDeleteRetentionInDays
	}
	return v, err
}

var (
	secretExample = map[string]any{"value": "dummy value", "contentType": "text/plain", "tags": map[string]any{"env": "test"}}
	updateExample = map[string]any{"attributes": map[string]any{"enabled": false}}
	cipherExample = map[string]any{"alg": "RSA-OAEP-256", "value": "ZHVtbXk"}
	digestExample = "n4bQgYhMfWWaL-qgxVrQFaO_TxsrC4Is0V1sFbDwCgg"
	page          = []string{"maxresults", "$skiptoken"}
)

// operations are the served operations, by their names in the official
// specification. A literal part of a path stands before a name in braces.
var operations = []operation{
	{dataplane.Operation{ID: "GetSecrets", Method: "GET", Path: "/secrets", Query: page}, (*request).list},
	{dataplane.Operation{ID: "SetSecret", Method: "PUT", Path: "/secrets/{secret-name}", Body: secretExample}, (*request).setSecret},
	{dataplane.Operation{ID: "DeleteSecret", Method: "DELETE", Path: "/secrets/{secret-name}"}, (*request).remove},
	{dataplane.Operation{ID: "GetSecretVersions", Method: "GET", Path: "/secrets/{secret-name}/versions", Query: page}, (*request).listVersions},
	{dataplane.Operation{ID: "GetSecret", Method: "GET", Path: "/secrets/{secret-name}/{secret-version}"}, (*request).getSecret},
	{dataplane.Operation{ID: "UpdateSecret", Method: "PATCH", Path: "/secrets/{secret-name}/{secret-version}", Body: updateExample}, (*request).update},
	{dataplane.Operation{ID: "GetDeletedSecrets", Method: "GET", Path: "/deletedsecrets", Query: page}, (*request).list},
	{dataplane.Operation{ID: "GetDeletedSecret", Method: "GET", Path: "/deletedsecrets/{secret-name}"}, (*request).getDeleted},
	{dataplane.Operation{ID: "PurgeDeletedSecret", Method: "DELETE", Path: "/deletedsecrets/{secret-name}"}, (*request).purge},
	{dataplane.Operation{ID: "RecoverDeletedSecret", Method: "POST", Path: "/deletedsecrets/{secret-name}/recover"}, (*request).restore},

	{dataplane.Operation{ID: "GetKeys", Method: "GET", Path: "/keys", Query: page}, (*request).list},
	{dataplane.Operation{ID: "ImportKey", Method: "PUT", Path: "/keys/{key-name}",
		Body: map[string]any{"key": map[string]any{"kty": "EC", "crv": "P-256", "x": "", "y": "", "d": ""}}}, (*request).importKey},
	{dataplane.Operation{ID: "DeleteKey", Method: "DELETE", Path: "/keys/{key-name}"}, (*request).remove},
	{dataplane.Operation{ID: "CreateKey", Method: "POST", Path: "/keys/{key-name}/create", Body: map[string]any{"kty": "RSA", "key_size": 2048}}, (*request).createKey},
	{dataplane.Operation{ID: "RotateKey", Method: "POST", Path: "/keys/{key-name}/rotate"}, (*request).rotate},
	{dataplane.Operation{ID: "GetKeyVersions", Method: "GET", Path: "/keys/{key-name}/versions", Query: page}, (*request).listVersions},
	{dataplane.Operation{ID: "GetKeyRotationPolicy", Method: "GET", Path: "/keys/{key-name}/rotationpolicy"}, nil},
	{dataplane.Operation{ID: "UpdateKeyRotationPolicy", Method: "PUT", Path: "/keys/{key-name}/rotationpolicy"}, nil},
	{dataplane.Operation{ID: "GetKeyAttestation", Method: "GET", Path: "/keys/{key-name}/{key-version}/attestation"}, nil},
	{dataplane.Operation{ID: "GetKey", Method: "GET", Path: "/keys/{key-name}/{key-version}"}, (*request).getKey},
	{dataplane.Operation{ID: "UpdateKey", Method: "PATCH", Path: "/keys/{key-name}/{key-version}", Body: updateExample}, (*request).update},
	{dataplane.Operation{ID: "encrypt", Method: "POST", Path: "/keys/{key-name}/{key-version}/encrypt", Body: cipherExample}, (*request).use},
	{dataplane.Operation{ID: "decrypt", Method: "POST", Path: "/keys/{key-name}/{key-version}/decrypt", Body: cipherExample}, (*request).use},
	{dataplane.Operation{ID: "sign", Method: "POST", Path: "/keys/{key-name}/{key-version}/sign", Body: map[string]any{"alg": "RS256", "value": digestExample}}, (*request).use},
	{dataplane.Operation{ID: "verify", Method: "POST", Path: "/keys/{key-name}/{key-version}/verify", Body: map[string]any{"alg": "RS256", "digest": digestExample, "value": ""}}, (*request).use},
	{dataplane.Operation{ID: "wrapKey", Method: "POST", Path: "/keys/{key-name}/{key-version}/wrapkey", Body: cipherExample}, (*request).use},
	{dataplane.Operation{ID: "unwrapKey", Method: "POST", Path: "/keys/{key-name}/{key-version}/unwrapkey", Body: cipherExample}, (*request).use},
	{dataplane.Operation{ID: "GetDeletedKeys", Method: "GET", Path: "/deletedkeys", Query: page}, (*request).list},
	{dataplane.Operation{ID: "GetDeletedKey", Method: "GET", Path: "/deletedkeys/{key-name}"}, (*request).getDeleted},
	{dataplane.Operation{ID: "PurgeDeletedKey", Method: "DELETE", Path: "/deletedkeys/{key-name}"}, (*request).purge},
	{dataplane.Operation{ID: "RecoverDeletedKey", Method: "POST", Path: "/deletedkeys/{key-name}/recover"}, (*request).restore},

	// These are refused by their names. A backup holds key material in a form
	// that only Azure can protect, and the others need an HSM or a schedule.
	{dataplane.Operation{ID: "RestoreSecret", Method: "POST", Path: "/secrets/restore"}, nil},
	{dataplane.Operation{ID: "BackupSecret", Method: "POST", Path: "/secrets/{secret-name}/backup"}, nil},
	{dataplane.Operation{ID: "RestoreKey", Method: "POST", Path: "/keys/restore"}, nil},
	{dataplane.Operation{ID: "BackupKey", Method: "POST", Path: "/keys/{key-name}/backup"}, nil},
	{dataplane.Operation{ID: "release", Method: "POST", Path: "/keys/{key-name}/{key-version}/release"}, nil},
	{dataplane.Operation{ID: "securewrapkey", Method: "POST", Path: "/keys/{key-name}/{key-version}/securewrapkey"}, nil},
	{dataplane.Operation{ID: "secureunwrapkey", Method: "POST", Path: "/keys/{key-name}/{key-version}/secureunwrapkey"}, nil},
	{dataplane.Operation{ID: "GetRandomBytes", Method: "POST", Path: "/rng"}, nil},
}

// Reference is the OpenAPI document of the operations, for a vault below base.
func Reference(base string) map[string]any {
	list := []dataplane.Operation{}
	for _, o := range operations {
		if o.run != nil {
			o.Query = append([]string{"api-version"}, o.Query...)
			list = append(list, o.Operation)
		}
	}
	return dataplane.Reference("Key Vault", APIVersion, base+"/{vault}",
		"Send api-version="+APIVersion+". Replace {vault} with the name of a key vault that was created through Azure Resource Manager. Use dummy values only: secrets and private keys are stored without encryption.", list)
}

// Operations are the names of the served operations.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		if o.run != nil {
			names = append(names, o.ID)
		}
	}
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("x-ms-request-id", newID())
	header.Set("Cache-Control", "no-store")
	header.Set("X-Simulator-Encryption", "none")
	out, err := h.serve(r)
	if err != nil {
		f := failureOf(err)
		if f.challenge != "" {
			header.Set("WWW-Authenticate", f.challenge)
		}
		body := map[string]any{"code": f.code, "message": f.message}
		if f.inner != "" {
			body["innererror"] = map[string]any{"code": f.inner}
		}
		out = &response{status: f.status, body: map[string]any{"error": body}}
	}
	if out.body != nil {
		header.Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(out.status)
	if out.body != nil {
		_ = json.NewEncoder(w).Encode(out.body)
	}
}

func (h *Handler) serve(r *http.Request) (*response, error) {
	if status := h.cfg.Refused(r); status != 0 {
		code := "Forbidden"
		if status == http.StatusUnauthorized {
			code = "Unauthorized"
		}
		return nil, &failure{status: status, code: code, message: "Only the configured local Azure owner may use the vaults."}
	}
	name, q, err := route(r)
	if err != nil {
		return nil, err
	}
	if q.body, err = dataplane.Body(r, maxRequest); err != nil {
		return nil, err
	}
	switch {
	case len(q.body) > 0 && q.Body == nil:
		return nil, bad("The operation %s has no request body.", q.ID)
	case len(q.body) > 0 && !strings.Contains(r.Header.Get("Content-Type"), "json"):
		return nil, &failure{status: 415, code: "UnsupportedMediaType", message: "The request body must be JSON."}
	}
	// This is not a part of the operation, which can be refused and undone.
	q.now = h.cfg.Now().Unix()
	if _, err := h.db.ExecContext(r.Context(), expire, q.now); err != nil {
		return nil, err
	}
	// An operation that needs a new key ends without an effect and says which.
	// The key is made outside of a transaction, because that can take seconds,
	// and the operation runs again. A second change of the wish is a race.
	for range 3 {
		out, err := h.attempt(r, name, q)
		var wanted keySource
		if !errors.As(err, &wanted) {
			return out, err
		}
		if q.made, err = h.makeKey(r.Context(), wanted); err != nil {
			return nil, err
		}
	}
	return nil, &failure{status: 409, code: "Conflict", message: "The key was changed by another request."}
}

func (h *Handler) attempt(r *http.Request, name string, q *request) (*response, error) {
	var err error
	if q.tx, err = h.db.BeginTx(r.Context(), nil); err != nil {
		return nil, err
	}
	defer q.tx.Rollback()
	key, document, err := h.cfg.Resource(q.tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		err = &failure{status: 404, code: "VaultNotFound", message: "There is no such key vault. Create it through Azure Resource Manager as " + ResourceType + "."}
	}
	if err == nil {
		q.vault, err = newVault(key, name, document)
	}
	if err != nil {
		return nil, err
	}
	switch private, firewall := dataplane.Network(document); {
	case private:
		return nil, forbidden("ForbiddenByConnection", "Public network access is disabled and request is not from a trusted service nor via an approved private link.")
	case firewall:
		return nil, forbidden("ForbiddenByFirewall", "Client address is not authorized and caller is not a trusted service.")
	}
	// The official clients first send a request without its body and expect the
	// challenge of Key Vault. It names no sign-in service that exists. The
	// token that they send afterwards is not read.
	if len(q.body) == 0 && q.Body != nil && r.Header.Get("Authorization") == "" {
		return nil, &failure{status: 401, code: "Unauthorized", message: "The request has no body and no bearer token.",
			challenge: fmt.Sprintf(`Bearer authorization="https://login.invalid/%s", resource="https://vault.azure.net"`, q.vault.tenant)}
	}
	out, err := q.run(q)
	if err != nil {
		return nil, err
	}
	if err = q.tx.Commit(); err == nil && out.finish != nil {
		out.body, err = out.finish()
	}
	return out, err
}

var nameForm = regexp.MustCompile(`^[0-9A-Za-z-]{1,127}$`)

// route finds the vault and the operation of a request and checks its query.
func route(r *http.Request) (string, *request, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i := range parts {
		part, err := url.PathUnescape(parts[i])
		if err != nil {
			return "", nil, bad("The path cannot be read.")
		}
		parts[i] = part
	}
	vault, parts := parts[0], parts[1:]
	q, known := &request{}, false
	for i := range operations {
		if o := &operations[i]; q.match(strings.Split(o.Path, "/")[1:], parts) {
			if known = true; o.Method == r.Method {
				q.operation = o
				break
			}
		}
	}
	switch {
	case !known && len(parts) > 0 && slices.Contains([]string{"certificates", "deletedcertificates", "storage", "deletedstorage"}, strings.ToLower(parts[0])):
		return "", nil, &failure{status: 501, code: "NotImplemented", message: "The simulator has no certificates and no storage account keys."}
	case !known:
		return "", nil, &failure{status: 404, code: "NotFound", message: "There is no such operation."}
	case q.operation == nil:
		return "", nil, &failure{status: 405, code: "MethodNotAllowed", message: "The method is not allowed here."}
	case q.run == nil:
		return "", nil, &failure{status: 501, code: "NotImplemented", message: "The simulator does not have the operation " + q.ID + "."}
	case strings.Contains(q.Path, "-name}") && !nameForm.MatchString(q.name):
		return "", nil, bad("A name has 1 to 127 letters, digits and hyphens.")
	}
	q.kind = "secrets"
	if strings.Contains(q.Path, "keys") {
		q.kind = "keys"
	}
	var err error
	if q.query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
		return "", nil, bad("The query cannot be read.")
	}
	for name, values := range q.query {
		if len(values) != 1 || name != "api-version" && !slices.Contains(q.Query, name) {
			return "", nil, bad("The operation %s does not have one of the query parameters, or it is given twice.", q.ID)
		}
	}
	if !slices.Contains(versions, q.query.Get("api-version")) {
		return "", nil, bad("The query parameter api-version must be one of %s.", strings.Join(versions, ", "))
	}
	return vault, q, nil
}

// match compares a path with that of an operation. The version can be missing
// or empty. The other parts of an identifier have no letter case.
func (q *request) match(pattern, parts []string) bool {
	if at := slices.IndexFunc(pattern, func(word string) bool { return strings.HasSuffix(word, "-version}") }); at >= 0 && len(parts) == len(pattern)-1 {
		parts = slices.Insert(slices.Clone(parts), at, "")
	}
	if len(parts) != len(pattern) {
		return false
	}
	name, version := "", ""
	for i, word := range pattern {
		switch {
		case strings.HasSuffix(word, "-name}"):
			name = parts[i]
		case strings.HasSuffix(word, "-version}"):
			version = strings.ToLower(parts[i])
		case !strings.EqualFold(word, parts[i]):
			return false
		}
	}
	q.name, q.version = name, version
	return true
}

// maxWait ends before the server gives up on the response, so that no key is
// stored whose creator got no answer.
var maxWait = 10 * time.Second

// makeKey makes or reads a new key, one at a time.
func (h *Handler) makeKey(ctx context.Context, source keySource) (*madeKey, error) {
	select {
	case h.making <- struct{}{}:
		defer func() { <-h.making }()
	case <-time.After(maxWait):
		return nil, &failure{status: http.StatusTooManyRequests, code: "Throttled", message: "The simulator makes one key at a time. Try again later."}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	key, err := source.generate()
	if err != nil {
		return nil, err
	}
	return newMadeKey(source, key)
}

// newID is a new version or request identifier.
func newID() string {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return fmt.Sprintf("%x", id)
}
