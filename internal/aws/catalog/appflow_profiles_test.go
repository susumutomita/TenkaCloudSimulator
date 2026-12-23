package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func salesforceProfile(name string) map[string]any {
	return map[string]any{"connectorProfileName": name, "connectorType": "Salesforce", "connectionMode": "Public", "connectorProfileConfig": map[string]any{
		"connectorProfileProperties":  map[string]any{"Salesforce": map[string]any{"instanceUrl": "https://crm.example.test", "isSandboxEnvironment": true}},
		"connectorProfileCredentials": map[string]any{"Salesforce": map[string]any{"accessToken": "synthetic-access", "refreshToken": "synthetic-refresh"}}}}
}

func profileUpdate(name, connector string, properties, credentials map[string]any) map[string]any {
	config := map[string]any{"connectorProfileProperties": map[string]any{connector: properties}}
	if credentials != nil {
		config["connectorProfileCredentials"] = map[string]any{connector: credentials}
	}
	return map[string]any{"connectorProfileName": name, "connectionMode": "Public", "connectorProfileConfig": config}
}

func profiles(t *testing.T, r reply) []map[string]any {
	t.Helper()
	expect(t, r, 200, "")
	out := []map[string]any{}
	for _, item := range r.body["connectorProfileDetails"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestAppFlowConnectorProfileLifecycle(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	list := func(in map[string]any) []map[string]any { return profiles(t, call("/describe-connector-profiles", in)) }
	const arn = "arn:aws:appflow:us-east-1:000000000000:connectorprofile/crm/eu"

	created := call("/create-connector-profile", salesforceProfile("crm/eu"))
	expect(t, created, 200, "")
	if created.body["connectorProfileArn"] != arn || len(created.body) != 1 {
		t.Fatalf("create %v", created.body)
	}
	expect(t, call("/create-connector-profile", salesforceProfile("crm/eu")), 409, "ConflictException")
	first := list(map[string]any{})
	if len(first) != 1 || first[0]["connectorProfileArn"] != arn || first[0]["connectorType"] != "Salesforce" || first[0]["connectionMode"] != "Public" || first[0]["createdAt"] == nil ||
		first[0]["credentialsArn"] != nil || first[0]["privateConnectionProvisioningState"] != nil {
		t.Fatalf("described %v", first)
	}

	h.now = h.now.Add(time.Minute)
	updated := call("/update-connector-profile", profileUpdate("crm/eu", "Salesforce", map[string]any{"instanceUrl": "https://new.example.test"}, map[string]any{"accessToken": "synthetic-rotated"}))
	expect(t, updated, 200, "")
	second := list(map[string]any{})[0]
	properties := second["connectorProfileProperties"].(map[string]any)["Salesforce"].(map[string]any)
	if updated.body["connectorProfileArn"] != arn || properties["instanceUrl"] != "https://new.example.test" || properties["isSandboxEnvironment"] != nil ||
		second["lastUpdatedAt"] == first[0]["lastUpdatedAt"] || second["createdAt"] != first[0]["createdAt"] {
		t.Fatalf("updated %v", second)
	}
	// The stored connector type decides which configuration an update may carry.
	expect(t, call("/update-connector-profile", profileUpdate("crm/eu", "Slack", map[string]any{"instanceUrl": "https://chat.example.test"}, nil)), 400, "ValidationException")
	private := profileUpdate("crm/eu", "Salesforce", map[string]any{}, nil)
	private["connectionMode"] = "Private"
	expect(t, call("/update-connector-profile", private), 400, "ValidationException")
	foreign := profileUpdate("crm/eu", "Salesforce", map[string]any{}, nil)
	foreign["connectorProfileConfig"].(map[string]any)["connectorProfileCredentials"] = map[string]any{"Datadog": map[string]any{"apiKey": "synthetic", "applicationKey": "synthetic"}}
	expect(t, call("/update-connector-profile", foreign), 400, "ValidationException")
	expect(t, call("/update-connector-profile", profileUpdate("absent", "Salesforce", map[string]any{}, nil)), 404, "ResourceNotFoundException")
	if after := list(map[string]any{})[0]; fmt.Sprint(after) != fmt.Sprint(second) {
		t.Fatalf("a refused update changed %v", after)
	}

	// The stored record holds no credential. TokensApplyOnce covers the token digests.
	rows, err := h.db.Query("SELECT document FROM aws_catalog_resources")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil || strings.Contains(text, "synthetic") {
			t.Fatalf("a credential was stored: %s %v", text, err)
		}
	}

	engine, err := New(h.db, h.engine.cfg, []*Service{appFlow})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if after := list(map[string]any{})[0]; fmt.Sprint(after) != fmt.Sprint(second) {
		t.Fatalf("a restart changed %v", after)
	}
	expect(t, call("/delete-connector-profile", map[string]any{"connectorProfileName": "crm/eu", "forceDelete": true}), 200, "")
	expect(t, call("/delete-connector-profile", map[string]any{"connectorProfileName": "crm/eu"}), 404, "ResourceNotFoundException")
	if left := list(map[string]any{}); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func TestAppFlowConnectorProfileRefusals(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	with := func(change func(in, config map[string]any)) map[string]any {
		in := salesforceProfile("refused")
		change(in, in["connectorProfileConfig"].(map[string]any))
		return in
	}
	slack := map[string]any{"instanceUrl": "https://chat.example.test"}
	for name, in := range map[string]map[string]any{
		"private mode":       with(func(in, _ map[string]any) { in["connectionMode"] = "Private" }),
		"KMS key":            with(func(in, _ map[string]any) { in["kmsArn"] = "arn:aws:kms:us-east-1:000000000000:key/x" }),
		"label":              with(func(in, _ map[string]any) { in["connectorLabel"] = "mine" }),
		"other properties":   with(func(_, c map[string]any) { c["connectorProfileProperties"] = map[string]any{"Slack": slack} }),
		"no properties":      with(func(_, c map[string]any) { c["connectorProfileProperties"] = map[string]any{} }),
		"missing properties": with(func(_, c map[string]any) { delete(c, "connectorProfileProperties") }),
		"two properties":     with(func(_, c map[string]any) { c["connectorProfileProperties"].(map[string]any)["Slack"] = slack }),
		"other credentials": with(func(_, c map[string]any) {
			c["connectorProfileCredentials"] = map[string]any{"Datadog": map[string]any{"apiKey": "synthetic", "applicationKey": "synthetic"}}
		}),
		"malformed credentials": with(func(_, c map[string]any) {
			c["connectorProfileCredentials"] = map[string]any{"Salesforce": map[string]any{"accessToken": "two words"}}
		}),
		"unknown connector":     with(func(in, _ map[string]any) { in["connectorType"] = "Nowhere" }),
		"connector without one": with(func(in, _ map[string]any) { in["connectorType"] = "S3" }),
		"unregistered connector": with(func(in, c map[string]any) {
			in["connectorType"] = "CustomConnector"
			c["connectorProfileProperties"] = map[string]any{"CustomConnector": map[string]any{}}
		}),
		"name": with(func(in, _ map[string]any) { in["connectorProfileName"] = "two words" }),
	} {
		if r := call("/create-connector-profile", in); r.status != 400 || strings.Contains(r.raw, "synthetic") || strings.Contains(r.raw, "two words") && name != "name" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if stored := profiles(t, call("/describe-connector-profiles", map[string]any{})); len(stored) != 0 {
		t.Fatalf("a refused create stored %v", stored)
	}
	// The two members spell these connectors in a different letter case.
	expect(t, call("/create-connector-profile", map[string]any{"connectorProfileName": "desk", "connectorType": "Servicenow", "connectionMode": "Public", "connectorProfileConfig": map[string]any{
		"connectorProfileProperties": map[string]any{"ServiceNow": map[string]any{"instanceUrl": "https://desk.example.test"}}}}), 200, "")
	tags := "/tags/" + strings.NewReplacer(":", "%3A", "/", "%2F").Replace("arn:aws:appflow:us-east-1:000000000000:connectorprofile/desk")
	expect(t, h.rest("appflow", "POST", tags, map[string]any{"tags": map[string]any{"a": "b"}}), 400, "ValidationException")
	expect(t, h.rest("appflow", "DELETE", tags+"?tagKeys=a", nil), 400, "ValidationException")
	expect(t, h.rest("appflow", "GET", tags, nil), 400, "ValidationException")
	flow := runnableFlow("joined")
	flow["sourceFlowConfig"].(map[string]any)["connectorProfileName"] = "desk"
	expect(t, call("/create-flow", flow), 400, "ValidationException")
	expect(t, call("/describe-flow", map[string]any{"flowName": "desk"}), 404, "ResourceNotFoundException")
}

func TestAppFlowConnectorProfilesListByNameTypeAndPage(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	names := func(in map[string]any) (out []string) {
		for _, p := range profiles(t, call("/describe-connector-profiles", in)) {
			out = append(out, str(p["connectorProfileName"]))
		}
		return out
	}
	for i := range appFlowProfiles {
		in := salesforceProfile(fmt.Sprintf("p%03d", i))
		if i == 7 {
			in["connectorType"], in["connectorProfileConfig"] = "Slack", map[string]any{"connectorProfileProperties": map[string]any{"Slack": map[string]any{"instanceUrl": "https://chat.example.test"}}}
		}
		expect(t, call("/create-connector-profile", in), 200, "")
	}
	expect(t, call("/create-connector-profile", salesforceProfile("over")), 402, "ServiceQuotaExceededException")
	if got := names(map[string]any{"connectorProfileNames": []any{"p009", "absent", "p007"}}); !slices.Equal(got, []string{"p007", "p009"}) {
		t.Fatalf("by name %v", got)
	}
	if got := names(map[string]any{"connectorProfileNames": []any{"p009", "p007"}, "connectorType": "Slack"}); !slices.Equal(got, []string{"p007"}) {
		t.Fatalf("by name and type %v", got)
	}
	if got := names(map[string]any{"connectorProfileNames": []any{"absent"}}); len(got) != 0 {
		t.Fatalf("no match %v", got)
	}
	if got := names(map[string]any{"connectorProfileNames": []any{}}); len(got) != 20 {
		t.Fatalf("an empty name list selected %d", len(got))
	}
	if got := names(map[string]any{"connectorLabel": "mine"}); len(got) != 0 {
		t.Fatalf("by label %v", got)
	}
	var seen []string
	in := map[string]any{"maxResults": 40}
	for {
		page := call("/describe-connector-profiles", in)
		for _, p := range profiles(t, page) {
			seen = append(seen, str(p["connectorProfileName"]))
		}
		if page.body["nextToken"] == nil {
			break
		}
		in["nextToken"] = page.body["nextToken"]
	}
	if len(seen) != appFlowProfiles || !slices.IsSorted(seen) {
		t.Fatalf("paged %v", seen)
	}
	in["connectorType"] = "Slack"
	expect(t, call("/describe-connector-profiles", in), 400, "ValidationException")
}

func TestAppFlowConnectorProfileTokensApplyOnce(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	stamp := func() any {
		return profiles(t, call("/describe-connector-profiles", map[string]any{}))[0]["lastUpdatedAt"]
	}
	create := salesforceProfile("once")
	create["clientToken"] = "one"
	expect(t, call("/create-connector-profile", create), 200, "")
	expect(t, call("/create-connector-profile", create), 200, "")
	// A digest of a password can be guessed offline, so none covers the
	// credentials: a retry that differs only in them is the same request.
	config := create["connectorProfileConfig"].(map[string]any)
	digest := func(operation string) (out string) {
		if err := h.db.QueryRow("SELECT fingerprint FROM aws_catalog_idempotency WHERE service='appflow' AND operation=?", operation).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	config["connectorProfileCredentials"].(map[string]any)["Salesforce"].(map[string]any)["accessToken"] = "synthetic-other"
	expect(t, call("/create-connector-profile", create), 200, "")
	delete(config, "connectorProfileCredentials")
	if want := fingerprint(create, "clientToken"); digest("CreateConnectorProfile") != want {
		t.Fatal("the stored token digest of a create covers its credentials")
	}
	config["connectorProfileProperties"] = map[string]any{"Salesforce": map[string]any{"instanceUrl": "https://other.example.test"}}
	expect(t, call("/create-connector-profile", create), 409, "ConflictException")

	h.now = h.now.Add(time.Minute)
	update := profileUpdate("once", "Salesforce", map[string]any{"instanceUrl": "https://new.example.test"}, map[string]any{"accessToken": "synthetic-update"})
	update["clientToken"] = "one"
	expect(t, call("/update-connector-profile", update), 200, "")
	applied := stamp()
	delete(update["connectorProfileConfig"].(map[string]any), "connectorProfileCredentials")
	if want := fingerprint(update, "clientToken"); digest("UpdateConnectorProfile") != want {
		t.Fatal("the stored token digest of an update covers its credentials")
	}
	h.now = h.now.Add(time.Minute)
	expect(t, call("/update-connector-profile", update), 200, "")
	if stamp() != applied {
		t.Fatal("a replayed update was applied again")
	}
	changed := profileUpdate("once", "Salesforce", map[string]any{"instanceUrl": "https://other.example.test"}, nil)
	changed["clientToken"] = "one"
	expect(t, call("/update-connector-profile", changed), 409, "ConflictException")
	h.now = h.now.Add(appFlowTokenLife)
	expect(t, call("/update-connector-profile", changed), 200, "")
	if stamp() == applied {
		t.Fatal("a token older than 8 hours still held the update")
	}
}

func TestAppFlowConnectorProfileAuthorization(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	const role, data = "arn:aws:iam::000000000000:role/flows", "arn:aws:iam::000000000000:role/data"
	redshift := map[string]any{"connectorProfileName": "dw", "connectorType": "Redshift", "connectionMode": "Public", "connectorProfileConfig": map[string]any{
		"connectorProfileProperties": map[string]any{"Redshift": map[string]any{"bucketName": "staging", "roleArn": role, "dataApiRoleArn": data, "clusterIdentifier": "dw", "databaseName": "dev"}}}}
	for _, denied := range []string{"appflow:CreateConnectorProfile *", "iam:PassRole " + role, "iam:PassRole " + data} {
		h.policy.deny = map[string]bool{denied: true}
		expect(t, call("/create-connector-profile", redshift), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	expect(t, call("/create-connector-profile", redshift), 200, "")
	const arn = "arn:aws:appflow:us-east-1:000000000000:connectorprofile/dw"
	update := profileUpdate("dw", "Redshift", map[string]any{"bucketName": "staging", "roleArn": role}, nil)
	for denied, request := range map[string]func() reply{
		"appflow:DescribeConnectorProfiles *":   func() reply { return call("/describe-connector-profiles", map[string]any{}) },
		"appflow:UpdateConnectorProfile " + arn: func() reply { return call("/update-connector-profile", update) },
		"iam:PassRole " + role:                  func() reply { return call("/update-connector-profile", update) },
		"appflow:DeleteConnectorProfile " + arn: func() reply { return call("/delete-connector-profile", map[string]any{"connectorProfileName": "dw"}) },
	} {
		h.policy.deny = map[string]bool{denied: true}
		expect(t, request(), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	kept := profiles(t, call("/describe-connector-profiles", map[string]any{}))
	if len(kept) != 1 || kept[0]["connectorProfileProperties"].(map[string]any)["Redshift"].(map[string]any)["clusterIdentifier"] != "dw" {
		t.Fatalf("a denied request changed %v", kept)
	}
}
