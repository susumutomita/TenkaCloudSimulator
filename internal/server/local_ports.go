package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	localPortsPath          = "/_simulator/v1/local-ports"
	localPortsAuthorityPath = localPortsPath + "/ca.pem"
)

// portIdentities verifies the credentials of a port with the same authority
// that verifies those of an HTTP request.
type portIdentities struct{ a *Access }

// PortIdentities lets the ports of the simulator admit the identities of a.
func (a *Access) PortIdentities() catalog.PortIdentities { return portIdentities{a} }

func portIdentity(ctx context.Context, principal string) catalog.PortIdentity {
	role := provider.CredentialOperator
	if principal != "simulator-admin" {
		role = provider.CredentialParticipant
	}
	return catalog.PortIdentity{Principal: principal, Context: provider.WithActor(ctx, provider.Actor{CredentialIdentity: principal, ExerciseIdentity: principal, CredentialRole: role})}
}

func (p portIdentities) Token(ctx context.Context, token string) (catalog.PortIdentity, error) {
	principal, ok := p.a.identity(token)
	if !ok {
		return catalog.PortIdentity{}, errors.New("a valid simulator access token is required")
	}
	return portIdentity(liveIdentity(ctx, p.a.identity, token, principal), principal), nil
}

func (p portIdentities) Key(ctx context.Context, accessKeyID string) (string, catalog.PortIdentity, error) {
	secret, live, identity, err := p.a.sdk.PortKey(ctx, accessKeyID)
	if err != nil {
		return "", catalog.PortIdentity{}, err
	}
	return secret, portIdentity(live, identity.Principal), nil
}

func (p portIdentities) Signed(ctx context.Context, s catalog.PortSignature) (catalog.PortIdentity, error) {
	live, identity, err := p.a.sdk.AuthenticatePort(ctx, aws.PortSignature(s))
	if err != nil {
		return catalog.PortIdentity{}, err
	}
	return portIdentity(live, identity.Principal), nil
}

// localPorts lists the open TCP ports that the caller may connect to, and
// serves the certificate that signs those with TLS. It is not an AWS API.
func localPorts(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Use GET.", http.StatusMethodNotAllowed)
			return
		}
		actor, ok := provider.ActorFromContext(r.Context())
		if !ok {
			http.Error(w, "An authenticated local identity is required.", http.StatusForbidden)
			return
		}
		ports, authority, err := engine.OpenPorts(r.Context(), actor.ExerciseIdentity)
		if errors.Is(err, errors.ErrUnsupported) {
			http.Error(w, "Local ports open only when the simulator listens on 127.0.0.1 with authentication.", http.StatusNotImplemented)
			return
		}
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		if r.URL.Path == localPortsAuthorityPath {
			w.Header().Set("Content-Type", "application/x-pem-file")
			_, _ = w.Write(authority)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ports": ports})
	})
}
