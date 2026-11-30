package cognitoidp

import (
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

func TestHostedFullLogoutSuccess(t *testing.T) {
	complete := saml.StatusCode{Value: saml.StatusSuccess}
	if !hostedFullLogoutSuccess(complete) {
		t.Fatal("plain Success did not report full logout")
	}
	complete.StatusCode = &saml.StatusCode{Value: "urn:oasis:names:tc:SAML:2.0:status:PartialLogout"}
	if hostedFullLogoutSuccess(complete) {
		t.Fatal("PartialLogout reported full logout")
	}
}

func TestHostedLogoutBindingAdmitsOnlyTheSignedInApplicationOrigin(t *testing.T) {
	now := time.Now().UTC()
	metadata := withFixtureLogoutMetadata(hostedFederationUpdateProvider(t, "Entra").MetadataFile,
		fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO))
	v, err := compileFederationProvider(federationProviderInput{Name: "Entra", MetadataFile: metadata, SignoutEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(hostedFixtureOrigin)
	if err != nil {
		t.Fatal(err)
	}
	b := &hostedBrowser{origin: origin}
	const here = "https://127.0.0.1:18447"
	const there = "https://127.0.0.1:18448"
	client := federationClient{ID: "fixture", federationClientInput: federationClientInput{
		Name: "shared synthetic client", Callbacks: []string{here + "/callback", there + "/callback"},
		Providers: []string{"Entra"}, Scopes: []string{"openid"}, LogoutURLs: []string{here + "/signed-out", there + "/signed-out"},
	}}
	if !client.federationClientInput.valid() {
		t.Fatal("each configured sign-out URL must correspond to an enrolled callback origin")
	}
	cfg := federationConfig{Providers: []federationProvider{v}, Clients: []federationClient{client}}
	scope, pool := Scope{"012345678901", "us-east-1"}, "us-east-1_fixture"
	session := hostedSAMLSession{Client: client.ID, Provider: v.Name, Trust: hostedIdentityNamespace(scope, pool, v), AppOrigin: here, Until: now.Add(time.Minute)}
	registered, endpoint, err := b.logoutBinding(cfg, session, scope, pool, here+"/signed-out", now)
	if err != nil || endpoint == nil || endpoint.String() != fixtureSignedSLO || registered.Name != v.Name {
		t.Fatal("login origin did not retain its signed logout binding", err)
	}
	_, endpoint, err = b.logoutBinding(cfg, session, scope, pool, there+"/signed-out", now)
	if !errors.Is(err, errInvalid) || endpoint != nil {
		t.Fatal("an independently enrolled app's origin is not this browser session's return", err)
	}
}
