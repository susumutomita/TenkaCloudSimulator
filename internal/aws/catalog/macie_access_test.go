package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestMacieAuthorizesEveryOperationBeforeDisclosureOrChange(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1")
	id := l.identifier("employee", `EMP-\d`, nil)
	jobID := l.job([]string{id}, "b")
	jobARN := "arn:aws:macie2:us-east-1:000000000000:classification-job/" + jobID
	finding := l.findingIDs(nil)[0]
	missing := strings.Repeat("0", 32)
	for _, c := range []struct {
		name, action, resource, method, path string
		input                                any
	}{
		{"create", "macie2:CreateClassificationJob", "arn:aws:macie2:us-east-1:000000000000:classification-job/", "POST", "/jobs", macieJobInput("denied", []string{id}, "b")},
		{"create with a missing bucket", "macie2:CreateClassificationJob", "arn:aws:macie2:us-east-1:000000000000:classification-job/", "POST", "/jobs", macieJobInput("denied", []string{id}, "absent")},
		{"describe", "macie2:DescribeClassificationJob", jobARN, "GET", "/jobs/" + jobID, nil},
		{"describe a missing job", "macie2:DescribeClassificationJob", "arn:aws:macie2:us-east-1:000000000000:classification-job/" + missing, "GET", "/jobs/" + missing, nil},
		{"list jobs", "macie2:ListClassificationJobs", "*", "POST", "/jobs/list", map[string]any{}},
		{"describe buckets", "macie2:DescribeBuckets", "*", "POST", "/datasources/s3", map[string]any{}},
		{"list findings", "macie2:ListFindings", "*", "POST", "/findings", map[string]any{}},
		{"get findings", "macie2:GetFindings", "*", "POST", "/findings/describe", map[string]any{"findingIds": []any{finding}}},
		{"get missing findings", "macie2:GetFindings", "*", "POST", "/findings/describe", map[string]any{"findingIds": []any{"absent"}}},
		{"test identifier", "macie2:TestCustomDataIdentifier", "*", "POST", "/custom-data-identifiers/test", map[string]any{"regex": "a", "sampleText": "a"}},
	} {
		before := l.macieState()
		for _, decision := range []string{"explicitDeny", "implicitDeny"} {
			var asked []string
			l.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
				asked = append(asked, action+" "+resource)
				return decision, nil
			}
			r := l.call(c.method, c.path, c.input)
			if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
				t.Errorf("%s under %s: %d %s", c.name, decision, r.status, r.raw)
			}
			if len(asked) != 1 || !strings.HasPrefix(asked[0], c.action+" "+c.resource) || c.resource == "*" && asked[0] != c.action+" *" {
				t.Errorf("%s asked %v, want only %s on %s", c.name, asked, c.action, c.resource)
			}
			for _, secret := range []string{jobID, finding, "EMP", "employee", `"b"`, "does not exist"} {
				if strings.Contains(r.raw, secret) && !strings.Contains(c.path, secret) {
					t.Errorf("%s under %s discloses %s: %s", c.name, decision, secret, r.raw)
				}
			}
		}
		l.engine.cfg.Authorize = l.policy.authorize
		if l.macieState() != before {
			t.Fatalf("%s: a denied request changed state", c.name)
		}
	}
	// Allowed, each operation asks for exactly its own action.
	l.policy.calls = nil
	l.ok("GET", "/jobs/"+jobID, nil)
	l.findings(finding)
	if got := fmt.Sprint(l.policy.calls); got != "[simulator-admin macie2:DescribeClassificationJob "+jobARN+" simulator-admin macie2:GetFindings *]" {
		t.Fatalf("authorization calls %s", got)
	}
}

func TestMacieJobTagsNeedTagResourceOnlyWhenTagsAreSent(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	id := l.identifier("employee", `EMP-\d`, nil)
	tagged := macieJobInput("tagged", []string{id}, "b")
	tagged["tags"] = map[string]any{"team": "blue"}
	before := l.macieState()

	l.policy.deny["macie2:TagResource"] = true
	expect(t, l.call("POST", "/jobs", tagged), 403, "AccessDeniedException")
	if l.macieState() != before {
		t.Fatal("a job refused for its tags was stored")
	}
	l.policy.calls = nil
	plain := str(l.ok("POST", "/jobs", macieJobInput("plain", []string{id}, "b"))["jobId"])
	if got := strings.Join(l.policy.calls, ";"); strings.Contains(got, "TagResource") || !strings.Contains(got, "macie2:CreateClassificationJob arn:aws:macie2:us-east-1:000000000000:classification-job/"+plain) {
		t.Fatalf("a job without tags asked %s", got)
	}
	l.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "macie2:TagResource" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, l.call("POST", "/jobs", tagged), 403, "AccessDeniedException")
	l.engine.cfg.Authorize = l.policy.authorize
	delete(l.policy.deny, "macie2:TagResource")

	l.policy.calls = nil
	created := l.ok("POST", "/jobs", tagged)
	arn := str(created["jobArn"])
	if !slices.Contains(l.policy.calls, "simulator-admin macie2:TagResource "+arn) || !slices.Contains(l.policy.calls, "simulator-admin macie2:CreateClassificationJob "+arn) || len(l.policy.calls) != 2 {
		t.Fatalf("a tagged job asked %v", l.policy.calls)
	}
	if got := at(l.ok("GET", "/jobs/"+str(created["jobId"]), nil), "tags.team"); got != "blue" {
		t.Fatalf("job tags %v", got)
	}
	// The job is an ordinary taggable Macie resource.
	path := "/tags/" + strings.ReplaceAll(arn, "/", "%2F")
	expect(t, l.call("POST", path, map[string]any{"tags": map[string]any{"stage": "prod"}}), 204, "")
	if tags := l.ok("GET", path, nil)["tags"].(map[string]any); len(tags) != 2 || tags["stage"] != "prod" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, l.call("DELETE", path+"?tagKeys=team", nil), 204, "")
	if tags := l.ok("GET", "/jobs/"+str(created["jobId"]), nil)["tags"].(map[string]any); len(tags) != 1 || tags["stage"] != "prod" {
		t.Fatalf("tags after untag %v", tags)
	}
}

func TestMacieDescribeJobLooksUpOnlyTheJobID(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	id := l.identifier("employee", `EMP-\d`, nil)
	input := macieJobInput("named", []string{id}, "b")
	input["name"] = "night-scan"
	created := l.ok("POST", "/jobs", input)
	expect(t, l.call("GET", "/jobs/"+str(created["jobId"]), nil), 200, "")
	expect(t, l.call("GET", "/jobs/night-scan", nil), 404, "ResourceNotFoundException")
	expect(t, l.call("GET", "/jobs/"+strings.ReplaceAll(str(created["jobArn"]), "/", "%2F"), nil), 404, "ResourceNotFoundException")
	// A custom data identifier's ID is not a job ID.
	expect(t, l.call("GET", "/jobs/"+id, nil), 404, "ResourceNotFoundException")
}

func TestMacieOperationsOutsideTheBoundedScopeAnswer501(t *testing.T) {
	l := newMacieLab(t)
	for _, c := range [][2]string{
		{"PATCH", "/jobs/abc"}, {"POST", "/findings/statistics"}, {"POST", "/findings/sample"}, {"POST", "/datasources/s3/statistics"},
		{"POST", "/datasources/search-resources"}, {"GET", "/macie"}, {"POST", "/macie"}, {"POST", "/custom-data-identifiers/get"},
		{"POST", "/managed-data-identifiers/list"}, {"GET", "/findings/abc/reveal"}, {"GET", "/classification-export-configuration"},
	} {
		r := l.call(c[0], c[1], map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s %s: %d %s", c[0], c[1], r.status, r.raw)
		}
	}
	if len(l.policy.calls) != 0 {
		t.Fatalf("an unbound operation asked for authorization: %v", l.policy.calls)
	}
}

func TestMacieTestCustomDataIdentifierCountsMatchesWithoutStoringAnything(t *testing.T) {
	l := newMacieLab(t)
	for _, c := range []struct {
		input map[string]any
		want  string
	}{
		{map[string]any{"regex": `EMP-\d{4}`, "sampleText": "EMP-1234, EMP-12, emp-9999 and EMP-5678"}, "2"},
		{map[string]any{"regex": `\d{4}`, "sampleText": "pin 1234 / 5678", "keywords": []any{"PIN"}, "maximumMatchDistance": 8}, "1"},
		{map[string]any{"regex": `\d{4}`, "sampleText": "pin 1234 / 5678", "keywords": []any{"PIN"}, "maximumMatchDistance": 15}, "2"},
		{map[string]any{"regex": `[A-Z]+-\d`, "sampleText": "TEST-1 PROD-2", "ignoreWords": []any{"TEST"}}, "1"},
		{map[string]any{"regex": `x`, "sampleText": ""}, "0"},
		{map[string]any{"regex": `x`, "sampleText": strings.Repeat("x", 1000)}, "1000"},
	} {
		r := l.call("POST", "/custom-data-identifiers/test", c.input)
		if r.status != 200 || len(r.body) != 1 || fmt.Sprint(r.body["matchCount"]) != c.want {
			t.Errorf("%v: %d %s, want %s", c.input, r.status, r.raw, c.want)
		}
	}
	for name, input := range map[string]map[string]any{
		"long sample":       {"regex": "x", "sampleText": strings.Repeat("x", 1001)},
		"long regex":        {"regex": strings.Repeat("x", 513), "sampleText": "x"},
		"capturing group":   {"regex": `(x)`, "sampleText": "x"},
		"look-ahead":        {"regex": `x(?=y)`, "sampleText": "x"},
		"short keyword":     {"regex": "x", "sampleText": "x", "keywords": []any{"ab"}},
		"51 keywords":       {"regex": "x", "sampleText": "x", "keywords": slices.Repeat([]any{"abc"}, 51)},
		"short ignore word": {"regex": "x", "sampleText": "x", "ignoreWords": []any{"abc"}},
		"11 ignore words":   {"regex": "x", "sampleText": "x", "ignoreWords": slices.Repeat([]any{"abcd"}, 11)},
		"distance 0":        {"regex": "x", "sampleText": "x", "maximumMatchDistance": 0},
		"distance 301":      {"regex": "x", "sampleText": "x", "maximumMatchDistance": 301},
		"no regex":          {"sampleText": "x"},
		"no sample":         {"regex": "x"},
		"unknown member":    {"regex": "x", "sampleText": "x", "name": "n"},
	} {
		expect(t, l.call("POST", "/custom-data-identifiers/test", input), 400, "ValidationException")
		_ = name
	}
	if l.rows("SELECT count(*) FROM aws_catalog_resources") != 0 {
		t.Fatal("a test stored a resource")
	}
}

func TestMacieIdentifiersOfThePreviousReleaseStillLoadAndAreCheckedWhenUsed(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "b")
	l.object("b", "a.txt", "EMP-1 TEST-2")
	// The previous release stored a custom data identifier without compiling its regex.
	previous := func(id, name, regex string) {
		inject(t, l.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
			('macie2','us-east-1','customDataIdentifier','','%[1]s','%[2]s','arn:aws:macie2:us-east-1:000000000000:custom-data-identifier/%[1]s',
			 json_object('id','%[1]s','arn','arn:aws:macie2:us-east-1:000000000000:custom-data-identifier/%[1]s','name','%[2]s','regex','%[3]s','createdAt','2026-11-01T00:00:00Z','deleted',json('false'),
			  'maximumMatchDistance',50,'severityLevels',json('[{"occurrencesThreshold":1,"severity":"MEDIUM"}]')),'{}',(SELECT coalesce(max(seq),0)+1000 FROM aws_catalog_resources),1)`, id, name, regex))
	}
	previous("11111111-1111-4111-8111-111111111111", "old capture", `(EMP)-\d`)
	previous("22222222-2222-4222-8222-222222222222", "old lookahead", `EMP(?=-)`)
	previous("33333333-3333-4333-8333-333333333333", "old plain", `TEST-\d`)
	previous("44444444-4444-4444-8444-444444444444", "old large", `[a-z]{0,600}X`)
	restarted := macieLabOn(t, l.db, l.now)
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"} {
		expect(t, restarted.call("GET", "/custom-data-identifiers/"+id, nil), 200, "")
	}
	before := restarted.macieState()
	for id, fragment := range map[string]string{"11111111-1111-4111-8111-111111111111": "capturing group", "22222222-2222-4222-8222-222222222222": "RE2", "44444444-4444-4444-8444-444444444444": "more than 1000"} {
		r := restarted.call("POST", "/jobs", macieJobInput("old-"+id, []string{"33333333-3333-4333-8333-333333333333", id}, "b"))
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, id+" cannot be used by a job") || !strings.Contains(r.raw, fragment) {
			t.Fatalf("%s: %d %s", id, r.status, r.raw)
		}
	}
	if restarted.macieState() != before {
		t.Fatal("a refused identifier left state behind")
	}
	restarted.job([]string{"33333333-3333-4333-8333-333333333333"}, "b")
	if f := restarted.findings(restarted.findingIDs(nil)...); len(f) != 1 || at(f[0], "classificationDetails.result.customDataIdentifiers.detections.0.name") != "old plain" {
		t.Fatalf("findings %v", f)
	}
	// New identifiers are compiled when they are created.
	r := restarted.call("POST", "/custom-data-identifiers", map[string]any{"name": "new", "regex": `(EMP)-\d`})
	if r.status != 400 || !strings.Contains(r.raw, "capturing group") {
		t.Fatalf("create with a capturing group: %d %s", r.status, r.raw)
	}
}

// The console's generic resource tab lists classification jobs with the
// native ListClassificationJobs, so it cannot show an empty list while the
// API returns jobs.
func TestMacieConsoleDescriptorListsJobsWithTheNativeOperation(t *testing.T) {
	l := newMacieLab(t)
	for _, d := range l.engine.Describe() {
		for _, r := range d.Resources {
			if d.Model == "macie2" && r.Kind == "classificationJob" {
				if list, ok := r.Ops["list"]; !ok || list.Name != "ListClassificationJobs" || r.Ops["read"].Name != "DescribeClassificationJob" || r.Ops["create"].Name != "CreateClassificationJob" {
					t.Fatalf("classification job operations %v", r.Ops)
				}
				return
			}
		}
	}
	t.Fatal("no classification job descriptor")
}
