package publiclayer

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const tideLayer = "123456789012:layer:Tides:7"

func wheel(t *testing.T, files ...string) []byte {
	t.Helper()
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	for _, name := range files {
		file, err := writer.Create(name)
		if err == nil {
			_, err = io.WriteString(file, "content of "+name)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// claims returns a wheel whose file has a size only in its header.
func claims(t *testing.T, name string, size uint64) []byte {
	t.Helper()
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	if _, err := writer.CreateRaw(&zip.FileHeader{Name: name, UncompressedSize64: size}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// index serves packages and counts the downloads.
type index struct {
	server    *httptest.Server
	packages  map[string][]byte
	downloads int
	catalog   catalog
}

func newIndex(t *testing.T, packages map[string][]byte) *index {
	t.Helper()
	i := &index{packages: packages}
	i.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.downloads++
		data, ok := i.packages[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(i.server.Close)
	i.catalog.Files = map[string]source{}
	names := []string{}
	for name, data := range packages {
		digest := sha256.Sum256(data)
		i.catalog.Files[name] = source{i.server.URL + "/" + name, hex.EncodeToString(digest[:])}
		names = append(names, name)
	}
	slices.Sort(names)
	i.catalog.Layers = append(i.catalog.Layers, struct {
		Name  string
		Files []string
	}{tideLayer, names})
	return i
}

func (i *index) store(t *testing.T, directory string) *Store {
	t.Helper()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	s := Open(root)
	t.Cleanup(s.Close)
	s.catalog = i.catalog
	return s
}

func entries(t *testing.T, archive []byte) map[string]string {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range reader.File {
		content, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(content)
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = string(data)
	}
	return files
}

func TestArchiveInstallsThePackagesOnce(t *testing.T) {
	i := newIndex(t, map[string][]byte{
		"moon-1-py3-none-any.whl": wheel(t, "moon/__init__.py", "moon/__pycache__/x.pyc", "moon/tests/test_moon.py", "moon-1.data/scripts/moon", "moon-1.data/headers/moon.h", "moon-1.data/purelib/phase.py", "moon-1.dist-info/METADATA"),
		"tide-2-cp312.whl":        wheel(t, "tide/_native.so", "tide-2.data/platlib/tide/level.py", "tests/__init__.py"),
	})
	directory := t.TempDir()
	first, err := i.store(t, directory).Archive(t.Context(), "arn:aws:lambda:eu-west-1:"+tideLayer)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range reader.File {
		if want := map[bool]os.FileMode{true: 0o755, false: 0o644}[file.Name == "python/tide/_native.so"]; file.Mode() != want {
			t.Errorf("%s has the mode %v", file.Name, file.Mode())
		}
	}
	kept, err := os.ReadDir(directory)
	if err != nil || len(kept) != 2 {
		t.Errorf("stored %v %v", kept, err)
	}
	for _, file := range kept {
		if info, err := file.Info(); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", file.Name(), info, err)
		}
	}
	files := entries(t, first)
	want := map[string]string{
		"python/moon/__init__.py": "moon/__init__.py", "python/phase.py": "moon-1.data/purelib/phase.py", "python/moon-1.dist-info/METADATA": "moon-1.dist-info/METADATA",
		"python/tide/_native.so": "tide/_native.so", "python/tide/level.py": "tide-2.data/platlib/tide/level.py",
	}
	if len(files) != len(want) {
		t.Errorf("files: %v", files)
	}
	for name, from := range want {
		if files[name] != "content of "+from {
			t.Errorf("%s: %q", name, files[name])
		}
	}
	// The next start finds the packages, and every Region has the same layer.
	second, err := i.store(t, directory).Archive(t.Context(), "arn:aws:lambda:us-east-1:"+tideLayer)
	if err != nil || !bytes.Equal(first, second) || i.downloads != 2 {
		t.Errorf("second archive: equal %t, %d downloads, %v", bytes.Equal(first, second), i.downloads, err)
	}
	// Somebody changed a stored package.
	for name := range i.packages {
		if err := os.WriteFile(filepath.Join(directory, i.catalog.Files[name].SHA256+".whl"), []byte("other"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	third, err := i.store(t, directory).Archive(t.Context(), "arn:aws:lambda:us-east-1:"+tideLayer)
	if err != nil || !bytes.Equal(first, third) || i.downloads != 4 {
		t.Errorf("third archive: equal %t, %d downloads, %v", bytes.Equal(first, third), i.downloads, err)
	}
}

func TestArchiveRefusesWhatItCannotTrust(t *testing.T) {
	arn := "arn:aws:lambda:us-east-1:" + tideLayer
	for name, test := range map[string]struct {
		packages map[string][]byte
		change   func(*index)
		want     string
	}{
		"other content": {map[string][]byte{"a.whl": wheel(t, "a.py")}, func(i *index) { i.packages["a.whl"] = wheel(t, "b.py") }, "its SHA-256 differs"},
		"no package":    {map[string][]byte{"a.whl": wheel(t, "a.py")}, func(i *index) { delete(i.packages, "a.whl") }, "404 Not Found"},
		"no server":     {map[string][]byte{"a.whl": wheel(t, "a.py")}, func(i *index) { i.server.Close() }, "cannot download the package a.whl"},
		"bad address":   {map[string][]byte{"a.whl": wheel(t, "a.py")}, func(i *index) { i.catalog.Files["a.whl"] = source{URL: "http://%"} }, "cannot download the package a.whl"},
		"no entry":      {map[string][]byte{"a.whl": wheel(t, "a.py")}, func(i *index) { delete(i.catalog.Files, "a.whl") }, "the catalog lacks the package a.whl"},
		"same file":     {map[string][]byte{"a.whl": wheel(t, "a.py"), "b.whl": wheel(t, "b.data/purelib/a.py")}, nil, "unexpected file"},
		"outside":       {map[string][]byte{"a.whl": wheel(t, "../a.py")}, nil, "unexpected file"},
		"no zip file":   {map[string][]byte{"a.whl": []byte("text")}, nil, "is not a zip file"},
		"large package": {map[string][]byte{"a.whl": append(make([]byte, packageLimit), wheel(t, "a.py")...)}, nil, "its SHA-256 differs"},
		"large layer":   {map[string][]byte{"a.whl": claims(t, "a.py", contentLimit/2), "b.whl": claims(t, "b.py", contentLimit/2+1)}, nil, "exceed 250 MiB"},
	} {
		i := newIndex(t, test.packages)
		if test.change != nil {
			test.change(i)
		}
		directory := t.TempDir()
		if _, err := i.store(t, directory).Archive(t.Context(), arn); err == nil || !strings.Contains(err.Error(), test.want) || errors.Is(err, ErrUnknown) {
			t.Errorf("%s: %v", name, err)
		}
		if stored, _ := os.ReadDir(directory); test.change != nil && len(stored) != 0 {
			t.Errorf("%s: stored %v", name, stored)
		}
	}
}

func TestArchiveOfAnUnknownLayer(t *testing.T) {
	i := newIndex(t, map[string][]byte{"a.whl": wheel(t, "a.py")})
	s := i.store(t, t.TempDir())
	for arn, want := range map[string]string{
		"arn:aws:lambda:us-east-1:123456789012:layer:Tides:6":     "only 7 of the same layer",
		"arn:aws:lambda:us-east-1:123456789012:layer:Moon:7":      ErrUnknown.Error(),
		"arn:aws-cn:lambda:cn-north-1:123456789012:layer:Tides:7": ErrUnknown.Error(),
		"text": ErrUnknown.Error(),
	} {
		if _, err := s.Archive(t.Context(), arn); !errors.Is(err, ErrUnknown) || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s: %v", arn, err)
		}
	}
	if i.downloads != 0 {
		t.Errorf("%d downloads", i.downloads)
	}
}

func TestPublishedCatalogIsComplete(t *testing.T) {
	digest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	used := map[string]bool{}
	for _, layer := range published.Layers {
		if versionARN.FindString("arn:aws:lambda:us-east-1:"+layer.Name) == "" || len(layer.Files) == 0 {
			t.Errorf("layer %q", layer.Name)
		}
		for _, name := range layer.Files {
			used[name] = true
		}
	}
	for name, from := range published.Files {
		address, err := url.Parse(from.URL)
		if err != nil || address.Scheme != "https" || address.Host != "files.pythonhosted.org" || !strings.HasSuffix(address.Path, "/"+name) || !digest.MatchString(from.SHA256) || !used[name] {
			t.Errorf("package %q: %v", name, from)
		}
	}
	if len(used) == 0 || len(used) != len(published.Files) {
		t.Errorf("%d packages in use, %d in the catalog", len(used), len(published.Files))
	}
}
