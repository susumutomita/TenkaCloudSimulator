package catalog

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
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
	// The documented defaults are accepted as no-ops.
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
