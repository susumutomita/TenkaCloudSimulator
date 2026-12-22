package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMacieJobRefusalsChangeNothing(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "docs")
	l.bucket("ap-northeast-1", "tokyo")
	l.object("docs", "a.txt", "EMP-1234")
	id := l.identifier("employee", `EMP-\d{4}`, nil)
	other := l.identifier("other", `x`, nil)
	before := l.macieState()
	with := func(change func(input map[string]any)) map[string]any {
		input := macieJobInput("refused", []string{id}, "docs")
		change(input)
		return input
	}
	definition := func(input map[string]any) map[string]any { return input["s3JobDefinition"].(map[string]any) }
	many := func(n int, format string) []any {
		var out []any
		for i := range n {
			out = append(out, fmt.Sprintf(format, i))
		}
		return out
	}
	for name, c := range map[string]struct {
		input    map[string]any
		status   int
		code     string
		fragment string
	}{
		"scheduled job":          {with(func(i map[string]any) { i["jobType"] = "SCHEDULED" }), 400, "ValidationException", "ONE_TIME"},
		"schedule frequency":     {with(func(i map[string]any) { i["scheduleFrequency"] = map[string]any{"dailySchedule": map[string]any{}} }), 400, "ValidationException", "scheduleFrequency"},
		"allow lists":            {with(func(i map[string]any) { i["allowListIds"] = []any{"x"} }), 400, "ValidationException", "allowListIds"},
		"managed identifier ids": {with(func(i map[string]any) { i["managedDataIdentifierIds"] = []any{"NAME"} }), 400, "ValidationException", "managedDataIdentifierIds"},
		"initial run":            {with(func(i map[string]any) { i["initialRun"] = true }), 400, "ValidationException", "initialRun"},
		"selector omitted":       {with(func(i map[string]any) { delete(i, "managedDataIdentifierSelector") }), 400, "ValidationException", "NONE"},
		"selector ALL":           {with(func(i map[string]any) { i["managedDataIdentifierSelector"] = "ALL" }), 400, "ValidationException", "NONE"},
		"selector RECOMMENDED":   {with(func(i map[string]any) { i["managedDataIdentifierSelector"] = "RECOMMENDED" }), 400, "ValidationException", "NONE"},
		"sampling":               {with(func(i map[string]any) { i["samplingPercentage"] = 99 }), 400, "ValidationException", "samplingPercentage"},
		"long name":              {with(func(i map[string]any) { i["name"] = strings.Repeat("n", 501) }), 400, "ValidationException", "1-500"},
		"empty name":             {with(func(i map[string]any) { i["name"] = "" }), 400, "ValidationException", "1-500"},
		"long description":       {with(func(i map[string]any) { i["description"] = strings.Repeat("d", 201) }), 400, "ValidationException", "200"},
		"no identifier":          {with(func(i map[string]any) { i["customDataIdentifierIds"] = []any{} }), 400, "ValidationException", "1-30"},
		"identifiers omitted":    {with(func(i map[string]any) { delete(i, "customDataIdentifierIds") }), 400, "ValidationException", "1-30"},
		"31 identifiers":         {with(func(i map[string]any) { i["customDataIdentifierIds"] = many(31, "id-%d") }), 400, "ValidationException", "1-30"},
		"repeated identifier":    {with(func(i map[string]any) { i["customDataIdentifierIds"] = []any{id, other, id} }), 400, "ValidationException", "more than once"},
		"bucket criteria":        {with(func(i map[string]any) { definition(i)["bucketCriteria"] = map[string]any{} }), 400, "ValidationException", "bucketCriteria"},
		"scoping":                {with(func(i map[string]any) { definition(i)["scoping"] = map[string]any{} }), 400, "ValidationException", "scoping"},
		"no bucket definitions":  {with(func(i map[string]any) { delete(definition(i), "bucketDefinitions") }), 400, "ValidationException", "at least one bucket"},
		"empty bucket list":      {with(func(i map[string]any) { i["s3JobDefinition"] = macieJobInput("", nil)["s3JobDefinition"] }), 400, "ValidationException", "at least one bucket"},
		"1001 buckets": {with(func(i map[string]any) {
			at(i, "s3JobDefinition.bucketDefinitions.0").(map[string]any)["buckets"] = many(1001, "b-%d")
		}), 400, "ValidationException", "1000 buckets"},
		"another account": {with(func(i map[string]any) {
			at(i, "s3JobDefinition.bucketDefinitions.0").(map[string]any)["accountId"] = "111111111111"
		}), 400, "ValidationException", "member accounts"},
		"missing bucket":           {macieJobInput("refused", []string{id}, "docs", "absent"), 400, "ValidationException", "absent does not exist in this Region"},
		"bucket of another Region": {macieJobInput("refused", []string{id}, "tokyo"), 400, "ValidationException", "tokyo does not exist in this Region"},
		"missing identifier":       {macieJobInput("refused", []string{id, "00000000-0000-4000-8000-000000000000"}, "docs"), 404, "ResourceNotFoundException", "00000000-0000-4000-8000-000000000000 does not exist"},
		"identifier named by name": {macieJobInput("refused", []string{"employee"}, "docs"), 404, "ResourceNotFoundException", "employee does not exist"},
		"long tag key":             {with(func(i map[string]any) { i["tags"] = map[string]any{strings.Repeat("k", 129): "v"} }), 400, "ValidationException", "tag key"},
		"empty tag key":            {with(func(i map[string]any) { i["tags"] = map[string]any{"": "v"} }), 400, "ValidationException", "tag key"},
		"long tag value":           {with(func(i map[string]any) { i["tags"] = map[string]any{"k": strings.Repeat("v", 257)} }), 400, "ValidationException", "tag key"},
		"51 tags":                  {with(func(i map[string]any) { i["tags"] = manyTags(51) }), 400, "ValidationException", "At most 50 tags"},
		"missing token":            {with(func(i map[string]any) { delete(i, "clientToken") }), 400, "ValidationException", "clientToken"},
		"unknown member":           {with(func(i map[string]any) { i["priority"] = 1 }), 400, "ValidationException", "priority"},
		"definition of wrong type": {with(func(i map[string]any) { i["s3JobDefinition"] = "docs" }), 400, "ValidationException", ""},
		"identifier of wrong type": {with(func(i map[string]any) { i["customDataIdentifierIds"] = []any{1} }), 400, "ValidationException", ""},
	} {
		r := l.call("POST", "/jobs", c.input)
		if r.status != c.status || r.code() != c.code || !strings.Contains(r.raw, c.fragment) {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
		if after := l.macieState(); after != before {
			t.Fatalf("%s changed state: %s, was %s", name, after, before)
		}
	}
	// What the refusals guard is accepted at its bound.
	accepted := with(func(i map[string]any) {
		i["clientToken"], i["samplingPercentage"], i["initialRun"] = "accepted", 100, false
		i["name"], i["description"] = strings.Repeat("n", 500), strings.Repeat("d", 200)
		tags := manyTags(49)
		tags[strings.Repeat("k", 128)] = strings.Repeat("v", 256)
		i["tags"] = tags
	})
	job := l.ok("GET", "/jobs/"+str(l.ok("POST", "/jobs", accepted)["jobId"]), nil)
	if fmt.Sprint(job["samplingPercentage"]) != "100" || job["initialRun"] != false || len(str(job["description"])) != 200 {
		t.Fatalf("job %v", job)
	}
}

func TestMacieJobSkipsWhatItCannotAnalyzeAndBoundsItsInput(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "mixed")
	id := l.identifier("secret", `SECRET`, nil)
	l.object("mixed", "big.txt", "SECRET"+strings.Repeat(" ", macieObjectBytes-5))
	l.object("mixed", "edge.txt", "SECRET"+strings.Repeat(" ", macieObjectBytes-6))
	l.object("mixed", "binary.txt", "SECRET\xff\xfe")
	l.object("mixed", "table.csv", "SECRET")
	l.object("mixed", "record.json", `{"a":"SECRET"}`)
	l.object("mixed", "noextension", "SECRET")
	l.object("mixed", "page.html", "<p>SECRET</p>")
	jobID := l.job([]string{id}, "mixed")
	var keys []string
	for _, f := range l.findings(l.findingIDs(nil)...) {
		keys = append(keys, str(at(f, "resourcesAffected.s3Object.key")))
		if at(f, "classificationDetails.jobId") != jobID {
			t.Fatalf("finding %v", f)
		}
	}
	if fmt.Sprint(keys) != "[edge.txt page.html]" {
		t.Fatalf("findings for %v", keys)
	}

	// The byte bound counts the objects a job would analyze, and only those.
	l.bucket("us-east-1", "heavy")
	for i := range 4 {
		l.object("heavy", fmt.Sprintf("%d.txt", i), strings.Repeat("x", macieObjectBytes))
		l.object("heavy", fmt.Sprintf("%d.bin", i), strings.Repeat("x", macieObjectBytes))
	}
	before := l.macieState()
	l.job([]string{id}, "heavy")
	l.object("heavy", "one-more.txt", "x")
	r := l.call("POST", "/jobs", macieJobInput("bytes", []string{id}, "heavy"))
	if r.status != 400 || !strings.Contains(r.raw, "4194304 bytes") {
		t.Fatalf("byte bound: %d %s", r.status, r.raw)
	}

	// The object bound counts every listed object of the job's buckets together.
	l.bucket("us-east-1", "many-a")
	l.bucket("us-east-1", "many-b")
	inject(t, l.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000)
		INSERT INTO objects(bucket,key,content_type,etag,modified,data) SELECT 'many-a','k'||i||'.bin','x','"e"','`+macieObjectTime+`',X'' FROM n`)
	l.job([]string{id}, "many-a")
	l.object("many-b", "one.txt", "SECRET")
	r = l.call("POST", "/jobs", macieJobInput("objects", []string{id}, "many-a", "many-b"))
	if r.status != 400 || !strings.Contains(r.raw, "at most 1000 objects") {
		t.Fatalf("object bound: %d %s", r.status, r.raw)
	}
	if want := strings.Replace(before, "1 jobs", "3 jobs", 1); strings.Replace(l.macieState(), "3 tokens", "1 tokens", 1) != want {
		t.Fatalf("state %s, want %s with three tokens", l.macieState(), want)
	}
	// A bucket named twice is read once.
	l.bucket("us-east-1", "twice")
	l.object("twice", "a.txt", "SECRET")
	l.job([]string{id}, "twice", "twice")
	if got := l.findingIDs(map[string]any{"findingCriteria": map[string]any{"criterion": map[string]any{"resourcesAffected.s3Bucket.name": map[string]any{"eq": []any{"twice"}}}}}); len(got) != 1 {
		t.Fatalf("findings of a bucket named twice: %v", got)
	}
}

func TestMacieJobUsesSeverityAndEveryIdentifierOfTheJob(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "low.txt", "A1")
	l.object("b", "high.txt", "A1 A2 A3 B7")
	l.object("b", "below.txt", "B7")
	a := l.identifier("alpha", `A\d`, map[string]any{"severityLevels": []any{
		map[string]any{"occurrencesThreshold": 1, "severity": "LOW"}, map[string]any{"occurrencesThreshold": 3, "severity": "HIGH"}}})
	b := l.identifier("beta", `B\d`, map[string]any{"severityLevels": []any{map[string]any{"occurrencesThreshold": 2, "severity": "MEDIUM"}}})
	l.job([]string{b, a}, "b")
	got := map[string]string{}
	for _, f := range l.findings(l.findingIDs(nil)...) {
		names := []string{}
		for _, d := range at(f, "classificationDetails.result.customDataIdentifiers.detections").([]any) {
			names = append(names, str(at(d, "name")))
		}
		got[str(at(f, "resourcesAffected.s3Object.key"))] = fmt.Sprint(at(f, "severity.description"), at(f, "severity.score"), names)
	}
	// below.txt holds one beta occurrence, under beta's lowest threshold of two: no finding.
	if fmt.Sprint(got) != "map[high.txt:High3[alpha] low.txt:Low1[alpha]]" {
		t.Fatalf("findings %v", got)
	}
}

func TestMacieJobsReplayClientTokensWithoutRunningAgain(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	input := macieJobInput("token", []string{id}, "b")
	first := l.ok("POST", "/jobs", input)
	l.object("b", "later.txt", "EMP-2")
	state := l.macieState()
	if again := l.ok("POST", "/jobs", input); again["jobId"] != first["jobId"] || l.macieState() != state {
		t.Fatalf("replay %v, state %s", again, l.macieState())
	}
	changed := macieJobInput("token", []string{id}, "b")
	changed["description"] = "different"
	expect(t, l.call("POST", "/jobs", changed), 409, "ConflictException")
	if l.macieState() != state {
		t.Fatal("a refused token changed state")
	}
	if l.job([]string{id}, "b") == first["jobId"] || len(l.findingIDs(nil)) != 3 {
		t.Fatal("a new token must run a new job over the current objects")
	}
}

func TestMacieStateSurvivesRestartAndStaysInItsRegion(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "east")
	l.bucket("ap-northeast-1", "tokyo")
	l.object("east", "a.txt", "EMP-1")
	l.object("tokyo", "t.txt", "EMP-2 EMP-3")
	east := l.identifier("employee", `EMP-\d`, nil)
	tokyo := str(l.in("ap-northeast-1", "POST", "/custom-data-identifiers", map[string]any{"name": "employee", "regex": `EMP-\d`}).body["customDataIdentifierId"])
	eastJob := l.job([]string{east}, "east")
	created := l.in("ap-northeast-1", "POST", "/jobs", macieJobInput("tokyo", []string{tokyo}, "tokyo"))
	expect(t, created, 200, "")
	tokyoJob := str(created.body["jobId"])
	// An identifier of another Region is not found.
	expect(t, l.call("POST", "/jobs", macieJobInput("cross", []string{tokyo}, "east")), 404, "ResourceNotFoundException")

	check := func(l *macieLab) {
		t.Helper()
		expect(t, l.call("GET", "/jobs/"+tokyoJob, nil), 404, "ResourceNotFoundException")
		expect(t, l.in("ap-northeast-1", "GET", "/jobs/"+eastJob, nil), 404, "ResourceNotFoundException")
		for region, want := range map[string][2]string{"us-east-1": {eastJob, "east"}, "ap-northeast-1": {tokyoJob, "tokyo"}} {
			jobs := l.in(region, "POST", "/jobs/list", map[string]any{}).body["items"].([]any)
			buckets := l.in(region, "POST", "/datasources/s3", map[string]any{}).body["buckets"].([]any)
			ids := l.in(region, "POST", "/findings", map[string]any{}).body["findingIds"].([]any)
			if len(jobs) != 1 || at(jobs, "0.jobId") != want[0] || len(buckets) != 1 || at(buckets, "0.bucketName") != want[1] ||
				at(buckets, "0.region") != region || at(buckets, "0.jobDetails.lastJobId") != want[0] || len(ids) != 1 {
				t.Fatalf("%s: jobs %v buckets %v findings %v", region, jobs, buckets, ids)
			}
			found := l.in(region, "POST", "/findings/describe", map[string]any{"findingIds": ids}).body["findings"].([]any)
			if len(found) != 1 || at(found, "0.region") != region || at(found, "0.classificationDetails.jobId") != want[0] || at(found, "0.resourcesAffected.s3Bucket.name") != want[1] {
				t.Fatalf("%s: %v", region, found)
			}
			// A finding identifier of this Region names nothing in the other one.
			for _, peer := range []string{"us-east-1", "ap-northeast-1"} {
				if peer != region {
					if got := l.in(peer, "POST", "/findings/describe", map[string]any{"findingIds": ids}).body["findings"].([]any); len(got) != 0 {
						t.Fatalf("%s reads a finding of %s", peer, region)
					}
				}
			}
		}
	}
	check(l)
	check(macieLabOn(t, l.db, l.now))
}

func TestMacieFindingsExpireAfterNinetyDays(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	start := l.now
	l.job([]string{id}, "b")
	first := l.findingIDs(nil)
	l.now = start.Add(macieRetention - time.Millisecond)
	if len(l.findingIDs(nil)) != 1 || len(l.findings(first...)) != 1 {
		t.Fatal("a finding must be readable until 90 days have passed")
	}
	l.job([]string{id}, "b")
	if l.rows("SELECT count(*) FROM aws_macie_findings") != 2 {
		t.Fatal("a job must keep the findings that are still retained")
	}
	l.now = start.Add(macieRetention)
	second := l.findingIDs(nil)
	if len(second) != 1 || second[0] == first[0] || len(l.findings(first...)) != 0 || len(l.findings(second...)) != 1 {
		t.Fatalf("after 90 days: %v", second)
	}
	if l.rows("SELECT count(*) FROM aws_macie_findings") != 2 {
		t.Fatal("reading must not write")
	}
	// The second finding has its own 90 days; the next job removes what expired.
	l.now = start.Add(2*macieRetention - 2*time.Millisecond)
	if got := l.findingIDs(nil); len(got) != 1 || got[0] != second[0] {
		t.Fatalf("second period: %v", got)
	}
	l.job([]string{id}, "b")
	if l.rows("SELECT count(*) FROM aws_macie_findings") != 2 || l.rows("SELECT count(*) FROM aws_macie_findings WHERE id=?", first[0]) != 0 {
		t.Fatal("a job must remove expired findings")
	}
	l.now = start.Add(2 * macieRetention)
	if got := l.findingIDs(nil); len(got) != 1 || got[0] == second[0] {
		t.Fatalf("after the second period: %v", got)
	}
	// The job that produced an expired finding stays.
	if len(l.ok("POST", "/jobs/list", map[string]any{})["items"].([]any)) != 3 {
		t.Fatal("jobs are not removed with their findings")
	}
}

func TestMacieJobRemovesAFindingExactlyNinetyDaysOld(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.bucket("us-east-1", "empty")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	l.job([]string{id}, "b")
	l.now = l.now.Add(macieRetention - time.Millisecond)
	l.job([]string{id}, "empty")
	if l.rows("SELECT count(*) FROM aws_macie_findings") != 1 {
		t.Fatal("a finding one millisecond short of 90 days was removed")
	}
	l.now = l.now.Add(time.Millisecond)
	l.job([]string{id}, "empty")
	if l.rows("SELECT count(*) FROM aws_macie_findings") != 0 {
		t.Fatal("a finding that no read returns any more was kept")
	}
}

func TestMacieLimitsCountStoredStateInsideTheTransaction(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	l.object("b", "b.txt", "EMP-2")
	id := l.identifier("employee", `EMP-\d`, nil)
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_macie_findings(region,id,job_id,bucket,object_key,severity,created_ms,document) SELECT 'us-east-1','old'||i,'j','b','k',2,%d,'{}' FROM n`,
		macieFindingLimit-1, l.now.UnixMilli()))
	before := l.macieState()
	r := l.call("POST", "/jobs", macieJobInput("full", []string{id}, "b"))
	if r.status != 402 || r.code() != "ServiceQuotaExceededException" || !strings.Contains(r.raw, "10000 retained findings") || l.macieState() != before {
		t.Fatalf("finding limit: %d %s, state %s", r.status, r.raw, l.macieState())
	}
	// Findings of another Region and expired findings do not count.
	inject(t, l.db, "UPDATE aws_macie_findings SET region='ap-northeast-1' WHERE id='old1'")
	l.job([]string{id}, "b")
	inject(t, l.db, "DELETE FROM aws_macie_findings", "DELETE FROM aws_catalog_resources WHERE kind='classificationJob'")

	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'macie2','us-east-1','classificationJob','','id'||i,'n','arn:aws:macie2:us-east-1:000000000000:classification-job/id'||i,'{}','{}',100000+i,1 FROM n`, macieJobLimit-1))
	l.job([]string{id}, "b")
	before = l.macieState()
	// The job limit is checked before the analysis: a refused job reads no object.
	read, reads := l.engine.cfg.Macie.Read, 0
	l.engine.cfg.Macie.Read = func(c context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
		reads++
		return read(c, tx, region, bucket, key, max)
	}
	r = l.call("POST", "/jobs", macieJobInput("too-many", []string{id}, "b"))
	if r.status != 402 || r.code() != "ServiceQuotaExceededException" || !strings.Contains(r.raw, "at most 1000 classificationJob resources") || l.macieState() != before || reads != 0 {
		t.Fatalf("job limit: %d %s, %d objects read", r.status, r.raw, reads)
	}
	l.engine.cfg.Macie.Read = read
	expect(t, l.in("ap-northeast-1", "POST", "/jobs/list", map[string]any{}), 200, "")
}

func TestMacieConcurrentJobsNeverFailInternally(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	var wg sync.WaitGroup
	replies := make([]reply, 24)
	for i := range replies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Every third request repeats a token, so replays race with first uses.
			replies[i] = l.call("POST", "/jobs", macieJobInput(fmt.Sprint("c", i%16), []string{id}, "b"))
		}()
	}
	wg.Wait()
	ids := map[string]bool{}
	for _, r := range replies {
		if r.status != 200 {
			t.Fatalf("concurrent create: %d %s", r.status, r.raw)
		}
		ids[str(r.body["jobId"])] = true
	}
	if len(ids) != 16 || l.rows("SELECT count(*) FROM aws_macie_findings") != 16 {
		t.Fatalf("%d jobs, %d findings", len(ids), l.rows("SELECT count(*) FROM aws_macie_findings"))
	}
}

func TestMacieCancellationDuringTokenRetentionRollsBackTheJob(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	id := l.identifier("employee", "EMP-1", nil)
	before := l.macieState()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := l.engine.cfg.Now
	l.engine.macieAnalyzed = func() {
		// Inside the transaction the first two reads check the token and
		// timestamp the findings. Cancel at the token retention cutoff,
		// after writing the job, before committing it.
		reads := 0
		l.engine.cfg.Now = func() time.Time {
			reads++
			if reads == 3 {
				cancel()
			}
			return now()
		}
	}
	input := macieJobInput("late-cancel", []string{id}, "b")
	r := l.do(l.request("POST", "/jobs", input).WithContext(ctx))
	l.engine.macieAnalyzed = nil
	l.engine.cfg.Now = now
	if ctx.Err() == nil || r.status == 200 || l.macieState() != before {
		t.Fatalf("late cancellation: status %d, err %v, state %s", r.status, ctx.Err(), l.macieState())
	}
	expect(t, l.call("POST", "/jobs", input), 200, "")
}

func TestMacieJobStopsWithoutATraceWhenTheRequestIsCancelled(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	// The request is cancelled during the second read. Either the job's own check
	// stops it after the last read, or the transaction ends first and the third
	// read is never made.
	for i, data := range []string{"clean", "clean", "EMP-1"} {
		l.object("b", fmt.Sprintf("%d.txt", i), data)
	}
	id := l.identifier("employee", `EMP-\d`, nil)
	before := l.macieState()
	read := l.engine.cfg.Macie.Read
	ctx, cancel := context.WithCancel(context.Background())
	reads := 0
	l.engine.cfg.Macie.Read = func(c context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
		if reads++; reads == 2 {
			cancel()
		}
		return read(context.WithoutCancel(c), tx, region, bucket, key, max)
	}
	req := l.request("POST", "/jobs", macieJobInput("cancelled", []string{id}, "b")).WithContext(ctx)
	if r := l.do(req); r.status == 200 || reads < 2 || reads > 3 || l.macieState() != before {
		t.Fatalf("cancelled job: %d %s after %d reads, state %s", r.status, r.raw, reads, l.macieState())
	}
	// A failing read midway leaves nothing either, and the same token then runs.
	reads = 0
	l.engine.cfg.Macie.Read = func(c context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
		if reads++; reads == 3 {
			return nil, errors.New("disk failed")
		}
		return read(c, tx, region, bucket, key, max)
	}
	if r := l.call("POST", "/jobs", macieJobInput("cancelled", []string{id}, "b")); r.status != 500 || l.macieState() != before {
		t.Fatalf("failed job: %d %s, state %s", r.status, r.raw, l.macieState())
	}
	l.engine.cfg.Macie.Read = read
	expect(t, l.call("POST", "/jobs", macieJobInput("cancelled", []string{id}, "b")), 200, "")
	if len(l.findingIDs(nil)) != 1 {
		t.Fatal("the retried job must analyze every object")
	}
}

func TestMacieWithoutAnObjectSourceRefusesInsteadOfReportingEmptyResults(t *testing.T) {
	l := newMacieLab(t)
	id := l.identifier("employee", `EMP-\d`, nil)
	l.engine.cfg.Macie = MacieObjects{}
	before := l.macieState()
	for path, input := range map[string]any{"/jobs": macieJobInput("none", []string{id}, "b"), "/datasources/s3": map[string]any{}} {
		r := l.call("POST", path, input)
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "no local S3 source") || l.macieState() != before {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
	expect(t, l.call("POST", "/custom-data-identifiers/test", map[string]any{"regex": "a", "sampleText": "a"}), 200, "")
}

func TestMacieStorageFaultsLeaveNoPartialJob(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		l := macieLabOn(t, db, time.Date(2026, 11, 6, 12, 0, 0, 456_000_000, time.UTC))
		l.bucket("us-east-1", "b")
		l.object("b", "a.txt", "EMP-1")
		l.object("b", "b.txt", "EMP-2")
		id := l.identifier("employee", `EMP-\d`, nil)
		return func(context.Context) error {
			if r := l.call("POST", "/jobs", macieJobInput("fault", []string{id}, "b")); r.status != 200 {
				return errors.New(r.raw)
			}
			return nil
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestMacieReadsReportStorageFaults(t *testing.T) {
	for name, call := range map[string]func(l *macieLab, job, finding string) reply{
		"ListClassificationJobs":    func(l *macieLab, _, _ string) reply { return l.call("POST", "/jobs/list", map[string]any{}) },
		"DescribeClassificationJob": func(l *macieLab, job, _ string) reply { return l.call("GET", "/jobs/"+job, nil) },
		"DescribeBuckets":           func(l *macieLab, _, _ string) reply { return l.call("POST", "/datasources/s3", map[string]any{}) },
		"ListFindings":              func(l *macieLab, _, _ string) reply { return l.call("POST", "/findings", map[string]any{}) },
		"GetFindings": func(l *macieLab, _, finding string) reply {
			return l.call("POST", "/findings/describe", map[string]any{"findingIds": []any{finding}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				l := macieLabOn(t, db, time.Date(2026, 11, 6, 12, 0, 0, 456_000_000, time.UTC))
				l.bucket("us-east-1", "b")
				l.object("b", "a.txt", "EMP-1")
				job := l.job([]string{l.identifier("employee", `EMP-\d`, nil)}, "b")
				finding := l.findingIDs(nil)[0]
				return func(context.Context) error {
					if r := call(l, job, finding); r.status != 200 {
						return errors.New(r.raw)
					}
					return nil
				}
			})
		})
	}
}

func TestMacieReadsReportDamagedFindingsInsteadOfHidingThem(t *testing.T) {
	l := newMacieLab(t)
	inject(t, l.db, fmt.Sprintf(`INSERT INTO aws_macie_findings(region,id,job_id,bucket,object_key,severity,created_ms,document) VALUES('us-east-1','damaged','j','b','k',2,%d,'{not json')`, l.now.UnixMilli()))
	if got := l.findingIDs(nil); !slices.Equal(got, []string{"damaged"}) {
		t.Fatalf("listed %v", got)
	}
	if r := l.call("POST", "/findings/describe", map[string]any{"findingIds": []any{"damaged"}}); r.status != 500 {
		t.Fatalf("damaged finding: %d %s", r.status, r.raw)
	}
	if l.rows("SELECT count(*) FROM aws_macie_findings WHERE document='{not json'") != 1 {
		t.Fatal("the damaged row must stay as it was")
	}
}

func manyTags(n int) map[string]any {
	tags := map[string]any{}
	for i := range n {
		tags[fmt.Sprint("key-", i)] = "v"
	}
	return tags
}
