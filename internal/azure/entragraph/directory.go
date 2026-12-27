// Package entragraph runs one disposable directory for a local integration test.
// Its management authority and application access tokens are valid only here.
package entragraph

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	readApplications  = "9a5d68dd-52b0-4cc2-bd40-abcf44ac3a30"
	writeApplications = "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9"
	graphScope        = "https://graph.microsoft.com/.default"
	tokenLifetime     = 10 * time.Minute
)

// ApplicationRoleID resolves the explicit permission requested by the operator.
// There is no default permission.
func ApplicationRoleID(permission string) (string, bool) {
	switch permission {
	case "Application.Read.All":
		return readApplications, true
	case "Application.ReadWrite.All":
		return writeApplications, true
	default:
		return "", false
	}
}

func supportedRole(id string) bool {
	return id == readApplications || id == writeApplications
}

type application struct {
	ID, AppID, Name, TemplateID string
	Roles                       []applicationRole
	signOn
	settings
	assignmentGrant, userGrant            string
	organizationGrant, inviteGrant        string
	groupGrant                            string
	policyGrant, policyPermission, policy string
	principal                             string
	permission                            string
	assignmentID                          string
	secret                                [32]byte
	password                              map[string]any // what a reader sees of the secret
}

type grant struct {
	policy        string
	assign, users bool
	organization  bool
	invite        bool
	groups        bool
	client        string
	permission    string
	expires       time.Time
}

// Directory is scoped to one TLS listener. No Azure, ARM or AWS credentials are used.
type Directory struct {
	TenantID, GraphID string
	user              string
	db                *sql.DB
	generation        string
	admin             [32]byte
	mu                sync.Mutex
	policies          map[string]*mappingPolicy
	apps              map[string]*application
	grants            map[[32]byte]grant
	now               func() time.Time
	consent           func(application, permission string) // see ConsentTo
}

func id() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func credential() (string, [32]byte) {
	var b [32]byte
	rand.Read(b[:])
	s := hex.EncodeToString(b[:])
	return s, sha256.Sum256([]byte(s))
}

func New() (*Directory, string) {
	raw, digest := credential()
	return &Directory{user: id(), TenantID: id(), GraphID: id(), admin: digest, policies: make(map[string]*mappingPolicy), apps: map[string]*application{}, grants: map[[32]byte]grant{}, now: time.Now}, raw
}

func (d *Directory) byClient(client string) *application {
	for _, app := range d.apps {
		if app.AppID == client {
			return app
		}
	}
	return nil
}

// A directory role must be granted to a service principal before a client
// can obtain a scoped Graph token. An application never acquires admin rights.
func (d *Directory) issue(w http.ResponseWriter, data []byte) {
	fields, err := url.ParseQuery(string(data))
	if err != nil || len(fields) != 4 || fields.Get("grant_type") != "client_credentials" || fields.Get("scope") != graphScope || fields.Get("client_id") == "" || fields.Get("client_secret") == "" {
		respond(w, 400, map[string]string{"error": "invalid_request"})
		return
	}
	for _, values := range fields {
		if len(values) != 1 {
			respond(w, 400, map[string]string{"error": "invalid_request"})
			return
		}
	}
	app := d.byClient(fields.Get("client_id"))
	secret := sha256.Sum256([]byte(fields.Get("client_secret")))
	if app == nil || app.principal == "" || app.assignmentID == "" || !supportedRole(app.permission) ||
		subtle.ConstantTimeCompare(secret[:], app.secret[:]) != 1 {
		respond(w, 401, map[string]string{"error": "invalid_client"})
		return
	}
	now := d.now()
	for key, g := range d.grants {
		if !now.Before(g.expires) {
			delete(d.grants, key)
		}
	}
	if len(d.grants) >= 256 {
		respond(w, 429, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	token, hash := credential()
	d.grants[hash] = grant{users: app.userGrant != "", organization: app.organizationGrant != "", invite: app.inviteGrant != "", groups: app.groupGrant != "", policy: app.policyPermission, assign: app.assignmentGrant != "", client: app.ID, permission: app.permission, expires: now.Add(tokenLifetime)}
	respond(w, 200, map[string]any{"token_type": "Bearer", "expires_in": int(tokenLifetime.Seconds()), "access_token": token})
}

func (d *Directory) remove(object string) {
	delete(d.apps, object)
	for key, g := range d.grants {
		if g.client == object {
			delete(d.grants, key)
		}
	}
}
