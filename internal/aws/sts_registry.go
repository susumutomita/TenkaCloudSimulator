package aws

import (
	"context"
	"errors"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// https://docs.aws.amazon.com/AmazonECR/latest/APIReference/API_GetAuthorizationToken.html
const registryPasswordLife = 12 * time.Hour

// randomCredential hex-encodes its input. Only the public selector indexes the
// grant. The separate 256-bit secret fits bcrypt's 72-byte input limit.
const registrySelectorLen = 32
const registrySecretLen = 64

var errRegistryPassword = errors.New("invalid or expired registry password")

// An instance renews its AWS credentials before a Docker password expires.
// Keep only the role binding, never the session secret or the password.
type registryGrant struct {
	verifier []byte
	region   string
	identity SDKIdentity
	validate func(context.Context) error
	snapshot func(context.Context) (core.Policy, error)
}

// RegistryPassword issues a regional password for a verified local SDK caller.
func RegistryPassword(ctx context.Context, region string) (string, time.Time, error) {
	a, ok := STSAuthorityFromContext(ctx)
	key, signed := ctx.Value(sdkSessionKeyContextKey{}).(string)
	if !ok || !signed {
		return "", time.Time{}, errRegistryPassword
	}
	// Do the expensive work outside the shared STS lock. Recheck expiry and
	// session ownership under the lock before publishing the grant.
	selector := randomCredential(registrySelectorLen / 2)
	secret := randomCredential(registrySecretLen / 2)
	verifier, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return "", time.Time{}, errRegistryPassword
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	identity, ok := SDKIdentityFromContext(ctx)
	if !ok || !identity.Expires.IsZero() && !now.Before(identity.Expires) {
		return "", time.Time{}, errRegistryPassword
	}
	session := a.sessions[key]
	if identity.Principal != core.Administrator && (session.identity != identity || session.snapshot == nil) {
		return "", time.Time{}, errRegistryPassword
	}
	if a.registry == nil {
		a.registry = make(map[[32]byte]registryGrant)
	}
	for id, grant := range a.registry {
		if !now.Before(grant.identity.Expires) {
			delete(a.registry, id)
		}
	}
	if len(a.registry) >= 1000 {
		return "", time.Time{}, errors.New("local registry password limit reached")
	}
	id := [registrySelectorLen]byte([]byte(selector))
	if _, exists := a.registry[id]; exists {
		return "", time.Time{}, errRegistryPassword
	}
	identity.Expires = now.Add(registryPasswordLife).Truncate(time.Second)
	a.registry[id] = registryGrant{
		verifier: verifier, region: region, identity: identity,
		validate: session.validate, snapshot: session.snapshot,
	}
	return selector + secret, identity.Expires, nil
}

// AuthenticateRegistry checks the original role generation and reads its current
// policy together on every request. An operator cannot sign in from a guest.
func (a *STSAuthority) AuthenticateRegistry(r *http.Request, region string) (*http.Request, SDKIdentity, error) {
	user, password, ok := r.BasicAuth()
	if !ok || user != "AWS" || len(password) != registrySelectorLen+registrySecretLen {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	a.mu.Lock()
	grant, found := a.registry[[registrySelectorLen]byte([]byte(password[:registrySelectorLen]))]
	a.mu.Unlock()
	if !found || grant.region != region || grant.identity.Principal == core.Administrator || !a.now().Before(grant.identity.Expires) {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	if bcrypt.CompareHashAndPassword(grant.verifier, []byte(password[registrySelectorLen:])) != nil || grant.validate(r.Context()) != nil {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	policy, err := grant.snapshot(r.Context())
	if err != nil || !a.now().Before(grant.identity.Expires) {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	ctx := context.WithValue(r.Context(), sdkIdentityContextKey{}, grant.identity)
	clone := r.Clone(context.WithValue(ctx, sdkPolicyContextKey{}, policy))
	clone.Header.Del("Authorization")
	return clone, grant.identity, nil
}
