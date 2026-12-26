package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/vmwarecloud"
)

// vmwareCloudPath is the URL that a client of VMware Cloud on AWS uses for both
// the service and its token service.
const vmwareCloudPath = provider.Prefix + vmwarecloud.ProviderName

// registerVMwareCloud adds the provider when the host named its owner.
func registerVMwareCloud(db *sql.DB, registry *provider.Registry, owner string) (*vmwarecloud.Provider, error) {
	if owner == "" {
		return nil, nil
	}
	cloud, err := vmwarecloud.New(db, vmwarecloud.Config{Owner: owner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		},
		Subnets: func(ctx context.Context, tx *sql.Tx, region string) ([]vmwarecloud.Subnet, error) {
			found, err := aws.LocalSubnets(ctx, tx, region)
			subnets := make([]vmwarecloud.Subnet, len(found))
			for i, subnet := range found {
				subnets[i] = vmwarecloud.Subnet(subnet)
			}
			return subnets, err
		}})
	if err == nil {
		err = registry.Register(vmwarecloud.ProviderName, cloud)
	}
	return cloud, err
}

// addVMwareCloudCapability shows the organization to its owner. It grants no
// authority.
func addVMwareCloudCapability(r *http.Request, capabilities map[string]any, owner string, cloud *vmwarecloud.Provider) {
	actor, ok := provider.ActorFromContext(r.Context())
	if cloud == nil || !ok || actor.ExerciseIdentity != owner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["vmwareCloud"] = map[string]any{"endpoint": vmwareCloudPath, "organization": cloud.Organization(), "resources": vmwarecloud.Resources(),
		"operations": vmwarecloud.Operations(), "bounds": vmwarecloud.Bounds, "console": true, "reference": "/_simulator/docs/vmware-cloud.html",
		"authorization": "Local configured owner only (--vmware-cloud-owner); the roles of the VMware Cloud services are not modeled"}
}

// vmwareCloudReference is the API reference, made from the operations.
func vmwareCloudReference() map[string]func() any {
	return map[string]func() any{
		"index.json": func() any {
			return []map[string]any{{"title": "VMware Cloud on AWS", "model": vmwarecloud.ProviderName}}
		},
		vmwarecloud.ProviderName + ".json": func() any { return vmwarecloud.Reference(vmwareCloudPath) },
	}
}

const (
	vmwareTokenLifetime = 30 * time.Minute
	vmwareTokenLimit    = 1000
	vmwareTokensOfOne   = 20 // for each token that they come from, so that one identity cannot use them up
)

// vmwareSession is a token of the service below. The number tells which token is
// older: those of one participant end at the same time.
type vmwareSession struct {
	browserSession
	number int
}

// exchangeVMwareToken is the token service that the official client asks first.
// It takes an access token of this simulator as the API token, never one of
// VMware, and answers a token that opens only the paths of this provider. That
// token ends with the one it came from.
func (a *Access) exchangeVMwareToken(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code, message string) {
		vmwarecloud.RefuseToken(w, status, code, message)
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		refuse(http.StatusMethodNotAllowed, "invalid_request", "The token service takes POST.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		refuse(http.StatusBadRequest, "invalid_request", "The request must be a form with the field refresh_token.")
		return
	}
	token := r.PostForm.Get("refresh_token")
	parent, ok := a.credential(token)
	if !ok {
		refuse(http.StatusBadRequest, "invalid_grant", "The API token is not a valid access token of this simulator.")
		return
	}
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	issued, now := hex.EncodeToString(random), a.now()
	expires := now.Add(vmwareTokenLifetime)
	if !parent.expires.IsZero() && parent.expires.Before(expires) {
		expires = parent.expires
	}
	from := sha256.Sum256([]byte(token))
	a.mu.Lock()
	siblings, oldest := 0, [32]byte{}
	for key, session := range a.vmwareTokens {
		if !now.Before(session.expires) {
			delete(a.vmwareTokens, key)
		} else if session.parent == from {
			if siblings++; siblings == 1 || session.number < a.vmwareTokens[oldest].number {
				oldest = key
			}
		}
	}
	if siblings >= vmwareTokensOfOne {
		delete(a.vmwareTokens, oldest)
	}
	full := len(a.vmwareTokens) >= vmwareTokenLimit
	if !full {
		a.vmwareIssued++
		a.vmwareTokens[sha256.Sum256([]byte(issued))] = vmwareSession{browserSession{accessSession{parent.principal, expires}, from}, a.vmwareIssued}
	}
	a.mu.Unlock()
	if full {
		refuse(http.StatusTooManyRequests, "too_many_requests", "Too many access tokens are in use.")
		return
	}
	vmwarecloud.IssueToken(w, issued, expires.Sub(now))
}

// vmwareToken returns the access token that a client of VMware Cloud on AWS
// sends. No other path takes that header.
func vmwareToken(r *http.Request) string {
	if !strings.HasPrefix(path.Clean(r.URL.Path), vmwareCloudPath+"/") {
		return ""
	}
	return r.Header.Get(vmwarecloud.TokenHeader)
}

func (a *Access) vmwareIdentity(token string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.vmwareTokens[sha256.Sum256([]byte(token))]
	now := a.now()
	if ok && session.parent != a.operator {
		parent, exists := a.sessions[session.parent]
		ok = exists && now.Before(parent.expires) && parent.principal == session.principal
	}
	if !ok || !now.Before(session.expires) {
		return "", false
	}
	return session.principal, true
}
