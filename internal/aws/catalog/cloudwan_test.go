package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// cwanLab drives Network Manager with a native EC2 network store beside it.
type cwanLab struct {
	*harness
	global string
}

const (
	cwanVPCa = "vpc-0000000000000a001" // us-east-1, prod
	cwanVPCb = "vpc-0000000000000b001" // ap-northeast-1, dev
	cwanVPCc = "vpc-0000000000000c001" // us-east-1, shared
)

func newCWANLab(t *testing.T) *cwanLab {
	t.Helper()
	h := newHarness(t, networkManager)
	h.now = h.now.Add(321 * time.Millisecond)
	l := &cwanLab{harness: h}
	inject(t, h.db, `CREATE TABLE IF NOT EXISTS aws_ec2_network_resources(region TEXT NOT NULL,id TEXT NOT NULL,stack_id TEXT NOT NULL,kind TEXT NOT NULL,document TEXT NOT NULL,revision INTEGER NOT NULL CHECK(revision>0),PRIMARY KEY(region,id))`, ec2CIDRSchema)
	l.ec2("us-east-1", cwanVPCa, "AWS::EC2::VPC", "", "10.1.0.0/16", "")
	l.ec2("us-east-1", "subnet-0000000000000a011", "AWS::EC2::Subnet", cwanVPCa, "10.1.1.0/24", "us-east-1a")
	l.ec2("us-east-1", "subnet-0000000000000a012", "AWS::EC2::Subnet", cwanVPCa, "10.1.2.0/24", "us-east-1a")
	l.ec2("us-east-1", "subnet-0000000000000a013", "AWS::EC2::Subnet", cwanVPCa, "10.1.3.0/24", "us-east-1b")
	l.ec2("ap-northeast-1", cwanVPCb, "AWS::EC2::VPC", "", "10.2.0.0/16", "")
	l.ec2("ap-northeast-1", "subnet-0000000000000b011", "AWS::EC2::Subnet", cwanVPCb, "10.2.1.0/24", "ap-northeast-1a")
	l.ec2("us-east-1", cwanVPCc, "AWS::EC2::VPC", "", "10.3.0.0/16", "")
	l.ec2("us-east-1", "subnet-0000000000000c011", "AWS::EC2::Subnet", cwanVPCc, "10.3.1.0/24", "us-east-1a")
	created := l.call("POST", "/global-networks", map[string]any{})
	expect(t, created, 200, "")
	l.global = str(created.body["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
	return l
}

func (l *cwanLab) ec2(region, id, kind, vpc, cidr, zone string) {
	l.t.Helper()
	document, _ := json.Marshal(map[string]any{"ID": id, "Kind": kind, "Region": region, "VPCID": vpc, "CIDR": cidr, "AvailabilityZone": zone})
	inject(l.t, l.db, fmt.Sprintf(`INSERT INTO aws_ec2_network_resources VALUES('%s','%s','native','%s','%s',1)`, region, id, kind, document))
}

func (l *cwanLab) call(method, path string, input any) reply {
	l.t.Helper()
	if m, typed := input.(map[string]any); typed && m == nil {
		input = nil
	}
	return l.rest("networkmanager", method, path, input)
}

func (l *cwanLab) ok(method, path string, input any) map[string]any {
	l.t.Helper()
	r := l.call(method, path, input)
	if r.status != 200 {
		l.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func (l *cwanLab) refused(method, path string, input any, status int, code string) reply {
	l.t.Helper()
	before := l.state()
	r := l.call(method, path, input)
	if r.status != status || r.code() != code {
		l.t.Fatalf("%s %s: want %d %s, got %d %s", method, path, status, code, r.status, r.raw)
	}
	if l.state() != before {
		l.t.Fatalf("%s %s: a refused request changed state", method, path)
	}
	return r
}

// state renders every Cloud WAN table.
func (l *cwanLab) state() string {
	l.t.Helper()
	var out strings.Builder
	for _, query := range []string{"SELECT * FROM aws_cwan_core_networks ORDER BY id", "SELECT * FROM aws_cwan_policy_versions ORDER BY core,version",
		"SELECT * FROM aws_cwan_attachments ORDER BY id", "SELECT arn,tags FROM aws_catalog_resources WHERE service='networkmanager' ORDER BY arn"} {
		rows, err := l.db.Query(query)
		if err != nil {
			l.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				l.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func cwanDocument(mutate func(map[string]any)) string {
	policy := map[string]any{
		"version": "2021.12",
		"core-network-configuration": map[string]any{
			"asn-ranges":     []any{"64512-64520"},
			"edge-locations": []any{map[string]any{"location": "us-east-1"}, map[string]any{"location": "ap-northeast-1", "asn": 64515}},
		},
		"segments": []any{
			map[string]any{"name": "prod", "require-attachment-acceptance": false},
			map[string]any{"name": "dev"},
			map[string]any{"name": "shared", "require-attachment-acceptance": false, "isolate-attachments": true, "edge-locations": []any{"us-east-1"}},
		},
		"attachment-policies": []any{
			map[string]any{"rule-number": 100, "conditions": []any{map[string]any{"type": "tag-value", "key": "env", "operator": "equals", "value": "prod"}},
				"action": map[string]any{"association-method": "constant", "segment": "prod"}},
			map[string]any{"rule-number": 200, "conditions": []any{map[string]any{"type": "tag-exists", "key": "segment"}},
				"action": map[string]any{"association-method": "tag", "tag-value-of-key": "segment"}},
		},
		"segment-actions": []any{
			map[string]any{"action": "share", "mode": "attachment-route", "segment": "shared", "share-with": "*"},
			map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"192.0.2.0/24"}, "destinations": "blackhole"},
		},
	}
	if mutate != nil {
		mutate(policy)
	}
	text, _ := json.Marshal(policy)
	return string(text)
}

// core creates a core network with a policy and executes version 1.
func (l *cwanLab) core(document string) string {
	l.t.Helper()
	created := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": l.global, "PolicyDocument": document})
	id := str(created["CoreNetwork"].(map[string]any)["CoreNetworkId"])
	l.ok("POST", "/core-networks/"+id+"/core-network-change-sets/1/execute", nil)
	return id
}

func cwanVPCArnOf(region, vpc string) string {
	return "arn:aws:ec2:" + region + ":000000000000:vpc/" + vpc
}

func cwanSubnetArnOf(region, subnet string) string {
	return "arn:aws:ec2:" + region + ":000000000000:subnet/" + subnet
}

func (l *cwanLab) attach(core, region, vpc string, subnets []string, tags map[string]string) map[string]any {
	l.t.Helper()
	input := map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf(region, vpc)}
	arns := []any{}
	for _, s := range subnets {
		arns = append(arns, cwanSubnetArnOf(region, s))
	}
	input["SubnetArns"] = arns
	if tags != nil {
		list := []any{}
		for k, v := range tags {
			list = append(list, map[string]any{"Key": k, "Value": v})
		}
		input["Tags"] = list
	}
	return l.ok("POST", "/vpc-attachments", input)["VpcAttachment"].(map[string]any)["Attachment"].(map[string]any)
}

func TestCloudWANCoreNetworkPolicyLifecycleOverTheWire(t *testing.T) {
	l := newCWANLab(t)
	created := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": l.global, "Description": "backbone", "PolicyDocument": cwanDocument(nil)})["CoreNetwork"].(map[string]any)
	id := str(created["CoreNetworkId"])
	if !cwanCoreID.MatchString(id) || created["CoreNetworkArn"] != "arn:aws:networkmanager::000000000000:core-network/"+id || created["State"] != "AVAILABLE" || created["GlobalNetworkId"] != l.global {
		t.Fatalf("created %v", created)
	}
	if stamp, ok := created["CreatedAt"].(json.Number); !ok || stamp.String() != fmt.Sprintf("%d.321", l.now.Unix()) {
		t.Fatalf("CreatedAt must be epoch seconds with milliseconds: %v", created["CreatedAt"])
	}
	// "Deploying a new policy version never occurs automatically."
	if len(created["Segments"].([]any)) != 0 || len(created["Edges"].([]any)) != 0 {
		t.Fatalf("a core network has no segments before a policy is executed: %v", created)
	}
	l.refused("GET", "/core-networks/"+id+"/core-network-policy", nil, 404, "ResourceNotFoundException")
	latest := l.ok("GET", "/core-networks/"+id+"/core-network-policy?alias=LATEST", nil)["CoreNetworkPolicy"].(map[string]any)
	if latest["PolicyVersionId"] != json.Number("1") || latest["ChangeSetState"] != "READY_TO_EXECUTE" || latest["Alias"] != "LATEST" || latest["PolicyDocument"] != cwanDocument(nil) {
		t.Fatalf("version 1 %v", latest)
	}
	changes := l.ok("GET", "/core-networks/"+id+"/core-network-change-sets/1", nil)["CoreNetworkChanges"].([]any)
	var kinds []string
	for _, c := range changes {
		change := c.(map[string]any)
		kinds = append(kinds, fmt.Sprintf("%s:%s:%s", change["Type"], change["Action"], change["Identifier"]))
	}
	if got := strings.Join(kinds, " "); got != "CORE_NETWORK_SEGMENT:ADD:dev CORE_NETWORK_SEGMENT:ADD:prod CORE_NETWORK_SEGMENT:ADD:shared CORE_NETWORK_EDGE:ADD:ap-northeast-1 CORE_NETWORK_EDGE:ADD:us-east-1 ATTACHMENT_ROUTE_STATIC:ADD:192.0.2.0/24" {
		t.Fatalf("change set of version 1: %s", got)
	}
	l.ok("POST", "/core-networks/"+id+"/core-network-change-sets/1/execute", nil)
	core := l.ok("GET", "/core-networks/"+id, nil)["CoreNetwork"].(map[string]any)
	segments, _ := json.Marshal(core["Segments"])
	edges, _ := json.Marshal(core["Edges"])
	if string(segments) != `[{"EdgeLocations":["us-east-1","ap-northeast-1"],"Name":"prod","SharedSegments":["shared"]},{"EdgeLocations":["us-east-1","ap-northeast-1"],"Name":"dev","SharedSegments":["shared"]},{"EdgeLocations":["us-east-1"],"Name":"shared","SharedSegments":["dev","prod"]}]` {
		t.Fatalf("segments %s", segments)
	}
	// The first edge takes the lowest free ASN; the second keeps its own.
	if string(edges) != `[{"Asn":64512,"EdgeLocation":"us-east-1"},{"Asn":64515,"EdgeLocation":"ap-northeast-1"}]` {
		t.Fatalf("edges %s", edges)
	}
	live := l.ok("GET", "/core-networks/"+id+"/core-network-policy", nil)["CoreNetworkPolicy"].(map[string]any)
	if live["Alias"] != "LIVE" || live["ChangeSetState"] != "EXECUTION_SUCCEEDED" {
		t.Fatalf("live %v", live)
	}
	l.refused("POST", "/core-networks/"+id+"/core-network-change-sets/1/execute", nil, 409, "ConflictException")

	// Version 2 removes the static route; version 3 restores version 1.
	second := cwanDocument(func(p map[string]any) { p["segment-actions"] = p["segment-actions"].([]any)[:1] })
	put := l.ok("POST", "/core-networks/"+id+"/core-network-policy", map[string]any{"PolicyDocument": second, "Description": "no blackhole", "LatestVersionId": 1})["CoreNetworkPolicy"].(map[string]any)
	if put["PolicyVersionId"] != json.Number("2") || put["Alias"] != "LATEST" || put["Description"] != "no blackhole" || put["ChangeSetState"] != "READY_TO_EXECUTE" {
		t.Fatalf("version 2 %v", put)
	}
	l.refused("POST", "/core-networks/"+id+"/core-network-policy", map[string]any{"PolicyDocument": second, "LatestVersionId": 1}, 409, "ConflictException")
	diff := l.ok("GET", "/core-networks/"+id+"/core-network-change-sets/2", nil)["CoreNetworkChanges"].([]any)
	if len(diff) != 1 || diff[0].(map[string]any)["Action"] != "REMOVE" || diff[0].(map[string]any)["Type"] != "ATTACHMENT_ROUTE_STATIC" {
		t.Fatalf("change set of version 2 against LIVE: %v", diff)
	}
	restored := l.ok("POST", "/core-networks/"+id+"/core-network-policy-versions/1/restore", nil)["CoreNetworkPolicy"].(map[string]any)
	if restored["PolicyVersionId"] != json.Number("3") || restored["PolicyDocument"] != cwanDocument(nil) {
		t.Fatalf("restored %v", restored)
	}
	l.ok("POST", "/core-networks/"+id+"/core-network-change-sets/3/execute", nil)
	states := map[string]string{}
	for _, item := range l.ok("GET", "/core-networks/"+id+"/core-network-policy-versions", nil)["CoreNetworkPolicyVersions"].([]any) {
		v := item.(map[string]any)
		states[v["PolicyVersionId"].(json.Number).String()] = str(v["ChangeSetState"]) + "/" + str(v["Alias"])
		if _, has := v["PolicyDocument"]; has {
			t.Fatal("a version summary carries no document")
		}
	}
	// "The Change set state of any previous policies that were in a Ready to
	// execute change set state change to Out of date."
	if fmt.Sprint(states) != "map[1:EXECUTION_SUCCEEDED/ 2:OUT_OF_DATE/ 3:EXECUTION_SUCCEEDED/LIVE]" {
		t.Fatalf("version states %v", states)
	}
	l.refused("POST", "/core-networks/"+id+"/core-network-change-sets/2/execute", nil, 409, "ConflictException")
	// "Any policy except your current LIVE policy can be deleted."
	l.refused("DELETE", "/core-networks/"+id+"/core-network-policy-versions/3", nil, 409, "ConflictException")
	deleted := l.ok("DELETE", "/core-networks/"+id+"/core-network-policy-versions/2", nil)["CoreNetworkPolicy"].(map[string]any)
	if deleted["PolicyVersionId"] != json.Number("2") {
		t.Fatalf("deleted %v", deleted)
	}
	l.refused("GET", "/core-networks/"+id+"/core-network-policy?policyVersionId=2", nil, 404, "ResourceNotFoundException")
	// Version numbers are not reused after a deletion.
	if v := l.ok("POST", "/core-networks/"+id+"/core-network-policy", map[string]any{"PolicyDocument": second})["CoreNetworkPolicy"].(map[string]any)["PolicyVersionId"]; v != json.Number("4") {
		t.Fatalf("next version %v", v)
	}
	updated := l.ok("PATCH", "/core-networks/"+id, map[string]any{"Description": "renamed"})["CoreNetwork"].(map[string]any)
	if updated["Description"] != "renamed" {
		t.Fatalf("updated %v", updated)
	}
	listed := l.ok("GET", "/core-networks", nil)["CoreNetworks"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["Description"] != "renamed" || listed[0].(map[string]any)["OwnerAccountId"] != "000000000000" {
		t.Fatalf("listed %v", listed)
	}
	gone := l.ok("DELETE", "/core-networks/"+id, nil)["CoreNetwork"].(map[string]any)
	if gone["State"] != "DELETING" {
		t.Fatalf("deleted core %v", gone)
	}
	if l.count("SELECT count(*) FROM aws_cwan_policy_versions") != 0 {
		t.Fatal("deleting a core network deletes its policy versions")
	}
	l.refused("GET", "/core-networks/"+id, nil, 404, "ResourceNotFoundException")
}

func (l *cwanLab) count(query string, args ...any) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow(query, args...).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

// Every rule of the policy parameters page that the simulator checks refuses
// the document with CoreNetworkPolicyException, names the path and stores
// nothing.
func TestCloudWANPolicyDocumentRulesRefuseWithPaths(t *testing.T) {
	l := newCWANLab(t)
	id := l.core(cwanDocument(nil))
	config := func(p map[string]any) map[string]any { return p["core-network-configuration"].(map[string]any) }
	segments := func(p map[string]any) []any { return p["segments"].([]any) }
	cases := map[string]struct {
		document string
		path     string
	}{
		"not JSON":              {"{", "$"},
		"text after the object": {cwanDocument(nil) + "]", "$"},
		"byte-order mark":       {"\xef\xbb\xbf" + cwanDocument(nil), "$"},
		"version":               {cwanDocument(func(p map[string]any) { p["version"] = "2020.01" }), "$.version"},
		"missing configuration": {cwanDocument(func(p map[string]any) { delete(p, "core-network-configuration") }), "$.core-network-configuration"},
		"region code":           {cwanDocument(func(p map[string]any) { config(p)["edge-locations"] = []any{map[string]any{"location": "Tokyo"}} }), "$.core-network-configuration.edge-locations[0].location"},
		"duplicate edge": {cwanDocument(func(p map[string]any) {
			config(p)["edge-locations"] = []any{map[string]any{"location": "us-east-1"}, map[string]any{"location": "us-east-1"}}
		}), "$.core-network-configuration.edge-locations[1].location"},
		"asn range outside":  {cwanDocument(func(p map[string]any) { config(p)["asn-ranges"] = []any{"64000-64600"} }), "$.core-network-configuration.asn-ranges[0]"},
		"asn range reversed": {cwanDocument(func(p map[string]any) { config(p)["asn-ranges"] = []any{"64520-64512"} }), "$.core-network-configuration.asn-ranges[0]"},
		"asn outside the ranges": {cwanDocument(func(p map[string]any) {
			config(p)["edge-locations"] = []any{map[string]any{"location": "us-east-1", "asn": 65000}}
		}), "$.core-network-configuration.edge-locations[0].asn"},
		"asn exhausted": {cwanDocument(func(p map[string]any) {
			config(p)["asn-ranges"] = []any{"64512-64512"}
			config(p)["edge-locations"] = []any{map[string]any{"location": "us-east-1"}, map[string]any{"location": "ap-northeast-1"}}
		}), "$.core-network-configuration.asn-ranges"},
		"segment name":      {cwanDocument(func(p map[string]any) { segments(p)[0].(map[string]any)["name"] = "pro-d" }), "$.segments[0].name"},
		"duplicate segment": {cwanDocument(func(p map[string]any) { segments(p)[1].(map[string]any)["name"] = "prod" }), "$.segments[1].name"},
		"segment edge":      {cwanDocument(func(p map[string]any) { segments(p)[0].(map[string]any)["edge-locations"] = []any{"eu-west-1"} }), "$.segments[0].edge-locations"},
		"allow and deny": {cwanDocument(func(p map[string]any) {
			s := segments(p)[0].(map[string]any)
			s["allow-filter"] = []any{"dev"}
			s["deny-filter"] = []any{"shared"}
		}), "$.segments[0]"},
		"unknown filter":        {cwanDocument(func(p map[string]any) { segments(p)[0].(map[string]any)["deny-filter"] = []any{"ghost"} }), "$.segments[0]"},
		"no segments":           {cwanDocument(func(p map[string]any) { p["segments"] = []any{} }), "$.segments"},
		"unsupported section":   {cwanDocument(func(p map[string]any) { p["routing-policies"] = []any{} }), "$.routing-policies"},
		"unknown parameter":     {cwanDocument(func(p map[string]any) { segments(p)[0].(map[string]any)["color"] = "red" }), "$.segments[0].color"},
		"control character":     {cwanDocument(func(p map[string]any) { segments(p)[0].(map[string]any)["description"] = "a\x00b" }), "$.segments[0].description"},
		"duplicate rule number": {cwanDocument(func(p map[string]any) { p["attachment-policies"].([]any)[1].(map[string]any)["rule-number"] = 100 }), "$.attachment-policies[1].rule-number"},
		"rule number range":     {cwanDocument(func(p map[string]any) { p["attachment-policies"].([]any)[0].(map[string]any)["rule-number"] = 70000 }), "$.attachment-policies[0].rule-number"},
		"unknown rule segment": {cwanDocument(func(p map[string]any) {
			p["attachment-policies"].([]any)[0].(map[string]any)["action"].(map[string]any)["segment"] = "ghost"
		}), "$.attachment-policies[0].action.segment"},
		"operator": {cwanDocument(func(p map[string]any) {
			p["attachment-policies"].([]any)[0].(map[string]any)["conditions"].([]any)[0].(map[string]any)["operator"] = "matches"
		}), "$.attachment-policies[0].conditions[0].operator"},
		"logic needed": {cwanDocument(func(p map[string]any) {
			r := p["attachment-policies"].([]any)[0].(map[string]any)
			r["conditions"] = []any{map[string]any{"type": "any"}, map[string]any{"type": "any"}}
		}), "$.attachment-policies[0].condition-logic"},
		"attachment type value": {cwanDocument(func(p map[string]any) {
			p["attachment-policies"].([]any)[0].(map[string]any)["conditions"] = []any{map[string]any{"type": "attachment-type", "operator": "equals", "value": "lambda"}}
		}), "$.attachment-policies[0].conditions[0].value"},
		"share mode": {cwanDocument(func(p map[string]any) { p["segment-actions"].([]any)[0].(map[string]any)["mode"] = "all" }), "$.segment-actions[0].mode"},
		"send-via": {cwanDocument(func(p map[string]any) {
			p["segment-actions"] = []any{map[string]any{"action": "send-via", "segment": "prod"}}
		}), "$.segment-actions[0].action"},
		"route cidr": {cwanDocument(func(p map[string]any) {
			p["segment-actions"].([]any)[1].(map[string]any)["destination-cidr-blocks"] = []any{"10.0.0.1/8"}
		}), "$.segment-actions[1].destination-cidr-blocks[0]"},
		"route destination": {cwanDocument(func(p map[string]any) {
			p["segment-actions"].([]any)[1].(map[string]any)["destinations"] = []any{"vpc-1"}
		}), "$.segment-actions[1].destinations"},
		"too many segments": {cwanDocument(func(p map[string]any) {
			list := []any{}
			for i := 0; i <= cwanMaxSegments; i++ {
				list = append(list, map[string]any{"name": fmt.Sprintf("s%d", i)})
			}
			p["segments"] = list
			delete(p, "attachment-policies")
			delete(p, "segment-actions")
		}), "$.segments"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l.t = t
			r := l.refused("POST", "/core-networks/"+id+"/core-network-policy", map[string]any{"PolicyDocument": tc.document}, 400, "CoreNetworkPolicyException")
			errs, _ := r.body["Errors"].([]any)
			found := false
			for _, e := range errs {
				item := e.(map[string]any)
				if item["Path"] == tc.path && item["ErrorCode"] != nil && item["Message"] != nil {
					found = true
				}
			}
			if !found {
				t.Fatalf("no error at %s: %s", tc.path, r.raw)
			}
		})
	}
	l.t = t
	// The same rules apply to a policy sent with CreateCoreNetwork.
	other := l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"]
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "PolicyDocument": "{}"}, 400, "CoreNetworkPolicyException")
}

// Attachment policies map attachments to segments by tags; a segment that
// requires acceptance holds the attachment in PENDING_ATTACHMENT_ACCEPTANCE.
func TestCloudWANVPCAttachmentsFollowTheAttachmentPolicies(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	prod := l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011", "subnet-0000000000000a013"}, map[string]string{"env": "prod"})
	if prod["State"] != "AVAILABLE" || prod["SegmentName"] != "prod" || prod["AttachmentPolicyRuleNumber"] != json.Number("100") || prod["EdgeLocation"] != "us-east-1" ||
		prod["AttachmentType"] != "VPC" || prod["ResourceArn"] != cwanVPCArnOf("us-east-1", cwanVPCa) || prod["OwnerAccountId"] != "000000000000" {
		t.Fatalf("prod attachment %v", prod)
	}
	id := str(prod["AttachmentId"])
	if !cwanAttachmentID.MatchString(id) {
		t.Fatalf("attachment id %s", id)
	}
	// The tag association reads the segment name from the tag; dev requires acceptance.
	dev := l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})
	if dev["State"] != "PENDING_ATTACHMENT_ACCEPTANCE" || dev["SegmentName"] != "dev" || dev["AttachmentPolicyRuleNumber"] != json.Number("200") {
		t.Fatalf("dev attachment %v", dev)
	}
	// No rule matches: the attachment is not associated to a segment.
	loose := l.attach(core, "us-east-1", cwanVPCc, []string{"subnet-0000000000000c011"}, map[string]string{"segment": "ghost"})
	if _, has := loose["SegmentName"]; has || loose["State"] != "AVAILABLE" {
		t.Fatalf("unmatched attachment %v", loose)
	}
	full := l.ok("GET", "/vpc-attachments/"+id, nil)["VpcAttachment"].(map[string]any)
	options, _ := json.Marshal(full["Options"])
	if string(options) != `{"SecurityGroupReferencingSupport":true}` || len(full["SubnetArns"].([]any)) != 2 {
		t.Fatalf("vpc attachment %v", full)
	}
	l.refused("POST", "/attachments/"+id+"/accept", nil, 409, "ConflictException")
	accepted := l.ok("POST", "/attachments/"+str(dev["AttachmentId"])+"/accept", nil)["Attachment"].(map[string]any)
	if accepted["State"] != "AVAILABLE" {
		t.Fatalf("accepted %v", accepted)
	}
	other := l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})
	if rejected := l.ok("POST", "/attachments/"+str(other["AttachmentId"])+"/reject", nil)["Attachment"].(map[string]any); rejected["State"] != "REJECTED" {
		t.Fatalf("rejected %v", rejected)
	}
	l.refused("POST", "/attachments/"+str(other["AttachmentId"])+"/accept", nil, 409, "ConflictException")
	// Filters and paging of ListAttachments.
	list := func(query string) []string {
		var ids []string
		for _, item := range l.ok("GET", "/attachments"+query, nil)["Attachments"].([]any) {
			ids = append(ids, str(item.(map[string]any)["AttachmentId"]))
		}
		return ids
	}
	if got := list("?edgeLocation=ap-northeast-1"); len(got) != 2 {
		t.Fatalf("edge filter %v", got)
	}
	if got := list("?state=REJECTED"); len(got) != 1 || got[0] != str(other["AttachmentId"]) {
		t.Fatalf("state filter %v", got)
	}
	if got := list("?attachmentType=CONNECT"); len(got) != 0 {
		t.Fatalf("type filter %v", got)
	}
	if got := list("?coreNetworkId=core-network-00000000000000000"); len(got) != 0 {
		t.Fatalf("core filter %v", got)
	}
	var paged []string
	token := ""
	for page := 0; page < 10; page++ {
		query := "?maxResults=1&edgeLocation=us-east-1"
		if token != "" {
			query += "&nextToken=" + url.QueryEscape(token)
		}
		body := l.ok("GET", "/attachments"+query, nil)
		for _, item := range body["Attachments"].([]any) {
			paged = append(paged, str(item.(map[string]any)["AttachmentId"]))
		}
		token, _ = body["NextToken"].(string)
		if token == "" {
			break
		}
	}
	if len(paged) != 2 {
		t.Fatalf("paged %v", paged)
	}
	l.refused("GET", "/attachments?maxResults=1&nextToken="+url.QueryEscape("forged"), nil, 400, "ValidationException")
	deleted := l.ok("DELETE", "/attachments/"+str(other["AttachmentId"]), nil)["Attachment"].(map[string]any)
	if deleted["State"] != "DELETING" {
		t.Fatalf("deleted %v", deleted)
	}
	l.refused("GET", "/vpc-attachments/"+str(other["AttachmentId"]), nil, 404, "ResourceNotFoundException")
	// A core network with attachments cannot be deleted, nor its global network.
	l.refused("DELETE", "/core-networks/"+core, nil, 409, "ConflictException")
	l.refused("DELETE", "/global-networks/"+l.global, nil, 409, "ConflictException")
}

func TestCloudWANAttachmentRefusalsChangeNothing(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	pending := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"]})["CoreNetwork"].(map[string]any)["CoreNetworkId"]
	l.ec2("eu-west-1", "vpc-0000000000000e001", "AWS::EC2::VPC", "", "10.9.0.0/16", "")
	request := func(change func(map[string]any)) map[string]any {
		input := map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}}
		change(input)
		return input
	}
	cases := map[string]struct {
		input  map[string]any
		status int
		code   string
	}{
		"no live policy":       {request(func(m map[string]any) { m["CoreNetworkId"] = pending }), 400, "ValidationException"},
		"missing core":         {request(func(m map[string]any) { m["CoreNetworkId"] = "core-network-00000000000000000" }), 404, "ResourceNotFoundException"},
		"missing vpc":          {request(func(m map[string]any) { m["VpcArn"] = cwanVPCArnOf("us-east-1", "vpc-0000000000000f001") }), 400, "ValidationException"},
		"other account":        {request(func(m map[string]any) { m["VpcArn"] = "arn:aws:ec2:us-east-1:111111111111:vpc/" + cwanVPCa }), 400, "ValidationException"},
		"region not simulated": {request(func(m map[string]any) { m["VpcArn"] = cwanVPCArnOf("eu-west-1", "vpc-0000000000000e001") }), 400, "ValidationException"},
		"subnet elsewhere": {request(func(m map[string]any) {
			m["SubnetArns"] = []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000c011")}
		}), 400, "ValidationException"},
		"subnet missing": {request(func(m map[string]any) {
			m["SubnetArns"] = []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a099")}
		}), 400, "ValidationException"},
		"subnet other region": {request(func(m map[string]any) {
			m["SubnetArns"] = []any{cwanSubnetArnOf("ap-northeast-1", "subnet-0000000000000b011")}
		}), 400, "ValidationException"},
		"subnet twice": {request(func(m map[string]any) {
			m["SubnetArns"] = []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011"), cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}
		}), 400, "ValidationException"},
		"same zone": {request(func(m map[string]any) {
			m["SubnetArns"] = []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011"), cwanSubnetArnOf("us-east-1", "subnet-0000000000000a012")}
		}), 400, "ValidationException"},
		"no subnets":    {request(func(m map[string]any) { m["SubnetArns"] = []any{} }), 400, "ValidationException"},
		"ipv6":          {request(func(m map[string]any) { m["Options"] = map[string]any{"Ipv6Support": true} }), 400, "ValidationException"},
		"routing label": {request(func(m map[string]any) { m["RoutingPolicyLabel"] = "blue" }), 400, "ValidationException"},
		"aws tag":       {request(func(m map[string]any) { m["Tags"] = []any{map[string]any{"Key": "aws:x", "Value": "v"}} }), 400, "ValidationException"},
		"control tag":   {request(func(m map[string]any) { m["Tags"] = []any{map[string]any{"Key": "k", "Value": "v\x00"}} }), 400, "ValidationException"},
		"long tag key": {request(func(m map[string]any) {
			m["Tags"] = []any{map[string]any{"Key": strings.Repeat("k", 129), "Value": "v"}}
		}), 400, "ValidationException"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l.t = t
			r := l.refused("POST", "/vpc-attachments", tc.input, tc.status, tc.code)
			if tc.code == "ResourceNotFoundException" && (r.body["ResourceId"] == nil || r.body["ResourceType"] != "core-network") {
				t.Fatalf("ResourceNotFoundException needs ResourceId and ResourceType: %s", r.raw)
			}
		})
	}
	l.t = t
	// The documented quota of five core network attachments per VPC.
	for i := 0; i < cwanMaxAttachmentsPerVPC; i++ {
		l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, nil)
	}
	// CreateVpcAttachment does not model ServiceQuotaExceededException.
	l.refused("POST", "/vpc-attachments", request(func(map[string]any) {}), 400, "ValidationException")
	// One core network per global network (documented quota).
	r := l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": l.global}, 402, "ServiceQuotaExceededException")
	if r.body["LimitCode"] == nil || r.body["ServiceCode"] != "networkmanager" {
		t.Fatalf("quota members: %s", r.raw)
	}
	// CreateCoreNetwork does not model ResourceNotFoundException.
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": "global-network-00000000000000000"}, 400, "ValidationException")
}

func (l *cwanLab) routes(core, segment, edge string, filters map[string]any) []string {
	l.t.Helper()
	input := map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": segment, "EdgeLocation": edge}}}
	for k, v := range filters {
		input[k] = v
	}
	body := l.ok("POST", "/global-networks/"+l.global+"/network-routes", input)
	if body["RouteTableType"] != "CORE_NETWORK_SEGMENT" {
		l.t.Fatalf("route table %v", body)
	}
	var out []string
	for _, item := range body["NetworkRoutes"].([]any) {
		r := item.(map[string]any)
		var dests []string
		list, _ := r["Destinations"].([]any)
		for _, d := range list {
			dest := d.(map[string]any)
			dests = append(dests, str(dest["ResourceId"])+"@"+str(dest["EdgeLocation"]))
		}
		out = append(out, fmt.Sprintf("%s %s %s %s", r["DestinationCidrBlock"], r["Type"], r["State"], strings.Join(dests, ",")))
	}
	return out
}

// Routes are computed from the LIVE policy, the AVAILABLE attachments and
// the CIDR of each attached VPC.
func TestCloudWANNetworkRoutesFollowSegmentsSharesAndStaticRoutes(t *testing.T) {
	l := newCWANLab(t)
	document := cwanDocument(func(p map[string]any) {
		p["segment-actions"] = append(p["segment-actions"].([]any), map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"172.16.0.0/12"}, "destinations": []any{"attachment-00000000000000000"}})
	})
	core := l.core(document)
	prod := l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"env": "prod"})
	dev := l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})
	l.attach(core, "us-east-1", cwanVPCc, []string{"subnet-0000000000000c011"}, map[string]string{"segment": "shared"})
	// dev is pending acceptance, so it is not routed yet.
	if got := l.routes(core, "dev", "ap-northeast-1", nil); strings.Join(got, "|") != "10.3.0.0/16 PROPAGATED ACTIVE "+cwanVPCc+"@us-east-1" {
		t.Fatalf("dev before acceptance %v", got)
	}
	l.ok("POST", "/attachments/"+str(dev["AttachmentId"])+"/accept", nil)
	want := []string{"10.1.0.0/16 PROPAGATED ACTIVE " + cwanVPCa + "@us-east-1", "10.3.0.0/16 PROPAGATED ACTIVE " + cwanVPCc + "@us-east-1", "192.0.2.0/24 STATIC BLACKHOLE "}
	if got := l.routes(core, "prod", "ap-northeast-1", nil); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("prod routes\n%v\nwant\n%v", got, want)
	}
	// The shared segment isolates its own attachments and receives both shares.
	if got := l.routes(core, "shared", "us-east-1", nil); strings.Join(got, "|") != "10.1.0.0/16 PROPAGATED ACTIVE "+cwanVPCa+"@us-east-1|10.2.0.0/16 PROPAGATED ACTIVE "+cwanVPCb+"@ap-northeast-1" {
		t.Fatalf("shared routes %v", got)
	}
	// Filters.
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"Types": []any{"STATIC"}}); len(got) != 1 {
		t.Fatalf("type filter %v", got)
	}
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"States": []any{"ACTIVE"}, "SubnetOfMatches": []any{"10.0.0.0/8"}}); len(got) != 2 {
		t.Fatalf("subnet-of filter %v", got)
	}
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"SupernetOfMatches": []any{"10.1.2.0/24"}}); len(got) != 1 || !strings.HasPrefix(got[0], "10.1.0.0/16") {
		t.Fatalf("supernet-of filter %v", got)
	}
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"ExactCidrMatches": []any{"10.3.0.0/16"}}); len(got) != 1 {
		t.Fatalf("exact filter %v", got)
	}
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"LongestPrefixMatches": []any{"192.0.2.7/32"}}); len(got) != 1 || !strings.HasPrefix(got[0], "192.0.2.0/24") {
		t.Fatalf("longest prefix filter %v", got)
	}
	// A static route to an attachment of the segment.
	next := cwanDocument(func(p map[string]any) {
		p["segment-actions"] = append(p["segment-actions"].([]any), map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"172.16.0.0/12"}, "destinations": []any{str(prod["AttachmentId"])}})
	})
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": next})
	l.ok("POST", "/core-networks/"+core+"/core-network-change-sets/2/execute", nil)
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"Types": []any{"STATIC"}}); strings.Join(got, "|") != "172.16.0.0/12 STATIC ACTIVE "+cwanVPCa+"@us-east-1|192.0.2.0/24 STATIC BLACKHOLE " {
		t.Fatalf("static routes %v", got)
	}
	// A deny-filter stops a share.
	filtered := cwanDocument(func(p map[string]any) { p["segments"].([]any)[0].(map[string]any)["deny-filter"] = []any{"shared"} })
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": filtered})
	l.ok("POST", "/core-networks/"+core+"/core-network-change-sets/3/execute", nil)
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"Types": []any{"PROPAGATED"}}); strings.Join(got, "|") != "10.1.0.0/16 PROPAGATED ACTIVE "+cwanVPCa+"@us-east-1" {
		t.Fatalf("deny-filter %v", got)
	}
	// Refusals.
	route := func(core, segment, edge string) map[string]any {
		return map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": segment, "EdgeLocation": edge}}}
	}
	l.refused("POST", "/global-networks/"+l.global+"/network-routes", route(core, "ghost", "us-east-1"), 404, "ResourceNotFoundException")
	l.refused("POST", "/global-networks/"+l.global+"/network-routes", route(core, "shared", "ap-northeast-1"), 404, "ResourceNotFoundException")
	l.refused("POST", "/global-networks/global-network-00000000000000000/network-routes", route(core, "prod", "us-east-1"), 404, "ResourceNotFoundException")
	l.refused("POST", "/global-networks/"+l.global+"/network-routes", map[string]any{"RouteTableIdentifier": map[string]any{"TransitGatewayRouteTableArn": "arn:aws:ec2:us-east-1:000000000000:transit-gateway-route-table/tgw-rtb-1"}}, 400, "ValidationException")
	l.refused("POST", "/global-networks/"+l.global+"/network-routes", map[string]any{"RouteTableIdentifier": route(core, "prod", "us-east-1")["RouteTableIdentifier"], "PrefixListIds": []any{"pl-1"}}, 400, "ValidationException")
	l.refused("POST", "/global-networks/"+l.global+"/network-routes", map[string]any{"RouteTableIdentifier": route(core, "prod", "us-east-1")["RouteTableIdentifier"], "ExactCidrMatches": []any{"not-a-cidr"}}, 400, "ValidationException")
	// A VPC deleted from EC2 is no longer routed.
	inject(t, l.db, `DELETE FROM aws_ec2_network_resources WHERE id='`+cwanVPCc+`'`)
	if got := l.routes(core, "dev", "ap-northeast-1", nil); strings.Join(got, "|") != "10.2.0.0/16 PROPAGATED ACTIVE "+cwanVPCb+"@ap-northeast-1" {
		t.Fatalf("dev routes after the shared VPC is gone %v", got)
	}
}

// Executing a policy that removes an edge location or a segment that still
// has attachments is refused and changes nothing.
func TestCloudWANExecuteRefusesRemovingUsedEdgesAndSegments(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})
	noTokyo := cwanDocument(func(p map[string]any) {
		p["core-network-configuration"].(map[string]any)["edge-locations"] = []any{map[string]any{"location": "us-east-1"}}
	})
	noDev := cwanDocument(func(p map[string]any) { p["segments"] = []any{p["segments"].([]any)[0], p["segments"].([]any)[2]} })
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": noTokyo})
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": noDev})
	l.refused("POST", "/core-networks/"+core+"/core-network-change-sets/2/execute", nil, 409, "ConflictException")
	l.refused("POST", "/core-networks/"+core+"/core-network-change-sets/3/execute", nil, 409, "ConflictException")
	l.refused("POST", "/core-networks/"+core+"/core-network-change-sets/9/execute", nil, 404, "ResourceNotFoundException")
	l.refused("GET", "/core-networks/"+core+"/core-network-change-sets/9", nil, 404, "ResourceNotFoundException")
	l.refused("POST", "/core-networks/"+core+"/core-network-policy-versions/9/restore", nil, 404, "ResourceNotFoundException")
	l.refused("DELETE", "/core-networks/"+core+"/core-network-policy-versions/9", nil, 404, "ResourceNotFoundException")
	l.refused("GET", "/core-networks/"+core+"/core-network-policy?policyVersionId=1&alias=LIVE", nil, 400, "ValidationException")
	changes := l.ok("GET", "/core-networks/"+core+"/core-network-change-sets/2?maxResults=1", nil)
	if len(changes["CoreNetworkChanges"].([]any)) != 1 || changes["NextToken"] == nil {
		t.Fatalf("paged change set %v", changes)
	}
	rest := l.ok("GET", "/core-networks/"+core+"/core-network-change-sets/2?maxResults=5&nextToken="+url.QueryEscape(str(changes["NextToken"])), nil)
	if got := rest["CoreNetworkChanges"].([]any); len(got) != 2 || rest["NextToken"] != nil {
		t.Fatalf("rest of the change set %v", rest)
	}
	l.refused("GET", "/core-networks/"+core+"/core-network-change-sets/3?nextToken="+url.QueryEscape(str(changes["NextToken"])), nil, 400, "ValidationException")
	// The token digest is not secret: a crafted token past the end of the
	// change set, or at an offset no int can hold, is refused.
	for _, offset := range []int64{4, 1 << 40, 1<<63 - 1} {
		forged := pageToken("GetCoreNetworkChangeSet", "aws-global", core+"#2", offset)
		l.refused("GET", "/core-networks/"+core+"/core-network-change-sets/2?nextToken="+url.QueryEscape(forged), nil, 400, "ValidationException")
	}
	if at := pageToken("GetCoreNetworkChangeSet", "aws-global", core+"#2", 3); len(l.ok("GET", "/core-networks/"+core+"/core-network-change-sets/2?nextToken="+url.QueryEscape(at), nil)["CoreNetworkChanges"].([]any)) != 0 {
		t.Fatal("a token at the end of the change set reads an empty page")
	}
}

// Each operation checks exactly its documented action on the documented
// resource before reading anything, and a tagged create also needs
// networkmanager:TagResource on the new resource.
func TestCloudWANAuthorizesTheReferencedResourcesFirst(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	attachment := str(l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"env": "prod"})["AttachmentId"])
	coreARN := "arn:aws:networkmanager::000000000000:core-network/" + core
	attachmentARN := "arn:aws:networkmanager::000000000000:attachment/" + attachment
	globalARN := "arn:aws:networkmanager::000000000000:global-network/" + l.global
	missingCore := "core-network-00000000000000000"
	missingAttachment := "attachment-00000000000000000"
	cases := []struct {
		action, method, path string
		input                map[string]any
		resource             string
	}{
		{"CreateCoreNetwork", "POST", "/core-networks", map[string]any{"GlobalNetworkId": l.global}, globalARN},
		{"GetCoreNetwork", "GET", "/core-networks/" + core, nil, coreARN},
		{"GetCoreNetwork", "GET", "/core-networks/" + missingCore, nil, "arn:aws:networkmanager::000000000000:core-network/" + missingCore},
		{"ListCoreNetworks", "GET", "/core-networks", nil, "*"},
		{"UpdateCoreNetwork", "PATCH", "/core-networks/" + core, map[string]any{"Description": "x"}, coreARN},
		{"DeleteCoreNetwork", "DELETE", "/core-networks/" + core, nil, coreARN},
		{"PutCoreNetworkPolicy", "POST", "/core-networks/" + core + "/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)}, coreARN},
		{"GetCoreNetworkPolicy", "GET", "/core-networks/" + core + "/core-network-policy", nil, coreARN},
		{"ListCoreNetworkPolicyVersions", "GET", "/core-networks/" + core + "/core-network-policy-versions", nil, coreARN},
		{"DeleteCoreNetworkPolicyVersion", "DELETE", "/core-networks/" + core + "/core-network-policy-versions/1", nil, coreARN},
		{"RestoreCoreNetworkPolicyVersion", "POST", "/core-networks/" + core + "/core-network-policy-versions/1/restore", nil, coreARN},
		{"GetCoreNetworkChangeSet", "GET", "/core-networks/" + core + "/core-network-change-sets/1", nil, coreARN},
		{"ExecuteCoreNetworkChangeSet", "POST", "/core-networks/" + core + "/core-network-change-sets/1/execute", nil, coreARN},
		{"CreateVpcAttachment", "POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}}, coreARN},
		{"GetVpcAttachment", "GET", "/vpc-attachments/" + attachment, nil, attachmentARN},
		{"GetVpcAttachment", "GET", "/vpc-attachments/" + missingAttachment, nil, "arn:aws:networkmanager::000000000000:attachment/" + missingAttachment},
		{"AcceptAttachment", "POST", "/attachments/" + attachment + "/accept", nil, attachmentARN},
		{"RejectAttachment", "POST", "/attachments/" + attachment + "/reject", nil, attachmentARN},
		{"DeleteAttachment", "DELETE", "/attachments/" + attachment, nil, attachmentARN},
		{"ListAttachments", "GET", "/attachments", nil, "arn:aws:networkmanager::000000000000:attachment/*"},
		{"GetNetworkRoutes", "POST", "/global-networks/" + l.global + "/network-routes", map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": "prod", "EdgeLocation": "us-east-1"}}}, globalARN},
		{"TagResource", "POST", "/tags/" + url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, coreARN},
		{"UntagResource", "DELETE", "/tags/" + url.PathEscape(attachmentARN) + "?tagKeys=env", nil, attachmentARN},
		{"ListTagsForResource", "GET", "/tags/" + url.PathEscape(attachmentARN), nil, attachmentARN},
	}
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		for _, tc := range cases {
			t.Run(decision+"/"+tc.action+tc.path, func(t *testing.T) {
				l.t = t
				l.policy.calls = nil
				engine, err := New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: func(_ context.Context, _, action, resource string) (string, error) {
						if action == "networkmanager:"+tc.action && resource == tc.resource {
							return decision, nil
						}
						return "allowed", nil
					}, Now: func() time.Time { return l.now }}, []*Service{networkManager})
				if err != nil {
					t.Fatal(err)
				}
				l.engine = engine
				before := l.state()
				r := l.call(tc.method, tc.path, tc.input)
				if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
					t.Fatalf("%d %s", r.status, r.raw)
				}
				if l.state() != before {
					t.Fatal("a denied request changed state")
				}
			})
		}
	}
	l.t = t
	// With everything allowed, each case authorizes exactly its action on its resource.
	l.engine, _ = New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: l.policy.authorize, Now: func() time.Time { return l.now }}, []*Service{networkManager})
	for _, tc := range cases[:4] {
		l.policy.calls = nil
		l.call(tc.method, tc.path, tc.input)
		if got := strings.Join(l.policy.calls, "\n"); got != "simulator-admin networkmanager:"+tc.action+" "+tc.resource {
			t.Fatalf("%s authorized %s", tc.action, got)
		}
	}
}

// A create with tags also needs networkmanager:TagResource on the new
// resource; a create without tags does not ask for it.
func TestCloudWANTaggedCreatesNeedTagResource(t *testing.T) {
	for _, decision := range []string{"allowed", "explicit-deny", "implicitDeny"} {
		t.Run(decision, func(t *testing.T) {
			l := newCWANLab(t)
			core := l.core(cwanDocument(nil))
			var calls []string
			engine, err := New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: func(_ context.Context, _, action, resource string) (string, error) {
					calls = append(calls, action+" "+resource)
					if action == "networkmanager:TagResource" {
						return decision, nil
					}
					return "allowed", nil
				}, Now: func() time.Time { return l.now }}, []*Service{networkManager})
			if err != nil {
				t.Fatal(err)
			}
			l.engine = engine
			tags := []any{map[string]any{"Key": "team", "Value": "a"}}
			second := l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"]
			attachment := map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}}
			for _, create := range []struct {
				path   string
				input  map[string]any
				prefix string
			}{
				{"/core-networks", map[string]any{"GlobalNetworkId": second}, "core-network/core-network-"},
				{"/vpc-attachments", attachment, "attachment/attachment-"},
			} {
				calls = nil
				before := l.state()
				tagged := map[string]any{"Tags": tags}
				for k, v := range create.input {
					tagged[k] = v
				}
				r := l.call("POST", create.path, tagged)
				last := calls[len(calls)-1]
				if !strings.HasPrefix(last, "networkmanager:TagResource arn:aws:networkmanager::000000000000:"+create.prefix) {
					t.Fatalf("the last check was %q", last)
				}
				if decision != "allowed" {
					if r.status != 403 || r.code() != "AccessDeniedException" || l.state() != before {
						t.Fatalf("%d %s", r.status, r.raw)
					}
					calls = nil
					r = l.call("POST", create.path, create.input)
					for _, call := range calls {
						if strings.HasPrefix(call, "networkmanager:TagResource") {
							t.Fatalf("an untagged create checked %s", call)
						}
					}
				}
				if r.status != 200 {
					t.Fatalf("%d %s", r.status, r.raw)
				}
			}
		})
	}
}

func TestCloudWANTagsStateRestartAndClientTokens(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	coreARN := "arn:aws:networkmanager::000000000000:core-network/" + core
	attachment := str(l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"env": "prod"})["AttachmentId"])
	attachmentARN := "arn:aws:networkmanager::000000000000:attachment/" + attachment
	l.ok("POST", "/tags/"+url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "net"}}})
	l.ok("DELETE", "/tags/"+url.PathEscape(attachmentARN)+"?tagKeys=env", nil)
	if tags := l.ok("GET", "/tags/"+url.PathEscape(coreARN), nil)["TagList"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "team" {
		t.Fatalf("core tags %v", tags)
	}
	if tags := l.ok("GET", "/tags/"+url.PathEscape(attachmentARN), nil)["TagList"].([]any); len(tags) != 0 {
		t.Fatalf("attachment tags %v", tags)
	}
	l.refused("POST", "/tags/"+url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "aws:x", "Value": "v"}}}, 400, "ValidationException")
	l.refused("GET", "/tags/"+url.PathEscape("arn:aws:networkmanager::000000000000:core-network/core-network-00000000000000000"), nil, 404, "ResourceNotFoundException")
	// A global network keeps the generic catalog tags.
	globalARN := "arn:aws:networkmanager::000000000000:global-network/" + l.global
	l.ok("POST", "/tags/"+url.PathEscape(globalARN), map[string]any{"Tags": []any{map[string]any{"Key": "scope", "Value": "all"}}})
	if tags := l.ok("GET", "/tags/"+url.PathEscape(globalARN), nil)["TagList"].([]any); len(tags) != 1 {
		t.Fatalf("global network tags %v", tags)
	}
	// A client token replays the first result and refuses a different request.
	first := l.ok("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCc), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000c011")}, "ClientToken": "t1"})
	again := l.ok("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCc), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000c011")}, "ClientToken": "t1"})
	if fmt.Sprint(first) != fmt.Sprint(again) {
		t.Fatalf("replay %v %v", first, again)
	}
	l.refused("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}, "ClientToken": "t1"}, 409, "ConflictException")
	put := l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil), "ClientToken": "p1"})
	if replay := l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil), "ClientToken": "p1"}); fmt.Sprint(put) != fmt.Sprint(replay) {
		t.Fatalf("policy replay %v %v", put, replay)
	}
	other := l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"]
	created := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "ClientToken": "c1"})
	if replay := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "ClientToken": "c1"}); fmt.Sprint(created) != fmt.Sprint(replay) {
		t.Fatalf("core replay %v %v", created, replay)
	}
	l.ok("DELETE", "/core-networks/"+str(created["CoreNetwork"].(map[string]any)["CoreNetworkId"]), nil)
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "ClientToken": "c1"}, 409, "ConflictException")
	// State survives a restart.
	routesBefore := l.routes(core, "prod", "us-east-1", nil)
	before := l.state()
	engine, err := New(l.db, l.engine.cfg, []*Service{networkManager})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	if l.state() != before {
		t.Fatal("start-up changed state")
	}
	if got := l.routes(core, "prod", "us-east-1", nil); len(got) != 2 || strings.Join(got, "|") != strings.Join(routesBefore, "|") {
		t.Fatalf("routes after restart %v, before %v", got, routesBefore)
	}
	// An operation without a native handler stays 501.
	expect(t, l.call("POST", "/connect-attachments", map[string]any{"CoreNetworkId": core, "EdgeLocation": "us-east-1", "TransportAttachmentId": attachment, "Options": map[string]any{"Protocol": "GRE"}}), 501, "UnknownOperationException")
}

// Concurrent policy writes and executions never fail internally: one
// writer per LatestVersionId wins and one execution of a version succeeds.
func TestCloudWANConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newCWANLab(t)
	l.faults = nil // Requests run at the same time.
	core := l.core(cwanDocument(nil))
	const workers = 12
	replies := make([]reply, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"PolicyDocument": cwanDocument(nil), "LatestVersionId": 1})
			req := httptest.NewRequest("POST", "/core-networks/"+core+"/core-network-policy", bytes.NewReader(body))
			sign(req, "networkmanager", "us-east-1")
			recorder := httptest.NewRecorder()
			l.engine.ServeHTTP(recorder, req)
			replies[i] = reply{status: recorder.Code, raw: recorder.Body.String(), header: recorder.Header()}
		}()
	}
	wg.Wait()
	won := 0
	for _, r := range replies {
		switch {
		case r.status == 200:
			won++
		case r.status == 409 && r.header.Get("X-Amzn-ErrorType") == "ConflictException":
		default:
			t.Fatalf("unexpected reply %d %s", r.status, r.raw)
		}
	}
	if won != 1 {
		t.Fatalf("exactly one write may use LatestVersionId 1, %d did", won)
	}
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/core-networks/"+core+"/core-network-change-sets/2/execute", nil)
			sign(req, "networkmanager", "us-east-1")
			recorder := httptest.NewRecorder()
			l.engine.ServeHTTP(recorder, req)
			replies[i] = reply{status: recorder.Code, raw: recorder.Body.String(), header: recorder.Header()}
		}()
	}
	wg.Wait()
	won = 0
	for _, r := range replies {
		switch {
		case r.status == 200:
			won++
		case r.status == 409:
		default:
			t.Fatalf("unexpected execute reply %d %s", r.status, r.raw)
		}
	}
	if won != 1 {
		t.Fatalf("exactly one execution may succeed, %d did", won)
	}
}

// Each condition type and operator of attachment-policies, with "and" and
// "or" logic; the first matching rule by number decides.
func TestCloudWANAttachmentPolicyConditionsAndOperators(t *testing.T) {
	rule := func(number int, logic string, conditions ...map[string]any) map[string]any {
		r := map[string]any{"rule-number": number, "conditions": conditions, "action": map[string]any{"association-method": "constant", "segment": "prod"}}
		if logic != "" {
			r["condition-logic"] = logic
		}
		return r
	}
	facts := cwanAttachmentFacts{ResourceID: cwanVPCa, Region: "us-east-1", Account: "000000000000", Tags: map[string]string{"env": "production", "team": "net"}}
	cases := []struct {
		name  string
		rule  map[string]any
		match bool
	}{
		{"any", rule(1, "", map[string]any{"type": "any"}), true},
		{"tag-exists", rule(1, "", map[string]any{"type": "tag-exists", "key": "team"}), true},
		{"tag-exists missing", rule(1, "", map[string]any{"type": "tag-exists", "key": "owner"}), false},
		{"tag-value equals", rule(1, "", map[string]any{"type": "tag-value", "key": "env", "operator": "equals", "value": "production"}), true},
		{"tag-value missing key", rule(1, "", map[string]any{"type": "tag-value", "key": "owner", "operator": "not-equals", "value": "x"}), false},
		{"tag-value not-equals", rule(1, "", map[string]any{"type": "tag-value", "key": "env", "operator": "not-equals", "value": "production"}), false},
		{"tag-value contains", rule(1, "", map[string]any{"type": "tag-value", "key": "env", "operator": "contains", "value": "duct"}), true},
		{"tag-value begins-with", rule(1, "", map[string]any{"type": "tag-value", "key": "env", "operator": "begins-with", "value": "dev"}), false},
		{"resource-id", rule(1, "", map[string]any{"type": "resource-id", "operator": "equals", "value": cwanVPCa}), true},
		{"region", rule(1, "", map[string]any{"type": "region", "operator": "begins-with", "value": "us-"}), true},
		{"attachment-type", rule(1, "", map[string]any{"type": "attachment-type", "operator": "equals", "value": "vpc"}), true},
		{"attachment-type other", rule(1, "", map[string]any{"type": "attachment-type", "operator": "equals", "value": "connect"}), false},
		{"account", rule(1, "", map[string]any{"type": "account", "operator": "not-equals", "value": "111111111111"}), true},
		{"and needs all", rule(1, "and", map[string]any{"type": "any"}, map[string]any{"type": "region", "operator": "equals", "value": "ap-northeast-1"}), false},
		{"or needs one", rule(1, "or", map[string]any{"type": "region", "operator": "equals", "value": "ap-northeast-1"}, map[string]any{"type": "tag-exists", "key": "team"}), true},
		{"or needs one of none", rule(1, "or", map[string]any{"type": "region", "operator": "equals", "value": "ap-northeast-1"}, map[string]any{"type": "tag-exists", "key": "x"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			document := cwanDocument(func(p map[string]any) { p["attachment-policies"] = []any{tc.rule} })
			policy, problems := cwanParsePolicy(document)
			if problems != nil {
				t.Fatalf("%v", problems)
			}
			got := policy.mapAttachment(facts)
			if (got.Segment == "prod") != tc.match {
				t.Fatalf("mapping %+v, want match %v", got, tc.match)
			}
		})
	}
	// Rules apply from the lowest number, whatever their order in the document.
	document := cwanDocument(func(p map[string]any) {
		late := rule(300, "", map[string]any{"type": "any"})
		early := rule(5, "", map[string]any{"type": "any"})
		early["action"] = map[string]any{"association-method": "constant", "segment": "dev"}
		p["attachment-policies"] = []any{late, early}
	})
	policy, problems := cwanParsePolicy(document)
	if problems != nil {
		t.Fatal(problems)
	}
	if got := policy.mapAttachment(facts); got.Segment != "dev" || got.Rule != 5 || !got.RequireAccepting {
		t.Fatalf("lowest rule first: %+v", got)
	}
	// A segment that does not run at the attachment's Region maps to nothing.
	if got := policy.mapAttachment(cwanAttachmentFacts{Region: "eu-west-1"}); got.Segment != "" {
		t.Fatalf("segment outside its edges: %+v", got)
	}
}

// A damaged stored LIVE policy is an internal failure, never a guess.
func TestCloudWANDamagedLivePolicyIsAnInternalFailure(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	inject(t, l.db, `UPDATE aws_cwan_policy_versions SET document='{' WHERE core='`+core+`'`)
	r := l.call("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}})
	if r.status != 500 {
		t.Fatalf("%d %s", r.status, r.raw)
	}
	if strings.Contains(r.raw, "damaged") || l.count("SELECT count(*) FROM aws_cwan_attachments") != 0 {
		t.Fatalf("internal detail leaked or state changed: %s", r.raw)
	}
	inject(t, l.db, `DELETE FROM aws_cwan_policy_versions WHERE core='`+core+`'`)
	if r := l.call("POST", "/global-networks/"+l.global+"/network-routes", map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": "prod", "EdgeLocation": "us-east-1"}}}); r.status != 500 {
		t.Fatalf("%d %s", r.status, r.raw)
	}
}

// Wrong JSON types and the rules of attachment policies and segment
// actions, each refused with the path of the offending member.
func TestCloudWANPolicyDocumentShapeRefusals(t *testing.T) {
	l := newCWANLab(t)
	id := l.core(cwanDocument(nil))
	config := func(p map[string]any) map[string]any { return p["core-network-configuration"].(map[string]any) }
	segment := func(p map[string]any, i int) map[string]any { return p["segments"].([]any)[i].(map[string]any) }
	rule := func(p map[string]any, i int) map[string]any {
		return p["attachment-policies"].([]any)[i].(map[string]any)
	}
	condition := func(p map[string]any, c map[string]any) { rule(p, 0)["conditions"] = []any{c} }
	action := func(p map[string]any, i int) map[string]any { return p["segment-actions"].([]any)[i].(map[string]any) }
	cases := map[string]struct {
		mutate func(map[string]any)
		path   string
	}{
		"document is an array":     {nil, "$"},
		"configuration not object": {func(p map[string]any) { p["core-network-configuration"] = "x" }, "$.core-network-configuration"},
		"version not a string":     {func(p map[string]any) { p["version"] = 2021 }, "$.version"},
		"boolean not a boolean":    {func(p map[string]any) { config(p)["vpn-ecmp-support"] = "yes" }, "$.core-network-configuration.vpn-ecmp-support"},
		"asn-ranges not an array":  {func(p map[string]any) { config(p)["asn-ranges"] = "64512-64520" }, "$.core-network-configuration.asn-ranges"},
		"asn-range not a string":   {func(p map[string]any) { config(p)["asn-ranges"] = []any{64512} }, "$.core-network-configuration.asn-ranges[0]"},
		"asn-ranges missing":       {func(p map[string]any) { delete(config(p), "asn-ranges") }, "$.core-network-configuration.asn-ranges"},
		"edge-locations missing":   {func(p map[string]any) { delete(config(p), "edge-locations") }, "$.core-network-configuration.edge-locations"},
		"edge-locations empty":     {func(p map[string]any) { config(p)["edge-locations"] = []any{} }, "$.core-network-configuration.edge-locations"},
		"edge-locations not array": {func(p map[string]any) { config(p)["edge-locations"] = map[string]any{} }, "$.core-network-configuration.edge-locations"},
		"edge not an object":       {func(p map[string]any) { config(p)["edge-locations"] = []any{"us-east-1"} }, "$.core-network-configuration.edge-locations[0]"},
		"asn not an integer": {func(p map[string]any) {
			config(p)["edge-locations"] = []any{map[string]any{"location": "us-east-1", "asn": "64512"}}
		}, "$.core-network-configuration.edge-locations[0].asn"},
		"duplicate asn": {func(p map[string]any) {
			config(p)["edge-locations"] = []any{map[string]any{"location": "us-east-1", "asn": 64513}, map[string]any{"location": "ap-northeast-1", "asn": 64513}}
		}, "$.core-network-configuration.edge-locations[1].asn"},
		"segments not an array":     {func(p map[string]any) { p["segments"] = "prod" }, "$.segments"},
		"segment not an object":     {func(p map[string]any) { p["segments"] = []any{"prod"} }, "$.segments[0]"},
		"segment edges not strings": {func(p map[string]any) { segment(p, 0)["edge-locations"] = []any{1} }, "$.segments[0].edge-locations[0]"},
		"policies not an array":     {func(p map[string]any) { p["attachment-policies"] = map[string]any{} }, "$.attachment-policies"},
		"rule not an object":        {func(p map[string]any) { p["attachment-policies"] = []any{"r"} }, "$.attachment-policies[0]"},
		"rule number missing":       {func(p map[string]any) { delete(rule(p, 0), "rule-number") }, "$.attachment-policies[0].rule-number"},
		"condition-logic value":     {func(p map[string]any) { rule(p, 0)["condition-logic"] = "xor" }, "$.attachment-policies[0].condition-logic"},
		"conditions missing":        {func(p map[string]any) { delete(rule(p, 0), "conditions") }, "$.attachment-policies[0].conditions"},
		"conditions empty":          {func(p map[string]any) { rule(p, 0)["conditions"] = []any{} }, "$.attachment-policies[0].conditions"},
		"condition not an object":   {func(p map[string]any) { rule(p, 0)["conditions"] = []any{"any"} }, "$.attachment-policies[0].conditions[0]"},
		"any with operator":         {func(p map[string]any) { condition(p, map[string]any{"type": "any", "operator": "equals"}) }, "$.attachment-policies[0].conditions[0]"},
		"tag-exists with value":     {func(p map[string]any) { condition(p, map[string]any{"type": "tag-exists", "key": "k", "value": "v"}) }, "$.attachment-policies[0].conditions[0]"},
		"tag-exists without key":    {func(p map[string]any) { condition(p, map[string]any{"type": "tag-exists"}) }, "$.attachment-policies[0].conditions[0]"},
		"value missing":             {func(p map[string]any) { condition(p, map[string]any{"type": "region", "operator": "equals"}) }, "$.attachment-policies[0].conditions[0].value"},
		"tag-value without key": {func(p map[string]any) {
			condition(p, map[string]any{"type": "tag-value", "operator": "equals", "value": "v"})
		}, "$.attachment-policies[0].conditions[0].key"},
		"region with key": {func(p map[string]any) {
			condition(p, map[string]any{"type": "region", "key": "k", "operator": "equals", "value": "us-east-1"})
		}, "$.attachment-policies[0].conditions[0].key"},
		"condition type":            {func(p map[string]any) { condition(p, map[string]any{"type": "vpc-id"}) }, "$.attachment-policies[0].conditions[0].type"},
		"condition type missing":    {func(p map[string]any) { condition(p, map[string]any{"operator": "equals"}) }, "$.attachment-policies[0].conditions[0].type"},
		"rule action not an object": {func(p map[string]any) { rule(p, 0)["action"] = "prod" }, "$.attachment-policies[0].action"},
		"association-method":        {func(p map[string]any) { rule(p, 0)["action"] = map[string]any{"association-method": "auto"} }, "$.attachment-policies[0].action.association-method"},
		"association-method absent": {func(p map[string]any) { rule(p, 0)["action"] = map[string]any{"segment": "prod"} }, "$.attachment-policies[0].action.association-method"},
		"constant with tag key": {func(p map[string]any) {
			rule(p, 0)["action"] = map[string]any{"association-method": "constant", "segment": "prod", "tag-value-of-key": "env"}
		}, "$.attachment-policies[0].action.tag-value-of-key"},
		"constant without segment": {func(p map[string]any) { rule(p, 0)["action"] = map[string]any{"association-method": "constant"} }, "$.attachment-policies[0].action.segment"},
		"tag with segment": {func(p map[string]any) {
			rule(p, 1)["action"] = map[string]any{"association-method": "tag", "tag-value-of-key": "segment", "segment": "prod"}
		}, "$.attachment-policies[1].action.segment"},
		"tag without key":            {func(p map[string]any) { rule(p, 1)["action"] = map[string]any{"association-method": "tag"} }, "$.attachment-policies[1].action.tag-value-of-key"},
		"require-acceptance type":    {func(p map[string]any) { rule(p, 0)["action"].(map[string]any)["require-acceptance"] = "yes" }, "$.attachment-policies[0].action.require-acceptance"},
		"actions not an array":       {func(p map[string]any) { p["segment-actions"] = map[string]any{} }, "$.segment-actions"},
		"action not an object":       {func(p map[string]any) { p["segment-actions"] = []any{"share"} }, "$.segment-actions[0].action"},
		"action segment unknown":     {func(p map[string]any) { action(p, 0)["segment"] = "ghost" }, "$.segment-actions[0].segment"},
		"action segment missing":     {func(p map[string]any) { delete(action(p, 0), "segment") }, "$.segment-actions[0].segment"},
		"share-with text":            {func(p map[string]any) { action(p, 0)["share-with"] = "prod" }, "$.segment-actions[0].share-with"},
		"share-with missing":         {func(p map[string]any) { delete(action(p, 0), "share-with") }, "$.segment-actions[0].share-with"},
		"share-with number":          {func(p map[string]any) { action(p, 0)["share-with"] = 1 }, "$.segment-actions[0].share-with"},
		"share-with unknown":         {func(p map[string]any) { action(p, 0)["share-with"] = []any{"ghost"} }, "$.segment-actions[0].share-with"},
		"share-with except unknown":  {func(p map[string]any) { action(p, 0)["share-with"] = map[string]any{"except": []any{"ghost"}} }, "$.segment-actions[0].share-with"},
		"share-with except extra":    {func(p map[string]any) { action(p, 0)["share-with"] = map[string]any{"except": []any{"dev"}, "only": 1} }, "$.segment-actions[0].share-with.only"},
		"share unknown member":       {func(p map[string]any) { action(p, 0)["via"] = "prod" }, "$.segment-actions[0].via"},
		"route cidrs missing":        {func(p map[string]any) { delete(action(p, 1), "destination-cidr-blocks") }, "$.segment-actions[1].destination-cidr-blocks"},
		"route cidr not a string":    {func(p map[string]any) { action(p, 1)["destination-cidr-blocks"] = []any{1} }, "$.segment-actions[1].destination-cidr-blocks[0]"},
		"route destination text":     {func(p map[string]any) { action(p, 1)["destinations"] = "drop" }, "$.segment-actions[1].destinations"},
		"route destinations empty":   {func(p map[string]any) { action(p, 1)["destinations"] = []any{} }, "$.segment-actions[1].destinations"},
		"route destinations missing": {func(p map[string]any) { delete(action(p, 1), "destinations") }, "$.segment-actions[1].destinations"},
		"route destinations number":  {func(p map[string]any) { action(p, 1)["destinations"] = 7 }, "$.segment-actions[1].destinations"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l.t = t
			document := "[]"
			if tc.mutate != nil {
				document = cwanDocument(tc.mutate)
			}
			r := l.refused("POST", "/core-networks/"+id+"/core-network-policy", map[string]any{"PolicyDocument": document}, 400, "CoreNetworkPolicyException")
			var paths []string
			for _, e := range r.body["Errors"].([]any) {
				paths = append(paths, str(e.(map[string]any)["Path"]))
			}
			if !slices.Contains(paths, tc.path) {
				t.Fatalf("no error at %s: %v", tc.path, paths)
			}
		})
	}
}

// changeActions lists Type/Action/Identifier of a change set.
func (l *cwanLab) changeActions(core string, version int) []string {
	l.t.Helper()
	var out []string
	for _, item := range l.ok("GET", fmt.Sprintf("/core-networks/%s/core-network-change-sets/%d", core, version), nil)["CoreNetworkChanges"].([]any) {
		c := item.(map[string]any)
		out = append(out, fmt.Sprintf("%s %s %s", c["Type"], c["Action"], c["Identifier"]))
	}
	return out
}

// Change sets list ADD, REMOVE and MODIFY entries for segments, edges and
// static routes against the LIVE version, and ADD everything without one.
func TestCloudWANChangeSetsDescribeEveryKindOfChange(t *testing.T) {
	l := newCWANLab(t)
	created := l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": l.global, "PolicyDocument": cwanDocument(nil)})
	core := str(created["CoreNetwork"].(map[string]any)["CoreNetworkId"])
	if got := strings.Join(l.changeActions(core, 1), "|"); got != "CORE_NETWORK_SEGMENT ADD dev|CORE_NETWORK_SEGMENT ADD prod|CORE_NETWORK_SEGMENT ADD shared|"+
		"CORE_NETWORK_EDGE ADD ap-northeast-1|CORE_NETWORK_EDGE ADD us-east-1|ATTACHMENT_ROUTE_STATIC ADD 192.0.2.0/24" {
		t.Fatalf("first change set %s", got)
	}
	l.ok("POST", "/core-networks/"+core+"/core-network-change-sets/1/execute", nil)
	prod := str(l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"env": "prod"})["AttachmentId"])
	next := cwanDocument(func(p map[string]any) {
		config := p["core-network-configuration"].(map[string]any)
		config["edge-locations"] = []any{map[string]any{"location": "us-east-1"}, map[string]any{"location": "ap-northeast-1", "asn": 64516}, map[string]any{"location": "eu-west-1"}}
		p["segments"] = []any{
			map[string]any{"name": "prod", "require-attachment-acceptance": false, "edge-locations": []any{"us-east-1"}},
			map[string]any{"name": "shared", "require-attachment-acceptance": false, "isolate-attachments": true, "edge-locations": []any{"us-east-1"}},
			map[string]any{"name": "test"},
		}
		p["segment-actions"] = []any{
			map[string]any{"action": "share", "mode": "attachment-route", "segment": "shared", "share-with": "*"},
			map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"192.0.2.0/24"}, "destinations": []any{prod}},
			map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"198.51.100.0/24"}, "destinations": "blackhole"},
		}
	})
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": next})
	want := []string{"CORE_NETWORK_SEGMENT REMOVE dev", "CORE_NETWORK_SEGMENT MODIFY prod", "CORE_NETWORK_SEGMENT MODIFY shared", "CORE_NETWORK_SEGMENT ADD test",
		"CORE_NETWORK_EDGE MODIFY ap-northeast-1", "CORE_NETWORK_EDGE ADD eu-west-1",
		"ATTACHMENT_ROUTE_STATIC MODIFY 192.0.2.0/24", "ATTACHMENT_ROUTE_STATIC ADD 198.51.100.0/24"}
	if got := l.changeActions(core, 2); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("change set\n%v\nwant\n%v", got, want)
	}
	changes := l.ok("GET", "/core-networks/"+core+"/core-network-change-sets/2", nil)["CoreNetworkChanges"].([]any)
	route := changes[6].(map[string]any)
	if route["PreviousValues"].(map[string]any)["DestinationIdentifier"] != "blackhole" || route["NewValues"].(map[string]any)["DestinationIdentifier"] != prod {
		t.Fatalf("route change %v", route)
	}
	removed := changes[0].(map[string]any)
	if removed["NewValues"] != nil || removed["PreviousValues"].(map[string]any)["SegmentName"] != "dev" {
		t.Fatalf("segment removal %v", removed)
	}
	l.ok("POST", "/core-networks/"+core+"/core-network-change-sets/2/execute", nil)
	last := cwanDocument(func(p map[string]any) {
		p["core-network-configuration"].(map[string]any)["edge-locations"] = []any{map[string]any{"location": "us-east-1"}}
		p["segments"] = []any{map[string]any{"name": "prod", "require-attachment-acceptance": false}}
		delete(p, "attachment-policies")
		p["segment-actions"] = []any{}
	})
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": last})
	// prod no longer receives the shared segment.
	want = []string{"CORE_NETWORK_SEGMENT MODIFY prod", "CORE_NETWORK_SEGMENT REMOVE shared", "CORE_NETWORK_SEGMENT REMOVE test",
		"CORE_NETWORK_EDGE REMOVE ap-northeast-1", "CORE_NETWORK_EDGE REMOVE eu-west-1",
		"ATTACHMENT_ROUTE_STATIC REMOVE 192.0.2.0/24", "ATTACHMENT_ROUTE_STATIC REMOVE 198.51.100.0/24"}
	if got := l.changeActions(core, 3); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("removal change set\n%v\nwant\n%v", got, want)
	}
}

// ListCoreNetworks and ListCoreNetworkPolicyVersions follow their own
// NextToken; a token of one list is refused by the other.
func TestCloudWANListsPageWithNextToken(t *testing.T) {
	l := newCWANLab(t)
	var cores []string
	cores = append(cores, l.core(cwanDocument(nil)))
	for range 2 {
		global := str(l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
		cores = append(cores, str(l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": global})["CoreNetwork"].(map[string]any)["CoreNetworkId"]))
	}
	for range 2 {
		l.ok("POST", "/core-networks/"+cores[0]+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)})
	}
	page := func(path, member, token string) ([]string, string) {
		query := "?maxResults=1"
		if token != "" {
			query += "&nextToken=" + url.QueryEscape(token)
		}
		body := l.ok("GET", path+query, nil)
		var ids []string
		for _, item := range body[member].([]any) {
			m := item.(map[string]any)
			ids = append(ids, fmt.Sprint(m["CoreNetworkId"], m["PolicyVersionId"]))
		}
		next, _ := body["NextToken"].(string)
		return ids, next
	}
	for _, list := range []struct{ path, member string }{{"/core-networks", "CoreNetworks"}, {"/core-networks/" + cores[0] + "/core-network-policy-versions", "CoreNetworkPolicyVersions"}} {
		var all []string
		token := ""
		for range 10 {
			ids, next := page(list.path, list.member, token)
			all = append(all, ids...)
			if token = next; token == "" {
				break
			}
		}
		if len(all) != 3 || all[0] == all[1] || all[1] == all[2] {
			t.Fatalf("%s pages %v", list.path, all)
		}
	}
	_, coreToken := page("/core-networks", "CoreNetworks", "")
	l.refused("GET", "/core-networks/"+cores[0]+"/core-network-policy-versions?nextToken="+url.QueryEscape(coreToken), nil, 400, "ValidationException")
	_, versionToken := page("/core-networks/"+cores[0]+"/core-network-policy-versions", "CoreNetworkPolicyVersions", "")
	l.refused("GET", "/core-networks?nextToken="+url.QueryEscape(versionToken), nil, 400, "ValidationException")
	// A forged offset beyond any int32 was never issued.
	l.refused("GET", "/core-networks?nextToken="+url.QueryEscape(pageToken("ListCoreNetworks", "aws-global", "", 1<<40)), nil, 400, "ValidationException")
}

// The documented version and attachment quotas, lowered so the test reaches
// them, refuse the next write and change nothing.
func TestCloudWANVersionAndAttachmentQuotas(t *testing.T) {
	versions, attachments := cwanMaxPolicyVersions, cwanMaxAttachments
	t.Cleanup(func() { cwanMaxPolicyVersions, cwanMaxAttachments = versions, attachments })
	cwanMaxPolicyVersions, cwanMaxAttachments = 2, 1
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)})
	r := l.refused("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)}, 400, "ValidationException")
	l.refused("POST", "/core-networks/"+core+"/core-network-policy-versions/1/restore", nil, 400, "ValidationException")
	if !strings.Contains(r.raw, "at most 2 policy versions") {
		t.Fatalf("version quota %s", r.raw)
	}
	// Deleting a version frees a place; the next number is still new.
	l.ok("DELETE", "/core-networks/"+core+"/core-network-policy-versions/2", nil)
	if v := l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)})["CoreNetworkPolicy"].(map[string]any)["PolicyVersionId"]; v != json.Number("3") {
		t.Fatalf("version after deletion %v", v)
	}
	l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, nil)
	r = l.refused("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCc),
		"SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000c011")}}, 400, "ValidationException")
	if !strings.Contains(r.raw, "at most 1 attachments") {
		t.Fatalf("attachment quota %s", r.raw)
	}
}

// Input limits: control characters, tag counts and lengths, route table
// members, edges outside the LIVE policy and decisions on settled attachments.
func TestCloudWANInputLimitsAndSettledAttachments(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(func(p map[string]any) {
		p["core-network-configuration"].(map[string]any)["edge-locations"] = []any{map[string]any{"location": "us-east-1"}}
		p["segments"] = []any{map[string]any{"name": "prod", "require-attachment-acceptance": false}, map[string]any{"name": "dev"}}
		p["segment-actions"] = []any{}
	}))
	coreARN := "arn:aws:networkmanager::000000000000:core-network/" + core
	many := func(n int) []any {
		var tags []any
		for i := range n {
			tags = append(tags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
		}
		return tags
	}
	other := str(l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "Description": "a\x01b"}, 400, "ValidationException")
	l.refused("PATCH", "/core-networks/"+core, map[string]any{"Description": "line\nbreak"}, 400, "ValidationException")
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "Tags": many(maxTagsPerResource + 1)}, 400, "ValidationException")
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "Tags": []any{map[string]any{"Key": "k", "Value": strings.Repeat("v", 257)}}}, 400, "ValidationException")
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "Tags": []any{map[string]any{"Key": "", "Value": "v"}}}, 400, "ValidationException")
	l.ok("POST", "/tags/"+url.PathEscape(coreARN), map[string]any{"Tags": many(maxTagsPerResource)})
	l.refused("POST", "/tags/"+url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "one-more", "Value": "v"}}}, 400, "ValidationException")
	// Overwriting an existing key stays within the limit.
	l.ok("POST", "/tags/"+url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "k0", "Value": "w"}}})
	// The LIVE policy has no edge in ap-northeast-1.
	r := l.refused("POST", "/vpc-attachments", map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("ap-northeast-1", cwanVPCb),
		"SubnetArns": []any{cwanSubnetArnOf("ap-northeast-1", "subnet-0000000000000b011")}}, 400, "ValidationException")
	if !strings.Contains(r.raw, "no edge location in ap-northeast-1") {
		t.Fatalf("edge refusal %s", r.raw)
	}
	for _, missing := range []string{"CoreNetworkId", "SegmentName", "EdgeLocation"} {
		edge := map[string]any{"CoreNetworkId": core, "SegmentName": "prod", "EdgeLocation": "us-east-1"}
		delete(edge, missing)
		l.refused("POST", "/global-networks/"+l.global+"/network-routes", map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": edge}}, 400, "ValidationException")
	}
	// Only a pending attachment can be accepted or rejected.
	available := str(l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"segment": "prod"})["AttachmentId"])
	for _, decision := range []string{"accept", "reject"} {
		r := l.refused("POST", "/attachments/"+available+"/"+decision, nil, 409, "ConflictException")
		if r.body["ResourceId"] != available || r.body["ResourceType"] != "attachment" {
			t.Fatalf("conflict members %s", r.raw)
		}
	}
	missing := "attachment-00000000000000000"
	for _, call := range []struct{ method, path string }{{"POST", "/attachments/" + missing + "/accept"}, {"POST", "/attachments/" + missing + "/reject"}, {"DELETE", "/attachments/" + missing}} {
		l.refused(call.method, call.path, nil, 404, "ResourceNotFoundException")
	}
	if state := l.ok("GET", "/vpc-attachments/"+available, nil)["VpcAttachment"].(map[string]any)["Attachment"].(map[string]any)["State"]; state != "AVAILABLE" {
		t.Fatalf("state %v", state)
	}
}

// A client token whose resource was deleted is refused instead of creating
// a new resource or replaying a deleted one.
func TestCloudWANClientTokensOfDeletedResources(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	put := map[string]any{"PolicyDocument": cwanDocument(nil), "ClientToken": "put-once"}
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", put)
	l.ok("DELETE", "/core-networks/"+core+"/core-network-policy-versions/2", nil)
	l.refused("POST", "/core-networks/"+core+"/core-network-policy", put, 409, "ConflictException")
	attach := map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCa), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000a011")}, "ClientToken": "attach-once"}
	id := str(l.ok("POST", "/vpc-attachments", attach)["VpcAttachment"].(map[string]any)["Attachment"].(map[string]any)["AttachmentId"])
	l.ok("DELETE", "/attachments/"+id, nil)
	l.refused("POST", "/vpc-attachments", attach, 409, "ConflictException")
	// A global network without a core network is deleted as before.
	other := str(l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
	l.ok("DELETE", "/global-networks/"+other, nil)
}

// share-with as a list of segments and as {"except": [...]} decides which
// segments receive the routes, and a static route with the CIDR of a
// propagated route is listed after it.
func TestCloudWANShareWithListsAndExceptions(t *testing.T) {
	l := newCWANLab(t)
	document := cwanDocument(func(p map[string]any) {
		p["segments"] = append(p["segments"].([]any), map[string]any{"name": "test", "require-attachment-acceptance": false})
		p["segment-actions"] = []any{
			map[string]any{"action": "share", "mode": "attachment-route", "segment": "prod", "share-with": []any{"dev"}},
			map[string]any{"action": "share", "mode": "attachment-route", "segment": "shared", "share-with": map[string]any{"except": []any{"dev"}}},
			map[string]any{"action": "create-route", "segment": "prod", "destination-cidr-blocks": []any{"10.1.0.0/16"}, "destinations": "blackhole"},
		}
	})
	core := l.core(document)
	l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"segment": "prod"})
	l.attach(core, "us-east-1", cwanVPCc, []string{"subnet-0000000000000c011"}, map[string]string{"segment": "shared"})
	dev := l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})
	l.ok("POST", "/attachments/"+str(dev["AttachmentId"])+"/accept", nil)
	expectRoutes := func(segment, edge string, want ...string) {
		t.Helper()
		var got []string
		for _, r := range l.routes(core, segment, edge, nil) {
			got = append(got, strings.Fields(r)[0]+" "+strings.Fields(r)[1])
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("%s routes %v, want %v", segment, got, want)
		}
	}
	// prod shares with dev only; shared shares with everyone except dev.
	expectRoutes("dev", "ap-northeast-1", "10.1.0.0/16 PROPAGATED", "10.2.0.0/16 PROPAGATED")
	expectRoutes("prod", "us-east-1", "10.1.0.0/16 PROPAGATED", "10.1.0.0/16 STATIC", "10.2.0.0/16 PROPAGATED", "10.3.0.0/16 PROPAGATED")
	expectRoutes("test", "us-east-1", "10.3.0.0/16 PROPAGATED")
	expectRoutes("shared", "us-east-1", "10.1.0.0/16 PROPAGATED")
}

// cwanFaultCall is one request of the storage fault matrix.
type cwanFaultCall struct {
	name, method, path string
	input              map[string]any
}

// Every write and read of the Cloud WAN tables can fail in storage. A
// failing write is rolled back with everything before it in the same
// request, and a failing read answers an internal error instead of a
// partial or guessed result. Triggers abort writes; a renamed column breaks
// reads; damaged rows break decoding.
func TestCloudWANStorageFailuresAnswerInternalErrorsAndChangeNothing(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	l.ok("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)})
	pending := str(l.attach(core, "ap-northeast-1", cwanVPCb, []string{"subnet-0000000000000b011"}, map[string]string{"segment": "dev"})["AttachmentId"])
	available := str(l.attach(core, "us-east-1", cwanVPCa, []string{"subnet-0000000000000a011"}, map[string]string{"env": "prod"})["AttachmentId"])
	other := str(l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
	coreARN := "arn:aws:networkmanager::000000000000:core-network/" + core
	attachmentARN := "arn:aws:networkmanager::000000000000:attachment/" + available
	routes := map[string]any{"RouteTableIdentifier": map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": "prod", "EdgeLocation": "us-east-1"}}}
	attach := func(token string) map[string]any {
		input := map[string]any{"CoreNetworkId": core, "VpcArn": cwanVPCArnOf("us-east-1", cwanVPCc), "SubnetArns": []any{cwanSubnetArnOf("us-east-1", "subnet-0000000000000c011")}}
		if token != "" {
			input["ClientToken"] = token
		}
		return input
	}
	call := map[string]cwanFaultCall{
		"CreateCoreNetwork":        {"CreateCoreNetwork", "POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "PolicyDocument": cwanDocument(nil)}},
		"CreateCoreNetworkToken":   {"CreateCoreNetwork with a client token", "POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "ClientToken": "fault"}},
		"GetCoreNetwork":           {"GetCoreNetwork", "GET", "/core-networks/" + core, nil},
		"ListCoreNetworks":         {"ListCoreNetworks", "GET", "/core-networks", nil},
		"UpdateCoreNetwork":        {"UpdateCoreNetwork", "PATCH", "/core-networks/" + core, map[string]any{"Description": "x"}},
		"DeleteCoreNetwork":        {"DeleteCoreNetwork", "DELETE", "/core-networks/" + core, nil},
		"DeleteGlobalNetwork":      {"DeleteGlobalNetwork", "DELETE", "/global-networks/" + l.global, nil},
		"PutCoreNetworkPolicy":     {"PutCoreNetworkPolicy", "POST", "/core-networks/" + core + "/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil)}},
		"PutCoreNetworkPolicyTok":  {"PutCoreNetworkPolicy with a client token", "POST", "/core-networks/" + core + "/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil), "ClientToken": "fault"}},
		"GetCoreNetworkPolicy":     {"GetCoreNetworkPolicy", "GET", "/core-networks/" + core + "/core-network-policy", nil},
		"GetLatestPolicy":          {"GetCoreNetworkPolicy LATEST", "GET", "/core-networks/" + core + "/core-network-policy?alias=LATEST", nil},
		"ListPolicyVersions":       {"ListCoreNetworkPolicyVersions", "GET", "/core-networks/" + core + "/core-network-policy-versions", nil},
		"DeletePolicyVersion":      {"DeleteCoreNetworkPolicyVersion", "DELETE", "/core-networks/" + core + "/core-network-policy-versions/2", nil},
		"RestorePolicyVersion":     {"RestoreCoreNetworkPolicyVersion", "POST", "/core-networks/" + core + "/core-network-policy-versions/1/restore", nil},
		"GetChangeSet":             {"GetCoreNetworkChangeSet", "GET", "/core-networks/" + core + "/core-network-change-sets/2", nil},
		"ExecuteChangeSet":         {"ExecuteCoreNetworkChangeSet", "POST", "/core-networks/" + core + "/core-network-change-sets/2/execute", nil},
		"CreateVpcAttachment":      {"CreateVpcAttachment", "POST", "/vpc-attachments", attach("")},
		"CreateVpcAttachmentToken": {"CreateVpcAttachment with a client token", "POST", "/vpc-attachments", attach("fault")},
		"GetVpcAttachment":         {"GetVpcAttachment", "GET", "/vpc-attachments/" + available, nil},
		"AcceptAttachment":         {"AcceptAttachment", "POST", "/attachments/" + pending + "/accept", nil},
		"DeleteAttachment":         {"DeleteAttachment", "DELETE", "/attachments/" + available, nil},
		"ListAttachments":          {"ListAttachments", "GET", "/attachments", nil},
		"GetNetworkRoutes":         {"GetNetworkRoutes", "POST", "/global-networks/" + l.global + "/network-routes", routes},
		"TagCore":                  {"TagResource on a core network", "POST", "/tags/" + url.PathEscape(coreARN), map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}},
		"UntagAttachment":          {"UntagResource on an attachment", "DELETE", "/tags/" + url.PathEscape(attachmentARN) + "?tagKeys=env", nil},
		"ListTagsCore":             {"ListTagsForResource on a core network", "GET", "/tags/" + url.PathEscape(coreARN), nil},
		"ListTagsAttachment":       {"ListTagsForResource on an attachment", "GET", "/tags/" + url.PathEscape(attachmentARN), nil},
	}
	faults := []struct {
		name         string
		break_, mend []string
		calls        []string
	}{
		{"core network insert", []string{`CREATE TRIGGER cwan_fault BEFORE INSERT ON aws_cwan_core_networks BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"CreateCoreNetwork"}},
		{"policy version insert", []string{`CREATE TRIGGER cwan_fault BEFORE INSERT ON aws_cwan_policy_versions BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"CreateCoreNetwork", "PutCoreNetworkPolicy", "RestorePolicyVersion"}},
		{"core network update", []string{`CREATE TRIGGER cwan_fault BEFORE UPDATE ON aws_cwan_core_networks BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"UpdateCoreNetwork", "PutCoreNetworkPolicy", "ExecuteChangeSet", "TagCore"}},
		{"core network delete", []string{`CREATE TRIGGER cwan_fault BEFORE DELETE ON aws_cwan_policy_versions BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"DeletePolicyVersion"}},
		{"policy version update", []string{`CREATE TRIGGER cwan_fault BEFORE UPDATE ON aws_cwan_policy_versions BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"ExecuteChangeSet"}},
		{"attachment insert", []string{`CREATE TRIGGER cwan_fault BEFORE INSERT ON aws_cwan_attachments BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"CreateVpcAttachment"}},
		{"attachment update", []string{`CREATE TRIGGER cwan_fault BEFORE UPDATE ON aws_cwan_attachments BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"AcceptAttachment", "UntagAttachment"}},
		{"attachment delete", []string{`CREATE TRIGGER cwan_fault BEFORE DELETE ON aws_cwan_attachments BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"DeleteAttachment"}},
		{"client token insert", []string{`CREATE TRIGGER cwan_fault BEFORE INSERT ON aws_catalog_idempotency BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`}, []string{"CreateCoreNetworkToken", "PutCoreNetworkPolicyTok", "CreateVpcAttachmentToken"}},
		{"expired client token delete", []string{`INSERT INTO aws_catalog_idempotency VALUES('networkmanager','aws-global','CreateCoreNetwork','old','f','a',0)`,
			`CREATE TRIGGER cwan_fault BEFORE DELETE ON aws_catalog_idempotency BEGIN SELECT RAISE(ABORT,'injected'); END`},
			[]string{`DROP TRIGGER cwan_fault`, `DELETE FROM aws_catalog_idempotency WHERE token='old'`}, []string{"CreateCoreNetworkToken"}},
		{"client token read", []string{`ALTER TABLE aws_catalog_idempotency RENAME COLUMN fingerprint TO broken`},
			[]string{`ALTER TABLE aws_catalog_idempotency RENAME COLUMN broken TO fingerprint`}, []string{"CreateCoreNetworkToken", "PutCoreNetworkPolicyTok", "CreateVpcAttachmentToken"}},
		{"core network read", []string{`ALTER TABLE aws_cwan_core_networks RENAME COLUMN tags TO broken`},
			[]string{`ALTER TABLE aws_cwan_core_networks RENAME COLUMN broken TO tags`},
			[]string{"GetCoreNetwork", "ListCoreNetworks", "UpdateCoreNetwork", "DeleteCoreNetwork", "PutCoreNetworkPolicy", "GetCoreNetworkPolicy", "ListPolicyVersions",
				"DeletePolicyVersion", "RestorePolicyVersion", "GetChangeSet", "ExecuteChangeSet", "CreateVpcAttachment", "GetNetworkRoutes", "TagCore", "ListTagsCore"}},
		{"core network count", []string{`ALTER TABLE aws_cwan_core_networks RENAME COLUMN global_network TO broken`},
			[]string{`ALTER TABLE aws_cwan_core_networks RENAME COLUMN broken TO global_network`}, []string{"CreateCoreNetwork", "DeleteGlobalNetwork"}},
		{"policy version read", []string{`ALTER TABLE aws_cwan_policy_versions RENAME COLUMN document TO broken`},
			[]string{`ALTER TABLE aws_cwan_policy_versions RENAME COLUMN broken TO document`},
			[]string{"GetCoreNetwork", "GetCoreNetworkPolicy", "GetLatestPolicy", "ListPolicyVersions", "RestorePolicyVersion", "GetChangeSet", "ExecuteChangeSet", "CreateVpcAttachment", "GetNetworkRoutes"}},
		{"attachment read", []string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN subnets TO broken`},
			[]string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN broken TO subnets`},
			[]string{"GetVpcAttachment", "AcceptAttachment", "DeleteAttachment", "ListAttachments", "ExecuteChangeSet", "GetNetworkRoutes"}},
		{"attachment count", []string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN vpc_arn TO broken`},
			[]string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN broken TO vpc_arn`}, []string{"CreateVpcAttachment"}},
		{"attachment count per core", []string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN core TO broken`},
			[]string{`ALTER TABLE aws_cwan_attachments RENAME COLUMN broken TO core`}, []string{"DeleteCoreNetwork", "CreateVpcAttachment"}},
		{"EC2 network read", []string{`ALTER TABLE aws_ec2_network_resources RENAME COLUMN document TO broken`},
			[]string{`ALTER TABLE aws_ec2_network_resources RENAME COLUMN broken TO document`}, []string{"CreateVpcAttachment", "GetNetworkRoutes"}},
		{"damaged EC2 document", []string{`UPDATE aws_ec2_network_resources SET document='{' WHERE id IN ('` + cwanVPCa + `','` + cwanVPCc + `')`},
			[]string{`UPDATE aws_ec2_network_resources SET document=(SELECT document FROM cwan_saved WHERE cwan_saved.id=aws_ec2_network_resources.id) WHERE id IN ('` + cwanVPCa + `','` + cwanVPCc + `')`},
			[]string{"CreateVpcAttachment", "GetNetworkRoutes"}},
		{"damaged core tags", []string{`UPDATE aws_cwan_core_networks SET tags='{'`}, []string{`UPDATE aws_cwan_core_networks SET tags='{}'`},
			[]string{"GetCoreNetwork", "ListCoreNetworks", "ListTagsCore", "TagCore"}},
		{"damaged attachment", []string{`UPDATE aws_cwan_attachments SET subnets='{' WHERE id='` + available + `'`},
			[]string{`UPDATE aws_cwan_attachments SET subnets=(SELECT subnets FROM cwan_saved_attachments WHERE cwan_saved_attachments.id='` + available + `') WHERE id='` + available + `'`},
			[]string{"GetVpcAttachment", "ListAttachments", "DeleteAttachment"}},
		{"damaged attachment tags", []string{`UPDATE aws_cwan_attachments SET tags='{' WHERE id='` + available + `'`},
			[]string{`UPDATE aws_cwan_attachments SET tags=(SELECT tags FROM cwan_saved_attachments WHERE cwan_saved_attachments.id='` + available + `') WHERE id='` + available + `'`},
			[]string{"ListTagsAttachment", "UntagAttachment"}},
	}
	inject(t, l.db, `CREATE TABLE cwan_saved AS SELECT id, document FROM aws_ec2_network_resources`,
		`CREATE TABLE cwan_saved_attachments AS SELECT id, subnets, tags FROM aws_cwan_attachments`)
	for _, f := range faults {
		t.Run(f.name, func(t *testing.T) {
			l.t = t
			inject(t, l.db, f.break_...)
			defer inject(t, l.db, f.mend...)
			for _, name := range f.calls {
				c := call[name]
				before := l.state()
				r := l.call(c.method, c.path, c.input)
				if r.status != 500 {
					t.Errorf("%s: want 500, got %d %s", c.name, r.status, r.raw)
				}
				if strings.Contains(r.raw, "injected") || strings.Contains(r.raw, "broken") || strings.Contains(r.raw, "damaged") {
					t.Errorf("%s: storage detail leaked: %s", c.name, r.raw)
				}
				if l.state() != before {
					t.Errorf("%s: a failed request changed state", c.name)
				}
			}
		})
	}
	l.t = t
	// With storage mended, every request works again.
	if got := l.ok("GET", "/core-networks/"+core, nil)["CoreNetwork"].(map[string]any)["State"]; got != "AVAILABLE" {
		t.Fatalf("core network after the faults %v", got)
	}
	l.ok("GET", "/vpc-attachments/"+available, nil)
	if got := l.routes(core, "prod", "us-east-1", map[string]any{"Types": []any{"PROPAGATED"}}); len(got) != 1 {
		t.Fatalf("routes after the faults %v", got)
	}
}

// The simulator keeps at most maxIdempotencyRows client tokens; a create
// with a new token beyond that is refused, one without a token still works.
func TestCloudWANClientTokenBudget(t *testing.T) {
	l := newCWANLab(t)
	core := l.core(cwanDocument(nil))
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_idempotency SELECT 'networkmanager','aws-global','CreateCoreNetwork','filler-'||i,'f','a',%d FROM n`, maxIdempotencyRows, l.now.Unix()))
	other := str(l.ok("POST", "/global-networks", map[string]any{})["GlobalNetwork"].(map[string]any)["GlobalNetworkId"])
	l.refused("POST", "/core-networks", map[string]any{"GlobalNetworkId": other, "ClientToken": "one-too-many"}, 402, "ServiceQuotaExceededException")
	l.refused("POST", "/core-networks/"+core+"/core-network-policy", map[string]any{"PolicyDocument": cwanDocument(nil), "ClientToken": "one-too-many"}, 400, "ValidationException")
	l.ok("POST", "/core-networks", map[string]any{"GlobalNetworkId": other})
}
