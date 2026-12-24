package provision

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const tideImage = "000000000000.dkr.ecr.us-east-1.localhost:4510/tides:one"

func parseTemplate(t *testing.T, source string) *Template {
	t.Helper()
	template, err := Parse([]byte(source), "eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	return template
}

func TestValuesOfOneRequest(t *testing.T) {
	template := parseTemplate(t, `{"Parameters":{"Mode":{"Type":"String","Default":"image"},"Size":{"Type":"Number","Default":3},"Tag":{"Type":"String"},"Kept":{"Type":"String","Default":"old"},
		"Zones":{"Type":"CommaDelimitedList","Default":"a,b"},"Ids":{"Type":"List<Number>","Default":"1"},"Stored":{"Type":"AWS::SSM::Parameter::Value<String>","Default":"/tides/image"}},
		"Conditions":{"Image":{"Fn::Equals":[{"Ref":"Mode"},"image"]},"Three":{"Fn::Equals":[{"Ref":"Size"},"3"]},"Unknown":{"Fn::Equals":[{"Ref":"Kept"},"old"]},
		"None":{"Fn::Not":[{"Condition":"Image"}]},"NotKnown":{"Fn::Not":[{"Condition":"Unknown"}]},"Both":{"Fn::And":[{"Condition":"Image"},{"Condition":"Three"}]},
		"OnlyOne":{"Fn::And":[{"Condition":"None"},{"Condition":"Unknown"}]},"Maybe":{"Fn::And":[{"Condition":"Image"},{"Condition":"Unknown"}]},
		"Either":{"Fn::Or":[{"Condition":"Unknown"},{"Condition":"Image"}]},"MaybeOr":{"Fn::Or":[{"Condition":"None"},{"Condition":"Unknown"}]},"Neither":{"Fn::Or":[{"Condition":"None"},{"Condition":"None"}]},
		"Loop":{"Condition":"Loop"},"Empty":{"Fn::And":[]},"Odd":{"Fn::Equals":["a"]},"OddNot":{"Fn::Not":[]},"Text":"yes","Other":{"Fn::Select":[0,["a"]]}},"Resources":{}}`)
	values := template.Values(map[string]string{"Tag": "one", "Other": "x"}, []string{"Kept"})
	for source, want := range map[string]string{
		`"plain"`: "plain", `true`: "true", `7`: "7", `{"Ref":"Mode"}`: "image", `{"Ref":"Size"}`: "3", `{"Ref":"Tag"}`: "one", `{"Ref":"AWS::Region"}`: "eu-west-1",
		`{"Fn::Sub":"${Tag}-${AWS::Region}!"}`: "one-eu-west-1!", `{"Fn::Join":[":",["tides",{"Ref":"Tag"}]]}`: "tides:one",
		`{"Fn::If":["Image",{"Ref":"Tag"},"b"]}`: "one", `{"Fn::If":["None","a","b"]}`: "b",
		`{"Ref":"Kept"}`: "?", `{"Ref":"Bucket"}`: "?", `{"Ref":"Zones"}`: "?", `{"Ref":"Ids"}`: "?", `{"Ref":"Stored"}`: "?", `{"Ref":"Other"}`: "?", `{"Fn::GetAtt":["Repo","Uri"]}`: "?", `{"Fn::Sub":"${Repo.Uri}"}`: "?", `{"Fn::Sub":"${Mode}${Tag"}`: "?", `{"Fn::Sub":"${Tag"}`: "${Tag", // It names nothing.
		`{"Fn::Join":[":",["tides",{"Ref":"Kept"}]]}`: "?", `{"Fn::Join":[":"]}`: "?", `{"Fn::Join":[1,["a"]]}`: "?", `{"Fn::If":["Unknown","a","b"]}`: "?", `{"Fn::If":["Image"]}`: "?", `["a"]`: "?", `null`: "?", `{"Ref":"Tag","Other":1}`: "?",
	} {
		var value any
		decoder := json.NewDecoder(strings.NewReader(source))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		got, known := values.text(value)
		if !known {
			got = "?"
		}
		if got != want {
			t.Errorf("%s is %q, want %q", source, got, want)
		}
	}
	for name, want := range map[string]string{"Image": "yes", "Three": "yes", "None": "no", "Both": "yes", "OnlyOne": "no", "Either": "yes", "Neither": "no",
		"Unknown": "?", "NotKnown": "?", "Maybe": "?", "MaybeOr": "?", "Loop": "?", "Empty": "?", "Odd": "?", "OddNot": "?", "Text": "?", "Other": "?", "Missing": "?"} {
		holds, known := values.condition(name)
		got := map[bool]string{true: "yes", false: "no"}[holds]
		if !known {
			got = "?"
		}
		if got != want {
			t.Errorf("condition %s: %s, want %s", name, got, want)
		}
	}
}

func TestConditionsThatNeedEachOther(t *testing.T) {
	// A circle leads through the values that a condition compares, and each
	// condition of the chain needs the one before it twice.
	chain := []string{`"Circle":{"Fn::Equals":[{"Fn::If":["Circle","a","b"]},"a"]}`, `"There":{"Fn::Not":[{"Condition":"Back"}]}`, `"Back":{"Fn::Equals":[{"Fn::If":["There","a","b"]},"a"]}`, `"C0":{"Fn::Equals":["a","a"]}`}
	for i := range 60 {
		chain = append(chain, fmt.Sprintf(`"C%d":{"Fn::Equals":[{"Fn::If":["C%d","a","b"]},{"Fn::If":["C%[2]d","a","c"]}]}`, i+1, i))
	}
	chain = append(chain, `"Mine":{"Fn::Equals":[{"Ref":"AWS::AccountId"},"000000000000"]}`)
	values := parseTemplate(t, `{"Conditions":{`+strings.Join(chain, ",")+`},"Resources":{}}`).Values(nil, nil)
	for _, name := range []string{"Circle", "There", "Back", "Mine"} {
		if holds, known := values.condition(name); known {
			t.Errorf("%s is known: %v", name, holds)
		}
	}
	if holds, known := values.condition("C60"); !holds || !known {
		t.Errorf("the end of the chain: %v %v", holds, known)
	}
	if holds, known := values.In("000000000000").condition("Mine"); !holds || !known {
		t.Errorf("a condition on the account: %v %v", holds, known)
	}
}

// functionTemplate declares one function and a condition that the parameter
// Mode decides.
func functionTemplate(properties string) string {
	return `{"Parameters":{"Mode":{"Type":"String"},"Uri":{"Type":"String"}},"Conditions":{"Image":{"Fn::Equals":[{"Ref":"Mode"},"image"]}},
		"Resources":{"Tides":{"Type":"AWS::Lambda::Function","Properties":` + properties + `},"Role":{"Type":"AWS::IAM::Role","Properties":{"Code":{"ImageUri":"no function"}}}}}`
}

func TestAnImageFunctionGetsAStandIn(t *testing.T) {
	template := parseTemplate(t, functionTemplate(`{"FunctionName":"tides","PackageType":"Image","Code":{"ImageUri":{"Fn::Sub":"${Uri}"}},"MemorySize":512,"Architectures":["arm64"],
		"ImageConfig":{"Command":["app.handler"],"EntryPoint":["/bin/start",{"Ref":"Mode"}],"WorkingDirectory":"/srv"},"Tags":[{"Key":"team","Value":"sea"}]}`))
	found, err := template.ImageFunctions(Types, template.Values(map[string]string{"Uri": tideImage, "Mode": "fast"}, nil))
	if err != nil || len(found) != 1 || !found[0].Certain || found[0].URI != tideImage || found[0].Architecture != "arm64" {
		t.Fatalf("%+v, %v", found, err)
	}
	found[0].StandIn("layer:1")
	properties := fields(fields(template.resources["Tides"])["Properties"])
	if got := slices.Sorted(maps.Keys(properties)); !slices.Equal(got, []string{"Architectures", "Code", "FunctionName", "Handler", "Layers", "MemorySize", "Runtime", "Tags"}) {
		t.Errorf("properties %v", got)
	}
	if properties["Runtime"] != "nodejs24.x" || properties["Handler"] != "index.handler" || !reflect.DeepEqual(properties["Layers"], []any{"layer:1"}) {
		t.Errorf("%v", properties)
	}
	code, uri := standInCode(t, properties, tideImage)
	if !reflect.DeepEqual(uri, map[string]any{"Fn::Sub": "${Uri}"}) || !strings.HasSuffix(code, "\n"+functionImage) {
		t.Errorf("%v, %s", uri, code)
	}
	image, config, ok := ParseStandIn(code)
	if want := (ImageConfig{EntryPoint: []string{"/bin/start", "fast"}, Command: []string{"app.handler"}, WorkingDirectory: "/srv"}); !ok || image != tideImage || !reflect.DeepEqual(config, want) {
		t.Errorf("%s %+v, %v", image, config, ok)
	}
	if fields(fields(template.resources["Role"])["Properties"])["Runtime"] != nil {
		t.Error("another resource changed")
	}
}

func TestAnEmptyListRemovesAPartOfTheImage(t *testing.T) {
	for source, want := range map[string]ImageConfig{
		`{"EntryPoint":[],"Command":["app"]}`: {EntryPoint: []string{}, Command: []string{"app"}},
		`{"Command":[]}`:                      {Command: []string{}},
		`{"WorkingDirectory":"/srv"}`:         {WorkingDirectory: "/srv"},
	} {
		template := parseTemplate(t, functionTemplate(`{"Code":{"ImageUri":"a:1"},"ImageConfig":`+source+`}`))
		found, err := template.ImageFunctions(Types, template.Values(nil, nil))
		if err != nil || len(found) != 1 {
			t.Fatalf("%s: %+v, %v", source, found, err)
		}
		found[0].StandIn("layer:1")
		code, _ := standInCode(t, fields(fields(template.resources["Tides"])["Properties"]), "a:1")
		// A nil list is not the same as an empty one.
		if _, config, ok := ParseStandIn(code); !ok || !reflect.DeepEqual(config, want) {
			t.Errorf("%s: %#v, want %#v", source, config, want)
		}
	}
}

func TestAStandInKeepsTheImageOfATag(t *testing.T) {
	const digest = "000000000000.dkr.ecr.us-east-1.localhost:4510/tides@sha256:0123"
	pin := ImagePin{Name: tideImage, Image: digest}
	stack := func(t *testing.T, code string, pin ImagePin, present *Template) *Template {
		t.Helper()
		template := parseTemplate(t, functionTemplate(`{"Code":`+code+`,"ImageConfig":{"Command":["a"]}}`))
		found, err := template.ImageFunctions(Types, template.Values(nil, nil)) // The name of the image is not known.
		if err != nil || len(found) != 1 || found[0].URI != "" {
			t.Fatalf("%+v, %v", found, err)
		}
		if found[0].Pin = pin; present != nil {
			found[0].Keep(present)
		}
		found[0].StandIn("layer:1")
		return template
	}
	line := func(template *Template, name string) string {
		code := fields(fields(template.resources["Tides"])["Properties"])["Code"]
		if branches := conditional(fields(code)); branches != nil {
			code = branches[2]
		}
		text, _ := standInCode(t, map[string]any{"Code": code}, name)
		first, _, _ := strings.Cut(text, "\n")
		return first
	}
	for _, code := range []string{`{"ImageUri":{"Ref":"Uri"}}`, `{"Fn::If":["Image",{"ZipFile":"a"},{"ImageUri":{"Ref":"Uri"}}]}`} {
		present := stack(t, code, pin, nil)
		for name, want := range map[string]string{tideImage: digest, tideImage + "2": tideImage + "2"} {
			if image, config, ok := ParseStandIn(line(present, name)); !ok || image != want || !slices.Equal(config.Command, []string{"a"}) {
				t.Errorf("%s runs %s, %+v, %v", name, image, config, ok)
			}
		}
		if next := stack(t, code, ImagePin{}, present); !reflect.DeepEqual(next.document, present.document) {
			t.Errorf("an update without a change sends %s\ninstead of %s", line(next, tideImage), line(present, tideImage))
		}
		// A stand-in from before the pins, and a name that needs none, stay as they are.
		old := stack(t, code, ImagePin{}, nil)
		if want := imageMark + "eyJDb21tYW5kIjpbImEiXX0= " + tideImage; line(old, tideImage) != want || line(stack(t, code, ImagePin{digest, digest}, nil), tideImage) != want || line(stack(t, code, ImagePin{}, old), tideImage) != want {
			t.Errorf("a stand-in without a pin: %s", line(old, tideImage))
		}
	}
}

// standInCode returns the code of a stand-in for an image, and the value in the
// template that becomes the name of the image.
func standInCode(t *testing.T, properties map[string]any, image string) (code string, uri any) {
	t.Helper()
	join, _ := fields(fields(properties["Code"])["ZipFile"])["Fn::Join"].([]any)
	if len(join) != 2 || join[0] != "" {
		t.Fatalf("the code of the stand-in: %v", properties["Code"])
	}
	parts := join[1].([]any)
	return parts[0].(string) + image + parts[2].(string), parts[1]
}

func TestAConditionChoosesTheImage(t *testing.T) {
	const none = `{"Ref":"AWS::NoValue"}`
	image, zip := `{"ImageUri":{"Ref":"Uri"}}`, `{"S3Bucket":"code","S3Key":"tides.zip"}`
	for name, tc := range map[string]struct {
		order       func(image, other string) string
		mode, other string // the values of Mode for an image and for other code
	}{
		"first":  {func(image, other string) string { return `{"Fn::If":["Image",` + image + `,` + other + `]}` }, "image", "zip"},
		"second": {func(image, other string) string { return `{"Fn::If":["Image",` + other + `,` + image + `]}` }, "zip", "image"},
	} {
		t.Run(name, func(t *testing.T) {
			source := functionTemplate(`{"PackageType":` + tc.order(`"Image"`, none) + `,"Code":` + tc.order(image, zip) + `,"Runtime":` + tc.order(none, `"nodejs22.x"`) + `,"Handler":"app.handler",
				"Architectures":` + tc.order(`["x86_64"]`, `["arm64"]`) + `,"ImageConfig":` + tc.order(`{"Command":["a"]}`, none) + `,"Layers":` + tc.order(none, `["own:1"]`) + `}`)
			template := parseTemplate(t, source)
			if found, err := template.ImageFunctions(Types, template.Values(map[string]string{"Mode": tc.other}, nil)); err != nil || len(found) != 0 {
				t.Errorf("a function with other code: %+v, %v", found, err)
			}
			if found, err := template.ImageFunctions(Types, template.Values(nil, nil)); err != nil || len(found) != 1 || found[0].Certain || found[0].URI != "" {
				t.Errorf("a condition that is not known: %+v, %v", found, err)
			}
			if found, _ := template.ImageFunctions([]string{roleType}, template.Values(map[string]string{"Mode": tc.mode}, nil)); len(found) != 0 {
				t.Error("a type that the emulator provisions was selected")
			}
			found, err := template.ImageFunctions(Types, template.Values(map[string]string{"Mode": tc.mode, "Uri": tideImage}, nil))
			if err != nil || len(found) != 1 || !found[0].Certain || found[0].URI != tideImage || found[0].Architecture != "x86_64" {
				t.Fatalf("%+v, %v", found, err)
			}
			found[0].StandIn("layer:1")
			properties := fields(fields(template.resources["Tides"])["Properties"])
			for _, side := range []struct {
				first bool
				want  string
			}{
				{true, `{"Architectures":["x86_64"],"Code":"stand-in","Handler":"index.handler","Layers":["layer:1"],"Runtime":"nodejs24.x"}`},
				{false, `{"Architectures":["arm64"],"Code":{"S3Bucket":"code","S3Key":"tides.zip"},"Handler":"app.handler","Layers":["own:1"],"Runtime":"nodejs22.x"}`},
			} {
				got := resolve(properties, side.first == (name == "first")).(map[string]any)
				if fields(got["Code"])["ZipFile"] != nil {
					code, _ := standInCode(t, got, tideImage)
					if image, config, ok := ParseStandIn(code); !ok || image != tideImage || !slices.Equal(config.Command, []string{"a"}) {
						t.Errorf("%s %+v", image, config)
					}
					got["Code"] = "stand-in"
				}
				if text, _ := json.Marshal(got); string(text) != side.want {
					t.Errorf("image %v:\n%s\nwant\n%s", side.first, text, side.want)
				}
			}
		})
	}
}

func TestAFunctionThatIsNotCreatedNeedsNoImage(t *testing.T) {
	source := func(properties string) string {
		return strings.Replace(functionTemplate(properties), `"Type":"AWS::Lambda::Function"`, `"Type":"AWS::Lambda::Function","Condition":"Image"`, 1)
	}
	always, chosen := `{"Code":{"ImageUri":"a:1"}}`, `{"Code":{"Fn::If":["Image",{"ImageUri":"a:1"},{"ZipFile":"a"}]}}`
	for _, tc := range []struct {
		properties string
		given      map[string]string
		want       string
	}{
		{always, map[string]string{"Mode": "zip"}, "none"},
		{`{"Code":{"ImageUri":"a:1"},"ImageConfig":{"Command":[{"Ref":"Bucket"}]}}`, map[string]string{"Mode": "zip"}, "none"},
		{always, map[string]string{"Mode": "image"}, "certain"},
		{always, nil, "possible"},
		{chosen, map[string]string{"Mode": "image"}, "certain"},
		{chosen, nil, "possible"},
		// The code is certain, and the function is not.
		{strings.Replace(chosen, `"Image"`, `"Always"`, 1), nil, "possible"},
	} {
		template := parseTemplate(t, strings.Replace(source(tc.properties), `"Conditions":{`, `"Conditions":{"Always":{"Fn::Equals":["a","a"]},`, 1))
		found, err := template.ImageFunctions(Types, template.Values(tc.given, nil))
		got := "none"
		if len(found) == 1 {
			got = map[bool]string{true: "certain", false: "possible"}[found[0].Certain]
		}
		if got != tc.want || err != nil {
			t.Errorf("%s with %v: %s, %v, want %s", tc.properties, tc.given, got, err, tc.want)
		}
	}
}

func TestAConditionalImageKeepsValuesOfOtherConditions(t *testing.T) {
	template := parseTemplate(t, functionTemplate(`{"Code":{"Fn::If":["Image",{"ImageUri":"a:1"},{"S3Bucket":"code"}]},"Architectures":{"Fn::If":["Image",{"Ref":"AWS::NoValue"},["arm64"]]},
		"Layers":{"Fn::If":["Large",["big:1"],["small:1"]]}}`))
	found, err := template.ImageFunctions(Types, template.Values(map[string]string{"Mode": "image"}, nil))
	if err != nil || len(found) != 1 || found[0].Architecture != "x86_64" {
		t.Fatalf("an image without an architecture of its own: %+v, %v", found, err)
	}
	found[0].StandIn("layer:1")
	properties := fields(fields(template.resources["Tides"])["Properties"])
	if got, _ := json.Marshal(properties["Layers"]); string(got) != `{"Fn::If":["Image",["layer:1"],{"Fn::If":["Large",["big:1"],["small:1"]]}]}` {
		t.Errorf("layers under another condition: %s", got)
	}
	for _, name := range []string{"PackageType", "ImageConfig"} {
		if value, ok := properties[name]; ok {
			t.Errorf("the function had no %s, and got %v", name, value)
		}
	}
}

func TestTheImageConfigFollowsItsOwnConditions(t *testing.T) {
	const none = `{"Ref":"AWS::NoValue"}`
	worker := ImageConfig{Command: []string{"worker"}}
	for config, wants := range map[string][2]ImageConfig{ // with the condition, and without it
		`{"Fn::If":["Image",{"Command":["worker"]},` + none + `]}`:                                     {worker, {}},
		`{"Fn::If":["Image",{"Fn::If":["Image",{"Command":["worker"]},` + none + `]},{"Command":[]}]}`: {worker, {Command: []string{}}},
		`{"Command":{"Fn::If":["Image",["worker"],` + none + `]}}`:                                     {worker, {}},
		`{"Command":["worker",{"Fn::If":["Image",` + none + `,"--slow"]}]}`:                            {worker, {Command: []string{"worker", "--slow"}}},
		`{"WorkingDirectory":{"Fn::If":["Image","/srv",` + none + `]}}`:                                {{WorkingDirectory: "/srv"}, {}},
	} {
		for i, mode := range []string{"image", "zip"} {
			for _, code := range []string{`{"ImageUri":"a:1"}`, `{"Fn::If":["Always",{"ImageUri":"a:1"},{"ZipFile":"a"}]}`} {
				template := parseTemplate(t, strings.Replace(functionTemplate(`{"Code":`+code+`,"ImageConfig":`+config+`}`), `"Conditions":{`, `"Conditions":{"Always":{"Fn::Equals":["a","a"]},`, 1))
				found, err := template.ImageFunctions(Types, template.Values(map[string]string{"Mode": mode}, nil))
				if err != nil || len(found) != 1 || !reflect.DeepEqual(found[0].config, wants[i]) {
					t.Errorf("%s with %s: %+v, %v, want %+v", config, mode, found, err, wants[i])
				}
			}
		}
		template := parseTemplate(t, functionTemplate(`{"Code":{"ImageUri":"a:1"},"ImageConfig":`+config+`}`))
		if _, err := template.ImageFunctions(Types, template.Values(nil, nil)); err == nil || !strings.Contains(err.Error(), "depends on a condition that the simulator does not know") {
			t.Errorf("%s with an unknown condition: %v", config, err)
		}
	}
}

// resolve gives every Fn::If its first or its second value.
func resolve(value any, first bool) any {
	if arguments := conditional(fields(value)); arguments != nil {
		if first {
			return resolve(arguments[1], first)
		}
		return resolve(arguments[2], first)
	}
	switch v := value.(type) {
	case map[string]any:
		result := map[string]any{}
		for name, member := range v {
			if member = resolve(member, first); fields(member)["Ref"] != "AWS::NoValue" {
				result[name] = member
			}
		}
		return result
	case []any:
		result := []any{}
		for _, item := range v {
			if item = resolve(item, first); fields(item)["Ref"] != "AWS::NoValue" {
				result = append(result, item)
			}
		}
		return result
	}
	return value
}

func TestImageFunctionsThatCannotBeReplaced(t *testing.T) {
	const image = `"Code":{"ImageUri":"a"}`
	for want, properties := range map[string]string{
		"both kinds of code":        `{"Code":{"Fn::If":["Image",{"ImageUri":"a"},{"ImageUri":"b"}]}}`,
		"condition within another":  `{"Code":{"Fn::If":["Image",{"Fn::If":["Image",{"ImageUri":"a"},{"ZipFile":"b"}]},{"ZipFile":"c"}]}}`,
		"Combine both into one":     `{"Code":{"Fn::If":["Image",{"ImageUri":"a"},{"Fn::If":["Image",{"ZipFile":"b"},{"ImageUri":"c"}]}]}}`,
		"list as its Command":       `{` + image + `,"ImageConfig":{"Command":"a"}}`,
		"list as its EntryPoint":    `{` + image + `,"ImageConfig":{"EntryPoint":"a"}}`,
		"Command in ImageConfig":    `{` + image + `,"ImageConfig":{"Command":[{"Ref":"Bucket"}]}}`,
		"WorkingDirectory in Image": `{` + image + `,"ImageConfig":{"WorkingDirectory":{"Ref":"Bucket"}}}`,
	} {
		template := parseTemplate(t, functionTemplate(properties))
		if _, err := template.ImageFunctions(Types, template.Values(nil, nil)); err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "Tides: ") {
			t.Errorf("%s: %v", properties, err)
		}
	}
	for _, properties := range []string{`{"Code":{"ZipFile":"a"},"Tags":{"Fn::If":["Image",[],[]]}}`, `{"Code":{"Fn::If":["Image",{"Fn::If":["Image",{"ZipFile":"a"},{"ZipFile":"b"}]},{"ZipFile":"c"}]}}`} {
		template := parseTemplate(t, functionTemplate(properties))
		if found, err := template.ImageFunctions(Types, template.Values(nil, nil)); err != nil || len(found) != 0 {
			t.Errorf("a function without an image: %v, %v", found, err)
		}
	}
	for code, want := range map[string]string{
		imageMark + "e30= a:1\ncode": "a:1", imageMark + "e30= a:1": "a:1", "e30= a:1\n": "", "": "", "\n" + imageMark + "e30= a:1": "", imageMark + "e30= \n": "", imageMark + "e30=\n": "",
		imageMark + "e30= a:1 b\n": "", imageMark + "! a:1\n": "", imageMark + "bm90IGpzb24= a:1\n": "",
	} {
		if image, _, ok := ParseStandIn(code); image != want || ok != (want != "") {
			t.Errorf("%q: %q, %v", code, image, ok)
		}
	}
}
