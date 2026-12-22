package server

import (
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func TestAWSSignedServiceRoutes(t *testing.T) {
	var sent, served atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := sent.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != `{"Name":"/test"}` || r.Header.Get("X-Amz-Target") != "AmazonSSM.GetParameter" ||
			r.Header.Get("X-Simulator-Token") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Proxy-Authorization") != "" ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential=EMULATORONLY/") || strings.Contains(r.Header.Get("Authorization"), "TCSIM") {
			t.Error("upstream must receive only the re-signed request")
		}
		w.Header().Set("Set-Cookie", "unused=refused")
		w.Header().Set("X-Amzn-Requestid", "delivered")
		switch n {
		case 1:
			w.WriteHeader(409)
			_, _ = io.WriteString(w, "upstream-error")
		case 2:
			http.Redirect(w, r, "/must-not-follow", 307)
		default:
			t.Error("unexpected replay")
		}
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	dir := filepath.Join(t.TempDir(), port)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "emulator_credentials"), []byte("[default]\naws_access_key_id=EMULATORONLY\naws_secret_access_key=only-synthetic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	routes, err := aws.NewServiceRoutes([]string{"sts=tenka", "*=aws-emulator"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	const operator = "local-synthetic-operator-for-test-only"
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		if _, ok := aws.SDKIdentityFromContext(r.Context()); !ok {
			t.Error("native dispatch lost authenticated identity")
		}
		w.WriteHeader(204)
	})
	a, err := NewAccessWithRoutes(h, operator, false, routes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewAccessWithRoutes(h, operator, true, routes); err == nil {
		t.Fatal("remote service routing")
	}
	call := func(service string, change func(*http.Request), want int) *httptest.ResponseRecorder {
		t.Helper()
		r := accessSDKRequest("TCSIMOPERATOR", operator, "", service, "")
		r.URL.Scheme, r.URL.Host = "", ""
		r.RequestURI = "/"
		if change != nil {
			change(r)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s status=%d want=%d", service, w.Code, want)
		}
		return w
	}
	if w := call("sts", nil, 204); w.Header().Get("X-Simulator-AWS-Backend") != "tenka" {
		t.Fatal("override did not win")
	}
	for _, tc := range []struct {
		change func(*http.Request)
		want   int
	}{
		{func(r *http.Request) { r.Header.Set("X-Simulator-Principal", "simulator-admin") }, 400},
		{func(r *http.Request) { r.Header.Set("Cookie", "unrelated=browser") }, 400},
		{func(r *http.Request) { r.URL.Path = "/_simulator/v1/capabilities" }, 400},
		{func(r *http.Request) { r.Header.Set("X-Amz-Target", "CodeBuild_20161006.ListProjects") }, 403},
		{func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("{}")) }, 403},
		{func(r *http.Request) { r.URL.Path = "/__admin/health" }, 400},
	} {
		w := call("ssm", tc.change, tc.want)
		if refused := w.Header().Get("X-Amzn-ErrorType") == "UnsupportedOperation"; refused != (tc.want == 400) {
			t.Error("a refusal must differ from an authentication failure", w.Body)
		}
	}
	if served.Load() != 1 || sent.Load() != 0 {
		t.Fatal("rejected call dispatched")
	}
	w := call("ssm", func(r *http.Request) { r.Header.Set("Proxy-Authorization", "unused") }, 409)
	if w.Header().Get("X-Simulator-AWS-Backend") != "aws-emulator" || w.Header().Get("Set-Cookie") != "" ||
		w.Header().Get("X-Amzn-Requestid") != "delivered" || w.Body.String() != "upstream-error" {
		t.Fatal("upstream response")
	}
	w = call("ssm", nil, 502)
	if w.Header().Get("Location") != "" {
		t.Fatal("redirect escaped")
	}
	upstream.Close()
	call("ssm", nil, 502)
	if served.Load() != 1 || sent.Load() != 2 {
		t.Fatalf("native=%d emulator=%d", served.Load(), sent.Load())
	}
}
