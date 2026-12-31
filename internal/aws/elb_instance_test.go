package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// guardedInstanceRuntime connects to a local web server when the network of the
// stack lets the source through. It stands for the network of a VM, not for one.
type guardedInstanceRuntime struct {
	startedInstanceRuntime
	network *EC2NetworkStore
	record  StackRecord
	web     string
	attempt *fixtureStackInstanceAttempt
}

func (r *guardedInstanceRuntime) PrepareStackInstance(context.Context, StackRecord, StackResource) (StackInstanceAttempt, error) {
	r.attempt = newStartedInstance()
	return r.attempt, nil
}

func (r *guardedInstanceRuntime) DialInstance(ctx context.Context, region, instance string, port uint16, source *EC2PrivateSource) (net.Conn, error) {
	if region != r.record.Region || instance != networkID(r.record, "Ec2") {
		return nil, ErrInstanceMissing
	}
	snapshot, err := r.network.Snapshot(ctx, region, r.record.ID, networkID(r.record, "PublicSubnet"), []string{networkID(r.record, "Sg")})
	if err != nil {
		return nil, err
	}
	if source == nil && !snapshot.AllowsIngress(netip.MustParseAddr("198.51.100.2"), int(port)) || source != nil && !snapshot.AllowsPrivateIngress(*source, int(port)) {
		return nil, ErrInstancePortClosed
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", r.web)
}

// startedInstanceRuntime starts every instance at once.
type startedInstanceRuntime struct{}

func (startedInstanceRuntime) PrepareStackInstance(context.Context, StackRecord, StackResource) (StackInstanceAttempt, error) {
	return newStartedInstance(), nil
}

func newStartedInstance() *fixtureStackInstanceAttempt {
	attempt := &fixtureStackInstanceAttempt{started: make(chan struct{}), release: make(chan struct{})}
	close(attempt.release)
	return attempt
}

const elbInstanceResources = `
SubnetB: {Type: AWS::EC2::Subnet, Properties: {VpcId: !Ref Vpc, CidrBlock: 10.99.2.0/24, AvailabilityZone: !Select [1, !GetAZs ""]}}
AlbSg: {Type: AWS::EC2::SecurityGroup, Properties: {VpcId: !Ref Vpc, GroupDescription: load balancer, SecurityGroupIngress: [{IpProtocol: tcp, FromPort: 80, ToPort: 80, CidrIp: 0.0.0.0/0}]}}
Sg:
  Type: AWS::EC2::SecurityGroup
  Properties:
    VpcId: !Ref Vpc
    GroupDescription: only from the load balancer
    SecurityGroupIngress: [{IpProtocol: tcp, FromPort: 8080, ToPort: 8080, SourceSecurityGroupId: !Ref AlbSg, Description: from the ALB}]
    SecurityGroupEgress: [{IpProtocol: "-1", CidrIp: 0.0.0.0/0}]
Group:
  Type: AWS::ElasticLoadBalancingV2::TargetGroup
  Properties: {VpcId: !Ref Vpc, Port: 8080, Protocol: HTTP, TargetType: instance, HealthCheckPath: /healthz, HealthyThresholdCount: 2, Matcher: {HttpCode: "200"}, Targets: [{Id: !Ref Ec2, Port: 8080}], Tags: [{Key: Name, Value: app}]}
Balancer:
  Type: AWS::ElasticLoadBalancingV2::LoadBalancer
  Properties: {Scheme: internet-facing, Type: application, SecurityGroups: [!Ref AlbSg], Subnets: [!Ref PublicSubnet, !Ref SubnetB]}
Listener:
  Type: AWS::ElasticLoadBalancingV2::Listener
  Properties: {LoadBalancerArn: !Ref Balancer, Port: 80, Protocol: HTTP, DefaultActions: [{Type: forward, TargetGroupArn: !Ref Group}]}
`

func elbInstanceTemplate(t *testing.T, change func(resources map[string]any)) string {
	t.Helper()
	original, err := os.ReadFile("testdata/hello-world-battle-original.yaml")
	if err != nil {
		t.Fatal(err)
	}
	read := func(text string) map[string]any {
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(text), &node); err != nil {
			t.Fatal(err)
		}
		value, err := taggedYAML(&node)
		if err != nil {
			t.Fatal(err)
		}
		return object(value)
	}
	template := read(string(original))
	for name, resource := range read(elbInstanceResources) {
		object(template["Resources"])[name] = resource
	}
	template["Outputs"] = read(`{Site: {Value: !Sub "http://${Balancer.DNSName}"}}`)
	if change != nil {
		change(object(template["Resources"]))
	}
	raw, err := json.Marshal(template)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func compileELBInstanceStack(t *testing.T, name, template string) (StackRecord, error) {
	t.Helper()
	return compileStackWithParameters("us-east-1", name, template,
		map[string]string{"NamePrefix": "tc-hello-team", "TenkaCloudAccountId": "000000000000", "ExternalId": "fixture-external-id-only"},
		"CAPABILITY_NAMED_IAM", func(_ string, keys map[string]string) (map[string]string, error) {
			out := map[string]string{}
			for key := range keys {
				out[key] = "ami-local-pinned"
			}
			return out, nil
		})
}

// A stack puts a load balancer in front of an instance that only the security
// group of the load balancer may reach. Tags, health and forwarding are the ones
// of the API, and the stack takes everything away again.
func TestELBForwardsToAnInstanceOfItsStack(t *testing.T) {
	h := newELBHarness(t)
	db := h.store.Database()
	stacks := h.network.stacks
	h.gateway.Stacks = stacks
	network, err := NewEC2NetworkStore(db)
	if err != nil {
		t.Fatal(err)
	}
	record, err := compileELBInstanceStack(t, "internal-site", elbInstanceTemplate(t, func(r map[string]any) {
		// A Network Load Balancer can use this group. Its name comes before the others.
		r["AFront"] = map[string]any{"Type": stackTargetGroup, "Properties": map[string]any{"TargetType": "alb", "Protocol": "TCP", "Port": 80, "VpcId": map[string]any{"Ref": "Vpc"}}}
	}))
	if err != nil {
		t.Fatal(err)
	}
	healthy := true
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/healthz" && (!healthy || r.Host != "10.99.1.4:8080" || r.UserAgent() != "ELB-HealthChecker/2.0"):
			w.WriteHeader(500)
		case r.URL.Path == "/large":
			_, _ = w.Write(make([]byte, ec2WebAnswer+1))
		case r.URL.Path == "/slow":
			<-r.Context().Done()
		case r.URL.Path != "/healthz":
			w.WriteHeader(201)
			_, _ = io.WriteString(w, strings.Join([]string{r.Method, r.Host, r.RequestURI, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Port"), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Simulator-Token"), string(body)}, "|"))
		}
	}))
	defer web.Close()
	runtime := &guardedInstanceRuntime{network: network, record: record, web: web.Listener.Addr().String()}
	if err = stacks.ConfigureInstanceRuntime(runtime); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	balancer := elbDecode(t, h.ok("DescribeLoadBalancers")).LoadBalancers[0]
	if balancer.VPCID != networkID(record, "Vpc") || len(balancer.AvailabilityZones) != 2 || record.Outputs["Site"] != "http://"+balancer.DNSName || balancer.LoadBalancerArn != networkID(record, "Balancer") {
		t.Fatalf("%+v %+v", balancer, record.Outputs)
	}
	group, instance := networkID(record, "Group"), networkID(record, "Ec2")
	path := "/_elb/us-east-1/" + balancer.LoadBalancerName + "/80"
	answers := func(target string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := h.traffic("POST", path+target, "x=1", map[string]string{"X-Simulator-Token": "secret", "X-Forwarded-For": "203.0.113.9"})
		if w.Code != status {
			t.Fatal(target, w.Code, w.Body)
		}
		return w
	}
	if got := answers("/a%2Fb?q=1", 201).Body.String(); got != "POST|127.0.0.1|/a%2Fb?q=1|203.0.113.9, 192.0.2.1|80|http||x=1" {
		t.Fatal(got)
	}
	answers("/large", 502)
	direct := "/_ec2/us-east-1/" + instance + "/8080/healthz"
	if w := h.traffic("GET", direct, "", nil); w.Code != 504 {
		t.Fatal("a rule for a security group admitted a client outside the VPC", w.Code)
	}

	at := time.Now().Add(time.Hour)
	check := func(state, reason string) {
		t.Helper()
		if n, err := h.gateway.RunELBHealthChecks(t.Context(), elbAt(at), 4); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		at = at.Add(30 * time.Second)
		elbState(t, h.health(group), state, reason)
	}
	elbState(t, h.health(group), "initial", "Elb.InitialHealthChecking")
	check("healthy", "")
	healthy = false
	check("healthy", "")
	check("unhealthy", "Target.ResponseCodeMismatch")
	answers("/", 201) // With no healthy target the load balancer still uses all of them.
	healthy = true
	check("unhealthy", "Target.ResponseCodeMismatch") // Recovery needs both results.
	check("healthy", "")
	late := httptest.NewRequest("GET", "http://127.0.0.1/slow", nil)
	if status, _ := h.gateway.answerELB(httptest.NewRecorder(), late, "us-east-1", balancer.LoadBalancerName, 80, "/slow", 50*time.Millisecond); status != 504 {
		t.Fatal("the time that the caller waits was ignored", status)
	}

	// The group of the load balancer decides, not the client.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sg, err := networkRead(t.Context(), tx, "us-east-1", networkID(record, "Sg"))
	if err != nil {
		t.Fatal(err)
	}
	rules := sg.Ingress
	set := func(ingress []EC2IngressRule) {
		t.Helper()
		sg.Ingress = ingress
		raw, _ := json.Marshal(sg)
		if _, err := db.Exec("UPDATE aws_ec2_network_resources SET document=? WHERE id=?", string(raw), sg.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	set([]EC2IngressRule{{Protocol: "tcp", FromPort: 8080, ToPort: 8080, CIDR: "203.0.113.0/24"}})
	answers("/", 504)
	set([]EC2IngressRule{{Protocol: "tcp", FromPort: 8080, ToPort: 8080, CIDR: "198.51.100.0/24"}})
	if w := h.traffic("GET", direct, "", nil); w.Code != 500 {
		t.Fatal(w.Code)
	}
	answers("/", 504)
	check("healthy", "")
	check("unhealthy", "Target.Timeout")
	set([]EC2IngressRule{{Protocol: "tcp", FromPort: 8080, ToPort: 8080, CIDR: "10.99.1.5/32"}}) // the node in the zone of the instance
	answers("/", 201)
	set(rules)

	h.fail("TooManyTargets", 400, "RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", instance, "Targets.member.1.Port", "81")
	h.fail("InvalidTarget", 400, "RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", instance+":8080")
	h.ok("RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", instance)
	h.ok("DeregisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", instance)
	answers("/", 503)
	h.fail("InvalidTarget", 400, "RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", "i-00000000000000000")
	h.ok("RegisterTargets", "TargetGroupArn", group, "Targets.member.1.Id", instance, "Targets.member.1.Port", "8080")
	if health := h.health(group); health[0].Target.ID != instance || health[0].Target.Port != 8080 {
		t.Fatalf("%+v", health)
	}
	// An answer about a target that is not registered names the port of the question.
	asked := elbDecode(t, h.ok("DescribeTargetHealth", "TargetGroupArn", group, "Targets.member.1.Id", instance, "Targets.member.1.Port", "81",
		"Targets.member.2.Id", "i-00000000000000000", "Targets.member.3.Id", instance, "Targets.member.3.Port", "8080")).Health
	if len(asked) != 3 || asked[0].Target.Port != 81 || asked[1].Target.Port != 8080 || asked[0].TargetHealth.Reason != "Target.NotRegistered" ||
		asked[1].TargetHealth.Reason != "Target.NotRegistered" || asked[2] != h.health(group)[0] {
		t.Fatalf("%+v", asked)
	}
	answers("/", 201)

	// The API refuses an instance group that no local instance can serve.
	for _, bad := range []struct{ code, name, value string }{
		{"InvalidConfigurationRequest", "Protocol", "HTTPS"}, {"InvalidConfigurationRequest", "ProtocolVersion", "HTTP2"},
		{"ValidationError", "VpcId", ""}, {"ValidationError", "Port", ""}, {"InvalidConfigurationRequest", "HealthCheckPort", "80"},
		{"InvalidConfigurationRequest", "HealthCheckEnabled", "false"},
	} {
		fields := map[string]string{"Name": "bad", "Protocol": "HTTP", "Port": "80", "VpcId": h.network.vpc, bad.name: bad.value}
		var pairs []string
		for name, value := range fields {
			if value != "" {
				pairs = append(pairs, name, value)
			}
		}
		h.fail(bad.code, 400, "CreateTargetGroup", pairs...)
	}
	other := elbDecode(t, h.ok("CreateTargetGroup", "Name", "other", "Protocol", "HTTP", "Port", "80", "VpcId", h.network.vpc)).TargetGroups[0]
	if other.TargetType != "instance" || other.HealthCheckIntervalSeconds != 30 || other.HealthyThresholdCount != 5 || other.HealthCheckPath != "/" {
		t.Fatalf("%+v", other)
	}
	h.fail("InvalidTarget", 400, "RegisterTargets", "TargetGroupArn", other.TargetGroupArn, "Targets.member.1.Id", instance) // another VPC
	h.fail("InvalidTarget", 400, "RegisterTargets", "TargetGroupArn", other.TargetGroupArn, "Targets.member.1.Id", lambdaARN("us-east-1", "fn"))
	h.fail("InvalidSubnet", 400, "CreateLoadBalancer", "Name", "stolen", "Subnets.member.1", networkID(record, "PublicSubnet"), "Subnets.member.2", networkID(record, "SubnetB"), "SecurityGroups.member.1", networkID(record, "AlbSg"))

	tags := func(arn string) map[string]string {
		t.Helper()
		var out struct {
			Tags []elbTagWire `xml:"DescribeTagsResult>TagDescriptions>member>Tags>member"`
		}
		if err := xml.Unmarshal([]byte(h.ok("DescribeTags", "ResourceArns.member.1", arn)), &out); err != nil {
			t.Fatal(err)
		}
		result := map[string]string{}
		for _, tag := range out.Tags {
			result[tag.Key] = tag.Value
		}
		return result
	}
	listener := networkID(record, "Listener")
	h.ok("AddTags", "ResourceArns.member.1", group, "ResourceArns.member.2", listener, "Tags.member.1.Key", "Team", "Tags.member.1.Value", "a")
	h.ok("RemoveTags", "ResourceArns.member.1", group, "TagKeys.member.1", "Name", "TagKeys.member.2", "absent")
	if got := tags(group); len(got) != 1 || got["Team"] != "a" {
		t.Fatal(got)
	}
	h.fail("TargetGroupNotFound", 400, "AddTags", "ResourceArns.member.1", listener, "ResourceArns.member.2", strings.Replace(group, "/", "/x", 1), "Tags.member.1.Key", "Team", "Tags.member.1.Value", "b")
	if got := tags(listener); len(got) != 1 || got["Team"] != "a" {
		t.Fatal("a refused call changed another resource", got)
	}
	if got := tags(balancer.LoadBalancerArn); len(got) != 0 {
		t.Fatal(got)
	}
	answers("/", 201) // Tags leave the rest of the documents as it was.

	// Another load balancer uses this one: the refusal comes before the instance stops.
	h.ok("CreateListener", "LoadBalancerArn", balancer.LoadBalancerArn, "Port", "8081", "Protocol", "HTTP", "DefaultActions.member.1.Type", "forward", "DefaultActions.member.1.TargetGroupArn", group)
	outside := []string{"TargetGroupArn", elbDecode(t, h.ok("CreateTargetGroup", "Name", "outside", "Protocol", "TCP", "Port", "80", "TargetType", "alb", "VpcId", networkID(record, "Vpc"))).TargetGroups[0].TargetGroupArn, "Targets.member.1.Id", balancer.LoadBalancerArn}
	h.ok("RegisterTargets", outside...)
	var refused ssmFailure
	if err = stacks.Delete("us-east-1", "internal-site"); !errors.As(err, &refused) || !strings.Contains(refused.message, outside[1]) || runtime.attempt.sealed.Load() {
		t.Fatal("a load balancer in use", err)
	}
	answers("/", 201)
	h.ok("DeleteTargetGroup", outside[:2]...)
	h.ok("RegisterTargets", append([]string{"TargetGroupArn", networkID(record, "AFront")}, outside[2:]...)...)
	if err = stacks.Delete("us-east-1", "internal-site"); err != nil {
		t.Fatal(err)
	}
	answers("/", 404)
	if left := elbDecode(t, h.ok("DescribeTargetGroups")).TargetGroups; len(left) != 1 || left[0].TargetGroupArn != other.TargetGroupArn {
		t.Fatalf("%+v", left)
	}
}

func TestStackLoadBalancerRefusesWhatTheAPIRefuses(t *testing.T) {
	stacks, _, _ := networkFixture(t)
	if _, err := NewELBStore(stacks.db); err != nil {
		t.Fatal(err)
	}
	if err := stacks.ConfigureInstanceRuntime(startedInstanceRuntime{}); err != nil {
		t.Fatal(err)
	}
	properties := func(resources map[string]any, name string) map[string]any {
		return object(object(resources[name])["Properties"])
	}
	for _, test := range []struct {
		want   string
		change func(resources map[string]any)
	}{
		{"Unsupported request field: Extra", func(r map[string]any) { properties(r, "Balancer")["Extra"] = "x" }},
		{"Unsupported request field: TargetGroupAttributes", func(r map[string]any) {
			properties(r, "Group")["TargetGroupAttributes"] = []any{map[string]any{"Key": "stickiness.enabled", "Value": "true"}}
		}},
		{"unsupported property member", func(r map[string]any) {
			properties(r, "Balancer")["Subnets"] = map[string]any{"member": map[string]any{"1": "subnet-1"}}
		}},
		{"unsupported property Matcher.HttpCode", func(r map[string]any) { properties(r, "Group")["Matcher.HttpCode"] = "200" }},
		{"TLS", func(r map[string]any) { properties(r, "Group")["Protocol"] = "HTTPS" }},
		{"can only register an instance", func(r map[string]any) {
			properties(r, "Group")["Targets"] = []any{map[string]any{"Id": lambdaARN("us-east-1", "fn")}}
		}},
		{"Port is required for a listener.", func(r map[string]any) { delete(properties(r, "Listener"), "Port") }},
		{"one subnet per Availability Zone", func(r map[string]any) { delete(properties(r, "SubnetB"), "AvailabilityZone") }},
		{"does not belong to the VPC of the stack", func(r map[string]any) { properties(r, "Balancer")["SecurityGroups"] = []any{"sg-11111111"} }},
		{"default rule", func(r map[string]any) { properties(r, "Sg")["SecurityGroupEgress"] = []any{} }},
		{"either CidrIp or", func(r map[string]any) {
			object(properties(r, "Sg")["SecurityGroupIngress"].([]any)[0])["CidrIp"] = "0.0.0.0/0"
		}},
	} {
		record, err := compileELBInstanceStack(t, "refused", elbInstanceTemplate(t, test.change))
		if err == nil {
			err = stacks.Create(record)
		}
		var failure ssmFailure
		if !errors.As(err, &failure) || !strings.Contains(failure.message, test.want) {
			t.Errorf("want %q, got %v", test.want, err)
		}
		var left int
		if err = stacks.db.QueryRow("SELECT (SELECT count(*) FROM aws_elb_load_balancers)+(SELECT count(*) FROM aws_elb_target_groups)+(SELECT count(*) FROM aws_elb_listeners)").Scan(&left); err != nil || left != 0 {
			t.Fatal("a refused stack left load balancing resources", left, err)
		}
	}
}
