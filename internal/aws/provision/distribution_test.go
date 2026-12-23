package provision

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestTheNameOfADistributionComesFromItsOwnResource(t *testing.T) {
	const source = `{"Resources":{
	 "Site":{"Type":"AWS::CloudFront::Distribution","Condition":"Public","Properties":{"DistributionConfig":{"Enabled":true}}},
	 "Quiet":{"Type":"AWS::CloudFront::Distribution","Properties":{"DistributionConfig":{"Enabled":true}}},
	 "App":{"Type":"AWS::SSM::Parameter","Properties":{"Type":"String","Value":{"Fn::Join":["",["https://",{"Fn::GetAtt":["Site","DomainName"]}]]},"Description":{"Fn::GetAtt":["Site","Id"]}}}},
	"Outputs":{
	 "Url":{"Value":{"Fn::Sub":"https://${Site.DomainName}/${Site.DomainNames}/${!Site.DomainName}/${Site}"}},
	 "Page":{"Value":{"Fn::Sub":["https://${Site.DomainName}/${Page}",{"Page":{"Fn::GetAtt":"Site.DomainName"}}]}},
	 "Own":{"Value":{"Fn::Sub":["${Site.DomainName}",{"Site.DomainName":"mine"}]}},
	 "Text":{"Value":"${Site.DomainName}"}}}`
	template := parse(t, source)
	ids, err := template.Custom(Types)
	if err != nil || !reflect.DeepEqual(ids, []string{"Site"}) {
		t.Fatal(ids, err)
	}
	rendered, err := template.Render(Types, nil, ids, "topic", "s", "key")
	if err != nil {
		t.Fatal(err)
	}
	got := decoded(t, rendered)
	name := map[string]any{"Fn::GetAtt": []any{"SiteTenkaDomain", "DomainName"}}
	for _, check := range []struct{ value, want any }{
		{at(got, "Resources", "SiteTenkaDomain"), map[string]any{"Type": DomainType, "Condition": "Public", "Properties": map[string]any{
			"ServiceToken": "topic", "DistributionId": map[string]any{"Ref": "Site"}, "TenkaSeal": RequestSeal("key", "s", DomainType, "SiteTenkaDomain")}}},
		{at(got, "Resources", "Site", "Properties"), map[string]any{"DistributionConfig": map[string]any{"Enabled": true}}},
		{at(got, "Resources", "QuietTenkaDomain"), nil},
		{at(got, "Resources", "App", "Properties"), map[string]any{"Type": "String", "Value": map[string]any{"Fn::Join": []any{"", []any{"https://", name}}}, "Description": map[string]any{"Fn::GetAtt": []any{"Site", "Id"}}}},
		{at(got, "Outputs", "Url", "Value", "Fn::Sub"), "https://${SiteTenkaDomain.DomainName}/${Site.DomainNames}/${!Site.DomainName}/${Site}"},
		{at(got, "Outputs", "Page", "Value", "Fn::Sub"), []any{"https://${SiteTenkaDomain.DomainName}/${Page}", map[string]any{"Page": name}}},
		{at(got, "Outputs", "Own", "Value", "Fn::Sub"), []any{"${Site.DomainName}", map[string]any{"Site.DomainName": "mine"}}},
		{at(got, "Outputs", "Text", "Value"), "${Site.DomainName}"},
	} {
		if !reflect.DeepEqual(check.value, check.want) {
			t.Errorf("got %v, want %v", check.value, check.want)
		}
	}
	if original, ok := Original(rendered, "key"); !ok || string(original) != source {
		t.Errorf("original text was not kept: %v %s", ok, original)
	}
}

func TestOnlyASelectedDistributionThatIsReadGetsAName(t *testing.T) {
	distribution := func(value string) string {
		encoded, _ := json.Marshal(value)
		return `{"Resources":{"Site":{"Type":"AWS::CloudFront::Distribution","Properties":{}},"SiteTenkaDomain":{"Type":"AWS::SSM::Parameter","Properties":{"Value":{"Fn::Sub":` + string(encoded) + `}}}}}`
	}
	if _, err := parse(t, distribution("${Site.DomainName}")).Custom(Types); err == nil || !strings.Contains(err.Error(), "SiteTenkaDomain") {
		t.Errorf("a taken logical ID was accepted: %v", err)
	}
	for name, test := range map[string]struct {
		value string
		types []string
	}{
		"another attribute":      {"${Site.Id}", Types},
		"the escaped form":       {"${!Site.DomainName}", Types},
		"a type of the emulator": {"${Site.DomainName}", []string{roleType}},
	} {
		if ids, err := parse(t, distribution(test.value)).Custom(test.types); err != nil || len(ids) != 0 {
			t.Errorf("%s: %v %v", name, ids, err)
		}
	}
}
