package provision

import (
	"encoding/json"
	"testing"
)

func TestRecordSetsOfOneNameDiffer(t *testing.T) {
	const source = `{"Resources":{
 "A":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"A","Name":"tide.example.com"}},
 "Alone":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"CNAME","Name":"www.example.com"}},
 "B":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"AAAA","Name":"tide.example.com"}},
 "C":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"TXT","Name":"Tide.example.com"}},
 "Joined":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"MX","Name":{"Fn::Join":["",["*.",{"Ref":"Stage"},"{{resolve:ssm:tide}}t.",{"Fn::Sub":"${Zone}example"}]]}}},
 "Either":{"Type":"AWS::Route53::RecordSet","Properties":{"Type":"AAAA","Name":{"Fn::If":["Live","live.example.com",{"Fn::Sub":["${Stage}.example.com",{"Stage":"test"}]}]}}},
 "Zone":{"Type":"AWS::Route53::HostedZone","Properties":{"Name":"example.com"}}}}`
	template, err := Parse([]byte(source), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	if template.Adapt([]string{permissionType}, nil) || !template.Adapt([]string{recordType}, nil) {
		t.Fatal("only the selected type changes")
	}
	for id, want := range map[string]string{
		"A": `"tide.example.com"`, "Alone": `"www.example.com"`, "B": `"Tide.example.com"`, "C": `"tIde.example.com"`, "Zone": `"example.com"`,
		"Joined": `{"Fn::Join":["",["*.",{"Ref":"Stage"},"{{resolve:ssm:tide}}T.",{"Fn::Sub":"${Zone}Example"}]]}`,
		"Either": `{"Fn::If":["Live","Live.example.com",{"Fn::Sub":["${Stage}.Example.com",{"Stage":"test"}]}]}`,
	} {
		if name, _ := json.Marshal(fields(fields(template.resources[id])["Properties"])["Name"]); string(name) != want {
			t.Errorf("%s: %s, not %s", id, name, want)
		}
	}
	// Letters of the caller that differ make no other name, and no equal one.
	spelled := map[string]string{}
	for _, one := range [][2]string{{"A", "tide.example.com"}, {"AAAA", "Tide.example.com"}, {"A", "TIDE.example.com"}, {"AAAA", "tide.EXAMPLE.com"}} {
		properties := map[string]any{"Type": one[0], "Name": one[1]}
		spellRecord(properties)
		if before := spelled[one[0]]; before != "" && before != properties["Name"] {
			t.Errorf("%s: %s and %s", one[0], before, properties["Name"])
		}
		spelled[one[0]] = properties["Name"].(string)
	}
	if spelled["A"] == spelled["AAAA"] {
		t.Error("two types have the name", spelled["A"])
	}
	name := func(kind, identifier string) string {
		properties := map[string]any{"Type": kind, "Name": "weighted.example.com", "SetIdentifier": identifier}
		spellRecord(properties)
		return properties["Name"].(string)
	}
	if name("A", "one") == name("A", "two") || name("A", "one") == name("AAAA", "one") || name("A", "one") != name("A", "one") {
		t.Error(name("A", "one"), name("A", "two"), name("AAAA", "one"))
	}
}
