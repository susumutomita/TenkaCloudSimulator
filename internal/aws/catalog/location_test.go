package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// locIn sends one Amazon Location REST request signed for region.
func (h *harness) locIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "geo", region)
	return h.do(req)
}

func (h *harness) loc(method, path string, input any) reply {
	h.t.Helper()
	return h.locIn("us-east-1", method, path, input)
}

func newLocationHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, location)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

// square is a counter-clockwise square ring of half-width d around (lon, lat).
func square(lon, lat, d float64) []any {
	return []any{[]any{lon - d, lat - d}, []any{lon + d, lat - d}, []any{lon + d, lat + d}, []any{lon - d, lat + d}, []any{lon - d, lat - d}}
}

func reverseRing(ring []any) []any {
	out := make([]any, len(ring))
	for i := range ring {
		out[i] = ring[len(ring)-1-i]
	}
	return out
}

func polygonGeometry(rings ...[]any) map[string]any {
	items := make([]any, len(rings))
	for i, r := range rings {
		items[i] = r
	}
	return map[string]any{"Polygon": items}
}

func (h *harness) locCollection(name string) string {
	h.t.Helper()
	expect(h.t, h.loc("POST", "/geofencing/v0/collections", map[string]any{"CollectionName": name}), 200, "")
	return "arn:aws:geo:us-east-1:000000000000:geofence-collection/" + name
}

func (h *harness) locTracker(name, filtering string) string {
	h.t.Helper()
	input := map[string]any{"TrackerName": name}
	if filtering != "" {
		input["PositionFiltering"] = filtering
	}
	expect(h.t, h.loc("POST", "/tracking/v0/trackers", input), 200, "")
	return "arn:aws:geo:us-east-1:000000000000:tracker/" + name
}

func (h *harness) locPut(collection, id string, geometry map[string]any) reply {
	h.t.Helper()
	return h.loc("PUT", "/geofencing/v0/collections/"+collection+"/geofences/"+id, map[string]any{"Geometry": geometry})
}

func locSample(device string, at time.Time, lon, lat float64) map[string]any {
	return map[string]any{"DeviceId": device, "SampleTime": at.Format(time.RFC3339Nano), "Position": []any{lon, lat}}
}

func (h *harness) locUpdate(tracker string, updates ...map[string]any) reply {
	h.t.Helper()
	items := make([]any, len(updates))
	for i, u := range updates {
		items[i] = u
	}
	return h.loc("POST", "/tracking/v0/trackers/"+tracker+"/positions", map[string]any{"Updates": items})
}

// locEvents returns the kept local events of a Region, oldest first.
func (h *harness) locEvents(region string) []map[string]any {
	h.t.Helper()
	raw, err := h.engine.LocationEvents(h.t.Context(), region)
	if err != nil {
		h.t.Fatal(err)
	}
	out := make([]map[string]any, len(raw))
	for i, item := range raw {
		var event map[string]any
		if err := json.Unmarshal(item, &event); err != nil {
			h.t.Fatal(err)
		}
		out[len(raw)-1-i] = event
	}
	return out
}

func eventSummary(events []map[string]any) string {
	var parts []string
	for _, e := range events {
		detail := e["detail"].(map[string]any)
		parts = append(parts, fmt.Sprint(detail["EventType"], ":", detail["DeviceId"], ":", detail["GeofenceId"]))
	}
	return strings.Join(parts, ",")
}

func (h *harness) locRows(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestLocationGeofenceLifecycleOverHTTP(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	put := h.locPut("fences", "depot", polygonGeometry(square(139.7, 35.6, 0.01)))
	expect(t, put, 200, "")
	if put.body["GeofenceId"] != "depot" || put.body["CreateTime"] != "2026-11-06T12:00:00.123Z" || put.body["UpdateTime"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("put %v", put.body)
	}
	h.now = h.now.Add(time.Minute)
	circle := map[string]any{"Circle": map[string]any{"Center": []any{139.8, 35.7}, "Radius": 500.5}}
	again := h.loc("PUT", "/geofencing/v0/collections/fences/geofences/depot", map[string]any{"Geometry": circle, "GeofenceProperties": map[string]any{"kind": "dock"}})
	expect(t, again, 200, "")
	if again.body["CreateTime"] != "2026-11-06T12:00:00.123Z" || again.body["UpdateTime"] != "2026-11-06T12:01:00.123Z" {
		t.Fatalf("replace %v", again.body)
	}
	got := h.loc("GET", "/geofencing/v0/collections/fences/geofences/depot", nil)
	expect(t, got, 200, "")
	if got.body["Status"] != "ACTIVE" || got.body["GeofenceProperties"].(map[string]any)["kind"] != "dock" ||
		got.body["Geometry"].(map[string]any)["Circle"].(map[string]any)["Radius"] != json.Number("500.5") {
		t.Fatalf("get %v", got.body)
	}
	batch := h.loc("POST", "/geofencing/v0/collections/fences/put-geofences", map[string]any{"Entries": []any{
		map[string]any{"GeofenceId": "a", "Geometry": polygonGeometry(square(0, 0, 1))},
		map[string]any{"GeofenceId": "bad", "Geometry": polygonGeometry(reverseRing(square(0, 0, 1)))},
	}})
	expect(t, batch, 200, "")
	if len(batch.body["Successes"].([]any)) != 1 || len(batch.body["Errors"].([]any)) != 1 ||
		batch.body["Errors"].([]any)[0].(map[string]any)["Error"].(map[string]any)["Code"] != "ValidationError" {
		t.Fatalf("batch %v", batch.body)
	}
	described := h.loc("GET", "/geofencing/v0/collections/fences", nil)
	if described.body["GeofenceCount"] != json.Number("2") {
		t.Fatalf("describe %v", described.body)
	}
	first := h.loc("POST", "/geofencing/v0/collections/fences/list-geofences", map[string]any{"MaxResults": 1})
	expect(t, first, 200, "")
	token, _ := first.body["NextToken"].(string)
	if len(first.body["Entries"].([]any)) != 1 || token == "" {
		t.Fatalf("first page %v", first.body)
	}
	second := h.loc("POST", "/geofencing/v0/collections/fences/list-geofences", map[string]any{"MaxResults": 1, "NextToken": token})
	if entries := second.body["Entries"].([]any); len(entries) != 1 || entries[0].(map[string]any)["GeofenceId"] != "depot" || second.body["NextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	deleted := h.loc("POST", "/geofencing/v0/collections/fences/delete-geofences", map[string]any{"GeofenceIds": []any{"a", "ghost"}})
	expect(t, deleted, 200, "")
	if errs := deleted.body["Errors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["GeofenceId"] != "ghost" {
		t.Fatalf("delete %v", deleted.body)
	}
	expect(t, h.loc("GET", "/geofencing/v0/collections/fences/geofences/a", nil), 404, "ResourceNotFoundException")
	expect(t, h.loc("DELETE", "/geofencing/v0/collections/fences", nil), 200, "")
	if n := h.locRows("aws_location_geofences"); n != 0 {
		t.Fatalf("collection delete left %d geofences", n)
	}
	_ = url.PathEscape
}

func TestLocationTrackerEvaluatesLinkedCollections(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	tracker := h.locTracker("fleet", "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(10, 10, 1))), 200, "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	start := h.now
	expect(t, h.locUpdate("fleet", locSample("car", start, 0, 0)), 200, "")
	h.now = h.now.Add(time.Minute)
	expect(t, h.locUpdate("fleet", locSample("car", start.Add(time.Minute), 10, 10)), 200, "")
	h.now = h.now.Add(time.Minute)
	expect(t, h.locUpdate("fleet", locSample("car", start.Add(2*time.Minute-time.Second), 20, 20)), 200, "")
	events := h.locEvents("us-east-1")
	if got := eventSummary(events); got != "ENTER:car:zone,EXIT:car:zone" {
		t.Fatalf("events %s", got)
	}
	if res := events[0]["resources"].([]any); len(res) != 2 || res[0] != collection || res[1] != tracker {
		t.Fatalf("resources %v", res)
	}
	latest := h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil)
	expect(t, latest, 200, "")
	if p := latest.body["Position"].([]any); p[0] != json.Number("20") || latest.body["ReceivedTime"] != "2026-11-06T12:02:00.123Z" {
		t.Fatalf("latest %v", latest.body)
	}
	history := h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", map[string]any{"MaxResults": 2})
	if len(history.body["DevicePositions"].([]any)) != 2 || history.body["NextToken"] == nil {
		t.Fatalf("history %v", history.body)
	}
	list := h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{})
	if len(list.body["Entries"].([]any)) != 1 {
		t.Fatalf("list %v", list.body)
	}
	consumers := h.loc("POST", "/tracking/v0/trackers/fleet/list-consumers", map[string]any{})
	if c := consumers.body["ConsumerArns"].([]any); len(c) != 1 || c[0] != collection {
		t.Fatalf("consumers %v", consumers.body)
	}
	expect(t, h.loc("DELETE", "/tracking/v0/trackers/fleet/consumers/"+url.PathEscape(collection), nil), 200, "")
	// ListDevicePositions models no ResourceNotFoundException: a missing tracker is a validation error.
	expect(t, h.loc("POST", "/tracking/v0/trackers/missing/list-positions", map[string]any{}), 400, "ValidationException")
}
