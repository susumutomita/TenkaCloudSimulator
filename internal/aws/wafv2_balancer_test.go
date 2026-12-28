package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func (h *elbHarness) waf(operation string, input any) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(wafJSON(h.t, input)))
	r.Header.Set("X-Amz-Target", "AWSWAF_20190729."+operation)
	if h.principal != "" {
		r.Header.Set("X-Simulator-Principal", h.principal)
	}
	w := httptest.NewRecorder()
	h.gateway.ServeHTTP(w, r)
	return w
}

func (h *elbHarness) wafOK(operation string, input any, output any) {
	h.t.Helper()
	w := h.waf(operation, input)
	if w.Code != 200 || output != nil && json.Unmarshal(w.Body.Bytes(), output) != nil {
		h.t.Fatal(operation, w.Code, w.Body)
	}
}

func newWAFBalancer(t *testing.T) (*elbHarness, elbLBWire, *time.Time) {
	t.Helper()
	h := newELBHarness(t)
	store, err := NewWAFStore(h.store.Database())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_800_000_000, 0)
	store.now = func() time.Time { return at }
	h.gateway.WAF = store
	lb := h.loadBalancer("web")
	h.ok("CreateListener", "LoadBalancerArn", lb.LoadBalancerArn, "Protocol", "HTTP", "Port", "80", "DefaultActions.member.1.Type", "fixed-response", "DefaultActions.member.1.FixedResponseConfig.StatusCode", "200")
	return h, lb, &at
}

func wafRateRule(statement map[string]any) []map[string]any {
	shown := map[string]any{"SampledRequestsEnabled": true, "CloudWatchMetricsEnabled": true, "MetricName": "limit"}
	return []map[string]any{{"Name": "limit", "Priority": 0, "Action": map[string]any{"Block": map[string]any{}}, "VisibilityConfig": shown, "Statement": map[string]any{"RateBasedStatement": statement}}}
}

// A rate-based rule refuses an address from the check after its requests of the
// window passed the limit, until a window has few enough again.
func TestWAFRateLimitsTheClientsOfALoadBalancer(t *testing.T) {
	h, lb, at := newWAFBalancer(t)
	shown := map[string]any{"SampledRequestsEnabled": true, "CloudWatchMetricsEnabled": true, "MetricName": "acl"}
	create := map[string]any{"Name": "acl", "Scope": "REGIONAL", "DefaultAction": map[string]any{"Allow": map[string]any{}}, "VisibilityConfig": shown,
		"Rules": wafRateRule(map[string]any{"Limit": 10, "AggregateKeyType": "IP"})}
	var made struct{ Summary WAFSummary }
	h.wafOK("CreateWebACL", create, &made)
	acl := made.Summary
	h.wafOK("AssociateWebACL", map[string]any{"WebACLArn": acl.ARN, "ResourceArn": lb.LoadBalancerArn}, nil)

	send := func(count int, client string, status int) {
		t.Helper()
		headers := map[string]string{}
		if client != "" {
			headers["X-Simulator-Source-Address"] = client + ":50000"
		}
		for i := range count {
			if w := h.traffic("GET", "/_elb/us-east-1/web/80/", "", headers); w.Code != status {
				t.Fatal(client, i, w.Code, w.Body)
			}
		}
	}
	limited := func(want ...string) {
		t.Helper()
		var keys struct{ ManagedKeysIPV4, ManagedKeysIPV6 wafManagedKeys }
		h.wafOK("GetRateBasedStatementManagedKeys", map[string]any{"Scope": "REGIONAL", "WebACLName": "acl", "WebACLId": acl.ID, "RuleName": "limit"}, &keys)
		if !slices.Equal(keys.ManagedKeysIPV4.Addresses, want) || len(keys.ManagedKeysIPV6.Addresses) != 0 || keys.ManagedKeysIPV4.IPAddressVersion != "IPV4" {
			t.Fatal(keys, want)
		}
	}
	next := func(slots int) { *at = at.Add(time.Duration(slots) * wafRateSlot) }
	send(11, "", 200) // One more than the limit, before the next check.
	send(10, "203.0.113.7", 200)
	limited()
	next(1)
	limited("192.0.2.1/32")
	send(1, "", 403)
	send(1, "203.0.113.7", 200) // Its 10 are within the limit.
	next(29)
	send(1, "", 403)
	limited("192.0.2.1/32", "203.0.113.7/32") // 12 with the refused one, and 11.
	next(1)
	// The first slot left the window of 300 seconds.
	limited()
	send(11, "", 200)
	next(1)
	send(1, "", 403)

	var read struct {
		WebACL    WAFWebACL
		LockToken string
	}
	h.wafOK("GetWebACL", map[string]any{"Name": "acl", "Id": acl.ID, "Scope": "REGIONAL"}, &read)
	if rate := read.WebACL.Rules[0].Statement.RateBasedStatement; read.WebACL.Capacity != 2 || rate.Limit != 10 || *rate.EvaluationWindowSec != 300 {
		t.Fatalf("%+v", read.WebACL)
	}
	update := map[string]any{"Name": "acl", "Id": acl.ID, "Scope": "REGIONAL", "LockToken": read.LockToken, "DefaultAction": create["DefaultAction"], "VisibilityConfig": shown, "Rules": create["Rules"], "Description": "same rule"}
	var token struct{ NextLockToken string }
	h.wafOK("UpdateWebACL", update, &token)
	send(1, "", 403) // The rule is the same.
	scope := map[string]any{"ByteMatchStatement": map[string]any{"SearchString": "L2xvZ2lu", "PositionalConstraint": "STARTS_WITH", "FieldToMatch": map[string]any{"UriPath": map[string]any{}}, "TextTransformations": []map[string]any{{"Priority": 0, "Type": "NONE"}}}}
	update["LockToken"], update["Rules"] = token.NextLockToken, wafRateRule(map[string]any{"Limit": 10, "EvaluationWindowSec": 60, "AggregateKeyType": "CONSTANT", "ScopeDownStatement": scope})
	h.wafOK("UpdateWebACL", update, &token)
	send(1, "", 200) // Another rule counts from zero.
	login := func(client string) int {
		return h.traffic("GET", "/_elb/us-east-1/web/80/login", "", map[string]string{"X-Simulator-Source-Address": client + ":1"}).Code
	}
	for i := range 11 {
		if code := login(fmt.Sprintf("203.0.113.%d", i+1)); code != 200 {
			t.Fatal(i, code)
		}
	}
	next(1)
	if login("203.0.113.99") != 403 {
		t.Fatal("a rule with one key for all clients did not add them up")
	}
	send(1, "203.0.113.1", 200) // Outside the scope of the rule.
	if w := h.waf("GetRateBasedStatementManagedKeys", map[string]any{"Scope": "REGIONAL", "WebACLName": "acl", "WebACLId": acl.ID, "RuleName": "limit"}); !strings.Contains(w.Body.String(), "WAFUnsupportedAggregateKeyTypeException") {
		t.Fatal(w.Code, w.Body)
	}
	next(61)
	send(1, "", 200)
	if login("203.0.113.99") != 200 {
		t.Fatal("the rule never ended")
	}
	var rows int
	if err := h.store.Database().QueryRow("SELECT count(*) FROM aws_wafv2_rates").Scan(&rows); err != nil || rows != 1 {
		t.Fatal("old counts were kept", rows, err)
	}

	for name, statement := range map[string]map[string]any{
		"low limit":       {"Limit": 9, "AggregateKeyType": "IP"},
		"window":          {"Limit": 10, "AggregateKeyType": "IP", "EvaluationWindowSec": 0},
		"key":             {"Limit": 10, "AggregateKeyType": "FORWARDED_IP"},
		"constant":        {"Limit": 10, "AggregateKeyType": "CONSTANT"},
		"nested in scope": {"Limit": 10, "AggregateKeyType": "IP", "ScopeDownStatement": map[string]any{"RateBasedStatement": map[string]any{"Limit": 10, "AggregateKeyType": "IP"}}},
	} {
		bad := map[string]any{"Name": "bad", "Scope": "REGIONAL", "DefaultAction": create["DefaultAction"], "VisibilityConfig": shown, "Rules": wafRateRule(statement)}
		if w := h.waf("CreateWebACL", bad); w.Code != 400 || !strings.Contains(w.Body.String(), "WAFInvalidParameterException") {
			t.Fatal(name, w.Code, w.Body)
		}
	}
	allow := wafRateRule(map[string]any{"Limit": 10, "AggregateKeyType": "IP"})
	allow[0]["Action"] = map[string]any{"Allow": map[string]any{}}
	if w := h.waf("CreateWebACL", map[string]any{"Name": "bad", "Scope": "REGIONAL", "DefaultAction": create["DefaultAction"], "VisibilityConfig": shown, "Rules": allow}); w.Code != 400 {
		t.Fatal("a rate-based rule had the action Allow", w.Code)
	}

	if w := h.waf("DeleteWebACL", map[string]any{"Name": "acl", "Id": acl.ID, "Scope": "REGIONAL", "LockToken": token.NextLockToken}); !strings.Contains(w.Body.String(), "WAFAssociatedItemException") {
		t.Fatal(w.Code, w.Body)
	}
	var resources struct{ ResourceArns []string }
	h.wafOK("ListResourcesForWebACL", map[string]any{"WebACLArn": acl.ARN}, &resources) // The type of a load balancer is the default.
	if !slices.Equal(resources.ResourceArns, []string{lb.LoadBalancerArn}) {
		t.Fatal(resources)
	}
	h.ok("DeleteLoadBalancer", "LoadBalancerArn", lb.LoadBalancerArn)
	h.wafOK("DeleteWebACL", map[string]any{"Name": "acl", "Id": acl.ID, "Scope": "REGIONAL", "LockToken": token.NextLockToken}, nil)
}

// The other rules see the first 8 KB of a request to a load balancer, and a web
// ACL that cannot be read lets nothing through.
func TestWAFFiltersALoadBalancerByContentAndFailsClosed(t *testing.T) {
	h, lb, _ := newWAFBalancer(t)
	acl := wafTestACL()
	acl.Rules[0].Action = WAFAction{Block: &WAFEmpty{}}
	acl.Rules[0].Statement.AndStatement.Statements[0].ByteMatchStatement.PositionalConstraint = "ENDS_WITH"
	made, err := h.gateway.WAF.Create(t.Context(), wafTestRegion, acl)
	if err != nil {
		t.Fatal(err)
	}
	h.wafOK("AssociateWebACL", map[string]any{"WebACLArn": made.ARN, "ResourceArn": lb.LoadBalancerArn}, nil)
	const path, attack = "/_elb/us-east-1/web/80/wp-json/batch/v1", "1 OR 1=1 -- "
	for body, status := range map[string]int{attack: 403, "id=1": 200, strings.Repeat("x", wafBalancerBodyLimit) + attack: 200} {
		if w := h.traffic("POST", path, body, nil); w.Code != status {
			t.Fatal(len(body), w.Code, w.Body)
		}
	}
	// A Network Load Balancer has no web ACL; the one behind it decides.
	nlb := elbDecode(t, h.ok("CreateLoadBalancer", "Name", "front", "Type", "network", "Scheme", "internal", "Subnets.member.1", h.network.a)).LoadBalancers[0].LoadBalancerArn
	group := elbDecode(t, h.ok("CreateTargetGroup", "Name", "to-web", "TargetType", "alb", "Protocol", "TCP", "Port", "80", "VpcId", h.network.vpc)).TargetGroups[0].TargetGroupArn
	h.ok("CreateListener", "LoadBalancerArn", nlb, "Protocol", "TCP", "Port", "80", "DefaultActions.member.1.Type", "forward", "DefaultActions.member.1.TargetGroupArn", group)
	front := strings.Replace(path, "/web/", "/front/", 1)
	if w := h.traffic("POST", front, attack, nil); w.Code != 503 {
		t.Fatal("a network load balancer without a target", w.Code, w.Body)
	}
	h.ok("RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", lb.LoadBalancerArn, "Targets.member.1.Port", "80")
	if w := h.traffic("POST", front, attack, nil); w.Code != 403 {
		t.Fatal("the web ACL behind a network load balancer", w.Code, w.Body)
	}
	if _, err = h.store.Database().Exec("UPDATE aws_wafv2_acls SET document='{}'"); err != nil {
		t.Fatal(err)
	}
	if w := h.traffic("GET", "/_elb/us-east-1/web/80/", "", nil); w.Code != 500 {
		t.Fatal(w.Code)
	}
	for _, arn := range []string{strings.Replace(lb.LoadBalancerArn, "/app/", "/net/", 1), strings.Replace(lb.LoadBalancerArn, "us-east-1", "us-west-2", 1), "arn:aws:s3:::bucket"} {
		if w := h.waf("AssociateWebACL", map[string]any{"WebACLArn": made.ARN, "ResourceArn": arn}); w.Code != 400 {
			t.Fatal(arn, w.Code)
		}
	}
}

// A request that read an older version of the web ACL counts for no rule, and a
// slot holds a limited number of addresses, of which each goes on counting.
func TestWAFRateCountsAreBounded(t *testing.T) {
	h, _, at := newWAFBalancer(t)
	store := h.gateway.WAF
	acl := wafTestACL()
	rate := &WAFRateBased{Limit: 10, AggregateKeyType: "IP"}
	acl.Rules[0].Statement = WAFStatement{RateBasedStatement: rate}
	made, err := store.Create(t.Context(), wafTestRegion, acl)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.Get(t.Context(), wafTestRegion, made.ID, made.Name)
	if err != nil {
		t.Fatal(err)
	}
	rate.EvaluationWindowSec = &wafRateWindows[0]
	count := func(token, client string, want int) {
		t.Helper()
		if _, err := store.overRate(t.Context(), wafTestRegion, made.ID, token, acl.Rules[0].Name, *rate, WAFTraffic{Client: netip.MustParseAddr(client)}); err != nil {
			t.Fatal(err)
		}
		var requests int
		if err := h.store.Database().QueryRow("SELECT COALESCE(sum(requests),0) FROM aws_wafv2_rates WHERE address=?", client).Scan(&requests); err != nil || requests != want {
			t.Fatal(client, requests, want, err)
		}
	}
	count(wafNewID(), "192.0.2.1", 0)
	count(token, "192.0.2.1", 1)
	if _, err := h.store.Database().Exec(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO aws_wafv2_rates SELECT ?,?,?,'filler-'||i,?,1 FROM n`, wafRateAddresses, wafTestRegion, made.ID, acl.Rules[0].Name, store.slot()); err != nil {
		t.Fatal(err)
	}
	count(token, "192.0.2.2", 0)
	count(token, "192.0.2.1", 2)
	if _, err := h.store.Database().Exec("UPDATE aws_wafv2_rates SET requests=11 WHERE address='192.0.2.1'"); err != nil {
		t.Fatal(err)
	}
	*at = at.Add(wafRateSlot)
	count(token, "192.0.2.2", 1)
	// A request that read the ACL before a change is not judged by the counts after it.
	for token, want := range map[string]bool{token: true, wafNewID(): false} {
		over, err := store.overRate(t.Context(), wafTestRegion, made.ID, token, acl.Rules[0].Name, *rate, WAFTraffic{Client: netip.MustParseAddr("192.0.2.1")})
		if err != nil || over != want {
			t.Fatal(over, want, err)
		}
	}
}

// A participant changes only the web ACL of the load balancer that its policy
// names. The action that reads the web ACL covers every ACL of the Region.
func TestWAFLoadBalancerPermissions(t *testing.T) {
	h, lb, _ := newWAFBalancer(t)
	made, err := h.gateway.WAF.Create(t.Context(), wafTestRegion, wafTestACL())
	if err != nil {
		t.Fatal(err)
	}
	other := h.loadBalancer("other").LoadBalancerArn
	const every = "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/*/*"
	allow := func(resource string, actions ...string) core.Statement {
		return core.Statement{Effect: "Allow", Action: actions, Resource: core.StringList{resource}}
	}
	for name, c := range map[string]struct {
		policy core.Statements
		read   int
		change int
	}{
		"the policy of a participant": {core.Statements{allow(every, "wafv2:GetWebACL", "wafv2:GetWebACLForResource"), allow(lb.LoadBalancerArn, "elasticloadbalancing:GetLoadBalancerWebACL", "elasticloadbalancing:CreateWebACLAssociation", "elasticloadbalancing:DeleteWebACLAssociation"), allow(made.ARN, "wafv2:AssociateWebACL", "wafv2:DisassociateWebACL")}, 200, 200},
		"the older action":            {core.Statements{allow(lb.LoadBalancerArn, "elasticloadbalancing:SetWebACL"), allow(made.ARN, "wafv2:*")}, 403, 200},
		"no load balancer":            {core.Statements{allow(every, "wafv2:*")}, 403, 403},
		"no web ACL":                  {core.Statements{allow(lb.LoadBalancerArn, "elasticloadbalancing:*")}, 403, 403},
	} {
		if err := h.gateway.Identities.Set("player", core.Policy{Version: "2012-10-17", Statement: c.policy}); err != nil {
			t.Fatal(err)
		}
		h.principal = "player"
		read := map[string]any{"ResourceArn": lb.LoadBalancerArn}
		if w := h.waf("GetWebACLForResource", read); w.Code != c.read || c.read == 200 && strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatal(name, "without a web ACL", w.Code, w.Body)
		}
		associate := map[string]any{"WebACLArn": made.ARN, "ResourceArn": lb.LoadBalancerArn}
		if w := h.waf("AssociateWebACL", associate); w.Code != c.change {
			t.Fatal(name, "associate", w.Code, w.Body)
		}
		h.principal = ""
		h.wafOK("AssociateWebACL", associate, nil)
		h.principal = "player"
		if w := h.waf("GetWebACLForResource", read); w.Code != c.read || c.read == 200 && !strings.Contains(w.Body.String(), made.ARN) {
			t.Fatal(name, "with a web ACL", w.Code, w.Body)
		}
		if w := h.waf("AssociateWebACL", map[string]any{"WebACLArn": made.ARN, "ResourceArn": other}); w.Code != 403 {
			t.Fatal(name, "another load balancer", w.Code, w.Body)
		}
		if w := h.waf("DisassociateWebACL", read); w.Code != c.change {
			t.Fatal(name, "disassociate", w.Code, w.Body)
		}
		h.principal = ""
		h.wafOK("DisassociateWebACL", read, nil)
	}
	h.ok("DeleteLoadBalancer", "LoadBalancerArn", other)
	for _, operation := range []string{"GetWebACLForResource", "DisassociateWebACL"} {
		if w := h.waf(operation, map[string]any{"ResourceArn": other}); w.Code != 400 || !strings.Contains(w.Body.String(), "WAFNonexistentItemException") {
			t.Fatal(operation, "of a load balancer that is gone", w.Code, w.Body)
		}
	}

	// A console session that is bound to one parameter or one instance reaches
	// neither service, whatever the identity behind it may do.
	for _, c := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"unbound", t.Context(), 200},
		{"parameter", context.WithValue(t.Context(), consoleParameterBoundaryKey{}, consoleParameterBoundary{}), 403},
		{"instance", context.WithValue(t.Context(), consoleInstanceBoundaryKey{}, consoleInstanceBoundary{region: wafTestRegion, instance: "i-00000000"}), 403},
	} {
		waf := httptest.NewRequestWithContext(c.ctx, "POST", "http://127.0.0.1/", strings.NewReader(`{"Scope":"REGIONAL"}`))
		waf.Header.Set("X-Amz-Target", "AWSWAF_20190729.ListWebACLs")
		elb := httptest.NewRequestWithContext(c.ctx, "POST", "http://127.0.0.1/", strings.NewReader("Action=DescribeLoadBalancers&Version=2015-12-01"))
		elb.Header.Set("X-Simulator-Service", "elasticloadbalancing")
		elb.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, r := range []*http.Request{waf, elb} {
			w := httptest.NewRecorder()
			h.gateway.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatal(c.name, r.Header, w.Code, w.Body)
			}
		}
	}
}

const wafBalancerStack = `
Resources:
  Vpc: {Type: AWS::EC2::VPC, Properties: {CidrBlock: 10.0.0.0/16}}
  A: {Type: AWS::EC2::Subnet, Properties: {VpcId: !Ref Vpc, CidrBlock: 10.0.1.0/24, AvailabilityZone: !Select [0, !GetAZs ""]}}
  B: {Type: AWS::EC2::Subnet, Properties: {VpcId: !Ref Vpc, CidrBlock: 10.0.2.0/24, AvailabilityZone: !Select [1, !GetAZs ""]}}
  Sg: {Type: AWS::EC2::SecurityGroup, Properties: {VpcId: !Ref Vpc, GroupDescription: web, SecurityGroupIngress: [{IpProtocol: tcp, FromPort: 80, ToPort: 80, CidrIp: 0.0.0.0/0}]}}
  Balancer: {Type: AWS::ElasticLoadBalancingV2::LoadBalancer, Properties: {Scheme: internal, SecurityGroups: [!Ref Sg], Subnets: [!Ref A, !Ref B]}}
  Listener: {Type: AWS::ElasticLoadBalancingV2::Listener, Properties: {LoadBalancerArn: !Ref Balancer, Port: 80, Protocol: HTTP, DefaultActions: [{Type: fixed-response, FixedResponseConfig: {StatusCode: "200"}}]}}
  Limit:
    Type: AWS::WAFv2::WebACL
    Properties:
      Scope: REGIONAL
      DefaultAction: {Allow: {}}
      VisibilityConfig: {CloudWatchMetricsEnabled: true, SampledRequestsEnabled: true, MetricName: limit}
      Rules:
        - {Name: per-ip, Priority: 0, Action: {Block: {}}, Statement: {RateBasedStatement: {AggregateKeyType: IP, Limit: 100, EvaluationWindowSec: 120}}, VisibilityConfig: {CloudWatchMetricsEnabled: true, SampledRequestsEnabled: true, MetricName: per-ip}}
`

// The association of a load balancer can be a resource of the stack, or be made
// by a participant between two resources of the stack. DeleteStack removes both
// resources in either case, and leaves a load balancer of another owner protected.
func TestStackWebACLOfALoadBalancer(t *testing.T) {
	h, foreign, _ := newWAFBalancer(t)
	stacks := h.network.stacks
	h.gateway.Stacks = stacks
	create := func(template string) StackRecord {
		t.Helper()
		record, err := compileStack("us-east-1", "site", template, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if err = stacks.Create(record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	associated := func(arn string) string {
		t.Helper()
		acl, err := h.gateway.WAF.ForResource(t.Context(), "us-east-1", arn)
		if err != nil {
			t.Fatal(err)
		}
		if acl == nil {
			return ""
		}
		return acl.ARN
	}
	record := create(wafBalancerStack + "  Binding: {Type: AWS::WAFv2::WebACLAssociation, Properties: {ResourceArn: !Ref Balancer, WebACLArn: !GetAtt Limit.Arn}}\n")
	balancer, limit := networkID(record, "Balancer"), networkID(record, "Limit")
	if associated(balancer) != limit {
		t.Fatal(associated(balancer), limit)
	}
	acl, err := h.gateway.WAF.ForResource(t.Context(), "us-east-1", balancer)
	if err != nil || acl.Rules[0].Statement.RateBasedStatement.Limit != 100 || *acl.Rules[0].Statement.RateBasedStatement.EvaluationWindowSec != 120 {
		t.Fatalf("%+v %v", acl, err)
	}
	var actions []string
	if err = stackResourcePermissions(record, false, func(action, resource string) error {
		if resource == balancer && strings.Contains(action, "WebACL") {
			actions = append(actions, action)
		}
		return nil
	}); err != nil || !slices.Equal(actions, []string{"elasticloadbalancing:CreateWebACLAssociation"}) {
		t.Fatal(actions, err)
	}
	// Whoever replaces the declared association has to remove theirs first.
	h.wafOK("DisassociateWebACL", map[string]any{"ResourceArn": balancer}, nil)
	h.wafOK("AssociateWebACL", map[string]any{"WebACLArn": limit, "ResourceArn": balancer}, nil)
	if err = checkStackFree(t.Context(), h.store.Database(), record); err == nil || !strings.Contains(err.Error(), "changed ownership") {
		t.Fatal(err)
	}
	h.wafOK("DisassociateWebACL", map[string]any{"ResourceArn": balancer}, nil)
	if err = stacks.Delete("us-east-1", "site"); err != nil {
		t.Fatal(err)
	}

	record = create(wafBalancerStack)
	balancer, limit = networkID(record, "Balancer"), networkID(record, "Limit")
	h.wafOK("AssociateWebACL", map[string]any{"WebACLArn": limit, "ResourceArn": foreign.LoadBalancerArn}, nil)
	h.wafOK("AssociateWebACL", map[string]any{"WebACLArn": limit, "ResourceArn": balancer}, nil)
	if err = stacks.Delete("us-east-1", "site"); err == nil || !strings.Contains(err.Error(), limit+" is in use by "+foreign.LoadBalancerArn) {
		t.Fatal("the stack removed a web ACL that protects a load balancer of another owner", err)
	}
	if associated(balancer) != limit || associated(foreign.LoadBalancerArn) != limit {
		t.Fatal("a refused deletion changed an association")
	}
	h.wafOK("DisassociateWebACL", map[string]any{"ResourceArn": foreign.LoadBalancerArn}, nil)
	if err = stacks.Delete("us-east-1", "site"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = h.store.Database().QueryRow("SELECT (SELECT count(*) FROM aws_wafv2_acls)+(SELECT count(*) FROM aws_wafv2_balancer_associations)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	if w := h.traffic("GET", "/_elb/us-east-1/web/80/", "", nil); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
}

// A rate-based rule counts the clients of a REST stage by the address of their
// connection. The stage has no working function, so an answer of 502 passed WAF.
func TestWAFRateLimitsTheClientsOfAStage(t *testing.T) {
	store, stage := wafFixture(t)
	at := time.Unix(1_800_000_000, 0)
	store.now = func() time.Time { return at }
	made, e := store.Create(t.Context(), wafTestRegion, WAFWebACL{Name: "limit", DefaultAction: WAFAction{Allow: &WAFEmpty{}}, VisibilityConfig: WAFVisibility{true, true, "limit"},
		Rules: []WAFRule{{Name: "per-ip", Action: WAFAction{Block: &WAFEmpty{}}, VisibilityConfig: WAFVisibility{true, true, "per-ip"}, Statement: WAFStatement{RateBasedStatement: &WAFRateBased{Limit: 10, AggregateKeyType: "IP"}}}}})
	if e != nil {
		t.Fatal(e)
	}
	if e = store.Associate(t.Context(), wafTestRegion, stage, made.ARN); e != nil {
		t.Fatal(e)
	}
	apis, e := NewAPIGatewayStore(store.db)
	if e != nil {
		t.Fatal(e)
	}
	functions, e := NewLambdaStore(store.db)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = functions.Close() })
	gateway := &Gateway{WAF: store, Lambdas: functions, APIGateway: apis}
	api, _, _ := wafStageParts(wafTestRegion, stage)
	send := func(client string) int {
		r := httptest.NewRequest("POST", "http://127.0.0.1/_execute-api/us-east-1/"+api+"/prod/", strings.NewReader("{}"))
		r.RemoteAddr = client
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w.Code
	}
	for i := range 11 {
		if code := send("[2001:db8::1]:50000"); code != 502 {
			t.Fatal(i, code)
		}
	}
	at = at.Add(wafRateSlot)
	if limited, other := send("[2001:db8::1]:50001"), send("127.0.0.1:50000"); limited != 403 || other != 502 {
		t.Fatal(limited, other)
	}
	keys, e := store.managedKeys(t.Context(), wafTestRegion, made.ID, "limit", "per-ip")
	if e != nil || len(keys["ManagedKeysIPV4"].Addresses) != 0 || keys["ManagedKeysIPV6"].Addresses[0] != "2001:db8::1/128" {
		t.Fatal(keys, e)
	}
	if _, e = store.managedKeys(t.Context(), wafTestRegion, made.ID, "limit", "absent"); iamCode(e) != "WAFNonexistentItemException" {
		t.Fatal(e)
	}
}
