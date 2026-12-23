package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The sample of the PutDraftAppVersionTemplate reference, with the
// resourceNames of its second Application Component as the documented array.
const rhSample = `{
  "resources": [{
    "logicalResourceId": {"identifier": "testResourceID1", "logicalStackName": "testResourceStack1", "resourceGroupName": null},
    "type": "AWS::RDS::DBInstance",
    "name": "testResourceName"
  }],
  "appComponents": [
    {"name": "testappcomponent-test", "type": "AWS::ResilienceHub::AppComponent", "resourceNames": ["testResourceName"]},
    {"name": "testappcommon", "type": "AWS::ResilienceHub::AppComponent", "resourceNames": ["testResourceName"]}
  ],
  "excludedResources": {
    "logicalResourceIds": [{"identifier": "testResourceID2", "logicalStackName": "testResourceStack2", "resourceGroupName": ""}]
  },
  "version": 2.0
}`

// A clock with milliseconds, so a comparison that drops them is noticed.
var rhClock = time.Date(2026, 11, 6, 12, 0, 0, 456_000_000, time.UTC)

func rhOn(t *testing.T, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: rhClock}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{resilienceHub})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func rhHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, resilienceHub)
	h.now = rhClock
	return h
}

func (h *harness) rhIn(region, operation string, input map[string]any) reply {
	h.t.Helper()
	path := map[string]string{"CreateApp": "/create-app", "DeleteApp": "/delete-app", "DescribeApp": "/describe-app",
		"PutDraftAppVersionTemplate": "/put-draft-app-version-template", "DescribeAppVersionTemplate": "/describe-app-version-template",
		"PublishAppVersion": "/publish-app-version", "ListAppVersions": "/list-app-versions"}[operation]
	return h.in(region, "resiliencehub", "POST", path, input)
}

func (h *harness) rh(operation string, input map[string]any) reply {
	h.t.Helper()
	return h.rhIn("us-east-1", operation, input)
}

func (h *harness) rhApp(region, name string) string {
	h.t.Helper()
	r := h.rhIn(region, "CreateApp", map[string]any{"name": name})
	expect(h.t, r, 200, "")
	return str(r.body["app"].(map[string]any)["appArn"])
}

func (h *harness) rhPut(app, body string) {
	h.t.Helper()
	expect(h.t, h.rh("PutDraftAppVersionTemplate", map[string]any{"appArn": app, "appTemplateBody": body}), 200, "")
}

func (h *harness) rhTemplate(app, version string) string {
	h.t.Helper()
	r := h.rh("DescribeAppVersionTemplate", map[string]any{"appArn": app, "appVersion": version})
	expect(h.t, r, 200, "")
	if r.body["appArn"] != app || r.body["appVersion"] != version {
		h.t.Fatalf("template of %s: %v", version, r.body)
	}
	return str(r.body["appTemplateBody"])
}

// rhDump is every stored version row, for comparisons around a refusal.
func (h *harness) rhDump() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT app, identifier, COALESCE(version_name, '<none>'), created_ms, template FROM aws_resiliencehub_versions ORDER BY app, identifier")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var app, name, template string
		var identifier, created int64
		if err := rows.Scan(&app, &identifier, &name, &created, &template); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s|%d|%s|%d|%s\n", app, identifier, name, created, template)
	}
	return out.String()
}

func rhEpoch(t time.Time) string {
	return json.Number(fmt.Sprintf("%d.%03d", t.Unix(), t.Nanosecond()/1e6)).String()
}

func TestResilienceHubDraftIsPublishedAsNumberedVersions(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	expect(t, h.rh("DescribeAppVersionTemplate", map[string]any{"appArn": app, "appVersion": "draft"}), 404, "ResourceNotFoundException")
	expect(t, h.rh("DescribeAppVersionTemplate", map[string]any{"appArn": app, "appVersion": "release"}), 404, "ResourceNotFoundException")
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 400, "ValidationException")
	if empty := h.rh("ListAppVersions", map[string]any{"appArn": app}); empty.status != 200 || fmt.Sprint(empty.body["appVersions"]) != "[]" || empty.body["nextToken"] != nil {
		t.Fatalf("no versions yet: %d %s", empty.status, empty.raw)
	}

	put := h.rh("PutDraftAppVersionTemplate", map[string]any{"appArn": app, "appTemplateBody": rhSample})
	expect(t, put, 200, "")
	if put.body["appArn"] != app || put.body["appVersion"] != "draft" || len(put.body) != 2 {
		t.Fatalf("put %v", put.body)
	}
	if got := h.rhTemplate(app, "draft"); got != rhSample {
		t.Fatalf("the draft is returned as stored, got %q", got)
	}
	first := h.rh("PublishAppVersion", map[string]any{"appArn": app, "versionName": "v1"})
	expect(t, first, 200, "")
	if first.body["appArn"] != app || first.body["appVersion"] != "release" || first.body["identifier"] != json.Number("1") || first.body["versionName"] != "v1" {
		t.Fatalf("first publish %s", first.raw)
	}
	// The draft stays and can change without touching what was published.
	next := `{"resources":[],"appComponents":[],"version":2.0}`
	h.rhPut(app, next)
	if h.rhTemplate(app, "release") != rhSample || h.rhTemplate(app, "1") != rhSample || h.rhTemplate(app, "draft") != next {
		t.Fatal("a published version must keep the template it was published with")
	}
	published := h.now
	h.now = h.now.Add(90*time.Minute + 333*time.Millisecond)
	second := h.rh("PublishAppVersion", map[string]any{"appArn": app})
	expect(t, second, 200, "")
	if _, named := second.body["versionName"]; named || second.body["identifier"] != json.Number("2") {
		t.Fatalf("unnamed publish %s", second.raw)
	}
	if h.rhTemplate(app, "release") != next || h.rhTemplate(app, "2") != next || h.rhTemplate(app, "1") != rhSample {
		t.Fatal("release must be the latest published version")
	}
	for _, unknown := range []string{"0", "01", "+1", "-1", "3", "latest", "Draft", "9223372036854775808"} {
		expect(t, h.rh("DescribeAppVersionTemplate", map[string]any{"appArn": app, "appVersion": unknown}), 404, "ResourceNotFoundException")
	}

	listed := h.rh("ListAppVersions", map[string]any{"appArn": app})
	expect(t, listed, 200, "")
	want := fmt.Sprintf(`{"appVersions":[{"appVersion":"1","creationTime":%s,"identifier":1,"versionName":"v1"},{"appVersion":"release","creationTime":%s,"identifier":2}]}`, rhEpoch(published), rhEpoch(h.now))
	if got := strings.TrimSpace(listed.raw); got != want {
		t.Fatalf("versions on the wire\n got %s\nwant %s", got, want)
	}
}

func TestResilienceHubRefusedTemplatesChangeNothing(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
	before := h.rhDump()
	resource := func(name string) string {
		return `{"logicalResourceId":{"identifier":"` + name + `"},"type":"AWS::S3::Bucket","name":"` + name + `"}`
	}
	component := func(name, resources string) string {
		return `{"name":"` + name + `","type":"AWS::ResilienceHub::StorageAppComponent","resourceNames":[` + resources + `]}`
	}
	repeat := func(n int, item func(i int) string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = item(i)
		}
		return strings.Join(items, ",")
	}
	// Short names keep 400 resources and 200 components inside the size quota.
	short := func(i int) string {
		return fmt.Sprintf(`{"logicalResourceId":{"identifier":"r%d"},"type":"T","name":"r%d"}`, i, i)
	}
	shortComponent := func(i int) string { return fmt.Sprintf(`{"name":"c%d","type":"T"}`, i) }
	padded := func(size int) string {
		const head, tail = `{"additionalInfo":{"k":"`, `"}}`
		return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
	}
	refused := map[string]string{
		"empty":                    ``,
		"not JSON":                 `resources`,
		"truncated":                `{"resources":[`,
		"text after the value":     `{"resources":[]}]`,
		"two values":               `{"resources":[]} {"resources":[]}`,
		"trailing comma":           `{"resources":[],}`,
		"repeated key":             `{"resources":[],"resources":[]}`,
		"repeated nested key":      `{"resources":[{"logicalResourceId":{"identifier":"a","identifier":"b"},"type":"T","name":"n"}]}`,
		"number key":               `{1:[]}`,
		"array root":               `[]`,
		"string root":              `"resources"`,
		"unknown member":           `{"resources":[],"inputSources":[]}`,
		"character outside model":  `{"resources":[],"additionalInfo":{"k":"a(b)"}}`,
		"resources object":         `{"resources":{}}`,
		"resource string":          `{"resources":["a"]}`,
		"resource member":          `{"resources":[{"logicalResourceId":{"identifier":"a"},"type":"T","name":"n","physicalResourceId":"x"}]}`,
		"no logical id":            `{"resources":[{"type":"T","name":"n"}]}`,
		"logical id string":        `{"resources":[{"logicalResourceId":"a","type":"T","name":"n"}]}`,
		"logical id member":        `{"resources":[{"logicalResourceId":{"identifier":"a","stack":"s"},"type":"T","name":"n"}]}`,
		"no identifier":            `{"resources":[{"logicalResourceId":{"logicalStackName":"s"},"type":"T","name":"n"}]}`,
		"empty identifier":         `{"resources":[{"logicalResourceId":{"identifier":""},"type":"T","name":"n"}]}`,
		"source number":            `{"resources":[{"logicalResourceId":{"identifier":"a","eksSourceName":1},"type":"T","name":"n"}]}`,
		"no type":                  `{"resources":[{"logicalResourceId":{"identifier":"a"},"name":"n"}]}`,
		"name number":              `{"resources":[{"logicalResourceId":{"identifier":"a"},"type":"T","name":1}]}`,
		"empty name":               `{"resources":[{"logicalResourceId":{"identifier":"a"},"type":"T","name":""}]}`,
		"info array":               `{"resources":[{"logicalResourceId":{"identifier":"a"},"type":"T","name":"n","additionalInfo":[]}]}`,
		"info number":              `{"additionalInfo":{"failover-regions":1}}`,
		"info list of numbers":     `{"additionalInfo":{"failover-regions":["a",1]}}`,
		"info nested object":       `{"appComponents":[{"name":"c","type":"T","additionalInfo":{"k":{"a":"b"}}}]}`,
		"components object":        `{"appComponents":{}}`,
		"component number":         `{"appComponents":[1]}`,
		"component member":         `{"appComponents":[{"name":"c","type":"T","id":"c"}]}`,
		"component without type":   `{"appComponents":[{"name":"c"}]}`,
		"component without name":   `{"appComponents":[{"type":"T"}]}`,
		"resourceNames string":     `{"appComponents":[{"name":"c","type":"T","resourceNames":"[testResourceName]"}]}`,
		"resourceNames number":     `{"appComponents":[{"name":"c","type":"T","resourceNames":[1]}]}`,
		"resourceNames empty name": `{"appComponents":[{"name":"c","type":"T","resourceNames":[""]}]}`,
		"six components per resource": `{"resources":[` + resource("shared") + `],"appComponents":[` +
			repeat(6, func(i int) string { return component(fmt.Sprintf("c%d", i), `"shared"`) }) + `]}`,
		"401 resources":            `{"resources":[` + repeat(401, short) + `]}`,
		"201 components":           `{"appComponents":[` + repeat(201, shortComponent) + `]}`,
		"excluded array":           `{"excludedResources":[]}`,
		"excluded member":          `{"excludedResources":{"logicalResourceIds":[],"names":[]}}`,
		"excluded ids object":      `{"excludedResources":{"logicalResourceIds":{}}}`,
		"excluded id string":       `{"excludedResources":{"logicalResourceIds":["a"]}}`,
		"excluded without id":      `{"excludedResources":{"logicalResourceIds":[{"logicalStackName":"s"}]}}`,
		"excluded two sources":     `{"excludedResources":{"logicalResourceIds":[{"identifier":"a","logicalStackName":"s","terraformSourceName":"t"}]}}`,
		"version string":           `{"version":"2.0"}`,
		"version null":             `{"version":null}`,
		"one byte over the quota":  padded(51201),
		"root additionalInfo list": `{"additionalInfo":["a"]}`,
	}
	for name, body := range refused {
		r := h.rh("PutDraftAppVersionTemplate", map[string]any{"appArn": app, "appTemplateBody": body})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if after := h.rhDump(); after != before {
		t.Fatalf("refused templates changed the stored versions:\n%s\n%s", before, after)
	}
	// The neighbours of each limit and rule are accepted.
	accepted := map[string]string{
		"empty object":   `{}`,
		"exactly quota":  padded(51200),
		"400 resources":  `{"resources":[` + repeat(400, short) + `]}`,
		"200 components": `{"appComponents":[` + repeat(200, shortComponent) + `]}`,
		"five components per resource, named twice in one": `{"resources":[` + resource("shared") + `],"appComponents":[` +
			repeat(5, func(i int) string { return component(fmt.Sprintf("c%d", i), `"shared","shared"`) }) + `]}`,
		"resource with two sources":      `{"resources":[{"logicalResourceId":{"identifier":"a","logicalStackName":"s","terraformSourceName":"t"},"type":"T","name":"n"}]}`,
		"excluded with one source":       `{"excludedResources":{"logicalResourceIds":[{"identifier":"a","logicalStackName":"s","resourceGroupName":"","eksSourceName":null}]}}`,
		"info as string and string list": `{"additionalInfo":{"failover-regions":"x","other":["a","b"]},"appComponents":[{"name":"c","type":"T","additionalInfo":{"k":[]}}]}`,
		"whole number version":           `{"version":2}`,
	}
	for name, body := range accepted {
		r := h.rh("PutDraftAppVersionTemplate", map[string]any{"appArn": app, "appTemplateBody": body})
		if r.status != 200 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
		if got := h.rhTemplate(app, "draft"); got != body {
			t.Errorf("%s was not stored as sent", name)
		}
	}
}

func TestResilienceHubVersionsAuthorizeTheApplicationFirst(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
	before := h.rhDump()
	missing := strings.Replace(app, "app/", "app/0", 1)
	calls := map[string]map[string]any{
		"PutDraftAppVersionTemplate": {"appTemplateBody": `{}`},
		"DescribeAppVersionTemplate": {"appVersion": "draft"},
		"PublishAppVersion":          {},
		"ListAppVersions":            {},
	}
	for operation, input := range calls {
		for _, decision := range []string{"denied", "explicit-deny"} {
			for _, target := range []string{app, missing} {
				var seen []string
				h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
					seen = append(seen, action+" "+resource)
					return decision, nil
				}
				input["appArn"] = target
				expect(t, h.rh(operation, input), 403, "AccessDeniedException")
				// Exactly the action of the service authorization reference,
				// on the application, whether or not the application exists.
				if len(seen) != 1 || seen[0] != "resiliencehub:"+operation+" "+target {
					t.Fatalf("%s %s evaluated %v", operation, decision, seen)
				}
			}
		}
		// A policy that names another action or another application does not
		// stop the call; one that names this one does.
		h.engine.cfg.Authorize = h.policy.authorize
		h.policy.deny = map[string]bool{"resiliencehub:" + operation + " " + missing: true, "resiliencehub:DeleteApp": true}
		input["appArn"] = missing
		expect(t, h.rh(operation, input), 403, "AccessDeniedException")
		h.policy.deny = map[string]bool{"resiliencehub:" + operation + " " + missing: true}
		if after := h.rhDump(); after != before {
			t.Fatalf("a denied %s changed the stored versions", operation)
		}
		h.policy.deny = map[string]bool{}
		expect(t, h.rh(operation, input), 404, "ResourceNotFoundException")
	}
	h.policy.deny = map[string]bool{"resiliencehub:DeleteApp": true, "resiliencehub:PublishAppVersion " + missing: true}
	for operation, input := range calls {
		input["appArn"] = app
		expect(t, h.rh(operation, input), 200, "")
	}
}

func TestResilienceHubWriteRefusesAnApplicationReplacedAfterAuthorization(t *testing.T) {
	for _, operation := range []string{"PutDraftAppVersionTemplate", "PublishAppVersion"} {
		for _, swap := range []string{"deleted", "replaced"} {
			t.Run(operation+" "+swap, func(t *testing.T) {
				h := rhHarness(t)
				app := h.rhApp("us-east-1", "shop")
				h.rhPut(app, rhSample)
				h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) {
					// The application the caller was authorized for goes away
					// between the authorization and the write transaction.
					statements := []string{"CREATE TEMP TABLE moved AS SELECT * FROM aws_catalog_resources WHERE arn='" + app + "'",
						"DELETE FROM aws_catalog_resources WHERE arn='" + app + "'"}
					if swap == "replaced" {
						statements = append(statements, "UPDATE moved SET seq=seq+1000", "INSERT INTO aws_catalog_resources SELECT * FROM moved")
					}
					for _, statement := range statements {
						if _, err := h.db.Exec(statement); err != nil {
							t.Error(err)
						}
					}
					return "allowed", nil
				}
				input := map[string]any{"appArn": app}
				if operation == "PutDraftAppVersionTemplate" {
					input["appTemplateBody"] = `{"version":9}`
				}
				expect(t, h.rh(operation, input), 404, "ResourceNotFoundException")
				// Nothing was written for the application that took its place.
				var versions, drafts int
				if err := h.db.QueryRow("SELECT count(*), COALESCE(sum(template LIKE '%9%'), 0) FROM aws_resiliencehub_versions WHERE identifier>0 OR template LIKE '%\"version\":9%'").Scan(&versions, &drafts); err != nil || versions != 0 {
					t.Fatalf("a write reached a replaced application: %d rows (%v)", versions, err)
				}
			})
		}
	}
}

func TestResilienceHubVersionPagesFiltersAndLimit(t *testing.T) {
	h := rhHarness(t)
	app, other := h.rhApp("us-east-1", "shop"), h.rhApp("us-east-1", "other")
	h.rhPut(app, `{}`)
	h.rhPut(other, `{}`)
	var times []time.Time
	for i := 1; i <= 5; i++ {
		h.now = h.now.Add(time.Duration(i) * 1001 * time.Millisecond)
		times = append(times, h.now)
		expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app, "versionName": fmt.Sprintf("v%d", i)}), 200, "")
		expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": other}), 200, "")
	}
	identifiers := func(r reply) string {
		t.Helper()
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["appVersions"].([]any) {
			version := item.(map[string]any)
			out = append(out, fmt.Sprint(version["identifier"])+"="+str(version["appVersion"]))
		}
		return strings.Join(out, " ")
	}
	page := h.rh("ListAppVersions", map[string]any{"appArn": app, "maxResults": 2})
	if identifiers(page) != "1=1 2=2" || str(page.body["nextToken"]) == "" {
		t.Fatalf("first page %s", page.raw)
	}
	token := str(page.body["nextToken"])
	second := h.rh("ListAppVersions", map[string]any{"appArn": app, "maxResults": 2, "nextToken": token})
	if identifiers(second) != "3=3 4=4" || str(second.body["nextToken"]) == "" || second.body["nextToken"] == token {
		t.Fatalf("second page %s", second.raw)
	}
	last := h.rh("ListAppVersions", map[string]any{"appArn": app, "maxResults": 2, "nextToken": second.body["nextToken"]})
	if identifiers(last) != "5=release" || last.body["nextToken"] != nil {
		t.Fatalf("last page %s", last.raw)
	}
	exact := h.rh("ListAppVersions", map[string]any{"appArn": app, "maxResults": 5})
	if identifiers(exact) != "1=1 2=2 3=3 4=4 5=release" || exact.body["nextToken"] != nil {
		t.Fatalf("a full last page carries no token: %s", exact.raw)
	}
	// A token is bound to the operation's application, Region and filters.
	for name, input := range map[string]map[string]any{
		"another application": {"appArn": other, "nextToken": token},
		"another filter":      {"appArn": app, "nextToken": token, "startTime": rhEpoch(times[0])},
		"not a token":         {"appArn": app, "nextToken": "bogus"},
		"maxResults 0":        {"appArn": app, "maxResults": 0},
		"maxResults 101":      {"appArn": app, "maxResults": 101},
	} {
		if r := h.rh("ListAppVersions", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}

	// Both bounds are inclusive, and a creationTime that was returned selects
	// its own version as either bound.
	stamp := func(i int) json.Number { return json.Number(rhEpoch(times[i])) }
	for name, c := range map[string]struct {
		input map[string]any
		want  string
	}{
		"from the third":         {map[string]any{"startTime": stamp(2)}, "3=3 4=4 5=release"},
		"up to the third":        {map[string]any{"endTime": stamp(2)}, "1=1 2=2 3=3"},
		"only the third":         {map[string]any{"startTime": stamp(2), "endTime": stamp(2)}, "3=3"},
		"a millisecond later":    {map[string]any{"startTime": rhEpoch(times[2].Add(time.Millisecond))}, "4=4 5=release"},
		"a millisecond earlier":  {map[string]any{"endTime": rhEpoch(times[2].Add(-time.Millisecond))}, "1=1 2=2"},
		"finer than stored":      {map[string]any{"startTime": times[2].Add(400 * time.Microsecond).Format(time.RFC3339Nano), "endTime": times[2].Add(400 * time.Microsecond).Format(time.RFC3339Nano)}, "3=3"},
		"an empty range":         {map[string]any{"startTime": stamp(3), "endTime": stamp(1)}, ""},
		"paged inside the range": {map[string]any{"startTime": stamp(1), "maxResults": 3}, "2=2 3=3 4=4"},
	} {
		c.input["appArn"] = app
		if got := identifiers(h.rh("ListAppVersions", c.input)); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	filtered := h.rh("ListAppVersions", map[string]any{"appArn": app, "startTime": stamp(1), "maxResults": 3})
	rest := h.rh("ListAppVersions", map[string]any{"appArn": app, "startTime": stamp(1), "maxResults": 3, "nextToken": filtered.body["nextToken"]})
	if identifiers(rest) != "5=release" || rest.body["nextToken"] != nil {
		t.Fatalf("second filtered page %s", rest.raw)
	}

	// The simulator keeps 100 published versions per application; the default
	// page holds all of them, so a list never stops short without a token.
	for i := 6; i <= rhPublishedVersions; i++ {
		expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
	}
	before := h.rhDump()
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 400, "ValidationException")
	if h.rhDump() != before {
		t.Fatal("a refused publish stored a version")
	}
	all := h.rh("ListAppVersions", map[string]any{"appArn": app})
	expect(t, all, 200, "")
	if got := all.body["appVersions"].([]any); len(got) != rhPublishedVersions || all.body["nextToken"] != nil {
		t.Fatalf("default page holds %d versions", len(got))
	}
	// The draft of a full application can still change, and the other
	// application is not affected by this one's count.
	h.rhPut(app, `{"version":3}`)
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": other}), 200, "")
}

func TestResilienceHubVersionsSurviveRestartStayInTheirRegionAndGoWithTheApplication(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app, "versionName": "v1"}), 200, "")
	published := h.now
	tokyo := h.rhApp("ap-northeast-1", "shop")
	before := h.rhDump()

	h.now = h.now.Add(400 * 24 * time.Hour)
	restarted, err := New(h.db, h.engine.cfg, []*Service{resilienceHub})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if h.rhDump() != before || h.rhTemplate(app, "draft") != rhSample || h.rhTemplate(app, "release") != rhSample {
		t.Fatal("versions must survive a restart unchanged")
	}
	listed := h.rh("ListAppVersions", map[string]any{"appArn": app})
	if want := fmt.Sprintf(`{"appVersions":[{"appVersion":"release","creationTime":%s,"identifier":1,"versionName":"v1"}]}`, rhEpoch(published)); strings.TrimSpace(listed.raw) != want {
		t.Fatalf("after restart %s", listed.raw)
	}

	// The application of the same name in another Region has no versions, and
	// neither Region serves the other's application.
	if empty := h.rhIn("ap-northeast-1", "ListAppVersions", map[string]any{"appArn": tokyo}); empty.status != 200 || fmt.Sprint(empty.body["appVersions"]) != "[]" {
		t.Fatalf("Tokyo versions %s", empty.raw)
	}
	expect(t, h.rhIn("ap-northeast-1", "DescribeAppVersionTemplate", map[string]any{"appArn": tokyo, "appVersion": "release"}), 404, "ResourceNotFoundException")
	for operation, input := range map[string]map[string]any{
		"PutDraftAppVersionTemplate": {"appTemplateBody": `{}`},
		"DescribeAppVersionTemplate": {"appVersion": "draft"},
		"PublishAppVersion":          {},
		"ListAppVersions":            {},
	} {
		input["appArn"] = app
		expect(t, h.rhIn("ap-northeast-1", operation, input), 404, "ResourceNotFoundException")
		input["appArn"] = tokyo
		expect(t, h.rh(operation, input), 404, "ResourceNotFoundException")
	}
	if h.rhDump() != before {
		t.Fatal("a request signed for another Region changed the versions")
	}
	h.rhIn("ap-northeast-1", "PutDraftAppVersionTemplate", map[string]any{"appArn": tokyo, "appTemplateBody": `{"version":1}`})
	if h.rhTemplate(app, "draft") != rhSample {
		t.Fatal("a draft stored in Tokyo replaced the one in N. Virginia")
	}

	// Deleting an application removes its draft and its published versions
	// and nothing of another application.
	expect(t, h.rh("DeleteApp", map[string]any{"appArn": app}), 200, "")
	if dump := h.rhDump(); strings.Contains(dump, app) || !strings.Contains(dump, tokyo+"|0|") {
		t.Fatalf("after DeleteApp:\n%s", dump)
	}
	expect(t, h.rh("ListAppVersions", map[string]any{"appArn": app}), 404, "ResourceNotFoundException")
}

func TestResilienceHubLoadsRowsOfThePreviousRelease(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	targets := map[string]any{"rpoInSecs": 300, "rtoInSecs": 600}
	policy := h.rest("resiliencehub", "POST", "/create-resiliency-policy", map[string]any{"policyName": "gold", "tier": "Critical",
		"policy": map[string]any{"Software": targets, "Hardware": targets, "AZ": targets}})
	expect(t, policy, 200, "")
	policyArn := str(policy.body["policy"].(map[string]any)["policyArn"])
	// The previous release had no version table, allowed 100 policies and
	// applications per Region and did not require unique application names.
	// Copy the rows it wrote into such a store: a second application named
	// shop and ten more policies.
	twin := strings.Replace(app, app[len(app)-12:], "00000000aaaa", 1)
	statements := []string{"DROP TABLE aws_resiliencehub_versions",
		"INSERT INTO aws_catalog_resources SELECT service, region, kind, parent, '" + twin[strings.LastIndex(twin, "/")+1:] + "', name, '" + twin + "', replace(document, '" + app + "', '" + twin + "'), tags, seq+100, 1 FROM aws_catalog_resources WHERE arn='" + app + "'"}
	for i := 0; i < 10; i++ {
		copyArn := fmt.Sprintf("%s%012d", policyArn[:len(policyArn)-12], i)
		statements = append(statements, "INSERT INTO aws_catalog_resources SELECT service, region, kind, parent, '"+copyArn[strings.LastIndex(copyArn, "/")+1:]+"', name, '"+copyArn+"', replace(document, '"+policyArn+"', '"+copyArn+"'), tags, seq+200+"+fmt.Sprint(i)+", 1 FROM aws_catalog_resources WHERE arn='"+policyArn+"'")
	}
	inject(t, h.db, statements...)
	restarted, err := New(h.db, h.engine.cfg, []*Service{resilienceHub})
	if err != nil {
		t.Fatal("start-up on a store of the previous release:", err)
	}
	h.engine = restarted
	listed := h.rest("resiliencehub", "GET", "/list-apps", nil)
	expect(t, listed, 200, "")
	if got := listed.body["appSummaries"].([]any); len(got) != 2 {
		t.Fatalf("applications %v", got)
	}
	policies := h.rest("resiliencehub", "GET", "/list-resiliency-policies", nil)
	if got := policies.body["resiliencyPolicies"].([]any); len(got) != 11 {
		t.Fatalf("policies %d", len(got))
	}
	// Both old applications are served by ARN and take versions; the old rows
	// are not rewritten.
	for _, arn := range []string{app, twin} {
		described := h.rh("DescribeApp", map[string]any{"appArn": arn})
		expect(t, described, 200, "")
		if got := described.body["app"].(map[string]any); got["name"] != "shop" || got["appArn"] != arn {
			t.Fatalf("old application %v", got)
		}
		expect(t, h.rh("DescribeAppVersionTemplate", map[string]any{"appArn": arn, "appVersion": "draft"}), 404, "ResourceNotFoundException")
		h.rhPut(arn, `{"version":2.0}`)
		expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": arn}), 200, "")
	}
	// New rules apply to new requests only.
	expect(t, h.rh("CreateApp", map[string]any{"name": "shop"}), 409, "ConflictException")
	expect(t, h.rest("resiliencehub", "POST", "/create-resiliency-policy", map[string]any{"policyName": "twelfth", "tier": "Critical",
		"policy": map[string]any{"Software": targets, "Hardware": targets, "AZ": targets}}), 402, "ServiceQuotaExceededException")
	expect(t, h.rest("resiliencehub", "POST", "/delete-resiliency-policy", map[string]any{"policyArn": policyArn}), 200, "")
}

func TestResilienceHubDocumentedQuotasAndUniqueApplicationNames(t *testing.T) {
	h := rhHarness(t)
	targets := map[string]any{"rpoInSecs": 300, "rtoInSecs": 600}
	create := func(name string) reply {
		return h.rest("resiliencehub", "POST", "/create-resiliency-policy", map[string]any{"policyName": name, "tier": "Critical",
			"policy": map[string]any{"Software": targets, "Hardware": targets, "AZ": targets}})
	}
	for i := 0; i < 10; i++ {
		expect(t, create(fmt.Sprintf("policy-%d", i)), 200, "")
	}
	expect(t, create("policy-10"), 402, "ServiceQuotaExceededException")
	for i := 0; i < 50; i++ {
		h.rhApp("us-east-1", fmt.Sprintf("app-%d", i))
	}
	expect(t, h.rh("CreateApp", map[string]any{"name": "app-50"}), 402, "ServiceQuotaExceededException")
	// The quotas are per Region, and a name is unique within its Region.
	h.rhApp("ap-northeast-1", "app-0")
	expect(t, h.rhIn("ap-northeast-1", "CreateApp", map[string]any{"name": "app-0"}), 409, "ConflictException")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 61 {
		t.Fatalf("stored rows %d %v", rows, err)
	}
}

func TestResilienceHubTemplateBudgetIsCheckedInTheWrite(t *testing.T) {
	h := rhHarness(t)
	app, filler := h.rhApp("us-east-1", "shop"), h.rhApp("us-east-1", "filler")
	h.rhPut(app, rhSample)
	// One byte below the budget once the next draft is stored.
	next := `{"version":3}`
	inject(t, h.db, fmt.Sprintf("INSERT INTO aws_resiliencehub_versions VALUES('%s', 1, NULL, 0, printf('%%.*c', %d, 'x'))", filler, rhTemplateBudget-len(next)))
	h.rhPut(app, next)
	h.rhPut(app, `{"version":4}`)
	before := h.rhTemplate(app, "draft")
	for operation, input := range map[string]map[string]any{
		"PutDraftAppVersionTemplate": {"appArn": app, "appTemplateBody": `{"version":44}`},
		"PublishAppVersion":          {"appArn": app},
	} {
		expect(t, h.rh(operation, input), 400, "ValidationException")
	}
	var versions int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_resiliencehub_versions WHERE app=?", app).Scan(&versions); err != nil || versions != 1 {
		t.Fatalf("versions of the application after refusals: %d %v", versions, err)
	}
	if h.rhTemplate(app, "draft") != before {
		t.Fatal("a draft over the budget replaced the stored one")
	}
}

func TestResilienceHubConcurrentPublishesNumberVersionsOnce(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	const callers = 24
	statuses := make([]reply, callers)
	var wait sync.WaitGroup
	for i := range statuses {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if i%3 == 0 {
				statuses[i] = h.rh("PutDraftAppVersionTemplate", map[string]any{"appArn": app, "appTemplateBody": rhSample})
				return
			}
			statuses[i] = h.rh("PublishAppVersion", map[string]any{"appArn": app})
		}()
	}
	wait.Wait()
	seen := map[string]bool{}
	for i, r := range statuses {
		if r.status != 200 {
			t.Fatalf("caller %d: %d %s", i, r.status, r.raw)
		}
		if i%3 != 0 {
			seen[fmt.Sprint(r.body["identifier"])] = true
		}
	}
	if len(seen) != callers-callers/3 {
		t.Fatalf("published identifiers %v", seen)
	}
	for n := 1; n <= callers-callers/3; n++ {
		if !seen[fmt.Sprint(n)] {
			t.Fatalf("identifier %d is missing from %v", n, seen)
		}
	}
}

func TestResilienceHubVersionWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for operation, input := range map[string]map[string]any{
		"PutDraftAppVersionTemplate": {"appTemplateBody": `{"version":3}`},
		"PublishAppVersion":          {"versionName": "v2"},
	} {
		t.Run(operation, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := rhOn(t, db)
				app := h.rhApp("us-east-1", "shop")
				h.rhPut(app, rhSample)
				expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
				return func(context.Context) error {
					call := map[string]any{"appArn": app}
					for key, value := range input {
						call[key] = value
					}
					if r := h.rh(operation, call); r.status != 200 {
						return errors.New(r.raw)
					}
					return nil
				}
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

func TestResilienceHubVersionTableRefusesMalformedRows(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	before := h.rhDump()
	// A row whose time is not an integer would be skipped by the time filter
	// of ListAppVersions instead of being reported, so the table refuses it.
	for name, statement := range map[string]string{
		"text time":          "UPDATE aws_resiliencehub_versions SET created_ms='not a time'",
		"blob template":      "UPDATE aws_resiliencehub_versions SET template=zeroblob(4)",
		"negative":           "UPDATE aws_resiliencehub_versions SET identifier=-1",
		"text identifier":    "UPDATE aws_resiliencehub_versions SET identifier='one'",
		"no application row": "INSERT INTO aws_resiliencehub_versions VALUES('" + app + "x', 1, NULL, 0, '{}')",
	} {
		if _, err := h.db.Exec(statement); err == nil {
			t.Errorf("%s was stored", name)
		}
	}
	if h.rhDump() != before {
		t.Fatal("a refused row changed the table")
	}
}

func TestResilienceHubStartupStoresNoRows(t *testing.T) {
	h := rhHarness(t)
	var resources, versions int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources), (SELECT count(*) FROM aws_resiliencehub_versions)").Scan(&resources, &versions); err != nil || resources+versions != 0 {
		t.Fatal(resources, versions, err)
	}
}

func TestResilienceHubUnboundOperationsAnswer501(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	h.rhPut(app, rhSample)
	expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
	bound := map[string]bool{}
	for _, op := range resilienceHub.Ops {
		bound[op.Name] = true
	}
	model := h.binding("resiliencehub").model
	if len(model.Routes) != 63 {
		t.Fatalf("the pinned model has 63 operations, the embedded routes name %d", len(model.Routes))
	}
	unbound := 0
	for name, route := range model.Routes {
		if bound[name] {
			continue
		}
		unbound++
		path := strings.ReplaceAll(route.HTTP.RequestURI, "{resourceArn}", url.PathEscape(app))
		var body any
		if route.HTTP.Method == "POST" {
			body = map[string]any{"appArn": app, "appVersion": "release", "assessmentName": "first"}
		}
		if r := h.rest("resiliencehub", route.HTTP.Method, path, body); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if unbound != 63-len(resilienceHub.Ops) || len(resilienceHub.Ops) != 22 {
		t.Fatalf("%d unbound and %d bound operations", unbound, len(resilienceHub.Ops))
	}
	var assessments int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind NOT IN ('app', 'resiliencyPolicy')").Scan(&assessments); err != nil || assessments != 0 {
		t.Fatalf("an unbound operation stored %d rows (%v)", assessments, err)
	}
}

func TestResilienceHubARNMembersAreValidatedBeforeAuthorizationAndLookup(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "same")
	h.rhPut(app, rhSample)
	targets := map[string]any{"rpoInSecs": 300, "rtoInSecs": 600}
	objectives := map[string]any{"Software": targets, "Hardware": targets, "AZ": targets}
	created := h.rest("resiliencehub", "POST", "/create-resiliency-policy", map[string]any{"policyName": "gold", "tier": "Critical", "policy": objectives})
	expect(t, created, 200, "")
	policy := str(created.body["policy"].(map[string]any)["policyArn"])
	var rows int
	count := func() int {
		t.Helper()
		if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources) * 1000 + (SELECT count(*) FROM aws_resiliencehub_versions)").Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before, dump := count(), h.rhDump()
	h.policy.calls = nil
	post := func(path string, input map[string]any) reply { return h.rest("resiliencehub", "POST", path, input) }
	// The resource part of an ARN holds at most 1,024 characters: "app/" and 1,020 more.
	tail := strings.Repeat("a", 1020)
	// A stored name, free text, a truncated ARN and an ARN one character over
	// the model's bound are not ARNs: ValidationException before anything is
	// authorized or looked up.
	for _, text := range []string{"same", "gold", "not an arn", "arn:aws:resiliencehub:us-east-1:000000000000", "arn:aws:resiliencehub:us-east-1:00000000000:app/x",
		"arn:aws:resiliencehub:us-east-1:000000000000:app/" + tail + "a", "arn:aws:resiliencehub:mars:000000000000:app/x", app + " "} {
		for name, r := range map[string]reply{
			"PutDraftAppVersionTemplate": post("/put-draft-app-version-template", map[string]any{"appArn": text, "appTemplateBody": `{"version":7}`}),
			"DescribeAppVersionTemplate": post("/describe-app-version-template", map[string]any{"appArn": text, "appVersion": "draft"}),
			"PublishAppVersion":          post("/publish-app-version", map[string]any{"appArn": text}),
			"ListAppVersions":            post("/list-app-versions", map[string]any{"appArn": text}),
			"DescribeApp":                post("/describe-app", map[string]any{"appArn": text}),
			"UpdateApp":                  post("/update-app", map[string]any{"appArn": text, "description": "d"}),
			"UpdateApp policyArn":        post("/update-app", map[string]any{"appArn": app, "policyArn": text}),
			"UpdateApp snsTopicArn":      post("/update-app", map[string]any{"appArn": app, "eventSubscriptions": []any{map[string]any{"name": "n", "eventType": "DriftDetected", "snsTopicArn": text}}}),
			"DeleteApp":                  post("/delete-app", map[string]any{"appArn": text}),
			"CreateApp policyArn":        post("/create-app", map[string]any{"name": "other", "policyArn": text}),
			"CreateApp awsApplication":   post("/create-app", map[string]any{"name": "other", "awsApplicationArn": text}),
			"ListApps appArn":            h.rest("resiliencehub", "GET", "/list-apps?appArn="+url.QueryEscape(text), nil),
			"DescribeResiliencyPolicy":   post("/describe-resiliency-policy", map[string]any{"policyArn": text}),
			"UpdateResiliencyPolicy":     post("/update-resiliency-policy", map[string]any{"policyArn": text, "policyDescription": "d"}),
			"DeleteResiliencyPolicy":     post("/delete-resiliency-policy", map[string]any{"policyArn": text}),
			"TagResource":                post("/tags/"+url.PathEscape(text), map[string]any{"tags": map[string]any{"k": "v"}}),
			"UntagResource":              h.rest("resiliencehub", "DELETE", "/tags/"+url.PathEscape(text)+"?tagKeys=k", nil),
			"ListTagsForResource":        h.rest("resiliencehub", "GET", "/tags/"+url.PathEscape(text), nil),
		} {
			if r.status != 400 || r.code() != "ValidationException" {
				t.Errorf("%s with %q: %d %s", name, text, r.status, r.raw)
			}
		}
	}
	if len(h.policy.calls) != 0 {
		t.Fatalf("a malformed ARN was authorized: %v", h.policy.calls)
	}
	if count() != before || h.rhDump() != dump {
		t.Fatal("a request with a malformed ARN changed stored state")
	}
	// Well-formed ARNs that name nothing here are ResourceNotFoundException:
	// another service, Region or account, and the longest ARN the model allows.
	for _, arn := range []string{strings.Replace(app, ":resiliencehub:", ":s3:", 1), strings.Replace(app, "us-east-1", "eu-west-1", 1),
		strings.Replace(app, "000000000000", "111111111111", 1), "arn:aws:resiliencehub:us-east-1:000000000000:app/" + tail} {
		for name, r := range map[string]reply{
			"PutDraftAppVersionTemplate": post("/put-draft-app-version-template", map[string]any{"appArn": arn, "appTemplateBody": `{"version":7}`}),
			"DescribeAppVersionTemplate": post("/describe-app-version-template", map[string]any{"appArn": arn, "appVersion": "draft"}),
			"PublishAppVersion":          post("/publish-app-version", map[string]any{"appArn": arn}),
			"ListAppVersions":            post("/list-app-versions", map[string]any{"appArn": arn}),
			"DescribeApp":                post("/describe-app", map[string]any{"appArn": arn}),
		} {
			if r.status != 404 || r.code() != "ResourceNotFoundException" {
				t.Errorf("%s with %q: %d %s", name, arn, r.status, r.raw)
			}
		}
	}
	if count() != before || h.rhDump() != dump {
		t.Fatal("a request for an unknown ARN changed stored state")
	}
	// The real ARNs still work, and a well-formed SNS topic ARN is stored.
	expect(t, post("/describe-resiliency-policy", map[string]any{"policyArn": policy}), 200, "")
	expect(t, post("/update-app", map[string]any{"appArn": app, "policyArn": policy,
		"eventSubscriptions": []any{map[string]any{"name": "n", "eventType": "DriftDetected", "snsTopicArn": "arn:aws:sns:us-east-1:000000000000:drift"}}}), 200, "")
}

func TestResilienceHubCreateWithTagsAlsoNeedsTagResource(t *testing.T) {
	targets := map[string]any{"rpoInSecs": 300, "rtoInSecs": 600}
	creates := map[string]struct {
		path  string
		input map[string]any
		arn   string
	}{
		"CreateApp":              {"/create-app", map[string]any{"name": "shop"}, "arn:aws:resiliencehub:us-east-1:000000000000:app/"},
		"CreateResiliencyPolicy": {"/create-resiliency-policy", map[string]any{"policyName": "gold", "tier": "Critical", "policy": map[string]any{"Software": targets, "Hardware": targets, "AZ": targets}}, "arn:aws:resiliencehub:us-east-1:000000000000:resiliency-policy/"},
	}
	for operation, c := range creates {
		t.Run(operation, func(t *testing.T) {
			h := rhHarness(t)
			var seen []string
			decision := "allowed"
			h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
				seen = append(seen, action+" "+resource)
				if action == "resiliencehub:TagResource" {
					return decision, nil
				}
				return "allowed", nil
			}
			rows := func() (n int) {
				t.Helper()
				if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			tagged := map[string]any{"tags": map[string]any{"team": "a"}}
			for key, value := range c.input {
				tagged[key] = value
			}
			for _, decision = range []string{"denied", "explicit-deny"} {
				seen = nil
				expect(t, h.rest("resiliencehub", "POST", c.path, tagged), 403, "AccessDeniedException")
				// Exactly the two actions the reference lists, both on the new ARN.
				if len(seen) != 2 || !strings.HasPrefix(seen[0], "resiliencehub:"+operation+" "+c.arn) || !strings.HasPrefix(seen[1], "resiliencehub:TagResource "+c.arn) ||
					strings.TrimPrefix(seen[0], "resiliencehub:"+operation+" ") != strings.TrimPrefix(seen[1], "resiliencehub:TagResource ") {
					t.Fatalf("%s evaluated %v", decision, seen)
				}
				if rows() != 0 {
					t.Fatal("a create refused for its tags stored a row")
				}
			}
			// Without tags the dependent action is not evaluated at all.
			seen = nil
			expect(t, h.rest("resiliencehub", "POST", c.path, c.input), 200, "")
			if len(seen) != 1 || !strings.HasPrefix(seen[0], "resiliencehub:"+operation+" ") {
				t.Fatalf("untagged create evaluated %v", seen)
			}
			decision = "allowed"
			tagged["name"], tagged["policyName"] = "second", "second"
			if operation == "CreateApp" {
				delete(tagged, "policyName")
			} else {
				delete(tagged, "name")
			}
			expect(t, h.rest("resiliencehub", "POST", c.path, tagged), 200, "")
			if rows() != 2 {
				t.Fatalf("stored rows %d", rows())
			}
		})
	}
}

func TestResilienceHubInvokerRoleNeedsPassRole(t *testing.T) {
	h := rhHarness(t)
	app := h.rhApp("us-east-1", "shop")
	const role = "arn:aws:iam::000000000000:role/team/role-x"
	var seen []string
	decision := "denied"
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		seen = append(seen, action+" "+resource)
		if action == "iam:PassRole" {
			return decision, nil
		}
		return "allowed", nil
	}
	stored := func() string {
		t.Helper()
		var out string
		if err := h.db.QueryRow("SELECT group_concat(name || document || generation, ';') FROM aws_catalog_resources").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := stored()
	roleBased := map[string]any{"type": "RoleBased", "invokerRoleName": "team/role-x"}
	for _, decision = range []string{"denied", "explicit-deny"} {
		for name, call := range map[string]map[string]any{
			"/create-app": {"name": "with-role", "permissionModel": roleBased},
			"/update-app": {"appArn": app, "permissionModel": roleBased},
			// An unknown application is not revealed to a caller who may not pass the role.
			"/update-app unknown": {"appArn": strings.Replace(app, "app/", "app/0", 1), "permissionModel": roleBased},
		} {
			seen = nil
			expect(t, h.rest("resiliencehub", "POST", strings.Fields(name)[0], call), 403, "AccessDeniedException")
			if len(seen) != 1 || seen[0] != "iam:PassRole "+role {
				t.Fatalf("%s %s evaluated %v", name, decision, seen)
			}
		}
	}
	if stored() != before {
		t.Fatal("a request refused for iam:PassRole changed stored state")
	}
	// No role is handed over without invokerRoleName, so nothing is checked.
	seen = nil
	expect(t, h.rest("resiliencehub", "POST", "/create-app", map[string]any{"name": "legacy", "permissionModel": map[string]any{"type": "LegacyIAMUser"}}), 200, "")
	expect(t, h.rest("resiliencehub", "POST", "/update-app", map[string]any{"appArn": app, "description": "d"}), 200, "")
	for _, call := range seen {
		if strings.HasPrefix(call, "iam:") {
			t.Fatalf("PassRole evaluated without a role: %v", seen)
		}
	}
	decision = "allowed"
	seen = nil
	updated := h.rest("resiliencehub", "POST", "/update-app", map[string]any{"appArn": app, "permissionModel": roleBased})
	expect(t, updated, 200, "")
	if len(seen) != 2 || seen[0] != "iam:PassRole "+role || seen[1] != "resiliencehub:UpdateApp "+app {
		t.Fatalf("allowed update evaluated %v", seen)
	}
	if got := updated.body["app"].(map[string]any)["permissionModel"].(map[string]any); got["invokerRoleName"] != "team/role-x" {
		t.Fatalf("permission model %v", got)
	}
	seen = nil
	expect(t, h.rest("resiliencehub", "POST", "/create-app", map[string]any{"name": "with-role", "permissionModel": roleBased, "tags": map[string]any{"k": "v"}}), 200, "")
	if len(seen) != 3 || seen[0] != "iam:PassRole "+role || !strings.HasPrefix(seen[1], "resiliencehub:CreateApp ") || !strings.HasPrefix(seen[2], "resiliencehub:TagResource ") {
		t.Fatalf("allowed create evaluated %v", seen)
	}
}

func TestResilienceHubAppReportsTheDefaultAssessmentSchedule(t *testing.T) {
	h := rhHarness(t)
	created := h.rh("CreateApp", map[string]any{"name": "shop"})
	expect(t, created, 200, "")
	app := created.body["app"].(map[string]any)
	if app["assessmentSchedule"] != "Disabled" {
		t.Fatalf("created app %v", app)
	}
	// The default is not stored: a row of the previous release, which has no
	// such member either, reads the same way and is not rewritten.
	var document string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources").Scan(&document); err != nil || strings.Contains(document, "assessmentSchedule") {
		t.Fatalf("stored document %s (%v)", document, err)
	}
	described := h.rh("DescribeApp", map[string]any{"appArn": app["appArn"]})
	listed := h.rest("resiliencehub", "GET", "/list-apps", nil)
	if described.body["app"].(map[string]any)["assessmentSchedule"] != "Disabled" || listed.body["appSummaries"].([]any)[0].(map[string]any)["assessmentSchedule"] != "Disabled" {
		t.Fatalf("read back %s %s", described.raw, listed.raw)
	}
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources").Scan(&document); err != nil || strings.Contains(document, "assessmentSchedule") {
		t.Fatalf("a read stored the default: %s (%v)", document, err)
	}
}

func TestResilienceHubListsRefuseTokensTheyDidNotIssue(t *testing.T) {
	h := rhHarness(t)
	h.rhApp("us-east-1", "shop")
	// The model's NextToken pattern cannot be compiled, so the handlers are
	// the only check: free text and an over-long token are both refused.
	for _, token := range []string{"bogus", strings.Repeat("a", 2001)} {
		for _, path := range []string{"/list-apps", "/list-resiliency-policies"} {
			expect(t, h.rest("resiliencehub", "GET", path+"?nextToken="+token, nil), 400, "ValidationException")
		}
	}
}

func TestResilienceHubConsoleStillDescribesApplicationCreateAndUpdate(t *testing.T) {
	// CreateApp and UpdateApp run through a handler for iam:PassRole; the
	// console forms are built from the descriptors and must keep both.
	h := rhHarness(t)
	services := h.engine.Describe()
	if len(services) != 1 || len(services[0].Resources) != 3 {
		t.Fatalf("described %d services", len(services))
	}
	for _, resource := range services[0].Resources {
		if resource.Kind == "assessment" {
			continue // an assessment is started, not created or changed
		}
		for _, kind := range []string{"create", "read", "list", "update", "delete"} {
			if _, described := resource.Ops[kind]; !described {
				t.Errorf("%s has no %s operation in the descriptors", resource.Kind, kind)
			}
		}
	}
}
