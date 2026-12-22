package provision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestAdaptLoadsTheLayerOfARuntime(t *testing.T) {
	const preload = "--require=/opt/nodejs/tenka-compat.cjs"
	layers := map[string]string{"tenka-node-compat": "layer", "tenka-python-compat": "python"}
	for source, want := range map[string]string{
		`{"Runtime":"nodejs24.x"}`:                  `{"Runtime":"nodejs24.x","Layers":["layer"],"Environment":{"Variables":{"NODE_OPTIONS":"` + preload + `"}}}`,
		`{"Runtime":"nodejs24.x","Environment":{}}`: `{"Runtime":"nodejs24.x","Layers":["layer"],"Environment":{"Variables":{"NODE_OPTIONS":"` + preload + `"}}}`,
		`{"Runtime":"nodejs22.x","Layers":[{"Ref":"L"}],"Environment":{"Variables":{"A":"b"}}}`: `{"Runtime":"nodejs22.x","Layers":[{"Ref":"L"},"layer"],"Environment":{"Variables":{"A":"b","NODE_OPTIONS":"` + preload + `"}}}`,
		`{"Runtime":"nodejs22.x","Environment":{"Variables":{"NODE_OPTIONS":"--x"}}}`:           `{"Runtime":"nodejs22.x","Layers":["layer"],"Environment":{"Variables":{"NODE_OPTIONS":{"Fn::Join":[" ",["` + preload + `","--x"]]}}}}`,
		`{"Runtime":"nodejs22.x","Layers":{"Ref":"L"}}`:                                         "",
		`{"Runtime":"nodejs22.x","Layers":["1","2","3","4","5"]}`:                               "",
		`{"Runtime":"nodejs22.x","Environment":{"Variables":{"Fn::If":["C",{"A":"b"},{}]}}}`:    "",
		`{"Runtime":"nodejs22.x","Environment":{"Fn::If":["C",{"Variables":{}},{"Ref":"X"}]}}`:  "",
		`{"Runtime":"nodejs22.x","Environment":{"Ref":"X"}}`:                                    "",
		`{"Runtime":"python3.13"}`: `{"Runtime":"python3.13","Layers":["python"]}`,
		`{"Runtime":"python3.12","Layers":[{"Ref":"L"}],"Environment":{"Ref":"X"}}`: `{"Runtime":"python3.12","Layers":[{"Ref":"L"},"python"],"Environment":{"Ref":"X"}}`,
		`{"Runtime":"python3.12","Layers":{"Ref":"L"}}`:                             "",
		`{"Runtime":"python3.12","Layers":["1","2","3","4","5"]}`:                   "",
		`{"Runtime":"java21"}`: "",
		`{"Runtime":{"Ref":"Runtime"},"Environment":{"Variables":{}}}`: "",
		`{"PackageType":"Image","Code":{"ImageUri":"x"}}`:              "",
	} {
		template := parse(t, `{"Resources":{"F":{"Type":"AWS::Lambda::Function","Properties":`+source+`}}}`)
		if template.Adapt([]string{roleType}, layers) {
			t.Errorf("%s: an unselected type changed", source)
		}
		changed := template.Adapt(Types, layers)
		rendered, err := template.Render(Types, nil, nil, "", "", "key")
		if err != nil {
			t.Fatal(err)
		}
		expected := want
		if want == "" {
			expected = source
		}
		if got := at(decoded(t, rendered), "Resources", "F", "Properties"); changed != (want != "") || !reflect.DeepEqual(got, any(decoded(t, []byte(expected)))) {
			t.Errorf("%s: changed %v, got %v", source, changed, got)
		}
	}
}

func TestCompatLayersNamesEachRuntimeOnce(t *testing.T) {
	const function = `"%d":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"%s"}},`
	for want, runtimes := range map[string][]string{
		"[]":                    {"java21", "provided.al2023"},
		"[tenka-node-compat]":   {"nodejs24.x", "nodejs22.x"},
		"[tenka-python-compat]": {"python3.13", "java21"},
		"[tenka-node-compat tenka-python-compat]": {"python3.13", "nodejs24.x", "python3.12"},
	} {
		functions := ""
		for i, runtime := range runtimes {
			functions += fmt.Sprintf(function, i, runtime)
		}
		template := parse(t, `{"Resources":{`+functions+`"R":{"Type":"AWS::IAM::Role","Properties":{"Runtime":"nodejs24.x"}}}}`)
		if got := fmt.Sprint(template.CompatLayers(Types)); got != want {
			t.Errorf("%v: got %s, want %s", runtimes, got, want)
		}
		if got := template.CompatLayers([]string{roleType}); len(got) != 0 {
			t.Errorf("%v: unselected functions need %v", runtimes, got)
		}
	}
}

func TestCompatLayerIsStable(t *testing.T) {
	const stream, egress = "require(\"./tenka-stream.cjs\");\n", "require(\"./tenka-egress.cjs\");\n"
	for name, want := range map[string]map[string]string{
		// The file that NODE_OPTIONS loads needs the others in this order.
		"tenka-node-compat":   {"nodejs/tenka-compat.cjs": string(nodeCompat) + stream, "nodejs/tenka-stream.cjs": string(nodeStream)},
		EgressLayer:           {"nodejs/tenka-compat.cjs": string(nodeCompat) + stream + egress, "nodejs/tenka-stream.cjs": string(nodeStream), "nodejs/tenka-egress.cjs": string(nodeEgress)},
		"tenka-python-compat": {"python/pkgutil.py": string(pythonCompat)},
	} {
		first, err := CompatLayer(name)
		second, again := CompatLayer(name)
		if err != nil || again != nil || !bytes.Equal(first, second) {
			t.Fatalf("%s: %v %v", name, err, again)
		}
		names, content := unpack(t, first)
		for file, text := range want {
			if content[file] != text || len(text) < 1000 {
				t.Errorf("%s: %s has %d bytes", name, file, len(content[file]))
			}
		}
		// TestNodeLayerHasThePackageOfStreamConsumers checks the packages.
		names = slices.DeleteFunc(names, func(file string) bool { return strings.HasPrefix(file, "nodejs/node_modules/") })
		if len(names) != len(want) {
			t.Errorf("%s: %q", name, names)
		}
	}
	if archive, err := CompatLayer("Tools"); archive != nil || err != nil {
		t.Errorf("another layer: %d bytes, %v", len(archive), err)
	}
}

// The runtime finds stream/consumers like a module of a package.
func TestNodeLayerHasThePackageOfStreamConsumers(t *testing.T) {
	archive, err := CompatLayer(NodeLayer)
	if err != nil {
		t.Fatal(err)
	}
	_, content := unpack(t, archive)
	for _, name := range []string{"stream", "node:stream"} {
		folder := "nodejs/node_modules/" + name
		var manifest struct {
			Exports map[string]map[string]string
		}
		if err := json.Unmarshal([]byte(content[folder+"/package.json"]), &manifest); err != nil {
			t.Fatal(err)
		}
		entry := manifest.Exports["./consumers"]
		required, imported := path.Join(folder, entry["require"]), path.Join(folder, entry["import"])
		_, target, _ := strings.Cut(content[required], "require(\"")
		target, member, _ := strings.Cut(target, "\")")
		if content[path.Join(folder, target)] != string(nodeStream) || member != ".consumers;\n" {
			t.Errorf("%s: %q", required, content[required])
		}
		if !strings.Contains(content[imported], "from \"./"+path.Base(required)+"\"") || !strings.Contains(content[imported], "{arrayBuffer, blob, buffer, bytes, json, text}") {
			t.Errorf("%s: %q", imported, content[imported])
		}
	}
}
