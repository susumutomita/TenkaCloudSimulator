package catalog

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type agcHarness struct{ *harness }

func newAC(t *testing.T) agcHarness {
	h := agcHarness{newHarness(t, bedrockAgentCore)}
	// Non-zero milliseconds, so a revert to second precision is noticed.
	h.now = time.Date(2026, 12, 13, 4, 30, 0, 321_000_000, time.UTC)
	return h
}

func (h agcHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "bedrock-agentcore", region)
	return h.do(req)
}

func (h agcHarness) call(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input)
}

func (h agcHarness) settle() { h.harness.now = h.harness.now.Add(agcSettle + 9*time.Millisecond) }

const agcRole = "arn:aws:iam::000000000000:role/agentcore-runtime"

func agcRuntimeInput(name string) map[string]any {
	return map[string]any{
		"agentRuntimeName":     name,
		"agentRuntimeArtifact": map[string]any{"containerConfiguration": map[string]any{"containerUri": "000000000000.dkr.ecr.us-east-1.amazonaws.com/agents/support:v1"}},
		"roleArn":              agcRole,
		"networkConfiguration": map[string]any{"networkMode": "PUBLIC"},
	}
}

func (h agcHarness) runtime(name string) string {
	h.t.Helper()
	r := h.call("PUT", "/runtimes/", agcRuntimeInput(name))
	expect(h.t, r, 202, "")
	return str(r.body["agentRuntimeId"])
}

func (h agcHarness) readyRuntime(name string) string {
	id := h.runtime(name)
	h.settle()
	return id
}

func agcPath(id string, rest ...string) string {
	return "/runtimes/" + url.PathEscape(id) + "/" + strings.Join(rest, "")
}

func TestAgentCoreRuntimeVersionsAndEndpoints(t *testing.T) {
	h := newAC(t)
	created := h.call("PUT", "/runtimes/", agcRuntimeInput("support_agent"))
	expect(t, created, 202, "")
	id := str(created.body["agentRuntimeId"])
	if !strings.HasPrefix(id, "support_agent-") || len(id) != len("support_agent-")+10 || created.body["status"] != "CREATING" || created.body["agentRuntimeVersion"] != "1" ||
		created.body["agentRuntimeArn"] != "arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/"+id {
		t.Fatalf("created %v", created.body)
	}
	identity := created.body["workloadIdentityDetails"].(map[string]any)["workloadIdentityArn"]
	if identity != "arn:aws:bedrock-agentcore:us-east-1:000000000000:workload-identity-directory/default/workload-identity/"+id {
		t.Fatalf("identity %v", identity)
	}
	if created.body["createdAt"] != "2026-12-13T04:30:00.321Z" {
		t.Fatalf("createdAt %v", created.body["createdAt"])
	}
	// The workload identity is a catalog workload identity.
	expect(t, h.call("POST", "/identities/GetWorkloadIdentity", map[string]any{"name": id}), 200, "")
	got := h.call("GET", agcPath(id), nil)
	expect(t, got, 200, "")
	if got.body["status"] != "CREATING" || got.body["lifecycleConfiguration"].(map[string]any)["idleRuntimeSessionTimeout"] != json.Number("900") ||
		got.body["lifecycleConfiguration"].(map[string]any)["maxLifetime"] != json.Number("28800") {
		t.Fatalf("get %v", got.body)
	}
	// Changes wait for READY.
	update := agcRuntimeInput("ignored")
	delete(update, "agentRuntimeName")
	update["description"] = "second"
	expect(t, h.call("PUT", agcPath(id), update), 409, "ConflictException")
	expect(t, h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod"}), 409, "ConflictException")
	h.settle()
	defaultEndpoint := h.call("GET", agcPath(id, "runtime-endpoints/DEFAULT/"), nil)
	if defaultEndpoint.body["status"] != "READY" || defaultEndpoint.body["liveVersion"] != "1" || defaultEndpoint.body["targetVersion"] != "1" {
		t.Fatalf("DEFAULT %v", defaultEndpoint.body)
	}
	prod := h.call("PUT", agcPath(id, "runtime-endpoints/"), map[string]any{"name": "prod", "description": "production"})
	expect(t, prod, 202, "")
	if prod.body["targetVersion"] != "1" || prod.body["status"] != "CREATING" {
		t.Fatalf("prod %v", prod.body)
	}
	if p := h.call("GET", agcPath(id, "runtime-endpoints/prod/"), nil).body; p["status"] != "CREATING" {
		t.Fatalf("prod before settle %v", p)
	} else if _, live := p["liveVersion"]; live {
		t.Fatalf("a creating endpoint has a live version: %v", p)
	}
	h.settle()
	// An update creates version 2; DEFAULT follows it, prod stays on 1.
	updated := h.call("PUT", agcPath(id), update)
	expect(t, updated, 202, "")
	if updated.body["agentRuntimeVersion"] != "2" || updated.body["status"] != "UPDATING" {
		t.Fatalf("updated %v", updated.body)
	}
	d := h.call("GET", agcPath(id, "runtime-endpoints/DEFAULT/"), nil).body
	if d["status"] != "UPDATING" || d["liveVersion"] != "1" || d["targetVersion"] != "2" {
		t.Fatalf("DEFAULT while updating %v", d)
	}
	h.settle()
	d = h.call("GET", agcPath(id, "runtime-endpoints/DEFAULT/"), nil).body
	p := h.call("GET", agcPath(id, "runtime-endpoints/prod/"), nil).body
	if d["liveVersion"] != "2" || p["liveVersion"] != "1" || p["description"] != "production" {
		t.Fatalf("after update DEFAULT %v prod %v", d, p)
	}
	if v1 := h.call("GET", agcPath(id)+"?version=1", nil).body; v1["agentRuntimeVersion"] != "1" {
		t.Fatalf("version 1 %v", v1)
	} else if _, ok := v1["description"]; ok {
		t.Fatal("version 1 changed with the update")
	}
	if latest := h.call("GET", agcPath(id), nil).body; latest["description"] != "second" || latest["status"] != "READY" {
		t.Fatalf("latest %v", latest)
	}
	// Move prod to version 2.
	moved := h.call("PUT", agcPath(id, "runtime-endpoints/prod/"), map[string]any{"agentRuntimeVersion": "2"})
	expect(t, moved, 202, "")
	if moved.body["targetVersion"] != "2" || moved.body["liveVersion"] != "1" || moved.body["status"] != "UPDATING" {
		t.Fatalf("moved %v", moved.body)
	}
	h.settle()
	versions := h.call("POST", agcPath(id, "versions/"), nil)
	items := versions.body["agentRuntimes"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["agentRuntimeVersion"] != "2" || items[1].(map[string]any)["agentRuntimeVersion"] != "1" {
		t.Fatalf("versions %v", versions.body)
	}
	list := h.call("POST", "/runtimes/", nil).body["agentRuntimes"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["agentRuntimeVersion"] != "2" {
		t.Fatalf("runtimes %v", list)
	}
	endpoints := h.call("POST", agcPath(id, "runtime-endpoints/"), nil).body["runtimeEndpoints"].([]any)
	if len(endpoints) != 2 {
		t.Fatalf("endpoints %v", endpoints)
	}
	expect(t, h.call("DELETE", agcPath(id, "runtime-endpoints/prod/"), nil), 202, "")
	expect(t, h.call("GET", agcPath(id, "runtime-endpoints/prod/"), nil), 404, "ResourceNotFoundException")
	deleted := h.call("DELETE", agcPath(id), nil)
	expect(t, deleted, 202, "")
	if deleted.body["status"] != "DELETING" {
		t.Fatalf("deleted %v", deleted.body)
	}
	expect(t, h.call("GET", agcPath(id), nil), 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/identities/GetWorkloadIdentity", map[string]any{"name": id}), 404, "ResourceNotFoundException")
	for _, table := range []string{"aws_agentcore_runtimes", "aws_agentcore_versions", "aws_agentcore_endpoints"} {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s left %d rows (%v)", table, n, err)
		}
	}
}
