package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	ecrTagMutabilityPath  = "/_simulator/v1/ecr/tag-mutability"
	ecrTagMutabilityQuery = 2048
	ecrTagMutabilityBody  = 128
)

// ecrTagMutabilityHTTP is private to the authenticated standalone console.
// The composition owner must explicitly pass that profile's actual bound
// listener address on a nondefault port. Never construct it for an embedding,
// remote/no-auth host or Battle, or install it at an AWS protocol route.
type ecrTagMutabilityHTTP struct {
	listener netip.AddrPort
	editor   *catalog.ECRTagMutabilityEditor
}

func newECRTagMutabilityHTTP(editor *catalog.ECRTagMutabilityEditor, listener netip.AddrPort) (*ecrTagMutabilityHTTP, error) {
	if editor == nil || !ecrTagMutabilityListenerSupported(listener) {
		return nil, errors.New("ECR tag settings require native storage and a bound numeric loopback listener on a nondefault port")
	}
	return &ecrTagMutabilityHTTP{editor: editor, listener: ecrUnmappedAddrPort(listener)}, nil
}

func ecrTagMutabilityListenerSupported(listener netip.AddrPort) bool {
	// Keep the explicit authority literal. Browsers omit their scheme's
	// default port from Host/Origin; this profile does not normalize it.
	return ecrNumericLoopback(listener) && listener.Port() != 80 && listener.Port() != 443
}

func ecrNumericLoopback(addr netip.AddrPort) bool {
	// Net TCP addresses can express IPv4 as mapped IPv6 bytes.
	return addr.IsValid() && addr.Addr().Zone() == "" && addr.Addr().Unmap().IsLoopback() && addr.Port() != 0
}

func ecrUnmappedAddrPort(addr netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
}

// admitted is also the per-request eligibility check for a future capability
// marker. Unlike the response marker on the capabilities route, the direct
// net/http serving context and Access type are present on every real request.
func (h *ecrTagMutabilityHTTP) admitted(r *http.Request) bool {
	if h == nil || h.editor == nil || consoleScopeFromRequest(r) != nil {
		return false
	}
	server, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if !ok || server == nil {
		return false
	}
	access, ok := server.Handler.(*Access)
	if !ok || access == nil || access.remote {
		return false
	}
	// This profile does not accept declared proxy/relay requests. Never
	// use these headers (including empty values) as evidence of the peer.
	// A transparent local relay that strips them is not detectable here.
	for name := range r.Header {
		lower := strings.ToLower(name)
		if lower == "forwarded" || lower == "via" || strings.HasPrefix(lower, "x-forwarded-") {
			return false
		}
	}
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.CredentialRole != provider.CredentialOperator ||
		actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator {
		return false
	}
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	peer, peerErr := netip.ParseAddrPort(r.RemoteAddr)
	if !ok || addr == nil || addr.Port < 1 || addr.Port > 65535 || !ecrNumericLoopback(addr.AddrPort()) ||
		ecrUnmappedAddrPort(addr.AddrPort()) != h.listener || r.Host != addr.String() ||
		peerErr != nil || !ecrNumericLoopback(peer) {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	origin := r.Header.Values("Origin")
	// A same-origin console GET may omit Origin. A mutation always requires
	// the single exact Origin of the socket, not a forwarded or named host.
	return len(origin) == 1 && origin[0] == scheme+"://"+addr.String() ||
		len(origin) == 0 && r.Method != http.MethodPut
}

type ecrTagMutabilityResponse struct {
	Region             string `json:"region"`
	RegistryID         string `json:"registryId"`
	RepositoryName     string `json:"repositoryName"`
	RepositoryARN      string `json:"repositoryArn"`
	ImageTagMutability string `json:"imageTagMutability"`
}

func (h *ecrTagMutabilityHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path != ecrTagMutabilityPath || r.URL.RawPath != "" || r.URL.IsAbs() || r.URL.Opaque != "" {
		ecrTagMutabilityError(w, http.StatusNotFound, "NotFound", "Unknown local ECR settings route.")
		return
	}
	if !h.admitted(r) {
		ecrTagMutabilityFailure(w, catalog.ErrECRTagMutabilityDenied)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		ecrTagMutabilityError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Use GET or PUT.")
		return
	}
	target, ok := ecrTagMutabilitySelection(r)
	if !ok {
		ecrTagMutabilityFailure(w, catalog.ErrECRTagMutabilityInvalid)
		return
	}
	var selected catalog.ECRTagMutabilitySnapshot
	var err error
	if r.Method == http.MethodGet {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || len(r.Header.Values("If-Match")) != 0 {
			ecrTagMutabilityFailure(w, catalog.ErrECRTagMutabilityInvalid)
			return
		}
		selected, err = h.editor.Select(r.Context(), target)
	} else {
		revision, ok := ecrTagMutabilityIfMatch(r.Header.Values("If-Match"))
		if !ok {
			ecrTagMutabilityFailure(w, catalog.ErrECRTagMutabilityInvalid)
			return
		}
		mode, status := ecrTagMutabilityInput(w, r)
		switch status {
		case http.StatusBadRequest:
			ecrTagMutabilityFailure(w, catalog.ErrECRTagMutabilityInvalid)
			return
		case http.StatusRequestEntityTooLarge:
			ecrTagMutabilityError(w, status, "RequestTooLarge", "The local ECR settings body exceeds 128 bytes.")
			return
		case http.StatusUnsupportedMediaType:
			ecrTagMutabilityError(w, status, "UnsupportedMediaType", "Use an uncompressed application/json body.")
			return
		}
		selected, err = h.editor.Update(r.Context(), target, revision, mode)
	}
	if err != nil {
		ecrTagMutabilityFailure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"`+selected.Revision+`"`)
	_ = json.NewEncoder(w).Encode(ecrTagMutabilityResponse{
		Region: selected.Target.Region, RegistryID: selected.Target.RegistryID,
		RepositoryName: selected.Target.RepositoryName, RepositoryARN: selected.Target.RepositoryARN,
		ImageTagMutability: selected.Mode,
	})
}

func ecrTagMutabilitySelection(r *http.Request) (catalog.ECRTagMutabilityTarget, bool) {
	if len(r.URL.RawQuery) > ecrTagMutabilityQuery {
		return catalog.ECRTagMutabilityTarget{}, false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 4 {
		return catalog.ECRTagMutabilityTarget{}, false
	}
	exact := func(key string, max int) (string, bool) {
		values := q[key]
		if len(values) != 1 || values[0] == "" || len(values[0]) > max {
			return "", false
		}
		return values[0], true
	}
	region, rOK := exact("region", 32)
	account, aOK := exact("registryId", 12)
	name, nOK := exact("repositoryName", 256)
	arn, arnOK := exact("repositoryArn", 512)
	return catalog.ECRTagMutabilityTarget{Region: region, RegistryID: account, RepositoryName: name, RepositoryARN: arn},
		rOK && aOK && nOK && arnOK
}

// No header means the helper can issue the required-precondition error after
// checking IAM. Multiple, partial or weak entity tags are not this contract.
func ecrTagMutabilityIfMatch(values []string) (string, bool) {
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 || len(values[0]) < 3 || len(values[0]) > 128 ||
		values[0][0] != '"' || values[0][len(values[0])-1] != '"' {
		return "", false
	}
	return values[0][1 : len(values[0])-1], true
}

func ecrTagMutabilityInput(w http.ResponseWriter, r *http.Request) (string, int) {
	content := r.Header.Values("Content-Type")
	if len(content) != 1 || len(r.Header.Values("Content-Encoding")) != 0 {
		return "", http.StatusUnsupportedMediaType
	}
	media, params, err := mime.ParseMediaType(content[0])
	if err != nil || media != "application/json" ||
		len(params) != 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8")) {
		return "", http.StatusUnsupportedMediaType
	}
	if r.ContentLength > ecrTagMutabilityBody {
		return "", http.StatusRequestEntityTooLarge
	}
	if r.Body == nil {
		return "", http.StatusBadRequest
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ecrTagMutabilityBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return "", http.StatusRequestEntityTooLarge
	}
	if err != nil {
		return "", http.StatusBadRequest
	}
	// Exactly one JSON member; never discard an unknown or duplicate setting.
	reader := json.NewDecoder(bytes.NewReader(raw))
	start, startErr := reader.Token()
	key, keyErr := reader.Token()
	value, valueErr := reader.Token()
	end, endErr := reader.Token()
	_, trailingErr := reader.Token()
	mode, isString := value.(string)
	if startErr != nil || start != json.Delim('{') || keyErr != nil || key != "imageTagMutability" ||
		valueErr != nil || !isString || endErr != nil || end != json.Delim('}') || trailingErr != io.EOF {
		return "", http.StatusBadRequest
	}
	return mode, http.StatusOK
}

func ecrTagMutabilityFailure(w http.ResponseWriter, err error) {
	status, code, message := http.StatusInternalServerError, "StorageUnavailable", "Local ECR settings storage is unavailable."
	switch {
	case errors.Is(err, catalog.ErrECRTagMutabilityDenied):
		status, code, message = http.StatusForbidden, "AccessDenied", "An authenticated local operator acting as self is required."
	case errors.Is(err, catalog.ErrECRTagMutabilityInvalid):
		status, code, message = http.StatusBadRequest, "InvalidSelection", "Supply one exact repository, one plain tag mode and a single selected revision when saving."
	case errors.Is(err, sql.ErrNoRows):
		status, code, message = http.StatusNotFound, "RepositoryNotFound", "That ECR repository does not exist."
	case errors.Is(err, catalog.ErrECRTagMutabilityUnsupported):
		status, code, message = http.StatusConflict, "ReadOnlySetting", "Only plain tag mutability without exclusion filters is editable."
	case errors.Is(err, catalog.ErrECRTagMutabilityRevisionRequired):
		status, code, message = http.StatusPreconditionRequired, "RevisionRequired", "Select the current ECR setting before saving."
	case errors.Is(err, catalog.ErrECRTagMutabilityStale):
		status, code, message = http.StatusPreconditionFailed, "StaleRevision", "ECR repository settings changed. Reopen the editor before saving."
	}
	ecrTagMutabilityError(w, status, code, message)
}

func ecrTagMutabilityError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}
