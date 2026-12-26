package secretmanager

import (
	"database/sql"
	"fmt"
	"hash/crc32"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The message has the output-only members too: a client may send a secret back
// as it got it. They are not read.
type secret struct {
	Name              string                    `json:"name,omitempty"`
	Replication       *replication              `json:"replication,omitempty"`
	CreateTime        *rest.Time                `json:"createTime,omitempty"`
	Labels            rest.Labels               `json:"labels,omitempty"`
	ExpireTime        *rest.Time                `json:"expireTime,omitempty"`
	TTL               *rest.Duration            `json:"ttl,omitempty"`
	Etag              string                    `json:"etag,omitempty"`
	VersionAliases    map[string]jsonwire.Int64 `json:"versionAliases,omitempty"`
	Annotations       rest.Texts                `json:"annotations,omitempty"`
	VersionDestroyTTL *rest.Duration            `json:"versionDestroyTtl,omitempty"`
}

// replication says where Google keeps copies. The simulator stores the setting
// and one copy.
type replication struct {
	Automatic   *struct{}    `json:"automatic,omitempty"`
	UserManaged *userManaged `json:"userManaged,omitempty"`
}

type userManaged struct {
	Replicas []replica `json:"replicas,omitempty"`
}

type replica struct {
	Location string `json:"location"`
}

const secretMembers = "The simulator does not have topics, the rotation that needs them, customer-managed encryption, types of secrets or tags."

// full is the API name of a resource.
func (e *Engine) full(name string) string { return "projects/" + e.config.Project + "/" + name }

// secretName is the name without the project of the secret that a path names.
func secretName(q *rest.Request, id string) string {
	if location := q.IDs[0]; location != "" {
		return "locations/" + location + "/secrets/" + id
	}
	return "secrets/" + id
}

func at(micros int64) *rest.Time { return &rest.Time{Time: time.UnixMicro(micros)} }

func (e *Engine) secretReply(s secretRow) *secret {
	reply := s.spec
	reply.Name, reply.CreateTime, reply.Etag = e.full(s.name), at(s.created), s.etag
	return &reply
}

var annotationKey = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

// settle turns a TTL into the time of the expiry, and checks the members that a
// caller can change.
func (s *secret) settle(now time.Time) error {
	if s.TTL != nil {
		if s.ExpireTime != nil {
			return rest.Invalid("Only one of expireTime and ttl can be set.")
		}
		s.ExpireTime, s.TTL = &rest.Time{Time: now.Add(time.Duration(*s.TTL))}, nil
	}
	if s.ExpireTime != nil && (s.ExpireTime.Before(now.Add(minExpiry)) || s.ExpireTime.After(now.AddDate(100, 0, 0))) {
		return rest.Invalid("The expiration of a secret must be from 60 seconds to 100 years away.")
	}
	if delay := s.VersionDestroyTTL; delay != nil {
		if *delay == 0 {
			s.VersionDestroyTTL = nil
		} else if time.Duration(*delay) < minDestroyDelay || time.Duration(*delay) > maxDestroyDelay {
			return rest.Invalid("versionDestroyTtl must be from 1 day to 1000 days.")
		}
	}
	if len(s.VersionAliases) > maxAliases {
		return rest.Invalid("A secret has at most %d aliases.", maxAliases)
	}
	for alias := range s.VersionAliases {
		if len(alias) > 63 || !aliasID.MatchString(alias) || strings.EqualFold(alias, latest) || strings.EqualFold(alias, "new") {
			return rest.Invalid("An alias has 1 to 63 letters, digits, dashes and underscores, begins with a letter and is not latest or new.")
		}
	}
	size := 0
	for key, value := range s.Annotations {
		if size += len(key) + len(value); size >= maxAnnotations || len(key) > 63 || !annotationKey.MatchString(key) {
			return rest.Invalid("The key of an annotation has 1 to 63 letters, digits, dashes, underscores and dots between letters or digits. All annotations have less than %d bytes.", maxAnnotations)
		}
	}
	return nil
}

// checkAliases refuses an alias of a version that the secret does not have.
func checkAliases(tx *sql.Tx, s secretRow) error {
	stored, err := readVersions(tx, s.seq, "")
	if err != nil {
		return err
	}
	for number := range maps.Values(s.spec.VersionAliases) {
		if !slices.ContainsFunc(stored, func(v versionRow) bool { return v.number == int(number) }) {
			return rest.Invalid("versionAliases names version %d, which the secret does not have.", number)
		}
	}
	return nil
}

func (e *Engine) checkReplication(regional bool, r *replication) error {
	if regional {
		if r != nil {
			return rest.Invalid("A secret of a region has no replication.")
		}
		return nil
	}
	if r == nil || (r.Automatic == nil) == (r.UserManaged == nil) {
		return rest.Invalid("replication must be automatic or userManaged.")
	}
	if r.Automatic != nil {
		return nil
	}
	seen := map[string]bool{}
	for _, replica := range r.UserManaged.Replicas {
		if seen[replica.Location] || !slices.Contains(e.config.Regions, replica.Location) {
			return rest.Invalid("The location of every replica must be a different one of %s.", strings.Join(e.config.Regions, ", "))
		}
		seen[replica.Location] = true
	}
	if len(seen) == 0 {
		return rest.Invalid("replication.userManaged must have replicas.")
	}
	return nil
}

func (e *Engine) createSecret(q *rest.Request) (any, error) {
	id := q.Query.Get("secretId")
	if len(id) > 255 || !secretID.MatchString(id) {
		return nil, rest.Invalid("secretId must have 1 to 255 letters, digits, dashes and underscores.")
	}
	s := secretRow{name: secretName(q, id), created: q.Now.UnixMicro()}
	if err := q.Decode("Secret", secretMembers, &s.spec); err != nil {
		return nil, err
	}
	s.spec.Name, s.spec.CreateTime, s.spec.Etag = "", nil, ""
	if err := e.checkReplication(q.IDs[0] != "", s.spec.Replication); err != nil {
		return nil, err
	}
	if err := s.spec.settle(q.Now); err != nil {
		return nil, err
	}
	return e.changeSecret(q, func(tx *sql.Tx) (secretRow, error) {
		var err error
		if s.seq, err = e.insertNamed(tx, "gcp_secrets", "Secret", s.name, maxSecrets, "created, etag", s.created, ""); err != nil {
			return s, err
		}
		if err := checkAliases(tx, s); err != nil {
			return s, err
		}
		return s, saveSecret(tx, &s)
	})
}

func (e *Engine) changeSecret(q *rest.Request, work func(*sql.Tx) (secretRow, error)) (any, error) {
	var reply *secret
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		s, err := work(tx)
		reply = e.secretReply(s)
		return err
	})
	return reply, err
}

func (e *Engine) getSecret(q *rest.Request) (any, error) {
	return e.changeSecret(q, func(tx *sql.Tx) (secretRow, error) { return e.secret(tx, secretName(q, q.IDs[1])) })
}

// newestFirst is a key for rest.Page that turns the order of rows around.
func newestFirst(seq int64) string { return fmt.Sprintf("%016x", ^uint64(seq)) }

// list is the reply of a list with the number of all items.
func list[T, U any](q *rest.Request, member string, all []T, key func(T) string, reply func(T) U) (map[string]any, error) {
	page, next, err := rest.Page(q, member, maxPage, all, key)
	if err != nil {
		return nil, err
	}
	answer, items := map[string]any{}, []U{}
	for _, item := range page {
		items = append(items, reply(item))
	}
	if len(items) > 0 {
		answer[member] = items
	}
	if next != "" {
		answer["nextPageToken"] = next
	}
	return answer, nil
}

func (e *Engine) listSecrets(q *rest.Request) (any, error) {
	var all []secretRow
	prefix := secretName(q, "")
	err := e.transact(q.Context, func(tx *sql.Tx) (err error) {
		all, err = e.readSecrets(tx, "AND name>? AND name<? ORDER BY seq DESC", prefix, prefix+"~")
		return err
	})
	if err != nil {
		return nil, err
	}
	answer, err := list(q, "secrets", all, func(s secretRow) string { return newestFirst(s.seq) }, e.secretReply)
	if err != nil {
		return nil, err
	}
	answer["totalSize"] = len(all)
	return answer, nil
}

// checkEtag refuses a change of a resource that is not the one a caller saw.
func checkEtag(given, stored string) error {
	if len(given) > 0 && given != stored {
		return rest.FailedPrecondition("The etag provided in the request does not match the resource's current etag. Please retry the whole read-modify-write with exponential backoff.")
	}
	return nil
}

func (e *Engine) patchSecret(q *rest.Request) (any, error) {
	var in secret
	if err := q.Decode("Secret", secretMembers, &in); err != nil {
		return nil, err
	}
	// Both members are one expiry, of which only the time is stored. A caller who
	// changes something else may send back a time that is now too near.
	paths := strings.Split(q.Query.Get("updateMask"), ",")
	names := func(members ...string) bool {
		return slices.ContainsFunc(paths, func(path string) bool { return slices.Contains(members, strings.TrimSpace(path)) })
	}
	if !names("ttl", "expireTime", "expire_time") {
		in.TTL, in.ExpireTime = nil, nil
	}
	aliases := names("versionAliases", "version_aliases")
	for i, path := range paths {
		if strings.TrimSpace(path) == "ttl" {
			paths[i] = "expireTime"
		}
	}
	if err := in.settle(q.Now); err != nil {
		return nil, err
	}
	return e.changeSecret(q, func(tx *sql.Tx) (secretRow, error) {
		s, err := e.secret(tx, secretName(q, q.IDs[1]))
		if err != nil {
			return s, err
		}
		if err := checkEtag(in.Etag, s.etag); err != nil {
			return s, err
		}
		var next secret
		if err := rest.Merge(strings.Join(paths, ","), []string{"labels", "annotations", "versionAliases", "expireTime", "versionDestroyTtl"}, s.spec, in, &next); err != nil {
			return s, err
		}
		s.spec = next
		// The version of an old alias may be gone since.
		if aliases {
			if err := checkAliases(tx, s); err != nil {
				return s, err
			}
		}
		return s, saveSecret(tx, &s)
	})
}

func (e *Engine) deleteSecret(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, func(tx *sql.Tx) error {
		s, err := e.secret(tx, secretName(q, q.IDs[1]))
		if err != nil {
			return err
		}
		if err := checkEtag(q.Query.Get("etag"), s.etag); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM gcp_secrets WHERE seq=?", s.seq) // with its versions and their values
		return err
	})
}

type secretVersion struct {
	Name                 string     `json:"name"`
	CreateTime           *rest.Time `json:"createTime"`
	DestroyTime          *rest.Time `json:"destroyTime,omitempty"`
	State                string     `json:"state"`
	ReplicationStatus    any        `json:"replicationStatus,omitempty"`
	Etag                 string     `json:"etag"`
	Checked              bool       `json:"clientSpecifiedPayloadChecksum"`
	ScheduledDestroyTime *rest.Time `json:"scheduledDestroyTime,omitempty"`
}

func (e *Engine) versionName(s secretRow, v versionRow) string {
	return e.full(s.name) + "/versions/" + strconv.Itoa(v.number)
}

func (e *Engine) versionReply(s secretRow, v versionRow) *secretVersion {
	reply := &secretVersion{Name: e.versionName(s, v), CreateTime: at(v.created), State: v.state, Etag: v.etag, Checked: v.checked}
	if r := s.spec.Replication; r != nil {
		// The status has the members of the policy, and more only with encryption
		// that the simulator refuses.
		reply.ReplicationStatus = r
	}
	if v.destroyed.Valid {
		reply.DestroyTime = at(v.destroyed.Int64)
	}
	if v.destroyAt.Valid {
		reply.ScheduledDestroyTime = at(v.destroyAt.Int64)
	}
	return reply
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func sum(data []byte) jsonwire.Int64 { return jsonwire.Int64(crc32.Checksum(data, castagnoli)) }

var errSum = rest.Invalid("The checksum in payload.dataCrc32c does not match payload.data.")

func (e *Engine) addVersion(q *rest.Request) (any, error) {
	var in struct {
		Payload struct {
			Data rest.Bytes      `json:"data"`
			Sum  *jsonwire.Int64 `json:"dataCrc32c"`
		} `json:"payload"`
	}
	if err := q.Decode("AddSecretVersionRequest", "The simulator does not support this member.", &in); err != nil {
		return nil, err
	}
	data, given := in.Payload.Data, in.Payload.Sum
	if len(data) == 0 || len(data) > maxValue {
		return nil, rest.Invalid("The payload of a secret must have 1 to %d bytes.", maxValue)
	}
	if given != nil && *given != sum(data) {
		return nil, errSum
	}
	v := versionRow{state: "ENABLED", created: q.Now.UnixMicro(), checked: given != nil, etag: newEtag()}
	var reply *secretVersion
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		s, err := e.secret(tx, secretName(q, q.IDs[1]))
		if err != nil {
			return err
		}
		if err := room(tx, secretValues, "gcp_secret_versions", "secret", s.seq, len(data)); err != nil {
			return err
		}
		v.number = s.last + 1
		if err := tx.QueryRow("INSERT INTO gcp_secret_versions(secret, number, state, created, checked, etag) VALUES(?,?,?,?,?,?) RETURNING seq",
			s.seq, v.number, v.state, v.created, v.checked, v.etag).Scan(&v.seq); err != nil {
			return err
		}
		if err := secretValues.Put(tx, v.seq, data); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE gcp_secrets SET last_number=? WHERE seq=?", v.number, s.seq); err != nil {
			return err
		}
		reply = e.versionReply(s, v)
		// The API keeps every version. Here the oldest destroyed ones go, so that
		// a secret that changes for years does not fill the file.
		_, err = tx.Exec("DELETE FROM gcp_secret_versions WHERE secret=? AND state='DESTROYED' AND number<=?", s.seq, v.number-keptNumbers)
		return err
	})
	return reply, err
}

// value reads the value of an enabled version.
func (e *Engine) value(tx *sql.Tx, name, id string) (full string, data []byte, err error) {
	s, v, err := e.version(tx, name, id, true)
	if err != nil {
		return "", nil, err
	}
	full = e.versionName(s, v)
	if v.state != "ENABLED" {
		return full, nil, rest.FailedPrecondition("Secret Version [%s] is in %s state.", full, v.state)
	}
	data, err = secretValues.Get(tx, v.seq)
	return full, data, err
}

func (e *Engine) accessVersion(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		name, data, err := e.value(tx, secretName(q, q.IDs[1]), q.IDs[2])
		reply = map[string]any{"name": name, "payload": map[string]any{"data": data, "dataCrc32c": sum(data)}}
		return err
	})
	return reply, err
}

func (e *Engine) getVersion(q *rest.Request) (any, error) {
	var reply *secretVersion
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		s, v, err := e.version(tx, secretName(q, q.IDs[1]), q.IDs[2], true)
		reply = e.versionReply(s, v)
		return err
	})
	return reply, err
}

func (e *Engine) listVersions(q *rest.Request) (any, error) {
	var s secretRow
	var all []versionRow
	err := e.transact(q.Context, func(tx *sql.Tx) (err error) {
		if s, err = e.secret(tx, secretName(q, q.IDs[1])); err != nil {
			return err
		}
		all, err = readVersions(tx, s.seq, "ORDER BY seq DESC")
		return err
	})
	if err != nil {
		return nil, err
	}
	answer, err := list(q, "versions", all, func(v versionRow) string { return newestFirst(v.seq) }, func(v versionRow) *secretVersion { return e.versionReply(s, v) })
	if err != nil {
		return nil, err
	}
	answer["totalSize"] = len(all)
	return answer, nil
}

// changeVersion stores what change sets of a version that is not destroyed. It
// gets a new etag also when nothing else changes, as the API documents.
func (e *Engine) changeVersion(q *rest.Request, message string, change func(secretRow, *versionRow)) (any, error) {
	var in struct {
		Etag string `json:"etag"`
	}
	if err := q.Decode(message, "The simulator does not support this member.", &in); err != nil {
		return nil, err
	}
	var reply *secretVersion
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		s, v, err := e.version(tx, secretName(q, q.IDs[1]), q.IDs[2], false)
		if err != nil {
			return err
		}
		if err := checkEtag(in.Etag, v.etag); err != nil {
			return err
		}
		if v.state == "DESTROYED" {
			return rest.FailedPrecondition("Secret Version [%s] is in DESTROYED state.", e.versionName(s, v))
		}
		change(s, &v)
		v.etag = newEtag()
		if v.state == "DESTROYED" {
			if err := secretValues.Erase(tx, v.seq); err != nil {
				return err
			}
		}
		reply = e.versionReply(s, v)
		_, err = tx.Exec("UPDATE gcp_secret_versions SET state=?, destroy_at=?, destroyed=?, etag=? WHERE seq=?", v.state, v.destroyAt, v.destroyed, v.etag, v.seq)
		return err
	})
	return reply, err
}

// enableVersion and disableVersion also cancel a destruction that waits.
func (e *Engine) enableVersion(q *rest.Request) (any, error) {
	return e.changeVersion(q, "EnableSecretVersionRequest", func(_ secretRow, v *versionRow) { v.state, v.destroyAt = "ENABLED", sql.NullInt64{} })
}

func (e *Engine) disableVersion(q *rest.Request) (any, error) {
	return e.changeVersion(q, "DisableSecretVersionRequest", func(_ secretRow, v *versionRow) { v.state, v.destroyAt = "DISABLED", sql.NullInt64{} })
}

func (e *Engine) destroyVersion(q *rest.Request) (any, error) {
	return e.changeVersion(q, "DestroySecretVersionRequest", func(s secretRow, v *versionRow) {
		if delay := s.spec.VersionDestroyTTL; delay != nil {
			v.state = "DISABLED"
			v.destroyAt = sql.NullInt64{Int64: q.Now.Add(time.Duration(*delay)).UnixMicro(), Valid: true}
			return
		}
		v.state, v.destroyed = "DESTROYED", sql.NullInt64{Int64: q.Now.UnixMicro(), Valid: true}
		v.destroyAt = sql.NullInt64{} // One that waited is over.
	})
}
