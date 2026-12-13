package cognitoidp

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPreTokenOverrides(t *testing.T) {
	const pool = "us-east-1_fixture"
	g := hostedGrant{Client: "client", Provider: "Entra", Subject: "opaque", Issuer: "https://idp.invalid", NameID: "alice", Until: time.Now().Add(time.Minute), Attributes: map[string]string{"email": "alice@example.invalid"}}
	original := &hostedBrowser{}
	if claims, err := original.tokenOverrides(context.Background(), pool, g); err != nil || claims != nil {
		t.Fatal("unexpected default trigger")
	}
	var overrides map[string]string
	var triggerErr error
	invoked := false
	configured, err := WithPreTokenTrigger(original, func(ctx context.Context, evt PreTokenEvent) (map[string]string, error) {
		invoked = true
		_, deadline := ctx.Deadline()
		if !deadline || evt.Pool != pool || evt.Source != "TokenGeneration_HostedAuth" || evt.User != "Entra_alice" || evt.Request.Attributes["sub"] != "opaque" || evt.Request.Attributes["email"] != g.Attributes["email"] || evt.Request.Attributes["identities"] == "" {
			t.Error("incomplete V1 event")
		}
		return overrides, triggerErr
	})
	if err != nil || original.trigger != nil {
		t.Fatal("could not isolate hook")
	}
	b := configured.(*hostedBrowser)
	if _, err = WithPreTokenTrigger(b, b.trigger); err == nil {
		t.Fatal("hook replacement accepted")
	}
	invalid := g
	invalid.Issuer = ""
	if _, err = b.tokenOverrides(context.Background(), pool, invalid); err == nil || invoked {
		t.Fatal("missing issuer accepted")
	}
	overrides = map[string]string{"custom:team": "blue"}
	if got, err := b.tokenOverrides(context.Background(), pool, g); err != nil || got["custom:team"] != "blue" || !invoked {
		t.Fatal("valid claim rejected")
	}
	tooMany := make(map[string]string)
	for i := range 17 {
		tooMany["custom:claim"+strconv.Itoa(i)] = "x"
	}
	for _, bad := range []map[string]string{nil, {"sub": "other"}, {"custom:": "absent"}, {"custom:team": ""}, {"custom:team": strings.Repeat("x", 257)}, tooMany} {
		overrides = bad
		if got, err := b.tokenOverrides(context.Background(), pool, g); err == nil || got != nil {
			t.Fatal("invalid override accepted")
		}
	}
	overrides = map[string]string{"custom:team": "blue"}
	triggerErr = errors.New("denied")
	if _, err := b.tokenOverrides(context.Background(), pool, g); err == nil {
		t.Fatal("hook rejection ignored")
	}
	triggerErr = nil
	g.Until = time.Now().Add(-time.Second)
	if _, err := b.tokenOverrides(context.Background(), pool, g); err == nil {
		t.Fatal("expired grant accepted")
	}
}
