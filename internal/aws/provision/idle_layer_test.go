package provision

import (
	"reflect"
	"strings"
	"testing"
)

// AWS CDK writes one function for all bucket deployments of a stack, and a layer
// version with the AWS CLI for each of them.
func TestTheFunctionOfADeploymentGetsNoLayer(t *testing.T) {
	const (
		cli      = `{"S3Bucket":"assets","S3Key":"cli.zip"}`
		small    = `{"S3Bucket":"assets","S3Key":"handler.zip"}`
		function = `"Fn":{"Type":"AWS::Lambda::Function","Properties":{"Code":` + small + `,"Layers":[{"Ref":"Used"}]}}`
		used     = `"Used":{"Type":"AWS::Lambda::LayerVersion","Properties":{"Content":` + cli + `}}`
		spare    = `"Spare":{"Type":"AWS::Lambda::LayerVersion","Properties":{"Content":` + cli + `}}`
		deploy   = `"Deploy":{"Type":"Custom::CDKBucketDeployment","Properties":{"ServiceToken":{"Fn::GetAtt":["Fn","Arn"]}}}`
		other    = `"Other":{"Type":"AWS::Lambda::Function","Properties":{"Layers":[{"Ref":"Used"}]}}`
	)
	layer := func(content string) string { return `{"Content":` + content + `}` }
	for name, test := range map[string]struct {
		resources, more string
		want            map[string]string // the properties by logical ID
	}{
		"only deployments": {function + "," + used + "," + spare + "," + deploy, "",
			map[string]string{"Fn": `{"Code":` + small + `}`, "Used": layer(small), "Spare": layer(small)}},
		"a layer with other files": {function + "," + used + "," + strings.Replace(spare, "cli.zip", "tide.zip", 1) + "," + deploy, "",
			map[string]string{"Used": layer(small), "Spare": layer(`{"S3Bucket":"assets","S3Key":"tide.zip"}`)}},
		"another function has the layer": {function + "," + used + "," + spare + "," + deploy + "," + other, "",
			map[string]string{"Fn": `{"Code":` + small + `,"Layers":[{"Ref":"Used"}]}`, "Used": layer(cli), "Spare": layer(cli)}},
		"an output names a layer": {function + "," + used + "," + spare + "," + deploy, `,"Outputs":{"O":{"Value":{"Fn::Sub":"${Spare}"}}}`,
			map[string]string{"Fn": `{"Code":` + small + `}`, "Used": layer(small), "Spare": layer(cli)}},
		"somebody else calls the function": {function + "," + used + "," + deploy, `,"Outputs":{"O":{"Value":{"Fn::GetAtt":"Fn.Arn"}}}`,
			map[string]string{"Fn": `{"Code":` + small + `,"Layers":[{"Ref":"Used"}]}`, "Used": layer(cli)}},
		"a layer of another account stays": {strings.Replace(function, `{"Ref":"Used"}`, `"arn:tide",{"Ref":"Used"}`, 1) + "," + used + "," + deploy, "",
			map[string]string{"Fn": `{"Code":` + small + `,"Layers":["arn:tide"]}`, "Used": layer(small)}},
		"code in the template": {strings.Replace(function, small, `{"ZipFile":"tide"}`, 1) + "," + used + "," + deploy, "",
			map[string]string{"Fn": `{"Code":{"ZipFile":"tide"}}`, "Used": layer(cli)}},
		"a layer with a name": {function + "," + used + "," + strings.Replace(spare, `"Content"`, `"LayerName":"tide","Content"`, 1) + "," + deploy, "",
			map[string]string{"Used": layer(small), "Spare": `{"LayerName":"tide","Content":` + cli + `}`}},
		"two functions with one layer": {function + "," + strings.Replace(function, `"Fn"`, `"Two"`, 1) + "," + used + "," + deploy + "," + strings.NewReplacer(`"Deploy"`, `"Again"`, `"Fn"`, `"Two"`).Replace(deploy), "",
			map[string]string{"Fn": `{"Code":` + small + `}`, "Two": `{"Code":` + small + `}`, "Used": layer(small)}},
		"a version of the code": {strings.Replace(function, `"handler.zip"`, `"handler.zip","S3ObjectVersion":"7"`, 1) + "," + used + "," + deploy, "",
			map[string]string{"Used": layer(`{"S3Bucket":"assets","S3Key":"handler.zip","S3ObjectVersion":"7"}`)}},
		"layers under a condition": {strings.Replace(function, `[{"Ref":"Used"}]`, `{"Fn::If":["C",[{"Ref":"Used"}],[]]}`, 1) + "," + used + "," + deploy, "",
			map[string]string{"Used": layer(cli)}},
	} {
		source := `{"Resources":{` + test.resources + `}` + test.more + `}`
		template := parse(t, source)
		custom, err := template.Custom(Types)
		if err != nil {
			t.Fatal(name, err)
		}
		rendered, err := template.Render(Types, nil, custom, "topic", "s", "key")
		if err != nil {
			t.Fatal(name, err)
		}
		got := decoded(t, rendered)
		for id, want := range test.want {
			if have := at(got, "Resources", id, "Properties"); !reflect.DeepEqual(have, decoded(t, []byte(want))) {
				t.Errorf("%s: %s has %v, want %s", name, id, have, want)
			}
		}
		if original, ok := Original(rendered, "key"); !ok || string(original) != source {
			t.Errorf("%s: the original template is lost", name)
		}
	}

	// The emulator does the work itself, so the function needs all it has.
	source := `{"Resources":{` + function + "," + used + "," + deploy + `}}`
	rendered, err := parse(t, source).Render([]string{roleType}, nil, nil, "topic", "s", "key")
	if err != nil || !reflect.DeepEqual(at(decoded(t, rendered), "Resources"), at(decoded(t, []byte(source)), "Resources")) {
		t.Errorf("%s, %v", rendered, err)
	}
}
