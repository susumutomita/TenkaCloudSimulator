package catalog

import (
	"context"
	"database/sql"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A double stands in for the local S3 store and the role that reads it; the
// boto3 script test/e2e/qbusiness_chat.py runs the real ones.
func TestQBusinessS3SourceMakesTheIndexWhatTheBucketHolds(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	bucket := map[string]string{
		"docs/travel.txt":                    "Hotel stays are limited to three nights.",
		"docs/menu.md":                       "Soup on Fridays.",
		"docs/scan.pdf":                      "%PDF",
		"private/pay.txt":                    "Hotel payroll.",
		"meta/docs/travel.txt.metadata.json": `{"DocumentId":"travel","Title":"Travel handbook","Attributes":{"_source_uri":"https://intranet.example.com/travel","_created_at":"2026-01-02T03:04:05Z","floor":3}}`,
	}
	var refusal error
	h.engine.cfg.QBusinessS3 = func(_ context.Context, _ *sql.Tx, read ComprehendS3Request) (out []ComprehendS3Object, _ error) {
		for _, key := range slices.Sorted(maps.Keys(bucket)) {
			body := bucket[key]
			if read.Exact && key == read.Key || read.Select != nil && read.Select(key, len(body)) {
				out = append(out, ComprehendS3Object{Key: key, Data: []byte(body)})
			}
		}
		if refusal == nil && read.Exact && out == nil {
			return nil, &ComprehendS3Error{Message: "no such object"}
		}
		return out, refusal
	}
	settings := func(more map[string]any) map[string]any {
		return map[string]any{"type": "S3", "syncMode": "FULL_CRAWL", "connectionConfiguration": map[string]any{"repositoryEndpointMetadata": map[string]any{"BucketName": "handbooks"}},
			"repositoryConfigurations": map[string]any{"document": map[string]any{"fieldMappings": []any{}}}, "additionalProperties": more}
	}
	base := "/applications/" + s.app + "/indices/" + s.index + "/datasources"
	create := map[string]any{"displayName": "s3", "roleArn": "arn:aws:iam::000000000000:role/q", "configuration": settings(map[string]any{"inclusionPrefixes": []any{"docs/"}, "metadataFilesPrefix": "meta"})}
	for member, value := range map[string]any{
		"syncSchedule": "cron(0 0 * * ? *)", "vpcConfiguration": map[string]any{"subnetIds": []any{"subnet-1"}, "securityGroupIds": []any{"sg-1"}}, "roleArn": nil,
		"configuration": settings(map[string]any{"inclusionPatterns": []any{"*.pdf"}}),
	} {
		input := map[string]any{"displayName": "s3", "roleArn": create["roleArn"], "configuration": create["configuration"], member: value}
		if value == nil {
			delete(input, member)
		}
		expect(t, h.qb("POST", base, input), 400, "ValidationException")
	}
	h.policy.deny["iam:PassRole"] = true
	expect(t, h.qb("POST", base, create), 403, "AccessDeniedException")
	delete(h.policy.deny, "iam:PassRole")
	made := h.qb("POST", base, create)
	expect(t, made, 200, "")
	id := str(made.body["dataSourceId"])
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
	delete(bucket, "docs/scan.pdf")
	sync("SUCCEEDED", "2", "0", "0", "0", "0")
	bucket["docs/travel.txt"] = "Hotel stays need approval."
	delete(bucket, "docs/menu.md")
	sync("SUCCEEDED", "1", "0", "1", "1", "0")

	// A job that cannot read, or that would pass the limits, changes nothing.
	refusal = &ComprehendS3Error{Message: "Access denied: role q may not list bucket handbooks."}
	bucket["docs/travel.txt"] = "Changed."
	if job := sync("FAILED", "", "", "", "", ""); str(job["error"].(map[string]any)["errorMessage"]) != refusal.Error() {
		t.Fatalf("failed job %v", job)
	}
	refusal = nil
	bucket["docs/big.txt"] = strings.Repeat("a", qbMaxText)
	sync("FAILED", "", "", "", "", "")
	delete(bucket, "docs/big.txt")
	if got := items(t, h.qbSearch(s, "approval", nil), "relevantContent"); len(got) != 1 || listed("") != "inline travel" {
		t.Fatalf("a failed job changed the index: %v %s", got, listed(""))
	}

	// The deletion safeguard keeps documents that vanished from the bucket.
	expect(t, h.qb("PUT", base+"/"+id, map[string]any{"configuration": settings(map[string]any{"enableDeletionProtection": "true"})}), 200, "")
	delete(bucket, "docs/travel.txt")
	bucket = map[string]string{}
	sync("SUCCEEDED", "0", "0", "0", "0", "0")

	object := func(key string) map[string]any {
		return map[string]any{"roleArn": create["roleArn"], "documents": []any{map[string]any{"id": "object", "contentType": "PLAIN_TEXT", "content": map[string]any{"s3": map[string]any{"bucket": "handbooks", "key": key}}}}}
	}
	bucket["one.txt"] = "One object."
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
