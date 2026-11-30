package cognitoidp

import (
	"testing"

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
