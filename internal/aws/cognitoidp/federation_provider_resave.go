package cognitoidp

import (
	"bytes"
	"context"
	"maps"
	"time"
)

const updateFederationProvider = "cognito-idp:" + nativeUpdateIdentityProvider

// A local native provider resave acknowledges only the original admitted
// profile. In particular, it neither enrolls a new pin nor starts a new
// configuration generation for in-flight hosted operations.
func (p *federationPublisher) acknowledgeProvider(ctx context.Context, id string, input federationProviderInput) (federationProvider, error) {
	if input.SignoutEnabled && !p.allowsSignout() {
		return federationProvider{}, errInvalid
	}
	proposed, err := compileFederationProvider(input, time.Now())
	if err != nil {
		return federationProvider{}, err
	}
	if err := p.admit(ctx, updateFederationProvider, id); err != nil {
		return federationProvider{}, err
	}
	store, err := p.store.openFederationStorage(ctx)
	if err != nil {
		return federationProvider{}, err
	}
	var committed federationProvider
	_, err = store.transition(ctx, p.scope, id, func(snapshot federationSnapshot, _ bool) ([]byte, bool, error) {
		cfg, err := readFederationConfig(snapshot.metadata, federationOwner{p.scope, id})
		if err != nil {
			return nil, false, err
		}
		at := cfg.providerIndex(proposed.Name)
		if at < 0 {
			return nil, false, errFederationNotFound
		}
		current := cfg.Providers[at]
		if !validFederationRegistrationID(current.RegistrationID) || !current.currentPin(time.Now()) ||
			current.EntityID != proposed.EntityID || current.RedirectURL != proposed.RedirectURL ||
			current.SignoutURL != proposed.SignoutURL ||
			!bytes.Equal(current.SigningCertDER, proposed.SigningCertDER) || !current.MetadataExpires.Equal(proposed.MetadataExpires) ||
			!maps.Equal(current.Mapping, proposed.Mapping) {
			return nil, false, errInvalid
		}
		committed = current
		return nil, false, nil
	})
	if err != nil {
		return federationProvider{}, err
	}
	return committed, nil
}
