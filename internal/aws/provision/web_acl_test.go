package provision

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// The emulator compares the results of a web ACL's properties before and after
// an update, and refuses every difference that needs no new web ACL.
func TestAnUpdateLeavesAWebACLWhatTheEmulatorKnows(t *testing.T) {
	const ips = "arn:aws:wafv2:us-east-1:000000000000:regional/ipset/ips/1"
	const set, topic = `,"Ips":{"Type":"AWS::WAFv2::IPSet"}`, `,"Topic":{"Type":"AWS::SNS::Topic"}`
	const helper = `,"AclTenkaSettings":{"Type":"Custom::TenkaWebAclSettings","Properties":{}}`
	acl := func(properties string, more ...string) string {
		attributes := ""
		if len(more) > 1 {
			attributes = more[1]
		}
		return `{"Parameters":{"Limit":{"Type":"Number","Default":7},"Text":{"Type":"String","Default":"new"},"Secret":{"Type":"String","NoEcho":true}},"Conditions":{"Old":{"Fn::Equals":[{"Ref":"Text"},"old"]}},` +
			`"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL"` + attributes + `,"Properties":{` + properties + `}}` + strings.Join(more[:min(1, len(more))], "") + `}}`
	}
	first := acl(`"Scope":"REGIONAL","Description":"a"`)
	for name, test := range map[string]struct {
		present, next          string
		native, wanted, before string // the properties, or nothing without a helper
		depends                string
		refusal                string
	}{
		"the same settings":                       {first, first, "", "", "", "", ""},
		"other settings":                          {first, acl(`"Scope":"REGIONAL","Description":"b","Rules":[{"Priority":1}]`), `{"Description":"a","Scope":"REGIONAL"}`, `{"Description":"b","Rules":[{"Priority":1}]}`, `{"Description":"a"}`, "", ""},
		"a setting that is gone":                  {first, acl(`"Scope":"REGIONAL"`), `{"Description":"a","Scope":"REGIONAL"}`, `{}`, `{"Description":"a"}`, "", ""},
		"a number that becomes text":              {acl(`"N":5`), acl(`"N":"5"`), `{"N":5}`, `{"N":"5"}`, `{"N":5}`, "", ""},
		"the first settings after others":         {acl(`"Description":"a"`, helper), acl(`"Description":"a"`), `{"Description":"a"}`, `{"Description":"a"}`, `{"Description":"a"}`, "", ""},
		"another name":                            {first, acl(`"Scope":"REGIONAL","Name":"n","Description":"b"`), "", "", "", "", ""},
		"another name after others":               {acl(`"Name":"m"`, helper), acl(`"Name":"n","Description":"b"`), "", "", "", "", ""},
		"another scope":                           {first, acl(`"Scope":"CLOUDFRONT","Description":"b"`), "", "", "", "", ""},
		"another type under the name":             {`{"Resources":{"Acl":{"Type":"AWS::SNS::Topic"}}}`, acl(`"Description":"a"`), "", "", "", "", ""},
		"other tags":                              {acl(`"Tags":[]`), acl(`"Tags":[{"Key":"a"}]`), "", "", "", "", "Acl: the simulator cannot change the Tags of a web ACL that exists"},
		"the same tags":                           {acl(`"Tags":[{"Key":"a"}],"Description":"a"`), acl(`"Tags":[{"Key":"a"}],"Description":"b"`), `{"Description":"a","Tags":[{"Key":"a"}]}`, `{"Description":"b"}`, `{"Description":"a"}`, "", ""},
		"a name that the helper needs":            {first, acl(`"Scope":"REGIONAL"`, `,"AclTenkaSettings":{"Type":"AWS::SNS::Topic"}`), "", "", "", "", "Acl: logical ID AclTenkaSettings is reserved"},
		"another value of a parameter":            {acl(`"Description":{"Ref":"Text"}`), acl(`"Description":{"Ref":"Text"}`), `{"Description":"old"}`, `{"Description":{"Ref":"Text"}}`, `{"Description":"old"}`, "", ""},
		"a parameter with the same value":         {acl(`"Description":"new"`), acl(`"Description":{"Ref":"Text"}`), "", "", "", "", ""},
		"another branch of a condition":           {acl(`"Rules":[{"Fn::If":["Old",{"Priority":1},{"Ref":"AWS::NoValue"}]}],"Description":{"Fn::If":["Old",{"Ref":"AWS::NoValue"},"b"]}`), acl(`"Rules":[]`), `{"Rules":[{"Priority":1}]}`, `{"Rules":[]}`, `{"Rules":[{"Priority":1}]}`, "", ""},
		"a name from a parameter that changes":    {acl(`"Name":{"Ref":"Text"}`), acl(`"Name":{"Ref":"Text"},"Description":"b"`), "", "", "", "", ""},
		"a secret parameter":                      {acl(`"Description":{"Ref":"Secret"}`), acl(`"Description":{"Ref":"Secret"}`), "", "", "", "", ""},
		"a secret parameter next to a change":     {acl(`"Description":{"Ref":"Secret"}`), acl(`"Description":{"Ref":"Secret"},"N":1`), `{"Description":{"Ref":"Secret"}}`, `{"Description":{"Ref":"Secret"},"N":1}`, `{"Description":{"Ref":"Secret"}}`, "", ""},
		"a rule that ends with its set":           {acl(`"Rules":[{"Arn":{"Fn::GetAtt":["Ips","Arn"]}}]`, set), acl(`"Rules":[]`), `{"Rules":[{"Arn":"` + ips + `"}]}`, `{"Rules":[]}`, `{"Rules":[{"Arn":"` + ips + `"}]}`, "", ""},
		"a rule with a new set":                   {first, acl(`"Scope":"REGIONAL","Rules":[{"Arn":{"Fn::GetAtt":["Ips","Arn"]}}]`, set), `{"Description":"a","Scope":"REGIONAL"}`, `{"Rules":[{"Arn":{"Fn::GetAtt":["Ips","Arn"]}}]}`, `{"Description":"a"}`, `["Ips"]`, ""},
		"other resources in the text of a rule":   {acl(`"N":1`), acl(`"N":[{"Ref":"Topic"},{"Fn::Sub":"${Ips.Arn}/${AWS::Region}"},{"Fn::Sub":["${Own}",{"Own":1}]}]`, set+topic+`,"Own":{"Type":"AWS::SNS::Topic"}`), `{"N":1}`, `{"N":[{"Ref":"Topic"},{"Fn::Sub":"${Ips.Arn}/${AWS::Region}"},{"Fn::Sub":["${Own}",{"Own":1}]}]}`, `{"N":1}`, `["Ips","Topic"]`, ""},
		"a resource that it waits for":            {acl(`"N":1`), acl(`"N":{"Ref":"Topic"}`, set+topic, `,"DependsOn":"Ips"`), `{"N":1}`, `{"N":{"Ref":"Topic"}}`, `{"N":1}`, `["Ips","Topic"]`, ""},
		"resources that it waits for":             {acl(`"N":1`), acl(`"N":{"Ref":"Topic"}`, set+topic, `,"DependsOn":["Topic","Ips"]`), `{"N":1}`, `{"N":{"Ref":"Topic"}}`, `{"N":1}`, `["Topic","Ips"]`, ""},
		"the same name":                           {acl(`"N":1,"Name":"n"`), acl(`"N":2,"Name":"n"`), `{"N":1,"Name":"n"}`, `{"N":2}`, `{"N":1}`, "", ""},
		"a list without its conditional item":     {acl(`"Rules":[{"Fn::If":["Old",{"Ref":"AWS::NoValue"},{"Priority":1}]}]`), acl(`"Rules":[{"Priority":2}]`), `{"Rules":[]}`, `{"Rules":[{"Priority":2}]}`, `{"Rules":[]}`, "", ""},
		"attributes that only the emulator knows": {acl(`"N":[{"Fn::GetAtt":["Topic","Arn"]},{"Fn::GetAtt":["Ips","Id"]}]`, set+topic), acl(`"N":[{"Fn::GetAtt":["Topic","Arn"]},{"Fn::GetAtt":["Ips","Id"]}],"Description":"b"`, set+topic), `{"N":[{"Fn::GetAtt":["Topic","Arn"]},{"Fn::GetAtt":["Ips","Id"]}]}`, `{"Description":"b","N":[{"Fn::GetAtt":["Topic","Arn"]},{"Fn::GetAtt":["Ips","Id"]}]}`, `{"N":[{"Fn::GetAtt":["Topic","Arn"]},{"Fn::GetAtt":["Ips","Id"]}]}`, `["Ips","Topic"]`, ""},
		"a set in a text with its own names":      {acl(`"N":1`), acl(`"N":{"Fn::Sub":["${Own}${Ips.Arn}",{"Own":1}]}`, set+`,"Own":{"Type":"AWS::SNS::Topic"}`), `{"N":1}`, `{"N":{"Fn::Sub":["${Own}${Ips.Arn}",{"Own":1}]}}`, `{"N":1}`, `["Ips"]`, ""},
		"a resource that is gone":                 {acl(`"N":{"Ref":"Topic"}`, topic), acl(`"N":1`), "", "", "", "", "Acl: the emulator still reads the resource Topic for the first settings of this web ACL"},
	} {
		template, old := parse(t, test.next), parse(t, test.present)
		was, now := old.Values(map[string]string{"Text": "old"}, []string{"Secret"}), template.Values(map[string]string{"Text": "new"}, []string{"Secret"})
		changed, err := template.KeepWebACLs(now, was, func() (map[string]string, error) { return map[string]string{"Acl": "arn", "Ips": ips}, nil })
		if test.refusal != "" || err != nil {
			if err == nil || test.refusal == "" || !strings.HasPrefix(err.Error(), test.refusal) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		rendered, err := template.Render(Types, nil, changed, "topic", "s", "key")
		if err != nil {
			t.Fatal(err)
		}
		resources := fields(decoded(t, rendered)["Resources"])
		text := func(value any) string {
			if value == nil {
				return ""
			}
			data, _ := json.Marshal(value)
			return string(data)
		}
		native, depends := test.native, test.depends
		if native == "" { // The emulator gets what the template says.
			native = text(at(decoded(t, []byte(test.next)), "Resources", "Acl", "Properties"))
		}
		if got := text(at(resources["Acl"], "Properties")); got != native || text(at(resources["Acl"], "DependsOn")) != depends {
			t.Errorf("%s: the emulator gets %s after %v", name, got, at(resources["Acl"], "DependsOn"))
		}
		if wanted, before := text(at(resources["AclTenkaSettings"], "Properties", "Settings")), text(at(resources["AclTenkaSettings"], "Properties", "Before")); wanted != test.wanted || before != test.before {
			t.Errorf("%s: the helper gets %s after %s", name, wanted, before)
		}
		if test.native != "" && text(at(resources["AclTenkaSettings"], "Properties", "WebACLArn")) != `{"Fn::GetAtt":["Acl","Arn"]}` {
			t.Errorf("%s: the helper changes %v", name, at(resources["AclTenkaSettings"], "Properties", "WebACLArn"))
		}
	}
}

func TestAWebACLThatTheStackLacksNeedsNoHelper(t *testing.T) {
	const present, next = `{"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL","Condition":"C","Properties":{"Description":"a"}}}}`, `{"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL","Condition":"C","Properties":{"Description":"b"}}}}`
	for name, test := range map[string]struct {
		arns map[string]string
		err  error
		want []string
	}{
		"it is in the stack":          {map[string]string{"Acl": "arn"}, nil, []string{"Acl"}},
		"a condition has left it out": {map[string]string{}, nil, nil},
		"nobody knows":                {nil, errors.New("unknown"), nil},
	} {
		template := parse(t, next)
		changed, err := template.KeepWebACLs(template.Values(nil, nil), parse(t, present).Values(nil, nil), func() (map[string]string, error) { return test.arns, test.err })
		if !reflect.DeepEqual(changed, test.want) || !errors.Is(err, test.err) {
			t.Errorf("%s: %v, %v", name, changed, err)
		}
	}
}

// Without the helper, a web ACL would have settings that no template states.
func TestAWebACLWithAHelperStaysWithTenka(t *testing.T) {
	const acl, helper = `"Acl":{"Type":"AWS::WAFv2::WebACL"}`, `,"AclTenkaSettings":{"Type":"Custom::TenkaWebAclSettings","Properties":{"TenkaSeal":"s"}}`
	for name, test := range map[string]struct {
		present, next string
		selected      []string
		refusal       string
	}{
		"the owner stays":          {acl + helper, acl, []string{webACLType}, ""},
		"the owner changes":        {acl + helper, acl, nil, "Acl: tenka changed the settings of this web ACL"},
		"no helper":                {acl, acl, nil, ""},
		"no web ACL any more":      {acl + helper, `"T":{"Type":"AWS::SNS::Topic"}`, nil, ""},
		"a function that names it": {acl + helper, `"Fn::ForEach::Acls":["N",["Acl"],{}]`, []string{webACLType}, "the template generates resources with a function, and Acl could be one of them"},
	} {
		present, next := `{"Resources":{`+test.present+`}}`, parse(t, `{"Resources":{`+test.next+`}}`)
		err := next.Succeed([]byte(present), test.selected)
		if (err == nil) != (test.refusal == "") || err != nil && !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s: %v", name, err)
		}
		if managed := parse(t, present).Managed(); managed != strings.Contains(present, "TenkaSeal") {
			t.Errorf("%s: managed %t", name, managed)
		}
		if next.Succeeds() != (name != "no web ACL any more") {
			t.Errorf("%s: the update reads the present template: %t", name, next.Succeeds())
		}
	}
}
