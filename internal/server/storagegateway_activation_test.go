package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestStorageGatewayApplianceIssuesActivationKeysForParticipants(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeState() })
	token := strings.Repeat("b", 64)
	access, err := NewAccess(h, token, false)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(access)
	t.Cleanup(s.Close)
	owner := map[string]string{"X-Simulator-Token": token}
	status(t, s, "GET", storageGatewayActivationPath+"?activationRegion=us-east-1", "", 401, nil)
	for _, query := range []string{"", "?activationRegion=us-east-1&activationRegion=us-east-1", "?activationRegion=us-east-1&gatewayType=VTL", "?activationRegion=mars-1"} {
		status(t, s, "GET", storageGatewayActivationPath+query, "", 400, owner)
	}
	response, _ := call(t, s, "POST", storageGatewayActivationPath+"?activationRegion=us-east-1", "", owner)
	if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Allow") != "GET" {
		t.Fatalf("method %v", response)
	}

	// A participant with only ActivateGateway and DescribeGatewayInformation.
	status(t, s, "PUT", "/_simulator/v1/iam/principals/operator/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["storagegateway:ActivateGateway","storagegateway:DescribeGatewayInformation"],"Resource":"*"}]}`, 200, owner)
	raw := status(t, s, "POST", "/_simulator/v1/access", `{"Principal":"operator"}`, 200, owner)
	var session struct{ AccessToken string }
	if json.Unmarshal(raw, &session) != nil || session.AccessToken == "" {
		t.Fatal("missing participant token")
	}
	participant := map[string]string{"X-Simulator-Token": session.AccessToken}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", s.URL+storageGatewayActivationPath+"?activationRegion=us-east-1", nil)
	req.Header.Set("X-Simulator-Token", session.AccessToken)
	redirect, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	redirect.Body.Close()
	location, err := url.Parse(redirect.Header.Get("Location"))
	if redirect.StatusCode != http.StatusFound || err != nil || location.Path != "/_simulator/console/" || location.Query().Get("activationRegion") != "us-east-1" {
		t.Fatalf("redirect %d %s", redirect.StatusCode, redirect.Header.Get("Location"))
	}
	key := location.Query().Get("activationKey")
	if !regexp.MustCompile(`^[A-Z0-9]{5}(-[A-Z0-9]{5}){4}$`).MatchString(key) {
		t.Fatalf("key %q", key)
	}
	signed := func(headers map[string]string, op string) map[string]string {
		out := map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "StorageGateway_20130630." + op,
			"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/storagegateway/aws4_request, SignedHeaders=host, Signature=0"}
		for k, v := range headers {
			out[k] = v
		}
		return out
	}
	activate := `{"ActivationKey":"` + key + `","GatewayName":"edge","GatewayTimezone":"GMT","GatewayRegion":"us-east-1","GatewayType":"VTL"}`
	// Tags need AddTagsToResource, which the participant lacks: nothing is consumed.
	tagged := `{"ActivationKey":"` + key + `","GatewayName":"edge","GatewayTimezone":"GMT","GatewayRegion":"us-east-1","Tags":[{"Key":"k","Value":"v"}]}`
	status(t, s, "POST", "/", tagged, 403, signed(participant, "ActivateGateway"))
	var created struct{ GatewayARN string }
	if err := json.Unmarshal(status(t, s, "POST", "/", activate, 200, signed(participant, "ActivateGateway")), &created); err != nil || created.GatewayARN == "" {
		t.Fatalf("activate %v", err)
	}
	status(t, s, "POST", "/", `{"GatewayARN":"`+created.GatewayARN+`"}`, 200, signed(participant, "DescribeGatewayInformation"))
	status(t, s, "POST", "/", `{"GatewayARN":"`+created.GatewayARN+`"}`, 403, signed(participant, "ShutdownGateway"))
	status(t, s, "POST", "/", `{"GatewayARN":"`+created.GatewayARN+`"}`, 200, signed(owner, "ShutdownGateway"))
}
