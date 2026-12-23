package catalog

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

const omicsTestFASTQ = "@r1 synthetic\nACGTN\n+\nIIII!\n@r2\nAC\n+r2\nII\n"

func omicsGzip(text string) string {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	return out.String()
}

func TestOmicsReadSetsAreReadStoredAndExported(t *testing.T) {
	h := omicsHarness(t)
	h.engine.cfg.OmicsExport = func(_ context.Context, tx *sql.Tx, o OmicsObjectRequest, data []byte) error {
		if o.Bucket != "genomes" {
			return &ObjectRefusal{Message: "The output bucket must exist in this Region."}
		}
		_, err := tx.Exec("INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,'','','',?)", o.Bucket, o.Key, data)
		return err
	}
	call := func(status int, code, method, path string, input any) reply {
		t.Helper()
		r := h.rest("omics", method, path, input)
		expect(t, r, status, code)
		return r
	}
	packed := omicsGzip(omicsTestFASTQ)
	h.putObject("genomes", "r1.fastq.gz", packed)
	h.putObject("genomes", "plain.fastq", omicsTestFASTQ)
	genomes := h.omicsStoreID("us-east-1")
	job := str(h.omicsStart(genomes, omicsImport("s3://genomes/ref/a.fa", "genome")).body["id"])
	reference := str(call(200, "", "GET", "/referencestore/"+genomes+"/importjob/"+job, nil).body["sources"].([]any)[0].(map[string]any)["referenceId"])
	referenceARN := "arn:aws:omics:us-east-1:000000000000:referenceStore/" + genomes + "/reference/" + reference
	created := call(200, "", "POST", "/sequencestore", map[string]any{"name": "reads", "eTagAlgorithmFamily": "SHA256up"})
	base := "/sequencestore/" + str(created.body["id"])
	source := func(files map[string]any) map[string]any {
		return map[string]any{"sourceFileType": "FASTQ", "subjectId": "s", "sampleId": "a", "generatedFrom": "made", "referenceArn": referenceARN, "sourceFiles": files, "tags": map[string]any{"team": "a"}}
	}
	request := map[string]any{"roleArn": omicsTestRole, "clientToken": "one", "sources": []any{
		source(map[string]any{"source1": "s3://genomes/r1.fastq.gz", "source2": "s3://genomes/r1.fastq.gz"}), source(map[string]any{"source1": "s3://genomes/plain.fastq"})}}
	h.policy.deny = map[string]bool{"iam:PassRole " + omicsTestRole: true}
	call(403, "AccessDeniedException", "POST", base+"/importjob", request)
	h.policy.deny = map[string]bool{}
	started := call(200, "", "POST", base+"/importjob", request)
	if replay := call(200, "", "POST", base+"/importjob", request); started.body["status"] != "COMPLETED_WITH_FAILURES" || replay.body["id"] != started.body["id"] {
		t.Fatalf("%v %v", started.body, replay.body)
	}
	sources := call(200, "", "GET", base+"/importjob/"+str(started.body["id"]), nil).body["sources"].([]any)
	if failed := sources[1].(map[string]any); failed["status"] != "FAILED" || !strings.Contains(str(failed["statusMessage"]), "only as gzip") {
		t.Fatalf("%v", failed)
	}
	id := str(sources[0].(map[string]any)["readSetId"])
	sum := sha256.Sum256([]byte(omicsTestFASTQ))
	meta := call(200, "", "GET", base+"/readset/"+id+"/metadata", nil).body
	etag, counts := meta["etag"].(map[string]any), meta["sequenceInformation"].(map[string]any)
	if etag["algorithm"] != "FASTQ_SHA256up" || etag["source2"] != hex.EncodeToString(sum[:]) || counts["totalReadCount"] != json.Number("4") || counts["totalBaseCount"] != json.Number("14") {
		t.Fatalf("%v", meta)
	}
	if got := call(200, "", "GET", base+"/readset/"+id+"?partNumber=1&file=SOURCE2", nil); got.raw != packed {
		t.Fatal("the stored bytes differ")
	}
	call(416, "RangeNotSatisfiableException", "GET", base+"/readset/"+id+"?partNumber=2", nil)
	for filter, want := range map[string]int{`{"generatedFrom":"made","createdAfter":"2026-11-06T00:00:00Z"}`: 1, `{"referenceArn":""}`: 0, `{"createdBefore":"2026-11-06T00:00:00Z"}`: 0} {
		if sets := call(200, "", "POST", base+"/readsets", map[string]any{"filter": json.RawMessage(filter)}).body["readSets"].([]any); len(sets) != want {
			t.Fatalf("%s: %v", filter, sets)
		}
	}
	export := map[string]any{"roleArn": omicsTestRole, "destination": "s3://genomes/out/", "sources": []any{map[string]any{"readSetId": id}}}
	if done := call(200, "", "POST", base+"/exportjob", export); done.body["status"] != "COMPLETED" {
		t.Fatalf("%v", done.body)
	}
	var written string
	if err := h.db.QueryRow("SELECT data FROM objects WHERE key=?", "out/"+id+"/import_source2.fastq.gz").Scan(&written); err != nil || written != packed {
		t.Fatalf("export: %v", err)
	}
	call(409, "ConflictException", "DELETE", base, nil)
	call(409, "ConflictException", "DELETE", "/referencestore/"+genomes+"/reference/"+reference, nil)
	deleted := call(200, "", "POST", base+"/readset/batch/delete", map[string]any{"ids": []any{id, "1234567890"}})
	if problems := deleted.body["errors"].([]any); len(problems) != 1 || problems[0].(map[string]any)["id"] != "1234567890" {
		t.Fatalf("%v", deleted.body)
	}
	call(200, "", "DELETE", base, nil)
	left := 0
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_omics_read_set_content)+(SELECT count(*) FROM aws_catalog_resources WHERE kind LIKE 'readSet%')").Scan(&left); err != nil || left != 0 {
		t.Fatalf("left %d %v", left, err)
	}
	budget := int64(20)
	if _, err := omicsFASTQ([]byte(packed), md5.New(), &budget); err == nil || !strings.Contains(err.Error(), "expand") || budget != 0 {
		t.Fatalf("a file beyond the expansion bound: %v, %d left", err, budget)
	}
}

func TestOmicsRunFailsWithoutAnEngine(t *testing.T) {
	h := healthHarness(t)
	workflow := func(token string, files ...string) map[string]any {
		var archive bytes.Buffer
		w := zip.NewWriter(&archive)
		for _, name := range files {
			_, _ = w.Create(name)
		}
		_ = w.Close()
		created := h.rest("omics", "POST", "/workflow", map[string]any{"requestId": token, "definitionZip": archive.Bytes(), "parameterTemplate": map[string]any{"a.b": map[string]any{"description": "d"}}})
		expect(t, created, 201, "")
		return h.rest("omics", "GET", "/workflow/"+str(created.body["id"]), nil).body
	}
	run := func(id any, parameters map[string]any) reply {
		return h.rest("omics", "POST", "/run", map[string]any{"requestId": "r", "roleArn": omicsTestRole, "outputUri": "s3://genomes/out", "workflowId": id, "parameters": parameters})
	}
	mixed := workflow("mixed", "main.wdl", "main.nf")
	if mixed["status"] != "FAILED" || mixed["statusMessage"] != "Zip file contains multiple workflow definition types" {
		t.Fatalf("%v", mixed)
	}
	expect(t, run(mixed["id"], map[string]any{}), 409, "ConflictException")
	good := workflow("good", "x/tasks/a.wdl", ".git/b.nf", "x/main.wdl", "x/other.wdl")
	if good["status"] != "ACTIVE" || good["main"] != "x/main.wdl" || good["engine"] != "WDL" || !strings.Contains(str(good["statusMessage"]), "no WDL") {
		t.Fatalf("%v", good)
	}
	expect(t, run(good["id"], map[string]any{}), 400, "ValidationException")
	started := run(good["id"], map[string]any{"a.b": 1})
	expect(t, started, 201, "")
	got := h.rest("omics", "GET", "/run/"+str(started.body["id"]), nil).body
	if got["status"] != "FAILED" || got["failureReason"] != omicsNoEngine || got["startTime"] != nil || got["storageCapacity"] != json.Number("1200") {
		t.Fatalf("%v", got)
	}
	expect(t, h.rest("omics", "DELETE", "/run/"+str(started.body["id"]), nil), 202, "")
}
