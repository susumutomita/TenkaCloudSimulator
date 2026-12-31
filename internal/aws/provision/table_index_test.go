package provision

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewIndexesOfATableMoveToAHelper(t *testing.T) {
	const (
		table = `"Boats":{"Type":"AWS::DynamoDB::Table","Properties":{"KeySchema":["a"],"AttributeDefinitions":["a"]MORE}}`
		index = `,"BillingMode":"PAY_PER_REQUEST","GlobalSecondaryIndexes":[{"IndexName":"b"}]`
		// The template that the stack has after a first change.
		later = `"Boats":{"Type":"AWS::DynamoDB::Table","DependsOn":["BoatsTenkaIndexes"],"Properties":{"KeySchema":["a"],"AttributeDefinitions":["a"]}},"BoatsTenkaIndexes":{"Type":"Custom::TenkaTableIndexes","Properties":{}}`
	)
	with := func(more string) string { return strings.Replace(table, "MORE", more, 1) }
	for name, test := range map[string]struct {
		present, next string
		native        string // the changed resource for the emulator
		helper        string
		refusal       string
	}{
		"indexes of a table":      {with(""), with(index), `{"DependsOn":["BoatsTenkaIndexes"],"Properties":{"AttributeDefinitions":["a"],"BillingMode":"PAY_PER_REQUEST","KeySchema":["a"]},"Type":"AWS::DynamoDB::Table"}`, `{"Before":{"AttributeDefinitions":["a"]},"ServiceToken":"topic","TableName":"harbor-boats","Wanted":{"AttributeDefinitions":["a"],"GlobalSecondaryIndexes":[{"IndexName":"b"}]}}`, ""},
		"only another capacity":   {with(""), with(`,"BillingMode":"PAY_PER_REQUEST"`), "", "", ""},
		"a table that is another": {with(""), strings.Replace(with(index), `"KeySchema":["a"]`, `"KeySchema":["b"]`, 1), "", "", ""},
		"the first indexes again": {later, with(""), `{"DependsOn":["BoatsTenkaIndexes"],"Properties":{"AttributeDefinitions":["a"],"KeySchema":["a"]},"Type":"AWS::DynamoDB::Table"}`, `{"Before":{"AttributeDefinitions":["a"]},"ServiceToken":"topic","TableName":"harbor-boats","Wanted":{"AttributeDefinitions":["a"]}}`, ""},
		"the same indexes":        {with(index), with(strings.Replace(index, `"b"`, `{"Ref":"Name"}`, 1)), "", "", ""},
		"a name that is gone":     {with(strings.Replace(index, `"b"`, `{"Ref":"Dock"}`, 1)) + `,"Dock":{"Type":"AWS::SNS::Topic"}`, with(index), "", "", "Boats: the emulator still reads the resource Dock for the first indexes of Boats. Keep Dock in"},
		"a reserved logical ID":   {with(""), with(index) + `,"BoatsTenkaIndexes":{"Type":"AWS::SNS::Topic"}`, "", "", "Boats: logical ID BoatsTenkaIndexes is reserved"},
	} {
		const start = `{"Parameters":{"Name":{"Type":"String","Default":"b"}},"Resources":{`
		template, old := parse(t, start+test.next+"}}"), parse(t, start+test.present+"}}")
		changed, err := template.KeepIndexes(template.Values(nil, nil), old.Values(nil, nil), map[string]string{"Boats": "harbor-boats"})
		if test.refusal != "" || err != nil {
			if err == nil || test.refusal == "" || !strings.HasPrefix(err.Error(), test.refusal) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if (len(changed) != 0) != (test.helper != "") {
			t.Errorf("%s: a helper for %v", name, changed)
		}
		if test.helper == "" {
			continue
		}
		rendered, err := template.Render(Types, nil, changed, "topic", "s", "key")
		if err != nil {
			t.Fatal(name, err)
		}
		resources := fields(decoded(t, rendered)["Resources"])
		helper := fields(fields(resources["Boats"+TableIndexesSuffix])["Properties"])
		if helper[sealProperty] == nil {
			t.Errorf("%s: the helper has no seal", name)
		}
		delete(helper, sealProperty)
		for want, value := range map[string]any{test.native: resources["Boats"], test.helper: helper} {
			if got, _ := json.Marshal(value); string(got) != want {
				t.Errorf("%s:\n%s, not\n%s", name, got, want)
			}
		}
	}
}
