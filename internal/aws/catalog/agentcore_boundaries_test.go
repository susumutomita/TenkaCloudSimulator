package catalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h agcHarness) state() string {
	h.t.Helper()
	var out []string
	for _, q := range []string{
		"SELECT ifnull(group_concat(region||id||name||seq||latest||created_ms||identity_arn||tags,'|'),'') FROM (SELECT * FROM aws_agentcore_runtimes ORDER BY region,id)",
		"SELECT ifnull(group_concat(region||runtime||version||config||pending||changed_ms,'|'),'') FROM (SELECT * FROM aws_agentcore_versions ORDER BY region,runtime,version)",
		"SELECT ifnull(group_concat(region||runtime||name||id||ifnull(description,'')||target||ifnull(live,'')||pending||changed_ms||tags,'|'),'') FROM (SELECT * FROM aws_agentcore_endpoints ORDER BY region,runtime,name)",
		"SELECT ifnull(group_concat(arn||document||tags||generation,'|'),'') FROM (SELECT * FROM aws_catalog_resources ORDER BY seq)",
	} {
		var s string
		if err := h.db.QueryRow(q).Scan(&s); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, "#")
}

func TestAgentCoreRefusalsChangeNothing(t *testing.T) {
	h := newAC(t)
	id := h.readyRuntime("kept")
	before := h.state()
	with := func(change func(map[string]any)) map[string]any {
		in := agcRuntimeInput("refused")
		change(in)
		return in
	}
	code := map[string]any{"code": map[string]any{"s3": map[string]any{"bucket": "agent-code", "prefix": "agent.zip"}}, "runtime": "PYTHON_3_12", "entryPoint": []any{"main.py"}}
	for name, input := range map[string]map[string]any{
		"both artifacts":     with(func(in map[string]any) { in["agentRuntimeArtifact"].(map[string]any)["codeConfiguration"] = code }),
		"no artifact":        with(func(in map[string]any) { in["agentRuntimeArtifact"] = map[string]any{} }),
		"vpc without config": with(func(in map[string]any) { in["networkConfiguration"] = map[string]any{"networkMode": "VPC"} }),
		"public with config": with(func(in map[string]any) {
			in["networkConfiguration"] = map[string]any{"networkMode": "PUBLIC", "networkModeConfig": map[string]any{"securityGroups": []any{"sg-0123456789abcdef0"}, "subnets": []any{"subnet-0123456789abcdef0"}}}
		}),
		"nul description": with(func(in map[string]any) { in["description"] = "a\x00b" }),
		"nul environment": with(func(in map[string]any) { in["environmentVariables"] = map[string]any{"K": "a\x00b"} }),
		"nul env key":     with(func(in map[string]any) { in["environmentVariables"] = map[string]any{"K\x00": "v"} }),
		"bad tag key":     with(func(in map[string]any) { in["tags"] = map[string]any{"k#": "v"} }),
		"empty tag key":   with(func(in map[string]any) { in["tags"] = map[string]any{"": "v"} }),
		"long tag key":    with(func(in map[string]any) { in["tags"] = map[string]any{strings.Repeat("k", 129): "v"} }),
		"nul tag value":   with(func(in map[string]any) { in["tags"] = map[string]any{"k": "a\x00"} }),
		"bad name":        with(func(in map[string]any) { in["agentRuntimeName"] = "has-dash" }),
		"existing name":   with(func(in map[string]any) { in["agentRuntimeName"] = "kept" }),
	} {
		r := h.call("PUT", "/runtimes/", input)
		if r.status != 400 && !(name == "existing name" && r.status == 409) {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if h.state() != before {
			t.Fatalf("%s: a refused create changed state", name)
		}
	}
	// A tag key may hold spaces and the model's punctuation.
	ok := with(func(in map[string]any) {
		in["agentRuntimeName"] = "tagged"
		in["tags"] = map[string]any{"team name:a/b=c+d@e-f.g_h": "v"}
	})
	expect(t, h.call("PUT", "/runtimes/", ok), 202, "")
	before = h.state()
	update := agcRuntimeInput("x")
	delete(update, "agentRuntimeName")
	update["agentRuntimeArtifact"] = map[string]any{}
	expect(t, h.call("PUT", agcPath(id), update), 400, "ValidationException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "DEFAULT"}), 400, "ValidationException")
	expect(t, h.call("DELETE", agcPath(id, "runtime-endpoints/DEFAULT/"), nil), 400, "ValidationException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "pinned", "description": "a\x00"}), 400, "ValidationException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "pinned", "agentRuntimeVersion": "7"}), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", agcPath(id)+"?version=7", nil), 404, "ResourceNotFoundException")
	missing := "missing-0123456789"
	expect(t, h.call("GET", agcPath(missing), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("PUT", agcPath(missing), agcRuntimeInputWithout("agentRuntimeName")), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", agcPath(missing), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("PUT", agcPath(missing, "runtime-endpoints/"), map[string]any{"name": "e"}), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", agcPath(id, "runtime-endpoints/none/"), nil), 404, "ResourceNotFoundException")
	// ListAgentRuntimeEndpoints models no ResourceNotFoundException.
	expect(t, h.call("POST", agcPath(missing, "runtime-endpoints/"), nil), 400, "ValidationException")
	expect(t, h.call("POST", agcPath(missing, "versions/"), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/runtimes/?nextToken=abc", nil), 400, "ValidationException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/none/"), map[string]any{}), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", agcPath(id, "runtime-endpoints/none/"), nil), 404, "ResourceNotFoundException")
	if h.state() != before {
		t.Fatal("a refused request changed state")
	}
	// The DEFAULT endpoint follows the latest version and cannot be pinned elsewhere.
	two := agcRuntimeInputWithout("agentRuntimeName")
	expect(t, h.call("PUT", agcPath(id), two), 202, "")
	h.settle()
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/DEFAULT/"), map[string]any{"agentRuntimeVersion": "1"}), 400, "ValidationException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/DEFAULT/"), map[string]any{"agentRuntimeVersion": "2", "description": "main"}), 202, "")
	// A second endpoint with an existing name conflicts.
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 202, "")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 409, "ConflictException")
	// An endpoint that is still changing refuses another change or deletion, and an updating runtime refuses deletion.
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/prod/"), map[string]any{"agentRuntimeVersion": "1"}), 409, "ConflictException")
	expect(t, h.call("DELETE", agcPath(id, "runtime-endpoints/prod/"), nil), 409, "ConflictException")
	h.settle()
	update2 := agcRuntimeInputWithout("agentRuntimeName")
	expect(t, h.call("PUT", agcPath(id), update2), 202, "")
	expect(t, h.call("DELETE", agcPath(id), nil), 409, "ConflictException")
}

func agcRuntimeInputWithout(member string) map[string]any {
	in := agcRuntimeInput("unused")
	delete(in, member)
	return in
}

func TestAgentCoreQuotasCountInsideTheWrite(t *testing.T) {
	h := newAC(t)
	defer func(r int, v int64, e int) { agcMaxRuntimes, agcMaxVersions, agcMaxEndpoints = r, v, e }(agcMaxRuntimes, agcMaxVersions, agcMaxEndpoints)
	agcMaxRuntimes, agcMaxVersions, agcMaxEndpoints = 2, 2, 2
	id := h.readyRuntime("first")
	// The account quota counts every Region.
	expect(t, h.in("ap-northeast-1", "PUT", "/runtimes/", agcRuntimeInput("tokyo")), 202, "")
	before := h.state()
	expect(t, h.call("PUT", "/runtimes/", agcRuntimeInput("third")), 402, "ServiceQuotaExceededException")
	expect(t, h.call("PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName")), 202, "")
	h.settle()
	before = h.state()
	expect(t, h.call("PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName")), 402, "ServiceQuotaExceededException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "one"}), 202, "")
	before = h.state()
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "two"}), 402, "ServiceQuotaExceededException")
	if h.state() != before {
		t.Fatal("a refused request over a quota changed state")
	}
	// Concurrent creates never pass the quota and never answer 500.
	agcMaxRuntimes = 20
	var wg sync.WaitGroup
	statuses := make([]int, 30)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.call("PUT", "/runtimes/", agcRuntimeInput(fmt.Sprintf("parallel_%d", i))).status
		}(i)
	}
	wg.Wait()
	accepted := 0
	for _, s := range statuses {
		switch s {
		case 202:
			accepted++
		case 402:
		default:
			t.Fatalf("concurrent create answered %d", s)
		}
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_agentcore_runtimes").Scan(&n); err != nil || n != 20 || accepted != 18 {
		t.Fatalf("%d accepted, %d stored", accepted, n)
	}
}

func TestAgentCoreClientTokensReplayForOneLifetime(t *testing.T) {
	h := newAC(t)
	token := strings.Repeat("t", 40)
	in := agcRuntimeInput("tokened")
	in["clientToken"] = token
	first := h.call("PUT", "/runtimes/", in)
	expect(t, first, 202, "")
	before := h.state()
	h.now = h.now.Add(30 * time.Minute)
	again := h.call("PUT", "/runtimes/", in)
	if again.status != 202 || again.body["agentRuntimeId"] != first.body["agentRuntimeId"] || again.body["createdAt"] != first.body["createdAt"] || h.state() != before {
		t.Fatalf("replay %v", again.body)
	}
	other := agcRuntimeInput("different")
	other["clientToken"] = token
	expect(t, h.call("PUT", "/runtimes/", other), 409, "ConflictException")
	// After the lifetime the token is gone: the same request creates a new runtime, but the name is taken.
	h.now = h.now.Add(31 * time.Minute)
	expect(t, h.call("PUT", "/runtimes/", in), 409, "ConflictException")
	other["clientToken"] = strings.Repeat("u", 40)
	expect(t, h.call("PUT", "/runtimes/", other), 202, "")
	// The next accepted write purged the expired token with the same lifetime.
	var tokens int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_agentcore_tokens WHERE token=?", token).Scan(&tokens); err != nil || tokens != 0 {
		t.Fatalf("expired token rows %d %v", tokens, err)
	}
	// Update, delete and the endpoint writes replay too.
	id := str(first.body["agentRuntimeId"])
	upd := agcRuntimeInputWithout("agentRuntimeName")
	upd["clientToken"] = strings.Repeat("v", 40)
	one := h.call("PUT", agcPath(id), upd)
	h.settle()
	two := h.call("PUT", agcPath(id), upd)
	if one.status != 202 || two.body["agentRuntimeVersion"] != "2" || one.body["agentRuntimeVersion"] != "2" {
		t.Fatalf("update replay %v %v", one.body, two.body)
	}
	ep := map[string]any{"name": "prod", "clientToken": strings.Repeat("w", 40)}
	a, b := h.call("PUT", agcPath(id, "runtime-endpoints/"), ep), h.call("PUT", agcPath(id, "runtime-endpoints/"), ep)
	if a.status != 202 || b.status != 202 || a.body["createdAt"] != b.body["createdAt"] {
		t.Fatalf("endpoint replay %v %v", a.body, b.body)
	}
	h.settle()
	del := h.call("DELETE", agcPath(id)+"?clientToken="+strings.Repeat("x", 40), nil)
	delAgain := h.call("DELETE", agcPath(id)+"?clientToken="+strings.Repeat("x", 40), nil)
	if del.status != 202 || delAgain.status != 202 || delAgain.body["status"] != "DELETING" {
		t.Fatalf("delete replay %d %d %s", del.status, delAgain.status, delAgain.raw)
	}
}

func TestAgentCoreAuthorizationAndDependentActions(t *testing.T) {
	h := newAC(t)
	id := h.readyRuntime("guarded")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 202, "")
	h.settle()
	runtimeARN := "arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/" + id
	prodARN := runtimeARN + "/runtime-endpoint/prod"
	defaultARN := runtimeARN + "/runtime-endpoint/DEFAULT"
	identity := "arn:aws:bedrock-agentcore:us-east-1:000000000000:workload-identity-directory/default/workload-identity/" + id
	checks := func(method, path string, input any) ([]string, reply) {
		h.policy.calls = nil
		r := h.call(method, path, input)
		var out []string
		for _, c := range h.policy.calls {
			out = append(out, strings.TrimPrefix(c, "simulator-admin "))
		}
		return out, r
	}
	tagged := agcRuntimeInput("tagged")
	tagged["tags"] = map[string]any{"team": "a"}
	got, r := checks("PUT", "/runtimes/", tagged)
	newID := str(r.body["agentRuntimeId"])
	newARN := "arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/" + newID
	want := []string{"bedrock-agentcore:CreateAgentRuntime " + newARN, "bedrock-agentcore:CreateAgentRuntimeEndpoint " + newARN + "/runtime-endpoint/DEFAULT", "iam:PassRole " + agcRole, "bedrock-agentcore:TagResource " + newARN}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("create checks %v", got)
	}
	if got, _ := checks("PUT", "/runtimes/", agcRuntimeInput("plain")); len(got) != 3 {
		t.Fatalf("create without tags checks %v", got)
	}
	cases := []struct {
		method, path string
		input        any
		want         []string
	}{
		{"GET", agcPath(id), nil, []string{"bedrock-agentcore:GetAgentRuntime " + runtimeARN}},
		{"PUT", agcPath(id), agcRuntimeInputWithout("agentRuntimeName"), []string{"iam:PassRole " + agcRole, "bedrock-agentcore:UpdateAgentRuntime " + runtimeARN}},
		{"POST", "/runtimes/", nil, []string{"bedrock-agentcore:ListAgentRuntimes *"}},
		{"POST", agcPath(id, "versions/"), nil, []string{"bedrock-agentcore:ListAgentRuntimeVersions *"}},
		{"POST", agcPath(id, "runtime-endpoints/"), nil, []string{"bedrock-agentcore:ListAgentRuntimeEndpoints *"}},
		{"GET", agcPath(id, "runtime-endpoints/prod/"), nil, []string{"bedrock-agentcore:GetAgentRuntimeEndpoint " + runtimeARN, "bedrock-agentcore:GetAgentRuntimeEndpoint " + prodARN}},
		{"PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "beta", "tags": map[string]any{"a": "b"}}, []string{"bedrock-agentcore:CreateAgentRuntimeEndpoint " + runtimeARN, "bedrock-agentcore:TagResource " + runtimeARN + "/runtime-endpoint/beta"}},
		{"PUT", agcPath(id, "runtime-endpoints/prod/"), map[string]any{"description": "d"}, []string{"bedrock-agentcore:UpdateAgentRuntimeEndpoint " + runtimeARN, "bedrock-agentcore:UpdateAgentRuntimeEndpoint " + prodARN}},
		{"DELETE", agcPath(id, "runtime-endpoints/prod/"), nil, []string{"bedrock-agentcore:DeleteAgentRuntimeEndpoint " + runtimeARN, "bedrock-agentcore:DeleteAgentRuntimeEndpoint " + prodARN}},
		{"GET", "/tags/" + strings.ReplaceAll(runtimeARN, "/", "%2F"), nil, []string{"bedrock-agentcore:ListTagsForResource " + runtimeARN}},
	}
	for _, c := range cases {
		// Every action alone, denied explicitly or by a resource-scoped deny, refuses and changes nothing.
		for _, w := range c.want {
			action, resource, _ := strings.Cut(w, " ")
			for _, deny := range []string{action, action + " " + resource} {
				h.policy.deny = map[string]bool{deny: true}
				before := h.state()
				expect(t, h.call(c.method, c.path, c.input), 403, "AccessDeniedException")
				if h.state() != before {
					t.Fatalf("denied %s %s changed state", c.method, c.path)
				}
			}
		}
		h.policy.deny = map[string]bool{}
		h.settle()
		if got, r := checks(c.method, c.path, c.input); strings.Join(got, "|") != strings.Join(c.want, "|") || r.status >= 300 {
			t.Fatalf("%s %s checks %v (%d %s)", c.method, c.path, got, r.status, r.raw)
		}
		h.settle()
	}
	// DeleteAgentRuntime checks the runtime, then each endpoint and the workload identity.
	wantDelete := []string{"bedrock-agentcore:DeleteAgentRuntime " + runtimeARN, "bedrock-agentcore:DeleteAgentRuntimeEndpoint " + runtimeARN + "/runtime-endpoint/DEFAULT",
		"bedrock-agentcore:DeleteAgentRuntimeEndpoint " + runtimeARN + "/runtime-endpoint/beta", "bedrock-agentcore:DeleteWorkloadIdentity " + identity}
	for _, deny := range wantDelete {
		h.policy.deny = map[string]bool{deny: true}
		before := h.state()
		expect(t, h.call("DELETE", agcPath(id), nil), 403, "AccessDeniedException")
		if h.state() != before {
			t.Fatalf("denied delete (%s) changed state", deny)
		}
	}
	_ = defaultARN
	h.policy.deny = map[string]bool{}
	// A denial answers alike for a runtime that does not exist.
	h.policy.deny = map[string]bool{"bedrock-agentcore:DeleteAgentRuntime": true, "bedrock-agentcore:GetAgentRuntime": true}
	expect(t, h.call("DELETE", agcPath("missing-0123456789"), nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", agcPath("missing-0123456789"), nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	if got, r := checks("DELETE", agcPath(id), nil); strings.Join(got, "|") != strings.Join(wantDelete, "|") || r.status != 202 {
		t.Fatalf("delete checks %v %s", got, r.raw)
	}
	// An endpoint added between the dependent checks and the write makes the delete conflict.
	other := h.readyRuntime("racing")
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "bedrock-agentcore:DeleteWorkloadIdentity" {
			if _, err := h.db.Exec("INSERT INTO aws_agentcore_endpoints(region,runtime,name,id,seq,target,pending,changed_ms,created_ms,tags) VALUES('us-east-1',?,'late','late-0123456789',999,1,'CREATING',0,0,'{}')", other); err != nil {
				t.Error(err)
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, h.call("DELETE", agcPath(other), nil), 409, "ConflictException")
	expect(t, h.call("GET", agcPath(other), nil), 200, "")
}
