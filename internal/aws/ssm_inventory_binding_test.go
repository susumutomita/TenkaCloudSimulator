package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Called from the signed round-trip fixture while its canonical runtime still
// holds the same issuance used to commit and page the Custom:Rack snapshot.
func verifyInventoryBrowserBinding(t *testing.T, api *SSMCommandAPI, authority *STSAuthority, credentials STSCredentials, policy *core.Policy, instance string) {
	t.Helper()
	const region = "us-east-1"
	read := fmt.Sprintf(`{"InstanceId":%q,"TypeName":"Custom:Rack"}`, instance)
	signed, _, err := authority.Authenticate(positiveCommandSigned(credentials, "ListInventoryEntries", read))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = api.InventoryConsoleBinding(signed, NewSTSAuthority(""), region, instance); err == nil {
		t.Fatal("handoff accepted an unrelated authority")
	}
	bind, err := api.InventoryConsoleBinding(signed, authority, region, instance)
	if err != nil {
		t.Fatal(err)
	}
	call := func(op, input string, status int) map[string]json.RawMessage {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(input))
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", "AmazonSSM."+op)
		bound, _, err := bind(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := STSAuthorityFromContext(bound.Context()); ok {
			t.Fatal("browser received native signing authority")
		}
		if _, ok := SDKIdentityFromContext(bound.Context()); ok {
			t.Fatal("browser received generic SDK identity")
		}
		if _, err := api.InventoryConsoleBinding(bound, authority, region, instance); err == nil {
			t.Fatal("browser could mint another handoff")
		}
		w := httptest.NewRecorder()
		api.serveInventory(w, bound)
		var result map[string]json.RawMessage
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("browser %s: status %d, body %s", op, w.Code, w.Body.String())
		}
		return result
	}
	original := *policy
	t.Cleanup(func() { *policy = original })
	*policy = core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow",
		Action: core.StringList{"ssm:ListInventoryEntries"}, Resource: core.StringList{"*"}}}}
	first := call("ListInventoryEntries", read, 200)
	if string(first["Entries"]) != `[{"Rack":"North"},{"Rack":"South"}]` {
		t.Fatal("handoff did not observe the original signed write")
	}
	denied := call("PutInventory", fmt.Sprintf(`{"InstanceId":%q,"Items":[{"TypeName":"Custom:Rack","SchemaVersion":"1.0","CaptureTime":"2026-10-05T00:00:00Z","Content":[]}]}`, instance), 403)
	if string(denied["__type"]) != `"AccessDeniedException"` || string(call("ListInventoryEntries", read, 200)["Entries"]) != string(first["Entries"]) {
		t.Fatal("read-only browser changed inventory")
	}
	other := "i-00000000000000000"
	if instance == other {
		other = "i-11111111111111111"
	}
	if response := call("ListInventoryEntries", strings.Replace(read, instance, other, 1), 403); string(response["__type"]) != `"AccessDeniedException"` {
		t.Fatal("browser accepted another node")
	}
	*policy = core.Policy{}
	if _, _, err = bind(httptest.NewRequest(http.MethodGet, "/", nil)); err == nil {
		t.Fatal("withdrawn read permission still redeemed an existing handoff")
	}
	*policy = original
	if _, err := api.db.Exec(`UPDATE aws_ec2_instance_runtime SET plan='replaced' WHERE region=? AND instance=?`, region, instance); err != nil {
		t.Fatal(err)
	}
	if _, _, err = bind(httptest.NewRequest(http.MethodGet, "/", nil)); err == nil {
		t.Fatal("handoff accepted a different retained runtime plan")
	}
}
