package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const cpTestRole = "arn:aws:iam::000000000000:role/pipeline-role"

// cpEnv drives CodePipeline over HTTP with a bridge whose buckets and objects
// live in the same database, so a rolled back request also rolls them back.
type cpEnv struct {
	t  *testing.T
	h  *harness
	mu sync.Mutex
	// roles maps a role ARN to the s3 actions its policy denies; a role that
	// is absent does not exist.
	roles map[string]map[string]bool
	// broken names a bucket whose writes fail with an infrastructure error;
	// full names one that refuses writes after removing the object it replaces.
	broken, full string
	// denied is an IAM action that the service roles of builds do not have.
	denied string
}

var errCPStorageBroke = errors.New("the test object store broke")

func newCPEnv(t *testing.T) *cpEnv {
	t.Helper()
	e := &cpEnv{t: t, h: newHarness(t, codePipeline), roles: map[string]map[string]bool{cpTestRole: {}}}
	// A clock with milliseconds, so second precision would be noticed.
	e.h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	e.install(e.h)
	for _, bucket := range []string{"source", "artifacts", "site"} {
		e.bucket("us-east-1", bucket, true)
	}
	e.object("us-east-1", "source", "app.zip", "v1", "release one")
	return e
}

func (e *cpEnv) install(h *harness) {
	e.t.Helper()
	if _, err := h.db.Exec(`CREATE TABLE IF NOT EXISTS cptest_buckets(region TEXT,name TEXT,versioned INTEGER,PRIMARY KEY(region,name));
 CREATE TABLE IF NOT EXISTS cptest_objects(region TEXT,bucket TEXT,key TEXT,version TEXT,data BLOB,PRIMARY KEY(region,bucket,key))`); err != nil {
		e.t.Fatal(err)
	}
	h.engine.cfg.CodePipelineS3 = &CodePipelineObjects{
		Role: func(_ context.Context, _ *sql.Tx, role string) (func(string, string) string, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			denied, exists := e.roles[role]
			if !exists {
				return nil, ErrCodePipelineRole
			}
			copied := map[string]bool{}
			for key := range denied {
				copied[key] = true
			}
			return func(action, resource string) string {
				for entry := range copied {
					if entry == action || entry == action+" "+resource || strings.HasSuffix(entry, "*") && strings.HasPrefix(action+" "+resource, strings.TrimSuffix(entry, "*")) {
						return "implicitDeny"
					}
				}
				return "allowed"
			}, nil
		},
		Versioned: func(ctx context.Context, tx *sql.Tx, region, bucket string) (bool, error) {
			var versioned bool
			err := tx.QueryRowContext(ctx, "SELECT versioned FROM cptest_buckets WHERE region=? AND name=?", region, bucket).Scan(&versioned)
			if errors.Is(err, sql.ErrNoRows) {
				return false, ErrCodePipelineBucketMissing
			}
			return versioned, err
		},
		Read: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) (CodePipelineObject, error) {
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cptest_buckets WHERE region=? AND name=?", region, bucket).Scan(&n); err != nil {
				return CodePipelineObject{}, err
			}
			if n == 0 {
				return CodePipelineObject{}, ErrCodePipelineBucketMissing
			}
			o := CodePipelineObject{ETag: `"etag-of-` + key + `"`, Modified: time.Date(2026, 11, 1, 8, 0, 0, 456_789_000, time.UTC)}
			err := tx.QueryRowContext(ctx, "SELECT data,version FROM cptest_objects WHERE region=? AND bucket=? AND key=?", region, bucket, key).Scan(&o.Data, &o.VersionID)
			if errors.Is(err, sql.ErrNoRows) {
				return o, ErrCodePipelineObjectMissing
			}
			return o, err
		},
		Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cptest_buckets WHERE region=? AND name=?", region, bucket).Scan(&n); err != nil {
				return err
			}
			e.mu.Lock()
			broken, full := e.broken, e.full
			e.mu.Unlock()
			switch {
			case !cpObjectKey(key):
				return ErrCodePipelineKeyInvalid
			case n == 0:
				return ErrCodePipelineBucketMissing
			case bucket == broken:
				return errCPStorageBroke
			case bucket == full:
				// Like the native store, the refused write has already removed
				// the object it was going to replace.
				if _, err := tx.ExecContext(ctx, "DELETE FROM cptest_objects WHERE region=? AND bucket=? AND key=?", region, bucket, key); err != nil {
					return err
				}
				return ErrCodePipelineStoreFull
			}
			_, err := tx.ExecContext(ctx, "INSERT INTO cptest_objects(region,bucket,key,version,data) VALUES(?,?,?,'w',?) ON CONFLICT(region,bucket,key) DO UPDATE SET data=excluded.data", region, bucket, key, data)
			return err
		},
	}
}

func (e *cpEnv) bucket(region, name string, versioned bool) {
	e.t.Helper()
	inject(e.t, e.h.db, fmt.Sprintf("INSERT OR REPLACE INTO cptest_buckets(region,name,versioned) VALUES('%s','%s',%t)", region, name, versioned))
}

func (e *cpEnv) object(region, bucket, key, version, data string) {
	e.t.Helper()
	if _, err := e.h.db.Exec("INSERT OR REPLACE INTO cptest_objects(region,bucket,key,version,data) VALUES(?,?,?,?,?)", region, bucket, key, version, []byte(data)); err != nil {
		e.t.Fatal(err)
	}
}

// stored returns an object of the test store, or "<absent>".
func (e *cpEnv) stored(bucket, key string) string {
	e.t.Helper()
	var data []byte
	err := e.h.db.QueryRow("SELECT data FROM cptest_objects WHERE region='us-east-1' AND bucket=? AND key=?", bucket, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "<absent>"
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

func (e *cpEnv) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.h.db.QueryRow(query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *cpEnv) cp(op string, input any) reply { return e.h.json1("codepipeline", op, input) }

func (e *cpEnv) cpIn(region, op string, input any) reply {
	return cpCall(e.h, region, "", op, input)
}

// cpCall sends one CodePipeline operation signed for a Region, optionally as
// another simulator principal.
func cpCall(h *harness, region, principal, op string, input any) reply {
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "CodePipeline_20150709."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	if principal != "" {
		req.Header.Set("X-Simulator-Principal", principal)
	}
	sign(req, "codepipeline", region)
	return h.do(req)
}

// ok fails the test unless the reply is HTTP 200.
func (e *cpEnv) ok(r reply) map[string]any {
	e.t.Helper()
	if r.status != 200 {
		e.t.Fatalf("status %d %s", r.status, r.raw)
	}
	return r.body
}

// refused fails the test unless the reply is the named error with the status.
func (e *cpEnv) refused(r reply, status int, code string) {
	e.t.Helper()
	if r.status != status || r.code() != code {
		e.t.Fatalf("want %d %s, got %d %s", status, code, r.status, r.raw)
	}
}

func cpDeclared(name, category, provider string, more map[string]any) map[string]any {
	action := map[string]any{"name": name, "actionTypeId": map[string]any{"category": category, "owner": "AWS", "provider": provider, "version": "1"}}
	for key, value := range more {
		action[key] = value
	}
	return action
}

func cpSourceAction() map[string]any {
	return cpDeclared("Fetch", "Source", "S3", map[string]any{
		"configuration":   map[string]any{"S3Bucket": "source", "S3ObjectKey": "app.zip", "PollForSourceChanges": "false"},
		"outputArtifacts": []any{map[string]any{"name": "app"}}, "namespace": "SourceVariables"})
}

func cpDeployAction() map[string]any {
	return cpDeclared("Publish", "Deploy", "S3", map[string]any{
		"configuration":  map[string]any{"BucketName": "site", "Extract": "false", "ObjectKey": "live/app.zip"},
		"inputArtifacts": []any{map[string]any{"name": "app"}}})
}

func cpStageOf(name string, actions ...any) map[string]any {
	return map[string]any{"name": name, "actions": actions}
}

// cpDeclaration is a source stage, a manual approval stage and a deploy stage.
func cpDeclaration(name string, change func(p map[string]any)) map[string]any {
	p := map[string]any{"name": name, "roleArn": cpTestRole, "artifactStore": map[string]any{"type": "S3", "location": "artifacts"},
		"stages": []any{
			cpStageOf("Source", cpSourceAction()),
			cpStageOf("Gate", cpDeclared("Review", "Approval", "Manual", nil)),
			cpStageOf("Release", cpDeployAction()),
		}}
	if change != nil {
		change(p)
	}
	return p
}

// cpDirect is a source stage followed directly by a deploy stage.
func cpDirect(name string) map[string]any {
	return cpDeclaration(name, func(p map[string]any) {
		p["stages"] = []any{p["stages"].([]any)[0], p["stages"].([]any)[2]}
	})
}

func (e *cpEnv) create(declaration map[string]any) {
	e.t.Helper()
	e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": declaration}))
}

func (e *cpEnv) start(name string) string {
	e.t.Helper()
	return e.ok(e.cp("StartPipelineExecution", map[string]any{"name": name}))["pipelineExecutionId"].(string)
}

func (e *cpEnv) status(name, id string) string {
	e.t.Helper()
	body := e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": name, "pipelineExecutionId": id}))
	return body["pipelineExecution"].(map[string]any)["status"].(string)
}

// stage returns one stage of GetPipelineState.
func (e *cpEnv) stage(name, stage string) map[string]any {
	e.t.Helper()
	for _, item := range e.ok(e.cp("GetPipelineState", map[string]any{"name": name}))["stageStates"].([]any) {
		if state := item.(map[string]any); state["stageName"] == stage {
			return state
		}
	}
	e.t.Fatalf("no stage %s", stage)
	return nil
}

func (e *cpEnv) action(name, stage, action string) map[string]any {
	e.t.Helper()
	for _, item := range e.stage(name, stage)["actionStates"].([]any) {
		if state := item.(map[string]any); state["actionName"] == action {
			latest, _ := state["latestExecution"].(map[string]any)
			return latest
		}
	}
	e.t.Fatalf("no action %s", action)
	return nil
}

func (e *cpEnv) token(name string) string {
	e.t.Helper()
	token, _ := e.action(name, "Gate", "Review")["token"].(string)
	if token == "" {
		e.t.Fatal("no open approval")
	}
	return token
}

func (e *cpEnv) answer(name, token, status string) reply {
	return e.cp("PutApprovalResult", map[string]any{"pipelineName": name, "stageName": "Gate", "actionName": "Review", "token": token,
		"result": map[string]any{"summary": "reviewed", "status": status}})
}

func cpEpoch(t *testing.T, value any) time.Time {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok {
		t.Fatalf("timestamp %#v is not a JSON number", value)
	}
	seconds, err := number.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return time.UnixMilli(int64(seconds*1000 + 0.5)).UTC()
}

func TestCodePipelinePassesTheSourceObjectThroughApprovalToTheDeployBucket(t *testing.T) {
	e := newCPEnv(t)
	created := e.ok(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("release", nil), "tags": []any{map[string]any{"key": "team", "value": "a"}}}))
	if p := created["pipeline"].(map[string]any); p["version"] != json.Number("1") || p["executionMode"] != "SUPERSEDED" {
		t.Fatalf("created %v", p)
	}
	started := e.h.now
	id := e.start("release")
	if !strings.Contains(id, "-") || len(id) != 36 {
		t.Fatalf("execution ID %q", id)
	}
	// The source ran inside the request; the approval holds the execution.
	execution := e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "release", "pipelineExecutionId": id}))["pipelineExecution"].(map[string]any)
	revision := execution["artifactRevisions"].([]any)[0].(map[string]any)
	if execution["status"] != "InProgress" || execution["pipelineVersion"] != json.Number("1") || execution["executionMode"] != "SUPERSEDED" ||
		execution["executionType"] != "STANDARD" || revision["name"] != "app" || revision["revisionId"] != "v1" || revision["revisionChangeIdentifier"] != "etag-of-app.zip" {
		t.Fatalf("execution %v", execution)
	}
	if got := cpEpoch(t, revision["created"]); !got.Equal(time.Date(2026, 11, 1, 8, 0, 0, 456_000_000, time.UTC)) {
		t.Fatalf("revision created %v", got)
	}
	trigger := execution["trigger"].(map[string]any)
	if trigger["triggerType"] != "StartPipelineExecution" || trigger["triggerDetail"] != "arn:aws:iam::000000000000:user/simulator-admin" {
		t.Fatalf("trigger %v", trigger)
	}
	if e.stored("site", "live/app.zip") != "<absent>" {
		t.Fatal("deployed before the approval")
	}
	state := e.ok(e.cp("GetPipelineState", map[string]any{"name": "release"}))
	if state["pipelineName"] != "release" || state["pipelineVersion"] != json.Number("1") || !cpEpoch(t, state["created"]).Equal(started) || !cpEpoch(t, state["updated"]).Equal(started) {
		t.Fatalf("state %v", state)
	}
	stages := state["stageStates"].([]any)
	source, gate, release := stages[0].(map[string]any), stages[1].(map[string]any), stages[2].(map[string]any)
	if _, has := source["inboundTransitionState"]; has || gate["inboundTransitionState"].(map[string]any)["enabled"] != true {
		t.Fatalf("transitions %v %v", source, gate)
	}
	if source["latestExecution"].(map[string]any)["status"] != "Succeeded" || gate["latestExecution"].(map[string]any)["status"] != "InProgress" ||
		gate["latestExecution"].(map[string]any)["pipelineExecutionId"] != id || release["latestExecution"] != nil {
		t.Fatalf("stage executions %v", stages)
	}
	review := gate["actionStates"].([]any)[0].(map[string]any)["latestExecution"].(map[string]any)
	if review["status"] != "InProgress" || len(review["token"].(string)) != 36 || !cpEpoch(t, review["lastStatusChange"]).Equal(started) {
		t.Fatalf("approval %v", review)
	}
	if never := release["actionStates"].([]any)[0].(map[string]any); never["actionName"] != "Publish" || never["latestExecution"] != nil {
		t.Fatalf("an action that never ran reports %v", never)
	}
	// The stored artifact is a real object of the artifact bucket.
	actions := e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": "release"}))["actionExecutionDetails"].([]any)
	if len(actions) != 2 || actions[0].(map[string]any)["actionName"] != "Review" {
		t.Fatalf("actions %v", actions)
	}
	fetch := actions[1].(map[string]any)
	location := fetch["output"].(map[string]any)["outputArtifacts"].([]any)[0].(map[string]any)["s3location"].(map[string]any)
	key := location["key"].(string)
	if location["bucket"] != "artifacts" || !strings.HasPrefix(key, "release/app/") || len(key) > 100 || e.stored("artifacts", key) != "release one" {
		t.Fatalf("artifact %v", location)
	}
	variables := fetch["output"].(map[string]any)["outputVariables"].(map[string]any)
	if fmt.Sprint(variables) != "map[BucketName:source ETag:etag-of-app.zip ObjectKey:app.zip VersionId:v1]" {
		t.Fatalf("variables %v", variables)
	}
	input := fetch["input"].(map[string]any)
	if fetch["status"] != "Succeeded" || input["namespace"] != "SourceVariables" || answeredNamespace(actions[0]) != nil || fetch["stageName"] != "Source" || fetch["pipelineVersion"] != json.Number("1") || input["region"] != "us-east-1" ||
		input["actionTypeId"].(map[string]any)["provider"] != "S3" || input["configuration"].(map[string]any)["S3ObjectKey"] != "app.zip" ||
		input["resolvedConfiguration"].(map[string]any)["S3Bucket"] != "source" || !cpEpoch(t, fetch["startTime"]).Equal(started) || !cpEpoch(t, fetch["lastUpdateTime"]).Equal(started) {
		t.Fatalf("source action %v", fetch)
	}
	// Approving one minute later releases the stored artifact to the deploy bucket.
	e.h.now = started.Add(time.Minute)
	approved := e.ok(e.answer("release", review["token"].(string), "Approved"))
	if !cpEpoch(t, approved["approvedAt"]).Equal(e.h.now) {
		t.Fatalf("approvedAt %v", approved)
	}
	if e.status("release", id) != "Succeeded" || e.stored("site", "live/app.zip") != "release one" {
		t.Fatalf("status %s, deployed %q", e.status("release", id), e.stored("site", "live/app.zip"))
	}
	done := e.action("release", "Gate", "Review")
	if done["status"] != "Succeeded" || done["summary"] != "reviewed" || done["lastUpdatedBy"] != "arn:aws:iam::000000000000:user/simulator-admin" || done["token"] != nil {
		t.Fatalf("answered approval %v", done)
	}
	actions = e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": "release"}))["actionExecutionDetails"].([]any)
	publish, answered := actions[0].(map[string]any), actions[1].(map[string]any)
	if publish["actionName"] != "Publish" || publish["status"] != "Succeeded" ||
		publish["input"].(map[string]any)["inputArtifacts"].([]any)[0].(map[string]any)["s3location"].(map[string]any)["key"] != key {
		t.Fatalf("deploy action %v", publish)
	}
	if answered["updatedBy"] != "arn:aws:iam::000000000000:user/simulator-admin" || !cpEpoch(t, answered["lastUpdateTime"]).Equal(e.h.now) ||
		answered["output"].(map[string]any)["executionResult"].(map[string]any)["externalExecutionSummary"] != "reviewed" {
		t.Fatalf("answered action %v", answered)
	}
	summaries := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "release"}))["pipelineExecutionSummaries"].([]any)
	summary := summaries[0].(map[string]any)
	if len(summaries) != 1 || summary["pipelineExecutionId"] != id || summary["status"] != "Succeeded" || !cpEpoch(t, summary["startTime"]).Equal(started) ||
		!cpEpoch(t, summary["lastUpdateTime"]).Equal(e.h.now) || summary["stopTrigger"] != nil ||
		fmt.Sprint(summary["sourceRevisions"]) != "[map[actionName:Fetch revisionId:v1]]" || summary["trigger"].(map[string]any)["triggerType"] != "StartPipelineExecution" {
		t.Fatalf("summary %v", summary)
	}
}

func answeredNamespace(action any) any {
	return action.(map[string]any)["input"].(map[string]any)["namespace"]
}

func TestCodePipelineArtifactKeysShortenLongNames(t *testing.T) {
	e := newCPEnv(t)
	name := "a-pipeline-name-of-more-than-twenty-characters"
	e.create(cpDeclaration(name, func(p map[string]any) {
		p["stages"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)["outputArtifacts"] = []any{map[string]any{"name": "an_artifact_name_longer_than_twenty"}}
		p["stages"].([]any)[2].(map[string]any)["actions"].([]any)[0].(map[string]any)["inputArtifacts"] = []any{map[string]any{"name": "an_artifact_name_longer_than_twenty"}}
	}))
	e.start(name)
	var key string
	if err := e.h.db.QueryRow("SELECT key FROM cptest_objects WHERE bucket='artifacts'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "a-pipeline-name-of-m/an_artifac/") || len(key) != 20+1+10+1+32 {
		t.Fatalf("artifact key %q", key)
	}
}
