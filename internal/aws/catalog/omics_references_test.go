package catalog

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	omicsTestRole  = "arn:aws:iam::000000000000:role/omics-import"
	omicsTestFASTA = ">chr1 first\nACGTACGT\nACGTAC\n>chr2\nNNNN\n"
	omicsTestFAI   = "chr1\t14\t12\t8\t9\nchr2\t4\t34\t4\t5\n"
)

// omicsHarness binds HealthOmics to a policy snapshot taken from the test
// policy and to a stand-in for the provider's S3 bridge that reads the core
// bucket tables; internal/aws tests the real bridge.
func omicsHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, omics)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			d, _ := h.policy.authorize(ctx, principal, action, resource)
			if d == "explicit-deny" && h.policy.deny["implicit "+action] {
				return "implicitDeny"
			}
			return d
		}, nil
	}
	h.engine.cfg.OmicsObject = omicsStandIn
	inject(t, h.db, "INSERT INTO buckets(name,region,created) VALUES('genomes','us-east-1','2026-11-01T00:00:00Z'),('tokyo','ap-northeast-1','2026-11-01T00:00:00Z')")
	h.putObject("genomes", "ref/a.fa", omicsTestFASTA)
	return h
}

func omicsStandIn(ctx context.Context, tx *sql.Tx, req OmicsObjectRequest) ([]byte, error) {
	if req.RoleARN != omicsTestRole {
		return nil, &OmicsProblem{Message: "The role " + req.RoleARN + " does not exist."}
	}
	var region string
	if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", req.Bucket).Scan(&region); err != nil || region != req.Region {
		return nil, &OmicsProblem{Message: "The bucket " + req.Bucket + " does not exist in " + req.Region + "."}
	}
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT data FROM objects WHERE bucket=? AND key=?", req.Bucket, req.Key).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, &OmicsProblem{Message: "The source file does not exist."}
	}
	if len(data) > req.MaxBytes {
		return nil, &OmicsProblem{Message: fmt.Sprintf("The source file is larger than %d bytes.", req.MaxBytes)}
	}
	return data, err
}

func (h *harness) putObject(bucket, key, body string) {
	h.t.Helper()
	if _, err := h.db.Exec("INSERT OR REPLACE INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?)", bucket, key, "text/plain", `"e"`, "2026-11-01T00:00:00Z", []byte(body)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) omicsIn(region, method, path string, input any, header map[string]string) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	sign(req, h.binding("omics").signingName(), region)
	return h.do(req)
}

func (h *harness) omicsStoreID(region string) string {
	h.t.Helper()
	r := h.omicsIn(region, "POST", "/referencestore", map[string]any{"name": "genomes"}, nil)
	expect(h.t, r, 200, "")
	return str(r.body["id"])
}

func omicsImport(file, name string) map[string]any {
	return map[string]any{"roleArn": omicsTestRole, "sources": []any{map[string]any{"sourceFile": file, "name": name}}}
}

func (h *harness) omicsStart(store string, input map[string]any) reply {
	h.t.Helper()
	return h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjob", input, nil)
}

func TestOmicsFASTAIndexFollowsTheIndexableLayout(t *testing.T) {
	fai, err := omicsFASTA([]byte(omicsTestFASTA))
	if err != nil || string(fai) != omicsTestFAI {
		t.Fatalf("%q %v", fai, err)
	}
	// One line per sequence, no final newline, and a trailing newline on the last line.
	if fai, err := omicsFASTA([]byte(">a\nAC\n>b\nGGG")); err != nil || string(fai) != "a\t2\t3\t2\t3\nb\t3\t9\t3\t4\n" {
		t.Fatalf("%q %v", fai, err)
	}
	for name, c := range map[string]struct{ body, want string }{
		"gzip":          {"\x1f\x8b\x08", "Compressed"},
		"empty":         {"", "empty"},
		"cr":            {">a\r\nAC\r\n", "CR bytes"},
		"no header":     {"ACGT\n", "must start with a > header"},
		"no name":       {">  \nAC\n", "no sequence name"},
		"repeated":      {">a\nAC\n>a x\nGG\n", "repeated"},
		"no bases":      {">a\n>b\nAC\n", "a has no bases"},
		"last no bases": {">a\nAC\n>b\n", "b has no bases"},
		"letters":       {">a\nAC1T\n", "not sequence letters"},
		"space":         {">a\nAC T\n", "not sequence letters"},
		"longer later":  {">a\nAC\nACG\n", "different lengths"},
		"short middle":  {">a\nACG\nA\nACG\n", "different lengths"},
		"blank line":    {">a\nAC\n\n>b\nAC\n", "empty line"},
		"two trailing":  {">a\nAC\n\n\n", "empty line"},
	} {
		if _, err := omicsFASTA([]byte(c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v, want %q", name, err, c.want)
		}
	}
	if _, err := omicsFASTA([]byte("\n")); err == nil {
		t.Fatal("a file without a sequence was indexed")
	}
	many := strings.Builder{}
	for i := 0; i <= omicsMaxSequences; i++ {
		fmt.Fprintf(&many, ">s%d\nA\n", i)
	}
	if _, err := omicsFASTA([]byte(many.String())); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("sequence bound: %v", err)
	}
	if got := omicsMessage(strings.Repeat("x", 200)); len(got) != omicsStatusMessage || !strings.HasSuffix(got, "...") {
		t.Fatalf("message %d", len(got))
	}
}

func TestOmicsReferenceImportLifecycle(t *testing.T) {
	h := omicsHarness(t)
	h.putObject("genomes", "ref/bad.fa", ">a\nAC1\n")
	store := h.omicsStoreID("us-east-1")
	start := map[string]any{"roleArn": omicsTestRole, "sources": []any{
		map[string]any{"sourceFile": "s3://genomes/ref/a.fa", "name": "hg-test", "description": "two contigs", "tags": map[string]any{"team": "a"}},
		map[string]any{"sourceFile": "s3://genomes/ref/bad.fa", "name": "broken"},
		map[string]any{"sourceFile": "s3://genomes/ref/a.bam", "name": "not-fasta"},
		map[string]any{"sourceFile": "s3://genomes/ref/a.fa.gz", "name": "compressed"},
		map[string]any{"sourceFile": "s3://genomes/ref/none.fa", "name": "missing"},
	}}
	job := h.omicsStart(store, start)
	expect(t, job, 200, "")
	if job.body["status"] != "COMPLETED_WITH_FAILURES" || job.body["creationTime"] != "2026-11-06T12:00:00.345Z" || job.body["completionTime"] != "2026-11-06T12:00:00.345Z" || job.body["roleArn"] != omicsTestRole {
		t.Fatalf("job %v", job.body)
	}
	jobID := str(job.body["id"])
	got := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+jobID, nil, nil)
	expect(t, got, 200, "")
	sources := got.body["sources"].([]any)
	first := sources[0].(map[string]any)
	refID := str(first["referenceId"])
	if first["status"] != "FINISHED" || len(refID) != 10 || first["tags"].(map[string]any)["team"] != "a" || first["description"] != "two contigs" {
		t.Fatalf("first source %v", first)
	}
	for i, want := range []string{"not sequence letters", "FASTA extension", "Compressed", "does not exist"} {
		item := sources[i+1].(map[string]any)
		if item["status"] != "FAILED" || !strings.Contains(str(item["statusMessage"]), want) || item["referenceId"] != nil {
			t.Fatalf("source %d: %v", i+1, item)
		}
	}
	// Metadata, files and the stored bytes.
	meta := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"/metadata", nil, nil)
	expect(t, meta, 200, "")
	sum := md5.Sum([]byte(omicsTestFASTA))
	files := meta.body["files"].(map[string]any)
	source, index := files["source"].(map[string]any), files["index"].(map[string]any)
	arn := "arn:aws:omics:us-east-1:000000000000:referenceStore/" + store + "/reference/" + refID
	if meta.body["md5"] != hex.EncodeToString(sum[:]) || meta.body["arn"] != arn || meta.body["status"] != "ACTIVE" || meta.body["creationType"] != "IMPORT" ||
		meta.body["creationJobId"] != jobID || meta.body["name"] != "hg-test" || meta.body["updateTime"] != "2026-11-06T12:00:00.345Z" ||
		source["contentLength"] != json.Number(fmt.Sprint(len(omicsTestFASTA))) || source["totalParts"] != json.Number("1") || source["partSize"] != json.Number("104857600") ||
		index["contentLength"] != json.Number(fmt.Sprint(len(omicsTestFAI))) {
		t.Fatalf("metadata %v", meta.body)
	}
	data := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, nil)
	if data.status != 200 || data.raw != omicsTestFASTA {
		t.Fatalf("source %d %q", data.status, data.raw)
	}
	if r := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1&file=INDEX", nil, nil); r.status != 200 || r.raw != omicsTestFAI {
		t.Fatalf("index %d %q", r.status, r.raw)
	}
	for header, want := range map[string]string{"0-3": ">chr", "12-": omicsTestFASTA[12:], "-5": "NNNN\n", "30-999": omicsTestFASTA[30:], "-999": omicsTestFASTA} {
		if r := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, map[string]string{"Range": header}); r.status != 200 || r.raw != want {
			t.Fatalf("range %s: %d %q", header, r.status, r.raw)
		}
	}
	for _, header := range []string{"99-", "4-2", "-0", "--1", "0-1,3-4", "5", "1-2-3"} {
		expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, map[string]string{"Range": header}), 416, "RangeNotSatisfiableException")
	}
	// The model's Range pattern refuses the HTTP unit and letters.
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, map[string]string{"Range": "bytes=0-3"}), 400, "ValidationException")
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=2", nil, nil), 416, "RangeNotSatisfiableException")
	// Lists, filters and paging.
	expect(t, h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "hg-two")), 200, "")
	refs := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references", map[string]any{}, nil).body["references"].([]any)
	if len(refs) != 2 || refs[0].(map[string]any)["id"] != refID || refs[0].(map[string]any)["files"] != nil {
		t.Fatalf("references %v", refs)
	}
	for filter, count := range map[string]int{`{"name":"hg-two"}`: 1, `{"md5":"` + hex.EncodeToString(sum[:]) + `"}`: 2, `{"md5":"0"}`: 0, `{"name":"absent"}`: 0} {
		var f map[string]any
		_ = json.Unmarshal([]byte(filter), &f)
		if got := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references", map[string]any{"filter": f}, nil).body["references"].([]any); len(got) != count {
			t.Fatalf("filter %s: %d", filter, len(got))
		}
	}
	page := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references?maxResults=1", map[string]any{}, nil)
	next := str(page.body["nextToken"])
	if len(page.body["references"].([]any)) != 1 || next == "" {
		t.Fatalf("page %v", page.body)
	}
	second := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references?maxResults=1&nextToken="+next, map[string]any{}, nil)
	if items := second.body["references"].([]any); len(items) != 1 || items[0].(map[string]any)["name"] != "hg-two" || second.body["nextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	expect(t, h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references?nextToken="+next, map[string]any{"filter": map[string]any{"name": "hg-two"}}, nil), 400, "ValidationException")
	jobs := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjobs", map[string]any{}, nil).body["importJobs"].([]any)
	if len(jobs) != 2 || jobs[0].(map[string]any)["sources"] != nil {
		t.Fatalf("jobs %v", jobs)
	}
	for status, count := range map[string]int{"COMPLETED": 1, "COMPLETED_WITH_FAILURES": 1, "FAILED": 0} {
		if got := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjobs", map[string]any{"filter": map[string]any{"status": status}}, nil).body["importJobs"].([]any); len(got) != count {
			t.Fatalf("status %s: %d", status, len(got))
		}
	}
	jobPage := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjobs?maxResults=1", map[string]any{}, nil)
	if jobPage.body["nextToken"] == nil {
		t.Fatalf("job page %v", jobPage.body)
	}
	for _, filter := range []map[string]any{{"createdAfter": "2026-01-01T00:00:00Z"}, {"createdBefore": "2026-01-01T00:00:00Z"}} {
		expect(t, h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references", map[string]any{"filter": filter}, nil), 400, "ValidationException")
		expect(t, h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjobs", map[string]any{"filter": filter}, nil), 400, "ValidationException")
	}
	// Tags reach references; import jobs are not tagging targets.
	tagPath := "/tags/" + strings.ReplaceAll(arn, "/", "%2F")
	if tags := h.omicsIn("us-east-1", "GET", tagPath, nil, nil).body["tags"].(map[string]any); tags["team"] != "a" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.omicsIn("us-east-1", "POST", tagPath, map[string]any{"tags": map[string]any{"bad": "a\x00b"}}, nil), 400, "ValidationException")
	expect(t, h.omicsIn("us-east-1", "POST", tagPath, map[string]any{"tags": map[string]any{"stage": "dev"}}, nil), 204, "")
	jobARN := "arn:aws:omics:us-east-1:000000000000:referenceStore/" + store + "/importJob/" + jobID
	expect(t, h.omicsIn("us-east-1", "GET", "/tags/"+strings.ReplaceAll(jobARN, "/", "%2F"), nil, nil), 404, "ResourceNotFoundException")
	// Deletion order: a store with references is refused.
	expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/"+store, nil, nil), 409, "ConflictException")
	for _, r := range refs {
		expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/"+store+"/reference/"+str(r.(map[string]any)["id"]), nil, nil), 200, "")
	}
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"/metadata", nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/"+store+"/reference/"+refID, nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/"+store, nil, nil), 200, "")
	var rows, content int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='omics'").Scan(&rows)
	_ = h.db.QueryRow("SELECT count(*) FROM aws_omics_reference_content").Scan(&content)
	if rows != 0 || content != 0 {
		t.Fatalf("left %d rows and %d contents", rows, content)
	}
	expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/"+store, nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+jobID, nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/importjobs", map[string]any{}, nil), 404, "ResourceNotFoundException")
	again := h.omicsStoreID("us-east-1")
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/"+again+"/importjob/"+jobID, nil, nil), 404, "ResourceNotFoundException")
	if (&OmicsProblem{Message: "m"}).Error() != "m" {
		t.Fatal("problem text")
	}
}

func TestOmicsImportRefusalsChangeNothing(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	base := func() int {
		var n int
		_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='omics'").Scan(&n)
		return n
	}
	before := base()
	for name, c := range map[string]struct {
		input  map[string]any
		status int
		code   string
	}{
		"no sources":     {map[string]any{"roleArn": omicsTestRole, "sources": []any{}}, 400, "ValidationException"},
		"bad uri":        {omicsImport("https://genomes/a.fa", "abc"), 400, "ValidationException"},
		"long key":       {omicsImport("s3://genomes/"+strings.Repeat("k", 1025), "abc"), 400, "ValidationException"},
		"short name":     {omicsImport("s3://genomes/ref/a.fa", "ab"), 400, "ValidationException"},
		"control name":   {omicsImport("s3://genomes/ref/a.fa", "ab\u0001c"), 400, "ValidationException"},
		"other account":  {map[string]any{"roleArn": "arn:aws:iam::111111111111:role/omics-import", "sources": omicsImport("s3://genomes/ref/a.fa", "abc")["sources"]}, 400, "ValidationException"},
		"not a role":     {map[string]any{"roleArn": "arn:aws:iam::000000000000:user/omics-import", "sources": omicsImport("s3://genomes/ref/a.fa", "abc")["sources"]}, 400, "ValidationException"},
		"control tag":    {map[string]any{"roleArn": omicsTestRole, "sources": []any{map[string]any{"sourceFile": "s3://genomes/ref/a.fa", "name": "abc", "tags": map[string]any{"k": "v\u0000"}}}}, 400, "ValidationException"},
		"control desc":   {map[string]any{"roleArn": omicsTestRole, "sources": []any{map[string]any{"sourceFile": "s3://genomes/ref/a.fa", "name": "abc", "description": "a\u0007"}}}, 400, "ValidationException"},
		"missing store":  {omicsImport("s3://genomes/ref/a.fa", "abc"), 404, "ResourceNotFoundException"},
		"no role member": {map[string]any{"sources": omicsImport("s3://genomes/ref/a.fa", "abc")["sources"]}, 400, "ValidationException"},
	} {
		target := store
		if name == "missing store" {
			target = "1234567890"
		}
		expect(t, h.omicsStart(target, c.input), c.status, c.code)
		if base() != before {
			t.Fatalf("%s changed the store", name)
		}
	}
	// A role the bridge refuses fails every source and records a FAILED job.
	failed := h.omicsStart(store, map[string]any{"roleArn": "arn:aws:iam::000000000000:role/other", "sources": omicsImport("s3://genomes/ref/a.fa", "abc")["sources"]})
	if failed.status != 200 || failed.body["status"] != "FAILED" {
		t.Fatalf("%d %v", failed.status, failed.body)
	}
	// A file above the simulator bound of 8 MiB fails its source.
	h.putObject("genomes", "ref/big.fa", ">big\n"+strings.Repeat("A", omicsMaxReferenceBytes)+"\n")
	big := h.omicsStart(store, omicsImport("s3://genomes/ref/big.fa", "big"))
	if big.body["status"] != "FAILED" {
		t.Fatalf("big %v", big.body)
	}
	if item := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+str(big.body["id"]), nil, nil).body["sources"].([]any)[0].(map[string]any); !strings.Contains(str(item["statusMessage"]), "larger than") {
		t.Fatalf("big source %v", item)
	}
	h.engine.cfg.OmicsObject = nil
	expect(t, h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "abc")), 400, "ValidationException")
	h.engine.cfg.AuthorizeSnapshot = nil
	expect(t, h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "abc")), 500, "")
}

func TestOmicsImportAuthorization(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	storeARN := "arn:aws:omics:us-east-1:000000000000:referenceStore/" + store
	tagged := map[string]any{"roleArn": omicsTestRole, "sources": []any{map[string]any{"sourceFile": "s3://genomes/ref/a.fa", "name": "abc", "tags": map[string]any{"k": "v"}}}}
	count := func() int {
		var n int
		_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='omics' AND kind<>'referenceStore'").Scan(&n)
		return n
	}
	for _, deny := range []string{"omics:StartReferenceImportJob", "iam:PassRole " + omicsTestRole, "omics:TagResource " + storeARN} {
		for _, implicit := range []bool{false, true} {
			h.policy.deny = map[string]bool{deny: true}
			if implicit {
				h.policy.deny["implicit "+strings.Fields(deny)[0]] = true
			}
			expect(t, h.omicsStart(store, tagged), 403, "AccessDeniedException")
			if count() != 0 {
				t.Fatalf("denied %s stored rows", deny)
			}
		}
	}
	// Without tags the TagResource denial does not apply.
	h.policy.deny = map[string]bool{"omics:TagResource " + storeARN: true}
	expect(t, h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "abc")), 200, "")
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	job := h.omicsStart(store, tagged)
	expect(t, job, 200, "")
	calls := strings.Join(h.policy.calls, "\n")
	for _, want := range []string{"omics:StartReferenceImportJob " + storeARN, "iam:PassRole " + omicsTestRole, "omics:TagResource " + storeARN} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing check %s in %s", want, calls)
		}
	}
	refID := str(h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+str(job.body["id"]), nil, nil).body["sources"].([]any)[0].(map[string]any)["referenceId"])
	refARN := storeARN + "/reference/" + refID
	// Each read and delete is authorized on its documented resource before disclosure.
	for _, c := range []struct{ action, resource, method, path string }{
		{"omics:GetReferenceMetadata", refARN, "GET", "/referencestore/" + store + "/reference/" + refID + "/metadata"},
		{"omics:GetReference", refARN, "GET", "/referencestore/" + store + "/reference/" + refID + "?partNumber=1"},
		{"omics:DeleteReference", refARN, "DELETE", "/referencestore/" + store + "/reference/" + refID},
		{"omics:ListReferences", storeARN, "POST", "/referencestore/" + store + "/references"},
		{"omics:ListReferenceImportJobs", storeARN, "POST", "/referencestore/" + store + "/importjobs"},
		{"omics:GetReferenceImportJob", storeARN, "GET", "/referencestore/" + store + "/importjob/" + str(job.body["id"])},
		{"omics:DeleteReferenceStore", storeARN, "DELETE", "/referencestore/" + store},
	} {
		h.policy.deny = map[string]bool{c.action + " " + c.resource: true}
		var body any
		if c.method == "POST" {
			body = map[string]any{}
		}
		expect(t, h.omicsIn("us-east-1", c.method, c.path, body, nil), 403, "AccessDeniedException")
		// The same denial answers alike for a reference that does not exist.
		missing := strings.ReplaceAll(c.path, refID, "1000000001")
		h.policy.deny = map[string]bool{c.action: true}
		expect(t, h.omicsIn("us-east-1", c.method, missing, body, nil), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if count() != 4 {
		t.Fatalf("denied reads or deletes changed rows: %d", count())
	}
}

func TestOmicsImportClientTokenAndQuota(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	input := omicsImport("s3://genomes/ref/a.fa", "abc")
	input["clientToken"] = "import-1"
	first := h.omicsStart(store, input)
	expect(t, first, 200, "")
	if replay := h.omicsStart(store, input); replay.body["id"] != first.body["id"] {
		t.Fatalf("replay %v", replay.body)
	}
	changed := omicsImport("s3://genomes/ref/a.fa", "other")
	changed["clientToken"] = "import-1"
	expect(t, h.omicsStart(store, changed), 400, "ValidationException")
	// After the 24-hour token lifetime the token starts a new job.
	h.now = h.now.Add(24*time.Hour + time.Second)
	if later := h.omicsStart(store, changed); later.status != 200 || later.body["id"] == first.body["id"] {
		t.Fatalf("after lifetime %d %v", later.status, later.body)
	}
	if refs := h.omicsIn("us-east-1", "POST", "/referencestore/"+store+"/references", map[string]any{}, nil).body["references"].([]any); len(refs) != 2 {
		t.Fatalf("references %d", len(refs))
	}
	// The documented quota of 50 references per store: a job that would pass it
	// fails the sources beyond it, and a full store refuses new jobs.
	sources := []any{}
	for i := 0; i < omicsReferencesPerStore-1; i++ {
		sources = append(sources, map[string]any{"sourceFile": "s3://genomes/ref/a.fa", "name": fmt.Sprintf("ref-%d", i)})
	}
	partial := h.omicsStart(store, map[string]any{"roleArn": omicsTestRole, "sources": sources})
	if partial.body["status"] != "COMPLETED_WITH_FAILURES" {
		t.Fatalf("partial %v", partial.body)
	}
	items := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+str(partial.body["id"]), nil, nil).body["sources"].([]any)
	if last := items[len(items)-1].(map[string]any); last["status"] != "FAILED" || !strings.Contains(str(last["statusMessage"]), "50 references") {
		t.Fatalf("last %v", last)
	}
	expect(t, h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "full")), 402, "ServiceQuotaExceededException")
	other := h.omicsIn("us-east-1", "POST", "/referencestore", map[string]any{"name": "second"}, nil)
	expect(t, other, 402, "ServiceQuotaExceededException")
}

func TestOmicsReferencesRegionsRestartAndOldRows(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	job := h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", "abc"))
	expect(t, job, 200, "")
	refID := str(h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+str(job.body["id"]), nil, nil).body["sources"].([]any)[0].(map[string]any)["referenceId"])
	// Another Region sees no store, job or reference, and its own store reads its own buckets.
	expect(t, h.omicsIn("ap-northeast-1", "GET", "/referencestore/"+store+"/reference/"+refID+"/metadata", nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.omicsIn("ap-northeast-1", "POST", "/referencestore/"+store+"/references", map[string]any{}, nil), 404, "ResourceNotFoundException")
	tokyo := h.omicsStoreID("ap-northeast-1")
	h.putObject("tokyo", "a.fa", omicsTestFASTA)
	remote := h.omicsIn("ap-northeast-1", "POST", "/referencestore/"+tokyo+"/importjob", omicsImport("s3://genomes/ref/a.fa", "abc"), nil)
	if remote.body["status"] != "FAILED" {
		t.Fatalf("a bucket of another Region was read: %v", remote.body)
	}
	if local := h.omicsIn("ap-northeast-1", "POST", "/referencestore/"+tokyo+"/importjob", omicsImport("s3://tokyo/a.fa", "abc"), nil); local.body["status"] != "COMPLETED" {
		t.Fatalf("local %v", local.body)
	}
	// A restart keeps every row and the stored bytes.
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{omics})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if r := h.omicsIn("us-east-1", "GET", "/referencestore/"+store+"/reference/"+refID+"?partNumber=1", nil, nil); r.status != 200 || r.raw != omicsTestFASTA {
		t.Fatalf("after restart %d %q", r.status, r.raw)
	}
	// Reference stores written by the previous release stay readable and
	// deletable although they exceed the documented quota of one.
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("900000000%d", i)
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('omics','us-east-1','referenceStore','','%s','%s','arn:aws:omics:us-east-1:000000000000:referenceStore/%s','{"id":"%s","arn":"arn:aws:omics:us-east-1:000000000000:referenceStore/%s","name":"old","creationTime":"2026-10-01T00:00:00.000Z"}','{}',%d,1)`, id, id, id, id, id, 900+i))
	}
	if items := h.omicsIn("us-east-1", "POST", "/referencestores", map[string]any{}, nil).body["referenceStores"].([]any); len(items) != 4 {
		t.Fatalf("stores %d", len(items))
	}
	expect(t, h.omicsIn("us-east-1", "GET", "/referencestore/9000000001", nil, nil), 200, "")
	expect(t, h.omicsIn("us-east-1", "POST", "/referencestores", map[string]any{"filter": map[string]any{"name": "old"}}, nil), 200, "")
	expect(t, h.omicsIn("us-east-1", "DELETE", "/referencestore/9000000001", nil, nil), 200, "")
	expect(t, h.omicsIn("us-east-1", "POST", "/referencestore", map[string]any{"name": "new"}, nil), 402, "ServiceQuotaExceededException")
}

func TestOmicsConcurrentImportsHaveNo500(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	var wg sync.WaitGroup
	statuses := make(chan int, 60)
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.omicsStart(store, omicsImport("s3://genomes/ref/a.fa", fmt.Sprintf("ref-%d", i))).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	ok, full := 0, 0
	for status := range statuses {
		switch status {
		case 200:
			ok++
		case 402:
			full++
		default:
			t.Fatalf("status %d", status)
		}
	}
	var refs int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='omics' AND kind='reference'").Scan(&refs)
	if ok != omicsReferencesPerStore || full != 10 || refs != omicsReferencesPerStore {
		t.Fatalf("ok %d full %d refs %d", ok, full, refs)
	}
}

func TestOmicsStorageFaultsAreAtomicAndRecoverable(t *testing.T) {
	steps := []struct {
		name, method, path string
		write              bool
	}{
		{"StartReferenceImportJob", "POST", "/referencestore/{store}/importjob", true},
		{"DeleteReference", "DELETE", "/referencestore/{store}/reference/{ref}", true},
		{"DeleteReferenceStore", "DELETE", "/referencestore/{empty}", true},
		{"GetReference", "GET", "/referencestore/{store}/reference/{ref}?partNumber=1", false},
		{"ListReferences", "POST", "/referencestore/{store}/references", false},
		{"GetReferenceImportJob", "GET", "/referencestore/{store}/importjob/{job}", false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				allow := func(context.Context, string, string, string) (string, error) { return "allowed", nil }
				e, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now }, Authorize: allow,
					AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) {
						return func(string, string) string { return "allowed" }, nil
					},
					OmicsObject: func(context.Context, *sql.Tx, OmicsObjectRequest) ([]byte, error) { return []byte(omicsTestFASTA), nil }}, []*Service{omics})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, region, method, path string, body any) (map[string]any, error) {
					var data []byte
					if body != nil {
						data, _ = json.Marshal(body)
					}
					req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
					sign(req, e.bindings[0].signingName(), region)
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return nil, fmt.Errorf("%d %s", w.Code, w.Body.String())
					}
					out := map[string]any{}
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					return out, nil
				}
				must := func(region, method, path string, body any) map[string]any {
					out, err := send(context.Background(), region, method, path, body)
					if err != nil {
						t.Fatal(method, path, err)
					}
					return out
				}
				store := must("us-east-1", "POST", "/referencestore", map[string]any{"name": "s"})["id"].(string)
				empty := must("ap-northeast-1", "POST", "/referencestore", map[string]any{"name": "e"})["id"].(string)
				job := must("us-east-1", "POST", "/referencestore/"+store+"/importjob", omicsImport("s3://genomes/ref/a.fa", "base"))["id"].(string)
				ref := must("us-east-1", "GET", "/referencestore/"+store+"/importjob/"+job, nil)["sources"].([]any)[0].(map[string]any)["referenceId"].(string)
				path := strings.NewReplacer("{store}", store, "{ref}", ref, "{job}", job, "{empty}", empty).Replace(s.path)
				region := "us-east-1"
				if s.name == "DeleteReferenceStore" {
					region = "ap-northeast-1"
				}
				var body any
				if s.method == "POST" {
					body = map[string]any{}
					if s.write {
						body = omicsImport("s3://genomes/ref/a.fa", "new")
					}
				}
				return func(ctx context.Context) error {
					_, err := send(ctx, region, s.method, path, body)
					return err
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestOmicsSpecificationChanges(t *testing.T) {
	h := omicsHarness(t)
	// Tagged creates check omics:TagResource, as the service authorization reference lists.
	for _, c := range []struct{ path, kind string }{{"/runGroup", "runGroup"}, {"/runCache", "runCache"}, {"/sequencestore", "sequenceStore"}, {"/referencestore", "referenceStore"}} {
		input := map[string]any{"name": "tagged", "tags": map[string]any{"k": "v"}}
		switch c.kind {
		case "runCache":
			input["cacheS3Location"], input["requestId"] = "s3://bucket/cache", "rc"
		case "runGroup":
			input["requestId"] = "rg"
		}
		h.policy.deny = map[string]bool{"omics:TagResource": true}
		r := h.omicsIn("us-east-1", "POST", c.path, input, nil)
		if r.status != 403 {
			t.Fatalf("%s with tags under a TagResource denial: %d %s", c.kind, r.status, r.raw)
		}
		delete(input, "tags")
		r = h.omicsIn("us-east-1", "POST", c.path, input, nil)
		if r.status >= 300 {
			t.Fatalf("%s without tags: %d %s", c.kind, r.status, r.raw)
		}
		h.policy.deny = map[string]bool{}
	}
	// The documented quota of 20 sequence stores per Region.
	for i := 1; i < omicsSequenceStores; i++ {
		expect(t, h.omicsIn("us-east-1", "POST", "/sequencestore", map[string]any{"name": fmt.Sprintf("s%d", i)}, nil), 200, "")
	}
	expect(t, h.omicsIn("us-east-1", "POST", "/sequencestore", map[string]any{"name": "over"}, nil), 402, "ServiceQuotaExceededException")
	// What stays unimplemented answers 501.
	for _, call := range []struct{ method, path string }{
		{"POST", "/sequencestore/1234567890/activationjob"}, {"POST", "/sequencestore/1234567890/upload"}, {"POST", "/run/1234567890/cancel"},
		{"POST", "/variantStore"}, {"POST", "/annotationStore"}, {"POST", "/workflow/1234567890/version"},
	} {
		expect(t, h.omicsIn("us-east-1", call.method, call.path, map[string]any{}, nil), 501, "UnknownOperationException")
	}
}

func TestOmicsReferenceRequiresTheRoutingHeader(t *testing.T) {
	h := omicsHarness(t)
	store := h.omicsStoreID("us-east-1")
	unsigned := httptest.NewRequest("POST", "/referencestore/"+store+"/references", bytes.NewReader([]byte("{}")))
	unsigned.Header.Set("X-Simulator-Region", "us-east-1")
	if h.engine.Owns(unsigned) {
		t.Fatal("an unsigned request without X-Simulator-Service was routed")
	}
	unsigned.Header.Set("X-Simulator-Service", "omics")
	if r := h.do(unsigned); r.status != 200 {
		t.Fatalf("routed request %d %s", r.status, r.raw)
	}
	paths := h.engine.OpenAPI()["omics"]["paths"].(map[string]any)
	post := paths["/referencestore/{referenceStoreId}/importjob"].(map[string]any)["post"].(map[string]any)
	found := false
	for _, p := range post["parameters"].([]any) {
		if param := p.(map[string]any); param["name"] == "X-Simulator-Service" {
			found = param["required"] == true
		}
	}
	if !found {
		t.Fatalf("the served reference does not require the header: %v", post["parameters"])
	}
}
