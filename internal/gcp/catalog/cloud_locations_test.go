package catalog

import (
	"net/url"
	"strings"
	"testing"
)

func TestCloudLocationDirectory(t *testing.T) {
	// Even a catalog without Compute Engine must bind pages to this process.
	configured := []string{"global", "us-central1", "asia-northeast1"}
	h := newHarnessAt(t, configured, cloudLocationFinder)
	const root = "/cloudlocationfinder/v1/projects/tenkacloud-local/locations/global/cloudLocations"
	const condition = `cloud_location_type = CLOUD_LOCATION_TYPE_ZONE AND territory_code = "US"`
	page := root + "?pageSize=2&filter=" + url.QueryEscape(condition)
	first := h.ok("GET", page, nil)
	token := "&pageToken=" + first["nextPageToken"].(string)
	last := h.ok("GET", page+token, nil)
	if last["nextPageToken"] != nil || last["cloudLocations"].([]any)[1].(map[string]any)["displayName"] != "us-central1-f" {
		t.Fatal(last)
	}
	other := newHarnessAt(t, configured, cloudLocationFinder)
	expect(t, other.call("owner", "GET", page+token, nil), 400, "INVALID_ARGUMENT")
	for _, changed := range []string{
		strings.Replace(page, "US", "JP", 1), strings.Replace(page, "Size=2", "Size=1", 1),
		strings.Replace(page, "tenkacloud-local", "100000000001", 1),
	} {
		expect(t, h.call("owner", "GET", changed+token, nil), 400, "INVALID_ARGUMENT")
	}
	for _, filter := range []string{
		"territory_code=USA", "territory_code=JP AND", "territory_code=US territory_code=JP",
		"cloud_provider=unknown", "cloud_location_type=CLOUD_PROVIDER_GCP",
		`territory_code="JP"OR territory_code="US"`, `containing_cloud_location="gcp-us-central1"`,
		"carbon_free_energy_percentage > 75", strings.Repeat(" ", 1025),
	} {
		expect(t, h.call("owner", "GET", root+"?filter="+url.QueryEscape(filter), nil), 400, "INVALID_ARGUMENT")
	}
	if rows := h.ok("GET", root+"?filter=cloud_provider=CLOUD_PROVIDER_AWS", nil)["cloudLocations"].([]any); len(rows) != 0 {
		t.Fatal(rows)
	}
	for _, size := range []string{"-1", "2147483648"} {
		expect(t, h.call("owner", "GET", root+"?pageSize="+size, nil), 400, "INVALID_ARGUMENT")
	}
	if rows := h.ok("GET", root+"?pageSize=2147483647", nil)["cloudLocations"].([]any); len(rows) != 9 {
		t.Fatal(rows)
	}
	expect(t, h.call("owner", "GET", root+"/gcp-europe-west1", nil), 404, "NOT_FOUND")
	expect(t, h.call("owner", "GET", root+":search", nil), 501, "UNIMPLEMENTED")
}
