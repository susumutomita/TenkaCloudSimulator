package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const afAccount = "000000000000"

func afCall(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "appfabric", region)
	return h.do(req)
}

func afRest(h *harness, method, path string, input any) reply {
	h.t.Helper()
	return afCall(h, "us-east-1", method, path, input)
}

func afRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='appfabric'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func afMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

var afAPIKey = map[string]any{"apiKeyCredential": map[string]any{"apiKey": "super-secret-key"}}
var afOAuth = map[string]any{"oauth2Credential": map[string]any{"clientId": "client", "clientSecret": "super-secret-value"}}

func afBundle(h *harness) string {
	h.t.Helper()
	r := afRest(h, "POST", "/appbundles", map[string]any{})
	expect(h.t, r, 201, "")
	return str(afMap(r.body["appBundle"])["arn"])
}

func afAuthorization(h *harness, bundle, app, tenant string) map[string]any {
	h.t.Helper()
	r := afRest(h, "POST", "/appbundles/"+bundle+"/appauthorizations", map[string]any{
		"app": app, "authType": "apiKey", "credential": afAPIKey,
		"tenant": map[string]any{"tenantIdentifier": tenant, "tenantDisplayName": tenant + " display"}})
	expect(h.t, r, 201, "")
	return afMap(r.body["appAuthorization"])
}

func afIngestion(h *harness, bundle, app, tenant string) map[string]any {
	h.t.Helper()
	r := afRest(h, "POST", "/appbundles/"+bundle+"/ingestions", map[string]any{"app": app, "tenantId": tenant, "ingestionType": "auditLog"})
	expect(h.t, r, 201, "")
	return afMap(r.body["ingestion"])
}

func afDestinationInput(bucket string) map[string]any {
	return map[string]any{
		"processingConfiguration": map[string]any{"auditLog": map[string]any{"schema": "ocsf", "format": "json"}},
		"destinationConfiguration": map[string]any{"auditLog": map[string]any{"destination": map[string]any{
			"s3Bucket": map[string]any{"bucketName": bucket, "prefix": "audit"}}}},
	}
}

func afID(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

func TestAppFabricWorkflowWireShapes(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	if bundle != "arn:aws:appfabric:us-east-1:"+afAccount+":appbundle/"+bundleID {
		t.Fatalf("bundle ARN %s", bundle)
	}
	auth := afAuthorization(h, bundleID, "SLACK", "T123")
	authARN := str(auth["appAuthorizationArn"])
	if authARN != bundle+"/appauthorization/"+afID(authARN) || auth["status"] != "PendingConnect" || auth["appBundleArn"] != bundle ||
		auth["authType"] != "apiKey" || auth["app"] != "SLACK" || afMap(auth["tenant"])["tenantDisplayName"] != "T123 display" {
		t.Fatalf("authorization %v", auth)
	}
	if auth["createdAt"] == nil || auth["updatedAt"] == nil || auth["authUrl"] != nil || auth["persona"] != nil {
		t.Fatalf("authorization members %v", auth)
	}
	got := afRest(h, "GET", "/appbundles/"+bundleID+"/appauthorizations/"+afID(authARN), nil)
	expect(t, got, 200, "")
	if strings.Contains(got.raw, "super-secret") || strings.Contains(got.raw, "credential") {
		t.Fatalf("a credential leaked: %s", got.raw)
	}
	byARN := afRest(h, "GET", "/appbundles/"+url.PathEscape(bundle)+"/appauthorizations/"+url.PathEscape(authARN), nil)
	expect(t, byARN, 200, "")
	list := afRest(h, "GET", "/appbundles/"+bundleID+"/appauthorizations", nil)
	expect(t, list, 200, "")
	summaries := list.body["appAuthorizationSummaryList"].([]any)
	if len(summaries) != 1 || afMap(summaries[0])["status"] != "PendingConnect" || afMap(summaries[0])["createdAt"] != nil {
		t.Fatalf("summaries %v", list.body)
	}

	ingestion := afIngestion(h, bundleID, "SLACK", "T123")
	ingestionARN := str(ingestion["arn"])
	if ingestion["state"] != "disabled" || ingestionARN != bundle+"/ingestion/"+afID(ingestionARN) {
		t.Fatalf("ingestion %v", ingestion)
	}
	ingestionID := afID(ingestionARN)
	base := "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/ingestiondestinations"
	created := afRest(h, "POST", base, afDestinationInput("audit-bucket"))
	expect(t, created, 201, "")
	destination := afMap(created.body["ingestionDestination"])
	destinationARN := str(destination["arn"])
	if destinationARN != ingestionARN+"/ingestiondestination/"+afID(destinationARN) || destination["ingestionArn"] != ingestionARN ||
		destination["status"] != nil || destination["statusReason"] != nil || destination["createdAt"] == nil {
		t.Fatalf("destination %v", destination)
	}
	got = afRest(h, "GET", base+"/"+afID(destinationARN), nil)
	expect(t, got, 200, "")
	config := afMap(afMap(afMap(afMap(got.body["ingestionDestination"])["destinationConfiguration"])["auditLog"])["destination"])
	if afMap(config["s3Bucket"])["bucketName"] != "audit-bucket" {
		t.Fatalf("destination %v", got.body)
	}
	listed := afRest(h, "GET", base, nil)
	expect(t, listed, 200, "")
	if rows := listed.body["ingestionDestinations"].([]any); len(rows) != 1 || afMap(rows[0])["arn"] != destinationARN || len(afMap(rows[0])) != 1 {
		t.Fatalf("destination summaries %v", listed.body)
	}
	updated := afRest(h, "PATCH", base+"/"+afID(destinationARN), map[string]any{"destinationConfiguration": map[string]any{"auditLog": map[string]any{"destination": map[string]any{
		"firehoseStream": map[string]any{"streamName": "audit-stream"}}}}})
	expect(t, updated, 200, "")
	after := afMap(afMap(updated.body["ingestionDestination"])["destinationConfiguration"])
	if afMap(afMap(after["auditLog"])["destination"])["s3Bucket"] != nil || afMap(afMap(afMap(after["auditLog"])["destination"])["firehoseStream"])["streamName"] != "audit-stream" {
		t.Fatalf("destination replaced %v", updated.body)
	}
	if afMap(afMap(updated.body["ingestionDestination"])["processingConfiguration"]) == nil {
		t.Fatalf("processing configuration lost %v", updated.body)
	}

	// Tags work on every kind, by ARN.
	for _, arn := range []string{bundle, authARN, ingestionARN, destinationARN} {
		expect(t, afRest(h, "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": []any{map[string]any{"key": "team", "value": "a"}}}), 200, "")
		tags := afRest(h, "GET", "/tags/"+url.PathEscape(arn), nil)
		if len(tags.body["tags"].([]any)) != 1 {
			t.Fatalf("tags of %s: %v", arn, tags.body)
		}
	}

	// Deletion in dependency order.
	expect(t, afRest(h, "DELETE", base+"/"+afID(destinationARN), nil), 204, "")
	expect(t, afRest(h, "GET", base+"/"+afID(destinationARN), nil), 404, "ResourceNotFoundException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil), 204, "")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/appauthorizations/"+afID(authARN), nil), 204, "")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID, nil), 204, "")
	if n := afRows(t, h); n != 0 {
		t.Fatalf("%d rows remain", n)
	}
}

func TestAppFabricRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	authID := afID(str(auth["appAuthorizationArn"]))
	ingestion := afIngestion(h, bundleID, "SLACK", "T1")
	ingestionID := afID(str(ingestion["arn"]))
	before := afRows(t, h)
	snapshot := func() string {
		var out strings.Builder
		rows, err := h.db.Query("SELECT arn, document, tags, generation FROM aws_catalog_resources ORDER BY arn")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var arn, document, tags string
			var generation int
			if err := rows.Scan(&arn, &document, &tags, &generation); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, arn, document, tags, generation)
		}
		return out.String()
	}
	state := snapshot()
	tenant := map[string]any{"tenantIdentifier": "T2", "tenantDisplayName": "two"}
	authPath := "/appbundles/" + bundleID + "/appauthorizations"
	for name, body := range map[string]map[string]any{
		"unknown app":        {"app": "NOTAPP", "authType": "apiKey", "credential": afAPIKey, "tenant": tenant},
		"lowercase app":      {"app": "slack", "authType": "apiKey", "credential": afAPIKey, "tenant": tenant},
		"oauth with key":     {"app": "SLACK", "authType": "oauth2", "credential": afAPIKey, "tenant": tenant},
		"key with oauth":     {"app": "SLACK", "authType": "apiKey", "credential": afOAuth, "tenant": tenant},
		"two credentials":    {"app": "SLACK", "authType": "apiKey", "credential": map[string]any{"apiKeyCredential": map[string]any{"apiKey": "k"}, "oauth2Credential": map[string]any{"clientId": "a", "clientSecret": "b"}}, "tenant": tenant},
		"empty credential":   {"app": "SLACK", "authType": "apiKey", "credential": map[string]any{}, "tenant": tenant},
		"bad auth type":      {"app": "SLACK", "authType": "basic", "credential": afAPIKey, "tenant": tenant},
		"missing tenant":     {"app": "SLACK", "authType": "apiKey", "credential": afAPIKey},
		"empty tenant id":    {"app": "SLACK", "authType": "apiKey", "credential": afAPIKey, "tenant": map[string]any{"tenantIdentifier": "", "tenantDisplayName": "x"}},
		"unmodeled member":   {"app": "SLACK", "authType": "apiKey", "credential": afAPIKey, "tenant": tenant, "status": "Connected"},
		"too many tags":      {"app": "SLACK", "authType": "apiKey", "credential": afAPIKey, "tenant": tenant, "tags": make([]any, 51)},
		"empty secret":       {"app": "SLACK", "authType": "apiKey", "credential": map[string]any{"apiKeyCredential": map[string]any{"apiKey": ""}}, "tenant": tenant},
		"missing client key": {"app": "SLACK", "authType": "oauth2", "credential": map[string]any{"oauth2Credential": map[string]any{"clientId": "a"}}, "tenant": tenant},
	} {
		r := afRest(h, "POST", authPath, body)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, afRest(h, "POST", authPath, map[string]any{"app": "SLACK", "authType": "apiKey", "credential": afAPIKey, "tenant": tenant}), 201, "")
	expect(t, afRest(h, "DELETE", authPath+"/"+afID(str(afRest(h, "GET", authPath, nil).body["appAuthorizationSummaryList"].([]any)[1].(map[string]any)["appAuthorizationArn"])), nil), 204, "")
	state = snapshot()

	for name, body := range map[string]map[string]any{
		"wrong credential": {"credential": afOAuth},
		"empty tenant":     {"tenant": map[string]any{"tenantIdentifier": "x"}},
		"app":              {"app": "JIRA"},
		"auth type":        {"authType": "oauth2"},
		"status":           {"status": "Connected"},
	} {
		r := afRest(h, "PATCH", authPath+"/"+authID, body)
		if r.status != 400 {
			t.Fatalf("update %s: %d %s", name, r.status, r.raw)
		}
	}
	for name, body := range map[string]map[string]any{
		"unknown app":  {"app": "NOTAPP", "tenantId": "T", "ingestionType": "auditLog"},
		"unknown type": {"app": "SLACK", "tenantId": "T", "ingestionType": "metrics"},
		"state":        {"app": "SLACK", "tenantId": "T", "ingestionType": "auditLog", "state": "enabled"},
	} {
		r := afRest(h, "POST", "/appbundles/"+bundleID+"/ingestions", body)
		if r.status != 400 {
			t.Fatalf("ingestion %s: %d %s", name, r.status, r.raw)
		}
	}
	destPath := "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/ingestiondestinations"
	two := afDestinationInput("bucket")
	afMap(afMap(afMap(two["destinationConfiguration"])["auditLog"])["destination"])["firehoseStream"] = map[string]any{"streamName": "stream"}
	badFormat := afDestinationInput("bucket")
	afMap(afMap(badFormat["processingConfiguration"])["auditLog"])["format"] = "csv"
	shortBucket := afDestinationInput("ab")
	for name, body := range map[string]map[string]any{
		"two destinations": two, "format": badFormat, "short bucket": shortBucket,
		"no processing": {"destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"]},
		"status":        {"processingConfiguration": afDestinationInput("bucket")["processingConfiguration"], "destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"], "status": "Active"},
	} {
		r := afRest(h, "POST", destPath, body)
		if r.status != 400 {
			t.Fatalf("destination %s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, afRest(h, "PATCH", destPath+"/00000000-0000-4000-8000-000000000000", map[string]any{"destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"]}), 404, "ResourceNotFoundException")
	if snapshot() != state || afRows(t, h) != before {
		t.Fatalf("a refused request changed state:\n%s\nwas\n%s", snapshot(), state)
	}
	// Dependency refusals also change nothing.
	dest := afRest(h, "POST", destPath, afDestinationInput("bucket"))
	expect(t, dest, 201, "")
	state = snapshot()
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID, nil), 409, "ConflictException")
	expect(t, afRest(h, "DELETE", authPath+"/"+authID, nil), 400, "ValidationException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil), 400, "ValidationException")
	if snapshot() != state {
		t.Fatal("a refused delete changed state")
	}
}

func TestAppFabricDeleteOrder(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	authID := afID(str(auth["appAuthorizationArn"]))
	// An ingestion of another tenant or app does not hold this authorization.
	other := afIngestion(h, bundleID, "SLACK", "T2")
	otherApp := afIngestion(h, bundleID, "ZOOM", "T1")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/appauthorizations/"+authID, nil), 204, "")
	auth = afAuthorization(h, bundleID, "SLACK", "T1")
	authID = afID(str(auth["appAuthorizationArn"]))
	same := afIngestion(h, bundleID, "SLACK", "T1")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/appauthorizations/"+authID, nil), 400, "ValidationException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+afID(str(same["arn"])), nil), 204, "")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/appauthorizations/"+authID, nil), 204, "")
	// An ingestion alone keeps the bundle.
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID, nil), 409, "ConflictException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+afID(str(other["arn"])), nil), 204, "")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+afID(str(otherApp["arn"])), nil), 204, "")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID, nil), 204, "")
	// DeleteAppBundle models no ResourceNotFoundException.
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID, nil), 400, "ValidationException")
}

func TestAppFabricQuotas(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	expect(t, afRest(h, "POST", "/appbundles", map[string]any{}), 402, "ServiceQuotaExceededException")
	// The quota is per Region.
	expect(t, afCall(h, "ap-northeast-1", "POST", "/appbundles", map[string]any{}), 201, "")
	for i := 0; i < appFabricAuthorizationQuota; i++ {
		afAuthorization(h, bundleID, "SLACK", fmt.Sprintf("T%d", i))
	}
	r := afRest(h, "POST", "/appbundles/"+bundleID+"/appauthorizations", map[string]any{
		"app": "SLACK", "authType": "apiKey", "credential": afAPIKey, "tenant": map[string]any{"tenantIdentifier": "extra", "tenantDisplayName": "x"}})
	expect(t, r, 402, "ServiceQuotaExceededException")
	for i := 0; i < appFabricIngestionQuota; i++ {
		afIngestion(h, bundleID, "SLACK", fmt.Sprintf("T%d", i))
	}
	expect(t, afRest(h, "POST", "/appbundles/"+bundleID+"/ingestions", map[string]any{"app": "SLACK", "tenantId": "x", "ingestionType": "auditLog"}), 402, "ServiceQuotaExceededException")
	ingestion := afID(str(afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions", nil).body["ingestions"].([]any)[0].(map[string]any)["arn"]))
	path := "/appbundles/" + bundleID + "/ingestions/" + ingestion + "/ingestiondestinations"
	for i := 0; i < appFabricDestinationQuota; i++ {
		expect(t, afRest(h, "POST", path, afDestinationInput(fmt.Sprintf("bucket-%d", i))), 201, "")
	}
	expect(t, afRest(h, "POST", path, afDestinationInput("bucket-extra")), 402, "ServiceQuotaExceededException")
	// The destination quota is per ingestion.
	second := afID(str(afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions", nil).body["ingestions"].([]any)[1].(map[string]any)["arn"]))
	expect(t, afRest(h, "POST", "/appbundles/"+bundleID+"/ingestions/"+second+"/ingestiondestinations", afDestinationInput("bucket-other")), 201, "")
}

func TestAppFabricPaginationAndRegions(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	for i := 0; i < 5; i++ {
		afAuthorization(h, bundleID, "SLACK", fmt.Sprintf("T%d", i))
	}
	path := "/appbundles/" + bundleID + "/appauthorizations"
	seen := map[string]bool{}
	token := ""
	pages := 0
	for {
		url := path + "?maxResults=2"
		if token != "" {
			url += "&nextToken=" + token
		}
		r := afRest(h, "GET", url, nil)
		expect(t, r, 200, "")
		rows := r.body["appAuthorizationSummaryList"].([]any)
		if len(rows) > 2 {
			t.Fatalf("page of %d", len(rows))
		}
		for _, row := range rows {
			seen[str(afMap(row)["appAuthorizationArn"])] = true
		}
		pages++
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("saw %d authorizations in %d pages", len(seen), pages)
	}
	for _, bad := range []string{path + "?maxResults=0", path + "?maxResults=101", path + "?nextToken=garbage"} {
		if r := afRest(h, "GET", bad, nil); r.status != 400 {
			t.Fatalf("%s: %d %s", bad, r.status, r.raw)
		}
	}
	// Another Region neither lists nor reads the resources.
	expect(t, afCall(h, "ap-northeast-1", "GET", path, nil), 404, "ResourceNotFoundException")
	expect(t, afCall(h, "ap-northeast-1", "GET", "/appbundles", nil), 200, "")
	if rows := afCall(h, "ap-northeast-1", "GET", "/appbundles", nil).body["appBundleSummaryList"].([]any); len(rows) != 0 {
		t.Fatalf("Region leak %v", rows)
	}
}

func TestAppFabricChildrenBelongToTheirParents(t *testing.T) {
	h := newHarness(t, appFabric)
	// Databases of the previous release can hold several bundles.
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('appfabric','us-east-1','appBundle','','%[1]s','%[1]s','arn:aws:appfabric:us-east-1:000000000000:appbundle/%[1]s','{"arn":"arn:aws:appfabric:us-east-1:000000000000:appbundle/%[1]s"}','{}',%[2]d,1)`, id, len(id)))
	}
	one, two := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	ingestion := afIngestion(h, one, "SLACK", "T1")
	ingestionID := afID(str(ingestion["arn"]))
	if r := afRest(h, "POST", "/appbundles/"+two+"/ingestions/"+ingestionID+"/ingestiondestinations", afDestinationInput("bucket")); r.status != 400 {
		t.Fatalf("another bundle created a destination: %d %s", r.status, r.raw)
	}
	created := afRest(h, "POST", "/appbundles/"+one+"/ingestions/"+ingestionID+"/ingestiondestinations", afDestinationInput("bucket"))
	expect(t, created, 201, "")
	destinationID := afID(str(afMap(created.body["ingestionDestination"])["arn"]))
	for _, call := range [][3]string{
		{"GET", "/appbundles/" + two + "/ingestions/" + ingestionID + "/ingestiondestinations/" + destinationID, ""},
		{"GET", "/appbundles/" + two + "/ingestions/" + ingestionID + "/ingestiondestinations", ""},
		{"PATCH", "/appbundles/" + two + "/ingestions/" + ingestionID + "/ingestiondestinations/" + destinationID, "x"},
		{"DELETE", "/appbundles/" + two + "/ingestions/" + ingestionID + "/ingestiondestinations/" + destinationID, ""},
		{"GET", "/appbundles/" + two + "/ingestions/" + ingestionID, ""},
	} {
		var body any
		if call[2] != "" {
			body = map[string]any{"destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"]}
		}
		if r := afRest(h, call[0], call[1], body); r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s %s: %d %s", call[0], call[1], r.status, r.raw)
		}
	}
	// The same lookup through the owning bundle works, also by ARN.
	expect(t, afRest(h, "GET", "/appbundles/"+one+"/ingestions/"+ingestionID+"/ingestiondestinations/"+destinationID, nil), 200, "")
	// Authorizations are scoped to their bundle as well.
	auth := afAuthorization(h, one, "SLACK", "T1")
	expect(t, afRest(h, "GET", "/appbundles/"+two+"/appauthorizations/"+afID(str(auth["appAuthorizationArn"])), nil), 404, "ResourceNotFoundException")
	// Neither bundle can be deleted while it has children, and the empty one can.
	expect(t, afRest(h, "DELETE", "/appbundles/"+one, nil), 409, "ConflictException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+two, nil), 204, "")
}

func TestAppFabricAuthorization(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	path := "/appbundles/" + bundleID + "/appauthorizations"
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	id := afID(str(auth["appAuthorizationArn"]))
	arn := str(auth["appAuthorizationArn"])
	resource := bundle

	// Actions come from the service authorization reference, one per operation.
	h.policy.calls = nil
	expect(t, afRest(h, "POST", path, map[string]any{"app": "ZOOM", "authType": "oauth2", "credential": afOAuth,
		"tenant": map[string]any{"tenantIdentifier": "Z", "tenantDisplayName": "z"}}), 201, "")
	if len(h.policy.calls) != 1 || !strings.HasSuffix(h.policy.calls[0], " appfabric:CreateAppAuthorization "+resource) {
		t.Fatalf("create without tags authorized %v", h.policy.calls)
	}
	h.policy.calls = nil
	r := afRest(h, "POST", path, map[string]any{"app": "ZOOM", "authType": "apiKey", "credential": afAPIKey,
		"tenant": map[string]any{"tenantIdentifier": "Z2", "tenantDisplayName": "z"}, "tags": []any{map[string]any{"key": "a", "value": "b"}}})
	expect(t, r, 201, "")
	if len(h.policy.calls) != 2 || !strings.Contains(h.policy.calls[0], "appfabric:CreateAppAuthorization "+resource) || !strings.Contains(h.policy.calls[1], "appfabric:TagResource "+str(afMap(r.body["appAuthorization"])["appAuthorizationArn"])) {
		t.Fatalf("create with tags authorized %v", h.policy.calls)
	}
	for action, call := range map[string]func() reply{
		"GetAppAuthorization":    func() reply { return afRest(h, "GET", path+"/"+id, nil) },
		"ListAppAuthorizations":  func() reply { return afRest(h, "GET", path, nil) },
		"UpdateAppAuthorization": func() reply { return afRest(h, "PATCH", path+"/"+id, map[string]any{"credential": afAPIKey}) },
		"DeleteAppAuthorization": func() reply { return afRest(h, "DELETE", path+"/"+id, nil) },
	} {
		h.policy.deny["appfabric:"+action] = true
		before := afRows(t, h)
		if r := call(); r.status != 403 || r.code() != "AccessDeniedException" {
			t.Fatalf("%s: %d %s", action, r.status, r.raw)
		}
		if afRows(t, h) != before {
			t.Fatalf("%s changed state", action)
		}
		delete(h.policy.deny, "appfabric:"+action)
	}
	// An explicit deny on the bundle ARN stops creation and listing; one on the
	// authorization ARN stops reads and writes of that authorization only.
	h.policy.deny["appfabric:CreateAppAuthorization "+bundle] = true
	h.policy.deny["appfabric:ListAppAuthorizations "+bundle] = true
	expect(t, afRest(h, "POST", path, map[string]any{"app": "ZOOM", "authType": "apiKey", "credential": afAPIKey,
		"tenant": map[string]any{"tenantIdentifier": "Z3", "tenantDisplayName": "z"}}), 403, "AccessDeniedException")
	expect(t, afRest(h, "GET", path, nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"appfabric:GetAppAuthorization " + arn: true}
	expect(t, afRest(h, "GET", path+"/"+id, nil), 403, "AccessDeniedException")
	expect(t, afRest(h, "GET", path, nil), 200, "")
	h.policy.deny = map[string]bool{}

	// A missing parent is not disclosed to a caller who may not list its children.
	h.policy.deny["appfabric:ListAppAuthorizations"] = true
	expect(t, afRest(h, "GET", "/appbundles/33333333-3333-4333-8333-333333333333/appauthorizations", nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, afRest(h, "GET", "/appbundles/33333333-3333-4333-8333-333333333333/appauthorizations", nil), 404, "ResourceNotFoundException")

	// An update resets a connected authorization to PendingConnect, replaces
	// the tenant, and keeps the identity and creation time.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.status','Connected') WHERE kind='appAuthorization'`)
	if got := afMap(afRest(h, "GET", path+"/"+id, nil).body["appAuthorization"]); got["status"] != "Connected" {
		t.Fatalf("setup %v", got)
	}
	h.now = h.now.Add(3600e9)
	updated := afRest(h, "PATCH", path+"/"+id, map[string]any{"credential": afAPIKey, "tenant": map[string]any{"tenantIdentifier": "T9", "tenantDisplayName": "nine"}})
	expect(t, updated, 200, "")
	got := afMap(updated.body["appAuthorization"])
	if got["status"] != "PendingConnect" || afMap(got["tenant"])["tenantIdentifier"] != "T9" || got["createdAt"] != auth["createdAt"] || got["updatedAt"] == auth["updatedAt"] || got["app"] != "SLACK" {
		t.Fatalf("updated %v was %v", got, auth)
	}
	if strings.Contains(updated.raw, "super-secret") {
		t.Fatal("update leaked a credential")
	}
	var stored string
	if err := h.db.QueryRow("SELECT group_concat(document) FROM aws_catalog_resources").Scan(&stored); err != nil || strings.Contains(stored, "super-secret") || strings.Contains(stored, "credential") {
		t.Fatalf("a credential was stored: %v %s", err, stored)
	}
}

func TestAppFabricIdempotentCreate(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	path := "/appbundles/" + bundleID + "/appauthorizations"
	body := map[string]any{"clientToken": "11111111-1111-4111-8111-111111111111", "app": "OKTA", "authType": "apiKey", "credential": afAPIKey,
		"tenant": map[string]any{"tenantIdentifier": "o", "tenantDisplayName": "o"}}
	first := afRest(h, "POST", path, body)
	expect(t, first, 201, "")
	again := afRest(h, "POST", path, body)
	expect(t, again, 201, "")
	if first.body["appAuthorization"].(map[string]any)["appAuthorizationArn"] != again.body["appAuthorization"].(map[string]any)["appAuthorizationArn"] {
		t.Fatalf("replay created another authorization %v %v", first.body, again.body)
	}
	if n := len(afRest(h, "GET", path, nil).body["appAuthorizationSummaryList"].([]any)); n != 1 {
		t.Fatalf("%d authorizations", n)
	}
	body["app"] = "JIRA"
	expect(t, afRest(h, "POST", path, body), 409, "ConflictException")
	// The token fingerprint never keeps the secret.
	var stored string
	if err := h.db.QueryRow("SELECT group_concat(fingerprint) FROM aws_catalog_idempotency").Scan(&stored); err != nil || strings.Contains(stored, "super-secret") {
		t.Fatalf("fingerprint %v %s", err, stored)
	}
}

func TestAppFabricUnboundOperationsAre501(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	ingestion := afIngestion(h, bundleID, "SLACK", "T1")
	authID, ingestionID := afID(str(auth["appAuthorizationArn"])), afID(str(ingestion["arn"]))
	for _, call := range [][2]string{
		{"POST", "/appbundles/" + bundleID + "/appauthorizations/" + authID + "/connect"},
		{"POST", "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/start"},
		{"POST", "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/stop"},
		{"POST", "/useraccess/start"},
		{"POST", "/useraccess/batchget"},
	} {
		r := afRest(h, call[0], call[1], map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", call[0], call[1], r.status, r.raw)
		}
	}
	if got := afMap(afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil).body["ingestion"]); got["state"] != "disabled" {
		t.Fatalf("an unbound operation changed the ingestion: %v", got)
	}
}

func TestAppFabricStateSurvivesRestartAndPreviousRows(t *testing.T) {
	h := newHarness(t, appFabric)
	// Rows exactly as the release before authorizations and destinations wrote them.
	const bundleID, ingestionID = "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"
	const bundleARN = "arn:aws:appfabric:us-east-1:000000000000:appbundle/" + bundleID
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources VALUES('appfabric','us-east-1','appBundle','','`+bundleID+`','`+bundleID+`','`+bundleARN+`','{"arn":"`+bundleARN+`"}','{}',1,1)`,
		`INSERT INTO aws_catalog_resources VALUES('appfabric','us-east-1','ingestion','`+bundleID+`','`+ingestionID+`','`+ingestionID+`','`+bundleARN+`/ingestion/`+ingestionID+`','{"arn":"`+bundleARN+`/ingestion/`+ingestionID+`","appBundleArn":"`+bundleARN+`","app":"my-custom-app","tenantId":"legacy","ingestionType":"auditLog","state":"disabled","createdAt":"2026-11-06T12:00:00Z","updatedAt":"2026-11-06T12:00:00Z"}','{}',2,1)`)
	read := func(h *harness) {
		t.Helper()
		got := afMap(afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil).body["ingestion"])
		if got["app"] != "my-custom-app" || got["state"] != "disabled" || got["arn"] != bundleARN+"/ingestion/"+ingestionID {
			t.Fatalf("previous ingestion %v", got)
		}
		if rows := afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions", nil).body["ingestions"].([]any); len(rows) != 1 {
			t.Fatalf("previous ingestions %v", rows)
		}
		expect(t, afRest(h, "GET", "/appbundles", nil), 200, "")
	}
	read(h)
	// New children are attached to the previous rows, and a restart keeps all.
	dest := afRest(h, "POST", "/appbundles/"+bundleID+"/ingestions/"+ingestionID+"/ingestiondestinations", afDestinationInput("bucket"))
	expect(t, dest, 201, "")
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	engine, err := New(h.db, h.engine.cfg, []*Service{appFabric})
	if err != nil {
		t.Fatal(err)
	}
	restarted := &harness{t: t, engine: engine, db: h.db, policy: h.policy, now: h.now}
	read(restarted)
	destID := afID(str(afMap(dest.body["ingestionDestination"])["arn"]))
	expect(t, afRest(restarted, "GET", "/appbundles/"+bundleID+"/ingestions/"+ingestionID+"/ingestiondestinations/"+destID, nil), 200, "")
	expect(t, afRest(restarted, "GET", "/appbundles/"+bundleID+"/appauthorizations/"+afID(str(auth["appAuthorizationArn"])), nil), 200, "")
	// The previous release stored no destination or authorization; start-up
	// stores no row of its own.
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='appfabric'").Scan(&n); err != nil || n != 4 {
		t.Fatalf("%d rows %v", n, err)
	}
}

func TestAppFabricDamagedRowsAreReported(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='not json' WHERE kind='appAuthorization'`)
	r := afRest(h, "GET", "/appbundles/"+bundleID+"/appauthorizations/"+afID(str(auth["appAuthorizationArn"])), nil)
	if r.status != 500 {
		t.Fatalf("damaged row: %d %s", r.status, r.raw)
	}
	var document string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='appAuthorization'").Scan(&document); err != nil || document != "not json" {
		t.Fatalf("damaged row was rewritten %q %v", document, err)
	}
}

// afRestart serves the same database with another authorizer, so a test can
// state an allow list or a prefix deny the way an IAM policy would.
func afRestart(h *harness, decide func(action, resource string) string) *harness {
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		return decide(action, resource), nil
	}
	engine, err := New(h.db, cfg, []*Service{appFabric})
	if err != nil {
		h.t.Fatal(err)
	}
	return &harness{t: h.t, engine: engine, db: h.db, policy: h.policy, now: h.now}
}

func TestAppFabricDenyOnAnAncestorStopsItsChildren(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	authID := afID(str(auth["appAuthorizationArn"]))
	ingestion := afIngestion(h, bundleID, "SLACK", "T2")
	ingestionARN, ingestionID := str(ingestion["arn"]), afID(str(ingestion["arn"]))
	destPath := "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/ingestiondestinations"
	created := afRest(h, "POST", destPath, afDestinationInput("bucket"))
	expect(t, created, 201, "")
	destID := afID(str(afMap(created.body["ingestionDestination"])["arn"]))
	destConfig := map[string]any{"destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"]}
	type operation struct {
		action string
		call   func() reply
	}
	operations := []operation{
		{"GetAppAuthorization", func() reply { return afRest(h, "GET", "/appbundles/"+bundleID+"/appauthorizations/"+authID, nil) }},
		{"UpdateAppAuthorization", func() reply {
			return afRest(h, "PATCH", "/appbundles/"+bundleID+"/appauthorizations/"+authID, map[string]any{"credential": afAPIKey})
		}},
		{"DeleteAppAuthorization", func() reply { return afRest(h, "DELETE", "/appbundles/"+bundleID+"/appauthorizations/"+authID, nil) }},
		{"GetIngestion", func() reply { return afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil) }},
		{"ListIngestions", func() reply { return afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions", nil) }},
		{"DeleteIngestion", func() reply { return afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+ingestionID, nil) }},
		{"GetIngestionDestination", func() reply { return afRest(h, "GET", destPath+"/"+destID, nil) }},
		{"ListIngestionDestinations", func() reply { return afRest(h, "GET", destPath, nil) }},
		{"CreateIngestionDestination", func() reply { return afRest(h, "POST", destPath, afDestinationInput("other-bucket")) }},
		{"UpdateIngestionDestination", func() reply { return afRest(h, "PATCH", destPath+"/"+destID, destConfig) }},
		{"DeleteIngestionDestination", func() reply { return afRest(h, "DELETE", destPath+"/"+destID, nil) }},
	}
	before := afRows(t, h)
	// A deny scoped to the bundle ARN reaches every operation below it; a deny
	// scoped to the ingestion ARN reaches the operations that name the ingestion.
	for _, scope := range []struct {
		resource string
		stopped  map[string]bool
	}{
		{bundle, map[string]bool{"GetAppAuthorization": true, "UpdateAppAuthorization": true, "DeleteAppAuthorization": true, "GetIngestion": true,
			"ListIngestions": true, "DeleteIngestion": true, "GetIngestionDestination": true, "ListIngestionDestinations": true,
			"CreateIngestionDestination": true, "UpdateIngestionDestination": true, "DeleteIngestionDestination": true}},
		{ingestionARN, map[string]bool{"GetIngestion": true, "DeleteIngestion": true, "GetIngestionDestination": true, "ListIngestionDestinations": true,
			"CreateIngestionDestination": true, "UpdateIngestionDestination": true, "DeleteIngestionDestination": true}},
	} {
		for _, op := range operations {
			writes := !strings.HasPrefix(op.action, "Get") && !strings.HasPrefix(op.action, "List")
			if writes && !scope.stopped[op.action] {
				continue // a permitted write would change the fixture
			}
			h.policy.deny = map[string]bool{"appfabric:" + op.action + " " + scope.resource: true}
			r := op.call()
			if scope.stopped[op.action] && (r.status != 403 || r.code() != "AccessDeniedException") {
				t.Fatalf("%s with a deny on %s: %d %s", op.action, scope.resource, r.status, r.raw)
			}
			if !scope.stopped[op.action] && r.status == 403 {
				t.Fatalf("%s must not name %s: %d %s", op.action, scope.resource, r.status, r.raw)
			}
			if afRows(t, h) != before {
				t.Fatalf("%s changed state", op.action)
			}
		}
	}
	h.policy.deny = map[string]bool{}

	// A missing parent is authorized before it is reported, with the real ancestor
	// in its ARN: a deny scoped to the bundle or to the missing ARN answers 403.
	missing := "33333333-3333-4333-8333-333333333333"
	missingBundle := "arn:aws:appfabric:us-east-1:" + afAccount + ":appbundle/" + missing
	missingIngestion := bundle + "/ingestion/" + missing
	for _, op := range []struct {
		action, path string
		body         any
	}{
		{"GetIngestionDestination", "/appbundles/" + missing + "/ingestions/" + ingestionID + "/ingestiondestinations/" + destID, nil},
		{"ListIngestionDestinations", "/appbundles/" + missing + "/ingestions/" + ingestionID + "/ingestiondestinations", nil},
	} {
		h.policy.deny = map[string]bool{"appfabric:" + op.action + " " + missingBundle: true}
		if r := afRest(h, "GET", op.path, nil); r.status != 403 {
			t.Fatalf("%s on a missing bundle with a scoped deny: %d %s", op.action, r.status, r.raw)
		}
		h.policy.deny = map[string]bool{}
		if r := afRest(h, "GET", op.path, nil); r.status != 404 {
			t.Fatalf("%s on a missing bundle: %d %s", op.action, r.status, r.raw)
		}
	}
	for _, scoped := range []string{bundle, missingIngestion} {
		h.policy.deny = map[string]bool{"appfabric:ListIngestionDestinations " + scoped: true}
		if r := afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+missing+"/ingestiondestinations", nil); r.status != 403 {
			t.Fatalf("a missing ingestion with a deny on %s: %d %s", scoped, r.status, r.raw)
		}
	}
	h.policy.deny = map[string]bool{}
	expect(t, afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+missing+"/ingestiondestinations", nil), 404, "ResourceNotFoundException")

	// An action-wide deny reaches a missing parent as well.
	for action, call := range map[string]func() reply{
		"GetIngestionDestination": func() reply {
			return afRest(h, "GET", "/appbundles/"+missing+"/ingestions/"+ingestionID+"/ingestiondestinations/"+destID, nil)
		},
		"CreateIngestionDestination": func() reply {
			return afRest(h, "POST", "/appbundles/"+missing+"/ingestions/"+ingestionID+"/ingestiondestinations", afDestinationInput("bucket"))
		},
		"UpdateIngestionDestination": func() reply {
			return afRest(h, "PATCH", "/appbundles/"+missing+"/ingestions/"+ingestionID+"/ingestiondestinations/"+destID, destConfig)
		},
	} {
		h.policy.deny = map[string]bool{"appfabric:" + action: true}
		if r := call(); r.status != 403 {
			t.Fatalf("%s on a missing bundle by a denied caller: %d %s", action, r.status, r.raw)
		}
	}
	h.policy.deny = map[string]bool{}
}

// A policy states ARN patterns. A missing ingestion must be matched by the same
// patterns as an existing one, so a policy cannot tell them apart.
func TestAppFabricMissingIngestionIsAuthorizedLikeAnExistingOne(t *testing.T) {
	h := newHarness(t, appFabric)
	bundle := afBundle(h)
	bundleID := afID(bundle)
	ingestion := afIngestion(h, bundleID, "SLACK", "T1")
	ingestionID := afID(str(ingestion["arn"]))
	missing := "33333333-3333-4333-8333-333333333333"
	list := func(h *harness, ingestion string) reply {
		return afRest(h, "GET", "/appbundles/"+bundleID+"/ingestions/"+ingestion+"/ingestiondestinations", nil)
	}
	// Allowed by exactly the bundle and what is below it: not found, not denied.
	allowed := afRestart(h, func(_, resource string) string {
		if resource == bundle || strings.HasPrefix(resource, bundle+"/") {
			return "allowed"
		}
		return "implicitDeny"
	})
	expect(t, list(allowed, ingestionID), 200, "")
	expect(t, list(allowed, missing), 404, "ResourceNotFoundException")
	// Denied for everything below the bundle's ingestions: both answer 403.
	denied := afRestart(h, func(_, resource string) string {
		if strings.HasPrefix(resource, bundle+"/ingestion/") {
			return "explicitDeny"
		}
		return "allowed"
	})
	expect(t, list(denied, ingestionID), 403, "AccessDeniedException")
	expect(t, list(denied, missing), 403, "AccessDeniedException")
}

func TestAppFabricTenantCannotMoveAwayFromAnIngestion(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	auth := afAuthorization(h, bundleID, "SLACK", "T1")
	authID := afID(str(auth["appAuthorizationArn"]))
	ingestion := afIngestion(h, bundleID, "SLACK", "T1")
	path := "/appbundles/" + bundleID + "/appauthorizations/" + authID
	move := map[string]any{"tenant": map[string]any{"tenantIdentifier": "T9", "tenantDisplayName": "nine"}}
	state := func() string {
		var s string
		if err := h.db.QueryRow("SELECT group_concat(document||generation) FROM aws_catalog_resources").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := state()
	expect(t, afRest(h, "PATCH", path, move), 400, "ValidationException")
	if state() != before {
		t.Fatal("a refused tenant move changed state")
	}
	// The display name alone may change while the identifier stays.
	expect(t, afRest(h, "PATCH", path, map[string]any{"tenant": map[string]any{"tenantIdentifier": "T1", "tenantDisplayName": "renamed"}}), 200, "")
	// The authorization is still held by the ingestion.
	expect(t, afRest(h, "DELETE", path, nil), 400, "ValidationException")
	expect(t, afRest(h, "DELETE", "/appbundles/"+bundleID+"/ingestions/"+afID(str(ingestion["arn"])), nil), 204, "")
	expect(t, afRest(h, "PATCH", path, move), 200, "")
	expect(t, afRest(h, "DELETE", path, nil), 204, "")
}

func TestAppFabricQuotaCountsTheRegionAcrossBundles(t *testing.T) {
	h := newHarness(t, appFabric)
	one, two := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	for i, id := range []string{one, two} {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('appfabric','us-east-1','appBundle','','%[1]s','%[1]s','arn:aws:appfabric:us-east-1:000000000000:appbundle/%[1]s','{"arn":"arn:aws:appfabric:us-east-1:000000000000:appbundle/%[1]s"}','{}',%[2]d,1)`, id, i+1))
	}
	for i := 0; i < appFabricIngestionQuota; i++ {
		afIngestion(h, one, "SLACK", fmt.Sprintf("T%d", i))
	}
	expect(t, afRest(h, "POST", "/appbundles/"+two+"/ingestions", map[string]any{"app": "SLACK", "tenantId": "x", "ingestionType": "auditLog"}), 402, "ServiceQuotaExceededException")
	for i := 0; i < appFabricAuthorizationQuota; i++ {
		afAuthorization(h, one, "SLACK", fmt.Sprintf("T%d", i))
	}
	r := afRest(h, "POST", "/appbundles/"+two+"/appauthorizations", map[string]any{"app": "SLACK", "authType": "apiKey", "credential": afAPIKey,
		"tenant": map[string]any{"tenantIdentifier": "x", "tenantDisplayName": "x"}})
	expect(t, r, 402, "ServiceQuotaExceededException")
	// Another Region has its own count.
	expect(t, afCall(h, "ap-northeast-1", "POST", "/appbundles", map[string]any{}), 201, "")
}

// A deny on a child resource type refuses a request whether or not its parent
// exists: with the bundle or the ingestion missing, the ARNs that the request
// names below it (the ingestion and the target, built from the identifiers in
// the path) are authorized before the not-found answer, as for an existing chain.
func TestAppFabricMissingParentIsAuthorizedOnTheNamedChildARNs(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleID := afID(afBundle(h))
	authID := afID(str(afAuthorization(h, bundleID, "SLACK", "T1")["appAuthorizationArn"]))
	ingestionID := afID(str(afIngestion(h, bundleID, "SLACK", "T2")["arn"]))
	destinations := "/appbundles/" + bundleID + "/ingestions/" + ingestionID + "/ingestiondestinations"
	created := afRest(h, "POST", destinations, afDestinationInput("bucket"))
	expect(t, created, 201, "")
	destID := afID(str(afMap(created.body["ingestionDestination"])["arn"]))
	missing := "33333333-3333-4333-8333-333333333333"
	before := afRows(t, h)
	authorize := func(deny string) {
		statements := []any{map[string]any{"Effect": "Allow", "Action": "appfabric:*", "Resource": "*"}}
		if deny != "" {
			statements = append(statements, map[string]any{"Effect": "Deny", "Action": "appfabric:*", "Resource": "arn:aws:appfabric:*:*:appbundle/*/" + deny + "/*"})
		}
		document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
		policy, err := core.ParsePolicy(document)
		if err != nil {
			t.Fatal(err)
		}
		h.engine.cfg.Authorize = func(_ context.Context, _, action, target string) (string, error) {
			return core.Evaluate(policy, action, target), nil
		}
	}
	type call struct {
		action, method string
		body           any
		path           func(bundle, ingestion string) string
	}
	destConfig := map[string]any{"destinationConfiguration": afDestinationInput("bucket")["destinationConfiguration"]}
	authorization := func(b, _ string) string { return "/appbundles/" + b + "/appauthorizations/" + authID }
	ingestion := func(b, _ string) string { return "/appbundles/" + b + "/ingestions/" + ingestionID }
	destination := func(b, i string) string {
		return "/appbundles/" + b + "/ingestions/" + i + "/ingestiondestinations/" + destID
	}
	destinationList := func(b, i string) string { return "/appbundles/" + b + "/ingestions/" + i + "/ingestiondestinations" }
	for _, scope := range []struct {
		deny  string
		calls []call
	}{
		{"appauthorization", []call{
			{"GetAppAuthorization", "GET", nil, authorization},
			{"UpdateAppAuthorization", "PATCH", map[string]any{"credential": afAPIKey}, authorization},
			{"DeleteAppAuthorization", "DELETE", nil, authorization},
		}},
		{"ingestion", []call{
			{"GetIngestion", "GET", nil, ingestion},
			{"DeleteIngestion", "DELETE", nil, ingestion},
			{"ListIngestionDestinations", "GET", nil, destinationList},
			{"CreateIngestionDestination", "POST", afDestinationInput("other-bucket"), destinationList},
			{"GetIngestionDestination", "GET", nil, destination},
		}},
		{"ingestiondestination", []call{
			{"GetIngestionDestination", "GET", nil, destination},
			{"UpdateIngestionDestination", "PATCH", destConfig, destination},
			{"DeleteIngestionDestination", "DELETE", nil, destination},
		}},
	} {
		for _, c := range scope.calls {
			paths := map[string]string{"existing": c.path(bundleID, ingestionID), "missing bundle": c.path(missing, ingestionID)}
			if strings.Contains(c.action, "Destination") {
				paths["missing ingestion"] = c.path(bundleID, missing)
			}
			for name, path := range paths {
				authorize(scope.deny)
				if r := afRest(h, c.method, path, c.body); r.status != 403 || r.code() != "AccessDeniedException" {
					t.Fatalf("%s (%s) with a deny on %s/*: %d %s", c.action, name, scope.deny, r.status, r.raw)
				}
				if afRows(t, h) != before {
					t.Fatalf("%s (%s) changed state", c.action, name)
				}
				if name == "existing" {
					continue
				}
				// Without the deny the same request is answered as not found
				// (CreateIngestionDestination declares no ResourceNotFoundException).
				authorize("")
				if c.action == "CreateIngestionDestination" {
					expect(t, afRest(h, c.method, path, c.body), 400, "ValidationException")
				} else {
					expect(t, afRest(h, c.method, path, c.body), 404, "ResourceNotFoundException")
				}
			}
		}
	}
}

// A bundle or ingestion named by its ARN is authorized on that ARN whether or
// not it exists, so a deny on the ARN refuses a missing resource with 403 as
// it refuses an existing one, before the not-found answer.
func TestAppFabricMissingParentNamedByARNIsAuthorizedOnThatARN(t *testing.T) {
	h := newHarness(t, appFabric)
	bundleARN := afBundle(h)
	bundleID := afID(bundleARN)
	authID := afID(str(afAuthorization(h, bundleID, "SLACK", "T1")["appAuthorizationArn"]))
	ingestionARN := str(afIngestion(h, bundleID, "SLACK", "T2")["arn"])
	ingestionID := afID(ingestionARN)
	missing := "33333333-3333-4333-8333-333333333333"
	missingBundleARN := strings.Replace(bundleARN, bundleID, missing, 1)
	missingIngestionARN := strings.Replace(ingestionARN, ingestionID, missing, 1)
	before := afRows(t, h)
	authorize := func(deny string) {
		statements := []any{map[string]any{"Effect": "Allow", "Action": "appfabric:*", "Resource": "*"}}
		if deny != "" {
			statements = append(statements, map[string]any{"Effect": "Deny", "Action": "appfabric:*", "Resource": deny})
		}
		document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
		policy, err := core.ParsePolicy(document)
		if err != nil {
			t.Fatal(err)
		}
		h.engine.cfg.Authorize = func(_ context.Context, _, action, target string) (string, error) {
			return core.Evaluate(policy, action, target), nil
		}
	}
	type call struct {
		action, method string
		body           any
		path           func(bundle, ingestion string) string
	}
	b := func(bundle string) string { return "/appbundles/" + url.PathEscape(bundle) }
	bundleCalls := []call{
		{"GetAppAuthorization", "GET", nil, func(x, _ string) string { return b(x) + "/appauthorizations/" + authID }},
		{"ListAppAuthorizations", "GET", nil, func(x, _ string) string { return b(x) + "/appauthorizations" }},
		{"CreateIngestion", "POST", map[string]any{"app": "SLACK", "tenantId": "T3", "ingestionType": "auditLog"}, func(x, _ string) string { return b(x) + "/ingestions" }},
		{"ListIngestions", "GET", nil, func(x, _ string) string { return b(x) + "/ingestions" }},
		{"GetIngestion", "GET", nil, func(x, _ string) string { return b(x) + "/ingestions/" + ingestionID }},
		{"ListIngestionDestinations", "GET", nil, func(x, i string) string { return b(x) + "/ingestions/" + url.PathEscape(i) + "/ingestiondestinations" }},
	}
	for _, scope := range []struct {
		name, existing, missing string
		calls                   []call
		path                    func(c call, arn string) string
	}{
		{"bundle", bundleARN, missingBundleARN, bundleCalls, func(c call, arn string) string { return c.path(arn, ingestionID) }},
		{"ingestion", ingestionARN, missingIngestionARN, []call{
			{"ListIngestionDestinations", "GET", nil, func(x, i string) string { return b(x) + "/ingestions/" + url.PathEscape(i) + "/ingestiondestinations" }},
			{"GetIngestionDestination", "GET", nil, func(x, i string) string {
				return b(x) + "/ingestions/" + url.PathEscape(i) + "/ingestiondestinations/" + missing
			}},
		}, func(c call, arn string) string { return c.path(bundleID, arn) }},
	} {
		for _, c := range scope.calls {
			for _, arn := range []string{scope.existing, scope.missing} {
				authorize(arn)
				if r := afRest(h, c.method, scope.path(c, arn), c.body); r.status != 403 || r.code() != "AccessDeniedException" {
					t.Fatalf("%s with the %s named by %s and a deny on that ARN: %d %s", c.action, scope.name, arn, r.status, r.raw)
				}
				if afRows(t, h) != before {
					t.Fatalf("%s changed state", c.action)
				}
			}
			// Without the deny the missing resource is answered as not found
			// (CreateIngestion declares no ResourceNotFoundException).
			authorize("")
			if c.action == "CreateIngestion" {
				expect(t, afRest(h, c.method, scope.path(c, scope.missing), c.body), 400, "ValidationException")
			} else {
				expect(t, afRest(h, c.method, scope.path(c, scope.missing), c.body), 404, "ResourceNotFoundException")
			}
		}
	}
}
