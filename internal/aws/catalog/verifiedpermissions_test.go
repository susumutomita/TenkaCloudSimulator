package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (h *harness) vp(region, op string, input any) reply {
	h.t.Helper()
	b := h.binding("verifiedpermissions")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) vpStore(mode string) string {
	h.t.Helper()
	r := h.vp("us-east-1", "CreatePolicyStore", map[string]any{"validationSettings": map[string]any{"mode": mode}})
	expect(h.t, r, 200, "")
	return str(r.body["policyStoreId"])
}

func vpStatic(statement string) map[string]any {
	return map[string]any{"static": map[string]any{"statement": statement, "description": "d"}}
}

func (h *harness) vpPolicy(store, statement string) string {
	h.t.Helper()
	r := h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": vpStatic(statement)})
	expect(h.t, r, 200, "")
	return str(r.body["policyId"])
}

func vpEntity(typ, id string) map[string]any {
	return map[string]any{"entityType": typ, "entityId": id}
}

func vpAction(id string) map[string]any {
	return map[string]any{"actionType": "Action", "actionId": id}
}

func vpAuth(store string, extra map[string]any) map[string]any {
	in := map[string]any{"policyStoreId": store, "principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p1")}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

func vpIDs(r reply) string {
	var ids []string
	for _, p := range r.body["determiningPolicies"].([]any) {
		ids = append(ids, str(p.(map[string]any)["policyId"]))
	}
	return strings.Join(ids, ",")
}

func vpCount(t *testing.T, h *harness) (n int) {
	t.Helper()
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_vp_policies)+(SELECT count(*) FROM aws_vp_schemas)*1000+(SELECT count(*) FROM aws_vp_tokens)*1000000").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVerifiedPermissionsEvaluatesStoredPoliciesOverHTTP(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	if n := vpCount(t, h); n != 0 {
		t.Fatalf("a store alone holds no child rows: %d", n)
	}
	deny := h.vp("us-east-1", "IsAuthorized", vpAuth(store, nil))
	expect(t, deny, 200, "")
	if deny.body["decision"] != "DENY" || vpIDs(deny) != "" || len(deny.body["errors"].([]any)) != 0 {
		t.Fatalf("default deny: %s", deny.raw)
	}
	permit := h.vpPolicy(store, `permit(principal == User::"alice", action == Action::"view", resource is Photo);`)
	got := h.vp("us-east-1", "IsAuthorized", vpAuth(store, nil))
	if got.body["decision"] != "ALLOW" || vpIDs(got) != permit {
		t.Fatalf("permit: %s", got.raw)
	}
	forbid := h.vpPolicy(store, `forbid(principal, action, resource) when { resource.public == false };`)
	entities := map[string]any{"entityList": []any{map[string]any{"identifier": vpEntity("Photo", "p1"), "attributes": map[string]any{"public": map[string]any{"boolean": false}}}}}
	got = h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{"entities": entities}))
	if got.body["decision"] != "DENY" || vpIDs(got) != forbid {
		t.Fatalf("forbid must override permit: %s", got.raw)
	}
	// An evaluation error is reported, never hidden, and never determines the decision.
	got = h.vp("us-east-1", "IsAuthorized", vpAuth(store, nil))
	errs := got.body["errors"].([]any)
	if got.body["decision"] != "ALLOW" || vpIDs(got) != permit || len(errs) != 1 || !strings.Contains(str(errs[0].(map[string]any)["errorDescription"]), forbid) {
		t.Fatalf("error reporting: %s", got.raw)
	}
	ctx := map[string]any{"contextMap": map[string]any{"n": map[string]any{"long": 5}, "tags": map[string]any{"set": []any{map[string]any{"string": "x"}}}, "who": map[string]any{"entityIdentifier": vpEntity("User", "alice")}, "r": map[string]any{"record": map[string]any{"ok": map[string]any{"boolean": true}}}}}
	allow := h.vpPolicy(store, `permit(principal, action, resource) when { context.n == 5 && context.tags.contains("x") && context.who == principal && context.r.ok };`)
	got = h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{"context": ctx, "entities": entities}))
	if got.body["decision"] != "DENY" || vpIDs(got) != forbid {
		t.Fatalf("forbid still wins: %s", got.raw)
	}
	h.vp("us-east-1", "DeletePolicy", map[string]any{"policyStoreId": store, "policyId": forbid})
	got = h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{"context": ctx}))
	if got.body["decision"] != "ALLOW" || vpIDs(got) != permit+","+allow {
		t.Fatalf("after delete: %s", got.raw)
	}
}

func TestVerifiedPermissionsEntityHierarchyAndBatch(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	group := h.vpPolicy(store, `permit(principal in Group::"staff", action, resource in Album::"a1");`)
	entities := map[string]any{"entityList": []any{
		map[string]any{"identifier": vpEntity("User", "alice"), "parents": []any{vpEntity("Group", "staff")}},
		map[string]any{"identifier": vpEntity("Photo", "p1"), "parents": []any{vpEntity("Album", "a1")}},
		map[string]any{"identifier": vpEntity("Photo", "p2")},
	}}
	one := h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{"entities": entities}))
	if one.body["decision"] != "ALLOW" || vpIDs(one) != group {
		t.Fatal(one.raw)
	}
	batch := map[string]any{"policyStoreId": store, "entities": entities, "requests": []any{
		map[string]any{"principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p1")},
		map[string]any{"principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p2"), "context": map[string]any{"contextMap": map[string]any{"a": map[string]any{"boolean": true}}}},
	}}
	r := h.vp("us-east-1", "BatchIsAuthorized", batch)
	expect(t, r, 200, "")
	results := r.body["results"].([]any)
	first, second := results[0].(map[string]any), results[1].(map[string]any)
	if len(results) != 2 || first["decision"] != "ALLOW" || second["decision"] != "DENY" ||
		first["request"].(map[string]any)["resource"].(map[string]any)["entityId"] != "p1" || second["request"].(map[string]any)["context"] == nil {
		t.Fatal(r.raw)
	}
	// Neither the principal nor the resource is shared: refused, as documented.
	batch["requests"] = []any{
		map[string]any{"principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p1")},
		map[string]any{"principal": vpEntity("User", "bob"), "action": vpAction("view"), "resource": vpEntity("Photo", "p2")},
	}
	expect(t, h.vp("us-east-1", "BatchIsAuthorized", batch), 400, "ValidationException")
	batch["requests"] = []any{map[string]any{"principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p1")}}
	expect(t, h.vp("us-east-1", "BatchIsAuthorized", batch), 200, "")
	var many []any
	for i := 0; i < 31; i++ {
		many = append(many, batch["requests"].([]any)[0])
	}
	batch["requests"] = many
	expect(t, h.vp("us-east-1", "BatchIsAuthorized", batch), 400, "ValidationException")
	batch["requests"] = []any{}
	expect(t, h.vp("us-east-1", "BatchIsAuthorized", batch), 400, "ValidationException")
}

func TestVerifiedPermissionsRefusesInputOutsideTheSubsetWithoutSideEffects(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	for name, statement := range map[string]string{
		"annotation":   `@id("a") permit(principal, action, resource);`,
		"extension":    `permit(principal, action, resource) when { ip("1.2.3.4").isIpv4() };`,
		"slot":         `permit(principal == ?principal, action, resource);`,
		"two policies": `permit(principal, action, resource); forbid(principal, action, resource);`,
		"garbage":      `not a policy`,
	} {
		before := vpCount(t, h)
		r := h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": vpStatic(statement)})
		if r.status != 400 || r.code() != "ValidationException" || vpCount(t, h) != before {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": map[string]any{"templateLinked": map[string]any{"policyTemplateId": "t"}}}), 400, "ValidationException")
	good := h.vpPolicy(store, `permit(principal == User::"alice", action, resource);`)
	// An update must be refused, leaving the stored statement, when it leaves the subset or changes the effect, principal or resource.
	for _, statement := range []string{`@x("y") permit(principal == User::"alice", action, resource);`, `forbid(principal == User::"alice", action, resource);`, `permit(principal == User::"bob", action, resource);`, `permit(principal == User::"alice", action, resource == Photo::"x");`} {
		r := h.vp("us-east-1", "UpdatePolicy", map[string]any{"policyStoreId": store, "policyId": good, "definition": vpStatic(statement)})
		expect(t, r, 400, "ValidationException")
	}
	if g := h.vp("us-east-1", "GetPolicy", map[string]any{"policyStoreId": store, "policyId": good}); g.body["definition"].(map[string]any)["static"].(map[string]any)["statement"] != `permit(principal == User::"alice", action, resource);` {
		t.Fatalf("a refused update changed the policy: %s", g.raw)
	}
	up := h.vp("us-east-1", "UpdatePolicy", map[string]any{"policyStoreId": store, "policyId": good, "definition": vpStatic(`permit(principal == User::"alice", action == Action::"edit", resource) when { true };`)})
	expect(t, up, 200, "")
	if len(up.body["actions"].([]any)) != 1 || up.body["effect"] != "Permit" || up.body["principal"] == nil {
		t.Fatal(up.raw)
	}
	expect(t, h.vp("us-east-1", "UpdatePolicy", map[string]any{"policyStoreId": store, "policyId": "ghost", "definition": vpStatic(`permit(principal, action, resource);`)}), 400, "ResourceNotFoundException")
	for name, input := range map[string]map[string]any{
		"no principal":   {"policyStoreId": store, "action": vpAction("view"), "resource": vpEntity("Photo", "p1")},
		"cedar context":  vpAuth(store, map[string]any{"context": map[string]any{"cedarJson": "{}"}}),
		"cedar entities": vpAuth(store, map[string]any{"entities": map[string]any{"cedarJson": "[]"}}),
		"decimal":        vpAuth(store, map[string]any{"context": map[string]any{"contextMap": map[string]any{"d": map[string]any{"decimal": "1.0"}}}}),
		"action entity":  vpAuth(store, map[string]any{"entities": map[string]any{"entityList": []any{map[string]any{"identifier": vpEntity("Action", "view")}}}}),
		"duplicate":      vpAuth(store, map[string]any{"entities": map[string]any{"entityList": []any{map[string]any{"identifier": vpEntity("A", "1")}, map[string]any{"identifier": vpEntity("A", "1")}}}}),
		"tags":           vpAuth(store, map[string]any{"entities": map[string]any{"entityList": []any{map[string]any{"identifier": vpEntity("A", "1"), "tags": map[string]any{"t": map[string]any{"string": "x"}}}}}}),
		"two members":    vpAuth(store, map[string]any{"context": map[string]any{"contextMap": map[string]any{"d": map[string]any{"string": "x", "long": 1}}}}),
		"too many": vpAuth(store, map[string]any{"entities": map[string]any{"entityList": func() []any {
			l := []any{}
			for i := 0; i <= vpMaxEntities; i++ {
				l = append(l, map[string]any{"identifier": vpEntity("A", fmt.Sprint(i))})
			}
			return l
		}()}}),
		"missing store": vpAuth("ghost", nil),
	} {
		r := h.vp("us-east-1", "IsAuthorized", input)
		if r.status != 400 && r.status != 404 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

func TestVerifiedPermissionsStrictValidationUsesTheStoredSchema(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("STRICT")
	create := func(statement string) reply {
		return h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": vpStatic(statement)})
	}
	expect(t, h.vp("us-east-1", "GetSchema", map[string]any{"policyStoreId": store}), 400, "ResourceNotFoundException")
	expect(t, create(`permit(principal, action, resource);`), 400, "ValidationException")
	schema := `{"App":{"actions":{"read":{},"view":{"memberOf":[{"id":"read"}]}},"entityTypes":{"Group":{},"Photo":{},"User":{"memberOfTypes":["Group"]}}}}`
	put := h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": schema}})
	expect(t, put, 200, "")
	if ns := put.body["namespaces"].([]any); len(ns) != 1 || ns[0] != "App" {
		t.Fatal(put.raw)
	}
	h.now = h.now.Add(time.Hour)
	again := h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": schema}})
	if again.body["createdDate"] != put.body["createdDate"] || again.body["lastUpdatedDate"] == put.body["lastUpdatedDate"] {
		t.Fatalf("created date must survive a replacement: %s %s", put.raw, again.raw)
	}
	got := h.vp("us-east-1", "GetSchema", map[string]any{"policyStoreId": store})
	if got.body["schema"] != schema {
		t.Fatalf("%s", got.raw)
	}
	for name, statement := range map[string]string{
		"unknown principal type": `permit(principal is Stranger, action, resource);`,
		"unknown entity":         `permit(principal == App::Stranger::"x", action, resource);`,
		"unknown action":         `permit(principal, action == App::Action::"nope", resource);`,
		"in condition":           `permit(principal, action, resource) when { principal in App::Nobody::"x" };`,
		"is in condition":        `permit(principal, action, resource) when { principal is Nobody };`,
		"action set":             `permit(principal, action in [App::Action::"view", App::Action::"zz"], resource);`,
		"is in scope":            `permit(principal is App::User in App::Nobody::"g", action, resource);`,
	} {
		if r := create(statement); r.status != 400 {
			t.Errorf("%s accepted: %s", name, r.raw)
		}
	}
	ok := create(`permit(principal is App::User in App::Group::"staff", action in App::Action::"read", resource is App::Photo) when { principal in App::Group::"staff" };`)
	expect(t, ok, 200, "")
	expect(t, create(`permit(principal == App::User::"a", action in [App::Action::"view"], resource == App::Photo::"p");`), 200, "")
	// The action group from the schema is the hierarchy of the request.
	r := h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{
		"principal": vpEntity("App::User", "u"), "resource": vpEntity("App::Photo", "p"), "action": map[string]any{"actionType": "App::Action", "actionId": "view"},
		"entities": map[string]any{"entityList": []any{map[string]any{"identifier": vpEntity("App::User", "u"), "parents": []any{vpEntity("App::Group", "staff")}}}},
	}))
	if r.body["decision"] != "ALLOW" || len(r.body["determiningPolicies"].([]any)) != 1 {
		t.Fatalf("action in a schema group: %s", r.raw)
	}
	// Entities that break the schema are refused.
	for _, entities := range []map[string]any{
		{"entityList": []any{map[string]any{"identifier": vpEntity("App::Stranger", "u")}}},
		{"entityList": []any{map[string]any{"identifier": vpEntity("App::Photo", "p"), "parents": []any{vpEntity("App::Group", "g")}}}},
	} {
		expect(t, h.vp("us-east-1", "IsAuthorized", vpAuth(store, map[string]any{"entities": entities})), 400, "ValidationException")
	}
	// Policies stored before a schema change are not re-validated.
	h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": `{}`}})
	expect(t, create(`permit(principal is App::User, action, resource);`), 400, "ValidationException")
	if l := h.vp("us-east-1", "ListPolicies", map[string]any{"policyStoreId": store}); len(l.body["policies"].([]any)) != 2 {
		t.Fatal(l.raw)
	}
	// STRICT can be switched off with UpdatePolicyStore.
	expect(t, h.vp("us-east-1", "UpdatePolicyStore", map[string]any{"policyStoreId": store, "validationSettings": map[string]any{"mode": "OFF"}}), 200, "")
	expect(t, create(`permit(principal is App::User, action, resource);`), 200, "")
}

func TestVerifiedPermissionsSchemaSubsetIsEnforcedAtPutSchema(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	for name, schema := range map[string]string{
		"empty text":       ``,
		"not an object":    `[]`,
		"null":             `null`,
		"trailing":         `{} {}`,
		"bad namespace":    `{"a b":{}}`,
		"namespace type":   `{"A":1}`,
		"shape":            `{"":{"entityTypes":{"User":{"shape":{"type":"Record","attributes":{}}}}}}`,
		"common types":     `{"":{"commonTypes":{}}}`,
		"applies to":       `{"":{"actions":{"a":{"appliesTo":{}}}}}`,
		"annotations":      `{"":{"annotations":{}}}`,
		"entity types":     `{"":{"entityTypes":[]}}`,
		"actions":          `{"":{"actions":[]}}`,
		"entity name":      `{"":{"entityTypes":{"Bad Name":{}}}}`,
		"reserved name":    `{"":{"entityTypes":{"Action":{}}}}`,
		"entity value":     `{"":{"entityTypes":{"User":1}}}`,
		"member of":        `{"":{"entityTypes":{"User":{"memberOfTypes":"Group"}}}}`,
		"member item":      `{"":{"entityTypes":{"User":{"memberOfTypes":[1]}}}}`,
		"undeclared":       `{"":{"entityTypes":{"User":{"memberOfTypes":["Group"]}}}}`,
		"empty action":     `{"":{"actions":{"":{}}}}`,
		"action value":     `{"":{"actions":{"a":1}}}`,
		"action group":     `{"":{"actions":{"a":{"memberOf":"b"}}}}`,
		"group item":       `{"":{"actions":{"a":{"memberOf":[1]}}}}`,
		"group type":       `{"":{"actions":{"a":{"memberOf":[{"id":"a","type":1}]}}}}`,
		"group extra":      `{"":{"actions":{"a":{"memberOf":[{"id":"a","x":1}]}}}}`,
		"group undeclared": `{"":{"actions":{"a":{"memberOf":[{"id":"zz"}]}}}}`,
		"cycle":            `{"":{"actions":{"a":{"memberOf":[{"id":"b"}]},"b":{"memberOf":[{"id":"a"}]}}}}`,
		"self":             `{"":{"actions":{"a":{"memberOf":[{"id":"a"}]}}}}`,
		"too large":        `{"":{"actions":{"` + strings.Repeat("a", vpMaxSchemaBytes) + `":{}}}}`,
	} {
		r := h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": schema}})
		if r.status < 400 || r.status >= 500 || vpCount(t, h) != 0 {
			t.Errorf("%s: %d %.200s", name, r.status, r.raw)
		}
	}
	expect(t, h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": "ghost", "definition": map[string]any{"cedarJson": `{}`}}), 400, "ResourceNotFoundException")
	expect(t, h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": `{"":{"entityTypes":{"User":{}},"actions":{"a":{}}},"B::C":{"entityTypes":{"T":{"memberOfTypes":["T"]}}}}`}}), 200, "")
}

func TestVerifiedPermissionsPolicyLifecycleListingAndPagination(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	var ids []string
	for i := 0; i < 12; i++ {
		statement := fmt.Sprintf(`permit(principal == User::"u%d", action, resource);`, i)
		if i == 11 {
			statement = `forbid(principal, action in [Action::"a", Action::"b"], resource is Photo);`
		}
		ids = append(ids, h.vpPolicy(store, statement))
	}
	collect := func(extra map[string]any, pageSize int) (out []string) {
		token := ""
		for {
			in := map[string]any{"policyStoreId": store, "maxResults": pageSize}
			for k, v := range extra {
				in[k] = v
			}
			if token != "" {
				in["nextToken"] = token
			}
			r := h.vp("us-east-1", "ListPolicies", in)
			expect(t, r, 200, "")
			for _, p := range r.body["policies"].([]any) {
				item := p.(map[string]any)
				if item["definition"].(map[string]any)["static"].(map[string]any)["statement"] != nil {
					t.Fatal("list items carry no statement")
				}
				out = append(out, str(item["policyId"]))
			}
			if token = str(r.body["nextToken"]); token == "" {
				return out
			}
		}
	}
	if got := collect(nil, 5); strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("pagination: %v", got)
	}
	if def := h.vp("us-east-1", "ListPolicies", map[string]any{"policyStoreId": store}); len(def.body["policies"].([]any)) != vpDefaultPage || def.body["nextToken"] == nil {
		t.Fatal("default page size is 10")
	}
	if got := collect(map[string]any{"filter": map[string]any{"principal": map[string]any{"identifier": vpEntity("User", "u3")}}}, 50); len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("principal filter: %v", got)
	}
	if got := collect(map[string]any{"filter": map[string]any{"principal": map[string]any{"unspecified": true}}}, 50); len(got) != 1 || got[0] != ids[11] {
		t.Fatalf("unspecified principal filter: %v", got)
	}
	if got := collect(map[string]any{"filter": map[string]any{"resource": map[string]any{"unspecified": true}}}, 50); len(got) != 12 {
		t.Fatalf("unspecified resource filter: %v", got)
	}
	if got := collect(map[string]any{"filter": map[string]any{"policyType": "TEMPLATE_LINKED"}}, 50); len(got) != 0 {
		t.Fatal(got)
	}
	if got := collect(map[string]any{"filter": map[string]any{"policyType": "STATIC"}}, 50); len(got) != 12 {
		t.Fatal(got)
	}
	if got := collect(map[string]any{"filter": map[string]any{"policyTemplateId": "t"}}, 50); len(got) != 0 {
		t.Fatal(got)
	}
	first := h.vp("us-east-1", "ListPolicies", map[string]any{"policyStoreId": store, "maxResults": 5})
	token := str(first.body["nextToken"])
	for name, in := range map[string]map[string]any{
		"forged":       {"policyStoreId": store, "nextToken": "0000000000000000000000000000000a"},
		"other store":  {"policyStoreId": h.vpStore("OFF"), "nextToken": token, "maxResults": 5},
		"other filter": {"policyStoreId": store, "nextToken": token, "maxResults": 5, "filter": map[string]any{"policyType": "STATIC"}},
		"too many":     {"policyStoreId": store, "maxResults": 51},
	} {
		expect(t, h.vp("us-east-1", "ListPolicies", in), 400, "ValidationException")
		_ = name
	}
	got := h.vp("us-east-1", "GetPolicy", map[string]any{"policyStoreId": store, "policyId": ids[11]})
	if got.body["effect"] != "Forbid" || len(got.body["actions"].([]any)) != 2 || got.body["principal"] != nil || got.body["policyType"] != "STATIC" ||
		got.body["definition"].(map[string]any)["static"].(map[string]any)["description"] != "d" {
		t.Fatal(got.raw)
	}
	// Delete is idempotent for a policy, not for a store.
	del := map[string]any{"policyStoreId": store, "policyId": ids[0]}
	expect(t, h.vp("us-east-1", "DeletePolicy", del), 200, "")
	expect(t, h.vp("us-east-1", "DeletePolicy", del), 200, "")
	expect(t, h.vp("us-east-1", "GetPolicy", del), 400, "ResourceNotFoundException")
	expect(t, h.vp("us-east-1", "DeletePolicy", map[string]any{"policyStoreId": "ghost", "policyId": "x"}), 400, "ResourceNotFoundException")
	expect(t, h.vp("us-east-1", "GetPolicy", map[string]any{"policyStoreId": "ghost", "policyId": "x"}), 400, "ResourceNotFoundException")
	expect(t, h.vp("us-east-1", "ListPolicies", map[string]any{"policyStoreId": "ghost"}), 400, "ResourceNotFoundException")
	// BatchGetPolicy reports each missing item without failing the call.
	batch := h.vp("us-east-1", "BatchGetPolicy", map[string]any{"requests": []any{
		map[string]any{"policyStoreId": store, "policyId": ids[1]},
		map[string]any{"policyStoreId": store, "policyId": ids[0]},
		map[string]any{"policyStoreId": "ghost", "policyId": "x"},
	}})
	expect(t, batch, 200, "")
	failures := batch.body["errors"].([]any)
	if len(batch.body["results"].([]any)) != 1 || len(failures) != 2 || failures[0].(map[string]any)["code"] != "POLICY_NOT_FOUND" || failures[1].(map[string]any)["code"] != "POLICY_STORE_NOT_FOUND" {
		t.Fatal(batch.raw)
	}
	if r := batch.body["results"].([]any)[0].(map[string]any); r["definition"].(map[string]any)["static"].(map[string]any)["statement"] == nil || r["effect"] != nil {
		t.Fatal(batch.raw)
	}
	var many []any
	for i := 0; i < 101; i++ {
		many = append(many, map[string]any{"policyStoreId": store, "policyId": "x"})
	}
	expect(t, h.vp("us-east-1", "BatchGetPolicy", map[string]any{"requests": many}), 400, "ValidationException") // the official model bounds the list at 100
}

func TestVerifiedPermissionsClientTokenIsIdempotentForEightHours(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	in := map[string]any{"policyStoreId": store, "clientToken": "tok", "definition": vpStatic(`permit(principal, action, resource);`)}
	first := h.vp("us-east-1", "CreatePolicy", in)
	expect(t, first, 200, "")
	if again := h.vp("us-east-1", "CreatePolicy", in); again.body["policyId"] != first.body["policyId"] {
		t.Fatalf("a replay returns the original policy: %s", again.raw)
	}
	in["definition"] = vpStatic(`forbid(principal, action, resource);`)
	expect(t, h.vp("us-east-1", "CreatePolicy", in), 400, "ConflictException")
	if l := h.vp("us-east-1", "ListPolicies", map[string]any{"policyStoreId": store}); len(l.body["policies"].([]any)) != 1 {
		t.Fatal("a conflicting replay must not create a policy")
	}
	h.now = h.now.Add(8*time.Hour + time.Second)
	if third := h.vp("us-east-1", "CreatePolicy", in); third.status != 200 || third.body["policyId"] == first.body["policyId"] {
		t.Fatalf("after eight hours the token is forgotten: %s", third.raw)
	}
	// Deleting the policy forgets its token.
	in["definition"] = vpStatic(`permit(principal, action, resource);`)
	in["clientToken"] = "tok2"
	a := h.vp("us-east-1", "CreatePolicy", in)
	h.vp("us-east-1", "DeletePolicy", map[string]any{"policyStoreId": store, "policyId": a.body["policyId"]})
	if b := h.vp("us-east-1", "CreatePolicy", in); b.status != 200 || b.body["policyId"] == a.body["policyId"] {
		t.Fatal(b.raw)
	}
}

func TestVerifiedPermissionsStateSurvivesRestartAndIsolatesRegions(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	id := h.vpPolicy(store, `permit(principal, action, resource);`)
	h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": `{}`}})
	engine, err := New(h.db, h.engine.cfg, []*Service{verifiedPermissions})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.vp("us-east-1", "IsAuthorized", vpAuth(store, nil)); got.body["decision"] != "ALLOW" || vpIDs(got) != id {
		t.Fatalf("after restart: %s", got.raw)
	}
	expect(t, h.vp("us-east-1", "GetSchema", map[string]any{"policyStoreId": store}), 200, "")
	// A store of another Region is not reachable by identifier.
	for _, op := range []string{"IsAuthorized", "GetPolicy", "ListPolicies", "GetSchema", "DeletePolicy"} {
		in := vpAuth(store, nil)
		if op != "IsAuthorized" {
			in = map[string]any{"policyStoreId": store}
		}
		if op == "GetPolicy" || op == "DeletePolicy" {
			in["policyId"] = id
		}
		expect(t, h.vp("ap-northeast-1", op, in), 400, "ResourceNotFoundException")
	}
	expect(t, h.vp("ap-northeast-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": vpStatic(`permit(principal, action, resource);`)}), 400, "ResourceNotFoundException")
	if n := vpCount(t, h); n != 1+1000 {
		t.Fatalf("the other Region changed state: %d", n)
	}
	// Deleting the store deletes its schema, policies and tokens.
	h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "clientToken": "t", "definition": vpStatic(`permit(principal, action, resource);`)})
	expect(t, h.vp("us-east-1", "DeletePolicyStore", map[string]any{"policyStoreId": store}), 200, "")
	if n := vpCount(t, h); n != 0 {
		t.Fatalf("children survived the store: %d", n)
	}
}

func TestVerifiedPermissionsAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	id := h.vpPolicy(store, `permit(principal, action, resource);`)
	arn := "arn:aws:verifiedpermissions::000000000000:policy-store/" + store
	calls := map[string]map[string]any{
		"IsAuthorized":      vpAuth(store, nil),
		"BatchIsAuthorized": {"policyStoreId": store, "requests": []any{map[string]any{"principal": vpEntity("User", "alice"), "action": vpAction("view"), "resource": vpEntity("Photo", "p1")}}},
		"GetPolicy":         {"policyStoreId": store, "policyId": id},
		"ListPolicies":      {"policyStoreId": store},
		"GetSchema":         {"policyStoreId": store},
		"PutSchema":         {"policyStoreId": store, "definition": map[string]any{"cedarJson": `{}`}},
		"CreatePolicy":      {"policyStoreId": store, "definition": vpStatic(`permit(principal, action, resource);`)},
		"UpdatePolicy":      {"policyStoreId": store, "policyId": id, "definition": vpStatic(`permit(principal, action, resource) when { false };`)},
		"DeletePolicy":      {"policyStoreId": store, "policyId": id},
		"BatchGetPolicy":    {"requests": []any{map[string]any{"policyStoreId": store, "policyId": id}}},
	}
	action := map[string]string{"BatchIsAuthorized": "IsAuthorized", "BatchGetPolicy": "GetPolicy"}
	for op, in := range calls {
		name := op
		if a := action[op]; a != "" {
			name = a
		}
		before := vpCount(t, h)
		for _, target := range []string{"verifiedpermissions:" + name, "verifiedpermissions:" + name + " " + arn} {
			h.policy.deny[target] = true
			if r := h.vp("us-east-1", op, in); r.status != 403 || r.code() != "AccessDeniedException" {
				t.Errorf("%s denied by %s: %d %s", op, target, r.status, r.raw)
			}
			delete(h.policy.deny, target)
		}
		if vpCount(t, h) != before {
			t.Errorf("%s changed state while denied", op)
		}
	}
	// A denied caller learns nothing about a store that does not exist.
	h.policy.deny["verifiedpermissions:IsAuthorized"] = true
	expect(t, h.vp("us-east-1", "IsAuthorized", vpAuth("ghost", nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "verifiedpermissions:IsAuthorized")
	h.policy.deny["verifiedpermissions:GetPolicy"] = true
	expect(t, h.vp("us-east-1", "BatchGetPolicy", map[string]any{"requests": []any{map[string]any{"policyStoreId": "ghost", "policyId": "x"}}}), 403, "AccessDeniedException")
}

func TestVerifiedPermissionsUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	for _, op := range []string{"IsAuthorizedWithToken", "BatchIsAuthorizedWithToken", "CreatePolicyTemplate", "GetPolicyTemplate", "ListPolicyTemplates", "UpdatePolicyTemplate", "DeletePolicyTemplate", "CreateIdentitySource", "GetIdentitySource", "ListIdentitySources", "UpdateIdentitySource", "DeleteIdentitySource"} {
		expect(t, h.vp("us-east-1", op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestVerifiedPermissionsQuotasAndDamagedRows(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	store := h.vpStore("OFF")
	for i := 0; i < vpMaxPolicies; i++ {
		h.vpPolicy(store, `permit(principal, action, resource);`)
	}
	n := vpCount(t, h)
	expect(t, h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": store, "definition": vpStatic(`permit(principal, action, resource);`)}), 400, "ServiceQuotaExceededException")
	if vpCount(t, h) != n {
		t.Fatal("a refused create changed state")
	}
	inject(t, h.db, `UPDATE aws_vp_policies SET statement='garbage' WHERE seq=(SELECT min(seq) FROM aws_vp_policies)`)
	for _, op := range []string{"IsAuthorized", "ListPolicies"} {
		in := vpAuth(store, nil)
		if op == "ListPolicies" {
			in = map[string]any{"policyStoreId": store}
		}
		if r := h.vp("us-east-1", op, in); r.status != 500 {
			t.Errorf("%s over a damaged row: %d %s", op, r.status, r.raw)
		}
	}
	other := h.vpStore("OFF")
	inject(t, h.db, `INSERT INTO aws_vp_schemas SELECT arn,'garbage','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z' FROM aws_catalog_resources WHERE id='`+other+`'`)
	expect(t, h.vp("us-east-1", "GetSchema", map[string]any{"policyStoreId": other}), 500, "")
	expect(t, h.vp("us-east-1", "IsAuthorized", vpAuth(other, nil)), 500, "")
}

func TestVerifiedPermissionsSchemaCountsAgainstTheTeamStorageBudget(t *testing.T) {
	h := newHarness(t, verifiedPermissions)
	big, other := h.vpStore("OFF"), h.vpStore("OFF")
	var bigARN string
	if err := h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE id=?", big).Scan(&bigARN); err != nil {
		t.Fatal(err)
	}
	inject(t, h.db, fmt.Sprintf("INSERT INTO aws_vp_schemas VALUES('%s', '{}%s', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')", bigARN, strings.Repeat(" ", vpMaxStoredBytes-10)))
	before := vpCount(t, h)
	put := func(store, text string) reply {
		return h.vp("us-east-1", "PutSchema", map[string]any{"policyStoreId": store, "definition": map[string]any{"cedarJson": text}})
	}
	expect(t, put(other, `{"A":{"entityTypes":{"User":{}}}}`), 400, "ServiceQuotaExceededException")
	expect(t, h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": other, "definition": vpStatic(`permit(principal == User::"alice", action, resource);`)}), 400, "ServiceQuotaExceededException")
	if vpCount(t, h) != before {
		t.Fatal("a refused call changed state")
	}
	expect(t, put(other, `{}`), 200, "")
	// Replacing the large schema does not count it twice.
	expect(t, put(big, `{"A":{"entityTypes":{"User":{}}}}`), 200, "")
	expect(t, h.vp("us-east-1", "CreatePolicy", map[string]any{"policyStoreId": other, "definition": vpStatic(`permit(principal == User::"alice", action, resource);`)}), 200, "")
}
