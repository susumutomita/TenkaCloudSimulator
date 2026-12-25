package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

const dsqlSecond = time.Second

// dsqlTest drives the four simulator Regions with a native KMS double.
type dsqlTest struct {
	*harness
	keys      map[string]string // "<region>/<key id>" -> Enabled or Disabled
	principal string
}

func newDSQLTest(t *testing.T) *dsqlTest {
	t.Helper()
	d := &dsqlTest{harness: newHarness(t, auroraDSQL), keys: map[string]string{}}
	cfg := d.engine.cfg
	cfg.Regions = []string{"us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"}
	cfg.KMSKey = func(_ context.Context, tx *sql.Tx, region, key string) (string, bool, bool, error) {
		if tx == nil {
			t.Error("the KMS key must be read inside the cluster transaction")
		}
		id := strings.TrimPrefix(key, "arn:aws:kms:"+region+":000000000000:key/")
		state, ok := d.keys[region+"/"+id]
		return "arn:aws:kms:" + region + ":000000000000:key/" + id, ok, state == "Enabled", nil
	}
	d.restart(cfg)
	return d
}

// restart opens a new engine on the same database, as a process restart does.
func (d *dsqlTest) restart(cfg Config) {
	d.t.Helper()
	engine, err := New(d.db, cfg, []*Service{auroraDSQL})
	if err != nil {
		d.t.Fatal(err)
	}
	d.engine = engine
}

func (d *dsqlTest) call(region, method, path string, input any) reply {
	d.t.Helper()
	var body []byte
	if input != nil {
		// A nil map inside the interface is a request without a body.
		if body, _ = json.Marshal(input); string(body) == "null" {
			body = nil
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "dsql", region)
	if d.principal != "" {
		req.Header.Set("X-Simulator-Principal", d.principal)
	}
	return d.do(req)
}

func (d *dsqlTest) create(region string, input map[string]any) (string, string) {
	d.t.Helper()
	created := d.call(region, "POST", "/cluster", input)
	expect(d.t, created, 200, "")
	return str(created.body["identifier"]), str(created.body["arn"])
}

func (d *dsqlTest) get(region, id string) reply {
	d.t.Helper()
	return d.call(region, "GET", "/cluster/"+id, nil)
}

func (d *dsqlTest) status(region, id string) string {
	d.t.Helper()
	got := d.get(region, id)
	expect(d.t, got, 200, "")
	return str(got.body["status"])
}

func (d *dsqlTest) wait(step time.Duration) { d.now = d.now.Add(step) }

// snapshot renders every stored cluster, policy and receipt.
func (d *dsqlTest) snapshot() string {
	d.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT region||' '||id||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='dsql' ORDER BY arn",
		"SELECT region||' '||cluster||' '||policy||' '||version||' '||present FROM aws_dsql_policies ORDER BY region,cluster",
		"SELECT region||' '||operation||' '||token||' '||result FROM aws_dsql_receipts ORDER BY region,operation,token",
	} {
		rows, err := d.db.Query(query)
		if err != nil {
			d.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				d.t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
	}
	return out.String()
}

// refused asserts the error and that the request changed no stored state.
func (d *dsqlTest) refused(name string, before string, got reply, status int, code string) {
	d.t.Helper()
	if got.status != status || got.code() != code {
		d.t.Fatalf("%s: want %d %s, got %d %s: %s", name, status, code, got.status, got.code(), got.raw)
	}
	if after := d.snapshot(); after != before {
		d.t.Fatalf("%s changed state:\nbefore:\n%s\nafter:\n%s", name, before, after)
	}
}

func dsqlRegions(witness string, peers ...string) map[string]any {
	m := map[string]any{}
	if witness != "" {
		m["witnessRegion"] = witness
	}
	if peers != nil {
		m["clusters"] = peers
	}
	return map[string]any{"multiRegionProperties": m}
}

func unprotected(extra map[string]any) map[string]any {
	out := map[string]any{"deletionProtectionEnabled": false}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func TestDSQLClusterLifecycleFollowsTheInjectedClock(t *testing.T) {
	d := newDSQLTest(t)
	created := d.call("us-east-1", "POST", "/cluster", map[string]any{})
	expect(t, created, 200, "")
	id := str(created.body["identifier"])
	if !regexp.MustCompile(`^[a-z0-9]{26}$`).MatchString(id) || created.body["arn"] != "arn:aws:dsql:us-east-1:000000000000:cluster/"+id {
		t.Fatalf("identity %v", created.body)
	}
	enc, _ := created.body["encryptionDetails"].(map[string]any)
	if created.body["status"] != "CREATING" || created.body["deletionProtectionEnabled"] != true || enc["encryptionType"] != "AWS_OWNED_KMS_KEY" || enc["encryptionStatus"] != "ENABLED" {
		t.Fatalf("a new cluster is CREATING, protected and encrypted with the AWS owned key: %v", created.body)
	}
	if !regexp.MustCompile(`"creationTime":\d+`).MatchString(created.raw) {
		t.Fatalf("creationTime is a rest-json timestamp: %s", created.raw)
	}
	d.wait(2*dsqlSecond - time.Millisecond)
	if got := d.status("us-east-1", id); got != "CREATING" {
		t.Fatalf("one millisecond before the step is due the cluster is %s", got)
	}
	d.wait(time.Millisecond)
	if got := d.status("us-east-1", id); got != "ACTIVE" {
		t.Fatalf("two seconds after creation the cluster is %s", got)
	}
	listed := d.call("us-east-1", "GET", "/cluster", nil)
	if clusters, _ := listed.body["clusters"].([]any); len(clusters) != 1 || clusters[0].(map[string]any)["identifier"] != id {
		t.Fatalf("list %v", listed.body)
	}

	updated := d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false})
	expect(t, updated, 200, "")
	if updated.body["status"] != "UPDATING" || updated.body["identifier"] != id || updated.body["deletionProtectionEnabled"] != nil {
		t.Fatalf("UpdateCluster answers the four modeled members with UPDATING: %v", updated.body)
	}
	before := d.snapshot()
	d.refused("update while UPDATING", before, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": true}), 409, "ConflictException")
	d.refused("delete while UPDATING", before, d.call("us-east-1", "DELETE", "/cluster/"+id, nil), 409, "ConflictException")
	d.refused("update without a change", before, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{}), 400, "ValidationException")
	d.wait(2 * dsqlSecond)
	if got := d.get("us-east-1", id); got.body["status"] != "ACTIVE" || got.body["deletionProtectionEnabled"] != false {
		t.Fatalf("the update settles to ACTIVE: %v", got.body)
	}

	deleted := d.call("us-east-1", "DELETE", "/cluster/"+id, nil)
	expect(t, deleted, 200, "")
	if deleted.body["status"] != "DELETING" || d.status("us-east-1", id) != "DELETING" {
		t.Fatalf("DeleteCluster leaves the cluster DELETING: %v", deleted.body)
	}
	before = d.snapshot()
	again := d.call("us-east-1", "DELETE", "/cluster/"+id, nil)
	d.refused("update while DELETING", before, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": true}), 409, "ConflictException")
	if again.status != 200 || again.body["status"] != "DELETING" {
		t.Fatalf("a repeated DeleteCluster reports DELETING: %s", again.raw)
	}
	d.wait(2 * dsqlSecond)
	gone := d.get("us-east-1", id)
	expect(t, gone, 404, "ResourceNotFoundException")
	if gone.body["resourceId"] != id || gone.body["resourceType"] != "cluster" {
		t.Fatalf("the modeled not-found members name the cluster: %s", gone.raw)
	}
	if clusters, _ := d.call("us-east-1", "GET", "/cluster", nil).body["clusters"].([]any); len(clusters) != 0 {
		t.Fatalf("a removed cluster is not listed: %v", clusters)
	}
}

func TestDSQLDeletionProtectionRefusesDeleteUntilTurnedOff(t *testing.T) {
	d := newDSQLTest(t)
	id, _ := d.create("us-east-1", map[string]any{"deletionProtectionEnabled": true})
	d.wait(2 * dsqlSecond)
	d.status("us-east-1", id)
	before := d.snapshot()
	refused := d.call("us-east-1", "DELETE", "/cluster/"+id, nil)
	d.refused("delete of a protected cluster", before, refused, 400, "ValidationException")
	if refused.body["reason"] != "deletionProtectionEnabled" {
		t.Fatalf("the modeled reason names deletion protection: %s", refused.raw)
	}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false}), 200, "")
	d.wait(2 * dsqlSecond)
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+id, nil), 200, "")
}

func TestDSQLClientTokensReplayTheSameRequestAndRefuseADifferentOne(t *testing.T) {
	d := newDSQLTest(t)
	input := unprotected(map[string]any{"clientToken": "create-1"})
	first := d.call("us-east-1", "POST", "/cluster", input)
	expect(t, first, 200, "")
	id := str(first.body["identifier"])
	d.wait(2 * dsqlSecond)
	replay := d.call("us-east-1", "POST", "/cluster", input)
	if replay.status != 200 || replay.body["identifier"] != id || replay.raw != first.raw {
		t.Fatalf("the same token and input replay the stored result: %s", replay.raw)
	}
	before := d.snapshot()
	d.refused("create token with other input", before, d.call("us-east-1", "POST", "/cluster", map[string]any{"clientToken": "create-1"}), 409, "ConflictException")
	if clusters, _ := d.call("us-east-1", "GET", "/cluster", nil).body["clusters"].([]any); len(clusters) != 1 {
		t.Fatalf("a replayed create adds no cluster: %v", clusters)
	}
	other, _ := d.create("ap-northeast-1", input)
	if other == id {
		t.Fatal("client tokens are scoped to one Region")
	}

	update := map[string]any{"deletionProtectionEnabled": true, "clientToken": "update-1"}
	changed := d.call("us-east-1", "POST", "/cluster/"+id, update)
	expect(t, changed, 200, "")
	before = d.snapshot()
	// Without the receipt this second call would be refused: the cluster is UPDATING.
	if again := d.call("us-east-1", "POST", "/cluster/"+id, update); again.status != 200 || again.raw != changed.raw || d.snapshot() != before {
		t.Fatalf("an update replays without a second change: %s", again.raw)
	}
	d.refused("update token with other input", before, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false, "clientToken": "update-1"}), 409, "ConflictException")
	d.wait(2 * dsqlSecond)
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false}), 200, "")
	d.wait(2 * dsqlSecond)

	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"dsql:DbConnect","Resource":"*"}]}`
	put := map[string]any{"policy": policy, "clientToken": "put-1"}
	if v := d.call("us-east-1", "POST", "/cluster/"+id+"/policy", put); v.body["policyVersion"] != "1" {
		t.Fatalf("first policy version %s", v.raw)
	}
	if v := d.call("us-east-1", "POST", "/cluster/"+id+"/policy", put); v.body["policyVersion"] != "1" {
		t.Fatalf("a replayed PutClusterPolicy stores no second version: %s", v.raw)
	}
	if v := d.call("us-east-1", "GET", "/cluster/"+id+"/policy", nil); v.body["policyVersion"] != "1" {
		t.Fatalf("the policy version after a replay is %s", v.raw)
	}
	removed := d.call("us-east-1", "DELETE", "/cluster/"+id+"/policy?client-token=drop-1", nil)
	if again := d.call("us-east-1", "DELETE", "/cluster/"+id+"/policy?client-token=drop-1", nil); removed.status != 200 || again.raw != removed.raw {
		t.Fatalf("a replayed DeleteClusterPolicy answers the deleted version again: %s then %s", removed.raw, again.raw)
	}

	deleted := d.call("us-east-1", "DELETE", "/cluster/"+id+"?client-token=delete-1", nil)
	expect(t, deleted, 200, "")
	if again := d.call("us-east-1", "DELETE", "/cluster/"+id+"?client-token=delete-1", nil); again.raw != deleted.raw {
		t.Fatalf("a replayed delete answers the stored result: %s", again.raw)
	}
	// The engine's budget of 10,000 live tokens bounds the receipts too.
	if _, err := d.db.Exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000) INSERT INTO aws_dsql_receipts SELECT 'eu-west-1','CreateCluster','fill-'||i,'f','{}',? FROM n", d.now.Unix()); err != nil {
		t.Fatal(err)
	}
	before = d.snapshot()
	d.refused("a token beyond the budget", before, d.call("us-east-1", "POST", "/cluster", map[string]any{"clientToken": "one-more"}), 402, "ServiceQuotaExceededException")
	// A receipt expires with the engine's 24 hour token lifetime.
	d.wait(25 * time.Hour)
	if fresh := d.call("us-east-1", "POST", "/cluster", input); fresh.status != 200 || fresh.body["identifier"] == id {
		t.Fatalf("an expired token creates a new cluster: %s", fresh.raw)
	}
}

func TestDSQLCustomerManagedKeyMustBeAnEnabledNativeKMSKey(t *testing.T) {
	d := newDSQLTest(t)
	const key = "1234abcd-12ab-34cd-56ef-1234567890ab"
	keyARN := "arn:aws:kms:us-east-1:000000000000:key/" + key
	d.keys["us-east-1/"+key] = "Enabled"
	d.keys["us-east-1/disabled"] = "Disabled"
	for _, supplied := range []string{key, keyARN} {
		created := d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"kmsEncryptionKey": supplied}))
		expect(t, created, 200, "")
		enc, _ := created.body["encryptionDetails"].(map[string]any)
		if enc["encryptionType"] != "CUSTOMER_MANAGED_KMS_KEY" || enc["kmsKeyArn"] != keyARN || enc["encryptionStatus"] != "ENABLED" {
			t.Fatalf("key %s: %v", supplied, enc)
		}
	}
	id, _ := d.create("us-east-1", unprotected(nil))
	d.wait(2 * dsqlSecond)
	d.status("us-east-1", id)
	before := d.snapshot()
	for name, supplied := range map[string]string{
		"a key that does not exist":      "00000000-0000-0000-0000-000000000000",
		"a disabled key":                 "disabled",
		"an alias":                       "alias/app",
		"an alias ARN":                   "arn:aws:kms:us-east-1:000000000000:alias/app",
		"the key ARN of another Region":  "arn:aws:kms:us-west-2:000000000000:key/" + key,
		"the key ARN of another account": "arn:aws:kms:us-east-1:111111111111:key/" + key,
	} {
		d.refused("create with "+name, before, d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"kmsEncryptionKey": supplied})), 400, "ValidationException")
		d.refused("update to "+name, before, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"kmsEncryptionKey": supplied}), 400, "ValidationException")
	}
	d.refused("a key of this Region used in another", before, d.call("us-west-2", "POST", "/cluster", unprotected(map[string]any{"kmsEncryptionKey": key})), 400, "ValidationException")

	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"kmsEncryptionKey": key}), 200, "")
	got := d.get("us-east-1", id)
	if enc := got.body["encryptionDetails"].(map[string]any); got.body["status"] != "UPDATING" || enc["encryptionStatus"] != "UPDATING" || enc["kmsKeyArn"] != keyARN {
		t.Fatalf("a key change is UPDATING first: %v", got.body)
	}
	d.wait(2 * dsqlSecond)
	got = d.get("us-east-1", id)
	if enc := got.body["encryptionDetails"].(map[string]any); got.body["status"] != "ACTIVE" || enc["encryptionStatus"] != "ENABLED" || enc["encryptionType"] != "CUSTOMER_MANAGED_KMS_KEY" {
		t.Fatalf("the key change settles to ENABLED: %v", got.body)
	}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"kmsEncryptionKey": "AWS_OWNED_KMS_KEY"}), 200, "")
	if enc := d.get("us-east-1", id).body["encryptionDetails"].(map[string]any); enc["encryptionType"] != "AWS_OWNED_KMS_KEY" || enc["encryptionStatus"] != "ENABLED" || enc["kmsKeyArn"] != nil {
		t.Fatalf("the AWS owned key replaces the customer managed key: %v", enc)
	}

	cfg := d.engine.cfg
	cfg.KMSKey = nil
	d.restart(cfg)
	before = d.snapshot()
	d.refused("a customer managed key without native KMS", before, d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"kmsEncryptionKey": key})), 400, "ValidationException")
	expect(t, d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"kmsEncryptionKey": "AWS_OWNED_KMS_KEY"})), 200, "")
}

func TestDSQLMultiRegionPeeringWorkflow(t *testing.T) {
	d := newDSQLTest(t)
	single, _ := d.create("us-east-1", unprotected(nil))
	created := d.call("us-east-1", "POST", "/cluster", dsqlRegions("us-west-2"))
	expect(t, created, 200, "")
	a, aARN := str(created.body["identifier"]), str(created.body["arn"])
	if regions := created.body["multiRegionProperties"].(map[string]any); created.body["status"] != "PENDING_SETUP" || regions["witnessRegion"] != "us-west-2" || len(regions["clusters"].([]any)) != 1 || regions["clusters"].([]any)[0] != aARN {
		t.Fatalf("a cluster with only a witness waits in PENDING_SETUP and lists itself: %v", created.body)
	}
	d.wait(time.Hour)
	if got := d.status("us-east-1", a); got != "PENDING_SETUP" {
		t.Fatalf("an unpeered cluster stays PENDING_SETUP, got %s", got)
	}
	b, bARN := d.create("ap-northeast-1", dsqlRegions("us-west-2", aARN))
	if d.status("ap-northeast-1", b) != "PENDING_SETUP" || d.status("us-east-1", a) != "PENDING_SETUP" {
		t.Fatal("naming a peer from one side does not complete the peering")
	}
	// The official examples list the cluster's own ARN beside its peer.
	peered := d.call("us-east-1", "POST", "/cluster/"+a, dsqlRegions("", aARN, bARN))
	expect(t, peered, 200, "")
	if peered.body["status"] != "CREATING" || d.status("us-east-1", a) != "CREATING" || d.status("ap-northeast-1", b) != "CREATING" {
		t.Fatalf("mutual naming with one witness moves both clusters to CREATING: %s", peered.raw)
	}
	d.wait(2 * dsqlSecond)
	for region, id := range map[string]string{"us-east-1": a, "ap-northeast-1": b} {
		got := d.get(region, id)
		regions, _ := got.body["multiRegionProperties"].(map[string]any)
		if got.body["status"] != "ACTIVE" || regions["witnessRegion"] != "us-west-2" || len(regions["clusters"].([]any)) != 2 {
			t.Fatalf("peered cluster in %s: %v", region, got.body)
		}
	}
	if got := d.get("us-east-1", single); got.body["status"] != "ACTIVE" || got.body["multiRegionProperties"] != nil {
		t.Fatalf("a single-Region cluster is unaffected: %v", got.body)
	}
	before := d.snapshot()
	d.refused("multiRegionProperties after peering", before, d.call("us-east-1", "POST", "/cluster/"+a, dsqlRegions("eu-west-1")), 400, "ValidationException")
	d.refused("delete of a protected peer", before, d.call("us-east-1", "DELETE", "/cluster/"+a, nil), 400, "ValidationException")

	for region, id := range map[string]string{"us-east-1": a, "ap-northeast-1": b} {
		expect(t, d.call(region, "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false}), 200, "")
	}
	d.wait(2 * dsqlSecond)
	first := d.call("us-east-1", "DELETE", "/cluster/"+a, nil)
	expect(t, first, 200, "")
	d.wait(time.Hour)
	if first.body["status"] != "PENDING_DELETE" || d.status("us-east-1", a) != "PENDING_DELETE" || d.status("ap-northeast-1", b) != "ACTIVE" {
		t.Fatalf("the first deleted peer waits in PENDING_DELETE while the other stays ACTIVE: %s", first.raw)
	}
	before = d.snapshot()
	d.refused("update of a peer in PENDING_DELETE", before, d.call("us-east-1", "POST", "/cluster/"+a, map[string]any{"deletionProtectionEnabled": true}), 409, "ConflictException")
	if again := d.call("us-east-1", "DELETE", "/cluster/"+a, nil); again.body["status"] != "PENDING_DELETE" || d.snapshot() != before {
		t.Fatalf("a repeated delete of a waiting peer changes nothing: %s", again.raw)
	}
	second := d.call("ap-northeast-1", "DELETE", "/cluster/"+b, nil)
	if second.body["status"] != "PENDING_DELETE" || d.status("us-east-1", a) != "PENDING_DELETE" {
		t.Fatalf("the second deleted peer is PENDING_DELETE too: %s", second.raw)
	}
	d.wait(2 * dsqlSecond)
	if d.status("us-east-1", a) != "DELETING" || d.status("ap-northeast-1", b) != "DELETING" {
		t.Fatal("both peers move to DELETING together")
	}
	d.wait(2 * dsqlSecond)
	expect(t, d.get("us-east-1", a), 404, "ResourceNotFoundException")
	expect(t, d.get("ap-northeast-1", b), 404, "ResourceNotFoundException")
	if d.status("us-east-1", single) != "ACTIVE" {
		t.Fatal("deleting the peers leaves the single-Region cluster")
	}
}

func TestDSQLPeeringRefusalsChangeNothing(t *testing.T) {
	d := newDSQLTest(t)
	single, singleARN := d.create("ap-northeast-1", unprotected(nil))
	d.wait(2 * dsqlSecond)
	d.status("ap-northeast-1", single)
	_, inWitness := d.create("us-west-2", dsqlRegions("eu-west-1"))
	_, otherWitness := d.create("ap-northeast-1", dsqlRegions("eu-west-1"))
	waiting, waitingARN := d.create("ap-northeast-1", dsqlRegions("us-west-2"))
	taken, takenARN := d.create("eu-west-1", dsqlRegions("us-west-2", waitingARN))
	local, _ := d.create("us-east-1", dsqlRegions("us-west-2"))
	_, spareARN := d.create("eu-west-1", dsqlRegions("us-west-2"))
	leaving, leavingARN := d.create("ap-northeast-1", unprotected(dsqlRegions("us-west-2")))
	expect(t, d.call("ap-northeast-1", "DELETE", "/cluster/"+leaving, nil), 200, "")
	missing := "arn:aws:dsql:ap-northeast-1:000000000000:cluster/" + strings.Repeat("z", 26)
	before := d.snapshot()
	creates := map[string]map[string]any{
		"the witness is the cluster's Region":   dsqlRegions("us-east-1"),
		"the witness is not a simulator Region": dsqlRegions("eu-central-1"),
		"a peer without a witness":              dsqlRegions("", waitingARN),
		"empty multiRegionProperties":           dsqlRegions(""),
		"a peer in the cluster's own Region":    dsqlRegions("us-west-2", "arn:aws:dsql:us-east-1:000000000000:cluster/"+local),
		"a peer of another account":             dsqlRegions("us-west-2", strings.Replace(waitingARN, "000000000000", "111111111111", 1)),
		"a peer outside the simulator Regions":  dsqlRegions("us-west-2", strings.Replace(waitingARN, "ap-northeast-1", "eu-central-1", 1)),
		"two peers":                             dsqlRegions("us-west-2", waitingARN, spareARN),
		"a peer that does not exist":            dsqlRegions("us-west-2", missing),
		"a peer in the witness Region":          dsqlRegions("us-west-2", inWitness),
		"a peer with another witness":           dsqlRegions("us-west-2", otherWitness),
		"a single-Region peer":                  dsqlRegions("us-west-2", singleARN),
		"a peer that is being deleted":          dsqlRegions("us-west-2", leavingARN),
	}
	for name, input := range creates {
		d.refused("create with "+name, before, d.call("us-east-1", "POST", "/cluster", input), 400, "ValidationException")
	}
	// UpdateCluster applies the same input rules to the member it is sent.
	for name, input := range map[string]map[string]any{
		"the witness is the cluster's Region":   dsqlRegions("us-east-1"),
		"the witness is not a simulator Region": dsqlRegions("eu-central-1"),
		"empty multiRegionProperties":           dsqlRegions(""),
		"a peer in the cluster's own Region":    dsqlRegions("", "arn:aws:dsql:us-east-1:000000000000:cluster/"+strings.Repeat("y", 26)),
		"a peer of another account":             dsqlRegions("", strings.Replace(waitingARN, "000000000000", "111111111111", 1)),
		"two peers":                             dsqlRegions("", waitingARN, spareARN),
	} {
		d.refused("update with "+name, before, d.call("us-east-1", "POST", "/cluster/"+local, input), 400, "ValidationException")
	}
	absent := d.call("us-east-1", "POST", "/cluster/"+local, dsqlRegions("", missing))
	d.refused("update naming a peer that does not exist", before, absent, 404, "ResourceNotFoundException")
	if absent.body["resourceId"] != missing {
		t.Fatalf("the missing peer is named: %s", absent.raw)
	}
	// waiting is named by taken, and names nobody: a third cluster may not claim taken.
	d.refused("update naming a peer that names another cluster", before, d.call("us-east-1", "POST", "/cluster/"+local, dsqlRegions("", takenARN)), 400, "ValidationException")
	d.refused("update naming a peer with another witness", before, d.call("us-east-1", "POST", "/cluster/"+local, dsqlRegions("eu-west-1", waitingARN)), 400, "ValidationException")
	d.refused("multiRegionProperties on a single-Region cluster", before, d.call("ap-northeast-1", "POST", "/cluster/"+single, dsqlRegions("us-west-2")), 400, "ValidationException")

	// A cluster that waits for setup can drop the peer it named and take another.
	dropped := d.call("eu-west-1", "POST", "/cluster/"+taken, map[string]any{"multiRegionProperties": map[string]any{"clusters": []string{}}})
	expect(t, dropped, 200, "")
	if clusters := d.get("eu-west-1", taken).body["multiRegionProperties"].(map[string]any)["clusters"].([]any); dropped.body["status"] != "PENDING_SETUP" || len(clusters) != 1 || clusters[0] != takenARN {
		t.Fatalf("an empty clusters list removes the named peer: %v", clusters)
	}
	// Deleting a cluster that only waits for setup needs no peer.
	expect(t, d.call("ap-northeast-1", "POST", "/cluster/"+waiting, map[string]any{"deletionProtectionEnabled": false}), 200, "")
	if deleted := d.call("ap-northeast-1", "DELETE", "/cluster/"+waiting, nil); deleted.body["status"] != "DELETING" {
		t.Fatalf("a cluster in PENDING_SETUP is deleted directly: %s", deleted.raw)
	}
}

func TestDSQLClusterPolicyVersionsAndConflicts(t *testing.T) {
	d := newDSQLTest(t)
	id, _ := d.create("us-east-1", unprotected(nil))
	path := "/cluster/" + id + "/policy"
	policy := func(sid string) string {
		return `{"Version":"2012-10-17","Statement":[{"Sid":"` + sid + `","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:role/reader"},"Action":"dsql:DbConnect","Resource":"*"}]}`
	}
	none := d.call("us-east-1", "GET", path, nil)
	expect(t, none, 404, "ResourceNotFoundException")
	if none.body["resourceId"] != id || none.body["resourceType"] != "policy" {
		t.Fatalf("a cluster without a policy answers the modeled not-found members: %s", none.raw)
	}
	before := d.snapshot()
	d.refused("delete without a policy", before, d.call("us-east-1", "DELETE", path, nil), 404, "ResourceNotFoundException")
	d.refused("expected version without a policy", before, d.call("us-east-1", "POST", path, map[string]any{"policy": policy("a"), "expectedPolicyVersion": "1"}), 409, "ConflictException")
	d.refused("a policy over 20480 characters", before, d.call("us-east-1", "POST", path, map[string]any{"policy": policy(strings.Repeat("a", 20480))}), 400, "ValidationException")

	if put := d.call("us-east-1", "POST", path, map[string]any{"policy": policy("a")}); put.status != 200 || put.body["policyVersion"] != "1" {
		t.Fatalf("the first policy is version 1: %s", put.raw)
	}
	if got := d.call("us-east-1", "GET", path, nil); got.body["policy"] != policy("a") || got.body["policyVersion"] != "1" {
		t.Fatalf("the stored policy text is returned unchanged: %s", got.raw)
	}
	if put := d.call("us-east-1", "POST", path, map[string]any{"policy": policy("b"), "expectedPolicyVersion": "1"}); put.body["policyVersion"] != "2" {
		t.Fatalf("a change with the current version is version 2: %s", put.raw)
	}
	before = d.snapshot()
	d.refused("put with a stale version", before, d.call("us-east-1", "POST", path, map[string]any{"policy": policy("c"), "expectedPolicyVersion": "1"}), 409, "ConflictException")
	d.refused("delete with a stale version", before, d.call("us-east-1", "DELETE", path+"?expected-policy-version=1", nil), 409, "ConflictException")
	if got := d.call("us-east-1", "GET", path, nil); got.body["policy"] != policy("b") || got.body["policyVersion"] != "2" {
		t.Fatalf("a refused change leaves version 2: %s", got.raw)
	}

	// Both the policy and its version survive a restart.
	d.restart(d.engine.cfg)
	if got := d.call("us-east-1", "GET", path, nil); got.body["policy"] != policy("b") || got.body["policyVersion"] != "2" {
		t.Fatalf("after a restart: %s", got.raw)
	}
	if removed := d.call("us-east-1", "DELETE", path+"?expected-policy-version=2", nil); removed.status != 200 || removed.body["policyVersion"] != "2" {
		t.Fatalf("DeleteClusterPolicy answers the deleted version: %s", removed.raw)
	}
	expect(t, d.call("us-east-1", "GET", path, nil), 404, "ResourceNotFoundException")
	if put := d.call("us-east-1", "POST", path, map[string]any{"policy": policy("d")}); put.body["policyVersion"] != "3" {
		t.Fatalf("a policy after a deleted one continues the sequence: %s", put.raw)
	}

	missing := "/cluster/" + strings.Repeat("z", 26) + "/policy"
	before = d.snapshot()
	d.refused("put on a missing cluster", before, d.call("us-east-1", "POST", missing, map[string]any{"policy": policy("a")}), 404, "ResourceNotFoundException")
	d.refused("get on a missing cluster", before, d.call("us-east-1", "GET", missing, nil), 404, "ResourceNotFoundException")
	d.refused("delete on a missing cluster", before, d.call("us-east-1", "DELETE", missing, nil), 404, "ResourceNotFoundException")

	with, _ := d.create("us-east-1", unprotected(map[string]any{"policy": policy("made")}))
	if got := d.call("us-east-1", "GET", "/cluster/"+with+"/policy", nil); got.body["policy"] != policy("made") || got.body["policyVersion"] != "1" {
		t.Fatalf("CreateCluster stores its policy as version 1: %s", got.raw)
	}
	d.wait(2 * dsqlSecond)
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+with, nil), 200, "")
	d.wait(2 * dsqlSecond)
	expect(t, d.get("us-east-1", with), 404, "ResourceNotFoundException")
	if strings.Contains(d.snapshot(), "made") {
		t.Fatal("the policy of a removed cluster is removed with it")
	}
}

func TestDSQLPolicyStructureRules(t *testing.T) {
	d := newDSQLTest(t)
	id, _ := d.create("us-east-1", unprotected(nil))
	path := "/cluster/" + id + "/policy"
	statement := func(body string) string { return `{"Version":"2012-10-17","Statement":[` + body + `]}` }
	role := `"Principal":{"AWS":"arn:aws:iam::000000000000:role/reader"}`
	before := d.snapshot()
	for name, policy := range map[string]string{
		"text that is not JSON":             `{"Version":`,
		"a JSON array":                      `[]`,
		"JSON null":                         `null`,
		"two JSON values":                   statement(`{"Effect":"Deny",`+role+`,"Action":"*","Resource":"*"}`) + `{}`,
		"no Version":                        `{"Statement":[{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*"}]}`,
		"an older Version":                  `{"Version":"2008-10-17","Statement":[{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*"}]}`,
		"an unknown policy element":         `{"Version":"2012-10-17","Statement":[{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*"}],"Extra":1}`,
		"no statement":                      statement(``),
		"a Statement that is a string":      `{"Version":"2012-10-17","Statement":"all"}`,
		"a statement that is not object":    statement(`"all"`),
		"no Effect":                         statement(`{` + role + `,"Action":"dsql:DbConnect","Resource":"*"}`),
		"no Principal":                      statement(`{"Effect":"Deny","Action":"dsql:DbConnect","Resource":"*"}`),
		"a Principal string":                statement(`{"Effect":"Deny","Principal":"arn:aws:iam::000000000000:root","Action":"dsql:DbConnect","Resource":"*"}`),
		"a service principal":               statement(`{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"dsql:DbConnect","Resource":"*"}`),
		"a federated principal":             statement(`{"Effect":"Allow","Principal":{"Federated":"cognito-identity.amazonaws.com"},"Action":"dsql:DbConnect","Resource":"*"}`),
		"an empty AWS principal list":       statement(`{"Effect":"Allow","Principal":{"AWS":[]},"Action":"dsql:DbConnect","Resource":"*"}`),
		"NotPrincipal":                      statement(`{"Effect":"Deny","NotPrincipal":{"AWS":"000000000000"},"Action":"dsql:DbConnect","Resource":"*"}`),
		"NotResource":                       statement(`{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","NotResource":"*"}`),
		"NotAction":                         statement(`{"Effect":"Deny",` + role + `,"NotAction":"dsql:DbConnect","Resource":"*"}`),
		"no Action":                         statement(`{"Effect":"Deny",` + role + `,"Resource":"*"}`),
		"an Action that is a number":        statement(`{"Effect":"Deny",` + role + `,"Action":1,"Resource":"*"}`),
		"no Resource":                       statement(`{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect"}`),
		"a policy variable in Resource":     statement(`{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"arn:aws:dsql:*:*:cluster/${aws:username}"}`),
		"a Condition that is not object":    statement(`{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*","Condition":"always"}`),
		"Allow for every principal":         statement(`{"Effect":"Allow","Principal":"*","Action":"dsql:DbConnect","Resource":"*"}`),
		"Allow for every AWS principal":     statement(`{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::000000000000:root","*"]},"Action":"dsql:DbConnect","Resource":"*"}`),
		"Allow for everyone on condition":   statement(`{"Effect":"Allow","Principal":"*","Action":"dsql:DbConnect","Resource":"*","Condition":{"StringEquals":{"aws:PrincipalAccount":"000000000000"}}}`),
		"a valid then an invalid statement": statement(`{"Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*"},{"Effect":"Maybe",` + role + `,"Action":"*","Resource":"*"}`),
	} {
		refused := d.call("us-east-1", "POST", path, map[string]any{"policy": policy})
		d.refused("a policy with "+name, before, refused, 400, "ValidationException")
		if refused.body["reason"] != "fieldValidationFailed" {
			t.Fatalf("%s: the modeled reason is fieldValidationFailed: %s", name, refused.raw)
		}
		// AWS documents the first two elements as unsupported; the third is a simulator bound.
		if source := map[string]string{"NotPrincipal": "Aurora DSQL does not support", "NotResource": "Aurora DSQL does not support", "NotAction": "The simulator does not analyse"}[name]; !strings.Contains(refused.raw, source) {
			t.Fatalf("%s: the message says whose rule it is: %s", name, refused.raw)
		}
	}
	version := 0
	for name, policy := range map[string]string{
		"one statement object":          `{"Version":"2012-10-17","Id":"p","Statement":{"Sid":"one","Effect":"Deny",` + role + `,"Action":"dsql:DbConnect","Resource":"*"}}`,
		"lists and a condition":         statement(`{"Effect":"Allow","Principal":{"AWS":["000000000000","arn:aws:iam::000000000000:role/reader"]},"Action":["dsql:DbConnect","dsql:DbConnectAdmin"],"Resource":["*"],"Condition":{"Bool":{"aws:SecureTransport":"true"}}}`),
		"Deny for every principal":      statement(`{"Effect":"Deny","Principal":"*","Action":"dsql:DbConnectAdmin","Resource":"*"}`),
		"Deny of one management action": statement(`{"Effect":"Deny","Principal":{"AWS":"*"},"Action":"dsql:DeleteClusterPolicy","Resource":"*"}`),
	} {
		version++
		if put := d.call("us-east-1", "POST", path, map[string]any{"policy": policy}); put.status != 200 || put.body["policyVersion"] != string(rune('0'+version)) {
			t.Fatalf("%s is accepted as version %d: %s", name, version, put.raw)
		}
	}
}

func TestDSQLLockoutSafetyCheckRefusesAPolicyThatLocksTheCallerOut(t *testing.T) {
	d := newDSQLTest(t)
	d.principal = "team-a"
	id, arn := d.create("us-east-1", unprotected(nil))
	other, otherARN := d.create("us-east-1", unprotected(nil))
	path := "/cluster/" + id + "/policy"
	deny := func(principal, actions, resource string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":` + principal + `,"Action":` + actions + `,"Resource":"` + resource + `"}]}`
	}
	both := `["dsql:PutClusterPolicy","dsql:DeleteClusterPolicy"]`
	before := d.snapshot()
	for name, policy := range map[string]string{
		"every principal":              deny(`"*"`, both, "*"),
		"every AWS principal":          deny(`{"AWS":"*"}`, both, arn),
		"the account":                  deny(`{"AWS":"000000000000"}`, `"dsql:*"`, arn),
		"the account root":             deny(`{"AWS":"arn:aws:iam::000000000000:root"}`, `"*"`, "*"),
		"the caller's role":            deny(`{"AWS":["arn:aws:iam::000000000000:role/other","arn:aws:iam::000000000000:role/team-a"]}`, `"dsql:*ClusterPolicy"`, "arn:aws:dsql:us-east-1:000000000000:cluster/*"),
		"the caller's user":            deny(`{"AWS":"arn:aws:iam::000000000000:user/team-a"}`, both, arn),
		"a session of the caller role": deny(`{"AWS":"arn:aws:sts::000000000000:assumed-role/team-a/cli"}`, both, arn),
		"two statements, one action each": `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"dsql:PutClusterPolicy","Resource":"*"},` +
			`{"Effect":"Deny","Principal":"*","Action":"dsql:DeleteClusterPolicy","Resource":"*","Condition":{"Bool":{"aws:SecureTransport":"false"}}}]}`,
	} {
		d.refused("a policy that denies "+name+" both actions", before, d.call("us-east-1", "POST", path, map[string]any{"policy": policy}), 400, "ValidationException")
		d.refused("the same policy with the bypass off", before, d.call("us-east-1", "POST", path, map[string]any{"policy": policy, "bypassPolicyLockoutSafetyCheck": false}), 400, "ValidationException")
		d.refused("CreateCluster with that policy", before, d.call("us-east-1", "POST", "/cluster", map[string]any{"policy": strings.ReplaceAll(policy, arn, "*")}), 400, "ValidationException")
	}
	d.refused("the bypass without a policy", before, d.call("us-east-1", "POST", "/cluster", map[string]any{"bypassPolicyLockoutSafetyCheck": true}), 400, "ValidationException")

	version := 0
	for name, policy := range map[string]string{
		"only PutClusterPolicy":       deny(`"*"`, `"dsql:PutClusterPolicy"`, "*"),
		"another role":                deny(`{"AWS":"arn:aws:iam::000000000000:role/team-b"}`, both, "*"),
		"another account":             deny(`{"AWS":"111111111111"}`, both, "*"),
		"both actions on another ARN": deny(`"*"`, both, otherARN),
	} {
		version++
		if put := d.call("us-east-1", "POST", path, map[string]any{"policy": policy}); put.status != 200 || put.body["policyVersion"] != string(rune('0'+version)) {
			t.Fatalf("a policy that denies %s does not lock the caller out: %s", name, put.raw)
		}
	}
	locked := deny(`"*"`, both, "*")
	if put := d.call("us-east-1", "POST", path, map[string]any{"policy": locked, "bypassPolicyLockoutSafetyCheck": true}); put.status != 200 || put.body["policyVersion"] != "5" {
		t.Fatalf("the bypass accepts the locking policy: %s", put.raw)
	}
	// The stored policy is not evaluated: the identity policy still decides.
	if got := d.call("us-east-1", "GET", path, nil); got.status != 200 || got.body["policy"] != locked {
		t.Fatalf("the locking policy is stored and readable: %s", got.raw)
	}
	expect(t, d.call("us-east-1", "DELETE", path, nil), 200, "")
	created := d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"policy": locked, "bypassPolicyLockoutSafetyCheck": true}))
	expect(t, created, 200, "")
	if d.status("us-east-1", other) == "" {
		t.Fatal("the other cluster is readable")
	}
}

func TestDSQLAuthorizationPrecedesDisclosure(t *testing.T) {
	d := newDSQLTest(t)
	id, arn := d.create("us-east-1", unprotected(nil))
	d.wait(2 * dsqlSecond)
	d.status("us-east-1", id)
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"111111111111"},"Action":"dsql:DbConnect","Resource":"*"}]}`
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id+"/policy", map[string]any{"policy": policy}), 200, "")
	missing := strings.Repeat("z", 26)
	calls := []struct {
		action, method, suffix string
		input                  map[string]any
	}{
		{"dsql:GetCluster", "GET", "", nil},
		{"dsql:UpdateCluster", "POST", "", map[string]any{"deletionProtectionEnabled": true}},
		{"dsql:DeleteCluster", "DELETE", "", nil},
		{"dsql:PutClusterPolicy", "POST", "/policy", map[string]any{"policy": policy}},
		{"dsql:GetClusterPolicy", "GET", "/policy", nil},
		{"dsql:DeleteClusterPolicy", "DELETE", "/policy", nil},
	}
	before := d.snapshot()
	for _, c := range calls {
		// One explicit deny scoped to the cluster ARN, and one for the action anywhere.
		for _, rule := range []string{c.action + " " + arn, c.action} {
			d.policy.deny = map[string]bool{rule: true}
			existing := d.call("us-east-1", c.method, "/cluster/"+id+c.suffix, c.input)
			d.refused(c.action+" denied on a cluster that exists", before, existing, 403, "AccessDeniedException")
			if existing.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s: the decision header is %q", c.action, existing.header.Get("X-Simulator-IAM-Decision"))
			}
		}
		absent := d.call("us-east-1", c.method, "/cluster/"+missing+c.suffix, c.input)
		d.refused(c.action+" denied on a cluster that does not exist", before, absent, 403, "AccessDeniedException")
	}
	d.policy.deny = map[string]bool{}
	implicit := d.engine.cfg
	implicit.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	d.restart(implicit)
	for _, c := range calls {
		d.refused(c.action+" without an allow", before, d.call("us-east-1", c.method, "/cluster/"+id+c.suffix, c.input), 403, "AccessDeniedException")
	}
	d.refused("CreateCluster without an allow", before, d.call("us-east-1", "POST", "/cluster", map[string]any{}), 403, "AccessDeniedException")
	d.refused("ListClusters without an allow", before, d.call("us-east-1", "GET", "/cluster", nil), 403, "AccessDeniedException")
	implicit.Authorize = d.policy.authorize
	d.restart(implicit)

	peer, peerARN := d.create("ap-northeast-1", dsqlRegions("us-west-2"))
	local, _ := d.create("us-east-1", dsqlRegions("us-west-2", peerARN))
	absentPeer := "arn:aws:dsql:ap-northeast-1:000000000000:cluster/" + missing
	before = d.snapshot()
	for name, c := range map[string]struct {
		deny  string
		input map[string]any
	}{
		"CreateCluster":                           {"dsql:CreateCluster", map[string]any{}},
		"TagResource for tags on create":          {"dsql:TagResource", map[string]any{"tags": map[string]any{"team": "a"}}},
		"PutClusterPolicy for a policy on create": {"dsql:PutClusterPolicy", map[string]any{"policy": policy}},
		"PutMultiRegionProperties":                {"dsql:PutMultiRegionProperties", dsqlRegions("us-west-2")},
		"PutWitnessRegion":                        {"dsql:PutWitnessRegion", dsqlRegions("us-west-2")},
		"AddPeerCluster on a peer that exists":    {"dsql:AddPeerCluster " + peerARN, dsqlRegions("us-west-2", peerARN)},
		"AddPeerCluster on a peer that does not":  {"dsql:AddPeerCluster " + absentPeer, dsqlRegions("us-west-2", absentPeer)},
	} {
		d.policy.deny = map[string]bool{c.deny: true}
		d.refused("create denied "+name, before, d.call("us-east-1", "POST", "/cluster", c.input), 403, "AccessDeniedException")
	}
	for name, c := range map[string]struct {
		deny  string
		input map[string]any
	}{
		"PutMultiRegionProperties":      {"dsql:PutMultiRegionProperties", dsqlRegions("eu-west-1")},
		"PutWitnessRegion":              {"dsql:PutWitnessRegion", dsqlRegions("eu-west-1")},
		"AddPeerCluster on a new peer":  {"dsql:AddPeerCluster " + absentPeer, dsqlRegions("", absentPeer)},
		"RemovePeerCluster on the peer": {"dsql:RemovePeerCluster " + peerARN, map[string]any{"multiRegionProperties": map[string]any{"clusters": []string{}}}},
	} {
		d.policy.deny = map[string]bool{c.deny: true}
		d.refused("update denied "+name, before, d.call("us-east-1", "POST", "/cluster/"+local, c.input), 403, "AccessDeniedException")
	}
	// Tags on create need dsql:TagResource only when tags are sent.
	d.policy.deny = map[string]bool{"dsql:TagResource": true}
	expect(t, d.call("us-east-1", "POST", "/cluster", unprotected(nil)), 200, "")
	d.policy.deny = map[string]bool{}
	// dsql:RemovePeerCluster has the removed peer as its resource, so a deny on
	// the cluster's own ARN does not refuse the removal.
	d.policy.deny = map[string]bool{"dsql:RemovePeerCluster arn:aws:dsql:us-east-1:000000000000:cluster/" + local: true}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+local, map[string]any{"multiRegionProperties": map[string]any{"clusters": []string{}}}), 200, "")
	d.policy.deny = map[string]bool{}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+local, dsqlRegions("", peerARN)), 200, "")
	// Keeping the named peer needs neither peer action again.
	d.policy.deny = map[string]bool{"dsql:AddPeerCluster": true, "dsql:RemovePeerCluster": true}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+local, dsqlRegions("", peerARN)), 200, "")
	d.policy.deny = map[string]bool{}
	expect(t, d.call("ap-northeast-1", "POST", "/cluster/"+peer, dsqlRegions("", "arn:aws:dsql:us-east-1:000000000000:cluster/"+local)), 200, "")
}

func TestDSQLRegionHoldsAtMostTwentyClusters(t *testing.T) {
	d := newDSQLTest(t)
	var last string
	for i := 0; i < 20; i++ {
		last, _ = d.create("us-east-1", unprotected(nil))
	}
	before := d.snapshot()
	refused := d.call("us-east-1", "POST", "/cluster", unprotected(nil))
	d.refused("the twenty-first cluster", before, refused, 402, "ServiceQuotaExceededException")
	// The quota members of the official shape are not invented.
	if len(refused.body) != 1 || str(refused.body["message"]) == "" {
		t.Fatalf("quota refusal body: %s", refused.raw)
	}
	d.create("us-west-2", unprotected(nil))
	// A cluster counts until it is removed.
	d.wait(2 * dsqlSecond)
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+last, nil), 200, "")
	expect(t, d.call("us-east-1", "POST", "/cluster", unprotected(nil)), 402, "ServiceQuotaExceededException")
	d.wait(2 * dsqlSecond)
	d.create("us-east-1", unprotected(nil))
}

func TestDSQLRegionsDoNotShareClusters(t *testing.T) {
	d := newDSQLTest(t)
	id, arn := d.create("us-east-1", unprotected(map[string]any{"tags": map[string]any{"team": "a"}}))
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"111111111111"},"Action":"dsql:DbConnect","Resource":"*"}]}`
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id+"/policy", map[string]any{"policy": policy}), 200, "")
	d.wait(2 * dsqlSecond)
	d.status("us-east-1", id)
	before := d.snapshot()
	tags := "/tags/" + url.PathEscape(arn)
	for name, got := range map[string]reply{
		"GetCluster":          d.get("ap-northeast-1", id),
		"UpdateCluster":       d.call("ap-northeast-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": true}),
		"DeleteCluster":       d.call("ap-northeast-1", "DELETE", "/cluster/"+id, nil),
		"PutClusterPolicy":    d.call("ap-northeast-1", "POST", "/cluster/"+id+"/policy", map[string]any{"policy": policy}),
		"GetClusterPolicy":    d.call("ap-northeast-1", "GET", "/cluster/"+id+"/policy", nil),
		"DeleteClusterPolicy": d.call("ap-northeast-1", "DELETE", "/cluster/"+id+"/policy", nil),
		"TagResource":         d.call("ap-northeast-1", "POST", tags, map[string]any{"tags": map[string]any{"x": "y"}}),
		"UntagResource":       d.call("ap-northeast-1", "DELETE", tags+"?tagKeys=team", nil),
		"ListTagsForResource": d.call("ap-northeast-1", "GET", tags, nil),
	} {
		d.refused(name+" from another Region", before, got, 404, "ResourceNotFoundException")
		if got.body["resourceType"] != "cluster" || got.body["resourceId"] == nil {
			t.Fatalf("%s: the modeled not-found members are present: %s", name, got.raw)
		}
	}
	if clusters, _ := d.call("ap-northeast-1", "GET", "/cluster", nil).body["clusters"].([]any); len(clusters) != 0 {
		t.Fatalf("another Region lists no cluster: %v", clusters)
	}
}

func TestDSQLStateSurvivesARestart(t *testing.T) {
	d := newDSQLTest(t)
	a, aARN := d.create("us-east-1", unprotected(dsqlRegions("us-west-2")))
	b, bARN := d.create("ap-northeast-1", unprotected(dsqlRegions("us-west-2", aARN)))
	replayed := d.call("us-east-1", "POST", "/cluster/"+a, map[string]any{"multiRegionProperties": map[string]any{"clusters": []string{bARN}}, "clientToken": "peer-1"})
	expect(t, replayed, 200, "")
	before := d.snapshot()
	d.restart(d.engine.cfg)
	if d.status("us-east-1", a) != "CREATING" || d.status("ap-northeast-1", b) != "CREATING" || d.snapshot() != before {
		t.Fatal("a restart keeps the peering in progress")
	}
	if again := d.call("us-east-1", "POST", "/cluster/"+a, map[string]any{"multiRegionProperties": map[string]any{"clusters": []string{bARN}}, "clientToken": "peer-1"}); again.raw != replayed.raw {
		t.Fatalf("client-token receipts survive a restart: %s", again.raw)
	}
	d.wait(2 * dsqlSecond)
	d.restart(d.engine.cfg)
	if d.status("us-east-1", a) != "ACTIVE" || d.status("ap-northeast-1", b) != "ACTIVE" {
		t.Fatal("the step that came due while the process was down is applied on the next request")
	}
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+a, nil), 200, "")
	d.restart(d.engine.cfg)
	if d.status("us-east-1", a) != "PENDING_DELETE" {
		t.Fatal("a restart keeps PENDING_DELETE")
	}
	expect(t, d.call("ap-northeast-1", "DELETE", "/cluster/"+b, nil), 200, "")
	// Both steps were missed: the peers went through DELETING and are gone.
	d.wait(time.Hour)
	d.restart(d.engine.cfg)
	expect(t, d.get("us-east-1", a), 404, "ResourceNotFoundException")
	expect(t, d.get("ap-northeast-1", b), 404, "ResourceNotFoundException")
}

func TestDSQLRecordsOfTheDescriptorOnlyVersionStillReadAndDelete(t *testing.T) {
	d := newDSQLTest(t)
	id := strings.Repeat("a", 26)
	arn := "arn:aws:dsql:us-east-1:000000000000:cluster/" + id
	keyARN := "arn:aws:kms:us-east-1:000000000000:key/k"
	// The earlier version stored these members and left the status CREATING for good.
	legacy := row{Service: "dsql", Region: "us-east-1", Kind: "cluster", ID: id, Name: id, ARN: arn, Tags: map[string]string{"team": "a"},
		Document: map[string]any{"identifier": id, "arn": arn, "status": "CREATING", "creationTime": "2026-11-01T00:00:00Z", "deletionProtectionEnabled": false,
			"encryptionDetails": map[string]any{"encryptionType": "CUSTOMER_MANAGED_KMS_KEY", "kmsKeyArn": keyARN, "encryptionStatus": "ENABLED"}}}
	tx, err := d.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := insertNewResource(tx, auroraDSQL.resource("cluster"), &legacy, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := d.get("us-east-1", id)
	expect(t, got, 200, "")
	enc, _ := got.body["encryptionDetails"].(map[string]any)
	if got.body["status"] != "ACTIVE" || got.body["arn"] != arn || enc["kmsKeyArn"] != keyARN || got.body["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("an earlier record reads as an ACTIVE cluster with the key ARN it stored: %v", got.body)
	}
	tags := "/tags/" + url.PathEscape(arn)
	expect(t, d.call("us-east-1", "POST", tags, map[string]any{"tags": map[string]any{"stage": "dev"}}), 200, "")
	expect(t, d.call("us-east-1", "DELETE", tags+"?tagKeys=team", nil), 200, "")
	if listed := d.call("us-east-1", "GET", tags, nil); len(listed.body["tags"].(map[string]any)) != 1 || listed.body["tags"].(map[string]any)["stage"] != "dev" {
		t.Fatalf("tags of an earlier record: %s", listed.raw)
	}
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": true}), 200, "")
	d.wait(2 * dsqlSecond)
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+id, nil), 400, "ValidationException")
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": false}), 200, "")
	d.wait(2 * dsqlSecond)
	if deleted := d.call("us-east-1", "DELETE", "/cluster/"+id, nil); deleted.status != 200 || deleted.body["status"] != "DELETING" {
		t.Fatalf("an earlier record is deleted like any other: %s", deleted.raw)
	}
	d.wait(2 * dsqlSecond)
	expect(t, d.get("us-east-1", id), 404, "ResourceNotFoundException")
}

func TestDSQLHasNoSQLEndpointAndNoVpcEndpointServiceName(t *testing.T) {
	d := newDSQLTest(t)
	created := d.call("us-east-1", "POST", "/cluster", unprotected(nil))
	expect(t, created, 200, "")
	id := str(created.body["identifier"])
	d.wait(2 * dsqlSecond)
	for name, got := range map[string]reply{"CreateCluster": created, "GetCluster of an ACTIVE cluster": d.get("us-east-1", id)} {
		if _, present := got.body["endpoint"]; present || strings.Contains(got.raw, "endpoint") {
			t.Fatalf("%s must not present a hostname nothing answers on: %s", name, got.raw)
		}
	}
	expect(t, d.call("us-east-1", "GET", "/clusters/"+id+"/vpc-endpoint-service-name", nil), 501, "UnknownOperationException")
}

func TestDSQLTagLimitsOfTheModelAndTheSimulator(t *testing.T) {
	d := newDSQLTest(t)
	id, arn := d.create("us-east-1", unprotected(map[string]any{"tags": map[string]any{"team": "a"}}))
	tags := "/tags/" + url.PathEscape(arn)
	many := map[string]any{}
	for i := 0; i < 51; i++ {
		many["k"+string(rune('a'+i/26))+string(rune('a'+i%26))] = "v"
	}
	before := d.snapshot()
	for name, input := range map[string]map[string]any{
		"a key of 129 characters":   {strings.Repeat("k", 129): "v"},
		"an empty key":              {"": "v"},
		"a value of 257 characters": {"k": strings.Repeat("v", 257)},
		"a key outside the pattern": {"k!": "v"},
		"51 tags":                   many,
	} {
		d.refused("TagResource with "+name, before, d.call("us-east-1", "POST", tags, map[string]any{"tags": input}), 400, "ValidationException")
		d.refused("CreateCluster with "+name, before, d.call("us-east-1", "POST", "/cluster", map[string]any{"tags": input}), 400, "ValidationException")
	}
	expect(t, d.call("us-east-1", "POST", tags, map[string]any{"tags": map[string]any{"stage": "dev", "team": "b"}}), 200, "")
	if got := d.get("us-east-1", id).body["tags"].(map[string]any); len(got) != 2 || got["team"] != "b" || got["stage"] != "dev" {
		t.Fatalf("tags after TagResource: %v", got)
	}
	absent := d.call("us-east-1", "GET", "/tags/"+url.PathEscape("arn:aws:dsql:us-east-1:000000000000:cluster/"+strings.Repeat("z", 26)), nil)
	expect(t, absent, 404, "ResourceNotFoundException")
	if absent.body["resourceType"] != "cluster" {
		t.Fatalf("tags of a missing cluster: %s", absent.raw)
	}
}

func TestDSQLStorageFailureRollsTheChangeBack(t *testing.T) {
	d := newDSQLTest(t)
	id, _ := d.create("us-east-1", unprotected(nil))
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":"111111111111"},"Action":"dsql:DbConnect","Resource":"*"}]}`
	expect(t, d.call("us-east-1", "POST", "/cluster/"+id+"/policy", map[string]any{"policy": policy}), 200, "")
	d.wait(2 * dsqlSecond)
	d.status("us-east-1", id)
	clusters := func() string {
		var out string
		if err := d.db.QueryRow("SELECT group_concat(id||document||generation,';') FROM aws_catalog_resources WHERE service='dsql'").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := clusters()
	d.faults = nil // The requests below fail because the test takes their tables away.
	// The receipt is written in the same transaction as the change it records.
	if _, err := d.db.Exec("DROP TABLE aws_dsql_receipts"); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]reply{
		"CreateCluster": d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"clientToken": "t"})),
		"UpdateCluster": d.call("us-east-1", "POST", "/cluster/"+id, map[string]any{"deletionProtectionEnabled": true, "clientToken": "t"}),
		"DeleteCluster": d.call("us-east-1", "DELETE", "/cluster/"+id+"?client-token=t", nil),
	} {
		if got.status != 500 || clusters() != before {
			t.Fatalf("%s with a receipt that cannot be stored must fail and change nothing: %d %s", name, got.status, got.raw)
		}
	}
	if _, err := d.db.Exec("DROP TABLE aws_dsql_policies"); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]reply{
		"PutClusterPolicy":    d.call("us-east-1", "POST", "/cluster/"+id+"/policy", map[string]any{"policy": policy}),
		"GetClusterPolicy":    d.call("us-east-1", "GET", "/cluster/"+id+"/policy", nil),
		"DeleteClusterPolicy": d.call("us-east-1", "DELETE", "/cluster/"+id+"/policy", nil),
		"CreateCluster":       d.call("us-east-1", "POST", "/cluster", unprotected(map[string]any{"policy": policy})),
	} {
		if got.status != 500 || clusters() != before {
			t.Fatalf("%s without policy storage must fail and change nothing: %d %s", name, got.status, got.raw)
		}
	}
	// Removing a cluster removes its policy in the same transaction.
	expect(t, d.call("us-east-1", "DELETE", "/cluster/"+id, nil), 200, "")
	d.wait(2 * dsqlSecond)
	if got := d.get("us-east-1", id); got.status != 500 || !strings.Contains(clusters(), id) {
		t.Fatalf("a removal that cannot drop the policy keeps the cluster: %d %s", got.status, got.raw)
	}
}

func TestDSQLClusterThatOnlyNamesAPeerIsDeletedWithoutWaitingForIt(t *testing.T) {
	d := newDSQLTest(t)
	_, partnerARN := d.create("us-east-1", dsqlRegions("us-west-2"))
	named, _ := d.create("ap-northeast-1", unprotected(dsqlRegions("us-west-2", partnerARN)))
	d.wait(time.Hour)
	if got := d.status("ap-northeast-1", named); got != "PENDING_SETUP" {
		t.Fatalf("a cluster whose named peer does not name it back is %s", got)
	}
	deleted := d.call("ap-northeast-1", "DELETE", "/cluster/"+named, nil)
	expect(t, deleted, 200, "")
	if deleted.body["status"] != "DELETING" {
		t.Fatalf("an unpaired cluster must not wait for a peer that never deletes it, got %v", deleted.body["status"])
	}
	d.wait(2 * dsqlSecond)
	expect(t, d.get("ap-northeast-1", named), 404, "ResourceNotFoundException")
}
