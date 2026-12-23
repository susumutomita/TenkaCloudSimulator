package catalog

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Amazon Bedrock AgentCore Runtime control plane: agent runtimes, their
// immutable versions, runtime endpoints and the workload identity AgentCore
// creates for each runtime. The simulator stores the configuration and runs
// the documented lifecycle; it pulls no container image. A version with a
// Python ZIP package keeps its code here, and agentcore_sessions.go runs it.
//
// Documented quotas ("Quotas for Amazon Bedrock AgentCore"): agents per
// account, versions per agent and endpoints per agent. Tests lower them.
var (
	agcMaxRuntimes  = 1000
	agcMaxVersions  = int64(1000)
	agcMaxEndpoints = 10
)

const agcSchema = `
CREATE TABLE IF NOT EXISTS aws_agentcore_runtimes(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL,
 latest INTEGER NOT NULL CHECK(latest >= 1), created_ms INTEGER NOT NULL,
 identity_arn TEXT NOT NULL, tags TEXT NOT NULL,
 PRIMARY KEY(region, id), UNIQUE(region, name));
CREATE TABLE IF NOT EXISTS aws_agentcore_versions(
 region TEXT NOT NULL, runtime TEXT NOT NULL, version INTEGER NOT NULL CHECK(version >= 1),
 config TEXT NOT NULL, pending TEXT NOT NULL CHECK(pending IN ('CREATING','UPDATING')),
 changed_ms INTEGER NOT NULL,
 PRIMARY KEY(region, runtime, version),
 FOREIGN KEY(region, runtime) REFERENCES aws_agentcore_runtimes(region, id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_agentcore_endpoints(
 region TEXT NOT NULL, runtime TEXT NOT NULL, name TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL,
 description TEXT, target INTEGER NOT NULL, live INTEGER,
 pending TEXT NOT NULL CHECK(pending IN ('CREATING','UPDATING')),
 changed_ms INTEGER NOT NULL, created_ms INTEGER NOT NULL, tags TEXT NOT NULL,
 PRIMARY KEY(region, runtime, name),
 FOREIGN KEY(region, runtime) REFERENCES aws_agentcore_runtimes(region, id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_agentcore_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, response TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
CREATE TABLE IF NOT EXISTS aws_agentcore_code(
 region TEXT NOT NULL, runtime TEXT NOT NULL, version INTEGER NOT NULL,
 bundle BLOB, problem TEXT NOT NULL CHECK((bundle IS NULL) = (problem <> '')),
 PRIMARY KEY(region, runtime, version),
 FOREIGN KEY(region, runtime, version) REFERENCES aws_agentcore_versions(region, runtime, version) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_agentcore_sessions(
 region TEXT NOT NULL, runtime TEXT NOT NULL, endpoint TEXT NOT NULL, id TEXT NOT NULL,
 version INTEGER NOT NULL, generation TEXT NOT NULL UNIQUE, idle_ms INTEGER NOT NULL,
 until_ms INTEGER NOT NULL, ends_ms INTEGER NOT NULL CHECK(until_ms <= ends_ms),
 PRIMARY KEY(region, runtime, endpoint, id),
 FOREIGN KEY(region, runtime, endpoint) REFERENCES aws_agentcore_endpoints(region, runtime, name) ON DELETE CASCADE);`

const (
	agcSettle    = 2 * time.Second // the simulator's time for every CREATING and UPDATING state
	agcPageSize  = 10              // simulator default when maxResults is omitted
	agcTokenLife = time.Hour
	agcDefault   = "DEFAULT"
	// The limits page: idle session timeout 15 minutes, maximum session
	// duration 8 hours, both by default.
	agcIdleDefault = 900
	agcLifeDefault = 28800
)

func (q *request) agcRuntimeARN(id string) string {
	return "arn:aws:bedrock-agentcore:" + q.region + ":" + q.e.cfg.Account + ":runtime/" + id
}

func (q *request) agcEndpointARN(runtime, name string) string {
	return q.agcRuntimeARN(runtime) + "/runtime-endpoint/" + name
}

func (q *request) agcIdentityARN(name string) string {
	return "arn:aws:bedrock-agentcore:" + q.region + ":" + q.e.cfg.Account + ":workload-identity-directory/default/workload-identity/" + name
}

func agcIsNotFound(err error) bool {
	var f *fault
	return errors.As(err, &f) && f.kind == "notfound"
}

func agcNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func agcConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func agcQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// The problem a version was deployed with, "" for one that has none: of a row v
// of aws_agentcore_versions, and of the target of a row e of
// aws_agentcore_endpoints. Versions made before agents ran have no code row.
const (
	agcVersionProblem = "coalesce((SELECT c.problem FROM aws_agentcore_code c WHERE c.region=v.region AND c.runtime=v.runtime AND c.version=v.version),'')"
	agcTargetProblem  = "coalesce((SELECT c.problem FROM aws_agentcore_code c WHERE c.region=e.region AND c.runtime=e.runtime AND c.version=e.target),'')"
)

// agcStatus evaluates a pending state against the engine clock. A version that
// was deployed with a problem, and the endpoint that moved to it, end as failed.
func agcStatus(pending, problem string, changed int64, now time.Time) string {
	switch {
	case now.UnixMilli() < changed+agcSettle.Milliseconds():
		return pending
	case problem == "":
		return "READY"
	case pending == "CREATING":
		return "CREATE_FAILED"
	default:
		return "UPDATE_FAILED"
	}
}

// agcSettled reports whether a change has ended, well or not.
func agcSettled(status string) bool { return status != "CREATING" && status != "UPDATING" }

// agcNoNUL refuses U+0000 in every string of a stored value: SQLite text
// functions stop at it, and no documented member carries it.
func agcNoNUL(value any) error {
	switch v := value.(type) {
	case string:
		if strings.ContainsRune(v, 0) {
			return invalid("Text members must not contain U+0000.")
		}
	case map[string]any:
		for k, x := range v {
			if err := agcNoNUL(k); err != nil {
				return err
			}
			if err := agcNoNUL(x); err != nil {
				return err
			}
		}
	case []any:
		for _, x := range v {
			if err := agcNoNUL(x); err != nil {
				return err
			}
		}
	}
	return nil
}

// agcOperation serves the bound AgentCore Runtime operations.
func agcOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateAgentRuntime":
		out, err = q.agcCreateRuntime()
	case "UpdateAgentRuntime":
		out, err = q.agcUpdateRuntime()
	case "GetAgentRuntime":
		out, err = q.agcGetRuntime()
	case "DeleteAgentRuntime":
		out, err = q.agcDeleteRuntime()
	case "ListAgentRuntimes", "ListAgentRuntimeVersions":
		out, err = q.agcListRuntimes()
	case "CreateAgentRuntimeEndpoint", "UpdateAgentRuntimeEndpoint", "DeleteAgentRuntimeEndpoint":
		out, err = q.agcChangeEndpoint()
	case "GetAgentRuntimeEndpoint":
		out, err = q.agcGetEndpoint()
	case "ListAgentRuntimeEndpoints":
		out, err = q.agcListEndpoints()
	default: // TagResource, UntagResource, ListTagsForResource
		return q.agcTags()
	}
	if err != nil {
		return nil, err
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	m, _ := projected.(map[string]any)
	return m, nil
}

// agcConfig is the stored configuration of one runtime version, validated.
func (q *request) agcConfig() (map[string]any, error) {
	// The decoder already holds agentRuntimeArtifact to exactly one member.
	network, _ := q.input["networkConfiguration"].(map[string]any)
	_, vpc := network["networkModeConfig"]
	if (network["networkMode"] == "VPC") != vpc {
		return nil, invalid("networkModeConfig is required for networkMode VPC and not allowed for PUBLIC.")
	}
	config := map[string]any{}
	for _, member := range []string{"agentRuntimeArtifact", "roleArn", "networkConfiguration", "description", "authorizerConfiguration",
		"requestHeaderConfiguration", "protocolConfiguration", "environmentVariables"} {
		if v, ok := q.input[member]; ok {
			config[member] = v
		}
	}
	lifecycle := map[string]any{"idleRuntimeSessionTimeout": int64(agcIdleDefault), "maxLifetime": int64(agcLifeDefault)}
	if given, ok := q.input["lifecycleConfiguration"].(map[string]any); ok {
		for k, v := range given {
			lifecycle[k] = v
		}
	}
	config["lifecycleConfiguration"] = lifecycle
	if err := agcNoNUL(config); err != nil {
		return nil, err
	}
	return config, nil
}

// agcTokenFingerprint is the digest of the request without its client token.
func (q *request) agcTokenFingerprint() string {
	copyInput := map[string]any{}
	for k, v := range q.input {
		if k != "clientToken" {
			copyInput[k] = v
		}
	}
	data, _ := json.Marshal(copyInput)
	sum := sha256.Sum256(append([]byte(q.op.Name+"\x00"), data...))
	return hex.EncodeToString(sum[:])
}

// agcReplay returns the stored answer of a repeated client token. Expired
// tokens are removed first, so the lookup and the purge use one lifetime.
func (q *request) agcReplay(tx *sql.Tx) (map[string]any, error) {
	token, ok := q.input["clientToken"].(string)
	if !ok {
		return nil, nil
	}
	expired := q.now().Add(-agcTokenLife).UnixMilli()
	if _, err := tx.Exec("DELETE FROM aws_agentcore_tokens WHERE created_ms <= ?", expired); err != nil {
		return nil, err
	}
	var fingerprint, response string
	err := tx.QueryRow("SELECT fingerprint, response FROM aws_agentcore_tokens WHERE region=? AND operation=? AND token=?", q.region, q.op.Name, token).Scan(&fingerprint, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fingerprint != q.agcTokenFingerprint() {
		return nil, agcConflict("The client token %s was used with different parameters.", token)
	}
	var out map[string]any
	d := json.NewDecoder(strings.NewReader(response))
	d.UseNumber()
	if err := d.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// agcRemember stores the answer of a request that carried a client token.
func (q *request) agcRemember(tx *sql.Tx, out map[string]any) error {
	token, ok := q.input["clientToken"].(string)
	if !ok {
		return nil
	}
	data, _ := json.Marshal(out)
	_, err := tx.Exec("INSERT INTO aws_agentcore_tokens(region,operation,token,fingerprint,response,created_ms) VALUES(?,?,?,?,?,?)",
		q.region, q.op.Name, token, q.agcTokenFingerprint(), string(data), q.now().UnixMilli())
	return err
}

// agcTokenTime renders stored milliseconds for a remembered answer.
func agcTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (q *request) agcCreateRuntime() (map[string]any, error) {
	name, _ := q.input["agentRuntimeName"].(string)
	config, err := q.agcConfig()
	if err != nil {
		return nil, err
	}
	tags := agcTagMap(q.input["tags"])
	suffix, err := newID("alnum:10", "")
	if err != nil {
		return nil, err
	}
	id := name + "-" + suffix
	arn := q.agcRuntimeARN(id)
	role, _ := q.input["roleArn"].(string)
	checks := [][2]string{{"bedrock-agentcore:CreateAgentRuntime", arn}, {"bedrock-agentcore:CreateAgentRuntimeEndpoint", q.agcEndpointARN(id, agcDefault)}, {"iam:PassRole", role}}
	if len(tags) > 0 {
		checks = append(checks, [2]string{"bedrock-agentcore:TagResource", arn})
	}
	for _, c := range checks {
		if err := q.authorizeAction(c[0], c[1]); err != nil {
			return nil, err
		}
	}
	bundle, problem, err := q.agcDeployCode(config)
	if err != nil {
		return nil, err
	}
	identity := q.agcIdentityARN(id)
	now := q.now().UnixMilli()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		replay, err := q.agcReplay(tx)
		if err != nil || replay != nil {
			out = replay
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_agentcore_runtimes").Scan(&count); err != nil {
			return err
		}
		if count >= agcMaxRuntimes {
			return agcQuota("An account holds at most %d agent runtimes (the default AgentCore quota).", agcMaxRuntimes)
		}
		var taken int
		if err := tx.QueryRow("SELECT count(*) FROM aws_agentcore_runtimes WHERE region=? AND name=?", q.region, name).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return agcConflict("An agent runtime named %s already exists in this Region.", name)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		configText, _ := json.Marshal(config)
		tagText, _ := json.Marshal(tags)
		if _, err := tx.Exec("INSERT INTO aws_agentcore_runtimes(region,id,name,seq,latest,created_ms,identity_arn,tags) VALUES(?,?,?,?,1,?,?,?)",
			q.region, id, name, seq, now, identity, string(tagText)); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_agentcore_versions(region,runtime,version,config,pending,changed_ms) VALUES(?,?,1,?,'CREATING',?)",
			q.region, id, string(configText), now); err != nil {
			return err
		}
		if err := q.agcStoreCode(tx, id, 1, bundle, problem); err != nil {
			return err
		}
		endpointID, err := newID("alnum:10", "")
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_agentcore_endpoints(region,runtime,name,id,seq,target,pending,changed_ms,created_ms,tags) VALUES(?,?,?,?,?,1,'CREATING',?,?,'{}')",
			q.region, id, agcDefault, agcDefault+"-"+endpointID, seq, now, now); err != nil {
			return err
		}
		if err := q.agcCreateIdentity(tx, id, identity, now); err != nil {
			return err
		}
		out = map[string]any{"agentRuntimeArn": arn, "agentRuntimeId": id, "agentRuntimeVersion": "1",
			"workloadIdentityDetails": map[string]any{"workloadIdentityArn": identity}, "createdAt": agcTime(now), "status": "CREATING"}
		return q.agcRemember(tx, out)
	})
	return out, err
}

// agcCreateIdentity stores the workload identity AgentCore creates for a
// runtime, as a row of the generic workload identity resource, so that
// GetWorkloadIdentity and ListWorkloadIdentities show it.
func (q *request) agcCreateIdentity(tx *sql.Tx, name, arn string, now int64) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	stamp := time.UnixMilli(now).UTC().Format(time.RFC3339Nano)
	return insertRow(tx, row{Service: q.b.spec.Model, Region: q.region, Kind: "workloadIdentity", ID: name, Name: name, ARN: arn,
		Document: map[string]any{"name": name, "workloadIdentityArn": arn, "createdTime": stamp, "lastUpdatedTime": stamp},
		Tags:     map[string]string{}, Seq: seq})
}

type agcRuntime struct {
	id, name, identity, tags string
	seq, latest, created     int64
}

func (q *request) agcReadRuntime(db querier, id string) (agcRuntime, error) {
	var r agcRuntime
	err := db.QueryRow("SELECT id,name,seq,latest,created_ms,identity_arn,tags FROM aws_agentcore_runtimes WHERE region=? AND id=?", q.region, id).
		Scan(&r.id, &r.name, &r.seq, &r.latest, &r.created, &r.identity, &r.tags)
	if errors.Is(err, sql.ErrNoRows) {
		return r, agcNotFound("No agent runtime with the ID %s exists in this Region.", id)
	}
	return r, err
}

type agcVersion struct {
	version, changed int64
	pending, problem string
	config           map[string]any
}

func (v agcVersion) status(now time.Time) string {
	return agcStatus(v.pending, v.problem, v.changed, now)
}

func (q *request) agcReadVersion(db querier, id string, version int64) (agcVersion, error) {
	v := agcVersion{version: version}
	var text string
	err := db.QueryRow("SELECT v.config,v.pending,v.changed_ms,"+agcVersionProblem+" FROM aws_agentcore_versions v WHERE v.region=? AND v.runtime=? AND v.version=?", q.region, id, version).
		Scan(&text, &v.pending, &v.changed, &v.problem)
	if errors.Is(err, sql.ErrNoRows) {
		return v, agcNotFound("The agent runtime %s has no version %d.", id, version)
	}
	if err != nil {
		return v, err
	}
	d := json.NewDecoder(bytes.NewReader([]byte(text)))
	d.UseNumber()
	if err := d.Decode(&v.config); err != nil || v.config == nil {
		return v, fmt.Errorf("damaged configuration of agent runtime %s version %d", id, version)
	}
	return v, nil
}

// agcVersionInput reads an optional agentRuntimeVersion member.
func (q *request) agcVersionInput() (int64, bool) {
	text, ok := q.input["agentRuntimeVersion"].(string)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil
}

func (q *request) agcRuntimeDocument(r agcRuntime, v agcVersion, full bool) map[string]any {
	out := map[string]any{"agentRuntimeArn": q.agcRuntimeARN(r.id), "agentRuntimeId": r.id, "agentRuntimeName": r.name,
		"agentRuntimeVersion": strconv.FormatInt(v.version, 10), "lastUpdatedAt": agcTime(v.changed),
		"status": v.status(q.now())}
	if d, ok := v.config["description"]; ok {
		out["description"] = d
	}
	if full {
		for k, x := range v.config {
			out[k] = x
		}
		out["createdAt"] = agcTime(r.created)
		out["workloadIdentityDetails"] = map[string]any{"workloadIdentityArn": r.identity}
	}
	return out
}

func (q *request) agcGetRuntime() (map[string]any, error) {
	id, _ := q.input["agentRuntimeId"].(string)
	if err := q.authorizeAction("bedrock-agentcore:GetAgentRuntime", q.agcRuntimeARN(id)); err != nil {
		return nil, err
	}
	db := mskReader{q.ctx, q.e.store.db}
	r, err := q.agcReadRuntime(db, id)
	if err != nil {
		return nil, err
	}
	version := r.latest
	if n, ok := q.agcVersionInput(); ok {
		version = n
	}
	v, err := q.agcReadVersion(db, id, version)
	if err != nil {
		return nil, err
	}
	return q.agcRuntimeDocument(r, v, true), nil
}

func (q *request) agcUpdateRuntime() (map[string]any, error) {
	id, _ := q.input["agentRuntimeId"].(string)
	config, err := q.agcConfig()
	if err != nil {
		return nil, err
	}
	arn := q.agcRuntimeARN(id)
	role, _ := q.input["roleArn"].(string)
	for _, c := range [][2]string{{"iam:PassRole", role}, {"bedrock-agentcore:UpdateAgentRuntime", arn}} {
		if err := q.authorizeAction(c[0], c[1]); err != nil {
			return nil, err
		}
	}
	bundle, problem, err := q.agcDeployCode(config)
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		replay, err := q.agcReplay(tx)
		if err != nil || replay != nil {
			out = replay
			return err
		}
		r, err := q.agcReadRuntime(tx, id)
		if err != nil {
			return err
		}
		latest, err := q.agcReadVersion(tx, id, r.latest)
		if err != nil {
			return err
		}
		if status := latest.status(q.now()); !agcSettled(status) {
			return agcConflict("The agent runtime %s is %s; it can be updated once that has ended.", id, status)
		}
		if r.latest >= agcMaxVersions {
			return agcQuota("An agent runtime holds at most %d versions (the default AgentCore quota).", agcMaxVersions)
		}
		next := r.latest + 1
		configText, _ := json.Marshal(config)
		if _, err := tx.Exec("INSERT INTO aws_agentcore_versions(region,runtime,version,config,pending,changed_ms) VALUES(?,?,?,?,'UPDATING',?)",
			q.region, id, next, string(configText), now); err != nil {
			return err
		}
		if err := q.agcStoreCode(tx, id, next, bundle, problem); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_agentcore_runtimes SET latest=? WHERE region=? AND id=? AND latest=?", next, q.region, id, r.latest)); err != nil {
			return err
		}
		// The DEFAULT endpoint follows the latest version.
		if err := q.agcRetarget(tx, id, agcDefault, next, now); err != nil {
			return err
		}
		out = map[string]any{"agentRuntimeArn": arn, "agentRuntimeId": id, "agentRuntimeVersion": strconv.FormatInt(next, 10),
			"workloadIdentityDetails": map[string]any{"workloadIdentityArn": r.identity},
			"createdAt":               agcTime(r.created), "lastUpdatedAt": agcTime(now), "status": "UPDATING"}
		return q.agcRemember(tx, out)
	})
	return out, err
}

// agcRetarget points an endpoint at a version; the live version is the one it
// served once its last change settled, which a failed change leaves as it was.
func (q *request) agcRetarget(tx *sql.Tx, runtime, name string, version, now int64) error {
	e, err := q.agcReadEndpoint(tx, runtime, name)
	if err != nil {
		return err
	}
	status, live := e.status(q.now())
	if !agcSettled(status) {
		return agcConflict("The endpoint %s is %s; it can be updated once that has ended.", name, status)
	}
	return exactlyOne(tx.Exec("UPDATE aws_agentcore_endpoints SET target=?, live=?, pending='UPDATING', changed_ms=? WHERE region=? AND runtime=? AND name=? AND changed_ms=?",
		version, live, now, q.region, runtime, name, e.changed))
}

func (q *request) agcDeleteRuntime() (map[string]any, error) {
	id, _ := q.input["agentRuntimeId"].(string)
	arn := q.agcRuntimeARN(id)
	if err := q.authorizeAction("bedrock-agentcore:DeleteAgentRuntime", arn); err != nil {
		return nil, err
	}
	// The dependent actions name the runtime's endpoints and workload
	// identity, read before the write and checked again inside it.
	db := mskReader{q.ctx, q.e.store.db}
	r, err := q.agcReadRuntime(db, id)
	if err != nil && !agcIsNotFound(err) {
		return nil, err
	}
	var names []string
	if err == nil {
		if names, err = q.agcEndpointNames(db, id); err != nil {
			return nil, err
		}
		for _, n := range names {
			if err := q.authorizeAction("bedrock-agentcore:DeleteAgentRuntimeEndpoint", q.agcEndpointARN(id, n)); err != nil {
				return nil, err
			}
		}
		if err := q.authorizeAction("bedrock-agentcore:DeleteWorkloadIdentity", r.identity); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		replay, err := q.agcReplay(tx)
		if err != nil || replay != nil {
			out = replay
			return err
		}
		now, err := q.agcReadRuntime(tx, id)
		if err != nil {
			return err
		}
		current, err := q.agcEndpointNames(tx, id)
		if err != nil {
			return err
		}
		if now.seq != r.seq || strings.Join(current, "\x00") != strings.Join(names, "\x00") {
			return agcConflict("The agent runtime %s changed while it was being deleted; retry.", id)
		}
		latest, err := q.agcReadVersion(tx, id, now.latest)
		if err != nil {
			return err
		}
		if status := latest.status(q.now()); !agcSettled(status) {
			return agcConflict("The agent runtime %s is %s; it can be deleted once that has ended.", id, status)
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_agentcore_runtimes WHERE region=? AND id=? AND seq=?", q.region, id, now.seq)); err != nil {
			return err
		}
		if identity, err := findARN(tx, q.b.spec.Model, now.identity); err == nil {
			if err := deleteRow(tx, identity); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = map[string]any{"agentRuntimeId": id, "status": "DELETING"}
		return q.agcRemember(tx, out)
	})
	return out, err
}

func (q *request) agcEndpointNames(db querier, runtime string) ([]string, error) {
	rows, err := db.Query("SELECT name FROM aws_agentcore_endpoints WHERE region=? AND runtime=? ORDER BY name", q.region, runtime)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// agcPage reads the cursor and size of a list request.
func (q *request) agcPage() (after int64, limit int, err error) {
	limit = agcPageSize
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		parsed, perr := strconv.ParseInt(token, 10, 64)
		if perr != nil || parsed < 0 {
			return 0, 0, invalid("The nextToken is not one this list returned.")
		}
		after = parsed
	}
	return after, limit, nil
}

func (q *request) agcListRuntimes() (map[string]any, error) {
	versions := q.op.Name == "ListAgentRuntimeVersions"
	if err := q.authorizeAction("bedrock-agentcore:"+q.op.Name, "*"); err != nil {
		return nil, err
	}
	after, limit, err := q.agcPage()
	if err != nil {
		return nil, err
	}
	db := mskReader{q.ctx, q.e.store.db}
	var rows *sql.Rows
	if versions {
		id, _ := q.input["agentRuntimeId"].(string)
		if _, err := q.agcReadRuntime(db, id); err != nil {
			return nil, err
		}
		// Newest version first; the cursor is the last version returned.
		if after == 0 {
			after = 1 << 62
		}
		rows, err = db.Query(`SELECT r.id,r.name,r.seq,r.latest,r.created_ms,r.identity_arn,r.tags,v.version,v.config,v.pending,v.changed_ms,`+agcVersionProblem+`
FROM aws_agentcore_runtimes r JOIN aws_agentcore_versions v ON v.region=r.region AND v.runtime=r.id
WHERE r.region=? AND r.id=? AND v.version<? ORDER BY v.version DESC LIMIT ?`, q.region, id, after, limit+1)
	} else {
		rows, err = db.Query(`SELECT r.id,r.name,r.seq,r.latest,r.created_ms,r.identity_arn,r.tags,v.version,v.config,v.pending,v.changed_ms,`+agcVersionProblem+`
FROM aws_agentcore_runtimes r JOIN aws_agentcore_versions v ON v.region=r.region AND v.runtime=r.id AND v.version=r.latest
WHERE r.region=? AND r.seq>? ORDER BY r.seq LIMIT ?`, q.region, after, limit+1)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var cursor int64
	token := ""
	for rows.Next() {
		var r agcRuntime
		var v agcVersion
		var text string
		if err := rows.Scan(&r.id, &r.name, &r.seq, &r.latest, &r.created, &r.identity, &r.tags, &v.version, &text, &v.pending, &v.changed, &v.problem); err != nil {
			return nil, err
		}
		if len(items) == limit {
			token = strconv.FormatInt(cursor, 10)
			break
		}
		d := json.NewDecoder(strings.NewReader(text))
		d.UseNumber()
		if err := d.Decode(&v.config); err != nil || v.config == nil {
			return nil, fmt.Errorf("damaged configuration of agent runtime %s version %d", r.id, v.version)
		}
		items = append(items, q.agcRuntimeDocument(r, v, false))
		cursor = r.seq
		if versions {
			cursor = v.version
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"agentRuntimes": items}
	if token != "" {
		out["nextToken"] = token
	}
	return out, nil
}

type agcEndpoint struct {
	name, id, tags     string
	description        sql.NullString
	target             int64
	live               sql.NullInt64
	pending, problem   string
	seq, changed, born int64
}

// status evaluates the endpoint against the engine clock: once a change has
// settled well, the target version is live.
func (e agcEndpoint) status(now time.Time) (string, any) {
	status := agcStatus(e.pending, e.problem, e.changed, now)
	if status == "READY" {
		return status, e.target
	}
	if e.live.Valid {
		return status, e.live.Int64
	}
	return status, nil
}

func (q *request) agcReadEndpoint(db querier, runtime, name string) (agcEndpoint, error) {
	var e agcEndpoint
	err := db.QueryRow("SELECT e.name,e.id,e.seq,e.description,e.target,e.live,e.pending,e.changed_ms,e.created_ms,e.tags,"+agcTargetProblem+" FROM aws_agentcore_endpoints e WHERE e.region=? AND e.runtime=? AND e.name=?",
		q.region, runtime, name).Scan(&e.name, &e.id, &e.seq, &e.description, &e.target, &e.live, &e.pending, &e.changed, &e.born, &e.tags, &e.problem)
	if errors.Is(err, sql.ErrNoRows) {
		return e, agcNotFound("The agent runtime %s has no endpoint named %s.", runtime, name)
	}
	return e, err
}

func (q *request) agcEndpointDocument(runtime string, e agcEndpoint) map[string]any {
	status, live := e.status(q.now())
	out := map[string]any{"name": e.name, "id": e.id, "agentRuntimeEndpointArn": q.agcEndpointARN(runtime, e.name),
		"agentRuntimeArn": q.agcRuntimeARN(runtime), "status": status, "targetVersion": strconv.FormatInt(e.target, 10),
		"createdAt": agcTime(e.born), "lastUpdatedAt": agcTime(e.changed)}
	if live != nil {
		out["liveVersion"] = strconv.FormatInt(live.(int64), 10)
	}
	if e.description.Valid {
		out["description"] = e.description.String
	}
	return out
}

func (q *request) agcGetEndpoint() (map[string]any, error) {
	runtime, _ := q.input["agentRuntimeId"].(string)
	name, _ := q.input["endpointName"].(string)
	for _, arn := range []string{q.agcRuntimeARN(runtime), q.agcEndpointARN(runtime, name)} {
		if err := q.authorizeAction("bedrock-agentcore:GetAgentRuntimeEndpoint", arn); err != nil {
			return nil, err
		}
	}
	db := mskReader{q.ctx, q.e.store.db}
	if _, err := q.agcReadRuntime(db, runtime); err != nil {
		return nil, err
	}
	e, err := q.agcReadEndpoint(db, runtime, name)
	if err != nil {
		return nil, err
	}
	out := q.agcEndpointDocument(runtime, e)
	reason, err := q.agcFailureReason(db, runtime, e)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		out["failureReason"] = reason
	}
	return out, nil
}

func (q *request) agcListEndpoints() (map[string]any, error) {
	runtime, _ := q.input["agentRuntimeId"].(string)
	if err := q.authorizeAction("bedrock-agentcore:ListAgentRuntimeEndpoints", "*"); err != nil {
		return nil, err
	}
	after, limit, err := q.agcPage()
	if err != nil {
		return nil, err
	}
	db := mskReader{q.ctx, q.e.store.db}
	if _, err := q.agcReadRuntime(db, runtime); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT e.name,e.id,e.seq,e.description,e.target,e.live,e.pending,e.changed_ms,e.created_ms,e.tags,"+agcTargetProblem+" FROM aws_agentcore_endpoints e WHERE e.region=? AND e.runtime=? AND e.seq>? ORDER BY e.seq LIMIT ?",
		q.region, runtime, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var cursor int64
	token := ""
	for rows.Next() {
		var e agcEndpoint
		if err := rows.Scan(&e.name, &e.id, &e.seq, &e.description, &e.target, &e.live, &e.pending, &e.changed, &e.born, &e.tags, &e.problem); err != nil {
			return nil, err
		}
		if len(items) == limit {
			token = strconv.FormatInt(cursor, 10)
			break
		}
		items = append(items, q.agcEndpointDocument(runtime, e))
		cursor = e.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"runtimeEndpoints": items}
	if token != "" {
		out["nextToken"] = token
	}
	return out, nil
}

func (q *request) agcChangeEndpoint() (map[string]any, error) {
	runtime, _ := q.input["agentRuntimeId"].(string)
	name, _ := q.input["endpointName"].(string)
	if q.op.Name == "CreateAgentRuntimeEndpoint" {
		name, _ = q.input["name"].(string)
	}
	if err := agcNoNUL(q.input["description"]); err != nil {
		return nil, err
	}
	tags := agcTagMap(q.input["tags"])
	if name == agcDefault && q.op.Name != "UpdateAgentRuntimeEndpoint" {
		return nil, invalid("The DEFAULT endpoint is created with the agent runtime, follows its latest version and is deleted with it.")
	}
	runtimeARN, endpointARN := q.agcRuntimeARN(runtime), q.agcEndpointARN(runtime, name)
	checks := [][2]string{{"bedrock-agentcore:" + q.op.Name, runtimeARN}}
	if q.op.Name != "CreateAgentRuntimeEndpoint" {
		checks = append(checks, [2]string{"bedrock-agentcore:" + q.op.Name, endpointARN})
	} else if len(tags) > 0 {
		checks = append(checks, [2]string{"bedrock-agentcore:TagResource", endpointARN})
	}
	for _, c := range checks {
		if err := q.authorizeAction(c[0], c[1]); err != nil {
			return nil, err
		}
	}
	version, versioned := q.agcVersionInput()
	now := q.now().UnixMilli()
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		replay, err := q.agcReplay(tx)
		if err != nil || replay != nil {
			out = replay
			return err
		}
		r, err := q.agcReadRuntime(tx, runtime)
		if err != nil {
			return err
		}
		if !versioned {
			version = r.latest
		}
		if q.op.Name != "DeleteAgentRuntimeEndpoint" {
			v, err := q.agcReadVersion(tx, runtime, version)
			if err != nil {
				return err
			}
			if status := v.status(q.now()); status != "READY" {
				return agcConflict("Version %d of the agent runtime %s is %s; an endpoint can point only at a READY version.", version, runtime, status)
			}
		}
		switch q.op.Name {
		case "CreateAgentRuntimeEndpoint":
			var count int
			if err := tx.QueryRow("SELECT count(*) FROM aws_agentcore_endpoints WHERE region=? AND runtime=?", q.region, runtime).Scan(&count); err != nil {
				return err
			}
			if count >= agcMaxEndpoints {
				return agcQuota("An agent runtime holds at most %d endpoints, DEFAULT included (the default AgentCore quota).", agcMaxEndpoints)
			}
			suffix, err := newID("alnum:10", "")
			if err != nil {
				return err
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			tagText, _ := json.Marshal(tags)
			_, err = tx.Exec("INSERT INTO aws_agentcore_endpoints(region,runtime,name,id,seq,description,target,pending,changed_ms,created_ms,tags) VALUES(?,?,?,?,?,?,?,'CREATING',?,?,?)",
				q.region, runtime, name, name+"-"+suffix, seq, q.input["description"], version, now, now, string(tagText))
			if err != nil && strings.Contains(err.Error(), "UNIQUE") {
				return agcConflict("The agent runtime %s already has an endpoint named %s.", runtime, name)
			}
			if err != nil {
				return err
			}
			out = map[string]any{"targetVersion": strconv.FormatInt(version, 10), "agentRuntimeEndpointArn": endpointARN, "agentRuntimeArn": runtimeARN,
				"agentRuntimeId": runtime, "endpointName": name, "status": "CREATING", "createdAt": agcTime(now)}
		case "UpdateAgentRuntimeEndpoint":
			if name == agcDefault && (versioned && version != r.latest) {
				return invalid("The DEFAULT endpoint follows the latest version of the agent runtime.")
			}
			if err := q.agcRetarget(tx, runtime, name, version, now); err != nil {
				return err
			}
			if d, ok := q.input["description"]; ok {
				if _, err := tx.Exec("UPDATE aws_agentcore_endpoints SET description=? WHERE region=? AND runtime=? AND name=?", d, q.region, runtime, name); err != nil {
					return err
				}
			}
			e, err := q.agcReadEndpoint(tx, runtime, name)
			if err != nil {
				return err
			}
			out = q.agcEndpointDocument(runtime, e)
		default: // DeleteAgentRuntimeEndpoint
			e, err := q.agcReadEndpoint(tx, runtime, name)
			if err != nil {
				return err
			}
			if status, _ := e.status(q.now()); !agcSettled(status) {
				return agcConflict("The endpoint %s is %s; it can be deleted once that has ended.", name, status)
			}
			if err := exactlyOne(tx.Exec("DELETE FROM aws_agentcore_endpoints WHERE region=? AND runtime=? AND name=? AND seq=?", q.region, runtime, name, e.seq)); err != nil {
				return err
			}
			out = map[string]any{"status": "DELETING", "agentRuntimeId": runtime, "endpointName": name}
		}
		return q.agcRemember(tx, out)
	})
	return out, err
}

// agcTagMap converts a TagsMap the decoder has already checked against the
// model's TagKey and TagValue patterns and lengths.
func agcTagMap(raw any) map[string]string {
	tags := map[string]string{}
	m, _ := raw.(map[string]any)
	for k, v := range m {
		tags[k], _ = v.(string)
	}
	return tags
}
