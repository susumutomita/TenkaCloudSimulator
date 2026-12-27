package provision

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestProjectsHaveNumbersAndBooleans(t *testing.T) {
	const source = `{"Parameters":{"Minutes":{"Type":"Number","Default":60},"Docker":{"Type":"String","Default":"TRUE"},"Old":{"Type":"Number","Default":1}},"Conditions":{"Large":{"Fn::Equals":["a","b"]}},"Resources":{
 "Tide":{"Type":"AWS::CodeBuild::Project","Properties":{"Name":"5","TimeoutInMinutes":{"Ref":"Minutes"},"QueuedTimeoutInMinutes":{"Ref":"Old"},"ConcurrentBuildLimit":{"Fn::If":["Large",9,"3"]},"AutoRetryLimit":{"Fn::If":["Large",1,{"Ref":"AWS::NoValue"}]},"Environment":{"PrivilegedMode":{"Ref":"Docker"}},"SecondarySources":[{"GitCloneDepth":"some","InsecureSsl":false}]}},
 "Queue":{"Type":"AWS::SQS::Queue","Properties":{"Memory":"5"}}}}`
	parse := func() *Template {
		template, err := Parse([]byte(source), "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		return template
	}
	template := parse()
	values := func() (Values, error) {
		return template.Values(map[string]string{"Minutes": "45"}, []string{"Old"}), nil
	}
	if changed, err := template.TypeProjects([]string{projectType}, values); !changed || err != nil {
		t.Fatal(changed, err)
	}
	want := parse()
	properties := fields(fields(want.resources["Tide"])["Properties"])
	if err := errors.Join(decodeInto(`45`, properties, "TimeoutInMinutes"), decodeInto(`3`, properties, "ConcurrentBuildLimit"), decodeInto(`true`, fields(properties["Environment"]), "PrivilegedMode")); err != nil {
		t.Fatal(err)
	}
	if got, expected := encoded(t, template.resources), encoded(t, want.resources); got != expected {
		t.Errorf("%s\n%s", got, expected)
	}
	other := parse()
	if changed, err := other.TypeProjects([]string{"AWS::SQS::Queue"}, nil); changed || err != nil {
		t.Error(changed, err)
	}
	refused := errors.New("no answer")
	if _, err := other.TypeProjects([]string{projectType}, func() (Values, error) { return Values{}, refused }); !errors.Is(err, refused) {
		t.Error(err)
	}
}

func decodeInto(source string, object map[string]any, name string) error {
	decoder := json.NewDecoder(strings.NewReader(source))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	object[name] = value
	return err
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}
