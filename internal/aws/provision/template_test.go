package provision

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	insights = "arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy"
	layer    = "arn:aws:lambda:us-east-1:017000801446:layer:Tools:46"
)

func parse(t *testing.T, source string) *Template {
	t.Helper()
	template, err := Parse([]byte(source), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	return template
}

func decoded(t *testing.T, text []byte) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(text, &value); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return value
}

func at(value any, path ...string) any {
	for _, key := range path {
		value = fields(value)[key]
	}
	return value
}

func TestParseReadsJSONAndShortTagsAlike(t *testing.T) {
	want := `{"Resources":{"R":{"Type":"AWS::IAM::Role","Properties":{"A":{"Fn::GetAtt":["X","Y.Z"]},"B":{"Ref":"P"},"C":{"Fn::Sub":"${AWS::Region}-x"},"D":{"Fn::Join":["",["a",{"Ref":"P"}]]},"E":{"Condition":"K"},"Version":"2012-10-17","N":60,"F":1.5,"T":true,"Z":null,"S":"10"}}}}`
	yamlText := `
Resources:
  R:
    Type: AWS::IAM::Role
    Properties:
      A: !GetAtt X.Y.Z
      B: !Ref P
      C: !Sub "${AWS::Region}-x"
      D: !Join ["", [a, !Ref P]]
      E: !Condition K
      Version: 2012-10-17
      N: 60
      F: 1.5
      T: true
      Z: null
      S: "10"
`
	left, right := parse(t, want), parse(t, yamlText)
	if !reflect.DeepEqual(left.document, right.document) {
		t.Fatalf("JSON and YAML differ:\n%v\n%v", left.document, right.document)
	}
}

func TestParseRejects(t *testing.T) {
	for name, source := range map[string]string{
		"empty": "", "scalar": "text", "list": "- a", "no resources": `{"Outputs":{}}`, "resources list": `{"Resources":[]}`,
		"trailing data": `{"Resources":{}} x`, "broken": `{"Resources":`, "anchor": "Resources: &a\n  R: {Type: T}\nOther: *a",
		"duplicate key": "Resources:\n  R: {Type: A}\n  R: {Type: B}", "too large": `{"Resources":{"R":"` + strings.Repeat("x", maxSource) + `"}}`,
	} {
		if template, err := Parse([]byte(source), "us-east-1"); err == nil {
			t.Errorf("%s: accepted as %v", name, template.document)
		}
	}
}

// What follows a JSON object can make the text YAML, or two documents. Only a
// text that one reader reads to its end has a meaning.
func TestParseReadsTheWholeText(t *testing.T) {
	const source = `{"Resources":{"R":{"Type":"T","Properties":{"A":[1,true,null,"b/c"],"D":1.5}}}}`
	want := parse(t, source).document
	for name, text := range map[string]string{
		"a comment after JSON":         source + " # note\n",
		"a comment before JSON":        "# note\n" + source,
		"a line after JSON":            source + "\n",
		"the end of a document":        source + "\n...\n",
		"tabs and a comment":           strings.NewReplacer("{", "{\n\t", ":", ":\t").Replace(source) + " # note",
		"the start of the document":    "--- " + source,
		"a comment on the last braces": source[:len(source)-1] + " # }\n}",
	} {
		if got := parse(t, text).document; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v", name, got)
		}
	}
	// The owner of a stack can read some of these. Tenka cannot, and says so
	// instead of leaving the stack without what it needs.
	for name, text := range map[string]string{
		"two documents":                source + "\n---\nResources: {}\n",
		"a second document unread":     source + "\n---\n}\n",
		"two objects":                  source + " " + source,
		"text after the object":        source + " x",
		"another version of YAML":      "%YAML 1.2\n---\n" + source,
		"a control character":          source + " # \a\n",
		"an escape that only JSON has": strings.Replace(source, "b/c", `b\/c`, 1) + " # note",
		"half of a character":          `{"Resources":{},"Description":"\ud83d\ude00"} # note`,
		"an object without its end":    `{"Resources":`,
		"nothing but a comment":        "# note\n",
		"nothing":                      "",
		"a tab in place of a column":   "Resources:\n\tR: {Type: T}\n",
	} {
		if template, err := Parse([]byte(text), "us-east-1"); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v %v", name, template, err)
		}
	}
	// The emulator refuses these, too.
	for text, reason := range map[string]string{
		"text": "not an object", "5": "not an object", `"text"`: "not an object", "[]": "not an object", "- a": "not an object",
		"null": "no Resources", `{"Outputs":{}}`: "no Resources", `{"Resources":[]}`: "no Resources",
	} {
		if _, err := Parse([]byte(text), "us-east-1"); err == nil || errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", text, err)
		}
	}
}

// The JSON reader puts U+FFFD in the place of what is no character. The author
// can also mean that character, and an escape can stand for half of another one.
func TestATemplateKeepsEveryCharacter(t *testing.T) {
	const source = `{"Resources":{"%s":{"Type":"T","Properties":{"A":["%[1]s"]}}}}`
	for text, want := range map[string]string{
		"\\ufffd": "\ufffd", "\ufffd": "\ufffd", `\ud83d\ude80`: "🚀", `\uD83D\uDE80`: "🚀", "🚀": "🚀", `\ud83d\ude80\ud83d\ude80`: "🚀🚀",
		`\\ud800`: `\ud800`, `\\\ud83d\ude80`: `\🚀`, `\ud7ff\ue000`: "\ud7ff\ue000", `\/\"\n`: "/\"\n",
	} {
		template := parse(t, fmt.Sprintf(source, text))
		if at(template.resources, want, "Type") != "T" || !reflect.DeepEqual(at(template.resources, want, "Properties", "A"), []any{want}) {
			t.Errorf("%s became %v", text, template.resources)
		}
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if original, ok := Original(rendered, "key"); err != nil || !ok || string(original) != fmt.Sprintf(source, text) {
			t.Errorf("%s: the original is %s, %v", text, original, err)
		}
		// Both readers give one tree, also for a text that only one of them reads.
		left, err := Document(fmt.Appendf(nil, source, text))
		if err != nil {
			t.Fatal(text, err)
		}
		right, err := Document([]byte("# YAML\n" + fmt.Sprintf(source, strings.NewReplacer("\\", `\\`, `"`, `\"`, "\n", `\n`).Replace(want))))
		if err != nil || !sameTree(left, right) {
			t.Errorf("%s: another tree, %v", text, err)
		}
	}
	for _, text := range []string{`\ud800`, `\udc00`, `\uDFFF`, `\udc00\ud800`, `\ud83d\ud83d`, `\ud83d\u0041`, `\ud83d x\ude80`, `\ud83d\\ude80`, `\\\ud83d`, "\xff", "\xed\xa0\x80", "\xf0\x9f\x9a"} {
		for name, source := range map[string]string{"a value": `{"Resources":{},"Description":"%s"}`, "a name": `{"Resources":{"%s":{"Type":"T"}}}`} {
			if template, err := Parse(fmt.Appendf(nil, source, text), "us-east-1"); !errors.Is(err, ErrUnsupported) {
				t.Errorf("%q in %s: %v %v", text, name, template, err)
			}
			if _, err := Document(fmt.Appendf(nil, source, text)); !errors.Is(err, ErrUnsupported) {
				t.Errorf("%q in %s gave a tree: %v", text, name, err)
			}
		}
	}
}

func TestDocumentReadsJSONAsYAML(t *testing.T) {
	const source = `{"a":[1,-0,1.50,1e5,true,false,null,"","null","1",{}],"b":{"c":[],"b":{"a":"x"},"b":2},"012":"y"}`
	left, err := Document([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	right, err := Document([]byte(source + " # YAML"))
	if err != nil || !sameTree(left, right) {
		text, _ := yaml.Marshal(left)
		t.Errorf("another tree: %s, %v", text, err)
	}
}

func sameTree(left, right *yaml.Node) bool {
	return left.Kind == right.Kind && left.Tag == right.Tag && left.Value == right.Value && left.Style == right.Style && slices.EqualFunc(left.Content, right.Content, sameTree)
}

func TestParseReportsDuplicateKeys(t *testing.T) {
	for source, duplicate := range map[string]bool{
		`{"Resources":{},"Resources":{}}`:                         true,
		`{"Resources":{"R":{"P":[1,{"a":1,"\u0061":2}]}}}`:        true,
		"Resources:\n  R: {Type: A}\n  R: {Type: B}":              true,
		`{"Resources":{},"Resources":{}} # note`:                  true,
		`{"Resources":{"A":{"x":1},"B":{"x":[{"x":1},{"x":2}]}}}`: false,
	} {
		if _, err := Parse([]byte(source), "us-east-1"); errors.Is(err, ErrDuplicate) != duplicate || err != nil && !duplicate {
			t.Errorf("%s: %v", source, err)
		}
	}
}

func TestExternalFindsConstantARNsOfSelectedTypes(t *testing.T) {
	template := parse(t, `{"Resources":{
	 "Join":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":[{"Fn::Join":["",["arn:",{"Ref":"AWS::Partition"},":iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy"]]},{"Ref":"Own"},{"Fn::Join":["",["arn:",{"Ref":"Own"}]]}]}},
	 "Sub":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":[{"Fn::Sub":"arn:${AWS::Partition}:iam::aws:policy/Sub"},{"Fn::Sub":"arn:${Own}:iam::aws:policy/No"},{"Fn::Sub":"arn:aws:iam::aws:policy/${Name}"},{"Fn::Join":["",["arn:aws:iam::aws:policy/",{"Ref":"Name"}]]},{"Fn::Select":[0,["arn:aws:iam::aws:policy/Chosen"]]},"arn:aws:iam::123456789012:policy/Customer"]}},
	 "If":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":{"Fn::If":["C",["arn:aws:iam::aws:policy/Then"],{"Ref":"AWS::NoValue"}]}}},
	 "Fn":{"Type":"AWS::Lambda::Function","Properties":{"Layers":[{"Fn::Sub":"arn:aws:lambda:${AWS::Region}:017000801446:layer:Tools:46"},{"Ref":"OwnLayer"}]}},
	 "Other":{"Type":"AWS::IAM::ManagedPolicy","Properties":{"ManagedPolicyArns":["arn:aws:iam::aws:policy/Ignored"]}},
	 "None":{"Type":"AWS::Lambda::Function"}}}`)
	if got, want := template.External([]string{roleType}), []string{insights, "arn:aws:iam::aws:policy/Sub", "arn:aws:iam::aws:policy/Then"}; !reflect.DeepEqual(got, want) {
		t.Errorf("roles: %v, want %v", got, want)
	}
	if got, want := template.External([]string{functionType}), []string{layer}; !reflect.DeepEqual(got, want) {
		t.Errorf("functions: %v, want %v", got, want)
	}
	if got := template.External([]string{poolType}); len(got) != 0 {
		t.Errorf("pools have no external ARN: %v", got)
	}
}

// Fn::Sub names a value of its own map, or a pseudo parameter.
func TestExternalReadsTheMapOfASub(t *testing.T) {
	const policy, tools = "arn:aws:iam::aws:policy/", "arn:aws:lambda:us-east-1:017000801446:layer:Tools:"
	role := func(value string) string {
		return `{"Resources":{"R":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":[` + value + `]}}}}`
	}
	function := func(value string) string {
		return `{"Resources":{"R":{"Type":"AWS::Lambda::Function","Properties":{"Layers":[` + value + `]}}}}`
	}
	for source, want := range map[string]string{
		role(`{"Fn::Sub":["arn:${AWS::Partition}:iam::aws:policy/${Name}",{"Name":"A"}]}`):                                                                                             policy + "A",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}${A}/${B}",{"A":{"Ref":"AWS::Region"},"B":{"Fn::Sub":["${C}",{"C":"c"}]}}]}`):                                                   policy + "us-east-1us-east-1/c",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/A",{}]}`):                                                                                                                           policy + "A",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}",{"A":"a","B":{"Ref":"Own"}}]}`):                                                                                               policy + "a",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${AWS::Region}",{"AWS::Region":"mine"}]}`):                                                                                          policy + "mine",
		role(`{"Fn::Join":["/",["arn:aws:iam::aws:policy",{"Fn::Sub":["${A}",{"A":"a"}]}]]}`):                                                                                          policy + "a",
		role(`{"Fn::If":["C",{"Fn::Sub":["arn:aws:iam::aws:policy/${A}",{"A":"a"}]},{"Ref":"AWS::NoValue"}]}`):                                                                         policy + "a",
		function(`{"Fn::Sub":["arn:aws:lambda:${AWS::Region}:017000801446:layer:${N}:${V}",{"N":"Tools","V":46}]}`):                                                                    tools + "46",
		function(`{"Fn::Join":[":",["arn:aws:lambda",{"Ref":"AWS::Region"},"017000801446:layer:Tools",46]]}`):                                                                          tools + "46",
		"Resources:\n  R:\n    Type: AWS::Lambda::Function\n    Properties:\n      Layers:\n        - !Sub ['arn:aws:lambda:${AWS::Region}:017000801446:layer:Tools:${V}', {V: 46}]\n": tools + "46",
		"Resources:\n  R:\n    Type: AWS::IAM::Role\n    Properties:\n      ManagedPolicyArns: [!Sub ['arn:aws:iam::aws:policy/${Name}', {Name: A}]]\n":                                policy + "A",
		// The value is text of its own, so CloudFormation reads no name in it.
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}",{"A":"${AWS::Region}"}]}`): policy + "${AWS::Region}",
		// These depend on the stack, or are no call that CloudFormation knows.
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}",{"A":{"Ref":"Own"}}]}`):                            "",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}/${Own}",{"A":"a"}]}`):                               "",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${A}",{"A":{"Fn::If":["C","a","b"]}}]}`):                 "",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/${!A}",{"A":"a"}]}`):                                     "",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/A","x"]}`):                                               "",
		role(`{"Fn::Sub":["arn:aws:iam::aws:policy/A"]}`):                                                   "",
		role(`{"Fn::Sub":[{"Ref":"Own"},{}]}`):                                                              "",
		function(`{"Fn::Sub":["arn:aws:lambda:${AWS::Region}:017000801446:layer:Tools:${V}",{"V":46.50}]}`): "",
	} {
		template := parse(t, source)
		var wanted []string
		if want != "" {
			wanted = []string{want}
		}
		if got := template.External(Types); !slices.Equal(got, wanted) {
			t.Errorf("%s: found %q", source, got)
		}
		rendered, err := template.Render(Types, Replacements{want: "local"}, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		got, before := at(decoded(t, rendered), "Resources"), any(parse(t, source).resources)
		if text, _ := json.Marshal(got); strings.Contains(string(text), `"local"`) != (want != "") || want == "" && !reflect.DeepEqual(numbers(got), numbers(before)) {
			t.Errorf("%s: sent %s", source, text)
		}
	}
}

// Each level of a nested Fn::Sub can repeat the text of the next one, so a small
// template can stand for a text without a practical end.
func TestExternalBoundsTheTextOfACall(t *testing.T) {
	const policy = "arn:aws:iam::aws:policy/"
	nested := func(depth int, text string) string {
		value := `"` + text + `"`
		for range depth {
			value = `{"Fn::Sub":["${A}${A}",{"A":` + value + `}]}`
		}
		return `{"Fn::Sub":["` + policy + `x${A}",{"A":` + value + `}]}`
	}
	join := func(separator string, parts int) string {
		return `{"Fn::Join":["` + separator + `",["` + policy + `"` + strings.Repeat(`,"x"`, parts) + `]]}`
	}
	long := strings.Repeat("x", maxConstant-len(policy))
	for name, test := range map[string]struct{ value, want string }{
		"short":                          {nested(3, "y"), policy + "x" + strings.Repeat("y", 8)},
		"twice as long at each level":    {nested(20, "y"), ""},
		"empty at each level":            {nested(60, ""), policy + "x"},
		"text of the greatest length":    {`{"Fn::Sub":["` + policy + `${A}",{"A":"` + long + `"}]}`, policy + long},
		"one character more":             {`{"Fn::Sub":["` + policy + `x${A}",{"A":"` + long + `"}]}`, ""},
		"a list of the greatest length":  {`{"Fn::Join":["",["` + policy + `","` + long + `"]]}`, policy + long},
		"a separator at the limit":       {`{"Fn::Join":["/",["arn:aws:iam::aws:policy","` + long + `"]]}`, policy + long},
		"a list with one character more": {`{"Fn::Join":["x",["` + policy + `","` + long + `"]]}`, ""},
		"a separator that repeats":       {join(strings.Repeat("s", 500), 500), ""},
	} {
		template := parse(t, `{"Resources":{"R":{"Type":"AWS::IAM::Role","Properties":{"ManagedPolicyArns":[`+test.value+`]}}}}`)
		found := make(chan []string, 1)
		go func() { found <- template.External(Types) }()
		var want []string
		if test.want != "" {
			want = []string{test.want}
		}
		select {
		case got := <-found:
			if !slices.Equal(got, want) {
				t.Errorf("%s: found %d ARNs, %.80q", name, len(got), got)
			}
		case <-time.After(20 * time.Second):
			t.Errorf("%s: no end", name)
		}
	}
}

// numbers gives the numbers of a parsed template the form that a test decodes.
func numbers(value any) any {
	text, _ := json.Marshal(value)
	var result any
	_ = json.Unmarshal(text, &result)
	return result
}

func TestAdaptWritesProviderDetailsAsText(t *testing.T) {
	const source = `{"Resources":{"P":{"Type":"AWS::Cognito::UserPoolIdentityProvider","Properties":{"UserPoolId":{"Ref":"U"},"AttributeMapping":{"x":true},
	 "ProviderDetails":{"IDPSignout":true,"IDPInit":false,"n":1.50,"url":"https://x","ref":{"Ref":"R"},"if":{"Fn::If":["C",true,{"Fn::If":["D","t",2]}]},"join":{"Fn::Join":["",["a",1]]},"short":{"Fn::If":["C",true]},"both":{"Fn::If":["C",true,1],"Ref":"R"}}}},
	 "Other":{"Type":"AWS::Cognito::UserPoolClient","Properties":{"ProviderDetails":{"x":true}}}}}`
	template := parse(t, source)
	if template.Adapt([]string{poolType}, nil) {
		t.Error("an unselected type changed")
	}
	if !template.Adapt(Types, nil) || template.Adapt(Types, nil) {
		t.Error("a change was not reported once")
	}
	rendered, err := template.Render(Types, nil, nil, "", "", "key")
	if err != nil {
		t.Fatal(err)
	}
	resources := decoded(t, rendered)["Resources"]
	want := map[string]any{"IDPSignout": "true", "IDPInit": "false", "n": "1.50", "url": "https://x", "ref": map[string]any{"Ref": "R"},
		"if": map[string]any{"Fn::If": []any{"C", "true", map[string]any{"Fn::If": []any{"D", "t", "2"}}}}, "join": map[string]any{"Fn::Join": []any{"", []any{"a", 1.0}}},
		// The emulator reports a malformed function.
		"short": map[string]any{"Fn::If": []any{"C", true}}, "both": map[string]any{"Fn::If": []any{"C", true, 1.0}, "Ref": "R"}}
	if got := at(resources, "P", "Properties", "ProviderDetails"); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if at(resources, "P", "Properties", "AttributeMapping", "x") != true || at(resources, "Other", "Properties", "ProviderDetails", "x") != true {
		t.Error("unrelated values changed")
	}
}

func TestAdaptReadsBothBranchesOfProviderDetails(t *testing.T) {
	want := map[string]any{"Fn::If": []any{"UseA", map[string]any{"IDPInit": "true"}, map[string]any{"Fn::If": []any{"UseB", map[string]any{"IDPInit": "false", "ref": map[string]any{"Ref": "R"}}, map[string]any{"Ref": "AWS::NoValue"}}}}}
	for name, source := range map[string]string{
		"JSON": `{"Resources":{"P":{"Type":"AWS::Cognito::UserPoolIdentityProvider","Properties":{"ProviderDetails":{"Fn::If":["UseA",{"IDPInit":true},{"Fn::If":["UseB",{"IDPInit":false,"ref":{"Ref":"R"}},{"Ref":"AWS::NoValue"}]}]}}}}}`,
		"YAML": "Resources:\n  P:\n    Type: AWS::Cognito::UserPoolIdentityProvider\n    Properties:\n      ProviderDetails: !If [UseA, {IDPInit: true}, !If [UseB, {IDPInit: false, ref: !Ref R}, !Ref AWS::NoValue]]\n",
	} {
		template := parse(t, source)
		if !template.Adapt(Types, nil) {
			t.Errorf("%s: no change", name)
		}
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		if got := at(decoded(t, rendered)["Resources"], "P", "Properties", "ProviderDetails"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestHelperNamesAreFree(t *testing.T) {
	pool := func(id, parameters string) string {
		return `{"Parameters":{` + parameters + `},"Resources":{"` + id + `":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]}}}}`
	}
	target := `{"Parameters":{"TTenkaTags":{"Type":"String"}},"Resources":{"T":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"Tags":[{"Key":"a","Value":"b"}]}}}}`
	longest := strings.Repeat("P", maxLogicalID-len(MFASuffix))
	for source, reason := range map[string]string{
		pool("P", ``): "",
		pool("P", `"PTenkaMfa":{"Type":"String"}`): "is reserved",
		target:                "is reserved",
		pool(longest, ``):     "",
		pool(longest+"P", ``): "more than 255 characters",
	} {
		_, err := parse(t, source).Custom(Types)
		if (err == nil) != (reason == "") || err != nil && !strings.Contains(err.Error(), reason) {
			t.Errorf("%.90s: %v", source, err)
		}
	}
}

func TestCustomFindsSoftwareTokenPools(t *testing.T) {
	pool := func(properties string) string {
		return `{"Resources":{"P":{"Type":"AWS::Cognito::UserPool","Properties":{` + properties + `}}}}`
	}
	for name, test := range map[string]struct {
		source string
		pools  []string
		fails  bool
	}{
		"software token":    {pool(`"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), []string{"P"}, false},
		"sms":               {pool(`"MfaConfiguration":"ON","EnabledMfas":["SMS_MFA"]`), nil, false},
		"both":              {pool(`"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA","SMS_MFA"]`), nil, false},
		"none":              {pool(`"MfaConfiguration":"OFF"`), nil, false},
		"empty":             {pool(`"EnabledMfas":[]`), nil, false},
		"no mode":           {pool(`"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), nil, true},
		"perhaps no mode":   {pool(`"MfaConfiguration":{"Fn::If":["C","ON",{"Ref":"AWS::NoValue"}]},"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), nil, true},
		"computed mode":     {pool(`"MfaConfiguration":{"Fn::If":["C","ON","OPTIONAL"]},"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), []string{"P"}, false},
		"no value":          {pool(`"MfaConfiguration":"OFF","EnabledMfas":{"Ref":"AWS::NoValue"}`), nil, false},
		"computed list":     {pool(`"MfaConfiguration":"ON","EnabledMfas":{"Ref":"L"}`), nil, true},
		"computed name":     {pool(`"MfaConfiguration":"ON","EnabledMfas":[{"Ref":"L"}]`), nil, true},
		"taken logical ID":  {`{"Resources":{"PTenkaMfa":{"Type":"X"},"P":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]}}}}`, nil, true},
		"no properties":     {`{"Resources":{"P":{"Type":"AWS::Cognito::UserPool"}}}`, nil, false},
		"another pool type": {`{"Resources":{"P":{"Type":"AWS::Cognito::IdentityPool","Properties":{"EnabledMfas":"x"}}}}`, nil, false},
	} {
		pools, err := parse(t, test.source).Custom(Types)
		if !reflect.DeepEqual(pools, test.pools) || (err != nil) != test.fails {
			t.Errorf("%s: %v, %v", name, pools, err)
		}
	}
	if pools, err := parse(t, pool(`"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`)).Custom([]string{roleType}); pools != nil || err != nil {
		t.Errorf("an unselected type was read: %v, %v", pools, err)
	}
}

func TestRenderChangesOnlyWhatIsMissing(t *testing.T) {
	source := `{ "Description" : "keep my spacing",
	"Metadata":{"Mine":1},
	"Resources":{
	 "Role":{"Type":"AWS::IAM::Role","Metadata":{"k":"v"},"Properties":{"ManagedPolicyArns":["` + insights + `","arn:aws:iam::aws:policy/Known"]}},
	 "Fn":{"Type":"AWS::Lambda::Function","Properties":{"Layers":["` + layer + `"],"Timeout":60}},
	 "Pool":{"Type":"AWS::Cognito::UserPool","Condition":"Wanted","Properties":{"UserPoolName":"n","MfaConfiguration":{"Ref":"Mode"},"EnabledMfas":["SOFTWARE_TOKEN_MFA"]}}}}`
	template := parse(t, source)
	pools, err := template.Custom(Types)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := template.Render(Types, Replacements{insights: "local-policy", layer: "local-layer"}, pools, "topic", "s", "key")
	if err != nil {
		t.Fatal(err)
	}
	got := decoded(t, rendered)
	for _, check := range []struct {
		value, want any
	}{
		{at(got, "Resources", "Role", "Properties", "ManagedPolicyArns"), []any{"local-policy", "arn:aws:iam::aws:policy/Known"}},
		{at(got, "Resources", "Role", "Metadata"), map[string]any{"k": "v"}},
		{at(got, "Resources", "Fn", "Properties"), map[string]any{"Layers": []any{"local-layer"}, "Timeout": 60.0}},
		{at(got, "Resources", "Pool", "Properties"), map[string]any{"UserPoolName": "n"}},
		{at(got, "Resources", "PoolTenkaMfa"), map[string]any{"Type": MFAType, "Condition": "Wanted", "Properties": map[string]any{
			"ServiceToken": "topic", "UserPoolId": map[string]any{"Ref": "Pool"}, "MfaConfiguration": map[string]any{"Ref": "Mode"}, "Pool": map[string]any{"UserPoolName": "n"}, "TenkaSeal": RequestSeal("key", "s", MFAType, "PoolTenkaMfa")}}},
		{at(got, "Metadata", "Mine"), 1.0},
	} {
		if !reflect.DeepEqual(check.value, check.want) {
			t.Errorf("got %v, want %v", check.value, check.want)
		}
	}
	if original, ok := Original(rendered, "key"); !ok || string(original) != source {
		t.Errorf("original text was not kept: %v %s", ok, original)
	}
}

func TestARequestNeedsTheSealOfItsResource(t *testing.T) {
	const arn = "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1"
	seal := RequestSeal("key", "s", MFAType, "Pool")
	properties := func(seal string) []byte { return []byte(`{"UserPoolId":"p","TenkaSeal":"` + seal + `"}`) }
	if !Sealed(properties(seal), RequestSeal("key", arn, MFAType, "Pool")) {
		t.Error("the name and the ARN of one stack have different seals")
	}
	for name, other := range map[string]string{
		"another key":      RequestSeal("other", "s", MFAType, "Pool"),
		"another stack":    RequestSeal("key", strings.Replace(arn, "/s/", "/t/", 1), MFAType, "Pool"),
		"another type":     RequestSeal("key", "s", TagsType, "Pool"),
		"another resource": RequestSeal("key", "s", MFAType, "Poo"),
	} {
		if Sealed(properties(seal), other) {
			t.Errorf("%s has the same seal", name)
		}
	}
	for _, unsealed := range []string{``, `"x"`, `{}`, `{"TenkaSeal":""}`, `{"TenkaSeal":1}`} {
		if Sealed([]byte(unsealed), seal) {
			t.Errorf("%s is sealed", unsealed)
		}
	}
}

func TestOriginalNeedsTheSealOfTheWholeTemplate(t *testing.T) {
	const source = `{"Metadata":{"Text":"<&> \u2028 é"},"Resources":{"Fn":{"Type":"AWS::Lambda::Function","Properties":{"Timeout":6e1,"Size":12345678901234567890}}}}`
	rendered, err := parse(t, source).Render(Types, nil, nil, "", "", "key")
	if err != nil {
		t.Fatal(err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, rendered, "", "  "); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(rendered), indented.String()} {
		if original, ok := Original([]byte(text), "key"); !ok || string(original) != source {
			t.Errorf("%s: %v %s", text, ok, original)
		}
	}
	text := string(rendered)
	for name, forged := range map[string]string{
		"nothing":            "",
		"text":               "text",
		"no metadata":        `{"Resources":{}}`,
		"a wrong type":       `{"Metadata":{"TenkaProvisioning":"x"}}`,
		"no seal":            `{"Metadata":{"TenkaProvisioning":{"Source":"H4sIAAAAAAAA/ytJLS4BAAx+f9gEAAAA"}}}`,
		"another resource":   strings.Replace(text, "AWS::Lambda::Function", "AWS::IAM::Role", 1),
		"another number":     strings.Replace(text, "6e1", "61", 1),
		"another name":       strings.Replace(text, `"Metadata"`, `"metadata"`, 1),
		"one more resource":  strings.Replace(text, `"Resources":{`, `"Resources":{"Admin":{"Type":"AWS::IAM::Role"},`, 1),
		"a repeated section": strings.Replace(text, `"Resources":{`, `"Resources":{"Admin":{"Type":"AWS::IAM::Role"}},"Resources":{`, 1),
	} {
		if name != "nothing" && forged == text {
			t.Errorf("%s: the template did not change", name)
		}
		if original, ok := Original([]byte(forged), "key"); ok {
			t.Errorf("%s: returned %q", name, original)
		}
	}
	if original, ok := Original(rendered, "other"); ok {
		t.Errorf("another key: returned %q", original)
	}
}

// GetTemplate has a question mark in the place of every character that is not
// ASCII.
func TestAPreparedTemplateIsASCII(t *testing.T) {
	const text = "警告 é \u2028 😀 ? \\u00e9"
	source, err := json.Marshal(map[string]any{"Description": text, "Resources": map[string]any{"名前": map[string]any{"Type": "AWS::Lambda::Function", "Properties": map[string]any{"Description": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := parse(t, string(source)).Render(Types, nil, nil, "", "", "key")
	if err != nil {
		t.Fatal(err)
	}
	if at := bytes.IndexFunc(rendered, func(char rune) bool { return char > 126 }); at >= 0 {
		t.Fatalf("not ASCII at %d: %s", at, rendered)
	}
	if original, ok := Original(rendered, "key"); !ok || string(original) != string(source) {
		t.Errorf("the original: %v %s", ok, original)
	}
	document, err := decode(rendered)
	if err != nil {
		t.Fatal(err)
	}
	if got := fields(fields(fields(document["Resources"])["名前"])["Properties"])["Description"]; got != text || document["Description"] != text {
		t.Errorf("the values: %q %q", got, document["Description"])
	}
}

func TestCheckMetadataRefusesWhatRenderWouldReplace(t *testing.T) {
	for source, reason := range map[string]string{
		`{"Resources":{}}`:                                     "",
		`{"Metadata":{"Mine":1},"Resources":{}}`:               "",
		`{"Metadata":{"TenkaProvisioning":{}},"Resources":{}}`: "reserved",
		`{"Metadata":[1],"Resources":{}}`:                      "must be an object",
		`{"Metadata":null,"Resources":{}}`:                     "must be an object",
		"Metadata: text\nResources: {}\n":                      "must be an object",
		"Metadata:\nResources: {}\n":                           "must be an object",
	} {
		err := parse(t, source).CheckMetadata()
		if (err == nil) != (reason == "") || err != nil && !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", source, err)
		}
	}
}

// An update takes a pool or a deployment over from the template that the stack
// has now.
func TestSucceedKeepsWhatTheEarlierTemplateSet(t *testing.T) {
	resources := func(list ...string) string { return `{"Resources":{` + strings.Join(list, ",") + `}}` }
	pool := func(properties string) string {
		return `"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{` + properties + `}}`
	}
	deploy := func(more string) string {
		return `"Fn":{"Type":"AWS::Lambda::Function"},"Deploy":{"Type":"Custom::CDKBucketDeployment","Properties":{"ServiceToken":{"Fn::GetAtt":["Fn","Arn"]}` + more + `}}`
	}
	const required, computed = `"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]`, `"MfaConfiguration":{"Ref":"Mode"},"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`
	const deletes, lost, moved = `,"RetainOnDelete":false`, "no longer states the MFA policy", "changes its owner"
	others := []string{roleType}
	prepared := func(source string) string {
		template := parse(t, source)
		custom, err := template.Custom(Types)
		if err != nil {
			t.Fatal(err)
		}
		rendered, err := template.Render(Types, nil, custom, "topic", "s", "key")
		if err != nil || !parse(t, string(rendered)).Managed() || parse(t, source).Managed() {
			t.Fatalf("%v: %s", err, rendered)
		}
		return string(rendered)
	}
	for name, test := range map[string]struct {
		present, next string
		selected      []string
		mode          any
		refusal       string
	}{
		"MFA left out":                     {prepared(resources(pool(required))), resources(pool(`"UserPoolName":"n"`)), Types, "ON", ""},
		"every property left out":          {prepared(resources(pool(required))), resources(`"Pool":{"Type":"AWS::Cognito::UserPool"}`), Types, "ON", ""},
		"MFA set to no value":              {prepared(resources(pool(required))), resources(pool(`"MfaConfiguration":{"Ref":"AWS::NoValue"},"EnabledMfas":{"Ref":"AWS::NoValue"}`)), Types, "ON", ""},
		"MFA ended":                        {prepared(resources(pool(required))), resources(pool(`"MfaConfiguration":"OFF"`)), Types, "OFF", ""},
		"MFA ended under another policy":   {prepared(resources(pool(required))), resources(pool(`"MfaConfiguration":"OFF"`)), others, "OFF", ""},
		"MFA left out under another":       {prepared(resources(pool(required))), resources(pool("")), others, nil, lost},
		"computed MFA left out":            {prepared(resources(pool(computed))), resources(pool("")), Types, nil, lost},
		"invalid properties":               {prepared(resources(pool(required))), resources(`"Pool":{"Type":"AWS::Cognito::UserPool","Properties":"x"}`), Types, nil, ""},
		"never MFA":                        {resources(pool("")), resources(pool("")), others, nil, ""},
		"a new pool":                       {prepared(resources(strings.Replace(pool(required), "Pool", "Old", 1))), resources(pool("")), Types, nil, ""},
		"a resource of another type":       {prepared(resources(pool(required))), resources(`"Pool":{"Type":"AWS::SNS::Topic"}`), others, nil, ""},
		"unreadable, a pool":               {"Resources: &a {}", resources(pool("")), others, nil, ""},
		"to Tenka":                         {resources(deploy("")), resources(deploy(`,"RetainOnDelete":"true"`)), Types, nil, ""},
		"to Tenka, with booleans":          {resources(deploy(`,"RetainOnDelete":true`)), resources(deploy(`,"RetainOnDelete":true`)), Types, nil, ""},
		"to Tenka, the old one says True":  {resources(deploy(`,"RetainOnDelete":"True"`)), resources(deploy("")), Types, nil, moved},
		"to Tenka, the new one says True":  {resources(deploy("")), resources(deploy(`,"RetainOnDelete":"True"`)), Types, nil, moved},
		"to the emulator, one says True":   {prepared(resources(deploy(""))), resources(deploy(`,"RetainOnDelete":"True"`)), others, nil, moved},
		"to Tenka, the old one deletes":    {resources(deploy(deletes)), resources(deploy("")), Types, nil, moved},
		"to Tenka, the new one deletes":    {resources(deploy("")), resources(deploy(deletes)), Types, nil, moved},
		"to Tenka, computed":               {resources(deploy(`,"RetainOnDelete":{"Ref":"Keep"}`)), resources(deploy("")), Types, nil, moved},
		"to the emulator":                  {prepared(resources(deploy(""))), resources(deploy("")), others, nil, ""},
		"to the emulator, the old deletes": {prepared(resources(deploy(deletes))), resources(deploy("")), others, nil, moved},
		"to the emulator, the new deletes": {prepared(resources(deploy(""))), resources(deploy(deletes)), others, nil, moved},
		"Tenka again":                      {prepared(resources(deploy(deletes))), resources(deploy(deletes)), Types, nil, ""},
		"the emulator again":               {resources(deploy(deletes)), resources(deploy(deletes)), others, nil, ""},
		"a new deployment":                 {resources(pool("")), resources(deploy(deletes)), Types, nil, ""},
		"unreadable, a deployment":         {"Resources: &a {}", resources(deploy("")), Types, nil, "cannot read the present template"},
		"unreadable, the emulator again":   {"Resources: &a {}", resources(deploy(deletes)), others, nil, ""},
	} {
		template := parse(t, test.next)
		err := template.Succeed([]byte(test.present), test.selected)
		if (err == nil) != (test.refusal == "") || err != nil && !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s: %v", name, err)
		}
		if got := at(template.resources, "Pool", "Properties", "MfaConfiguration"); err == nil && test.mode != nil && got != test.mode {
			t.Errorf("%s: mode %v", name, got)
		} else if test.mode == nil && got != nil {
			t.Errorf("%s: gained the mode %v", name, got)
		}
	}
	// What a template states about the policy of a pool that Tenka prepared. A
	// setting that a condition can leave out would reset the policy.
	const none, factors = `{"Ref":"AWS::NoValue"}`, `["SOFTWARE_TOKEN_MFA"]`
	either := func(values ...string) string { return `{"Fn::If":["C",` + strings.Join(values, ",") + `]}` }
	for name, test := range map[string]struct{ mode, factors, refused string }{
		"both stated":                           {`"ON"`, factors, ""},
		"another factor":                        {`"ON"`, `["SMS_MFA"]`, ""},
		"a mode under a condition":              {either(`"OFF"`, `"ON"`), factors, ""},
		"a mode of a parameter":                 {`{"Ref":"Mode"}`, factors, ""},
		"the end":                               {`"OFF"`, "", ""},
		"the end, with conditional factors":     {`"OFF"`, either(factors, none), ""},
		"no value in both branches":             {either(none, none), either(none, either(none, none)), ""},
		"OFF or nothing":                        {either(`"OFF"`, none), "", "MfaConfiguration"},
		"nothing or ON":                         {either(none, `"ON"`), factors, "MfaConfiguration"},
		"nothing in an inner condition":         {either(`"ON"`, either(`"OFF"`, none)), factors, "MfaConfiguration"},
		"nothing in the argument of a function": {`{"Fn::FindInMap":["M","K","V",{"DefaultValue":` + none + `}]}`, factors, "MfaConfiguration"},
		"an empty mode":                         {either(`"ON"`, `""`), factors, "MfaConfiguration"},
		"null":                                  {either(`"ON"`, `null`), factors, "MfaConfiguration"},
		"no mode":                               {"", factors, "MfaConfiguration"},
		"factors under a condition":             {`"ON"`, either(factors, none), "EnabledMfas"},
		"a factor under a condition":            {`"ON"`, `[` + either(`"SOFTWARE_TOKEN_MFA"`, none) + `]`, "EnabledMfas"},
		"no factor":                             {`"ON"`, `[]`, "EnabledMfas"},
		"no factors":                            {`"ON"`, "", "EnabledMfas"},
		"both under a condition":                {either(`"ON"`, none), either(factors, none), "MfaConfiguration"},
	} {
		stated := []string{`"UserPoolName":"n"`}
		if test.mode != "" {
			stated = append(stated, `"MfaConfiguration":`+test.mode)
		}
		if test.factors != "" {
			stated = append(stated, `"EnabledMfas":`+test.factors)
		}
		source := resources(pool(strings.Join(stated, ",")))
		absent := strings.HasPrefix(name, "no value")
		for policy, selected := range map[string][]string{"the same policy": Types, "another policy": others, "no policy": nil} {
			template, refused := parse(t, source), test.refused
			if absent && policy != "the same policy" {
				refused = "MfaConfiguration"
			}
			if template.Succeeds() != (refused != "" || absent) {
				t.Errorf("%s: wrong need for the present template", name)
			}
			err := template.Succeed([]byte(prepared(resources(pool(required)))), selected)
			if (err == nil) != (refused == "") || err != nil && (!strings.Contains(err.Error(), refused) || !strings.HasPrefix(err.Error(), "Pool: the template ")) {
				t.Errorf("%s under %s: %v", name, policy, err)
			}
			if err := parse(t, source).Succeed([]byte(resources(pool(""))), selected); err != nil {
				t.Errorf("%s, never prepared: %v", name, err)
			}
		}
	}
	// The names of generated resources are known only to the emulator.
	const generated = `"Fn::ForEach::Pools":["N",["Pool"],{"${N}":{"Type":"AWS::Cognito::UserPool"}}]`
	for name, test := range map[string]struct {
		present, next string
		refusal       string
	}{
		"a pool":                    {prepared(resources(pool(required))), resources(generated), "Pool could be one of them"},
		"a deployment":              {prepared(resources(deploy(""))), resources(generated), "Deploy could be one of them"},
		"a pool under its own name": {prepared(resources(pool(required))), resources(generated, pool(required)), ""},
		"nothing of Tenka":          {resources(pool("")), resources(generated), ""},
	} {
		template := parse(t, test.next)
		if err := template.Succeed([]byte(test.present), Types); !template.Succeeds() || (err == nil) != (test.refusal == "") || err != nil && !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s is generated: %v", name, err)
		}
	}
	for source, want := range map[string]bool{resources(pool("")): true, resources(deploy("")): true, resources(pool(required)): false, resources(`"T":{"Type":"AWS::SNS::Topic"}`): false} {
		if parse(t, source).Succeeds() != want {
			t.Errorf("%s: wrong need for the present template", source)
		}
	}
}

// A refusal names what the caller has to change.
func TestSucceedNamesWhatIsMissing(t *testing.T) {
	prepared := func(source string) []byte {
		template := parse(t, source)
		custom, err := template.Custom(Types)
		if err != nil {
			t.Fatal(err)
		}
		rendered, err := template.Render(Types, nil, custom, "topic", "s", "key")
		if err != nil {
			t.Fatal(err)
		}
		return rendered
	}
	pool := func(properties string) string {
		return `{"Resources":{"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{` + properties + `}}}}`
	}
	const none = `{"Ref":"AWS::NoValue"}`
	const generated = `"Fn::ForEach::Sites":["N",["Site"],{"${N}":{"Type":"AWS::SNS::Topic"}}]`
	// The ID of this deployment ends as the ID of an MFA helper does.
	const deployment = `{"Resources":{"Fn":{"Type":"AWS::Lambda::Function"},"SiteTenkaMfa":{"Type":"Custom::CDKBucketDeployment","Properties":{"ServiceToken":{"Fn::GetAtt":["Fn","Arn"]}}}}}`
	for name, test := range map[string]struct{ present, next, reason string }{
		"factors that a condition can leave out": {pool(`"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), pool(`"MfaConfiguration":"ON","EnabledMfas":{"Fn::If":["C",["SOFTWARE_TOKEN_MFA"],` + none + `]}`), "Pool: the template leaves out EnabledMfas of this user pool"},
		"a mode that a condition can leave out":  {pool(`"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), pool(`"MfaConfiguration":{"Fn::If":["C","ON",` + none + `]},"EnabledMfas":["SOFTWARE_TOKEN_MFA"]`), "Pool: the template leaves out MfaConfiguration of this user pool"},
		"a deployment named like a helper":       {deployment, `{"Resources":{"Site":{"Type":"AWS::SNS::Topic"},` + generated + `}}`, "and SiteTenkaMfa could be one of them"},
	} {
		if err := parse(t, test.next).Succeed(prepared(test.present), Types); err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNested(t *testing.T) {
	template := parse(t, `{"Resources":{"S":{"Type":"AWS::CloudFormation::Stack"},"R":{"Type":"AWS::IAM::Role"}}}`)
	if !template.Nested() {
		t.Error("a nested stack was not found")
	}
	if parse(t, `{"Resources":{"R":{"Type":"AWS::IAM::Role"}}}`).Nested() {
		t.Error("a plain template is not nested")
	}
}

func TestCustomResourcesOfTargetsAndDeployments(t *testing.T) {
	const function = `"Fn":{"Type":"AWS::Lambda::Function"}`
	target := func(more string) string {
		return `"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Condition":"Wanted","Properties":{"MaxCapacity":5` + more + `}}`
	}
	deploy := func(token string) string {
		return `"Deploy":{"Type":"Custom::CDKBucketDeployment","Properties":{"ServiceToken":` + token + `,"Prune":true}}`
	}
	template := parse(t, `{"Resources":{`+function+`,`+target(`,"Tags":[{"Key":"a","Value":{"Ref":"B"}}]`)+`,`+deploy(`{"Fn::GetAtt":["Fn","Arn"]}`)+`}}`)
	custom, err := template.Custom(Types)
	if err != nil || !slices.Equal(custom, []string{"Deploy", "Scale"}) {
		t.Fatalf("%q %v", custom, err)
	}
	rendered, err := template.Render(Types, nil, custom, "topic", "s", "key")
	if err != nil {
		t.Fatal(err)
	}
	got := decoded(t, rendered)
	for _, check := range []struct{ value, want any }{
		{at(got, "Resources", "Scale", "Properties"), map[string]any{"MaxCapacity": 5.0}},
		{at(got, "Resources", "ScaleTenkaTags"), map[string]any{"Type": TagsType, "Condition": "Wanted", "Properties": map[string]any{
			"ServiceToken": "topic", "Target": map[string]any{"Ref": "Scale"}, "Tags": []any{map[string]any{"Key": "a", "Value": map[string]any{"Ref": "B"}}}, "TenkaSeal": RequestSeal("key", "s", TagsType, "ScaleTenkaTags")}}},
		{at(got, "Resources", "Deploy"), map[string]any{"Type": DeploymentType, "Properties": map[string]any{
			"ServiceToken": "topic", "Prune": true, "TenkaFunction": map[string]any{"LogicalId": "Fn", "Name": map[string]any{"Ref": "Fn"}}, "TenkaSeal": RequestSeal("key", "s", DeploymentType, "Deploy")}}},
	} {
		if !reflect.DeepEqual(check.value, check.want) {
			t.Errorf("got %v, want %v", check.value, check.want)
		}
	}
	for name, test := range map[string]struct {
		resources string
		selected  []string
		want      []string
		refused   bool
	}{
		"text token":       {function + "," + deploy(`{"Fn::GetAtt":"Fn.Arn"}`), Types, []string{"Deploy"}, false},
		"no tags":          {target(""), Types, nil, false},
		"types of aws":     {deploy(`"arn"`) + "," + target(`,"Tags":[]`), []string{roleType}, nil, false},
		"taken ID":         {target(`,"Tags":[]`) + `,"ScaleTenkaTags":{"Type":"AWS::S3::Bucket"}`, Types, nil, true},
		"other function":   {deploy(`"arn:aws:lambda:us-east-1:000000000000:function:f"`), Types, nil, true},
		"other attribute":  {function + "," + deploy(`{"Fn::GetAtt":["Fn","Name"]}`), Types, nil, true},
		"another resource": {`"Fn":{"Type":"AWS::SNS::Topic"},` + deploy(`{"Fn::GetAtt":["Fn","Arn"]}`), Types, nil, true},
	} {
		custom, err := parse(t, `{"Resources":{`+test.resources+`}}`).Custom(test.selected)
		if (err != nil) != test.refused || !test.refused && !slices.Equal(custom, test.want) {
			t.Errorf("%s: %q %v", name, custom, err)
		}
	}
}

func TestAdaptNamesOriginAccessIdentities(t *testing.T) {
	const identity = `"Oai":{"Type":"AWS::CloudFront::CloudFrontOriginAccessIdentity"},"Other":{"Type":"AWS::S3::Bucket"}`
	policy := func(statements string) string {
		return `{"Resources":{` + identity + `,"P":{"Type":"AWS::S3::BucketPolicy","Properties":{"PolicyDocument":{"Statement":` + statements + `}}}}}`
	}
	user := func(value string) string { return `{"Principal":{"CanonicalUser":` + value + `}}` }
	arn := map[string]any{"Principal": map[string]any{"AWS": map[string]any{"Fn::Join": []any{"", []any{"arn:aws:iam::cloudfront:user/CloudFront Origin Access Identity ", map[string]any{"Ref": "Oai"}}}}}}
	deny := map[string]any{"Principal": map[string]any{"AWS": "*"}}
	for statements, want := range map[string]any{
		`[{"Principal":{"AWS":"*"}},` + user(`{"Fn::GetAtt":["Oai","S3CanonicalUserId"]}`) + `]`: []any{deny, arn},
		user(`{"Fn::GetAtt":"Oai.S3CanonicalUserId"}`):                                           arn,
		`[` + user(`"79a5"`) + `]`:                                                               nil,
		`[` + user(`{"Fn::GetAtt":["Other","S3CanonicalUserId"]}`) + `]`:                         nil,
		`[` + user(`{"Fn::GetAtt":["Oai","Id"]}`) + `]`:                                          nil,
		`[` + user(`{"Fn::GetAtt":["Oai"]}`) + `]`:                                               nil,
		`[{"Principal":{"AWS":"a","CanonicalUser":{"Fn::GetAtt":["Oai","S3CanonicalUserId"]}}}]`: nil,
		`[{"Principal":"*"},"text"]`:                                                             nil,
		`"text"`:                                                                                 nil,
	} {
		template := parse(t, policy(statements))
		if changed := template.Adapt(Types, nil); changed != (want != nil) {
			t.Errorf("%s: changed %v", statements, changed)
		}
		if want == nil {
			continue
		}
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		if got := at(decoded(t, rendered), "Resources", "P", "Properties", "PolicyDocument", "Statement"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v", statements, got)
		}
	}
	template := parse(t, policy(user(`{"Fn::GetAtt":["Oai","S3CanonicalUserId"]}`)))
	if template.Adapt([]string{roleType}, nil) {
		t.Error("changed a type of the emulator")
	}
}

func TestAdaptOpensThePathParametersOfARoute(t *testing.T) {
	permission := func(principal, source string) string {
		return `{"Resources":{"P":{"Type":"AWS::Lambda::Permission","Properties":{"Principal":` + principal + `,"SourceArn":` + source + `}}}}`
	}
	const gateway = `"apigateway.amazonaws.com"`
	join := func(path string) string {
		return `{"Fn::Join":["",["arn:",{"Ref":"AWS::Partition"},":execute-api:",{"Ref":"Api"},"` + path + `"]]}`
	}
	for source, want := range map[string]string{
		`"arn:aws:execute-api:us-east-1:1:api/*/*/items/{itemId}"`:          `"arn:aws:execute-api:us-east-1:1:api/*/*/items/*"`,
		join("/*/*/items/{itemId}/parts/{part}"):                            join("/*/*/items/*/parts/*"),
		join("/*/GET/{proxy+}"):                                             join("/*/GET/*"),
		`{"Fn::Sub":"arn:${AWS::Partition}:execute-api:${Api}/*/*/{a}{b}"}`: `{"Fn::Sub":"arn:${AWS::Partition}:execute-api:${Api}/*/*/**"}`,
		join("/*/*/items"):                                                  "",
		`{"Fn::Sub":"arn:${AWS::Partition}:execute-api:${Api}/*/*/items"}`:  "",
		`{"Ref":"Source"}`:                                                  "",
		`{"Fn::If":["{c}",` + join("/*/*/{id}") + `,{"Fn::Sub":["${A}/*/*/{id}",{"A":{"Ref":"{x}"},"B":"/{id}"}]}]}`: `{"Fn::If":["{c}",` + join("/*/*/*") + `,{"Fn::Sub":["${A}/*/*/*",{"A":{"Ref":"{x}"},"B":"/*"}]}]}`,
		// The braces of a dynamic reference and of the arguments of another function are no parameters.
		join("{{resolve:ssm:ApiId}}/*/*/items"):                              "",
		join("{{resolve:ssm:ApiId}}/*/*/{id}"):                               join("{{resolve:ssm:ApiId}}/*/*/*"),
		`{"Fn::Select":[0,{"Fn::Split":["{sep}",{"Ref":"Routes"}]}]}`:        "",
		`{"Fn::Join":["{sep}",["a",{"Fn::FindInMap":["{m}","{k}","{v}"]}]]}`: `{"Fn::Join":["*",["a",{"Fn::FindInMap":["{m}","{k}","{v}"]}]]}`,
		// The separator of a Fn::Join is text between two parts.
		`{"Fn::Join":["/{id}/",["arn:aws:execute-api:us-east-1:1:api/*/GET/users","details"]]}`: `{"Fn::Join":["/*/",["arn:aws:execute-api:us-east-1:1:api/*/GET/users","details"]]}`,
		`{"Fn::Join":["/{id}/",{"Fn::Split":["{sep}",{"Ref":"Routes"}]}]}`:                      `{"Fn::Join":["/*/",{"Fn::Split":["{sep}",{"Ref":"Routes"}]}]}`,
		`{"Fn::Join":["/{id}/",["arn:aws:execute-api:us-east-1:1:api/*/GET/users"]]}`:           "",
		`{"Fn::Join":["/${id}/",["a","{{resolve:ssm:ApiId}}"]]}`:                                "",
		// A condition can also choose the whole list of a Fn::Join.
		`{"Fn::Join":["",{"Fn::If":["{c}",["a/items/{id}"],["b/items/{other}"]]}]}`:                                             `{"Fn::Join":["",{"Fn::If":["{c}",["a/items/*"],["b/items/*"]]}]}`,
		`{"Fn::Join":["/{s}/",{"Fn::If":["C",["a"],{"Fn::If":["D",["b"],["c","d"]]}]}]}`:                                        `{"Fn::Join":["/*/",{"Fn::If":["C",["a"],{"Fn::If":["D",["b"],["c","d"]]}]}]}`,
		`{"Fn::Join":["/{s}/",{"Fn::If":["C",["a"],["b"]]}]}`:                                                                   "",
		`{"Fn::Join":["/{s}/",{"Fn::If":["C",["a"],{"Fn::Split":["{sep}",{"Ref":"Routes"}]}]}]}`:                                `{"Fn::Join":["/*/",{"Fn::If":["C",["a"],{"Fn::Split":["{sep}",{"Ref":"Routes"}]}]}]}`,
		`{"Fn::Join":["",["a/",{"Fn::Join":["/",{"Fn::If":["C",["{x}",{"Fn::If":["D","{y}","z"]}],["{{resolve:ssm:P}}"]]}]}]]}`: `{"Fn::Join":["",["a/",{"Fn::Join":["/",{"Fn::If":["C",["*",{"Fn::If":["D","*","z"]}],["{{resolve:ssm:P}}"]]}]}]]}`,
		`{"Fn::Sub":["${A}",{"A":{"Fn::If":["C",{"Fn::Join":["",["/{x}"]]},"/{y}"]}}]}`:                                         `{"Fn::Sub":["${A}",{"A":{"Fn::If":["C",{"Fn::Join":["",["/*"]]},"/*"]}}]}`,
		`{"Fn::Join":["/{s}/",{"Fn::If":["C",["a","b"],["c"]]}]}`:                                                               `{"Fn::Join":["/*/",{"Fn::If":["C",["a","b"],["c"]]}]}`,
		// The emulator reports a malformed function.
		`{"Fn::Join":["",["{a}"]],"Ref":"R"}`:            "",
		`{"Fn::Sub":["{a}",{},"x"]}`:                     "",
		`{"Fn::Join":["",{"Fn::Cidr":["{a}",["{b}"]]}]}`: "",
	} {
		template := parse(t, permission(gateway, source))
		if template.Adapt([]string{roleType}, nil) {
			t.Errorf("%s: an unselected type changed", source)
		}
		changed := template.Adapt(Types, nil)
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		expected := want
		if want == "" {
			expected = source
		}
		got, wanted := at(decoded(t, rendered), "Resources"), at(decoded(t, []byte(permission(gateway, expected))), "Resources")
		if changed != (want != "") || !reflect.DeepEqual(got, wanted) {
			t.Errorf("%s: changed %v, got %v", source, changed, got)
		}
	}
	for _, principal := range []string{`"events.amazonaws.com"`, `{"Ref":"Principal"}`} {
		if parse(t, permission(principal, `"arn:aws:events:us-east-1:1:rule/{name}"`)).Adapt(Types, nil) {
			t.Errorf("a permission of %s changed", principal)
		}
	}
	if absent := parse(t, `{"Resources":{"P":{"Type":"AWS::Lambda::Permission","Properties":{"Principal":`+gateway+`}}}}`); absent.Adapt(Types, nil) {
		t.Error("a permission without a source changed")
	} else if _, present := at(absent.document, "Resources", "P", "Properties").(map[string]any)["SourceArn"]; present {
		t.Error("a permission gained a source")
	}
}

// A prepared template can come back from another program, or from an editor. The
// stack asks Tenka for work then, too, however somebody writes the resource.
func TestEverySpellingOfAPreparedResourceAsksTenka(t *testing.T) {
	helper := func(token, seal string) string {
		return `{"Resources":{"PoolTenkaMfa":{"Type":"Custom::TenkaUserPoolMfa","Properties":{"ServiceToken":` + token + `,` + seal + `:"one"}}}}`
	}
	const topic, name = `"arn:aws:sns:us-east-1:000000000000:tenka-provision"`, `"TenkaSeal"`
	pool := `{"Resources":{"Pool":{"Type":"AWS::Cognito::UserPool","Properties":{"MfaConfiguration":"ON","EnabledMfas":["SOFTWARE_TOKEN_MFA"]}}}}`
	template := parse(t, pool)
	rendered, err := template.Render(Types, nil, []string{"Pool"}, "topic", "s", "key")
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{
		string(rendered):    true,
		helper(topic, name): true,
		helper(`{"Fn::Sub":"arn:aws:sns:${AWS::Region}:000000000000:tenka-provision"}`, name): true,
		helper(`{"Ref":"Topic"}`, name):                                                 true,
		helper(topic, `"TenkaS\u0065al"`):                                               true,
		"Resources:\n  M:\n    Properties:\n      \"TenkaS\\x65al\": one\n":             true,
		"Resources:\n  M: !If [C, {Properties: {TenkaSeal: one}}, !Ref AWS::NoValue]\n": true,
		"Metadata: {P: &p {TenkaSeal: one}}\nResources: {M: {Properties: *p}}\n":        true,
		"Resources: {M: {Properties: {TenkaSeal: one, TenkaSeal: two}}}\n":              true,
		"%YAML 1.2\n---\n" + helper(topic, name):                                        true,
		"%YAML 1.2\n---\n" + helper(topic, `"TenkaS\u0065al"`):                          true,
		pool:                            false,
		"%YAML 1.2\n---\nResources: {}": false,
		`{"Description":"The TenkaSeal of a stack \\","Resources":{}}`: false,
		"": false,
	} {
		if AsksTenka([]byte(text)) != want {
			t.Errorf("asks Tenka %v: %s", !want, text)
		}
	}
}

func TestPipelinesAndTheirRulesBecomeCustomResources(t *testing.T) {
	const pipeline = `{"RoleArn":"r","Stages":[]%s}`
	const rule = `{"DetailType":"FULL","EventTypeIds":["a"],"Name":"n","Resource":{"Ref":"Flow"},"Targets":[]%s}`
	source := func(flow, notice string) []byte {
		return []byte(`{"Resources":{"Flow":{"Type":"AWS::CodePipeline::Pipeline","Properties":` + flow + `},"Notice":{"Type":"AWS::CodeStarNotifications::NotificationRule","Properties":` + notice + `}}}`)
	}
	for name, test := range map[string]struct{ flow, notice, want string }{
		"good":                       {fmt.Sprintf(pipeline, ""), fmt.Sprintf(rule, ""), ""},
		"an unknown property":        {fmt.Sprintf(pipeline, `,"Tide":1`), fmt.Sprintf(rule, ""), "the property Tide of a pipeline"},
		"a disabled transition":      {fmt.Sprintf(pipeline, `,"DisableInboundStageTransitions":[{}]`), fmt.Sprintf(rule, ""), "cannot disable"},
		"an unknown rule property":   {fmt.Sprintf(pipeline, ""), fmt.Sprintf(rule, `,"Tide":1`), "the property Tide of a notification rule"},
		"a rule without its targets": {fmt.Sprintf(pipeline, ""), `{"DetailType":"FULL","EventTypeIds":["a"],"Name":"n","Resource":"r"}`, "needs Targets"},
	} {
		template, err := Parse(source(test.flow, test.notice), "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		ids, err := template.Custom(Types)
		if test.want == "" {
			if err != nil || !slices.Equal(ids, []string{"Flow", "Notice"}) {
				t.Errorf("%s: %v %v", name, ids, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
