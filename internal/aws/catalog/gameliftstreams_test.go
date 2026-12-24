package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// glsFake stands in for the server's local S3 bridge: objects are
// "region/bucket/key" entries and buckets are "region/bucket" entries.
type glsFake struct {
	mu      sync.Mutex
	buckets map[string]bool
	objects map[string]bool
	fail    error
}

func (f *glsFake) content(_ context.Context, _ *sql.Tx, region, bucket, key string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return false, false, f.fail
	}
	return f.buckets[region+"/"+bucket], f.buckets[region+"/"+bucket] && f.objects[region+"/"+bucket+"/"+key], nil
}

type glsHarness struct {
	*harness
	fake *glsFake
}

func newGLS(t *testing.T) *glsHarness {
	t.Helper()
	h := newHarness(t, gameLiftStreams)
	fake := &glsFake{buckets: map[string]bool{"us-east-1/games": true, "ap-northeast-1/games": true},
		objects: map[string]bool{"us-east-1/games/demo/game.exe": true, "us-east-1/games/linux/run.sh": true, "us-east-1/games/top.exe": true, "ap-northeast-1/games/demo/game.exe": true}}
	h.engine.cfg.GameLiftStreamsContent = fake.content
	return &glsHarness{harness: h, fake: fake}
}

func (g *glsHarness) in(region, method, path string, input any) reply {
	g.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "gameliftstreams", region)
	return g.do(req)
}

func (g *glsHarness) call(method, path string, input any) reply {
	g.t.Helper()
	return g.in("us-east-1", method, path, input)
}

func (g *glsHarness) ok(r reply, status int) map[string]any {
	g.t.Helper()
	expect(g.t, r, status, "")
	return r.body
}

func glsApp(extra map[string]any) map[string]any {
	input := map[string]any{"Description": "demo", "RuntimeEnvironment": map[string]any{"Type": "PROTON", "Version": "20241007"},
		"ExecutablePath": "game.exe", "ApplicationSourceUri": "s3://games/demo"}
	for k, v := range extra {
		if v == nil {
			delete(input, k)
		} else {
			input[k] = v
		}
	}
	return input
}

// app creates an application and returns its ID and ARN.
func (g *glsHarness) app(extra map[string]any) (string, string) {
	g.t.Helper()
	body := g.ok(g.call("POST", "/applications", glsApp(extra)), 201)
	return str(body["Id"]), str(body["Arn"])
}

func (g *glsHarness) group(extra map[string]any) map[string]any {
	g.t.Helper()
	input := map[string]any{"Description": "players", "StreamClass": "gen4n_high"}
	for k, v := range extra {
		input[k] = v
	}
	return g.ok(g.call("POST", "/streamgroups", input), 201)
}

func (g *glsHarness) get(id string) map[string]any {
	g.t.Helper()
	return g.ok(g.call("GET", "/streamgroups/"+url.PathEscape(id), nil), 200)
}

func (g *glsHarness) application(id string) map[string]any {
	g.t.Helper()
	return g.ok(g.call("GET", "/applications/"+url.PathEscape(id), nil), 200)
}

// state digests every GameLift Streams row and token, for no-side-effect checks.
func (g *glsHarness) state() string {
	g.t.Helper()
	var a, b sql.NullString
	if err := g.db.QueryRow("SELECT group_concat(arn||generation||document||tags, ';') FROM (SELECT * FROM aws_catalog_resources WHERE service='gameliftstreams' ORDER BY arn)").Scan(&a); err != nil {
		g.t.Fatal(err)
	}
	if err := g.db.QueryRow("SELECT group_concat(token||arn, ';') FROM (SELECT * FROM aws_catalog_idempotency WHERE service='gameliftstreams' ORDER BY token)").Scan(&b); err != nil {
		g.t.Fatal(err)
	}
	return a.String + "|" + b.String
}

func (g *glsHarness) refused(r reply, status int, code string, before string) {
	g.t.Helper()
	expect(g.t, r, status, code)
	if after := g.state(); after != before {
		g.t.Fatalf("a refused request changed state:\n%s\n%s", before, after)
	}
}

func glsLocation(body map[string]any, name string) map[string]any {
	for _, item := range body["LocationStates"].([]any) {
		if location := item.(map[string]any); location["LocationName"] == name {
			return location
		}
	}
	return nil
}

func glsNames(value any) []string {
	out := []string{}
	for _, item := range value.([]any) {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

func TestGameLiftStreamsApplicationStatusComesFromLocalContent(t *testing.T) {
	g := newGLS(t)
	ready := g.ok(g.call("POST", "/applications", glsApp(map[string]any{"Tags": map[string]any{"team": "red"}})), 201)
	if ready["Status"] != "READY" || ready["StatusReason"] != nil || !strings.HasPrefix(str(ready["Id"]), "a-") {
		t.Fatalf("ready: %v", ready)
	}
	replication := ready["ReplicationStatuses"].([]any)
	if len(replication) != 1 || replication[0].(map[string]any)["Location"] != "us-east-1" || replication[0].(map[string]any)["Status"] != "COMPLETED" {
		t.Fatalf("replication: %v", replication)
	}
	// The source may end with a slash or name the bucket root; a Linux
	// executable needs no extension; backslashes are path separators.
	for _, extra := range []map[string]any{
		{"ApplicationSourceUri": "s3://games/demo/"},
		{"ApplicationSourceUri": "s3://games", "ExecutablePath": "top.exe"},
		{"ApplicationSourceUri": "s3://games/", "ExecutablePath": `demo\game.exe`},
		{"RuntimeEnvironment": map[string]any{"Type": "UBUNTU", "Version": "22_04_LTS"}, "ApplicationSourceUri": "s3://games/linux", "ExecutablePath": "run.sh"},
	} {
		if _, arn := g.app(extra); g.application(arn)["Status"] != "READY" {
			t.Fatalf("%v is not READY", extra)
		}
	}
	for name, extra := range map[string]map[string]any{
		"missing object": {"ExecutablePath": "other.exe"},
		"missing bucket": {"ApplicationSourceUri": "s3://elsewhere/demo"},
	} {
		id, _ := g.app(extra)
		app := g.application(id)
		if app["Status"] != "ERROR" || app["StatusReason"] != "accessDenied" || len(app["ReplicationStatuses"].([]any)) != 0 {
			t.Fatalf("%s: %v", name, app)
		}
	}
	// A bucket of another Region is not the application's content.
	tokyo := g.ok(g.in("ap-northeast-1", "POST", "/applications", glsApp(nil)), 201)
	if tokyo["Status"] != "READY" {
		t.Fatalf("tokyo: %v", tokyo)
	}
	g.fake.mu.Lock()
	delete(g.fake.buckets, "ap-northeast-1/games")
	g.fake.mu.Unlock()
	if body := g.ok(g.in("ap-northeast-1", "POST", "/applications", glsApp(nil)), 201); body["Status"] != "ERROR" {
		t.Fatalf("other Region bucket: %v", body)
	}
	// The listing is per Region and keeps creation order.
	list := g.ok(g.call("GET", "/applications", nil), 200)["Items"].([]any)
	if len(list) != 7 || list[0].(map[string]any)["Arn"] != ready["Arn"] || list[0].(map[string]any)["RuntimeEnvironment"] == nil {
		t.Fatalf("list: %v", list)
	}
	// Without the bridge an application stays INITIALIZED.
	g.engine.cfg.GameLiftStreamsContent = nil
	if body := g.ok(g.call("POST", "/applications", glsApp(nil)), 201); body["Status"] != "INITIALIZED" {
		t.Fatalf("no bridge: %v", body)
	}
}

func TestGameLiftStreamsApplicationRefusalsChangeNothing(t *testing.T) {
	g := newGLS(t)
	g.app(nil)
	before := g.state()
	for name, extra := range map[string]map[string]any{
		"web source":         {"ApplicationSourceUri": "https://example.com/game"},
		"bucket only scheme": {"ApplicationSourceUri": "s3://"},
		"unknown version":    {"RuntimeEnvironment": map[string]any{"Type": "WINDOWS", "Version": "2019"}},
		"proton as ubuntu":   {"RuntimeEnvironment": map[string]any{"Type": "UBUNTU", "Version": "20241007"}},
		"absolute path":      {"ExecutablePath": "/game.exe"},
		"windows absolute":   {"ExecutablePath": `\game.exe`},
		"parent path":        {"ExecutablePath": "bin/../../game.exe"},
		"no exe extension":   {"ExecutablePath": "game.sh"},
		"windows script":     {"RuntimeEnvironment": map[string]any{"Type": "WINDOWS", "Version": "2022"}, "ExecutablePath": "start.ps1"},
		"log without uri":    {"ApplicationLogPaths": []any{"logs/"}},
		"log outside root":   {"ApplicationLogPaths": []any{"../logs"}, "ApplicationLogOutputUri": "s3://logs-bucket"},
		"log empty uri":      {"ApplicationLogPaths": []any{"logs/"}, "ApplicationLogOutputUri": ""},
	} {
		t.Run(name, func(t *testing.T) {
			g.t = t
			g.refused(g.call("POST", "/applications", glsApp(extra)), 400, "ValidationException", before)
		})
	}
	g.t = t
	// Each documented runtime pair is accepted, with the executable rules of its type.
	for _, extra := range []map[string]any{
		{"RuntimeEnvironment": map[string]any{"Type": "WINDOWS", "Version": "2022"}, "ExecutablePath": "start.CMD"},
		{"RuntimeEnvironment": map[string]any{"Type": "PROTON", "Version": "20250516"}, "ExecutablePath": "run.bat"},
		{"RuntimeEnvironment": map[string]any{"Type": "PROTON", "Version": "20230704"}},
		{"ApplicationLogPaths": []any{"logs/"}, "ApplicationLogOutputUri": "s3://logs-bucket/out"},
	} {
		g.app(extra)
	}
	// The documented quota: 20 applications per Region.
	for i := 5; i < glsApplicationQuota; i++ {
		g.app(nil)
	}
	full := g.state()
	g.refused(g.call("POST", "/applications", glsApp(nil)), 402, "ServiceQuotaExceededException", full)
	// Another Region has its own quota.
	g.ok(g.in("ap-northeast-1", "POST", "/applications", glsApp(nil)), 201)
}

func TestGameLiftStreamsApplicationUpdateKeepsLogRules(t *testing.T) {
	g := newGLS(t)
	id, _ := g.app(map[string]any{"ApplicationLogPaths": []any{"logs/"}, "ApplicationLogOutputUri": "s3://logs-bucket"})
	g.now = g.now.Add(time.Minute)
	updated := g.ok(g.call("PATCH", "/applications/"+id, map[string]any{"Description": "renamed"}), 200)
	if updated["Description"] != "renamed" || updated["LastUpdatedAt"] == updated["CreatedAt"] {
		t.Fatalf("update: %v", updated)
	}
	before := g.state()
	g.refused(g.call("PATCH", "/applications/"+id, map[string]any{"ApplicationLogOutputUri": ""}), 400, "ValidationException", before)
	g.refused(g.call("PATCH", "/applications/"+id, map[string]any{"ApplicationLogPaths": []any{"/var/log"}}), 400, "ValidationException", before)
	cleared := g.ok(g.call("PATCH", "/applications/"+id, map[string]any{"ApplicationLogPaths": []any{}, "ApplicationLogOutputUri": ""}), 200)
	if len(cleared["ApplicationLogPaths"].([]any)) != 0 {
		t.Fatalf("cleared: %v", cleared)
	}
}

func TestGameLiftStreamsStreamGroupLifecycle(t *testing.T) {
	g := newGLS(t)
	appID, appARN := g.app(nil)
	created := g.group(map[string]any{"DefaultApplicationIdentifier": appID, "Tags": map[string]any{"team": "red"},
		"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2", "AlwaysOnCapacity": int64(4), "OnDemandCapacity": int64(2)}}})
	id, arn := str(created["Id"]), str(created["Arn"])
	if created["Status"] != "ACTIVATING" || !strings.HasPrefix(id, "sg-") || arn != "arn:aws:gameliftstreams:us-east-1:000000000000:streamgroup/"+id {
		t.Fatalf("created: %v", created)
	}
	// The primary location is the Region, added with the stream class defaults.
	primary, west := glsLocation(created, "us-east-1"), glsLocation(created, "us-west-2")
	if primary["Status"] != "ACTIVATING" || fmt.Sprint(primary["AlwaysOnCapacity"]) != "2" || fmt.Sprint(primary["OnDemandCapacity"]) != "0" || fmt.Sprint(primary["RequestedCapacity"]) != "2" {
		t.Fatalf("primary: %v", primary)
	}
	if fmt.Sprint(west["AlwaysOnCapacity"]) != "4" || fmt.Sprint(west["OnDemandCapacity"]) != "2" || west["AllocatedCapacity"] != nil || west["IdleCapacity"] != nil {
		t.Fatalf("west: %v", west)
	}
	if created["DefaultApplication"].(map[string]any)["Arn"] != appARN || glsNames(created["AssociatedApplications"])[0] != appARN {
		t.Fatalf("default: %v", created)
	}
	if groups := glsNames(g.application(appID)["AssociatedStreamGroups"]); len(groups) != 1 || groups[0] != arn {
		t.Fatalf("application side: %v", groups)
	}
	got := g.get(arn)
	if got["Status"] != "ACTIVE" || glsLocation(got, "us-west-2")["Status"] != "ACTIVE" || got["Description"] != "players" || got["StreamClass"] != "gen4n_high" {
		t.Fatalf("get: %v", got)
	}
	createdAt, _ := got["CreatedAt"].(json.Number).Int64()
	expiresAt, _ := got["ExpiresAt"].(json.Number).Int64()
	if createdAt != g.now.Unix() || time.Duration(expiresAt-createdAt)*time.Second != glsLifetime {
		t.Fatalf("timestamps: %v %v", got["CreatedAt"], got["ExpiresAt"])
	}
	tags := g.ok(g.call("GET", "/tags/"+url.PathEscape(arn), nil), 200)["Tags"].(map[string]any)
	if tags["team"] != "red" {
		t.Fatalf("tags: %v", tags)
	}
	// An explicit primary location takes its own capacities; an ultra class has tenancy 1.
	ultra := g.group(map[string]any{"StreamClass": "gen5n_ultra", "LocationConfigurations": []any{map[string]any{"LocationName": "us-east-1", "AlwaysOnCapacity": int64(3)}}})
	if locations := ultra["LocationStates"].([]any); len(locations) != 1 || fmt.Sprint(glsLocation(ultra, "us-east-1")["AlwaysOnCapacity"]) != "3" || ultra["DefaultApplication"] != nil {
		t.Fatalf("ultra: %v", ultra)
	}

	// Update: description, capacities of existing locations, default application.
	second, secondARN := g.app(nil)
	g.ok(g.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{secondARN}}), 200)
	g.now = g.now.Add(time.Hour)
	updated := g.ok(g.call("PATCH", "/streamgroups/"+id, map[string]any{"Description": "renamed", "DefaultApplicationIdentifier": second,
		"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2", "OnDemandCapacity": int64(6)}}}), 200)
	west = glsLocation(updated, "us-west-2")
	if updated["Description"] != "renamed" || updated["DefaultApplication"].(map[string]any)["Id"] != second || fmt.Sprint(west["AlwaysOnCapacity"]) != "4" || fmt.Sprint(west["OnDemandCapacity"]) != "6" || west["Status"] != "ACTIVE" {
		t.Fatalf("updated: %v", updated)
	}
	if updated["LastUpdatedAt"] == updated["CreatedAt"] || updated["Status"] != "ACTIVE" {
		t.Fatalf("update timestamps: %v", updated)
	}

	// Locations are added ACTIVATING and read back ACTIVE; the primary stays.
	added := g.ok(g.call("POST", "/streamgroups/"+id+"/locations", map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "eu-central-1"}}}), 200)
	if added["Identifier"] != arn || len(added["Locations"].([]any)) != 1 || added["Locations"].([]any)[0].(map[string]any)["Status"] != "ACTIVATING" || fmt.Sprint(added["Locations"].([]any)[0].(map[string]any)["AlwaysOnCapacity"]) != "2" {
		t.Fatalf("added: %v", added)
	}
	if glsLocation(g.get(id), "eu-central-1")["Status"] != "ACTIVE" {
		t.Fatal("added location is not ACTIVE on read")
	}
	expect(t, g.call("DELETE", "/streamgroups/"+id+"/locations?locations=eu-central-1&locations=us-west-2", nil), 204, "")
	if got := g.get(id); len(got["LocationStates"].([]any)) != 1 || glsLocation(got, "us-east-1") == nil {
		t.Fatalf("after remove: %v", got)
	}

	// Disassociating the default picks the remaining application; the last one clears it.
	left := g.ok(g.call("POST", "/streamgroups/"+id+"/disassociations", map[string]any{"ApplicationIdentifiers": []any{second, second}}), 200)
	if glsNames(left["ApplicationArns"])[0] != secondARN || len(left["ApplicationArns"].([]any)) != 1 {
		t.Fatalf("disassociated: %v", left)
	}
	if got := g.get(id); got["DefaultApplication"].(map[string]any)["Arn"] != appARN || len(got["AssociatedApplications"].([]any)) != 1 {
		t.Fatalf("after disassociate: %v", got)
	}
	// Disassociating an application that is not linked changes nothing.
	if none := g.ok(g.call("POST", "/streamgroups/"+id+"/disassociations", map[string]any{"ApplicationIdentifiers": []any{second}}), 200); len(none["ApplicationArns"].([]any)) != 0 {
		t.Fatalf("not linked: %v", none)
	}
	g.ok(g.call("POST", "/streamgroups/"+id+"/disassociations", map[string]any{"ApplicationIdentifiers": []any{appARN}}), 200)
	if got := g.get(id); got["DefaultApplication"] != nil || len(got["AssociatedApplications"].([]any)) != 0 {
		t.Fatalf("empty: %v", got)
	}
	if len(g.application(appID)["AssociatedStreamGroups"].([]any)) != 0 {
		t.Fatal("application still lists the group")
	}

	// Deleting a group removes its associations, after which the application can go.
	g.ok(g.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{appID}}), 200)
	before := g.state()
	g.refused(g.call("DELETE", "/applications/"+appID, nil), 400, "ValidationException", before)
	expect(t, g.call("DELETE", "/streamgroups/"+url.PathEscape(arn), nil), 204, "")
	expect(t, g.call("GET", "/streamgroups/"+id, nil), 404, "ResourceNotFoundException")
	if len(g.application(appID)["AssociatedStreamGroups"].([]any)) != 0 {
		t.Fatal("deleted group still listed")
	}
	expect(t, g.call("DELETE", "/applications/"+appID, nil), 204, "")
	expect(t, g.call("GET", "/applications/"+appID, nil), 404, "ResourceNotFoundException")
}

func TestGameLiftStreamsStreamGroupRefusalsChangeNothing(t *testing.T) {
	g := newGLS(t)
	appID, _ := g.app(nil)
	errID, _ := g.app(map[string]any{"ExecutablePath": "missing.exe"})
	id := str(g.group(map[string]any{"DefaultApplicationIdentifier": appID})["Id"])
	before := g.state()
	for name, c := range map[string]struct {
		method, path string
		input        map[string]any
		status       int
		code         string
	}{
		"odd high capacity":  {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_high", "LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2", "AlwaysOnCapacity": int64(3)}}}, 400, "ValidationException"},
		"odd on demand":      {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen5n_high", "LocationConfigurations": []any{map[string]any{"LocationName": "us-east-1", "OnDemandCapacity": int64(1)}}}, 400, "ValidationException"},
		"unknown location":   {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra", "LocationConfigurations": []any{map[string]any{"LocationName": "ap-southeast-1"}}}, 400, "ValidationException"},
		"repeated location":  {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra", "LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2"}, map[string]any{"LocationName": "us-west-2"}}}, 400, "ValidationException"},
		"error default":      {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra", "DefaultApplicationIdentifier": errID}, 400, "ValidationException"},
		"missing default":    {"POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra", "DefaultApplicationIdentifier": "a-missing00"}, 404, "ResourceNotFoundException"},
		"update odd":         {"PATCH", "/streamgroups/" + id, map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-east-1", "AlwaysOnCapacity": int64(1)}}}, 400, "ValidationException"},
		"update absent":      {"PATCH", "/streamgroups/" + id, map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2"}}}, 400, "ValidationException"},
		"update unlinked":    {"PATCH", "/streamgroups/" + id, map[string]any{"DefaultApplicationIdentifier": errID}, 400, "ValidationException"},
		"update missing app": {"PATCH", "/streamgroups/" + id, map[string]any{"DefaultApplicationIdentifier": "a-missing00"}, 404, "ResourceNotFoundException"},
		"add present":        {"POST", "/streamgroups/" + id + "/locations", map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-east-1"}}}, 400, "ValidationException"},
		"add odd":            {"POST", "/streamgroups/" + id + "/locations", map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2", "AlwaysOnCapacity": int64(1)}}}, 400, "ValidationException"},
		"remove primary":     {"DELETE", "/streamgroups/" + id + "/locations?locations=us-east-1", nil, 400, "ValidationException"},
		"remove absent":      {"DELETE", "/streamgroups/" + id + "/locations?locations=us-west-2", nil, 400, "ValidationException"},
		"associate error":    {"POST", "/streamgroups/" + id + "/associations", map[string]any{"ApplicationIdentifiers": []any{errID}}, 400, "ValidationException"},
		"associate missing":  {"POST", "/streamgroups/" + id + "/associations", map[string]any{"ApplicationIdentifiers": []any{appID, "a-missing00"}}, 404, "ResourceNotFoundException"},
		"disassociate gone":  {"POST", "/streamgroups/" + id + "/disassociations", map[string]any{"ApplicationIdentifiers": []any{"a-missing00"}}, 404, "ResourceNotFoundException"},
		"get missing":        {"GET", "/streamgroups/sg-missing00", nil, 404, "ResourceNotFoundException"},
		"delete missing":     {"DELETE", "/streamgroups/sg-missing00", nil, 404, "ResourceNotFoundException"},
		"bad page token":     {"GET", "/streamgroups?NextToken=nope", nil, 400, "ValidationException"},
	} {
		t.Run(name, func(t *testing.T) {
			g.t = t
			var input any
			if c.input != nil {
				input = c.input
			}
			g.refused(g.call(c.method, c.path, input), c.status, c.code, before)
		})
	}
	g.t = t
	// The documented quota: 5 stream groups per Region.
	for i := 1; i < glsStreamGroupQuota; i++ {
		g.group(nil)
	}
	full := g.state()
	g.refused(g.call("POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra"}), 402, "ServiceQuotaExceededException", full)
	g.ok(g.in("ap-northeast-1", "POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra"}), 201)
}

func TestGameLiftStreamsStreamGroupAgeRules(t *testing.T) {
	g := newGLS(t)
	appID, appARN := g.app(nil)
	other, _ := g.app(nil)
	id := str(g.group(map[string]any{"DefaultApplicationIdentifier": appID})["Id"])
	// Just before 180 days an association is still accepted.
	g.now = g.now.Add(glsAssociationAge - time.Millisecond)
	g.ok(g.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{other}}), 200)
	g.ok(g.call("POST", "/streamgroups/"+id+"/disassociations", map[string]any{"ApplicationIdentifiers": []any{other}}), 200)
	g.now = g.now.Add(time.Millisecond)
	before := g.state()
	g.refused(g.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{other}}), 400, "ValidationException", before)
	// Other changes still work until the group expires at 365 days.
	g.ok(g.call("PATCH", "/streamgroups/"+id, map[string]any{"Description": "old"}), 200)
	g.now = g.now.Add(glsLifetime - glsAssociationAge - time.Millisecond)
	if g.get(id)["Status"] != "ACTIVE" {
		t.Fatal("expired early")
	}
	g.now = g.now.Add(time.Millisecond)
	if got := g.get(id); got["Status"] != "EXPIRED" {
		t.Fatalf("not expired: %v", got)
	}
	if items := g.ok(g.call("GET", "/streamgroups", nil), 200)["Items"].([]any); items[0].(map[string]any)["Status"] != "EXPIRED" {
		t.Fatalf("list: %v", items)
	}
	expired := g.state()
	for _, c := range []struct {
		method, path string
		input        any
	}{
		{"PATCH", "/streamgroups/" + id, map[string]any{"Description": "late"}},
		{"POST", "/streamgroups/" + id + "/locations", map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2"}}}},
		{"DELETE", "/streamgroups/" + id + "/locations?locations=us-east-1", nil},
		{"POST", "/streamgroups/" + id + "/disassociations", map[string]any{"ApplicationIdentifiers": []any{appARN}}},
	} {
		g.refused(g.call(c.method, c.path, c.input), 400, "ValidationException", expired)
	}
	// An expired group can still be deleted, releasing its applications.
	expect(t, g.call("DELETE", "/streamgroups/"+id, nil), 204, "")
	expect(t, g.call("DELETE", "/applications/"+appID, nil), 204, "")
}

func TestGameLiftStreamsClientTokenReplaysWithinOneLifetime(t *testing.T) {
	g := newGLS(t)
	token := strings.Repeat("t", 40)
	input := map[string]any{"Description": "players", "StreamClass": "gen4n_ultra", "ClientToken": token}
	first := g.ok(g.call("POST", "/streamgroups", input), 201)
	replay := g.ok(g.call("POST", "/streamgroups", input), 201)
	if replay["Arn"] != first["Arn"] || replay["Status"] != "ACTIVE" {
		t.Fatalf("replay: %v %v", first, replay)
	}
	before := g.state()
	changed := map[string]any{"Description": "other", "StreamClass": "gen4n_ultra", "ClientToken": token}
	g.refused(g.call("POST", "/streamgroups", changed), 409, "ConflictException", before)
	// A deleted group cannot be replayed.
	expect(t, g.call("DELETE", "/streamgroups/"+str(first["Id"]), nil), 204, "")
	gone := g.state()
	g.refused(g.call("POST", "/streamgroups", input), 409, "ConflictException", gone)
	// After the lifetime the token is new: the lookup and the purge agree.
	g.now = g.now.Add(time.Duration(idempotencyLifetime) * time.Second)
	again := g.ok(g.call("POST", "/streamgroups", input), 201)
	if again["Arn"] == first["Arn"] {
		t.Fatal("an expired token replayed")
	}
	var tokens int
	if err := g.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='gameliftstreams'").Scan(&tokens); err != nil || tokens != 1 {
		t.Fatalf("tokens %d %v", tokens, err)
	}
	// Applications use the generic token handling.
	appInput := glsApp(map[string]any{"ClientToken": strings.Repeat("a", 32)})
	a := g.ok(g.call("POST", "/applications", appInput), 201)
	if b := g.ok(g.call("POST", "/applications", appInput), 201); b["Arn"] != a["Arn"] {
		t.Fatalf("application replay: %v %v", a, b)
	}
}

func TestGameLiftStreamsListsPage(t *testing.T) {
	g := newGLS(t)
	arns := []string{}
	for i := 0; i < 3; i++ {
		arns = append(arns, str(g.group(nil)["Arn"]))
	}
	seen := []string{}
	token := ""
	for page := 0; page < 3; page++ {
		path := "/streamgroups?MaxResults=2"
		if token != "" {
			path += "&NextToken=" + url.QueryEscape(token)
		}
		body := g.ok(g.call("GET", path, nil), 200)
		for _, item := range body["Items"].([]any) {
			summary := item.(map[string]any)
			if summary["Status"] != "ACTIVE" || summary["ExpiresAt"] == nil || summary["LocationStates"] != nil {
				t.Fatalf("summary: %v", summary)
			}
			seen = append(seen, str(summary["Arn"]))
		}
		token = str(body["NextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join(arns, ",") {
		t.Fatalf("pages %v want %v", seen, arns)
	}
	expect(t, g.call("GET", "/streamgroups?MaxResults=0", nil), 400, "ValidationException")
	// A token is bound to its operation.
	body := g.ok(g.call("GET", "/streamgroups?MaxResults=1", nil), 200)
	expect(t, g.call("GET", "/applications?NextToken="+url.QueryEscape(str(body["NextToken"])), nil), 400, "")
	// Regions are isolated.
	if items := g.ok(g.in("ap-northeast-1", "GET", "/streamgroups", nil), 200)["Items"].([]any); len(items) != 0 {
		t.Fatalf("Tokyo sees %v", items)
	}
	expect(t, g.in("ap-northeast-1", "GET", "/streamgroups/"+url.PathEscape(arns[0]), nil), 404, "ResourceNotFoundException")
}

func TestGameLiftStreamsAuthorization(t *testing.T) {
	g := newGLS(t)
	appID, appARN := g.app(nil)
	group := g.group(map[string]any{"DefaultApplicationIdentifier": appID})
	id, arn := str(group["Id"]), str(group["Arn"])
	otherID, otherARN := g.app(nil)
	newApp := glsApp(map[string]any{"Tags": map[string]any{"k": "v"}})
	newGroup := map[string]any{"Description": "x", "StreamClass": "gen4n_ultra", "DefaultApplicationIdentifier": otherID, "Tags": map[string]any{"k": "v"}}
	missingApp := "arn:aws:gameliftstreams:us-east-1:000000000000:application/a-missing00"
	cases := []struct {
		name, method, path string
		input              any
		deny               string // action and resource the denial names
		status             int
	}{
		{"create application", "POST", "/applications", newApp, "gameliftstreams:CreateApplication *", 201},
		{"create application tags", "POST", "/applications", newApp, "gameliftstreams:TagResource", 201},
		{"get application", "GET", "/applications/" + appID, nil, "gameliftstreams:GetApplication " + appARN, 200},
		{"list applications", "GET", "/applications", nil, "gameliftstreams:ListApplications *", 200},
		{"update application", "PATCH", "/applications/" + appID, map[string]any{"Description": "d"}, "gameliftstreams:UpdateApplication " + appARN, 200},
		{"create group", "POST", "/streamgroups", newGroup, "gameliftstreams:CreateStreamGroup *", 201},
		{"create group tags", "POST", "/streamgroups", newGroup, "gameliftstreams:TagResource", 201},
		{"create group default app", "POST", "/streamgroups", newGroup, "gameliftstreams:AssociateApplications " + otherARN, 201},
		{"create group default group", "POST", "/streamgroups", newGroup, "gameliftstreams:AssociateApplications", 201},
		{"get group", "GET", "/streamgroups/" + id, nil, "gameliftstreams:GetStreamGroup " + arn, 200},
		{"list groups", "GET", "/streamgroups", nil, "gameliftstreams:ListStreamGroups *", 200},
		{"update group", "PATCH", "/streamgroups/" + id, map[string]any{"Description": "d"}, "gameliftstreams:UpdateStreamGroup " + arn, 200},
		{"add location", "POST", "/streamgroups/" + id + "/locations", map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2"}}}, "gameliftstreams:AddStreamGroupLocations " + arn, 200},
		{"associate group", "POST", "/streamgroups/" + id + "/associations", map[string]any{"ApplicationIdentifiers": []any{otherID}}, "gameliftstreams:AssociateApplications " + arn, 200},
		{"associate app", "POST", "/streamgroups/" + id + "/associations", map[string]any{"ApplicationIdentifiers": []any{otherID}}, "gameliftstreams:AssociateApplications " + otherARN, 200},
		{"associate missing app", "POST", "/streamgroups/" + id + "/associations", map[string]any{"ApplicationIdentifiers": []any{missingApp}}, "gameliftstreams:AssociateApplications " + missingApp, 404},
		{"disassociate group", "POST", "/streamgroups/" + id + "/disassociations", map[string]any{"ApplicationIdentifiers": []any{otherID}}, "gameliftstreams:DisassociateApplications " + arn, 200},
		{"disassociate app", "POST", "/streamgroups/" + id + "/disassociations", map[string]any{"ApplicationIdentifiers": []any{otherID}}, "gameliftstreams:DisassociateApplications " + otherARN, 200},
		{"remove location", "DELETE", "/streamgroups/" + id + "/locations?locations=us-west-2", nil, "gameliftstreams:RemoveStreamGroupLocations " + arn, 204},
		{"tag group", "POST", "/tags/" + url.PathEscape(arn), map[string]any{"Tags": map[string]any{"a": "b"}}, "gameliftstreams:TagResource " + arn, 200},
		{"list tags", "GET", "/tags/" + url.PathEscape(arn), nil, "gameliftstreams:ListTagsForResource " + arn, 200},
		{"untag group", "DELETE", "/tags/" + url.PathEscape(arn) + "?tagKeys=a", nil, "gameliftstreams:UntagResource " + arn, 200},
		{"get missing group", "GET", "/streamgroups/sg-missing00", nil, "gameliftstreams:GetStreamGroup arn:aws:gameliftstreams:us-east-1:000000000000:streamgroup/sg-missing00", 404},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g.t = t
			before := g.state()
			// Explicit deny on exactly the named pair.
			g.policy.deny = map[string]bool{c.deny: true}
			g.refused(g.call(c.method, c.path, c.input), 403, "AccessDeniedException", before)
			// Implicit deny: no statement allows the pair.
			g.policy.deny = map[string]bool{}
			action, resource, _ := strings.Cut(c.deny, " ")
			g.engine.cfg.Authorize = func(ctx context.Context, principal, a, r string) (string, error) {
				if a == action && (resource == "" || r == resource) {
					return "implicit-deny", nil
				}
				return g.policy.authorize(ctx, principal, a, r)
			}
			g.refused(g.call(c.method, c.path, c.input), 403, "AccessDeniedException", before)
			g.engine.cfg.Authorize = g.policy.authorize
			// Allowed, the same request succeeds (or reports the missing resource).
			expect(t, g.call(c.method, c.path, c.input), c.status, "")
		})
	}
	g.t = t
	// Deleting is authorized on the target before anything is removed.
	victim, _ := g.app(nil)
	g.policy.deny = map[string]bool{"gameliftstreams:DeleteApplication": true, "gameliftstreams:DeleteStreamGroup": true}
	before := g.state()
	g.refused(g.call("DELETE", "/applications/"+victim, nil), 403, "AccessDeniedException", before)
	g.refused(g.call("DELETE", "/streamgroups/"+id, nil), 403, "AccessDeniedException", before)
	g.policy.deny = map[string]bool{}
	expect(t, g.call("DELETE", "/applications/"+victim, nil), 204, "")
	expect(t, g.call("DELETE", "/streamgroups/"+id, nil), 204, "")
	// An authorizer failure is a server error that changes nothing.
	g.policy.err = errors.New("policy store unavailable")
	before = g.state()
	r := g.call("POST", "/streamgroups", map[string]any{"Description": "x", "StreamClass": "gen4n_ultra"})
	if r.status != 500 || g.state() != before {
		t.Fatalf("authorizer failure: %d %s", r.status, r.raw)
	}
	g.policy.err = nil
}

// A stream session is a record that ends without a media stream.
func TestGameLiftStreamsSessionsEndWithoutMedia(t *testing.T) {
	g := newGLS(t)
	appID, appARN := g.app(nil)
	unlinked, _ := g.app(nil)
	group := g.group(map[string]any{"DefaultApplicationIdentifier": appID})
	id, arn := str(group["Id"]), str(group["Arn"])
	other := str(g.group(map[string]any{"DefaultApplicationIdentifier": appID})["Id"])
	const offer = "a=ice-pwd:0123456789abcdef"
	start := func(group string, extra map[string]any) reply {
		input := map[string]any{"Protocol": "WebRTC", "SignalRequest": offer, "ApplicationIdentifier": appID}
		for k, v := range extra {
			input[k] = v
		}
		return g.call("POST", "/streamgroups/"+group+"/streamsessions", input)
	}
	count := func(path string) int { return len(g.ok(g.call("GET", path, nil), 200)["Items"].([]any)) }

	token := map[string]any{"ClientToken": strings.Repeat("s", 32), "UserId": "player", "Locations": []any{"us-east-1"}}
	session := g.ok(start(id, token), 201)
	sessionARN := str(session["Arn"])
	if session["Status"] != "ERROR" || session["StatusReason"] != "placementTimeout" || session["StreamGroupId"] != id || session["ApplicationArn"] != appARN ||
		session["UserId"] != "player" || fmt.Sprintf("%v %v", session["ConnectionTimeoutSeconds"], session["SessionLengthSeconds"]) != "120 43200" ||
		!strings.HasPrefix(sessionARN, "arn:aws:gameliftstreams:us-east-1:000000000000:streamsession/"+id+"/") {
		t.Fatalf("started: %v", session)
	}
	expect(t, g.call("POST", "/tags/"+url.PathEscape(sessionARN), map[string]any{"Tags": map[string]any{"a": "b"}}), 400, "ValidationException")
	for _, media := range []string{"SignalRequest", "SignalResponse", "WebSdkProtocolUrl", "Location", "LogFileLocationUri", "ExportFilesMetadata"} {
		if session[media] != nil {
			t.Fatalf("a session without a stream reports %s: %v", media, session)
		}
	}
	if replay := g.ok(start(id, token), 201); replay["Arn"] != sessionARN {
		t.Fatalf("replay: %v", replay)
	}
	token["UserId"] = "someone"
	path := "/streamgroups/" + id + "/streamsessions/"
	short := sessionARN[strings.LastIndex(sessionARN, "/")+1:]
	before := g.state()
	if strings.Contains(before, offer) {
		t.Fatal("the client's offer was stored")
	}
	for name, c := range map[string]struct {
		got    reply
		status int
		code   string
	}{
		"token reuse":     {start(id, token), 409, "ConflictException"},
		"unlinked app":    {start(id, map[string]any{"ApplicationIdentifier": unlinked}), 400, "ValidationException"},
		"missing app":     {start(id, map[string]any{"ApplicationIdentifier": "a-missing00"}), 404, "ResourceNotFoundException"},
		"foreign place":   {start(id, map[string]any{"Locations": []any{"eu-west-1"}}), 400, "ValidationException"},
		"missing group":   {start("sg-missing00", nil), 404, "ResourceNotFoundException"},
		"another group":   {g.call("GET", "/streamgroups/"+other+"/streamsessions/"+short, nil), 404, "ResourceNotFoundException"},
		"missing session": {g.call("DELETE", path+"missing", nil), 404, "ResourceNotFoundException"},
		"connection":      {g.call("POST", path+short+"/connections", map[string]any{}), 501, "UnknownOperationException"},
		"export":          {g.call("PUT", path+short+"/exportfiles", map[string]any{}), 501, "UnknownOperationException"},
	} {
		t.Log(name)
		g.refused(c.got, c.status, c.code, before)
	}
	// Each operation on a session is authorized on its stream group.
	g.policy.deny = map[string]bool{"gameliftstreams:ListStreamSessionsByAccount *": true}
	for _, action := range []string{"StartStreamSession", "GetStreamSession", "ListStreamSessions", "TerminateStreamSession"} {
		g.policy.deny["gameliftstreams:"+action+" "+arn] = true
	}
	for _, denied := range []reply{start(id, nil), g.call("GET", path+short, nil), g.call("DELETE", path+short, nil),
		g.call("GET", strings.TrimSuffix(path, "/"), nil), g.call("GET", "/streamsessions", nil)} {
		g.refused(denied, 403, "AccessDeniedException", before)
	}
	g.policy.deny = map[string]bool{}

	g.ok(start(other, map[string]any{"ApplicationIdentifier": appARN}), 201)
	page := g.ok(g.call("GET", "/streamsessions?MaxResults=1", nil), 200)
	if rest := count("/streamsessions?NextToken=" + url.QueryEscape(str(page["NextToken"]))); rest != 1 {
		t.Fatalf("the second page has %d sessions", rest)
	}
	list := strings.TrimSuffix(path, "/")
	if got := []int{count("/streamsessions"), count(list), count(list + "?Status=ERROR"), count(list + "?Status=ACTIVE"), count(list + "?ExportFilesStatus=SUCCEEDED")}; fmt.Sprint(got) != "[2 1 1 0 0]" {
		t.Fatalf("listed %v", got)
	}
	g.now = g.now.Add(time.Minute)
	expect(t, g.call("DELETE", path+url.PathEscape(sessionARN), nil), 204, "")
	ended := g.ok(g.call("GET", path+short, nil), 200)
	if ended["Status"] != "TERMINATED" || ended["StatusReason"] != "apiTerminated" || ended["LastUpdatedAt"] == ended["CreatedAt"] {
		t.Fatalf("terminated: %v", ended)
	}
	expect(t, g.call("DELETE", "/streamgroups/"+id, nil), 204, "")
	if left := count("/streamsessions"); left != 1 {
		t.Fatalf("deleting a stream group left %d sessions", left)
	}
	g.now = g.now.Add(glsLifetime)
	expect(t, start(other, nil), 400, "ValidationException")
}

func TestGameLiftStreamsStateSurvivesRestartAndEarlierRows(t *testing.T) {
	g := newGLS(t)
	appID, appARN := g.app(nil)
	id := str(g.group(map[string]any{"DefaultApplicationIdentifier": appID})["Id"])
	// A row written by the previous version: generic, INITIALIZED, no StatusReason.
	legacyARN := "arn:aws:gameliftstreams:us-east-1:000000000000:application/a-legacy001"
	legacy := map[string]any{"Arn": legacyARN, "Id": "a-legacy001", "Description": "old", "Status": "INITIALIZED", "CreatedAt": "2026-10-01T00:00:00Z",
		"LastUpdatedAt": "2026-10-01T00:00:00Z", "AssociatedStreamGroups": []any{}, "ReplicationStatuses": []any{},
		"RuntimeEnvironment": map[string]any{"Type": "PROTON", "Version": "20241007"}, "ExecutablePath": "game/start.exe", "ApplicationSourceUri": "s3://fixture-games/demo"}
	document, _ := json.Marshal(legacy)
	inject(t, g.db, fmt.Sprintf("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('gameliftstreams','us-east-1','application','','a-legacy001','','%s','%s','{}',9999,1)", legacyARN, document))

	restarted, err := New(g.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: g.policy.authorize, Now: func() time.Time { return g.now }, GameLiftStreamsContent: g.fake.content}, []*Service{gameLiftStreams})
	if err != nil {
		t.Fatal(err)
	}
	g.engine = restarted
	got := g.get(id)
	if got["Status"] != "ACTIVE" || got["DefaultApplication"].(map[string]any)["Arn"] != appARN {
		t.Fatalf("after restart: %v", got)
	}
	if old := g.application("a-legacy001"); old["Status"] != "INITIALIZED" || old["ExecutablePath"] != "game/start.exe" {
		t.Fatalf("legacy: %v", old)
	}
	before := g.state()
	g.refused(g.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{"a-legacy001"}}), 400, "ValidationException", before)
	expect(t, g.call("DELETE", "/applications/a-legacy001", nil), 204, "")
}

func TestGameLiftStreamsStorageFailuresAreReported(t *testing.T) {
	g := newGLS(t)
	appID, _ := g.app(nil)
	before := g.state()
	g.fake.fail = errors.New("store unavailable")
	r := g.call("POST", "/applications", glsApp(nil))
	if r.status != 500 || g.state() != before {
		t.Fatalf("bridge failure: %d %s", r.status, r.raw)
	}
	g.fake.fail = nil
	steps := []struct {
		name, method, path string
		input              func(id, second string) any
	}{
		{"create group", "POST", "/streamgroups", func(_, second string) any {
			return map[string]any{"Description": "y", "StreamClass": "gen4n_high", "DefaultApplicationIdentifier": second, "ClientToken": strings.Repeat("d", 32)}
		}},
		{"associate", "POST", "/streamgroups/{id}/associations", func(_, second string) any { return map[string]any{"ApplicationIdentifiers": []any{second}} }},
		{"update", "PATCH", "/streamgroups/{id}", func(_, _ string) any {
			return map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-east-1", "AlwaysOnCapacity": int64(4)}}}
		}},
		{"add location", "POST", "/streamgroups/{id}/locations", func(_, _ string) any {
			return map[string]any{"LocationConfigurations": []any{map[string]any{"LocationName": "us-west-2"}}}
		}},
		{"remove location", "DELETE", "/streamgroups/{id}/locations?locations=eu-west-1", func(_, _ string) any { return nil }},
		{"disassociate default", "POST", "/streamgroups/{id}/disassociations", func(_, _ string) any { return nil }},
		{"delete group", "DELETE", "/streamgroups/{id}", func(_, _ string) any { return nil }},
		{"create application", "POST", "/applications", func(_, _ string) any { return glsApp(nil) }},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: g.now}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, GameLiftStreamsContent: g.fake.content}, []*Service{gameLiftStreams})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				w := &glsHarness{harness: h, fake: g.fake}
				app, appARN := w.app(nil)
				second, secondARN := w.app(nil)
				id := str(w.group(map[string]any{"DefaultApplicationIdentifier": app, "ClientToken": strings.Repeat("c", 32),
					"LocationConfigurations": []any{map[string]any{"LocationName": "eu-west-1"}}})["Id"])
				w.ok(w.call("POST", "/streamgroups/"+id+"/associations", map[string]any{"ApplicationIdentifiers": []any{secondARN}}), 200)
				input := step.input(id, second)
				if step.name == "disassociate default" {
					input = map[string]any{"ApplicationIdentifiers": []any{appARN}}
				}
				path := strings.ReplaceAll(step.path, "{id}", id)
				return func(context.Context) error {
					r := w.call(step.method, path, input)
					if r.status >= 500 {
						return fmt.Errorf("%s %s: %d %s", step.method, path, r.status, r.raw)
					}
					if r.status >= 300 {
						t.Fatalf("%s %s: %d %s", step.method, path, r.status, r.raw)
					}
					return nil
				}
			})
		})
	}
	// Damaged stored rows are reported, never guessed.
	inject(t, g.db, "UPDATE aws_catalog_resources SET document='{\"LocationStates\":7}' WHERE service='gameliftstreams' AND kind='application'")
	expect(t, g.call("GET", "/applications/"+appID, nil), 200, "")
}
