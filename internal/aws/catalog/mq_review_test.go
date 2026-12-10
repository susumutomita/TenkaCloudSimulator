package catalog

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestMQConcurrentConfigurationUpdatesNeverFailWithAServerError(t *testing.T) {
	l := newMQLab(t)
	id := str(l.call("POST", "/v1/configurations", map[string]any{"name": "race", "engineType": "ACTIVEMQ"}).body["id"])
	const writers = 24
	statuses, codes := make([]int, writers), make([]string, writers)
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(writers)
	done.Add(writers)
	for i := 0; i < writers; i++ {
		go func() {
			defer done.Done()
			data, _ := json.Marshal(map[string]any{"data": mqXML("<!-- " + strings.Repeat("x", i+1) + " -->")})
			req := httptest.NewRequest("PUT", "/v1/configurations/"+id, bytes.NewReader(data))
			sign(req, "mq", "us-east-1")
			ready.Done()
			<-start
			r := l.do(req)
			statuses[i], codes[i] = r.status, r.code()
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	won := 0
	for i, s := range statuses {
		switch s {
		case 200:
			won++
		case 409:
			if codes[i] != "ConflictException" {
				t.Fatalf("writer %d: %d %s", i, s, codes[i])
			}
		default:
			t.Fatalf("writer %d answered %d %s; a lost race must be ConflictException", i, s, codes[i])
		}
	}
	if won == 0 {
		t.Fatal("no concurrent update succeeded")
	}
	var n, max int
	if err := l.db.QueryRow("SELECT count(*), max(revision) FROM aws_mq_revisions").Scan(&n, &max); err != nil || n != won || max != won+1 {
		t.Fatalf("revisions %d (max %d) for %d successful updates: %v", n, max, won, err)
	}
	latest := l.call("GET", "/v1/configurations/"+id, nil).body["latestRevision"].(map[string]any)["revision"]
	if latest.(json.Number).String() != itoa(won+1) {
		t.Fatalf("latest revision %v after %d updates", latest, won)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestMQPendingConfigurationBlocksItsDeletion(t *testing.T) {
	l := newMQLab(t)
	first := str(l.call("POST", "/v1/configurations", map[string]any{"name": "first", "engineType": "ACTIVEMQ"}).body["id"])
	second := str(l.call("POST", "/v1/configurations", map[string]any{"name": "second", "engineType": "ACTIVEMQ"}).body["id"])
	id, _ := l.broker("holder", map[string]any{"configuration": map[string]any{"id": first}})
	l.running(id)
	expect(t, l.call("DELETE", "/v1/configurations/"+second, nil), 200, "") // unused configuration is deletable
	second = str(l.call("POST", "/v1/configurations", map[string]any{"name": "second", "engineType": "ACTIVEMQ"}).body["id"])
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"configuration": map[string]any{"id": second}}), 200, "")
	expect(t, l.call("DELETE", "/v1/configurations/"+second, nil), 409, "ConflictException")
	expect(t, l.call("GET", "/v1/configurations/"+second, nil), 200, "")
}

func TestMQRefusesInvalidDeploymentCombinationsAndUnknownVersions(t *testing.T) {
	l := newMQLab(t)
	rabbit := func(extra map[string]any) map[string]any {
		in := map[string]any{"engineType": "RABBITMQ", "engineVersion": "3.12.13", "users": []any{map[string]any{"username": "admin", "password": mqPassword}}}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	for _, c := range []map[string]any{
		{"deploymentMode": "CLUSTER_MULTI_AZ"}, // ActiveMQ has no cluster mode
		rabbit(map[string]any{"deploymentMode": "ACTIVE_STANDBY_MULTI_AZ", "subnetIds": []string{"a", "b"}}), // RabbitMQ has no active/standby mode
		{"engineVersion": nil, "autoMinorVersionUpgrade": false},                                             // default latest version is unknown
	} {
		expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("combo", c)), 400, "BadRequestException")
	}
	// AuthenticationStrategy SIMPLE, the documented default, and DataReplicationMode NONE are accepted as no-ops.
	id, _ := l.broker("defaults", map[string]any{"dataReplicationMode": "NONE", "authenticationStrategy": "SIMPLE"})
	l.running(id)
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"dataReplicationMode": "NONE", "authenticationStrategy": "SIMPLE"}), 200, "")
	expect(t, l.call("PUT", "/v1/brokers/"+id, map[string]any{"dataReplicationMode": "CRDR"}), 400, "BadRequestException")
}

func TestMQReplayFingerprintHoldsNoPasswordDigest(t *testing.T) {
	l := newMQLab(t)
	first := l.call("POST", "/v1/brokers", mqBrokerInput("replay", map[string]any{"creatorRequestId": "r1"}))
	expect(t, first, 200, "")
	var doc string
	if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='broker'").Scan(&doc); err != nil || strings.Contains(doc, mqPassword) {
		t.Fatal("the stored broker row is missing or holds a password", err)
	}
	// A different password is not part of the replay identity; a different host type still is.
	changed := mqBrokerInput("replay", map[string]any{"creatorRequestId": "r1", "users": []any{map[string]any{"username": "alice1", "password": mqOtherPassword}}})
	again := l.call("POST", "/v1/brokers", changed)
	expect(t, again, 200, "")
	if again.body["brokerId"] != first.body["brokerId"] {
		t.Fatal("replay with another password created a broker")
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("replay", map[string]any{"creatorRequestId": "r1", "hostInstanceType": "mq.m5.large"})), 409, "ConflictException")
}

// TestMQCreateBrokerReplayComparesEveryNonSecretMember walks the members of
// the pinned model's CreateBrokerRequest and User shapes. Changing a compared
// member to another accepted value on a replay with the same CreatorRequestId
// answers ConflictException. The members the comparison leaves out are listed
// with the reason, and their replay answer is pinned.
func TestMQCreateBrokerReplayComparesEveryNonSecretMember(t *testing.T) {
	l := newMQLab(t)
	model := l.engine.bindings[0].model
	request := model.shape(model.Operations["CreateBroker"].Input)
	user := model.shape(model.shape(request.Members["Users"].Shape).Member.Shape)
	members := []string{}
	for name := range request.Members {
		members = append(members, name)
	}
	for name := range user.Members {
		members = append(members, "Users."+name)
	}
	sort.Strings(members)
	cfg := l.call("POST", "/v1/configurations", map[string]any{"name": "walk", "engineType": "ACTIVEMQ", "engineVersion": "5.17.6"})
	expect(t, cfg, 200, "")
	users := func(extra map[string]any) []any {
		u := map[string]any{"username": "alice1", "password": mqPassword}
		for k, v := range extra {
			u[k] = v
		}
		return []any{u}
	}
	rabbit := map[string]any{"engineType": "RABBITMQ"}
	// Each compared member: the first request's changes to mqBrokerInput, then the replay's.
	compared := map[string][2]map[string]any{
		"AutoMinorVersionUpgrade":    {{"autoMinorVersionUpgrade": true}, {"autoMinorVersionUpgrade": false}},
		"BrokerName":                 {nil, {"brokerName": "renamed"}},
		"Configuration":              {nil, {"configuration": map[string]any{"id": str(cfg.body["id"])}}},
		"DeploymentMode":             {rabbit, {"engineType": "RABBITMQ", "deploymentMode": "CLUSTER_MULTI_AZ"}},
		"EncryptionOptions":          {nil, {"encryptionOptions": map[string]any{"useAwsOwnedKey": true}}},
		"EngineType":                 {nil, rabbit},
		"EngineVersion":              {nil, {"engineVersion": "5.17.7"}},
		"HostInstanceType":           {nil, {"hostInstanceType": "mq.m5.large"}},
		"MaintenanceWindowStartTime": {nil, {"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "01:00"}}},
		"PubliclyAccessible":         {nil, {"publiclyAccessible": true}},
		"SecurityGroups":             {nil, {"securityGroups": []string{"sg-1"}}},
		"StorageType":                {nil, {"storageType": "EBS"}},
		"SubnetIds":                  {nil, {"subnetIds": []string{"subnet-2"}}},
		"Tags":                       {nil, {"tags": map[string]any{"team": "a"}}},
		"Users":                      {nil, {"users": append(users(nil), map[string]any{"username": "bob22", "password": mqPassword})}},
		"Users.ConsoleAccess":        {nil, {"users": users(map[string]any{"consoleAccess": true})}},
		"Users.Groups":               {nil, {"users": users(map[string]any{"groups": []string{"admins"}})}},
		"Users.Username":             {nil, {"users": []any{map[string]any{"username": "bob22", "password": mqPassword}}}},
	}
	// Members left out of the comparison, why, and what a replay that changes them answers.
	type omission struct {
		reason string
		replay map[string]any
		status int
	}
	left := map[string]omission{
		"AuthenticationStrategy": {"SIMPLE, its only accepted value and the documented default, stores nothing and is always reported, the same as an omitted member; LDAP and CONFIG_MANAGED are refused before the comparison",
			map[string]any{"authenticationStrategy": "SIMPLE"}, 200},
		"CreatorRequestId": {reason: "it is the replay key itself"},
		"DataReplicationMode": {"NONE, its only accepted value, stores nothing, the same as an omitted member; CRDR is refused before the comparison",
			map[string]any{"dataReplicationMode": "NONE"}, 200},
		"DataReplicationPrimaryBrokerArn": {"refused before the comparison",
			map[string]any{"dataReplicationPrimaryBrokerArn": "arn:aws:mq:us-east-1:000000000000:broker:primary:b-1"}, 400},
		"Logs": {"an accepted Logs turns no logging on, stores nothing and is not reported, the same as an omitted member; a flag set to true is refused before the comparison",
			map[string]any{"logs": map[string]any{"general": false, "audit": false}}, 200},
		"LdapServerMetadata": {"secret: it carries the LDAP service account password, and it is refused before the comparison",
			map[string]any{"ldapServerMetadata": map[string]any{"hosts": []string{"ldap.example.com"}, "roleBase": "ou=roles", "roleSearchMatching": "(member={0})",
				"serviceAccountUsername": "svc", "serviceAccountPassword": mqOtherPassword, "userBase": "ou=users", "userSearchMatching": "(uid={0})"}}, 400},
		"Users.Password": {"secret: no digest of a password is stored, so a replay that differs only in a password returns the existing broker",
			map[string]any{"users": users(map[string]any{"password": mqOtherPassword})}, 200},
		"Users.ReplicationUser": {"only false is accepted and it stores nothing; true is refused before the comparison",
			map[string]any{"users": users(map[string]any{"replicationUser": false})}, 200},
	}
	for name := range compared {
		if _, ok := left[name]; ok || !slices.Contains(members, name) {
			t.Fatalf("%s is not a CreateBroker member of the pinned model, or is listed twice", name)
		}
	}
	for name := range left {
		if !slices.Contains(members, name) {
			t.Fatalf("%s is not a CreateBroker member of the pinned model", name)
		}
	}
	for i, name := range members {
		change, isCompared := compared[name]
		skip, isLeft := left[name]
		if !isCompared && !isLeft {
			t.Fatalf("CreateBroker member %s is neither compared on replay nor listed with a reason", name)
		}
		if isLeft && skip.replay == nil {
			continue
		}
		broker, token := "walk"+strconv.Itoa(i), "walk-"+name
		first := mqBrokerInput(broker, map[string]any{"creatorRequestId": token})
		replay := mqBrokerInput(broker, map[string]any{"creatorRequestId": token})
		for k, v := range change[0] {
			first[k], replay[k] = v, v
		}
		for k, v := range change[1] {
			replay[k] = v
		}
		for k, v := range skip.replay {
			replay[k] = v
		}
		created := l.call("POST", "/v1/brokers", first)
		expect(t, created, 200, "")
		again := l.call("POST", "/v1/brokers", first)
		if expect(t, again, 200, ""); again.body["brokerId"] != created.body["brokerId"] {
			t.Fatalf("%s: an identical replay created another broker", name)
		}
		got := l.call("POST", "/v1/brokers", replay)
		switch {
		case isCompared:
			if expect(t, got, 409, "ConflictException"); !strings.Contains(got.raw, "CreatorRequestId") {
				t.Fatalf("%s: the conflict is not the replay comparison: %s", name, got.raw)
			}
		case skip.status == 200:
			if expect(t, got, 200, ""); got.body["brokerId"] != created.body["brokerId"] {
				t.Fatalf("%s (%s): the replay created another broker", name, skip.reason)
			}
		default:
			expect(t, got, skip.status, "BadRequestException")
		}
	}
	// Compared members whose documented default, or whose empty value, is
	// stored and reported exactly as an omitted member: naming it in either
	// request repeats the request, and any other value is a different one.
	publicCluster := map[string]any{"engineType": "RABBITMQ", "deploymentMode": "CLUSTER_MULTI_AZ", "publiclyAccessible": true, "subnetIds": nil}
	defaults := map[string]struct{ first, same, other map[string]any }{
		"AutoMinorVersionUpgrade": {nil, map[string]any{"autoMinorVersionUpgrade": true}, map[string]any{"autoMinorVersionUpgrade": false}},
		"SubnetIds":               {publicCluster, map[string]any{"subnetIds": []string{}}, map[string]any{"subnetIds": []string{"subnet-2"}}},
		"Tags":                    {nil, map[string]any{"tags": map[string]any{}}, map[string]any{"tags": map[string]any{"team": "a"}}},
		"Users.ConsoleAccess":     {nil, map[string]any{"users": users(map[string]any{"consoleAccess": false})}, map[string]any{"users": users(map[string]any{"consoleAccess": true})}},
		"Users.Groups":            {nil, map[string]any{"users": users(map[string]any{"groups": []string{}})}, map[string]any{"users": users(map[string]any{"groups": []string{"admins"}})}},
		"MaintenanceWindowStartTime": {map[string]any{"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "01:00"}},
			map[string]any{"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "01:00", "timeZone": "UTC"}},
			map[string]any{"maintenanceWindowStartTime": map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "02:00", "timeZone": "UTC"}}},
	}
	for name, c := range defaults {
		if _, ok := compared[name]; !ok {
			t.Fatalf("%s is not a compared member", name)
		}
		input := func(token string, changes ...map[string]any) map[string]any {
			in := mqBrokerInput("dflt"+strings.ReplaceAll(token, ".", ""), map[string]any{"creatorRequestId": token})
			for _, change := range changes {
				for k, v := range change {
					in[k] = v
				}
			}
			for k, v := range in {
				if v == nil {
					delete(in, k)
				}
			}
			return in
		}
		for _, direction := range []struct {
			token         string
			first, replay map[string]any
		}{
			{"omitted-" + name, input("omitted-"+name, c.first), input("omitted-"+name, c.first, c.same)},
			{"named-" + name, input("named-"+name, c.first, c.same), input("named-"+name, c.first)},
		} {
			created := l.call("POST", "/v1/brokers", direction.first)
			expect(t, created, 200, "")
			got := l.call("POST", "/v1/brokers", direction.replay)
			if expect(t, got, 200, ""); got.body["brokerId"] != created.body["brokerId"] {
				t.Fatalf("%s: the replay that only names or drops the default created another broker", direction.token)
			}
			other := l.call("POST", "/v1/brokers", input(direction.token, c.first, c.other))
			if expect(t, other, 409, "ConflictException"); !strings.Contains(other.raw, "CreatorRequestId") {
				t.Fatalf("%s: the conflict is not the replay comparison: %s", direction.token, other.raw)
			}
		}
	}
}

// TestMQReplayCountsDataReplicationModeNoneAsOmitted pins that an explicit
// DataReplicationMode NONE is stored like an omitted one and therefore does
// not make a replay with the same CreatorRequestId a different request.
func TestMQReplayCountsDataReplicationModeNoneAsOmitted(t *testing.T) {
	l := newMQLab(t)
	for _, c := range []struct {
		name, token   string
		first, replay map[string]any
	}{
		{"added", "r-added", nil, map[string]any{"dataReplicationMode": "NONE"}},
		{"dropped", "r-dropped", map[string]any{"dataReplicationMode": "NONE"}, nil},
	} {
		first := mqBrokerInput(c.name, map[string]any{"creatorRequestId": c.token})
		replay := mqBrokerInput(c.name, map[string]any{"creatorRequestId": c.token})
		for k, v := range c.first {
			first[k] = v
		}
		for k, v := range c.replay {
			replay[k] = v
		}
		created := l.call("POST", "/v1/brokers", first)
		expect(t, created, 200, "")
		again := l.call("POST", "/v1/brokers", replay)
		if expect(t, again, 200, ""); again.body["brokerId"] != created.body["brokerId"] {
			t.Fatalf("%s: the replay created another broker", c.name)
		}
		described := l.call("GET", "/v1/brokers/"+str(created.body["brokerId"]), nil)
		if _, ok := described.body["dataReplicationMode"]; ok {
			t.Fatalf("%s: NONE was stored: %s", c.name, described.raw)
		}
	}
	crdr := mqBrokerInput("added", map[string]any{"creatorRequestId": "r-added", "dataReplicationMode": "CRDR"})
	expect(t, l.call("POST", "/v1/brokers", crdr), 400, "BadRequestException")
}

// TestMQReplayCountsAUTCOrEmptyTimeZoneAsOmitted pins that a maintenance
// window's TimeZone of UTC (the documented default and the only zone
// accepted) or empty is stored and reported like an omitted one, so naming it
// or dropping it on a replay with the same CreatorRequestId repeats the request.
func TestMQReplayCountsAUTCOrEmptyTimeZoneAsOmitted(t *testing.T) {
	l := newMQLab(t)
	window := func(zone any, tod string) map[string]any {
		w := map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": tod}
		if zone != nil {
			w["timeZone"] = zone
		}
		return map[string]any{"maintenanceWindowStartTime": w}
	}
	for _, zone := range []string{"UTC", ""} {
		for _, c := range []struct {
			name          string
			first, replay any
		}{{"added", nil, zone}, {"dropped", zone, nil}} {
			token := "zone-" + c.name + "-" + zone
			first := mqBrokerInput("z"+c.name+zone, window(c.first, "01:00"))
			first["creatorRequestId"] = token
			replay := mqBrokerInput("z"+c.name+zone, window(c.replay, "01:00"))
			replay["creatorRequestId"] = token
			created := l.call("POST", "/v1/brokers", first)
			expect(t, created, 200, "")
			again := l.call("POST", "/v1/brokers", replay)
			if expect(t, again, 200, ""); again.body["brokerId"] != created.body["brokerId"] {
				t.Fatalf("TimeZone %q %s: the replay created another broker: %s", zone, c.name, again.raw)
			}
			described := l.call("GET", "/v1/brokers/"+str(created.body["brokerId"]), nil)
			if w := afMap(described.body["maintenanceWindowStartTime"]); w["timeZone"] != "UTC" || w["timeOfDay"] != "01:00" {
				t.Fatalf("TimeZone %q %s: described window %s", zone, c.name, described.raw)
			}
			other := mqBrokerInput("z"+c.name+zone, window(zone, "02:00"))
			other["creatorRequestId"] = token
			got := l.call("POST", "/v1/brokers", other)
			if expect(t, got, 409, "ConflictException"); !strings.Contains(got.raw, "CreatorRequestId") {
				t.Fatalf("TimeZone %q %s: the conflict is not the replay comparison: %s", zone, c.name, got.raw)
			}
		}
	}
	expect(t, l.call("POST", "/v1/brokers", mqBrokerInput("ztokyo", window("Asia/Tokyo", "01:00"))), 400, "BadRequestException")
}

// TestMQReplayStillMatchesABrokerStoredBeforeTheTimeZoneRule pins that a broker
// row written before a UTC or empty TimeZone counted as omitted still answers
// an identical replay with the same broker. Each document is the stored row
// exactly as commit 11b0059 wrote it for the same request (read back from the
// table after CreateBroker); its Fingerprint hashed the window as sent. For
// such a row, dropping the TimeZone is still a different request.
func TestMQReplayStillMatchesABrokerStoredBeforeTheTimeZoneRule(t *testing.T) {
	for _, c := range []struct {
		name, zone, doc string
	}{
		{"zone-utc", "UTC", `{"AutoMinorVersionUpgrade":true,"CreatedMS":1793966400000,"CreatorRequestId":"zone-utc","DeploymentMode":"SINGLE_INSTANCE","EngineType":"ACTIVEMQ","EngineVersion":"5.17.6","Fingerprint":"e515a4ee0681603ba3006d1934301d4b5f306732e1cab24ceefddb1dfed26c9a","HostInstanceType":"mq.t3.micro","Maintenance":{"DayOfWeek":"MONDAY","TimeOfDay":"01:00","TimeZone":"UTC"},"Phase":"creating","PubliclyAccessible":false,"Since":1793966400000,"SubnetIds":["subnet-1"]}`},
		{"zone-empty", "", `{"AutoMinorVersionUpgrade":true,"CreatedMS":1793966400000,"CreatorRequestId":"zone-empty","DeploymentMode":"SINGLE_INSTANCE","EngineType":"ACTIVEMQ","EngineVersion":"5.17.6","Fingerprint":"d2bbb688de6e96ab5816e0529d1694d90bea6707c1b94e46d0a91ba30adf829b","HostInstanceType":"mq.t3.micro","Maintenance":{"DayOfWeek":"MONDAY","TimeOfDay":"01:00","TimeZone":"UTC"},"Phase":"creating","PubliclyAccessible":false,"Since":1793966400000,"SubnetIds":["subnet-1"]}`},
	} {
		l := newMQLab(t)
		input := func(zone any) map[string]any {
			w := map[string]any{"dayOfWeek": "MONDAY", "timeOfDay": "01:00"}
			if zone != nil {
				w["timeZone"] = zone
			}
			return mqBrokerInput(c.name, map[string]any{"creatorRequestId": c.name, "maintenanceWindowStartTime": w})
		}
		created := l.call("POST", "/v1/brokers", input(c.zone))
		expect(t, created, 200, "")
		if _, err := l.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE kind='broker'", c.doc); err != nil {
			t.Fatal(err)
		}
		again := l.call("POST", "/v1/brokers", input(c.zone))
		if expect(t, again, 200, ""); again.body["brokerId"] != created.body["brokerId"] {
			t.Fatalf("%s: the replay created another broker", c.name)
		}
		expect(t, l.call("POST", "/v1/brokers", input(nil)), 409, "ConflictException")
		changed := input(c.zone)
		changed["hostInstanceType"] = "mq.m5.large"
		expect(t, l.call("POST", "/v1/brokers", changed), 409, "ConflictException")
	}
}

// TestMQReplayStillMatchesABrokerStoredBeforeTheOmittedValueRule pins that a
// broker row written before the replay identity counted stored-like-omitted
// values as omitted still answers an identical replay with the same broker.
// Each document is the stored broker row exactly as commit 3d95f00 wrote it
// for the same request (read back from the table after CreateBroker); its
// Fingerprint hashed every member as sent and each user's ConsoleAccess and
// Groups even when absent. A replay that really differs still conflicts.
func TestMQReplayStillMatchesABrokerStoredBeforeTheOmittedValueRule(t *testing.T) {
	for _, c := range []struct {
		name  string
		extra map[string]any
		doc   string
	}{
		{"legacy-plain", map[string]any{"creatorRequestId": "legacy-plain"},
			`{"AutoMinorVersionUpgrade":true,"CreatedMS":1793966400000,"CreatorRequestId":"legacy-plain","DeploymentMode":"SINGLE_INSTANCE","EngineType":"ACTIVEMQ","EngineVersion":"5.17.6","Fingerprint":"edf8a19f69a62ea86285a157a47775b74d84fab8bb77defa35dc94bc93c3b322","HostInstanceType":"mq.t3.micro","Phase":"creating","PubliclyAccessible":false,"Since":1793966400000,"SubnetIds":["subnet-1"]}`},
		{"legacy-defaults", map[string]any{"creatorRequestId": "legacy-defaults", "authenticationStrategy": "SIMPLE", "autoMinorVersionUpgrade": true,
			"users": []any{map[string]any{"username": "alice1", "password": mqPassword, "consoleAccess": false}}},
			`{"AutoMinorVersionUpgrade":true,"CreatedMS":1793966400000,"CreatorRequestId":"legacy-defaults","DeploymentMode":"SINGLE_INSTANCE","EngineType":"ACTIVEMQ","EngineVersion":"5.17.6","Fingerprint":"173993b7e270bfe3a42bf344f741643529fdb8738051e0f1f4992385e967b5da","HostInstanceType":"mq.t3.micro","Phase":"creating","PubliclyAccessible":false,"Since":1793966400000,"SubnetIds":["subnet-1"]}`},
	} {
		l := newMQLab(t)
		created := l.call("POST", "/v1/brokers", mqBrokerInput(c.name, c.extra))
		expect(t, created, 200, "")
		if _, err := l.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE kind='broker'", c.doc); err != nil {
			t.Fatal(err)
		}
		again := l.call("POST", "/v1/brokers", mqBrokerInput(c.name, c.extra))
		if expect(t, again, 200, ""); again.body["brokerId"] != created.body["brokerId"] {
			t.Fatalf("%s: the replay created another broker", c.name)
		}
		changed := mqBrokerInput(c.name, c.extra)
		changed["hostInstanceType"] = "mq.m5.large"
		expect(t, l.call("POST", "/v1/brokers", changed), 409, "ConflictException")
	}
}
