package aws

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// An SDK without AWS_ENDPOINT_URL signs the name that the service has in AWS.
func TestARoleFindsTheServicesByTheirNamesInAWS(t *testing.T) {
	const pools = "cognito-idp.us-east-1.amazonaws.com"
	s := repeatStage(t, onePolicy(allowIf("cognito-idp:*", "*", teamOfResource)), nil)
	asked := make(chan string, 1)
	var last *http.Request // at the emulator
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "ListUserPools" {
			last = r
			asked <- r.Host
			_, _ = io.WriteString(w, `{"UserPools":[]}`)
			return true
		}
		return serve(w, r, operation, form, body)
	}
	hosts := serviceHosts("us-east-1", "000000000000")
	authority, secure, err := serviceCertificate(hosts)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(authority))
	leaf, err := x509.ParseCertificate(secure.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, scopes := range hosts {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil || len(scopes) == 0 {
			t.Error(name, scopes, err)
		}
		if strings.HasPrefix(name, "s3.") || strings.Contains(name, ".s3.") {
			t.Errorf("the public files of Amazon S3 are out of reach at %s", name)
		}
	}
	for name, want := range map[string][]serviceScope{
		"bedrock-runtime.us-east-1.amazonaws.com":   {{"bedrock", "us-east-1"}},
		"000000000000.ddb.us-east-1.amazonaws.com":  {{"dynamodb", "us-east-1"}},
		"maps.geo.us-east-1.amazonaws.com":          {{"geo", "us-east-1"}, {"geo-maps", "us-east-1"}},
		"organizations.us-east-1.amazonaws.com":     {{"organizations", "us-east-1"}},
		"networkmanager.us-west-2.amazonaws.com":    {{"networkmanager", "us-west-2"}},
		"dsql.us-east-1.api.aws":                    {{"dsql", "us-east-1"}},
		"api.tunneling.iot.us-east-1.amazonaws.com": {{"IoTSecuredTunneling", "us-east-1"}},
		"dynamodb.us-west-2.amazonaws.com":          nil,
	} {
		if !slices.Equal(hosts[name], want) {
			t.Errorf("%s: %v", name, hosts[name])
		}
	}
	if there := serviceHosts("eu-west-1", "000000000000"); !slices.Equal(there["sts.amazonaws.com"], []serviceScope{{"sts", "us-east-1"}}) || there["sts.eu-west-1.amazonaws.com"] == nil {
		t.Error("AWS STS has two names in most Regions")
	}
	server, target := pipeServer(s.routes.named(hosts), secure)
	defer server.Close()
	over := func(http2 bool) *http.Client {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: http2,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return target(ctx) }}}
		t.Cleanup(client.CloseIdleConnections)
		return client
	}
	client := over(false)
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
		"with its port":      {pools + ":443", present, http.StatusOK},
		"another service":    {"logs.us-east-1.amazonaws.com", present, http.StatusForbidden},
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
			if host := <-asked; host != tc.host || !strings.Contains(string(text), "UserPools") {
				t.Errorf("%s: the emulator got %s and answered %s", name, host, text)
			}
		}
	}
	// Over HTTP/2, some SDKs sign the name in :authority. The emulator gets a
	// signature that it can verify.
	client = over(true)
	sig.headers = ":authority;content-length;" + strings.Replace(sig.headers, "host;", "", 1)
	const page = `{"MaxResults":1}`
	for name, tc := range map[string]struct {
		as     signer
		change func(*http.Request)
		status int
	}{
		"a request over HTTP/2":        {present, func(*http.Request) {}, http.StatusOK},
		"another secret":               {signer{present.key, "other", present.token}, func(*http.Request) {}, http.StatusForbidden},
		"another session":              {signer{present.key, present.secret, "other"}, func(*http.Request) {}, http.StatusForbidden},
		"a header without a signature": {present, func(r *http.Request) { r.Header.Set("X-Amz-Extra", "1") }, http.StatusForbidden},
		"a stream in both directions": {present, func(r *http.Request) {
			r.Header.Set("X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-EVENTS")
			open, _ := io.Pipe() // It does not end.
			r.Body, r.ContentLength = open, -1
			t.Cleanup(func() { _ = open.Close() })
			signed := sig
			signed.headers = strings.Replace(sig.headers, "content-length;", "", 1)
			signLikeSDK(r, present, signed, nil)
		}, http.StatusForbidden},
		"such a stream with the host": {present, func(r *http.Request) {
			r.Header.Set("X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-EVENTS")
			open, _ := io.Pipe()
			r.Body, r.ContentLength = open, -1
			t.Cleanup(func() { _ = open.Close() })
			signed := sig
			signed.headers = strings.Replace(sig.headers, ":authority;content-length;content-type;", "content-type;host;", 1)
			signLikeSDK(r, present, signed, nil)
		}, http.StatusForbidden},
		"another body": {present, func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"MaxResults":2}`)) }, http.StatusForbidden},
	} {
		r := roleRequest(t.Context(), tc.as, "cognito-idp", "ListUserPools", page, time.Now())
		r.RequestURI, r.URL, r.Host = "", &url.URL{Scheme: "https", Host: pools, Path: "/"}, pools
		signLikeSDK(r, tc.as, sig, []byte(page))
		tc.change(r)
		answer, err := client.Do(r)
		if err != nil {
			t.Fatal(name, err)
		}
		text, _ := io.ReadAll(answer.Body)
		_ = answer.Body.Close()
		if answer.StatusCode != tc.status || answer.ProtoMajor != 2 {
			t.Errorf("%s: HTTP/%d %d %s", name, answer.ProtoMajor, answer.StatusCode, text)
		}
		if answer.StatusCode == http.StatusOK {
			if host := <-asked; host != pools {
				t.Errorf("%s: the emulator got %s", name, host)
			}
			seen, err := parseScopedSignature(last, s.routes, true)
			if err != nil || strings.Contains(seen.headers, ":") || !signsItsHeaders(last, seen) || !present.verify(last, seen, []byte(page), time.Now()) {
				t.Errorf("%s: the emulator refuses %v: %v", name, last.Header, err)
			}
		}
	}
	// The name opens nothing outside of the container.
	if w := s.call("cognito-idp", "ListUserPools", `{}`); w.Code != http.StatusOK {
		t.Error(w.Code, w.Body)
	}
	<-asked
	s.settle()
}
