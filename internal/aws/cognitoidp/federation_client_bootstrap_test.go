package cognitoidp

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalFederationBootstrapCreateAttachHostedAndReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bootstrap.sqlite")
	_, db := federationTestPool(t, path)
	store, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := store.create(ctx, scope, "native bootstrap fixture")
	if err != nil {
		t.Fatal(err)
	}
	publisher := federationPublisherFor(t, store, scope, federationAllow)
	mount := func(s *Store) (*hostedBrowser, http.Handler) {
		t.Helper()
		hosted, err := NewHostedBrowser(s, scope.Account, hostedFixtureOrigin)
		if err != nil {
			t.Fatal(err)
		}
		return hosted.(*hostedBrowser), NewHTTPHandler(s, scope, Actor{"native-test", "fixture"}, func(_ context.Context, action, arn string) bool {
			return arn == scope.arn(pool.ID) && (action == createFederationClient || action == describeFederationClient ||
				action == createFederationProvider || action == updateFederationClient)
		})
	}
	browser, handler := mount(store)
	create := federationUpdateProfile(pool.ID, "", "", hostedFixtureCallback)
	delete(create, "ClientId")
	create["SupportedIdentityProviders"] = []string{}
	created := updateFederationClientFixture(t, handler, nativeCreateUserPoolClient, create, 200, "")
	var view struct {
		UserPoolClient struct {
			ClientId                   string
			SupportedIdentityProviders json.RawMessage
		}
	}
	if err := json.Unmarshal(created, &view); err != nil || !validFederationClientID(view.UserPoolClient.ClientId) ||
		string(view.UserPoolClient.SupportedIdentityProviders) != "[]" {
		t.Fatal("bootstrap did not return a real client ID and explicit empty provider list", err)
	}
	clientID := view.UserPoolClient.ClientId
	selector := map[string]any{"UserPoolId": pool.ID, "ClientId": clientID}
	requireProjection := func(want []byte) {
		t.Helper()
		if got := updateFederationClientFixture(t, handler, nativeDescribeUserPoolClient, selector, 200, ""); !bytes.Equal(got, want) {
			t.Fatal("Describe does not match the expected supported projection")
		}
	}
	requireProjection(created)
	requireDormant := func() {
		t.Helper()
		verifier := strings.Repeat("v", 43)
		q := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {hostedFixtureCallback},
			"scope": {"openid"}, "state": {fixtureHostedState}, "code_challenge": {hostedDigest(verifier)},
			"code_challenge_method": {"S256"}, "identity_provider": {"Entra"}}
		requireNoHostedResult(t, hostedServe(browser, hostedFixtureRequest(http.MethodGet, hostedPrefix+pool.ID+"/"+hostedAuthorize+"?"+q.Encode(), nil)))
		// With no permitted redirect there is no ACS callback or code to redeem.
		requireNoHostedResult(t, hostedServe(browser, hostedFixtureRequest(http.MethodPost, hostedPrefix+pool.ID+"/"+hostedACS, nil)))
		l := hostedLogin{id: pool.ID, client: clientID, callback: hostedFixtureCallback, verifier: verifier}
		requireNoHostedResult(t, hostedServe(browser, hostedExchangeRequest(l, hostedRandom(), "")))
		if err := browser.transition(ctx, scope, pool.ID, nil, func(_ federationConfig, _ federationRevision, s *hostedState) (bool, error) {
			if len(s.Pending)+len(s.Codes)+len(s.Replay) != 0 {
				t.Fatal("a providerless client acquired hosted transaction state")
			}
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
		// The separately supported password profile cannot admit this client ID.
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4566/", strings.NewReader(
			`{"AuthFlow":"USER_PASSWORD_AUTH","ClientId":"`+clientID+`","AuthParameters":{"USERNAME":"fixture","PASSWORD":"synthetic-only"}}`))
		r.RemoteAddr = "127.0.0.1:40552"
		r.Header.Set("Content-Type", JSONMediaType)
		r.Header.Set("X-Amz-Target", TargetPrefix+"InitiateAuth")
		w := httptest.NewRecorder()
		store.ServePasswordPublic(w, r.WithContext(context.WithValue(ctx, http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4566})), scope.Account)
		if w.Code != 400 || w.Header().Get("X-Amzn-Errortype") != "ResourceNotFoundException" {
			t.Fatal("the password provider accepted a dormant federation client")
		}
	}
	requireDormant()
	attach := federationUpdateProfile(pool.ID, clientID, "Entra", hostedFixtureCallback)
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, attach, 400, "ResourceNotFoundException")
	providerInput := newHostedSignedIDP(t).provider("Entra")
	// Exercise a previously supported metadata-only row without promoting it to
	// trusted hosted registration on the first client attachment.
	legacy, err := compileFederationProvider(providerInput, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := publisher.change(ctx, createFederationProvider, pool.ID, func(c *federationConfig) error {
		c.Providers = append(c.Providers, legacy)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, attach, 400, "ResourceNotFoundException")
	if err := publisher.removeProvider(ctx, pool.ID, "Entra"); err != nil {
		t.Fatal(err)
	}
	updateFederationClientFixture(t, handler, nativeCreateIdentityProvider, map[string]any{
		"UserPoolId": pool.ID, "ProviderName": "Entra", "ProviderType": "SAML",
		"ProviderDetails": map[string]string{"MetadataFile": providerInput.MetadataFile},
	}, 200, "")
	requireProjection(created)
	requireDormant()
	_, before, err := publisher.configuration(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	for field, change := range map[string]any{
		"ClientName": "not the saved name", "CallbackURLs": []string{"https://127.0.0.1:18447/other"},
		"AllowedOAuthScopes": []string{"openid", "email"},
	} {
		t.Run(field, func(t *testing.T) {
			wrong := federationUpdateProfile(pool.ID, clientID, "Entra", hostedFixtureCallback)
			wrong[field] = change
			updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, wrong, 400, "InvalidParameterException")
		})
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fixture_refuse_bootstrap_attachment
		BEFORE UPDATE OF federation_state ON aws_cognito_user_pools BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, attach, 500, "InternalErrorException")
	requireProjection(created)
	requireDormant()
	if _, revision, err := publisher.configuration(ctx, pool.ID); err != nil || revision != before {
		t.Fatal("a refused write changed the canonical revision", err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fixture_refuse_bootstrap_attachment`); err != nil {
		t.Fatal(err)
	}
	attached := updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient, attach, 200, "")
	want := bytes.Replace(created, []byte(`"SupportedIdentityProviders":[]`), []byte(`"SupportedIdentityProviders":["Entra"]`), 1)
	if !bytes.Equal(attached, want) {
		t.Fatal("first attachment changed settings other than the provider list")
	}
	requireProjection(attached)
	cfg, after, err := publisher.configuration(ctx, pool.ID)
	if err != nil || after == before || len(cfg.Providers) != 1 || !validFederationRegistrationID(cfg.Providers[0].RegistrationID) {
		t.Fatal("successful attachment did not commit against the real configured registration", err)
	}
	initialSP, err := browser.ServiceProvider(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	beginHostedSignedLogin(t, browser, pool.ID, clientID, "Entra")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := federationTestPool(t, path)
	store, err = NewStoreWithLocalFederationConfig(reopened.Database())
	if err != nil {
		t.Fatal(err)
	}
	browser, handler = mount(store)
	requireProjection(attached)
	restartedSP, err := browser.ServiceProvider(ctx, pool.ID)
	if err != nil || initialSP.EntityID != restartedSP.EntityID || initialSP.ACS != restartedSP.ACS ||
		bytes.Equal(initialSP.SigningCertificateDER, restartedSP.SigningCertificateDER) {
		t.Fatal("saved metadata must not imply reuse of a previous process's SP certificate", err)
	}
	if err := browser.transition(ctx, scope, pool.ID, &after, func(_ federationConfig, _ federationRevision, s *hostedState) (bool, error) {
		if len(s.Pending)+len(s.Codes)+len(s.Replay) != 0 {
			t.Fatal("reopened client inherited previous process's browser transactions")
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	beginHostedSignedLogin(t, browser, pool.ID, clientID, "Entra")
}
