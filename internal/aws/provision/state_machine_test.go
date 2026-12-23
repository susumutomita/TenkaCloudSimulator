package provision

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const builds = "arn:aws:states:us-east-1:000000000000:activity:tenka-builds"

func openBuilds() (string, error) { return builds, nil }

func noActivity() (string, error) { return "", errors.New("no activity is needed") }

// quoted returns text as a JSON string.
func quoted(text string) string {
	data, _ := json.Marshal(text)
	return string(data)
}

const (
	flowRole = `"Role":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{}}}`
	taskHead = `{"StartAt":"Build","States":{"Build":{"Type":"Task","Resource":"arn:`
	taskTail = `:states:::codebuild:startBuild.sync","TimeoutSeconds":900,"ResultPath":"$.built","Parameters":{"ProjectName":"`
	taskEnd  = `","EnvironmentVariablesOverride":[{"Name":"NOTE","Value.$":"$.note"}]},"Next":"Done"},"Done":{"Type":"Succeed"}}}`
)

func flow(definition string) string {
	return `{"Resources":{` + flowRole + `,"Flow":{"Type":"AWS::StepFunctions::StateMachine","Properties":{"RoleArn":{"Fn::GetAtt":["Role","Arn"]},` + definition + `}}}}`
}

// built is the definition after CloudFormation fills in the project's name.
func built(project string) map[string]any {
	return map[string]any{"StartAt": "Build", "States": map[string]any{
		"Build": map[string]any{"Type": "Task", "Resource": builds, "TimeoutSeconds": 900., "HeartbeatSeconds": 60., "ResultPath": "$.built", "Next": "Done",
			"Parameters": map[string]any{"Execution.$": "$$.Execution.Id", "Wait": true,
				"Input": map[string]any{"ProjectName": project, "EnvironmentVariablesOverride": []any{map[string]any{"Name": "NOTE", "Value.$": "$.note"}}}}},
		"Done": map[string]any{"Type": "Succeed"},
	}}
}

// filled does what CloudFormation does with the forms that a definition uses.
func filled(t *testing.T, value any, values map[string]string) string {
	t.Helper()
	switch node := value.(type) {
	case string:
		return node
	case map[string]any:
		if name, ok := node["Ref"].(string); ok {
			return values[name]
		}
		if arguments, ok := node["Fn::Join"].([]any); ok {
			var text strings.Builder
			for _, part := range arguments[1].([]any) {
				text.WriteString(filled(t, part, values))
			}
			return text.String()
		}
		text, _ := node["Fn::Sub"].(string)
		if arguments, ok := node["Fn::Sub"].([]any); ok {
			text = arguments[0].(string)
		}
		for name, value := range values {
			text = strings.ReplaceAll(text, "${"+name+"}", value)
		}
		return text
	}
	t.Fatalf("unexpected %v", value)
	return ""
}

func TestABuildTaskBecomesAnActivity(t *testing.T) {
	values := map[string]string{"Project": "archive", "AWS::Partition": "aws"}
	join := func(parts ...string) string { return `{"Fn::Join":["",[` + strings.Join(parts, ",") + `]]}` }
	for name, definition := range map[string]string{
		"joined parts": `"DefinitionString":` + join(quoted(taskHead), `{"Ref":"AWS::Partition"}`, quoted(taskTail), `{"Ref":"Project"}`, quoted(taskEnd)),
		"nested parts": `"DefinitionString":` + join(join(quoted(taskHead), `{"Ref":"AWS::Partition"}`), quoted(taskTail), join(`{"Ref":"Project"}`, quoted(taskEnd))),
		"substitution": `"DefinitionString":{"Fn::Sub":` + quoted(taskHead+"${AWS::Partition}"+taskTail+"${Project}"+taskEnd) + `}`,
		"named values": `"DefinitionString":{"Fn::Sub":[` + quoted(taskHead+"aws"+taskTail+"${Project}"+taskEnd) + `,{"Project":"archive"}]}`,
		"plain text":   `"DefinitionString":` + quoted(taskHead+"aws"+taskTail+"archive"+taskEnd),
		"an object":    `"Definition":` + taskHead + "aws" + taskTail + "archive" + taskEnd,
	} {
		template := parse(t, flow(definition))
		if changed, err := template.AdaptStateMachines(Types, openBuilds); err != nil || !changed {
			t.Errorf("%s: %v %v", name, changed, err)
			continue
		}
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		properties := at(decoded(t, rendered), "Resources", "Flow", "Properties")
		got := at(properties, "Definition")
		if got == nil {
			got = any(decoded(t, []byte(filled(t, at(properties, "DefinitionString"), values))))
		}
		if !reflect.DeepEqual(got, any(built("archive"))) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestABuildTasksTimeLimitsStayValid(t *testing.T) {
	for limits, want := range map[string]string{
		`"TimeoutSeconds":61`: `60 61 <nil>`, `"TimeoutSeconds":60`: `<nil> 60 <nil>`, `"TimeoutSeconds":5,"HeartbeatSeconds":3`: `<nil> 5 <nil>`,
		`"TimeoutSecondsPath":"$.limit","HeartbeatSecondsPath":"$.beat"`: `60 <nil> <nil>`, `"HeartbeatSeconds":1000`: `60 <nil> <nil>`,
	} {
		template := parse(t, flow(`"Definition":{"States":{"B":{"Type":"Task","Resource":"arn:aws:states:::codebuild:startBuild.sync",`+limits+`}}}`))
		if changed, err := template.AdaptStateMachines(Types, openBuilds); !changed || err != nil {
			t.Fatal(changed, err)
		}
		state := fields(at(template.resources["Flow"], "Properties", "Definition", "States", "B"))
		if got := fmt.Sprintf("%v %v %v", state["HeartbeatSeconds"], state["TimeoutSeconds"], state["HeartbeatSecondsPath"]); got != want {
			t.Errorf("%s: %s", limits, got)
		}
	}
}

func TestBuildTasksInsideBranchesAndIterators(t *testing.T) {
	task := func(resource, more string) string {
		return `{"Type":"Task","Resource":"` + resource + `","End":true` + more + `}`
	}
	const start = "arn:aws:states:::codebuild:startBuild"
	inner := func(resource, more string) string {
		return `{"StartAt":"B","States":{"B":` + task(resource, more) + `}}`
	}
	template := parse(t, flow(`"DefinitionString":`+quoted(`{"StartAt":"P","States":{
		"P":{"Type":"Parallel","Next":"M","Branches":[`+inner(start+".sync", "")+`,`+inner("arn:aws:states:::codebuild:stopBuild", "")+`]},
		"M":{"Type":"Map","Next":"I","ItemProcessor":`+inner(start, `,"Parameters":{"ProjectName":"a"}`)+`},
		"I":{"Type":"Map","Next":"Data","Iterator":`+inner(start+".sync", "")+`},
		"Data":{"Type":"Pass","End":true,"Result":`+inner(start, "")+`}}}`)))
	changed, err := template.AdaptStateMachines(Types, openBuilds)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	machine := decoded(t, []byte(at(template.resources["Flow"], "Properties", "DefinitionString").(string)))
	branches := at(machine, "States", "P", "Branches").([]any)
	for name, tc := range map[string]struct {
		state any
		wait  any
	}{
		"branch": {at(branches[0], "States", "B"), true}, "processor": {at(machine, "States", "M", "ItemProcessor", "States", "B"), false}, "iterator": {at(machine, "States", "I", "Iterator", "States", "B"), true},
	} {
		if at(tc.state, "Resource") != builds || at(tc.state, "Parameters", "Wait") != tc.wait || at(tc.state, "Parameters", "Input") == nil {
			t.Errorf("%s: %v", name, tc.state)
		}
	}
	if at(branches[1], "States", "B", "Resource") != "arn:aws:states:::codebuild:stopBuild" || at(machine, "States", "Data", "Result", "States", "B", "Resource") != start {
		t.Error("another task or constant data changed")
	}
}

func TestDefinitionsTheOwnerCanRunStayAsTheyAre(t *testing.T) {
	const other = `{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"Rule":"$.a[?(@.b==c)]","LogPath":"$.a[?(@.b==c)]"},"OutputPath":"$.a[?(@.b=='c')]","End":true}}}`
	for name, tc := range map[string]struct {
		source   string
		selected []string
	}{
		"other tasks":            {flow(`"DefinitionString":` + quoted(other)), Types},
		"a file":                 {flow(`"DefinitionS3Location":{"Bucket":"b","Key":"k"}`), Types},
		"text that is not JSON":  {flow(`"DefinitionString":"{"`), Types},
		"a call without a text":  {flow(`"DefinitionString":{"Fn::Sub":[]}`), Types},
		"data after the machine": {flow(`"DefinitionString":` + quoted(strings.Replace(other, "'c'", "c", 1)+"{}")), Types},
		"the owner's own type":   {flow(`"DefinitionString":` + quoted(taskHead+"aws"+taskTail+"archive"+taskEnd)), []string{roleType}},
	} {
		template := parse(t, tc.source)
		if changed, err := template.AdaptStateMachines(tc.selected, noActivity); changed || err != nil {
			t.Errorf("%s: %v %v", name, changed, err)
		}
		if want := parse(t, tc.source).resources; !reflect.DeepEqual(template.resources, want) {
			t.Errorf("%s changed to %v", name, template.resources)
		}
	}
}

func TestOnlyStateMachinesAndRolesChange(t *testing.T) {
	source := `{"Resources":{"Other":{"Type":"AWS::Lambda::Function","Properties":{"RoleArn":"r","DefinitionString":` + quoted(taskHead+"aws"+taskTail+"archive"+taskEnd) + `,
		"AssumeRolePolicyDocument":{"Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"}}]}}}}}`
	template := parse(t, source)
	if changed, err := template.AdaptStateMachines(Types, noActivity); changed || err != nil {
		t.Error("a function's definition:", changed, err)
	}
	if changed, err := template.TrustBuilder(Types, func() (string, error) { return "", errors.New("no identity is needed") }); changed || err != nil {
		t.Error("a function's trust:", changed, err)
	}
	if want := parse(t, source).resources; !reflect.DeepEqual(template.resources, want) {
		t.Error(template.resources)
	}
}

func TestADefinitionKeepsItsValues(t *testing.T) {
	source := `{"StartAt":"Build","States":{"Build":{"Type":"Task","Resource":"`
	const more = `","TimeoutSeconds":12345678901234567890,"Next":"Data","Parameters":{"ProjectName":"`
	const end = `","Next":{"States":{"B":{"InputPath":"$.a[?(@.b==c)]"}},"Result":{"value.$":"$.a[?(@.b==c)]"},"Task":{"Type":"Task","Resource":"arn:aws:states:::codebuild:startBuild"}}}},"Data":{"Type":"Pass","End":true}}}`
	template := parse(t, flow(`"DefinitionString":{"Fn::Join":["",[`+quoted(source)+`,{"Fn::Sub":"arn:${AWS::Partition}:states:::codebuild:startBuild"},`+quoted(more)+`,{"Ref":"First"},"-",{"Ref":"Second"},`+quoted(end)+`]]}`))
	if changed, err := template.AdaptStateMachines(Types, openBuilds); !changed || err != nil {
		t.Fatal(changed, err)
	}
	got := filled(t, at(template.resources["Flow"], "Properties", "DefinitionString"), map[string]string{"First": "one", "Second": "two"})
	machine := decoded(t, []byte(got))
	input := at(machine, "States", "Build", "Parameters", "Input")
	for name, got := range map[string][2]any{
		"the task": {at(machine, "States", "Build", "Resource"), builds}, "both values": {at(input, "ProjectName"), "one-two"},
		"a path in the parameters": {at(input, "Next", "Result", "value.$"), "$.a[?(@.b=='c')]"},
		"a parameter named States": {at(input, "Next", "States", "B", "InputPath"), "$.a[?(@.b==c)]"},
		"a parameter named Task":   {at(input, "Next", "Task", "Resource"), "arn:aws:states:::codebuild:startBuild"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: %v", name, got[0])
		}
	}
	if !strings.Contains(got, `"TimeoutSeconds":12345678901234567890`) {
		t.Error("a number changed:", got)
	}
}

func TestFiltersQuoteTheirText(t *testing.T) {
	for path, want := range map[string]string{
		"$.items[?(@.Name==first)].Value":                              "$.items[?(@.Name=='first')].Value",
		"$.items[?(@.Name == first && @.State != old-one)]":            "$.items[?(@.Name == 'first' && @.State != 'old-one')]",
		"States.ArrayGetItem($.a[?(@.n==x)].v, 0)":                     "States.ArrayGetItem($.a[?(@.n=='x')].v, 0)",
		"$.a[?(@.n==x)].b[?(@.m==y)]":                                  "$.a[?(@.n=='x')].b[?(@.m=='y')]",
		"$.a[?(@.n=='x==y')]":                                          "$.a[?(@.n=='x==y')]",
		`$.a[?(@.n=="x==y")]`:                                          `$.a[?(@.n=="x==y")]`,
		"$.a[?(@.n==true || @.n==false || @.n==null || @.n==12)]":      "$.a[?(@.n==true || @.n==false || @.n==null || @.n==12)]",
		"$.a[?(@.n==@.m)]":                                             "$.a[?(@.n==@.m)]",
		"$.a[?(@.n>limit)]":                                            "$.a[?(@.n>limit)]",
		"States.Format('a==b {}', $.c)":                                "States.Format('a==b {}', $.c)",
		"$.a[?(@.n=='it')].b[?(@.m==z)]":                               "$.a[?(@.n=='it')].b[?(@.m=='z')]",
		"States.StringToJson(States.Format('[?(@.a==\\'b\\')]', $.c))": "States.StringToJson(States.Format('[?(@.a==\\'b\\')]', $.c))",
	} {
		if got := quoteFilters(path); got != want {
			t.Errorf("%s became %s", path, got)
		}
	}
	const filter, want = "$.a[?(@.n==x)]", "$.a[?(@.n=='x')]"
	source := `{"StartAt":"Pass","States":{
		"Pass":{"Type":"Pass","InputPath":"` + filter + `","Parameters":{"v.$":"` + filter + `","text":"` + filter + `","InputPath":"` + filter + `"},"Result":{"v.$":"` + filter + `"},"Next":"Parameters"},
		"Parameters":{"Type":"Choice","Choices":[{"And":[{"Variable":"` + filter + `","StringEqualsPath":"` + filter + `"}],"Next":"Pass"}]}}}`
	template := parse(t, flow(`"DefinitionString":`+quoted(source)))
	if changed, err := template.AdaptStateMachines(Types, noActivity); err != nil || !changed {
		t.Fatal(changed, err)
	}
	machine := decoded(t, []byte(at(template.resources["Flow"], "Properties", "DefinitionString").(string)))
	pass, rule := at(machine, "States", "Pass"), at(at(machine, "States", "Parameters", "Choices").([]any)[0], "And").([]any)[0]
	for name, got := range map[string][2]any{
		"an input path": {at(pass, "InputPath"), want}, "a parameter": {at(pass, "Parameters", "v.$"), want}, "a variable": {at(rule, "Variable"), want}, "a compared path": {at(rule, "StringEqualsPath"), want},
		"constant text": {at(pass, "Parameters", "text"), filter}, "a service's own field": {at(pass, "Parameters", "InputPath"), filter}, "constant data": {at(pass, "Result", "v.$"), filter},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: %v", name, got[0])
		}
	}
}

func TestBuildTasksThatCannotBeConnected(t *testing.T) {
	task := `"DefinitionString":` + quoted(taskHead+"aws"+taskTail+"archive"+taskEnd)
	for name, tc := range map[string]struct {
		source, words string
		open          func() (string, error)
	}{
		"a number from a parameter": {flow(`"DefinitionString":` + quoted(strings.Replace(taskHead+"aws"+taskTail+"archive"+taskEnd, "900", "${Limit}", 1))), "inside a JSON string", openBuilds},
		"JSONata":                   {flow(`"DefinitionString":` + quoted(`{"States":{"B":{"Type":"Task","Resource":"arn:aws:states:::codebuild:startBuild","Arguments":{}}}}`)), "JSONata", openBuilds},
		"no activity":               {flow(task), "no activity", noActivity},
	} {
		if changed, err := parse(t, tc.source).AdaptStateMachines(Types, tc.open); changed || err == nil || !strings.Contains(err.Error(), tc.words) || !strings.Contains(err.Error(), "Flow") {
			t.Errorf("%s: %v %v", name, changed, err)
		}
	}
}

func TestADefinitionKeepsItsOwnMarks(t *testing.T) {
	text := "\ue0007\ue001 \ue0000\ue001 & <b>"
	template := parse(t, flow(`"DefinitionString":{"Fn::Join":["",[`+quoted(strings.TrimSuffix(taskHead, `"arn:`)+`"arn:aws`+taskTail+text)+`,{"Ref":"Project"},`+quoted(taskEnd)+`]]}`))
	if _, err := template.AdaptStateMachines(Types, openBuilds); err != nil {
		t.Fatal(err)
	}
	got := filled(t, at(template.resources["Flow"], "Properties", "DefinitionString"), map[string]string{"Project": "archive"})
	// The second mark has the number of the real part. Only the author of the
	// template can write it, and it gives them their own value twice.
	if !strings.Contains(got, "\ue0007\ue001 archive & <b>archive") {
		t.Error(got)
	}
}

func TestTheBuilderMayAssumeOnlyRolesOfBuilds(t *testing.T) {
	const allow = `{"Effect":"Allow","Principal":{"Service":%s},"Action":"sts:AssumeRole"}`
	statement := func(service string) string { return strings.Replace(allow, "%s", service, 1) }
	identity := func() (string, error) { return "arn:aws:iam::000000000000:user/emulator", nil }
	added := map[string]any{"Effect": "Allow", "Principal": map[string]any{"AWS": "arn:aws:iam::000000000000:user/emulator"}, "Action": "sts:AssumeRole"}
	for name, tc := range map[string]struct {
		statements string
		want       int // statements after the change, or 0 for no change
	}{
		"one statement":     {statement(`"codebuild.amazonaws.com"`), 2},
		"a list":            {`[` + statement(`"lambda.amazonaws.com"`) + `,` + statement(`["ec2.amazonaws.com","codebuild.amazonaws.com"]`) + `]`, 3},
		"another service":   {`[` + statement(`"lambda.amazonaws.com"`) + `]`, 0},
		"a denied service":  {strings.Replace(statement(`"codebuild.amazonaws.com"`), "Allow", "Deny", 1), 0},
		"an unknown format": {`"text"`, 0},
	} {
		source := `{"Resources":{"R":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Statement":` + tc.statements + `}}}}}`
		template := parse(t, source)
		changed, err := template.TrustBuilder(Types, identity)
		if err != nil || changed != (tc.want != 0) {
			t.Errorf("%s: %v %v", name, changed, err)
			continue
		}
		if !changed {
			if !reflect.DeepEqual(template.resources, parse(t, source).resources) {
				t.Errorf("%s: %v", name, template.resources)
			}
			continue
		}
		list := at(template.resources["R"], "Properties", "AssumeRolePolicyDocument", "Statement").([]any)
		if len(list) != tc.want || !reflect.DeepEqual(list[len(list)-1], any(added)) {
			t.Errorf("%s: %v", name, list)
		}
	}
	source := `{"Resources":{"P":{"Type":"AWS::IAM::ManagedPolicy","Properties":{}},"E":{"Type":"AWS::IAM::Role"},"R":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Statement":` + statement(`"codebuild.amazonaws.com"`) + `}}}}}`
	if changed, err := parse(t, source).TrustBuilder([]string{stateMachineType}, identity); changed || err != nil {
		t.Error("a role that the policy leaves to its owner changed", err)
	}
	if changed, err := parse(t, source).TrustBuilder(Types, func() (string, error) { return "", errors.New("no identity") }); changed || err == nil {
		t.Error("an unknown builder is trusted")
	}
}
