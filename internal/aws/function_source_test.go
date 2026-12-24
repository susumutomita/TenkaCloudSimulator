package aws

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// tideImageFiles is the content of a registry with one image.
type tideImageFiles struct {
	files  map[string][]byte // path below the repository
	digest string
	layers [2]string
}

// newTideImage returns an image with two layers, one of which it uses twice.
func newTideImage(architecture string, options ...string) *tideImageFiles {
	i := &tideImageFiles{files: map[string][]byte{}}
	add := func(kind string, data []byte) (digest string, part map[string]any) {
		digest = fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		i.files[kind+"/"+digest] = data
		return digest, map[string]any{"digest": digest, "size": len(data)}
	}
	start := map[string]any{"Entrypoint": []string{"/bin/tide", "-v"}, "Cmd": []string{"from image"}}
	if slices.Contains(options, "none") {
		start = nil
	}
	settings, _ := json.Marshal(map[string]any{"architecture": architecture, "os": "linux", "config": start})
	_, config := add("blobs", settings)
	one, first := add("blobs", []byte("first layer"))
	two, second := add("blobs", []byte("second layer"))
	i.layers = [2]string{one, two}
	manifest, _ := json.Marshal(map[string]any{"schemaVersion": 2, "config": config, "layers": []any{first, second, first}})
	i.digest, _ = add("manifests", manifest)
	i.files["manifests/low"] = manifest
	return i
}

func TestTheImageOfAFunction(t *testing.T) {
	cloud := newTideCloud(t)
	emulator := provisioningRoutes(t, cloud.fakeEmulator).emulator
	find := func(uri, architecture string) (*functionImage, error) {
		return emulator.findImage(t.Context(), uri, "000000000000", architecture)
	}
	image, err := find(tideURI, "arm64")
	if err != nil || image.digest != cloud.image.digest || image.repository != "tides" || !slices.Equal(image.entrypoint, []string{"/bin/tide", "-v"}) || !slices.Equal(image.command, []string{"from image"}) || image.architecture != "arm64" {
		t.Fatalf("%+v, %v", image, err)
	}
	if byDigest, err := find(tideRegistry+"/tides@"+image.digest, "arm64"); err != nil || byDigest.digest != image.digest || byDigest.pinned != tideRegistry+"/tides@"+image.digest || image.pinned != strings.Replace(tideURI, ":low", "@"+image.digest, 1) {
		t.Errorf("%+v, %v", byDigest, err)
	}
	// A list has one image for each architecture.
	list, _ := json.Marshal(map[string]any{"manifests": []any{
		map[string]any{"digest": "sha256:" + strings.Repeat("0", 64), "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
		map[string]any{"digest": "sha256:" + strings.Repeat("1", 64), "platform": map[string]string{"os": "windows", "architecture": "arm64"}},
		map[string]any{"digest": image.digest, "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
	}})
	cloud.image.files["manifests/latest"] = list
	if latest, err := find(tideRegistry+"/tides", "arm64"); err != nil || latest.digest != image.digest || latest.pinned != fmt.Sprintf("%s/tides@sha256:%x", tideRegistry, sha256.Sum256(list)) {
		t.Errorf("%+v, %v", latest, err)
	}

	broken := func(change func(files map[string][]byte)) func() {
		return func() {
			files := maps.Clone(cloud.image.files)
			change(files)
			cloud.image = &tideImageFiles{files: files}
		}
	}
	manifest := string(cloud.image.files["manifests/low"])
	replace := func(old, new string) func() {
		return broken(func(files map[string][]byte) {
			if !strings.Contains(manifest, old) {
				t.Fatalf("%s has no %s", manifest, old)
			}
			files["manifests/low"] = []byte(strings.Replace(manifest, old, new, 1))
		})
	}
	good, other := cloud.image, newTideImage("arm64", "none")
	for _, test := range []struct {
		want, uri, architecture string
		change                  func()
	}{
		{"not in an Amazon ECR repository of this account", "docker.io/tides:low", "arm64", nil},
		{"not in an Amazon ECR repository of this account", "111111111111" + tideURI[12:], "arm64", nil},
		{"not in an Amazon ECR repository of this account", tideRegistry + "/tides/../wind:low", "arm64", nil},
		{"not in an Amazon ECR repository of this account", tideRegistry + ".example.com/tides:low", "arm64", nil},
		{"is for the architecture arm64, and the function is for x86_64", tideURI, "x86_64", nil},
		{"has no variant for the architecture x86_64", tideRegistry + "/tides", "x86_64", broken(func(files map[string][]byte) {
			files["manifests/latest"] = bytes.Replace(list, []byte("amd64"), []byte("riscv"), 1)
		})},
		{errNoImage.Error(), tideRegistry + "/tides:other", "arm64", nil},
		{errNoImage.Error(), tideRegistry + "/tides@sha256:" + strings.Repeat("0", 64), "arm64", nil},
		{"manifest is damaged", tideRegistry + "/tides@" + good.digest, "arm64", broken(func(files map[string][]byte) { files["manifests/"+good.digest] = []byte("{}") })},
		{"manifest is damaged", tideRegistry + "/tides@" + good.digest, "arm64", broken(func(files map[string][]byte) {
			maps.Copy(files, other.files)
			files["manifests/"+good.digest] = other.files["manifests/low"]
		})},
		{"manifest is damaged", tideURI, "arm64", broken(func(files map[string][]byte) { files["manifests/low"] = []byte("{") })},
		{"manifest is damaged", tideURI, "arm64", replace(good.layers[0], "sha256:../../other")},
		{"manifest is damaged", tideURI, "arm64", replace(`"size":11`, `"size":-1`)},
		{"configuration is damaged", tideURI, "arm64", replace(image.config.Digest, good.layers[0])},
		{"cannot be read", tideURI, "arm64", broken(func(files map[string][]byte) { files["manifests/low"] = make([]byte, imageManifestLimit+1) })},
	} {
		cloud.change(func() {
			if cloud.image = good; test.change != nil {
				test.change()
			}
		})
		if _, err := find(test.uri, test.architecture); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s for %s: %v, want %s", test.uri, test.architecture, err, test.want)
		}
	}
	cloud.change(func() { cloud.image = good })

	engine, dir := functionEngine(t)
	if err := image.load(t.Context(), engine); err != nil {
		t.Fatal(err)
	}
	files := tarFiles(t, filepath.Join(dir, "archive"))
	name := func(digest string) string { return strings.TrimPrefix(digest, "sha256:") }
	one, two, config := name(good.layers[0])+".tar", name(good.layers[1])+".tar", name(image.config.Digest)+".json"
	index := fmt.Sprintf(`[{"Config":%q,"Layers":[%q,%q,%q],"RepoTags":["tenkacloud-function:%s"]}]`, config, one, two, one, name(image.digest))
	if len(files) != 4 || files["manifest.json"] != index || files[one] != "first layer" || files[two] != "second layer" || files[config] != string(image.settings) {
		t.Errorf("%q", files)
	}
	// A damaged layer must not become an image.
	if err := os.Remove(filepath.Join(dir, "image-"+name(image.digest))); err != nil {
		t.Fatal(err)
	}
	for want, content := range map[string][]byte{"a layer of it is damaged": []byte("first lay?r"), "a layer of it cannot be copied": []byte("first layer and more"), errNoImage.Error(): nil} {
		cloud.change(broken(func(files map[string][]byte) {
			if files["blobs/"+good.layers[0]] = content; content == nil {
				delete(files, "blobs/"+good.layers[0])
			}
		}))
		if err := image.load(t.Context(), engine); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
		if _, err := os.Stat(filepath.Join(dir, "image-"+name(image.digest))); err == nil {
			t.Fatalf("%s: the engine has the image", want)
		}
	}
	if err := image.load(t.Context(), "/no/such/engine"); err == nil {
		t.Error("an engine that does not exist loaded the image")
	}
	image.token = "wrong"
	if _, err := image.get(t.Context(), "manifests/low"); err == nil || !strings.Contains(err.Error(), "HTTP "+fmt.Sprint(http.StatusUnauthorized)) {
		t.Errorf("%v", err)
	}
	image.emulator = &localEmulator{host: "127.0.0.1:1", transport: http.DefaultTransport.(*http.Transport).Clone()}
	if _, err := image.get(t.Context(), "manifests/low"); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("%v", err)
	}
}

// Docker closes its input before it says why it cannot load an image.
func TestTheReasonOfAnEngineThatStopsToRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake engine is a POSIX shell script")
	}
	layer, settings := make([]byte, 1<<20), []byte(`{"architecture":"arm64"}`) // more than a pipe holds
	part := func(data []byte) imagePart {
		return imagePart{Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: int64(len(data))}
	}
	emulator := tideEmulator(t, tideRegistry+"/tides", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(layer) })
	image := functionImage{emulator: emulator, repository: "tides", digest: part(nil).Digest, settings: settings, config: part(settings), layers: []imagePart{part(layer)}}
	engine := filepath.Join(t.TempDir(), "engine")
	syscall.ForkLock.RLock() // see functionEngine
	err := os.WriteFile(engine, []byte("#!/bin/sh\nexec 0<&-; sleep 0.1; echo 'no space left' >&2; exit 1\n"), 0o700)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := image.load(t.Context(), engine); err == nil || err.Error() != "the container engine cannot load it: no space left" {
		t.Errorf("%v", err)
	}
}
