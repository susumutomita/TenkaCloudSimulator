package catalog

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func (l *chimeLab) appInstance(name string) string {
	l.t.Helper()
	r := l.call("POST", "/app-instances", map[string]any{"Name": name, "ClientRequestToken": "token-" + name})
	expect(l.t, r, 201, "")
	return str(r.body["AppInstanceArn"])
}

func (l *chimeLab) user(instance, id string) string {
	l.t.Helper()
	r := l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": instance, "AppInstanceUserId": id, "Name": "User " + id, "ClientRequestToken": "token-" + id})
	expect(l.t, r, 201, "")
	return str(r.body["AppInstanceUserArn"])
}

func (l *chimeLab) channel(bearer, instance, name string, extra map[string]any) string {
	l.t.Helper()
	token := strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, name)
	in := map[string]any{"AppInstanceArn": instance, "Name": name, "ClientRequestToken": "token-" + token}
	for k, v := range extra {
		in[k] = v
	}
	r := l.in("us-east-1", "POST", "/channels", bearer, in)
	expect(l.t, r, 201, "")
	return str(r.body["ChannelArn"])
}

// chimeEpoch is the rest-json wire form of t: epoch seconds with milliseconds.
func chimeEpoch(t time.Time) string { return fmt.Sprintf("%d.%03d", t.Unix(), t.Nanosecond()/1e6) }

func chimeEsc(arn string) string { return url.PathEscape(arn) }

func TestChimeAppInstanceUsersLifecycle(t *testing.T) {
	l := newChimeLab(t)
	l.now = time.Date(2026, 12, 13, 1, 2, 3, 456_000_000, time.UTC)
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	if alice != app+"/user/alice" {
		t.Fatal(alice)
	}
	// The same request repeats; another request with the same ID conflicts.
	expect(t, l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "alice", "Name": "User alice", "ClientRequestToken": "token-alice"}), 201, "")
	expect(t, l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "alice", "Name": "Other", "ClientRequestToken": "token-x"}), 409, "ConflictException")
	got := l.call("GET", "/app-instance-users/"+chimeEsc(alice), nil)
	expect(t, got, 200, "")
	user := got.body["AppInstanceUser"].(map[string]any)
	if user["Name"] != "User alice" || fmt.Sprint(user["CreatedTimestamp"]) != chimeEpoch(l.now) {
		t.Fatalf("user %v", user)
	}
	for _, id := range []string{"bob", "carol"} {
		l.user(app, id)
	}
	page := l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(app)+"&max-results=2", nil)
	expect(t, page, 200, "")
	if len(items(t, page, "AppInstanceUsers")) != 2 || page.body["NextToken"] == nil {
		t.Fatal(page.raw)
	}
	rest := l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(app)+"&max-results=2&next-token="+chimeEsc(str(page.body["NextToken"])), nil)
	if list := items(t, rest, "AppInstanceUsers"); len(list) != 1 || list[0].(map[string]any)["Name"] != "User carol" || rest.body["NextToken"] != nil {
		t.Fatal(rest.raw)
	}
	expect(t, l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(app)+"&next-token=x", nil), 400, "BadRequestException")
	expect(t, l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "meta", "Name": "Meta", "Metadata": "md", "ClientRequestToken": "token-meta"}), 201, "")
	if list := items(t, l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(app), nil), "AppInstanceUsers"); len(list) != 4 || list[3].(map[string]any)["Metadata"] != "md" {
		t.Fatalf("users %v", list)
	}
	expect(t, l.call("DELETE", "/app-instance-users/"+chimeEsc(app+"/user/meta"), nil), 204, "")
	// Refusals change nothing.
	for name, in := range map[string]map[string]any{
		"tags":       {"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"expiration": {"ExpirationSettings": map[string]any{"ExpirationDays": 1, "ExpirationCriterion": "CREATED_TIMESTAMP"}},
		"metadata":   {"Metadata": strings.Repeat("あ", 342)},
		"nul":        {"Metadata": "a\x00"},
		"control":    {"Name": "a\x01b"},
	} {
		input := map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "dave", "Name": "Dave", "ClientRequestToken": "token-dave"}
		for k, v := range in {
			input[k] = v
		}
		if r := l.call("POST", "/app-instance-users", input); r.status != 400 || r.code() != "BadRequestException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	missingApp := "arn:aws:chime:us-east-1:000000000000:app-instance/missing"
	expect(t, l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": missingApp, "AppInstanceUserId": "dave", "Name": "Dave", "ClientRequestToken": "token-dave"}), 400, "BadRequestException")
	expect(t, l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(missingApp), nil), 400, "BadRequestException")
	if chimeCount(t, l.harness, "aws_chime_app_users") != 3 {
		t.Fatal("a refused create stored a user")
	}
	// Another Region does not see the user.
	expect(t, l.in("ap-northeast-1", "GET", "/app-instance-users/"+chimeEsc(alice), "", nil), 400, "BadRequestException")
	expect(t, l.call("DELETE", "/app-instance-users/"+chimeEsc(alice), nil), 204, "")
	expect(t, l.call("GET", "/app-instance-users/"+chimeEsc(alice), nil), 400, "BadRequestException")
	expect(t, l.call("DELETE", "/app-instance-users/"+chimeEsc(alice), nil), 400, "BadRequestException")
	// Deleting the app instance removes its users.
	expect(t, l.call("DELETE", "/app-instances/"+chimeEsc(app), nil), 204, "")
	if chimeCount(t, l.harness, "aws_chime_app_users") != 0 {
		t.Fatal("users outlived their app instance")
	}
}

func TestChimeAppInstanceUsersAuthorization(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	for _, tc := range []struct{ action, method, path, resource string }{
		{"CreateAppInstanceUser", "POST", "/app-instance-users", "*"},
		{"DescribeAppInstanceUser", "GET", "/app-instance-users/" + chimeEsc(alice), alice},
		{"ListAppInstanceUsers", "GET", "/app-instance-users?app-instance-arn=" + chimeEsc(app), app + "/user/*"},
		{"DeleteAppInstanceUser", "DELETE", "/app-instance-users/" + chimeEsc(alice), alice},
	} {
		l.policy.deny = map[string]bool{"chime:" + tc.action + " " + tc.resource: true}
		var in any
		if tc.method == "POST" {
			in = map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "bob", "Name": "Bob", "ClientRequestToken": "token-bob"}
		}
		// The identity model answers denials with AccessDeniedException, as its app instance operations do.
		if r := l.call(tc.method, tc.path, in); r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Errorf("%s: %d %s", tc.action, r.status, r.raw)
		}
	}
	l.policy.deny = map[string]bool{}
	if chimeCount(t, l.harness, "aws_chime_app_users") != 1 {
		t.Fatal("denied requests changed users")
	}
}

func TestChimeChannelLifecycleAndRoles(t *testing.T) {
	l := newChimeLab(t)
	l.now = time.Date(2026, 12, 13, 1, 2, 3, 456_000_000, time.UTC)
	app := l.appInstance("app")
	alice, bob, carol, dave := l.user(app, "alice"), l.user(app, "bob"), l.user(app, "carol"), l.user(app, "dave")
	open := l.channel(alice, app, "open", map[string]any{"MemberArns": []any{bob, bob}, "Metadata": "m", "ChannelId": "general"})
	if open != app+"/channel/general" {
		t.Fatal(open)
	}
	// A repeated request returns the same channel; a taken ID conflicts.
	if again := l.channel(alice, app, "open", map[string]any{"MemberArns": []any{bob, bob}, "Metadata": "m", "ChannelId": "general"}); again != open {
		t.Fatal(again)
	}
	expect(t, l.in("us-east-1", "POST", "/channels", alice, map[string]any{"AppInstanceArn": app, "Name": "x", "ClientRequestToken": "other", "ChannelId": "general"}), 409, "ConflictException")
	described := l.in("us-east-1", "GET", "/channels/"+chimeEsc(open), carol, nil)
	expect(t, described, 200, "")
	ch := described.body["Channel"].(map[string]any)
	if ch["Mode"] != "UNRESTRICTED" || ch["Privacy"] != "PUBLIC" || ch["Metadata"] != "m" || ch["CreatedBy"].(map[string]any)["Name"] != "User alice" {
		t.Fatalf("channel %v", ch)
	}
	if fmt.Sprint(ch["CreatedTimestamp"]) != chimeEpoch(l.now) {
		t.Fatalf("timestamp wire %v", ch["CreatedTimestamp"])
	}
	// UNRESTRICTED: a member adds others, a non-member cannot even join.
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", carol, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 403, "ForbiddenException")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", bob, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 201, "")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", bob, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 409, "ConflictException")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", bob, map[string]any{"MemberArn": dave, "Type": "HIDDEN"}), 403, "ForbiddenException")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", alice, map[string]any{"MemberArn": dave, "Type": "HIDDEN"}), 201, "")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(open)+"/memberships", alice, map[string]any{"MemberArn": app + "/user/nobody", "Type": "DEFAULT"}), 404, "NotFoundException")
	list := l.in("us-east-1", "GET", "/channels/"+chimeEsc(open)+"/memberships?max-results=1", dave, nil)
	expect(t, list, 200, "")
	next := str(list.body["NextToken"])
	second := l.in("us-east-1", "GET", "/channels/"+chimeEsc(open)+"/memberships?max-results=1&next-token="+chimeEsc(next), dave, nil)
	if len(items(t, list, "ChannelMemberships")) != 1 || len(items(t, second, "ChannelMemberships")) != 1 || second.body["NextToken"] != nil {
		t.Fatalf("pages %s %s", list.raw, second.raw)
	}
	hidden := items(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(open)+"/memberships?type=HIDDEN", bob, nil), "ChannelMemberships")
	if len(hidden) != 1 || hidden[0].(map[string]any)["Member"].(map[string]any)["Arn"] != dave {
		t.Fatalf("hidden %v", hidden)
	}
	m := l.in("us-east-1", "GET", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(carol), alice, nil)
	expect(t, m, 200, "")
	if m.body["ChannelMembership"].(map[string]any)["InvitedBy"].(map[string]any)["Arn"] != bob {
		t.Fatal(m.raw)
	}
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(alice), bob, nil), 404, "NotFoundException")
	// Members leave by themselves; only the moderator removes others.
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(carol), bob, nil), 403, "ForbiddenException")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(carol), carol, nil), 204, "")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(dave), alice, nil), 204, "")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(open)+"/memberships/"+chimeEsc(dave), alice, nil), 400, "BadRequestException")

	// RESTRICTED PRIVATE: only the moderator adds; outsiders see nothing.
	private := l.channel(alice, app, "private", map[string]any{"Mode": "RESTRICTED", "Privacy": "PRIVATE", "MemberArns": []any{bob}})
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(private)+"/memberships", bob, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 403, "ForbiddenException")
	// Outsiders get the same answer as for a channel that does not exist.
	for _, path := range []string{"/channels/" + chimeEsc(private), "/channels/" + chimeEsc(app+"/channel/absent")} {
		expect(t, l.in("us-east-1", "GET", path, carol, nil), 400, "BadRequestException")
		expect(t, l.in("us-east-1", "GET", path+"/memberships", carol, nil), 400, "BadRequestException")
		expect(t, l.in("us-east-1", "GET", path+"/memberships/"+chimeEsc(bob), carol, nil), 404, "NotFoundException")
		expect(t, l.in("us-east-1", "POST", path+"/memberships", carol, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 404, "NotFoundException")
	}
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(private), bob, nil), 200, "")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(private)+"/memberships", alice, map[string]any{"MemberArn": carol, "Type": "DEFAULT"}), 201, "")
	listed := items(t, l.in("us-east-1", "GET", "/channels?app-instance-arn="+chimeEsc(app), dave, nil), "Channels")
	if len(listed) != 1 || listed[0].(map[string]any)["ChannelArn"] != open {
		t.Fatalf("ListChannels %v", listed)
	}
	expect(t, l.in("us-east-1", "GET", "/channels?app-instance-arn="+chimeEsc(app)+"&privacy=PRIVATE", alice, nil), 403, "ForbiddenException")
	secondChannel := l.channel(carol, app, "second", nil)
	first := l.in("us-east-1", "GET", "/channels?app-instance-arn="+chimeEsc(app)+"&max-results=1", dave, nil)
	expect(t, first, 200, "")
	pageTwo := l.in("us-east-1", "GET", "/channels?app-instance-arn="+chimeEsc(app)+"&max-results=1&next-token="+chimeEsc(str(first.body["NextToken"])), dave, nil)
	if expect(t, pageTwo, 200, ""); len(items(t, pageTwo, "Channels")) != 1 || items(t, pageTwo, "Channels")[0].(map[string]any)["ChannelArn"] != secondChannel || pageTwo.body["NextToken"] != nil {
		t.Fatal(pageTwo.raw)
	}
	expect(t, l.in("us-east-1", "GET", "/channels?app-instance-arn="+chimeEsc(app)+"&next-token=bad", dave, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(private), bob, nil), 403, "ForbiddenException")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(private), alice, nil), 204, "")
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(private), alice, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(private)+"/memberships/"+chimeEsc(bob), alice, nil), 404, "NotFoundException")
	var left int
	l.db.QueryRow("SELECT count(*) FROM aws_chime_memberships WHERE channel=?", private).Scan(&left)
	if left != 0 {
		t.Fatal("deleting a channel left memberships")
	}
	// Deleting a user removes its memberships; the channel keeps CreatedBy.
	expect(t, l.call("DELETE", "/app-instance-users/"+chimeEsc(alice), nil), 204, "")
	after := l.in("us-east-1", "GET", "/channels/"+chimeEsc(open), bob, nil).body["Channel"].(map[string]any)["CreatedBy"].(map[string]any)
	if after["Arn"] != alice || after["Name"] != nil {
		t.Fatalf("creator after delete %v", after)
	}
	// Deleting the app instance removes everything under it.
	expect(t, l.call("DELETE", "/app-instances/"+chimeEsc(app), nil), 204, "")
	for _, table := range []string{"aws_chime_app_users", "aws_chime_channels", "aws_chime_memberships"} {
		if chimeCount(t, l.harness, table) != 0 {
			t.Fatalf("%s outlived its app instance", table)
		}
	}
}

func TestChimeChannelBearerAndRefusals(t *testing.T) {
	l := newChimeLab(t)
	app, other := l.appInstance("app"), l.appInstance("other")
	alice, stranger := l.user(app, "alice"), l.user(other, "stranger")
	ch := l.channel(alice, app, "c1", nil)
	for name, tc := range map[string]struct {
		method, path, bearer string
		in                   any
	}{
		"foreign bearer":  {"GET", "/channels/" + chimeEsc(ch), stranger, nil},
		"missing bearer":  {"GET", "/channels/" + chimeEsc(ch), app + "/user/ghost", nil},
		"bot bearer":      {"GET", "/channels/" + chimeEsc(ch), app + "/bot/b1", nil},
		"foreign create":  {"POST", "/channels", stranger, map[string]any{"AppInstanceArn": app, "Name": "x", "ClientRequestToken": "zz"}},
		"foreign list":    {"GET", "/channels?app-instance-arn=" + chimeEsc(app), stranger, nil},
		"foreign members": {"GET", "/channels/" + chimeEsc(ch) + "/memberships", stranger, nil},
	} {
		if r := l.in("us-east-1", tc.method, tc.path, tc.bearer, tc.in); r.status != 403 || r.code() != "ForbiddenException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for name, extra := range map[string]map[string]any{
		"tags":       {"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"elastic":    {"ElasticChannelConfiguration": map[string]any{"MaximumSubChannels": 2, "TargetMembershipsPerSubChannel": 2, "MinimumMembershipPercentage": 1}},
		"expiration": {"ExpirationSettings": map[string]any{"ExpirationDays": 1, "ExpirationCriterion": "CREATED_TIMESTAMP"}},
		"moderators": {"ModeratorArns": []any{alice}},
		"name nul":   {"Name": "a\x00b"},
		"name del":   {"Name": "a\x7fb"},
		"metadata":   {"Metadata": strings.Repeat("é", 513)},
		"member":     {"MemberArns": []any{stranger}},
	} {
		in := map[string]any{"AppInstanceArn": app, "Name": "refused", "ClientRequestToken": "refused"}
		for k, v := range extra {
			in[k] = v
		}
		r := l.in("us-east-1", "POST", "/channels", alice, in)
		if r.status != 400 && r.status != 404 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(ch)+"/memberships", alice, map[string]any{"MemberArn": alice, "Type": "DEFAULT", "SubChannelId": "s1"}), 400, "BadRequestException")
	if chimeCount(t, l.harness, "aws_chime_channels") != 1 || chimeCount(t, l.harness, "aws_chime_memberships") != 0 {
		t.Fatal("refusals stored rows")
	}
	// Name accepts the documented tab, newline and non-ASCII characters.
	l.channel(alice, app, "tab\tnew\nline é", nil)
	expect(t, l.in("us-east-1", "POST", "/channels", alice, map[string]any{"AppInstanceArn": "arn:aws:chime:us-east-1:000000000000:app-instance/none", "Name": "x", "ClientRequestToken": "zz"}), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc("arn:aws:chime:ap-northeast-1:000000000000:app-instance/x/channel/y"), alice, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(app+"/channel/a/b"), alice, nil), 400, "BadRequestException")
	// The messaging API answers only in Regions with an endpoint.
	expect(t, l.in("ap-northeast-1", "GET", "/channels/"+chimeEsc(ch), alice, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(ch)+"/messages", alice, nil), 501, "UnknownOperationException")
	expect(t, l.in("us-east-1", "PUT", "/channels/"+chimeEsc(ch), alice, map[string]any{"Name": "x"}), 501, "UnknownOperationException")
}

func TestChimeChannelAuthorization(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	ch := l.channel(alice, app, "c1", nil)
	for _, tc := range []struct {
		action, method, path, resource string
		in                             any
	}{
		{"CreateChannel", "POST", "/channels", alice, map[string]any{"AppInstanceArn": app, "Name": "x", "ClientRequestToken": "zz"}},
		{"ListChannels", "GET", "/channels?app-instance-arn=" + chimeEsc(app), alice, nil},
		{"DescribeChannel", "GET", "/channels/" + chimeEsc(ch), alice, nil},
		{"DescribeChannel", "GET", "/channels/" + chimeEsc(ch), ch, nil},
		{"DeleteChannel", "DELETE", "/channels/" + chimeEsc(ch), ch, nil},
		{"CreateChannelMembership", "POST", "/channels/" + chimeEsc(ch) + "/memberships", ch, map[string]any{"MemberArn": alice, "Type": "DEFAULT"}},
		{"ListChannelMemberships", "GET", "/channels/" + chimeEsc(ch) + "/memberships", alice, nil},
	} {
		l.policy.deny = map[string]bool{"chime:" + tc.action + " " + tc.resource: true}
		r := l.in("us-east-1", tc.method, tc.path, alice, tc.in)
		if r.status != 403 || r.code() != "ForbiddenException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Errorf("%s on %s: %d %s", tc.action, tc.resource, r.status, r.raw)
		}
	}
	l.policy.deny = map[string]bool{}
	l.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "chime:DeleteChannel" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(ch), alice, nil), 403, "ForbiddenException")
	l.engine.cfg.Authorize = l.policy.authorize
	if chimeCount(t, l.harness, "aws_chime_channels") != 1 || chimeCount(t, l.harness, "aws_chime_memberships") != 0 {
		t.Fatal("denied requests changed state")
	}
	// A denial on a missing channel answers like one on an existing channel.
	missing := app + "/channel/none"
	l.policy.deny = map[string]bool{"chime:DescribeChannel": true}
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(missing), alice, nil), 403, "ForbiddenException")
}

func TestChimeMessagingSurvivesRestartAndLegacyRows(t *testing.T) {
	l := newChimeLab(t)
	// An app instance row exactly as the previous generic identity model stored it.
	legacy := "arn:aws:chime:us-east-1:000000000000:app-instance/0b9c1f5e-6a4c-4a73-9a76-1c3cdbd0b1aa"
	inject(t, l.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('chime-sdk-identity','us-east-1','appInstance','','0b9c1f5e-6a4c-4a73-9a76-1c3cdbd0b1aa','legacy','`+legacy+`','{"AppInstanceArn":"`+legacy+`","CreatedTimestamp":"2026-11-01T00:00:00Z","LastUpdatedTimestamp":"2026-11-01T00:00:00Z","Name":"legacy"}','{}',99,1)`)
	user := l.user(legacy, "old")
	ch := l.channel(user, legacy, "kept", nil)
	engine, err := New(l.db, l.engine.cfg, []*Service{chimeVoice, chimeIdentity, chimeMeetingsService, chimeMessagingService})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(ch), user, nil), 200, "")
	expect(t, l.call("GET", "/app-instances/"+chimeEsc(legacy), nil), 200, "")
	if len(items(t, l.call("GET", "/app-instance-users?app-instance-arn="+chimeEsc(legacy), nil), "AppInstanceUsers")) != 1 {
		t.Fatal("user lost on restart")
	}
	// An update of the app instance keeps its users and channels.
	expect(t, l.call("PUT", "/app-instances/"+chimeEsc(legacy), map[string]any{"Name": "renamed", "Metadata": "x"}), 200, "")
	if chimeCount(t, l.harness, "aws_chime_channels") != 1 || chimeCount(t, l.harness, "aws_chime_app_users") != 1 {
		t.Fatal("an app instance update dropped its children")
	}
}

func TestChimeConcurrentMembershipsNeverFail(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	mod := l.user(app, "mod")
	var users []string
	for i := range 6 {
		users = append(users, l.user(app, fmt.Sprintf("u%d", i)))
	}
	ch := l.channel(mod, app, "busy", nil)
	var wg sync.WaitGroup
	statuses := make(chan int, 24)
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- l.in("us-east-1", "POST", "/channels/"+chimeEsc(ch)+"/memberships", mod, map[string]any{"MemberArn": users[i%6], "Type": "DEFAULT"}).status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 201 && s != 409 {
			t.Fatalf("concurrent membership answered %d", s)
		}
	}
	if chimeCount(t, l.harness, "aws_chime_memberships") != 6 {
		t.Fatal("membership count")
	}
}

func TestChimeDocumentedMessagingQuotas(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	mod := l.user(app, "mod")
	ch := l.channel(mod, app, "full", nil)
	// Fill the channel to the documented 10,000 memberships per channel.
	inject(t, l.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO aws_chime_app_users(arn,app_instance,region,name,token,fingerprint,created_ms,updated_ms) SELECT '`+app+`/user/f'||i,'`+app+`','us-east-1','f','t','x',0,0 FROM n`,
		`INSERT INTO aws_chime_memberships(channel,member,type,invited_by,created_ms,updated_ms) SELECT '`+ch+`',arn,'DEFAULT','`+mod+`',0,0 FROM aws_chime_app_users WHERE arn LIKE '%/user/f%'`)
	extra := l.user(app, "extra")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(ch)+"/memberships", mod, map[string]any{"MemberArn": extra, "Type": "DEFAULT"}), 400, "ResourceLimitExceededException")
	// Fill the app instance to the documented 100,000 users.
	inject(t, l.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<89998)
		INSERT INTO aws_chime_app_users(arn,app_instance,region,name,token,fingerprint,created_ms,updated_ms) SELECT '`+app+`/user/g'||i,'`+app+`','us-east-1','g','t','x',0,0 FROM n`)
	if chimeCount(t, l.harness, "aws_chime_app_users") != chimeUsersPerInstance {
		t.Fatal("fill count")
	}
	expect(t, l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "over", "Name": "Over", "ClientRequestToken": "token-over"}), 400, "ResourceLimitExceededException")
}

func TestChimeRecreatedUserIsNotModeratorAndTokensBindParameters(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice, bob := l.user(app, "alice"), l.user(app, "bob")
	private := l.channel(alice, app, "secret", map[string]any{"Privacy": "PRIVATE", "Mode": "RESTRICTED", "MemberArns": []any{bob}})
	expect(t, l.call("DELETE", "/app-instance-users/"+chimeEsc(alice), nil), 204, "")
	again := l.user(app, "alice")
	if again != alice {
		t.Fatal(again)
	}
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(private), alice, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "DELETE", "/channels/"+chimeEsc(private), alice, nil), 400, "BadRequestException")
	expect(t, l.in("us-east-1", "POST", "/channels/"+chimeEsc(private)+"/memberships", bob, map[string]any{"MemberArn": alice, "Type": "DEFAULT"}), 403, "ForbiddenException")
	if chimeCount(t, l.harness, "aws_chime_channels") != 1 {
		t.Fatal("a recreated user deleted the channel")
	}
	// A token reused with other parameters is refused and creates nothing.
	in := map[string]any{"AppInstanceArn": app, "Name": "one", "ClientRequestToken": "same-token"}
	expect(t, l.in("us-east-1", "POST", "/channels", bob, in), 201, "")
	in["Name"] = "two"
	expect(t, l.in("us-east-1", "POST", "/channels", bob, in), 400, "BadRequestException")
	if chimeCount(t, l.harness, "aws_chime_channels") != 2 {
		t.Fatal("token reuse created a channel")
	}
}

// TestChimeCreateChannelMembersNeedCreateChannelMembership checks the
// dependent action that the service authorization reference lists for
// CreateChannel: chime:CreateChannelMembership, evaluated on the bearer and
// the new channel's ARN before any write when MemberArns is sent.
func TestChimeCreateChannelMembersNeedCreateChannelMembership(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice, bob := l.user(app, "alice"), l.user(app, "bob")
	create := func(token string, extra map[string]any) reply {
		in := map[string]any{"AppInstanceArn": app, "Name": "c-" + token, "ClientRequestToken": "token-" + token}
		for k, v := range extra {
			in[k] = v
		}
		return l.in("us-east-1", "POST", "/channels", alice, in)
	}
	members := map[string]any{"MemberArns": []any{bob}}
	// Explicit deny on the action, on the bearer and on the named channel.
	for _, deny := range []string{"chime:CreateChannelMembership", "chime:CreateChannelMembership " + alice, "chime:CreateChannelMembership " + app + "/channel/named"} {
		l.policy.deny = map[string]bool{deny: true}
		r := create("denied", map[string]any{"MemberArns": []any{bob}, "ChannelId": "named"})
		if r.status != 403 || r.code() != "ForbiddenException" || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Fatalf("deny %s: %d %s", deny, r.status, r.raw)
		}
	}
	// Implicit deny.
	l.policy.deny = map[string]bool{}
	l.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "chime:CreateChannelMembership" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, create("implicit", members), 403, "ForbiddenException")
	// Without MemberArns the dependent action is not needed.
	expect(t, create("plain", nil), 201, "")
	l.engine.cfg.Authorize = l.policy.authorize
	if chimeCount(t, l.harness, "aws_chime_channels") != 1 || chimeCount(t, l.harness, "aws_chime_memberships") != 0 {
		t.Fatal("denied requests changed state")
	}
	// Allowed: the members join in the same request.
	l.policy.calls = nil
	r := create("allowed", map[string]any{"MemberArns": []any{bob}, "ChannelId": "allowed"})
	expect(t, r, 201, "")
	if want := "simulator-admin chime:CreateChannelMembership " + app + "/channel/allowed"; !slices.Contains(l.policy.calls, want) {
		t.Fatalf("calls %v", l.policy.calls)
	}
	if chimeCount(t, l.harness, "aws_chime_memberships") != 1 {
		t.Fatal("member not added")
	}
	// The members that need the other dependent actions are refused before
	// authorization.
	l.policy.calls = nil
	for _, member := range []map[string]any{{"ModeratorArns": []any{bob}}, {"ExpirationSettings": map[string]any{"ExpirationDays": 1, "ExpirationCriterion": "CREATED_TIMESTAMP"}}, {"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}} {
		expect(t, create("refused", member), 400, "BadRequestException")
	}
	if len(l.policy.calls) != 0 {
		t.Fatalf("refused members reached authorization: %v", l.policy.calls)
	}
}

// TestChimeMessagingRegionGate refuses an otherwise valid messaging request
// signed for a Region the simulator serves but messaging does not.
func TestChimeMessagingRegionGate(t *testing.T) {
	l := newChimeLab(t)
	l.engine.cfg.Regions = append(l.engine.cfg.Regions, "us-west-2", "eu-central-1")
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	for _, region := range []string{"ap-northeast-1", "us-west-2"} {
		r := l.in(region, "GET", "/channels?app-instance-arn="+chimeEsc(app), alice, nil)
		if r.status != 400 || r.code() != "BadRequestException" || !strings.Contains(r.raw, "messaging has no endpoint in "+region) {
			t.Fatalf("%s: %d %s", region, r.status, r.raw)
		}
	}
	r := l.in("eu-central-1", "GET", "/channels?app-instance-arn="+chimeEsc(app), alice, nil)
	if strings.Contains(r.raw, "has no endpoint") {
		t.Fatalf("eu-central-1 refused: %s", r.raw)
	}
}

func TestChimeListChannelsStaysInRequestRegion(t *testing.T) {
	l := newChimeLab(t)
	l.engine.cfg.Regions = append(l.engine.cfg.Regions, "eu-central-1")
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	channel := l.channel(alice, app, "general", nil)
	path := "/channels?app-instance-arn=" + chimeEsc(app)
	// Both Regions serve messaging, but only one owns this app and bearer.
	expect(t, l.in("eu-central-1", "GET", path, alice, nil), 403, "ForbiddenException")
	local := l.in("us-east-1", "GET", path, alice, nil)
	expect(t, local, 200, "")
	if channels := items(t, local, "Channels"); len(channels) != 1 || channels[0].(map[string]any)["ChannelArn"] != channel {
		t.Fatal("the channel must remain visible in its own Region")
	}
}

// TestChimeMessagingReadFaults hides each messaging table and checks that
// every read and write that needs it answers HTTP 500 without a change.
func TestChimeMessagingReadFaults(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice, bob := l.user(app, "alice"), l.user(app, "bob")
	ch := l.channel(alice, app, "c1", map[string]any{"MemberArns": []any{bob}})
	expect(t, l.in("us-east-1", "GET", "/channels/"+chimeEsc(ch)+"/memberships?next-token=bad", alice, nil), 400, "BadRequestException")
	calls := []struct{ method, path, bearer string }{
		{"POST", "/app-instance-users", ""},
		{"GET", "/app-instance-users/" + chimeEsc(alice), ""},
		{"GET", "/app-instance-users?app-instance-arn=" + chimeEsc(app), ""},
		{"POST", "/channels", alice},
		{"GET", "/channels/" + chimeEsc(ch), alice},
		{"GET", "/channels?app-instance-arn=" + chimeEsc(app), alice},
		{"GET", "/channels/" + chimeEsc(ch) + "/memberships", alice},
		{"GET", "/channels/" + chimeEsc(ch) + "/memberships/" + chimeEsc(bob), alice},
		{"POST", "/channels/" + chimeEsc(ch) + "/memberships", alice},
		{"DELETE", "/channels/" + chimeEsc(ch) + "/memberships/" + chimeEsc(bob), alice},
	}
	inputs := map[string]any{
		"/app-instance-users": map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "carol", "Name": "Carol", "ClientRequestToken": "token-carol"},
		"/channels":           map[string]any{"AppInstanceArn": app, "Name": "c2", "ClientRequestToken": "token-c2"},
		"/channels/" + chimeEsc(ch) + "/memberships": map[string]any{"MemberArn": alice, "Type": "DEFAULT"},
	}
	// Each table is needed by the calls from this index on.
	for _, hidden := range []struct {
		table string
		from  int
	}{{"aws_chime_app_users", 0}, {"aws_chime_channels", 3}, {"aws_chime_memberships", 6}} {
		table := hidden.table
		if _, err := l.db.Exec("ALTER TABLE " + table + " RENAME TO " + table + "_hidden"); err != nil {
			t.Fatal(err)
		}
		for _, call := range calls[hidden.from:] {
			var in any
			if call.method == "POST" {
				in = inputs[strings.SplitN(call.path, "?", 2)[0]]
			}
			r := l.in("us-east-1", call.method, call.path, call.bearer, in)
			if r.status != 500 {
				t.Errorf("%s %s without %s: %d %s", call.method, call.path, table, r.status, r.raw)
			}
		}
		if _, err := l.db.Exec("ALTER TABLE " + table + "_hidden RENAME TO " + table); err != nil {
			t.Fatal(err)
		}
	}
	if chimeCount(t, l.harness, "aws_chime_app_users") != 2 || chimeCount(t, l.harness, "aws_chime_channels") != 1 || chimeCount(t, l.harness, "aws_chime_memberships") != 1 {
		t.Fatal("faulted requests changed state")
	}
}
