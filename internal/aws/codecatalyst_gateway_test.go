package aws

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func TestCodeCatalystProtocolAndAuthority(t *testing.T) {
	team, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer team.Close()
	file := filepath.Join(t.TempDir(), "spaces.json")
	load := func(input string, ok bool) *codecatalyst.Fixture {
		t.Helper()
		if err = os.WriteFile(file, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := LoadCodeCatalystFixture(file)
		if (err == nil) != ok {
			t.Fatalf("fixture validation: %v", err)
		}
		return f
	}
	for _, bad := range []string{`{"spaces":[],"spaces":[]}`, `{"spaces":[{"name":"alpha","Name":"beta"}]}`, `{"spaces":[{"token":"unsupported"}]}`, `{"spaces":null}`, `{}{}`} {
		load(bad, false)
	}
	f := load(`{"spaces":[{"name":"demo","displayName":"Demo","regionName":"eu-west-1"}]}`, true)
	s, err := codecatalyst.New(team.Database(), f)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{CodeCatalyst: s}
	const path = "/v1/spaces/demo/projects"
	const good = `{"displayName":"Demo"}`
	request := func(method, url, body string, trusted bool, auth string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("X-Simulator-Service", "codecatalyst")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Simulator-Principal", "simulator-admin")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		if trusted {
			r = r.WithContext(provider.WithActor(r.Context(), provider.Actor{CredentialIdentity: "simulator-admin", CredentialRole: provider.CredentialOperator, ExerciseIdentity: "simulator-admin"}))
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != want || want >= 400 && w.Header().Get("X-Amzn-Errortype") == "" {
			t.Fatalf("%s %s want %d got %d %s", method, url, want, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	request("PUT", path, good, false, "", 403)
	request("PUT", path, good, true, "Bearer unsupported", 403)
	request("PUT", path, good, true, "AWS4-HMAC-SHA256 unsupported", 403)
	for _, bad := range []string{`{"DisplayName":"Demo"}`, `{"displayName":"Demo","description":null}`, `{"displayName":"a","displayName":"Demo"}`, good + good, `{"displayName":"Demo","role":"owner"}`, `{"displayName":"Demo","description":"\ud800"}`, strings.Repeat(" ", 16384) + good} {
		request("PUT", path, bad, true, "", 400)
	}
	request("PUT", path+"?spaceName=other", good, true, "", 400)
	request("PUT", path, good, true, "", 201)
	request("POST", path, `{"filters":[]}`, true, "", 400)
	request("POST", path, `{"maxResults":101}`, true, "", 400)
	request("PATCH", path+"/demo", `{}`, true, "", 400)
	for _, q := range []string{"maxResults=-1", "maxResults=1&maxResults=3", "nextToken=", "filters=x"} {
		request("POST", path+"/demo/workflows?"+q, `{}`, true, "", 400)
	}
	request("POST", path+"/demo/workflows", `{"maxResults":1}`, true, "", 400)
	request("POST", path+"/demo/workflows", `{"sortBy":[]}`, true, "", 400)
	request("GET", path+"/demo/workflows/bad", "", true, "", 400)
	request("DELETE", path+"/demo", `{}`, true, "", 400)
	request("GET", path+"/demo", "", true, "", 200)
	request("POST", "/v1/accessTokens", `{}`, true, "", 501)
}
