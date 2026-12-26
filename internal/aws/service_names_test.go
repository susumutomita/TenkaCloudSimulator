package aws

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// An SDK without AWS_ENDPOINT_URL signs the name that the service has in AWS.
func TestARoleFindsTheServicesByTheirNamesInAWS(t *testing.T) {
	const pools = "cognito-idp.us-east-1.amazonaws.com"
	s := repeatStage(t, onePolicy(allowIf("cognito-idp:*", "*", teamOfResource)), nil)
	hosts := make(chan string, 1)
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "ListUserPools" {
			hosts <- r.Host
			_, _ = io.WriteString(w, `{"UserPools":[]}`)
			return true
		}
		return serve(w, r, operation, form, body)
	}
	names := serviceHosts("us-east-1")
	authority, secure, err := serviceCertificate(names)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(authority))
	leaf, err := x509.ParseCertificate(secure.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil || seen[name] {
			t.Error(name, err)
		}
		seen[name] = true
	}
	if seen["s3.us-east-1.amazonaws.com"] {
		t.Error("the public files of Amazon S3 are out of reach")
	}
	server, target := pipeServer(s.routes.named(names), secure)
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return target(ctx) }}}
	defer client.CloseIdleConnections()
	present := signer{"ASIACALLER01", rolesSecret, rolesToken}
	sig, err := parseScopedSignature(roleRequest(t.Context(), present, "cognito-idp", "ListUserPools", "", time.Now()), s.routes, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		host   string
		as     signer
		status int
	}{
		"a service":          {pools, present, http.StatusOK},
		"another name":       {"cognito-idp.eu-west-1.amazonaws.com", present, http.StatusMisdirectedRequest},
		"an unknown session": {pools, signer{"ASIACALLER01", rolesSecret, "other"}, http.StatusForbidden},
		"a key of a user":    {pools, signer{"AKIACALLER01", rolesSecret, ""}, http.StatusForbidden},
		"a key of Tenka":     {pools, signer{"TCSIMASIA01", rolesSecret, "token"}, http.StatusForbidden},
	} {
		r := roleRequest(t.Context(), tc.as, "cognito-idp", "ListUserPools", `{"MaxResults":1}`, time.Now())
		r.RequestURI, r.URL, r.Host = "", &url.URL{Scheme: "https", Host: pools, Path: "/"}, tc.host
		if tc.as.token == "" {
			r.Header.Del("X-Amz-Security-Token")
		} else {
			signLikeSDK(r, tc.as, sig, []byte(`{"MaxResults":1}`))
		}
		answer, err := client.Do(r)
		if err != nil {
			t.Fatal(name, err)
		}
		text, _ := io.ReadAll(answer.Body)
		_ = answer.Body.Close()
		if answer.StatusCode != tc.status {
			t.Errorf("%s: %d %s", name, answer.StatusCode, text)
		}
		if tc.status == http.StatusOK {
			if host := <-hosts; host != tc.host || !strings.Contains(string(text), "UserPools") {
				t.Errorf("%s: the emulator got %s and answered %s", name, host, text)
			}
		}
	}
	// The name opens nothing outside of the container.
	if w := s.call("cognito-idp", "ListUserPools", `{}`); w.Code != http.StatusOK {
		t.Error(w.Code, w.Body)
	}
	<-hosts
	s.settle()
}
