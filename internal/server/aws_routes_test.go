package server

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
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
	routes, err := aws.NewServiceRoutes([]string{"sts=tenka", "*=aws-emulator"}, emulatorDirectory(t, upstream))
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
		{func(r *http.Request) { r.Header.Set("X-Amz-Target", "CodeBuild_20161006.ListProjects") }, 400},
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

func TestOnlyTheOperatorListsEmulatorResources(t *testing.T) {
	const operator = "local-synthetic-operator-for-test-only"
	a, err := NewAccessWithRoutes(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }), operator, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(method, path, token, principal, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("X-Simulator-Token", token)
		}
		if principal != "" {
			r.Header.Set("X-Simulator-Principal", principal)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}
	var issued struct{ AccessToken string }
	if err := json.Unmarshal(ask(http.MethodPost, "/_simulator/v1/access", operator, "", `{"Principal":"reader"}`).Body.Bytes(), &issued); err != nil || issued.AccessToken == "" {
		t.Fatal("no participant session", err)
	}
	const path = aws.EmulatorResourcesPath + "lambda?region=us-east-1"
	for name, tc := range map[string]struct {
		token, principal string
		status           int
	}{
		"nobody":             {"", "", http.StatusUnauthorized},
		"participant":        {issued.AccessToken, "", http.StatusForbidden},
		"operator as reader": {operator, "reader", http.StatusForbidden},
		"operator":           {operator, "", http.StatusConflict}, // No emulator owns the service.
		"selected operator":  {operator, "simulator-admin", http.StatusConflict},
	} {
		if w := ask(http.MethodGet, path, tc.token, tc.principal, ""); w.Code != tc.status {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
	if w := ask(http.MethodGet, strings.TrimSuffix(aws.EmulatorResourcesPath, "/")+"-other", operator, "", ""); w.Code != http.StatusTeapot {
		t.Fatalf("a neighbouring path was taken: %d", w.Code)
	}
}

// The map of delegated services and the lists come from one configured server.
func TestAWSDelegatedListsFollowTheSignIn(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"Functions":[]}`)
	}))
	defer upstream.Close()
	routes, err := aws.NewServiceRoutes([]string{"lambda=aws-emulator"}, emulatorDirectory(t, upstream))
	if err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	h, closeServer, err := NewWithProviders(filepath.Join(t.TempDir(), "state.db"), ProviderConfig{CloudStorage: DefaultCloudStorageConfig(), AWSRoutes: routes})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeServer(); err != nil {
			t.Error(err)
		}
	}()
	operator := strings.Repeat("o", 64)
	a, err := NewAccessWithRoutes(h, operator, false, routes)
	if err != nil {
		t.Fatal(err)
	}
	participant := participantCredential(t, a, operator)
	operatorCookie, participantCookie := browserSignIn(t, a, operator, nil), browserSignIn(t, a, participant, nil)
	reader := map[string]string{"X-Simulator-Principal": "reader"}
	for name, tc := range map[string]struct {
		token            string
		cookie           *http.Cookie
		headers          map[string]string
		capability, list int
		delegatedShown   bool
	}{
		"operator cookie":          {cookie: operatorCookie, capability: 200, list: 200, delegatedShown: true},
		"operator token":           {token: operator, capability: 200, list: 200, delegatedShown: true},
		"cookie selecting another": {cookie: operatorCookie, headers: reader, capability: 200, list: 403},
		"token selecting another":  {token: operator, headers: reader, capability: 200, list: 403},
		"participant cookie":       {cookie: participantCookie, capability: 200, list: 403},
		"participant token":        {token: participant, capability: 200, list: 403},
		"nobody":                   {capability: 401, list: 401},
		"bearer token":             {headers: map[string]string{"Authorization": "Bearer " + operator}, capability: 401, list: 401},
	} {
		before := calls.Load()
		w := browserRequest(a, http.MethodGet, "/_simulator/v1/capabilities", "", tc.token, tc.cookie, tc.headers)
		var capabilities map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &capabilities); w.Code == 200 && (err != nil || capabilities["services"] == nil) {
			t.Errorf("%s: no capabilities: %v", name, err)
		}
		shown, present := capabilities["emulatorResources"]
		if w.Code != tc.capability || present != tc.delegatedShown || present && !reflect.DeepEqual(shown, map[string]any{"lambda": "all"}) || calls.Load() != before {
			t.Errorf("%s: capabilities %d %v after %d calls", name, w.Code, shown, calls.Load()-before)
		}
		w = browserRequest(a, http.MethodGet, aws.EmulatorResourcesPath+"lambda?region=us-east-1", "", tc.token, tc.cookie, tc.headers)
		sent := int32(0)
		if tc.list == 200 {
			sent = 1
		}
		if w.Code != tc.list || calls.Load()-before != sent {
			t.Errorf("%s: list %d after %d calls", name, w.Code, calls.Load()-before)
		}
		var list map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &list)
		if want := (map[string]any{"Service": "lambda", "Region": "us-east-1", "Items": []any{}, "Truncated": false}); tc.list == 200 && !reflect.DeepEqual(list, want) {
			t.Errorf("%s: list %s", name, w.Body)
		}
	}
}

func TestCapabilitiesNameDelegatedServicesToTheOperator(t *testing.T) {
	upstream := httptest.NewTLSServer(http.NotFoundHandler())
	defer upstream.Close()
	routes, err := aws.NewServiceRoutes([]string{"s3=tenka", "lambda=aws-emulator", "ec2=aws-emulator"}, emulatorDirectory(t, upstream))
	if err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	named := func(selected *aws.ServiceRoutes, principal, exercise string, role provider.CredentialRole, authentication string) any {
		r := httptest.NewRequest(http.MethodGet, "/_simulator/v1/capabilities", nil)
		r = r.WithContext(provider.WithActor(r.Context(), provider.Actor{CredentialIdentity: principal, ExerciseIdentity: exercise, CredentialRole: role}))
		w := httptest.NewRecorder()
		w.Header().Set("X-Simulator-Authentication", authentication)
		capabilities := map[string]any{}
		addEmulatorResourcesCapability(w, r, capabilities, selected)
		return capabilities["emulatorResources"]
	}
	const host = "simulator-admin"
	if got := named(routes, host, host, provider.CredentialOperator, "required"); !reflect.DeepEqual(got, map[string]string{"lambda": "all"}) {
		t.Fatalf("operator: %v", got)
	}
	for name, got := range map[string]any{
		"participant":        named(routes, "reader", "reader", provider.CredentialParticipant, "required"),
		"operator as reader": named(routes, host, "reader", provider.CredentialOperator, "required"),
		"no authentication":  named(routes, host, host, provider.CredentialOperator, ""),
		"no delegation":      named(nil, host, host, provider.CredentialOperator, "required"),
	} {
		if got != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func emulatorDirectory(t *testing.T, upstream *httptest.Server) string {
	t.Helper()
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
	return dir
}
