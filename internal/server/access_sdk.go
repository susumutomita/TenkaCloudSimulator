package server

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type sdkAuthority = aws.STSAuthority

// SDK mode is opt-in through reserved local access-key names. Existing browser
// sessions and documented dummy SDK + local-header clients retain their paths.
func (a *Access) sdkAuthentication(w http.ResponseWriter, r *http.Request) (*http.Request, string, bool) {
	if strings.HasPrefix(r.URL.Path, catalog.KubernetesPath) {
		// Only the token for its cluster opens a Kubernetes API, as in AWS.
		request, identity, err := a.sdk.AuthenticateKubernetes(r)
		if err != nil {
			catalog.RefuseKubernetes(w)
		}
		return request, identity.Principal, true
	}
	if a.routes.ForwardEmulatorRole(w, r) {
		return r, "", true
	}
	authenticate := func(r *http.Request) (*http.Request, aws.SDKIdentity, error) {
		return a.sdk.AuthenticateRouted(r, a.routes)
	}
	authorization := r.Header.Get("Authorization")
	if aws.SignedMQTT(r) {
		authenticate = a.sdk.AuthenticateMQTT
	} else if !strings.Contains(authorization, "Credential=TCSIMOPERATOR/") && !strings.Contains(authorization, "Credential=TCSIMASIA") {
		return r, "", false
	}
	if r.Header.Get("X-Simulator-Token") != "" {
		sdkAuthenticationError(w, r, nil)
		return r, "", true
	}
	if _, err := r.Cookie(a.cookie); err == nil {
		sdkAuthenticationError(w, r, nil)
		return r, "", true
	}
	request, identity, err := authenticate(r)
	if refusal := (aws.Refusal{}); errors.As(err, &refusal) {
		refusal.Write(w, r)
		return r, "", true
	}
	if err != nil {
		sdkAuthenticationError(w, r, err)
		return r, "", true
	}
	return request, identity.Principal, true
}

// ServeInstances opens the AWS API to the virtual machines of this simulator.
func (a *Access) ServeInstances(api *aws.InstanceAPI) {
	api.Admit(a.sdk, http.HandlerFunc(a.serveInstance))
}

// serveInstance answers a request from inside a virtual machine. Such a request
// names an AWS endpoint as its host, so it does not pass ServeHTTP: it has no
// page, access token, cookie or operator key, only the signature of a role session,
// or the registry password that such a session asked for.
func (a *Access) serveInstance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if region, ok := catalog.RegistryRegion(r.Host); ok {
		request, identity, err := a.sdk.AuthenticateRegistry(r, region)
		if err == nil {
			request, ok = withPrincipal(request, identity.Principal)
		}
		if err != nil || !ok || identity.Principal == core.Administrator {
			catalog.RefuseRegistry(w, r)
			return
		}
		a.next.ServeHTTP(w, request)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_simulator/") || !strings.Contains(r.Header.Get("Authorization"), " Credential=TCSIMASIA") {
		sdkAuthenticationError(w, r, aws.ErrInstanceCaller)
		return
	}
	request, identity, err := a.sdk.AuthenticateRouted(r, nil)
	if refusal := (aws.Refusal{}); errors.As(err, &refusal) {
		refusal.Write(w, r)
		return
	}
	if err != nil {
		sdkAuthenticationError(w, r, err)
		return
	}
	request, ok := withPrincipal(request, identity.Principal)
	if !ok {
		sdkAuthenticationError(w, r, aws.ErrInstanceCaller)
		return
	}
	a.next.ServeHTTP(w, a.sdk.WithCloud9SessionLookup(request))
}

func sdkAuthenticationError(w http.ResponseWriter, r *http.Request, err error) {
	if aws.RefuseSignedS3(w, r, err) {
		return
	}
	// Do not expose whether a key, role or token exists. Preserve official wire
	// envelopes so SDK clients can display a typed error instead of XML parsing.
	const message = "The local AWS credentials or signature are invalid or expired."
	if strings.HasPrefix(r.Header.Get("X-Amz-Target"), cognitoidp.TargetPrefix) {
		cognitoidp.RejectAuthentication(w)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-amz-json-") || strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AmazonSSM.") || strings.HasPrefix(r.Header.Get("X-Amz-Target"), "TrentService.") {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": "UnrecognizedClientException", "message": message})
		return
	}
	if r.URL.Path == "/2015-03-31/functions" || strings.HasPrefix(r.URL.Path, "/2015-03-31/functions/") || strings.HasPrefix(r.URL.Path, "/2021-10-31/functions/") {
		// Lambda REST-JSON clients read the error type from this header.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-ErrorType", "UnrecognizedClientException")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"Type": "User", "message": message})
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(http.StatusForbidden)
	_ = xml.NewEncoder(w).Encode(struct {
		XMLName xml.Name `xml:"ErrorResponse"`
		Error   struct {
			Type, Code, Message string
		}
	}{Error: struct{ Type, Code, Message string }{"Sender", "InvalidClientTokenId", message}})
}

// Keep the authority type referenced here so access.go only needs the field and
// constructor hook; all SDK-specific behavior stays separate from UI sessions.
func newSDKAuthority(token string) *aws.STSAuthority { return aws.NewSTSAuthority(token) }
