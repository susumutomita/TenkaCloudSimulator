package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// registryPasswordLife is how long the password of a registry is valid in AWS.
// https://docs.aws.amazon.com/AmazonECR/latest/APIReference/API_GetAuthorizationToken.html
const registryPasswordLife = 12 * time.Hour

var errRegistryPassword = errors.New("invalid or expired registry password")

// RegistryPassword makes the password of the image registry of one Region for the
// session that signed the request. It ends with that session, or after 12 hours.
func RegistryPassword(ctx context.Context, region string) (string, time.Time, error) {
	a, ok := STSAuthorityFromContext(ctx)
	key, signed := ctx.Value(sdkSessionKeyContextKey{}).(string)
	if !ok || !signed {
		return "", time.Time{}, errors.New("the request is not signed with local credentials")
	}
	secret, _, identity, err := a.PortKey(ctx, key)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := a.now().Add(registryPasswordLife).Truncate(time.Second)
	if !identity.Expires.IsZero() && identity.Expires.Before(expires) {
		expires = identity.Expires.Truncate(time.Second)
	}
	until := strconv.FormatInt(expires.Unix(), 10)
	text := strings.Join([]string{key, until, registryProof(secret, key, until, region)}, "|")
	return base64.RawURLEncoding.EncodeToString([]byte(text)), expires, nil
}

func registryProof(secret, key, until, region string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("ecr-registry\n" + key + "\n" + until + "\n" + region))
	return hex.EncodeToString(mac.Sum(nil))
}

// AuthenticateRegistry verifies the password of a docker client. The request then
// has the permissions that the role of the session has now.
func (a *STSAuthority) AuthenticateRegistry(r *http.Request, region string) (*http.Request, SDKIdentity, error) {
	user, password, ok := r.BasicAuth()
	text, err := base64.RawURLEncoding.DecodeString(password)
	parts := strings.Split(string(text), "|")
	if !ok || user != "AWS" || err != nil || len(parts) != 3 {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	until, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || !a.now().Before(time.Unix(until, 0)) {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	secret, live, identity, err := a.PortKey(r.Context(), parts[0])
	if err != nil {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	if !hmac.Equal([]byte(parts[2]), []byte(registryProof(secret, parts[0], parts[1], region))) {
		return nil, SDKIdentity{}, errRegistryPassword
	}
	clone := r.Clone(live)
	clone.Header.Del("Authorization")
	return clone, identity, nil
}
