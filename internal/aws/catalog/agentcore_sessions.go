package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon Bedrock AgentCore data plane: InvokeAgentRuntime runs the Python code
// package of a runtime version in the contained interpreter, and
// StopRuntimeSession ends a runtime session.
//
// A session is a row that pins the version it started with and holds its
// deadlines. Every request gets a new interpreter, so no memory of the agent
// outlives a request, and the payload and the answer are never stored.

const agcDataModel = "bedrock-agentcore"

const (
	agcRunLimit         = 30 * time.Second // start of the interpreter included
	agcStartLimit       = 2 * time.Minute  // the one start of the shared interpreter
	agcEnvironmentBytes = 4 << 10          // the limit of native Lambda functions
	agcCodeStore        = 64 << 20         // code packages of all runtimes together
)

// AgentCoreRunner is the trusted native composition that runs agent code. A
// request of the caller that it refuses is an *AgentCoreRefusal.
type AgentCoreRunner struct {
	// Role reports whether AgentCore may assume an execution role.
	Role func(ctx context.Context, tx *sql.Tx, role string) error
	// Code reads a bounded code package from S3 as its execution role.
	Code func(ctx context.Context, tx *sql.Tx, req AgentCoreCode) ([]byte, error)
	// Bundle makes the ZIP the interpreter runs from a code package.
	Bundle func(code []byte, entry string) ([]byte, error)
	// Ready starts the shared interpreter once, outside the limit of a run.
	Ready func(ctx context.Context) error
	// Run answers one request. No transaction may be open.
	Run func(ctx context.Context, run AgentCoreRun) (AgentCoreAnswer, error)
}

// AgentCoreRefusal tells a caller why agent code cannot be read or run.
type AgentCoreRefusal struct{ Message string }

func (r *AgentCoreRefusal) Error() string { return r.Message }

// AgentCoreCode names a code package; an empty Version is the current one.
type AgentCoreCode struct{ Region, Role, Bucket, Key, Version string }

// AgentCoreRun is one request to an agent.
type AgentCoreRun struct {
	Region, Role, Entry, Session, Request string
	Bundle, Payload                       []byte
	Environment                           map[string]string
	Timeout                               time.Duration
}

// AgentCoreAnswer is what the trusted adapter reports: the JSON text of the
// answer, or the error the entrypoint raised, or why the program ended without
// answering; and the ping status after the answer.
type AgentCoreAnswer struct {
	Body                *string
	Raised, Ended, Ping string
}

// agcRun is a request whose agent is running in this process.
type agcRun struct {
	session string // the generation of its session
	stop    context.CancelFunc
}

// agcClientError is RuntimeClientError. detail may hold text of the agent: it
// goes to the caller only and never to the event history.
func agcClientError(message, detail string) error {
	f := &fault{kind: "unsupported", code: "RuntimeClientError", message: message}
	if detail != "" {
		f.fields = map[string]any{"message": message + " " + detail}
	}
	return f
}

// agcRefused turns a refusal of the runner into the error of the operation.
func agcRefused(err error) error {
	var refusal *AgentCoreRefusal
	if errors.As(err, &refusal) {
		return agcClientError(refusal.Message, "")
	}
	return err
}

// agcErrorMembers adds the members of a data-plane exception. The model
// requires a reason on ValidationException; every refusal here is about a member.
func agcErrorMembers(shape *Shape, f *fault) map[string]any {
	out := map[string]any{}
	if text, ok := f.fields["message"]; ok {
		out["message"] = text
	}
	if _, ok := shape.Members["reason"]; ok {
		out["reason"] = "FieldValidationFailed"
	}
	return out
}

// agcUnrunnable says why the simulator can never run a version, or "".
func agcUnrunnable(config map[string]any) string {
	network, _ := config["networkConfiguration"].(map[string]any)
	protocol, _ := config["protocolConfiguration"].(map[string]any)
	code, _ := lookupPath(config, "agentRuntimeArtifact.codeConfiguration").(map[string]any)
	switch {
	case code == nil:
		return "The simulator runs no containers, so a version with containerConfiguration cannot be invoked. Use codeConfiguration with a Python ZIP package."
	case network["networkMode"] == "VPC":
		return "The simulator's sandbox has no network, so a version with networkMode VPC cannot be invoked."
	case protocol != nil && protocol["serverProtocol"] != "HTTP":
		return "The simulator serves the HTTP protocol contract only, not MCP or A2A."
	case config["authorizerConfiguration"] != nil:
		return "The simulator verifies no JWT, so a version with authorizerConfiguration cannot be invoked."
	case config["requestHeaderConfiguration"] != nil:
		return "The simulator passes no request header to an agent, so a version with requestHeaderConfiguration cannot be invoked."
	case agcEntry(code) == "":
		return "The simulator runs an entryPoint of exactly one Python file, without opentelemetry-instrument."
	}
	size := 0
	for name, value := range agcEnvironment(config) {
		if strings.Contains(name, "=") {
			return "The name of an environment variable holds an equals sign."
		}
		size += len(name) + len(value)
	}
	if size > agcEnvironmentBytes {
		return "The environment variables exceed 4 KiB, the simulator's limit for guest code."
	}
	return ""
}

// agcEntry is the one Python file of an entryPoint, or "".
func agcEntry(code map[string]any) string {
	list, _ := code["entryPoint"].([]any)
	if len(list) != 1 {
		return ""
	}
	entry, _ := list[0].(string)
	if !strings.HasSuffix(entry, ".py") || !fs.ValidPath(entry) {
		return ""
	}
	return entry
}

func agcEnvironment(config map[string]any) map[string]string {
	out := map[string]string{}
	given, _ := config["environmentVariables"].(map[string]any)
	for name, value := range given {
		out[name], _ = value.(string)
	}
	return out
}

// agcFetchCode reads the code package of a version and makes the bundle the
// interpreter runs. Only the read happens in a transaction.
func (q *request) agcFetchCode(config map[string]any) ([]byte, error) {
	code, _ := lookupPath(config, "agentRuntimeArtifact.codeConfiguration").(map[string]any)
	object, _ := lookupPath(code, "code.s3").(map[string]any)
	req := AgentCoreCode{Region: q.region, Role: dataText(config["roleArn"]), Bucket: dataText(object["bucket"]), Key: dataText(object["prefix"]), Version: dataText(object["versionId"])}
	var data []byte
	err := q.commit(func(tx *sql.Tx) (err error) {
		data, err = q.e.cfg.AgentCore.Code(q.ctx, tx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.e.cfg.AgentCore.Bundle(data, agcEntry(code))
}

// agcDeployCode reads the code of a new version. AgentCore refuses the version
// when it cannot; the simulator stores it with the problem, because it accepted
// such requests before it ran agents, and reads the code again at an invocation.
func (q *request) agcDeployCode(config map[string]any) (bundle []byte, problem string, err error) {
	if q.e.cfg.AgentCore == nil || agcUnrunnable(config) != "" {
		return nil, "", nil
	}
	bundle, err = q.agcFetchCode(config)
	var refusal *AgentCoreRefusal
	if errors.As(err, &refusal) {
		return nil, refusal.Message, nil
	}
	return bundle, "", err
}

// agcStoreCode keeps the code of a version. The first code stored stays: a
// version is immutable, whatever happens to the object in S3 later.
func (q *request) agcStoreCode(tx *sql.Tx, runtime string, version int64, bundle []byte, problem string) error {
	if bundle == nil && problem == "" {
		return nil
	}
	var stored int
	if err := tx.QueryRow("SELECT coalesce(sum(length(bundle)),0) FROM aws_agentcore_code").Scan(&stored); err != nil {
		return err
	}
	if stored+len(bundle) > agcCodeStore {
		bundle, problem = nil, "The simulator keeps at most 64 MiB of agent code. Delete agent runtimes to make room."
	}
	var blob any // the driver binds a nil []byte as an empty blob, not as NULL
	if bundle != nil {
		blob = bundle
	}
	_, err := tx.Exec(`INSERT INTO aws_agentcore_code(region,runtime,version,bundle,problem) VALUES(?,?,?,?,?)
ON CONFLICT(region,runtime,version) DO UPDATE SET bundle=excluded.bundle, problem=excluded.problem WHERE bundle IS NULL`, q.region, runtime, version, blob, problem)
	return err
}

// agcFailureReason is the failureReason of an endpoint whose live version
// cannot run although the endpoint is READY.
func (q *request) agcFailureReason(db querier, runtime string, version int64) (string, error) {
	v, err := q.agcReadVersion(db, runtime, version)
	if err != nil {
		return "", err
	}
	if reason := agcUnrunnable(v.config); reason != "" {
		return reason, nil
	}
	var problem string
	err = db.QueryRow("SELECT problem FROM aws_agentcore_code WHERE region=? AND runtime=? AND version=?", q.region, runtime, version).Scan(&problem)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if problem != "" {
		problem = "The code could not be read when it was deployed; the next invocation reads it again. " + problem
	}
	return problem, err
}

var (
	agcRuntimeID    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,99}-[a-zA-Z0-9]{10}$`)
	agcEndpointName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,47}$`)
)

// agcSessionTarget reads the runtime and endpoint of a data-plane request and
// checks the caller's permission on both, as the endpoint operations do.
func (q *request) agcSessionTarget() (runtime, endpoint string, err error) {
	named := dataText(q.input["agentRuntimeArn"])
	runtime = strings.TrimPrefix(named, q.agcRuntimeARN(""))
	if !agcRuntimeID.MatchString(runtime) || runtime == named && q.input["accountId"] == nil {
		return "", "", invalid("agentRuntimeArn must be the ARN of an agent runtime of this account and Region, or its ID together with accountId.")
	}
	endpoint = agcDefault
	if given, ok := q.input["qualifier"].(string); ok {
		endpoint = given
	}
	if !agcEndpointName.MatchString(endpoint) {
		return "", "", invalid("qualifier must be the name of an endpoint of the agent runtime.")
	}
	for _, arn := range []string{q.agcRuntimeARN(runtime), q.agcEndpointARN(runtime, endpoint)} {
		if err := q.authorizeAction("bedrock-agentcore:"+q.op.Name, arn); err != nil {
			return "", "", err
		}
	}
	return runtime, endpoint, nil
}

// agcPayload checks the members of an invocation and returns its JSON payload.
func (q *request) agcPayload() ([]byte, error) {
	for _, member := range []string{"runtimeUserId", "mcpSessionId", "mcpProtocolVersion", "traceId", "traceParent", "traceState", "baggage"} {
		if q.input[member] != nil {
			return nil, invalid("The simulator does not support %s: it has no workload access tokens, no MCP and no tracing.", member)
		}
	}
	if given, ok := q.input["contentType"].(string); ok {
		media, _, err := mime.ParseMediaType(given)
		if err != nil || media != "application/json" && media != "application/octet-stream" {
			return nil, invalid("The simulator passes only a JSON payload to an agent; use the content type application/json.")
		}
	}
	if given, ok := q.input["accept"].(string); ok && !strings.Contains(given, "application/json") && !strings.Contains(given, "application/*") && !strings.Contains(given, "*/*") {
		return nil, invalid("The simulator answers only with application/json; it serves no event stream.")
	}
	payload, _ := q.input["payload"].([]byte)
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return nil, agcClientError("Received error (400) from runtime. The payload is not JSON.", "")
	}
	return payload, nil
}

// agcSessionVersion is the version that serves a session: the one it started
// with, or for a new session the live version of the endpoint.
func (q *request) agcSessionVersion(db querier, runtime, endpoint, session string) (int64, error) {
	if _, err := q.agcReadRuntime(db, runtime); err != nil {
		return 0, err
	}
	e, err := q.agcReadEndpoint(db, runtime, endpoint)
	if err != nil {
		return 0, err
	}
	var version int64
	err = db.QueryRow("SELECT version FROM aws_agentcore_sessions WHERE region=? AND runtime=? AND endpoint=? AND id=? AND until_ms>?",
		q.region, runtime, endpoint, session, q.now().UnixMilli()).Scan(&version)
	if !errors.Is(err, sql.ErrNoRows) {
		return version, err
	}
	status, live := e.status(q.now())
	if live == nil {
		return 0, agcClientError("The endpoint "+endpoint+" is "+status+"; it can be invoked once it is READY.", "")
	}
	return live.(int64), nil
}

// agcOpenSession continues a session or starts it, and returns its generation
// and the time that is left until its maximum lifetime.
func (q *request) agcOpenSession(tx *sql.Tx, runtime, endpoint, session string, v agcVersion) (string, time.Duration, error) {
	now := q.now().UnixMilli()
	var generation string
	var version, ends int64
	err := tx.QueryRow("SELECT generation,version,ends_ms FROM aws_agentcore_sessions WHERE region=? AND runtime=? AND endpoint=? AND id=? AND until_ms>?",
		q.region, runtime, endpoint, session, now).Scan(&generation, &version, &ends)
	if err == nil && version != v.version {
		return "", 0, &fault{kind: "limit", code: "ThrottlingException", message: "The session was started by another request with another version. Retry."}
	}
	if err == nil {
		return generation, time.Duration(ends-now) * time.Millisecond, q.agcUsed(tx, generation, false)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	if _, err := tx.Exec("DELETE FROM aws_agentcore_sessions WHERE until_ms<=?", now); err != nil {
		return "", 0, err
	}
	var active int
	if err := tx.QueryRow("SELECT count(*) FROM aws_agentcore_sessions WHERE region=?", q.region).Scan(&active); err != nil {
		return "", 0, err
	}
	quota := 2500
	if q.region == "us-east-1" || q.region == "us-west-2" {
		quota = 5000
	}
	if active >= quota {
		return "", 0, agcQuota("An account has at most %d active sessions in this Region (the default AgentCore quota).", quota)
	}
	lifecycle, _ := v.config["lifecycleConfiguration"].(map[string]any)
	idle, idleOK := Number(lifecycle["idleRuntimeSessionTimeout"])
	life, lifeOK := Number(lifecycle["maxLifetime"])
	if !idleOK || !lifeOK {
		return "", 0, errors.New("damaged lifecycle configuration of an agent runtime")
	}
	if generation, err = newID("uuid", ""); err != nil {
		return "", 0, err
	}
	ends = now + int64(life)*1000
	_, err = tx.Exec("INSERT INTO aws_agentcore_sessions(region,runtime,endpoint,id,version,generation,idle_ms,until_ms,ends_ms) VALUES(?,?,?,?,?,?,?,?,?)",
		q.region, runtime, endpoint, session, v.version, generation, int64(idle)*1000, min(now+int64(idle)*1000, ends), ends)
	return generation, time.Duration(ends-now) * time.Millisecond, err
}

// agcUsed restarts the idle time of a session. A busy agent keeps its session
// until the maximum lifetime. errNotOneRow means that the session has ended.
func (q *request) agcUsed(tx *sql.Tx, generation string, busy bool) error {
	return exactlyOne(tx.Exec("UPDATE aws_agentcore_sessions SET until_ms=CASE WHEN ? THEN ends_ms ELSE min(?+idle_ms, ends_ms) END WHERE generation=?",
		busy, q.now().UnixMilli(), generation))
}

func agcInvoke(q *request) (map[string]any, error) {
	runtime, endpoint, err := q.agcSessionTarget()
	if err != nil {
		return nil, err
	}
	payload, err := q.agcPayload()
	if err != nil {
		return nil, err
	}
	session, given := q.input["runtimeSessionId"].(string)
	if !given {
		if session, err = newID("uuid", ""); err != nil {
			return nil, err
		}
	}
	requestID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	db := mskReader{q.ctx, q.e.store.db}
	version, err := q.agcSessionVersion(db, runtime, endpoint, session)
	if err != nil {
		return nil, err
	}
	v, err := q.agcReadVersion(db, runtime, version)
	if err != nil {
		return nil, err
	}
	if reason := agcUnrunnable(v.config); reason != "" {
		return nil, agcClientError(reason, "")
	}
	runner := q.e.cfg.AgentCore
	if runner == nil {
		return nil, agcClientError("This simulator is composed without an interpreter for agents.", "")
	}
	var stored int
	if err := db.QueryRow("SELECT count(*) FROM aws_agentcore_code WHERE region=? AND runtime=? AND version=? AND bundle IS NOT NULL", q.region, runtime, version).Scan(&stored); err != nil {
		return nil, err
	}
	var fetched []byte
	if stored == 0 {
		if fetched, err = q.agcFetchCode(v.config); err != nil {
			return nil, agcRefused(err)
		}
	}
	// The listener's own deadlines are no longer than one run, and the first
	// request also starts the interpreter. A writer that cannot extend them
	// keeps the shorter ones.
	deadline := time.Now().Add(agcStartLimit + agcRunLimit + 10*time.Second)
	connection := http.NewResponseController(q.w)
	_ = connection.SetReadDeadline(deadline)
	_ = connection.SetWriteDeadline(deadline)
	if err := runner.Ready(q.ctx); err != nil {
		return nil, err
	}

	guest, stop := context.WithCancel(q.ctx)
	defer stop()
	running := &agcRun{stop: stop}
	defer q.e.agcRuns.Delete(running)
	code, _ := lookupPath(v.config, "agentRuntimeArtifact.codeConfiguration").(map[string]any)
	run := AgentCoreRun{Region: q.region, Role: dataText(v.config["roleArn"]), Entry: agcEntry(code), Session: session, Request: requestID,
		Payload: payload, Environment: agcEnvironment(v.config)}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.agcReadEndpoint(tx, runtime, endpoint); err != nil {
			return err
		}
		if err := runner.Role(q.ctx, tx, run.Role); err != nil {
			return agcRefused(err)
		}
		if err := q.agcStoreCode(tx, runtime, version, fetched, ""); err != nil {
			return err
		}
		var problem string
		if err := tx.QueryRow("SELECT bundle,problem FROM aws_agentcore_code WHERE region=? AND runtime=? AND version=?", q.region, runtime, version).Scan(&run.Bundle, &problem); err != nil {
			return err
		}
		if run.Bundle == nil {
			return agcClientError(problem, "")
		}
		generation, left, err := q.agcOpenSession(tx, runtime, endpoint, session, v)
		if err != nil {
			return err
		}
		// Registered before the commit, so a stop that finds the session finds the run.
		running.session, run.Timeout = generation, min(agcRunLimit, left)
		q.e.agcRuns.Store(running, nil)
		return nil
	})
	if err != nil {
		return nil, err
	}
	answer, failed := runner.Run(guest, run)
	err = q.commit(func(tx *sql.Tx) error { return q.agcUsed(tx, running.session, answer.Ping == "HealthyBusy") })
	var lost *fault
	if errors.As(err, &lost) {
		return nil, agcClientError("The session was stopped, expired or deleted before the agent answered.", "")
	}
	if err != nil {
		return nil, err
	}
	switch {
	case failed != nil:
		return nil, agcRefused(failed)
	case answer.Raised != "":
		return nil, agcClientError("Received error (500) from runtime. The simulator writes no agent logs.", "The agent reported: "+agcClip(answer.Raised))
	case answer.Body == nil:
		return nil, agcClientError("The agent's program ended before it answered. The simulator writes no agent logs.", agcClip(answer.Ended))
	case !json.Valid([]byte(*answer.Body)):
		return nil, agcClientError("The agent's answer is not JSON.", "")
	}
	return map[string]any{"runtimeSessionId": session, "contentType": "application/json", "response": []byte(*answer.Body), "statusCode": int64(200)}, nil
}

// agcClip bounds text of the agent in an error; the adapter's own bound is
// inside the sandbox, where the agent can change it.
func agcClip(text string) string {
	if len(text) > 4096 {
		text = strings.ToValidUTF8(text[:4096], "")
	}
	return text
}

func agcStopSession(q *request) (map[string]any, error) {
	runtime, endpoint, err := q.agcSessionTarget()
	if err != nil {
		return nil, err
	}
	session := dataText(q.input["runtimeSessionId"])
	out := map[string]any{"runtimeSessionId": session, "statusCode": int64(200)}
	var generation string
	err = q.commit(func(tx *sql.Tx) error {
		if replay, err := q.agcReplay(tx); err != nil || replay != nil {
			return err
		}
		if _, err := q.agcReadEndpoint(tx, runtime, endpoint); err != nil {
			return err
		}
		err := tx.QueryRow("SELECT generation FROM aws_agentcore_sessions WHERE region=? AND runtime=? AND endpoint=? AND id=? AND until_ms>?",
			q.region, runtime, endpoint, session, q.now().UnixMilli()).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) {
			return agcNotFound("The session was not found or has already ended.")
		}
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_agentcore_sessions WHERE generation=?", generation)); err != nil {
			return err
		}
		return q.agcRemember(tx, out)
	})
	if err != nil || generation == "" { // a replay stopped its session before
		return out, err
	}
	q.e.agcRuns.Range(func(key, _ any) bool {
		if run := key.(*agcRun); run.session == generation {
			run.stop()
		}
		return true
	})
	return out, nil
}
