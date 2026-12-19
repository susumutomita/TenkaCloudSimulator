package cognitoidp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	fixtureSignedSLO     = "https://127.0.0.1:18081/saml2/logout"
	fixtureLogoutLanding = "https://127.0.0.1:18080/signed-out?app=fixture"
)

func fixtureSAMLLogoutBinding(binding, location string) string {
	return `<md:SingleLogoutService Binding="` + binding + `" Location="` + location + `"/>`
}

func withFixtureLogoutMetadata(metadata string, logoutBindings ...string) string {
	return strings.Replace(metadata, "<md:SingleSignOnService", strings.Join(logoutBindings, "")+"<md:SingleSignOnService", 1)
}

func TestLocalFederationSignoutMetadataSelectsBoundedEntraRedirect(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	metadata := hostedFederationUpdateProvider(t, "Entra").MetadataFile
	redirect := fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO)
	post := fixtureSAMLLogoutBinding(federationSAMLPost, fixtureSignedSLO)
	for _, row := range []struct {
		name, provider, metadata string
		want                     string
		enabled, valid           bool
	}{
		{"legacy without logout role", "Entra", metadata, "", false, true},
		{"disabled does not register advertised logout", "Entra", withFixtureLogoutMetadata(metadata, redirect), "", false, true},
		{"single redirect", "Entra", withFixtureLogoutMetadata(metadata, redirect), fixtureSignedSLO, true, true},
		{"named Entra", "team-entra", withFixtureLogoutMetadata(metadata, redirect), fixtureSignedSLO, true, true},
		{"empty profile prefix", "-entra", withFixtureLogoutMetadata(metadata, redirect), "", true, false},
		{"too long", strings.Repeat("a", 27) + "-entra", withFixtureLogoutMetadata(metadata, redirect), "", true, false},
		{"different label", "team-unknown", withFixtureLogoutMetadata(metadata, redirect), "", true, false},
		{"optional same-origin post is not selected", "Entra", withFixtureLogoutMetadata(metadata, fixtureSAMLLogoutBinding(federationSAMLPost, fixtureSignedSLO+"-post"), redirect), fixtureSignedSLO, true, true},
		{"must contain direct logout binding in selected role", "Entra", metadata, "", true, false},
		{"post-only is not a redirect fallback", "Entra", withFixtureLogoutMetadata(metadata, post), "", true, false},
		{"duplicated redirect declarations", "Entra", withFixtureLogoutMetadata(metadata, redirect, redirect), "", true, false},
		{"redirect is pinned to IdP origin", "Entra", withFixtureLogoutMetadata(metadata, fixtureSAMLLogoutBinding(federationSAMLRedirect, strings.Replace(fixtureSignedSLO, ":18081", ":18082", 1))), "", true, false},
		{"optional post is pinned to IdP origin", "Entra", withFixtureLogoutMetadata(metadata, redirect, fixtureSAMLLogoutBinding(federationSAMLPost, strings.Replace(fixtureSignedSLO, ":18081", ":18082", 1))), "", true, false},
		{"sign-in and sign-out have separate routes", "Entra", withFixtureLogoutMetadata(metadata, fixtureSAMLLogoutBinding(federationSAMLRedirect, strings.Replace(fixtureIdPURL, "http://", "https://", 1))), "", true, false},
		{"https only", "Entra", withFixtureLogoutMetadata(strings.ReplaceAll(metadata, "https://", "http://"), strings.Replace(redirect, "https://", "http://", 1)), "", true, false},
		{"numeric address only", "Entra", withFixtureLogoutMetadata(metadata, strings.Replace(redirect, "127.0.0.1", "localhost", 1)), "", true, false},
		{"response location is outside the local profile", "Entra", withFixtureLogoutMetadata(metadata, strings.Replace(redirect, "/>", ` ResponseLocation="`+fixtureSignedSLO+`"/>`, 1)), "", true, false},
		{"redirect destination contains no query", "Entra", withFixtureLogoutMetadata(metadata, fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO+"?app=fixture")), "", true, false},
		{"other providers retain login-only profile", "Keycloak", withFixtureLogoutMetadata(metadata, redirect), "", true, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			p, err := compileFederationProvider(federationProviderInput{Name: row.provider, MetadataFile: row.metadata, SignoutEnabled: row.enabled}, now)
			if !row.valid {
				if !errors.Is(err, errInvalid) {
					t.Fatalf("unsupported profile had unexpected result: %v", err)
				}
				return
			}
			if err != nil || p.SignoutURL != row.want {
				t.Fatalf("approved profile has wrong selected logout binding, err=%v", err)
			}
		})
	}
}

// These tests exercise native JSON1 bodies through the Cognito handler with
// a trusted scoped actor. The real gateway verifies request signatures
// before constructing this handler; the composed launcher covers that seam.
func newFederationSignoutNativeFixture(t *testing.T) (*Store, *Store, Scope, string) {
	t.Helper()
	_, db := poolFixture(t)
	defaultStore, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	managedStore, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	managedStore.nativeFederationSignout.Store(true) // Test the management leaf on a trusted opt-in Store.
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := defaultStore.create(t.Context(), scope, "Native signout fixture")
	if err != nil {
		t.Fatal(err)
	}
	return defaultStore, managedStore, scope, pool.ID
}

func signoutNativeProviderProfile(pool, metadata string, flag any) map[string]any {
	details := map[string]any{"MetadataFile": metadata, "IDPInit": "false"}
	if flag != nil {
		details["IDPSignout"] = flag
	}
	return map[string]any{
		"UserPoolId": pool, "ProviderName": "Entra", "ProviderType": "SAML",
		"ProviderDetails": details, "AttributeMapping": map[string]string{},
	}
}

func TestLocalFederationSignoutNativeProviderSaveAndExactResave(t *testing.T) {
	ctx := t.Context()
	ordinary, enabled, scope, id := newFederationSignoutNativeFixture(t)
	metadata := withFixtureLogoutMetadata(hostedFederationUpdateProvider(t, "Entra").MetadataFile,
		fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO))
	actor := Actor{"test-fixture", "signout-local"}
	authorize := func(_ context.Context, action, arn string) bool {
		return arn == scope.arn(id) && slices.Contains([]string{createFederationProvider, updateFederationProvider, describeFederationProvider}, action)
	}
	plainHandler := NewHTTPHandler(ordinary, scope, actor, authorize)
	managedHandler := NewHTTPHandler(enabled, scope, actor, authorize)
	call := func(h http.Handler, op string, input map[string]any, want int, code string) []byte {
		t.Helper()
		return updateFederationClientFixture(t, h, op, input, want, code)
	}
	profile := signoutNativeProviderProfile(id, metadata, "true")
	call(plainHandler, nativeCreateIdentityProvider, profile, 400, "InvalidParameterException")
	lookup := map[string]any{"UserPoolId": id, "ProviderName": "Entra"}
	call(plainHandler, nativeDescribeIdentityProvider, lookup, 400, "ResourceNotFoundException")
	withoutSave := NewHTTPHandler(enabled, scope, actor, func(_ context.Context, action, arn string) bool {
		return arn == scope.arn(id) && action == describeFederationProvider
	})
	call(withoutSave, nativeCreateIdentityProvider, profile, 403, "AccessDeniedException")

	for _, v := range []any{true, 1, "True", " false", ""} {
		call(managedHandler, nativeCreateIdentityProvider, signoutNativeProviderProfile(id, metadata, v), 400, "InvalidParameterException")
	}
	nullFlag := signoutNativeProviderProfile(id, metadata, nil)
	nullFlag["ProviderDetails"].(map[string]any)["IDPSignout"] = nil
	call(managedHandler, nativeCreateIdentityProvider, nullFlag, 400, "InvalidParameterException")
	outputOnly := signoutNativeProviderProfile(id, metadata, nil)
	outputOnly["ProviderDetails"].(map[string]any)["SLORedirectBindingURI"] = fixtureSignedSLO
	call(managedHandler, nativeCreateIdentityProvider, outputOnly, 400, "InvalidParameterException")

	provider := call(managedHandler, nativeCreateIdentityProvider, profile, 200, "")
	var got struct {
		IdentityProvider struct {
			Details map[string]string `json:"ProviderDetails"`
		}
	}
	if err := json.Unmarshal(provider, &got); err != nil ||
		!maps.Equal(got.IdentityProvider.Details, map[string]string{
			"IDPInit": "false", "IDPSignout": "true", "SSORedirectBindingURI": strings.Replace(fixtureIdPURL, "http://", "https://", 1),
			"SLORedirectBindingURI": fixtureSignedSLO,
		}) || bytes.Contains(provider, []byte("MetadataFile")) || bytes.Contains(provider, []byte("RegistrationID")) {
		t.Fatal("native response does not project only the exact configured signout details", err)
	}
	// A plain store may describe persisted data but cannot acknowledge a
	// setting that its own managed launcher did not mount.
	if described := call(plainHandler, nativeDescribeIdentityProvider, lookup, 200, ""); !bytes.Equal(provider, described) {
		t.Fatal("native Describe did not reflect the stored settings")
	}
	configStore := optIn(t, enabled)
	before, err := configStore.transition(ctx, scope, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	delete(profile, "ProviderType")
	call(plainHandler, nativeUpdateIdentityProvider, profile, 400, "InvalidParameterException")
	call(withoutSave, nativeUpdateIdentityProvider, profile, 403, "AccessDeniedException")
	if saved := call(managedHandler, nativeUpdateIdentityProvider, profile, 200, ""); !bytes.Equal(provider, saved) {
		t.Fatal("same-profile update must report the same stored result")
	}

	for _, altered := range []map[string]any{
		signoutNativeProviderProfile(id, metadata, nil), signoutNativeProviderProfile(id, metadata, "false"),
		signoutNativeProviderProfile(id, strings.Replace(metadata, fixtureSignedSLO, fixtureSignedSLO+"-changed", 1), "true"),
	} {
		delete(altered, "ProviderType")
		call(managedHandler, nativeUpdateIdentityProvider, altered, 400, "InvalidParameterException")
	}
	after, err := configStore.transition(ctx, scope, id, nil)
	if err != nil || before.revision != after.revision || !bytes.Equal(before.metadata, after.metadata) {
		t.Fatal("no-op or refused provider resave changed canonical state or revision", err)
	}
}

func TestLocalFederationSignoutFalseAndOmissionKeepLegacyState(t *testing.T) {
	ordinary, _, scope, id := newFederationSignoutNativeFixture(t)
	handler := NewHTTPHandler(ordinary, scope, Actor{"test-fixture", "signout-local"}, federationAllow)
	metadata := withFixtureLogoutMetadata(hostedFederationUpdateProvider(t, "Entra").MetadataFile,
		fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO))
	created := updateFederationClientFixture(t, handler, nativeCreateIdentityProvider, signoutNativeProviderProfile(id, metadata, "false"), 200, "")
	if !bytes.Contains(created, []byte(`"IDPSignout":"false"`)) || bytes.Contains(created, []byte("SLORedirectBindingURI")) {
		t.Fatal("disabled provider promised a logout endpoint")
	}
	configStore := optIn(t, ordinary)
	before, err := configStore.transition(t.Context(), scope, id, nil)
	if err != nil || bytes.Contains(before.metadata, []byte("SignoutURL")) {
		t.Fatal("disabled provider unexpectedly changed the legacy stored shape", err)
	}
	unset := signoutNativeProviderProfile(id, metadata, nil)
	delete(unset, "ProviderType")
	if again := updateFederationClientFixture(t, handler, nativeUpdateIdentityProvider, unset, 200, ""); !bytes.Equal(created, again) {
		t.Fatal("omission and an explicit false should be the same admitted view")
	}
	after, err := configStore.transition(t.Context(), scope, id, nil)
	if err != nil || before.revision != after.revision || !bytes.Equal(before.metadata, after.metadata) {
		t.Fatal("explicit false to omitted resave changed canonical state", err)
	}
}

func TestLocalFederationLogoutURLsCompleteNativeClientProfile(t *testing.T) {
	ctx := t.Context()
	ordinary, enabled, scope, id := newFederationSignoutNativeFixture(t)
	actor := Actor{"test-fixture", "signout-local"}
	authorize := func(_ context.Context, action, arn string) bool {
		return arn == scope.arn(id) && slices.Contains([]string{createFederationClient, updateFederationClient, describeFederationClient, createFederationProvider}, action)
	}
	plainHandler := NewHTTPHandler(ordinary, scope, actor, authorize)
	handler := NewHTTPHandler(enabled, scope, actor, authorize)
	cfg := optIn(t, enabled)
	paths := []string{fixtureLogoutLanding, "https://127.0.0.1:18080/signed-out-alt", "https://127.0.0.1:18080/"}
	profile := map[string]any{
		"UserPoolId": id, "ClientName": "Logout client", "GenerateSecret": false, "AllowedOAuthFlowsUserPoolClient": true,
		"AllowedOAuthFlows": []string{"code"}, "AllowedOAuthScopes": []string{"openid"},
		"SupportedIdentityProviders": []string{}, "CallbackURLs": []string{"https://127.0.0.1:18080/callback"}, "LogoutURLs": paths,
	}
	updateFederationClientFixture(t, plainHandler, nativeCreateUserPoolClient, profile, 400, "InvalidParameterException")
	for _, disallowed := range []any{
		nil, []string{}, fixtureLogoutLanding, []string{fixtureLogoutLanding, fixtureLogoutLanding},
		[]string{"https://127.0.0.1:18082/signed-out"}, []string{"http://127.0.0.1:18080/signed-out"}, []string{"https://localhost:18080/signed-out"},
		[]string{"https://127.0.0.1:18080/signed-out#fragment"}, []string{"https://127.0.0.1:18080/signed-out?code=fixture"},
		[]string{"https://127.0.0.1:18080/1", "https://127.0.0.1:18080/2", "https://127.0.0.1:18080/3",
			"https://127.0.0.1:18080/4", "https://127.0.0.1:18080/5", "https://127.0.0.1:18080/6"},
	} {
		bad := maps.Clone(profile)
		bad["LogoutURLs"] = disallowed
		updateFederationClientFixture(t, handler, nativeCreateUserPoolClient, bad, 400, "InvalidParameterException")
	}

	created := updateFederationClientFixture(t, handler, nativeCreateUserPoolClient, profile, 200, "")
	var view struct {
		UserPoolClient struct {
			ID         string `json:"ClientId"`
			LogoutURLs []string
		}
	}
	if err := json.Unmarshal(created, &view); err != nil || !validFederationClientID(view.UserPoolClient.ID) ||
		!slices.Equal(view.UserPoolClient.LogoutURLs, paths) || !bytes.Contains(created, []byte(`"SupportedIdentityProviders":[]`)) {
		t.Fatal("dormant creation lost its exact logout destinations", err)
	}
	client := view.UserPoolClient.ID
	metadata := hostedFederationUpdateProvider(t, "Entra").MetadataFile
	updateFederationClientFixture(t, handler, nativeCreateIdentityProvider, signoutNativeProviderProfile(id, metadata, "false"), 200, "")
	before, err := cfg.transition(ctx, scope, id, nil)
	if err != nil {
		t.Fatal(err)
	}

	delete(profile, "GenerateSecret")
	profile["ClientId"] = client
	profile["SupportedIdentityProviders"] = []string{"Entra"}
	updateFederationClientFixture(t, plainHandler, nativeUpdateUserPoolClient, profile, 400, "InvalidParameterException")
	omitted := maps.Clone(profile)
	delete(omitted, "LogoutURLs")
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, omitted, 400, "InvalidParameterException")
	modified := maps.Clone(profile)
	modified["LogoutURLs"] = []string{paths[1], paths[0]}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, modified, 400, "InvalidParameterException")
	noChange, err := cfg.transition(ctx, scope, id, nil)
	if err != nil || before.revision != noChange.revision || !bytes.Equal(before.metadata, noChange.metadata) {
		t.Fatal("refused native attachment changed canonical state", err)
	}
	attached := updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, profile, 200, "")
	want := bytes.Replace(created, []byte(`"SupportedIdentityProviders":[]`), []byte(`"SupportedIdentityProviders":["Entra"]`), 1)
	if !bytes.Equal(attached, want) {
		t.Fatal("first attachment changed more than the provider association")
	}
	lookup := map[string]any{"UserPoolId": id, "ClientId": client}
	if described := updateFederationClientFixture(t, plainHandler, nativeDescribeUserPoolClient, lookup, 200, ""); !bytes.Equal(described, attached) {
		t.Fatal("readback does not agree with the stored client")
	}

	// Neither omission nor a new list changes the enrolled return profile.
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, omitted, 400, "InvalidParameterException")
	replacement := maps.Clone(profile)
	replacement["LogoutURLs"] = []string{"https://127.0.0.1:18080/another-signed-out"}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, replacement, 400, "InvalidParameterException")
	updated := updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, profile, 200, "")
	if err := json.Unmarshal(updated, &view); err != nil || view.UserPoolClient.ID != client ||
		!slices.Equal(view.UserPoolClient.LogoutURLs, paths) {
		t.Fatal("complete update failed to preserve the enrolled logout destinations", err)
	}
	if described := updateFederationClientFixture(t, handler, nativeDescribeUserPoolClient, lookup, 200, ""); !bytes.Equal(described, updated) {
		t.Fatal("native Update and Describe diverged")
	}
}
