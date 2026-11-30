package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestCognitoFederationSignoutRequiresMountedRuntimeAtSignedGateway(t *testing.T) {
	// The ordinary federation configuration flag authenticates signed
	// management, but does not mount the hosted signout runtime.
	a := localFederationFixture(t, filepath.Join(t.TempDir(), "signed-federation.sqlite"), true)
	call := func(action string, body map[string]any, status int, code string) []byte {
		t.Helper()
		req := federationSignedRequest(action, federationWireBody(t, body), "", federationRegion, federationService, "127.0.0.1:34017", nil)
		return federationAssertResponse(t, a, req, status, code).Body.Bytes()
	}
	var pool struct {
		UserPool struct{ ID string }
	}
	if err := json.Unmarshal(call("CreateUserPool", map[string]any{"PoolName": "ordinary federation fixture"}, http.StatusOK, ""), &pool); err != nil || pool.UserPool.ID == "" {
		t.Fatal("the signed fixture must create a scoped pool", err)
	}
	id := pool.UserPool.ID

	const slo = "https://127.0.0.1:18081/saml2/logout"
	metadata := strings.Replace(nativeFederationMetadata(t), fixtureSSO, "https://127.0.0.1:18081/saml", 1)
	metadata = strings.Replace(metadata, "</IDPSSODescriptor>",
		`<SingleLogoutService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="`+slo+`"/></IDPSSODescriptor>`, 1)
	details := map[string]string{"MetadataFile": metadata, "IDPInit": "false", "IDPSignout": "true"}
	profile := map[string]any{
		"UserPoolId": id, "ProviderName": "Entra", "ProviderType": "SAML",
		"ProviderDetails": details, "AttributeMapping": map[string]string{},
	}
	call("CreateIdentityProvider", profile, http.StatusBadRequest, "InvalidParameterException")
	call("DescribeIdentityProvider", map[string]any{"UserPoolId": id, "ProviderName": "Entra"}, http.StatusBadRequest, "ResourceNotFoundException")
	details["IDPSignout"] = "false"
	created := call("CreateIdentityProvider", profile, http.StatusOK, "")
	if !bytes.Contains(created, []byte(`"IDPSignout":"false"`)) || bytes.Contains(created, []byte("SLORedirectBindingURI")) {
		t.Fatal("plain signed management advertised unsupported signout")
	}
	delete(profile, "ProviderType")
	details["IDPSignout"] = "true"
	call("UpdateIdentityProvider", profile, http.StatusBadRequest, "InvalidParameterException")
	delete(details, "IDPSignout")
	if resaved := call("UpdateIdentityProvider", profile, http.StatusOK, ""); !bytes.Equal(resaved, created) {
		t.Fatal("legacy exact resave changed")
	}

	client := map[string]any{
		"UserPoolId": id, "ClientName": "ordinary app", "GenerateSecret": false,
		"AllowedOAuthFlowsUserPoolClient": true, "AllowedOAuthFlows": []string{"code"}, "AllowedOAuthScopes": []string{"openid"},
		"CallbackURLs": []string{fixtureCallback}, "SupportedIdentityProviders": []string{},
		"LogoutURLs": []string{"https://127.0.0.1:18080/signed-out"},
	}
	call("CreateUserPoolClient", client, http.StatusBadRequest, "InvalidParameterException")
	delete(client, "LogoutURLs")
	if legacy := call("CreateUserPoolClient", client, http.StatusOK, ""); bytes.Contains(legacy, []byte("LogoutURLs")) {
		t.Fatal("legacy client advertised an unconfigured signout destination")
	}
}
