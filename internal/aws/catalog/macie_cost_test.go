package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The review's case: an expression of thirty-nine bounded repeats of a
// thousand took minutes over 128 KiB while it held the store.
func TestMacieRefusesExpressionsAndJobsWhoseMatchingCostIsUnbounded(t *testing.T) {
	l := newMacieLab(t)
	slow := strings.Repeat(`[a-z]{0,1000}`, 39) + `X`
	if len(slow) > 512 {
		t.Fatal("the expression must fit the documented 512 characters")
	}
	for path, input := range map[string]map[string]any{
		"/custom-data-identifiers":      {"name": "slow", "regex": slow},
		"/custom-data-identifiers/test": {"regex": slow, "sampleText": "aaaa"},
	} {
		r := l.call("POST", path, input)
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "more than 1000") {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
	if l.rows("SELECT count(*) FROM aws_catalog_resources") != 0 {
		t.Fatal("a refused expression was stored")
	}

	// Thirty trivial identifiers over four objects of 1 MiB took half a minute; the job is refused before any object is matched.
	l.bucket("us-east-1", "big")
	for i := range 4 {
		l.object("big", fmt.Sprintf("%d.txt", i), strings.Repeat("a", macieObjectBytes))
	}
	var thirty []string
	for i := range 30 {
		thirty = append(thirty, l.identifier(fmt.Sprint("id-", i), `a`, nil))
	}
	before := l.macieState()
	l.faults = nil // The test measures the time of its requests.
	started := time.Now()
	r := l.call("POST", "/jobs", macieJobInput("costly", thirty, "big"))
	if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "too large for the simulator") || l.macieState() != before {
		t.Fatalf("costly job: %d %s", r.status, r.raw)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the refusal took %v", elapsed)
	}

	// The bound is bytes times the weight of the identifiers: three identifiers
	// of three instructions weigh 3*(3+50) = 159, so 536870912/159 = 3376546 bytes fit.
	if macieInstructions(`a`) != 3 {
		t.Fatalf("instructions of a: %d", macieInstructions(`a`))
	}
	l.bucket("us-east-1", "edge")
	fit := macieJobCost / (3 * (3 + macieMatchWeight))
	sizes := []int{macieObjectBytes, macieObjectBytes, macieObjectBytes, fit - 3*macieObjectBytes}
	for i, size := range sizes {
		l.object("edge", fmt.Sprintf("%d.txt", i), strings.Repeat("b", size))
	}
	expect(t, l.call("POST", "/jobs", macieJobInput("fits", thirty[:3], "edge")), 200, "")
	l.object("edge", "3.txt", strings.Repeat("b", sizes[3]+1))
	r = l.call("POST", "/jobs", macieJobInput("one-byte-more", thirty[:3], "edge"))
	if r.status != 400 || !strings.Contains(r.raw, "3376547 bytes to analyze times a regex weight of 159") {
		t.Fatalf("one byte over the bound: %d %s", r.status, r.raw)
	}
	// Unclassifiable objects cost nothing.
	l.object("edge", "ignored.bin", strings.Repeat("b", macieObjectBytes))
	l.object("edge", "3.txt", strings.Repeat("b", sizes[3]))
	expect(t, l.call("POST", "/jobs", macieJobInput("fits-again", thirty[:3], "edge")), 200, "")
	// A fourth identifier raises the weight.
	expect(t, l.call("POST", "/jobs", macieJobInput("four", thirty[:4], "edge")), 400, "ValidationException")
}

func TestMacieAnalyzesOutsideTheWriteTransaction(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	reached := 0
	l.engine.macieAnalyzed = func() {
		reached++
		l.engine.macieAnalyzed = nil
		// Between analysis and commit the store is free: reads and writes of other requests complete.
		expect(t, l.call("GET", "/allow-lists", nil), 200, "")
		expect(t, l.call("POST", "/custom-data-identifiers", map[string]any{"name": "meanwhile", "regex": "x"}), 200, "")
		expect(t, l.call("POST", "/jobs", macieJobInput("inner", []string{id}, "b")), 200, "")
	}
	expect(t, l.call("POST", "/jobs", macieJobInput("outer", []string{id}, "b")), 200, "")
	if reached != 1 || len(l.findingIDs(nil)) != 2 {
		t.Fatalf("seam reached %d times, %d findings", reached, len(l.findingIDs(nil)))
	}
	// A cancelled request never reaches the commit: the analysis itself stops.
	ctx, cancel := context.WithCancel(context.Background())
	read := l.engine.cfg.Macie.Read
	l.engine.cfg.Macie.Read = func(c context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
		cancel()
		return read(context.WithoutCancel(c), tx, region, bucket, key, max)
	}
	l.engine.macieAnalyzed = func() { reached++ }
	if r := l.do(l.request("POST", "/jobs", macieJobInput("cancelled", []string{id}, "b")).WithContext(ctx)); r.status == 200 || reached != 1 {
		t.Fatalf("a cancelled analysis went on to commit: %d, seam %d", r.status, reached)
	}
}

func TestMacieMatchesAfterReleasingTheStore(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	reached := 0
	done := make(chan [2]reply, 1)
	l.engine.macieMatching = func() {
		reached++
		l.engine.macieMatching = nil
		// While the job is matched, a read and a write of other requests complete.
		go func() {
			done <- [2]reply{l.call("GET", "/allow-lists", nil), l.call("POST", "/custom-data-identifiers", map[string]any{"name": "meanwhile", "regex": "x"})}
		}()
		select {
		case replies := <-done:
			done <- replies
		case <-time.After(5 * time.Second):
			t.Error("other requests waited for the store while a Macie job was matched")
		}
	}
	expect(t, l.call("POST", "/jobs", macieJobInput("outer", []string{id}, "b")), 200, "")
	replies := <-done
	expect(t, replies[0], 200, "")
	expect(t, replies[1], 200, "")
	if reached != 1 || len(l.findingIDs(nil)) != 1 {
		t.Fatalf("seam reached %d times, %d findings", reached, len(l.findingIDs(nil)))
	}
}

func TestMacieJobConflictsWhenWhatItAnalyzedChangedBeforeCommit(t *testing.T) {
	for name, change := range map[string]string{
		"object content":                     `UPDATE objects SET etag='"other"' WHERE key='a.txt'`,
		"object size":                        `UPDATE objects SET data=X'454D502D31454D502D32' WHERE key='a.txt'`,
		"object time":                        `UPDATE objects SET modified='2026-10-03T00:00:00Z' WHERE key='a.txt'`,
		"object renamed":                     `UPDATE objects SET key='b.txt' WHERE key='a.txt'`,
		"object added":                       `INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('b','new.bin','x','"e"','2026-10-03T00:00:00Z',X'')`,
		"object deleted":                     `DELETE FROM objects WHERE key='a.txt'`,
		"unanalyzed object":                  `UPDATE objects SET etag='"other"' WHERE key='skipped.bin'`,
		"bucket deleted":                     `DELETE FROM objects; DELETE FROM buckets`,
		"identifier deleted":                 `DELETE FROM aws_catalog_resources WHERE kind='customDataIdentifier'`,
		"identifier replaced":                `UPDATE aws_catalog_resources SET generation=generation+1 WHERE kind='customDataIdentifier'`,
		"identifier re-created under its ID": `UPDATE aws_catalog_resources SET arn=arn||'x' WHERE kind='customDataIdentifier'`,
	} {
		l := newMacieLab(t)
		l.bucket("us-east-1", "b")
		l.object("b", "a.txt", "EMP-1")
		l.object("b", "skipped.bin", "EMP-1")
		id := l.identifier("employee", `EMP-\d`, nil)
		before := l.macieState()
		l.engine.macieAnalyzed = func() { inject(t, l.db, strings.Split(change, "; ")...) }
		r := l.call("POST", "/jobs", macieJobInput("changing", []string{id}, "b"))
		if r.status != 409 || r.code() != "ConflictException" || !strings.Contains(r.raw, "changed while it was analyzed") || l.macieState() != before {
			t.Errorf("%s: %d %s, state %s", name, r.status, r.raw, l.macieState())
		}
	}
	// Nothing changed: the same analysis commits, and what it stored is what it read.
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	l.engine.macieAnalyzed = func() {}
	expect(t, l.call("POST", "/jobs", macieJobInput("steady", []string{id}, "b")), 200, "")

	// A client token that expires between the analysis and the commit is not replayed and not run blind.
	first := l.ok("POST", "/jobs", macieJobInput("expiring", []string{id}, "b"))
	inject(t, l.db, "DELETE FROM objects", "DELETE FROM buckets")
	if again := l.ok("POST", "/jobs", macieJobInput("expiring", []string{id}, "b")); again["jobId"] != first["jobId"] {
		t.Fatal("a stored client token must replay its job even after the bucket is gone")
	}
	state := l.macieState()
	l.engine.macieAnalyzed = func() { l.now = l.now.Add(24 * time.Hour) }
	r := l.call("POST", "/jobs", macieJobInput("expiring", []string{id}, "b"))
	if r.status != 409 || r.code() != "ConflictException" || l.macieState() != state {
		t.Fatalf("expired token: %d %s", r.status, r.raw)
	}
}

func TestMacieJobTextAndTagsFollowTheTaggingRules(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	id := l.identifier("employee", `EMP-\d`, nil)
	before := l.macieState()
	n := 0
	job := func(change func(map[string]any)) reply {
		n++
		input := macieJobInput(fmt.Sprint("text-", n), []string{id}, "b")
		change(input)
		return l.call("POST", "/jobs", input)
	}
	for name, tags := range map[string]map[string]any{
		"reserved key":             {"aws:x": "v"},
		"reserved key, other case": {"AwS:x": "v"},
		"reserved value":           {"k": "aws:v"},
		"reserved value, capitals": {"k": "AWS:v"},
		"NUL in a key":             {"a\x00": "v"},
		"NUL in a value":           {"k": "\x00"},
		"newline in a value":       {"k": "a\nb"},
		"exclamation mark":         {"k!": "v"},
		"comma in a value":         {"k": "a,b"},
		"asterisk":                 {"k*": "v"},
	} {
		r := job(func(i map[string]any) { i["tags"] = tags })
		if r.status != 400 || r.code() != "ValidationException" || l.macieState() != before {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for name, change := range map[string]func(map[string]any){
		"NUL in the name":            func(i map[string]any) { i["name"] = "a\x00b" },
		"tab in the name":            func(i map[string]any) { i["name"] = "a\tb" },
		"control in the description": func(i map[string]any) { i["description"] = "\x01" },
		"newline in the description": func(i map[string]any) { i["description"] = "a\nb" },
	} {
		r := job(change)
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "control characters") || l.macieState() != before {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	accepted := job(func(i map[string]any) {
		i["name"], i["description"] = "Überprüfung 検査 2026", "weekly scan — café"
		i["tags"] = map[string]any{"cost center_1.a:b/c=d+e-f@g": "Tokyo 東京 1", "aws": "awsome", "kaws:": "x aws:"}
	})
	expect(t, accepted, 200, "")
	described := l.ok("GET", "/jobs/"+str(accepted.body["jobId"]), nil)
	if described["name"] != "Überprüfung 検査 2026" || at(described, "tags.aws") != "awsome" || len(described["tags"].(map[string]any)) != 3 {
		t.Fatalf("job %v", described)
	}
}

func TestMacieJobIgnoresAByteOrderMarkAndFolderMarkers(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "bom.txt", "\ufeffEMP-1 here")
	l.object("b", "folder.txt/", "EMP-2")
	l.object("b", ".txt", "EMP-3")
	l.job([]string{l.identifier("employee", `EMP-\d`, nil)}, "b")
	found := l.findings(l.findingIDs(nil)...)
	if len(found) != 1 || at(found[0], "resourcesAffected.s3Object.key") != "bom.txt" {
		t.Fatalf("findings %v", found)
	}
	// The mark is not a character of the first line, and the size is the object's.
	if at(found[0], "classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.0.startColumn") != json.Number("1") ||
		at(found[0], "classificationDetails.result.sizeClassified") != json.Number("13") || at(found[0], "resourcesAffected.s3Object.size") != json.Number("13") {
		t.Fatalf("finding %v", found[0])
	}
	bucket := l.ok("POST", "/datasources/s3", map[string]any{})["buckets"].([]any)[0]
	if at(bucket, "classifiableObjectCount") != json.Number("1") || at(bucket, "unclassifiableObjectCount.fileType") != json.Number("2") {
		t.Fatalf("bucket %v", bucket)
	}
}
