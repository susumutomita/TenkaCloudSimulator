package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/vmwarecloud"
)

// The token that the official client gets is a short copy of a local token: it
// has the same identity, opens one provider and ends with the token it came from.
func TestVMwareCloudTokenExchange(t *testing.T) {
	a, operator := browserAccess(t)
	now := time.Now()
	a.now = func() time.Time { return now }
	participant := participantCredential(t, a, operator)
	a.VMwareCloud = true
	exchange := func(token string) *httptest.ResponseRecorder {
		return browserRequest(a, "POST", vmwareCloudPath+vmwarecloud.TokenPath, url.Values{"refresh_token": {token}}.Encode(), "", nil, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	}
	issue := func(token string, seconds int) string {
		t.Helper()
		w := exchange(token)
		var answer struct {
			Token   string `json:"access_token"`
			Type    string `json:"token_type"`
			Expires int    `json:"expires_in"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Type != "bearer" || answer.Token == token || answer.Expires != seconds || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("The exchange answers %d %s.", w.Code, w.Body)
		}
		return answer.Token
	}
	open := func(path, token string) *httptest.ResponseRecorder {
		return browserRequest(a, "GET", path, "", "", nil, map[string]string{vmwarecloud.TokenHeader: token})
	}
	orgs := vmwareCloudPath + "/vmc/api/orgs"
	whole, short := issue(operator, 1800), issue(participant, 900)
	// An operator names an identity in a header of its own, so none is seen here.
	for token, principal := range map[string]string{whole: "", short: "reader"} {
		if w := open(orgs, token); w.Code != 204 || w.Header().Get("Seen-Principal") != principal {
			t.Fatalf("The token of %s answers %d for %q.", principal, w.Code, w.Header().Get("Seen-Principal"))
		}
		// Nothing else takes the token, neither in this header nor in that of the simulator.
		for _, w := range []*httptest.ResponseRecorder{open("/_simulator/v1/capabilities", token), open(vmwareCloudPath+"/../../v1/capabilities", token), browserRequest(a, "GET", orgs, "", token, nil, nil), exchange(token)} {
			if w.Code == 200 || w.Code == 204 {
				t.Fatalf("The token of %s opens more than its provider.", principal)
			}
		}
	}
	for _, wrong := range []string{"", "wrong"} {
		if w := exchange(wrong); w.Code != 400 {
			t.Fatalf("The API token %q answers %d.", wrong, w.Code)
		}
	}
	refused := open(orgs, "wrong")
	var body struct {
		Status int    `json:"status"`
		Path   string `json:"path"`
		Code   string `json:"error_code"`
	}
	if json.Unmarshal(refused.Body.Bytes(), &body) != nil || refused.Code != http.StatusUnauthorized || body.Status != 401 || body.Path != "/vmc/api/orgs" || body.Code != "UNAUTHENTICATED" {
		t.Fatalf("A wrong token answers %d %s.", refused.Code, refused.Body)
	}
	now = now.Add(15 * time.Minute)
	if open(orgs, short).Code != 401 || open(orgs, whole).Code != 204 {
		t.Fatal("The token of the participant did not end with the one it came from.")
	}
	// A new token takes the place of the oldest one from the same token, and of no other.
	for range vmwareTokensOfOne - 1 {
		issue(operator, 1800)
	}
	if open(orgs, whole).Code != 204 {
		t.Fatal("A token ended before its identity had too many.")
	}
	last := issue(operator, 1800)
	if open(orgs, whole).Code != 401 || open(orgs, last).Code != 204 {
		t.Fatal("The oldest token did not make room for the newest.")
	}
	// The tokens of a participant all end together, and still the oldest goes first.
	alice := participantCredential(t, a, operator)
	first, second := issue(alice, 900), issue(alice, 900)
	for range vmwareTokensOfOne - 1 {
		issue(alice, 900)
	}
	if open(orgs, first).Code != 401 || open(orgs, second).Code != 204 {
		t.Fatal("Not the oldest token of the participant made room.")
	}
	for i := len(a.vmwareTokens); i < vmwareTokenLimit; i++ {
		a.vmwareTokens[[32]byte{byte(i), byte(i >> 8)}] = vmwareSession{browserSession: browserSession{accessSession{"another", now.Add(time.Minute)}, [32]byte{1}}}
	}
	if w := exchange(participantCredential(t, a, operator)); w.Code != http.StatusTooManyRequests {
		t.Fatalf("One token too many answers %d.", w.Code)
	}
	now = now.Add(30 * time.Minute)
	if open(orgs, last).Code != 401 {
		t.Fatal("The token did not end.")
	}
	issue(operator, 1800)
	if a.VMwareCloud = false; exchange(operator).Code != http.StatusUnauthorized {
		t.Fatal("The token service answers although the provider is left out.")
	}
}
