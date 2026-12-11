package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const pzRole = "arn:aws:iam::000000000000:role/personalize-import"

// pzObjects is a test double of the local S3 bridge: objects by bucket/key,
// readable only with pzRole.
type pzObjects struct {
	mu      sync.Mutex
	objects map[string]string
	maxSeen int
}

func (o *pzObjects) read(_ context.Context, _ *sql.Tx, req PersonalizeObjectRequest) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.maxSeen = req.Max
	if req.Role != pzRole {
		return nil, &PersonalizeObjectError{Message: "Access denied for role " + req.Role + "."}
	}
	data, ok := o.objects[req.Region+"/"+req.Bucket+"/"+req.Key]
	if !ok {
		return nil, &PersonalizeObjectError{Message: "The object does not exist."}
	}
	return []byte(data), nil
}

func (o *pzObjects) put(region, bucket, key, data string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.objects[region+"/"+bucket+"/"+key] = data
}

type pzHarness struct {
	*harness
	s3 *pzObjects
}

func newPZ(t *testing.T) *pzHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newPZOn(t, store.Database(), &pzObjects{objects: map[string]string{}})
}

func newPZOn(t *testing.T, db *sql.DB, objects *pzObjects) *pzHarness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, PersonalizeObject: objects.read}, []*Service{personalize, personalizeRuntime})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return &pzHarness{harness: h, s3: objects}
}

func (p *pzHarness) pz(op string, input map[string]any) reply {
	p.t.Helper()
	return p.jsonIn("us-east-1", "personalize", op, input)
}

func (p *pzHarness) recommend(region string, input map[string]any) reply {
	p.t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		p.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/recommendations", bytes.NewReader(data))
	sign(req, "personalize", region)
	return p.do(req)
}

func (p *pzHarness) ok(r reply) map[string]any {
	p.t.Helper()
	if r.status != 200 {
		p.t.Fatalf("want 200, got %d %s", r.status, r.raw)
	}
	return r.body
}

// pzCSV writes interactions: user u%02d interacted with item i%02d for every
// item below its own limit, plus extra rows as given.
func pzCSV(header string, rows ...string) string {
	return header + "\n" + strings.Join(rows, "\n") + "\n"
}

// pzData returns 1,000+ interactions of 40 users whose distinct-user count per
// item differs from its raw interaction count: user u00 clicks item zz-spam 300
// times, which must not make it popular.
func pzData() ([]string, map[string]int) {
	var rows []string
	users := map[string]map[string]bool{}
	add := func(user, item, event string, ts int) {
		rows = append(rows, fmt.Sprintf("%s,%s,%s,%d", user, item, event, ts))
		if users[item] == nil {
			users[item] = map[string]bool{}
		}
		users[item][user] = true
	}
	ts := 1_700_000_000
	for u := 0; u < 40; u++ {
		for i := 0; i <= u%25; i++ {
			event := "click"
			if i%3 == 0 {
				event = "purchase"
			}
			// Each pair is recorded twice: raw counts grow, distinct users do not.
			for repeat := 0; repeat < 2; repeat++ {
				add(fmt.Sprintf("u%02d", u), fmt.Sprintf("i%02d", i), event, ts)
				ts++
			}
		}
	}
	for n := 0; n < 300; n++ {
		add("u00", "zz-spam", "click", ts)
		ts++
	}
	counts := map[string]int{}
	for item, set := range users {
		counts[item] = len(set)
	}
	return rows, counts
}

// pzRanking orders items by distinct users, then item ID.
func pzRanking(counts map[string]int) []string {
	var items []string
	for item := range counts {
		items = append(items, item)
	}
	sort.Slice(items, func(a, b int) bool {
		if counts[items[a]] != counts[items[b]] {
			return counts[items[a]] > counts[items[b]]
		}
		return items[a] < items[b]
	})
	return items
}

const pzSchema = `{"type":"record","name":"Interactions","namespace":"com.amazonaws.personalize.schema","fields":[{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"EVENT_TYPE","type":"string"},{"name":"TIMESTAMP","type":"long"},{"name":"EVENT_VALUE","type":["null","float"]}],"version":"1.0"}`

// pzSetup creates a schema, dataset group and Interactions dataset.
func (p *pzHarness) pzSetup(prefix string) (group, dataset string) {
	p.t.Helper()
	schema := p.ok(p.pz("CreateSchema", map[string]any{"name": prefix + "-schema", "schema": pzSchema}))["schemaArn"].(string)
	group = p.ok(p.pz("CreateDatasetGroup", map[string]any{"name": prefix + "-group"}))["datasetGroupArn"].(string)
	dataset = p.ok(p.pz("CreateDataset", map[string]any{"name": prefix + "-events", "schemaArn": schema, "datasetGroupArn": group, "datasetType": "Interactions"}))["datasetArn"].(string)
	return group, dataset
}

func (p *pzHarness) importJob(name, dataset, key string, extra map[string]any) map[string]any {
	p.t.Helper()
	input := map[string]any{"jobName": name, "datasetArn": dataset, "roleArn": pzRole, "dataSource": map[string]any{"dataLocation": "s3://lake/" + key}}
	for k, v := range extra {
		input[k] = v
	}
	arn := p.ok(p.pz("CreateDatasetImportJob", input))["datasetImportJobArn"].(string)
	return p.ok(p.pz("DescribeDatasetImportJob", map[string]any{"datasetImportJobArn": arn}))["datasetImportJob"].(map[string]any)
}

func (p *pzHarness) solution(name, group string, extra map[string]any) string {
	p.t.Helper()
	input := map[string]any{"name": name, "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false}
	for k, v := range extra {
		input[k] = v
	}
	return p.ok(p.pz("CreateSolution", input))["solutionArn"].(string)
}

func (p *pzHarness) version(solution string) (string, map[string]any) {
	p.t.Helper()
	arn := p.ok(p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution}))["solutionVersionArn"].(string)
	return arn, p.ok(p.pz("DescribeSolutionVersion", map[string]any{"solutionVersionArn": arn}))["solutionVersion"].(map[string]any)
}

func pzItems(t *testing.T, r reply) []string {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("recommendations %d %s", r.status, r.raw)
	}
	var out []string
	for _, item := range r.body["itemList"].([]any) {
		entry := item.(map[string]any)
		if _, scored := entry["score"]; scored || len(entry) != 1 {
			t.Fatalf("Popularity-Count items carry only itemId: %v", entry)
		}
		out = append(out, entry["itemId"].(string))
	}
	return out
}

func (p *pzHarness) count(query string, args ...any) int {
	p.t.Helper()
	var n int
	if err := p.db.QueryRow(query, args...).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

// pzReady imports the standard data and returns an ACTIVE campaign.
func (p *pzHarness) pzReady(prefix string) (group, dataset, solution, version, campaign string) {
	p.t.Helper()
	group, dataset = p.pzSetup(prefix)
	rows, _ := pzData()
	p.s3.put("us-east-1", "lake", prefix+".csv", pzCSV("USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP", rows...))
	if job := p.importJob(prefix+"-import", dataset, prefix+".csv", nil); job["status"] != "ACTIVE" {
		p.t.Fatalf("import %v", job)
	}
	solution = p.solution(prefix+"-popular", group, nil)
	version, described := p.version(solution)
	if described["status"] != "ACTIVE" {
		p.t.Fatalf("version %v", described)
	}
	campaign = p.ok(p.pz("CreateCampaign", map[string]any{"name": prefix + "-campaign", "solutionVersionArn": version}))["campaignArn"].(string)
	return
}

func TestPersonalizeImportTrainDeployAndRecommendOverTheWire(t *testing.T) {
	p := newPZ(t)
	group, dataset := p.pzSetup("shop")
	rows, counts := pzData()
	p.s3.put("us-east-1", "lake", "events.csv", pzCSV("USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP", rows...))
	job := p.importJob("load-1", dataset, "events.csv", map[string]any{"tags": personalizeTags("team", "a")})
	if job["status"] != "ACTIVE" || job["importMode"] != "FULL" || job["datasetArn"] != dataset || job["roleArn"] != pzRole ||
		job["jobName"] != "load-1" || job["datasetImportJobArn"] != "arn:aws:personalize:us-east-1:000000000000:dataset-import-job/load-1" {
		t.Fatalf("job %v", job)
	}
	if _, failed := job["failureReason"]; failed {
		t.Fatalf("job %v", job)
	}
	want := fmt.Sprintf("%.3f", float64(p.now.UnixMilli())/1000)
	for _, member := range []string{"creationDateTime", "lastUpdatedDateTime"} {
		if got := fmt.Sprint(job[member]); got != strings.TrimRight(strings.TrimRight(want, "0"), ".") && got != want {
			t.Fatalf("%s is %T %v, want epoch seconds %s", member, job[member], job[member], want)
		}
	}
	if p.s3.maxSeen != personalizeMaxObjectBytes {
		t.Fatalf("object bound %d", p.s3.maxSeen)
	}
	if n := p.count("SELECT count(*) FROM aws_personalize_interactions WHERE dataset=?", dataset); n != len(rows) {
		t.Fatalf("stored %d of %d interactions", n, len(rows))
	}
	jobs := p.ok(p.pz("ListDatasetImportJobs", map[string]any{"datasetArn": dataset}))["datasetImportJobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("jobs %v", jobs)
	}
	if jobs := p.ok(p.pz("ListDatasetImportJobs", map[string]any{"datasetArn": dataset + "x"}))["datasetImportJobs"].([]any); len(jobs) != 0 {
		t.Fatalf("filtered jobs %v", jobs)
	}

	solution := p.solution("popular", group, map[string]any{"tags": personalizeTags("team", "a")})
	described := p.ok(p.pz("DescribeSolution", map[string]any{"solutionArn": solution}))["solution"].(map[string]any)
	if described["status"] != "ACTIVE" || described["recipeArn"] != personalizeRecipe || described["performHPO"] != false ||
		described["performAutoML"] != false || described["performAutoTraining"] != false || described["datasetGroupArn"] != group {
		t.Fatalf("solution %v", described)
	}
	if _, has := described["latestSolutionVersion"]; has {
		t.Fatalf("a new solution has no version: %v", described)
	}
	version, v := p.version(solution)
	if !strings.HasPrefix(version, solution+"/") || v["status"] != "ACTIVE" || v["trainingMode"] != "FULL" || v["trainingType"] != "MANUAL" ||
		v["recipeArn"] != personalizeRecipe || v["solutionArn"] != solution || v["datasetGroupArn"] != group {
		t.Fatalf("version %s %v", version, v)
	}
	latest := p.ok(p.pz("DescribeSolution", map[string]any{"solutionArn": solution}))["solution"].(map[string]any)["latestSolutionVersion"].(map[string]any)
	if latest["solutionVersionArn"] != version || latest["status"] != "ACTIVE" {
		t.Fatalf("latest %v", latest)
	}
	if versions := p.ok(p.pz("ListSolutionVersions", map[string]any{"solutionArn": solution}))["solutionVersions"].([]any); len(versions) != 1 {
		t.Fatalf("versions %v", versions)
	}

	campaign := p.ok(p.pz("CreateCampaign", map[string]any{"name": "home", "solutionVersionArn": version}))["campaignArn"].(string)
	c := p.ok(p.pz("DescribeCampaign", map[string]any{"campaignArn": campaign}))["campaign"].(map[string]any)
	if c["status"] != "ACTIVE" || fmt.Sprint(c["minProvisionedTPS"]) != "1" || c["solutionVersionArn"] != version {
		t.Fatalf("campaign %v", c)
	}
	for _, hidden := range []string{"solutionArn", "datasetGroupArn"} {
		if _, leaked := c[hidden]; leaked {
			t.Fatalf("internal member %s leaked: %v", hidden, c)
		}
	}
	if list := p.ok(p.pz("ListCampaigns", map[string]any{"solutionArn": solution}))["campaigns"].([]any); len(list) != 1 {
		t.Fatalf("campaigns %v", list)
	}
	if list := p.ok(p.pz("ListCampaigns", map[string]any{"solutionArn": solution + "x"}))["campaigns"].([]any); len(list) != 0 {
		t.Fatalf("campaigns of another solution %v", list)
	}

	ranking := pzRanking(counts)
	got := pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u07"}))
	if strings.Join(got, ",") != strings.Join(ranking[:personalizeDefaultResults], ",") {
		t.Fatalf("default page\n got %v\nwant %v", got, ranking[:personalizeDefaultResults])
	}
	if got[0] != "i00" || slicesIndex(got, "zz-spam") >= 0 && slicesIndex(got, "zz-spam") < slicesIndex(got, "i19") {
		t.Fatalf("raw counts must not rank items: %v", got)
	}
	other := pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "somebody-new", "itemId": "i03", "numResults": 3}))
	if strings.Join(other, ",") != strings.Join(ranking[:3], ",") {
		t.Fatalf("numResults 3: %v", other)
	}
	all := pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u01", "numResults": 500}))
	if strings.Join(all, ",") != strings.Join(ranking, ",") {
		t.Fatalf("all items %v want %v", all, ranking)
	}
	if none := pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u01", "numResults": 0})); len(none) != 0 {
		t.Fatalf("numResults 0: %v", none)
	}
	r := p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u01"})
	if id, _ := r.body["recommendationId"].(string); !strings.HasPrefix(id, "RID-") || len(id) != 40 {
		t.Fatalf("recommendationId %q", id)
	}

	// Tags on the new kinds work by ARN.
	expect(t, p.pz("TagResource", map[string]any{"resourceArn": campaign, "tags": personalizeTags("env", "dev")}), 200, "")
	if tags := tagsOf(t, p.pz("ListTagsForResource", map[string]any{"resourceArn": solution}), "tags", "tagKey"); tags["team"] != "a" {
		t.Fatalf("solution tags %v", tags)
	}

	// Restart: a new engine on the same database serves the same state.
	restarted := newPZOn(t, p.db, p.s3)
	if again := pzItems(t, restarted.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u07"})); strings.Join(again, ",") != strings.Join(got, ",") {
		t.Fatalf("after restart %v", again)
	}
	if v := restarted.ok(restarted.pz("DescribeSolutionVersion", map[string]any{"solutionVersionArn": version}))["solutionVersion"].(map[string]any); v["status"] != "ACTIVE" {
		t.Fatalf("after restart %v", v)
	}
}

func slicesIndex(items []string, item string) int {
	for i, v := range items {
		if v == item {
			return i
		}
	}
	return -1
}

func TestPersonalizeEventTypeAndTrainingMinimums(t *testing.T) {
	p := newPZ(t)
	group, dataset := p.pzSetup("shop")
	rows, _ := pzData()
	p.s3.put("us-east-1", "lake", "events.csv", pzCSV("USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP", rows...))
	p.importJob("load", dataset, "events.csv", nil)

	// purchase events alone are fewer than 1,000 records.
	purchases := p.solution("purchases", group, map[string]any{"eventType": "purchase"})
	_, v := p.version(purchases)
	if v["status"] != "CREATE FAILED" || !strings.Contains(fmt.Sprint(v["failureReason"]), "at least 1000 interactions") || v["eventType"] != "purchase" {
		t.Fatalf("version %v", v)
	}
	latest := p.ok(p.pz("DescribeSolution", map[string]any{"solutionArn": purchases}))["solution"].(map[string]any)["latestSolutionVersion"].(map[string]any)
	if latest["status"] != "CREATE FAILED" || latest["failureReason"] == nil {
		t.Fatalf("latest %v", latest)
	}
	failedVersion := v["solutionVersionArn"].(string)
	expect(t, p.pz("CreateCampaign", map[string]any{"name": "nope", "solutionVersionArn": failedVersion}), 400, "InvalidInputException")
	if n := p.count("SELECT count(*) FROM aws_personalize_rankings WHERE version=?", failedVersion); n != 0 {
		t.Fatalf("a failed version keeps no ranking: %d", n)
	}

	// Exactly 1,000 records of 25 users with two interactions each train;
	// 999 records do not; 1,000 records of 24 active users do not.
	build := func(records, active int) []string {
		var out []string
		for u := 0; u < active; u++ {
			out = append(out, fmt.Sprintf("a%02d,x%02d,view,%d", u, u, 1+u), fmt.Sprintf("a%02d,y%02d,view,%d", u, u, 100+u))
		}
		for n := len(out); n < records; n++ {
			out = append(out, fmt.Sprintf("solo%04d,z,view,%d", n, 1000+n))
		}
		return out
	}
	cases := []struct {
		name            string
		records, active int
		status, reason  string
	}{
		{"exact", 1000, 25, "ACTIVE", ""},
		{"few-records", 999, 25, "CREATE FAILED", "at least 1000 interactions"},
		{"few-users", 1000, 24, "CREATE FAILED", "at least 25 users"},
		{"few-percent", 4000, 25, "CREATE FAILED", "1 percent"},
	}
	for _, c := range cases {
		g, d := p.pzSetup(c.name)
		p.s3.put("us-east-1", "lake", c.name+".csv", pzCSV("USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP", build(c.records, c.active)...))
		if job := p.importJob(c.name+"-load", d, c.name+".csv", nil); job["status"] != "ACTIVE" {
			t.Fatalf("%s import %v", c.name, job)
		}
		_, v := p.version(p.solution(c.name+"-solution", g, nil))
		if v["status"] != c.status || c.reason != "" && !strings.Contains(fmt.Sprint(v["failureReason"]), c.reason) {
			t.Fatalf("%s: %v", c.name, v)
		}
	}

	// A group without an Interactions dataset, or with two, cannot train.
	empty := p.ok(p.pz("CreateDatasetGroup", map[string]any{"name": "empty"}))["datasetGroupArn"].(string)
	if _, v := p.version(p.solution("nothing", empty, nil)); !strings.Contains(fmt.Sprint(v["failureReason"]), "no Interactions dataset") {
		t.Fatalf("empty group %v", v)
	}
	schema := p.ok(p.pz("DescribeDataset", map[string]any{"datasetArn": dataset}))["dataset"].(map[string]any)["schemaArn"]
	p.ok(p.pz("CreateDataset", map[string]any{"name": "second", "schemaArn": schema, "datasetGroupArn": group, "datasetType": "INTERACTIONS"}))
	if _, v := p.version(p.solution("double", group, nil)); !strings.Contains(fmt.Sprint(v["failureReason"]), "more than one Interactions dataset") {
		t.Fatalf("two datasets %v", v)
	}
}

func TestPersonalizeImportModesAndFailedImportsChangeNoData(t *testing.T) {
	p := newPZ(t)
	group, dataset := p.pzSetup("shop")
	header := "USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP"

	// INCREMENTAL before any bulk import is refused and stores nothing.
	p.s3.put("us-east-1", "lake", "small.csv", pzCSV(header, "u1,a,click,1", "u2,a,click,2", "u2,b,click,3"))
	expect(t, p.pz("CreateDatasetImportJob", map[string]any{"jobName": "inc", "datasetArn": dataset, "roleArn": pzRole, "importMode": "INCREMENTAL",
		"dataSource": map[string]any{"dataLocation": "s3://lake/small.csv"}}), 400, "InvalidInputException")
	if n := p.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='datasetImportJob'"); n != 0 {
		t.Fatalf("refused import stored %d jobs", n)
	}

	stored := func() int {
		return p.count("SELECT count(*) FROM aws_personalize_interactions WHERE dataset=?", dataset)
	}
	p.importJob("full-1", dataset, "small.csv", nil)
	if stored() != 3 {
		t.Fatalf("full import stored %d", stored())
	}
	p.s3.put("us-east-1", "lake", "more.csv", pzCSV(header, "u3,c,click,4", "u4,c,,5"))
	if job := p.importJob("inc-1", dataset, "more.csv", map[string]any{"importMode": "INCREMENTAL"}); job["status"] != "ACTIVE" || job["importMode"] != "INCREMENTAL" || stored() != 5 {
		t.Fatalf("incremental %v stored %d", job, stored())
	}
	if n := p.count("SELECT count(*) FROM aws_personalize_interactions WHERE dataset=? AND event_type IS NULL", dataset); n != 1 {
		t.Fatalf("an empty EVENT_TYPE is stored as null: %d", n)
	}
	if job := p.importJob("full-2", dataset, "more.csv", nil); job["status"] != "ACTIVE" || stored() != 2 {
		t.Fatalf("a FULL import replaces the bulk data: %v stored %d", job, stored())
	}

	// Data problems fail the job with a reason and leave the data as it was.
	failures := map[string]string{
		"unknown-column.csv": pzCSV("USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP,COLOR", "u1,a,click,1,red"),
		"missing-user.csv":   pzCSV("ITEM_ID,EVENT_TYPE,TIMESTAMP", "a,click,1"),
		"missing-event.csv":  pzCSV("USER_ID,ITEM_ID,TIMESTAMP", "u1,a,1"),
		"repeated.csv":       pzCSV("USER_ID,USER_ID,ITEM_ID,EVENT_TYPE,TIMESTAMP", "u1,u1,a,click,1"),
		"quoted.csv":         pzCSV(`"USER_ID",ITEM_ID,EVENT_TYPE,TIMESTAMP`, "u1,a,click,1"),
		"bad-time.csv":       pzCSV(header, "u1,a,click,yesterday"),
		"negative-time.csv":  pzCSV(header, "u1,a,click,-1"),
		"far-time.csv":       pzCSV(header, "u1,a,click,253402300800"),
		"empty-user.csv":     pzCSV(header, ",a,click,1"),
		"empty-item.csv":     pzCSV(header, "u1,,click,1"),
		"long-item.csv":      pzCSV(header, "u1,"+strings.Repeat("x", 257)+",click,1"),
		"control.csv":        pzCSV(header, "u\x01,a,click,1"),
		"nul.csv":            pzCSV(header, "u\x00,a,click,1"),
		"latin1.csv":         pzCSV(header, "u\xe9,a,click,1"),
		"ragged.csv":         pzCSV(header, "u1,a,click"),
		"bad-float.csv":      pzCSV(header+",EVENT_VALUE", "u1,a,click,1,NaN"),
		"empty-float.csv":    pzCSV(header+",EVENT_VALUE", "u1,a,click,1,x"),
		"empty.csv":          "",
	}
	for key, data := range failures {
		p.s3.put("us-east-1", "lake", key, data)
		job := p.importJob("bad-"+strings.TrimSuffix(key, ".csv"), dataset, key, nil)
		if job["status"] != "CREATE FAILED" || fmt.Sprint(job["failureReason"]) == "" || stored() != 2 {
			t.Fatalf("%s: %v stored %d", key, job, stored())
		}
	}
	for name, extra := range map[string]map[string]any{
		"no-role":        {"roleArn": nil},
		"denied-role":    {"roleArn": "arn:aws:iam::000000000000:role/other"},
		"missing-object": {"dataSource": map[string]any{"dataLocation": "s3://lake/none.csv"}},
	} {
		input := map[string]any{"jobName": name, "datasetArn": dataset, "roleArn": pzRole, "dataSource": map[string]any{"dataLocation": "s3://lake/small.csv"}}
		for k, v := range extra {
			if v == nil {
				delete(input, k)
			} else {
				input[k] = v
			}
		}
		arn := p.ok(p.pz("CreateDatasetImportJob", input))["datasetImportJobArn"].(string)
		job := p.ok(p.pz("DescribeDatasetImportJob", map[string]any{"datasetImportJobArn": arn}))["datasetImportJob"].(map[string]any)
		if job["status"] != "CREATE FAILED" || stored() != 2 {
			t.Fatalf("%s: %v stored %d", name, job, stored())
		}
	}
	// A BOM before the header is accepted.
	p.s3.put("us-east-1", "lake", "bom.csv", "\xef\xbb\xbf"+pzCSV(header+",EVENT_VALUE", "u1,a,click,1,", "u2,a,,2,0.5"))
	if job := p.importJob("bom", dataset, "bom.csv", nil); job["status"] != "ACTIVE" || stored() != 2 {
		t.Fatalf("bom %v", job)
	}

	// The interaction limit counts the rows already kept by an INCREMENTAL import.
	if _, err := p.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 3 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO aws_personalize_interactions(dataset,seq,user_id,item_id,event_type,ts) SELECT ?, i, 'filler', 'f', NULL, 1 FROM n`, personalizeMaxRows, dataset); err != nil {
		t.Fatal(err)
	}
	if stored() != personalizeMaxRows {
		t.Fatalf("filled %d", stored())
	}
	p.s3.put("us-east-1", "lake", "one.csv", pzCSV(header, "u9,z,click,9"))
	if job := p.importJob("overflow", dataset, "one.csv", map[string]any{"importMode": "INCREMENTAL"}); job["status"] != "CREATE FAILED" || !strings.Contains(fmt.Sprint(job["failureReason"]), "100000") || stored() != personalizeMaxRows {
		t.Fatalf("overflow %v stored %d", job, stored())
	}
	var many strings.Builder
	many.WriteString(header + "\n")
	for i := 0; i <= personalizeMaxRows; i++ {
		fmt.Fprintf(&many, "u%d,i,click,%d\n", i, i)
	}
	p.s3.put("us-east-1", "lake", "many.csv", many.String())
	if job := p.importJob("too-many", dataset, "many.csv", nil); job["status"] != "CREATE FAILED" || stored() != personalizeMaxRows {
		t.Fatalf("too many %v stored %d", job, stored())
	}
	if job := p.importJob("full-3", dataset, "one.csv", nil); job["status"] != "ACTIVE" || stored() != 1 {
		t.Fatalf("a FULL import replaces even a full dataset: %v %d", job, stored())
	}

	// Deleting the dataset removes its interactions; the jobs stay listed.
	expect(t, p.pz("DeleteDataset", map[string]any{"datasetArn": dataset}), 200, "")
	if stored() != 0 || len(p.ok(p.pz("ListDatasetImportJobs", map[string]any{"datasetArn": dataset}))["datasetImportJobs"].([]any)) == 0 {
		t.Fatalf("after delete: %d", stored())
	}
	_ = group
}

func TestPersonalizeRefusalsChangeNothing(t *testing.T) {
	p := newPZ(t)
	group, dataset := p.pzSetup("shop")
	_, _, solution, version, campaign := p.pzReady("ready")
	items := p.ok(p.pz("CreateSchema", map[string]any{"name": "items", "schema": `{"type":"record","name":"Items","fields":[{"name":"ITEM_ID","type":"string"}]}`}))["schemaArn"]
	itemsDataset := p.ok(p.pz("CreateDataset", map[string]any{"name": "items", "schemaArn": items, "datasetGroupArn": group, "datasetType": "Items"}))["datasetArn"]
	before := p.count("SELECT count(*) FROM aws_catalog_resources") + p.count("SELECT count(*) FROM aws_personalize_interactions")*1000 + p.count("SELECT count(*) FROM aws_personalize_rankings")*7
	importInput := func(changes map[string]any) map[string]any {
		in := map[string]any{"jobName": "j", "datasetArn": dataset, "roleArn": pzRole, "dataSource": map[string]any{"dataLocation": "s3://lake/x.csv"}}
		for k, v := range changes {
			in[k] = v
		}
		return in
	}
	solutionInput := func(changes map[string]any) map[string]any {
		in := map[string]any{"name": "s", "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false}
		for k, v := range changes {
			if v == nil {
				delete(in, k)
			} else {
				in[k] = v
			}
		}
		return in
	}
	refusals := []struct {
		op    string
		input map[string]any
		code  string
	}{
		{"CreateDatasetImportJob", importInput(map[string]any{"jobName": "a.b"}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"dataSource": map[string]any{"dataLocation": "https://lake/x.csv"}}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"dataSource": map[string]any{"dataLocation": "s3://lake/folder/"}}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"dataSource": map[string]any{"dataLocation": "s3://lake"}}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"dataSource": map[string]any{"dataLocation": "s3://lake/x\x01.csv"}}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"publishAttributionMetricsToS3": true}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"datasetArn": itemsDataset}), "InvalidInputException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"datasetArn": dataset + "x"}), "ResourceNotFoundException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"datasetArn": strings.Replace(dataset, "us-east-1", "ap-northeast-1", 1)}), "ResourceNotFoundException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"datasetArn": group}), "ResourceNotFoundException"},
		{"CreateDatasetImportJob", importInput(map[string]any{"jobName": "ready-import"}), "ResourceAlreadyExistsException"},
		{"CreateSolution", solutionInput(map[string]any{"recipeArn": "arn:aws:personalize:::recipe/aws-user-personalization-v2"}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"recipeArn": nil}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"performAutoTraining": nil}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"performAutoTraining": true}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"performAutoML": true}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"performHPO": true}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"performIncrementalUpdate": true}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"solutionConfig": map[string]any{"eventValueThreshold": "0.5"}}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"eventType": "cl\x00ick"}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"name": "has space"}), "InvalidInputException"},
		{"CreateSolution", solutionInput(map[string]any{"datasetGroupArn": group + "x"}), "ResourceNotFoundException"},
		{"CreateSolution", solutionInput(map[string]any{"name": "ready-popular"}), "ResourceAlreadyExistsException"},
		{"CreateSolutionVersion", map[string]any{"solutionArn": solution, "trainingMode": "UPDATE"}, "InvalidInputException"},
		{"CreateSolutionVersion", map[string]any{"solutionArn": solution, "trainingMode": "AUTOTRAIN"}, "InvalidInputException"},
		{"CreateSolutionVersion", map[string]any{"solutionArn": solution, "name": "x/y"}, "InvalidInputException"},
		{"CreateSolutionVersion", map[string]any{"solutionArn": solution + "x"}, "ResourceNotFoundException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": solution + "/$LATEST"}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": version, "campaignConfig": map[string]any{"syncWithLatestSolutionVersion": true}}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": version, "campaignConfig": map[string]any{"enableMetadataWithRecommendations": true}}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": version, "campaignConfig": map[string]any{"itemExplorationConfig": map[string]any{"explorationWeight": "0.3"}}}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": version, "campaignConfig": map[string]any{"rankingInfluence": map[string]any{"POPULARITY": 0.5}}}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c.d", "solutionVersionArn": version}, "InvalidInputException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": version + "0"}, "ResourceNotFoundException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": "arn:aws:personalize:us-east-1:000000000000:campaign/x"}, "ResourceNotFoundException"},
		{"CreateCampaign", map[string]any{"name": "c", "solutionVersionArn": strings.Replace(version, "us-east-1", "ap-northeast-1", 1)}, "ResourceNotFoundException"},
		{"CreateCampaign", map[string]any{"name": "ready-campaign", "solutionVersionArn": version}, "ResourceAlreadyExistsException"},
		{"UpdateCampaign", map[string]any{"campaignArn": campaign, "solutionVersionArn": version, "campaignConfig": map[string]any{"syncWithLatestSolutionVersion": true}}, "InvalidInputException"},
		{"UpdateCampaign", map[string]any{"campaignArn": campaign, "solutionVersionArn": version + "0"}, "ResourceNotFoundException"},
		{"UpdateCampaign", map[string]any{"campaignArn": campaign + "x", "minProvisionedTPS": 2}, "ResourceNotFoundException"},
		{"UpdateCampaign", map[string]any{"campaignArn": campaign, "minProvisionedTPS": 0}, "InvalidInputException"},
		{"DeleteSolution", map[string]any{"solutionArn": solution}, "ResourceInUseException"},
		{"DeleteSolution", map[string]any{"solutionArn": solution + "x"}, "ResourceNotFoundException"},
		{"DeleteDatasetGroup", map[string]any{"datasetGroupArn": p.ok(p.pz("DescribeSolution", map[string]any{"solutionArn": solution}))["solution"].(map[string]any)["datasetGroupArn"]}, "ResourceInUseException"},
	}
	for _, c := range refusals {
		r := p.pz(c.op, c.input)
		expect(t, r, 400, c.code)
		if after := p.count("SELECT count(*) FROM aws_catalog_resources") + p.count("SELECT count(*) FROM aws_personalize_interactions")*1000 + p.count("SELECT count(*) FROM aws_personalize_rankings")*7; after != before {
			t.Fatalf("%s %v changed state: %d -> %d", c.op, c.input, before, after)
		}
	}
	unchanged := p.ok(p.pz("DescribeCampaign", map[string]any{"campaignArn": campaign}))["campaign"].(map[string]any)
	if _, updated := unchanged["latestCampaignUpdate"]; updated {
		t.Fatalf("refused updates changed the campaign: %v", unchanged)
	}

	for _, c := range []struct {
		input  map[string]any
		status int
		code   string
	}{
		{map[string]any{"userId": "u1"}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "numResults": 501}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "filterArn": "arn:aws:personalize:us-east-1:000000000000:filter/f"}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "filterValues": map[string]any{"A": "\"b\""}}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "context": map[string]any{"DEVICE": "phone"}}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "metadataColumns": map[string]any{"ITEMS": []any{"GENRE"}}}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign, "userId": "u1", "promotions": []any{map[string]any{"name": "p", "percentPromotedItems": 10}}}, 400, "InvalidInputException"},
		{map[string]any{"recommenderArn": "arn:aws:personalize:us-east-1:000000000000:recommender/r", "userId": "u1"}, 400, "InvalidInputException"},
		{map[string]any{"campaignArn": campaign + "x", "userId": "u1"}, 404, "ResourceNotFoundException"},
		{map[string]any{"campaignArn": solution, "userId": "u1"}, 404, "ResourceNotFoundException"},
	} {
		expect(t, p.recommend("us-east-1", c.input), c.status, c.code)
	}
	for _, path := range []string{"/personalize-ranking", "/action-recommendations"} {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"campaignArn":"`+campaign+`","userId":"u1","inputList":["a"]}`))
		sign(req, "personalize", "us-east-1")
		expect(t, p.do(req), 501, "UnknownOperationException")
	}
}

func TestPersonalizeUpdateDeleteAndQuotas(t *testing.T) {
	p := newPZ(t)
	group, _, solution, version, campaign := p.pzReady("shop")
	second, _ := p.version(solution)
	p.now = p.now.Add(time.Hour)
	expect(t, p.pz("UpdateCampaign", map[string]any{"campaignArn": campaign, "solutionVersionArn": second, "minProvisionedTPS": 3,
		"campaignConfig": map[string]any{"syncWithLatestSolutionVersion": false}}), 200, "")
	c := p.ok(p.pz("DescribeCampaign", map[string]any{"campaignArn": campaign}))["campaign"].(map[string]any)
	update := c["latestCampaignUpdate"].(map[string]any)
	if c["solutionVersionArn"] != second || fmt.Sprint(c["minProvisionedTPS"]) != "3" || update["status"] != "ACTIVE" || update["solutionVersionArn"] != second ||
		fmt.Sprint(update["minProvisionedTPS"]) != "3" || fmt.Sprint(c["lastUpdatedDateTime"]) == fmt.Sprint(c["creationDateTime"]) {
		t.Fatalf("updated %v", c)
	}
	// What Describe returns round-trips through Update.
	expect(t, p.pz("UpdateCampaign", map[string]any{"campaignArn": campaign, "solutionVersionArn": c["solutionVersionArn"], "minProvisionedTPS": c["minProvisionedTPS"], "campaignConfig": c["campaignConfig"]}), 200, "")
	pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u1"}))

	// Quotas per dataset group: 10 solutions, 5 campaigns.
	for i := 1; i < personalizeSolutionsPerGroup; i++ {
		p.solution(fmt.Sprintf("s%d", i), group, nil)
	}
	expect(t, p.pz("CreateSolution", map[string]any{"name": "eleventh", "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false}), 400, "LimitExceededException")
	for i := 1; i < personalizeCampaignsPerGroup; i++ {
		p.ok(p.pz("CreateCampaign", map[string]any{"name": fmt.Sprintf("c%d", i), "solutionVersionArn": version}))
	}
	expect(t, p.pz("CreateCampaign", map[string]any{"name": "sixth", "solutionVersionArn": version}), 400, "LimitExceededException")
	// Another group's campaign cannot move into the full group.
	_, _, _, otherVersion, otherCampaign := p.pzReady("other")
	// UpdateCampaign models no LimitExceededException.
	expect(t, p.pz("UpdateCampaign", map[string]any{"campaignArn": otherCampaign, "solutionVersionArn": version}), 400, "InvalidInputException")
	expect(t, p.pz("UpdateCampaign", map[string]any{"campaignArn": campaign, "solutionVersionArn": otherVersion}), 200, "")
	expect(t, p.pz("UpdateCampaign", map[string]any{"campaignArn": otherCampaign, "solutionVersionArn": version}), 200, "")

	// Delete: a solution with campaigns is in use; then versions and rankings go with it.
	expect(t, p.pz("DeleteSolution", map[string]any{"solutionArn": solution}), 400, "ResourceInUseException")
	for _, item := range p.ok(p.pz("ListCampaigns", map[string]any{"solutionArn": solution}))["campaigns"].([]any) {
		expect(t, p.pz("DeleteCampaign", map[string]any{"campaignArn": item.(map[string]any)["campaignArn"]}), 200, "")
	}
	// The moved campaign belongs to the solution now, so it was listed and deleted.
	expect(t, p.recommend("us-east-1", map[string]any{"campaignArn": otherCampaign, "userId": "u1"}), 404, "ResourceNotFoundException")
	expect(t, p.pz("DeleteSolution", map[string]any{"solutionArn": solution}), 200, "")
	expect(t, p.pz("DescribeSolutionVersion", map[string]any{"solutionVersionArn": version}), 400, "ResourceNotFoundException")
	if n := p.count("SELECT count(*) FROM aws_personalize_rankings WHERE version IN (?,?)", version, second); n != 0 {
		t.Fatalf("rankings left: %d", n)
	}
	if n := p.count("SELECT count(*) FROM aws_personalize_rankings WHERE version=?", otherVersion); n == 0 {
		t.Fatal("another solution's ranking was removed")
	}
	expect(t, p.pz("DeleteSolution", map[string]any{"solutionArn": solution}), 400, "ResourceNotFoundException")
}

func TestPersonalizeVersionLimitAndPagination(t *testing.T) {
	p := newPZ(t)
	_, _, solution, _, _ := p.pzReady("shop")
	for i := 1; i < personalizeMaxVersions; i++ {
		p.ok(p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution, "name": fmt.Sprintf("v%d", i)}))
	}
	expect(t, p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution}), 400, "LimitExceededException")
	seen := map[string]bool{}
	token := ""
	for page := 0; ; page++ {
		input := map[string]any{"solutionArn": solution, "maxResults": 40}
		if token != "" {
			input["nextToken"] = token
		}
		body := p.ok(p.pz("ListSolutionVersions", input))
		for _, item := range body["solutionVersions"].([]any) {
			seen[item.(map[string]any)["solutionVersionArn"].(string)] = true
		}
		next, _ := body["nextToken"].(string)
		if next == "" {
			if page != 2 {
				t.Fatalf("pages %d", page)
			}
			break
		}
		token = next
	}
	if len(seen) != personalizeMaxVersions {
		t.Fatalf("listed %d versions", len(seen))
	}
	expect(t, p.pz("ListSolutionVersions", map[string]any{"solutionArn": solution, "nextToken": "bogus"}), 400, "InvalidNextTokenException")
}

func TestPersonalizeRegionsAreIsolated(t *testing.T) {
	p := newPZ(t)
	_, dataset, solution, version, campaign := p.pzReady("shop")
	tokyo := func(op string, input map[string]any) reply {
		return p.jsonIn("ap-northeast-1", "personalize", op, input)
	}
	expect(t, tokyo("DescribeCampaign", map[string]any{"campaignArn": campaign}), 400, "ResourceNotFoundException")
	expect(t, tokyo("DescribeSolutionVersion", map[string]any{"solutionVersionArn": version}), 400, "ResourceNotFoundException")
	expect(t, tokyo("CreateSolutionVersion", map[string]any{"solutionArn": solution}), 400, "ResourceNotFoundException")
	expect(t, tokyo("CreateCampaign", map[string]any{"name": "x", "solutionVersionArn": version}), 400, "ResourceNotFoundException")
	expect(t, tokyo("CreateDatasetImportJob", map[string]any{"jobName": "x", "datasetArn": dataset, "roleArn": pzRole, "dataSource": map[string]any{"dataLocation": "s3://lake/shop.csv"}}), 400, "ResourceNotFoundException")
	expect(t, tokyo("DeleteSolution", map[string]any{"solutionArn": solution}), 400, "ResourceNotFoundException")
	expect(t, tokyo("UpdateCampaign", map[string]any{"campaignArn": campaign, "minProvisionedTPS": 2}), 400, "ResourceNotFoundException")
	expect(t, tokyo("TagResource", map[string]any{"resourceArn": campaign, "tags": personalizeTags("k", "v")}), 400, "ResourceNotFoundException")
	for _, op := range []string{"ListCampaigns", "ListSolutions", "ListSolutionVersions", "ListDatasetImportJobs"} {
		body := p.ok(tokyo(op, map[string]any{}))
		for key, value := range body {
			if list, ok := value.([]any); ok && len(list) != 0 {
				t.Fatalf("%s %s: %v", op, key, list)
			}
		}
	}
	expect(t, p.recommend("ap-northeast-1", map[string]any{"campaignArn": campaign, "userId": "u1"}), 404, "ResourceNotFoundException")
	pzItems(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u1"}))
}

func TestPersonalizeAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	p := newPZ(t)
	group, dataset, solution, version, campaign := p.pzReady("shop")
	p.s3.put("us-east-1", "lake", "again.csv", pzCSV("USER_ID,ITEM_ID,TIMESTAMP", "u1,a,1"))
	job := "arn:aws:personalize:us-east-1:000000000000:dataset-import-job/again"
	newSolution := "arn:aws:personalize:us-east-1:000000000000:solution/fresh"
	newCampaign := "arn:aws:personalize:us-east-1:000000000000:campaign/fresh"
	spare := p.solution("spare", group, nil)
	tags := personalizeTags("team", "a")
	cases := []struct {
		name   string
		call   func() reply
		denied []string // each action+resource that must be allowed
	}{
		{"import", func() reply {
			return p.pz("CreateDatasetImportJob", map[string]any{"jobName": "again", "datasetArn": dataset, "roleArn": pzRole, "tags": tags, "dataSource": map[string]any{"dataLocation": "s3://lake/again.csv"}})
		}, []string{"personalize:CreateDatasetImportJob " + dataset, "personalize:CreateDatasetImportJob " + job, "iam:PassRole " + pzRole, "personalize:TagResource " + job}},
		{"solution", func() reply {
			return p.pz("CreateSolution", map[string]any{"name": "fresh", "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false, "tags": tags})
		}, []string{"personalize:CreateSolution " + group, "personalize:CreateSolution " + newSolution, "personalize:TagResource " + newSolution}},
		{"version", func() reply { return p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution}) },
			[]string{"personalize:CreateSolutionVersion " + solution}},
		{"campaign", func() reply {
			return p.pz("CreateCampaign", map[string]any{"name": "fresh", "solutionVersionArn": version, "tags": tags})
		}, []string{"personalize:CreateCampaign " + newCampaign, "personalize:CreateCampaign " + solution, "personalize:TagResource " + newCampaign}},
		{"update", func() reply {
			return p.pz("UpdateCampaign", map[string]any{"campaignArn": campaign, "minProvisionedTPS": 2})
		},
			[]string{"personalize:UpdateCampaign " + campaign}},
		{"delete-solution", func() reply { return p.pz("DeleteSolution", map[string]any{"solutionArn": spare}) },
			[]string{"personalize:DeleteSolution " + spare}},
		{"recommend", func() reply { return p.recommend("us-east-1", map[string]any{"campaignArn": campaign, "userId": "u1"}) },
			[]string{"personalize:GetRecommendations " + campaign}},
		{"dataset-group-role", func() reply {
			return p.pz("CreateDatasetGroup", map[string]any{"name": "keyed", "roleArn": pzRole, "kmsKeyArn": "arn:aws:kms:us-east-1:000000000000:key/k", "tags": tags})
		}, []string{"iam:PassRole " + pzRole, "personalize:CreateDatasetGroup arn:aws:personalize:us-east-1:000000000000:dataset-group/keyed",
			"personalize:TagResource arn:aws:personalize:us-east-1:000000000000:dataset-group/keyed"}},
		{"dataset", func() reply {
			schema := p.ok(p.pz("DescribeDataset", map[string]any{"datasetArn": dataset}))["dataset"].(map[string]any)["schemaArn"]
			return p.pz("CreateDataset", map[string]any{"name": "more", "schemaArn": schema, "datasetGroupArn": group, "datasetType": "Users", "tags": tags})
		}, []string{"personalize:CreateDataset " + group}},
		{"filter", func() reply {
			return p.pz("CreateFilter", map[string]any{"name": "f", "datasetGroupArn": group, "filterExpression": "EXCLUDE ItemID", "tags": tags})
		}, []string{"personalize:CreateFilter " + group, "personalize:TagResource arn:aws:personalize:us-east-1:000000000000:filter/f"}},
	}
	state := func() string {
		var out strings.Builder
		for _, table := range []string{"aws_catalog_resources", "aws_personalize_interactions", "aws_personalize_rankings"} {
			rows, err := p.db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := rows.Columns()
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				if err := rows.Scan(pointers...); err != nil {
					t.Fatal(err)
				}
				fmt.Fprintln(&out, values...)
			}
			rows.Close()
		}
		return out.String()
	}
	for _, c := range cases {
		for _, target := range c.denied {
			for _, decision := range []string{"explicit-deny", "implicit-deny"} {
				before := state()
				p.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
					if action+" "+resource == target {
						return decision, nil
					}
					return "allowed", nil
				}
				r := c.call()
				if r.status != 403 || r.code() != "AccessDeniedException" {
					t.Fatalf("%s with %s denied (%s): %d %s", c.name, target, decision, r.status, r.raw)
				}
				if after := state(); after != before {
					t.Fatalf("%s with %s denied changed state", c.name, target)
				}
			}
		}
		calls := 0
		p.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
			for _, target := range c.denied {
				if action+" "+resource == target {
					calls++
				}
			}
			return "allowed", nil
		}
		if r := c.call(); r.status != 200 {
			t.Fatalf("%s allowed: %d %s", c.name, r.status, r.raw)
		}
		if calls != len(c.denied) {
			t.Fatalf("%s checked %d of %d actions", c.name, calls, len(c.denied))
		}
	}
	// A denied caller learns nothing about a missing campaign.
	p.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "explicit-deny", nil }
	expect(t, p.recommend("us-east-1", map[string]any{"campaignArn": campaign + "-missing", "userId": "u1"}), 403, "AccessDeniedException")
	expect(t, p.pz("DeleteSolution", map[string]any{"solutionArn": solution + "-missing"}), 403, "AccessDeniedException")
	expect(t, p.pz("CreateCampaign", map[string]any{"name": "zz", "solutionVersionArn": version + "0"}), 403, "AccessDeniedException")
}

func TestPersonalizeConcurrentWritesNeverFailInternally(t *testing.T) {
	p := newPZ(t)
	group, _, solution, version, campaign := p.pzReady("shop")
	var wg sync.WaitGroup
	results := make(chan reply, 64)
	for i := 0; i < 12; i++ {
		wg.Add(4)
		go func() {
			defer wg.Done()
			results <- p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution})
		}()
		go func(i int) {
			defer wg.Done()
			results <- p.pz("UpdateCampaign", map[string]any{"campaignArn": campaign, "minProvisionedTPS": 1 + i})
		}(i)
		go func(i int) {
			defer wg.Done()
			results <- p.pz("CreateCampaign", map[string]any{"name": fmt.Sprintf("c%d", i), "solutionVersionArn": version})
		}(i)
		go func(i int) {
			defer wg.Done()
			results <- p.pz("CreateSolution", map[string]any{"name": fmt.Sprintf("s%d", i), "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false})
		}(i)
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.status >= 500 {
			t.Fatalf("internal failure %d %s", r.status, r.raw)
		}
	}
	if n := len(p.ok(p.pz("ListCampaigns", map[string]any{}))["campaigns"].([]any)); n != personalizeCampaignsPerGroup {
		t.Fatalf("campaigns %d exceed the quota", n)
	}
	if n := len(p.ok(p.pz("ListSolutions", map[string]any{"datasetGroupArn": group}))["solutions"].([]any)); n != personalizeSolutionsPerGroup {
		t.Fatalf("solutions %d", n)
	}
}

// Rows written by the previous release (generic schemas, groups and datasets,
// with a lower-case dataset type) still import and train.
func TestPersonalizePreviousReleaseRowsStillImport(t *testing.T) {
	p := newPZ(t)
	schema := `{"type":"record","name":"Interactions","fields":[{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"}],"version":"1.0"}`
	now := "2026-11-01T00:00:00Z"
	docs := []struct{ kind, id, name, arn, doc string }{
		{"schema", "old-schema", "old-schema", "arn:aws:personalize:us-east-1:000000000000:schema/old-schema",
			fmt.Sprintf(`{"name":"old-schema","schemaArn":"arn:aws:personalize:us-east-1:000000000000:schema/old-schema","schema":%q,"creationDateTime":%q,"lastUpdatedDateTime":%q}`, schema, now, now)},
		{"datasetGroup", "old-group", "old-group", "arn:aws:personalize:us-east-1:000000000000:dataset-group/old-group",
			fmt.Sprintf(`{"name":"old-group","datasetGroupArn":"arn:aws:personalize:us-east-1:000000000000:dataset-group/old-group","status":"ACTIVE","creationDateTime":%q,"lastUpdatedDateTime":%q}`, now, now)},
		{"dataset", "0d6c1b8e-0000-4000-8000-000000000001", "old-events", "arn:aws:personalize:us-east-1:000000000000:dataset/0d6c1b8e-0000-4000-8000-000000000001",
			fmt.Sprintf(`{"name":"old-events","datasetArn":"arn:aws:personalize:us-east-1:000000000000:dataset/0d6c1b8e-0000-4000-8000-000000000001","schemaArn":"arn:aws:personalize:us-east-1:000000000000:schema/old-schema","datasetGroupArn":"arn:aws:personalize:us-east-1:000000000000:dataset-group/old-group","datasetType":"interactions","status":"ACTIVE","creationDateTime":%q,"lastUpdatedDateTime":%q}`, now, now)},
	}
	for i, d := range docs {
		if _, err := p.db.Exec("INSERT INTO aws_catalog_resources("+columns+") VALUES('personalize','us-east-1',?,'',?,?,?,?,'{}',?,1)", d.kind, d.id, d.name, d.arn, d.doc, 100+i); err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := pzData()
	var plain []string
	for _, r := range rows {
		parts := strings.Split(r, ",")
		plain = append(plain, parts[0]+","+parts[1]+","+parts[3])
	}
	p.s3.put("us-east-1", "lake", "old.csv", pzCSV("USER_ID,ITEM_ID,TIMESTAMP", plain...))
	if job := p.importJob("old", docs[2].arn, "old.csv", nil); job["status"] != "ACTIVE" {
		t.Fatalf("job %v", job)
	}
	if _, v := p.version(p.solution("old", docs[1].arn, nil)); v["status"] != "ACTIVE" {
		t.Fatalf("version %v", v)
	}
	expect(t, p.pz("DescribeDataset", map[string]any{"datasetArn": docs[2].arn}), 200, "")
}

func TestPersonalizeImportFaultsLeaveNoPartialWrite(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		objects := &pzObjects{objects: map[string]string{}}
		p := newPZOn(t, db, objects)
		_, dataset := p.pzSetup("f")
		objects.put("us-east-1", "lake", "a.csv", pzCSV("USER_ID,ITEM_ID,TIMESTAMP", "u1,a,1", "u2,a,2", "u2,b,3"))
		return func(context.Context) error {
			r := p.pz("CreateDatasetImportJob", map[string]any{"jobName": "j", "datasetArn": dataset, "roleArn": pzRole, "dataSource": map[string]any{"dataLocation": "s3://lake/a.csv"}})
			if r.status != 200 {
				return fmt.Errorf("%d %s", r.status, r.raw)
			}
			return nil
		}
	})
}

func TestPersonalizeSchemaTypesOptionalMembersAndTagLimit(t *testing.T) {
	p := newPZ(t)
	group, dataset, solution, version, _ := p.pzReady("shop")

	// Schemas the simulator cannot import fail the job with the reason.
	for name, fields := range map[string]string{
		"int-item":    `{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"int"},{"name":"TIMESTAMP","type":"long"}`,
		"null-user":   `{"name":"USER_ID","type":["null","string"]},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"}`,
		"long-event":  `{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"},{"name":"EVENT_TYPE","type":"long"}`,
		"array-field": `{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"},{"name":"TAGS","type":{"type":"array","items":"string"}}`,
		"triple":      `{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"},{"name":"X","type":["null","string","int"]}`,
	} {
		schema := p.ok(p.pz("CreateSchema", map[string]any{"name": name, "schema": `{"type":"record","name":"Interactions","fields":[` + fields + `]}`}))["schemaArn"]
		g := p.ok(p.pz("CreateDatasetGroup", map[string]any{"name": name}))["datasetGroupArn"]
		d := p.ok(p.pz("CreateDataset", map[string]any{"name": name, "schemaArn": schema, "datasetGroupArn": g, "datasetType": "Interactions"}))["datasetArn"].(string)
		p.s3.put("us-east-1", "lake", name+".csv", pzCSV("USER_ID,ITEM_ID,TIMESTAMP", "u1,1,1"))
		if job := p.importJob(name, d, name+".csv", nil); job["status"] != "CREATE FAILED" || !strings.Contains(fmt.Sprint(job["failureReason"]), "schema") && !strings.Contains(fmt.Sprint(job["failureReason"]), "field") {
			t.Fatalf("%s: %v", name, job)
		}
	}

	// Boolean, int and double columns are type-checked and accepted.
	schema := p.ok(p.pz("CreateSchema", map[string]any{"name": "typed", "schema": `{"type":"record","name":"Interactions","fields":[{"name":"USER_ID","type":"string"},{"name":"ITEM_ID","type":"string"},{"name":"TIMESTAMP","type":"long"},{"name":"PREMIUM","type":"boolean"},{"name":"QTY","type":"int"},{"name":"PRICE","type":"double"}]}`}))["schemaArn"]
	g := p.ok(p.pz("CreateDatasetGroup", map[string]any{"name": "typed"}))["datasetGroupArn"]
	d := p.ok(p.pz("CreateDataset", map[string]any{"name": "typed", "schemaArn": schema, "datasetGroupArn": g, "datasetType": "interactions"}))["datasetArn"].(string)
	header := "USER_ID,ITEM_ID,TIMESTAMP,PREMIUM,QTY,PRICE"
	for key, c := range map[string]struct {
		row, status string
	}{
		"ok.csv":       {"u1,a,1,True,3,9.5", "ACTIVE"},
		"bool.csv":     {"u1,a,1,yes,3,9.5", "CREATE FAILED"},
		"int.csv":      {"u1,a,1,1,2147483648,9.5", "CREATE FAILED"},
		"double.csv":   {"u1,a,1,0,3,Inf", "CREATE FAILED"},
		"emptyint.csv": {"u1,a,1,0,,9.5", "CREATE FAILED"},
	} {
		p.s3.put("us-east-1", "lake", key, pzCSV(header, c.row))
		if job := p.importJob("typed-"+strings.TrimSuffix(key, ".csv"), d, key, map[string]any{"publishAttributionMetricsToS3": false}); job["status"] != c.status || job["publishAttributionMetricsToS3"] != false {
			t.Fatalf("%s: %v", key, job)
		}
	}

	// Optional members that keep their documented meaning are stored and echoed.
	s := p.solution("echo", group, map[string]any{"performIncrementalUpdate": false, "performHPO": false, "performAutoML": false, "solutionConfig": map[string]any{}})
	described := p.ok(p.pz("DescribeSolution", map[string]any{"solutionArn": s}))["solution"].(map[string]any)
	if described["performIncrementalUpdate"] != false {
		t.Fatalf("solution %v", described)
	}
	c := p.ok(p.pz("CreateCampaign", map[string]any{"name": "tuned", "solutionVersionArn": version, "minProvisionedTPS": 4,
		"campaignConfig": map[string]any{"syncWithLatestSolutionVersion": false, "enableMetadataWithRecommendations": false}}))["campaignArn"]
	campaign := p.ok(p.pz("DescribeCampaign", map[string]any{"campaignArn": c}))["campaign"].(map[string]any)
	config := campaign["campaignConfig"].(map[string]any)
	if fmt.Sprint(campaign["minProvisionedTPS"]) != "4" || config["syncWithLatestSolutionVersion"] != false || config["enableMetadataWithRecommendations"] != false {
		t.Fatalf("campaign %v", campaign)
	}

	// More than the simulator's 50 tags is TooManyTagsException, and nothing is stored.
	var tags []any
	for i := 0; i <= maxTagsPerResource; i++ {
		tags = append(tags, map[string]any{"tagKey": fmt.Sprintf("k%d", i), "tagValue": "v"})
	}
	before := p.count("SELECT count(*) FROM aws_catalog_resources")
	expect(t, p.pz("CreateSolution", map[string]any{"name": "tagged", "datasetGroupArn": group, "recipeArn": personalizeRecipe, "performAutoTraining": false, "tags": tags}), 400, "TooManyTagsException")
	expect(t, p.pz("CreateSolutionVersion", map[string]any{"solutionArn": solution, "tags": tags}), 400, "TooManyTagsException")
	if after := p.count("SELECT count(*) FROM aws_catalog_resources"); after != before {
		t.Fatalf("refused tags stored rows: %d -> %d", before, after)
	}
	_ = dataset
}
