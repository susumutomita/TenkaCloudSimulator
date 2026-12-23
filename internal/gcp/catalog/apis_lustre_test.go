package catalog

import (
	"strings"
	"testing"
)

const lustreHere = "/lustre/v1/projects/tenkacloud-local/locations/"

// lustreBody is the request of the official guide with some fields replaced.
func lustreBody(fields map[string]any) map[string]any {
	body := map[string]any{"filesystem": "testfs", "perUnitStorageThroughput": "1000", "capacityGib": 9000, "network": "projects/tenkacloud-local/global/networks/vpc"}
	for key, value := range fields {
		body[key] = value
	}
	return body
}

func TestManagedLustreInstancesWaitForAFileSystem(t *testing.T) {
	h := newHarness(t, managedLustre, compute)
	zone := lustreHere + "us-central1-a"
	create, instance := zone+"/instances?instanceId=", zone+"/instances/scratch"
	object := func(fields ...any) map[string]any {
		out := map[string]any{}
		for i := 0; i < len(fields); i += 2 {
			out[fields[i].(string)] = fields[i+1]
		}
		return out
	}
	says := func(r reply, status int, parts ...string) reply {
		t.Helper()
		expect(t, r, status, "")
		for _, part := range parts {
			if !strings.Contains(r.raw, part) {
				t.Fatalf("no %s in %s", part, r.raw)
			}
		}
		return r
	}
	says(h.call("owner", "POST", create+"scratch", lustreBody(nil)), 404, "global/networks/vpc")
	h.ok("POST", ce+"/global/networks", object("name", "vpc", "autoCreateSubnetworks", false))

	id := "&requestId=6d5c84d6-7a8e-4d1d-9c33-2f0f6a5b9e01"
	created := says(h.call("owner", "POST", create+"scratch"+id, lustreBody(nil)), 200, `"done":false`, `"verb":"create"`, "no Lustre file system")
	operation := "/lustre/v1/" + created.body["name"].(string)
	if again := h.call("owner", "POST", create+"scratch"+id, lustreBody(nil)); again.raw != created.raw || created.body["response"] != nil {
		t.Fatal(created.raw, again.raw)
	}
	if got := says(h.call("owner", "GET", instance, nil), 200, `"state":"CREATING"`, `"stateReason":"The simulator has no Lustre`); got.body["mountPoint"] != nil {
		t.Fatal(got.raw)
	}
	// Nobody but the owner learns whether an instance exists.
	for _, path := range []string{instance, zone + "/instances/missing"} {
		says(h.call("outsider", "GET", path, nil), 403, "lustre.instances.get")
	}
	says(h.call("outsider", "GET", lustreHere+"us-central1-a", nil), 403, "lustre.locations.get")

	rule := func(ranges ...any) map[string]any {
		return object("defaultSquashMode", "ROOT_SQUASH", "defaultSquashUid", 65534, "accessRules",
			[]any{object("name", "dont_squash", "squashMode", "NO_SQUASH", "ipAddressRanges", ranges)})
	}
	window := func(start, end map[string]any) map[string]any {
		return object("maintenanceExclusionWindow", []any{object("startDate", start, "endDate", end, "time", object("hours", 0))})
	}
	for field, body := range map[string]map[string]any{
		"capacityGib":                    {"capacityGib": 10000},
		"from 2592000 to 10008000":       {"capacityGib": 2565000},
		"must be 125, 250, 500 or 1000":  {"perUnitStorageThroughput": 0, "capacityGib": 472000},
		"Dynamic tier":                   {"dynamicTierOptions": object("mode", "DEFAULT_CACHE")},
		"'filesystem'":                   {"filesystem": "lustre-fs"},
		"no other project":               {"network": "projects/other/global/networks/vpc"},
		"kmsKey":                         {"kmsKey": "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"},
		"labels":                         {"labels": object("Team", "a")},
		"192.168.0.0/16 and 192.168.0.0": {"accessRulesOptions": rule("192.168.0.0/24", "10.0.0.1", "192.168.0.0/16")},
		"defaultSquashUid":               {"accessRulesOptions": object("defaultSquashMode", "NO_SQUASH", "defaultSquashUid", 1)},
		"two weeks":                      {"maintenancePolicy": window(object("month", 12, "day", 24), object("month", 1, "day", 8))},
	} {
		says(h.call("owner", "POST", create+"bad", lustreBody(body)), 400, field)
	}
	says(h.call("owner", "POST", lustreHere+"asia-northeast1-a/instances?instanceId=bad", lustreBody(nil)), 400, "asia-northeast1-a")
	says(h.call("owner", "POST", instance+":importData", object()), 501, "the simulator has none")
	says(h.call("owner", "GET", instance+"/mirrors", nil), 501, "the simulator has none")

	// The examples of the guides, and the Dynamic tier in another zone.
	says(h.call("owner", "PATCH", instance+"?updateMask=description,accessRulesOptions,maintenancePolicy", object("description", "d", "accessRulesOptions", rule("192.100.1.10", "192.168.0.0/24"),
		"maintenancePolicy", window(object("month", 12, "day", 24), object("month", 1, "day", 7)))), 200, `"done":true`, "Only the stored configuration changed", `"state":"CREATING"`)
	says(h.call("owner", "PATCH", instance+"?updateMask=capacityGib,maintenancePolicy", object("capacityGib", "18000", "maintenancePolicy", object())), 400, "cannot be combined")
	says(h.call("owner", "PATCH", instance+"?updateMask=capacityGib", object("capacityGib", "18000")), 200, `"capacityGib":"18000"`)
	says(h.call("owner", "PATCH", instance+"?updateMask=capacityGib", object("capacityGib", "9000")), 400, "never decreases")
	says(h.call("owner", "PATCH", instance+"?updateMask=capacityGib", object("capacityGib", "2592000")), 400, "from 18000 to 2556000")
	says(h.call("owner", "PATCH", instance+"?updateMask=filesystem", object("filesystem", "other")), 400, "filesystem")
	if got := h.ok("PATCH", instance+"?updateMask=maintenancePolicy", object("maintenancePolicy", object())); got["response"].(map[string]any)["maintenancePolicy"] != nil {
		t.Fatal(got)
	}
	h.ok("POST", lustreHere+"asia-northeast1-b/instances?instanceId=tokyo", lustreBody(object("perUnitStorageThroughput", 0, "capacityGib", 472000, "dynamicTierOptions", object("mode", "DEFAULT_CACHE"))))
	if every := h.ok("GET", lustreHere+"-/instances?pageSize=1", nil); len(every["instances"].([]any)) != 1 || every["nextPageToken"] == nil {
		t.Fatal(every)
	}
	says(h.call("owner", "GET", lustreHere+"-/operations", nil), 400, "not supported")

	places := says(h.call("owner", "GET", strings.TrimSuffix(lustreHere, "/")+"?pageSize=5", nil), 200, "us-central1-f", `"cloud.googleapis.com/region":"asia-northeast1"`, "nextPageToken")
	rest := says(h.call("owner", "GET", strings.TrimSuffix(lustreHere, "/")+"?pageToken="+places.body["nextPageToken"].(string), nil), 200, "asia-northeast1-c")
	if strings.Contains(places.raw+rest.raw, "asia-northeast1-a") || rest.body["nextPageToken"] != nil {
		t.Fatal(places.raw, rest.raw)
	}
	says(h.call("owner", "GET", lustreHere+"us-central1", nil), 404)

	// A full operation log drops completed operations, never one that waits.
	if _, err := h.engine.store.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO gcp_catalog_operations SELECT 'lustre', 'filler/'||i, 'filler', '{}', 100000+i FROM n`, maxOperations); err != nil {
		t.Fatal(err)
	}
	h.ok("PATCH", instance+"?updateMask=description", object("description", "e"))
	says(h.call("owner", "GET", operation, nil), 200, `"done":false`)
	h.ok("DELETE", instance, nil)
	says(h.call("owner", "GET", operation, nil), 200, `"done":true`, `"error":{"code":10`, "deleted before")
	says(h.call("owner", "POST", create+"scratch"+id, lustreBody(nil)), 200, `"done":true`, "deleted before")
	// The log may drop it now; a repeated request still learns that it ended.
	if _, err := h.engine.store.db.Exec("DELETE FROM gcp_catalog_operations WHERE name=?", created.body["name"]); err != nil {
		t.Fatal(err)
	}
	says(h.call("owner", "POST", create+"scratch"+id, lustreBody(nil)), 200, `"done":true`, `"error":{"code":10`, `"statusMessage":"The resource was deleted before`)
	says(h.call("owner", "GET", instance, nil), 404)
}
