package aws

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	// emulatorLayer is the largest layer that the registry of the AWS Emulator
	// takes.
	emulatorLayer = 128 << 20
	// largeLayerRoom is the most that all larger layers may have together. The
	// uncompressed image of a Lambda function may have 10 GiB.
	largeLayerRoom = 10 << 30
)

var (
	registryDigest = regexp.MustCompile(`sha256:[0-9a-f]{64}`)
	registryBlob   = regexp.MustCompile(`/blobs/(sha256:[0-9a-f]{64})$`)
	// A repository can have either word in the middle of its name.
	registryText = regexp.MustCompile(`/(manifests|referrers)/[^/]+$`)
)

func digestOf(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// largeLayers keeps the layers that are too large for the registry of the AWS
// Emulator. The emulator gets a small mark in place of each, so it still decides
// who may store and read a layer, and in which repository it is. A manifest that
// names such a layer names the mark in the emulator and has another digest
// there. Clients of the registry see neither.
//
// The files have no name in the file system, so they end with the process.
type largeLayers struct {
	mu     sync.Mutex
	files  map[string]largeLayer // by digest
	used   int64
	marks  map[string]string // the digest in the emulator by the one of clients
	layers map[string]string // the other direction
}

type largeLayer struct {
	file   *os.File
	size   int64
	stored int // how many uploads the emulator accepted or still decides about
}

var errLayerRoom = errors.New("the layer is too large")

// spool copies a layer into a file, because its size decides who keeps it. The
// file is gone when it is closed.
func spool(content io.Reader) (file *os.File, digest string, size int64, err error) {
	if file, err = os.CreateTemp("", "tenkacloud-layer-"); err != nil { // readable only for this user
		return nil, "", 0, err
	}
	_ = os.Remove(file.Name())
	sum := sha256.New()
	size, err = io.Copy(io.MultiWriter(file, sum), io.LimitReader(content, largeLayerRoom+1))
	if err == nil && size > largeLayerRoom {
		err = errLayerRoom
	}
	if err != nil {
		_ = file.Close()
		return nil, "", 0, err
	}
	return file, "sha256:" + hex.EncodeToString(sum.Sum(nil)), size, nil
}

// markKey signs every mark. Whoever stores a mark in a repository can read the
// layer there, so nobody may be able to write one from the digest of a layer. The
// registry also returns marks, so the key is in none of them.
var markKey = rand.Text()

// markOf is what the emulator stores in place of a layer.
func markOf(digest string, size int64) []byte {
	proof := hmac.New(sha256.New, []byte(markKey))
	fmt.Fprint(proof, digest, " ", size)
	return fmt.Appendf(nil, `{"TenkaLayer":%q,"Size":%d,"Proof":"%x"}`, digest, size, proof.Sum(nil))
}

// keep takes over the file of a layer, unless there is one or no room.
func (l *largeLayers) keep(file *os.File, digest string, size int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	layer, known := l.files[digest]
	switch {
	case known:
		_ = file.Close()
	case l.used+size > largeLayerRoom:
		return errors.Join(errLayerRoom, file.Close())
	default:
		if l.files == nil {
			l.files = map[string]largeLayer{}
		}
		layer = largeLayer{file: file, size: size}
		l.used += size
		l.name(digest, digestOf(markOf(digest, size)))
	}
	layer.stored++
	l.files[digest] = layer
	return nil
}

// refused gives a layer up that the emulator did not accept.
func (l *largeLayers) refused(digest string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	layer := l.files[digest]
	if layer.stored--; layer.stored > 0 {
		l.files[digest] = layer
		return
	}
	delete(l.files, digest)
	delete(l.layers, l.marks[digest])
	delete(l.marks, digest)
	l.used -= layer.size
	_ = layer.file.Close()
}

func (l *largeLayers) name(client, emulator string) {
	if l.marks == nil {
		l.marks, l.layers = map[string]string{}, map[string]string{}
	}
	l.marks[client], l.layers[emulator] = emulator, client
}

// named replaces the digests that differ in the emulator. A digest always has
// the same length.
func (l *largeLayers) named(text string, toEmulator bool) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := l.layers
	if toEmulator {
		names = l.marks
	}
	if len(names) == 0 {
		return text
	}
	return registryDigest.ReplaceAllStringFunc(text, func(digest string) string {
		if other := names[digest]; other != "" {
			return other
		}
		return digest
	})
}

// translate is the way of all requests for the registry to the emulator.
func (l *largeLayers) translate(next http.RoundTripper) http.RoundTripper {
	return registryTransport{l, next}
}

type registryTransport struct {
	layers *largeLayers
	next   http.RoundTripper
}

func (t registryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.layers.mu.Lock()
	idle := len(t.layers.files) == 0
	t.layers.mu.Unlock()
	if idle {
		return t.next.RoundTrip(request)
	}
	out := request.Clone(request.Context())
	manifest, referrers := false, false
	if parts := registryText.FindStringSubmatch(out.URL.Path); parts != nil {
		manifest, referrers = parts[1] == "manifests", parts[1] == "referrers"
	}
	if manifest && request.Method == http.MethodPut && request.Body != nil {
		content, err := io.ReadAll(io.LimitReader(request.Body, imageManifestLimit+1))
		_ = request.Body.Close()
		if err != nil || len(content) > imageManifestLimit {
			return nil, errors.New("the manifest cannot be read")
		}
		// One text decides about the content and about the digest in the path,
		// because other uploads can add a name at any moment.
		stored := t.layers.stored(content)
		t.layers.same(string(content), stored)
		out.Body, out.ContentLength = io.NopCloser(strings.NewReader(stored)), int64(len(stored))
		out.URL.Path = strings.Replace(out.URL.Path, digestOf(content), digestOf([]byte(stored)), 1)
	} else if !referrers { // They name their subject as clients do.
		// The digest in the path of a layer or a manifest, and the one at the end of
		// an upload or in a request to share a layer.
		out.URL.Path = t.layers.named(out.URL.Path, true)
	}
	out.URL.RawPath = ""
	query, err := url.ParseQuery(out.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	for _, values := range query {
		for n, value := range values {
			values[n] = t.layers.named(value, true)
		}
	}
	out.URL.RawQuery = query.Encode()
	layer, large := largeLayer{}, false
	if parts := registryBlob.FindStringSubmatch(request.URL.Path); parts != nil && (request.Method == http.MethodGet || request.Method == http.MethodHead) {
		t.layers.mu.Lock()
		layer, large = t.layers.files[parts[1]]
		t.layers.mu.Unlock()
		if large {
			out.Header.Del("Range")
		}
	}
	response, err := t.next.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	switch {
	case large && response.StatusCode == http.StatusOK:
		_ = response.Body.Close()
		response.Body, response.ContentLength = http.NoBody, layer.size
		response.Header.Set("Content-Length", strconv.FormatInt(layer.size, 10))
		if request.Method == http.MethodGet {
			response.Body = io.NopCloser(io.NewSectionReader(layer.file, 0, layer.size))
		}
	case (manifest || referrers) && request.Method == http.MethodGet && response.StatusCode == http.StatusOK:
		content, err := io.ReadAll(io.LimitReader(response.Body, imageManifestLimit+1))
		_ = response.Body.Close()
		if err != nil || len(content) > imageManifestLimit {
			return nil, errors.New("the manifest cannot be read")
		}
		read := t.layers.named(string(content), false)
		if manifest {
			t.layers.same(read, string(content))
		}
		response.Body = io.NopCloser(strings.NewReader(read))
	}
	for _, values := range response.Header {
		for n, value := range values {
			values[n] = t.layers.named(value, false)
		}
	}
	return response, nil
}

// stored is the text of a manifest in the emulator. It keeps the digest of the
// subject. Docker sends an image and the attestation about it at the same time,
// and a registry takes a manifest whose subject it does not have. So the
// attestation has the same text and digest in every repository, whoever is first.
func (l *largeLayers) stored(manifest []byte) string {
	text, done := strings.Builder{}, 0
	decoder := json.NewDecoder(bytes.NewReader(manifest))
	if start, err := decoder.Token(); err == nil && start == json.Delim('{') {
		for decoder.More() {
			name, err := decoder.Token()
			var value json.RawMessage
			if err != nil || decoder.Decode(&value) != nil {
				break // The emulator refuses it.
			}
			if end := int(decoder.InputOffset()); name == "subject" {
				text.WriteString(l.named(string(manifest[done:end-len(value)]), true))
				text.Write(value)
				done = end
			}
		}
	}
	return text.String() + l.named(string(manifest[done:]), true)
}

// means reports whether a digest is that of a manifest, for clients or in the
// emulator, whose API tells the second one.
func (l *largeLayers) means(digest string, manifest []byte) bool {
	return l.named(digest, false) == digestOf(manifest)
}

// same remembers the two digests of a manifest, unless the emulator has the text
// of the client.
func (l *largeLayers) same(client, emulator string) {
	if client == emulator {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.name(digestOf([]byte(client)), digestOf([]byte(emulator)))
}

// layerContent is what the emulator gets of a layer: all of it, or the mark of a
// large one.
type layerContent struct {
	io.Reader
	size  int64 // of the layer
	large bool
	done  func(accepted bool)
}

func (l *largeLayers) content(body io.Reader) (*layerContent, error) {
	file, digest, size, err := spool(body)
	if err != nil {
		return nil, err
	}
	if size <= emulatorLayer {
		return &layerContent{io.NewSectionReader(file, 0, size), size, false, func(bool) { _ = file.Close() }}, nil
	}
	if err := l.keep(file, digest, size); err != nil {
		return nil, err
	}
	return &layerContent{bytes.NewReader(markOf(digest, size)), size, true, func(accepted bool) {
		if !accepted {
			l.refused(digest)
		}
	}}, nil
}
