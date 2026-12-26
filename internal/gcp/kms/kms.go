// Package kms serves a bounded native subset of the Cloud KMS v1 API. Keys are
// real: what one encrypts only it decrypts, and other tools verify its
// signatures. Their material is plaintext in the state file, as in a software
// emulator, and leaves the file when a version is destroyed.
package kms

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/material"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/cloudkms/v1/"

// Documented limits: https://docs.cloud.google.com/kms/quotas and the reference
// of the messages.
const (
	maxData           = 64 << 10 // of a plaintext, additional data or data to sign
	minRotation       = 24 * time.Hour
	maxRotation       = 876_000 * time.Hour
	minDestroyDelay   = 24 * time.Hour
	maxDestroyDelay   = 120 * 24 * time.Hour
	usualDestroyDelay = 30 * 24 * time.Hour
)

// Local bounds. The simulator does not delete key rings and keys, so theirs leave room.
const (
	maxRings        = 100
	maxKeys         = 1000
	maxLive         = 2000 // versions with material
	maxKeyLive      = 100  // the same of one key
	keptNumbers     = 1000 // behind the newest version of a key, in which its destroyed versions stay listed
	maxPage         = 1000
	maxResourceBody = 32 << 10
	maxDataBody     = 256 << 10 // two texts of maxData in base64
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Engine serves the API.
type Engine struct {
	db     *sql.DB
	config Config
	api    rest.API
	line   material.Line
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}$`)
var validNumber = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

// New prepares the tables and destroys the material that became due while the
// simulator did not run.
func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config, line: material.NewLine()}
	const why = "The simulator does not serve this method: it has no hardware, imported or external keys."
	const removal = "The simulator does not delete key rings, keys and versions. Destroy a version to erase its material."
	e.api = rest.API{Name: "Cloud KMS", Prefix: Prefix, Methods: e.methods(),
		Config: rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now},
		ValidID: func(collection, id string) bool {
			if collection == "cryptoKeyVersions" {
				return len(id) <= 9 && validNumber.MatchString(id)
			}
			return len(id) <= 63 && validID.MatchString(id)
		},
		Unserved: map[string]string{
			"POST locations/*:generateRandomBytes": "The simulator does not serve this method: Cloud KMS makes these bytes in hardware only, which the simulator does not have.",
			"POST " + versions + ":import":         why,
			"POST " + versions + "/*:decapsulate":  "The simulator has no keys for key encapsulation.",
			"POST " + rings + "/*/importJobs":      why,
			"GET " + rings + "/*/importJobs":       why,
			"POST locations/*/ekmConnections":      why,
			"GET locations/*/ekmConnections":       why,
			"DELETE " + rings + "/*":               removal,
			"DELETE " + keys + "/*":                removal,
			"DELETE " + versions + "/*":            removal,
		}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	return e, material.Transact(context.Background(), db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		return e.settle(tx)
	})
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.api.ServeHTTP(w, r) }

// Methods lists the served methods. Encrypt has two paths.
func Methods() []string {
	api := rest.API{Methods: (&Engine{}).methods()}
	return slices.Compact(api.IDs())
}

const (
	rings    = "locations/*/keyRings"
	keys     = rings + "/*/cryptoKeys"
	versions = keys + "/*/cryptoKeyVersions"
)

func (e *Engine) methods() map[string]rest.Method {
	method := func(id, permission string, body int64, serve func(*rest.Request) (any, error), query ...string) rest.Method {
		return rest.Method{ID: "projects.locations.keyRings." + id, Permission: "cloudkms." + permission, Body: body, Serve: serve, Query: query}
	}
	const key, version = "cryptoKeys.", "cryptoKeys.cryptoKeyVersions."
	const encrypt, decrypt, sign = "cryptoKeyVersions.useToEncrypt", "cryptoKeyVersions.useToDecrypt", "cryptoKeyVersions.useToSign"
	return map[string]rest.Method{
		"POST " + rings:        method("create", "keyRings.create", maxResourceBody, e.createRing, "keyRingId"),
		"GET " + rings + "/*":  method("get", "keyRings.get", 0, e.getRing),
		"GET " + rings:         method("list", "keyRings.list", 0, e.listRings, "pageSize", "pageToken"),
		"POST " + keys:         method(key+"create", "cryptoKeys.create", maxResourceBody, e.createKey, "cryptoKeyId", "skipInitialVersionCreation"),
		"GET " + keys + "/*":   method(key+"get", "cryptoKeys.get", 0, e.getKey),
		"GET " + keys:          method(key+"list", "cryptoKeys.list", 0, e.listKeys, "pageSize", "pageToken"),
		"PATCH " + keys + "/*": method(key+"patch", "cryptoKeys.update", maxResourceBody, e.patchKey, "updateMask"),
		"POST " + keys + "/*:updatePrimaryVersion":  method(key+"updatePrimaryVersion", "cryptoKeys.update", maxResourceBody, e.updatePrimary),
		"POST " + keys + "/*:encrypt":               method(key+"encrypt", encrypt, maxDataBody, e.encrypt),
		"POST " + versions + "/*:encrypt":           method(key+"encrypt", encrypt, maxDataBody, e.encrypt),
		"POST " + keys + "/*:decrypt":               method(key+"decrypt", decrypt, maxDataBody, e.decrypt),
		"POST " + versions:                          method(version+"create", "cryptoKeyVersions.create", maxResourceBody, e.createVersion),
		"GET " + versions + "/*":                    method(version+"get", "cryptoKeyVersions.get", 0, e.getVersion),
		"GET " + versions:                           method(version+"list", "cryptoKeyVersions.list", 0, e.listVersions, "pageSize", "pageToken"),
		"PATCH " + versions + "/*":                  method(version+"patch", "cryptoKeyVersions.update", maxResourceBody, e.patchVersion, "updateMask"),
		"POST " + versions + "/*:destroy":           method(version+"destroy", "cryptoKeyVersions.destroy", maxResourceBody, e.destroyVersion),
		"POST " + versions + "/*:restore":           method(version+"restore", "cryptoKeyVersions.restore", maxResourceBody, e.restoreVersion),
		"GET " + versions + "/*/publicKey":          method(version+"getPublicKey", "cryptoKeyVersions.viewPublicKey", 0, e.getPublicKey, "publicKeyFormat"),
		"POST " + versions + "/*:asymmetricSign":    method(version+"asymmetricSign", sign, maxDataBody, e.asymmetricSign),
		"POST " + versions + "/*:asymmetricDecrypt": method(version+"asymmetricDecrypt", decrypt, maxDataBody, e.asymmetricDecrypt),
		"POST " + versions + "/*:macSign":           method(version+"macSign", sign, maxDataBody, e.macSign),
		"POST " + versions + "/*:macVerify":         method(version+"macVerify", "cryptoKeyVersions.useToVerify", maxDataBody, e.macVerify),
		"POST " + versions + "/*:rawEncrypt":        method(version+"rawEncrypt", encrypt, maxDataBody, e.rawEncrypt),
		"POST " + versions + "/*:rawDecrypt":        method(version+"rawDecrypt", decrypt, maxDataBody, e.rawDecrypt),
	}
}
