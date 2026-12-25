package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// problem is a refusal with an error code of the OCI Distribution Specification.
type problem struct {
	status  int
	code    string
	message string
	header  map[string]string
}

func (p *problem) Error() string { return p.message }

func refuse(status int, code, format string, args ...any) *problem {
	return &problem{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

// locked refuses what the attributes of a repository, manifest or tag exclude.
func locked(what string) *problem {
	return refuse(http.StatusMethodNotAllowed, "UNSUPPORTED", "The operation is disallowed on this registry, repository or image: %s.", what)
}

// response is an answer that is written after the transaction of its request.
type response struct {
	status int
	header map[string]string
	// body is JSON, or the bytes of a manifest.
	body any
	// content is a part of a blob, which is read while it is sent.
	content *content
}

func answer(status int, body any) *response { return &response{status: status, body: body} }

func (r *response) with(name, value string) *response {
	if r.header == nil {
		r.header = map[string]string{}
	}
	r.header[name] = value
	return r
}

func (r *response) write(w http.ResponseWriter, request *http.Request, h *Handler) error {
	data, raw := r.body.([]byte)
	if !raw && r.body != nil {
		var err error
		if data, err = json.Marshal(r.body); err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	for name, value := range r.header {
		w.Header().Set(name, value)
	}
	if r.content != nil {
		w.Header().Set("Content-Length", strconv.FormatInt(r.content.end-r.content.at, 10))
		w.WriteHeader(r.status)
		if request.Method == http.MethodHead {
			return nil
		}
		return h.send(request.Context(), w, r.content)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(r.status)
	if request.Method == http.MethodHead {
		return nil
	}
	_, err := w.Write(data)
	return err
}

const (
	maxPath   = 1024
	maxName   = 255
	maxSystem = 64
)

// The forms of the OCI Distribution Specification.
var (
	repositoryForm = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagForm        = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	digestForm     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func checkRepository(name string) error {
	if len(name) > maxName || !repositoryForm.MatchString(name) {
		return refuse(http.StatusBadRequest, "NAME_INVALID", "A repository name has at most %d lowercase letters, digits and separators.", maxName)
	}
	return nil
}

func checkDigest(digest string) error {
	if !digestForm.MatchString(digest) {
		return refuse(http.StatusBadRequest, "DIGEST_INVALID", "A digest is sha256: and 64 lowercase hexadecimal digits.")
	}
	return nil
}

// span reads the header Range, or Content-Range of an upload, as its first and
// last byte. Without a last byte, the span is open.
var span = regexp.MustCompile(`^(?:bytes[= ])?([0-9]{1,15})-([0-9]{0,15})(?:/(?:\*|[0-9]{1,15}))?$`)

func readSpan(text string) (first, last int64, open, ok bool) {
	if len(text) > 100 {
		return 0, 0, false, false
	}
	parts := span.FindStringSubmatch(text)
	if parts == nil {
		return 0, 0, false, false
	}
	first, _ = strconv.ParseInt(parts[1], 10, 64)
	if parts[2] == "" {
		return first, 0, true, true
	}
	last, _ = strconv.ParseInt(parts[2], 10, 64)
	return first, last, false, last >= first
}

const (
	defaultPage = 100
	maxPage     = 1000
)

// page reads the parameters of a list: how many items it returns, and the last
// item that the caller already has.
func (q *request) page() (int, string, error) {
	n, last := defaultPage, q.query.Get("last")
	if text := q.query.Get("n"); text != "" {
		var err error
		if n, err = strconv.Atoi(text); err != nil || n < 1 {
			return 0, "", refuse(http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "n must be a positive number.")
		}
	}
	if len(last) > maxName {
		return 0, "", refuse(http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "last must be an item of the list.")
	}
	return min(n, maxPage), last, nil
}

// next links to the page after the item last. As in Azure, the address is
// relative to the endpoint of the registry.
func (q *request) next(r *response, last string) *response {
	query := url.Values{}
	for name, values := range q.query {
		query[name] = values
	}
	query.Set("last", last)
	return r.with("Link", "<"+(&url.URL{Path: "/" + q.path}).EscapedPath()+"?"+query.Encode()+`>; rel="next"`)
}

func stamp(milliseconds int64) string {
	return time.UnixMilli(milliseconds).UTC().Format("2006-01-02T15:04:05.0000000Z")
}

// descriptor refers to a blob or to another manifest.
type descriptor struct {
	MediaType    string          `json:"mediaType"`
	Digest       string          `json:"digest"`
	Size         int64           `json:"size"`
	URLs         []string        `json:"urls,omitempty"`
	ArtifactType string          `json:"artifactType,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
	Platform     *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform,omitempty"`
}

// descriptors stops at its limit while it is read, because an empty descriptor
// takes three bytes of a manifest and far more in memory.
type descriptors []descriptor

var errReferences = errors.New("too many references")

func (l *descriptors) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('[') {
		return errors.New("a list of descriptors must be an array")
	}
	for d.More() {
		if len(*l) == maxReferences {
			return errReferences
		}
		var item descriptor
		if err := d.Decode(&item); err != nil {
			return err
		}
		*l = append(*l, item)
	}
	return nil
}

const (
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	dockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// configs are the media types of the configuration of an image, which names
// the platform. Other artifacts have a configuration of their own form.
var configs = map[string]bool{"application/vnd.oci.image.config.v1+json": true, "application/vnd.docker.container.image.v1+json": true}

type manifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	ArtifactType  string          `json:"artifactType"`
	Config        *descriptor     `json:"config"`
	Layers        descriptors     `json:"layers"`
	Manifests     descriptors     `json:"manifests"`
	Subject       *descriptor     `json:"subject"`
	Annotations   json.RawMessage `json:"annotations"`
}

func badManifest(format string, args ...any) error {
	return refuse(http.StatusBadRequest, "MANIFEST_INVALID", format, args...)
}

// readManifest reads a manifest of the media type. It does not look whether
// what the manifest refers to exists.
func readManifest(media string, data []byte) (*manifest, error) {
	index := media == ociIndex || media == dockerList
	if !index && media != ociManifest && media != dockerManifest {
		return nil, badManifest("The Content-Type must be that of an OCI manifest or index, or of a Docker manifest or manifest list of version 2.")
	}
	var m manifest
	if err := json.Unmarshal(data, &m); errors.Is(err, errReferences) {
		return nil, badManifest("The simulator accepts at most %d references in a manifest.", maxReferences)
	} else if err != nil {
		return nil, badManifest("The manifest is not valid JSON of its media type.")
	}
	switch {
	case m.SchemaVersion != 2:
		return nil, badManifest("schemaVersion must be 2.")
	case m.MediaType != "" && m.MediaType != media:
		return nil, badManifest("mediaType is not the Content-Type of the request.")
	case index && (m.Config != nil || m.Layers != nil):
		return nil, badManifest("An index has manifests, and no config or layers.")
	case !index && (m.Config == nil || m.Manifests != nil):
		return nil, badManifest("A manifest has a config and layers, and no manifests.")
	case len(m.ArtifactType) > maxName || len(m.Annotations) > maxAnnotations:
		return nil, badManifest("The simulator accepts %d bytes for artifactType and %d for the annotations of a manifest.", maxName, maxAnnotations)
	}
	for _, d := range m.references() {
		if !digestForm.MatchString(d.Digest) || d.Size < 0 || d.MediaType == "" || len(d.MediaType) > maxName {
			return nil, badManifest("A descriptor needs a sha256 digest, size and mediaType, which has at most %d bytes.", maxName)
		}
		if d.Platform != nil && (len(d.Platform.OS) > maxSystem || len(d.Platform.Architecture) > maxSystem) {
			return nil, badManifest("The simulator accepts %d bytes for os and for architecture.", maxSystem)
		}
	}
	if m.Subject != nil && !digestForm.MatchString(m.Subject.Digest) {
		return nil, badManifest("subject needs a sha256 digest.")
	}
	if len(m.Annotations) > 0 && m.Annotations[0] != '{' {
		m.Annotations = nil
	}
	return &m, nil
}

// references are the blobs of a manifest, or the manifests of an index.
func (m *manifest) references() []descriptor {
	list := append([]descriptor{}, m.Manifests...)
	if m.Config != nil {
		list = append(append(list, *m.Config), m.Layers...)
	}
	return list
}

// kind is the type that the list of referrers gives for the manifest, and config
// the type of its configuration.
func (m *manifest) kind() (kind, config string) {
	if m.Config != nil {
		config = m.Config.MediaType
	}
	if m.ArtifactType != "" {
		return m.ArtifactType, config
	}
	return config, config
}
