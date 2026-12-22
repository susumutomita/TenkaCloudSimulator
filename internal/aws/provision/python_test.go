package provision

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"reflect"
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

func TestPortablePydanticReplacesTheNativeModule(t *testing.T) {
	const packages = "python/lib/python3.13/site-packages/"
	source := pack(t, "python/", packages+"pydantic_core/__init__.py", packages+"pydantic_core/_pydantic_core.cpython-313-aarch64-linux-gnu.so",
		packages+"pydantic_core/_pydantic_core/__init__.pyi", packages+"pydantic_core-2.99.1.dist-info/METADATA", "python/other.cpython-313-aarch64-linux-gnu.so")
	first, err := PortablePydantic(source)
	second, again := PortablePydantic(source)
	if err != nil || again != nil || !bytes.Equal(first, second) {
		t.Fatalf("%v %v: the archive is not stable", err, again)
	}
	names, content := unpack(t, first)
	before, original := unpack(t, source)
	before[2] = packages + "pydantic_core/_pydantic_core.py"
	if !reflect.DeepEqual(names, before) {
		t.Fatalf("got %q, want %q", names, before)
	}
	module := content[before[2]]
	if !strings.Contains(module, "\n__version__ = \"2.99.1\"\n") || strings.Count(module, "\n__version__ = ") != 1 || len(module) < 100000 {
		t.Errorf("unexpected module of %d bytes", len(module))
	}
	for name, text := range original {
		if other, ok := content[name]; ok && other != text {
			t.Errorf("%s changed", name)
		}
	}
}

func TestPortablePydanticLeavesOtherArchives(t *testing.T) {
	for _, files := range [][]string{
		{"python/tools.py"},
		{"python/pydantic_core/_pydantic_core.py", "python/pydantic_core-2.50.5.dist-info/METADATA"},
		{"python/notpydantic_core/_pydantic_core.x.so"},
		{"python/pydantic_core/_pydantic_core.x.so/file"},
	} {
		source := pack(t, files...)
		if got, err := PortablePydantic(source); err != nil || !bytes.Equal(got, source) {
			t.Errorf("%q: %v", files, err)
		}
	}
	if _, err := PortablePydantic([]byte("text")); err == nil {
		t.Error("accepted text")
	}
	damaged := pack(t, "python/pydantic_core/_pydantic_core.x.so", "python/tools.py")
	damaged[0] = 0 // The local header of the replaced file is not read.
	if _, err := PortablePydantic(damaged); err != nil {
		t.Error(err)
	}
	damaged[bytes.LastIndex(damaged[:bytes.Index(damaged, []byte("PK\x01\x02"))], []byte("PK\x03\x04"))] = 0
	if _, err := PortablePydantic(damaged); err == nil {
		t.Error("accepted a damaged file")
	}
}
