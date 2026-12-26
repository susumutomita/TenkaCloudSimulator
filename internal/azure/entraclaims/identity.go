package entraclaims

import (
	"errors"
	"regexp"
)

var syntheticGUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// SyntheticEmail returns the same directory-bound address for Graph and SAML.
func SyntheticEmail(tenant, object string) (string, error) {
	if !syntheticGUID.MatchString(tenant) || !syntheticGUID.MatchString(object) {
		return "", errors.New("noncanonical synthetic directory identity")
	}
	// Both UUIDs are canonical ASCII. The mailbox is below the standard length
	// bound; .invalid never denotes a delivery destination.
	return "user-" + object + "@" + SyntheticDomain(tenant), nil
}

// SyntheticDomain names the directory by the last group of its canonical UUID.
// Amazon Cognito accepts at most 40 characters as an identifier of an identity
// provider, and applications register the domains of their users there.
func SyntheticDomain(tenant string) string {
	return "tenant-" + tenant[len(tenant)-12:] + ".entra.invalid"
}
