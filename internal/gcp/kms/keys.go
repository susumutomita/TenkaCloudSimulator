package kms

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The messages have the output-only members too: a client may send a resource
// back as it got it. They are not read.
type cryptoKey struct {
	Name                     string            `json:"name,omitempty"`
	Primary                  *cryptoKeyVersion `json:"primary,omitempty"`
	Purpose                  purpose           `json:"purpose,omitempty"`
	CreateTime               *rest.Time        `json:"createTime,omitempty"`
	NextRotationTime         *rest.Time        `json:"nextRotationTime,omitempty"`
	RotationPeriod           *rest.Duration    `json:"rotationPeriod,omitempty"`
	VersionTemplate          versionTemplate   `json:"versionTemplate"`
	Labels                   rest.Labels       `json:"labels,omitempty"`
	DestroyScheduledDuration *rest.Duration    `json:"destroyScheduledDuration,omitempty"`
}

type versionTemplate struct {
	ProtectionLevel protection    `json:"protectionLevel,omitempty"`
	Algorithm       algorithmName `json:"algorithm,omitempty"`
}

type cryptoKeyVersion struct {
	Name             string        `json:"name,omitempty"`
	State            versionState  `json:"state,omitempty"`
	ProtectionLevel  protection    `json:"protectionLevel,omitempty"`
	Algorithm        algorithmName `json:"algorithm,omitempty"`
	CreateTime       *rest.Time    `json:"createTime,omitempty"`
	GenerateTime     *rest.Time    `json:"generateTime,omitempty"`
	DestroyTime      *rest.Time    `json:"destroyTime,omitempty"`
	DestroyEventTime *rest.Time    `json:"destroyEventTime,omitempty"`
}

// The enums of Cloud KMS leave out numbers, so rest.Enum cannot read them.
type (
	purpose       string
	protection    string
	algorithmName string
	versionState  string
)

const software = "SOFTWARE"

func (a algorithmName) name() string { return string(a) }

func (p *purpose) UnmarshalJSON(raw []byte) error {
	return readEnum(raw, (*string)(p), map[string]int{"ENCRYPT_DECRYPT": 1, "ASYMMETRIC_SIGN": 5, "ASYMMETRIC_DECRYPT": 6, "RAW_ENCRYPT_DECRYPT": 7, "MAC": 9},
		"The simulator does not have this purpose of a key. It has ENCRYPT_DECRYPT, ASYMMETRIC_SIGN, ASYMMETRIC_DECRYPT, RAW_ENCRYPT_DECRYPT and MAC.")
}

func (p *protection) UnmarshalJSON(raw []byte) error {
	return readEnum(raw, (*string)(p), map[string]int{software: 1}, "The simulator has keys of the protection level SOFTWARE only: it has no hardware and reaches no external key manager.")
}

func (a *algorithmName) UnmarshalJSON(raw []byte) error {
	numbers := map[string]int{}
	for name, algorithm := range algorithms {
		numbers[name] = algorithm.number
	}
	return readEnum(raw, (*string)(a), numbers, "The simulator does not have this algorithm. It has GOOGLE_SYMMETRIC_ENCRYPTION, AES_128_GCM, AES_256_GCM, EC_SIGN_P256_SHA256, EC_SIGN_P384_SHA384, EC_SIGN_ED25519, HMAC and the RSA algorithms.")
}

func (s *versionState) UnmarshalJSON(raw []byte) error {
	return readEnum(raw, (*string)(s), map[string]int{"ENABLED": 1, "DISABLED": 2, "DESTROYED": 3, "DESTROY_SCHEDULED": 4, "PENDING_GENERATION": 5}, "The state of a version is not one that the simulator knows.")
}

// readEnum reads a value as its name or number. The unspecified one is empty.
func readEnum(raw []byte, to *string, numbers map[string]int, refusal string) error {
	text := string(raw)
	if text == "null" || text == "0" {
		return nil
	}
	for name, number := range numbers {
		if text == `"`+name+`"` || text == fmt.Sprint(number) {
			*to = name
			return nil
		}
	}
	if len(text) < 64 && strings.HasSuffix(text, `_UNSPECIFIED"`) {
		return nil
	}
	return jsonwire.Refusal(refusal)
}

var collections = []string{"/locations/", "/keyRings/", "/cryptoKeys/", "/cryptoKeyVersions/"}

// name is the name of the resource with these IDs in the path.
func (e *Engine) name(ids ...string) string {
	name := "projects/" + e.config.Project
	for i, id := range ids {
		name += collections[i] + id
	}
	return name
}

func at(micros int64) *rest.Time { return &rest.Time{Time: time.UnixMicro(micros)} }

func (e *Engine) versionReply(keyIDs []string, v version) *cryptoKeyVersion {
	reply := &cryptoKeyVersion{Name: e.name(keyIDs[:3]...) + fmt.Sprintf("/cryptoKeyVersions/%d", v.number), State: versionState(v.state),
		ProtectionLevel: software, Algorithm: algorithmName(v.algorithm), CreateTime: at(v.created), GenerateTime: at(v.created)}
	switch v.state {
	case "DESTROY_SCHEDULED":
		reply.DestroyTime = at(v.destroyAt.Int64)
	case "DESTROYED":
		reply.DestroyEventTime = at(v.destroyed.Int64)
	}
	return reply
}

func (e *Engine) keyReply(tx *sql.Tx, ids []string, k key) (*cryptoKey, error) {
	reply := k.spec
	ids = []string{ids[0], ids[1], k.id}
	reply.Name, reply.CreateTime = e.name(ids...), at(k.created)
	if k.primary == 0 {
		return &reply, nil
	}
	_, v, err := e.version(tx, append(ids, strconv.Itoa(k.primary)))
	reply.Primary = e.versionReply(ids, v)
	return &reply, err
}

func ringReply(name string, created int64) any {
	return map[string]any{"name": name, "createTime": at(created)}
}

const noMembers = "The simulator does not support this member."

// newID reads the ID that a create method takes in its query.
func newID(q *rest.Request, parameter string) (string, error) {
	id := q.Query.Get(parameter)
	if len(id) > 63 || !validID.MatchString(id) {
		return "", rest.Invalid("%s must have 1 to 63 letters, digits, underscores and dashes.", parameter)
	}
	return id, nil
}

func (e *Engine) createRing(q *rest.Request) (any, error) {
	id, err := newID(q, "keyRingId")
	if err != nil {
		return nil, err
	}
	var in struct {
		Name       string     `json:"name"`
		CreateTime *rest.Time `json:"createTime"`
	}
	if err := q.Decode("KeyRing", noMembers, &in); err != nil {
		return nil, err
	}
	name := e.name(q.IDs[0], id)
	return ringReply(name, q.Now.UnixMicro()), e.transact(q.Context, func(tx *sql.Tx) error {
		var stored, taken int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(location=? AND id=?), 0) FROM gcp_kms_rings WHERE project=?", q.IDs[0], id, e.config.Project).Scan(&stored, &taken); err != nil {
			return err
		}
		if taken > 0 {
			return rest.Exists("KeyRing %s already exists.", name)
		}
		if stored >= maxRings {
			return rest.Exhausted("The simulator stores at most %d key rings.", maxRings)
		}
		_, err := tx.Exec("INSERT INTO gcp_kms_rings(project, location, id, created) VALUES(?,?,?,?)", e.config.Project, q.IDs[0], id, q.Now.UnixMicro())
		return err
	})
}

func (e *Engine) getRing(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		_, created, err := e.ring(tx, q.IDs)
		reply = ringReply(e.name(q.IDs...), created)
		return err
	})
	return reply, err
}

// listReply adds the number of all items to the reply of a list.
func listReply(member string, all int, items any, count int, next string) any {
	reply := map[string]any{"totalSize": all}
	if count > 0 {
		reply[member] = items
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply
}

func (e *Engine) listRings(q *rest.Request) (reply any, err error) {
	type ring struct {
		id      string
		created int64
	}
	rings := []ring{}
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id, created FROM gcp_kms_rings WHERE project=? AND location=? ORDER BY id", e.config.Project, q.IDs[0])
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ring
			if err := rows.Scan(&r.id, &r.created); err != nil {
				return err
			}
			rings = append(rings, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	page, next, err := rest.Page(q, "keyRings", maxPage, rings, func(r ring) string { return r.id })
	items := []any{}
	for _, r := range page {
		items = append(items, ringReply(e.name(q.IDs[0], r.id), r.created))
	}
	return listReply("keyRings", len(rings), items, len(items), next), err
}

// check completes the template of a key, and refuses a key that Cloud KMS would
// not keep.
func (k *cryptoKey) check(now time.Time) error {
	if k.Purpose == "" {
		return rest.Invalid("The purpose of a key is required.")
	}
	template := &k.VersionTemplate
	template.ProtectionLevel = software
	if template.Algorithm == "" && k.Purpose == "ENCRYPT_DECRYPT" {
		template.Algorithm = "GOOGLE_SYMMETRIC_ENCRYPTION"
	}
	if algorithms[template.Algorithm.name()].purpose != string(k.Purpose) {
		return rest.Invalid("versionTemplate.algorithm must be an algorithm for the purpose %s.", k.Purpose)
	}
	if k.RotationPeriod != nil || k.NextRotationTime != nil {
		if k.Purpose != "ENCRYPT_DECRYPT" {
			return rest.Invalid("Only a key with the purpose ENCRYPT_DECRYPT rotates automatically.")
		}
		if k.NextRotationTime == nil {
			return rest.Invalid("nextRotationTime must be set if rotationPeriod is.")
		}
		if !k.NextRotationTime.After(now) {
			return rest.Invalid("nextRotationTime must be in the future.")
		}
		if k.RotationPeriod != nil && (time.Duration(*k.RotationPeriod) < minRotation || time.Duration(*k.RotationPeriod) > maxRotation) {
			return rest.Invalid("rotationPeriod must be from 24 hours to 876,000 hours.")
		}
	}
	return nil
}

func (e *Engine) createKey(q *rest.Request) (any, error) {
	id, err := newID(q, "cryptoKeyId")
	if err != nil {
		return nil, err
	}
	skip := q.Query.Get("skipInitialVersionCreation")
	if skip != "" && skip != "true" && skip != "false" {
		return nil, rest.Invalid("skipInitialVersionCreation must be true or false.")
	}
	k := key{id: id, created: q.Now.UnixMicro()}
	if err := q.Decode("CryptoKey", "The simulator has only keys that it makes itself, in software.", &k.spec); err != nil {
		return nil, err
	}
	k.spec.Name, k.spec.Primary, k.spec.CreateTime = "", nil, nil
	if err := k.spec.check(q.Now); err != nil {
		return nil, err
	}
	if k.spec.DestroyScheduledDuration == nil {
		usual := rest.Duration(usualDestroyDelay)
		k.spec.DestroyScheduledDuration = &usual
	}
	if delay := time.Duration(*k.spec.DestroyScheduledDuration); delay < minDestroyDelay || delay > maxDestroyDelay {
		return nil, rest.Invalid("destroyScheduledDuration must be from 24 hours to 120 days.")
	}
	algorithm := k.spec.VersionTemplate.Algorithm.name()
	free := func(tx *sql.Tx) (ring int64, err error) {
		if ring, _, err = e.ring(tx, q.IDs); err != nil {
			return 0, err
		}
		var stored, taken int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(ring=? AND id=?), 0) FROM gcp_kms_keys", ring, id).Scan(&stored, &taken); err != nil {
			return 0, err
		}
		if taken > 0 {
			return 0, rest.Exists("CryptoKey %s already exists.", e.name(q.IDs[0], q.IDs[1], id))
		}
		if stored >= maxKeys {
			return 0, rest.Exhausted("The simulator stores at most %d keys.", maxKeys)
		}
		if skip == "true" {
			return ring, nil // The key gets no version yet.
		}
		return ring, room(tx, 0)
	}
	var secret []byte
	if skip != "true" {
		_, secret, err = e.generate(q, func(tx *sql.Tx) (string, error) { _, err := free(tx); return algorithm, err })
		if err != nil {
			return nil, err
		}
	}
	var reply *cryptoKey
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		ring, err := free(tx)
		if err != nil {
			return err
		}
		if err := tx.QueryRow("INSERT INTO gcp_kms_keys(ring, id, spec, created) VALUES(?,?,'{}',?) RETURNING seq", ring, id, k.created).Scan(&k.seq); err != nil {
			return err
		}
		if secret != nil {
			if _, err := e.addVersion(tx, &k, algorithm, "ENABLED", secret, q.Now); err != nil {
				return err
			}
			if k.spec.Purpose == "ENCRYPT_DECRYPT" {
				k.primary = 1
			}
		}
		if err := saveKey(tx, k); err != nil {
			return err
		}
		reply, err = e.keyReply(tx, q.IDs, k)
		return err
	})
	return reply, err
}

// generate makes key material outside of any transaction, because all services
// share one connection and an RSA key takes long. plan says in a transaction
// before that for which algorithm, and refuses material that has no room.
func (e *Engine) generate(q *rest.Request, plan func(*sql.Tx) (string, error)) (algorithm string, secret []byte, err error) {
	if err := e.transact(q.Context, func(tx *sql.Tx) (err error) { algorithm, err = plan(tx); return err }); err != nil {
		return "", nil, err
	}
	work := func() (err error) { secret, err = algorithms[algorithm].generate(); return err }
	if algorithms[algorithm].bits >= minRSABits {
		err = e.line.Do(q.Context, work)
	} else {
		err = work()
	}
	return algorithm, secret, err
}

func (e *Engine) getKey(q *rest.Request) (any, error) {
	var reply *cryptoKey
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		k, err := e.key(tx, q.IDs)
		if err == nil {
			reply, err = e.keyReply(tx, q.IDs, k)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listKeys(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		ring, _, err := e.ring(tx, q.IDs)
		if err != nil {
			return err
		}
		all, err := readKeys(tx, "WHERE k.ring=? ORDER BY k.id", ring)
		if err != nil {
			return err
		}
		page, next, err := rest.Page(q, "cryptoKeys", maxPage, all, func(k key) string { return k.id })
		if err != nil {
			return err
		}
		items := []*cryptoKey{}
		for _, k := range page {
			item, err := e.keyReply(tx, q.IDs, k)
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		reply = listReply("cryptoKeys", len(all), items, len(items), next)
		return nil
	})
	return reply, err
}

func (e *Engine) patchKey(q *rest.Request) (any, error) {
	var in cryptoKey
	if err := q.Decode("CryptoKey", "The simulator has only keys that it makes itself, in software.", &in); err != nil {
		return nil, err
	}
	var reply *cryptoKey
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		k, err := e.key(tx, q.IDs)
		if err != nil {
			return err
		}
		var next cryptoKey
		if err := rest.Merge(q.Query.Get("updateMask"), []string{"labels", "nextRotationTime", "rotationPeriod", "versionTemplate"}, k.spec, in, &next); err != nil {
			return err
		}
		if err := next.check(q.Now); err != nil {
			return err
		}
		k.spec = next
		if err := saveKey(tx, k); err != nil {
			return err
		}
		reply, err = e.keyReply(tx, q.IDs, k)
		return err
	})
	return reply, err
}

func (e *Engine) updatePrimary(q *rest.Request) (any, error) {
	var in struct {
		CryptoKeyVersionID string `json:"cryptoKeyVersionId"`
	}
	if err := q.Decode("UpdateCryptoKeyPrimaryVersionRequest", noMembers, &in); err != nil {
		return nil, err
	}
	if len(in.CryptoKeyVersionID) > 9 || !validNumber.MatchString(in.CryptoKeyVersionID) {
		return nil, rest.Invalid("cryptoKeyVersionId must be the number of a version of the key.")
	}
	var reply *cryptoKey
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		k, v, err := e.version(tx, append(q.IDs[:3:3], in.CryptoKeyVersionID))
		if err != nil {
			return err
		}
		if k.spec.Purpose != "ENCRYPT_DECRYPT" {
			return rest.FailedPrecondition("Only a key with the purpose ENCRYPT_DECRYPT has a primary version.")
		}
		// The version need not be enabled:
		// https://docs.cloud.google.com/kms/docs/key-states#symmetric_encryption
		k.primary = v.number
		if err := saveKey(tx, k); err != nil {
			return err
		}
		reply, err = e.keyReply(tx, q.IDs, k)
		return err
	})
	return reply, err
}

func (e *Engine) createVersion(q *rest.Request) (any, error) {
	var in cryptoKeyVersion
	if err := q.Decode("CryptoKeyVersion", "The simulator has only keys that it makes itself, in software.", &in); err != nil {
		return nil, err
	}
	state := string(in.State)
	if state == "" {
		state = "ENABLED"
	}
	if state != "ENABLED" && state != "DISABLED" {
		return nil, rest.Invalid("A new version is ENABLED or DISABLED.")
	}
	algorithm, secret, err := e.generate(q, func(tx *sql.Tx) (string, error) {
		k, err := e.key(tx, q.IDs)
		if err != nil {
			return "", err
		}
		return k.spec.VersionTemplate.Algorithm.name(), room(tx, k.seq)
	})
	if err != nil {
		return nil, err
	}
	var reply *cryptoKeyVersion
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		k, err := e.key(tx, q.IDs)
		if err != nil {
			return err
		}
		v, err := e.addVersion(tx, &k, algorithm, state, secret, q.Now)
		reply = e.versionReply(q.IDs, v)
		return err
	})
	return reply, err
}

func (e *Engine) getVersion(q *rest.Request) (any, error) {
	return e.changeVersion(q, func(key, *version) error { return nil })
}

func (e *Engine) listVersions(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		k, err := e.key(tx, q.IDs)
		if err != nil {
			return err
		}
		all, err := readVersions(tx, k.seq, "ORDER BY number")
		if err != nil {
			return err
		}
		page, next, err := rest.Page(q, "cryptoKeyVersions", maxPage, all, func(v version) string { return fmt.Sprintf("%09d", v.number) })
		if err != nil {
			return err
		}
		items := []*cryptoKeyVersion{}
		for _, v := range page {
			items = append(items, e.versionReply(q.IDs, v))
		}
		reply = listReply("cryptoKeyVersions", len(all), items, len(items), next)
		return nil
	})
	return reply, err
}

// changeVersion stores the state and the time of destruction that change sets.
func (e *Engine) changeVersion(q *rest.Request, change func(key, *version) error) (any, error) {
	var reply *cryptoKeyVersion
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		k, v, err := e.version(tx, q.IDs)
		if err != nil {
			return err
		}
		before := v
		if err := change(k, &v); err != nil {
			return err
		}
		reply = e.versionReply(q.IDs, v)
		if v == before {
			return nil
		}
		return setState(tx, v)
	})
	return reply, err
}

func (e *Engine) patchVersion(q *rest.Request) (any, error) {
	var in cryptoKeyVersion
	if err := q.Decode("CryptoKeyVersion", noMembers, &in); err != nil {
		return nil, err
	}
	if q.Query.Get("updateMask") != "state" {
		return nil, rest.Invalid("updateMask must be state: nothing else of a version can be changed.")
	}
	if in.State != "ENABLED" && in.State != "DISABLED" {
		return nil, rest.Invalid("This method changes the state to ENABLED or DISABLED.")
	}
	return e.changeVersion(q, func(_ key, v *version) error {
		if v.state != "ENABLED" && v.state != "DISABLED" {
			return rest.FailedPrecondition("The state of a version that is %s cannot be changed with this method.", v.state)
		}
		v.state = string(in.State)
		return nil
	})
}

func (e *Engine) destroyVersion(q *rest.Request) (any, error) {
	if err := q.Decode("DestroyCryptoKeyVersionRequest", noMembers, &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeVersion(q, func(k key, v *version) error {
		if v.state != "ENABLED" && v.state != "DISABLED" {
			return rest.FailedPrecondition("A version that is %s cannot be scheduled for destruction.", v.state)
		}
		v.state = "DESTROY_SCHEDULED"
		v.destroyAt = sql.NullInt64{Int64: q.Now.Add(time.Duration(*k.spec.DestroyScheduledDuration)).UnixMicro(), Valid: true}
		return nil
	})
}

func (e *Engine) restoreVersion(q *rest.Request) (any, error) {
	if err := q.Decode("RestoreCryptoKeyVersionRequest", noMembers, &struct{}{}); err != nil {
		return nil, err
	}
	return e.changeVersion(q, func(_ key, v *version) error {
		if v.state != "DESTROY_SCHEDULED" {
			return rest.FailedPrecondition("Only a version that is DESTROY_SCHEDULED can be restored. This one is %s.", v.state)
		}
		v.state, v.destroyAt = "DISABLED", sql.NullInt64{}
		return nil
	})
}
