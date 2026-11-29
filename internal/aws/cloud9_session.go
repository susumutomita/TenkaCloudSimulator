package aws

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

type cloud9SessionLookupKey struct{}
type cloud9SessionLookup func(context.Context, *sql.Tx, string) (string, error)

// WithCloud9SessionLookup exposes only the public identity lookup for Cloud9
// creation. Browser and exercise identities receive no STS issuance authority.
func (a *STSAuthority) WithCloud9SessionLookup(r *http.Request) *http.Request {
	const target = "AWSCloud9WorkspaceManagementService."
	switch r.Header.Get("X-Amz-Target") {
	case target + "CreateEnvironmentEC2", target + "CreateEnvironmentMembership":
		lookup := cloud9SessionLookup(a.cloud9SessionUserID)
		return r.WithContext(context.WithValue(r.Context(), cloud9SessionLookupKey{}, lookup))
	}
	return r
}

func Cloud9SessionUserID(ctx context.Context, tx *sql.Tx, arn string) (string, error) {
	lookup, _ := ctx.Value(cloud9SessionLookupKey{}).(cloud9SessionLookup)
	if lookup == nil {
		return "", nil
	}
	return lookup(ctx, tx, arn)
}

func (a *STSAuthority) cloud9SessionUserID(ctx context.Context, tx *sql.Tx, arn string) (string, error) {
	a.mu.Lock()
	var candidates []SDKIdentity
	for _, session := range a.sessions {
		id := session.identity
		if id.ARN == arn && id.Account == "000000000000" && a.now().Before(id.Expires) {
			candidates = append(candidates, id)
		}
	}
	a.mu.Unlock()
	if len(candidates) == 0 {
		return "", nil
	}
	// Reissued credentials can have the same public ARN across role
	// generations. Only an issued identity of the current generation matches.
	role, err := iamReadRole(ctx, tx, candidates[0].Principal, false)
	var missing ssmFailure
	if errors.As(err, &missing) && missing.code == "NoSuchEntity" {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		roleID, _, ok := strings.Cut(candidate.UserID, ":")
		if ok && candidate.Principal == role.RoleName && roleID == role.RoleID && a.now().Before(candidate.Expires) {
			return candidate.UserID, nil
		}
	}
	return "", nil
}
