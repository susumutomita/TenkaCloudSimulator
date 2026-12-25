package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// wickrTeam sends AWS Wickr requests of one simulator.
type wickrTeam struct {
	*harness
	t *testing.T
}

type wickrIn = map[string]any

func newWickr(t *testing.T) wickrTeam { return wickrTeam{newHarness(t, wickr), t} }

func (w wickrTeam) send(method, path, token string, input wickrIn) reply {
	w.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("X-Client-Token", token)
	}
	sign(req, wickrModel, "us-east-1")
	return w.do(req)
}

// ok expects success, and refused ValidationError about one member.
func (w wickrTeam) ok(method, path string, input wickrIn) wickrIn {
	w.t.Helper()
	r := w.send(method, path, "", input)
	expect(w.t, r, 200, "")
	return r.body
}

func (w wickrTeam) refused(field, method, path string, input wickrIn) {
	w.t.Helper()
	r := w.send(method, path, "", input)
	expect(w.t, r, 422, "ValidationError")
	reasons, _ := r.body["reasons"].([]any)
	if len(reasons) != 1 || reasons[0].(wickrIn)["field"] != field {
		w.t.Fatalf("%s %s: want a reason about %s, got %s", method, path, field, r.raw)
	}
}

func (w wickrTeam) missing(method, path string, input wickrIn) {
	w.t.Helper()
	expect(w.t, w.send(method, path, "", input), 404, "ResourceNotFoundError")
}

func (w wickrTeam) network(name string) string {
	w.t.Helper()
	return "/networks/" + str(w.ok("POST", "/networks", wickrIn{"networkName": name, "accessLevel": "PREMIUM"})["networkId"])
}

func (w wickrTeam) rows(where string) (n int) {
	w.t.Helper()
	if err := w.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='wickr' AND " + where).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// defaultGroup is the group that a network has from the start.
func (w wickrTeam) defaultGroup(network string) string {
	w.t.Helper()
	groups := w.ok("GET", network+"/security-groups?sortDirection=ASC", nil)["securityGroups"].([]any)
	if groups[0].(wickrIn)["isDefault"] != true {
		w.t.Fatalf("groups %v", groups)
	}
	return str(groups[0].(wickrIn)["id"])
}

func wickrPerson(name string, groups ...any) wickrIn {
	return wickrIn{"username": name, "firstName": strings.ToUpper(name), "securityGroupIds": append([]any{}, groups...)}
}

func wickrField(items any, member string) string {
	texts := []string{}
	for _, item := range items.([]any) {
		texts = append(texts, fmt.Sprint(item.(wickrIn)[member]))
	}
	return strings.Join(texts, " ")
}

func TestWickrNetworksOwnEverythingInThem(t *testing.T) {
	w := newWickr(t)
	w.refused("networkName", "POST", "/networks", wickrIn{"networkName": strings.Repeat("a", 21), "accessLevel": "STANDARD"})
	w.refused("encryptionKeyArn", "POST", "/networks", wickrIn{"networkName": "a", "accessLevel": "STANDARD", "encryptionKeyArn": "arn:aws:kms:us-east-1:000000000000:key/1"})
	w.refused("enablePremiumFreeTrial", "POST", "/networks", wickrIn{"networkName": "a", "accessLevel": "STANDARD", "enablePremiumFreeTrial": true})
	w.refused("tags", "POST", "/networks", wickrIn{"networkName": "a", "accessLevel": "STANDARD", "tags": wickrIn{"aws:x": "1"}})
	red, blue := w.network("red"), w.network("blue")
	arn := str(w.ok("GET", red, nil)["networkArn"])
	if arn != "arn:aws:wickr:us-east-1:000000000000:network/"+strings.TrimPrefix(red, "/networks/") {
		t.Fatal(arn)
	}
	w.ok("POST", "/tags/"+url.PathEscape(arn), wickrIn{"tags": wickrIn{"team": "red"}})
	w.ok("PATCH", red, wickrIn{"networkName": "crimson"})
	if got := w.ok("GET", red, nil); got["networkName"] != "crimson" || str(lookupPath(got, "tags.team")) != "red" || fmt.Sprint(got["migrationState"]) != "0" {
		t.Fatalf("network %v", got)
	}
	if got := wickrField(w.ok("GET", "/networks?sortFields=networkName", nil)["networks"], "networkName"); got != "crimson blue" {
		t.Fatal(got)
	}

	group := w.defaultGroup(red)
	w.ok("POST", red+"/users", wickrIn{"users": []any{wickrPerson("ana", group)}})
	w.ok("POST", red+"/bots", wickrIn{"username": "newsbot", "groupId": group, "challenge": t.Name()})
	if w.rows("instr(document,'"+t.Name()+"')") != 0 {
		t.Fatal("the password of a bot is stored")
	}
	w.ok("DELETE", red, nil)
	w.missing("GET", red, nil)
	w.missing("GET", red+"/users", nil)
	if w.rows("1") != 2 || w.rows("parent=''") != 1 {
		t.Fatal("records of the deleted network are left, or others are gone")
	}
	w.defaultGroup(blue)
	for range wickrNetworkLimit - 1 {
		w.network("more")
	}
	expect(t, w.send("POST", "/networks", "", wickrIn{"networkName": "a", "accessLevel": "STANDARD"}), 422, "ValidationError")
	w.engine.cfg.Regions = append(w.engine.cfg.Regions, "us-west-2")
	req := httptest.NewRequest("GET", "/networks", nil)
	sign(req, wickrModel, "us-west-2")
	if r := w.do(req); r.status != 422 || !strings.Contains(r.raw, "no endpoint in us-west-2") {
		t.Fatal(r.raw)
	}
}

// The network is the only resource of IAM, and a denied caller does not learn
// whether it exists.
func TestWickrAuthorizesOnTheNetwork(t *testing.T) {
	w := newWickr(t)
	network := w.network("red")
	arn := "arn:aws:wickr:us-east-1:000000000000:network/"
	for _, denied := range []struct {
		action, method, path string
		input                wickrIn
	}{
		{"GetNetwork", "GET", network, nil}, {"GetNetwork", "GET", "/networks/00000000", nil},
		{"UpdateNetworkDetails", "PATCH", network, wickrIn{"networkName": "x"}},
		{"BatchDeleteUser", "POST", network + "/users/batch-delete", wickrIn{"userIds": []any{"1"}}},
		{"UpdateBot", "PATCH", network + "/bots/1", wickrIn{"suspend": true}},
	} {
		w.policy.deny = map[string]bool{"wickr:" + denied.action + " " + arn + strings.Split(denied.path, "/")[2]: true}
		r := w.send(denied.method, denied.path, "", denied.input)
		if expect(t, r, 403, "ForbiddenError"); strings.Contains(r.raw, "exist") {
			t.Fatal(r.raw)
		}
	}
	w.policy.deny = map[string]bool{"wickr:ListNetworks *": true}
	expect(t, w.send("GET", "/networks", "", nil), 403, "ForbiddenError")
	w.policy.deny = map[string]bool{}
	w.policy.calls = nil
	arn += str(w.ok("POST", "/networks", wickrIn{"networkName": "a", "accessLevel": "STANDARD", "tags": wickrIn{"team": "red"}})["networkId"])
	for _, action := range []string{"CreateNetwork", "TagResource"} {
		if !slices.Contains(w.policy.calls, "simulator-admin wickr:"+action+" "+arn) {
			t.Fatal(w.policy.calls)
		}
	}
}

func TestWickrGroupsKeepTheirRulesAndMembers(t *testing.T) {
	w := newWickr(t)
	network := w.network("red")
	home := w.defaultGroup(network)
	groups := network + "/security-groups"
	w.refused("securityGroupSettings.enableRestrictedGlobalFederation", "POST", groups, wickrIn{"name": "ops", "securityGroupSettings": wickrIn{"enableRestrictedGlobalFederation": true}})
	w.refused("securityGroupSettings.lockoutThreshold", "POST", groups, wickrIn{"name": "ops", "securityGroupSettings": wickrIn{"lockoutThreshold": -1}})
	made := w.ok("POST", groups, wickrIn{"name": "ops", "securityGroupSettings": wickrIn{"lockoutThreshold": 5, "globalFederation": true}})["securityGroup"].(wickrIn)
	ops := groups + "/" + str(made["id"])
	if made["isDefault"] != false || fmt.Sprint(lookupPath(made, "securityGroupSettings.passwordRequirements.minLength")) != "8" {
		t.Fatalf("group %v", made)
	}
	for setting, value := range map[string]any{
		"calling": wickrIn{"canVideoCall": true}, "forceOpenAccess": true, "locationAllowMaps": true, "maxAutoDownloadSize": 512000,
		"shredder": wickrIn{"intensity": 10}, "federationMode": 3, "maxNonSsoSessionMinutes": 59, "passwordRequirements": wickrIn{"minLength": 7},
	} {
		field := map[string]string{"calling": "calling.canVideoCall", "shredder": "shredder.intensity", "passwordRequirements": "passwordRequirements.minLength"}[setting]
		if field == "" {
			field = setting
		}
		w.refused("securityGroupSettings."+field, "PATCH", ops, wickrIn{"securityGroupSettings": wickrIn{setting: value}})
	}
	w.refused("securityGroupSettings.enableGuestFederation", "PATCH", ops, wickrIn{"securityGroupSettings": wickrIn{"enableGuestFederation": true, "globalFederation": false}})
	got := w.ok("PATCH", ops, wickrIn{"name": "field", "securityGroupSettings": wickrIn{"enableFileDownload": true, "maxAutoDownloadSize": 512000}})["securityGroup"].(wickrIn)
	if got["name"] != "field" || fmt.Sprint(lookupPath(got, "securityGroupSettings.lockoutThreshold")) != "5" || fmt.Sprint(lookupPath(got, "securityGroupSettings.maxAutoDownloadSize")) != "512000" {
		t.Fatalf("group %v", got)
	}
	got = w.ok("PATCH", ops, wickrIn{"securityGroupSettings": wickrIn{"enableFileDownload": false}})["securityGroup"].(wickrIn)
	if lookupPath(got, "securityGroupSettings.enableFileDownload") != false || lookupPath(got, "securityGroupSettings.maxAutoDownloadSize") != nil {
		t.Fatalf("downloads stay on %v", got)
	}

	id := made["id"]
	users := w.ok("POST", network+"/users", wickrIn{"users": []any{wickrPerson("ana", id), wickrPerson("bo", id), wickrPerson("cy", home)}})
	w.ok("POST", network+"/bots", wickrIn{"username": "newsbot", "groupId": id, "challenge": "x"})
	if got := w.ok("GET", ops, nil)["securityGroup"].(wickrIn); fmt.Sprint(got["botMembers"]) != "1" || fmt.Sprint(got["activeMembers"]) != "0" {
		t.Fatalf("members %v", got)
	}
	if got := wickrField(w.ok("GET", ops+"/users?sortFields=username&sortDirection=ASC", nil)["users"], "username"); got != "ana bo" {
		t.Fatal(got)
	}
	w.refused("groupId", "DELETE", groups+"/"+home, nil)
	w.ok("DELETE", ops, nil)
	w.missing("GET", ops, nil)
	w.missing("GET", ops+"/users", nil)
	for _, user := range users["successful"].([]any) {
		if got := w.ok("GET", network+"/users/"+str(user.(wickrIn)["userId"]), nil)["securityGroupIds"]; fmt.Sprint(got) != "["+home+"]" {
			t.Fatalf("groups of a member %v", got)
		}
	}
	if got := wickrField(w.ok("GET", network+"/bots", nil)["bots"], "groupId"); got != home {
		t.Fatal(got)
	}
}

func TestWickrUsersAndBotsShareTheirNames(t *testing.T) {
	w := newWickr(t)
	network := w.network("red")
	home, users := w.defaultGroup(network), network+"/users"
	many := make([]any, 51)
	for i := range many {
		many[i] = wickrPerson(fmt.Sprintf("u%d", i), home)
	}
	w.refused("users", "POST", users, wickrIn{"users": many})
	w.refused("users[1].inviteCode", "POST", users, wickrIn{"users": []any{wickrPerson("ana", home), wickrIn{"username": "bo", "securityGroupIds": []any{home}, "inviteCode": "1"}}})
	w.refused("users[0].username", "POST", users, wickrIn{"users": []any{wickrPerson("a b", home)}})
	w.refused("users[0].firstName", "POST", users, wickrIn{"users": []any{wickrPerson(strings.Repeat("a", wickrTextLimit+1), home)}})
	if w.rows("kind='user'") != 0 {
		t.Fatal("a refused request stored a user")
	}
	w.refused("username", "POST", network+"/bots", wickrIn{"username": "news", "groupId": home, "challenge": "x"})
	bot := str(w.ok("POST", network+"/bots", wickrIn{"username": "newsbot", "displayName": "News", "groupId": home, "challenge": "x"})["botId"])
	w.refused("username", "POST", network+"/bots", wickrIn{"username": "NewsBot", "groupId": home, "challenge": "x"})
	other := str(w.ok("POST", network+"/security-groups", wickrIn{"name": "ops", "securityGroupSettings": wickrIn{}})["securityGroup"].(wickrIn)["id"])
	made := w.ok("POST", users, wickrIn{"users": []any{wickrPerson("di", home, other), wickrPerson("di", "nogroup"), wickrPerson("di"),
		wickrPerson("Ana", home), wickrPerson("ana", home), wickrPerson("NEWSBOT", home), wickrPerson("bo", home)}})
	ana := str(made["successful"].([]any)[0].(wickrIn)["userId"])
	if wickrField(made["failed"], "userId") != "   "+ana+" "+bot || wickrField(made["failed"], "field") != "securityGroupIds securityGroupIds securityGroupIds username username" ||
		wickrField(made["successful"], "username") != "Ana bo" || wickrField(made["successful"], "status") != "1 1" {
		t.Fatalf("batch %v", made)
	}

	if got := w.ok("GET", users+"/count", nil); fmt.Sprint(got) != "map[active:0 pending:2 rejected:0 remaining:28 total:2]" {
		t.Fatal(got)
	}
	if got := w.ok("GET", network+"/bots/count", nil); fmt.Sprint(got) != "map[active:0 pending:1 total:1]" {
		t.Fatal(got)
	}
	if got := w.ok("PATCH", users+"/toggleSuspend?suspend=true", wickrIn{"userIds": []any{ana, "7"}}); wickrField(got["successful"], "userId") != ana || wickrField(got["failed"], "userId") != "7" {
		t.Fatal(got)
	}
	w.refused("userDetails.username", "PATCH", users, wickrIn{"userId": ana, "userDetails": wickrIn{"username": "BO"}})
	w.refused("userDetails.securityGroupIds", "PATCH", users, wickrIn{"userId": ana, "userDetails": wickrIn{"securityGroupIds": []any{home, other}}})
	w.refused("groupId", "PATCH", network+"/bots/"+bot, wickrIn{"groupId": "nogroup"})
	if got := w.ok("PATCH", users, wickrIn{"userId": ana, "userDetails": wickrIn{"username": "ANA", "lastName": "Li", "securityGroupIds": []any{other}}}); got["suspended"] != true || got["lastName"] != "Li" || got["firstName"] != "ANA" || fmt.Sprint(got["securityGroupIds"]) != "["+other+"]" {
		t.Fatal(got)
	}
	found := w.ok("GET", users+"?lastName=li&status=1&groupId="+other, nil)["users"].([]any)
	uname := found[0].(wickrIn)["uname"]
	if got := w.ok("POST", users+"/uname-lookup", wickrIn{"unames": []any{uname, "other"}}); len(found) != 1 || wickrField(got["successful"], "username") != "ANA" || wickrField(got["failed"], "uname") != "other" {
		t.Fatal(got)
	}
	for _, path := range []string{"?status=2", "?groupId=none", "?username=an"} {
		if got := w.ok("GET", users+path, nil)["users"].([]any); len(got) != 0 {
			t.Fatal(path, got)
		}
	}
	w.ok("PATCH", network+"/bots/"+bot, wickrIn{"suspend": true, "displayName": "Ticker"})
	if got := w.ok("GET", network+"/bots/"+bot, nil); got["suspended"] != true || got["displayName"] != "Ticker" || got["hasChallenge"] != true || fmt.Sprint(got["status"]) != "1" {
		t.Fatal(got)
	}
	w.ok("DELETE", network+"/bots/"+bot, nil)
	w.missing("DELETE", network+"/bots/"+bot, nil)
	w.ok("POST", users+"/batch-delete", wickrIn{"userIds": []any{ana}})
	w.missing("GET", users+"/"+ana, nil)
	w.missing("GET", users+"/"+ana+"/devices", nil)
}

// A token stands for one request for eight hours, and its answer stays the
// first one.
func TestWickrClientTokens(t *testing.T) {
	w := newWickr(t)
	create := wickrIn{"networkName": "red", "accessLevel": "STANDARD"}
	first := w.send("POST", "/networks", "one", create)
	network := "/networks/" + str(first.body["networkId"])
	w.ok("PATCH", network, wickrIn{"networkName": "blue"})
	if again := w.send("POST", "/networks", "one", create); again.raw != first.raw {
		t.Fatal(again.raw, first.raw)
	}
	expect(t, w.send("POST", "/networks", "one", wickrIn{"networkName": "green", "accessLevel": "STANDARD"}), 422, "ValidationError")

	home := w.defaultGroup(network)
	batch := wickrIn{"users": []any{wickrPerson("ana", home), wickrPerson("ana", home)}}
	made := w.send("POST", network+"/users", "two", batch)
	w.ok("POST", network+"/users/batch-delete", wickrIn{"userIds": []any{lookupPath(made.body["successful"].([]any)[0].(wickrIn), "userId")}})
	group := w.send("POST", network+"/security-groups", "three", wickrIn{"name": "ops", "securityGroupSettings": wickrIn{}})
	w.now = w.now.Add(time.Hour)
	if again := w.send("POST", network+"/users", "two", batch); again.raw != made.raw || w.rows("kind='user'") != 0 {
		t.Fatal(again.raw, made.raw)
	}
	if again := w.send("POST", network+"/security-groups", "three", wickrIn{"name": "ops", "securityGroupSettings": wickrIn{}}); again.raw != group.raw {
		t.Fatal(again.raw, group.raw)
	}
	var names int
	if err := w.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE instr(lower(arn),'ana')").Scan(&names); err != nil || names != 0 {
		t.Fatal("a token keeps the name of a user", err)
	}
	expect(t, w.send("DELETE", network, "four", nil), 200, "")
	expect(t, w.send("DELETE", network, "four", nil), 200, "")
	expect(t, w.send("DELETE", network, "five", nil), 404, "ResourceNotFoundError")
	w.now = w.now.Add(8 * time.Hour)
	if later := w.send("POST", "/networks", "one", create); later.body["networkId"] == first.body["networkId"] {
		t.Fatal("the token outlives eight hours")
	}
}

func TestWickrListsPageThroughChanges(t *testing.T) {
	w := newWickr(t)
	network := w.network("red")
	home, people := w.defaultGroup(network), []any{}
	for i := range 12 {
		people = append(people, wickrPerson(fmt.Sprintf("u%02d", (i*5)%12), home))
	}
	w.ok("POST", network+"/users", wickrIn{"users": people})
	list := network + "/users?sortFields=firstName%2Busername&sortDirection=ASC"
	page := w.ok("GET", list, nil)
	users := page["users"].([]any)
	if len(users) != 10 || users[0].(wickrIn)["username"] != "u00" {
		t.Fatal(page)
	}
	ids := []any{}
	for _, user := range users {
		ids = append(ids, user.(wickrIn)["userId"])
	}
	w.ok("POST", network+"/users/batch-delete", wickrIn{"userIds": ids})
	next := str(page["nextToken"])
	if got := w.ok("GET", list+"&nextToken="+next, nil); wickrField(got["users"], "username") != "u10 u11" || got["nextToken"] != nil {
		t.Fatal(got)
	}
	list = network + "/users?maxResults=1&sortFields="
	page = w.ok("GET", list+"username", nil)
	next = "&nextToken=" + str(page["nextToken"])
	if first, second := page["users"], w.ok("GET", list+"username"+next, nil)["users"]; wickrField(first, "username") != "u11" || wickrField(second, "username") != "u10" {
		t.Fatal(first, second)
	}
	w.refused("nextToken", "GET", list+"firstName"+next, nil)
	w.refused("maxResults", "GET", "/networks?maxResults=101", nil)
	w.refused("maxResults", "GET", "/networks?maxResults=0", nil)
	w.refused("sortFields", "GET", "/networks?sortFields=accessLevel", nil)
}

func TestWickrSettingsAndGuests(t *testing.T) {
	w := newWickr(t)
	network := w.network("red")
	settings := network + "/settings"
	w.refused("settings.dataRetention", "PATCH", settings, wickrIn{"settings": wickrIn{"dataRetention": true}})
	w.refused("settings.enableTrustedDataFormat", "PATCH", settings, wickrIn{"settings": wickrIn{"enableTrustedDataFormat": true}})
	changed := w.ok("PATCH", settings, wickrIn{"settings": wickrIn{"readReceiptConfig": wickrIn{"status": "ENABLED"}}})["settings"]
	w.ok("PATCH", settings, wickrIn{"settings": wickrIn{"enableClientMetrics": false, "consentPopup": wickrIn{"enabled": true, "content": strings.Repeat("a", 5000)}}})
	all := w.ok("GET", settings, nil)["settings"]
	if wickrField(changed, "value") != `{"status":"ENABLED"}` || wickrField(all, "optionName") != "consentPopup dataRetention enableClientMetrics enableTrustedDataFormat readReceiptConfig" ||
		wickrField(all, "type") != "object boolean boolean boolean object" || !strings.Contains(fmt.Sprint(all), "Acknowledge") {
		t.Fatalf("%v %v", changed, all)
	}
	for path, member := range map[string]string{"": "guestlist", "/count": "history", "/blocklist": "blocklist"} {
		if got, sent := w.ok("GET", network+"/guest-users"+path, nil)[member].([]any); !sent || len(got) != 0 {
			t.Fatal(path, got)
		}
	}
	w.missing("PATCH", network+"/guest-users/abc", wickrIn{"block": true})
	expect(t, w.send("GET", network+"/oidc", "", nil), 501, "UnknownOperationException")
}
