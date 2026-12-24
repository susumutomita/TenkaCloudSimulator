package provision

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// apiPart is a part of a path. An empty parent is the root of the API.
func apiPart(parent, text string) string {
	above := `{"Fn::GetAtt":["Api","RootResourceId"]}`
	switch {
	case strings.HasPrefix(parent, "{"):
		above = parent
	case strings.HasPrefix(parent, "id-"):
		above = `"` + parent + `"`
	case parent != "":
		above = `{"Ref":"` + parent + `"}`
	}
	return `{"Type":"AWS::ApiGateway::Resource","Properties":{"RestApiId":{"Ref":"Api"},"PathPart":"` + text + `","ParentId":` + above + `}}`
}

// apiPath is a template with the path /p1/p2/.. of the given depth. changes
// replaces resources of it, or removes one if the new text is empty.
func apiPath(depth int, changes map[string]string) string {
	resources := map[string]string{"Api": `{"Type":"AWS::ApiGateway::RestApi","Properties":{"Name":"desk"}}`}
	for i := 1; i <= depth; i++ {
		parent := ""
		if i > 1 {
			parent = fmt.Sprint("P", i-1)
		}
		resources[fmt.Sprint("P", i)] = apiPart(parent, fmt.Sprint("p", i))
	}
	for id, text := range changes {
		resources[id] = text
	}
	var members []string
	for id, text := range resources {
		if text != "" {
			members = append(members, `"`+id+`":`+text)
		}
	}
	return `{"Resources":{` + strings.Join(members, ",") + `}}`
}

func TestAnUpdateNamesOnlyTheDeepParentsThatStay(t *testing.T) {
	ids := map[string]string{"P1": "id-1", "P2": "id-2", "P3": "id-3", "P4": "id-4", "P5": "id-5", "P6": "id-6"}
	const conditional = `{"Type":"AWS::ApiGateway::Resource","Condition":"Wanted","Properties":{"RestApiId":{"Ref":"Api"},"PathPart":"p3","ParentId":{"Ref":"P2"}}}`
	otherAPI := strings.Replace(apiPart("P2", "p3"), `{"Ref":"Api"}`, `{"Ref":"Other"}`, 1)
	computed := map[string]string{"P3": strings.Replace(apiPart("P2", "p3"), `"p3"`, `{"Ref":"Text"}`, 1)}
	pinned := map[string]string{"P4": apiPart("id-3", "p4"), "P5": apiPart("id-4", "p5"), "P6": apiPart("id-5", "p6")}
	all := map[string]string{"P4": "id-3", "P5": "id-4", "P6": "id-5"}
	for name, test := range map[string]struct {
		depth        int
		present, now map[string]string // changes of the template
		ids          map[string]string // changes of the IDs
		want         map[string]string // part to the ID that its parent has
	}{
		"nothing changed":               {depth: 6, want: all},
		"a path of three parts":         {depth: 3, want: nil},
		"IDs from the last update":      {depth: 6, present: pinned, want: all},
		"a new part below":              {depth: 6, present: map[string]string{"P6": ""}, want: all},
		"a new part next to a deep one": {depth: 6, now: map[string]string{"New": apiPart("P5", "new")}, want: map[string]string{"P4": "id-3", "P5": "id-4", "P6": "id-5", "New": "id-5"}},
		"another text of the last part": {depth: 6, now: map[string]string{"P6": apiPart("P5", "other")}, want: all},
		"a conditional part":            {depth: 6, now: map[string]string{"P6": strings.Replace(apiPart("P5", "p6"), `"Properties"`, `"Condition":"Wanted","Properties"`, 1)}, want: all},
		"a new parent":                  {depth: 6, present: map[string]string{"P5": "", "P6": ""}, want: map[string]string{"P4": "id-3", "P5": "id-4"}},
		"another first text":            {depth: 6, now: map[string]string{"P1": apiPart("", "other")}, want: nil},
		"another text in the middle":    {depth: 6, now: map[string]string{"P4": apiPart("P3", "other")}, want: map[string]string{"P4": "id-3"}},
		"another text after an update":  {depth: 6, present: pinned, now: map[string]string{"P4": apiPart("P3", "other")}, want: map[string]string{"P4": "id-3"}},
		"another place":                 {depth: 6, now: map[string]string{"P3": apiPart("P1", "p3")}, want: nil},
		"another ID in the template":    {depth: 6, present: map[string]string{"P4": apiPart("id-9", "p4")}, want: map[string]string{"P4": "id-3"}},
		"no ID":                         {depth: 6, ids: map[string]string{"P4": ""}, want: map[string]string{"P4": "id-3"}},
		"no ID of a part above":         {depth: 6, ids: map[string]string{"P1": ""}, want: nil},
		"a condition now":               {depth: 6, now: map[string]string{"P3": conditional}, want: nil},
		"a condition before":            {depth: 6, present: map[string]string{"P3": conditional}, want: nil},
		"another API before":            {depth: 6, present: map[string]string{"P3": otherAPI, "Other": `{"Type":"AWS::ApiGateway::RestApi"}`}, want: nil},
		"an API of another stack":       {depth: 6, now: map[string]string{"Api": `{"Type":"AWS::SNS::Topic"}`}, want: nil},
		"a computed text":               {depth: 6, now: computed, want: nil},
		"a text that stays computed":    {depth: 6, present: computed, now: computed, want: nil},
		"another type before":           {depth: 6, present: map[string]string{"P3": strings.Replace(apiPart("P2", "p3"), "::Resource", "::Model", 1)}, want: nil},
		"a computed property":           {depth: 6, now: map[string]string{"P3": strings.Replace(apiPart("P2", "p3"), `"PathPart"`, `"Fn::Transform":{},"PathPart"`, 1)}, want: nil},
		"a computed part":               {depth: 6, now: map[string]string{"P3": strings.Replace(apiPart("P2", "p3"), `"Properties"`, `"Fn::Transform":{},"Properties"`, 1)}, want: nil},
		"the root of another API":       {depth: 6, now: map[string]string{"P1": apiPart(`{"Fn::GetAtt":["Other","RootResourceId"]}`, "p1")}, want: nil},
		"another API's root before":     {depth: 6, present: map[string]string{"P1": apiPart(`{"Fn::GetAtt":["Other","RootResourceId"]}`, "p1")}, want: nil},
		"another attribute":             {depth: 6, now: map[string]string{"P1": apiPart(`{"Fn::GetAtt":["Api","Name"]}`, "p1")}, want: nil},
		"parts below each other":        {depth: 6, present: map[string]string{"P1": apiPart("P6", "p1")}, now: map[string]string{"P1": apiPart("P6", "p1")}, want: nil},
		"below a part of another stack": {depth: 6, present: map[string]string{"P1": apiPart("id-0", "p1")}, now: map[string]string{"P1": apiPart("id-0", "p1")}, want: all},
	} {
		template, err := Parse([]byte(apiPath(test.depth, test.now)), "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		stated := map[string]string{}
		for id, value := range ids {
			stated[id] = value
		}
		for id, value := range test.ids {
			stated[id] = value
		}
		changed, err := template.KeepParents([]byte(apiPath(test.depth, test.present)), stated)
		var got map[string]string
		for id := range template.resources {
			if parent, ok := fields(fields(template.resources[id])["Properties"])["ParentId"].(string); ok && id != "P1" {
				if got == nil {
					got = map[string]string{}
				}
				got[id] = parent
			}
		}
		if err != nil || changed != (test.want != nil) || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: %v, %v %v", name, got, changed, err)
		}
	}
}

func TestOnlyAPathWithMoreThanThreePartsIsDeep(t *testing.T) {
	for depth, want := range map[int]bool{0: false, 3: false, 4: true, 9: true} {
		template, err := Parse([]byte(apiPath(depth, nil)), "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		if got := template.HasDeepPaths(); got != want {
			t.Errorf("%d parts: %v", depth, got)
		}
	}
}

func TestAnUnreadablePresentTemplateKeepsNoParent(t *testing.T) {
	template, err := Parse([]byte(apiPath(4, nil)), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(template.document)
	changed, err := template.KeepParents([]byte("["), map[string]string{"P1": "a", "P2": "b", "P3": "c"})
	if after, _ := json.Marshal(template.document); err == nil || changed || string(after) != string(before) {
		t.Errorf("%v %v %s", changed, err, after)
	}
}
