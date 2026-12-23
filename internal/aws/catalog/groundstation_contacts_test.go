package catalog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGroundStationContacts(t *testing.T) {
	h := newHarness(t, groundStation)
	load := func(content string) error {
		path := filepath.Join(t.TempDir(), "stations.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := LoadGroundStationData(path)
		if err == nil {
			h.engine.cfg.GroundStation = data
		}
		return err
	}
	const stations = `{"groundStations":[{"groundStationId":"gs-1","groundStationName":"Synthetic 1","region":"us-east-1"},{"groundStationId":"gs-2","groundStationName":"Synthetic 2","region":"us-east-1"}],`
	const satelliteID = "0f1e2d3c-aaaa-4bbb-8ccc-111122223333"
	satellite := func(members string) string {
		return stations + `"satellites":[{"satelliteId":"` + satelliteID + `","noradSatelliteID":99999,` + members + `}]}`
	}
	for _, refused := range []string{satellite(`"groundStations":["gs-3"]`), satellite(`"groundStations":["gs-1"],"satelliteArn":"arn:aws:groundstation::000000000000:satellite/x"`), stations + `"Satellites":[]}`} {
		if load(refused) == nil {
			t.Fatalf("loaded %s", refused)
		}
	}
	empty := h.rest("groundstation", "GET", "/satellite", nil)
	if list, ok := empty.body["satellites"].([]any); empty.status != 200 || !ok || len(list) != 0 {
		t.Fatalf("without the operator's file: %s", empty.raw)
	}
	if err := load(satellite(`"groundStations":["gs-1"]`)); err != nil {
		t.Fatal(err)
	}

	satelliteArn := "arn:aws:groundstation:us-east-1:000000000000:satellite/" + satelliteID
	got := h.rest("groundstation", "GET", "/satellite/"+satelliteID, nil)
	expect(t, got, 200, "")
	if got.body["satelliteArn"] != satelliteArn || got.body["currentEphemeris"] != nil {
		t.Fatalf("satellite %s", got.raw)
	}
	listed := h.rest("groundstation", "GET", "/groundstation?satelliteId="+satelliteID, nil).body["groundStationList"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["groundStationName"] != "Synthetic 1" {
		t.Fatalf("ground stations %v", listed)
	}

	tracking := h.rest("groundstation", "POST", "/config", map[string]any{"name": "t", "configData": map[string]any{"trackingConfig": map[string]any{"autotrack": "PREFERRED"}}})
	profile := h.rest("groundstation", "POST", "/missionprofile", map[string]any{"name": "p", "minimumViableContactDurationSeconds": 60,
		"trackingConfigArn": tracking.body["configArn"], "dataflowEdges": []any{}})
	expect(t, profile, 200, "")
	reserve := func(station string, in, length time.Duration) reply {
		start := h.now.Add(in)
		return h.rest("groundstation", "POST", "/contact", map[string]any{"groundStation": station, "satelliteArn": satelliteArn, "startTime": start.Unix(), "endTime": start.Add(length).Unix(),
			"missionProfileArn": "arn:aws:groundstation:us-east-1:000000000000:mission-profile/" + str(profile.body["missionProfileId"])})
	}
	expect(t, reserve("Synthetic 2", time.Hour, 10*time.Minute), 431, "InvalidParameterException")
	expect(t, reserve("Synthetic 3", time.Hour, 10*time.Minute), 434, "ResourceNotFoundException")
	expect(t, reserve("Synthetic 1", 8*24*time.Hour, 10*time.Minute), 431, "InvalidParameterException")
	expect(t, reserve("Synthetic 1", time.Hour, 21*time.Minute), 431, "InvalidParameterException")
	first, second := reserve("Synthetic 1", time.Hour, 10*time.Minute), reserve("Synthetic 1", 2*time.Hour, 10*time.Minute)
	expect(t, first, 200, "")
	expect(t, second, 200, "")
	if !slices.Contains(h.policy.calls, "simulator-admin groundstation:ReserveContact *") {
		t.Fatalf("authorization %v", h.policy.calls)
	}
	path, failing := "/contact/"+str(first.body["contactId"]), "/contact/"+str(second.body["contactId"])
	contacts := func(status string) int {
		r := h.rest("groundstation", "POST", "/contacts", map[string]any{"statusList": []any{status}, "startTime": h.now.Add(-3 * time.Hour).Unix(), "endTime": h.now.Add(3 * time.Hour).Unix()})
		expect(t, r, 200, "")
		return len(r.body["contactList"].([]any))
	}
	if contacts("SCHEDULED") != 2 || contacts("CANCELLED") != 0 {
		t.Fatal("the reservations are not listed as SCHEDULED")
	}
	expect(t, h.rest("groundstation", "POST", "/contacts", map[string]any{"statusList": []any{"AVAILABLE"}, "startTime": 0, "endTime": 1}), 431, "InvalidParameterException")

	h.policy.deny["groundstation:CancelContact arn:aws:groundstation:us-east-1:000000000000:contact/"+str(first.body["contactId"])] = true
	expect(t, h.rest("groundstation", "DELETE", path, nil), 403, "AccessDeniedException")
	clear(h.policy.deny)
	expect(t, h.rest("groundstation", "DELETE", path, nil), 200, "")
	if got := h.rest("groundstation", "GET", path, nil); got.body["contactStatus"] != "CANCELLED" || got.body["region"] != "us-east-1" {
		t.Fatalf("cancelled contact %s", got.raw)
	}
	// A contact that reaches its time failed: nothing claims a pass.
	h.now = h.now.Add(2 * time.Hour)
	if got := h.rest("groundstation", "GET", failing, nil); got.body["contactStatus"] != "AWS_FAILED" || got.body["errorMessage"] != gsNoAntenna {
		t.Fatalf("contact at its start time %s", got.raw)
	}
	if contacts("AWS_FAILED") != 1 || contacts("SCHEDULED") != 0 || contacts("CANCELLED") != 1 {
		t.Fatal("the list does not show the contacts as they are now")
	}
	expect(t, h.rest("groundstation", "DELETE", failing, nil), 431, "InvalidParameterException")
}
