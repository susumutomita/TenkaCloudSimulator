package catalog

import (
	"cmp"
	"database/sql"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Google Cloud Managed Lustre. No file system exists in the simulator, so an
// instance stays CREATING with the reason, its create operation waits, no
// mount point is ever returned, and what needs a file system is refused.

const (
	lustreAwaits  = "The simulator has no Lustre file system, so this instance stays CREATING and cannot be mounted."
	lustreMethods = "projects.locations.instances."
)

var managedLustre = &API{
	Key: "lustre.v1", Title: "Google Cloud Managed Lustre", Issues: []int{330}, Scope: "location",
	TypeURL: "type.googleapis.com/google.cloud.lustre.v1.",
	// The one published zone of the supported regions that the list of
	// supported locations leaves out:
	// https://docs.cloud.google.com/managed-lustre/docs/locations
	Unavailable: []string{"asia-northeast1-a"},
	Collections: []*Collection{
		{ID: "instances", Schema: "Instance", IDParam: "instanceId", Zonal: true, EveryLocation: true, Limit: 20, ProjectLimit: true,
			Permission: "lustre.instances", Awaits: lustreAwaits, Fit: lustreInstance,
			Generate: map[string]any{"uid": "$uid", "createTime": "$now", "updateTime": "$now", "state": "CREATING", "stateReason": lustreAwaits},
			Mutable:  []string{"description", "labels", "capacityGib", "maintenancePolicy", "accessRulesOptions"}},
	},
	Bindings: []Binding{
		{Method: lustreMethods + "create", Kind: Create, Collection: "instances", CheckQuery: computeRequestUUID, Check: storageAll(
			storageRefuse("it has no Cloud KMS key to find.", "kmsKey"),
			storageRefuse("it has no Compute Engine resource policy to find.", "placementPolicy"),
			storageRefuse("no Lustre version runs that could be upgraded.", "targetVersion"))},
		{Method: lustreMethods + "get", Kind: Get, Collection: "instances"},
		{Method: lustreMethods + "list", Kind: List, Collection: "instances"},
		{Method: lustreMethods + "patch", Kind: Patch, Collection: "instances", CheckQuery: computeRequestUUID},
		{Method: lustreMethods + "delete", Kind: Delete, Collection: "instances", CheckQuery: computeRequestUUID},
		{Method: "projects.locations.get", Kind: Get, Permission: "lustre.locations.get", Read: (*request).readZone},
		{Method: "projects.locations.list", Kind: List, Permission: "lustre.locations.list", Read: (*request).readZone, Refuse: []string{"filter", "extraLocationTypes"}},
		{Method: "projects.locations.operations.get", Kind: OperationGet},
		{Method: "projects.locations.operations.list", Kind: OperationList, Refuse: []string{"returnPartialSuccess"}},
	},
	Unserved: map[string]string{
		lustreMethods + "importData":            "It copies objects into a Lustre file system, and the simulator has none.",
		lustreMethods + "exportData":            "It copies files out of a Lustre file system, and the simulator has none.",
		lustreMethods + "mirrors.":              "A mirror copies objects into a Lustre file system, and the simulator has none.",
		lustreMethods + "directoryPolicies.":    "A directory policy applies to a directory of a Lustre file system, and the simulator has none.",
		lustreMethods + "rescheduleMaintenance": "No Lustre file system runs, so no maintenance is ever scheduled.",
		lustreMethods + "getIamPolicy":          "The simulator does not evaluate Google IAM policies.",
		lustreMethods + "setIamPolicy":          "The simulator does not evaluate Google IAM policies.",
		lustreMethods + "testIamPermissions":    "The simulator does not evaluate Google IAM policies.",
		"projects.locations.operations.cancel":  "Delete the instance to end its create operation.",
	},
	Bounds: []string{
		"No Lustre file system, network address or file data exists. An instance stays CREATING with the reason in stateReason, has no mountPoint, and its create operation waits until the instance is deleted.",
		"Capacity, performance tier, file system name, root squash rules and maintenance windows are checked as documented and stored. Changes finish at once because they change only the stored configuration; no maintenance runs.",
		"The network must be a VPC network of the simulator's Compute Engine. The private services access that Managed Lustre needs in it is not checked. Cloud KMS keys, placement policies and target versions are refused.",
		"importData, exportData, mirrors, directory policies, maintenance rescheduling and IAM policy methods return 501 with the reason.",
	},
}

// readZone serves locations.get and list of an API whose locations are zones.
func (q *request) readZone() (any, error) {
	zones := slices.DeleteFunc(Zones(q.e.cfg.Locations), func(zone string) bool { return slices.Contains(q.b.api.Unavailable, zone) })
	document := func(zone string) any {
		region, _ := zoneRegion(zone)
		return map[string]any{"name": "projects/" + q.e.cfg.Project + "/locations/" + zone, "locationId": zone, "labels": map[string]any{"cloud.googleapis.com/region": region}}
	}
	if q.bound.Kind == Get {
		if !slices.Contains(zones, q.location) {
			return nil, &status{"NOT_FOUND", fmt.Sprintf("Location '%s' was not found.", q.location)}
		}
		return document(q.location), nil
	}
	size, after, err := q.page(q.path, "locations")
	if err != nil {
		return nil, err
	}
	start := min(max(after, 0), int64(len(zones)))
	end := min(start+size, int64(len(zones)))
	items := []any{}
	for _, zone := range zones[start:end] {
		items = append(items, document(zone))
	}
	out := map[string]any{"locations": items}
	if end < int64(len(zones)) {
		out["nextPageToken"] = encodeCursor(pageToken{q.path, "locations", end})
	}
	return out, nil
}

// lustreTier is a performance tier: capacities up to threshold are multiples
// of step, which is also the smallest one, and larger ones multiples of wide.
type lustreTier struct{ step, threshold, wide, most int64 }

// lustreTiers are the tiers by throughput in MBps per TiB, and the Dynamic
// tier under 0: https://docs.cloud.google.com/managed-lustre/docs/performance-tiers
var lustreTiers = map[int64]lustreTier{
	1000: {9_000, 2_556_000, 72_000, 10_008_000},
	500:  {18_000, 5_112_000, 144_000, 20_016_000},
	250:  {36_000, 10_224_000, 288_000, 40_032_000},
	125:  {72_000, 20_448_000, 72_000, 20_448_000},
	0:    {472_000, 84_016_000, 472_000, 84_016_000},
}

var (
	lustreFilesystem = regexp.MustCompile(`^[A-Za-z0-9]{1,8}$`)
	lustreRuleName   = regexp.MustCompile(`^[A-Za-z0-9_]{1,16}$`)
	// The label rules of Google Cloud:
	// https://docs.cloud.google.com/resource-manager/docs/labels-overview
	googleLabelKey   = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
	googleLabelValue = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)
)

// lustreInstance checks an instance as it is about to be stored, so a create
// and an update obey the same rules.
func lustreInstance(q *request, tx *sql.Tx, previous, next map[string]any) error {
	if err := lustreCapacity(previous, next); err != nil {
		return err
	}
	labels := computeObject(next, "labels")
	for key, value := range labels {
		if text, _ := value.(string); len(labels) > 64 || !googleLabelKey.MatchString(key) || !googleLabelValue.MatchString(text) {
			return invalid("Field 'labels' takes at most 64 labels. Keys and values have at most 63 lowercase letters, digits, underscores and hyphens, and a key starts with a letter.")
		}
	}
	if options, given := next["accessRulesOptions"].(map[string]any); given {
		if err := lustreAccess(options); err != nil {
			return err
		}
	}
	policy := computeObject(next, "maintenancePolicy")
	weekly, exclusion := computeList(policy, "weeklyMaintenanceWindows"), computeList(policy, "maintenanceExclusionWindow")
	if len(weekly)+len(exclusion) == 0 {
		delete(next, "maintenancePolicy") // an empty policy removes the policy
	} else if err := lustreMaintenance(weekly, exclusion); err != nil {
		return err
	}
	if previous != nil {
		return nil // the rest of an instance never changes
	}
	if !lustreFilesystem.MatchString(computeText(next, "filesystem")) {
		return invalid("Field 'filesystem' must have 1 to 8 letters and digits.")
	}
	network := q.e.normalize(computeText(next, "network"))
	id, local := strings.CutPrefix(network, "projects/"+q.e.cfg.Project+"/global/networks/")
	if !local || !resourceID.MatchString(id) {
		return invalid("Field 'network' must be projects/%s/global/networks/{network}; the simulator has no other project.", q.e.cfg.Project)
	}
	next["network"] = network
	if found, err := Exists(tx, "compute", "networks", network); err != nil || found {
		return err
	}
	return &status{"NOT_FOUND", fmt.Sprintf("Referenced resource '%s' in field 'network' was not found.", network)}
}

// lustreCapacity checks the performance tier and the capacity. An instance
// never shrinks, and one within the small steps never grows beyond them:
// https://docs.cloud.google.com/managed-lustre/docs/increase-capacity
func lustreCapacity(previous, next map[string]any) error {
	mode := "DISABLED"
	if options, given := next["dynamicTierOptions"].(map[string]any); given {
		mode = computeText(options, "mode")
	}
	throughput, _ := computeNumber(next["perUnitStorageThroughput"])
	tier, known := lustreTiers[throughput]
	switch {
	case mode != "DISABLED" && mode != "DEFAULT_CACHE":
		return invalid("Field 'dynamicTierOptions.mode' must be DISABLED or DEFAULT_CACHE.")
	case mode == "DEFAULT_CACHE" && throughput != 0:
		return invalid("Field 'perUnitStorageThroughput' must be 0 or absent on the Dynamic tier.")
	case !known || mode == "DISABLED" && throughput == 0:
		return invalid("Field 'perUnitStorageThroughput' must be 125, 250, 500 or 1000 unless 'dynamicTierOptions.mode' is DEFAULT_CACHE.")
	}
	capacity, _ := computeNumber(next["capacityGib"])
	before, _ := computeNumber(previous["capacityGib"])
	step, least, most := tier.step, tier.step, tier.threshold
	if most < tier.most && (before > most || previous == nil && capacity > most) {
		step, least, most = tier.wide, (most/tier.wide+1)*tier.wide, tier.most
	}
	if least = max(least, before); capacity < least || capacity > most || capacity%step != 0 {
		return invalid("Field 'capacityGib' must be a multiple of %d from %d to %d for this instance. Capacity never decreases, and an instance created in the smaller steps of its tier cannot leave them.", step, least, most)
	}
	if previous == nil || capacity == before {
		return nil
	}
	for _, field := range []string{"maintenancePolicy", "accessRulesOptions"} {
		if mustJSON(previous[field]) != mustJSON(next[field]) {
			return invalid("A capacity increase and a change of '%s' cannot be combined in one request.", field)
		}
	}
	return nil
}

// lustreAccess checks the root squash settings:
// https://docs.cloud.google.com/managed-lustre/docs/ip-based-access-control
func lustreAccess(options map[string]any) error {
	mode := computeText(options, "defaultSquashMode")
	if mode != "NO_SQUASH" && mode != "ROOT_SQUASH" {
		return invalid("Field 'accessRulesOptions.defaultSquashMode' must be NO_SQUASH or ROOT_SQUASH.")
	}
	for _, field := range []string{"defaultSquashUid", "defaultSquashGid"} {
		if id, _ := computeNumber(options[field]); id < 0 || id > 0 && mode == "NO_SQUASH" {
			return invalid("Field 'accessRulesOptions.%s' must not be negative, and must not be set with NO_SQUASH.", field)
		}
	}
	for i, item := range computeList(options, "accessRules") {
		rule, _ := item.(map[string]any)
		at := fmt.Sprintf("accessRulesOptions.accessRules[%d]", i)
		ranges := []netip.Prefix{}
		for _, value := range computeList(rule, "ipAddressRanges") {
			prefix, err := computeCIDR(at+".ipAddressRanges", fmt.Sprint(value), true)
			if err != nil {
				return err
			}
			ranges = append(ranges, prefix)
		}
		if !lustreRuleName.MatchString(computeText(rule, "name")) || computeText(rule, "squashMode") != "NO_SQUASH" || len(ranges) == 0 {
			return invalid("Field '%s' needs a name of 1 to 16 letters, digits and underscores, the squashMode NO_SQUASH and at least one of ipAddressRanges.", at)
		}
		// Two ranges are disjoint or nested, so in this order a range that
		// overlaps any other one overlaps its neighbor.
		slices.SortFunc(ranges, func(a, b netip.Prefix) int {
			return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
		})
		for j := 1; j < len(ranges); j++ {
			if ranges[j-1].Overlaps(ranges[j]) {
				return invalid("Field '%s.ipAddressRanges' has the overlapping ranges %s and %s.", at, ranges[j-1], ranges[j])
			}
		}
	}
	return nil
}

// lustreMaintenance checks the maintenance windows:
// https://docs.cloud.google.com/managed-lustre/docs/maintenance-policies
func lustreMaintenance(weekly, exclusion []any) error {
	if len(weekly) > 1 || len(exclusion) > 1 {
		return invalid("Field 'maintenancePolicy' takes one weekly window and one exclusion window.")
	}
	clock := func(window map[string]any, field string) bool {
		at, given := window[field].(map[string]any)
		for part, end := range map[string]int64{"hours": 24, "minutes": 60, "seconds": 60, "nanos": 1e9} {
			n, _ := computeNumber(at[part])
			given = given && n >= 0 && n < end
		}
		return given
	}
	for _, item := range weekly {
		window, _ := item.(map[string]any)
		if day := computeText(window, "dayOfWeek"); day == "" || day == "DAY_OF_WEEK_UNSPECIFIED" || !clock(window, "startTime") {
			return invalid("Field 'maintenancePolicy.weeklyMaintenanceWindows[0]' needs a dayOfWeek and a startTime from 00:00 to 23:59.")
		}
	}
	for _, item := range exclusion {
		window, _ := item.(map[string]any)
		start, yearly, ok := lustreDate(computeObject(window, "startDate"))
		end, endYearly, endOK := lustreDate(computeObject(window, "endDate"))
		if yearly && end.Before(start) {
			end = end.AddDate(1, 0, 0) // a yearly window over the turn of the year
		}
		if !ok || !endOK || yearly != endYearly || !clock(window, "time") || end.Before(start) || end.Sub(start) > 14*24*time.Hour {
			return invalid("Field 'maintenancePolicy.maintenanceExclusionWindow[0]' needs a time, and a startDate and endDate at most two weeks apart, both with a year or both without one.")
		}
	}
	return nil
}

// lustreDate reads a google.type.Date with a month and a day. Without a year
// it recurs every year.
func lustreDate(value map[string]any) (day time.Time, yearly, ok bool) {
	year, _ := computeNumber(value["year"])
	month, _ := computeNumber(value["month"])
	number, _ := computeNumber(value["day"])
	if yearly = year == 0; yearly {
		year = 2000 // a leap year, so February 29 is a day
	}
	if year < 1 || year > 9999 || month < 1 || month > 12 || number < 1 || number > 31 {
		return day, yearly, false
	}
	day = time.Date(int(year), time.Month(month), int(number), 0, 0, 0, 0, time.UTC)
	return day, yearly, day.Day() == int(number) // February 30 is another day
}
