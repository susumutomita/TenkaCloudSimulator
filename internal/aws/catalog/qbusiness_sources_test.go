package catalog

import (
	"context"
	"database/sql"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// qbBucket stands in for the local S3 store and the role that reads it; the
// boto3 script test/e2e/qbusiness_chat.py runs the real ones. No test function
// holds the double, so the harness also sends its requests with storage and
// authorization failures.
type qbBucket struct {
	objects map[string]string
	refusal error
	denied  [2]string // the grant that the role lacks
}

func (b *qbBucket) read(_ context.Context, _ *sql.Tx, read ComprehendS3Request) (out []ComprehendS3Object, _ error) {
	if slices.Contains(read.Needs, b.denied) {
		return nil, &ComprehendS3Error{Message: "Access denied: " + b.denied[0]}
	}
	for _, key := range slices.Sorted(maps.Keys(b.objects)) {
		body := b.objects[key]
		if read.Exact && key == read.Key || read.Select != nil && read.Select(key, len(body)) {
			out = append(out, ComprehendS3Object{Key: key, Data: []byte(body)})
		}
	}
	if b.refusal == nil && read.Exact && out == nil {
		return nil, &ComprehendS3Error{Message: "no such object"}
	}
	return out, b.refusal
}

func TestQBusinessS3SourceMakesTheIndexWhatTheBucketHolds(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	s3 := &qbBucket{objects: map[string]string{
		"docs/travel.txt":                    "Hotel stays are limited to three nights.",
		"docs/menu.md":                       "Soup on Fridays.",
		"docs/scan.pdf":                      "%PDF",
		"private/pay.txt":                    "Hotel payroll.",
		"meta/docs/travel.txt.metadata.json": `{"DocumentId":"travel","Title":"Travel handbook","Attributes":{"_source_uri":"https://intranet.example.com/travel","_created_at":"2026-01-02T03:04:05Z","floor":3}}`,
	}}
	h.engine.cfg.QBusinessS3 = s3.read
	settings := func(more map[string]any) map[string]any {
		return map[string]any{"type": "S3", "syncMode": "FULL_CRAWL", "connectionConfiguration": map[string]any{"repositoryEndpointMetadata": map[string]any{"BucketName": "handbooks"}},
			"repositoryConfigurations": map[string]any{"document": map[string]any{"fieldMappings": []any{}}}, "additionalProperties": more}
	}
	base := "/applications/" + s.app + "/indices/" + s.index + "/datasources"
	create := map[string]any{"displayName": "s3", "roleArn": "arn:aws:iam::000000000000:role/q", "configuration": settings(map[string]any{"inclusionPrefixes": []any{"docs/"}, "metadataFilesPrefix": "meta"})}
	for member, value := range map[string]any{
		"syncSchedule": "cron(0 0 * * ? *)", "vpcConfiguration": map[string]any{"subnetIds": []any{"subnet-1"}, "securityGroupIds": []any{"sg-1"}}, "roleArn": nil,
	} {
		input := map[string]any{"displayName": "s3", "roleArn": create["roleArn"], "configuration": create["configuration"], member: value}
		if value == nil {
			delete(input, member)
		}
		expect(t, h.qb("POST", base, input), 400, "ValidationException")
	}
	mapping := map[string]any{"indexFieldName": "s3_id", "indexFieldType": "STRING", "dataSourceFieldName": "s3_document_id"}
	for _, configuration := range []map[string]any{
		settings(map[string]any{"inclusionPatterns": []any{"*.pdf"}}),
		settings(map[string]any{"maxFileSizeInMegaBytes": 50}),
		with(settings(map[string]any{}), "type", nil, "TYPE", "S3"),
		with(settings(map[string]any{}), "version", "zzz"),
		with(settings(map[string]any{}), "version", ""),
		with(settings(map[string]any{}), "repositoryConfigurations", map[string]any{"document": map[string]any{"fieldMappings": []any{mapping, mapping}}}),
	} {
		got := h.qb("POST", base, with(create, "configuration", configuration))
		if expect(t, got, 400, "ValidationException"); strings.Contains(got.raw, "struct") {
			t.Fatal(got.raw)
		}
	}
	h.policy.deny["iam:PassRole"] = true
	expect(t, h.qb("POST", base, create), 403, "AccessDeniedException")
	delete(h.policy.deny, "iam:PassRole")
	made := h.qb("POST", base, create)
	expect(t, made, 200, "")
	id := str(made.body["dataSourceId"])
	expect(t, h.qb("PUT", base+"/"+id, map[string]any{"roleArn": ""}), 400, "ValidationException")
	expect(t, h.qbPut(s, qbDoc("inline", "", "Inline hotel note.")), 200, "")

	sync := func(status string, scanned, added, modified, deleted, failed string) map[string]any {
		t.Helper()
		expect(t, h.qb("POST", base+"/"+id+"/startsync", nil), 200, "")
		job := items(t, h.qb("GET", base+"/"+id+"/syncjobs?maxResults=1", nil), "history")[0].(map[string]any)
		want := map[string]any{"documentsScanned": scanned, "documentsAdded": added, "documentsModified": modified, "documentsDeleted": deleted, "documentsFailed": failed}
		if status == "FAILED" {
			want = map[string]any{}
		}
		if job["status"] != status || !reflect.DeepEqual(job["metrics"], want) {
			t.Fatalf("sync job %v, want %s %v", job, status, want)
		}
		return job
	}
	listed := func(query string) string {
		t.Helper()
		ids := []string{}
		for _, d := range items(t, h.qb("GET", "/applications/"+s.app+"/index/"+s.index+"/documents"+query, nil), "documentDetailList") {
			ids = append(ids, str(d.(map[string]any)["documentId"]))
		}
		return strings.Join(ids, " ")
	}
	const menu = "s3://handbooks/docs/menu.md"
	job := sync("INCOMPLETE", "3", "2", "0", "0", "1")
	if message := str(job["error"].(map[string]any)["errorMessage"]); !strings.HasPrefix(message, "docs/scan.pdf: ") {
		t.Fatalf("failed document %q", message)
	}
	if got := listed("?dataSourceIds=" + id); got != menu+" travel" {
		t.Fatalf("documents of the source %q", got)
	}
	hit := items(t, h.qbSearch(s, "nights", nil), "relevantContent")[0].(map[string]any)
	if hit["documentTitle"] != "Travel handbook" || hit["documentUri"] != "https://intranet.example.com/travel" || len(hit["documentAttributes"].([]any)) != 3 {
		t.Fatalf("metadata %v", hit)
	}
	delete(s3.objects, "docs/scan.pdf")
	sync("SUCCEEDED", "2", "0", "0", "0", "0")
	s3.objects["docs/travel.txt"] = "Hotel stays need approval."
	delete(s3.objects, "docs/menu.md")
	sync("SUCCEEDED", "1", "0", "1", "1", "0")

	// An object that moved to another key still holds the same document.
	h.now = h.now.Add(time.Hour)
	for _, key := range []string{"docs/travel.txt", "meta/docs/travel.txt.metadata.json"} {
		s3.objects[strings.Replace(key, "travel", "trip", 1)] = s3.objects[key]
		delete(s3.objects, key)
	}
	sync("SUCCEEDED", "1", "0", "1", "0", "0")
	moved := items(t, h.qb("GET", "/applications/"+s.app+"/index/"+s.index+"/documents?dataSourceIds="+id, nil), "documentDetailList")[0].(map[string]any)
	if moved["documentId"] != "travel" || moved["createdAt"] == moved["updatedAt"] {
		t.Fatalf("moved document %v", moved)
	}

	// A job that cannot read, or that would pass the limits, changes nothing.
	s3.refusal = &ComprehendS3Error{Message: "Access denied: role q may not list bucket handbooks."}
	s3.objects["docs/travel.txt"] = "Changed."
	if job := sync("FAILED", "", "", "", "", ""); str(job["error"].(map[string]any)["errorMessage"]) != s3.refusal.Error() {
		t.Fatalf("failed job %v", job)
	}
	s3.refusal = nil
	s3.objects["docs/big.txt"] = strings.Repeat("a", qbMaxText)
	sync("FAILED", "", "", "", "", "")
	delete(s3.objects, "docs/big.txt")
	application := "arn:aws:qbusiness:us-east-1:000000000000:application/" + s.app
	for _, resource := range []string{application, application + "/index/" + s.index} {
		for _, action := range []string{"qbusiness:BatchPutDocument", "qbusiness:BatchDeleteDocument"} {
			s3.denied = [2]string{action, resource}
			sync("FAILED", "", "", "", "", "")
		}
	}
	s3.denied = [2]string{}
	// A failure of the store is not a failed job: it is reported and not recorded.
	jobs := func() (n int) {
		if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_qbusiness_syncs").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := jobs()
	if _, err := h.db.Exec("CREATE TRIGGER disk_full BEFORE INSERT ON aws_qbusiness_documents BEGIN SELECT RAISE(ABORT,'disk'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.qb("POST", base+"/"+id+"/startsync", nil), 500, "")
	if _, err := h.db.Exec("DROP TRIGGER disk_full"); err != nil || jobs() != before {
		t.Fatalf("%d jobs after a failed write, before %d, %v", jobs(), before, err)
	}
	if got := items(t, h.qbSearch(s, "approval", nil), "relevantContent"); len(got) != 1 || listed("") != "inline travel" {
		t.Fatalf("a failed job changed the index: %v %s", got, listed(""))
	}

	// The deletion safeguard keeps documents that vanished from the bucket.
	expect(t, h.qb("PUT", base+"/"+id, map[string]any{"configuration": settings(map[string]any{"enableDeletionProtection": "true"})}), 200, "")
	s3.objects = map[string]string{}
	sync("SUCCEEDED", "0", "0", "0", "0", "0")
	for key, metadata := range map[string]string{"a.txt": `{"Title":"a"}]`, "b.txt": `{"documentid":"b"}`, "c.txt": `{"Attributes":{"k":""}}`} {
		s3.objects[key], s3.objects[key+qbMetadata] = "Text.", metadata
	}
	sync("INCOMPLETE", "3", "0", "0", "0", "3")

	// An access control list cannot be enforced, so the version that was indexed
	// without it goes too, even past the deletion safeguard.
	s3.objects = map[string]string{"pay.txt": "Payroll.", "pay.txt" + qbMetadata: `{"DocumentId":"pay"}`}
	sync("SUCCEEDED", "1", "1", "0", "0", "0")
	expect(t, h.qb("PUT", base+"/"+id, map[string]any{"configuration": settings(map[string]any{"enableDeletionProtection": "true", "maxFileSizeInMegaBytes": "1"})}), 200, "")
	for _, list := range []string{`[]`, `[`, `[{"Name":"hr","Type":"GROUP","Access":"ALLOW"}` + strings.Repeat(" ", 1<<20) + `]`} {
		s3.objects["pay.txt"+qbMetadata] = `{"DocumentId":"pay","AccessControlList":` + list + `}`
		sync("INCOMPLETE", "1", "0", "0", "1", "1")
		if got := listed("?dataSourceIds=" + id); got != "travel" {
			t.Fatalf("documents after an access control list %q", got)
		}
		s3.objects["pay.txt"+qbMetadata] = `{"DocumentId":"pay"}`
		sync("SUCCEEDED", "1", "1", "0", "0", "0")
	}

	object := func(key string) map[string]any {
		return map[string]any{"roleArn": create["roleArn"], "documents": []any{map[string]any{"id": "object", "contentType": "PLAIN_TEXT", "content": map[string]any{"s3": map[string]any{"bucket": "handbooks", "key": key}}}}}
	}
	s3.objects["one.txt"] = "One object."
	expect(t, h.qb("POST", s.docs(), object("absent.txt")), 400, "ValidationException")
	expect(t, h.qb("POST", s.docs(), object("one.txt")), 200, "")
	h.policy.deny["qbusiness:StartDataSourceSyncJob arn:aws:qbusiness:us-east-1:000000000000:application/"+s.app+"/index/"+s.index+"/data-source/"+id] = true
	expect(t, h.qb("POST", base+"/"+id+"/startsync", nil), 403, "AccessDeniedException")

	expect(t, h.qb("DELETE", base+"/"+id, nil), 200, "")
	if got := listed(""); got != "inline object" {
		t.Fatalf("after the data source was deleted %q", got)
	}
	expect(t, h.qb("POST", base, create), 200, "")
	expect(t, h.qb("DELETE", "/applications/"+s.app, nil), 200, "")
	for _, table := range []string{"aws_catalog_resources", "aws_qbusiness_documents", "aws_qbusiness_syncs"} {
		var n int
		if err := h.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s keeps %d rows, %v", table, n, err)
		}
	}
}
