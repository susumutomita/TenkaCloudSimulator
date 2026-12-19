package aws

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const routedPlanDestination = "arn:${AWS::Partition}:logs:${AWS::Region}:${AWS::AccountId}:log-group:${Archive}"

const routedPlanExample = `Resources:
  Capture:
    Type: AWS::WAFv2::LoggingConfiguration
    Properties:
      ResourceArn: !GetAtt Perimeter.Arn
      LogDestinationConfigs:
        - !Sub '` + routedPlanDestination + `'
      RedactedFields:
        - SingleHeader: {Name: X-Private}
  Perimeter:
    Type: AWS::WAFv2::WebACL
  Archive:
    Type: AWS::Logs::LogGroup
`

func TestPlanRoutedStackPreservesYAML(t *testing.T) {
	body := routedPlanExample + `  Notes:
    Type: Custom::ArchiveIndex
    DependsOn: Archive
    Properties:
      Options: [false, "false", null, 42, "42", !!str 007, 0.50]
      Source: !Join ["/", [!Ref Archive, !GetAtt Perimeter.Arn]]
      Message: !Sub 'ignored ${!Capture}'
Outputs:
  WebARN:
    Value: !GetAtt Perimeter.Arn
`
	remaining, leaves, err := planRoutedStack(body)
	if err != nil || len(leaves) != 1 || leaves[0].LogicalID != "Capture" || leaves[0].Type != "AWS::WAFv2::LoggingConfiguration" {
		t.Fatalf("unexpected plan: %v, %v", leaves, err)
	}
	before := strings.Replace(body, body[strings.Index(body, "  Capture:"):strings.Index(body, "  Perimeter:")], "", 1)
	// Compare scalar representations, intrinsic tags and collection structure.
	shape := func(body string) []string {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		var result []string
		var walk func(*yaml.Node)
		walk = func(n *yaml.Node) {
			result = append(result, fmt.Sprintf("%d/%s/%q/%d", n.Kind, n.ShortTag(), n.Value, len(n.Content)))
			for _, child := range n.Content {
				walk(child)
			}
		}
		walk(&doc)
		return result
	}
	if !reflect.DeepEqual(shape(remaining), shape(before)) {
		t.Fatal("backend YAML lost a scalar, tag or resource")
	}
	refs := map[string]string{"AWS::Partition": "aws", "AWS::Region": "us-east-1", "AWS::AccountId": "000000000000", "Archive": "aws-waf-logs-archive"}
	resolved, err := resolve(leaves[0].Properties, refs, map[string]string{"Perimeter.Arn": "synthetic-acl"})
	want := map[string]any{
		"ResourceArn":           "synthetic-acl",
		"LogDestinationConfigs": []any{"arn:aws:logs:us-east-1:000000000000:log-group:aws-waf-logs-archive"},
		"RedactedFields":        []any{map[string]any{"SingleHeader": map[string]any{"Name": "X-Private"}}},
	}
	if err != nil || !reflect.DeepEqual(resolved, want) {
		t.Fatalf("leaf resolution: %v, %v", resolved, err)
	}
}

func TestPlanRoutedStackPreservesJSON(t *testing.T) {
	const body = `{"Resources":{
		"Perimeter":{"Type":"AWS::WAFv2::WebACL","Properties":{"Label":"007","Active":false,"Empty":null,"Huge":9007199254740993,"Factor":1.100e+8}},
		"Archive":{"Type":"AWS::Logs::LogGroup"},
		"Capture":{"Type":"AWS::WAFv2::LoggingConfigurati\u006fn","Properties":{
			"ResourceArn":{"Fn::GetAtt":["Perimeter","Arn"]},
			"LogDestinationConfigs":[{"Fn::GetAtt":"Archive.Arn"}]
		}}
	},"Outputs":{"Log":{"Value":{"Ref":"Archive"}}}}`
	remaining, leaves, err := planRoutedStack(body)
	if err != nil || len(leaves) != 1 || !json.Valid([]byte(remaining)) {
		t.Fatalf("JSON plan: %v", err)
	}
	decode := func(text string) map[string]any {
		var m map[string]any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	expected := decode(body)
	delete(object(expected["Resources"]), "Capture")
	if !reflect.DeepEqual(decode(remaining), expected) {
		t.Fatal("backend JSON changed")
	}
	resolved, err := resolve(leaves[0].Properties, nil, map[string]string{"Perimeter.Arn": "acl-arn", "Archive.Arn": "group-arn:*"})
	if err != nil || !reflect.DeepEqual(resolved, map[string]any{"ResourceArn": "acl-arn", "LogDestinationConfigs": []any{"group-arn:*"}}) {
		t.Fatal("GetAtt resolution failed")
	}
}

func TestPlanRoutedStackSeveralLeaves(t *testing.T) {
	const second = `  Alternate:
    Type: AWS::WAFv2::WebACL
  AdditionalCapture:
    Type: AWS::WAFv2::LoggingConfiguration
    Properties:
      ResourceArn: {Fn::GetAtt: Alternate.Arn}
      LogDestinationConfigs: [!GetAtt Archive.Arn]
`
	remaining, leaves, err := planRoutedStack(routedPlanExample + second)
	if err != nil || len(leaves) != 2 || leaves[0].LogicalID != "Capture" || leaves[1].LogicalID != "AdditionalCapture" || strings.Contains(remaining, "Capture") {
		t.Fatalf("independent leaves: %v, %v", leaves, err)
	}
}

func TestPlanRoutedStackLeavesUnrelatedBytesAlone(t *testing.T) {
	for _, body := range []string{"", "invalid: [", "# No routing\nResources: {}\n", "Description: AWS::WAFv2::LoggingConfiguration\nResources: {}\n",
		`{"Resources":{"Storage":{"Type":"AWS::S3::Bucket"}}}`,
		"Resources: {Report: {Type: 'Custom::Metrics', Properties: {Type: 'AWS::WAFv2::LoggingConfiguration'}}}\n",
		"Description: AWS::WAFv2::LoggingConfiguration\nMetadata: {A: &sample 1, B: *sample}\nResources: {}\n",
		"Transform: ThirdParty\nMetadata: &a { WindowsPath: 'd:\\test' }\nUnrelated: *a\n",
		strings.Repeat("#", stackIntrinsicStringBytes+1),
	} {
		remaining, leaves, err := planRoutedStack(body)
		if err != nil || remaining != body || leaves != nil {
			t.Fatal("unrelated template was handled locally")
		}
	}
}

func TestPlanRoutedStackRefusesInvalidParticipation(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(routedPlanExample, old, new, 1) }
	invalid := map[string]string{
		"invalid YAML":                 routedPlanExample + "Outputs: [\n",
		"invalid section":              routedPlanExample + "Outputs: []\n",
		"invalid resource container":   "Resources: [{Type: 'AWS::WAFv2::LoggingConfiguration'}]\n",
		"conditional resource":         "Resources: {Capture: !If [Flag, {Type: 'AWS::WAFv2::LoggingConfiguration'}, null]}\n",
		"aliased resource type":        "Metadata: &logging AWS::WAFv2::LoggingConfiguration\n" + replace(routedLoggingType, "*logging"),
		"another document":             routedPlanExample + "---\n{}\n",
		"duplicate resource":           routedPlanExample + "  Archive: {Type: AWS::Logs::LogGroup}\n",
		"duplicate property":           replace("      ResourceArn:", "      ResourceArn: !GetAtt Perimeter.Arn\n      ResourceArn:"),
		"alias":                        routedPlanExample + "Metadata: {Original: &item 'a', Copy: *item}\n",
		"duplicate key in backend":     routedPlanExample + "Metadata: {State: 1, State: 2}\n",
		"top-level transform":          routedPlanExample + "Transform: AWS::LanguageExtensions\n",
		"globals":                      routedPlanExample + "Globals: {}\n",
		"inline transform":             routedPlanExample + "Metadata: {Fn::Transform: {Name: Synthetic}}\n",
		"nested transform":             routedPlanExample + "Metadata: {Fn::Transform: !Ref Archive}\n",
		"bad resource ID":              replace("  Capture:", "  Bad-Name:"),
		"bad declaration":              replace("    Type: AWS::Logs::LogGroup", "    Other: AWS::Logs::LogGroup"),
		"shadowed log group":           routedPlanExample + "Parameters: {Archive: {Type: String}}\n",
		"leaf condition":               replace("  Capture:", "  Capture:\n    Condition: Enabled"),
		"leaf dependency":              replace("  Capture:", "  Capture:\n    DependsOn: Perimeter"),
		"leaf retention":               replace("  Capture:", "  Capture:\n    DeletionPolicy: Retain"),
		"conditional target":           replace("  Archive:", "  Archive:\n    Condition: Enabled"),
		"direct reverse dependency":    replace("  Perimeter:", "  Perimeter:\n    DependsOn: Capture"),
		"reverse dependency array":     replace("  Perimeter:", "  Perimeter:\n    DependsOn: [Archive, Capture]"),
		"condition reference":          routedPlanExample + "Conditions: {Test: !Equals [ !Ref Capture, unused ]}\n",
		"unsupported logging property": replace("      ResourceArn:", "      LoggingFilter: {}\n      ResourceArn:"),
		"wildcard destination":         replace(routedPlanDestination, routedPlanDestination+":*"),
		"truncated destination":        replace(routedPlanDestination, strings.TrimSuffix(routedPlanDestination, "}")),
		"foreign destination":          replace("${Archive}", "${Unknown}"),
		"wrong log group type":         replace("AWS::Logs::LogGroup", "AWS::S3::Bucket"),
		"wrong log attribute":          replace("!Sub '"+routedPlanDestination+"'", "!GetAtt Archive.Name"),
		"ambiguous destination":        replace("      LogDestinationConfigs:", "      LogDestinationConfigs:\n        - !GetAtt Archive.Arn"),
		"literal ARN":                  replace("!GetAtt Perimeter.Arn", "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/example"),
		"unknown ACL":                  replace("Perimeter.Arn", "External.Arn"),
		"wrong ACL attribute":          replace("Perimeter.Arn", "Perimeter.Id"),
		"inconsistent tag":             replace("!GetAtt Perimeter.Arn", "!!str {Fn::GetAtt: Perimeter.Arn}"),
		"wrong ACL resource":           replace("Perimeter.Arn", "Archive.Arn"),
		"extra GetAtt operand":         replace("!GetAtt Perimeter.Arn", "{Fn::GetAtt: [Perimeter, Arn, Other]}"),
		"unsupported redaction":        replace("SingleHeader", "AllQueryArguments"),
		"numeric header":               replace("X-Private", "123"),
		"invalid header":               replace("X-Private", "space here"),
		"repeated header":              replace("{Name: X-Private}", "{Name: X-Private}\n        - SingleHeader: {Name: x-private}"),
		"duplicate ACL":                routedPlanExample + "  Other:\n    Type: AWS::WAFv2::LoggingConfiguration\n    Properties: {ResourceArn: !GetAtt Perimeter.Arn, LogDestinationConfigs: [!GetAtt Archive.Arn]}\n",
		"depth":                        routedPlanExample + "Metadata: " + strings.Repeat("[", 33) + "0" + strings.Repeat("]", 33),
		"nodes":                        routedPlanExample + "Metadata: [" + strings.Repeat("0,", 10001) + "]",
		"bytes":                        routedPlanExample + strings.Repeat("#", stackIntrinsicStringBytes),
	}
	var extra strings.Builder
	for i := 0; i < 98; i++ {
		fmt.Fprintf(&extra, "  More%d: {Type: AWS::S3::Bucket}\n", i)
	}
	invalid["resources"] = routedPlanExample + extra.String()
	for _, ref := range []string{"!Ref Capture", "!GetAtt Capture.Arn", "{Ref: Capture}", "{Fn::GetAtt: [Capture, Arn]}", "!Sub '${Capture.Arn}'", "{Fn::Sub: '${Capture}'}", "!Sub ['${Var}', {Var: !Ref Capture}]", "!If [On, x, !Ref Capture]"} {
		invalid["output "+ref] = routedPlanExample + "Outputs:\n  Result:\n    Value: " + ref + "\n"
	}
	for name, body := range invalid {
		t.Run(name, func(t *testing.T) {
			remaining, leaves, err := planRoutedStack(body)
			if err == nil || remaining != "" || leaves != nil {
				t.Fatal("invalid template returned a partial plan")
			}
		})
	}
}
