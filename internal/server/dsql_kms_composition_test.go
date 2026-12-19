package server

import (
	"encoding/json"
	"testing"
)

// Aurora DSQL accepts a customer managed key only when the native KMS service
// of the same process holds it, enabled, in the cluster's Region.
func TestDSQLClusterKeyIsCheckedAgainstNativeKMS(t *testing.T) {
	s := instance(t)
	auth := func(service, region string) string {
		return "AWS4-HMAC-SHA256 Credential=TCSIM/20261120/" + region + "/" + service + "/aws4_request, SignedHeaders=host, Signature=0"
	}
	kms := func(op, body string) map[string]any {
		t.Helper()
		var out map[string]any
		raw := status(t, s, "POST", "/", body, 200, map[string]string{"Authorization": auth("kms", "us-east-1"),
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "TrentService." + op})
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	create := func(region, key string, want int) map[string]any {
		t.Helper()
		var out map[string]any
		raw := status(t, s, "POST", "/cluster", `{"deletionProtectionEnabled":false,"kmsEncryptionKey":"`+key+`"}`, want,
			map[string]string{"Authorization": auth("dsql", region), "Content-Type": "application/json"})
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	metadata := kms("CreateKey", `{}`)["KeyMetadata"].(map[string]any)
	id, arn := metadata["KeyId"].(string), metadata["Arn"].(string)
	for _, supplied := range []string{id, arn} {
		enc, _ := create("us-east-1", supplied, 200)["encryptionDetails"].(map[string]any)
		if enc["encryptionType"] != "CUSTOMER_MANAGED_KMS_KEY" || enc["kmsKeyArn"] != arn || enc["encryptionStatus"] != "ENABLED" {
			t.Fatalf("a native key given as %s: %v", supplied, enc)
		}
	}
	create("us-west-2", id, 400)
	create("us-east-1", "1234abcd-12ab-44cd-96ef-1234567890ab", 400)
	kms("DisableKey", `{"KeyId":"`+id+`"}`)
	if refused := create("us-east-1", id, 400); refused["reason"] != "fieldValidationFailed" {
		t.Fatalf("a disabled key is refused with the modeled reason: %v", refused)
	}
}
