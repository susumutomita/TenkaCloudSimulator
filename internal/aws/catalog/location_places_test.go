package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// locPlaces supplies places as the operator does.
func (h *harness) locPlaces(set string) error {
	h.t.Helper()
	var places LocationPlaces
	if err := json.Unmarshal([]byte(set), &places); err != nil {
		h.t.Fatal(err)
	}
	_, err := h.engine.LocationSetPlaces(context.Background(), places)
	return err
}

// labels lists what a search found, with the share of the words where it is returned.
func labels(r reply) string {
	var out []string
	for _, item := range r.body["Results"].([]any) {
		result := item.(map[string]any)
		text := str(result["Text"])
		if place, ok := result["Place"].(map[string]any); ok {
			text = str(place["Label"])
		}
		if share, ok := result["Relevance"]; ok {
			text += "=" + fmt.Sprint(share)
		}
		out = append(out, text)
	}
	return strings.Join(out, "; ")
}

func TestLocationPlacesOfTheOperator(t *testing.T) {
	h := newLocationHarness(t)
	for name, source := range map[string]string{"esri": "Esri", "here": "Here", "grab": "Grab", "kept": "Grab"} {
		input := map[string]any{"IndexName": name, "DataSource": source, "DataSourceConfiguration": map[string]any{}}
		if name == "kept" {
			input["DataSourceConfiguration"] = map[string]any{"IntendedUse": "Storage"}
		}
		expect(t, h.loc("POST", "/places/v0/indexes", input), 200, "")
	}
	if use := lookupPath(h.loc("GET", "/places/v0/indexes/esri", nil).body, "DataSourceConfiguration.IntendedUse"); use != "SingleUse" {
		t.Fatalf("default IntendedUse %v", use)
	}
	search := func(index, kind string, input map[string]any) reply {
		return h.loc("POST", "/places/v0/indexes/"+index+"/search/"+kind, input)
	}
	// Without places nothing was searched, which is not "nothing found".
	none := search("esri", "text", map[string]any{"Text": "Paris"})
	expect(t, none, 400, "ValidationException")
	if none.body["reason"] != "Other" || !strings.Contains(none.raw, "operator has supplied none") {
		t.Fatalf("no data: %s", none.raw)
	}
	const places = `{"places": [
	 {"place": {"Label": "Paris, France", "Municipality": "Paris", "Country": "FRA", "Geometry": {"Point": [2.35, 48.85]}, "Categories": ["MunicipalityType"]}, "languages": {"ja": {"Label": "フランス パリ"}}},
	 {"place": {"Label": "Paris, Texas", "Municipality": "Paris", "Country": "USA", "Geometry": {"Point": [-95.55, 33.66]}, "Categories": ["MunicipalityType"], "TimeZone": {"Name": "America/Chicago", "Offset": -21600}}},
	 {"place": {"Label": "東京タワー, 港区", "Country": "JPN", "Geometry": {"Point": [139.7454, 35.6586]}, "Categories": ["PointOfInterestType", "Tourist Attraction"]}, "languages": {"en": {"Label": "Tokyo Tower, Minato"}}},
	 {"place": {"Label": "Munich, Germany", "Country": "DEU", "Geometry": {"Point": [11.58, 48.14]}, "Categories": ["MunicipalityType"]}}]}`
	if err := h.locPlaces(places); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		index, kind, want string
		input             map[string]any
	}{
		{"esri", "text", "Paris, France=1; Paris, Texas=1", map[string]any{"Text": "paris"}},
		{"esri", "text", "Paris, Texas=1; Paris, France=0.5", map[string]any{"Text": "Paris, Texas"}},
		{"esri", "text", "Paris, Texas=1; Paris, France=1", map[string]any{"Text": "Paris", "BiasPosition": []any{-96.8, 32.8}}},
		{"esri", "text", "Paris, Texas=1", map[string]any{"Text": "Paris", "FilterCountries": []any{"USA"}}},
		{"esri", "text", "フランス パリ=1", map[string]any{"Text": "Paris", "FilterBBox": []any{0.0, 40.0, 10.0, 50.0}, "Language": "ja-JP"}},
		{"esri", "text", "東京タワー, 港区=1", map[string]any{"Text": "東京", "FilterCategories": []any{"Tourist Attraction"}}},
		{"here", "text", "Tokyo Tower, Minato", map[string]any{"Text": "tower", "Language": "en"}},
		{"esri", "text", "", map[string]any{"Text": "Par"}},
		{"grab", "suggestions", "Paris, France; Paris, Texas", map[string]any{"Text": "par"}},
		{"grab", "suggestions", "Munich, Germany", map[string]any{"Text": "mun", "MaxResults": 1}}, // not Paris, a MunicipalityType
		{"grab", "position", "東京タワー, 港区; Munich, Germany", map[string]any{"Position": []any{139.7, 35.6}, "MaxResults": 2}},
	} {
		got := search(c.index, c.kind, c.input)
		expect(t, got, 200, "")
		if labels(got) != c.want || lookupPath(got.body, "Summary.DataSource") != locationPlaceSource {
			t.Errorf("%s %s %v: %s", c.index, c.kind, c.input, got.raw)
		}
	}
	// A PlaceId finds its place on every index of the data provider in the Region, until the data changes.
	first := search("here", "suggestions", map[string]any{"Text": "Paris", "MaxResults": 1}).body["Results"].([]any)[0].(map[string]any)
	id := str(first["PlaceId"])
	get := func(index string) reply {
		return h.loc("GET", "/places/v0/indexes/"+index+"/places/"+url.PathEscape(id), nil)
	}
	expect(t, get("esri"), 400, "ValidationException")
	expect(t, get("kept"), 400, "ValidationException")
	if place, _ := get("here").body["Place"].(map[string]any); place["Label"] != "Paris, France" || fmt.Sprint(place["SupplementalCategories"]) != "["+locationPlaceSource+"]" {
		t.Fatalf("place %v", place)
	}
	expect(t, search("kept", "suggestions", map[string]any{"Text": "Paris"}), 400, "ValidationException")
	expect(t, search("here", "text", map[string]any{"Text": "Paris", "FilterCategories": []any{"Zoo"}}), 400, "ValidationException")
	expect(t, search("esri", "text", map[string]any{"Text": "Paris", "BiasPosition": []any{0.0, 0.0}, "FilterBBox": []any{0.0, 0.0, 1.0, 1.0}}), 400, "ValidationException")
	// A refused set changes nothing.
	if err := h.locPlaces(strings.Replace(places, "Tourist Attraction", "Sightseeing", 1)); err == nil {
		t.Fatal("a category that no search can filter on was accepted")
	}
	expect(t, get("here"), 200, "")
	if err := h.locPlaces(strings.Replace(places, "48.85", "48.86", 1)); err != nil {
		t.Fatal(err)
	}
	expect(t, get("here"), 404, "ResourceNotFoundException")
	h.policy.deny["geo:SearchPlaceIndexForText arn:aws:geo:us-east-1:000000000000:place-index/ghost"] = true
	expect(t, search("ghost", "text", map[string]any{"Text": "Paris"}), 403, "AccessDeniedException")
	expect(t, search("other", "text", map[string]any{"Text": "Paris"}), 404, "ResourceNotFoundException")
}
