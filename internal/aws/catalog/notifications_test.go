package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const notifRepoChange = "CodeCommit Repository State Change"

type notifEnv struct {
	*harness
}

func newNotifEnv(t *testing.T) *notifEnv {
	t.Helper()
	h := newHarness(t, userNotifications, codeCommit)
	// Non-zero milliseconds so a stored timestamp that loses them is seen.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return &notifEnv{h}
}

// reopen serves the same database from a new engine, as a restart does.
func reopenNotif(t *testing.T, db *sql.DB, now time.Time, services ...*Service) *notifEnv {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, services)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return &notifEnv{h}
}

func (n *notifEnv) call(region, method, path string, input any, status int) map[string]any {
	n.t.Helper()
	r := n.in(region, "notifications", method, path, input)
	if r.status != status {
		n.t.Fatalf("%s %s: wanted %d got %d %s", method, path, status, r.status, r.raw)
	}
	return r.body
}

func (n *notifEnv) fail(method, path string, input any, status int, code string) {
	n.t.Helper()
	r := n.in("us-east-1", "notifications", method, path, input)
	if r.status != status || r.code() != code {
		n.t.Fatalf("%s %s: wanted %d %s got %d %s", method, path, status, code, r.status, r.raw)
	}
}

func (n *notifEnv) config(name string) string {
	n.t.Helper()
	return n.call("us-east-1", "POST", "/notification-configurations", map[string]any{"name": name, "description": "d", "aggregationDuration": "NONE"}, 201)["arn"].(string)
}

func (n *notifEnv) rule(config string, regions []any, pattern string) map[string]any {
	n.t.Helper()
	body := map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": regions}
	if pattern != "" {
		body["eventPattern"] = pattern
	}
	return n.call("us-east-1", "POST", "/event-rules", body, 201)
}

// git drives one CodeCommit operation signed for a Region.
func (n *notifEnv) git(region, repo, op string, args map[string]any) reply {
	n.t.Helper()
	input := map[string]any{"repositoryName": repo}
	maps.Copy(input, args)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "CodeCommit_20150413."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "codecommit", region)
	r := n.do(req)
	if r.status != 200 {
		n.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r
}

func (n *notifEnv) push(region, repo, branch, parent string) string {
	n.t.Helper()
	args := map[string]any{"branchName": branch, "filePath": "f.txt", "fileContent": "eA==", "name": "Fixture", "email": "a@example.invalid", "commitMessage": "m"}
	if parent != "" {
		args["parentCommitId"] = parent
		args["fileContent"] = base64Text(fmt.Sprint(n.now.UnixNano()))
	}
	return n.git(region, repo, "PutFile", args).body["commitId"].(string)
}

func base64Text(s string) string {
	data, _ := json.Marshal([]byte(s))
	return strings.Trim(string(data), `"`)
}

func (n *notifEnv) events(region, query string) []any {
	n.t.Helper()
	return n.call(region, "GET", "/notification-events"+query, nil, 200)["notificationEvents"].([]any)
}

func ruleStatuses(rule map[string]any) map[string]string {
	out := map[string]string{}
	for region, value := range rule["statusSummaryByRegion"].(map[string]any) {
		out[region] = value.(map[string]any)["status"].(string)
	}
	return out
}

func TestUserNotificationsCodeCommitChangesBecomeInspectableNotifications(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	path := "/notification-configurations/" + url.PathEscape(config)
	if got := n.call("us-east-1", "GET", path, nil, 200); got["status"] != "INACTIVE" || got["creationTime"] != "2026-11-06T12:00:00.123Z" || got["subtype"] != "ACCOUNT" {
		t.Fatal(got)
	}
	created := n.rule(config, []any{"us-east-1", "eu-west-1"}, "")
	ruleARN := created["arn"].(string)
	if !strings.HasPrefix(ruleARN, config+"/rule/") || !reflect.DeepEqual(ruleStatuses(created), map[string]string{"us-east-1": "ACTIVE", "eu-west-1": "INACTIVE"}) {
		t.Fatal(created)
	}
	if got := n.call("us-east-1", "GET", path, nil, 200)["status"]; got != "PARTIALLY_ACTIVE" {
		t.Fatal(got)
	}
	n.call("us-east-1", "PUT", "/event-rules/"+url.PathEscape(ruleARN), map[string]any{"regions": []any{"us-east-1", "ap-northeast-1"}}, 200)
	if got := n.call("us-east-1", "GET", path, nil, 200)["status"]; got != "ACTIVE" {
		t.Fatal(got)
	}
	rule := n.call("us-east-1", "GET", "/event-rules/"+url.PathEscape(ruleARN), nil, 200)
	if rule["eventPattern"] != "" || rule["creationTime"] != "2026-11-06T12:00:00.123Z" || !reflect.DeepEqual(rule["managedRules"], []any{}) || !reflect.DeepEqual(rule["regions"], []any{"us-east-1", "ap-northeast-1"}) {
		t.Fatal(rule)
	}
	// An event rule for a source the simulator never emits stays INACTIVE.
	other := n.call("us-east-1", "POST", "/event-rules", map[string]any{"notificationConfigurationArn": config, "source": "aws.ec2", "eventType": "EC2 Instance State-change Notification", "regions": []any{"us-east-1"}}, 201)
	if ruleStatuses(other)["us-east-1"] != "INACTIVE" || n.call("us-east-1", "GET", path, nil, 200)["status"] != "PARTIALLY_ACTIVE" {
		t.Fatal(other)
	}
	n.call("us-east-1", "DELETE", "/event-rules/"+url.PathEscape(other["arn"].(string)), nil, 200)

	n.git("us-east-1", "app", "CreateRepository", nil)
	n.git("ap-northeast-1", "tokyo", "CreateRepository", nil)
	first := n.push("us-east-1", "app", "main", "")
	if got := n.events("ap-northeast-1", ""); len(got) != 0 {
		t.Fatalf("Region isolation: %v", got)
	}
	listed := n.events("us-east-1", "")
	if len(listed) != 1 {
		t.Fatal(listed)
	}
	overview := listed[0].(map[string]any)
	summary := overview["notificationEvent"].(map[string]any)
	if overview["notificationConfigurationArn"] != config || overview["creationTime"] != "2026-11-06T12:00:00.123Z" || overview["aggregationEventType"] != "NONE" ||
		summary["messageComponents"].(map[string]any)["headline"] != "CodeCommit branch main created in app" || summary["notificationType"] != "INFORMATIONAL" ||
		summary["sourceEventMetadata"].(map[string]any)["eventOriginRegion"] != "us-east-1" {
		t.Fatal(overview)
	}
	eventARN := overview["arn"].(string)
	if !strings.HasPrefix(eventARN, "arn:aws:notifications:us-east-1:000000000000:configuration/"+config[strings.LastIndex(config, "/")+1:]+"/event/") {
		t.Fatal(eventARN)
	}
	got := n.call("us-east-1", "GET", "/notification-events/"+url.PathEscape(eventARN)+"?locale=en_US", nil, 200)
	content := got["content"].(map[string]any)
	meta := content["sourceEventMetadata"].(map[string]any)
	if meta["eventOccurrenceTime"] != "2026-11-06T12:00:00.123Z" || meta["source"] != "aws.codecommit" || meta["eventType"] != notifRepoChange ||
		content["textParts"].(map[string]any)["commit"].(map[string]any)["textByLocale"].(map[string]any)["en_US"] != first {
		t.Fatal(content)
	}
	n.fail("GET", "/notification-events/"+url.PathEscape(eventARN)+"?locale=ja_JP", nil, 400, "ValidationException")
	if r := n.in("ap-northeast-1", "notifications", "GET", "/notification-events/"+url.PathEscape(eventARN), nil); r.status != 404 {
		t.Fatal(r.raw)
	}
	// The Tokyo change is stored in Tokyo only.
	n.push("ap-northeast-1", "tokyo", "main", "")
	if len(n.events("ap-northeast-1", "")) != 1 || len(n.events("us-east-1", "")) != 1 {
		t.Fatal("Regional storage")
	}
	// An event pattern filters the documented CodeCommit event detail.
	n.call("us-east-1", "PUT", "/event-rules/"+url.PathEscape(ruleARN), map[string]any{"eventPattern": `{"detail":{"referenceName":["release"]}}`}, 200)
	n.now = n.now.Add(time.Second)
	second := n.push("us-east-1", "app", "main", first)
	if len(n.events("us-east-1", "")) != 1 {
		t.Fatal("pattern did not filter")
	}
	n.git("us-east-1", "app", "CreateBranch", map[string]any{"branchName": "release", "commitId": second})
	listed = n.events("us-east-1", "")
	if len(listed) != 2 || listed[0].(map[string]any)["notificationEvent"].(map[string]any)["messageComponents"].(map[string]any)["headline"] != "CodeCommit branch release created in app" {
		t.Fatal(listed)
	}
	start := url.QueryEscape(n.now.Format(time.RFC3339Nano))
	if len(n.events("us-east-1", "?startTime="+start)) != 1 || len(n.events("us-east-1", "?source=aws.ec2")) != 0 || len(n.events("us-east-1", "?source=aws.codecommit")) != 2 ||
		len(n.events("us-east-1", "?organizationalUnitId=Root")) != 0 {
		t.Fatal("event filters")
	}
	// Notifications expire 90 days after they are generated.
	n.now = n.now.Add(90*24*time.Hour - time.Second)
	if len(n.events("us-east-1", "")) != 1 {
		t.Fatal("expired too early")
	}
	n.now = n.now.Add(time.Second)
	if len(n.events("us-east-1", "")) != 0 {
		t.Fatal("expired notification listed")
	}
	if r := n.in("us-east-1", "notifications", "GET", "/notification-events/"+url.PathEscape(eventARN), nil); r.status != 404 {
		t.Fatal(r.raw)
	}
	// Deleting the configuration removes its rules and notifications.
	n.call("us-east-1", "DELETE", path, nil, 200)
	var left int
	if err := n.db.QueryRow("SELECT (SELECT count(*) FROM aws_notifications_rules)+(SELECT count(*) FROM aws_notifications_events)+(SELECT count(*) FROM aws_notifications_channels)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	n.fail("GET", "/event-rules/"+url.PathEscape(ruleARN), nil, 404, "ResourceNotFoundException")
}

func TestUserNotificationsRefusalsChangeNothing(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	for _, body := range []map[string]any{
		{"name": "a", "description": "d"},
		{"name": "a", "description": "d", "aggregationDuration": "SHORT"},
		{"name": "a", "description": "d", "aggregationDuration": "LONG"},
	} {
		n.fail("POST", "/notification-configurations", body, 400, "ValidationException")
	}
	path := "/notification-configurations/" + url.PathEscape(config)
	n.fail("PUT", path, map[string]any{"aggregationDuration": "SHORT"}, 400, "ValidationException")
	n.call("us-east-1", "PUT", path, map[string]any{"description": "changed"}, 200)
	if got := n.call("us-east-1", "GET", path, nil, 200); got["aggregationDuration"] != "NONE" || got["description"] != "changed" {
		t.Fatal(got)
	}
	missing := "arn:aws:notifications::000000000000:configuration/000000000000000000000000000"
	base := map[string]any{"source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}
	withConfig := func(arn string, extra map[string]any) map[string]any {
		body := maps.Clone(base)
		body["notificationConfigurationArn"] = arn
		maps.Copy(body, extra)
		return body
	}
	n.fail("POST", "/event-rules", withConfig(missing, nil), 404, "ResourceNotFoundException")
	n.fail("POST", "/event-rules", withConfig(config, map[string]any{"eventPattern": `{"detail":`}), 400, "ValidationException")
	n.fail("POST", "/event-rules", withConfig(config, map[string]any{"eventPattern": `{"detail":{"x":"not-a-list"}}`}), 400, "ValidationException")
	n.fail("POST", "/event-rules", withConfig(config, map[string]any{"regions": []any{"US-EAST-1"}}), 400, "ValidationException")
	n.fail("POST", "/event-rules", withConfig(config, map[string]any{"source": "codecommit"}), 400, "ValidationException")
	n.fail("GET", "/event-rules?notificationConfigurationArn="+url.QueryEscape(missing), nil, 404, "ResourceNotFoundException")
	channel := "arn:aws:consoleapp:us-east-1:000000000000:destination/abc"
	n.fail("POST", "/channels/associate/"+url.PathEscape("arn:aws:consoleapp:us-east-1:111111111111:destination/abc"), map[string]any{"notificationConfigurationArn": config}, 400, "ValidationException")
	n.fail("POST", "/channels/associate/"+url.PathEscape("arn:aws:sns:us-east-1:000000000000:topic/abc"), map[string]any{"notificationConfigurationArn": config}, 400, "ValidationException")
	n.fail("POST", "/channels/associate/"+url.PathEscape(channel), map[string]any{"notificationConfigurationArn": missing}, 404, "ResourceNotFoundException")
	n.fail("POST", "/channels/disassociate/"+url.PathEscape(channel), map[string]any{"notificationConfigurationArn": config}, 404, "ResourceNotFoundException")
	n.fail("GET", "/channels?notificationConfigurationArn="+url.QueryEscape(missing), nil, 404, "ResourceNotFoundException")
	n.fail("GET", "/notification-configurations?nextToken=abc", nil, 400, "ValidationException")
	if got := n.call("us-east-1", "GET", "/notification-configurations?subtype=ADMIN_MANAGED", nil, 200)["notificationConfigurations"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	rule := n.rule(config, []any{"us-east-1"}, `{"detail":{"event":["referenceCreated"]}}`)["arn"].(string)
	n.fail("PUT", "/event-rules/"+url.PathEscape(rule), map[string]any{"eventPattern": "[]", "regions": []any{"eu-west-1"}}, 400, "ValidationException")
	if got := n.call("us-east-1", "GET", "/event-rules/"+url.PathEscape(rule), nil, 200); got["eventPattern"] != `{"detail":{"event":["referenceCreated"]}}` || !reflect.DeepEqual(got["regions"], []any{"us-east-1"}) {
		t.Fatal(got)
	}
	n.call("us-east-1", "DELETE", "/event-rules/"+url.PathEscape(rule), nil, 200)
	n.fail("DELETE", "/event-rules/"+url.PathEscape(rule), nil, 404, "ResourceNotFoundException")
	n.fail("PUT", "/event-rules/"+url.PathEscape(rule), map[string]any{"regions": []any{"us-east-1"}}, 404, "ResourceNotFoundException")
	// An unsigned console request without a Region header reads us-east-1.
	unsigned := httptest.NewRequest("GET", "/notification-events", nil)
	unsigned.Header.Set("X-Simulator-Service", "notifications")
	if r := n.do(unsigned); r.status != 200 {
		t.Fatal(r.raw)
	}
	n.fail("GET", "/notification-events?locale=fr_FR", nil, 400, "ValidationException")
	n.fail("GET", "/notification-events?startTime=2026-11-06T12:00:00Z&endTime=2026-11-05T12:00:00Z", nil, 400, "ValidationException")
	var rows int
	if err := n.db.QueryRow("SELECT (SELECT count(*) FROM aws_notifications_rules)+(SELECT count(*) FROM aws_notifications_channels)+(SELECT count(*) FROM aws_catalog_resources WHERE service='notifications')").Scan(&rows); err != nil || rows != 1 {
		t.Fatal(rows, err)
	}
	// Unbound operations of the official model.
	n.fail("POST", "/notification-hubs", map[string]any{"notificationHubRegion": "us-east-1"}, 501, "UnknownOperationException")
	n.fail("GET", "/notification-hubs", nil, 501, "UnknownOperationException")
	n.fail("GET", "/managed-notification-configurations", nil, 501, "UnknownOperationException")
	n.fail("GET", "/organization/access", nil, 501, "UnknownOperationException")
}

func TestUserNotificationsChannelsAndPagination(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	channels := []string{}
	for i := range 5 {
		channel := fmt.Sprintf("arn:aws:notifications-contacts:us-east-1:000000000000:emailcontact/c%d", i)
		channels = append(channels, channel)
		n.call("us-east-1", "POST", "/channels/associate/"+url.PathEscape(channel), map[string]any{"notificationConfigurationArn": config}, 201)
	}
	n.call("us-east-1", "POST", "/channels/associate/"+url.PathEscape(channels[0]), map[string]any{"notificationConfigurationArn": config}, 201)
	query := "/channels?notificationConfigurationArn=" + url.QueryEscape(config)
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		page := n.call("us-east-1", "GET", query+"&maxResults=2"+token, nil, 200)
		for _, c := range page["channels"].([]any) {
			seen = append(seen, c.(string))
		}
		next, ok := page["nextToken"].(string)
		if !ok {
			if pages != 2 {
				t.Fatal(pages)
			}
			break
		}
		token = "&nextToken=" + url.QueryEscape(next)
	}
	if !reflect.DeepEqual(seen, channels) {
		t.Fatal(seen)
	}
	first := n.call("us-east-1", "GET", query+"&maxResults=2", nil, 200)["nextToken"].(string)
	n.fail("GET", "/event-rules?notificationConfigurationArn="+url.QueryEscape(config)+"&nextToken="+url.QueryEscape(first), nil, 400, "ValidationException")
	n.fail("GET", query+"&nextToken=abc", nil, 400, "ValidationException")
	if got := n.call("us-east-1", "GET", "/notification-configurations?channelArn="+url.QueryEscape(channels[1]), nil, 200)["notificationConfigurations"].([]any); len(got) != 1 {
		t.Fatal(got)
	}
	n.call("us-east-1", "POST", "/channels/disassociate/"+url.PathEscape(channels[1]), map[string]any{"notificationConfigurationArn": config}, 200)
	if got := n.call("us-east-1", "GET", "/notification-configurations?channelArn="+url.QueryEscape(channels[1]), nil, 200)["notificationConfigurations"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	// Newest first for rules and configurations, with the documented default page of 20.
	var rules []string
	for range 3 {
		rules = append(rules, n.rule(config, []any{"us-east-1"}, "")["arn"].(string))
	}
	page := n.call("us-east-1", "GET", "/event-rules?maxResults=2&notificationConfigurationArn="+url.QueryEscape(config), nil, 200)
	listed := page["eventRules"].([]any)
	if len(listed) != 2 || listed[0].(map[string]any)["arn"] != rules[2] || listed[1].(map[string]any)["arn"] != rules[1] {
		t.Fatal(page)
	}
	page = n.call("us-east-1", "GET", "/event-rules?maxResults=2&notificationConfigurationArn="+url.QueryEscape(config)+"&nextToken="+url.QueryEscape(page["nextToken"].(string)), nil, 200)
	if listed = page["eventRules"].([]any); len(listed) != 1 || listed[0].(map[string]any)["arn"] != rules[0] || page["nextToken"] != nil {
		t.Fatal(page)
	}
	for i := range 21 {
		n.config(fmt.Sprintf("c%02d", i))
	}
	page = n.call("us-east-1", "GET", "/notification-configurations", nil, 200)
	configs := page["notificationConfigurations"].([]any)
	if len(configs) != 20 || configs[0].(map[string]any)["name"] != "c20" || page["nextToken"] == nil {
		t.Fatal(len(configs))
	}
	page = n.call("us-east-1", "GET", "/notification-configurations?nextToken="+url.QueryEscape(page["nextToken"].(string)), nil, 200)
	if configs = page["notificationConfigurations"].([]any); len(configs) != 2 || configs[1].(map[string]any)["arn"] != config {
		t.Fatal(configs)
	}
	for status, want := range map[string]int{"ACTIVE": 1, "INACTIVE": 21, "PARTIALLY_ACTIVE": 0} {
		if got := n.call("us-east-1", "GET", "/notification-configurations?maxResults=100&status="+status, nil, 200)["notificationConfigurations"].([]any); len(got) != want {
			t.Fatal(status, len(got))
		}
	}
	if got := n.call("us-east-1", "GET", "/notification-configurations?eventRuleSource=aws.codecommit", nil, 200)["notificationConfigurations"].([]any); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestUserNotificationsDocumentedQuotas(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	for range 10 {
		n.rule(config, []any{"us-east-1"}, "")
	}
	n.fail("POST", "/event-rules", map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}, 402, "ServiceQuotaExceededException")
	for i := range 50 {
		n.call("us-east-1", "POST", "/channels/associate/"+url.PathEscape(fmt.Sprintf("arn:aws:chatbot::000000000000:chat-configuration/slack-channel/c%d", i)), map[string]any{"notificationConfigurationArn": config}, 201)
	}
	n.fail("POST", "/channels/associate/"+url.PathEscape("arn:aws:chatbot::000000000000:chat-configuration/slack-channel/extra"), map[string]any{"notificationConfigurationArn": config}, 402, "ServiceQuotaExceededException")
	// Ten configurations per service and event type, twenty per service.
	configs := []string{config}
	for i := 1; i < 50; i++ {
		configs = append(configs, n.config(fmt.Sprintf("c%d", i)))
	}
	n.fail("POST", "/notification-configurations", map[string]any{"name": "over", "description": "d", "aggregationDuration": "NONE"}, 402, "ServiceQuotaExceededException")
	for _, c := range configs[1:10] {
		n.rule(c, []any{"us-east-1"}, "")
	}
	n.fail("POST", "/event-rules", map[string]any{"notificationConfigurationArn": configs[10], "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}, 402, "ServiceQuotaExceededException")
	// A configuration that already has the pair may add another rule for it.
	n.call("us-east-1", "DELETE", "/event-rules/"+url.PathEscape(n.rule(configs[1], []any{"us-east-1"}, "")["arn"].(string)), nil, 200)
	for i, c := range configs[10:20] {
		n.call("us-east-1", "POST", "/event-rules", map[string]any{"notificationConfigurationArn": c, "source": "aws.codecommit", "eventType": fmt.Sprintf("Type %d", i), "regions": []any{"us-east-1"}}, 201)
	}
	n.fail("POST", "/event-rules", map[string]any{"notificationConfigurationArn": configs[20], "source": "aws.codecommit", "eventType": "Another", "regions": []any{"us-east-1"}}, 402, "ServiceQuotaExceededException")
	n.call("us-east-1", "POST", "/event-rules", map[string]any{"notificationConfigurationArn": configs[20], "source": "aws.ec2", "eventType": "Another", "regions": []any{"us-east-1"}}, 201)
}

func TestUserNotificationsAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	rule := n.rule(config, []any{"us-east-1"}, "")["arn"].(string)
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.push("us-east-1", "app", "main", "")
	event := n.events("us-east-1", "")[0].(map[string]any)["arn"].(string)
	channel := "arn:aws:consoleapp:us-east-1:000000000000:destination/abc"
	cases := []struct {
		action, resource, method, path string
		body                           any
	}{
		{"CreateNotificationConfiguration", "*", "POST", "/notification-configurations", map[string]any{"name": "x", "description": "d", "aggregationDuration": "NONE"}},
		{"TagResource", "", "POST", "/notification-configurations", map[string]any{"name": "x", "description": "d", "aggregationDuration": "NONE", "tags": map[string]any{"a": "b"}}},
		{"GetNotificationConfiguration", config, "GET", "/notification-configurations/" + url.PathEscape(config), nil},
		{"ListNotificationConfigurations", "*", "GET", "/notification-configurations", nil},
		{"CreateEventRule", "*", "POST", "/event-rules", map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}},
		{"GetEventRule", rule, "GET", "/event-rules/" + url.PathEscape(rule), nil},
		{"UpdateEventRule", rule, "PUT", "/event-rules/" + url.PathEscape(rule), map[string]any{"regions": []any{"eu-west-1"}}},
		{"ListEventRules", "*", "GET", "/event-rules?notificationConfigurationArn=" + url.QueryEscape(config), nil},
		{"AssociateChannel", config, "POST", "/channels/associate/" + url.PathEscape(channel), map[string]any{"notificationConfigurationArn": config}},
		{"ListChannels", config, "GET", "/channels?notificationConfigurationArn=" + url.QueryEscape(config), nil},
		{"GetNotificationEvent", event, "GET", "/notification-events/" + url.PathEscape(event), nil},
		{"ListNotificationEvents", "*", "GET", "/notification-events", nil},
		{"ListTagsForResource", "*", "GET", "/tags/" + url.PathEscape(config), nil},
		{"UntagResource", config, "DELETE", "/tags/" + url.PathEscape(config) + "?tagKeys=a", nil},
		{"UpdateNotificationConfiguration", config, "PUT", "/notification-configurations/" + url.PathEscape(config), map[string]any{"description": "x"}},
		{"DisassociateChannel", config, "POST", "/channels/disassociate/" + url.PathEscape(channel), map[string]any{"notificationConfigurationArn": config}},
		{"DeleteEventRule", rule, "DELETE", "/event-rules/" + url.PathEscape(rule), nil},
		{"DeleteNotificationConfiguration", config, "DELETE", "/notification-configurations/" + url.PathEscape(config), nil},
	}
	snapshot := func() string {
		var out string
		if err := n.db.QueryRow(`SELECT (SELECT group_concat(arn||generation) FROM aws_catalog_resources)||'|'||(SELECT coalesce(group_concat(arn||regions||pattern),'') FROM aws_notifications_rules)||'|'||
 (SELECT coalesce(group_concat(channel),'') FROM aws_notifications_channels)||'|'||(SELECT count(*) FROM aws_notifications_events)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, c := range cases {
		before := snapshot()
		n.policy.deny = map[string]bool{"notifications:" + c.action: true}
		n.policy.calls = nil
		r := n.in("us-east-1", "notifications", c.method, c.path, c.body)
		if r.status != 403 || r.code() != "AccessDeniedException" || snapshot() != before {
			t.Fatalf("%s: %d %s", c.action, r.status, r.raw)
		}
		if c.resource != "" && !strings.Contains(strings.Join(n.policy.calls, "\n"), "notifications:"+c.action+" "+c.resource) {
			t.Fatalf("%s authorized %v", c.action, n.policy.calls)
		}
		// Denying an unrelated action does not stop the call.
		n.policy.deny = map[string]bool{"notifications:Unrelated": true}
		if r := n.in("us-east-1", "notifications", c.method, c.path, c.body); r.status >= 300 {
			t.Fatalf("%s allowed: %d %s", c.action, r.status, r.raw)
		}
	}
	// A denied caller cannot learn whether a missing rule exists.
	n.policy.deny = map[string]bool{"notifications:GetEventRule": true}
	n.fail("GET", "/event-rules/"+url.PathEscape(config+"/rule/000000000000000000000000000"), nil, 403, "AccessDeniedException")
}

func TestUserNotificationsAuthorizerDecisions(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	path := "/notification-configurations/" + url.PathEscape(config)
	for decision, status := range map[string]int{"allowed": 200, "implicitDeny": 403, "explicitDeny": 403} {
		n.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
			if action == "notifications:GetNotificationConfiguration" && resource == config {
				return decision, nil
			}
			return "allowed", nil
		}
		if r := n.in("us-east-1", "notifications", "GET", path, nil); r.status != status || r.header.Get("X-Simulator-IAM-Decision") != decision {
			t.Fatalf("%s: %d %s", decision, r.status, r.raw)
		}
	}
}

func TestUserNotificationsStateSurvivesRestartAndConcurrentWrites(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	var wg sync.WaitGroup
	statuses := make(chan int, 30)
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- n.in("us-east-1", "notifications", "POST", "/event-rules", map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}).status
		}()
	}
	wg.Wait()
	close(statuses)
	created := 0
	for status := range statuses {
		switch status {
		case 201:
			created++
		case 402, 409:
		default:
			t.Fatalf("concurrent CreateEventRule answered %d", status)
		}
	}
	if created != 10 {
		t.Fatal(created)
	}
	n.call("us-east-1", "POST", "/channels/associate/"+url.PathEscape("arn:aws:consoleapp:us-east-1:000000000000:destination/abc"), map[string]any{"notificationConfigurationArn": config}, 201)
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.push("us-east-1", "app", "main", "")
	restarted := reopenNotif(t, n.db, n.now, userNotifications, codeCommit)
	if got := restarted.call("us-east-1", "GET", "/notification-configurations/"+url.PathEscape(config), nil, 200); got["status"] != "ACTIVE" {
		t.Fatal(got)
	}
	if len(restarted.call("us-east-1", "GET", "/event-rules?maxResults=100&notificationConfigurationArn="+url.QueryEscape(config), nil, 200)["eventRules"].([]any)) != 10 ||
		len(restarted.call("us-east-1", "GET", "/channels?notificationConfigurationArn="+url.QueryEscape(config), nil, 200)["channels"].([]any)) != 1 ||
		len(restarted.events("us-east-1", "")) != 1 {
		t.Fatal("state lost on restart")
	}
}

// previousUserNotifications creates configurations through the generic
// create of the previous release, which accepted any aggregation preference
// or none; the other operations stay bound so the embedded model composes.
func previousUserNotifications() *Service {
	spec := *userNotifications
	res := *spec.Resources[0]
	res.Limit, res.TagOnCreate = 100, ""
	spec.Resources = []*Resource{&res}
	spec.Ops = slices.Clone(spec.Ops)
	spec.Ops[0] = Op{Name: "CreateNotificationConfiguration", Kind: Create, Resource: "notificationConfiguration"}
	return &spec
}

func TestUserNotificationsLoadsConfigurationsOfThePreviousRelease(t *testing.T) {
	old := newHarness(t, previousUserNotifications())
	short := old.rest("notifications", "POST", "/notification-configurations", map[string]any{"name": "short", "description": "d", "aggregationDuration": "SHORT"})
	unset := old.rest("notifications", "POST", "/notification-configurations", map[string]any{"name": "unset", "description": "d"})
	if short.status != 201 || unset.status != 201 {
		t.Fatal(short.raw, unset.raw)
	}
	n := reopenNotif(t, old.db, old.now, userNotifications, codeCommit)
	for created, aggregation := range map[*reply]any{&short: "SHORT", &unset: nil} {
		config := created.body["arn"].(string)
		rule := n.rule(config, []any{"us-east-1"}, "")
		if ruleStatuses(rule)["us-east-1"] != "INACTIVE" {
			t.Fatal(rule)
		}
		path := "/notification-configurations/" + url.PathEscape(config)
		if got := n.call("us-east-1", "GET", path, nil, 200); got["status"] != "INACTIVE" || got["aggregationDuration"] != aggregation {
			t.Fatal(got)
		}
	}
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.push("us-east-1", "app", "main", "")
	if len(n.events("us-east-1", "")) != 0 {
		t.Fatal("an aggregating configuration received a notification")
	}
	config := short.body["arn"].(string)
	n.call("us-east-1", "PUT", "/notification-configurations/"+url.PathEscape(config), map[string]any{"aggregationDuration": "NONE"}, 200)
	if got := n.call("us-east-1", "GET", "/notification-configurations/"+url.PathEscape(config), nil, 200)["status"]; got != "ACTIVE" {
		t.Fatal(got)
	}
	if got := n.call("us-east-1", "GET", "/notification-configurations?status=INACTIVE", nil, 200)["notificationConfigurations"].([]any); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestUserNotificationsKeepsTheNewestNotificationsPerRegion(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	n.rule(config, []any{"us-east-1"}, "")
	if _, err := n.db.Exec(`WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM k WHERE i<?)
 INSERT INTO aws_notifications_events(arn,region,config,source,created_ms,content,seq)
 SELECT 'old-'||i,'us-east-1',?,'aws.codecommit',?,'{"sourceEventMetadata":{}}',-i FROM k`, notifEventsPerRegion, config, n.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.push("us-east-1", "app", "main", "")
	var total, oldest int
	if err := n.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE arn='old-"+fmt.Sprint(notifEventsPerRegion)+"') FROM aws_notifications_events WHERE region='us-east-1'").Scan(&total, &oldest); err != nil || total != notifEventsPerRegion || oldest != 0 {
		t.Fatal(total, oldest, err)
	}
}

func TestUserNotificationsDamagedRowsFailWithoutChange(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	rule := n.rule(config, []any{"us-east-1"}, "")["arn"].(string)
	if _, err := n.db.Exec("UPDATE aws_notifications_rules SET regions='[]' WHERE arn=?", rule); err != nil {
		t.Fatal(err)
	}
	if r := n.in("us-east-1", "notifications", "GET", "/event-rules/"+url.PathEscape(rule), nil); r.status != 500 {
		t.Fatal(r.raw)
	}
	if r := n.in("us-east-1", "notifications", "GET", "/notification-configurations/"+url.PathEscape(config), nil); r.status != 500 {
		t.Fatal(r.raw)
	}
	n.git("us-east-1", "app", "CreateRepository", nil)
	data, _ := json.Marshal(map[string]any{"repositoryName": "app", "branchName": "main", "filePath": "f", "fileContent": "eA==", "name": "n", "email": "a@example.invalid"})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "CodeCommit_20150413.PutFile")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "codecommit", "us-east-1")
	if r := n.do(req); r.status != 500 {
		t.Fatal(r.raw)
	}
	if branches := n.git("us-east-1", "app", "ListBranches", nil).body["branches"].([]any); len(branches) != 0 {
		t.Fatal("a failed notification left the branch moved", branches)
	}
	if _, err := n.db.Exec(`INSERT INTO aws_notifications_events(arn,region,config,source,created_ms,content,seq) VALUES('bad','us-east-1',?,'aws.codecommit',?,'[]',-1)`, config, n.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if r := n.in("us-east-1", "notifications", "GET", "/notification-events", nil); r.status != 500 {
		t.Fatal(r.raw)
	}
}

// notifServe sends one request to an engine and reports a failure status.
func notifServe(ctx context.Context, e *Engine, service, region, method, path, target string, body any, status int) (map[string]any, error) {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
	if target != "" {
		req.Header.Set("X-Amz-Target", target)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	}
	sign(req, service, region)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	if recorder.Code != status {
		return nil, fmt.Errorf("%s %s: status %d: %s", method, path, recorder.Code, recorder.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &out)
	return out, nil
}

func TestUserNotificationsWritesAreAtomicUnderStorageFaults(t *testing.T) {
	channel := "arn:aws:consoleapp:us-east-1:000000000000:destination/abc"
	type prepared struct {
		e            *Engine
		config, rule string
	}
	prepare := func(t *testing.T, db *sql.DB) prepared {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{userNotifications, codeCommit})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		config, err := notifServe(ctx, e, "notifications", "us-east-1", "POST", "/notification-configurations", "", map[string]any{"name": "a", "description": "d", "aggregationDuration": "NONE"}, 201)
		if err != nil {
			t.Fatal(err)
		}
		arn := config["arn"].(string)
		rule, err := notifServe(ctx, e, "notifications", "us-east-1", "POST", "/event-rules", "", map[string]any{"notificationConfigurationArn": arn, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}, 201)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := notifServe(ctx, e, "notifications", "us-east-1", "POST", "/channels/associate/"+url.PathEscape(channel+"0"), "", map[string]any{"notificationConfigurationArn": arn}, 201); err != nil {
			t.Fatal(err)
		}
		if _, err := notifServe(ctx, e, "codecommit", "us-east-1", "POST", "/", "CodeCommit_20150413.CreateRepository", map[string]any{"repositoryName": "app"}, 200); err != nil {
			t.Fatal(err)
		}
		return prepared{e, arn, rule["arn"].(string)}
	}
	cases := map[string]func(ctx context.Context, p prepared) error{
		"CreateEventRule": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "POST", "/event-rules", "", map[string]any{"notificationConfigurationArn": p.config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}, 201)
			return err
		},
		"UpdateEventRule": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "PUT", "/event-rules/"+url.PathEscape(p.rule), "", map[string]any{"regions": []any{"ap-northeast-1"}, "eventPattern": `{"detail":{"event":["referenceCreated"]}}`}, 200)
			return err
		},
		"DeleteEventRule": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "DELETE", "/event-rules/"+url.PathEscape(p.rule), "", nil, 200)
			return err
		},
		"AssociateChannel": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "POST", "/channels/associate/"+url.PathEscape(channel), "", map[string]any{"notificationConfigurationArn": p.config}, 201)
			return err
		},
		"DisassociateChannel": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "POST", "/channels/disassociate/"+url.PathEscape(channel+"0"), "", map[string]any{"notificationConfigurationArn": p.config}, 200)
			return err
		},
		"DeleteNotificationConfiguration": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "notifications", "us-east-1", "DELETE", "/notification-configurations/"+url.PathEscape(p.config), "", nil, 200)
			return err
		},
		"CodeCommit change with a notification": func(ctx context.Context, p prepared) error {
			_, err := notifServe(ctx, p.e, "codecommit", "us-east-1", "POST", "/", "CodeCommit_20150413.PutFile",
				map[string]any{"repositoryName": "app", "branchName": "main", "filePath": "f", "fileContent": "eA==", "name": "n", "email": "a@example.invalid"}, 200)
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				p := prepare(t, db)
				return func(ctx context.Context) error { return run(ctx, p) }
			})
		})
	}
}

func TestUserNotificationsNotificationPagesAndDamagedPattern(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	rule := n.rule(config, []any{"us-east-1"}, "")["arn"].(string)
	n.git("us-east-1", "app", "CreateRepository", nil)
	commit := n.push("us-east-1", "app", "main", "")
	for range 2 {
		n.now = n.now.Add(time.Second)
		commit = n.push("us-east-1", "app", "main", commit)
	}
	page := n.call("us-east-1", "GET", "/notification-events?maxResults=2", nil, 200)
	first := page["notificationEvents"].([]any)
	if len(first) != 2 || !strings.HasSuffix(first[0].(map[string]any)["notificationEvent"].(map[string]any)["messageComponents"].(map[string]any)["headline"].(string), "main updated in app") {
		t.Fatal(page)
	}
	token := url.QueryEscape(page["nextToken"].(string))
	page = n.call("us-east-1", "GET", "/notification-events?maxResults=2&nextToken="+token, nil, 200)
	if rest := page["notificationEvents"].([]any); len(rest) != 1 || page["nextToken"] != nil ||
		rest[0].(map[string]any)["notificationEvent"].(map[string]any)["messageComponents"].(map[string]any)["headline"] != "CodeCommit branch main created in app" {
		t.Fatal(page)
	}
	// A token is bound to the filters and the Region of the list it came from.
	n.fail("GET", "/notification-events?source=aws.codecommit&nextToken="+token, nil, 400, "ValidationException")
	if r := n.in("ap-northeast-1", "notifications", "GET", "/notification-events?nextToken="+token, nil); r.status != 400 {
		t.Fatal(r.raw)
	}
	// A stored pattern that no longer parses fails the change instead of skipping the rule.
	if _, err := n.db.Exec("UPDATE aws_notifications_rules SET pattern='{' WHERE arn=?", rule); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"repositoryName": "app", "branchName": "main", "parentCommitId": commit, "filePath": "g", "fileContent": "eQ==", "name": "n", "email": "a@example.invalid"})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "CodeCommit_20150413.PutFile")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "codecommit", "us-east-1")
	if r := n.do(req); r.status != 500 {
		t.Fatal(r.raw)
	}
	if head := n.git("us-east-1", "app", "GetBranch", map[string]any{"branchName": "main"}).body["branch"].(map[string]any)["commitId"]; head != commit {
		t.Fatal("the branch moved although its notification failed", head)
	}
}

func TestUserNotificationsRuleRegionsDecideWhichChangesNotify(t *testing.T) {
	n := newNotifEnv(t)
	east, tokyo := n.config("east"), n.config("tokyo")
	n.rule(east, []any{"us-east-1"}, "")
	n.rule(tokyo, []any{"ap-northeast-1"}, "")
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.git("ap-northeast-1", "app", "CreateRepository", nil)
	n.push("ap-northeast-1", "app", "main", "")
	listed := n.events("ap-northeast-1", "")
	if len(listed) != 1 || listed[0].(map[string]any)["notificationConfigurationArn"] != tokyo {
		t.Fatalf("a us-east-1 rule matched a Tokyo change: %v", listed)
	}
	n.push("us-east-1", "app", "main", "")
	listed = n.events("us-east-1", "")
	if len(listed) != 1 || listed[0].(map[string]any)["notificationConfigurationArn"] != east {
		t.Fatalf("an ap-northeast-1 rule matched a us-east-1 change: %v", listed)
	}
}

func TestUserNotificationsDenialPrecedesLookupOfMissingResources(t *testing.T) {
	n := newNotifEnv(t)
	config := "arn:aws:notifications::000000000000:configuration/000000000000000000000000000"
	rule := config + "/rule/000000000000000000000000000"
	event := "arn:aws:notifications:us-east-1:000000000000:configuration/000000000000000000000000000/event/000000000000000000000000000"
	channel := url.PathEscape("arn:aws:consoleapp:us-east-1:000000000000:destination/a")
	cases := []struct {
		method, path string
		body         any
	}{
		{"GET", "/notification-configurations/" + url.PathEscape(config), nil},
		{"PUT", "/notification-configurations/" + url.PathEscape(config), map[string]any{"description": "x"}},
		{"DELETE", "/notification-configurations/" + url.PathEscape(config), nil},
		{"GET", "/notification-configurations", nil},
		{"POST", "/notification-configurations", map[string]any{"name": "a", "description": "d", "aggregationDuration": "NONE"}},
		{"POST", "/event-rules", map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": []any{"us-east-1"}}},
		{"GET", "/event-rules/" + url.PathEscape(rule), nil},
		{"PUT", "/event-rules/" + url.PathEscape(rule), map[string]any{"regions": []any{"us-east-1"}}},
		{"DELETE", "/event-rules/" + url.PathEscape(rule), nil},
		{"GET", "/event-rules?notificationConfigurationArn=" + url.QueryEscape(config), nil},
		{"POST", "/channels/associate/" + channel, map[string]any{"notificationConfigurationArn": config}},
		{"POST", "/channels/disassociate/" + channel, map[string]any{"notificationConfigurationArn": config}},
		{"GET", "/channels?notificationConfigurationArn=" + url.QueryEscape(config), nil},
		{"GET", "/notification-events/" + url.PathEscape(event), nil},
		{"GET", "/notification-events", nil},
		{"POST", "/tags/" + url.PathEscape(config), map[string]any{"tags": map[string]any{"a": "b"}}},
		{"DELETE", "/tags/" + url.PathEscape(config) + "?tagKeys=a", nil},
		{"GET", "/tags/" + url.PathEscape(config), nil},
	}
	if len(cases) != len(userNotifications.Ops) {
		t.Fatalf("%d cases for %d bound operations", len(cases), len(userNotifications.Ops))
	}
	n.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	for _, c := range cases {
		r := n.in("us-east-1", "notifications", c.method, c.path, c.body)
		if r.status != 403 || r.code() != "AccessDeniedException" || strings.Contains(r.raw, "resourceId") {
			t.Fatalf("%s %s: %d %s", c.method, c.path, r.status, r.raw)
		}
	}
}

func TestUserNotificationsRegionsNamesErrorMembersAndHeadlineBound(t *testing.T) {
	n := newNotifEnv(t)
	config := n.config("ops")
	if dup := n.config("ops"); dup == config {
		t.Fatal("a second configuration with the same name reused the ARN")
	}
	body := func(regions ...any) map[string]any {
		return map[string]any{"notificationConfigurationArn": config, "source": "aws.codecommit", "eventType": notifRepoChange, "regions": regions}
	}
	n.fail("POST", "/event-rules", body("us-east-1", "us-east-1"), 400, "ValidationException")
	n.fail("POST", "/event-rules", body("us-east-1", "xx-fake-9"), 400, "ValidationException")
	rule := n.rule(config, []any{"us-east-1", "ap-east-2"}, "")["arn"].(string)
	n.fail("PUT", "/event-rules/"+url.PathEscape(rule), map[string]any{"regions": []any{"eu-west-1", "eu-west-1"}}, 400, "ValidationException")
	if got := n.call("us-east-1", "GET", "/event-rules/"+url.PathEscape(rule), nil, 200)["regions"]; !reflect.DeepEqual(got, []any{"us-east-1", "ap-east-2"}) {
		t.Fatal(got)
	}
	missing := "arn:aws:notifications::000000000000:configuration/000000000000000000000000000"
	for path, want := range map[string]map[string]any{
		"/notification-configurations/" + url.PathEscape(missing):                     {"resourceId": missing},
		"/event-rules/" + url.PathEscape(missing+"/rule/000000000000000000000000000"): {"resourceId": missing + "/rule/000000000000000000000000000"},
		"/tags/" + url.PathEscape(missing):                                            {"resourceId": missing},
	} {
		r := n.in("us-east-1", "notifications", "GET", path, nil)
		if _, typed := r.body["resourceType"]; r.status != 404 || r.body["resourceId"] != want["resourceId"] || typed {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
	for range 9 {
		n.rule(config, []any{"us-east-1"}, "")
	}
	r := n.in("us-east-1", "notifications", "POST", "/event-rules", body("us-east-1"))
	if r.status != 402 || r.body["resourceType"] != "EventRule" || r.body["resourceId"] != config {
		t.Fatal(r.raw)
	}
	for i := range 48 {
		n.config(fmt.Sprintf("c%d", i))
	}
	if r := n.in("us-east-1", "notifications", "POST", "/notification-configurations", map[string]any{"name": "x", "description": "d", "aggregationDuration": "NONE"}); r.status != 402 || r.body["resourceType"] != "NotificationConfiguration" || r.body["resourceId"] != nil {
		t.Fatal(r.raw)
	}
	// The headline stays within the 256 characters ListNotificationEvents allows.
	long := strings.Repeat("b", 250)
	n.git("us-east-1", "app", "CreateRepository", nil)
	n.push("us-east-1", "app", long, "")
	headline := n.events("us-east-1", "")[0].(map[string]any)["notificationEvent"].(map[string]any)["messageComponents"].(map[string]any)["headline"].(string)
	if len([]rune(headline)) != 256 || !strings.HasPrefix(headline, "CodeCommit branch "+long[:200]) || !strings.HasSuffix(headline, "...") {
		t.Fatal(len(headline), headline)
	}
	if got := notifBound("short", 256); got != "short" {
		t.Fatal(got)
	}
}
