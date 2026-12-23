package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) locImplicit(action string) {
	h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
		if a == action {
			return "implicit-deny", nil
		}
		return h.policy.authorize(ctx, principal, a, resource)
	}
}

// locState is a digest of every Location table, for no-side-effect checks.
func (h *harness) locState() string {
	h.t.Helper()
	var parts []string
	for _, query := range []string{
		"SELECT group_concat(arn||generation||tags, ';') FROM (SELECT * FROM aws_catalog_resources ORDER BY arn)",
		"SELECT group_concat(collection||id||geometry||properties||updated, ';') FROM (SELECT * FROM aws_location_geofences ORDER BY collection, id)",
		"SELECT group_concat(tracker||device||sample||position, ';') FROM (SELECT * FROM aws_location_positions ORDER BY seq)",
		"SELECT group_concat(tracker||collection, ';') FROM (SELECT * FROM aws_location_consumers ORDER BY tracker, collection)",
		"SELECT group_concat(collection||device||geofences||updated, ';') FROM (SELECT * FROM aws_location_inside ORDER BY collection, device)",
		"SELECT count(*) FROM aws_location_events",
	} {
		var value any
		if err := h.db.QueryRow(query).Scan(&value); err != nil {
			h.t.Fatal(err)
		}
		parts = append(parts, fmt.Sprint(value))
	}
	return strings.Join(parts, "|")
}

// Each hand-written geometry rule refuses exactly the input it names.
func TestLocationGeofenceGeometryRulesRefuseInvalidShapes(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	outer := square(0, 0, 10)
	hole := reverseRing(square(0, 0, 1))
	spike := []any{[]any{0.0, 0.0}, []any{2.0, 0.0}, []any{1.0, 0.0}, []any{1.0, 1.0}, []any{0.0, 0.0}}
	bowtie := []any{[]any{0.0, 0.0}, []any{2.0, 2.0}, []any{2.0, 0.0}, []any{0.0, 2.0}, []any{0.0, 0.0}}
	many := []any{}
	for i := range 1000 {
		angle := float64(i) / 1000 * 2 * 3.141592653589793
		many = append(many, []any{10 * cosApprox(angle), 10 * sinApprox(angle)})
	}
	many = append(many, many[0])
	cases := []struct {
		name     string
		geometry map[string]any
		message  string
	}{
		{"none", map[string]any{}, "exactly one of"},
		{"two", map[string]any{"Polygon": []any{outer}, "Circle": map[string]any{"Center": []any{0.0, 0.0}, "Radius": 5.0}}, "exactly one of"},
		{"geobuf", map[string]any{"Geobuf": "AAAA"}, "does not decode Geobuf"},
		{"open ring", polygonGeometry([]any{[]any{0.0, 0.0}, []any{1.0, 0.0}, []any{1.0, 1.0}, []any{0.0, 1.0}}), "close the ring"},
		{"clockwise exterior", polygonGeometry(reverseRing(outer)), "counter-clockwise"},
		{"counter-clockwise hole", polygonGeometry(outer, square(0, 0, 1)), "clockwise sequence"},
		{"repeated vertex", polygonGeometry([]any{[]any{0.0, 0.0}, []any{1.0, 0.0}, []any{1.0, 0.0}, []any{1.0, 1.0}, []any{0.0, 0.0}}), "repeats vertex"},
		{"spike", polygonGeometry(spike), "intersect itself"},
		{"bowtie", polygonGeometry(bowtie), "counter-clockwise"},
		{"self crossing", polygonGeometry([]any{[]any{0.0, 0.0}, []any{4.0, 0.0}, []any{4.0, 4.0}, []any{2.0, -1.0}, []any{0.0, 4.0}, []any{0.0, 0.0}}), "intersect itself"},
		{"touching rings", polygonGeometry(outer, reverseRing(square(9, 0, 1))), "touch or cross"},
		{"hole outside", polygonGeometry(square(0, 0, 1), reverseRing(square(5, 5, 1))), "contained within the exterior"},
		{"nested holes", polygonGeometry(outer, reverseRing(square(0, 0, 4)), reverseRing(square(0, 0, 1))), "contain other interior"},
		{"longitude", polygonGeometry(square(180, 0, 1)), "longitude between"},
		{"latitude", polygonGeometry(square(0, 90, 1)), "latitude between"},
		{"vertices", map[string]any{"Polygon": []any{many}}, "1,000 vertices"},
		{"radius zero", map[string]any{"Circle": map[string]any{"Center": []any{0.0, 0.0}, "Radius": 0.0}}, "greater than zero"},
		{"radius large", map[string]any{"Circle": map[string]any{"Center": []any{0.0, 0.0}, "Radius": 100000.5}}, "100,000"},
		{"center", map[string]any{"Circle": map[string]any{"Center": []any{0.0, 91.0}, "Radius": 5.0}}, "latitude between"},
		{"multi vertices", map[string]any{"MultiPolygon": []any{[]any{many[:600:600]}, []any{many[600:]}}}, "close the ring"},
		{"multi crossings", map[string]any{"MultiPolygon": []any{[]any{comb()}, []any{bar()}}}, "no more than 5 edges"},
	}
	before := h.locState()
	for _, c := range cases {
		r := h.locPut("fences", "g", c.geometry)
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, c.message) {
			t.Fatalf("%s: %d %s", c.name, r.status, r.raw)
		}
	}
	if h.locState() != before {
		t.Fatal("a refused geofence was stored")
	}
	// The limits themselves are accepted.
	expect(t, h.locPut("fences", "max", map[string]any{"Circle": map[string]any{"Center": []any{-180.0, -90.0}, "Radius": 100000.0}}), 200, "")
	expect(t, h.locPut("fences", "holed", polygonGeometry(outer, hole)), 200, "")
	exact := append([]any{}, many[:999]...)
	exact = append(exact, many[0])
	expect(t, h.locPut("fences", "exact", map[string]any{"Polygon": []any{exact}}), 200, "")
	expect(t, h.locPut("fences", "multi", map[string]any{"MultiPolygon": []any{[]any{square(0, 0, 1)}, []any{square(5, 5, 1)}}}), 200, "")
}

// comb is a counter-clockwise polygon with six teeth whose twelve vertical
// edges all cross the line y=1.
func comb() []any {
	ring := []any{[]any{0.0, 0.0}, []any{12.0, 0.0}}
	for x := 12.0; x > 0; x -= 2 {
		ring = append(ring, []any{x, 2.0}, []any{x - 1, 2.0}, []any{x - 1, 0.5}, []any{x - 2, 0.5})
	}
	return append(ring, []any{0.0, 0.0})
}

// bar is a thin rectangle along y=1 whose bottom edge crosses every tooth of comb.
func bar() []any {
	return []any{[]any{-1.0, 1.0}, []any{13.0, 1.0}, []any{13.0, 1.5}, []any{-1.0, 1.5}, []any{-1.0, 1.0}}
}

func cosApprox(x float64) float64 { return sinApprox(x + 3.141592653589793/2) }

func sinApprox(x float64) float64 {
	// Taylor series after range reduction; exact enough for test vertices.
	for x > 3.141592653589793 {
		x -= 2 * 3.141592653589793
	}
	for x < -3.141592653589793 {
		x += 2 * 3.141592653589793
	}
	term, sum := x, x
	for n := 1; n < 12; n++ {
		term *= -x * x / float64((2*n)*(2*n+1))
		sum += term
	}
	return sum
}

func TestLocationGeometryContainmentRules(t *testing.T) {
	holed, err := locationGeometry(polygonGeometry(square(0, 0, 10), reverseRing(square(0, 0, 1))), "g")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		p    locPoint
		want bool
	}{{locPoint{5, 5}, true}, {locPoint{0, 0}, false}, {locPoint{10, 0}, true}, {locPoint{1, 0}, true}, {locPoint{11, 0}, false}} {
		if got := holed.covers(c.p); got != c.want {
			t.Fatalf("polygon covers %v = %v", c.p, got)
		}
	}
	circle, err := locationGeometry(map[string]any{"Circle": map[string]any{"Center": []any{0.0, 0.0}, "Radius": 1000.0}}, "g")
	if err != nil {
		t.Fatal(err)
	}
	// 0.0089 degrees of latitude is about 990 m; 0.0091 is about 1012 m.
	if !circle.covers(locPoint{0, 0.0089}) || circle.covers(locPoint{0, 0.0091}) {
		t.Fatal("circle containment does not follow the great-circle distance")
	}
	multi, err := locationGeometry(map[string]any{"MultiPolygon": []any{[]any{square(0, 0, 1)}, []any{square(5, 5, 1)}}}, "g")
	if err != nil || !multi.covers(locPoint{5, 5}) || multi.covers(locPoint{3, 3}) {
		t.Fatalf("multipolygon %v", err)
	}
	if d := haversine(locPoint{0, 0}, locPoint{0, 1}); d < 111194 || d > 111196 {
		t.Fatalf("haversine %f", d)
	}
}

func TestLocationPositionFilteringFollowsTheTrackerSetting(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(1, 1, 0.5))), 200, "")
	collection := "arn:aws:geo:us-east-1:000000000000:geofence-collection/fences"
	count := func(tracker string) int {
		var n int
		_ = h.db.QueryRow("SELECT count(*) FROM aws_location_positions WHERE tracker=?", "arn:aws:geo:us-east-1:000000000000:tracker/"+tracker).Scan(&n)
		return n
	}
	start := h.now
	// TimeBased: one stored position per 30 seconds, every update evaluated.
	h.locTracker("time", "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/time/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	expect(t, h.locUpdate("time", locSample("t", start, 0, 0)), 200, "")
	expect(t, h.locUpdate("time", locSample("t", start.Add(29*time.Second), 1, 1)), 200, "")
	expect(t, h.locUpdate("time", locSample("t", start.Add(-29*time.Second), 0, 0)), 200, "")
	if count("time") != 1 || eventSummary(h.locEvents("us-east-1")) != "ENTER:t:zone,EXIT:t:zone" {
		t.Fatalf("time based: %d stored, events %s", count("time"), eventSummary(h.locEvents("us-east-1")))
	}
	expect(t, h.locUpdate("time", locSample("t", start.Add(30*time.Second), 0, 0)), 200, "")
	if count("time") != 2 {
		t.Fatalf("time based after 30 s: %d", count("time"))
	}
	// DistanceBased: updates within 30 m are neither stored nor evaluated.
	h.locTracker("distance", "DistanceBased")
	expect(t, h.locUpdate("distance", locSample("d", start, 0, 0)), 200, "")
	expect(t, h.locUpdate("distance", locSample("d", start.Add(time.Second), 0, 0.00026)), 200, "") // about 29 m
	if count("distance") != 1 {
		t.Fatalf("distance based kept a 29 m move: %d", count("distance"))
	}
	expect(t, h.locUpdate("distance", locSample("d", start.Add(2*time.Second), 0, 0.00028)), 200, "") // about 31 m
	if count("distance") != 2 {
		t.Fatalf("distance based dropped a 31 m move: %d", count("distance"))
	}
	// AccuracyBased: the move must reach the sum of both horizontal accuracies.
	h.locTracker("accuracy", "AccuracyBased")
	first := locSample("a", start, 0, 0)
	first["Accuracy"] = map[string]any{"Horizontal": 5.0}
	expect(t, h.locUpdate("accuracy", first), 200, "")
	near := locSample("a", start.Add(time.Second), 0, 0.00012) // about 13 m
	near["Accuracy"] = map[string]any{"Horizontal": 10.0}
	expect(t, h.locUpdate("accuracy", near), 200, "")
	if count("accuracy") != 1 {
		t.Fatalf("accuracy based kept a move inside 15 m: %d", count("accuracy"))
	}
	far := locSample("a", start.Add(2*time.Second), 0, 0.00015) // about 17 m
	far["Accuracy"] = map[string]any{"Horizontal": 10.0}
	expect(t, h.locUpdate("accuracy", far), 200, "")
	if count("accuracy") != 2 {
		t.Fatalf("accuracy based dropped a move beyond 15 m: %d", count("accuracy"))
	}
	// Without accuracy the default {"Horizontal": 0} applies: a 1 m move is kept.
	expect(t, h.locUpdate("accuracy", locSample("b", start, 0, 0)), 200, "")
	expect(t, h.locUpdate("accuracy", locSample("b", start.Add(time.Second), 0, 0.00001)), 200, "")
	if count("accuracy") != 4 {
		t.Fatalf("accuracy based default: %d", count("accuracy"))
	}
}

// Positions are retained for 30 days after receipt and membership for 30
// days after the device's most recent update, evaluated on read.
func TestLocationRetentionHoldsAcrossSeveralPeriods(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	h.locTracker("fleet", "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	for period := range 3 {
		base := h.now
		expect(t, h.locUpdate("fleet", locSample("car", base, 0, 0)), 200, "")
		h.now = base.Add(30*24*time.Hour - time.Millisecond)
		expect(t, h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil), 200, "")
		h.now = base.Add(30 * 24 * time.Hour)
		expect(t, h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil), 404, "ResourceNotFoundException")
		list := h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{})
		if len(list.body["Entries"].([]any)) != 0 {
			t.Fatalf("period %d: expired position listed", period)
		}
		h.now = h.now.Add(time.Hour)
		want := strings.TrimSuffix(strings.Repeat("ENTER:car:zone,", period+1), ",")
		if got := eventSummary(h.locEvents("us-east-1")); got != want {
			t.Fatalf("period %d: membership did not expire: %s", period, got)
		}
	}
	// Within the window the device stays inside and no second ENTER is sent.
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 0, 0)), 200, "")
	h.now = h.now.Add(29 * 24 * time.Hour)
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 0, 0.1)), 200, "")
	if got := eventSummary(h.locEvents("us-east-1")); strings.Count(got, "ENTER") != 4 {
		t.Fatalf("membership inside the window: %s", got)
	}
	// Expired rows are pruned by the next write of the same tracker.
	if n := h.locRows("aws_location_positions"); n != 2 {
		t.Fatalf("retained %d positions", n)
	}
}

func TestLocationBatchEvaluateGeofencesTracksMembershipWithoutTracker(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	properties := map[string]any{"Geometry": polygonGeometry(square(0, 0, 1)), "GeofenceProperties": map[string]any{"type": "dock"}}
	expect(t, h.loc("PUT", "/geofencing/v0/collections/fences/geofences/dock", properties), 200, "")
	expect(t, h.locPut("fences", "yard", map[string]any{"Circle": map[string]any{"Center": []any{0.0, 0.0}, "Radius": 50000.0}}), 200, "")
	evaluate := func(device string, lon, lat float64) reply {
		u := locSample(device, h.now, lon, lat)
		u["PositionProperties"] = map[string]any{"v": "truck"}
		u["Accuracy"] = map[string]any{"Horizontal": 3.5}
		return h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{u}})
	}
	r := evaluate("bike", 0.1, 0.1)
	expect(t, r, 200, "")
	if errs := r.body["Errors"].([]any); len(errs) != 0 {
		t.Fatalf("errors %v", errs)
	}
	expect(t, evaluate("bike", 0.5, 0.5), 200, "")
	expect(t, evaluate("bike", 2, 2), 200, "")
	events := h.locEvents("us-east-1")
	if got := eventSummary(events); got != "ENTER:bike:dock,ENTER:bike:yard,EXIT:bike:yard,EXIT:bike:dock" {
		t.Fatalf("events %s", got)
	}
	first := events[0]
	detail := first["detail"].(map[string]any)
	if first["detail-type"] != "Location Geofence Event" || first["source"] != "aws.geo" || first["region"] != "us-east-1" || first["account"] != "000000000000" ||
		len(first["resources"].([]any)) != 1 || first["resources"].([]any)[0] != collection || first["time"] != "2026-11-06T12:00:00Z" ||
		detail["SampleTime"] != "2026-11-06T12:00:00.123Z" || detail["GeofenceProperties"].(map[string]any)["type"] != "dock" ||
		detail["PositionProperties"].(map[string]any)["v"] != "truck" || detail["Accuracy"].(map[string]any)["Horizontal"] != 3.5 {
		t.Fatalf("event %v", first)
	}
	// A geofence deleted while the device is inside is forgotten without an EXIT.
	expect(t, evaluate("bike", 0, 0), 200, "")
	expect(t, h.loc("POST", "/geofencing/v0/collections/fences/delete-geofences", map[string]any{"GeofenceIds": []any{"dock"}}), 200, "")
	expect(t, evaluate("bike", 5, 5), 200, "")
	if got := eventSummary(h.locEvents("us-east-1")); !strings.HasSuffix(got, "ENTER:bike:dock,ENTER:bike:yard,EXIT:bike:yard") {
		t.Fatalf("deleted geofence: %s", got)
	}
	// A position outside the WGS 84 range is a per-entry error with no effect.
	before := h.locState()
	bad := evaluate("bike", 200, 0)
	expect(t, bad, 200, "")
	if errs := bad.body["Errors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["Error"].(map[string]any)["Code"] != "ValidationError" || errs[0].(map[string]any)["SampleTime"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("bad position %v", bad.body)
	}
	if h.locState() != before {
		t.Fatal("a refused evaluation changed state")
	}
	expect(t, h.loc("POST", "/geofencing/v0/collections/ghost/positions", map[string]any{"DevicePositionUpdates": []any{locSample("x", h.now, 0, 0)}}), 404, "ResourceNotFoundException")
}

func TestLocationTrackerConsumersFollowTheDocumentedRules(t *testing.T) {
	h := newLocationHarness(t)
	h.locTracker("fleet", "")
	var arns []string
	for i := range 6 {
		arns = append(arns, h.locCollection(fmt.Sprintf("c%d", i)))
	}
	associate := func(arn string) reply {
		return h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": arn})
	}
	for _, arn := range arns[:5] {
		expect(t, associate(arn), 200, "")
	}
	expect(t, associate(arns[0]), 409, "ConflictException")
	expect(t, associate(arns[5]), 402, "ServiceQuotaExceededException")
	expect(t, associate("arn:aws:geo:us-east-1:111111111111:geofence-collection/c0"), 400, "ValidationException")
	expect(t, associate("arn:aws:geo:ap-northeast-1:000000000000:geofence-collection/c0"), 400, "ValidationException")
	expect(t, associate("arn:aws:geo:us-east-1:000000000000:tracker/fleet"), 400, "ValidationException")
	expect(t, associate("arn:aws:geo:us-east-1:000000000000:geofence-collection/has space"), 400, "ValidationException")
	expect(t, h.loc("POST", "/tracking/v0/trackers/ghost/consumers", map[string]any{"ConsumerArn": arns[0]}), 404, "ResourceNotFoundException")
	expect(t, h.loc("DELETE", "/tracking/v0/trackers/fleet/consumers/"+url.PathEscape(arns[5]), nil), 404, "ResourceNotFoundException")
	// Paging: first page tokenless, then each token at the next page.
	seen := []string{}
	token := ""
	for page := 0; page < 5; page++ {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := h.loc("POST", "/tracking/v0/trackers/fleet/list-consumers", input)
		expect(t, r, 200, "")
		for _, arn := range r.body["ConsumerArns"].([]any) {
			seen = append(seen, arn.(string))
		}
		token, _ = r.body["NextToken"].(string)
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join(arns[:5], ",") {
		t.Fatalf("paged consumers %v", seen)
	}
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/list-consumers", map[string]any{"NextToken": "bm90LWEtdG9rZW4"}), 400, "ValidationException")
	// Deleting a collection removes its association; a full tracker accepts another.
	expect(t, h.loc("DELETE", "/geofencing/v0/collections/c0", nil), 200, "")
	expect(t, associate(arns[5]), 200, "")
	expect(t, associate("arn:aws:geo:us-east-1:000000000000:geofence-collection/ghost"), 404, "ResourceNotFoundException")
	expect(t, h.loc("DELETE", "/tracking/v0/trackers/fleet", nil), 200, "")
	if n := h.locRows("aws_location_consumers"); n != 0 {
		t.Fatalf("tracker delete left %d consumers", n)
	}
}

func TestLocationNativeOperationsCheckTheirDocumentedActionFirst(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	h.locTracker("fleet", "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 0, 0)), 200, "")
	tracker := "arn:aws:geo:us-east-1:000000000000:tracker/fleet"
	update := map[string]any{"Updates": []any{locSample("car", h.now.Add(time.Hour), 5, 5)}}
	expect(t, h.loc("POST", "/places/v0/indexes", map[string]any{"IndexName": "map", "DataSource": "Here"}), 200, "")
	if err := h.locPlaces(`{"places": [{"place": {"Label": "Paris, France", "Geometry": {"Point": [2.35, 48.85]}}}]}`); err != nil {
		t.Fatal(err)
	}
	index, search, text := "arn:aws:geo:us-east-1:000000000000:place-index/map", "/places/v0/indexes/map/search/", map[string]any{"Text": "Paris"}
	place := h.loc("POST", search+"suggestions", text).body["Results"].([]any)[0].(map[string]any)["PlaceId"].(string)
	calls := []struct {
		action, method, path, resource string
		body                           any
	}{
		{"PutGeofence", "PUT", "/geofencing/v0/collections/fences/geofences/new", collection, map[string]any{"Geometry": polygonGeometry(square(3, 3, 1))}},
		{"BatchPutGeofence", "POST", "/geofencing/v0/collections/fences/put-geofences", collection, map[string]any{"Entries": []any{map[string]any{"GeofenceId": "n", "Geometry": polygonGeometry(square(3, 3, 1))}}}},
		{"GetGeofence", "GET", "/geofencing/v0/collections/fences/geofences/zone", collection, nil},
		{"ListGeofences", "POST", "/geofencing/v0/collections/fences/list-geofences", collection, map[string]any{}},
		{"BatchDeleteGeofence", "POST", "/geofencing/v0/collections/fences/delete-geofences", collection, map[string]any{"GeofenceIds": []any{"zone"}}},
		{"BatchEvaluateGeofences", "POST", "/geofencing/v0/collections/fences/positions", collection, map[string]any{"DevicePositionUpdates": []any{locSample("x", h.now, 5, 5)}}},
		{"DescribeGeofenceCollection", "GET", "/geofencing/v0/collections/fences", collection, nil},
		{"BatchUpdateDevicePosition", "POST", "/tracking/v0/trackers/fleet/positions", tracker, update},
		{"GetDevicePosition", "GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", tracker, nil},
		{"BatchGetDevicePosition", "POST", "/tracking/v0/trackers/fleet/get-positions", tracker, map[string]any{"DeviceIds": []any{"car"}}},
		{"GetDevicePositionHistory", "POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", tracker, map[string]any{}},
		{"ListDevicePositions", "POST", "/tracking/v0/trackers/fleet/list-positions", tracker, map[string]any{}},
		{"BatchDeleteDevicePositionHistory", "POST", "/tracking/v0/trackers/fleet/delete-positions", tracker, map[string]any{"DeviceIds": []any{"car"}}},
		{"DisassociateTrackerConsumer", "DELETE", "/tracking/v0/trackers/fleet/consumers/" + url.PathEscape(collection), tracker, nil},
		{"AssociateTrackerConsumer", "POST", "/tracking/v0/trackers/fleet/consumers", tracker, map[string]any{"ConsumerArn": collection}},
		{"ListTrackerConsumers", "POST", "/tracking/v0/trackers/fleet/list-consumers", tracker, map[string]any{}},
		{"SearchPlaceIndexForText", "POST", search + "text", index, text},
		{"SearchPlaceIndexForSuggestions", "POST", search + "suggestions", index, text},
		{"SearchPlaceIndexForPosition", "POST", search + "position", index, map[string]any{"Position": []any{2.0, 48.0}}},
		{"GetPlace", "GET", "/places/v0/indexes/map/places/" + url.PathEscape(place), index, nil},
	}
	seen := map[string]bool{}
	for _, c := range calls {
		seen[c.action] = true
		before := h.locState()
		action := "geo:" + c.action
		for _, decision := range []string{"explicit", "implicit"} {
			h.policy.calls = nil
			if decision == "explicit" {
				h.policy.deny[action] = true
			} else {
				h.locImplicit(action)
			}
			r := h.loc(c.method, c.path, c.body)
			delete(h.policy.deny, action)
			h.engine.cfg.Authorize = h.policy.authorize
			if r.status != 403 || r.code() != "AccessDeniedException" || h.locState() != before {
				t.Fatalf("%s %s: %d %s", decision, c.action, r.status, r.raw)
			}
			if decision == "explicit" && (len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+action+" "+c.resource) {
				t.Fatalf("%s checked %v", c.action, h.policy.calls)
			}
		}
		// Allowed, the same call checks exactly its own action.
		h.policy.calls = nil
		if r := h.loc(c.method, c.path, c.body); r.status != 200 {
			t.Fatalf("allowed %s: %d %s", c.action, r.status, r.raw)
		}
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin "+action+" "+c.resource {
			t.Fatalf("allowed %s checked %v", c.action, h.policy.calls)
		}
	}
	for _, op := range location.Ops {
		if op.Handle != nil && !seen[op.Name] {
			t.Fatalf("%s is not covered", op.Name)
		}
	}
}

// Authorization precedes every lookup: a denied call on a missing resource
// discloses nothing and a denied write changes nothing.
func TestLocationDeniedCallsDiscloseAndChangeNothing(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	h.locTracker("fleet", "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	before := h.locState()
	h.policy.deny["geo:GetGeofence"] = true
	expect(t, h.loc("GET", "/geofencing/v0/collections/ghost/geofences/zone", nil), 403, "AccessDeniedException")
	h.policy.deny["geo:PutGeofence"] = true
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(5, 5, 1))), 403, "AccessDeniedException")
	h.policy.deny["geo:BatchUpdateDevicePosition"] = true
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 0, 0)), 403, "AccessDeniedException")
	if h.locState() != before {
		t.Fatal("a denied call changed state")
	}
}

// Creating a Location resource with tags is also authorized as
// geo:TagResource on the new resource; without tags it is not checked.
func TestLocationCreateWithTagsRequiresTagResource(t *testing.T) {
	h := newLocationHarness(t)
	creates := []struct{ path, member, kind string }{
		{"/geofencing/v0/collections", "CollectionName", "geofence-collection"},
		{"/tracking/v0/trackers", "TrackerName", "tracker"},
		{"/maps/v0/maps", "MapName", "map"},
		{"/places/v0/indexes", "IndexName", "place-index"},
		{"/routes/v0/calculators", "CalculatorName", "route-calculator"},
	}
	body := func(member, name string, tags bool) map[string]any {
		input := map[string]any{member: name, "Configuration": map[string]any{"Style": "VectorEsriStreets"}, "DataSource": "Esri"}
		if !strings.Contains(member, "Map") {
			delete(input, "Configuration")
		}
		if member == "CollectionName" || member == "TrackerName" || member == "MapName" {
			delete(input, "DataSource")
		}
		if tags {
			input["Tags"] = map[string]any{"team": "a"}
		}
		return input
	}
	for _, c := range creates {
		arn := "arn:aws:geo:us-east-1:000000000000:" + c.kind + "/"
		h.policy.deny["geo:TagResource"] = true
		expect(t, h.loc("POST", c.path, body(c.member, "denied", true)), 403, "AccessDeniedException")
		h.locImplicit("geo:TagResource")
		expect(t, h.loc("POST", c.path, body(c.member, "implicit", true)), 403, "AccessDeniedException")
		h.engine.cfg.Authorize = h.policy.authorize
		h.policy.calls = nil
		expect(t, h.loc("POST", c.path, body(c.member, "untagged", false)), 200, "")
		for _, call := range h.policy.calls {
			if strings.Contains(call, "TagResource") {
				t.Fatalf("%s without tags checked %v", c.kind, h.policy.calls)
			}
		}
		delete(h.policy.deny, "geo:TagResource")
		h.policy.calls = nil
		expect(t, h.loc("POST", c.path, body(c.member, "tagged", true)), 200, "")
		if len(h.policy.calls) != 2 || h.policy.calls[1] != "simulator-admin geo:TagResource "+arn+"tagged" {
			t.Fatalf("%s with tags checked %v", c.kind, h.policy.calls)
		}
	}
	var n int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE name IN ('denied','implicit')").Scan(&n)
	if n != 0 {
		t.Fatalf("a create refused for its tags stored %d rows", n)
	}
}

func TestLocationResourceQuotasFollowTheQuotaPage(t *testing.T) {
	limits := map[string]int{}
	for _, r := range location.Resources {
		limits[r.Kind] = r.Limit
	}
	want := map[string]int{"map": 40, "placeIndex": 40, "routeCalculator": 40, "tracker": 500, "geofenceCollection": 1500}
	for kind, n := range want {
		if limits[kind] != n {
			t.Fatalf("%s limit %d, want %d", kind, limits[kind], n)
		}
	}
	h := newLocationHarness(t)
	for i := range 40 {
		expect(t, h.loc("POST", "/maps/v0/maps", map[string]any{"MapName": fmt.Sprintf("m%d", i), "Configuration": map[string]any{"Style": "VectorEsriStreets"}}), 200, "")
	}
	expect(t, h.loc("POST", "/maps/v0/maps", map[string]any{"MapName": "m40", "Configuration": map[string]any{"Style": "VectorEsriStreets"}}), 402, "ServiceQuotaExceededException")
}

func TestLocationStorageBoundsRefuseWithoutSideEffects(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	h.locTracker("fleet", "")
	tracker := "arn:aws:geo:us-east-1:000000000000:tracker/fleet"
	// Documented quota: 50,000 geofences per collection; a replacement is still allowed.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	geometry, _ := json.Marshal(polygonGeometry(square(0, 0, 1)))
	for i := range locationGeofencesPerCollection {
		if _, err := tx.Exec("INSERT INTO aws_location_geofences VALUES(?,?,?,?,?,?)", collection, fmt.Sprintf("g%05d", i), string(geometry), "{}", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := h.locPut("fences", "one-more", polygonGeometry(square(0, 0, 1)))
	if r.status != 400 || !strings.Contains(r.raw, "at most 50000 geofences") {
		t.Fatalf("quota %d %s", r.status, r.raw)
	}
	expect(t, h.locPut("fences", "g00000", polygonGeometry(square(1, 1, 1))), 200, "")
	batch := h.loc("POST", "/geofencing/v0/collections/fences/put-geofences", map[string]any{"Entries": []any{map[string]any{"GeofenceId": "extra", "Geometry": polygonGeometry(square(0, 0, 1))}}})
	if errs := batch.body["Errors"].([]any); len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), "50000") {
		t.Fatalf("batch quota %v", batch.body)
	}
	if _, err := h.db.Exec("DELETE FROM aws_location_geofences"); err != nil {
		t.Fatal(err)
	}
	// Simulator budget: 16 MiB of geometry and properties per team.
	big := strings.Repeat("x", 1<<20)
	if _, err := h.db.Exec("INSERT INTO aws_location_geofences VALUES(?,?,?,?,?,?)", collection, "huge", "{}", `{"pad":"`+strings.Repeat(big, 16)+`"}`, 1, 1); err != nil {
		t.Fatal(err)
	}
	r = h.locPut("fences", "small", polygonGeometry(square(0, 0, 1)))
	if r.status != 400 || !strings.Contains(r.raw, "16 MiB") {
		t.Fatalf("budget %d %s", r.status, r.raw)
	}
	if _, err := h.db.Exec("DELETE FROM aws_location_geofences"); err != nil {
		t.Fatal(err)
	}
	// Simulator budget: 10,000 retained positions per tracker. The refused
	// entry is reported and leaves no trace; the next entry is still stored.
	tx, _ = h.db.Begin()
	for i := range locationPositionsPerTracker {
		if _, err := tx.Exec("INSERT INTO aws_location_positions(tracker, device, sample, received, position, accuracy, properties) VALUES(?,?,?,?,?,?,?)",
			tracker, fmt.Sprintf("d%d", i), 1, h.now.UnixMilli(), "[0,0]", "null", "{}"); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	before := h.locState()
	full := h.locUpdate("fleet", locSample("new", h.now, 0, 0))
	if errs := full.body["Errors"].([]any); len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), "10000 positions") {
		t.Fatalf("position budget %v", full.body)
	}
	if h.locState() != before {
		t.Fatal("a refused position update changed state")
	}
	h.now = h.now.Add(30*24*time.Hour + time.Second)
	expect(t, h.locUpdate("fleet", locSample("new", h.now, 0, 0)), 200, "")
	if n := h.locRows("aws_location_positions"); n != 1 {
		t.Fatalf("expired positions not pruned: %d", n)
	}
	// Simulator budget: membership of 10,000 devices per collection in the window.
	tx, _ = h.db.Begin()
	for i := range locationDevicesPerCollection {
		if _, err := tx.Exec("INSERT INTO aws_location_inside VALUES(?,?,?,?)", collection, fmt.Sprintf("m%d", i), "[]", h.now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	r = h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("other", h.now, 0, 0)}})
	if errs := r.body["Errors"].([]any); len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), "10000 devices") {
		t.Fatalf("membership budget %v", r.body)
	}
	expect(t, h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("m1", h.now, 0, 0)}}), 200, "")
}

func TestLocationEventLogKeepsTheNewestThousandPerRegion(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	tx, _ := h.db.Begin()
	for i := range locationEventHistory {
		_, _ = tx.Exec("INSERT INTO aws_location_events(region, at, document) VALUES(?,?,?)", "us-east-1", 1, fmt.Sprintf(`{"n":%d}`, i))
	}
	_, _ = tx.Exec("INSERT INTO aws_location_events(region, at, document) VALUES(?,?,?)", "ap-northeast-1", 1, `{"n":"other"}`)
	_ = tx.Commit()
	expect(t, h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("d", h.now, 0, 0)}}), 200, "")
	var kept, other int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_location_events WHERE region='us-east-1'").Scan(&kept)
	_ = h.db.QueryRow("SELECT count(*) FROM aws_location_events WHERE region='ap-northeast-1'").Scan(&other)
	if kept != locationEventHistory || other != 1 {
		t.Fatalf("kept %d, other Region %d", kept, other)
	}
	events, _ := h.engine.LocationEvents(t.Context(), "us-east-1")
	if len(events) != locationEventListMax || !strings.Contains(string(events[0]), "ENTER") {
		t.Fatalf("listed %d, newest %s", len(events), events[0])
	}
	if events, _ := h.engine.LocationEvents(t.Context(), "ap-northeast-1"); len(events) != 1 {
		t.Fatalf("other Region lists %d", len(events))
	}
}

func TestLocationPositionUpdateEventsFollowEventBridgeEnabled(t *testing.T) {
	h := newLocationHarness(t)
	expect(t, h.loc("POST", "/tracking/v0/trackers", map[string]any{"TrackerName": "fleet", "EventBridgeEnabled": true}), 200, "")
	h.locTracker("quiet", "")
	u := locSample("car", h.now.Add(-time.Second), 1, 2)
	u["PositionProperties"] = map[string]any{"k": "v"}
	expect(t, h.locUpdate("fleet", u), 200, "")
	expect(t, h.locUpdate("quiet", locSample("car", h.now, 1, 2)), 200, "")
	events := h.locEvents("us-east-1")
	if len(events) != 1 {
		t.Fatalf("events %v", events)
	}
	detail := events[0]["detail"].(map[string]any)
	if events[0]["detail-type"] != "Location Device Position Event" || detail["EventType"] != "UPDATE" || detail["TrackerName"] != "fleet" ||
		detail["ReceivedTime"] != "2026-11-06T12:00:00.123Z" || detail["SampleTime"] != "2026-11-06T12:00:59.123Z" && detail["SampleTime"] != "2026-11-06T11:59:59.123Z" ||
		events[0]["resources"].([]any)[0] != "arn:aws:geo:us-east-1:000000000000:tracker/fleet" {
		t.Fatalf("update event %v", events[0])
	}
	// A position the filter does not store sends no UPDATE event.
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 1, 2)), 200, "")
	if n := len(h.locEvents("us-east-1")); n != 1 {
		t.Fatalf("filtered update sent an event: %d", n)
	}
}

func TestLocationPositionReadsAndPaging(t *testing.T) {
	h := newLocationHarness(t)
	h.locTracker("fleet", "")
	base := h.now.Add(-time.Hour)
	for i := range 5 {
		u := locSample("car", base.Add(time.Duration(i)*time.Minute+456*time.Microsecond), float64(i), 0)
		u["Accuracy"] = map[string]any{"Horizontal": 1.25}
		expect(t, h.locUpdate("fleet", u, locSample(fmt.Sprintf("dev%d", i), base, float64(i), float64(i))), 200, "")
	}
	// History pages in sample order; a page token works only for its device.
	var got []string
	token := ""
	for range 4 {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", input)
		expect(t, r, 200, "")
		for _, p := range r.body["DevicePositions"].([]any) {
			got = append(got, str(p.(map[string]any)["SampleTime"]))
		}
		token, _ = r.body["NextToken"].(string)
		if token == "" {
			break
		}
		if r := h.loc("POST", "/tracking/v0/trackers/fleet/devices/dev1/list-positions", map[string]any{"NextToken": token}); r.status != 400 {
			t.Fatalf("token reused for another device: %s", r.raw)
		}
	}
	if len(got) != 5 || got[0] != "2026-11-06T11:00:00.123Z" || got[4] != "2026-11-06T11:04:00.123Z" {
		t.Fatalf("history %v", got)
	}
	// A returned SampleTime is a usable filter for itself.
	window := h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", map[string]any{"StartTimeInclusive": got[2], "EndTimeExclusive": got[3]})
	if ps := window.body["DevicePositions"].([]any); len(ps) != 1 || ps[0].(map[string]any)["SampleTime"] != got[2] || ps[0].(map[string]any)["Accuracy"].(map[string]any)["Horizontal"] != json.Number("1.25") {
		t.Fatalf("window %v", window.body)
	}
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", map[string]any{"StartTimeInclusive": got[2], "EndTimeExclusive": got[2]}), 400, "ValidationException")
	// The default window is the 24 hours before the request.
	h.now = h.now.Add(24 * time.Hour)
	if r := h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", map[string]any{}); len(r.body["DevicePositions"].([]any)) != 0 {
		t.Fatalf("default window %v", r.body)
	}
	h.now = h.now.Add(-24 * time.Hour)
	// ListDevicePositions lists each device's latest position, filtered and paged.
	var devices []string
	token = ""
	for range 6 {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", input)
		for _, e := range r.body["Entries"].([]any) {
			entry := e.(map[string]any)
			devices = append(devices, str(entry["DeviceId"]))
			if _, has := entry["ReceivedTime"]; has {
				t.Fatalf("list entry carries ReceivedTime %v", entry)
			}
		}
		token, _ = r.body["NextToken"].(string)
		if token == "" {
			break
		}
	}
	if strings.Join(devices, ",") != "car,dev0,dev1,dev2,dev3,dev4" {
		t.Fatalf("devices %v", devices)
	}
	filtered := h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{"FilterGeometry": map[string]any{"Polygon": []any{square(2.5, 2.5, 1)}}})
	if es := filtered.body["Entries"].([]any); len(es) != 2 || es[0].(map[string]any)["DeviceId"] != "dev2" || es[1].(map[string]any)["DeviceId"] != "dev3" {
		t.Fatalf("filtered %v", filtered.body)
	}
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{"FilterGeometry": map[string]any{"Polygon": []any{[]any{[]any{0.0, 0.0}, []any{1.0, 0.0}, []any{1.0, 1.0}, []any{0.0, 1.0}}}}}), 400, "ValidationException")
	batch := h.loc("POST", "/tracking/v0/trackers/fleet/get-positions", map[string]any{"DeviceIds": []any{"car", "ghost"}})
	if ps, es := batch.body["DevicePositions"].([]any), batch.body["Errors"].([]any); len(ps) != 1 || ps[0].(map[string]any)["Position"].([]any)[0] != json.Number("4") ||
		len(es) != 1 || es[0].(map[string]any)["Error"].(map[string]any)["Code"] != "ResourceNotFoundError" {
		t.Fatalf("batch get %v", batch.body)
	}
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/delete-positions", map[string]any{"DeviceIds": []any{"car", "ghost"}}), 200, "")
	expect(t, h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil), 404, "ResourceNotFoundException")
	if n := h.locRows("aws_location_positions"); n != 5 {
		t.Fatalf("delete removed other devices: %d left", n)
	}
	expect(t, h.loc("POST", "/geofencing/v0/collections/x/list-geofences", map[string]any{}), 404, "ResourceNotFoundException")
	expect(t, h.loc("POST", "/tracking/v0/trackers/ghost/positions", map[string]any{"Updates": []any{locSample("a", h.now, 0, 0)}}), 404, "ResourceNotFoundException")
	expect(t, h.loc("DELETE", "/tracking/v0/trackers/fleet", nil), 200, "")
	if n := h.locRows("aws_location_positions"); n != 0 {
		t.Fatalf("tracker delete left %d positions", n)
	}
}

func TestLocationStateIsRegionalAndSurvivesRestart(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	h.locTracker("fleet", "")
	expect(t, h.locPut("fences", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 0, 0)), 200, "")
	other := "ap-northeast-1"
	expect(t, h.locIn(other, "GET", "/geofencing/v0/collections/fences/geofences/zone", nil), 404, "ResourceNotFoundException")
	expect(t, h.locIn(other, "GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil), 404, "ResourceNotFoundException")
	expect(t, h.locIn(other, "POST", "/tracking/v0/trackers", map[string]any{"TrackerName": "fleet"}), 200, "")
	expect(t, h.locIn(other, "POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 400, "ValidationException")
	if r := h.locIn(other, "POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{}); len(r.body["Entries"].([]any)) != 0 {
		t.Fatalf("other Region lists %v", r.body)
	}
	if events, _ := h.engine.LocationEvents(t.Context(), other); len(events) != 0 {
		t.Fatalf("other Region has events %v", events)
	}
	// A new engine over the same database serves the same state.
	engine, err := New(h.db, h.engine.cfg, []*Service{location})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.now = h.now.Add(time.Minute)
	if r := h.loc("GET", "/geofencing/v0/collections/fences/geofences/zone", nil); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r := h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil); r.status != 200 || r.body["DeviceId"] != "car" {
		t.Fatal(r.raw)
	}
	expect(t, h.locUpdate("fleet", locSample("car", h.now, 5, 5)), 200, "")
	if got := eventSummary(h.locEvents("us-east-1")); got != "ENTER:car:zone,EXIT:car:zone" {
		t.Fatalf("membership after restart: %s", got)
	}
}

// Rows the previous release wrote (collections and trackers stored as
// generic catalog rows, GeofenceCount 0 in the document) load unchanged.
func TestLocationLoadsRowsWrittenByThePreviousRelease(t *testing.T) {
	h := newLocationHarness(t)
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('location','us-east-1','geofenceCollection','','old','old','arn:aws:geo:us-east-1:000000000000:geofence-collection/old',
 '{"CollectionArn":"arn:aws:geo:us-east-1:000000000000:geofence-collection/old","CollectionName":"old","CreateTime":"2026-10-01T00:00:00Z","Description":"","GeofenceCount":0,"PricingPlan":"RequestBasedUsage","UpdateTime":"2026-10-01T00:00:00Z"}','{}',7,1)`)
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('location','us-east-1','tracker','','legacy','legacy','arn:aws:geo:us-east-1:000000000000:tracker/legacy',
 '{"CreateTime":"2026-10-01T00:00:00Z","Description":"","EventBridgeEnabled":false,"PositionFiltering":"TimeBased","PricingPlan":"RequestBasedUsage","TrackerArn":"arn:aws:geo:us-east-1:000000000000:tracker/legacy","TrackerName":"legacy","UpdateTime":"2026-10-01T00:00:00Z"}','{}',8,1)`)
	if _, err := New(h.db, h.engine.cfg, []*Service{location}); err != nil {
		t.Fatal(err)
	}
	described := h.loc("GET", "/geofencing/v0/collections/old", nil)
	expect(t, described, 200, "")
	if described.body["GeofenceCount"] != json.Number("0") || described.body["CreateTime"] != "2026-10-01T00:00:00.000Z" {
		t.Fatalf("old collection %v", described.body)
	}
	expect(t, h.locPut("old", "zone", polygonGeometry(square(0, 0, 1))), 200, "")
	if r := h.loc("GET", "/geofencing/v0/collections/old", nil); r.body["GeofenceCount"] != json.Number("1") {
		t.Fatalf("count %v", r.body)
	}
	expect(t, h.locUpdate("legacy", locSample("car", h.now, 0, 0)), 200, "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/legacy/consumers", map[string]any{"ConsumerArn": "arn:aws:geo:us-east-1:000000000000:geofence-collection/old"}), 200, "")
	list := h.loc("POST", "/geofencing/v0/list-collections", map[string]any{})
	if len(list.body["Entries"].([]any)) != 1 {
		t.Fatalf("list %v", list.body)
	}
}

func TestLocationUnboundOperationsAnswerNotImplemented(t *testing.T) {
	h := newLocationHarness(t)
	h.locCollection("fences")
	h.locTracker("fleet", "")
	for _, c := range []struct{ method, path string }{
		{"GET", "/maps/v0/maps/m/tiles/1/2/3"},
		{"GET", "/maps/v0/maps/m/style-descriptor"},
		{"POST", "/routes/v0/calculators/c/calculate/route"},
		{"POST", "/geofencing/v0/collections/fences/forecast-geofence-events"},
		{"POST", "/tracking/v0/trackers/fleet/positions/verify"},
		{"POST", "/metadata/v0/list-keys"},
	} {
		expect(t, h.loc(c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

// Concurrent writers never see an internal error.
func TestLocationConcurrentWritesNeverFail(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	h.locTracker("fleet", "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := range 16 {
		wg.Go(func() {
			for j := range 4 {
				var r reply
				switch j % 4 {
				case 0:
					r = h.locPut("fences", fmt.Sprintf("g%d", i%3), polygonGeometry(square(float64(i), 0, 1)))
				case 1:
					r = h.locUpdate("fleet", locSample(fmt.Sprintf("d%d", i%2), h.now.Add(time.Duration(i*j)*time.Minute), float64(i), 0))
				case 2:
					r = h.loc("POST", "/geofencing/v0/collections/fences/delete-geofences", map[string]any{"GeofenceIds": []any{fmt.Sprintf("g%d", i%3)}})
				default:
					r = h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("e", h.now, float64(i), 0)}})
				}
				if r.status >= 500 {
					failures <- r.raw
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Fatal(f)
	}
}

func locHarnessOn(t *testing.T, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{location})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

// locScene stores a collection with two geofences, a tracker linked to it
// and a device inside one geofence, with EventBridge position events on.
func (h *harness) locScene() {
	h.t.Helper()
	collection := h.locCollection("fences")
	h.locCollection("more")
	expect(h.t, h.loc("POST", "/tracking/v0/trackers", map[string]any{"TrackerName": "fleet", "EventBridgeEnabled": true}), 200, "")
	expect(h.t, h.locPut("fences", "a", polygonGeometry(square(0, 0, 1))), 200, "")
	expect(h.t, h.locPut("fences", "b", polygonGeometry(square(5, 5, 1))), 200, "")
	expect(h.t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	expect(h.t, h.locUpdate("fleet", locSample("car", h.now.Add(-time.Hour), 0, 0)), 200, "")
}

// Every native operation either completes or leaves all tables as they were
// when a storage operation fails, and a retry then succeeds.
func TestLocationStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	collection := "arn:aws:geo:us-east-1:000000000000:geofence-collection/fences"
	writes := map[string]func(h *harness) reply{
		"PutGeofence": func(h *harness) reply { return h.locPut("fences", "a", polygonGeometry(square(1, 1, 1))) },
		"BatchPutGeofence": func(h *harness) reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/put-geofences", map[string]any{"Entries": []any{
				map[string]any{"GeofenceId": "c", "Geometry": polygonGeometry(square(9, 9, 1))}, map[string]any{"GeofenceId": "a", "Geometry": polygonGeometry(square(0, 0, 2))}}})
		},
		"BatchDeleteGeofence": func(h *harness) reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/delete-geofences", map[string]any{"GeofenceIds": []any{"a", "ghost"}})
		},
		"BatchEvaluateGeofences": func(h *harness) reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("bike", h.now, 0, 0), locSample("car", h.now, 5, 5)}})
		},
		"BatchUpdateDevicePosition": func(h *harness) reply {
			return h.locUpdate("fleet", locSample("car", h.now, 5, 5), locSample("van", h.now, 0, 0))
		},
		"BatchDeleteDevicePositionHistory": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/delete-positions", map[string]any{"DeviceIds": []any{"car"}})
		},
		"DisassociateTrackerConsumer": func(h *harness) reply {
			return h.loc("DELETE", "/tracking/v0/trackers/fleet/consumers/"+url.PathEscape(collection), nil)
		},
		"AssociateTrackerConsumer": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": "arn:aws:geo:us-east-1:000000000000:geofence-collection/more"})
		},
	}
	reads := map[string]func(h *harness) reply{
		"GetGeofence": func(h *harness) reply { return h.loc("GET", "/geofencing/v0/collections/fences/geofences/a", nil) },
		"ListGeofences": func(h *harness) reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/list-geofences", map[string]any{})
		},
		"DescribeGeofenceCollection": func(h *harness) reply { return h.loc("GET", "/geofencing/v0/collections/fences", nil) },
		"GetDevicePosition": func(h *harness) reply {
			return h.loc("GET", "/tracking/v0/trackers/fleet/devices/car/positions/latest", nil)
		},
		"BatchGetDevicePosition": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/get-positions", map[string]any{"DeviceIds": []any{"car", "ghost"}})
		},
		"GetDevicePositionHistory": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/devices/car/list-positions", map[string]any{})
		},
		"ListDevicePositions": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{})
		},
		"ListTrackerConsumers": func(h *harness) reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/list-consumers", map[string]any{})
		},
	}
	run := func(call func(*harness) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := locHarnessOn(t, db)
			h.locScene()
			return func(context.Context) error {
				if r := call(h); r.status != 200 {
					return fmt.Errorf("status %d %s", r.status, r.raw)
				}
				return nil
			}
		}
	}
	for name, call := range writes {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, run(call))
			sweepFaultsMode(t, faultRecover, run(call))
		})
	}
	for name, call := range reads {
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultReported, run(call)) })
	}
	t.Run("LocationEvents", func(t *testing.T) {
		sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := locHarnessOn(t, db)
			h.locScene()
			return func(ctx context.Context) error {
				_, err := h.engine.LocationEvents(ctx, "us-east-1")
				return err
			}
		})
	})
}

// Damaged stored rows answer HTTP 500 and are preserved for repair.
func TestLocationDamagedRowsAreReportedAndPreserved(t *testing.T) {
	h := newLocationHarness(t)
	collection := h.locCollection("fences")
	tracker := h.locTracker("fleet", "")
	expect(t, h.loc("POST", "/tracking/v0/trackers/fleet/consumers", map[string]any{"ConsumerArn": collection}), 200, "")
	for _, c := range []struct {
		insert string
		call   func() reply
	}{
		{"INSERT INTO aws_location_geofences VALUES('" + collection + "','bad','{not json','{}',1,1)", func() reply { return h.loc("GET", "/geofencing/v0/collections/fences/geofences/bad", nil) }},
		{"INSERT INTO aws_location_geofences VALUES('" + collection + "','bad','{}','[',1,1)", func() reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/list-geofences", map[string]any{})
		}},
		{"INSERT INTO aws_location_geofences VALUES('" + collection + "','bad','{\"Polygon\":[[[0,0],[1,0]]]}','{}',1,1)", func() reply { return h.locUpdate("fleet", locSample("car", h.now, 0, 0)) }},
		{"INSERT INTO aws_location_geofences VALUES('" + collection + "','bad','[','{}',1,1)", func() reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("x", h.now, 0, 0)}})
		}},
		{"INSERT INTO aws_location_geofences VALUES('" + collection + "','bad','{\"Circle\":{\"Center\":[0,0],\"Radius\":5}}','[',1,1)", func() reply { return h.locUpdate("fleet", locSample("car", h.now, 0, 0)) }},
		{"INSERT INTO aws_location_inside VALUES('" + collection + "','x','{',1793966400000)", func() reply {
			return h.loc("POST", "/geofencing/v0/collections/fences/positions", map[string]any{"DevicePositionUpdates": []any{locSample("x", h.now, 0, 0)}})
		}},
		{"INSERT INTO aws_location_positions(tracker, device, sample, received, position, accuracy, properties) VALUES('" + tracker + "','bad',1,1793966400000,'[0]','null','{}')", func() reply {
			return h.loc("GET", "/tracking/v0/trackers/fleet/devices/bad/positions/latest", nil)
		}},
		{"INSERT INTO aws_location_positions(tracker, device, sample, received, position, accuracy, properties) VALUES('" + tracker + "','bad',1,1793966400000,'[0,0]','{','{}')", func() reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/list-positions", map[string]any{})
		}},
		{"INSERT INTO aws_location_positions(tracker, device, sample, received, position, accuracy, properties) VALUES('" + tracker + "','bad',1,1793966400000,'[0,0]','null','{')", func() reply {
			return h.loc("POST", "/tracking/v0/trackers/fleet/get-positions", map[string]any{"DeviceIds": []any{"bad"}})
		}},
	} {
		inject(t, h.db, c.insert)
		before := h.locState()
		expect(t, c.call(), 500, "")
		if h.locState() != before {
			t.Fatalf("%s: a damaged row was changed", c.insert)
		}
		_, _ = h.db.Exec("DELETE FROM aws_location_geofences WHERE id='bad'")
		_, _ = h.db.Exec("DELETE FROM aws_location_inside WHERE device='x'")
		_, _ = h.db.Exec("DELETE FROM aws_location_positions WHERE device='bad'")
	}
}
