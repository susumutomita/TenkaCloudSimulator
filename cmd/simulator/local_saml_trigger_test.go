package main

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

func TestLocalTriggerValidatesReply(t *testing.T) {
	for _, variant := range []string{"valid", "different user", "unknown field", "missing override", "oversize", "closed"} {
		t.Run(variant, func(t *testing.T) {
			server, peer := net.Pipe()
			defer server.Close()
			defer peer.Close()
			trigger := localSAMLTrigger(server, "fixture")
			event := cognitoidp.PreTokenEvent{User: "fixture", Version: "1", Source: "TokenGeneration_HostedAuth"}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			go func() {
				defer peer.Close()
				var msg map[string]any
				if json.NewDecoder(peer).Decode(&msg) != nil {
					return
				}
				msg["response"] = map[string]any{"claimsOverrideDetails": map[string]any{"claimsToAddOrOverride": map[string]string{"custom:team": "blue"}}}
				switch variant {
				case "different user":
					msg["userName"] = "other"
				case "unknown field":
					msg["extra"] = true
				case "missing override":
					delete(msg, "response")
				case "oversize":
					msg["extra"] = strings.Repeat("x", 32768)
				case "closed":
					return
				}
				_ = json.NewEncoder(peer).Encode(msg)
			}()
			out, err := trigger(ctx, event)
			if variant == "valid" {
				if err != nil || out["custom:team"] != "blue" {
					t.Fatal("valid reply was rejected")
				}
			} else if err == nil || out != nil {
				t.Fatal("invalid reply accepted")
			}
		})
	}
}

func TestLocalTriggerRequiresDeadlineAndExpectedUser(t *testing.T) {
	s, p := net.Pipe()
	defer s.Close()
	defer p.Close()
	fn := localSAMLTrigger(s, "expected")
	if _, err := fn(context.Background(), cognitoidp.PreTokenEvent{User: "expected"}); err == nil {
		t.Fatal("missing deadline accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := fn(ctx, cognitoidp.PreTokenEvent{User: "other"}); err == nil {
		t.Fatal("unexpected subject accepted")
	}
	cancel()
	if _, err := fn(ctx, cognitoidp.PreTokenEvent{User: "expected"}); err == nil {
		t.Fatal("cancellation ignored")
	}
}
