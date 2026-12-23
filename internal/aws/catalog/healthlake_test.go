package catalog

import (
	"context"
	"database/sql"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fhir sends one signed request to the endpoint of a data store.
func (h *harness) fhir(method, endpoint, path, body string, header ...string) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, strings.TrimPrefix(endpoint, "http://127.0.0.1:4510")+path, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	sign(req, "healthlake", "us-east-1")
	return h.do(req)
}

// TestHealthLakeServesFHIRAndRunsJobs follows synthetic resources from the
// FHIR endpoint through an export and an import into a second data store.
func TestHealthLakeServesFHIRAndRunsJobs(t *testing.T) {
	h := newHarness(t, healthLake)
	h.ctx = context.WithValue(context.Background(), http.LocalAddrContextKey, csLoopback)
	s3 := &miFakeS3{buckets: map[string]string{"records": "us-east-1"}, objects: map[string][]byte{}, trusted: true, denied: map[string]bool{}}
	h.engine.cfg.HealthLakeS3 = s3.bridge()
	h.engine.cfg.KMSKey = func(context.Context, *sql.Tx, string, string) (string, bool, bool, error) {
		return "arn:key", true, true, nil
	}
	var ids, ends [2]string
	for i := range ids {
		created := h.json1("healthlake", "CreateFHIRDatastore", map[string]any{"DatastoreTypeVersion": "R4"})
		ids[i], ends[i] = str(created.body["DatastoreId"]), str(created.body["DatastoreEndpoint"])
	}
	// A denial has the status the API reference gives it for the operation.
	h.policy.deny["healthlake:CreateFHIRDatastore"], h.policy.deny["healthlake:ListFHIRDatastores"] = true, true
	expect(t, h.json1("healthlake", "CreateFHIRDatastore", map[string]any{"DatastoreTypeVersion": "R4"}), 400, "AccessDeniedException")
	expect(t, h.json1("healthlake", "ListFHIRDatastores", map[string]any{}), 403, "AccessDeniedException")
	from := ends[0]
	expect(t, h.fhir("GET", from, "Patient", ""), 409, "")
	h.now = h.now.Add(healthLakeActiveAfter)

	// The narrative would not fit if its markup were stored escaped.
	patient := `{"resourceType":"Patient","id":"p1","text":{"status":"generated","div":"` + strings.Repeat("<i>&amp;</i>", 2600) + `"},"name":[{"family":"Synthetic","given":["Ana"]}],"birthDate":"1992-02-10","active":true}`
	observation := `{"resourceType":"Observation","status":"final","code":{"coding":[{"system":"http://loinc.org","code":"8867-4"}]},"subject":{"reference":"Patient/p1"},"effectiveDateTime":"2026-01-02T03:04:05Z","valueQuantity":{"value":72.50}}`
	first := h.fhir("PUT", from, "Patient/p1", patient, "If-None-Match", "*")
	expect(t, first, 201, "")
	if first.header.Get("ETag") != `W/"1"` || first.header.Get("Location") != from+"Patient/p1/_history/1" {
		t.Fatalf("created %v", first.header)
	}
	expect(t, h.fhir("PUT", from, "Patient/p1", first.raw, "If-Match", `W/"1"`), 200, "")
	expect(t, h.fhir("PUT", from, "Patient/p1", patient, "If-Match", `W/"1"`), 412, "")
	created := h.fhir("POST", from, "Observation", observation)
	expect(t, created, 201, "")
	if !strings.Contains(created.raw, "72.50") {
		t.Fatalf("a decimal keeps its precision: %s", created.raw)
	}
	group := `{"resourceType":"Observation","status":"final","code":{"text":"pulse"},"subject":{"reference":"Group/g1"}}`
	expect(t, h.fhir("POST", from, "Observation", group), 201, "")

	for query, found := range map[string]int{
		"Patient?name=syn&birthdate=1992": 1, "Patient?family:exact=synthetic": 0, "Patient?active=true&gender:missing=true": 1, "Patient?birthdate=gt1992-02-10": 0,
		"Observation?code=http://loinc.org|8867-4&patient=p1": 1, "Observation?code=other,8867-4&date=ge2026-01-02&date=lt2026-01-03": 1,
		"Observation?code:not=8867-4": 1, "Observation?subject=Group/p1": 0, "Observation?encounter=p1": 0, "Observation?_lastUpdated=sa2026-01-01": 2,
		"Observation?patient:missing=true&subject=Group/g1": 1, "Observation?patient:missing=false": 1, "Observation?code:missing=true": 0,
	} {
		bundle := h.fhir("GET", from, query+"&_total=accurate", "")
		if entries, _ := bundle.body["entry"].([]any); bundle.status != 200 || len(entries) != found || num(bundle.body["total"]) != num(found) {
			t.Fatalf("%s: %s", query, bundle.raw)
		}
	}
	form := []string{"Content-Type", "application/x-www-form-urlencoded"}
	if r := h.fhir("POST", from, "Patient/_search", "_id=p1", form...); r.status != 200 || !strings.Contains(r.raw, from+`Patient?_id=p1"`) {
		t.Fatalf("a search with POST links to the search with GET: %s", r.raw)
	}

	// What is outside the subset is refused, never ignored.
	for _, c := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "Patient?phone=1", "", 400}, {"GET", "Patient?name:text=a", "", 400}, {"GET", "Observation?date=ap2026", "", 400}, {"GET", "Patient?_count=101", "", 400},
		{"GET", "Medication", "", 501}, {"GET", "Patient/p1/_history/1", "", 501}, {"DELETE", "Patient?name=syn", "", 501}, {"POST", "Patient", observation, 400},
		{"POST", "Patient", `{"resourceType":"Patient","nickname":"x"}`, 400}, {"POST", "Patient", `{"resourceType":"Patient","gender":"x"}`, 400},
		{"POST", "Patient", `{"resourceType":"Patient","deceasedBoolean":true,"deceasedDateTime":"2026"}`, 400}, {"POST", "Encounter", `{"resourceType":"Encounter","status":"planned"}`, 400},
		{"POST", "Patient", `{"resourceType":"Patient","meta":{"profile":["http://example.org/p"]}}`, 400}, {"PUT", "Patient/p2", patient, 400},
		{"POST", "Patient", `{"resourceType":"Patient","language":"` + strings.Repeat("a", healthLakeResourceBytes) + `"}`, 413},
	} {
		if r := h.fhir(c.method, from, c.path, c.body); r.status != c.status || r.body["resourceType"] != "OperationOutcome" {
			t.Fatalf("%s %s %s: %d %s", c.method, c.path, c.body, r.status, r.raw)
		}
	}
	arn := "arn:aws:healthlake:us-east-1:000000000000:datastore/fhir/" + ids[0]
	h.policy.deny["healthlake:ReadResource "+arn] = true
	expect(t, h.fhir("GET", from, "Patient/p1", ""), 403, "AccessDeniedException")
	delete(h.policy.deny, "healthlake:ReadResource "+arn)

	job := func(op, store string, more map[string]any) string {
		more["DatastoreId"], more["DataAccessRoleArn"] = store, miRole
		started := h.json1("healthlake", "Start"+op, more)
		expect(t, started, 200, "")
		if more["ClientToken"] != nil {
			if again := h.json1("healthlake", "Start"+op, more); again.raw != started.raw {
				t.Fatalf("replay %s", again.raw)
			}
		}
		return h.json1("healthlake", "Describe"+op, map[string]any{"DatastoreId": store, "JobId": started.body["JobId"]}).raw
	}
	output := map[string]any{"S3Configuration": map[string]any{"S3Uri": "s3://records/out", "KmsKeyId": "k"}}
	if raw := job("FHIRExportJob", ids[0], map[string]any{"OutputDataConfig": output, "ClientToken": "t"}); !strings.Contains(raw, `"COMPLETED"`) || len(s3.objects) != 2 {
		t.Fatalf("export %s wrote %d objects", raw, len(s3.objects))
	}
	exported := maps.Clone(s3.objects)
	clear(s3.objects)
	blank := strings.Repeat("\n", 1<<16)
	for key, data := range exported {
		s3.objects["records/in/"+key[strings.LastIndex(key, "/")+1:]] = []byte(blank + string(data) + `{"resourceType":"Patient"}`)
	}
	load := map[string]any{"InputDataConfig": map[string]any{"S3Uri": "s3://records/in/"}, "JobOutputDataConfig": output}
	s3.denied["s3:PutObject"] = true
	if raw := job("FHIRImportJob", ids[1], load); !strings.Contains(raw, `"FAILED"`) || h.fhir("GET", ends[1], "Patient/p1", "").status != 404 {
		t.Fatalf("a failed import leaves nothing: %s", raw)
	}
	delete(s3.denied, "s3:PutObject")
	raw := job("FHIRImportJob", ids[1], load)
	if !strings.Contains(raw, `"COMPLETED_WITH_ERRORS"`) || !strings.Contains(raw, `"TotalNumberOfResourcesImported":3`) || len(s3.objects) != 7 {
		t.Fatalf("import %s left %d objects", raw, len(s3.objects))
	}
	var refused string
	for key, data := range s3.objects {
		if strings.HasSuffix(key, "/FAILURE/Patient-0.ndjson") {
			refused = string(data)
		}
	}
	if !strings.HasSuffix(refused, `"lineId":65538}`+"\n") {
		t.Fatalf("blank lines count in the line number: %s", refused)
	}
	expect(t, h.fhir("DELETE", ends[1], "Patient/p1", ""), 204, "")
	expect(t, h.fhir("GET", ends[1], "Patient/p1", ""), 410, "")
	expect(t, h.json1("healthlake", "DeleteFHIRDatastore", map[string]any{"DatastoreId": ids[1]}), 200, "")
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_healthlake_resources").Scan(&left); err != nil || left != 3 {
		t.Fatalf("a deleted data store takes its resources with it: %d %v", left, err)
	}
}
