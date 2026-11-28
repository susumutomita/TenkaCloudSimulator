package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func TestCognitoPasswordDiscoveryRequiresAuthenticatedNumericLoopback(t *testing.T) {
	for _, tc := range []struct {
		name, host, peer                      string
		trusted, required, handoff, available bool
	}{
		{"participant", "127.0.0.1:1777", "127.0.0.1:2444", true, true, false, true},
		{"no actor", "127.0.0.1:1777", "127.0.0.1:2444", false, true, false, false},
		{"open composition", "127.0.0.1:1777", "127.0.0.1:2444", true, false, false, false},
		{"handoff", "127.0.0.1:1777", "127.0.0.1:2444", true, true, true, false},
		{"other listener", "127.0.0.1:1778", "127.0.0.1:2444", true, true, false, false},
		{"named host", "localhost:1777", "127.0.0.1:2444", true, true, false, false},
		{"nonlocal peer", "127.0.0.1:1777", "192.0.2.1:2444", true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/_simulator/v1/capabilities", nil)
			r.RemoteAddr = tc.peer
			ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1777})
			if tc.trusted {
				ctx = provider.WithActor(ctx, provider.Actor{CredentialIdentity: "learner", ExerciseIdentity: "learner", CredentialRole: provider.CredentialParticipant})
			}
			if tc.handoff {
				ctx = context.WithValue(ctx, consoleScopeKey{}, &consoleScope{})
			}
			w := httptest.NewRecorder()
			if tc.required {
				w.Header().Set("X-Simulator-Authentication", "required")
			}
			got := cognitoPasswordPresentation(w, r.WithContext(ctx))
			if got != tc.available {
				t.Fatalf("presentation = %t, want %t", got, tc.available)
			}
		})
	}
}
