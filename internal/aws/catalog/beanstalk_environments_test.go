package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) beanstalkIn(region, action string, pairs ...string) queryReply {
	h.t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2010-12-01"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		form.Add(pairs[i], pairs[i+1])
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	sign(req, "elasticbeanstalk", region)
	return h.send(req)
}

// beanstalkFixture creates the application and two versions the environment
// tests deploy.
func beanstalkFixture(h *harness) {
	h.t.Helper()
	h.beanstalk("CreateApplication", "ApplicationName", "shop").result(h.t, "CreateApplication")
	h.beanstalk("CreateApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v1").result(h.t, "CreateApplicationVersion")
	h.beanstalk("CreateApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v2").result(h.t, "CreateApplicationVersion")
}

func envPairs(name string, extra ...string) []string {
	return append([]string{"ApplicationName", "shop", "EnvironmentName", name, "SolutionStackName", "64bit Amazon Linux 2023 v6.1.0 running Python 3.12"}, extra...)
}

func (h *harness) environments(pairs ...string) []*xnode {
	h.t.Helper()
	return h.beanstalk("DescribeEnvironments", pairs...).result(h.t, "DescribeEnvironments").get("Environments").all("member")
}

func (h *harness) rows(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestBeanstalkEnvironmentLifecycleOverTheWire(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	created := h.beanstalk("CreateEnvironment", envPairs("shop-prod", "VersionLabel", "v1", "Description", "production",
		"Tags.member.1.Key", "team", "Tags.member.1.Value", "web")...)
	env := created.result(t, "CreateEnvironment")
	arn := "arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/shop/shop-prod"
	id := env.get("EnvironmentId").text
	if !strings.HasPrefix(id, "e-") || len(id) != 12 || env.get("EnvironmentName").text != "shop-prod" || env.get("ApplicationName").text != "shop" ||
		env.get("EnvironmentArn").text != arn || env.get("VersionLabel").text != "v1" || env.get("Description").text != "production" ||
		env.get("Status").text != "Launching" || env.get("Health").text != "Grey" || env.get("AbortableOperationInProgress").text != "false" ||
		env.get("Tier", "Name").text != "WebServer" || env.get("Tier", "Type").text != "Standard" ||
		env.get("SolutionStackName") == nil || env.get("DateCreated") == nil || env.get("DateUpdated") == nil || env.get("CNAME") != nil || env.get("EndpointURL") != nil {
		t.Fatalf("create %s", created.raw)
	}
	tags := h.beanstalk("ListTagsForResource", "ResourceArn", arn).result(t, "ListTagsForResource").get("ResourceTags").all("member")
	if len(tags) != 1 || tags[0].get("Key").text != "team" {
		t.Fatalf("tags %v", tags)
	}

	// The launch can never succeed: after the window the environment is
	// Ready, not responsive, and an ERROR event records the failure.
	if got := h.environments()[0].get("Status").text; got != "Launching" {
		t.Fatalf("status inside the window = %s", got)
	}
	h.now = h.now.Add(beanstalkWindow)
	ready := h.environments("EnvironmentNames.member.1", "shop-prod")[0]
	if ready.get("Status").text != "Ready" || ready.get("Health").text != "Red" || ready.get("HealthStatus") != nil || ready.get("VersionLabel").text != "v1" {
		t.Fatalf("after the launch window %v", ready)
	}
	events := h.beanstalk("DescribeEvents", "EnvironmentName", "shop-prod").result(t, "DescribeEvents").get("Events").all("member")
	if len(events) != 2 || events[0].get("Severity").text != "ERROR" || events[1].get("Severity").text != "INFO" ||
		!strings.Contains(events[0].get("Message").text, "Failed to launch environment") || events[0].get("EnvironmentName").text != "shop-prod" ||
		events[0].get("ApplicationName").text != "shop" || events[0].get("RequestId") != nil {
		t.Fatalf("events %v", events)
	}
	errors := h.beanstalk("DescribeEvents", "Severity", "ERROR").result(t, "DescribeEvents").get("Events").all("member")
	if len(errors) != 1 {
		t.Fatalf("severity filter %d", len(errors))
	}

	// A description change is immediate; a version deployment fails and the
	// environment keeps its previous version.
	h.now = h.now.Add(time.Minute)
	described := h.beanstalk("UpdateEnvironment", "EnvironmentId", id, "Description", "blue").result(t, "UpdateEnvironment")
	if described.get("Description").text != "blue" || described.get("Status").text != "Ready" || described.get("VersionLabel").text != "v1" {
		t.Fatalf("description update %v", described)
	}
	updating := h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "VersionLabel", "v2").result(t, "UpdateEnvironment")
	if updating.get("Status").text != "Updating" || updating.get("Health").text != "Grey" || updating.get("VersionLabel").text != "v1" {
		t.Fatalf("update %v", updating)
	}
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "Description", "again"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("TerminateEnvironment", "EnvironmentName", "shop-prod"), 400, "InvalidParameterValue")
	h.now = h.now.Add(beanstalkWindow)
	after := h.environments("EnvironmentIds.member.1", id)[0]
	if after.get("Status").text != "Ready" || after.get("Health").text != "Red" || after.get("VersionLabel").text != "v1" {
		t.Fatalf("after the update window %v", after)
	}
	failed := h.beanstalk("DescribeEvents", "VersionLabel", "v2", "Severity", "ERROR").result(t, "DescribeEvents").get("Events").all("member")
	if len(failed) != 1 || !strings.Contains(failed[0].get("Message").text, "Failed to deploy application version v2") {
		t.Fatalf("deployment failure events %v", failed)
	}

	// A second period works like the first.
	h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "VersionLabel", "v2").result(t, "UpdateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	if got := h.environments()[0].get("Status").text; got != "Ready" {
		t.Fatalf("second update window = %s", got)
	}

	// Termination: Terminating, then hidden unless deleted environments are asked for.
	ending := h.beanstalk("TerminateEnvironment", "EnvironmentId", id, "TerminateResources", "true", "ForceTerminate", "false").result(t, "TerminateEnvironment")
	if ending.get("Status").text != "Terminating" || ending.get("Health").text != "Grey" {
		t.Fatalf("terminate %v", ending)
	}
	h.now = h.now.Add(beanstalkWindow)
	if got := h.environments(); len(got) != 0 {
		t.Fatalf("terminated environment is listed: %v", got)
	}
	deleted := h.environments("IncludeDeleted", "true")
	if len(deleted) != 1 || deleted[0].get("Status").text != "Terminated" || deleted[0].get("Health").text != "Grey" {
		t.Fatalf("include deleted %v", deleted)
	}
	if got := h.environments("IncludeDeleted", "true", "IncludedDeletedBackTo", h.now.Add(time.Second).Format(time.RFC3339)); len(got) != 0 {
		t.Fatalf("IncludedDeletedBackTo after the termination still lists it: %v", got)
	}
	if got := h.environments("IncludeDeleted", "true", "IncludedDeletedBackTo", h.now.Add(-time.Hour).Format(time.RFC3339)); len(got) != 1 {
		t.Fatalf("IncludedDeletedBackTo before the termination: %v", got)
	}
	expectFault(t, h.beanstalk("TerminateEnvironment", "EnvironmentId", id), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentId", id, "Description", "x"), 400, "InvalidParameterValue")
	// The name stays reserved inside its application; another name works and
	// receives a new identifier.
	expectFault(t, h.beanstalk("CreateEnvironment", envPairs("shop-prod")...), 400, "InvalidParameterValue")
	again := h.beanstalk("CreateEnvironment", envPairs("shop-next")...).result(t, "CreateEnvironment")
	if again.get("EnvironmentId").text == id || again.get("VersionLabel") != nil {
		t.Fatalf("recreated %v", again)
	}
}

func TestBeanstalkEnvironmentRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	count := func() [3]int {
		return [3]int{h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment'"), h.rows("SELECT count(*) FROM aws_eb_events"),
			h.rows("SELECT sum(generation) FROM aws_catalog_resources")}
	}
	before := count()
	for name, pairs := range map[string][]string{
		"missing name":      {"ApplicationName", "shop", "SolutionStackName", "stack"},
		"short name":        {"ApplicationName", "shop", "EnvironmentName", "abc", "SolutionStackName", "stack"},
		"long name":         {"ApplicationName", "shop", "EnvironmentName", strings.Repeat("a", 41), "SolutionStackName", "stack"},
		"leading hyphen":    {"ApplicationName", "shop", "EnvironmentName", "-prod", "SolutionStackName", "stack"},
		"trailing hyphen":   {"ApplicationName", "shop", "EnvironmentName", "prod-", "SolutionStackName", "stack"},
		"underscore":        {"ApplicationName", "shop", "EnvironmentName", "shop_prod", "SolutionStackName", "stack"},
		"duplicate":         envPairs("shop-prod"),
		"no platform":       {"ApplicationName", "shop", "EnvironmentName", "shop-new"},
		"both platforms":    envPairs("shop-new", "PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/Python"),
		"bad platform":      {"ApplicationName", "shop", "EnvironmentName", "shop-new", "PlatformArn", "python"},
		"empty stack":       {"ApplicationName", "shop", "EnvironmentName", "shop-new", "SolutionStackName", ""},
		"unknown app":       {"ApplicationName", "none", "EnvironmentName", "shop-new", "SolutionStackName", "stack"},
		"unknown version":   envPairs("shop-new", "VersionLabel", "v9"),
		"template":          envPairs("shop-new", "TemplateName", "t"),
		"cname":             envPairs("shop-new", "CNAMEPrefix", "shop-new"),
		"group":             envPairs("shop-new", "GroupName", "g"),
		"options":           envPairs("shop-new", "OptionSettings.member.1.Namespace", "n", "OptionSettings.member.1.OptionName", "o", "OptionSettings.member.1.Value", "v"),
		"remove options":    envPairs("shop-new", "OptionsToRemove.member.1.Namespace", "n", "OptionsToRemove.member.1.OptionName", "o"),
		"operations role":   envPairs("shop-new", "OperationsRole", "arn:aws:iam::000000000000:role/ops"),
		"bad tier":          envPairs("shop-new", "Tier.Name", "Worker", "Tier.Type", "Standard"),
		"tier version":      envPairs("shop-new", "Tier.Name", "WebServer", "Tier.Type", "Standard", "Tier.Version", "1.0"),
		"description limit": envPairs("shop-new", "Description", strings.Repeat("d", 201)),
	} {
		reply := h.beanstalk("CreateEnvironment", pairs...)
		if reply.status != 400 || reply.code() != "InvalidParameterValue" && reply.code() != "MissingParameter" && reply.code() != "ValidationError" {
			t.Errorf("%s: %d %s %s", name, reply.status, reply.code(), reply.raw)
		}
	}
	if after := count(); after != before {
		t.Fatalf("a refused CreateEnvironment changed state: %v then %v", before, after)
	}
	h.now = h.now.Add(beanstalkWindow)
	for _, pairs := range [][]string{
		{"EnvironmentName", "shop-prod", "TemplateName", "t"}, {"EnvironmentName", "shop-prod", "SolutionStackName", "s"}, {"EnvironmentName", "shop-prod", "PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P"},
		{"EnvironmentName", "shop-prod", "OptionSettings.member.1.Namespace", "n", "OptionSettings.member.1.OptionName", "o", "OptionSettings.member.1.Value", "v"},
		{"EnvironmentName", "shop-prod", "VersionLabel", "v9"}, {"EnvironmentName", "missing", "Description", "x"},
		{"EnvironmentName", "shop-prod", "Tier.Name", "Worker", "Tier.Type", "SQS/HTTP"}, {"EnvironmentName", "shop-prod", "Description", strings.Repeat("d", 201)},
		{"ApplicationName", "other", "EnvironmentName", "shop-prod", "Description", "x"},
	} {
		if reply := h.beanstalk("UpdateEnvironment", pairs...); reply.status != 400 {
			t.Errorf("UpdateEnvironment %v: %d %s", pairs, reply.status, reply.raw)
		}
	}
	expectFault(t, h.beanstalk("TerminateEnvironment"), 400, "MissingRequiredParameter")
	expectFault(t, h.beanstalk("UpdateEnvironment", "Description", "x"), 400, "MissingRequiredParameter")
	// An empty identifier names nothing: it must not select the oldest environment.
	expectFault(t, h.beanstalk("TerminateEnvironment", "EnvironmentId", ""), 400, "MissingRequiredParameter")
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentId", "", "Description", "probe"), 400, "MissingRequiredParameter")
	// An empty EnvironmentName is not absent: it breaks the model's 4 to 40 character length rule.
	expectFault(t, h.beanstalk("TerminateEnvironment", "EnvironmentName", ""), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentName", "", "Description", "probe"), 400, "InvalidParameterValue")
	for _, pairs := range [][]string{{"EnvironmentName", "missing"}, {"EnvironmentId", "e-aaaaaaaaaa"}} {
		expectFault(t, h.beanstalk("TerminateEnvironment", pairs...), 400, "InvalidParameterValue")
	}
	if after := count(); after != before {
		t.Fatalf("a refused update or termination changed state: %v then %v", before, after)
	}
	// IncludedDeletedBackTo without IncludeDeleted is accepted and has no effect; an empty list filters nothing.
	if got := h.environments("IncludedDeletedBackTo", "2026-01-01T00:00:00Z"); len(got) != 1 {
		t.Errorf("IncludedDeletedBackTo alone: %d", len(got))
	}
	if got := h.beanstalk("DescribeEnvironments", "EnvironmentNames", "").result(t, "DescribeEnvironments").get("Environments").all("member"); len(got) != 1 {
		t.Errorf("an empty EnvironmentNames list selected %d environments", len(got))
	}
	for _, pairs := range [][]string{{"NextToken", "garbage"}, {"MaxRecords", "0"}} {
		if reply := h.beanstalk("DescribeEnvironments", pairs...); reply.status != 400 {
			t.Errorf("DescribeEnvironments %v: %d", pairs, reply.status)
		}
	}
	for _, pairs := range [][]string{{"TemplateName", "t"}, {"RequestId", "r"}, {"PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P"}, {"NextToken", "garbage"}, {"MaxRecords", "1001"}} {
		if reply := h.beanstalk("DescribeEvents", pairs...); reply.status != 400 {
			t.Errorf("DescribeEvents %v: %d", pairs, reply.status)
		}
	}
}

func TestBeanstalkEnvironmentLimitIsPerRegionAndCountsLiveEnvironments(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	for i := 0; i < beanstalkMaxEnvs; i++ {
		h.beanstalk("CreateEnvironment", envPairs(fmt.Sprintf("env-%03d", i))...).result(t, "CreateEnvironment")
	}
	expectFault(t, h.beanstalk("CreateEnvironment", envPairs("env-over")...), 400, "TooManyEnvironmentsException")
	// Another Region has its own quota and its own applications.
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	h.beanstalkIn("ap-northeast-1", "CreateEnvironment", envPairs("env-000")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("TerminateEnvironment", "EnvironmentName", "env-000").result(t, "TerminateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("CreateEnvironment", envPairs("env-over")...).result(t, "CreateEnvironment")
	expectFault(t, h.beanstalk("CreateEnvironment", envPairs("env-over2")...), 400, "TooManyEnvironmentsException")
}

func TestBeanstalkEnvironmentsAreIsolatedByRegion(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	other := h.beanstalkIn("ap-northeast-1", "CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	if !strings.Contains(other.get("EnvironmentArn").text, ":ap-northeast-1:") {
		t.Fatalf("regional ARN %v", other)
	}
	if got := h.beanstalkIn("ap-northeast-1", "DescribeEnvironments").result(t, "DescribeEnvironments").get("Environments").all("member"); len(got) != 1 {
		t.Fatalf("regional listing %d", len(got))
	}
	expectFault(t, h.beanstalkIn("ap-northeast-1", "TerminateEnvironment", "EnvironmentId", h.environments()[0].get("EnvironmentId").text), 400, "InvalidParameterValue")
	if got := h.beanstalkIn("ap-northeast-1", "DescribeEvents").result(t, "DescribeEvents").get("Events").all("member"); len(got) != 1 {
		t.Fatalf("regional events %d", len(got))
	}
	h.now = h.now.Add(2 * beanstalkWindow)
	if got := h.beanstalkIn("ap-northeast-1", "DescribeEvents").result(t, "DescribeEvents").get("Events").all("member"); len(got) != 2 {
		t.Fatalf("regional events after the window %d", len(got))
	}
}

func TestBeanstalkEnvironmentAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	snapshot := func() string {
		var sum string
		if err := h.db.QueryRow("SELECT group_concat(document || tags || generation) FROM aws_catalog_resources").Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(sum, h.rows("SELECT count(*) FROM aws_eb_events"))
	}
	before := snapshot()
	arn := "arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/shop/shop-prod"
	for _, tc := range []struct {
		action string
		pairs  []string
		deny   string
	}{
		{"CreateEnvironment", envPairs("shop-new"), "elasticbeanstalk:CreateEnvironment"},
		{"CreateEnvironment", envPairs("shop-new", "VersionLabel", "missing"), "elasticbeanstalk:CreateEnvironment"},
		{"CreateEnvironment", []string{"ApplicationName", "missing", "EnvironmentName", "shop-new", "SolutionStackName", "s"}, "elasticbeanstalk:CreateEnvironment"},
		{"DescribeEnvironments", nil, "elasticbeanstalk:DescribeEnvironments"},
		{"DescribeEvents", nil, "elasticbeanstalk:DescribeEvents"},
		{"UpdateEnvironment", []string{"EnvironmentName", "shop-prod", "Description", "x"}, "elasticbeanstalk:UpdateEnvironment"},
		{"UpdateEnvironment", []string{"EnvironmentName", "missing", "Description", "x"}, "elasticbeanstalk:UpdateEnvironment"},
		{"TerminateEnvironment", []string{"EnvironmentName", "shop-prod"}, "elasticbeanstalk:TerminateEnvironment"},
		{"TerminateEnvironment", []string{"EnvironmentName", "missing"}, "elasticbeanstalk:TerminateEnvironment"},
	} {
		h.policy.deny[tc.deny] = true
		reply := h.beanstalk(tc.action, tc.pairs...)
		delete(h.policy.deny, tc.deny)
		if reply.status != 403 || reply.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Errorf("%s %v: %d %s", tc.action, tc.pairs, reply.status, reply.raw)
		}
	}
	// A deny scoped to this environment's ARN alone also stops its update and termination.
	h.policy.deny["elasticbeanstalk:UpdateEnvironment "+arn] = true
	h.policy.deny["elasticbeanstalk:TerminateEnvironment "+arn] = true
	for _, action := range []string{"UpdateEnvironment", "TerminateEnvironment"} {
		pairs := []string{"EnvironmentName", "shop-prod"}
		if action == "UpdateEnvironment" {
			pairs = append(pairs, "Description", "x")
		}
		if reply := h.beanstalk(action, pairs...); reply.status != 403 {
			t.Errorf("%s on the denied ARN: %d", action, reply.status)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("a denied call changed state")
	}
	delete(h.policy.deny, "elasticbeanstalk:UpdateEnvironment "+arn)
	delete(h.policy.deny, "elasticbeanstalk:TerminateEnvironment "+arn)
	// Only the actions the service authorization reference lists are checked.
	h.policy.calls = nil
	h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "Description", "y").result(t, "UpdateEnvironment")
	h.beanstalk("CreateEnvironment", envPairs("shop-new", "Tags.member.1.Key", "a", "Tags.member.1.Value", "b")...).result(t, "CreateEnvironment")
	for _, call := range h.policy.calls {
		if !strings.Contains(call, " elasticbeanstalk:UpdateEnvironment ") && !strings.Contains(call, " elasticbeanstalk:CreateEnvironment ") {
			t.Errorf("unexpected authorization %s", call)
		}
	}
	if len(h.policy.calls) != 2 {
		t.Errorf("authorization calls %v", h.policy.calls)
	}
}

func TestBeanstalkEnvironmentPaginationTokens(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	for i := 0; i < 5; i++ {
		h.beanstalk("CreateEnvironment", envPairs(fmt.Sprintf("env-%d%d%d%d", i, i, i, i))...).result(t, "CreateEnvironment")
		h.now = h.now.Add(time.Second)
	}
	seen := map[string]bool{}
	token, pages := "", 0
	for {
		pairs := []string{"MaxRecords", "2"}
		if token != "" {
			pairs = append(pairs, "NextToken", token)
		}
		page := h.beanstalk("DescribeEnvironments", pairs...).result(t, "DescribeEnvironments")
		for _, item := range page.get("Environments").all("member") {
			seen[item.get("EnvironmentName").text] = true
		}
		pages++
		if next := page.get("NextToken"); next != nil {
			token = next.text
			// The token is bound to the request that produced it.
			if reply := h.beanstalk("DescribeEnvironments", "MaxRecords", "2", "ApplicationName", "shop", "NextToken", token); reply.status != 400 {
				t.Fatalf("a token replayed with other filters: %d", reply.status)
			}
			continue
		}
		break
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("pagination saw %d environments in %d pages", len(seen), pages)
	}
	if len(h.environments()) != 5 {
		t.Fatal("without MaxRecords every environment is returned in one response")
	}

	// Events page newest first, without gaps or repeats.
	h.now = h.now.Add(time.Minute)
	got, token := []string{}, ""
	for {
		pairs := []string{"MaxRecords", "3"}
		if token != "" {
			pairs = append(pairs, "NextToken", token)
		}
		page := h.beanstalk("DescribeEvents", pairs...).result(t, "DescribeEvents")
		for _, item := range page.get("Events").all("member") {
			got = append(got, item.get("EventDate").text+" "+item.get("EnvironmentName").text+" "+item.get("Severity").text)
		}
		if next := page.get("NextToken"); next != nil {
			token = next.text
			continue
		}
		break
	}
	if len(got) != 10 {
		t.Fatalf("events paged %d, want 10: %v", len(got), got)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1] < got[i] && strings.Split(got[i-1], " ")[0] != strings.Split(got[i], " ")[0] {
			t.Fatalf("events are not newest first: %v", got)
		}
	}
	// More than the 1000-event ceiling is reachable through NextToken.
	if page := h.beanstalk("DescribeEvents", "MaxRecords", "1000").result(t, "DescribeEvents"); page.get("NextToken") != nil {
		t.Fatal("a complete page carries a token")
	}
}

func TestBeanstalkEventsAreHiddenBeforeTheirTimeAndAfterSixWeeks(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	events := func() int {
		return len(h.beanstalk("DescribeEvents").result(t, "DescribeEvents").get("Events").all("member"))
	}
	if events() != 1 {
		t.Fatal("the failure is visible before it happens")
	}
	h.now = h.now.Add(beanstalkWindow - time.Millisecond)
	if events() != 1 {
		t.Fatal("the failure is visible one millisecond early")
	}
	h.now = h.now.Add(time.Millisecond)
	if events() != 2 {
		t.Fatal("the failure is not visible at the end of the window")
	}
	start := h.now.Add(-time.Hour).Format(time.RFC3339)
	if got := len(h.beanstalk("DescribeEvents", "StartTime", start, "EndTime", h.now.Format(time.RFC3339Nano)).result(t, "DescribeEvents").get("Events").all("member")); got != 1 {
		t.Fatalf("EndTime excludes the instant it names: %d", got)
	}
	h.now = h.now.Add(beanstalkEventWindow + time.Hour)
	if events() != 0 {
		t.Fatal("events older than six weeks are returned")
	}
	// The environment itself is unchanged by the passing of time.
	if got := h.environments()[0].get("Status").text; got != "Ready" {
		t.Fatalf("status after six weeks = %s", got)
	}
}

func TestBeanstalkEnvironmentsSurviveRestartAndOldRows(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	id := h.beanstalk("CreateEnvironment", envPairs("shop-prod", "VersionLabel", "v1")...).result(t, "CreateEnvironment").get("EnvironmentId").text
	reopen := func() {
		reopened, err := New(h.db, h.engine.cfg, []*Service{elasticBeanstalk})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = reopened
	}
	reopen()
	if got := h.environments(); len(got) != 1 || got[0].get("EnvironmentId").text != id || got[0].get("Status").text != "Launching" {
		t.Fatalf("after restart %v", got)
	}
	h.now = h.now.Add(beanstalkWindow)
	reopen()
	if got := h.environments()[0]; got.get("Status").text != "Ready" || got.get("Health").text != "Red" {
		t.Fatalf("after restart and the window %v", got)
	}
	if got := h.beanstalk("DescribeEvents").result(t, "DescribeEvents").get("Events").all("member"); len(got) != 2 {
		t.Fatalf("events after restart %d", len(got))
	}
	h.beanstalk("TerminateEnvironment", "EnvironmentId", id).result(t, "TerminateEnvironment")
	reopen()
	h.now = h.now.Add(beanstalkWindow)
	if len(h.environments()) != 0 || len(h.environments("IncludeDeleted", "true")) != 1 {
		t.Fatal("termination did not survive a restart")
	}

	// A database written by the release that had no environments: the
	// application and version rows load unchanged and the events table is
	// created on start-up.
	old := newHarness(t, elasticBeanstalk)
	beanstalkFixture(old)
	inject(t, old.db, "DROP TABLE aws_eb_events")
	reopened, err := New(old.db, old.engine.cfg, []*Service{elasticBeanstalk})
	if err != nil {
		t.Fatalf("start-up on a database without the events table: %v", err)
	}
	old.engine = reopened
	if got := old.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment'"); got != 0 {
		t.Fatalf("start-up wrote %d environment rows", got)
	}
	old.beanstalk("CreateEnvironment", envPairs("shop-prod", "VersionLabel", "v2")...).result(t, "CreateEnvironment")
	if got := old.beanstalk("DescribeApplicationVersions", "ApplicationName", "shop").result(t, "DescribeApplicationVersions").get("ApplicationVersions").all("member"); len(got) != 2 {
		t.Fatalf("versions %d", len(got))
	}
	// Start-up never writes a row and never fails on a stored environment.
	fresh := newHarness(t, elasticBeanstalk)
	if got := fresh.rows("SELECT count(*) FROM aws_catalog_resources"); got != 0 {
		t.Fatalf("start-up wrote %d rows", got)
	}
}

func TestBeanstalkDamagedEnvironmentRowsFailClosed(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	for _, damage := range []string{
		"UPDATE aws_catalog_resources SET document=json_remove(document,'$.Operation') WHERE kind='environment'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.Operation.Kind','explode') WHERE kind='environment'",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.Operation.Started','soon') WHERE kind='environment'",
	} {
		inject(t, h.db, damage)
		before := h.rows("SELECT sum(generation) FROM aws_catalog_resources")
		for _, action := range []struct {
			name  string
			pairs []string
		}{{"DescribeEnvironments", nil}, {"UpdateEnvironment", []string{"EnvironmentName", "shop-prod", "Description", "x"}},
			{"TerminateEnvironment", []string{"EnvironmentName", "shop-prod"}}, {"CreateEnvironment", envPairs("shop-new")}} {
			if reply := h.beanstalk(action.name, action.pairs...); reply.status != 500 {
				t.Errorf("%s on a damaged row: %d %s", action.name, reply.status, reply.raw)
			}
		}
		if after := h.rows("SELECT sum(generation) FROM aws_catalog_resources"); after != before {
			t.Fatal("a failed call changed a damaged row")
		}
		h.db.Exec("DELETE FROM aws_catalog_resources WHERE kind='environment'")
		h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	}
}

func TestBeanstalkDeletionsRespectEnvironments(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod", "VersionLabel", "v1")...).result(t, "CreateEnvironment")
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	h.beanstalkIn("ap-northeast-1", "CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")

	expectFault(t, h.beanstalk("DeleteApplication", "ApplicationName", "shop"), 400, "OperationInProgressFailure")
	expectFault(t, h.beanstalk("DeleteApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v1"), 400, "OperationInProgressFailure")
	// A version no environment uses can go; the one in use stays.
	h.beanstalk("DeleteApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v2").result(t, "DeleteApplicationVersion")
	h.now = h.now.Add(beanstalkWindow)
	id := h.environments()[0].get("EnvironmentId").text
	h.beanstalk("TerminateEnvironment", "EnvironmentId", id).result(t, "TerminateEnvironment")
	// An environment that is still terminating keeps the application alive.
	expectFault(t, h.beanstalk("DeleteApplication", "ApplicationName", "shop"), 400, "OperationInProgressFailure")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("DeleteApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v1").result(t, "DeleteApplicationVersion")
	h.beanstalk("CreateEnvironment", envPairs("shop-two")...).result(t, "CreateEnvironment")
	expectFault(t, h.beanstalk("DeleteApplication", "ApplicationName", "shop"), 400, "OperationInProgressFailure")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment'") != 3 {
		t.Fatal("a refused deletion removed rows")
	}
	// TerminateEnvByForce removes the application with its environments and events, in this Region only.
	h.beanstalk("DeleteApplication", "ApplicationName", "shop", "TerminateEnvByForce", "true").result(t, "DeleteApplication")
	if h.rows("SELECT count(*) FROM aws_eb_events WHERE application='shop' AND region='us-east-1'") != 0 ||
		h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment' AND region='us-east-1'") != 0 {
		t.Fatal("deleting the application left environments or events behind")
	}
	if got := h.beanstalkIn("ap-northeast-1", "DescribeEnvironments").result(t, "DescribeEnvironments").get("Environments").all("member"); len(got) != 1 {
		t.Fatalf("the other Region lost its environment: %d", len(got))
	}
	// A terminated environment does not keep an application alive.
	h.beanstalk("CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	h.beanstalk("CreateEnvironment", envPairs("shop-three")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("TerminateEnvironment", "EnvironmentName", "shop-three").result(t, "TerminateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("DeleteApplication", "ApplicationName", "shop").result(t, "DeleteApplication")
}

func TestBeanstalkUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	for _, action := range []string{"ValidateConfigurationSettings", "DeleteEnvironmentConfiguration", "DescribeEnvironmentHealth", "DescribeEnvironmentResources", "RebuildEnvironment",
		"RestartAppServer", "SwapEnvironmentCNAMEs", "AbortEnvironmentUpdate", "ListAvailableSolutionStacks", "CheckDNSAvailability", "UpdateTagsForResource", "ComposeEnvironments"} {
		if reply := h.beanstalk(action); reply.status != 501 || reply.code() != "UnknownOperationException" && reply.code() != "UnknownOperation" {
			t.Errorf("%s: %d %s", action, reply.status, reply.raw)
		}
	}
}

func TestBeanstalkConcurrentEnvironmentWritesNeverFail(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	var wg sync.WaitGroup
	statuses := make(chan int, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "VersionLabel", "v2", "Description", "d").status
			statuses <- h.beanstalk("TerminateEnvironment", "EnvironmentName", "shop-prod").status
			statuses <- h.beanstalk("CreateEnvironment", envPairs("shop-new")...).status
			statuses <- h.beanstalk("DeleteApplicationVersion", "ApplicationName", "shop", "VersionLabel", "v2").status
		}()
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[500] != 0 {
		t.Fatalf("concurrent writes answered %v", counts)
	}
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment' AND name='shop-new'") > 1 {
		t.Fatal("two environments share a name")
	}
	if got := strconv.Itoa(counts[200]); got == "0" {
		t.Fatal("no request succeeded")
	}
}

// A storage fault at any step leaves neither a half-written environment nor
// events without their environment: the row and its events commit together.
func TestBeanstalkEnvironmentWritesAreAtomicUnderStorageFaults(t *testing.T) {
	cases := map[string]func(h *harness) queryReply{
		"create": func(h *harness) queryReply {
			return h.beanstalk("CreateEnvironment", envPairs("shop-new", "VersionLabel", "v1")...)
		},
		"update": func(h *harness) queryReply {
			return h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "VersionLabel", "v2", "Description", "d")
		},
		"terminate": func(h *harness) queryReply {
			return h.beanstalk("TerminateEnvironment", "EnvironmentName", "shop-prod")
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{elasticBeanstalk})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				beanstalkFixture(h)
				h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
				h.now = h.now.Add(beanstalkWindow)
				return func(context.Context) error {
					r := call(h)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}
