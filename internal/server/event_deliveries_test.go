package server

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// The delivery listing is an operator-only, read-only view of one Region.
func TestEventDeliveryListingIsOperatorOnlyAndReadOnly(t *testing.T) {
	owner, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "state.db"), "e")
	defer closeOwner()
	const path = "/_simulator/v1/events/us-east-1/deliveries"
	var listed struct {
		Deliveries []any `json:"deliveries"`
	}
	if err := json.Unmarshal(owner.call("", "GET", path, "", 200), &listed); err != nil || listed.Deliveries == nil || len(listed.Deliveries) != 0 {
		t.Fatalf("empty listing %+v %v", listed, err)
	}
	owner.call("", "GET", "/_simulator/v1/events/mars-1/deliveries", "", 404)
	owner.call("", "GET", "/_simulator/v1/events/us-east-1/other", "", 404)
	owner.call("", "GET", path+"?limit=1", "", 400)
	owner.call("", "POST", path, "", 400)
	owner.call("", "DELETE", path, "", 400)
	owner.call("", "PUT", "/_simulator/v1/iam/principals/reader/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`, 200)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"reader"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	participant := owner
	participant.token = session.AccessToken
	participant.call("", "GET", path, "", 403)
}
