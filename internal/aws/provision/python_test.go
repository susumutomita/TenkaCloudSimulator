package provision

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func pack(t *testing.T, files ...string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, name := range files {
		file, err := writer.Create(name)
		if err == nil && !strings.HasSuffix(name, "/") {
			_, err = file.Write([]byte("content of " + name))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(writer.SetComment("kept as it is"), writer.Close()); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func unpack(t *testing.T, archive []byte) (names []string, content map[string]string) {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	content = map[string]string{}
	for _, file := range reader.File {
		open, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(open)
		if err != nil {
			t.Fatal(err)
		}
		names, content[file.Name] = append(names, file.Name), string(data)
	}
	return names, content
}

func TestPortableLayerReplacesTheNativeModule(t *testing.T) {
	const packages = "python/lib/python3.13/site-packages/"
	source := pack(t, "python/", packages+"pydantic_core/__init__.py", packages+"pydantic_core/_pydantic_core.cpython-313-aarch64-linux-gnu.so",
		packages+"pydantic_core/_pydantic_core/__init__.pyi", packages+"pydantic_core-2.50.5.dist-info/METADATA", "python/other.cpython-313-aarch64-linux-gnu.so")
	first, err := PortableLayer(source)
	second, again := PortableLayer(source)
	if err != nil || again != nil || !bytes.Equal(first, second) {
		t.Fatalf("%v %v: the archive is not stable", err, again)
	}
	names, content := unpack(t, first)
	before, original := unpack(t, source)
	before[2] = packages + "pydantic_core/_pydantic_core.py"
	before = before[:len(before)-1] // the other native module
	if !reflect.DeepEqual(names, before) {
		t.Fatalf("got %q, want %q", names, before)
	}
	if content[before[2]] != string(pydanticCore) {
		t.Errorf("unexpected module of %d bytes", len(content[before[2]]))
	}
	for name, text := range original {
		if other, ok := content[name]; ok && other != text {
			t.Errorf("%s changed", name)
		}
	}
}

func TestPortableLayerReplacesEachPackageDirectory(t *testing.T) {
	const release, module = "pydantic_core-2.50.5.dist-info/METADATA", "pydantic_core/_pydantic_core"
	for name, test := range map[string]struct{ files, want []string }{
		"without a tag":    {[]string{"python/" + module + ".so", "python/" + release}, []string{"python/" + module + ".py", "python/" + release}},
		"at the top":       {[]string{release, module + ".abi3.so"}, []string{release, module + ".py"}},
		"two directories":  {[]string{"a/" + module + ".so", "a/" + release, "b/" + module + ".x.so", "b/" + release}, []string{"a/" + module + ".py", "a/" + release, "b/" + module + ".py", "b/" + release}},
		"two platforms":    {[]string{"python/" + module + ".x.so", "python/" + module + ".y.so", "python/" + release}, []string{"python/" + module + ".py", "python/" + release}},
		"module after it":  {[]string{"python/" + module + ".so", "python/" + module + ".py", "python/" + release}, []string{"python/" + module + ".py", "python/" + release}},
		"module before it": {[]string{"python/" + module + ".py", "python/" + module + ".so", "python/" + release}, []string{"python/" + module + ".py", "python/" + release}},
		"an older version": {[]string{"python/" + module + ".so", "python/pydantic_core-2.50.4.dist-info/METADATA"}, []string{"python/" + module + ".py", "python/pydantic_core-2.50.4.dist-info/METADATA"}},
		"another module":   {[]string{"a/" + module + ".so", "a/" + release, "b/" + module + ".py"}, []string{"a/" + module + ".py", "a/" + release, "b/" + module + ".py"}},
	} {
		got, err := PortableLayer(pack(t, test.files...))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		names, content := unpack(t, got)
		if !reflect.DeepEqual(names, test.want) {
			t.Errorf("%s: got %q, want %q", name, names, test.want)
		}
		want := string(pydanticCore)
		if slices.ContainsFunc(names, func(name string) bool { return strings.Contains(name, "2.50.4") }) {
			want = strings.Replace(want, `__version__ = "2.50.5"`, `__version__ = "2.50.4"`, 1)
		}
		for _, file := range names {
			native := strings.TrimSuffix(file, "py") + "so"
			if replaced := strings.HasSuffix(file, ".py") && (slices.Contains(test.files, native) || !slices.Contains(test.files, file)); replaced != (content[file] == want) {
				t.Errorf("%s: %s has %d bytes", name, file, len(content[file]))
			}
		}
	}
}

func TestPortableLayerRefusesOtherVersions(t *testing.T) {
	const module = "pydantic_core/_pydantic_core.so"
	for name, files := range map[string][]string{
		"no version":              {"python/" + module},
		"older":                   {"python/" + module, "python/pydantic_core-2.41.5.dist-info/METADATA"},
		"of the other path":       {"a/" + module, "b/pydantic_core-2.50.5.dist-info/METADATA"},
		"two versions":            {"python/pydantic_core-2.50.5.dist-info/METADATA", "python/" + module, "python/pydantic_core-2.41.5.dist-info/METADATA"},
		"one is older":            {"a/" + module, "a/pydantic_core-2.50.5.dist-info/METADATA", "b/" + module, "b/pydantic_core-2.41.5.dist-info/METADATA"},
		"one is older, before it": {"b/" + module, "b/pydantic_core-2.41.5.dist-info/METADATA", "a/" + module, "a/pydantic_core-2.50.5.dist-info/METADATA"},
	} {
		if _, err := PortableLayer(pack(t, files...)); err == nil || !strings.Contains(err.Error(), "can only replace the versions 2.50.4 and 2.50.5") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Tenka downloads the public layers of its catalog and replaces the module in them.
func TestPortableLayerTakesThePublicLayers(t *testing.T) {
	catalog, err := os.ReadFile("../publiclayer/layers.json")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`"pydantic_core-([^-]+)-`).FindAllSubmatch(catalog, -1)
	for _, release := range found {
		if !slices.Contains(pydanticVersions, string(release[1])) {
			t.Fatalf("a layer has version %s", release[1])
		}
	}
	if len(found) == 0 {
		t.Error("no layer has the module")
	}
}

func TestPortableLayerLeavesOtherArchives(t *testing.T) {
	for _, files := range [][]string{
		{"python/tools.py"},
		{"python/pydantic_core/_pydantic_core.py", "python/pydantic_core-2.50.5.dist-info/METADATA"},
		{"python/pydantic_core/_pydantic_coreXso", "python/other.sock", "python/so"},
		{"python/notpydantic_core/_pydantic_core.x.so"}, // A layer cannot be empty.
		{"python/pydantic_core/_pydantic_core.x.so/file"},
	} {
		source := pack(t, files...)
		if got, err := PortableLayer(source); err != nil || !bytes.Equal(got, source) {
			t.Errorf("%q: %v", files, err)
		}
	}
	native := []string{"python/tools.py", "python/tools.libs/libssl.so.3", "python/pydantic_core/x_pydantic_core.so", "python/rust.abi3.so"}
	got, err := PortableLayer(pack(t, native...))
	if err != nil {
		t.Fatal(err)
	}
	if names, _ := unpack(t, got); !reflect.DeepEqual(names, native[:1]) {
		t.Errorf("a layer with native modules has %q", names)
	}
	if _, err := PortableLayer([]byte("text")); err == nil {
		t.Error("accepted text")
	}
	damaged := pack(t, "python/pydantic_core/_pydantic_core.x.so", "python/pydantic_core-2.50.5.dist-info/METADATA")
	damaged[0] = 0 // The local header of the replaced file is not read.
	if _, err := PortableLayer(damaged); err != nil {
		t.Error(err)
	}
	damaged[bytes.LastIndex(damaged[:bytes.Index(damaged, []byte("PK\x01\x02"))], []byte("PK\x03\x04"))] = 0
	if _, err := PortableLayer(damaged); err == nil {
		t.Error("accepted a damaged file")
	}
}

func TestPortableLayerLeavesTypeVariablesToTheRuntime(t *testing.T) {
	const line = `_PEP_696_IMPLEMENTED = sys.version_info >= (3, 13, 0, "beta")`
	archive := func(content string) []byte {
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		file, err := writer.Create("python/typing_extensions.py")
		if err == nil {
			_, err = io.WriteString(file, content)
		}
		if err := errors.Join(err, writer.Close()); err != nil {
			t.Fatal(err)
		}
		return archive.Bytes()
	}
	changed, err := PortableLayer(archive("import typing\n" + line + "\nif _PEP_696_IMPLEMENTED:\n"))
	if err != nil {
		t.Fatal(err)
	}
	names, content := unpack(t, changed)
	if want := "import typing\n" + line + ` or hasattr(typing.TypeVar, "has_default")` + "\nif _PEP_696_IMPLEMENTED:\n"; !slices.Equal(names, []string{"python/typing_extensions.py"}) || content[names[0]] != want {
		t.Errorf("%q", content)
	}
	// A later release can decide in another way.
	same := archive("import typing\n    " + line + "\n")
	if got, err := PortableLayer(same); err != nil || !reflect.DeepEqual(second(unpack(t, got)), second(unpack(t, same))) {
		t.Errorf("%v: changed %q", err, got)
	}
}

func second[A, B any](_ A, b B) B { return b }

func TestThePackageFindsInlineCode(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no Python")
	}
	root := t.TempDir()
	for path, source := range map[string]string{
		"layer/tenka_python/__init__.py": string(pythonRuntime),
		"task/tenka_python/index.py":     "import index\nname = __name__\ndef handler():\n    return name, index.name\n",
		"task/app.py":                    "name = __name__\n",
	} {
		file := filepath.Join(root, path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(source), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command(python, "-c", "import importlib\nprint(importlib.import_module('tenka_python.index').handler(), importlib.import_module('tenka_python.app').name)")
	command.Env = []string{"LAMBDA_TASK_ROOT=" + root + "/task", "PYTHONPATH=" + root + "/task:" + root + "/layer", "PYTHONDONTWRITEBYTECODE=1"}
	if output, err := command.CombinedOutput(); err != nil || string(output) != "('index', 'index') app\n" {
		t.Errorf("%v %s", err, output)
	}
}
