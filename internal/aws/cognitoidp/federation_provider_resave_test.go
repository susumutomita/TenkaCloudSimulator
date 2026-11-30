package cognitoidp

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

func providerResaveWireProfile(poolID string, p federationProviderInput) map[string]any {
	mapping := maps.Clone(p.Mapping)
	if mapping == nil {
		mapping = map[string]string{}
	}
	return map[string]any{"UserPoolId": poolID, "ProviderName": p.Name, "AttributeMapping": mapping,
		"ProviderDetails": map[string]string{"MetadataFile": p.MetadataFile, "IDPInit": "false"}}
}

func TestLocalFederationProviderResavePreservesPendingSignedLogin(t *testing.T) {
	ctx := t.Context()
	signer := newHostedSignedIDP(t)
	input := signer.provider("Keycloak")
	browser, publisher, scope, pool, client := newHostedFixture(t, input)
	login := beginHostedSignedLogin(t, browser, pool, client, "Keycloak")
	store := optIn(t, publisher.store)
	initial, err := store.transition(ctx, scope, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	handler := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, func(_ context.Context, action, arn string) bool {
		actions = append(actions, action)
		return arn == scope.arn(pool) && (action == "cognito-idp:UpdateIdentityProvider" || action == updateFederationClient)
	})

	// Re-saving the exact admitted profile must be a read-only operation,
	// even if a subsequent write fails and the caller retries the whole save.
	if _, err := publisher.store.db.ExecContext(ctx, `CREATE TRIGGER fixture_resave_must_not_write
		BEFORE UPDATE OF federation_state ON aws_cognito_user_pools
		BEGIN SELECT RAISE(FAIL, 'federation writes temporarily unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	profile := providerResaveWireProfile(pool, input)
	saved := updateFederationClientFixture(t, handler, "UpdateIdentityProvider", profile, 200, "")
	if !bytes.Contains(saved, []byte(`"IDPInit":"false"`)) || bytes.Contains(saved, []byte("MetadataFile")) ||
		bytes.Contains(saved, []byte("SigningCertDER")) || bytes.Contains(saved, []byte("RegistrationID")) {
		t.Fatal("the native response must project the stored SP-only settings without trust internals")
	}
	updateFederationClientFixture(t, handler, nativeUpdateUserPoolClient,
		federationUpdateProfile(pool, client, "Keycloak", hostedFixtureCallback), 500, "InternalErrorException")

	// Both accepted request representations compile to the same typed profile.
	profile["ProviderDetails"] = map[string]string{"MetadataFile": input.MetadataFile + "\n"}
	retried := updateFederationClientFixture(t, handler, "UpdateIdentityProvider", profile, 200, "")
	after, err := store.transition(ctx, scope, pool, nil)
	if err != nil || after.revision != initial.revision || !bytes.Equal(after.metadata, initial.metadata) || !bytes.Equal(saved, retried) {
		t.Fatal("exact resave or failed client write changed the committed registration, revision or view", err)
	}
	if !slices.Equal(actions, []string{"cognito-idp:UpdateIdentityProvider", updateFederationClient, "cognito-idp:UpdateIdentityProvider"}) {
		t.Fatalf("incorrect IAM decisions during save/retry: %v", actions)
	}
	describe := NewHTTPHandler(publisher.store, scope, Actor{"native-test", "fixture"}, func(_ context.Context, action, arn string) bool {
		return arn == scope.arn(pool) && action == describeFederationProvider
	})
	lookup := map[string]any{"UserPoolId": pool, "ProviderName": input.Name}
	if got := updateFederationClientFixture(t, describe, nativeDescribeIdentityProvider, lookup, 200, ""); !bytes.Equal(saved, got) {
		t.Fatal("exact Update and Describe did not project the same committed provider")
	}

	// The original solicited, signed fixture login can still complete against
	// its original IdP pin and PKCE binding. The resave neither renews its
	// lifetime nor invalidates it by publishing a new trust generation.
	subject := saml.NameID{Format: string(saml.PersistentNameIDFormat), Value: "fixture-pairwise-subject"}
	redeemHostedSignedLogin(t, browser, login, signer.post(t, browser, login, "Keycloak", subject))
}

func TestLocalFederationProviderResaveRejectsChangedOrUnavailableTrust(t *testing.T) {
	ctx := t.Context()
	_, db := poolFixture(t)
	s, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{"012345678901", "us-east-1"}
	pool, err := s.create(ctx, scope, "native resave fixture")
	if err != nil {
		t.Fatal(err)
	}
	publisher := federationPublisherFor(t, s, scope, federationAllow)
	handler := NewHTTPHandler(s, scope, Actor{"native-test", "fixture"}, federationAllow)
	now := time.Now().UTC().Truncate(time.Second)
	cert := federationCertFixture(t, now, 701)
	input := federationProviderInput{Name: "Entra", MetadataFile: federationXMLFixture(now, cert), Mapping: map[string]string{"email": "mail"}}
	profile := providerResaveWireProfile(pool.ID, input)
	profile["ProviderType"] = "SAML"
	created := updateFederationClientFixture(t, handler, nativeCreateIdentityProvider, profile, 200, "")
	delete(profile, "ProviderType")
	configured, revision, err := publisher.configuration(ctx, pool.ID)
	if err != nil || len(configured.Providers) != 1 || !validFederationRegistrationID(configured.Providers[0].RegistrationID) {
		t.Fatal("fixture provider must have its own committed registration", err)
	}
	registration := configured.Providers[0].RegistrationID
	for name, alternate := range map[string]federationProviderInput{
		"provider": {Name: "Keycloak", MetadataFile: input.MetadataFile, Mapping: input.Mapping},
		"issuer":   {Name: "Entra", MetadataFile: strings.Replace(input.MetadataFile, fixtureEntity, "urn:test:other-fixture-idp", 1), Mapping: input.Mapping},
		"redirect": {Name: "Entra", MetadataFile: strings.Replace(input.MetadataFile, fixtureIdPURL, "http://127.0.0.1:18081/other", 1), Mapping: input.Mapping},
		"pin":      {Name: "Entra", MetadataFile: federationXMLFixture(now, federationCertFixture(t, now, 702)), Mapping: input.Mapping},
		"expiry":   {Name: "Entra", MetadataFile: strings.Replace(input.MetadataFile, now.Add(40*time.Minute).Format(time.RFC3339), now.Add(39*time.Minute).Format(time.RFC3339), 1), Mapping: input.Mapping},
		"mapping":  {Name: "Entra", MetadataFile: input.MetadataFile, Mapping: map[string]string{"email": "alternateMail"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := compileFederationProvider(alternate, now); err != nil {
				t.Fatalf("changed fixture must still be a normally admissible Create profile: %v", err)
			}
			code := "InvalidParameterException"
			if name == "provider" {
				code = "ResourceNotFoundException"
			}
			updateFederationClientFixture(t, handler, "UpdateIdentityProvider", providerResaveWireProfile(pool.ID, alternate), 400, code)
		})
	}
	if _, current, err := publisher.configuration(ctx, pool.ID); err != nil || current != revision {
		t.Fatal("refused requests created a new configuration generation", err)
	}
	if got := updateFederationClientFixture(t, handler, "UpdateIdentityProvider", profile, 200, ""); !bytes.Equal(got, created) {
		t.Fatal("resave of a nonempty exact mapping did not round trip")
	}

	for _, unavailable := range []string{"legacy", "expired"} {
		t.Run(unavailable, func(t *testing.T) {
			// Represent an old slot after a prior deployment, with a valid
			// stored shape but without a current signed registration.
			if err := publisher.change(ctx, createFederationProvider, pool.ID, func(c *federationConfig) error {
				if unavailable == "legacy" {
					c.Providers[0].RegistrationID = ""
				} else {
					c.Providers[0].RegistrationID = registration
					c.Providers[0].MetadataExpires = now.Add(-time.Minute)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, before, err := publisher.configuration(ctx, pool.ID)
			if err != nil {
				t.Fatal(err)
			}
			updateFederationClientFixture(t, handler, "UpdateIdentityProvider", profile, 400, "InvalidParameterException")
			if _, current, err := publisher.configuration(ctx, pool.ID); err != nil || current != before {
				t.Fatal("a resave changed unavailable trust", err)
			}
		})
	}
}
