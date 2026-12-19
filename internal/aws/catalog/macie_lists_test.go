package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// maciePages follows nextToken to the end and returns the listed values of
// member, with the number of pages read.
func (l *macieLab) pages(path, list, member string, input map[string]any) ([]string, int) {
	l.t.Helper()
	var out []string
	for pages := 1; ; pages++ {
		body := l.ok("POST", path, input)
		for _, item := range body[list].([]any) {
			if member == "" {
				out = append(out, str(item))
			} else {
				out = append(out, str(at(item, member)))
			}
		}
		token, more := body["nextToken"].(string)
		if !more {
			return out, pages
		}
		if len(token) != 32 || pages > 50 {
			l.t.Fatalf("token %q on page %d", token, pages)
		}
		next := map[string]any{}
		for k, v := range input {
			next[k] = v
		}
		next["nextToken"] = token
		input = next
	}
}

func macieListScene(t *testing.T) (*macieLab, []string) {
	l := newMacieLab(t)
	id := l.identifier("word", `HIT`, map[string]any{"severityLevels": []any{
		map[string]any{"occurrencesThreshold": 1, "severity": "LOW"}, map[string]any{"occurrencesThreshold": 2, "severity": "MEDIUM"}, map[string]any{"occurrencesThreshold": 3, "severity": "HIGH"}}})
	var jobs []string
	// Three jobs a second apart: alpha finds a Low and a High finding, bravo a Medium one, charlie none.
	for i, bucket := range []string{"alpha", "bravo", "charlie"} {
		l.bucket("us-east-1", bucket)
		l.now = l.now.Add(time.Second)
		switch i {
		case 0:
			l.object(bucket, "one.txt", "HIT")
			l.object(bucket, "three.txt", "HIT HIT HIT")
		case 1:
			l.object(bucket, "two.txt", "HIT HIT")
		}
		input := macieJobInput(bucket, []string{id}, bucket)
		input["name"] = "scan " + bucket
		jobs = append(jobs, str(l.ok("POST", "/jobs", input)["jobId"]))
	}
	return l, jobs
}

func TestMacieListsPageWithTokensBoundToTheRequest(t *testing.T) {
	l, jobs := macieListScene(t)
	for _, c := range []struct{ path, list, member, want string }{
		{"/jobs/list", "items", "name", "[scan alpha scan bravo scan charlie]"},
		{"/datasources/s3", "buckets", "bucketName", "[alpha bravo charlie]"},
		{"/findings", "findingIds", "", ""},
	} {
		all, pages := l.pages(c.path, c.list, c.member, map[string]any{})
		paged, count := l.pages(c.path, c.list, c.member, map[string]any{"maxResults": 1})
		if pages != 1 || count != 3 || len(all) != 3 || fmt.Sprint(all) != fmt.Sprint(paged) || c.want != "" && fmt.Sprint(all) != c.want {
			t.Fatalf("%s: %v in %d page, %v in %d pages", c.path, all, pages, paged, count)
		}
		two, count := l.pages(c.path, c.list, c.member, map[string]any{"maxResults": 2})
		if count != 2 || fmt.Sprint(two) != fmt.Sprint(all) {
			t.Fatalf("%s: pages of two %v in %d", c.path, two, count)
		}
		if _, exact := l.ok("POST", c.path, map[string]any{"maxResults": 3})["nextToken"]; exact {
			t.Fatalf("%s: a page that ends the list carries a token", c.path)
		}
		token := str(l.ok("POST", c.path, map[string]any{"maxResults": 1})["nextToken"])
		for name, input := range map[string]map[string]any{
			"token with another order":   {"nextToken": token, "sortCriteria": map[string]any{"orderBy": "DESC"}},
			"token of another operation": {"nextToken": str(l.ok("POST", map[string]string{"/jobs/list": "/findings", "/findings": "/datasources/s3", "/datasources/s3": "/jobs/list"}[c.path], map[string]any{"maxResults": 1})["nextToken"])},
			"forged token":               {"nextToken": token[:31] + "x"},
			"token past the end":         {"nextToken": token[:16] + "00000000000000ff"},
			"short token":                {"nextToken": "abc"},
			"zero page":                  {"maxResults": 0},
			"negative page":              {"maxResults": -1},
			"oversized page":             {"maxResults": 1001},
		} {
			r := l.call("POST", c.path, input)
			if r.status != 400 || r.code() != "ValidationException" {
				t.Errorf("%s %s: %d %s", c.path, name, r.status, r.raw)
			}
		}
		// A token is bound to its Region.
		expect(t, l.in("ap-northeast-1", "POST", c.path, map[string]any{"nextToken": token}), 400, "ValidationException")
		expect(t, l.call("POST", c.path, map[string]any{"maxResults": 1000}), 200, "")
	}
	// The default page holds 50 entries.
	for i := range 50 {
		l.bucket("us-east-1", fmt.Sprintf("extra-%02d", i))
	}
	first := l.ok("POST", "/datasources/s3", map[string]any{})
	if len(first["buckets"].([]any)) != 50 || first["nextToken"] == nil {
		t.Fatalf("default page %d", len(first["buckets"].([]any)))
	}
	if all, pages := l.pages("/datasources/s3", "buckets", "bucketName", map[string]any{}); len(all) != 53 || pages != 2 {
		t.Fatalf("%d buckets in %d pages", len(all), pages)
	}
	_ = jobs
}

func TestMacieListClassificationJobsFiltersAndSorts(t *testing.T) {
	l, jobs := macieListScene(t)
	term := func(key, comparator string, values ...any) map[string]any {
		return map[string]any{"key": key, "comparator": comparator, "values": values}
	}
	names := func(input map[string]any) string {
		got, _ := l.pages("/jobs/list", "items", "name", input)
		return fmt.Sprint(got)
	}
	filter := func(side string, terms ...any) map[string]any {
		return map[string]any{"filterCriteria": map[string]any{side: terms}}
	}
	for name, c := range map[string]struct {
		input map[string]any
		want  string
	}{
		"name equals one of":            {filter("includes", term("name", "EQ", "scan alpha", "scan charlie")), "[scan alpha scan charlie]"},
		"name differs from":             {filter("includes", term("name", "NE", "scan alpha")), "[scan bravo scan charlie]"},
		"excluded name":                 {filter("excludes", term("name", "EQ", "scan bravo")), "[scan alpha scan charlie]"},
		"excluded difference":           {filter("excludes", term("name", "NE", "scan bravo")), "[scan bravo]"},
		"status":                        {filter("includes", term("jobStatus", "EQ", "COMPLETE")), "[scan alpha scan bravo scan charlie]"},
		"another status":                {filter("includes", term("jobStatus", "EQ", "RUNNING", "CANCELLED")), "[]"},
		"status excluded":               {filter("excludes", term("jobStatus", "EQ", "COMPLETE")), "[]"},
		"type":                          {filter("includes", term("jobType", "EQ", "ONE_TIME")), "[scan alpha scan bravo scan charlie]"},
		"type differs":                  {filter("includes", term("jobType", "NE", "ONE_TIME")), "[]"},
		"terms are joined by AND":       {filter("includes", term("jobType", "EQ", "ONE_TIME"), term("name", "EQ", "scan bravo")), "[scan bravo]"},
		"includes and excludes":         {map[string]any{"filterCriteria": map[string]any{"includes": []any{term("name", "NE", "scan alpha")}, "excludes": []any{term("name", "EQ", "scan charlie")}}}, "[scan bravo]"},
		"sorted by name descending":     {map[string]any{"sortCriteria": map[string]any{"attributeName": "name", "orderBy": "DESC"}}, "[scan charlie scan bravo scan alpha]"},
		"sorted by name ascending":      {map[string]any{"sortCriteria": map[string]any{"attributeName": "name", "orderBy": "ASC"}}, "[scan alpha scan bravo scan charlie]"},
		"sorted by creation descending": {map[string]any{"sortCriteria": map[string]any{"attributeName": "createdAt", "orderBy": "DESC"}}, "[scan charlie scan bravo scan alpha]"},
		"sorted by creation":            {map[string]any{"sortCriteria": map[string]any{"attributeName": "createdAt"}}, "[scan alpha scan bravo scan charlie]"},
		"an order without an attribute keeps creation order": {map[string]any{"sortCriteria": map[string]any{"orderBy": "DESC"}}, "[scan alpha scan bravo scan charlie]"},
		"equal status keeps creation order":                  {map[string]any{"sortCriteria": map[string]any{"attributeName": "jobStatus", "orderBy": "DESC"}}, "[scan alpha scan bravo scan charlie]"},
		"equal type keeps creation order":                    {map[string]any{"sortCriteria": map[string]any{"attributeName": "jobType"}}, "[scan alpha scan bravo scan charlie]"},
	} {
		if got := names(c.input); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	// Sorting and paging combine: the token continues in the sorted order.
	sorted := map[string]any{"sortCriteria": map[string]any{"attributeName": "name", "orderBy": "DESC"}, "maxResults": 2}
	if got, pages := l.pages("/jobs/list", "items", "jobId", sorted); pages != 2 || fmt.Sprint(got) != fmt.Sprint([]string{jobs[2], jobs[1], jobs[0]}) {
		t.Fatalf("sorted pages %v in %d", got, pages)
	}
	for name, input := range map[string]map[string]any{
		"createdAt filter": filter("includes", term("createdAt", "EQ", "2026-11-06T12:00:01Z")),
		"greater than":     filter("includes", term("name", "GT", "a")),
		"contains":         filter("includes", term("name", "CONTAINS", "alpha")),
		"starts with":      filter("excludes", term("name", "STARTS_WITH", "scan")),
		"no values":        filter("includes", term("name", "EQ")),
		"no comparator":    filter("includes", map[string]any{"key": "name", "values": []any{"x"}}),
		"no key":           filter("includes", map[string]any{"comparator": "EQ", "values": []any{"x"}}),
		"unknown key":      filter("includes", term("jobId", "EQ", "x")),
		"unknown sort":     {"sortCriteria": map[string]any{"attributeName": "jobId"}},
		"unknown order":    {"sortCriteria": map[string]any{"attributeName": "name", "orderBy": "UP"}},
	} {
		expect(t, l.call("POST", "/jobs/list", input), 400, "ValidationException")
		_ = name
	}
}

func TestMacieListFindingsFiltersAndSorts(t *testing.T) {
	l, jobs := macieListScene(t)
	keys := func(input map[string]any) string {
		ids, _ := l.pages("/findings", "findingIds", "", input)
		if len(ids) == 0 {
			return "[]"
		}
		// GetFindings returns its findings in creation order; restore the listed order.
		byID := map[string]string{}
		for _, f := range l.findings(ids...) {
			byID[str(f["id"])] = str(at(f, "resourcesAffected.s3Object.key"))
		}
		var out []string
		for _, id := range ids {
			out = append(out, byID[id])
		}
		return fmt.Sprint(out)
	}
	criterion := func(pairs ...any) map[string]any {
		c := map[string]any{}
		for i := 0; i < len(pairs); i += 3 {
			condition, _ := c[pairs[i].(string)].(map[string]any)
			if condition == nil {
				condition = map[string]any{}
			}
			condition[pairs[i+1].(string)] = pairs[i+2]
			c[pairs[i].(string)] = condition
		}
		return map[string]any{"findingCriteria": map[string]any{"criterion": c}}
	}
	list := func(values ...any) []any { return values }
	for name, c := range map[string]struct {
		input map[string]any
		want  string
	}{
		"everything in creation order":    {map[string]any{}, "[one.txt three.txt two.txt]"},
		"empty criteria":                  {map[string]any{"findingCriteria": map[string]any{}}, "[one.txt three.txt two.txt]"},
		"job":                             {criterion("classificationDetails.jobId", "eq", list(jobs[1])), "[two.txt]"},
		"either job":                      {criterion("classificationDetails.jobId", "eq", list(jobs[1], jobs[0])), "[one.txt three.txt two.txt]"},
		"job without findings":            {criterion("classificationDetails.jobId", "eq", list(jobs[2])), "[]"},
		"not the job":                     {criterion("classificationDetails.jobId", "neq", list(jobs[0])), "[two.txt]"},
		"bucket":                          {criterion("resourcesAffected.s3Bucket.name", "eq", list("alpha")), "[one.txt three.txt]"},
		"not the bucket":                  {criterion("resourcesAffected.s3Bucket.name", "neq", list("alpha", "charlie")), "[two.txt]"},
		"object key":                      {criterion("resourcesAffected.s3Object.key", "eq", list("three.txt")), "[three.txt]"},
		"not the object key":              {criterion("resourcesAffected.s3Object.key", "neq", list("three.txt")), "[one.txt two.txt]"},
		"severity":                        {criterion("severity.description", "eq", list("High", "Low")), "[one.txt three.txt]"},
		"severity is case sensitive":      {criterion("severity.description", "eq", list("HIGH")), "[]"},
		"not the severity":                {criterion("severity.description", "neq", list("Medium")), "[one.txt three.txt]"},
		"type":                            {criterion("type", "eq", list("SensitiveData:S3Object/CustomIdentifier")), "[one.txt three.txt two.txt]"},
		"another type":                    {criterion("type", "eq", list("SensitiveData:S3Object/Personal")), "[]"},
		"not the type":                    {criterion("type", "neq", list("SensitiveData:S3Object/CustomIdentifier")), "[]"},
		"category":                        {criterion("category", "eq", list("CLASSIFICATION")), "[one.txt three.txt two.txt]"},
		"policy findings":                 {criterion("category", "eq", list("POLICY")), "[]"},
		"not the category":                {criterion("category", "neq", list("CLASSIFICATION")), "[]"},
		"conditions are joined by AND":    {criterion("resourcesAffected.s3Bucket.name", "eq", list("alpha"), "severity.description", "eq", list("High")), "[three.txt]"},
		"eq and neq on one property":      {criterion("resourcesAffected.s3Object.key", "eq", list("one.txt", "two.txt"), "resourcesAffected.s3Object.key", "neq", list("two.txt")), "[one.txt]"},
		"severity descending":             {map[string]any{"sortCriteria": map[string]any{"attributeName": "severity.score", "orderBy": "DESC"}}, "[three.txt two.txt one.txt]"},
		"severity ascending":              {map[string]any{"sortCriteria": map[string]any{"attributeName": "severity.score", "orderBy": "ASC"}}, "[one.txt two.txt three.txt]"},
		"newest first":                    {map[string]any{"sortCriteria": map[string]any{"attributeName": "createdAt", "orderBy": "DESC"}}, "[two.txt one.txt three.txt]"},
		"last updated first":              {map[string]any{"sortCriteria": map[string]any{"attributeName": "updatedAt", "orderBy": "DESC"}}, "[two.txt one.txt three.txt]"},
		"oldest first":                    {map[string]any{"sortCriteria": map[string]any{"attributeName": "createdAt"}}, "[one.txt three.txt two.txt]"},
		"equal types keep creation order": {map[string]any{"sortCriteria": map[string]any{"attributeName": "type", "orderBy": "DESC"}}, "[one.txt three.txt two.txt]"},
	} {
		if got := keys(c.input); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	for name, input := range map[string]map[string]any{
		"unsupported property": criterion("resourcesAffected.s3Object.extension", "eq", list("txt")),
		"archived":             criterion("archived", "eq", list("false")),
		"range operator":       criterion("severity.description", "gt", 1),
		"exact match":          criterion("type", "eqExactMatch", list("x")),
		"unknown operator":     criterion("type", "like", list("x")),
		"unsupported sort":     {"sortCriteria": map[string]any{"attributeName": "count"}},
		"unknown sort":         {"sortCriteria": map[string]any{"attributeName": "id"}},
	} {
		r := l.call("POST", "/findings", input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}

	// GetFindings sorts what it returns and leaves out what it does not hold.
	all := l.findingIDs(nil)
	got := l.ok("POST", "/findings/describe", map[string]any{"findingIds": []any{all[2], "absent", all[0], all[1], all[0]}, "sortCriteria": map[string]any{"attributeName": "severity.score", "orderBy": "DESC"}})["findings"].([]any)
	if len(got) != 3 || at(got, "0.severity.description") != "High" || at(got, "1.severity.description") != "Medium" || at(got, "2.severity.description") != "Low" {
		t.Fatalf("sorted findings %v", got)
	}
	ids := make([]any, 51)
	for i := range ids {
		ids[i] = fmt.Sprint("f", i)
	}
	for name, input := range map[string]map[string]any{
		"51 identifiers":   {"findingIds": ids},
		"no identifier":    {"findingIds": []any{}},
		"missing member":   {},
		"unsupported sort": {"findingIds": []any{all[0]}, "sortCriteria": map[string]any{"attributeName": "resourcesAffected"}},
	} {
		r := l.call("POST", "/findings/describe", input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if got := l.ok("POST", "/findings/describe", map[string]any{"findingIds": ids[:50]})["findings"].([]any); len(got) != 0 {
		t.Fatalf("fifty unknown identifiers: %v", got)
	}
}

func TestMacieDescribeBucketsFiltersAndSorts(t *testing.T) {
	l := newMacieLab(t)
	for name, objects := range map[string][]string{"alpha": {"a.txt:1234567", "b.bin:1"}, "bravo": {"a.txt:12", "b.txt:34", "c.bin:123456789"}, "beta-empty": nil} {
		l.bucket("us-east-1", name)
		for _, object := range objects {
			key, data, _ := strings.Cut(object, ":")
			l.object(name, key, data)
		}
	}
	names := func(input map[string]any) string {
		got, _ := l.pages("/datasources/s3", "buckets", "bucketName", input)
		return fmt.Sprint(got)
	}
	by := func(operator string, value any) map[string]any {
		return map[string]any{"criteria": map[string]any{"bucketName": map[string]any{operator: value}}}
	}
	sorted := func(attribute, order string) map[string]any {
		return map[string]any{"sortCriteria": map[string]any{"attributeName": attribute, "orderBy": order}}
	}
	for name, c := range map[string]struct {
		input map[string]any
		want  string
	}{
		"by name":                       {map[string]any{}, "[alpha beta-empty bravo]"},
		"empty criteria":                {map[string]any{"criteria": map[string]any{}}, "[alpha beta-empty bravo]"},
		"equals":                        {by("eq", []any{"bravo", "alpha", "absent"}), "[alpha bravo]"},
		"differs":                       {by("neq", []any{"alpha"}), "[beta-empty bravo]"},
		"prefix":                        {by("prefix", "b"), "[beta-empty bravo]"},
		"prefix is not a substring":     {by("prefix", "eta"), "[]"},
		"prefix and difference":         {map[string]any{"criteria": map[string]any{"bucketName": map[string]any{"prefix": "b", "neq": []any{"bravo"}}}}, "[beta-empty]"},
		"name descending":               {sorted("bucketName", "DESC"), "[bravo beta-empty alpha]"},
		"name ascending":                {sorted("bucketName", "ASC"), "[alpha beta-empty bravo]"},
		"account descending":            {sorted("accountId", "DESC"), "[bravo beta-empty alpha]"},
		"account ascending":             {sorted("accountId", "ASC"), "[alpha beta-empty bravo]"},
		"object count":                  {sorted("objectCount", "ASC"), "[beta-empty alpha bravo]"},
		"object count descending":       {sorted("objectCount", "DESC"), "[bravo alpha beta-empty]"},
		"size":                          {sorted("sizeInBytes", "DESC"), "[bravo alpha beta-empty]"},
		"classifiable count":            {sorted("classifiableObjectCount", "DESC"), "[bravo alpha beta-empty]"},
		"classifiable size":             {sorted("classifiableSizeInBytes", "DESC"), "[alpha bravo beta-empty]"},
		"classifiable size ascending":   {map[string]any{"sortCriteria": map[string]any{"attributeName": "classifiableSizeInBytes"}}, "[beta-empty bravo alpha]"},
		"an order without an attribute": {map[string]any{"sortCriteria": map[string]any{"orderBy": "DESC"}}, "[bravo beta-empty alpha]"},
	} {
		if got := names(c.input); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	for name, input := range map[string]map[string]any{
		"another property":   {"criteria": map[string]any{"accountId": map[string]any{"eq": []any{"000000000000"}}}},
		"range on the name":  {"criteria": map[string]any{"bucketName": map[string]any{"gt": 1}}},
		"sensitivity score":  sorted("sensitivityScore", "ASC"),
		"unknown sort":       sorted("region", "ASC"),
		"prefix of a list":   by("prefix", []any{"b"}),
		"equals of a string": by("eq", "alpha"),
	} {
		r := l.call("POST", "/datasources/s3", input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// A bucket no job names is not defined in a job.
	bucket := l.ok("POST", "/datasources/s3", by("eq", []any{"alpha"}))["buckets"].([]any)[0].(map[string]any)
	if at(bucket, "jobDetails.isDefinedInJob") != "FALSE" || at(bucket, "jobDetails.isMonitoredByJob") != "FALSE" || len(bucket["jobDetails"].(map[string]any)) != 2 {
		t.Fatalf("job details %v", bucket["jobDetails"])
	}
	// The most recent job that names a bucket is its last job.
	id := l.identifier("x", "x", nil)
	l.job([]string{id}, "alpha", "bravo")
	l.now = l.now.Add(time.Minute)
	second := l.job([]string{id}, "alpha")
	l.now = l.now.Add(time.Minute)
	bucket = l.ok("POST", "/datasources/s3", by("eq", []any{"alpha"}))["buckets"].([]any)[0].(map[string]any)
	if at(bucket, "jobDetails.lastJobId") != second || at(bucket, "jobDetails.lastJobRunTime") != "2026-11-06T12:01:00.456Z" || at(bucket, "lastUpdated") != "2026-11-06T12:02:00.456Z" {
		t.Fatalf("job details %v", bucket)
	}
}
