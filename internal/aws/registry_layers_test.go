package aws

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// tideStore is a registry that takes layers up to the limit of the AWS Emulator
// and only manifests whose layers it has.
type tideStore struct {
	mu               sync.Mutex
	uploading        bytes.Buffer
	blobs, manifests map[string][]byte // by digest, and manifests also by tag
	refuses          bool
}

// manifestSubject is the part of a manifest whose digest a registry need not know.
var manifestSubject = regexp.MustCompile(`"subject": ?\{[^}]*\}`)

func (s *tideStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	kind, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/tides/"), "/")
	switch {
	case s.refuses || r.Header.Get("Authorization") != "Basic dGlkZQ==":
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPost:
		s.uploading.Reset()
		w.Header().Set("Location", "/v2/tides/blobs/uploads/a")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPatch || r.Method == http.MethodPut && kind == "blobs":
		s.uploading.Write(body)
		w.Header().Set("Location", r.URL.Path)
		w.Header().Set("Range", "0-"+strconv.Itoa(s.uploading.Len()-1))
		digest := digestOf(s.uploading.Bytes())
		switch {
		case s.uploading.Len() > emulatorLayer || r.Method == http.MethodPut && r.URL.Query().Get("digest") != digest:
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodPut:
			s.blobs[digest] = bytes.Clone(s.uploading.Bytes())
			w.Header().Del("Range")
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	case r.Method == http.MethodPut:
		if strings.HasPrefix(name, "sha256:") && name != digestOf(body) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, digest := range registryDigest.FindAllString(manifestSubject.ReplaceAllString(string(body), ""), -1) {
			if s.blobs[digest] == nil && s.manifests[digest] == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		s.manifests[digestOf(body)], s.manifests[name] = body, body
		w.Header().Set("Docker-Content-Digest", digestOf(body))
		w.WriteHeader(http.StatusCreated)
	default:
		content := s.blobs[name]
		if kind == "manifests" {
			content = s.manifests[name]
		}
		if content == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digestOf(content))
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(content)
		}
	}
}

func TestALayerAboveTheLimitOfTheEmulator(t *testing.T) {
	store := &tideStore{blobs: map[string][]byte{}, manifests: map[string][]byte{}}
	emulator := tideEmulator(t, tideRegistry+":45489/tides", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetAuthorizationToken") {
			fmt.Fprint(w, `{"authorizationData":[{"authorizationToken":"dGlkZQ=="}]}`)
			return
		}
		store.ServeHTTP(w, r)
	})
	registry, err := emulator.registry(t.Context(), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "https://"+tideRegistry+":45489/v2/tides/"+path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Basic dGlkZQ==")
		w := httptest.NewRecorder()
		registry.ServeHTTP(w, r)
		return w
	}
	expect := func(w *httptest.ResponseRecorder, code int, headers ...string) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("%d, want %d: %s", w.Code, code, w.Body)
		}
		for n := 0; n < len(headers); n += 2 {
			if got := w.Header().Get(headers[n]); got != headers[n+1] {
				t.Errorf("%s is %q, want %q", headers[n], got, headers[n+1])
			}
		}
	}
	whole := bytes.Repeat([]byte("tide wave\n"), emulatorLayer/10+1)
	fits, large := whole[:emulatorLayer], whole[:emulatorLayer+1]
	fitting, digest, config := digestOf(fits), digestOf(large), []byte(`{"architecture":"amd64","os":"linux"}`)

	// The largest layer that the emulator takes goes there.
	expect(send("PATCH", "blobs/uploads/a", fits), http.StatusAccepted, "Range", "0-"+strconv.Itoa(len(fits)-1))
	expect(send("PUT", "blobs/uploads/a?digest="+fitting, nil), http.StatusCreated)
	if len(store.blobs[fitting]) != len(fits) || len(emulator.layers.files) != 0 {
		t.Fatal("the emulator does not have the layer")
	}
	delete(store.blobs, fitting)

	// Docker sends a layer and then its digest. Nobody else gets a word in.
	expect(send("HEAD", "blobs/"+digest, nil), http.StatusNotFound)
	expect(send("POST", "blobs/uploads/", nil), http.StatusAccepted)
	expect(send("PATCH", "blobs/uploads/a", large), http.StatusAccepted, "Range", "0-"+strconv.Itoa(len(large)-1), "Location", "/v2/tides/blobs/uploads/a")
	expect(send("HEAD", "blobs/"+digest, nil), http.StatusNotFound)
	expect(send("PUT", "blobs/uploads/a?digest="+fitting, nil), http.StatusBadRequest)
	expect(send("PUT", "blobs/uploads/a?digest="+digest, nil), http.StatusCreated, "Docker-Content-Digest", digest)
	if mark := store.blobs[digestOf(markOf(digest, int64(len(large))))]; len(mark) == 0 || len(mark) > 200 || len(store.blobs) != 1 || bytes.Contains(mark, []byte(markKey)) {
		t.Fatalf("the emulator has %q", mark)
	} else if other := digestOf(config); bytes.Equal(bytes.ReplaceAll(mark, []byte(digest), []byte(other)), markOf(other, int64(len(large)))) {
		t.Error("a mark tells how to write that of another layer")
	}
	length := strconv.Itoa(len(large))
	expect(send("HEAD", "blobs/"+digest, nil), http.StatusOK, "Content-Length", length, "Docker-Content-Digest", digest)
	for range 2 {
		w := send("GET", "blobs/"+digest, nil)
		if expect(w, http.StatusOK, "Content-Length", length, "Docker-Content-Digest", digest); !bytes.Equal(w.Body.Bytes(), large) {
			t.Error("the layer is another one")
		}
	}
	// containerd sends both at once.
	clear(store.blobs)
	expect(send("PUT", "blobs/uploads/b?digest="+digest, large), http.StatusBadRequest) // The other upload has a mark already.
	store.uploading.Reset()
	expect(send("PUT", "blobs/uploads/b?digest="+digest, large), http.StatusCreated, "Docker-Content-Digest", digest)

	// The manifest and an index keep their text and digest for clients.
	store.uploading.Reset()
	expect(send("PUT", "blobs/uploads/c?digest="+digestOf(config), config), http.StatusCreated)
	manifest := fmt.Appendf(nil, `{"schemaVersion":2, "config":{"digest":%q,"size":%d}, "layers":[{"digest":%q,"size":%d}]}`, digestOf(config), len(config), digest, len(large))
	expect(send("PUT", "manifests/"+digestOf(manifest), manifest), http.StatusCreated, "Docker-Content-Digest", digestOf(manifest))
	expect(send("PUT", "manifests/wave", manifest), http.StatusCreated, "Docker-Content-Digest", digestOf(manifest))
	if digestOf(store.manifests["wave"]) == digestOf(manifest) {
		t.Error("the emulator has a manifest with a layer that it does not have")
	}
	index := fmt.Appendf(nil, `{"schemaVersion":2,"manifests":[{"digest":%q,"platform":{"architecture":"amd64","os":"linux"}}]}`, digestOf(manifest))
	expect(send("PUT", "manifests/all", index), http.StatusCreated, "Docker-Content-Digest", digestOf(index))
	for reference, want := range map[string][]byte{"wave": manifest, digestOf(manifest): manifest, "all": index, digestOf(index): index} {
		w := send("GET", "manifests/"+reference, nil)
		if expect(w, http.StatusOK, "Docker-Content-Digest", digestOf(want), "Content-Length", strconv.Itoa(len(want))); !bytes.Equal(w.Body.Bytes(), want) {
			t.Errorf("%s is %s", reference, w.Body)
		}
	}
	// The API of the emulator tells another digest of the image. A function can
	// have either one.
	for _, image := range []string{":wave", "@" + digestOf(manifest), "@" + digestOf(store.manifests["wave"])} {
		if found, err := emulator.findImage(t.Context(), tideRegistry+"/tides"+image, "000000000000", "x86_64"); err != nil || found.digest != digestOf(manifest) {
			t.Errorf("%s: %+v, %v", image, found, err)
		}
	}
	// Whoever reads a tag first can ask for its digest then, even if the
	// manifest came to the emulator in another way.
	emulator.layers.marks = map[string]string{digest: emulator.layers.marks[digest]}
	clear(emulator.layers.layers)
	emulator.layers.layers[emulator.layers.marks[digest]] = digest
	expect(send("GET", "manifests/"+digestOf(manifest), nil), http.StatusNotFound)
	expect(send("GET", "manifests/wave", nil), http.StatusOK)
	expect(send("GET", "manifests/"+digestOf(manifest), nil), http.StatusOK)

	// A function gets the same image.
	image := &functionImage{emulator: emulator, repository: "tides", token: "dGlkZQ=="}
	if text, err := image.read(t.Context(), "manifests/wave", imageManifestLimit); err != nil || !bytes.Equal(text, manifest) {
		t.Errorf("%s, %v", text, err)
	}
	if text, err := image.read(t.Context(), "blobs/"+digest, int64(len(large))); err != nil || !bytes.Equal(text, large) {
		t.Errorf("%d bytes, %v", len(text), err)
	}

	// The emulator still decides who reads and stores a layer.
	image.token = "b3RoZXI="
	if _, err := image.read(t.Context(), "blobs/"+digest, int64(len(large))); err == nil {
		t.Error("somebody without access reads the layer")
	}
	store.refuses = true
	other := bytes.ToUpper(large)
	expect(send("PATCH", "blobs/uploads/d", other), http.StatusForbidden)
	expect(send("PATCH", "blobs/uploads/d", large), http.StatusForbidden)
	store.refuses = false
	if _, kept := emulator.layers.files[digestOf(other)]; kept || len(emulator.layers.files) != 1 || emulator.layers.used != int64(len(large)) {
		t.Errorf("the simulator keeps %d bytes in %d layers", emulator.layers.used, len(emulator.layers.files))
	}
	expect(send("GET", "blobs/"+digest, nil), http.StatusOK)
}

// Docker sends the manifest of an image and the attestation about it at the same
// time. The attestation names the image, which has another digest in the
// emulator. Repositories get both in different orders.
func TestManifestsThatNameEachOther(t *testing.T) {
	stores := map[string]*tideStore{"tides": nil, "team/referrers/tides": nil, "team/manifests/tides": nil}
	for name := range stores {
		stores[name] = &tideStore{blobs: map[string][]byte{}, manifests: map[string][]byte{}}
	}
	emulator := tideEmulator(t, tideRegistry+":45489/tides", func(w http.ResponseWriter, r *http.Request) {
		repository, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "tides/")
		r.URL.Path = "/v2/tides/" + rest
		stores[repository+"tides"].ServeHTTP(w, r)
	})
	layers, digest := &largeLayers{}, digestOf([]byte("tide"))
	mark := markOf(digest, 4)
	layers.files = map[string]largeLayer{digest: {size: 4, stored: 1}}
	layers.name(digest, digestOf(mark))
	for _, store := range stores {
		store.blobs[digestOf(mark)] = mark
	}
	transport := layers.translate(emulator.transport)
	call := func(method, path string, body []byte) (int, string) {
		r, err := http.NewRequest(method, "https://"+emulator.host+"/v2/"+path, bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		r.Header.Set("Authorization", "Basic dGlkZQ==")
		response, err := transport.RoundTrip(r)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		defer response.Body.Close()
		content, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(content)
	}
	send := func(method, repository, reference string, body []byte) (int, string) {
		return call(method, repository+"/manifests/"+reference, body)
	}
	push := func(repository string, manifest []byte) {
		if status, _ := send("PUT", repository, digestOf(manifest), manifest); status != http.StatusCreated {
			t.Errorf("HTTP %d for %s", status, manifest)
		}
	}
	for repository := range stores {
		if status, _ := call("HEAD", repository+"/blobs/"+digest, nil); status != http.StatusOK {
			t.Errorf("the layer in %s: HTTP %d", repository, status)
		}
		// A layer can be larger than a manifest.
		part := make([]byte, imageManifestLimit+1)
		if status, _ := call("PUT", repository+"/blobs/uploads/a?digest="+digestOf(part), part); status != http.StatusCreated {
			t.Errorf("another layer in %s: HTTP %d", repository, status)
		}
	}
	for n := range 400 {
		image := fmt.Appendf(nil, `{"schemaVersion":2,"layers":[{"digest":%q}],"annotations":{"tide":"%d"}}`, digest, n)
		attestation := fmt.Appendf(nil, `{"schemaVersion":2, "subject": {"digest":%q}, "layers":[]}`, digestOf(image))
		index := fmt.Appendf(nil, `{"manifests":[{"digest":%q},{"digest":%q}],"schemaVersion":2}`, digestOf(image), digestOf(attestation))
		if n == 0 {
			push("tides", attestation)
			push("tides", image)
			push("team/referrers/tides", image)
			push("team/referrers/tides", attestation)
		}
		var clients sync.WaitGroup
		for _, manifest := range [][]byte{image, attestation} {
			for repository := range stores {
				clients.Go(func() { push(repository, manifest) })
			}
		}
		clients.Wait()
		for repository, store := range stores {
			push(repository, index)
			if status, _ := send("PUT", repository, digestOf(image), attestation); status != http.StatusBadRequest {
				t.Errorf("a manifest under the digest of another one: HTTP %d", status)
			}
			if !bytes.Equal(store.manifests[digestOf(attestation)], attestation) {
				t.Errorf("the emulator has another attestation: %s", store.manifests[digestOf(attestation)])
			}
		}
		// All keep their digests for clients, also when they are read again.
		for range 2 {
			for repository := range stores {
				for _, manifest := range [][]byte{index, image, attestation} {
					if status, content := send("GET", repository, digestOf(manifest), nil); status != http.StatusOK || content != string(manifest) {
						t.Fatalf("pair %d in %s: HTTP %d, %s for %s", n, repository, status, content, manifest)
					}
				}
			}
		}
	}
	for text, want := range map[string]string{
		`{"subject":{"a":"` + digest + `"},"b":"` + digest + `","subject":"` + digest + `"}`: `{"subject":{"a":"` + digest + `"},"b":"` + digestOf(mark) + `","subject":"` + digest + `"}`,
		`{"b":{"subject":"` + digest + `"}}`:                                                 `{"b":{"subject":"` + digestOf(mark) + `"}}`,
		`{"subject":"` + digest:                                                              `{"subject":"` + digestOf(mark),
		`["` + digest + `"]`:                                                                 `["` + digestOf(mark) + `"]`,
		``:                                                                                   ``,
	} {
		if got := layers.stored([]byte(text)); got != want {
			t.Errorf("%s became %s", text, got)
		}
	}
}

func TestLargeLayersHaveALimit(t *testing.T) {
	var layers largeLayers
	digests := []string{}
	keep := func(text string, size int64) error {
		file, digest, _, err := spool(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		digests = append(digests, digest)
		return layers.keep(file, digest, size)
	}
	if err := errors.Join(keep("a", largeLayerRoom-1), keep("a", largeLayerRoom-1), keep("b", 1)); err != nil {
		t.Fatal(err)
	}
	if err := keep("c", 1); !errors.Is(err, errLayerRoom) {
		t.Error(err)
	}
	layers.refused(digests[2])
	layers.refused(digests[0]) // Another upload of the same layer stays.
	if err := keep("c", 1); err != nil {
		t.Error(err)
	}
	if got, _ := json.Marshal([]int{len(layers.files), len(layers.marks), len(layers.layers)}); string(got) != "[2,2,2]" || layers.used != largeLayerRoom {
		t.Errorf("%s with %d bytes", got, layers.used)
	}
	if !slices.Contains(digests, "sha256:ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb") {
		t.Error("the digest is not the SHA-256 of the content")
	}
}
