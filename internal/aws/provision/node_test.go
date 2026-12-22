package provision

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"reflect"
	"testing"
)

func TestAdaptLoadsTheNodeLayer(t *testing.T) {
	const preload = "--require=/opt/nodejs/tenka-compat.cjs"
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
		`{"Runtime":"python3.13"}`:                                     "",
		`{"Runtime":{"Ref":"Runtime"},"Environment":{"Variables":{}}}`: "",
		`{"PackageType":"Image","Code":{"ImageUri":"x"}}`:              "",
	} {
		template := parse(t, `{"Resources":{"F":{"Type":"AWS::Lambda::Function","Properties":`+source+`}}}`)
		if template.Adapt([]string{roleType}, "layer") {
			t.Errorf("%s: an unselected type changed", source)
		}
		changed := template.Adapt(Types, "layer")
		rendered, err := template.Render(Types, nil, nil, "")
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

func TestNodeFunctions(t *testing.T) {
	const function = `{"Resources":{"F":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"%s"}},"R":{"Type":"AWS::IAM::Role","Properties":{"Runtime":"nodejs24.x"}}}}`
	node, python := parse(t, fmt.Sprintf(function, "nodejs24.x")), parse(t, fmt.Sprintf(function, "python3.13"))
	if !node.NodeFunctions(Types) || node.NodeFunctions([]string{roleType}) || python.NodeFunctions(Types) {
		t.Error("wrong functions")
	}
}

func TestNodeCompatIsStable(t *testing.T) {
	first, err := NodeCompat()
	second, again := NodeCompat()
	if err != nil || again != nil || !bytes.Equal(first, second) {
		t.Fatalf("%v %v", err, again)
	}
	archive, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	if err != nil || len(archive.File) != 1 || "/opt/"+archive.File[0].Name != "/opt/nodejs/tenka-compat.cjs" {
		t.Fatalf("%v %+v", err, archive)
	}
	file, err := archive.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	if text, err := io.ReadAll(file); err != nil || !bytes.Equal(text, nodeCompat) {
		t.Errorf("%v %q", err, text)
	}
}
