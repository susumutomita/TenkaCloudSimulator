package catalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const miRole = "arn:aws:iam::000000000000:role/imaging"

// miFakeS3 is an in-memory stand-in for the local S3 bridge.
type miFakeS3 struct {
	mu       sync.Mutex
	buckets  map[string]string // bucket -> Region
	objects  map[string][]byte // bucket/key -> data
	trusted  bool
	denied   map[string]bool // "action resource" or "action"
	refuse   bool            // Write answers ErrMedicalImagingStorage
	failList bool
}

func (f *miFakeS3) bridge() *MedicalImagingObjects {
	return &MedicalImagingObjects{
		Role: func(_ context.Context, _ *sql.Tx, arn string) (func(string, string) bool, error) {
			if !f.trusted || arn != miRole {
				return nil, ErrMedicalImagingRole
			}
			return func(action, resource string) bool { return !f.denied[action] && !f.denied[action+" "+resource] }, nil
		},
		Bucket: func(_ context.Context, _ *sql.Tx, bucket, region string) error {
			if f.buckets[bucket] != region {
				return ErrMedicalImagingBucket
			}
			return nil
		},
		List: func(_ context.Context, _ *sql.Tx, bucket, prefix string, limit int) ([]MedicalImagingObject, error) {
			if f.failList {
				return nil, fmt.Errorf("injected list failure")
			}
			var keys []string
			for k := range f.objects {
				if strings.HasPrefix(k, bucket+"/"+prefix) {
					keys = append(keys, strings.TrimPrefix(k, bucket+"/"))
				}
			}
			sort.Strings(keys)
			var out []MedicalImagingObject
			for _, k := range keys {
				if len(out) > limit {
					break
				}
				out = append(out, MedicalImagingObject{Key: k, Data: f.objects[bucket+"/"+k]})
			}
			return out, nil
		},
		Write: func(_ context.Context, _ *sql.Tx, bucket, key, _ string, data []byte) error {
			if f.refuse {
				return ErrMedicalImagingStorage
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.objects[bucket+"/"+key] = data
			return nil
		},
	}
}

type miHarness struct {
	*harness
	s3        *miFakeS3
	decisions map[string]string
	calls     []string
	// onAuthorize runs during an authorization, as another request would.
	onAuthorize func(action, resource string)
	noBridge    bool
}

func newMIHarness(t *testing.T) *miHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &miHarness{harness: &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}},
		now: time.Date(2026, 11, 6, 12, 0, 0, 250_000_000, time.UTC)}, decisions: map[string]string{},
		s3: &miFakeS3{buckets: map[string]string{"dicom-in": "us-east-1", "dicom-out": "us-east-1", "west-in": "us-west-2"}, objects: map[string][]byte{}, trusted: true, denied: map[string]bool{}}}
	h.start()
	return h
}

func (h *miHarness) start() {
	h.t.Helper()
	authorize := func(_ context.Context, _, action, resource string) (string, error) {
		h.calls = append(h.calls, action+" "+resource)
		if h.onAuthorize != nil {
			h.onAuthorize(action, resource)
		}
		if d, ok := h.decisions[action+" "+resource]; ok {
			return d, nil
		}
		if d, ok := h.decisions[action]; ok {
			return d, nil
		}
		return "allowed", nil
	}
	bridge := h.s3.bridge()
	if h.noBridge {
		bridge = nil
	}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "us-west-2", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: authorize, Now: func() time.Time { return h.now }, MedicalImagingS3: bridge}, []*Service{healthImaging})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

func (h *miHarness) call(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if m, ok := input.(map[string]any); input != nil && (!ok || m != nil) {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "medical-imaging", region)
	return h.do(req)
}

func (h *miHarness) ok(r reply, status int) reply {
	h.t.Helper()
	if r.status != status {
		h.t.Fatalf("want %d, got %d %s", status, r.status, r.raw)
	}
	return r
}

func (h *miHarness) fail(r reply, status int, code string) {
	h.t.Helper()
	if r.status != status || r.code() != code {
		h.t.Fatalf("want %d %s, got %d %s", status, code, r.status, r.raw)
	}
	if testing.Verbose() {
		h.t.Logf("refusal: %s", r.raw)
	}
}

// activeDatastore creates a data store and moves the clock past CREATING.
func (h *miHarness) activeDatastore(name string) string {
	h.t.Helper()
	r := h.ok(h.call("us-east-1", "POST", "/datastore", map[string]any{"datastoreName": name, "clientToken": name}), 200)
	h.now = h.now.Add(miActiveAfter)
	return r.body["datastoreId"].(string)
}

func (h *miHarness) put(key string, data []byte) { h.s3.objects["dicom-in/"+key] = data }

func (h *miHarness) startJob(datastore, prefix, token string) reply {
	h.t.Helper()
	return h.call("us-east-1", "POST", "/startDICOMImportJob/datastore/"+datastore, map[string]any{"jobName": "job-" + token,
		"dataAccessRoleArn": miRole, "clientToken": token, "inputS3Uri": "s3://dicom-in/" + prefix, "outputS3Uri": "s3://dicom-out/results/"})
}

func (h *miHarness) job(datastore, id string) map[string]any {
	h.t.Helper()
	return h.ok(h.call("us-east-1", "GET", "/getDICOMImportJob/datastore/"+datastore+"/job/"+id, nil), 200).body["jobProperties"].(map[string]any)
}

func (h *miHarness) search(datastore string, criteria map[string]any) []any {
	h.t.Helper()
	// searchCriteria is the request payload.
	in := criteria
	if in == nil {
		in = map[string]any{}
	}
	return h.ok(h.call("us-east-1", "POST", "/datastore/"+datastore+"/searchImageSets", in), 200).body["imageSetsMetadataSummaries"].([]any)
}

func (h *miHarness) metadata(datastore, imageSet, version string) map[string]any {
	h.t.Helper()
	path := "/datastore/" + datastore + "/imageSet/" + imageSet + "/getImageSetMetadata"
	if version != "" {
		path += "?version=" + version
	}
	req := httptest.NewRequest("POST", path, nil)
	sign(req, "medical-imaging", "us-east-1")
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, req)
	if recorder.Code != 200 || recorder.Header().Get("Content-Encoding") != "gzip" || recorder.Header().Get("Content-Type") != "application/json" {
		h.t.Fatalf("metadata: %d %v %s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	zr, err := gzip.NewReader(recorder.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		h.t.Fatal(err)
	}
	return doc
}

func (h *miHarness) state() string {
	h.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT kind, id, generation, document FROM aws_catalog_resources ORDER BY seq",
		"SELECT id, status FROM aws_mi_jobs ORDER BY seq", "SELECT arn, version, metadata FROM aws_mi_versions ORDER BY arn, version"} {
		rows, err := h.db.Query(query)
		if err != nil {
			h.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			_ = rows.Scan(ptrs...)
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	// The fake S3 writes outside the transaction (the real bridge writes in
	// it), so objects are compared by the tests that need them.
	return out.String()
}

func TestMedicalImagingDatastoreStatusIsEvaluatedOnRead(t *testing.T) {
	h := newMIHarness(t)
	created := h.ok(h.call("us-east-1", "POST", "/datastore", map[string]any{"datastoreName": "ds", "clientToken": "c"}), 200)
	id := created.body["datastoreId"].(string)
	if created.body["datastoreStatus"] != "CREATING" {
		t.Fatal(created.raw)
	}
	status := func() string {
		return h.ok(h.call("us-east-1", "GET", "/datastore/"+id, nil), 200).body["datastoreProperties"].(map[string]any)["datastoreStatus"].(string)
	}
	if status() != "CREATING" {
		t.Fatal("a new data store reads CREATING")
	}
	// An import into a CREATING data store is a conflict.
	h.fail(h.startJob(id, "", "early"), 409, "ConflictException")
	h.now = h.now.Add(miActiveAfter - time.Millisecond)
	if status() != "CREATING" {
		t.Fatal("still CREATING just before the delay")
	}
	h.now = h.now.Add(time.Millisecond)
	if status() != "ACTIVE" {
		t.Fatal("ACTIVE after the delay")
	}
	listed := h.ok(h.call("us-east-1", "GET", "/datastore?datastoreStatus=ACTIVE", nil), 200).body["datastoreSummaries"].([]any)
	if len(listed) != 1 {
		t.Fatalf("list by the evaluated status: %v", listed)
	}
	// The previous release stored data stores that stayed CREATING; they read ACTIVE now.
	h.start()
	if status() != "ACTIVE" {
		t.Fatal("restart")
	}
}

func TestMedicalImagingImportCreatesImageSetsAndResultFiles(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("imports")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	h.put("in/b.dcm", miP10(miImplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.2")...))
	h.put("in/c.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.2", "1.2.3.2.1", miStr(0x00081030, "LO", "SECOND"))...))
	h.put("in/notes.txt", []byte("not DICOM"))
	h.put("in/folder/", nil)
	h.put("other/x.dcm", miP10(miExplicitLE, miBasic("9.9", "9.9.1", "9.9.1.1")...))
	started := h.ok(h.startJob(ds, "in/", "first"), 200)
	if started.body["jobStatus"] != "SUBMITTED" {
		t.Fatal(started.raw)
	}
	jobID := started.body["jobId"].(string)
	job := h.job(ds, jobID)
	if job["jobStatus"] != "COMPLETED" || job["jobName"] != "job-first" || job["inputS3Uri"] != "s3://dicom-in/in/" {
		t.Fatalf("job: %v", job)
	}
	prefix := "dicom-out/results/" + ds + "-DicomImport-" + jobID + "/"
	var manifest map[string]any
	if err := json.Unmarshal(h.s3.objects[prefix+"job-output-manifest.json"], &manifest); err != nil {
		t.Fatalf("manifest: %v %v", err, h.s3.objects)
	}
	summary := manifest["jobSummary"].(map[string]any)
	if summary["numberOfScannedFiles"] != float64(4) || summary["numberOfImportedFiles"] != float64(3) || summary["numberOfFilesWithCustomerError"] != float64(1) ||
		summary["numberOfGeneratedImageSets"] != float64(2) {
		t.Fatalf("manifest: %v", summary)
	}
	success := strings.Split(strings.TrimSpace(string(h.s3.objects[prefix+"SUCCESS/success.ndjson"])), "\n")
	failure := string(h.s3.objects[prefix+"FAILURE/failure.ndjson"])
	if len(success) != 3 || !strings.Contains(failure, `"inputFile":"in/notes.txt"`) || !strings.Contains(failure, "DICM prefix") {
		t.Fatalf("success %v failure %s", success, failure)
	}
	sets := h.search(ds, nil)
	if len(sets) != 2 {
		t.Fatalf("image sets: %v", sets)
	}
	// The image set of series 1.2.3.1 holds both instances.
	var first string
	for _, s := range sets {
		item := s.(map[string]any)
		tags := item["DICOMTags"].(map[string]any)
		if tags["DICOMSeriesInstanceUID"] == "1.2.3.1" {
			first = item["imageSetId"].(string)
			if tags["DICOMPatientId"] != "SYN-001" || tags["DICOMSeriesModality"] != "CT" || tags["DICOMSeriesNumber"] != json.Number("3") || item["isPrimary"] != true || item["version"] != json.Number("1") {
				t.Fatalf("summary: %v", item)
			}
		}
	}
	meta := h.metadata(ds, first, "")
	instances := meta["Study"].(map[string]any)["Series"].(map[string]any)["1.2.3.1"].(map[string]any)["Instances"].(map[string]any)
	if meta["SchemaVersion"] != "1.1" || meta["DatastoreID"] != ds || meta["ImageSetID"] != first || len(instances) != 2 ||
		meta["Patient"].(map[string]any)["DICOM"].(map[string]any)["PatientName"] != "SYNTHETIC^ONE" ||
		instances["1.2.3.1.1"].(map[string]any)["DICOM"].(map[string]any)["Rows"] != float64(4) {
		t.Fatalf("metadata: %v", meta)
	}
	got := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+first+"/getImageSet", nil), 200).body
	if got["versionId"] != "1" || got["imageSetState"] != "ACTIVE" || got["imageSetWorkflowStatus"] != "IMPORTED" || got["isPrimary"] != true ||
		got["imageSetArn"] != "arn:aws:medical-imaging:us-east-1:000000000000:datastore/"+ds+"/imageset/"+first {
		t.Fatalf("image set: %v", got)
	}
	if _, ok := got["createdAt"].(json.Number); !ok {
		t.Fatalf("createdAt is epoch seconds on the wire: %s", got)
	}

	// The same token answers the first job; other parameters are a conflict.
	again := h.ok(h.startJob(ds, "in/", "first"), 200)
	if again.body["jobId"] != jobID || len(h.search(ds, nil)) != 2 {
		t.Fatalf("token replay: %s", again.raw)
	}
	h.fail(h.startJob(ds, "other/", "first"), 409, "ConflictException")

	// Re-importing an instance adds a version to the primary image set.
	h.put("in2/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.3")...))
	h.ok(h.startJob(ds, "in2/", "second"), 200)
	versions := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+first+"/listImageSetVersions", nil), 200).body["imageSetPropertiesList"].([]any)
	if len(versions) != 2 || versions[0].(map[string]any)["versionId"] != "2" {
		t.Fatalf("versions: %v", versions)
	}
	if n := len(h.metadata(ds, first, "")["Study"].(map[string]any)["Series"].(map[string]any)["1.2.3.1"].(map[string]any)["Instances"].(map[string]any)); n != 3 {
		t.Fatalf("version 2 holds three instances, got %d", n)
	}
	if n := len(h.metadata(ds, first, "1")["Study"].(map[string]any)["Series"].(map[string]any)["1.2.3.1"].(map[string]any)["Instances"].(map[string]any)); n != 2 {
		t.Fatalf("version 1 keeps two instances, got %d", n)
	}

	// An instance of the same series with another patient becomes a non-primary image set.
	conflicting := miBasic("1.2.3", "1.2.3.1", "1.2.3.1.4")
	conflicting[4] = miStr(0x00100020, "LO", "SYN-002")
	h.put("in3/a.dcm", miP10(miExplicitLE, conflicting...))
	h.ok(h.startJob(ds, "in3/", "third"), 200)
	primary := h.search(ds, map[string]any{"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{"isPrimary": false}}}}})
	if len(primary) != 1 || primary[0].(map[string]any)["DICOMTags"].(map[string]any)["DICOMPatientId"] != "SYN-002" {
		t.Fatalf("non-primary: %v", primary)
	}
	// Restart keeps image sets, versions and jobs.
	h.start()
	if len(h.search(ds, nil)) != 3 || h.job(ds, jobID)["jobStatus"] != "COMPLETED" {
		t.Fatal("restart")
	}
}

func TestMedicalImagingJobFailuresWriteNothing(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("failures")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	cases := []struct {
		name    string
		setup   func()
		input   string
		message string
	}{
		{"untrusted role", func() { h.s3.trusted = false }, "s3://dicom-in/in/", "trusts medical-imaging"},
		{"missing input bucket", nil, "s3://missing-bucket/in/", "missing-bucket does not exist"},
		{"bucket in another Region", nil, "s3://west-in/in/", "west-in does not exist in us-east-1"},
		{"list denied", func() { h.s3.denied["s3:ListBucket"] = true }, "s3://dicom-in/in/", "may not list"},
		{"read denied", func() { h.s3.denied["s3:GetObject"] = true }, "s3://dicom-in/in/", "may not read"},
		{"write denied", func() { h.s3.denied["s3:PutObject"] = true }, "s3://dicom-in/in/", "may not write"},
		{"store refuses", func() { h.s3.refuse = true }, "s3://dicom-in/in/", "refused the job output"},
	}
	for i, c := range cases {
		h.s3.trusted, h.s3.refuse, h.s3.denied = true, false, map[string]bool{}
		if c.setup != nil {
			c.setup()
		}
		objects := len(h.s3.objects)
		r := h.ok(h.call("us-east-1", "POST", "/startDICOMImportJob/datastore/"+ds, map[string]any{"dataAccessRoleArn": miRole, "clientToken": fmt.Sprint("f", i),
			"inputS3Uri": c.input, "outputS3Uri": "s3://dicom-out/results"}), 200)
		job := h.job(ds, r.body["jobId"].(string))
		if job["jobStatus"] != "FAILED" || !strings.Contains(fmt.Sprint(job["message"]), c.message) {
			t.Fatalf("%s: %v", c.name, job)
		}
		if len(h.search(ds, nil)) != 0 || len(h.s3.objects) != objects {
			t.Fatalf("%s: a failed job left image sets or output", c.name)
		}
	}
	h.s3.trusted, h.s3.refuse, h.s3.denied = true, false, map[string]bool{}
	for i := 0; i <= miMaxFiles; i++ {
		h.put(fmt.Sprintf("many/%03d.dcm", i), []byte("x"))
	}
	r := h.ok(h.startJob(ds, "many/", "many"), 200)
	if job := h.job(ds, r.body["jobId"].(string)); job["jobStatus"] != "FAILED" || !strings.Contains(fmt.Sprint(job["message"]), "more than") {
		t.Fatalf("too many files: %v", job)
	}
	// An unexpected storage error fails the request and records nothing.
	h.s3.failList = true
	before := h.state()
	if r := h.startJob(ds, "in/", "boom"); r.status != 500 {
		t.Fatalf("list failure: %d %s", r.status, r.raw)
	}
	if h.state() != before {
		t.Fatal("a failed request changed state")
	}
}

func TestMedicalImagingStartRefusals(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("refusals")
	dsARN := "arn:aws:medical-imaging:us-east-1:000000000000:datastore/" + ds
	before := h.state()
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		for _, key := range []string{"medical-imaging:StartDICOMImportJob " + dsARN, "iam:PassRole " + miRole} {
			h.decisions[key] = decision
			h.fail(h.startJob(ds, "", "denied-"+decision), 403, "AccessDeniedException")
			delete(h.decisions, key)
			if h.state() != before {
				t.Fatalf("%s %s changed state", decision, key)
			}
		}
	}
	h.calls = nil
	h.ok(h.startJob(ds, "", "allowed"), 200)
	if strings.Join(h.calls, ",") != "medical-imaging:StartDICOMImportJob "+dsARN+",iam:PassRole "+miRole {
		t.Fatalf("checked %v", h.calls)
	}
	h.fail(h.call("us-east-1", "POST", "/startDICOMImportJob/datastore/"+ds, map[string]any{"dataAccessRoleArn": miRole, "clientToken": "x",
		"inputS3Uri": "s3://dicom-in/", "outputS3Uri": "s3://dicom-out/", "inputOwnerAccountId": "111122223333"}), 400, "ValidationException")
	h.ok(h.call("us-east-1", "POST", "/startDICOMImportJob/datastore/"+ds, map[string]any{"dataAccessRoleArn": miRole, "clientToken": "own",
		"inputS3Uri": "s3://dicom-in/", "outputS3Uri": "s3://dicom-out/", "inputOwnerAccountId": "000000000000"}), 200)
	h.fail(h.startJob(strings.Repeat("0", 32), "", "missing"), 404, "ResourceNotFoundException")
	// Jobs page with the token of the page before.
	var ids []string
	token := ""
	for range 5 {
		path := "/listDICOMImportJobs/datastore/" + ds + "?maxResults=1"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := h.ok(h.call("us-east-1", "GET", path, nil), 200)
		for _, j := range r.body["jobSummaries"].([]any) {
			ids = append(ids, j.(map[string]any)["jobId"].(string))
		}
		token, _ = r.body["nextToken"].(string)
		if token == "" {
			break
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("jobs %v", ids)
	}
	h.fail(h.call("us-east-1", "GET", "/listDICOMImportJobs/datastore/"+ds+"?nextToken=bogus", nil), 400, "ValidationException")
	if r := h.ok(h.call("us-east-1", "GET", "/listDICOMImportJobs/datastore/"+ds+"?jobStatus=FAILED", nil), 200); len(r.body["jobSummaries"].([]any)) != 0 {
		t.Fatalf("status filter: %s", r.raw)
	}
	h.fail(h.call("us-east-1", "GET", "/getDICOMImportJob/datastore/"+ds+"/job/abc", nil), 404, "ResourceNotFoundException")
}

func TestMedicalImagingUpdatesVersionAndRevert(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("updates")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	h.ok(h.startJob(ds, "in/", "j"), 200)
	set := h.search(ds, nil)[0].(map[string]any)["imageSetId"].(string)
	path := "/datastore/" + ds + "/imageSet/" + set + "/updateImageSetMetadata?latestVersion="
	blob := func(doc string) string { return base64.StdEncoding.EncodeToString([]byte(doc)) }
	update := func(latest string, updates map[string]any, force bool) reply {
		p := path + latest
		if force {
			p += "&force=true"
		}
		return h.call("us-east-1", "POST", p, updates)
	}
	r := h.ok(update("1", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"SchemaVersion":1.1,"Patient":{"DICOM":{"PatientName":"RENAMED^ONE"}}}`)}}, false), 200)
	if r.body["latestVersionId"] != "2" || r.body["imageSetState"] != "LOCKED" || r.body["imageSetWorkflowStatus"] != "UPDATING" {
		t.Fatal(r.raw)
	}
	if h.metadata(ds, set, "")["Patient"].(map[string]any)["DICOM"].(map[string]any)["PatientName"] != "RENAMED^ONE" ||
		h.search(ds, nil)[0].(map[string]any)["DICOMTags"].(map[string]any)["DICOMPatientName"] != "RENAMED^ONE" {
		t.Fatal("the update is visible in metadata and search")
	}
	got := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/getImageSet", nil), 200).body
	if got["versionId"] != "2" || got["imageSetState"] != "ACTIVE" || got["imageSetWorkflowStatus"] != "UPDATED" {
		t.Fatalf("after the update: %v", got)
	}
	before := h.state()
	for name, c := range map[string]struct {
		latest  string
		updates map[string]any
		force   bool
		status  int
		code    string
	}{
		"stale version":                 {"1", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Patient":{"DICOM":{"PatientSex":"F"}}}`)}}, false, 409, "ConflictException"},
		"study uid":                     {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Study":{"DICOM":{"StudyInstanceUID":"9.9"}}}`)}}, true, 400, "ValidationException"},
		"remove missing":                {"2", map[string]any{"DICOMUpdates": map[string]any{"removableAttributes": blob(`{"Study":{"DICOM":{"StudyDescription":"X"}}}`)}}, false, 400, "ValidationException"},
		"bad json":                      {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`[1]`)}}, false, 400, "ValidationException"},
		"other level":                   {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Series":{}}`)}}, false, 400, "ValidationException"},
		"unknown series":                {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Study":{"Series":{"7.7":{"DICOM":{"Modality":"MR"}}}}}`)}}, false, 400, "ValidationException"},
		"unknown instance":              {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Study":{"Series":{"1.2.3.1":{"Instances":{"8.8":{"DICOM":{}}}}}}}`)}}, false, 400, "ValidationException"},
		"sequence value":                {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Patient":{"DICOM":{"OtherPatientIDsSequence":[{}]}}}`)}}, false, 400, "ValidationException"},
		"nul value":                     {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob("{\"Patient\":{\"DICOM\":{\"PatientName\":\"a\\u0000b\"}}}")}}, false, 400, "ValidationException"},
		"remove instance without force": {"2", map[string]any{"DICOMUpdates": map[string]any{"removableAttributes": blob(`{"Study":{"Series":{"1.2.3.1":{"Instances":{"1.2.3.1.1":{}}}}}}`)}}, false, 400, "ValidationException"},
		"series uid":                    {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Study":{"Series":{"1.2.3.1":{"DICOM":{"SeriesInstanceUID":"9.9"}}}}}`)}}, false, 400, "ValidationException"},
		"sop uid":                       {"2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Study":{"Series":{"1.2.3.1":{"Instances":{"1.2.3.1.1":{"DICOM":{"SOPInstanceUID":"9.9"}}}}}}}`)}}, false, 400, "ValidationException"},
		"revert forward":                {"2", map[string]any{"revertToVersionId": "2"}, false, 400, "ValidationException"},
		"neither":                       {"2", map[string]any{}, false, 400, "ValidationException"},
		"both":                          {"2", map[string]any{"revertToVersionId": "1", "DICOMUpdates": map[string]any{"updatableAttributes": blob(`{}`)}}, false, 400, "ValidationException"},
		"empty dicom":                   {"2", map[string]any{"DICOMUpdates": map[string]any{}}, false, 400, "ValidationException"},
		"revert with force":             {"2", map[string]any{"revertToVersionId": "1"}, true, 400, "ValidationException"},
	} {
		r := update(c.latest, c.updates, c.force)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		t.Logf("%s: %s", name, r.raw)
		if h.state() != before {
			t.Fatalf("%s changed state", name)
		}
	}
	h.ok(update("2", map[string]any{"DICOMUpdates": map[string]any{"removableAttributes": blob(`{"Patient":{"DICOM":{"PatientName":"RENAMED^ONE"}}}`),
		"updatableAttributes": blob(`{"Study":{"DICOM":{"StudyDescription":"NEW"},"Series":{"1.2.3.1":{"DICOM":{"BodyPartExamined":"CHEST"},"Instances":{"1.2.3.1.1":{"DICOM":{"InstanceNumber":"7"}}}}}}}`)}}, false), 200)
	meta := h.metadata(ds, set, "")
	if _, ok := meta["Patient"].(map[string]any)["DICOM"].(map[string]any)["PatientName"]; ok {
		t.Fatal("removed")
	}
	series := meta["Study"].(map[string]any)["Series"].(map[string]any)["1.2.3.1"].(map[string]any)
	if meta["Study"].(map[string]any)["DICOM"].(map[string]any)["StudyDescription"] != "NEW" || series["DICOM"].(map[string]any)["BodyPartExamined"] != "CHEST" ||
		series["Instances"].(map[string]any)["1.2.3.1.1"].(map[string]any)["DICOM"].(map[string]any)["InstanceNumber"] != "7" {
		t.Fatalf("updated: %v", meta)
	}
	// Removing an instance takes force; the forced version records it.
	h.ok(update("3", map[string]any{"DICOMUpdates": map[string]any{"removableAttributes": blob(`{"Study":{"Series":{"1.2.3.1":{"Instances":{"1.2.3.1.1":{}}}}}}`)}}, true), 200)
	if v := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/getImageSet", nil), 200).body; v["overrides"].(map[string]any)["forced"] != true {
		t.Fatalf("forced: %v", v)
	}
	h.ok(update("4", map[string]any{"revertToVersionId": "1"}, false), 200)
	if h.metadata(ds, set, "")["Patient"].(map[string]any)["DICOM"].(map[string]any)["PatientName"] != "SYNTHETIC^ONE" {
		t.Fatal("revert restores version 1 as version 5")
	}
	if h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/getImageSet?version=3", nil), 200).body["versionId"] != "3" {
		t.Fatal("an earlier version can be read")
	}
	h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/getImageSet?version=9", nil), 404, "ResourceNotFoundException")
}

func TestMedicalImagingDeleteAndDatastoreConflict(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("deletes")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	h.ok(h.startJob(ds, "in/", "j"), 200)
	set := h.search(ds, nil)[0].(map[string]any)["imageSetId"].(string)
	arn := "arn:aws:medical-imaging:us-east-1:000000000000:datastore/" + ds + "/imageset/" + set
	h.ok(h.call("us-east-1", "POST", "/tags/"+strings.ReplaceAll(arn, "/", "%2F"), map[string]any{"tags": map[string]any{"team": "red"}}), 200)
	h.fail(h.call("us-east-1", "DELETE", "/datastore/"+ds, nil), 409, "ConflictException")
	r := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/deleteImageSet", nil), 200)
	if r.body["imageSetState"] != "LOCKED" || r.body["imageSetWorkflowStatus"] != "DELETING" {
		t.Fatal(r.raw)
	}
	h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+set+"/getImageSet", nil), 404, "ResourceNotFoundException")
	var versions int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_mi_versions").Scan(&versions)
	if versions != 0 {
		t.Fatal("versions of a deleted image set remain")
	}
	if r := h.ok(h.call("us-east-1", "DELETE", "/datastore/"+ds, nil), 200); r.body["datastoreStatus"] != "DELETING" {
		t.Fatal(r.raw)
	}
}

func TestMedicalImagingAuthorization(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("auth")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	h.ok(h.startJob(ds, "in/", "j"), 200)
	set := h.search(ds, nil)[0].(map[string]any)["imageSetId"].(string)
	dsARN := "arn:aws:medical-imaging:us-east-1:000000000000:datastore/" + ds
	setARN := dsARN + "/imageset/" + set
	base := "/datastore/" + ds + "/imageSet/" + set + "/"
	ops := []struct {
		action, path string
		input        map[string]any
	}{
		{"GetImageSet", base + "getImageSet", nil},
		{"GetImageSetMetadata", base + "getImageSetMetadata", nil},
		{"ListImageSetVersions", base + "listImageSetVersions", nil},
		{"UpdateImageSetMetadata", base + "updateImageSetMetadata?latestVersion=1", map[string]any{"revertToVersionId": "1"}},
		{"DeleteImageSet", base + "deleteImageSet", nil},
	}
	before := h.state()
	for _, op := range ops {
		for _, target := range []string{dsARN, setARN} {
			for _, decision := range []string{"implicitDeny", "explicitDeny"} {
				h.decisions["medical-imaging:"+op.action+" "+target] = decision
				h.fail(h.call("us-east-1", "POST", op.path, op.input), 403, "AccessDeniedException")
				delete(h.decisions, "medical-imaging:"+op.action+" "+target)
				if h.state() != before {
					t.Fatalf("%s denied on %s changed state", op.action, target)
				}
			}
		}
		h.calls = nil
		h.call("us-east-1", "POST", op.path, op.input)
		if len(h.calls) != 2 || h.calls[0] != "medical-imaging:"+op.action+" "+dsARN || h.calls[1] != "medical-imaging:"+op.action+" "+setARN {
			t.Fatalf("%s checked %v", op.action, h.calls)
		}
	}
	for _, c := range []struct{ action, method, path string }{
		{"SearchImageSets", "POST", "/datastore/" + ds + "/searchImageSets"},
		{"ListDICOMImportJobs", "GET", "/listDICOMImportJobs/datastore/" + ds},
		{"GetDICOMImportJob", "GET", "/getDICOMImportJob/datastore/" + ds + "/job/x"},
	} {
		h.decisions["medical-imaging:"+c.action+" "+dsARN] = "explicitDeny"
		h.fail(h.call("us-east-1", c.method, c.path, nil), 403, "AccessDeniedException")
		delete(h.decisions, "medical-imaging:"+c.action+" "+dsARN)
	}
	// A missing image set is authorized on its ARN before it is reported missing.
	h.decisions["medical-imaging:GetImageSet"] = "explicitDeny"
	h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+strings.Repeat("a", 32)+"/getImageSet", nil), 403, "AccessDeniedException")
	delete(h.decisions, "medical-imaging:GetImageSet")
	h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+strings.Repeat("a", 32)+"/getImageSet", nil), 404, "ResourceNotFoundException")
}

func TestMedicalImagingCreateDatastoreTagsAndRegions(t *testing.T) {
	h := newMIHarness(t)
	h.decisions["medical-imaging:TagResource"] = "explicitDeny"
	h.calls = nil
	h.ok(h.call("us-east-1", "POST", "/datastore", map[string]any{"clientToken": "plain"}), 200)
	if strings.Join(h.calls, ",") != "medical-imaging:CreateDatastore *" {
		t.Fatalf("untagged create checked %v", h.calls)
	}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		h.decisions["medical-imaging:TagResource"] = decision
		h.fail(h.call("us-east-1", "POST", "/datastore", map[string]any{"clientToken": decision, "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	}
	delete(h.decisions, "medical-imaging:TagResource")
	if n := len(h.ok(h.call("us-east-1", "GET", "/datastore", nil), 200).body["datastoreSummaries"].([]any)); n != 1 {
		t.Fatalf("denied tagged creates stored %d", n)
	}
	h.calls = nil
	tagged := h.ok(h.call("us-east-1", "POST", "/datastore", map[string]any{"clientToken": "tagged", "tags": map[string]any{"a,b-0:;<=": "v"}}), 200)
	if len(h.calls) != 2 || !strings.HasPrefix(h.calls[1], "medical-imaging:TagResource arn:aws:medical-imaging:us-east-1:000000000000:datastore/"+tagged.body["datastoreId"].(string)) {
		t.Fatalf("tagged create checked %v", h.calls)
	}
	for i, key := range []string{"aws:k", "has space", "k#x", "k>x"} {
		r := h.call("us-east-1", "POST", "/datastore", map[string]any{"clientToken": fmt.Sprint("bad", i), "tags": map[string]any{key: "v"}})
		if r.status != 400 || !strings.Contains(r.raw, "Tag key") {
			t.Fatalf("tag key %q: %d %s", key, r.status, r.raw)
		}
	}
	h.fail(h.call("us-east-1", "POST", "/datastore", map[string]any{"clientToken": "nul", "tags": map[string]any{"k": "a\x00"}}), 400, "ValidationException")
	h.fail(h.call("ap-northeast-1", "GET", "/datastore", nil), 400, "ValidationException")
	for _, op := range []struct{ path string }{{"/datastore/" + strings.Repeat("0", 32) + "/imageSet/" + strings.Repeat("0", 32) + "/copyImageSet"},
		{"/datastore/" + strings.Repeat("0", 32) + "/imageSet/" + strings.Repeat("0", 32) + "/getImageFrame"}} {
		r := h.call("us-east-1", "POST", op.path, map[string]any{"copyImageSetInformation": map[string]any{}, "imageFrameInformation": map[string]any{"imageFrameId": "a"}})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s: %d %s", op.path, r.status, r.raw)
		}
	}
}

func TestMedicalImagingSearchFiltersAndSorts(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("search")
	for i, study := range []string{"1.1", "2.2", "3.3"} {
		el := miBasic(study, study+".1", study+".1.1", miStr(0x00080020, "DA", fmt.Sprintf("2026010%d", i+1)), miStr(0x00080050, "SH", fmt.Sprint("ACC", i)))
		h.put(fmt.Sprintf("s%d/a.dcm", i), miP10(miExplicitLE, el...))
		h.ok(h.startJob(ds, fmt.Sprintf("s%d/", i), fmt.Sprint("s", i)), 200)
		h.now = h.now.Add(time.Second)
	}
	eq := func(attr string, v any) map[string]any {
		return map[string]any{"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{attr: v}}}}}
	}
	if r := h.search(ds, eq("DICOMStudyInstanceUID", "2.2")); len(r) != 1 {
		t.Fatalf("by study: %v", r)
	}
	if r := h.search(ds, eq("DICOMAccessionNumber", "ACC0")); len(r) != 1 {
		t.Fatalf("by accession: %v", r)
	}
	between := map[string]any{"filters": []any{map[string]any{"operator": "BETWEEN", "values": []any{
		map[string]any{"DICOMStudyDateAndTime": map[string]any{"DICOMStudyDate": "20260102"}}, map[string]any{"DICOMStudyDateAndTime": map[string]any{"DICOMStudyDate": "20260103"}}}}},
		"sort": map[string]any{"sortField": "DICOMStudyDateAndTime", "sortOrder": "ASC"}}
	r := h.search(ds, between)
	if len(r) != 2 || r[0].(map[string]any)["DICOMTags"].(map[string]any)["DICOMStudyDate"] != "20260102" {
		t.Fatalf("by study date: %v", r)
	}
	created := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/searchImageSets", map[string]any{
		"filters": []any{map[string]any{"operator": "BETWEEN", "values": []any{map[string]any{"createdAt": h.now.Add(-3 * time.Second).Unix()}, map[string]any{"createdAt": h.now.Add(-2 * time.Second).Unix()}}}},
		"sort":    map[string]any{"sortField": "createdAt", "sortOrder": "DESC"}}), 200).body["imageSetsMetadataSummaries"].([]any)
	if len(created) != 1 {
		t.Fatalf("by creation time: %v", created)
	}
	// Pages carry the token of the page before; a token of other criteria is refused.
	page := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/searchImageSets?maxResults=2", map[string]any{}), 200)
	next := page.body["nextToken"].(string)
	rest := h.ok(h.call("us-east-1", "POST", "/datastore/"+ds+"/searchImageSets?maxResults=2&nextToken="+next, map[string]any{}), 200)
	if len(page.body["imageSetsMetadataSummaries"].([]any)) != 2 || len(rest.body["imageSetsMetadataSummaries"].([]any)) != 1 {
		t.Fatalf("pages: %s %s", page.raw, rest.raw)
	}
	h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/searchImageSets?nextToken="+next, eq("DICOMStudyId", "x")), 400, "ValidationException")
	for name, criteria := range map[string]map[string]any{
		"two attributes": {"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{"DICOMStudyId": "1", "DICOMPatientId": "2"}}}}},
		"mixed values":   {"filters": []any{map[string]any{"operator": "BETWEEN", "values": []any{map[string]any{"createdAt": 1}, map[string]any{"updatedAt": 2}}}}},
		"equal two":      {"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{"DICOMStudyId": "1"}, map[string]any{"DICOMStudyId": "2"}}}}},
		"between ids":    {"filters": []any{map[string]any{"operator": "BETWEEN", "values": []any{map[string]any{"DICOMStudyId": "1"}, map[string]any{"DICOMStudyId": "2"}}}}},
	} {
		h.fail(h.call("us-east-1", "POST", "/datastore/"+ds+"/searchImageSets", criteria), 400, "ValidationException")
		_ = name
	}
}

func TestMedicalImagingEdges(t *testing.T) {
	h := newMIHarness(t)
	missing := strings.Repeat("0", 32)
	for _, c := range []struct{ method, path string }{{"GET", "/getDICOMImportJob/datastore/" + missing + "/job/x"},
		{"GET", "/listDICOMImportJobs/datastore/" + missing}, {"POST", "/datastore/" + missing + "/searchImageSets"}} {
		h.fail(h.call("us-east-1", c.method, c.path, nil), 404, "ResourceNotFoundException")
	}
	ds := h.activeDatastore("edges")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1", miStr(0x00080020, "DA", "20260105"))...))
	h.ok(h.startJob(ds, "in/", "j"), 200)
	set := h.search(ds, nil)[0].(map[string]any)
	id := set["imageSetId"].(string)
	base := "/datastore/" + ds + "/imageSet/" + id + "/"
	// A version number beyond any stored one and a token that is not ours are refused.
	h.fail(h.call("us-east-1", "POST", base+"getImageSet?version=12345678901", nil), 404, "ResourceNotFoundException")
	h.fail(h.call("us-east-1", "POST", base+"getImageSetMetadata?version=7", nil), 404, "ResourceNotFoundException")
	forged := base64.RawURLEncoding.EncodeToString([]byte("x:jobs:" + ds + ":"))
	h.fail(h.call("us-east-1", "GET", "/listDICOMImportJobs/datastore/"+ds+"?nextToken="+forged, nil), 400, "ValidationException")
	// Versions page with the token of the page before.
	blob := func(doc string) string { return base64.StdEncoding.EncodeToString([]byte(doc)) }
	h.ok(h.call("us-east-1", "POST", base+"updateImageSetMetadata?latestVersion=1", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Patient":{"DICOM":{"PatientSex":"O"}}}`)}}), 200)
	page := h.ok(h.call("us-east-1", "POST", base+"listImageSetVersions?maxResults=1", nil), 200)
	rest := h.ok(h.call("us-east-1", "POST", base+"listImageSetVersions?maxResults=1&nextToken="+page.body["nextToken"].(string), nil), 200)
	if page.body["imageSetPropertiesList"].([]any)[0].(map[string]any)["versionId"] != "2" || rest.body["imageSetPropertiesList"].([]any)[0].(map[string]any)["versionId"] != "1" {
		t.Fatalf("version pages: %s %s", page.raw, rest.raw)
	}
	h.fail(h.call("us-east-1", "POST", base+"updateImageSetMetadata?latestVersion=2", map[string]any{"DICOMUpdates": map[string]any{"updatableAttributes": blob(`{"Patient":{"DICOM":"x"}}`)}}), 400, "ValidationException")
	// EQUAL on a creation time and on a study date.
	created := set["createdAt"]
	if r := h.search(ds, map[string]any{"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{"createdAt": created}}}}}); len(r) != 1 {
		t.Fatalf("createdAt EQUAL: %v", r)
	}
	if r := h.search(ds, map[string]any{"filters": []any{map[string]any{"operator": "EQUAL", "values": []any{map[string]any{"DICOMStudyDateAndTime": map[string]any{"DICOMStudyDate": "20260105"}}}}}}); len(r) != 1 {
		t.Fatalf("study date EQUAL: %v", r)
	}
	// An image set deleted while an update was being authorized is not found, and nothing is written.
	h.onAuthorize = func(action, resource string) {
		if action == "medical-imaging:UpdateImageSetMetadata" && strings.HasSuffix(resource, id) {
			if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE kind='imageSet'"); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.fail(h.call("us-east-1", "POST", base+"updateImageSetMetadata?latestVersion=2", map[string]any{"revertToVersionId": "1"}), 404, "ResourceNotFoundException")
	h.onAuthorize = nil
	var versions int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_mi_versions").Scan(&versions)
	if versions != 2 {
		t.Fatalf("versions %d", versions)
	}
}

func TestMedicalImagingStoredMetadataDamageIsReported(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("damage")
	h.put("in/a.dcm", miP10(miExplicitLE, miBasic("1.2.3", "1.2.3.1", "1.2.3.1.1")...))
	h.ok(h.startJob(ds, "in/", "j"), 200)
	id := h.search(ds, nil)[0].(map[string]any)["imageSetId"].(string)
	if _, err := h.db.Exec("UPDATE aws_mi_versions SET metadata='{broken'"); err != nil {
		t.Fatal(err)
	}
	if r := h.call("us-east-1", "POST", "/datastore/"+ds+"/imageSet/"+id+"/getImageSetMetadata", nil); r.status != 500 {
		t.Fatalf("damaged metadata: %d %s", r.status, r.raw)
	}
	var stored string
	_ = h.db.QueryRow("SELECT metadata FROM aws_mi_versions").Scan(&stored)
	if stored != "{broken" {
		t.Fatal("a damaged row must be left as it was")
	}
}

func TestMedicalImagingWithoutTheS3BridgeJobsFail(t *testing.T) {
	h := newMIHarness(t)
	h.noBridge = true
	h.start()
	ds := h.activeDatastore("nobridge")
	r := h.ok(h.startJob(ds, "in/", "j"), 200)
	if job := h.job(ds, r.body["jobId"].(string)); job["jobStatus"] != "FAILED" || !strings.Contains(fmt.Sprint(job["message"]), "no local S3 store") {
		t.Fatalf("job %v", job)
	}
}

func TestMedicalImagingTokenBudgetAndImageSetLimit(t *testing.T) {
	h := newMIHarness(t)
	ds := h.activeDatastore("limits")
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxIdempotencyRows; i++ {
		if _, err := tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", "filler", "us-east-1", "Op", fmt.Sprint(i), "f", "a", h.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := h.state()
	h.fail(h.startJob(ds, "", "full"), 402, "ServiceQuotaExceededException")
	if h.state() != before {
		t.Fatal("a refused start changed state")
	}
	if _, err := h.db.Exec("DELETE FROM aws_catalog_idempotency WHERE service='filler'"); err != nil {
		t.Fatal(err)
	}
	// One series per file: miMaxImageSets image sets fill the data store.
	for i := 0; i <= miMaxImageSets; i++ {
		h.put(fmt.Sprintf("bulk%d/%04d.dcm", i/miMaxFiles, i), miP10(miExplicitLE, miBasic("1.2.3", fmt.Sprint("1.2.3.", i), fmt.Sprint("1.2.3.", i, ".1"))...))
	}
	for i := 0; i*miMaxFiles < miMaxImageSets; i++ {
		h.ok(h.startJob(ds, fmt.Sprintf("bulk%d/", i), fmt.Sprint("bulk", i)), 200)
	}
	before = h.state()
	h.fail(h.startJob(ds, fmt.Sprintf("bulk%d/", miMaxImageSets/miMaxFiles), "over"), 402, "ServiceQuotaExceededException")
	if h.state() != before {
		t.Fatal("a refused import changed state")
	}
}

// Unsigned requests to /datastore would reach S3 without the routing header,
// so the reference marks it required for every HealthImaging operation.
func TestMedicalImagingReferenceRequiresTheRoutingHeader(t *testing.T) {
	h := newMIHarness(t)
	paths := h.engine.OpenAPI()[miModel]["paths"].(map[string]any)
	for path, entry := range paths {
		for method, op := range entry.(map[string]any) {
			found := false
			for _, p := range op.(map[string]any)["parameters"].([]any) {
				param := p.(map[string]any)
				if param["name"] == "X-Simulator-Service" {
					found = param["required"] == true && param["schema"].(map[string]any)["default"] == "medical-imaging"
				}
			}
			if !found {
				t.Fatalf("%s %s: the routing header is not required", method, path)
			}
		}
	}
}
