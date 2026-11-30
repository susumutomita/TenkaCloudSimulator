package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
)

func localSAMLSetupWitnessDormant(ready localSAMLSetupReady) localSAMLSetupClient {
	var logoutURLs []string
	if ready.LogoutURL != "" {
		logoutURLs = []string{ready.LogoutURL}
	}
	return localSAMLSetupClient{LogoutURLs: logoutURLs, ID: ready.ClientID, Pool: ready.UserPoolID, Name: localSAMLSetupClientName,
		Providers: []string{}, Callbacks: []string{ready.CallbackURL}, Flows: []string{"code"},
		Scopes: []string{"openid", "email"}, OAuth: true}
}

func localSAMLSetupWitnessRequireClient(t *testing.T, step string, body []byte, want localSAMLSetupClient) localSAMLSetupClient {
	t.Helper()
	got, exact := localSAMLSetupWitnessClient(body, want)
	if !exact {
		t.Fatalf("%s did not return the complete expected native client projection", step)
	}
	return got
}

// Decode every reply into a fresh value. The bounded native profile emits
// exactly these fields; reject omitted, null, duplicated or aliased fields
// rather than inheriting any value from a previous successful Describe.
func localSAMLSetupWitnessClient(body []byte, want localSAMLSetupClient) (localSAMLSetupClient, bool) {
	var got localSAMLSetupClient
	d := json.NewDecoder(bytes.NewReader(body))
	take := func(want json.Token) bool {
		v, err := d.Token()
		return err == nil && v == want
	}
	if !take(json.Delim('{')) || !take("UserPoolClient") || !take(json.Delim('{')) {
		return got, false
	}
	fields := map[string]any{
		"ClientId": &got.ID, "UserPoolId": &got.Pool, "ClientName": &got.Name,
		"SupportedIdentityProviders": &got.Providers, "CallbackURLs": &got.Callbacks,
		"AllowedOAuthFlows": &got.Flows, "AllowedOAuthScopes": &got.Scopes,
		"AllowedOAuthFlowsUserPoolClient": &got.OAuth,
	}
	if len(want.LogoutURLs) != 0 {
		fields["LogoutURLs"] = &got.LogoutURLs
	}
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok || fields[name] == nil || d.Decode(fields[name]) != nil {
			return got, false
		}
		delete(fields, name)
	}
	if len(fields) != 0 || !take(json.Delim('}')) || !take(json.Delim('}')) {
		return got, false
	}
	_, err := d.Token()
	return got, err == io.EOF && got.ID == want.ID && got.Pool == want.Pool && got.Name == want.Name && got.OAuth == want.OAuth &&
		got.Providers != nil && slices.Equal(got.Providers, want.Providers) &&
		got.Callbacks != nil && slices.Equal(got.Callbacks, want.Callbacks) &&
		got.Flows != nil && slices.Equal(got.Flows, want.Flows) &&
		got.Scopes != nil && slices.Equal(got.Scopes, want.Scopes) && slices.Equal(got.LogoutURLs, want.LogoutURLs)
}

func TestLocalSAMLSetupWitnessExactClientProjection(t *testing.T) {
	const id = "a12345678901abcdef012345"
	const pool = "us-east-1_fixture"
	const callback = "https://127.0.0.1:18443/callback"
	original := localSAMLSetupWitnessDormant(localSAMLSetupReady{ClientID: id, UserPoolID: pool, CallbackURL: callback})
	fields := map[string]any{"ClientId": id, "UserPoolId": pool, "ClientName": localSAMLSetupClientName,
		"CallbackURLs": []string{callback}, "AllowedOAuthFlows": []string{"code"}, "AllowedOAuthScopes": []string{"openid", "email"},
		"AllowedOAuthFlowsUserPoolClient": true, "SupportedIdentityProviders": []string{}}
	wire := func(values map[string]any) []byte {
		t.Helper()
		got, err := json.Marshal(map[string]any{"UserPoolClient": values})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	valid := wire(fields)
	if _, ok := localSAMLSetupWitnessClient(valid, original); !ok {
		t.Fatal("a complete dormant projection was refused")
	}
	for field, other := range map[string]any{
		"ClientId": strings.Repeat("b", 24), "UserPoolId": "us-east-1_other", "ClientName": "another name",
		"SupportedIdentityProviders": []string{"Entra"}, "CallbackURLs": []string{"https://127.0.0.1:18443/other"},
		"AllowedOAuthFlows": []string{"implicit"}, "AllowedOAuthScopes": []string{"openid"},
		"AllowedOAuthFlowsUserPoolClient": false,
	} {
		t.Run(field, func(t *testing.T) {
			copyOfFields := maps.Clone(fields)
			delete(copyOfFields, field)
			if _, ok := localSAMLSetupWitnessClient(wire(copyOfFields), original); ok {
				t.Fatal("omitted field was accepted")
			}
			copyOfFields[field] = nil
			if _, ok := localSAMLSetupWitnessClient(wire(copyOfFields), original); ok {
				t.Fatal("null field was accepted")
			}
			copyOfFields[field] = other
			if _, ok := localSAMLSetupWitnessClient(wire(copyOfFields), original); ok {
				t.Fatal("changed field was accepted")
			}
		})
	}
	dormant := string(valid)
	for _, noncanonical := range []string{
		strings.Replace(dormant, `"ClientId":`, `"clientId":`, 1),
		strings.Replace(dormant, `"ClientId":`, `"ClientId":"`+id+`","ClientId":`, 1),
		strings.Replace(dormant, `"ClientId":`, `"Extra":true,"ClientId":`, 1),
		strings.Replace(dormant, `"UserPoolClient":`, `"userPoolClient":`, 1),
		dormant + ` {}`,
	} {
		if _, ok := localSAMLSetupWitnessClient([]byte(noncanonical), original); ok {
			t.Fatal("noncanonical client projection was accepted")
		}
	}
	attached := original
	attached.Providers = []string{"Entra"}
	if _, ok := localSAMLSetupWitnessClient(valid, attached); ok {
		t.Fatal("a dormant reply attested to a completed attachment")
	}
	fields["SupportedIdentityProviders"] = attached.Providers
	if _, ok := localSAMLSetupWitnessClient(wire(fields), attached); !ok {
		t.Fatal("a complete projection with only the expected attachment change was refused")
	}
}
