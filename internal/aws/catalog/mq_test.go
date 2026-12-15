package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Passwords are generated for each test process so no credential-shaped
// literal is stored in the repository.
var mqPassword, mqOtherPassword = mqSecret(), mqSecret()

func mqSecret() string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return "Pw" + hex.EncodeToString(raw)
}

type mqLab struct {
	*harness
}

func newMQLab(t *testing.T) *mqLab { return &mqLab{newHarness(t, amazonMQ)} }

func (l *mqLab) in(region, method, path string, input any) reply {
	l.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "mq", region)
	return l.do(req)
}

func (l *mqLab) call(method, path string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", method, path, input)
}

func mqXML(extra string) string {
	return base64.StdEncoding.EncodeToString([]byte(`<?xml version="1.0" encoding="UTF-8"?><broker xmlns="http://activemq.apache.org/schema/core">` + extra + `</broker>`))
}

func mqBrokerInput(name string, extra map[string]any) map[string]any {
	in := map[string]any{"brokerName": name, "engineType": "ACTIVEMQ", "engineVersion": "5.17.6", "hostInstanceType": "mq.t3.micro",
		"deploymentMode": "SINGLE_INSTANCE", "publiclyAccessible": false, "subnetIds": []string{"subnet-1"},
		"users": []any{map[string]any{"username": "alice1", "password": mqPassword}}}
	for k, v := range extra {
		if v == nil {
			delete(in, k)
			continue
		}
		in[k] = v
	}
	return in
}

func (l *mqLab) broker(name string, extra map[string]any) (string, string) {
	l.t.Helper()
	r := l.call("POST", "/v1/brokers", mqBrokerInput(name, extra))
	expect(l.t, r, 200, "")
	return str(r.body["brokerId"]), str(r.body["brokerArn"])
}

func (l *mqLab) running(id string) {
	l.now = l.now.Add(time.Hour)
	if got := l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"]; got != "RUNNING" {
		l.t.Fatalf("broker state %v", got)
	}
}

func TestMQConsoleConfigurationDescriptorUsesNativeProtocol(t *testing.T) {
	l := newMQLab(t)
	for _, resource := range l.engine.Describe()[0].Resources {
		if resource.Kind != "configuration" {
			continue
		}
		list, create, read := resource.Ops["list"], resource.Ops["create"], resource.Ops["read"]
		if list.Name != "ListConfigurations" || list.Method != "GET" || list.URI != "/v1/configurations" ||
			list.Items != "configurations" || list.ItemName != "name" || list.ItemID != "id" {
			t.Fatalf("list descriptor does not match native MQ data: %+v", list)
		}
		if create.Name != "CreateConfiguration" || create.Method != "POST" || create.URI != list.URI {
			t.Fatalf("create descriptor does not match native MQ: %+v", create)
		}
		if read.Name != "DescribeConfiguration" || read.Method != "GET" || read.URI != "/v1/configurations/{configuration-id}" ||
			read.Lookup != "ConfigurationId" || read.LookupKey != "id" {
			t.Fatalf("read descriptor does not match native MQ: %+v", read)
		}
		if _, exists := resource.Ops["delete"]; exists {
			t.Fatal("AWS console does not expose DeleteConfiguration")
		}
		return
	}
	t.Fatal("MQ configuration resource is missing from the descriptor")
}

func TestMQBrokerLifecycleIsEvaluatedAgainstTheClock(t *testing.T) {
	l := newMQLab(t)
	id, arn := l.broker("orders", map[string]any{"tags": map[string]any{"team": "a"}})
	if !strings.HasPrefix(id, "b-") || arn != "arn:aws:mq:us-east-1:000000000000:broker:orders:"+id {
		t.Fatal(id, arn)
	}
	d := l.call("GET", "/v1/brokers/"+id, nil)
	if d.body["brokerState"] != "CREATION_IN_PROGRESS" || d.body["brokerInstances"] != nil || d.body["autoMinorVersionUpgrade"] != true {
		t.Fatalf("new broker %v", d.body)
	}
	// A refused change during the transition leaves the row untouched.
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"autoMinorVersionUpgrade": true}), 409, "ConflictException")
	// RebootBroker and DeleteBroker model no ConflictException, so the refusal is a BadRequestException.
	expect(t, l.call("POST", "/v1/brokers/"+id+"/reboot", nil), 400, "BadRequestException")
	expect(t, l.call("DELETE", "/v1/brokers/"+id, nil), 400, "BadRequestException")
	l.now = l.now.Add(2999 * time.Millisecond)
	if l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"] != "CREATION_IN_PROGRESS" {
		t.Fatal("transition ended early")
	}
	l.now = l.now.Add(time.Millisecond)
	if l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"] != "RUNNING" {
		t.Fatal("transition did not end")
	}
	l.now = l.now.Add(24 * 365 * time.Hour)
	if l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"] != "RUNNING" {
		t.Fatal("a running broker must stay running far in the future")
	}
	expect(t, l.call("POST", "/v1/brokers/"+id+"/reboot", nil), 200, "")
	if l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"] != "REBOOT_IN_PROGRESS" {
		t.Fatal("reboot")
	}
	l.now = l.now.Add(time.Hour)
	expect(t, l.call("DELETE", "/v1/brokers/"+id, nil), 200, "")
	if l.call("GET", "/v1/brokers/"+id, nil).body["brokerState"] != "DELETION_IN_PROGRESS" {
		t.Fatal("delete")
	}
	// The name stays taken until the deletion completes, and tags stay readable.
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("orders", nil)), 409, "ConflictException")
	expect(t, l.call("GET", "/v1/tags/"+arn, nil), 200, "")
	l.now = l.now.Add(3 * time.Second)
	expect(t, l.call("GET", "/v1/brokers/"+id, nil), 404, "NotFoundException")
	expect(t, l.call("GET", "/v1/tags/"+arn, nil), 404, "NotFoundException")
	expect(t, l.call("POST", "/v1/tags/"+arn, map[string]any{"tags": map[string]any{"a": "b"}}), 404, "NotFoundException")
	if got := l.call("GET", "/v1/brokers", nil).body["brokerSummaries"].([]any); len(got) != 0 {
		t.Fatalf("deleted broker listed: %v", got)
	}
	// Creating the name again purges the finished deletion and its users.
	again, _ := l.broker("orders", nil)
	if again == id {
		t.Fatal("identifier reused")
	}
	var n int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_mq_users").Scan(&n); err != nil || n != 1 {
		t.Fatalf("users after purge %d %v", n, err)
	}
}

func TestMQUpdateIsPendingUntilRebootAndConfigurationsAreChecked(t *testing.T) {
	l := newMQLab(t)
	cfg := l.call("POST", "/v1/configurations", map[string]any{"name": "cfg", "engineType": "ACTIVEMQ", "engineVersion": "5.17.6"})
	expect(t, cfg, 200, "")
	cid := str(cfg.body["id"])
	rabbit := l.call("POST", "/v1/configurations", map[string]any{"name": "rb", "engineType": "RABBITMQ"})
	expect(t, rabbit, 200, "")
	// A configuration of another engine type, a missing one and a missing revision are refused without a broker.
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("b", map[string]any{"configuration": map[string]any{"id": str(rabbit.body["id"])}})), 400, "BadRequestException")
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("b", map[string]any{"configuration": map[string]any{"id": "c-0"}})), 400, "BadRequestException")
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("b", map[string]any{"configuration": map[string]any{"id": cid, "revision": 2}})), 400, "BadRequestException")
	if got := l.call("GET", "/v1/brokers", nil).body["brokerSummaries"].([]any); len(got) != 0 {
		t.Fatal("a refused create stored a broker")
	}
	id, _ := l.broker("b", map[string]any{"configuration": map[string]any{"id": cid}})
	l.running(id)
	expect(t, l.call("DELETE", "/v1/configurations/"+cid, nil), 409, "ConflictException")
	expect(t, l.call("PUT", "/v1/configurations/"+cid, map[string]any{"data": mqXML("<destinationPolicy/>"), "description": "second"}), 200, "")
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"engineVersion": "5.18.0", "hostInstanceType": "mq.m5.large",
		"securityGroups": []string{"sg-1"}, "configuration": map[string]any{"id": cid, "revision": 2}, "maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "02:30"}}), 200, "")
	d := l.call("GET", "/v1/brokers/"+id, nil).body
	if d["engineVersion"] != "5.17.6" || d["pendingEngineVersion"] != "5.18.0" || d["pendingHostInstanceType"] != "mq.m5.large" ||
		d["configurations"].(map[string]any)["pending"].(map[string]any)["revision"] != json.Number("2") ||
		d["maintenanceWindowStartTime"].(map[string]any)["timeZone"] != "UTC" {
		t.Fatalf("pending state %v", d)
	}
	// 5.18 needs automatic minor upgrades; turning them off is refused and changes nothing.
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"autoMinorVersionUpgrade": false}), 400, "BadRequestException")
	expect(t, l.call("POST", "/v1/brokers/"+id+"/reboot", nil), 200, "")
	d = l.call("GET", "/v1/brokers/"+id, nil).body
	if d["engineVersion"] != "5.18.0" || d["hostInstanceType"] != "mq.m5.large" || d["pendingEngineVersion"] != nil || d["pendingSecurityGroups"] != nil {
		t.Fatalf("reboot did not apply pending values: %v", d)
	}
	cfgs := d["configurations"].(map[string]any)
	if cfgs["current"].(map[string]any)["revision"] != json.Number("2") || len(cfgs["history"].([]any)) != 1 || cfgs["pending"] != nil {
		t.Fatalf("configurations %v", cfgs)
	}
	l.now = l.now.Add(time.Hour)
	expect(t, l.call("DELETE", "/v1/brokers/"+id, nil), 200, "")
	l.now = l.now.Add(time.Hour)
	expect(t, l.call("DELETE", "/v1/configurations/"+cid, nil), 200, "")
	var revisions int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_mq_revisions").Scan(&revisions); err != nil || revisions != 0 {
		t.Fatalf("revisions survived deletion: %d %v", revisions, err)
	}
}

func TestMQConfigurationRevisionsValidateEveryEngineDocument(t *testing.T) {
	l := newMQLab(t)
	active := str(l.call("POST", "/v1/configurations", map[string]any{"name": "a.b_c~d-1", "engineType": "ACTIVEMQ"}).body["id"])
	rabbit := str(l.call("POST", "/v1/configurations", map[string]any{"name": "r", "engineType": "RABBITMQ"}).body["id"])
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	bad := []struct{ id, data string }{
		{active, "not base64!"}, {active, b64("")}, {active, b64("<broker xmlns=\"http://activemq.apache.org/schema/core\">")},
		{active, b64("<broker/>")}, {active, b64("<other xmlns=\"http://activemq.apache.org/schema/core\"/>")},
		{active, b64("text<broker xmlns=\"http://activemq.apache.org/schema/core\"/>")},
		{active, b64("<!DOCTYPE broker><broker xmlns=\"http://activemq.apache.org/schema/core\"/>")},
		{active, b64("<broker xmlns=\"http://activemq.apache.org/schema/core\"/><broker xmlns=\"http://activemq.apache.org/schema/core\"/>")},
		{active, b64("<broker xmlns=\"http://activemq.apache.org/schema/core\"/>\x00")},
		{active, b64(strings.Repeat("<!-- -->", 5000))}, {rabbit, b64("not a setting")}, {rabbit, b64("bad key! = 1")},
	}
	for _, c := range bad {
		expect(t, l.call("PUT", "/v1/configurations/"+c.id, map[string]any{"data": c.data}), 400, "BadRequestException")
	}
	d := l.call("GET", "/v1/configurations/"+active, nil).body
	if d["latestRevision"].(map[string]any)["revision"] != json.Number("1") {
		t.Fatal("a refused revision changed the configuration")
	}
	// A byte-order mark and whitespace before the root are accepted.
	bom := "\xef\xbb\xbf  \n<broker xmlns=\"http://activemq.apache.org/schema/core\"><!-- c --></broker>\n"
	expect(t, l.call("PUT", "/v1/configurations/"+active, map[string]any{"data": b64(bom), "description": "bom"}), 200, "")
	expect(t, l.call("PUT", "/v1/configurations/"+rabbit, map[string]any{"data": b64("# comment\n\nconsumer_timeout = 3600000\nlog.file.level=info\n")}), 200, "")
	rev := l.call("GET", "/v1/configurations/"+active+"/revisions/2", nil)
	expect(t, rev, 200, "")
	if rev.body["data"] != b64(bom) || rev.body["description"] != "bom" || rev.body["configurationId"] != active {
		t.Fatalf("revision %v", rev.body)
	}
	// Revision 1 holds no document; the simulator does not invent one.
	expect(t, l.call("GET", "/v1/configurations/"+active+"/revisions/1", nil), 400, "BadRequestException")
	expect(t, l.call("GET", "/v1/configurations/"+active+"/revisions/3", nil), 404, "NotFoundException")
	expect(t, l.call("GET", "/v1/configurations/"+active+"/revisions/0", nil), 400, "BadRequestException")
	expect(t, l.call("GET", "/v1/configurations/"+active+"/revisions/x", nil), 400, "BadRequestException")
	list := l.call("GET", "/v1/configurations/"+active+"/revisions", nil).body
	if revs := list["revisions"].([]any); len(revs) != 2 || list["maxResults"] != json.Number("20") {
		t.Fatalf("revisions %v", list)
	}
	d = l.call("GET", "/v1/configurations/"+active, nil).body
	if d["description"] != "bom" || d["latestRevision"].(map[string]any)["revision"] != json.Number("2") {
		t.Fatal(d)
	}
	for _, name := range []string{"", "bad name", strings.Repeat("n", 151)} {
		expect(t, l.call("POST", "/v1/configurations", map[string]any{"name": name, "engineType": "ACTIVEMQ"}), 400, "BadRequestException")
	}
	// The revision cap is reported, not silently truncated.
	for i := 3; i <= mqMaxRevisions; i++ {
		expect(t, l.call("PUT", "/v1/configurations/"+active, map[string]any{"data": mqXML("")}), 200, "")
	}
	expect(t, l.call("PUT", "/v1/configurations/"+active, map[string]any{"data": mqXML("")}), 400, "BadRequestException")
	first := l.call("GET", "/v1/configurations/"+active+"/revisions?maxResults=5", nil).body
	if len(first["revisions"].([]any)) != 5 || first["nextToken"] == nil {
		t.Fatal("revision page")
	}
	tok := str(first["nextToken"])
	expect(t, l.call("GET", "/v1/configurations/"+rabbit+"/revisions?maxResults=5&nextToken="+tok, nil), 400, "BadRequestException")
	next := l.call("GET", "/v1/configurations/"+active+"/revisions?maxResults=5&nextToken="+tok, nil).body["revisions"].([]any)
	if next[0].(map[string]any)["revision"] != json.Number("6") {
		t.Fatalf("second page %v", next[0])
	}
}

func TestMQPaginationAndRegionIsolation(t *testing.T) {
	l := newMQLab(t)
	for i := 0; i < 7; i++ {
		l.broker("b"+string(rune('a'+i)), map[string]any{"users": nil})
		expect(t, l.call("POST", "/v1/configurations", map[string]any{"name": "c" + string(rune('a'+i)), "engineType": "ACTIVEMQ"}), 200, "")
	}
	for _, kind := range []string{"brokers", "configurations"} {
		seen, token := 0, ""
		for {
			path := "/v1/" + kind + "?maxResults=5"
			if token != "" {
				path += "&nextToken=" + token
			}
			page := l.call("GET", path, nil).body
			for _, v := range page[map[string]string{"brokers": "brokerSummaries", "configurations": "configurations"}[kind]].([]any) {
				_ = v
				seen++
			}
			if token = str(page["nextToken"]); token == "" {
				break
			}
		}
		if seen != 7 {
			t.Fatalf("%s paged %d of 7", kind, seen)
		}
		expect(t, l.call("GET", "/v1/"+kind+"?maxResults=4", nil), 400, "BadRequestException")
		expect(t, l.call("GET", "/v1/"+kind+"?maxResults=101", nil), 400, "BadRequestException")
		expect(t, l.call("GET", "/v1/"+kind+"?nextToken=garbage", nil), 400, "BadRequestException")
	}
	// A token from one operation is not valid for another, and other Regions see nothing.
	tok := str(l.call("GET", "/v1/brokers?maxResults=5", nil).body["nextToken"])
	expect(t, l.call("GET", "/v1/configurations?nextToken="+tok, nil), 400, "BadRequestException")
	expect(t, l.in("ap-northeast-1", "GET", "/v1/brokers?nextToken="+tok, nil), 400, "BadRequestException")
	if got := l.in("ap-northeast-1", "GET", "/v1/brokers", nil).body["brokerSummaries"].([]any); len(got) != 0 {
		t.Fatal("brokers leaked across Regions")
	}
	id, arn := l.broker("same-name", nil)
	expect(t, l.in("ap-northeast-1", "GET", "/v1/brokers/"+id, nil), 404, "NotFoundException")
	expect(t, l.in("ap-northeast-1", "GET", "/v1/tags/"+arn, nil), 404, "NotFoundException")
	other := l.in("ap-northeast-1", "POST", "/v1/brokers", mqBrokerInput("same-name", nil))
	expect(t, other, 200, "")
	if !strings.Contains(str(other.body["brokerArn"]), ":ap-northeast-1:") {
		t.Fatal(other.body)
	}
}

func TestMQUsersAreActiveMQOnlyAndPasswordsAreNeverStored(t *testing.T) {
	l := newMQLab(t)
	id, _ := l.broker("u", nil)
	l.running(id)
	user := map[string]any{"password": mqPassword, "consoleAccess": true, "groups": []string{"admin"}}
	expect(t, l.call("POST", "/v1/brokers/"+id+"/users/bob", user), 200, "")
	expect(t, l.call("POST", "/v1/brokers/"+id+"/users/bob", user), 409, "ConflictException")
	got := l.call("GET", "/v1/brokers/"+id+"/users/bob", nil)
	if got.body["consoleAccess"] != true || got.body["groups"].([]any)[0] != "admin" || strings.Contains(got.raw, mqPassword) || got.body["password"] != nil {
		t.Fatalf("user %v", got.raw)
	}
	expect(t, l.call("PUT", "/v1/brokers/"+id+"/users/bob", map[string]any{"password": mqOtherPassword, "groups": []string{}}), 200, "")
	got = l.call("GET", "/v1/brokers/"+id+"/users/bob", nil)
	if got.body["consoleAccess"] != true || len(got.body["groups"].([]any)) != 0 {
		t.Fatalf("partial update must keep unsent members: %v", got.body)
	}
	rows, err := l.db.Query("SELECT service||region||kind||document FROM aws_catalog_resources UNION ALL SELECT username||groups FROM aws_mq_users")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text string
		_ = rows.Scan(&text)
		if strings.Contains(text, mqPassword) || strings.Contains(text, mqOtherPassword) {
			t.Fatal("a password reached storage")
		}
	}
	rows.Close()
	for _, bad := range []map[string]any{{"password": mqPassword[:5]}, {"password": mqPassword + ",x"}, {"password": strings.Repeat("a", 16)}, {"password": mqPassword, "replicationUser": true},
		{"password": mqPassword, "groups": []string{"x"}}, {"password": mqPassword, "groups": make([]string, 21)}} {
		expect(t, l.call("POST", "/v1/brokers/"+id+"/users/carol", bad), 400, "BadRequestException")
	}
	expect(t, l.call("POST", "/v1/brokers/"+id+"/users/a", map[string]any{"password": mqPassword}), 400, "BadRequestException")
	list := l.call("GET", "/v1/brokers/"+id+"/users?maxResults=5", nil).body
	if len(list["users"].([]any)) != 2 || list["nextToken"] != nil {
		t.Fatalf("users %v", list)
	}
	expect(t, l.call("DELETE", "/v1/brokers/"+id+"/users/bob", nil), 200, "")
	expect(t, l.call("DELETE", "/v1/brokers/"+id+"/users/bob", nil), 404, "NotFoundException")
	expect(t, l.call("GET", "/v1/brokers/"+id+"/users/bob", nil), 404, "NotFoundException")
	expect(t, l.call("PUT", "/v1/brokers/"+id+"/users/bob", user), 404, "NotFoundException")
	for i := 0; i < 8; i++ {
		expect(t, l.call("POST", "/v1/brokers/"+id+"/users/user"+string(rune('a'+i)), map[string]any{"password": mqPassword}), 200, "")
	}
	page := l.call("GET", "/v1/brokers/"+id+"/users?maxResults=5", nil).body
	next := l.call("GET", "/v1/brokers/"+id+"/users?maxResults=5&nextToken="+str(page["nextToken"]), nil).body
	if len(page["users"].([]any)) != 5 || len(next["users"].([]any)) != 4 || next["nextToken"] != nil {
		t.Fatalf("user pages %v %v", page, next)
	}
	// RabbitMQ brokers take one administrative user and refuse the user operations.
	rb := l.call("POST", "/v1/brokers", map[string]any{"brokerName": "rb", "engineType": "RABBITMQ", "engineVersion": "3.13", "hostInstanceType": "mq.m5.large",
		"deploymentMode": "SINGLE_INSTANCE", "publiclyAccessible": true, "subnetIds": []string{"s"}, "users": []any{map[string]any{"username": "guest", "password": mqPassword}}})
	expect(t, rb, 400, "BadRequestException")
	rb = l.call("POST", "/v1/brokers", map[string]any{"brokerName": "rb", "engineType": "RABBITMQ", "engineVersion": "3.12.13", "hostInstanceType": "mq.m5.large",
		"deploymentMode": "SINGLE_INSTANCE", "publiclyAccessible": true, "subnetIds": []string{"s"}, "users": []any{map[string]any{"username": "admin", "password": mqPassword}}})
	expect(t, rb, 200, "")
	rid := str(rb.body["brokerId"])
	l.running(rid)
	expect(t, l.call("GET", "/v1/brokers/"+rid+"/users", nil), 400, "BadRequestException")
	expect(t, l.call("POST", "/v1/brokers/"+rid+"/users/x2", map[string]any{"password": mqPassword}), 400, "BadRequestException")
	if users := l.call("GET", "/v1/brokers/"+rid, nil).body["users"].([]any); len(users) != 1 {
		t.Fatal(users)
	}
}

func TestMQRefusesInputTheSimulatorCannotHonour(t *testing.T) {
	l := newMQLab(t)
	cases := []map[string]any{
		{"ldapServerMetadata": map[string]any{}}, {"dataReplicationMode": "CRDR"}, {"authenticationStrategy": "LDAP"},
		{"logs": map[string]any{"general": true}}, {"encryptionOptions": map[string]any{"useAwsOwnedKey": false, "kmsKeyId": "k"}},
		{"engineVersion": "5.18.0", "autoMinorVersionUpgrade": false}, {"storageType": "EFS", "engineType": "RABBITMQ", "engineVersion": "3.12", "users": []any{map[string]any{"username": "adm1", "password": mqPassword}}},
		{"deploymentMode": "ACTIVE_STANDBY_MULTI_AZ"}, {"subnetIds": []string{}}, {"securityGroups": []string{}},
		{"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "25:00"}},
		{"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "01:00", "timeZone": "Asia/Tokyo"}},
		{"hostInstanceType": ""}, {"brokerName": "bad name"},
	}
	for i, c := range cases {
		r := l.call("POST", "/v1/brokers", mqBrokerInput("refused", c))
		if r.status != 400 {
			t.Fatalf("case %d %v: %d %s", i, c, r.status, r.raw)
		}
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("t", map[string]any{"encryptionOptions": map[string]any{"useAwsOwnedKey": true}})), 200, "")
	var n int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n)
	if n != 1 {
		t.Fatalf("refused requests stored %d rows", n)
	}
	id := str(l.call("GET", "/v1/brokers", nil).body["brokerSummaries"].([]any)[0].(map[string]any)["brokerId"])
	l.running(id)
	for _, body := range []map[string]any{{"ldapServerMetadata": map[string]any{}}, {"authenticationStrategy": "LDAP"}, {"dataReplicationMode": "CRDR"}, {"logs": map[string]any{"audit": true}},
		{"securityGroups": []string{"1", "2", "3", "4", "5", "6"}}, {"engineVersion": ""}, {"hostInstanceType": ""}, {"configuration": map[string]any{"id": "c-missing"}}} {
		expect(t, l.call("PUT", "/v1/brokers/"+id, body), 400, "BadRequestException")
	}
	if d := l.call("GET", "/v1/brokers/"+id, nil).body; d["pendingEngineVersion"] != nil || d["pendingSecurityGroups"] != nil {
		t.Fatalf("refused updates left pending values %v", d)
	}
	// Unbound operations are not served.
	expect(t, l.call("GET", "/v1/broker-engine-types", nil), 501, "UnknownOperationException")
	expect(t, l.call("GET", "/v1/broker-instance-options", nil), 501, "UnknownOperationException")
	expect(t, l.call("POST", "/v1/brokers/"+id+"/promote", map[string]any{"mode": "FAILOVER"}), 501, "UnknownOperationException")
	// Limits are explicit.
	for i := 1; i < mqMaxBrokers; i++ {
		expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("many-"+strings.Repeat("x", 1)+string(rune('A'+i/26))+string(rune('a'+i%26)), nil)), 200, "")
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("one-too-many", nil)), 400, "BadRequestException")
}

func TestMQCreatorRequestIDIsIdempotent(t *testing.T) {
	l := newMQLab(t)
	first := l.call("POST", "/v1/brokers", mqBrokerInput("idem", map[string]any{"creatorRequestId": "req-1"}))
	expect(t, first, 200, "")
	again := l.call("POST", "/v1/brokers", mqBrokerInput("idem", map[string]any{"creatorRequestId": "req-1"}))
	expect(t, again, 200, "")
	if again.body["brokerId"] != first.body["brokerId"] {
		t.Fatal("replay created a second broker")
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("idem", map[string]any{"creatorRequestId": "req-1", "hostInstanceType": "mq.m5.large"})), 409, "ConflictException")
	if got := l.call("GET", "/v1/brokers", nil).body["brokerSummaries"].([]any); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestMQAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	l := newMQLab(t)
	id, arn := l.broker("secure", nil)
	l.running(id)
	cfg := str(l.call("POST", "/v1/configurations", map[string]any{"name": "c", "engineType": "ACTIVEMQ"}).body["id"])
	cfgARN := "arn:aws:mq:us-east-1:000000000000:configuration:" + cfg
	missing := "b-00000000-0000-4000-8000-000000000000"
	before := l.db
	_ = before
	denied := []struct {
		action, resource, method, path string
		body                           any
	}{
		{"mq:DescribeBroker", arn, "GET", "/v1/brokers/" + id, nil},
		{"mq:UpdateBroker", arn, "PUT", "/v1/brokers/" + id, map[string]any{"autoMinorVersionUpgrade": true}},
		{"mq:RebootBroker", arn, "POST", "/v1/brokers/" + id + "/reboot", nil},
		{"mq:DeleteBroker", arn, "DELETE", "/v1/brokers/" + id, nil},
		{"mq:CreateUser", arn, "POST", "/v1/brokers/" + id + "/users/dave", map[string]any{"password": mqPassword}},
		{"mq:DescribeUser", arn, "GET", "/v1/brokers/" + id + "/users/alice1", nil},
		{"mq:ListUsers", arn, "GET", "/v1/brokers/" + id + "/users", nil},
		{"mq:UpdateUser", arn, "PUT", "/v1/brokers/" + id + "/users/alice1", map[string]any{"consoleAccess": true}},
		{"mq:DeleteUser", arn, "DELETE", "/v1/brokers/" + id + "/users/alice1", nil},
		{"mq:ListBrokers", "*", "GET", "/v1/brokers", nil},
		{"mq:CreateBroker", "*", "POST", "/v1/brokers", mqBrokerInput("nope", nil)},
		{"mq:CreateConfiguration", "*", "POST", "/v1/configurations", map[string]any{"name": "x", "engineType": "ACTIVEMQ"}},
		{"mq:ListConfigurations", "*", "GET", "/v1/configurations", nil},
		{"mq:DescribeConfiguration", cfgARN, "GET", "/v1/configurations/" + cfg, nil},
		{"mq:UpdateConfiguration", cfgARN, "PUT", "/v1/configurations/" + cfg, map[string]any{"data": mqXML("")}},
		{"mq:DescribeConfigurationRevision", cfgARN, "GET", "/v1/configurations/" + cfg + "/revisions/2", nil},
		{"mq:ListConfigurationRevisions", cfgARN, "GET", "/v1/configurations/" + cfg + "/revisions", nil},
		{"mq:DeleteConfiguration", cfgARN, "DELETE", "/v1/configurations/" + cfg, nil},
		{"mq:ListTags", arn, "GET", "/v1/tags/" + arn, nil},
		{"mq:CreateTags", arn, "POST", "/v1/tags/" + arn, map[string]any{"tags": map[string]any{"k": "v"}}},
		{"mq:DeleteTags", arn, "DELETE", "/v1/tags/" + arn + "?tagKeys=k", nil},
	}
	for _, c := range denied {
		l.policy.deny[c.action+" "+c.resource] = true
		r := l.call(c.method, c.path, c.body)
		if r.status != 403 || r.code() != "ForbiddenException" {
			t.Fatalf("%s: %d %s", c.action, r.status, r.raw)
		}
		delete(l.policy.deny, c.action+" "+c.resource)
	}
	// An unknown broker answers 403 to a denied principal and only then 404; the
	// wildcard-name ARN carries the identifier.
	wild := "arn:aws:mq:us-east-1:000000000000:broker:*:" + missing
	l.policy.deny["mq:DescribeBroker "+wild] = true
	expect(t, l.call("GET", "/v1/brokers/"+missing, nil), 403, "ForbiddenException")
	delete(l.policy.deny, "mq:DescribeBroker "+wild)
	expect(t, l.call("GET", "/v1/brokers/"+missing, nil), 404, "NotFoundException")
	l.policy.deny["mq:DescribeConfiguration"] = true
	expect(t, l.call("GET", "/v1/configurations/c-missing", nil), 403, "ForbiddenException")
	delete(l.policy.deny, "mq:DescribeConfiguration")
	expect(t, l.call("GET", "/v1/configurations/c-missing", nil), 404, "NotFoundException")
	// Denied writes changed nothing.
	if d := l.call("GET", "/v1/brokers/"+id, nil).body; d["brokerState"] != "RUNNING" || len(d["users"].([]any)) != 1 {
		t.Fatal(d)
	}
	l.policy.err = context.DeadlineExceeded
	expect(t, l.call("GET", "/v1/brokers", nil), 500, "")
}

func TestMQStateSurvivesRestartAndLegacyConfigurationsStillLoad(t *testing.T) {
	l := newMQLab(t)
	// A configuration row exactly as the previous release stored it.
	inject(t, l.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
	('mq','us-east-1','configuration','','c-0123456789abcdef0123456789abcdef','legacy','arn:aws:mq:us-east-1:000000000000:configuration:c-0123456789abcdef0123456789abcdef',
	'{"Arn":"arn:aws:mq:us-east-1:000000000000:configuration:c-0123456789abcdef0123456789abcdef","AuthenticationStrategy":"SIMPLE","Created":"2026-11-01T00:00:00Z","ConfigurationId":"c-0123456789abcdef0123456789abcdef","EngineType":"RABBITMQ","EngineVersion":"3.13","Id":"c-0123456789abcdef0123456789abcdef","LatestRevision":{"Created":"2026-11-01T00:00:00Z","Revision":1},"Name":"legacy"}','{"team":"old"}',5,1)`)
	id, _ := l.broker("persist", nil)
	l.running(id)
	reopened, err := New(l.db, l.engine.cfg, []*Service{amazonMQ})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = reopened
	d := l.call("GET", "/v1/brokers/"+id, nil).body
	if d["brokerState"] != "RUNNING" || d["brokerName"] != "persist" {
		t.Fatal(d)
	}
	old := l.call("GET", "/v1/configurations/c-0123456789abcdef0123456789abcdef", nil)
	expect(t, old, 200, "")
	if old.body["engineVersion"] != "3.13" || old.body["tags"].(map[string]any)["team"] != "old" || old.body["name"] != "legacy" {
		t.Fatal(old.body)
	}
	expect(t, l.call("PUT", "/v1/configurations/c-0123456789abcdef0123456789abcdef", map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("a = b"))}), 200, "")
	revs := l.call("GET", "/v1/configurations/c-0123456789abcdef0123456789abcdef/revisions", nil).body["revisions"].([]any)
	if len(revs) != 2 || revs[0].(map[string]any)["created"] != "2026-11-01T00:00:00.000Z" {
		t.Fatalf("legacy revisions %v", revs)
	}
	expect(t, l.call("DELETE", "/v1/configurations/c-0123456789abcdef0123456789abcdef", nil), 200, "")
	// A damaged row is reported, never repaired or hidden.
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE id='`+id+`'`)
	expect(t, l.call("GET", "/v1/brokers/"+id, nil), 500, "")
	expect(t, l.call("GET", "/v1/brokers", nil), 500, "")
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{}' WHERE kind='broker'`)
	expect(t, l.call("GET", "/v1/brokers", nil), 500, "")
}

func TestMQStorageFaultsLeaveNoPartialBroker(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{amazonMQ})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			data, _ := json.Marshal(mqBrokerInput("faulty", nil))
			req := httptest.NewRequest("POST", "/v1/brokers", bytes.NewReader(data)).WithContext(ctx)
			sign(req, "mq", "us-east-1")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			if w.Code != 200 {
				return context.DeadlineExceeded
			}
			return nil
		}
	}
	t.Run("atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("recover", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestMQTagsWorkOnBrokersAndConfigurations(t *testing.T) {
	l := newMQLab(t)
	_, arn := l.broker("tagged", map[string]any{"tags": map[string]any{"a": "1"}})
	expect(t, l.call("POST", "/v1/tags/"+arn, map[string]any{"tags": map[string]any{"b": "2"}}), 204, "")
	expect(t, l.call("DELETE", "/v1/tags/"+arn+"?tagKeys=a", nil), 204, "")
	tags := l.call("GET", "/v1/tags/"+arn, nil).body["tags"].(map[string]any)
	if len(tags) != 1 || tags["b"] != "2" {
		t.Fatal(tags)
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("many-tags", map[string]any{"tags": map[string]any{"": "x"}})), 400, "BadRequestException")
}
