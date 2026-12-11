package server

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// Amazon Location runs through the server with the real policy authority:
// a participant's geofence evaluation records an event that only the team
// operator can list, and an explicit deny stops the participant's write.
func TestLocationEventListingIsOperatorOnlyAndRecordsParticipantEvaluations(t *testing.T) {
	owner, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "state.db"), "l")
	defer closeOwner()
	const path = "/_simulator/v1/location/us-east-1/events"
	var listed struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(owner.call("", "GET", path, "", 200), &listed); err != nil || listed.Events == nil || len(listed.Events) != 0 {
		t.Fatalf("empty listing %+v %v", listed, err)
	}
	owner.call("", "GET", "/_simulator/v1/location/mars-1/events", "", 404)
	owner.call("", "GET", "/_simulator/v1/location/us-east-1/other", "", 404)
	owner.call("", "GET", path+"?limit=1", "", 400)
	owner.call("", "POST", path, "", 400)
	owner.call("geo", "POST", "/geofencing/v0/collections", `{"CollectionName":"fences"}`, 200)
	owner.call("", "PUT", "/_simulator/v1/iam/principals/reader/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},{"Effect":"Deny","Action":"geo:PutGeofence","Resource":"*"}]}`, 200)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"reader"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	participant := owner
	participant.token = session.AccessToken
	fence := `{"Geometry":{"Polygon":[[[0,0],[1,0],[1,1],[0,1],[0,0]]]}}`
	participant.call("geo", "PUT", "/geofencing/v0/collections/fences/geofences/zone", fence, 403)
	owner.call("geo", "PUT", "/geofencing/v0/collections/fences/geofences/zone", fence, 200)
	participant.call("geo", "POST", "/geofencing/v0/collections/fences/positions", `{"DevicePositionUpdates":[{"DeviceId":"car","SampleTime":"2026-11-06T12:00:00Z","Position":[0.5,0.5]}]}`, 200)
	participant.call("", "GET", path, "", 403)
	if err := json.Unmarshal(owner.call("", "GET", path, "", 200), &listed); err != nil || len(listed.Events) != 1 {
		t.Fatalf("listing %+v %v", listed, err)
	}
	if detail, _ := listed.Events[0]["detail"].(map[string]any); detail["EventType"] != "ENTER" || detail["GeofenceId"] != "zone" || listed.Events[0]["detail-type"] != "Location Geofence Event" {
		t.Fatalf("event %v", listed.Events[0])
	}
}
