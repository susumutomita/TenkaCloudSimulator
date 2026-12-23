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
	"testing"
	"time"
)

func agcTagPath(arn string) string { return "/tags/" + strings.ReplaceAll(arn, "/", "%2F") }

func TestAgentCoreTagsRegionsRestartAndPages(t *testing.T) {
	h := newAC(t)
	in := agcRuntimeInput("tagged")
	in["tags"] = map[string]any{"team": "a"}
	created := h.call("PUT", "/runtimes/", in)
	id := str(created.body["agentRuntimeId"])
	arn := str(created.body["agentRuntimeArn"])
	h.settle()
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod", "tags": map[string]any{"stage": "prod"}}), 202, "")
	expect(t, h.call("POST", agcTagPath(arn), map[string]any{"tags": map[string]any{"b": "2"}}), 204, "")
	expect(t, h.call("DELETE", agcTagPath(arn)+"?tagKeys=team", nil), 204, "")
	if tags := h.call("GET", agcTagPath(arn), nil).body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("runtime tags %v", tags)
	}
	endpoint := arn + "/runtime-endpoint/prod"
	if tags := h.call("GET", agcTagPath(endpoint), nil).body["tags"].(map[string]any); tags["stage"] != "prod" {
		t.Fatalf("endpoint tags %v", tags)
	}
	expect(t, h.call("POST", agcTagPath(endpoint), map[string]any{"tags": map[string]any{"bad#": "x"}}), 400, "ValidationException")
	many := map[string]any{}
	for i := 0; i < 50; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.call("POST", agcTagPath(endpoint), map[string]any{"tags": many}), 400, "ValidationException")
	for _, foreign := range []string{strings.Replace(arn, "us-east-1", "ap-northeast-1", 1), strings.Replace(arn, "000000000000", "111111111111", 1),
		strings.Replace(arn, id, "missing-0123456789", 1), arn + "/runtime-endpoint/none"} {
		expect(t, h.call("GET", agcTagPath(foreign), nil), 404, "ResourceNotFoundException")
		expect(t, h.call("POST", agcTagPath(foreign), map[string]any{"tags": map[string]any{"c": "3"}}), 404, "ResourceNotFoundException")
	}
	// Workload identities keep the catalog's tagging.
	identity := "arn:aws:bedrock-agentcore:us-east-1:000000000000:workload-identity-directory/default/workload-identity/" + id
	expect(t, h.call("POST", agcTagPath(identity), map[string]any{"tags": map[string]any{"owner": "agent"}}), 204, "")
	if tags := h.call("GET", agcTagPath(identity), nil).body["tags"].(map[string]any); tags["owner"] != "agent" {
		t.Fatalf("identity tags %v", tags)
	}
	// Another Region sees nothing.
	expect(t, h.in("ap-northeast-1", "GET", agcPath(id), nil), 404, "ResourceNotFoundException")
	if items := h.in("ap-northeast-1", "POST", "/runtimes/", nil).body["agentRuntimes"].([]any); len(items) != 0 {
		t.Fatalf("Tokyo lists %v", items)
	}
	// Pages of runtimes, versions and endpoints.
	for i := 0; i < 4; i++ {
		h.runtime(fmt.Sprintf("paged_%d", i))
	}
	first := h.call("POST", "/runtimes/?maxResults=2", nil)
	second := h.call("POST", "/runtimes/?maxResults=2&nextToken="+str(first.body["nextToken"]), nil)
	third := h.call("POST", "/runtimes/?maxResults=2&nextToken="+str(second.body["nextToken"]), nil)
	names := func(r reply) string {
		var out []string
		for _, item := range r.body["agentRuntimes"].([]any) {
			out = append(out, str(item.(map[string]any)["agentRuntimeName"]))
		}
		return strings.Join(out, ",")
	}
	if names(first) != "tagged,paged_0" || names(second) != "paged_1,paged_2" || names(third) != "paged_3" || third.body["nextToken"] != nil {
		t.Fatalf("pages %s / %s / %s", names(first), names(second), names(third))
	}
	if all := h.call("POST", "/runtimes/", nil); names(all) != "tagged,paged_0,paged_1,paged_2,paged_3" {
		t.Fatalf("default page %s", names(all))
	}
	for v := 2; v <= 3; v++ {
		expect(t, h.call("PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName")), 202, "")
		h.settle()
	}
	vp := h.call("POST", agcPath(id, "versions/")+"?maxResults=2", nil)
	vp2 := h.call("POST", agcPath(id, "versions/")+"?maxResults=2&nextToken="+str(vp.body["nextToken"]), nil)
	vers := func(r reply) string {
		var out []string
		for _, item := range r.body["agentRuntimes"].([]any) {
			out = append(out, str(item.(map[string]any)["agentRuntimeVersion"]))
		}
		return strings.Join(out, ",")
	}
	if vers(vp) != "3,2" || vers(vp2) != "1" {
		t.Fatalf("version pages %s / %s", vers(vp), vers(vp2))
	}
	ep := h.call("POST", agcPath(id, "runtime-endpoints/")+"?maxResults=1", nil)
	ep2 := h.call("POST", agcPath(id, "runtime-endpoints/")+"?maxResults=1&nextToken="+str(ep.body["nextToken"]), nil)
	if ep.body["runtimeEndpoints"].([]any)[0].(map[string]any)["name"] != "DEFAULT" || ep2.body["runtimeEndpoints"].([]any)[0].(map[string]any)["name"] != "prod" {
		t.Fatalf("endpoint pages %v / %v", ep.body, ep2.body)
	}
	// A new engine on the same database serves the same state.
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: h.engine.cfg.Now}, []*Service{bedrockAgentCore})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.call("GET", agcPath(id), nil).body; got["agentRuntimeVersion"] != "3" || got["status"] != "READY" {
		t.Fatalf("after restart %v", got)
	}
}

func TestAgentCoreUnboundOperationsAnswer501(t *testing.T) {
	h := newAC(t)
	for _, c := range [][2]string{{"POST", "/gateways/"}, {"POST", "/memories/create"}, {"PUT", "/browsers"}} {
		r := h.call(c[0], c[1], map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", c[0], c[1], r.status, r.raw)
		}
	}
}

func TestAgentCoreDamagedVersionIsAnErrorNotAnAnswer(t *testing.T) {
	h := newAC(t)
	id := h.readyRuntime("damaged")
	inject(t, h.db, "UPDATE aws_agentcore_versions SET config='not json'")
	before := h.state()
	expect(t, h.call("GET", agcPath(id), nil), 500, "")
	expect(t, h.call("POST", "/runtimes/", nil), 500, "")
	expect(t, h.call("PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName")), 500, "")
	if h.state() != before {
		t.Fatal("reading a damaged row changed it")
	}
}

// agcFaultSetup serves AgentCore from db with one READY runtime and a prod
// endpoint, and returns one request that fails unless it is accepted.
func agcFaultSetup(method, path string, input map[string]any) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		clock := time.Date(2026, 12, 13, 4, 30, 0, 321_000_000, time.UTC)
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Now:       func() time.Time { return clock },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{bedrockAgentCore})
		if err != nil {
			t.Fatal(err)
		}
		send := func(ctx context.Context, method, path string, input map[string]any) (int, map[string]any) {
			var body []byte
			if input != nil {
				body, _ = json.Marshal(input)
			}
			req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
			sign(req, "bedrock-agentcore", "us-east-1")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			var out map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &out)
			return w.Code, out
		}
		status, out := send(context.Background(), "PUT", "/runtimes/", agcRuntimeInput("faulty"))
		if status != 202 {
			t.Fatalf("setup create %d %v", status, out)
		}
		id := out["agentRuntimeId"].(string)
		clock = clock.Add(3 * time.Second)
		if status, out := send(context.Background(), "PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}); status != 202 {
			t.Fatalf("setup endpoint %d %v", status, out)
		}
		clock = clock.Add(3 * time.Second)
		return func(ctx context.Context) error {
			p := strings.ReplaceAll(path, "{id}", id)
			if status, out := send(ctx, method, p, input); status >= 300 {
				return errors.New(fmt.Sprint(status, out))
			}
			return nil
		}
	}
}

func TestAgentCoreWritesAreAtomicUnderStorageFaults(t *testing.T) {
	tokened := agcRuntimeInput("second")
	tokened["clientToken"] = strings.Repeat("f", 40)
	update := agcRuntimeInputWithout("agentRuntimeName")
	update["clientToken"] = strings.Repeat("g", 40)
	for name, setup := range map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"create":          agcFaultSetup("PUT", "/runtimes/", tokened),
		"update":          agcFaultSetup("PUT", "/runtimes/{id}/", update),
		"delete":          agcFaultSetup("DELETE", "/runtimes/{id}/", nil),
		"create endpoint": agcFaultSetup("PUT", "/runtimes/{id}/runtime-endpoints/", map[string]any{"name": "beta", "tags": map[string]any{"a": "b"}}),
		"update endpoint": agcFaultSetup("PUT", "/runtimes/{id}/runtime-endpoints/prod/", map[string]any{"description": "d"}),
		"delete endpoint": agcFaultSetup("DELETE", "/runtimes/{id}/runtime-endpoints/prod/", nil),
		"tag":             agcFaultSetup("POST", "/tags/arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime%2F{id}", map[string]any{"tags": map[string]any{"a": "b"}}),
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestAgentCoreReadsReportStorageFaults(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"get":          agcFaultSetup("GET", "/runtimes/{id}/", nil),
		"list":         agcFaultSetup("POST", "/runtimes/?maxResults=1", nil),
		"versions":     agcFaultSetup("POST", "/runtimes/{id}/versions/", nil),
		"endpoints":    agcFaultSetup("POST", "/runtimes/{id}/runtime-endpoints/?maxResults=1", nil),
		"get endpoint": agcFaultSetup("GET", "/runtimes/{id}/runtime-endpoints/prod/", nil),
		"list tags":    agcFaultSetup("GET", "/tags/arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime%2F{id}%2Fruntime-endpoint%2Fprod", nil),
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, setup)
		})
	}
}

func TestAgentCoreMembersAreStoredOrRefused(t *testing.T) {
	h := newAC(t)
	in := agcRuntimeInput("configured")
	in["lifecycleConfiguration"] = map[string]any{"idleRuntimeSessionTimeout": 300}
	in["authorizerConfiguration"] = map[string]any{"customJWTAuthorizer": map[string]any{"discoveryUrl": "https://idp.example/.well-known/openid-configuration", "allowedAudience": []any{"agents"}}}
	in["protocolConfiguration"] = map[string]any{"serverProtocol": "MCP"}
	in["environmentVariables"] = map[string]any{"MODE": "local"}
	in["requestHeaderConfiguration"] = map[string]any{"requestHeaderAllowlist": []any{"Authorization"}}
	id := str(h.call("PUT", "/runtimes/", in).body["agentRuntimeId"])
	got := h.call("GET", agcPath(id), nil).body
	life := got["lifecycleConfiguration"].(map[string]any)
	if life["idleRuntimeSessionTimeout"] != json.Number("300") || life["maxLifetime"] != json.Number("28800") ||
		got["protocolConfiguration"].(map[string]any)["serverProtocol"] != "MCP" || got["environmentVariables"].(map[string]any)["MODE"] != "local" ||
		got["authorizerConfiguration"] == nil || got["requestHeaderConfiguration"] == nil {
		t.Fatalf("stored configuration %v", got)
	}
	h.settle()
	before := h.state()
	bad := agcRuntimeInput("listed")
	bad["authorizerConfiguration"] = map[string]any{"customJWTAuthorizer": map[string]any{"discoveryUrl": "https://idp.example/.well-known/openid-configuration", "allowedAudience": []any{"a\x00"}}}
	expect(t, h.call("PUT", "/runtimes/", bad), 400, "ValidationException")
	vpc := agcRuntimeInputWithout("agentRuntimeName")
	vpc["networkConfiguration"] = map[string]any{"networkMode": "VPC"}
	expect(t, h.call("PUT", agcPath(id), vpc), 400, "ValidationException")
	expect(t, h.call("POST", agcPath(id, "runtime-endpoints/")+"?nextToken=x", nil), 400, "ValidationException")
	if h.state() != before {
		t.Fatal("a refused request changed state")
	}
	// A denied create stores nothing, for each action it checks.
	tagged := agcRuntimeInput("denied")
	tagged["tags"] = map[string]any{"a": "b"}
	for _, deny := range []string{"bedrock-agentcore:CreateAgentRuntime", "bedrock-agentcore:CreateAgentRuntimeEndpoint", "iam:PassRole", "iam:PassRole " + agcRole, "bedrock-agentcore:TagResource"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.call("PUT", "/runtimes/", tagged), 403, "AccessDeniedException")
		if h.state() != before {
			t.Fatalf("denied create (%s) changed state", deny)
		}
	}
	h.policy.deny = map[string]bool{}
	// Endpoint tags change through TagResource.
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 202, "")
	endpoint := "arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/" + id + "/runtime-endpoint/prod"
	expect(t, h.call("POST", agcTagPath(endpoint), map[string]any{"tags": map[string]any{"x": "y"}}), 204, "")
	if tags := h.call("GET", agcTagPath(endpoint), nil).body["tags"].(map[string]any); tags["x"] != "y" {
		t.Fatalf("endpoint tags %v", tags)
	}
	// Damaged stored tags and remembered answers are errors, not answers.
	inject(t, h.db, "UPDATE aws_agentcore_endpoints SET tags='not json' WHERE name='prod'")
	expect(t, h.call("GET", agcTagPath(endpoint), nil), 500, "")
	token := agcRuntimeInput("remembered")
	token["clientToken"] = strings.Repeat("r", 40)
	expect(t, h.call("PUT", "/runtimes/", token), 202, "")
	inject(t, h.db, "UPDATE aws_agentcore_tokens SET response='not json'")
	expect(t, h.call("PUT", "/runtimes/", token), 500, "")
}

func TestAgentCoreListsDefaultToTenItems(t *testing.T) {
	h := newAC(t)
	id := h.readyRuntime("r_00")
	for i := 1; i < 12; i++ {
		h.runtime(fmt.Sprintf("r_%02d", i))
	}
	first := h.call("POST", "/runtimes/", nil)
	rest := h.call("POST", "/runtimes/?nextToken="+str(first.body["nextToken"]), nil)
	if len(first.body["agentRuntimes"].([]any)) != 10 || len(rest.body["agentRuntimes"].([]any)) != 2 || rest.body["nextToken"] != nil {
		t.Fatalf("default pages %d then %d", len(first.body["agentRuntimes"].([]any)), len(rest.body["agentRuntimes"].([]any)))
	}
	for v := 2; v <= 11; v++ {
		expect(t, h.call("PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName")), 202, "")
		h.settle()
	}
	versions := h.call("POST", agcPath(id, "versions/"), nil)
	if len(versions.body["agentRuntimes"].([]any)) != 10 || versions.body["nextToken"] == nil {
		t.Fatalf("version page %v", versions.body["nextToken"])
	}
}
