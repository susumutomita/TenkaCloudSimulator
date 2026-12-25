package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// eksNow has non-zero milliseconds so a stored time compared at second
// precision would be noticed.
var eksNow = time.Date(2026, 12, 13, 9, 30, 15, 123_000_000, time.UTC)

func newEKSHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, eks)
	h.now = eksNow
	return h
}

func (h *harness) eks(method, path string, input any) reply {
	h.t.Helper()
	return h.eksIn("us-east-1", method, path, input)
}

func (h *harness) eksIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "eks", region)
	return h.do(req)
}

func eksClusterInput(name string, change func(map[string]any)) map[string]any {
	in := map[string]any{
		"name": name, "version": "1.36", "roleArn": "arn:aws:iam::000000000000:role/eks-cluster",
		"resourcesVpcConfig": map[string]any{"subnetIds": []any{"subnet-a", "subnet-b"}},
	}
	if change != nil {
		change(in)
	}
	return in
}

func eksAPICluster(in map[string]any) {
	in["accessConfig"] = map[string]any{"authenticationMode": "API", "bootstrapClusterCreatorAdminPermissions": false}
}

func eksNodegroupInput(name string, change func(map[string]any)) map[string]any {
	in := map[string]any{
		"nodegroupName": name, "subnets": []any{"subnet-a"}, "nodeRole": "arn:aws:iam::000000000000:role/eks-node",
		"scalingConfig": map[string]any{"minSize": 1, "maxSize": 3, "desiredSize": 2},
	}
	if change != nil {
		change(in)
	}
	return in
}

// activeCluster creates a cluster and moves the clock past its creation.
func (h *harness) activeCluster(name string, change func(map[string]any)) map[string]any {
	h.t.Helper()
	r := h.eks("POST", "/clusters", eksClusterInput(name, change))
	expect(h.t, r, 200, "")
	h.now = h.now.Add(eksSettle)
	return r.body["cluster"].(map[string]any)
}

func eksRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='eks'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func eksStatus(t *testing.T, r reply, member string) string {
	t.Helper()
	object, _ := r.body[member].(map[string]any)
	return str(object["status"])
}

func TestEKSClusterLifecycleOverHTTP(t *testing.T) {
	h := newEKSHarness(t)
	created := h.eks("POST", "/clusters", eksClusterInput("demo", func(in map[string]any) {
		in["tags"] = map[string]any{"team": "a"}
		in["clientRequestToken"] = "token-1"
		in["kubernetesNetworkConfig"] = map[string]any{"serviceIpv4Cidr": "10.100.0.0/16"}
	}))
	expect(t, created, 200, "")
	cluster := created.body["cluster"].(map[string]any)
	if cluster["status"] != "CREATING" || cluster["arn"] != "arn:aws:eks:us-east-1:000000000000:cluster/demo" || cluster["version"] != "1.36" {
		t.Fatalf("created %v", cluster)
	}
	if got, ok := cluster["createdAt"].(json.Number); !ok || got.String() != "1797154215.123" {
		t.Fatalf("createdAt wire value %T %v", cluster["createdAt"], cluster["createdAt"])
	}
	vpc := cluster["resourcesVpcConfig"].(map[string]any)
	if vpc["endpointPublicAccess"] != true || vpc["endpointPrivateAccess"] != false || fmt.Sprint(vpc["publicAccessCidrs"]) != "[0.0.0.0/0]" {
		t.Fatalf("vpc defaults %v", vpc)
	}
	access := cluster["accessConfig"].(map[string]any)
	if access["authenticationMode"] != "CONFIG_MAP" || access["bootstrapClusterCreatorAdminPermissions"] != true {
		t.Fatalf("access defaults %v", access)
	}
	if cluster["upgradePolicy"].(map[string]any)["supportType"] != "EXTENDED" || cluster["tags"].(map[string]any)["team"] != "a" ||
		cluster["kubernetesNetworkConfig"].(map[string]any)["ipFamily"] != "ipv4" || cluster["clientRequestToken"] != "token-1" {
		t.Fatalf("cluster %v", cluster)
	}
	for _, private := range []string{eksReadyAt, eksDeleteAt, `"endpoint"`, "certificateAuthority", "identity", "platformVersion"} {
		if strings.Contains(created.raw, private) {
			t.Fatalf("output carries %s: %s", private, created.raw)
		}
	}
	h.now = h.now.Add(eksSettle - time.Millisecond)
	if got := eksStatus(t, h.eks("GET", "/clusters/demo", nil), "cluster"); got != "CREATING" {
		t.Fatalf("status before settle %s", got)
	}
	h.now = h.now.Add(time.Millisecond)
	active := h.eks("GET", "/clusters/demo", nil)
	if got := eksStatus(t, active, "cluster"); got != "ACTIVE" || !strings.Contains(active.raw, `"endpoint":"http://example.com/_eks/us-east-1/demo"`) {
		t.Fatalf("after settle %s", active.raw)
	}
	h.now = h.now.Add(48 * time.Hour)
	if got := eksStatus(t, h.eks("GET", "/clusters/demo", nil), "cluster"); got != "ACTIVE" {
		t.Fatalf("status long after creation %s", got)
	}
	listed := h.eks("GET", "/clusters", nil)
	if fmt.Sprint(listed.body["clusters"]) != "[demo]" {
		t.Fatalf("list %s", listed.raw)
	}
	deleted := h.eks("DELETE", "/clusters/demo", nil)
	expect(t, deleted, 200, "")
	if eksStatus(t, deleted, "cluster") != "DELETING" {
		t.Fatal(deleted.raw)
	}
	expect(t, h.eks("DELETE", "/clusters/demo", nil), 409, "ResourceInUseException")
	h.now = h.now.Add(eksSettle)
	missing := h.eks("GET", "/clusters/demo", nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	if missing.body["clusterName"] != "demo" {
		t.Fatalf("not found members %s", missing.raw)
	}
	if fmt.Sprint(h.eks("GET", "/clusters", nil).body["clusters"]) != "[]" {
		t.Fatal("deleted cluster listed")
	}
	expect(t, h.eks("POST", "/clusters", eksClusterInput("demo", nil)), 200, "")
	if eksRows(t, h) != 1 {
		t.Fatalf("rows after recreation %d", eksRows(t, h))
	}
}

func TestEKSCreateClusterRefusalsChangeNothing(t *testing.T) {
	cidrs := []any{}
	for i := range 41 {
		cidrs = append(cidrs, fmt.Sprintf("203.0.113.%d/32", i))
	}
	cases := []struct {
		name   string
		change func(map[string]any)
		status int
		code   string
	}{
		{"name with space", func(in map[string]any) { in["name"] = "bad name" }, 400, "InvalidParameterException"},
		{"name with slash", func(in map[string]any) { in["name"] = "a/b" }, 400, "InvalidParameterException"},
		{"no version", func(in map[string]any) { delete(in, "version") }, 400, "InvalidParameterException"},
		{"ended version", func(in map[string]any) { in["version"] = "1.31" }, 400, "InvalidParameterException"},
		{"unknown version", func(in map[string]any) { in["version"] = "1.99" }, 400, "InvalidParameterException"},
		{"user as role", func(in map[string]any) { in["roleArn"] = "arn:aws:iam::000000000000:user/u" }, 400, "InvalidParameterException"},
		{"outposts", func(in map[string]any) {
			in["outpostConfig"] = map[string]any{"outpostArns": []any{"arn:aws:outposts:us-east-1:000000000000:outpost/op-1"}, "controlPlaneInstanceType": "m5.large"}
		}, 400, "InvalidParameterException"},
		{"encryption", func(in map[string]any) {
			in["encryptionConfig"] = []any{map[string]any{"resources": []any{"secrets"}, "provider": map[string]any{"keyArn": "k"}}}
		}, 400, "InvalidParameterException"},
		{"hybrid nodes", func(in map[string]any) { in["remoteNetworkConfig"] = map[string]any{} }, 400, "InvalidParameterException"},
		{"deletion protection", func(in map[string]any) { in["deletionProtection"] = true }, 400, "InvalidParameterException"},
		{"auto mode compute", func(in map[string]any) { in["computeConfig"] = map[string]any{"enabled": true} }, 400, "InvalidParameterException"},
		{"auto mode node pools", func(in map[string]any) { in["computeConfig"] = map[string]any{"nodePools": []any{"general-purpose"}} }, 400, "InvalidParameterException"},
		{"auto mode storage", func(in map[string]any) {
			in["storageConfig"] = map[string]any{"blockStorage": map[string]any{"enabled": true}}
		}, 400, "InvalidParameterException"},
		{"auto mode balancing", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"elasticLoadBalancing": map[string]any{"enabled": true}}
		}, 400, "InvalidParameterException"},
		{"zonal shift", func(in map[string]any) { in["zonalShiftConfig"] = map[string]any{"enabled": true} }, 400, "InvalidParameterException"},
		{"provisioned tier", func(in map[string]any) { in["controlPlaneScalingConfig"] = map[string]any{"tier": "tier-xl"} }, 400, "InvalidParameterException"},
		{"log export", func(in map[string]any) {
			in["logging"] = map[string]any{"clusterLogging": []any{map[string]any{"types": []any{"api"}, "enabled": true}}}
		}, 400, "InvalidParameterException"},
		{"bootstrap admin entry", func(in map[string]any) { in["accessConfig"] = map[string]any{"authenticationMode": "API"} }, 400, "InvalidParameterException"},
		{"ipv6 with service cidr", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"ipFamily": "ipv6", "serviceIpv4Cidr": "10.100.0.0/16"}
		}, 400, "InvalidParameterException"},
		{"service cidr too wide", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"serviceIpv4Cidr": "10.0.0.0/8"}
		}, 400, "InvalidParameterException"},
		{"service cidr too narrow", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"serviceIpv4Cidr": "10.0.0.0/25"}
		}, 400, "InvalidParameterException"},
		{"service cidr public", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"serviceIpv4Cidr": "100.64.0.0/16"}
		}, 400, "InvalidParameterException"},
		{"service cidr host bits", func(in map[string]any) {
			in["kubernetesNetworkConfig"] = map[string]any{"serviceIpv4Cidr": "10.100.0.1/16"}
		}, 400, "InvalidParameterException"},
		{"one subnet", func(in map[string]any) { in["resourcesVpcConfig"] = map[string]any{"subnetIds": []any{"subnet-a"}} }, 400, "InvalidParameterException"},
		{"six security groups", func(in map[string]any) {
			in["resourcesVpcConfig"].(map[string]any)["securityGroupIds"] = []any{"sg-1", "sg-2", "sg-3", "sg-4", "sg-5", "sg-6"}
		}, 400, "InvalidParameterException"},
		{"no endpoint", func(in map[string]any) {
			vpc := in["resourcesVpcConfig"].(map[string]any)
			vpc["endpointPublicAccess"], vpc["endpointPrivateAccess"] = false, false
		}, 400, "InvalidParameterException"},
		{"too many cidrs", func(in map[string]any) { in["resourcesVpcConfig"].(map[string]any)["publicAccessCidrs"] = cidrs }, 400, "ResourceLimitExceededException"},
		{"ipv6 cidr on ipv4", func(in map[string]any) {
			in["resourcesVpcConfig"].(map[string]any)["publicAccessCidrs"] = []any{"::/0"}
		}, 400, "InvalidParameterException"},
		{"malformed cidr", func(in map[string]any) {
			in["resourcesVpcConfig"].(map[string]any)["publicAccessCidrs"] = []any{"0.0.0.0"}
		}, 400, "InvalidParameterException"},
		{"nul in subnet", func(in map[string]any) {
			in["resourcesVpcConfig"] = map[string]any{"subnetIds": []any{"subnet-a", "subnet-\x00"}}
		}, 400, "InvalidParameterException"},
		{"empty subnet", func(in map[string]any) { in["resourcesVpcConfig"] = map[string]any{"subnetIds": []any{"subnet-a", ""}} }, 400, "InvalidParameterException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newEKSHarness(t)
			expect(t, h.eks("POST", "/clusters", eksClusterInput("refused", c.change)), c.status, c.code)
			if eksRows(t, h) != 0 {
				t.Fatal("a refused CreateCluster stored a row")
			}
		})
	}
}

func TestEKSVersionAvailabilityFollowsTheEngineClock(t *testing.T) {
	h := newEKSHarness(t)
	h.now = time.Date(2026, 9, 30, 23, 59, 59, 0, time.UTC)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("early", func(in map[string]any) { in["version"] = "1.37" })), 400, "InvalidParameterException")
	h.now = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("released", func(in map[string]any) { in["version"] = "1.37" })), 200, "")
	h.now = time.Date(2027, 3, 22, 23, 59, 59, 0, time.UTC)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("last", func(in map[string]any) { in["version"] = "1.32" })), 200, "")
	h.now = time.Date(2027, 3, 23, 0, 0, 0, 0, time.UTC)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("ended", func(in map[string]any) { in["version"] = "1.32" })), 400, "InvalidParameterException")
	// A cluster created before its version ended keeps being described.
	expect(t, h.eks("GET", "/clusters/last", nil), 200, "")
}

func TestEKSCreateClusterEchoesAcceptedOptions(t *testing.T) {
	h := newEKSHarness(t)
	r := h.eks("POST", "/clusters", eksClusterInput("opts", func(in map[string]any) {
		in["kubernetesNetworkConfig"] = map[string]any{"ipFamily": "ipv6", "elasticLoadBalancing": map[string]any{"enabled": false}}
		in["resourcesVpcConfig"].(map[string]any)["endpointPrivateAccess"] = true
		in["logging"] = map[string]any{"clusterLogging": []any{map[string]any{"types": []any{"api", "audit"}, "enabled": false}}}
		in["upgradePolicy"] = map[string]any{"supportType": "STANDARD"}
		in["zonalShiftConfig"] = map[string]any{"enabled": false}
		in["computeConfig"] = map[string]any{"enabled": false}
		in["storageConfig"] = map[string]any{"blockStorage": map[string]any{"enabled": false}}
		in["controlPlaneScalingConfig"] = map[string]any{"tier": "standard"}
		in["bootstrapSelfManagedAddons"] = false
		in["accessConfig"] = map[string]any{"authenticationMode": "API_AND_CONFIG_MAP", "bootstrapClusterCreatorAdminPermissions": false}
	}))
	expect(t, r, 200, "")
	c := r.body["cluster"].(map[string]any)
	vpc := c["resourcesVpcConfig"].(map[string]any)
	if fmt.Sprint(vpc["publicAccessCidrs"]) != "[0.0.0.0/0 ::/0]" || vpc["endpointPrivateAccess"] != true {
		t.Fatalf("ipv6 vpc %v", vpc)
	}
	if c["upgradePolicy"].(map[string]any)["supportType"] != "STANDARD" || c["zonalShiftConfig"].(map[string]any)["enabled"] != false ||
		c["computeConfig"].(map[string]any)["enabled"] != false || c["controlPlaneScalingConfig"].(map[string]any)["tier"] != "standard" ||
		c["accessConfig"].(map[string]any)["authenticationMode"] != "API_AND_CONFIG_MAP" || c["deletionProtection"] != false {
		t.Fatalf("options %v", c)
	}
	logging := c["logging"].(map[string]any)["clusterLogging"].([]any)[0].(map[string]any)
	if logging["enabled"] != false || fmt.Sprint(logging["types"]) != "[api audit]" {
		t.Fatalf("logging %v", logging)
	}
	if _, ok := c["kubernetesNetworkConfig"].(map[string]any)["serviceIpv4Cidr"]; ok {
		t.Fatal("a service CIDR the caller did not choose was reported")
	}
}

func TestEKSClusterNamesQuotaAndConcurrency(t *testing.T) {
	h := newEKSHarness(t)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("dup", nil)), 200, "")
	expect(t, h.eks("POST", "/clusters", eksClusterInput("dup", nil)), 409, "ResourceInUseException")
	var wg sync.WaitGroup
	statuses := make([]int, 120)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.eks("POST", "/clusters", eksClusterInput(fmt.Sprintf("c%d", i), nil)).status
		}(i)
	}
	wg.Wait()
	created := 0
	for _, s := range statuses {
		switch s {
		case 200:
			created++
		case 400:
		default:
			t.Fatalf("concurrent create answered %d", s)
		}
	}
	if created != eksClusterQuota-1 || eksRows(t, h) != eksClusterQuota {
		t.Fatalf("created %d, rows %d", created, eksRows(t, h))
	}
	expect(t, h.eks("POST", "/clusters", eksClusterInput("over", nil)), 400, "ResourceLimitExceededException")
	// A deleting cluster still counts; a deleted one does not.
	expect(t, h.eks("DELETE", "/clusters/dup", nil), 200, "")
	expect(t, h.eks("POST", "/clusters", eksClusterInput("over", nil)), 400, "ResourceLimitExceededException")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("over", nil)), 200, "")
}

func TestEKSClientTokensReplayAndRefuseOtherRequests(t *testing.T) {
	h := newEKSHarness(t)
	in := eksClusterInput("tok", func(in map[string]any) { in["clientRequestToken"] = "t1" })
	first := h.eks("POST", "/clusters", in)
	expect(t, first, 200, "")
	again := h.eks("POST", "/clusters", in)
	expect(t, again, 200, "")
	if again.body["cluster"].(map[string]any)["arn"] != first.body["cluster"].(map[string]any)["arn"] || eksRows(t, h) != 1 {
		t.Fatal("replay created another cluster")
	}
	other := eksClusterInput("tok2", func(in map[string]any) { in["clientRequestToken"] = "t1" })
	expect(t, h.eks("POST", "/clusters", other), 400, "InvalidParameterException")
	// The receipt lives one idempotency lifetime; afterwards the token is free.
	h.now = h.now.Add(idempotencyLifetime * time.Second)
	expect(t, h.eks("POST", "/clusters", other), 200, "")
	var receipts int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='eks'").Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipts %d %v", receipts, err)
	}
	// A replay after the cluster was deleted refuses instead of recreating it.
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("DELETE", "/clusters/tok2", nil), 200, "")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("POST", "/clusters", other), 400, "InvalidParameterException")
}

// eksPolicy answers allowed, implicit deny or explicit deny per action and
// resource, and can run a hook before answering.
type eksPolicy struct {
	mu       sync.Mutex
	decision map[string]string
	calls    []string
	hook     func(action, resource string)
}

func (p *eksPolicy) authorize(_ context.Context, _, action, resource string) (string, error) {
	p.mu.Lock()
	p.calls = append(p.calls, action+" "+resource)
	hook := p.hook
	decision := p.decision[action]
	if d, ok := p.decision[action+" "+resource]; ok {
		decision = d
	}
	p.mu.Unlock()
	if hook != nil {
		hook(action, resource)
	}
	if decision == "" {
		return "allowed", nil
	}
	return decision, nil
}

func newEKSPolicyHarness(t *testing.T) (*harness, *eksPolicy) {
	t.Helper()
	h := newEKSHarness(t)
	p := &eksPolicy{decision: map[string]string{}}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: p.authorize, Now: func() time.Time { return h.now }}, []*Service{eks})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h, p
}

func (p *eksPolicy) set(key, decision string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decision = map[string]string{key: decision}
	p.calls = nil
}

func (p *eksPolicy) called(call string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.calls {
		if c == call {
			return true
		}
	}
	return false
}

func TestEKSCreateAuthorizationIncludesDependentActions(t *testing.T) {
	cluster := "arn:aws:eks:us-east-1:000000000000:cluster/iam"
	tagged := func(in map[string]any) { in["tags"] = map[string]any{"k": "v"} }
	cases := []struct {
		name, key string
		change    func(map[string]any)
	}{
		{"create", "eks:CreateCluster *", tagged},
		{"pass role", "iam:PassRole arn:aws:iam::000000000000:role/eks-cluster", nil},
		{"tag on create", "eks:TagResource " + cluster, tagged},
	}
	for _, c := range cases {
		for _, decision := range []string{"implicit-deny", "explicit-deny"} {
			t.Run(c.name+" "+decision, func(t *testing.T) {
				h, p := newEKSPolicyHarness(t)
				p.set(c.key, decision)
				expect(t, h.eks("POST", "/clusters", eksClusterInput("iam", c.change)), 403, "AccessDeniedException")
				if eksRows(t, h) != 0 {
					t.Fatal("a denied create stored a cluster")
				}
			})
		}
	}
	h, p := newEKSPolicyHarness(t)
	h.faults = nil // The test reads what its own requests asked for.
	expect(t, h.eks("POST", "/clusters", eksClusterInput("iam", nil)), 200, "")
	if p.called("eks:TagResource "+cluster) || !p.called("iam:PassRole arn:aws:iam::000000000000:role/eks-cluster") || !p.called("eks:CreateCluster *") {
		t.Fatalf("calls %v", p.calls)
	}
	expect(t, h.eks("POST", "/clusters", eksClusterInput("iam2", tagged)), 200, "")
	if !p.called("eks:TagResource arn:aws:eks:us-east-1:000000000000:cluster/iam2") {
		t.Fatalf("tag on create not checked: %v", p.calls)
	}
}

func TestEKSReadsAndDeletesAuthorizeBeforeDisclosure(t *testing.T) {
	h, p := newEKSPolicyHarness(t)
	h.activeCluster("seen", nil)
	for _, name := range []string{"seen", "unseen"} {
		arn := "arn:aws:eks:us-east-1:000000000000:cluster/" + name
		p.set("eks:DescribeCluster "+arn, "explicit-deny")
		expect(t, h.eks("GET", "/clusters/"+name, nil), 403, "AccessDeniedException")
		p.set("eks:DeleteCluster "+arn, "implicit-deny")
		expect(t, h.eks("DELETE", "/clusters/"+name, nil), 403, "AccessDeniedException")
		p.set("eks:ListNodegroups "+arn, "explicit-deny")
		expect(t, h.eks("GET", "/clusters/"+name+"/node-groups", nil), 403, "AccessDeniedException")
	}
	p.set("eks:ListClusters *", "explicit-deny")
	expect(t, h.eks("GET", "/clusters", nil), 403, "AccessDeniedException")
	p.set("", "")
	expect(t, h.eks("GET", "/clusters/seen", nil), 200, "")
	if eksStatus(t, h.eks("GET", "/clusters/seen", nil), "cluster") != "ACTIVE" {
		t.Fatal("denied delete changed the cluster")
	}
}

func TestEKSListClustersPagesWithTokens(t *testing.T) {
	h := newEKSHarness(t)
	for _, name := range []string{"a1", "a2", "a3"} {
		expect(t, h.eks("POST", "/clusters", eksClusterInput(name, nil)), 200, "")
	}
	first := h.eks("GET", "/clusters?maxResults=2", nil)
	expect(t, first, 200, "")
	token := str(first.body["nextToken"])
	if fmt.Sprint(first.body["clusters"]) != "[a1 a2]" || token == "" {
		t.Fatal(first.raw)
	}
	second := h.eks("GET", "/clusters?maxResults=2&nextToken="+url.QueryEscape(token), nil)
	if fmt.Sprint(second.body["clusters"]) != "[a3]" || second.body["nextToken"] != nil {
		t.Fatal(second.raw)
	}
	expect(t, h.eks("GET", "/clusters?nextToken=bogus", nil), 400, "InvalidParameterException")
	// A token of one Region does not continue another.
	expect(t, h.eksIn("ap-northeast-1", "GET", "/clusters?nextToken="+url.QueryEscape(token), nil), 400, "InvalidParameterException")
	expect(t, h.eks("GET", "/clusters?include=all", nil), 200, "")
	expect(t, h.eks("GET", "/clusters?include=ALL", nil), 400, "InvalidParameterException")
	expect(t, h.eks("GET", "/clusters?maxResults=101", nil), 400, "InvalidParameterException")
}

func TestEKSRegionsAreIsolated(t *testing.T) {
	h := newEKSHarness(t)
	r := h.eksIn("ap-northeast-1", "POST", "/clusters", eksClusterInput("tokyo", nil))
	expect(t, r, 200, "")
	arn := r.body["cluster"].(map[string]any)["arn"].(string)
	if arn != "arn:aws:eks:ap-northeast-1:000000000000:cluster/tokyo" {
		t.Fatal(arn)
	}
	expect(t, h.eks("GET", "/clusters/tokyo", nil), 404, "ResourceNotFoundException")
	if fmt.Sprint(h.eks("GET", "/clusters", nil).body["clusters"]) != "[]" {
		t.Fatal("another Region's cluster is listed")
	}
	expect(t, h.eks("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "v"}}), 404, "NotFoundException")
	expect(t, h.eks("GET", "/tags/"+url.PathEscape(arn), nil), 404, "NotFoundException")
	expect(t, h.eks("DELETE", "/clusters/tokyo", nil), 404, "ResourceNotFoundException")
	// The same name is free in this Region.
	expect(t, h.eks("POST", "/clusters", eksClusterInput("tokyo", nil)), 200, "")
	if got := h.eksIn("ap-northeast-1", "GET", "/tags/"+url.PathEscape(arn), nil); got.status != 200 || len(got.body["tags"].(map[string]any)) != 0 {
		t.Fatalf("tokyo tags %s", got.raw)
	}
}

func TestEKSStateSurvivesARestart(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("keep", eksAPICluster)
	expect(t, h.eks("POST", "/clusters/keep/node-groups", eksNodegroupInput("ng", nil)), 200, "")
	principal := "arn:aws:iam::000000000000:role/admin"
	expect(t, h.eks("POST", "/clusters/keep/access-entries", map[string]any{"principalArn": principal}), 200, "")
	policyPath := "/clusters/keep/access-entries/" + url.PathEscape(principal) + "/access-policies"
	expect(t, h.eks("POST", policyPath, map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSViewPolicy", "accessScope": map[string]any{"type": "cluster"}}), 200, "")
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{eks})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.now = h.now.Add(eksSettle)
	if eksStatus(t, h.eks("GET", "/clusters/keep/node-groups/ng", nil), "nodegroup") != "ACTIVE" {
		t.Fatal("node group lost across restart")
	}
	listed := h.eks("GET", policyPath, nil)
	if len(listed.body["associatedAccessPolicies"].([]any)) != 1 {
		t.Fatalf("associations after restart %s", listed.raw)
	}
}

// TestEKSClustersOfTheCatalogOnlyReleaseStillLoad inserts a row exactly as the
// generic catalog CreateCluster stored it before this release.
func TestEKSClustersOfTheCatalogOnlyReleaseStillLoad(t *testing.T) {
	h := newEKSHarness(t)
	doc := `{"arn":"arn:aws:eks:us-east-1:000000000000:cluster/old","createdAt":"2026-11-06T12:00:00Z","name":"old","resourcesVpcConfig":{"endpointPublicAccess":true,"subnetIds":["subnet-1","subnet-2"]},"roleArn":"arn:aws:iam::000000000000:role/old","status":"CREATING","version":"1.31"}`
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('eks','us-east-1','cluster','','old','old','arn:aws:eks:us-east-1:000000000000:cluster/old','`+doc+`','{"team":"a"}',7,1)`)
	got := h.eks("GET", "/clusters/old", nil)
	expect(t, got, 200, "")
	c := got.body["cluster"].(map[string]any)
	if c["status"] != "CREATING" || c["version"] != "1.31" || c["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("legacy cluster %s", got.raw)
	}
	if fmt.Sprint(h.eks("GET", "/clusters", nil).body["clusters"]) != "[old]" {
		t.Fatal("legacy cluster not listed")
	}
	// It was never validated by this release, so it is not promoted.
	h.now = h.now.Add(time.Hour)
	expect(t, h.eks("POST", "/clusters/old/node-groups", eksNodegroupInput("ng", nil)), 400, "InvalidRequestException")
	expect(t, h.eks("POST", "/tags/"+url.PathEscape("arn:aws:eks:us-east-1:000000000000:cluster/old"), map[string]any{"tags": map[string]any{"k": "v"}}), 200, "")
	expect(t, h.eks("DELETE", "/clusters/old", nil), 200, "")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("GET", "/clusters/old", nil), 404, "ResourceNotFoundException")
}

func TestEKSUnboundOperationsAnswer501(t *testing.T) {
	h := newEKSHarness(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/clusters/c/update-config"},
		{"POST", "/clusters/c/updates"},
		{"POST", "/clusters/c/addons"},
		{"POST", "/clusters/c/node-groups/n/update-config"},
	} {
		expect(t, h.eks(c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestEKSTagsReachLiveResourcesOnly(t *testing.T) {
	h := newEKSHarness(t)
	arn := h.activeCluster("tags", nil)["arn"].(string)
	path := "/tags/" + url.PathEscape(arn)
	expect(t, h.eks("POST", path, map[string]any{"tags": map[string]any{"a": "1", "b": "2"}}), 200, "")
	expect(t, h.eks("DELETE", path+"?tagKeys=a", nil), 200, "")
	if got := h.eks("GET", path, nil); fmt.Sprint(got.body["tags"]) != "map[b:2]" {
		t.Fatal(got.raw)
	}
	many := map[string]any{}
	for i := range 50 {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.eks("POST", path, map[string]any{"tags": many}), 400, "BadRequestException")
	expect(t, h.eks("DELETE", "/clusters/tags", nil), 200, "")
	expect(t, h.eks("GET", path, nil), 200, "")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("GET", path, nil), 404, "NotFoundException")
	expect(t, h.eks("POST", path, map[string]any{"tags": map[string]any{"c": "3"}}), 404, "NotFoundException")
}

func TestEKSSettledDeletionsArePurgedByTheNextWrite(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("gone", nil)
	expect(t, h.eks("DELETE", "/clusters/gone", nil), 200, "")
	h.now = h.now.Add(eksSettle)
	if eksRows(t, h) != 1 {
		t.Fatal("a read removed the row")
	}
	expect(t, h.eks("POST", "/clusters", eksClusterInput("next", nil)), 200, "")
	if eksRows(t, h) != 1 {
		t.Fatalf("rows %d", eksRows(t, h))
	}
}

func TestEKSServerFailuresAreReported(t *testing.T) {
	h := newEKSHarness(t)
	h.activeCluster("broken", nil)
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='{' WHERE service='eks'`)
	expect(t, h.eks("GET", "/clusters/broken", nil), 500, "")
	expect(t, h.eks("POST", "/clusters", eksClusterInput("other", nil)), 500, "")
	var doc string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='eks'").Scan(&doc); err != nil || doc != "{" {
		t.Fatalf("damaged row changed: %q %v", doc, err)
	}
	_ = http.StatusOK
}

func TestEKSClientTokenStoreIsBounded(t *testing.T) {
	h := newEKSHarness(t)
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_idempotency SELECT 'eks','us-east-1','CreateCluster','t'||i,'f','a',%d FROM n`, maxIdempotencyRows, h.now.Unix()))
	expect(t, h.eks("POST", "/clusters", eksClusterInput("full", func(in map[string]any) { in["clientRequestToken"] = "new" })), 400, "ResourceLimitExceededException")
	if eksRows(t, h) != 0 {
		t.Fatal("a refused token stored the cluster")
	}
	// Without a token the create proceeds; expired receipts are dropped on the next tokened write.
	expect(t, h.eks("POST", "/clusters", eksClusterInput("plain", nil)), 200, "")
	h.now = h.now.Add(idempotencyLifetime * time.Second)
	expect(t, h.eks("POST", "/clusters", eksClusterInput("later", func(in map[string]any) { in["clientRequestToken"] = "new" })), 200, "")
}

func TestEKSTagsOnAFinishedDeletionAuthorizeFirst(t *testing.T) {
	h, p := newEKSPolicyHarness(t)
	arn := h.activeCluster("gone", nil)["arn"].(string)
	expect(t, h.eks("DELETE", "/clusters/gone", nil), 200, "")
	h.now = h.now.Add(eksSettle)
	p.set("eks:TagResource "+arn, "explicit-deny")
	expect(t, h.eks("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	p.set("", "")
	expect(t, h.eks("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "v"}}), 404, "NotFoundException")
}
