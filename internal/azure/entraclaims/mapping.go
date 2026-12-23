// Package entraclaims describes the allowed mappings between synthetic user
// properties and SAML fields. No caller-provided claim names or values.
package entraclaims

type Mapping struct {
	ObjectIDAsSubject bool
	UPNAsEmail        bool
	UPNAsName         bool
}
