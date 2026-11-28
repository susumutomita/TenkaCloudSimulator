//go:build linux

package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func inventoryWireReceipt(t *testing.T, gateway *Gateway, req *http.Request, status int, code string) map[string]json.RawMessage {
	t.Helper()
	w := httptest.NewRecorder()
	gateway.ServeHTTP(w, req)
	var result map[string]json.RawMessage
	if w.Header().Get("Content-Type") != "application/x-amz-json-1.1" || json.Unmarshal(w.Body.Bytes(), &result) != nil || result == nil {
		t.Fatal("expected an AWS JSON 1.1 object")
	}
	if w.Code != status || wireType(result) != code {
		t.Fatalf("%s returned HTTP %d / %q, want %d / %q", req.Header.Get("X-Amz-Target"), w.Code, wireType(result), status, code)
	}
	if code != "" && (len(result) != 2 || string(result["message"]) == "" || string(result["message"]) == `""`) {
		t.Fatal("refusal did not return just the named error and its message")
	}
	return result
}

// This runs with the original command fixture's attached, qualified instance.
// All native calls pass through the same actual SigV4 authority and Gateway.
func verifyInventoryWireRecovery(t *testing.T, gateway *Gateway, authority *STSAuthority, credentials STSCredentials, policy *core.Policy, instance string, peer *canonicalCommandPeer) {
	t.Helper()
	const wireBytes = 64 << 10
	const put, list = "PutInventory", "ListInventoryEntries"
	const rack, boundary, stamp = "Custom:Rack", "Custom:WireBoundary", "2026-10-04T01:02:03Z"
	signed := func(t *testing.T, op, input string) *http.Request {
		t.Helper()
		r, _, err := authority.Authenticate(positiveCommandSigned(credentials, op, input))
		if err != nil {
			t.Fatalf("fixture could not authenticate signed %s", op)
		}
		return r
	}
	send := func(op, body string, status int, code string) map[string]json.RawMessage {
		t.Helper()
		return inventoryWireReceipt(t, gateway, signed(t, op, body), status, code)
	}
	putBody := func(name string, rows []map[string]string) string {
		return ssmEncode(map[string]any{"InstanceId": instance, "Items": []inventoryItem{{TypeName: name, SchemaVersion: "1.0", CaptureTime: stamp, Content: rows}}})
	}
	listBody := func(name string, size int, token string) string {
		fields := map[string]any{"InstanceId": instance, "TypeName": name, "MaxResults": size}
		if token != "" {
			fields["NextToken"] = token
		}
		return ssmEncode(fields)
	}
	api := gateway.Commands
	before := inventoryFaultFrame(t, api.db)
	requireOriginal := func() {
		t.Helper()
		result := send(list, listBody(rack, 50, ""), 200, "")
		var commands int
		if err := api.db.QueryRow("SELECT COUNT(*) FROM aws_ssm_commands").Scan(&commands); err != nil || commands != 1 {
			t.Fatal("original command is no longer the sole retained command")
		}
		if string(result["Entries"]) != `[{"Rack":"North"},{"Rack":"South"}]` || string(result["CaptureTime"]) != `"`+stamp+`"` ||
			string(result["SchemaVersion"]) != `"1.0"` || result["NextToken"] != nil ||
			!reflect.DeepEqual(before, inventoryFaultFrame(t, api.db)) || peer.starts.Load() != 1 {
			t.Fatal("original snapshot, managed-node state or command count changed")
		}
	}
	requireOriginal()

	rows := make([]map[string]string, 128)
	for i := range rows {
		rows[i] = map[string]string{"Ordinal": fmt.Sprint(i)}
	}
	// Exercise 50 attributes in one entry, 4096 Unicode characters in one
	// value, and distinct ordering across all 128 entries in the same snapshot.
	for i := 1; i < 50; i++ {
		rows[0][fmt.Sprintf("Field%02d", i)] = "v"
	}
	rows[0]["Field01"] = strings.Repeat("界", 4096)
	body := putBody(boundary, rows)
	if len(body) >= wireBytes {
		t.Fatal("fixture already exceeds wire size")
	}
	atLimit := body + strings.Repeat(" ", wireBytes-len(body))
	rackRead := listBody(rack, 50, "")
	clearRack := putBody(rack, []map[string]string{})
	other := "i-00000000000000000"
	if other == instance {
		other = "i-11111111111111111"
	}
	var owners int
	if err := api.db.QueryRow(`SELECT
		(SELECT count(*) FROM aws_ec2_instance_runtime WHERE region=? AND instance=?) +
		(SELECT count(*) FROM aws_ec2_guest_leases WHERE region=? AND instance=?)`,
		"us-east-1", other, "us-east-1", other).Scan(&owners); err != nil || owners != 0 {
		t.Fatal("expected an instance without a retained runtime or guest lease")
	}
	for _, tc := range []struct{ name, op, body, code string }{
		{"unsupported top-level member", put, strings.Replace(clearRack, `"Items":`, `"Context":{},"Items":`, 1), "ValidationException"},
		{"unsupported item member", put, strings.Replace(clearRack, `"Content":`, `"ContentHash":"unknown","Content":`, 1), "ValidationException"},
		{"missing instance", list, `{"TypeName":"Custom:Rack"}`, "InvalidInstanceId"},
		{"invalid type", put, putBody("AWS:Application", rows[:1]), "InvalidTypeNameException"},
		{"unsupported schema", put, strings.Replace(clearRack, `"1.0"`, `"2.0"`, 1), "UnsupportedInventorySchemaVersionException"},
		{"stored schema has different attributes", put, putBody(rack, []map[string]string{{"Other": "v"}}), "ItemContentMismatchException"},
		{"129 entries", put, putBody(boundary, append(rows, rows[0])), "InvalidItemContentException"},
		{"4097 characters", put, putBody(rack, []map[string]string{{"Rack": rows[0]["Field01"] + "界"}}), "InvalidItemContentException"},
		{"51 attributes across entries", put, putBody(boundary, []map[string]string{rows[0], {"Extra": "v"}}), "ItemSizeLimitExceededException"},
		{"unsupported filter", list, strings.Replace(rackRead, `"TypeName":`, `"Filters":[],"TypeName":`, 1), "InvalidFilter"},
		{"51 results", list, listBody(rack, 51, ""), "ValidationException"},
		{"unrecognized continuation", list, listBody(rack, 1, "unavailable"), "InvalidNextToken"},
		{"above wire size", put, atLimit + " ", "ItemSizeLimitExceededException"},
		{"no managed instance", list, strings.Replace(rackRead, instance, other, 1), "InvalidInstanceId"},
		{"no managed write target", put, strings.Replace(clearRack, instance, other, 1), "InvalidInstanceId"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inventoryWireReceipt(t, gateway, signed(t, tc.op, tc.body), 400, tc.code)
		})
	}
	inventoryWireReceipt(t, &Gateway{}, signed(t, list, rackRead), 501, "UnknownOperationException")
	requireOriginal()

	if out := send(put, atLimit, 200, ""); len(out) != 0 {
		t.Fatal("expected empty PutInventory acknowledgment")
	}
	var token string
	for offset := 0; offset < len(rows); offset += 50 {
		page := send(list, listBody(boundary, 50, token), 200, "")
		var actual []map[string]string
		end := min(offset+50, len(rows))
		if json.Unmarshal(page["Entries"], &actual) != nil || !reflect.DeepEqual(actual, rows[offset:end]) ||
			string(page["CaptureTime"]) != `"`+stamp+`"` || string(page["SchemaVersion"]) != `"1.0"` {
			t.Fatalf("inventory page starting at %d did not match the submitted data", offset)
		}
		if end < len(rows) {
			if json.Unmarshal(page["NextToken"], &token) != nil || token == "" {
				t.Fatal("missing next inventory page")
			}
		} else if page["NextToken"] != nil {
			t.Fatal("unexpected continuation after the final entry")
		}
	}
	send(put, putBody(boundary, []map[string]string{}), 200, "")
	requireOriginal()

	// Bind while the original read grant and runtime are live. Exercise the
	// already bound request itself when policy changes between binding and use.
	bind, err := api.InventoryConsoleBinding(signed(t, list, rackRead), authority, "us-east-1", instance)
	if err != nil {
		t.Fatal("could not bind the currently authorized node")
	}
	browser := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(rackRead))
	browser.Header.Set("X-Amz-Target", "AmazonSSM."+list)
	browser.Header.Set("Content-Type", "application/x-amz-json-1.1")
	bound, _, err := bind(browser)
	if err != nil {
		t.Fatal("could not redeem the binding")
	}
	original := *policy
	defer func() { *policy = original }()
	*policy = core.Policy{}
	send(put, clearRack, 403, "AccessDeniedException")
	send(put, "{}", 403, "AccessDeniedException")
	send(list, "{}", 403, "AccessDeniedException")
	inventoryWireReceipt(t, gateway, bound, 403, "AccessDeniedException")
	*policy = original
	send(put, "{}", 400, "InvalidInstanceId")
	send(list, "{}", 400, "InvalidInstanceId")
	recovered := inventoryWireReceipt(t, gateway, bound, 200, "")
	if string(recovered["Entries"]) != `[{"Rack":"North"},{"Rack":"South"}]` {
		t.Fatal("restored browser read did not recover the signed writer's original content")
	}
	requireOriginal()
}
