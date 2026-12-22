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
	// Both UUIDs are canonical ASCII. The mailbox and DNS labels are below
	// standard length bounds; .invalid never denotes a delivery destination.
	return "user-" + object + "@tenant-" + tenant + ".entra.invalid", nil
}
