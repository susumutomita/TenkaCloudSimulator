package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestInventoryHandoffCapabilityRequiresRuntimeAndAccess(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			w := httptest.NewRecorder()
			if authenticated {
				w.Header().Set("X-Simulator-Authentication", "required")
			}
			got := addConsoleHandoffCapabilities(w, httptest.NewRequest("GET", "/", nil), enabled, false, map[string]any{})
			handoff, ok := got["consoleHandoff"].(map[string]any)
			if ok != authenticated {
				t.Fatal("incorrect handoff advertisement", authenticated, enabled)
			}
			if ok && slices.Contains(handoff["services"].([]string), "ssm-inventory") != enabled {
				t.Fatal("inventory handoff advertisement and runtime differ", enabled)
			}
			ops := nativeInventoryCapabilities(enabled)["operations"].([]string)
			if enabled && !slices.Equal(ops, []string{"PutInventory", "ListInventoryEntries"}) || !enabled && len(ops) != 0 {
				t.Fatal("inventory capabilities differ from the available operations", ops)
			}
		}
	}
}

func TestInventoryHandoffOnlyAllowsItsTwoNativeRequests(t *testing.T) {
	const region = "us-east-1"
	for _, target := range []string{"AmazonSSM.PutInventory", "AmazonSSM.ListInventoryEntries"} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", target)
		if !inventoryConsoleRequestAllowed(req, region) {
			t.Fatal("valid native browser operation refused", target)
		}
		for _, change := range []func(*http.Request){
			func(r *http.Request) { r.URL.Path = "/_simulator/v1/terminal-control" },
			func(r *http.Request) { r.URL.RawQuery = "region=us-west-2" },
			func(r *http.Request) { r.URL.RawPath = "/%2f" },
			func(r *http.Request) { r.Method = http.MethodGet },
			func(r *http.Request) { r.Header.Set("X-Simulator-Region", "us-west-2") },
			func(r *http.Request) { r.Header.Set("X-Simulator-Service", "ec2") },
			func(r *http.Request) { r.Header.Add("X-Amz-Target", target) },
			func(r *http.Request) { r.Header.Set("X-Amz-Target", "AmazonSSM.GetParameter") },
			func(r *http.Request) { r.Header.Set("X-Simulator-Principal", "viewer") },
			func(r *http.Request) { r.Header.Set("X-Simulator-Token", "") },
			func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "") },
			func(r *http.Request) { r.Header.Set("Authorization", "") },
		} {
			changed := req.Clone(t.Context())
			change(changed)
			if inventoryConsoleRequestAllowed(changed, region) {
				t.Fatal("inventory handoff accepted another request scope")
			}
		}
	}
}
