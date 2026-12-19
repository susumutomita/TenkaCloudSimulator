package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestLocalSAMLSetupParameterStore(t *testing.T) {
	testLocalSAMLSetupNativeProfile(t, "team-entra", "https://127.0.0.1:18443/", true, "")
}

// Use the same signed management listener as the actual IdP registration.
func checkLocalSAMLSetupParameters(t *testing.T, ctx context.Context, client *http.Client, setup localSAMLSetupReady, token string, enabled bool) {
	t.Helper()
	for _, name := range []string{"Entra", "team-entra", "other-entra"} {
		if name == setup.Provider {
			continue
		}
		lookup := map[string]string{"UserPoolId": setup.UserPoolID, "ProviderName": name}
		status, h, _ := localSAMLSetupNativeRequest(t, ctx, client, setup.ManagementURL, token, "DescribeIdentityProvider", lookup, "")
		if status != 400 || h.Get("X-Amzn-ErrorType") != "InvalidParameterException" {
			t.Fatal("unconfigured provider name was admitted", name)
		}
	}
	call := func(op string, input any, secret string, want int) []byte {
		t.Helper()
		status, _, body := localSAMLSetupSignedRequest(t, ctx, client, setup.ManagementURL, secret, "ssm", "AmazonSSM."+op, input, "")
		if status != want {
			t.Fatalf("%s returned %d, want %d", op, status, want)
		}
		return body
	}
	get := map[string]string{"Name": "/local/directory"}
	put := map[string]any{"Name": get["Name"], "Type": "String", "Value": "training", "Overwrite": true}
	if !enabled {
		call("PutParameter", put, token, 404)
		call("GetParameter", get, token, 404)
		return
	}
	call("PutParameter", put, localSSOEntropy(), 403)
	call("GetParameter", get, token, 400)
	call("PutParameter", put, token, 200)
	call("DeleteParameter", get, token, 404)
	call("DescribeParameters", struct{}{}, token, 404)
	call("GetParameter", get, localSSOEntropy(), 403)
	var read struct {
		Parameter struct{ Name, Value string }
	}
	if json.Unmarshal(call("GetParameter", get, token, 200), &read) != nil ||
		read.Parameter.Name != get["Name"] || read.Parameter.Value != "training" {
		t.Fatal("failed to read back the parameter")
	}
}
