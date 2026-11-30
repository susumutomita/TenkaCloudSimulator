package cognitoidp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func updateFederationClientFixture(t *testing.T, handler http.Handler, op string, body map[string]any, status int, code string) []byte {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4566/", bytes.NewReader(raw))
	r.RemoteAddr = "127.0.0.1:40483"
	r.Header.Set("Content-Type", JSONMediaType)
	r.Header.Set("X-Amz-Target", TargetPrefix+op)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("X-Amzn-Errortype") != code {
		t.Fatalf("%s: status/code = %d/%s, want %d/%s", op, w.Code, w.Header().Get("X-Amzn-Errortype"), status, code)
	}
	return w.Body.Bytes()
}

func hostedFederationUpdateProvider(t *testing.T, name string) federationProviderInput {
	t.Helper()
	p := federationProviderFixture(t, name)
	p.MetadataFile = strings.ReplaceAll(p.MetadataFile, "http://127.0.0.1:", "https://127.0.0.1:")
	return p
}

func federationUpdateProfile(poolID, clientID, provider, callback string) map[string]any {
	return map[string]any{
		"UserPoolId": poolID, "ClientId": clientID, "ClientName": "Updated client",
		"AllowedOAuthFlowsUserPoolClient": true, "AllowedOAuthFlows": []string{"code"},
		"AllowedOAuthScopes": []string{"openid"}, "SupportedIdentityProviders": []string{provider},
		"CallbackURLs": []string{callback},
	}
}

func TestLocalFederationUpdateNativeAndHostedReadSameClient(t *testing.T) {
	keycloak := hostedFederationUpdateProvider(t, "Keycloak")
	browser, publisher, scope, id, client := newHostedFixture(t, keycloak)
	entra := hostedFederationUpdateProvider(t, "Entra")
	entra.MetadataFile = strings.ReplaceAll(entra.MetadataFile, ":18081/", ":18082/")
	provider, err := publisher.addProvider(t.Context(), id, entra)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := publisher.addClient(t.Context(), id, federationClientInput{
		Name: "Other client", Callbacks: []string{hostedFixtureCallback}, Providers: []string{"Keycloak"}, Scopes: []string{"openid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, original, err := publisher.configuration(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	handler := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, func(_ context.Context, action, arn string) bool {
		actions = append(actions, action)
		return arn == scope.arn(id) && (action == updateFederationClient || action == describeFederationClient)
	})
	callback := "https://127.0.0.1:18447/callback?app=updated"
	authorize := func(selected, redirect string, want int) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect},
			"scope": {"openid"}, "state": {"native-update-state"}, "nonce": {"native-update-nonce"},
			"code_challenge": {hostedDigest(strings.Repeat("v", 43))}, "code_challenge_method": {"S256"}, "identity_provider": {selected}}
		r := hostedFixtureRequest(http.MethodGet, hostedPrefix+id+"/"+hostedAuthorize+"?"+form.Encode(), nil)
		w := httptest.NewRecorder()
		browser.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("authorize: %d, want %d", w.Code, want)
		}
		if want >= 400 && (w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "") {
			t.Fatal("rejected authorization response attempted navigation or session enrollment")
		}
		return w
	}
	authorize("Keycloak", hostedFixtureCallback, http.StatusFound)
	authorize("Entra", callback, http.StatusBadRequest)
	selector := map[string]any{"UserPoolId": id, "ClientId": client}
	stored := updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, federationUpdateProfile(id, client, "Entra", callback), http.StatusOK, "")
	if described := updateFederationClientFixture(t, handler, nativeDescribeUserPoolClient, selector, http.StatusOK, ""); !bytes.Equal(stored, described) {
		t.Fatal("Describe drifted from the committed Update projection")
	}
	if !slices.Equal(actions, []string{updateFederationClient, describeFederationClient}) {
		t.Fatalf("unexpected IAM actions: %v", actions)
	}
	var view struct {
		UserPoolClient map[string]json.RawMessage
	}
	if json.Unmarshal(stored, &view) != nil || len(view.UserPoolClient) != 8 ||
		clientString(view.UserPoolClient["ClientId"]) != client || clientString(view.UserPoolClient["UserPoolId"]) != id ||
		clientString(view.UserPoolClient["ClientName"]) != "Updated client" ||
		string(view.UserPoolClient["SupportedIdentityProviders"]) != `["Entra"]` ||
		string(view.UserPoolClient["CallbackURLs"]) != `["`+callback+`"]` ||
		string(view.UserPoolClient["AllowedOAuthScopes"]) != `["openid"]` {
		t.Fatal("the native reply did not preserve the selected IDs and exact local client projection")
	}
	cfg, newRevision, err := publisher.configuration(t.Context(), id)
	at := cfg.clientIndex(sibling.ID)
	if err != nil || newRevision == original || at < 0 || !slices.Equal(cfg.Clients[at].Providers, sibling.Providers) ||
		!slices.Equal(cfg.Clients[at].Callbacks, sibling.Callbacks) || cfg.Clients[at].Name != sibling.Name {
		t.Fatal("Update did not create a new configuration revision or changed the other client", err)
	}
	authorize("Keycloak", hostedFixtureCallback, http.StatusBadRequest)
	approved := authorize("Entra", callback, http.StatusFound)
	location, err := url.Parse(approved.Header().Get("Location"))
	if err != nil || location.Scheme+"://"+location.Host+location.Path != provider.RedirectURL ||
		location.Query().Get("SAMLRequest") == "" || location.Query().Get("Signature") == "" {
		t.Fatal("hosted authorization did not use the newly selected existing local provider")
	}
}

func TestLocalFederationUpdateRejectsIncompleteUnsupportedOrAbsentConfiguration(t *testing.T) {
	_, publisher, scope, id, client := newHostedFixture(t, hostedFederationUpdateProvider(t, "Keycloak"))
	var hits int
	handler := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, func(_ context.Context, action, arn string) bool {
		hits++
		return action == updateFederationClient && arn == scope.arn(id)
	})
	_, revision, err := publisher.configuration(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"ClientName", "AllowedOAuthFlows", "AllowedOAuthFlowsUserPoolClient", "AllowedOAuthScopes", "CallbackURLs", "SupportedIdentityProviders"} {
		t.Run("cannot omit "+field, func(t *testing.T) {
			input := federationUpdateProfile(id, client, "Keycloak", hostedFixtureCallback)
			delete(input, field)
			updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, input, 400, "InvalidParameterException")
		})
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"AllowedOAuthFlowsUserPoolClient", false}, {"AllowedOAuthFlows", []string{"implicit"}}, {"AllowedOAuthScopes", []string{"email"}},
		{"CallbackURLs", []string{"https://example.invalid/callback"}}, {"SupportedIdentityProviders", []string{"Unregistered"}},
		{"SupportedIdentityProviders", []string{}}, {"SupportedIdentityProviders", nil},
		{"SupportedIdentityProviders", []string{"Keycloak", "Keycloak"}}, {"GenerateSecret", false},
		{"DefaultRedirectURI", hostedFixtureCallback}, {"LogoutURLs", []string{}}, {"ClientSecret", "not-used"}, {"AccessTokenValidity", 1},
	} {
		t.Run(tc.field, func(t *testing.T) {
			input := federationUpdateProfile(id, client, "Keycloak", hostedFixtureCallback)
			input[tc.field] = tc.value
			updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, input, 400, "InvalidParameterException")
		})
	}
	if hits != 0 {
		t.Fatal("malformed or unsupported updates were authorized")
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, federationUpdateProfile(id, client, "Entra", hostedFixtureCallback),
		400, "ResourceNotFoundException")
	missingClient := strings.Repeat("0", 24)
	if missingClient == client {
		missingClient = strings.Repeat("1", 24)
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, federationUpdateProfile(id, missingClient, "Keycloak", hostedFixtureCallback),
		400, "ResourceNotFoundException")
	denied := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, func(context.Context, string, string) bool { return false })
	updateFederationClientFixture(t, denied, nativeUpdateUserPoolClient, federationUpdateProfile(id, client, "Keycloak", hostedFixtureCallback),
		403, "AccessDeniedException")
	_, current, err := publisher.configuration(t.Context(), id)
	if err != nil || current != revision {
		t.Fatal("refused Update changed the configuration revision", err)
	}
}

func TestLocalFederationUpdateRequiresActualSQLiteWrite(t *testing.T) {
	_, publisher, scope, id, client := newHostedFixture(t)
	handler := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, federationAllow)
	selector := map[string]any{"UserPoolId": id, "ClientId": client}
	before := updateFederationClientFixture(t, handler, nativeDescribeUserPoolClient, selector, 200, "")
	_, revision, err := publisher.configuration(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publisher.store.db.ExecContext(t.Context(), `CREATE TRIGGER fixture_refused_federation_write
		BEFORE UPDATE OF federation_state ON aws_cognito_user_pools BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	input := federationUpdateProfile(id, client, "Entra", hostedFixtureCallback)
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, input, 500, "InternalErrorException")
	after := updateFederationClientFixture(t, handler, nativeDescribeUserPoolClient, selector, 200, "")
	_, current, err := publisher.configuration(t.Context(), id)
	if err != nil || current != revision || !bytes.Equal(before, after) {
		t.Fatal("failed write changed the live or described client", err)
	}
	if _, err = publisher.store.db.ExecContext(t.Context(), `DROP TRIGGER fixture_refused_federation_write`); err != nil {
		t.Fatal(err)
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, input, 200, "")
}
