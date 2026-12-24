package catalog

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

const afTenantFile = `{"tenants":[{"app":"OKTA","tenantIdentifier":"example.okta.com","auditLogs":[{"eventType": "user.session.start","outcome":"<ok>","sequence":12345678901234567890}]}]}`

// An operator-declared tenant is the only one that connects, and a started
// ingestion delivers its records unchanged or says why it did not.
func TestAppFabricIngestionDeliversOperatorRecords(t *testing.T) {
	h := newHarness(t, appFabric)
	objects := map[string]string{}
	h.engine.cfg.AppFabricS3 = B2BIObjects{Write: func(_ context.Context, _ *sql.Tx, region, bucket, key string, data []byte) error {
		if bucket == "missing" {
			return &ObjectRefusal{Message: "no such bucket"}
		}
		objects[region+"/"+bucket+"/"+key] = string(data)
		return nil
	}}
	bundle := afID(afBundle(h))
	base := "/appbundles/" + bundle
	ingestion := afID(str(afIngestion(h, bundle, "OKTA", "example.okta.com")["arn"]))
	start, stop := base+"/ingestions/"+ingestion+"/start", base+"/ingestions/"+ingestion+"/stop"
	destination := func(bucket, schema, format string) string {
		input := afDestinationInput(bucket)
		input["processingConfiguration"] = map[string]any{"auditLog": map[string]any{"schema": schema, "format": format}}
		r := afRest(h, "POST", base+"/ingestions/"+ingestion+"/ingestiondestinations", input)
		expect(t, r, 201, "")
		return base + "/ingestions/" + ingestion + "/ingestiondestinations/" + afID(str(afMap(r.body["ingestionDestination"])["arn"]))
	}
	status := func(path, want, reason string) {
		t.Helper()
		got := afMap(afRest(h, "GET", path, nil).body["ingestionDestination"])
		if str(got["status"]) != want || !strings.Contains(str(got["statusReason"]), reason) || (reason == "") != (got["statusReason"] == nil) {
			t.Fatalf("destination %v, want %q %q", got, want, reason)
		}
	}
	delivered := destination("audit", "raw", "json")
	missing, ocsf := destination("missing", "raw", "json"), destination("audit", "ocsf", "json")
	auth := base + "/appauthorizations/" + afID(str(afAuthorization(h, bundle, "OKTA", "example.okta.com")["appAuthorizationArn"]))

	// Without a declared tenant nothing connects and nothing starts.
	expect(t, afRest(h, "POST", auth+"/connect", map[string]any{}), 400, "ValidationException")
	tenants, err := ParseAppFabricTenants([]byte(afTenantFile))
	if err != nil {
		t.Fatal(err)
	}
	h.engine.cfg.AppFabric = tenants
	expect(t, afRest(h, "POST", start, nil), 409, "ConflictException")
	status(delivered, "", "")
	expect(t, afRest(h, "POST", auth+"/connect", map[string]any{"authRequest": map[string]any{"code": "c", "redirectUri": "https://example.test"}}), 400, "ValidationException")
	h.policy.deny["appfabric:ConnectAppAuthorization"], h.policy.deny["appfabric:StartIngestion"] = true, true
	expect(t, afRest(h, "POST", auth+"/connect", map[string]any{}), 403, "AccessDeniedException")
	expect(t, afRest(h, "POST", start, nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	r := afRest(h, "POST", auth+"/connect", map[string]any{})
	expect(t, r, 200, "")
	if afMap(r.body["appAuthorizationSummary"])["status"] != "Connected" {
		t.Fatal(r.raw)
	}

	expect(t, afRest(h, "POST", start, nil), 200, "")
	status(delivered, "Active", "")
	status(missing, "Failed", "no such bucket")
	status(ocsf, "Failed", "raw JSON only")
	// Starting again repeats the delivery under the same key.
	expect(t, afRest(h, "POST", start, nil), 200, "")
	if len(objects) != 1 {
		t.Fatalf("objects %v", objects)
	}
	for key, body := range objects {
		if !strings.HasPrefix(key, "us-east-1/audit/audit/appfabric/OKTA/"+ingestion+"/"+afID(delivered)+"/") || body != `[{"eventType":"user.session.start","outcome":"<ok>","sequence":12345678901234567890}]` {
			t.Fatalf("%s %s", key, body)
		}
	}
	// A destination changed while the ingestion is enabled is served at once.
	expect(t, afRest(h, "PATCH", missing, map[string]any{"destinationConfiguration": afDestinationInput("second")["destinationConfiguration"]}), 200, "")
	status(missing, "Active", "")
	for _, path := range []string{delivered, missing, ocsf} {
		expect(t, afRest(h, "DELETE", path, nil), 204, "")
	}
	expect(t, afRest(h, "DELETE", base+"/ingestions/"+ingestion, nil), 400, "ValidationException")
	expect(t, afRest(h, "POST", stop, nil), 200, "")
	expect(t, afRest(h, "DELETE", base+"/ingestions/"+ingestion, nil), 204, "")
	if len(objects) != 2 {
		t.Fatalf("objects %v", objects)
	}
	// An oauth2 authorization of the same tenant would need a code exchange.
	r = afRest(h, "POST", base+"/appauthorizations", map[string]any{"app": "OKTA", "authType": "oauth2", "credential": afOAuth,
		"tenant": map[string]any{"tenantIdentifier": "example.okta.com", "tenantDisplayName": "x"}})
	expect(t, r, 201, "")
	expect(t, afRest(h, "POST", base+"/appauthorizations/"+afID(str(afMap(r.body["appAuthorization"])["appAuthorizationArn"]))+"/connect", map[string]any{}), 400, "ValidationException")
	for _, bad := range []string{`{}`, `{"tenants":[{"app":"OKTA","tenantIdentifier":"t","auditLogs":[]}]}`, `{"tenants":[{"app":"OKTA","tenantIdentifier":"t","auditLogs":[1]}]}`,
		strings.Replace(afTenantFile, "OKTA", "NOTANAPP", 1), strings.Replace(afTenantFile, `"tenants"`, `"note":1,"tenants"`, 1)} {
		if _, err := ParseAppFabricTenants([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
