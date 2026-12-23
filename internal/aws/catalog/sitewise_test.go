package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type swLab struct {
	*harness
}

func newSWLab(t *testing.T) *swLab {
	h := newHarness(t, iotSiteWise)
	// A clock with milliseconds, so a transition bound compared in seconds fails.
	h.now = h.now.Add(250 * time.Millisecond)
	return &swLab{h}
}

func (l *swLab) in(region, method, path string, input any) reply {
	l.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "iotsitewise", region)
	return l.do(req)
}

func (l *swLab) call(method, path string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", method, path, input)
}

func (l *swLab) ok(method, path string, input any) map[string]any {
	l.t.Helper()
	r := l.call(method, path, input)
	if r.status != 200 && r.status != 201 && r.status != 202 {
		l.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func (l *swLab) settle() { l.now = l.now.Add(swTransitionMS * time.Millisecond) }

func swAttribute(name, dataType string, defaults ...string) map[string]any {
	attr := map[string]any{}
	if len(defaults) > 0 {
		attr["defaultValue"] = defaults[0]
	}
	return map[string]any{"name": name, "dataType": dataType, "type": map[string]any{"attribute": attr}}
}

func swMeasurement(name, dataType string) map[string]any {
	return map[string]any{"name": name, "dataType": dataType, "unit": "C", "type": map[string]any{"measurement": map[string]any{}}}
}

// model creates an asset model and returns its ID and the IDs of its
// properties and hierarchies by name.
func (l *swLab) model(name string, props []any, hierarchies []any) (string, map[string]string) {
	l.t.Helper()
	in := map[string]any{"assetModelName": name}
	if props != nil {
		in["assetModelProperties"] = props
	}
	if hierarchies != nil {
		in["assetModelHierarchies"] = hierarchies
	}
	id := str(l.ok("POST", "/asset-models", in)["assetModelId"])
	l.settle()
	d := l.ok("GET", "/asset-models/"+id, nil)
	ids := map[string]string{}
	for _, p := range d["assetModelProperties"].([]any) {
		ids[str(p.(map[string]any)["name"])] = str(p.(map[string]any)["id"])
	}
	for _, h := range d["assetModelHierarchies"].([]any) {
		ids[str(h.(map[string]any)["name"])] = str(h.(map[string]any)["id"])
	}
	return id, ids
}

func (l *swLab) asset(name, model string) string {
	l.t.Helper()
	id := str(l.ok("POST", "/assets", map[string]any{"assetName": name, "assetModelId": model})["assetId"])
	l.settle()
	return id
}

func swTQV(at time.Time, value map[string]any, quality string) map[string]any {
	tqv := map[string]any{"value": value, "timestamp": map[string]any{"timeInSeconds": at.Unix(), "offsetInNanos": at.Nanosecond()}}
	if quality != "" {
		tqv["quality"] = quality
	}
	return tqv
}

func (l *swLab) put(entries []any, partial bool) []any {
	l.t.Helper()
	in := map[string]any{"entries": entries}
	if partial {
		in["enablePartialEntryProcessing"] = true
	}
	return l.ok("POST", "/properties", in)["errorEntries"].([]any)
}

func swEntryOf(id, asset, property string, tqvs ...any) map[string]any {
	return map[string]any{"entryId": id, "assetId": asset, "propertyId": property, "propertyValues": tqvs}
}

func swQuery(values map[string]string) string {
	v := url.Values{}
	for k, x := range values {
		v.Set(k, x)
	}
	return v.Encode()
}

// snapshot renders every SiteWise row so a refused call can be shown to change nothing.
func (l *swLab) snapshot() string {
	l.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT kind||' '||id||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='iotsitewise' ORDER BY seq",
		"SELECT child||' '||parent||' '||hierarchy FROM aws_sitewise_links ORDER BY seq",
		"SELECT asset||' '||property||' '||sec||' '||nanos||' '||quality||' '||value FROM aws_sitewise_values ORDER BY asset, property, sec, nanos, quality",
	} {
		rows, err := l.db.Query(query)
		if err != nil {
			l.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				l.t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func (l *swLab) refused(method, path string, input any, status int, code string) reply {
	l.t.Helper()
	before := l.snapshot()
	r := l.call(method, path, input)
	expect(l.t, r, status, code)
	if after := l.snapshot(); after != before {
		l.t.Fatalf("%s %s refused with %s changed the store:\n%s\n%s", method, path, code, before, after)
	}
	return r
}

func TestSiteWiseAssetLifecycleIsEvaluatedAgainstTheClock(t *testing.T) {
	l := newSWLab(t)
	childModel, childIDs := l.model("Turbine", []any{swMeasurement("temperature", "DOUBLE"), swAttribute("serial", "STRING", "T-0")}, nil)
	created := l.ok("POST", "/asset-models", map[string]any{"assetModelName": "Farm", "assetModelDescription": "wind farm",
		"assetModelProperties":  []any{swAttribute("region", "STRING")},
		"assetModelHierarchies": []any{map[string]any{"name": "turbines", "childAssetModelId": childModel}},
		"tags":                  map[string]any{"team": "a"}})
	farmModel := str(created["assetModelId"])
	if created["assetModelArn"] != "arn:aws:iotsitewise:us-east-1:000000000000:asset-model/"+farmModel ||
		created["assetModelStatus"].(map[string]any)["state"] != "CREATING" {
		t.Fatalf("created model %v", created)
	}
	// An asset needs an ACTIVE model; the refusal names the model.
	r := l.refused("POST", "/assets", map[string]any{"assetName": "early", "assetModelId": farmModel}, 409, "ConflictingOperationException")
	if r.body["resourceId"] != farmModel || r.body["resourceArn"] != created["assetModelArn"] {
		t.Fatalf("conflict members %v", r.body)
	}
	l.now = l.now.Add((swTransitionMS - 1) * time.Millisecond)
	if s := l.ok("GET", "/asset-models/"+farmModel, nil)["assetModelStatus"].(map[string]any)["state"]; s != "CREATING" {
		t.Fatalf("model settled early: %v", s)
	}
	l.now = l.now.Add(time.Millisecond)
	model := l.ok("GET", "/asset-models/"+farmModel, nil)
	if model["assetModelStatus"].(map[string]any)["state"] != "ACTIVE" || model["assetModelDescription"] != "wind farm" ||
		model["assetModelType"] != "ASSET_MODEL" {
		t.Fatalf("model %v", model)
	}
	// Timestamps are epoch seconds on the wire.
	if _, ok := model["assetModelCreationDate"].(json.Number); !ok {
		t.Fatalf("creation date %T %v", model["assetModelCreationDate"], model["assetModelCreationDate"])
	}
	hierarchy := str(model["assetModelHierarchies"].([]any)[0].(map[string]any)["id"])
	farm := l.asset("Farm 1", farmModel)
	turbine := l.asset("Turbine 7", childModel)
	asset := l.ok("GET", "/assets/"+turbine, nil)
	if asset["assetModelId"] != childModel || asset["assetStatus"].(map[string]any)["state"] != "ACTIVE" || len(asset["assetProperties"].([]any)) != 2 {
		t.Fatalf("asset %v", asset)
	}
	if got := l.ok("GET", "/assets/"+turbine+"?excludeProperties=true", nil)["assetProperties"].([]any); len(got) != 0 {
		t.Fatalf("excluded properties %v", got)
	}
	l.ok("POST", "/assets/"+farm+"/associate", map[string]any{"hierarchyId": hierarchy, "childAssetId": turbine})
	l.refused("POST", "/assets/"+farm+"/associate", map[string]any{"hierarchyId": hierarchy, "childAssetId": turbine}, 409, "ResourceAlreadyExistsException")
	children := l.ok("GET", "/assets/"+farm+"/hierarchies?"+swQuery(map[string]string{"hierarchyId": hierarchy}), nil)["assetSummaries"].([]any)
	if len(children) != 1 || children[0].(map[string]any)["id"] != turbine {
		t.Fatalf("children %v", children)
	}
	parents := l.ok("GET", "/assets/"+turbine+"/hierarchies?traversalDirection=PARENT", nil)["assetSummaries"].([]any)
	if len(parents) != 1 || parents[0].(map[string]any)["id"] != farm {
		t.Fatalf("parents %v", parents)
	}
	top := l.ok("GET", "/assets?filter=TOP_LEVEL", nil)["assetSummaries"].([]any)
	if len(top) != 1 || top[0].(map[string]any)["id"] != farm {
		t.Fatalf("top-level assets %v", top)
	}
	// Ingest and query.
	temp := childIDs["temperature"]
	at := l.now.Add(-time.Hour)
	errs := l.put([]any{swEntryOf("e1", turbine, temp, swTQV(at, map[string]any{"doubleValue": 21.5}, ""), swTQV(at.Add(time.Second), map[string]any{"doubleValue": 22.25}, "UNCERTAIN"))}, false)
	if len(errs) != 0 {
		t.Fatalf("ingest errors %v", errs)
	}
	latest := l.ok("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": turbine, "propertyId": temp}), nil)["propertyValue"].(map[string]any)
	if fmt.Sprint(latest["value"].(map[string]any)["doubleValue"]) != "22.25" || latest["quality"] != "UNCERTAIN" ||
		fmt.Sprint(latest["timestamp"].(map[string]any)["timeInSeconds"]) != fmt.Sprint(at.Unix()+1) {
		t.Fatalf("latest %v", latest)
	}
	history := l.ok("GET", "/properties/history?"+swQuery(map[string]string{"assetId": turbine, "propertyId": temp, "timeOrdering": "DESCENDING"}), nil)["assetPropertyValueHistory"].([]any)
	if len(history) != 2 || fmt.Sprint(history[0].(map[string]any)["value"].(map[string]any)["doubleValue"]) != "22.25" {
		t.Fatalf("history %v", history)
	}
	// Deletion needs the association removed first, and a model needs its assets removed.
	l.refused("DELETE", "/assets/"+turbine, nil, 409, "ConflictingOperationException")
	l.refused("DELETE", "/assets/"+farm, nil, 409, "ConflictingOperationException")
	l.refused("DELETE", "/asset-models/"+farmModel, nil, 409, "ConflictingOperationException")
	l.refused("DELETE", "/asset-models/"+childModel, nil, 409, "ConflictingOperationException")
	l.ok("POST", "/assets/"+farm+"/disassociate", map[string]any{"hierarchyId": hierarchy, "childAssetId": turbine})
	l.refused("POST", "/assets/"+farm+"/disassociate", map[string]any{"hierarchyId": hierarchy, "childAssetId": turbine}, 404, "ResourceNotFoundException")
	if got := l.ok("DELETE", "/assets/"+turbine, nil)["assetStatus"].(map[string]any)["state"]; got != "DELETING" {
		t.Fatalf("delete state %v", got)
	}
	expect(t, l.call("GET", "/assets/"+turbine, nil), 404, "ResourceNotFoundException")
	var values int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sitewise_values").Scan(&values)
	if values != 0 {
		t.Fatal("a deleted asset must take its property data with it")
	}
	l.ok("DELETE", "/assets/"+farm, nil)
	// The farm model still names the turbine model in a hierarchy.
	l.refused("DELETE", "/asset-models/"+childModel, nil, 409, "ConflictingOperationException")
	if got := l.ok("DELETE", "/asset-models/"+farmModel, nil)["assetModelStatus"].(map[string]any)["state"]; got != "DELETING" {
		t.Fatalf("delete model %v", got)
	}
	l.ok("DELETE", "/asset-models/"+childModel, nil)
	expect(t, l.call("GET", "/asset-models/"+farmModel, nil), 404, "ResourceNotFoundException")
	expect(t, l.call("DELETE", "/asset-models/"+farmModel, nil), 404, "ResourceNotFoundException")
	if l.snapshot() != "" {
		t.Fatalf("rows left after cleanup: %s", l.snapshot())
	}
}

func errorCodes(entries []any) map[string][]string {
	out := map[string][]string{}
	for _, e := range entries {
		entry := e.(map[string]any)
		for _, x := range entry["errors"].([]any) {
			item := x.(map[string]any)
			out[str(entry["entryId"])] = append(out[str(entry["entryId"])], str(item["errorCode"]))
		}
	}
	return out
}

func (l *swLab) values(asset, property string) int {
	var n int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sitewise_values WHERE asset=? AND property=?", "arn:aws:iotsitewise:us-east-1:000000000000:asset/"+asset, property).Scan(&n)
	return n
}

func TestSiteWiseIngestionValidatesTimestampsInclusively(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("Pump", []any{swMeasurement("flow", "DOUBLE")}, nil)
	pump := l.asset("Pump 1", model)
	flow := ids["flow"]
	now := l.now
	v := map[string]any{"doubleValue": 1.5}
	cases := []struct {
		at   time.Time
		code string
	}{
		{now.Add(-swPastWindow), ""},
		{now.Add(-swPastWindow - time.Nanosecond), "TimestampOutOfRangeException"},
		{now.Add(swFutureWindow), ""},
		{now.Add(swFutureWindow + time.Nanosecond), "TimestampOutOfRangeException"},
		{now.Add(swFutureWindow + time.Second), "TimestampOutOfRangeException"},
	}
	for i, c := range cases {
		got := errorCodes(l.put([]any{swEntryOf("e", pump, flow, swTQV(c.at, v, ""))}, false))
		if c.code == "" && len(got) != 0 || c.code != "" && !slices.Equal(got["e"], []string{c.code}) {
			t.Fatalf("case %d at %v: %v", i, c.at, got)
		}
	}
	if l.values(pump, flow) != 2 {
		t.Fatalf("stored %d values", l.values(pump, flow))
	}
	// Without partial processing an invalid TQV fails the whole entry.
	before := l.values(pump, flow)
	good, bad := swTQV(now.Add(-time.Minute), v, ""), swTQV(now.Add(-8*24*time.Hour), v, "")
	got := l.put([]any{swEntryOf("whole", pump, flow, good, bad)}, false)
	codes := errorCodes(got)
	if len(codes["whole"]) != 2 || l.values(pump, flow) != before {
		t.Fatalf("whole-entry failure %v, %d values", got, l.values(pump, flow))
	}
	// With partial processing the valid TQV is stored.
	codes = errorCodes(l.put([]any{swEntryOf("part", pump, flow, good, bad)}, true))
	if !slices.Equal(codes["part"], []string{"TimestampOutOfRangeException"}) || l.values(pump, flow) != before+1 {
		t.Fatalf("partial entry %v", codes)
	}
	// The clock keeps moving: a value accepted now is out of range after 7 days.
	l.now = l.now.Add(8 * 24 * time.Hour)
	codes = errorCodes(l.put([]any{swEntryOf("late", pump, flow, good)}, false))
	if !slices.Equal(codes["late"], []string{"TimestampOutOfRangeException"}) {
		t.Fatalf("second period %v", codes)
	}
}

func TestSiteWiseValuesFollowTheDataTypeAndQualityRules(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("Line", []any{swMeasurement("count", "INTEGER"), swMeasurement("speed", "DOUBLE"),
		swMeasurement("label", "STRING"), swMeasurement("running", "BOOLEAN"), swAttribute("site", "STRING", "north")}, nil)
	line := l.asset("Line 1", model)
	at := l.now.Add(-time.Minute)
	cases := []struct {
		property string
		value    map[string]any
		quality  string
		ok       bool
	}{
		{"count", map[string]any{"integerValue": 2147483647}, "", true},
		{"count", map[string]any{"integerValue": 2147483648}, "", false},
		{"count", map[string]any{"integerValue": -2147483648}, "", true},
		{"count", map[string]any{"integerValue": -2147483649}, "", false},
		{"count", map[string]any{"doubleValue": 1.0}, "", false},
		{"speed", map[string]any{"doubleValue": 1e10}, "", true},
		{"speed", map[string]any{"doubleValue": 1.0000001e10}, "", false},
		{"speed", map[string]any{"doubleValue": -1.0000001e10}, "", false},
		{"label", map[string]any{"stringValue": strings.Repeat("x", 1024)}, "", true},
		{"label", map[string]any{"stringValue": strings.Repeat("x", 1025)}, "", false},
		{"label", map[string]any{"stringValue": "a\u0000b"}, "", false},
		{"label", map[string]any{"stringValue": ""}, "", true},
		{"running", map[string]any{"booleanValue": true}, "", true},
		{"running", map[string]any{"booleanValue": true, "integerValue": 1}, "", false},
		{"running", map[string]any{"nullValue": map[string]any{"valueType": "B"}}, "BAD", true},
		{"running", map[string]any{"nullValue": map[string]any{"valueType": "B"}}, "GOOD", false},
		{"running", map[string]any{"nullValue": map[string]any{"valueType": "B"}}, "", false},
		{"running", map[string]any{"nullValue": map[string]any{"valueType": "D"}}, "UNCERTAIN", false},
		{"site", map[string]any{"stringValue": "south"}, "", true},
	}
	for i, c := range cases {
		stamp := at.Add(time.Duration(i) * time.Second)
		got := errorCodes(l.put([]any{swEntryOf("e", line, ids[c.property], swTQV(stamp, c.value, c.quality))}, false))
		if c.ok != (len(got) == 0) || !c.ok && !slices.Equal(got["e"], []string{"InvalidRequestException"}) {
			t.Fatalf("case %d %v %s: %v", i, c.value, c.quality, got)
		}
	}
	// Values read back keep their exact type and digits.
	latest := l.ok("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": line, "propertyId": ids["count"]}), nil)["propertyValue"].(map[string]any)
	if fmt.Sprint(latest["value"].(map[string]any)["integerValue"]) != "-2147483648" {
		t.Fatalf("integer %v", latest)
	}
	null := l.ok("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": line, "propertyId": ids["running"]}), nil)["propertyValue"].(map[string]any)
	if null["quality"] != "BAD" || null["value"].(map[string]any)["nullValue"].(map[string]any)["valueType"] != "B" {
		t.Fatalf("null value %v", null)
	}
	// An attribute without ingested values reports no current value.
	model2, ids2 := l.model("Plain", []any{swAttribute("site", "STRING", "north")}, nil)
	plain := l.asset("Plain 1", model2)
	if got := l.ok("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": plain, "propertyId": ids2["site"]}), nil); got["propertyValue"] != nil {
		t.Fatalf("attribute default reported as a value: %v", got)
	}
}

func TestSiteWiseDuplicateTimestampsAndPerSecondQuota(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("Tank", []any{swMeasurement("level", "DOUBLE")}, nil)
	tank := l.asset("Tank 1", model)
	level := ids["level"]
	at := l.now.Add(-time.Hour).Truncate(time.Second)
	// The same timestamp and quality replaces; another quality is kept beside it.
	l.put([]any{swEntryOf("a", tank, level, swTQV(at, map[string]any{"doubleValue": 1.0}, "GOOD"))}, false)
	l.put([]any{swEntryOf("b", tank, level, swTQV(at, map[string]any{"doubleValue": 2.0}, "GOOD"), swTQV(at, map[string]any{"doubleValue": 3.0}, "BAD"))}, false)
	history := l.ok("GET", "/properties/history?"+swQuery(map[string]string{"assetId": tank, "propertyId": level}), nil)["assetPropertyValueHistory"].([]any)
	if len(history) != 2 || fmt.Sprint(history[0].(map[string]any)["value"].(map[string]any)["doubleValue"]) != "3" ||
		fmt.Sprint(history[1].(map[string]any)["value"].(map[string]any)["doubleValue"]) != "2" {
		t.Fatalf("duplicates %v", history)
	}
	// At most 10 data points per second per quality.
	var tqvs []any
	for i := 1; i <= 10; i++ {
		tqvs = append(tqvs, swTQV(at.Add(time.Duration(i)*time.Millisecond), map[string]any{"doubleValue": float64(i)}, "GOOD"))
	}
	codes := errorCodes(l.put([]any{swEntryOf("burst", tank, level, tqvs...)}, true))
	if !slices.Equal(codes["burst"], []string{"LimitExceededException"}) || l.values(tank, level) != 11 {
		t.Fatalf("per-second quota %v, %d values", codes, l.values(tank, level))
	}
	// Other qualities have their own count.
	if got := l.put([]any{swEntryOf("u", tank, level, swTQV(at.Add(5*time.Millisecond), map[string]any{"doubleValue": 9.0}, "UNCERTAIN"))}, false); len(got) != 0 {
		t.Fatalf("other quality %v", got)
	}
}

func TestSiteWiseHistoryRangesQualitiesAndPages(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("Fan", []any{swMeasurement("rpm", "INTEGER")}, nil)
	fan := l.asset("Fan 1", model)
	rpm := ids["rpm"]
	base := l.now.Add(-time.Hour).Truncate(time.Second)
	var tqvs []any
	for i := 0; i < 5; i++ {
		quality := "GOOD"
		if i == 2 {
			quality = "BAD"
		}
		tqvs = append(tqvs, swTQV(base.Add(time.Duration(i)*time.Minute), map[string]any{"integerValue": i}, quality))
	}
	l.put([]any{swEntryOf("e", fan, rpm, tqvs...)}, false)
	get := func(extra map[string]string) map[string]any {
		q := map[string]string{"assetId": fan, "propertyId": rpm}
		for k, v := range extra {
			q[k] = v
		}
		return l.ok("GET", "/properties/history?"+swQuery(q), nil)
	}
	ints := func(body map[string]any) []string {
		var out []string
		for _, v := range body["assetPropertyValueHistory"].([]any) {
			out = append(out, fmt.Sprint(v.(map[string]any)["value"].(map[string]any)["integerValue"]))
		}
		return out
	}
	stamp := func(i int) string { return base.Add(time.Duration(i) * time.Minute).UTC().Format(time.RFC3339) }
	// startDate is exclusive and endDate inclusive.
	if got := ints(get(map[string]string{"startDate": stamp(1), "endDate": stamp(3)})); !slices.Equal(got, []string{"2", "3"}) {
		t.Fatalf("range %v", got)
	}
	if got := ints(get(map[string]string{"qualities": "BAD"})); !slices.Equal(got, []string{"2"}) {
		t.Fatalf("quality %v", got)
	}
	expect(t, l.call("GET", "/properties/history?"+swQuery(map[string]string{"assetId": fan, "propertyId": rpm, "startDate": stamp(3), "endDate": stamp(3)}), nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/history?"+swQuery(map[string]string{"assetId": fan, "propertyId": rpm, "maxResults": "20001"}), nil), 400, "InvalidRequestException")
	// Pages follow the token, twice.
	var all []string
	page := get(map[string]string{"maxResults": "2"})
	pages := 0
	for {
		all = append(all, ints(page)...)
		pages++
		token, ok := page["nextToken"].(string)
		if !ok {
			break
		}
		page = get(map[string]string{"maxResults": "2", "nextToken": token})
	}
	if pages != 3 || !slices.Equal(all, []string{"0", "1", "2", "3", "4"}) {
		t.Fatalf("%d pages %v", pages, all)
	}
	token := get(map[string]string{"maxResults": "2"})["nextToken"].(string)
	// A token whose position lies past the current selection gives an empty
	// last page; one past the per-property cap is refused.
	scope := fmt.Sprintf("%v|%v|%v|%v|%v|%v|%v", fan, rpm, time.Time{}.UnixNano(), time.Time{}.UnixNano(), false, false, "") + "false"
	past := pageToken("GetAssetPropertyValueHistory", "us-east-1", scope, swMaxPointsStore)
	if got := get(map[string]string{"maxResults": "2", "nextToken": past}); len(got["assetPropertyValueHistory"].([]any)) != 0 || got["nextToken"] != nil {
		t.Fatalf("past token %v", got)
	}
	far := pageToken("GetAssetPropertyValueHistory", "us-east-1", scope, swMaxPointsStore+1)
	expect(t, l.call("GET", "/properties/history?"+swQuery(map[string]string{"assetId": fan, "propertyId": rpm, "maxResults": "2", "nextToken": far}), nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/history?"+swQuery(map[string]string{"assetId": fan, "propertyId": rpm, "maxResults": "2", "nextToken": token, "qualities": "BAD"}), nil), 400, "InvalidRequestException")
}

func TestSiteWiseListsPageWithTokens(t *testing.T) {
	l := newSWLab(t)
	child, _ := l.model("Child", []any{swMeasurement("m", "DOUBLE")}, nil)
	var models []string
	for i := 0; i < 3; i++ {
		id := str(l.ok("POST", "/asset-models", map[string]any{"assetModelName": fmt.Sprintf("M%d", i)})["assetModelId"])
		models = append(models, id)
	}
	parentModel, ids := l.model("Parent", nil, []any{map[string]any{"name": "kids", "childAssetModelId": child}})
	l.settle()
	parent := l.asset("P", parentModel)
	var kids []string
	for i := 0; i < 3; i++ {
		kids = append(kids, l.asset(fmt.Sprintf("K%d", i), child))
	}
	for _, k := range kids {
		l.ok("POST", "/assets/"+parent+"/associate", map[string]any{"hierarchyId": ids["kids"], "childAssetId": k})
	}
	walk := func(path, member string) []string {
		var out []string
		next := path + "maxResults=2"
		for i := 0; i < 10; i++ {
			body := l.ok("GET", next, nil)
			for _, s := range body[member].([]any) {
				out = append(out, str(s.(map[string]any)["id"]))
			}
			token, ok := body["nextToken"].(string)
			if !ok {
				return out
			}
			next = path + "maxResults=2&nextToken=" + url.QueryEscape(token)
		}
		t.Fatal("pages did not end")
		return nil
	}
	if got := walk("/asset-models?", "assetModelSummaries"); len(got) != 5 {
		t.Fatalf("models %v", got)
	}
	if got := walk("/assets?assetModelId="+child+"&", "assetSummaries"); !slices.Equal(got, kids) {
		t.Fatalf("assets %v", got)
	}
	if got := walk("/assets/"+parent+"/hierarchies?", "assetSummaries"); !slices.Equal(got, kids) {
		t.Fatalf("children %v", got)
	}
	if got := l.ok("GET", "/asset-models?assetModelTypes=COMPONENT_MODEL", nil)["assetModelSummaries"].([]any); len(got) != 0 {
		t.Fatalf("component models %v", got)
	}
	expect(t, l.call("GET", "/assets", nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/assets?assetModelId="+models[0]+"&nextToken=0000", nil), 400, "InvalidRequestException")
	token := l.ok("GET", "/asset-models?maxResults=1", nil)["nextToken"].(string)
	expect(t, l.call("GET", "/assets?filter=TOP_LEVEL&nextToken="+url.QueryEscape(token), nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/assets?assetModelId=11111111-1111-4111-8111-111111111111", nil), 404, "ResourceNotFoundException")
}

func TestSiteWiseInputsAreValidatedBeforeAnythingIsStored(t *testing.T) {
	l := newSWLab(t)
	child, _ := l.model("Child", []any{swMeasurement("m", "DOUBLE")}, nil)
	measure := func(dataType string) map[string]any { return swMeasurement("p", dataType) }
	bad := []map[string]any{
		{"assetModelName": "a", "assetModelType": "COMPONENT_MODEL"},
		{"assetModelName": "a", "assetModelExternalId": "ext-1"},
		{"assetModelName": "a", "assetModelId": "00000000-0000-0000-0000-000000000000"},
		{"assetModelName": "a", "assetModelId": "not-a-uuid-not-a-uuid-not-a-uuid-xx"},
		{"assetModelName": "a", "assetModelCompositeModels": []any{map[string]any{"name": "c", "type": "AWS/ALARM"}}},
		{"assetModelName": "a", "assetModelProperties": []any{measure("STRUCT")}},
		{"assetModelName": "a", "assetModelProperties": []any{map[string]any{"name": "p", "dataType": "DOUBLE", "dataTypeSpec": "x", "type": map[string]any{"measurement": map[string]any{}}}}},
		{"assetModelName": "a", "assetModelProperties": []any{map[string]any{"name": "p", "dataType": "DOUBLE", "externalId": "ext-1", "type": map[string]any{"measurement": map[string]any{}}}}},
		{"assetModelName": "a", "assetModelProperties": []any{map[string]any{"name": "p", "dataType": "DOUBLE", "type": map[string]any{}}}},
		{"assetModelName": "a", "assetModelProperties": []any{map[string]any{"name": "p", "dataType": "DOUBLE", "type": map[string]any{"attribute": map[string]any{}, "measurement": map[string]any{}}}}},
		{"assetModelName": "a", "assetModelProperties": []any{map[string]any{"name": "p", "dataType": "DOUBLE", "type": map[string]any{"transform": map[string]any{"expression": "x", "variables": []any{}}}}}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "INTEGER", "2147483648")}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "INTEGER", "1.5")}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "DOUBLE", "1e101")}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "DOUBLE", "x")}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "BOOLEAN", "yes")}},
		{"assetModelName": "a", "assetModelProperties": []any{swAttribute("p", "STRING", strings.Repeat("x", 1025))}},
		{"assetModelName": "a", "assetModelHierarchies": []any{map[string]any{"name": "h", "childAssetModelId": "externalId:other"}}},
		{"assetModelName": "a", "assetModelHierarchies": []any{map[string]any{"name": "h", "childAssetModelId": child, "externalId": "ext-1"}}},
		{"assetModelName": "a", "assetModelProperties": []any{swMeasurement("p", "DOUBLE"), map[string]any{"name": "q", "dataType": "DOUBLE", "id": "88888888-8888-4888-8888-888888888888", "type": map[string]any{"measurement": map[string]any{}}},
			map[string]any{"name": "r", "dataType": "DOUBLE", "id": "88888888-8888-4888-8888-888888888888", "type": map[string]any{"measurement": map[string]any{}}}}},
		{"assetModelName": "a", "assetModelDescription": "tab\tinside"},
	}
	for i, in := range bad {
		decoded := in
		before := l.snapshot()
		if r := l.call("POST", "/asset-models", decoded); r.status != 400 || r.code() != "InvalidRequestException" || l.snapshot() != before {
			t.Fatalf("case %d %v: %d %s", i, decoded, r.status, r.raw)
		}
	}
	var props []any
	for i := 0; i <= swMaxProperties; i++ {
		props = append(props, swMeasurement(fmt.Sprintf("p%d", i), "DOUBLE"))
	}
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "a", "assetModelProperties": props}, 410, "LimitExceededException")
	var hier []any
	for i := 0; i <= swMaxHierarchies; i++ {
		hier = append(hier, map[string]any{"name": fmt.Sprintf("h%d", i), "childAssetModelId": child})
	}
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "a", "assetModelHierarchies": hier}, 410, "LimitExceededException")
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "a", "assetModelHierarchies": []any{map[string]any{"name": "h", "childAssetModelId": "11111111-1111-4111-8111-111111111111"}}}, 404, "ResourceNotFoundException")
	r := l.refused("POST", "/asset-models", map[string]any{"assetModelName": "Child"}, 409, "ResourceAlreadyExistsException")
	if r.body["resourceId"] != child {
		t.Fatalf("existing model members %v", r.body)
	}
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "other", "assetModelId": child}, 409, "ResourceAlreadyExistsException")
	// A model may name itself as its own child through a supplied ID.
	self := "22222222-2222-4222-8222-222222222222"
	l.ok("POST", "/asset-models", map[string]any{"assetModelName": "Tree", "assetModelId": self,
		"assetModelHierarchies": []any{map[string]any{"name": "sub", "childAssetModelId": self}}})
	// Asset inputs.
	l.refused("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": child, "assetExternalId": "ext-1"}, 400, "InvalidRequestException")
	l.refused("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": "externalId:child"}, 400, "InvalidRequestException")
	l.refused("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": "11111111-1111-4111-8111-111111111111"}, 404, "ResourceNotFoundException")
	a := l.asset("A", child)
	l.refused("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": child, "assetId": a}, 409, "ResourceAlreadyExistsException")
	expect(t, l.call("GET", "/assets/externalId:x", nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/assets/11111111-1111-4111-8111-111111111111", nil), 404, "ResourceNotFoundException")
	l.refused("DELETE", "/asset-models/"+child+"?clientToken=11111111-1111-4111-8111-111111111111", nil, 409, "ConflictingOperationException")
	expect(t, l.call("DELETE", "/asset-models/"+self, nil), 202, "")
	// Batch put shape rules.
	l.refused("POST", "/properties", map[string]any{"entries": []any{}}, 400, "InvalidRequestException")
	var many []any
	for i := 0; i <= swMaxEntries; i++ {
		many = append(many, swEntryOf(fmt.Sprintf("e%d", i), a, a, swTQV(l.now, map[string]any{"doubleValue": 1.0}, "")))
	}
	l.refused("POST", "/properties", map[string]any{"entries": many}, 400, "InvalidRequestException")
	l.refused("POST", "/properties", map[string]any{"entries": []any{swEntryOf("e", a, a, swTQV(l.now, map[string]any{"doubleValue": 1.0}, "")), swEntryOf("e", a, a, swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))}}, 400, "InvalidRequestException")
	l.refused("POST", "/properties", map[string]any{"entries": []any{map[string]any{"entryId": "e", "propertyAlias": "/x", "propertyValues": []any{swTQV(l.now, map[string]any{"doubleValue": 1.0}, "")}}}}, 400, "InvalidRequestException")
	l.refused("POST", "/properties", map[string]any{"entries": []any{map[string]any{"entryId": "e", "assetId": a, "propertyValues": []any{swTQV(l.now, map[string]any{"doubleValue": 1.0}, "")}}}}, 400, "InvalidRequestException")
	var tqvs []any
	for i := 0; i <= swMaxTQVs; i++ {
		tqvs = append(tqvs, swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))
	}
	l.refused("POST", "/properties", map[string]any{"entries": []any{swEntryOf("e", a, a, tqvs...)}}, 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/latest?propertyAlias=/x", nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/latest?assetId="+a, nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/latest?assetId="+a+"&propertyId=00000000-0000-0000-0000-000000000000", nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/latest?assetId="+a+"&propertyId=11111111-1111-4111-8111-111111111111", nil), 404, "ResourceNotFoundException")
	expect(t, l.call("GET", "/properties/latest?assetId=11111111-1111-4111-8111-111111111111&propertyId="+a, nil), 404, "ResourceNotFoundException")
}

func TestSiteWiseEntriesReportMissingAndInactiveResources(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("Valve", []any{swMeasurement("open", "BOOLEAN")}, nil)
	valve := l.asset("Valve 1", model)
	fresh := str(l.ok("POST", "/assets", map[string]any{"assetName": "new", "assetModelId": model})["assetId"])
	v := swTQV(l.now, map[string]any{"booleanValue": true}, "")
	codes := errorCodes(l.put([]any{
		swEntryOf("missing-asset", "11111111-1111-4111-8111-111111111111", ids["open"], v),
		swEntryOf("missing-property", valve, "11111111-1111-4111-8111-111111111111", v),
		swEntryOf("creating", fresh, ids["open"], v),
		swEntryOf("ok", valve, ids["open"], v),
	}, false))
	want := map[string][]string{"missing-asset": {"ResourceNotFoundException"}, "missing-property": {"ResourceNotFoundException"},
		"creating": {"ConflictingOperationException"}}
	if fmt.Sprint(codes) != fmt.Sprint(want) || l.values(valve, ids["open"]) != 1 {
		t.Fatalf("entry errors %v", codes)
	}
	// Queries need an ACTIVE asset.
	expect(t, l.call("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": fresh, "propertyId": ids["open"]}), nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/properties/history?"+swQuery(map[string]string{"assetId": fresh, "propertyId": ids["open"]}), nil), 400, "InvalidRequestException")
}

func TestSiteWiseAssociationRules(t *testing.T) {
	l := newSWLab(t)
	leaf, _ := l.model("Leaf", []any{swMeasurement("m", "DOUBLE")}, nil)
	other, _ := l.model("Other", nil, nil)
	self := "33333333-3333-4333-8333-333333333333"
	l.ok("POST", "/asset-models", map[string]any{"assetModelName": "Node", "assetModelId": self,
		"assetModelHierarchies": []any{map[string]any{"name": "nodes", "childAssetModelId": self}, map[string]any{"name": "leaves", "childAssetModelId": leaf}}})
	l.settle()
	model := l.ok("GET", "/asset-models/"+self, nil)
	hier := map[string]string{}
	for _, h := range model["assetModelHierarchies"].([]any) {
		hier[str(h.(map[string]any)["name"])] = str(h.(map[string]any)["id"])
	}
	a, b, c := l.asset("A", self), l.asset("B", self), l.asset("C", self)
	x := l.asset("X", leaf)
	o := l.asset("O", other)
	fresh := str(l.ok("POST", "/assets", map[string]any{"assetName": "new", "assetModelId": leaf})["assetId"])
	assoc := func(parent, hierarchy, child string) reply {
		return l.call("POST", "/assets/"+parent+"/associate", map[string]any{"hierarchyId": hierarchy, "childAssetId": child})
	}
	expect(t, assoc(a, hier["nodes"], b), 200, "")
	expect(t, assoc(b, hier["nodes"], c), 200, "")
	before := l.snapshot()
	for _, r := range []reply{
		assoc(c, hier["nodes"], a),                          // a cycle
		assoc(a, hier["nodes"], a),                          // itself
		assoc(a, hier["nodes"], c),                          // c already has a parent
		assoc(a, hier["leaves"], o),                         // wrong child model
		assoc(a, "44444444-4444-4444-8444-444444444444", x), // unknown hierarchy
		assoc(a, "externalId:h", x),                         // external ID
	} {
		expect(t, r, 400, "InvalidRequestException")
	}
	expect(t, assoc(a, hier["leaves"], "11111111-1111-4111-8111-111111111111"), 404, "ResourceNotFoundException")
	expect(t, assoc("11111111-1111-4111-8111-111111111111", hier["leaves"], x), 404, "ResourceNotFoundException")
	r := assoc(a, hier["leaves"], fresh)
	expect(t, r, 409, "ConflictingOperationException")
	if r.body["resourceId"] != fresh {
		t.Fatalf("conflict members %v", r.body)
	}
	if l.snapshot() != before {
		t.Fatal("a refused association changed the store")
	}
	expect(t, l.call("POST", "/assets/"+a+"/disassociate", map[string]any{"hierarchyId": hier["leaves"], "childAssetId": "11111111-1111-4111-8111-111111111111"}), 404, "ResourceNotFoundException")
	expect(t, l.call("GET", "/assets/"+a+"/hierarchies?hierarchyId=44444444-4444-4444-8444-444444444444", nil), 400, "InvalidRequestException")
	if got := l.ok("GET", "/assets/"+a+"/hierarchies?hierarchyId="+hier["leaves"], nil)["assetSummaries"].([]any); len(got) != 0 {
		t.Fatalf("leaves %v", got)
	}
	if got := l.ok("GET", "/assets/"+a+"/hierarchies?traversalDirection=PARENT", nil)["assetSummaries"].([]any); len(got) != 0 {
		t.Fatalf("root has a parent %v", got)
	}
	top := l.ok("GET", "/assets?filter=TOP_LEVEL&assetModelId="+self, nil)["assetSummaries"].([]any)
	if len(top) != 1 || top[0].(map[string]any)["id"] != a {
		t.Fatalf("top-level %v", top)
	}
	// The child quota counts the parent's children inside the transaction.
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iotsitewise','us-east-1','asset','',printf('f%%05d',i),'filler',printf('arn:aws:iotsitewise:us-east-1:000000000000:asset/f%%05d',i),'{"Model":"%s","Phase":"CREATING","Since":0,"CreatedMS":0,"UpdatedMS":0}','{}',100000+i,1 FROM n`, swMaxChildren-2, leaf),
		fmt.Sprintf(`INSERT INTO aws_sitewise_links SELECT arn,'arn:aws:iotsitewise:us-east-1:000000000000:asset/%s','%s',seq FROM aws_catalog_resources WHERE name='filler'`, a, hier["leaves"]))
	expect(t, assoc(a, hier["leaves"], x), 200, "")
	y := l.asset("Y", leaf)
	expect(t, assoc(a, hier["leaves"], y), 410, "LimitExceededException")
}

func TestSiteWiseRegionsAreIsolated(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("M", []any{swMeasurement("m", "DOUBLE")}, nil)
	asset := l.asset("A", model)
	l.put([]any{swEntryOf("e", asset, ids["m"], swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))}, false)
	other := func(method, path string, in any) reply { return l.in("ap-northeast-1", method, path, in) }
	if got := other("GET", "/asset-models", nil).body["assetModelSummaries"].([]any); len(got) != 0 {
		t.Fatalf("models leaked %v", got)
	}
	expect(t, other("GET", "/asset-models/"+model, nil), 404, "ResourceNotFoundException")
	expect(t, other("GET", "/assets/"+asset, nil), 404, "ResourceNotFoundException")
	expect(t, other("DELETE", "/assets/"+asset, nil), 404, "ResourceNotFoundException")
	expect(t, other("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": asset, "propertyId": ids["m"]}), nil), 404, "ResourceNotFoundException")
	expect(t, other("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": model}), 404, "ResourceNotFoundException")
	got := other("POST", "/properties", map[string]any{"entries": []any{swEntryOf("e", asset, ids["m"], swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))}})
	if codes := errorCodes(got.body["errorEntries"].([]any)); !slices.Equal(codes["e"], []string{"ResourceNotFoundException"}) {
		t.Fatalf("cross-Region ingest %v", got.body)
	}
	// The same name is free in another Region.
	expect(t, other("POST", "/asset-models", map[string]any{"assetModelName": "M"}), 202, "")
	expect(t, other("GET", "/tags?resourceArn="+url.QueryEscape("arn:aws:iotsitewise:us-east-1:000000000000:asset/"+asset), nil), 404, "")
}

func TestSiteWiseStateSurvivesARestart(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("M", []any{swMeasurement("m", "DOUBLE")}, nil)
	asset := str(l.ok("POST", "/assets", map[string]any{"assetName": "A", "assetModelId": model, "tags": map[string]any{"k": "v"}})["assetId"])
	l.settle()
	at := l.now.Add(-time.Minute)
	l.put([]any{swEntryOf("e", asset, ids["m"], swTQV(at.Add(123456789*time.Nanosecond), map[string]any{"doubleValue": 0.1}, ""))}, false)
	engine, err := New(l.db, l.engine.cfg, []*Service{iotSiteWise})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	v := l.ok("GET", "/properties/latest?"+swQuery(map[string]string{"assetId": asset, "propertyId": ids["m"]}), nil)["propertyValue"].(map[string]any)
	ts := v["timestamp"].(map[string]any)
	if fmt.Sprint(v["value"].(map[string]any)["doubleValue"]) != "0.1" || fmt.Sprint(ts["offsetInNanos"]) != fmt.Sprint((at.Nanosecond()+123456789)%1e9) {
		t.Fatalf("value after restart %v", v)
	}
	tags := l.ok("GET", "/tags?resourceArn="+url.QueryEscape("arn:aws:iotsitewise:us-east-1:000000000000:asset/"+asset), nil)["tags"].(map[string]any)
	if tags["k"] != "v" {
		t.Fatalf("tags after restart %v", tags)
	}
}

func TestSiteWiseRowsOfThePreviousReleaseStillWork(t *testing.T) {
	l := newSWLab(t)
	// A gateway and logging options exactly as the previous generic release stored them.
	inject(t, l.db,
		`INSERT INTO aws_catalog_resources VALUES('iotsitewise','us-east-1','gateway','','55555555-5555-4555-8555-555555555555','old','arn:aws:iotsitewise:us-east-1:000000000000:gateway/55555555-5555-4555-8555-555555555555','{"creationDate":"2026-11-01T00:00:00Z","gatewayArn":"arn:aws:iotsitewise:us-east-1:000000000000:gateway/55555555-5555-4555-8555-555555555555","gatewayCapabilitySummaries":[],"gatewayId":"55555555-5555-4555-8555-555555555555","gatewayName":"old","gatewayPlatform":{"greengrassV2":{"coreDeviceThingName":"core"}},"lastUpdateDate":"2026-11-01T00:00:00Z"}','{}',1,1)`,
		`UPDATE aws_catalog_sequence SET next=2`)
	gw := l.ok("GET", "/20200301/gateways/55555555-5555-4555-8555-555555555555", nil)
	if gw["gatewayName"] != "old" {
		t.Fatalf("old gateway %v", gw)
	}
	if got := l.ok("GET", "/asset-models", nil)["assetModelSummaries"].([]any); len(got) != 0 {
		t.Fatalf("models %v", got)
	}
	l.ok("PUT", "/20200301/gateways/55555555-5555-4555-8555-555555555555", map[string]any{"gatewayName": "renamed"})
	l.model("M", nil, nil)
	expect(t, l.call("DELETE", "/20200301/gateways/55555555-5555-4555-8555-555555555555", nil), 200, "")
}

func TestSiteWiseDamagedRowsAreReportedAndKept(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("M", []any{swMeasurement("m", "DOUBLE")}, []any{})
	asset := l.asset("A", model)
	l.put([]any{swEntryOf("e", asset, ids["m"], swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))}, false)
	check := func(calls [][3]string) {
		t.Helper()
		before := l.snapshot()
		for _, c := range calls {
			var body any
			if c[2] != "" {
				_ = json.Unmarshal([]byte(c[2]), &body)
			}
			if r := l.call(c[0], c[1], body); r.status != 500 {
				t.Fatalf("%s %s on a damaged row: %d %s", c[0], c[1], r.status, r.raw)
			}
		}
		if l.snapshot() != before {
			t.Fatal("a damaged row was changed")
		}
	}
	latest := "/properties/latest?" + swQuery(map[string]string{"assetId": asset, "propertyId": ids["m"]})
	// A damaged child asset, and a damaged model beside the one being deleted.
	childModel, _ := l.model("Kid", nil, nil)
	parentModel, pids := l.model("Parent", nil, []any{map[string]any{"name": "kids", "childAssetModelId": childModel}})
	parent, kid := l.asset("P", parentModel), l.asset("K", childModel)
	spare, _ := l.model("Spare", nil, nil)
	token := "client-token-0000000000000000000000007"
	replayed := l.ok("POST", "/assets", map[string]any{"assetName": "R", "assetModelId": childModel, "clientToken": token})
	inject(t, l.db, fmt.Sprintf(`UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE id IN ('%s','%s','%s')`, kid, parentModel, str(replayed["assetId"])))
	check([][3]string{{"POST", "/assets/" + parent + "/associate", fmt.Sprintf(`{"hierarchyId":%q,"childAssetId":%q}`, pids["kids"], kid)},
		{"DELETE", "/asset-models/" + spare, ""},
		{"POST", "/assets", fmt.Sprintf(`{"assetName":"R","assetModelId":%q,"clientToken":%q}`, childModel, token)}})
	modelToken := "client-token-0000000000000000000000008"
	replayedModel := l.ok("POST", "/asset-models", map[string]any{"assetModelName": "RM", "clientToken": modelToken})
	inject(t, l.db, fmt.Sprintf(`UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE id='%s'`, str(replayedModel["assetModelId"])))
	check([][3]string{{"POST", "/asset-models", fmt.Sprintf(`{"assetModelName":"RM","clientToken":%q}`, modelToken)}})
	inject(t, l.db, `UPDATE aws_sitewise_values SET value='{}'`)
	check([][3]string{{"GET", latest, ""}, {"GET", "/properties/history?" + swQuery(map[string]string{"assetId": asset, "propertyId": ids["m"]}), ""}})
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE kind='asset'`)
	put := fmt.Sprintf(`{"entries":[{"entryId":"e","assetId":%q,"propertyId":%q,"propertyValues":[{"value":{"doubleValue":1},"timestamp":{"timeInSeconds":%d}}]}]}`, asset, ids["m"], l.now.Unix())
	check([][3]string{{"GET", "/assets/" + asset, ""}, {"GET", "/assets?assetModelId=" + model, ""}, {"POST", "/properties", put}, {"GET", latest, ""}})
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Phase":""}' WHERE kind='assetModel'`)
	check([][3]string{{"GET", "/asset-models/" + model, ""}, {"GET", "/asset-models", ""},
		{"POST", "/assets", fmt.Sprintf(`{"assetName":"x","assetModelId":%q}`, model)}})
}

func TestSiteWiseAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	l := newSWLab(t)
	child, ids := l.model("Child", []any{swMeasurement("m", "DOUBLE")}, nil)
	parentModel, pids := l.model("Parent", nil, []any{map[string]any{"name": "kids", "childAssetModelId": child}})
	parent, kid := l.asset("P", parentModel), l.asset("K", child)
	arn := func(kind, id string) string { return "arn:aws:iotsitewise:us-east-1:000000000000:" + kind + "/" + id }
	missing := "11111111-1111-4111-8111-111111111111"
	cases := []struct {
		method, path, action, resource string
		in                             any
	}{
		{"POST", "/asset-models", "iotsitewise:CreateAssetModel", "*", map[string]any{"assetModelName": "n"}},
		{"GET", "/asset-models/" + child, "iotsitewise:DescribeAssetModel", arn("asset-model", child), nil},
		{"GET", "/asset-models/" + missing, "iotsitewise:DescribeAssetModel", arn("asset-model", missing), nil},
		{"GET", "/asset-models", "iotsitewise:ListAssetModels", "*", nil},
		{"DELETE", "/asset-models/" + parentModel, "iotsitewise:DeleteAssetModel", arn("asset-model", parentModel), nil},
		{"POST", "/assets", "iotsitewise:CreateAsset", arn("asset-model", child), map[string]any{"assetName": "n", "assetModelId": child}},
		{"GET", "/assets/" + kid, "iotsitewise:DescribeAsset", arn("asset", kid), nil},
		{"GET", "/assets/" + missing, "iotsitewise:DescribeAsset", arn("asset", missing), nil},
		{"GET", "/assets?assetModelId=" + child, "iotsitewise:ListAssets", arn("asset-model", child), nil},
		{"GET", "/assets?filter=TOP_LEVEL", "iotsitewise:ListAssets", "*", nil},
		{"DELETE", "/assets/" + kid, "iotsitewise:DeleteAsset", arn("asset", kid), nil},
		{"POST", "/assets/" + parent + "/associate", "iotsitewise:AssociateAssets", arn("asset", parent), map[string]any{"hierarchyId": pids["kids"], "childAssetId": kid}},
		{"POST", "/assets/" + parent + "/disassociate", "iotsitewise:DisassociateAssets", arn("asset", parent), map[string]any{"hierarchyId": pids["kids"], "childAssetId": kid}},
		{"GET", "/assets/" + parent + "/hierarchies", "iotsitewise:ListAssociatedAssets", arn("asset", parent), nil},
		{"GET", "/properties/latest?" + swQuery(map[string]string{"assetId": kid, "propertyId": ids["m"]}), "iotsitewise:GetAssetPropertyValue", arn("asset", kid), nil},
		{"GET", "/properties/history?" + swQuery(map[string]string{"assetId": kid, "propertyId": ids["m"]}), "iotsitewise:GetAssetPropertyValueHistory", arn("asset", kid), nil},
		{"GET", "/properties/latest?" + swQuery(map[string]string{"assetId": missing, "propertyId": ids["m"]}), "iotsitewise:GetAssetPropertyValue", arn("asset", missing), nil},
	}
	for _, c := range cases {
		key := c.action + " " + c.resource
		for _, decision := range []string{"explicit-deny", "implicit-deny"} {
			l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action+" "+resource == key {
					return decision, nil
				}
				return l.policy.authorize(ctx, principal, action, resource)
			}
			before := l.snapshot()
			r := l.call(c.method, c.path, c.in)
			if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision || l.snapshot() != before {
				t.Fatalf("%s %s with %s on %s: %d %s", c.method, c.path, decision, key, r.status, r.raw)
			}
		}
	}
	l.engine.cfg.Authorize = l.policy.authorize
	// BatchPutAssetPropertyValue authorizes each entry on its own.
	l.policy.deny = map[string]bool{"iotsitewise:BatchPutAssetPropertyValue " + arn("asset", kid): true}
	other := l.asset("K2", child)
	v := swTQV(l.now, map[string]any{"doubleValue": 1.0}, "")
	codes := errorCodes(l.put([]any{swEntryOf("denied", kid, ids["m"], v), swEntryOf("allowed", other, ids["m"], v)}, false))
	if !slices.Equal(codes["denied"], []string{"AccessDeniedException"}) || len(codes) != 1 || l.values(kid, ids["m"]) != 0 || l.values(other, ids["m"]) != 1 {
		t.Fatalf("per-entry authorization %v", codes)
	}
	// A missing asset is denied the same way before it is looked up.
	l.policy.deny = map[string]bool{"iotsitewise:BatchPutAssetPropertyValue " + arn("asset", missing): true}
	codes = errorCodes(l.put([]any{swEntryOf("m", missing, ids["m"], v)}, false))
	if !slices.Equal(codes["m"], []string{"AccessDeniedException"}) {
		t.Fatalf("missing asset under deny %v", codes)
	}
	l.policy.deny = map[string]bool{}
	// Allowed calls check exactly the documented action.
	l.policy.calls = nil
	l.ok("POST", "/assets/"+parent+"/associate", map[string]any{"hierarchyId": pids["kids"], "childAssetId": kid})
	if !slices.Equal(l.policy.calls, []string{"simulator-admin iotsitewise:AssociateAssets " + arn("asset", parent)}) {
		t.Fatalf("associate calls %v", l.policy.calls)
	}
	// An authorizer failure is not a denial.
	l.policy.err = fmt.Errorf("policy store unavailable")
	if r := l.call("POST", "/properties", map[string]any{"entries": []any{swEntryOf("x", kid, ids["m"], v)}}); r.status != 500 {
		t.Fatalf("authorizer failure %d %s", r.status, r.raw)
	}
	l.policy.err = nil
}

func TestSiteWiseCreateWithTagsAuthorizesTagResource(t *testing.T) {
	l := newSWLab(t)
	model, _ := l.model("M", nil, nil)
	tags := map[string]any{"team": "a"}
	cases := []struct {
		path string
		in   map[string]any
		kind string
	}{
		{"/asset-models", map[string]any{"assetModelName": "tagged", "assetModelId": "66666666-6666-4666-8666-666666666666"}, "asset-model/66666666-6666-4666-8666-666666666666"},
		{"/assets", map[string]any{"assetName": "tagged", "assetModelId": model, "assetId": "77777777-7777-4777-8777-777777777777"}, "asset/77777777-7777-4777-8777-777777777777"},
		{"/20200301/gateways", map[string]any{"gatewayName": "gw", "gatewayPlatform": map[string]any{"greengrassV2": map[string]any{"coreDeviceThingName": "core"}}}, "gateway/"},
	}
	for _, c := range cases {
		tagged := map[string]any{"tags": tags}
		for k, v := range c.in {
			tagged[k] = v
		}
		for _, decision := range []string{"explicit-deny", "implicit-deny"} {
			l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action == "iotsitewise:TagResource" && strings.Contains(resource, c.kind) {
					return decision, nil
				}
				return l.policy.authorize(ctx, principal, action, resource)
			}
			before := l.snapshot()
			if r := l.call("POST", c.path, tagged); r.status != 403 || l.snapshot() != before {
				t.Fatalf("%s with tags under %s: %d %s", c.path, decision, r.status, r.raw)
			}
		}
		l.engine.cfg.Authorize = l.policy.authorize
		l.policy.calls = nil
		if r := l.call("POST", c.path, c.in); r.status >= 300 {
			t.Fatalf("%s without tags: %d %s", c.path, r.status, r.raw)
		}
		for _, call := range l.policy.calls {
			if strings.Contains(call, "TagResource") {
				t.Fatalf("%s without tags evaluated %s", c.path, call)
			}
		}
	}
	r := l.ok("POST", "/assets", map[string]any{"assetName": "t2", "assetModelId": model, "tags": tags})
	got := l.ok("GET", "/tags?resourceArn="+url.QueryEscape(str(r["assetArn"])), nil)["tags"].(map[string]any)
	if got["team"] != "a" {
		t.Fatalf("stored tags %v", got)
	}
}

func TestSiteWiseClientTokensReplayCreates(t *testing.T) {
	l := newSWLab(t)
	token := "client-token-0000000000000000000000001"
	in := map[string]any{"assetModelName": "M", "clientToken": token}
	first := l.ok("POST", "/asset-models", in)
	second := l.ok("POST", "/asset-models", in)
	if first["assetModelId"] != second["assetModelId"] {
		t.Fatalf("replay %v %v", first, second)
	}
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "other", "clientToken": token}, 400, "InvalidRequestException")
	l.settle()
	model := str(first["assetModelId"])
	a := l.ok("POST", "/assets", map[string]any{"assetName": "A", "assetModelId": model, "clientToken": token})
	if b := l.ok("POST", "/assets", map[string]any{"assetName": "A", "assetModelId": model, "clientToken": token}); a["assetId"] != b["assetId"] {
		t.Fatalf("asset replay %v %v", a, b)
	}
	l.refused("POST", "/assets", map[string]any{"assetName": "B", "assetModelId": model, "clientToken": token}, 400, "InvalidRequestException")
	// A token whose resource was deleted is refused rather than recreating.
	l.ok("DELETE", "/assets/"+str(a["assetId"]), nil)
	l.refused("POST", "/assets", map[string]any{"assetName": "A", "assetModelId": model, "clientToken": token}, 400, "InvalidRequestException")
	l.ok("DELETE", "/asset-models/"+model, nil)
	l.refused("POST", "/asset-models", in, 400, "InvalidRequestException")
	// After the token lifetime the token is free again.
	l.now = l.now.Add(25 * time.Hour)
	l.ok("POST", "/asset-models", in)
}

func TestSiteWiseQuotasOfModelsAndAssets(t *testing.T) {
	l := newSWLab(t)
	model, _ := l.model("M", nil, nil)
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iotsitewise','us-east-1','asset','',printf('f%%05d',i),'filler',printf('arn:aws:iotsitewise:us-east-1:000000000000:asset/f%%05d',i),'{"Model":"%s","Phase":"CREATING","Since":0,"CreatedMS":0,"UpdatedMS":0}','{}',100000+i,1 FROM n`, swMaxAssets, model))
	l.refused("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": model}, 410, "LimitExceededException")
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iotsitewise','us-east-1','assetModel','',printf('m%%05d',i),printf('m%%05d',i),printf('arn:aws:iotsitewise:us-east-1:000000000000:asset-model/m%%05d',i),'{"Properties":[],"Hierarchies":[],"Phase":"CREATING","Since":0,"CreatedMS":0,"UpdatedMS":0}','{}',200000+i,1 FROM n`, swMaxModels-1))
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "over"}, 410, "LimitExceededException")
	// The data-point cap of one property.
	inject(t, l.db, `DELETE FROM aws_catalog_resources WHERE name='filler' OR name LIKE 'm0%'`)
	small, ids := l.model("S", []any{swMeasurement("m", "DOUBLE")}, nil)
	asset := l.asset("A", small)
	base := l.now.Add(-time.Hour).Unix()
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_sitewise_values SELECT 'arn:aws:iotsitewise:us-east-1:000000000000:asset/%s','%s',%d-i,0,'GOOD','{"doubleValue":1}' FROM n`, swMaxPointsStore, asset, ids["m"], base))
	codes := errorCodes(l.put([]any{swEntryOf("e", asset, ids["m"], swTQV(l.now, map[string]any{"doubleValue": 2.0}, ""))}, false))
	if !slices.Equal(codes["e"], []string{"LimitExceededException"}) || l.values(asset, ids["m"]) != swMaxPointsStore {
		t.Fatalf("data point cap %v", codes)
	}
	// Replacing an existing point is not a new point.
	if got := l.put([]any{swEntryOf("r", asset, ids["m"], swTQV(time.Unix(base-1, 0), map[string]any{"doubleValue": 5.0}, ""))}, false); len(got) != 0 {
		t.Fatalf("replacement under the cap %v", got)
	}
}

func TestSiteWiseUnboundOperationsAnswer501(t *testing.T) {
	l := newSWLab(t)
	for _, c := range [][2]string{{"PUT", "/asset-models/11111111-1111-4111-8111-111111111111"}, {"POST", "/properties/batch/latest"},
		{"GET", "/properties/aggregates"}, {"PUT", "/assets/11111111-1111-4111-8111-111111111111"}, {"GET", "/assets/11111111-1111-4111-8111-111111111111/properties"},
		{"POST", "/portals"}, {"GET", "/properties/interpolated"}, {"POST", "/timeseries/associate/"}} {
		expect(t, l.call(c[0], c[1], map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestSiteWiseConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newSWLab(t)
	child, ids := l.model("Child", []any{swMeasurement("m", "DOUBLE")}, nil)
	parentModel, pids := l.model("Parent", nil, []any{map[string]any{"name": "kids", "childAssetModelId": child}})
	parent := l.asset("P", parentModel)
	var kids []string
	for i := 0; i < 4; i++ {
		kids = append(kids, l.asset(fmt.Sprintf("K%d", i), child))
	}
	var wg sync.WaitGroup
	replies := make(chan reply, 64)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			kid := kids[i%4]
			switch i % 4 {
			case 0:
				replies <- l.call("POST", "/assets/"+parent+"/associate", map[string]any{"hierarchyId": pids["kids"], "childAssetId": kid})
			case 1:
				replies <- l.call("POST", "/assets/"+parent+"/disassociate", map[string]any{"hierarchyId": pids["kids"], "childAssetId": kid})
			case 2:
				replies <- l.call("POST", "/properties", map[string]any{"entries": []any{swEntryOf("e", kid, ids["m"], swTQV(l.now, map[string]any{"doubleValue": float64(i)}, ""))}})
			default:
				replies <- l.call("DELETE", "/assets/"+kid, nil)
			}
		}(i)
	}
	wg.Wait()
	close(replies)
	for r := range replies {
		if r.status >= 500 {
			t.Fatalf("concurrent write failed internally: %d %s", r.status, r.raw)
		}
	}
}

func TestSiteWiseIdentifiersAndEchoedSettings(t *testing.T) {
	l := newSWLab(t)
	bad := "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz"
	zero := "00000000-0000-0000-0000-000000000000"
	for _, c := range [][2]string{
		{"GET", "/asset-models/" + bad}, {"DELETE", "/asset-models/" + zero}, {"GET", "/assets/" + zero}, {"DELETE", "/assets/" + bad},
		{"GET", "/assets?assetModelId=" + bad}, {"GET", "/assets/" + bad + "/hierarchies"},
		{"GET", "/assets/11111111-1111-4111-8111-111111111111/hierarchies?hierarchyId=" + bad},
	} {
		expect(t, l.call(c[0], c[1], nil), 400, "InvalidRequestException")
	}
	for _, in := range []map[string]any{
		{"hierarchyId": bad, "childAssetId": "11111111-1111-4111-8111-111111111111"},
		{"hierarchyId": "11111111-1111-4111-8111-111111111111", "childAssetId": zero},
	} {
		expect(t, l.call("POST", "/assets/11111111-1111-4111-8111-111111111111/associate", in), 400, "InvalidRequestException")
	}
	req := httptest.NewRequest("DELETE", "/asset-models/11111111-1111-4111-8111-111111111111", nil)
	req.Header.Set("Match-For-Version-Type", "LATEST")
	sign(req, "iotsitewise", "us-east-1")
	expect(t, l.do(req), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/assets/11111111-1111-4111-8111-111111111111/hierarchies", nil), 404, "ResourceNotFoundException")
	expect(t, l.call("GET", "/asset-models?nextToken=AAAA", nil), 400, "InvalidRequestException")
	expect(t, l.call("GET", "/assets/11111111-1111-4111-8111-111111111111/hierarchies?nextToken=AAAA", nil), 400, "InvalidRequestException")
	// Descriptions and the forwarding configuration round-trip.
	child, _ := l.model("Child", nil, nil)
	in := map[string]any{"assetModelName": "Echo", "assetModelDescription": "echo model",
		"assetModelProperties": []any{map[string]any{"name": "m", "dataType": "DOUBLE", "type": map[string]any{"measurement": map[string]any{
			"processingConfig": map[string]any{"forwardingConfig": map[string]any{"state": "DISABLED"}}}}}},
		"assetModelHierarchies": []any{map[string]any{"name": "kids", "childAssetModelId": child}}}
	id := str(l.ok("POST", "/asset-models", in)["assetModelId"])
	l.settle()
	model := l.ok("GET", "/asset-models/"+id, nil)
	if fmt.Sprint(model["assetModelProperties"].([]any)[0].(map[string]any)["type"]) != "map[measurement:map[processingConfig:map[forwardingConfig:map[state:DISABLED]]]]" {
		t.Fatalf("forwarding %v", model["assetModelProperties"])
	}
	if s := l.ok("GET", "/asset-models", nil)["assetModelSummaries"].([]any); s[1].(map[string]any)["description"] != "echo model" {
		t.Fatalf("model summary %v", s)
	}
	asset := str(l.ok("POST", "/assets", map[string]any{"assetName": "A", "assetModelId": id, "assetDescription": "echo asset"})["assetId"])
	l.settle()
	got := l.ok("GET", "/assets/"+asset, nil)
	if got["assetDescription"] != "echo asset" || len(got["assetHierarchies"].([]any)) != 1 {
		t.Fatalf("asset %v", got)
	}
	if s := l.ok("GET", "/assets?assetModelId="+id, nil)["assetSummaries"].([]any); s[0].(map[string]any)["description"] != "echo asset" {
		t.Fatalf("asset summary %v", s)
	}
	expect(t, l.call("POST", "/assets", map[string]any{"assetName": "bad\x01name", "assetModelId": id}), 400, "InvalidRequestException")
	expect(t, l.call("POST", "/assets", map[string]any{"assetName": "x", "assetModelId": id, "assetId": zero}), 400, "InvalidRequestException")
	// A hierarchy ID may not repeat a property ID of the same model.
	dup := "99999999-9999-4999-8999-999999999999"
	expect(t, l.call("POST", "/asset-models", map[string]any{"assetModelName": "Dup",
		"assetModelProperties":  []any{map[string]any{"id": dup, "name": "m", "dataType": "DOUBLE", "type": map[string]any{"measurement": map[string]any{}}}},
		"assetModelHierarchies": []any{map[string]any{"id": dup, "name": "h", "childAssetModelId": child}}}), 400, "InvalidRequestException")
}

func TestSiteWiseEntryErrorsGroupTimestampsAndOrderWithinASecond(t *testing.T) {
	l := newSWLab(t)
	model, ids := l.model("M", []any{swMeasurement("m", "DOUBLE")}, nil)
	asset := l.asset("A", model)
	old := l.now.Add(-30 * 24 * time.Hour)
	got := l.put([]any{swEntryOf("e", asset, ids["m"], swTQV(old, map[string]any{"doubleValue": 1.0}, ""), swTQV(old.Add(time.Second), map[string]any{"doubleValue": 1.0}, ""))}, false)
	errs := got[0].(map[string]any)["errors"].([]any)
	if len(errs) != 1 || len(errs[0].(map[string]any)["timestamps"].([]any)) != 2 {
		t.Fatalf("grouped errors %v", got)
	}
	// A 36-character ID that is not a UUID fails its entry only.
	codes := errorCodes(l.put([]any{swEntryOf("bad", "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz", ids["m"], swTQV(l.now, map[string]any{"doubleValue": 1.0}, ""))}, false))
	if !slices.Equal(codes["bad"], []string{"InvalidRequestException"}) {
		t.Fatalf("bad ID %v", codes)
	}
	// Points of one second are ordered by their nanoseconds.
	base := l.now.Add(-time.Minute).Truncate(time.Second)
	l.put([]any{swEntryOf("n", asset, ids["m"], swTQV(base.Add(700*time.Millisecond), map[string]any{"doubleValue": 3.0}, ""),
		swTQV(base.Add(200*time.Millisecond), map[string]any{"doubleValue": 2.0}, ""))}, false)
	history := l.ok("GET", "/properties/history?"+swQuery(map[string]string{"assetId": asset, "propertyId": ids["m"]}), nil)["assetPropertyValueHistory"].([]any)
	if len(history) != 2 || fmt.Sprint(history[0].(map[string]any)["value"].(map[string]any)["doubleValue"]) != "2" {
		t.Fatalf("order within a second %v", history)
	}
}

func TestSiteWiseClientTokenBudgetAndBrokenLinks(t *testing.T) {
	l := newSWLab(t)
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_idempotency SELECT 'filler','us-east-1','Filler',printf('t%%d',i),'f','a',%d FROM n`, maxIdempotencyRows, l.now.Unix()))
	l.refused("POST", "/asset-models", map[string]any{"assetModelName": "M", "clientToken": "client-token-0000000000000000000000009"}, 410, "LimitExceededException")
	inject(t, l.db, `DELETE FROM aws_catalog_idempotency`)
	child, _ := l.model("C", nil, nil)
	parentModel, ids := l.model("P", nil, []any{map[string]any{"name": "kids", "childAssetModelId": child}})
	parent, kid := l.asset("P", parentModel), l.asset("K", child)
	l.ok("POST", "/assets/"+parent+"/associate", map[string]any{"hierarchyId": ids["kids"], "childAssetId": kid})
	// An asset row whose model is gone, and a link to a missing asset, are reported.
	inject(t, l.db, "PRAGMA foreign_keys=OFF", "UPDATE aws_sitewise_links SET child='arn:aws:iotsitewise:us-east-1:000000000000:asset/gone'", "PRAGMA foreign_keys=ON")
	if r := l.call("GET", "/assets/"+parent+"/hierarchies", nil); r.status != 500 {
		t.Fatalf("broken link %d %s", r.status, r.raw)
	}
	inject(t, l.db, "PRAGMA foreign_keys=OFF", fmt.Sprintf(`UPDATE aws_catalog_resources SET document=json_set(document,'$.Model','11111111-1111-4111-8111-111111111111') WHERE id='%s'`, kid), "PRAGMA foreign_keys=ON")
	if r := l.call("GET", "/assets/"+kid, nil); r.status != 500 {
		t.Fatalf("asset without model %d %s", r.status, r.raw)
	}
}
