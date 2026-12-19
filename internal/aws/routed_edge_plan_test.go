package aws

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const edgePlanSample = `Parameters:
  Environment:
    Type: String
    Default: "001"
Resources:
  Perimeter:
    Type: AWS::WAFv2::WebACL
    Properties:
      Name: !Sub 'edge-${Environment}-${AWS::Region}'
      Scope: CLOUDFRONT
      DefaultAction: {Allow: {}}
      VisibilityConfig: {CloudWatchMetricsEnabled: true, SampledRequestsEnabled: false, MetricName: !Ref Environment}
      Rules:
        - Name: Filters
          Priority: 0
          Statement:
            ManagedRuleGroupStatement: {Name: GenericRules, VendorName: Example, Version: Version_1.0}
      DataProtectionConfig:
        DataProtections: []
  Archive:
    Type: AWS::Logs::LogGroup
    Properties: {RetentionInDays: 30}
Outputs:
  Identifier:
    Value: !Ref Perimeter
  Location:
    Description: Selected firewall
    Value: !GetAtt Perimeter.Arn
  Sink:
    Value: !Ref Archive
`

func TestPlanRoutedEdgeSplitAndResolve(t *testing.T) {
	body := strings.Replace(edgePlanSample, "Resources:\n", "Resources:\n"+`  Audit:
    Type: AWS::WAFv2::LoggingConfiguration
    Properties:
      ResourceArn: !GetAtt Perimeter.Arn
      LogDestinationConfigs: [!GetAtt Archive.Arn]
`, 1)
	rest, logs, err := planRoutedStack(body)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logging plan failed: %v", err)
	}
	backend, acls, outputs, err := planRoutedEdge(rest)
	if err != nil || len(acls) != 1 || acls[0].LogicalID != "Perimeter" || acls[0].Type != stackWebACL || len(outputs) != 2 {
		t.Fatalf("unexpected edge plan: %v", err)
	}
	var doc yaml.Node
	if err = yaml.Unmarshal([]byte(backend), &doc); err != nil {
		t.Fatal(err)
	}
	top := routedStackFields(doc.Content[0])
	props := routedStackFields(routedStackFields(routedStackFields(top["Resources"])["Archive"])["Properties"])
	parameter := routedStackFields(routedStackFields(top["Parameters"])["Environment"])["Default"]
	sink := routedStackFields(routedStackFields(top["Outputs"])["Sink"])["Value"]
	if len(routedStackFields(top["Resources"])) != 1 || len(routedStackFields(top["Outputs"])) != 1 ||
		props["RetentionInDays"].ShortTag() != "!!int" || parameter.ShortTag() != "!!str" || parameter.Value != "001" ||
		sink.Tag != "!Ref" || sink.Value != "Archive" {
		t.Fatal("backend resources, parameters or outputs changed")
	}
	refs := map[string]string{"Environment": "staging", "AWS::Region": "us-east-1", "Perimeter": "reference"}
	attrs := map[string]string{"Perimeter.Arn": "acl-arn", "Archive.Arn": "group-arn"}
	resolved, err := resolve(acls[0].Properties, refs, attrs)
	if err != nil {
		t.Fatal(err)
	}
	p := object(resolved)
	rule := object(p["Rules"].([]any)[0])
	group := object(object(rule["Statement"])["ManagedRuleGroupStatement"])
	if p["Name"] != "edge-staging-us-east-1" || object(p["VisibilityConfig"])["SampledRequestsEnabled"] != false ||
		p["DataProtectionConfig"] == nil || rule["Priority"] != "0" || group["Version"] != "Version_1.0" {
		t.Fatal("ACL values changed")
	}
	for key, want := range map[string]string{"Identifier": "reference", "Location": "acl-arn"} {
		if got, err := resolve(outputs[key], refs, attrs); err != nil || got != want {
			t.Fatalf("could not resolve %s", key)
		}
	}
	got, err := resolve(logs[0].Properties, refs, attrs)
	if err != nil || object(got)["ResourceArn"] != "acl-arn" {
		t.Fatal("separate logging leaf cannot use native ARN")
	}
}

func TestPlanRoutedEdgePreservesJSON(t *testing.T) {
	const body = `{"Resources":{
		"Images":{"Type":"Custom::ImageSet","Properties":{"Size":9007199254740993,"Mode":"007","Flags":[false,null]}},
		"First":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"CLOUDFRONT"}},
		"Next":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"CLOUDFRONT"}},
		"Regional":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"REGIONAL"}}
	},"Outputs":{
		"Endpoint":{"Value":{"Fn::GetAtt":["First","Arn"]}},
		"OtherEndpoint":{"Value":{"Fn::GetAtt":"Next.Arn"}},
		"FirstReference":{"Value":{"Ref":"First"}},
		"External":{"Value":{"Ref":"Regional"},"Export":{"Name":"RegionalName"}}
	}}`
	remaining, acls, outputs, err := planRoutedEdge(body)
	if err != nil || !json.Valid([]byte(remaining)) || len(acls) != 2 || acls[0].LogicalID != "First" || acls[1].LogicalID != "Next" || len(outputs) != 3 {
		t.Fatalf("JSON split failed: %v", err)
	}
	unpack := func(input string) map[string]any {
		decoder := json.NewDecoder(strings.NewReader(input))
		decoder.UseNumber()
		var root map[string]any
		if err := decoder.Decode(&root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	want := unpack(body)
	for _, id := range []string{"First", "Next"} {
		delete(object(want["Resources"]), id)
	}
	for key := range outputs {
		delete(object(want["Outputs"]), key)
	}
	if !reflect.DeepEqual(unpack(remaining), want) {
		t.Fatal("unrelated JSON changed")
	}
	for key, value := range map[string]string{"FirstReference": "a", "Endpoint": "b", "OtherEndpoint": "c"} {
		got, err := resolve(outputs[key], map[string]string{"First": "a"}, map[string]string{"First.Arn": "b", "Next.Arn": "c"})
		if err != nil || got != value {
			t.Errorf("incorrect output %s", key)
		}
	}
}

func TestPlanRoutedEdgeNoOutputsLeft(t *testing.T) {
	for _, body := range []string{
		strings.Split(edgePlanSample, "  Sink:")[0],
		strings.Split(edgePlanSample, "Outputs:")[0],
		`{"Resources":{"Store":{"Type":"AWS::S3::Bucket"},"Shield":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"CLOUDFRONT"}}},"Outputs":{"Endpoint":{"Value":{"Ref":"Shield"}}}}`,
	} {
		remaining, acls, _, err := planRoutedEdge(body)
		if err != nil || len(acls) != 1 || strings.Contains(remaining, "Outputs") {
			t.Fatalf("forgot to remove empty Outputs: %v", err)
		}
	}
}

func TestPlanRoutedEdgeUnrelated(t *testing.T) {
	for _, body := range []string{
		"", "Resources: [invalid", strings.ReplaceAll(edgePlanSample, "CLOUDFRONT", "REGIONAL"),
		"Resources: {Topic: {Type: 'AWS::SNS::Topic'}}\n",
		"Description: AWS::WAFv2::WebACL CLOUDFRONT\nResources: {}\n",
	} {
		remaining, acl, outputs, err := planRoutedEdge(body)
		if remaining != body || acl != nil || outputs != nil || err != nil {
			t.Fatal("unrelated template changed")
		}
	}
}

func TestPlanRoutedEdgeRejections(t *testing.T) {
	replace := func(from, to string) string { return strings.Replace(edgePlanSample, from, to, 1) }
	cases := map[string]string{
		"no backend":                       strings.Split(edgePlanSample, "  Archive:")[0],
		"duplicate":                        replace("Scope: CLOUDFRONT", "Scope: CLOUDFRONT\n      Scope: REGIONAL"),
		"second document":                  edgePlanSample + "---\n{}\n",
		"anchors":                          edgePlanSample + "Metadata: {A: &value example, B: *value}\n",
		"transform":                        edgePlanSample + "Transform: AWS::Serverless-2016-10-31\n",
		"globals":                          edgePlanSample + "Globals: {}\n",
		"inline transform":                 edgePlanSample + "Metadata: {Fn::Transform: {Name: Example}}\n",
		"limit":                            edgePlanSample + strings.Repeat("#", stackIntrinsicStringBytes),
		"unknown property":                 replace("      Name:", "      Unsupported:"),
		"numeric conversion":               replace("Priority: 0", "Priority: 0.5"),
		"implicit date":                    replace("Version_1.0", "2020-01-02"),
		"leaf condition":                   replace("  Perimeter:", "  Perimeter:\n    Condition: Active"),
		"leaf dependency":                  replace("  Perimeter:", "  Perimeter:\n    DependsOn: Archive"),
		"leaf policy":                      replace("  Perimeter:", "  Perimeter:\n    DeletionPolicy: Retain"),
		"unknown parameter":                replace("MetricName: !Ref Environment", "MetricName: !Ref Unknown"),
		"native ref to backend":            replace("MetricName: !Ref Environment", "MetricName: !Ref Archive"),
		"native ref to self":               replace("MetricName: !Ref Environment", "MetricName: !Ref Perimeter"),
		"native sub to backend":            replace("${Environment}", "${Archive}"),
		"native condition":                 replace("MetricName: !Ref Environment", "MetricName: !If [Enabled, A, B]"),
		"backend ref":                      replace("RetentionInDays: 30", "LogGroupName: !Ref Perimeter"),
		"backend sub":                      replace("RetentionInDays: 30", "LogGroupName: !Sub '${Perimeter.Arn}'"),
		"backend dependency":               replace("  Archive:", "  Archive:\n    DependsOn: [Perimeter]"),
		"unresolved type":                  replace("AWS::Logs::LogGroup", "!Ref TypeParam"),
		"malformed type":                   replace("AWS::Logs::LogGroup", "NotAType"),
		"dynamic other ACL scope":          replace("  Archive:", "  Other:\n    Type: AWS::WAFv2::WebACL\n    Properties: {Scope: !Ref Environment}\n  Archive:"),
		"invalid output scalar":            replace("!Ref Perimeter", "{Ref: !!int Perimeter}"),
		"conditional output":               replace("  Location:", "  Location:\n    Condition: Enabled"),
		"exported output":                  replace("  Location:", "  Location:\n    Export: {Name: X}"),
		"output reference via description": replace("Selected firewall", "!Ref Perimeter"),
		"output attribute":                 replace("Perimeter.Arn", "Perimeter.Id"),
		"output sub":                       replace("!Ref Perimeter", "!Sub '${Perimeter}'"),
		"indirect output":                  replace("!Ref Perimeter", "!Join ['-', [!Ref Perimeter, test]]"),
		"conflicting id":                   replace("  Environment:", "  Archive:"),
		"nested output":                    replace("  Location:", "  Location:\n    Metadata: {}"),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rest, acls, outs, err := planRoutedEdge(body)
			if err == nil || rest != "" || acls != nil || outs != nil {
				t.Fatal("unsafe partial plan")
			}
		})
	}
}
