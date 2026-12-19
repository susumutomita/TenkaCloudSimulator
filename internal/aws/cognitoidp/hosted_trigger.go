package cognitoidp

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"time"
)

// PreTokenTrigger is an opt-in V1 hosted authentication callback. The local
// launcher chooses the transport, never a browser or a federation request.
type PreTokenTrigger func(context.Context, PreTokenEvent) (map[string]string, error)

type PreTokenEvent struct {
	Version string `json:"version"`
	Source  string `json:"triggerSource"`
	Region  string `json:"region"`
	Pool    string `json:"userPoolId"`
	User    string `json:"userName"`
	Caller  struct {
		Client string `json:"clientId"`
	} `json:"callerContext"`
	Request struct {
		Attributes map[string]string `json:"userAttributes"`
	} `json:"request"`
	Response struct {
		Overrides *struct {
			Add map[string]string `json:"claimsToAddOrOverride"`
		} `json:"claimsOverrideDetails,omitempty"`
	} `json:"response"`
}

// WithPreTokenTrigger returns a private handler before the listener starts.
// Never change the callback of an existing browser session.
func WithPreTokenTrigger(browser HostedBrowser, trigger PreTokenTrigger) (HostedBrowser, error) {
	b, ok := browser.(*hostedBrowser)
	if !ok || b == nil || trigger == nil || b.trigger != nil {
		return nil, errInvalid
	}
	configured := *b
	configured.trigger = trigger
	return &configured, nil
}

var customClaim = regexp.MustCompile(`^custom:[A-Za-z0-9_][A-Za-z0-9_-]{0,19}$`)

func (b *hostedBrowser) tokenOverrides(ctx context.Context, id string, g hostedGrant) (map[string]string, error) {
	if b.trigger == nil {
		return nil, nil
	}
	region, ok := hostedPoolRegion(id)
	if !ok || g.NameID == "" || g.Provider == "" || g.Issuer == "" || g.Subject == "" || g.Client == "" {
		return nil, errInvalid
	}
	identities, err := json.Marshal(g.identities())
	if err != nil {
		return nil, errInvalid
	}
	event := PreTokenEvent{Version: "1", Source: "TokenGeneration_HostedAuth", Region: region, Pool: id, User: g.Provider + "_" + g.NameID}
	event.Caller.Client = g.Client
	event.Request.Attributes = map[string]string{"sub": g.Subject, "identities": string(identities), "cognito:user_status": "EXTERNAL_PROVIDER"}
	maps.Copy(event.Request.Attributes, g.Attributes)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	overrides, err := b.trigger(ctx, event)
	if err != nil || ctx.Err() != nil || !time.Now().Before(g.Until) || overrides == nil || len(overrides) > 16 {
		return nil, errInvalid
	}
	for name, value := range overrides {
		if _, mapped := event.Request.Attributes[name]; mapped || !customClaim.MatchString(name) || !validAttribute("name", value) {
			return nil, errInvalid
		}
	}
	return overrides, nil
}
