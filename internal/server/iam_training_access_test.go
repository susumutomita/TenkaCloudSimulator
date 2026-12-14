package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func TestIAMTrainingInventoryThroughAuthenticatedGateway(t *testing.T) {
	const operator = "local-test-operator-token-for-fixtures"
	const metadataID = "TRAINING-FIRST"
	h, closeState, err := NewWithProviders(":memory:", ProviderConfig{CloudStorage: DefaultCloudStorageConfig(), IAMTrainingKeys: []aws.IAMTrainingKeySeed{
		{UserName: "training-operator", KeyID: metadataID},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeState(); err != nil {
			t.Error(err)
		}
	})
	access, err := NewAccess(h, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, auth, action, args string, expected int, includes string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader("Version=2010-05-08&Action="+action+args))
		r.RemoteAddr = "127.0.0.1:18000"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Simulator-Service", "iam")
		if auth != "" {
			r.Header.Set("X-Simulator-Token", auth)
		}
		w := httptest.NewRecorder()
		access.ServeHTTP(w, r)
		if w.Code != expected || !strings.Contains(w.Body.String(), includes) {
			t.Fatalf("%s %s: %d %s; want %d %q", path, action, w.Code, w.Body, expected, includes)
		}
	}
	const user = "&UserName=training-operator"
	post("/", "", "ListAccessKeys", user, 401, "")
	post("/", metadataID, "ListAccessKeys", user, 401, "")
	post("/", operator, "ListUsers", "", 200, "<UserName>training-operator</UserName>")
	post("/", operator, "ListAccessKeys", user, 200, "<Status>Active</Status>")
	post("/_simulator/providers/aws/", operator, "UpdateAccessKey", user+"&AccessKeyId="+metadataID+"&Status=Inactive", 200, "UpdateAccessKeyResponse")
	post("/", operator, "ListAccessKeys", user, 200, "<Status>Inactive</Status>")
}
