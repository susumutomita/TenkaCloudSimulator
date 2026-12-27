package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
)

func TestClaudePlatformConsoleCapability(t *testing.T) {
	team, closeTeam, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTeam()
	operator := strings.Repeat("a", 64)
	access, err := NewAccess(team, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		handler         http.Handler
		scoped, visible bool
	}{
		{"no authentication middleware", team, false, false},
		{"scoped handoff", access, true, false},
		{"team session", access, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_simulator/v1/capabilities", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("X-Simulator-Token", operator)
			req.Header.Set("X-Simulator-Authentication", "required")
			if tc.scoped {
				req = req.WithContext(context.WithValue(req.Context(), consoleScopeKey{}, consoleScope{ParameterName: "/test", Region: "us-east-1"}))
			}
			w := httptest.NewRecorder()
			tc.handler.ServeHTTP(w, req)
			var capabilities struct {
				Services map[string]struct {
					Console   bool
					Inference struct{ Enabled bool }
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &capabilities); err != nil || w.Code != http.StatusOK {
				t.Fatal(w.Code, err)
			}
			entry, exists := capabilities.Services[claudeplatform.Service]
			if !exists || entry.Console != tc.visible || entry.Inference.Enabled {
				t.Fatalf("unexpected Claude Platform capabilities: %+v", entry)
			}
		})
	}
}
