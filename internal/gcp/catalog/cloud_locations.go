package catalog

import (
	"math"
	"regexp"
	"slices"
	"strings"
)

var cloudLocationFinder = &API{
	Key: "cloudlocationfinder.v1", Title: "Cloud Location Finder", Issues: []int{317}, Scope: "location",
	TypeURL: "type.googleapis.com/google.cloud.locationfinder.v1.",
	Collections: []*Collection{
		{ID: "cloudLocations", Schema: "CloudLocation", Global: true, Permission: "cloudlocationfinder.cloudLocations"},
	},
	Bindings: []Binding{
		{Method: "projects.locations.cloudLocations.get", Kind: Get, Collection: "cloudLocations", Read: (*request).readCloudLocation},
		{Method: "projects.locations.cloudLocations.list", Kind: List, Collection: "cloudLocations", Read: (*request).readCloudLocation},
	},
	Unserved: map[string]string{
		"projects.locations.cloudLocations.search": "The simulator has no network latency measurements.",
	},
	Bounds: []string{
		"Read-only directory of configured Google Cloud regions and their Compute Engine zones under locations/global. No energy or latency estimates.",
		"Use equality on cloud_provider, cloud_location_type, territory_code or containing_cloud_location once each. Separate terms by spaces or AND.",
	},
}

// Use the same published zones as Compute Engine. Unknown regions must
// not acquire a territory, or appear in the directory without one.
var regionTerritory = map[string]string{
	"asia-northeast1": "JP", "europe-west1": "BE",
	"us-central1": "US", "us-east1": "US", "us-west1": "US",
}

func (q *request) readCloudLocation() (any, error) {
	filter, _ := q.params["filter"].(string)
	terms, err := q.cloudLocationFilter(filter)
	if err != nil {
		return nil, err
	}
	prefix := q.root() + "/cloudLocations/gcp-"
	regions := slices.Clone(q.e.cfg.Locations)
	slices.Sort(regions)
	rows := []map[string]any{}
	for _, region := range slices.Compact(regions) {
		territory, ok := regionTerritory[region]
		if !ok {
			continue
		}
		for _, name := range append([]string{region}, Zones([]string{region})...) {
			row := map[string]any{
				"name": prefix + name, "displayName": name, "territoryCode": territory,
				"cloudProvider": "CLOUD_PROVIDER_GCP", "cloudLocationType": "CLOUD_LOCATION_TYPE_REGION",
			}
			if name != region {
				row["cloudLocationType"] = "CLOUD_LOCATION_TYPE_ZONE"
				row["containingCloudLocation"] = prefix + region
			}
			if q.bound.Kind == Get {
				if q.path == row["name"] {
					return row, nil
				}
				continue
			}
			if terms.match(row) {
				rows = append(rows, row)
			}
		}
	}
	if q.bound.Kind == Get {
		return nil, &status{"NOT_FOUND", "Cloud location not found in the local directory."}
	}
	size, _ := q.params["pageSize"].(int64)
	if size < 0 || size > math.MaxInt32 {
		return nil, invalid("pageSize must be between 0 and %d.", math.MaxInt32)
	}
	if size == 0 {
		size = defaultPageSize
	}
	return q.directoryPage(rows, "cloudLocations", size, filter)
}

type locationTerms map[string]string

func (terms locationTerms) match(row map[string]any) bool {
	for field, value := range terms {
		if row[field] != value {
			return false
		}
	}
	return true
}

// A bounded subset of https://docs.cloud.google.com/location-finder/docs/syntax.
// Each match consumes a whole comparison. Reject any unparsed suffix.
var (
	locationTerm   = regexp.MustCompile(`^([a-z_]+)\s*=\s*("[a-zA-Z0-9_./:-]+"|[A-Z_]+)(?:\s+|$)`)
	locationParent = regexp.MustCompile(`^projects/[a-z0-9-]+/locations/global/cloudLocations/[a-z0-9-]+$`)
	territoryCode  = regexp.MustCompile(`^[A-Z]{2}$`)
)

func (q *request) cloudLocationFilter(filter string) (locationTerms, error) {
	if len(filter) > 1024 {
		return nil, invalid("The location filter exceeds 1024 bytes.")
	}
	terms := locationTerms{}
	remaining := strings.TrimSpace(filter)
	for remaining != "" {
		if len(terms) > 0 && strings.HasPrefix(remaining, "AND ") {
			remaining = strings.TrimSpace(remaining[4:])
		}
		m := locationTerm.FindStringSubmatch(remaining)
		if m == nil {
			return nil, invalid("Expected equality comparisons separated by spaces or AND.")
		}
		field := map[string]string{
			"territory_code": "territoryCode", "containing_cloud_location": "containingCloudLocation",
			"cloud_location_type": "cloudLocationType", "cloud_provider": "cloudProvider",
		}[m[1]]
		value := strings.Trim(m[2], `"`)
		valid := false
		switch field {
		case "territoryCode":
			valid = territoryCode.MatchString(value)
		case "containingCloudLocation":
			valid = locationParent.MatchString(value)
		case "cloudLocationType", "cloudProvider":
			valid = slices.Contains(q.b.model.Schemas["CloudLocation"].Properties[field].Enum, value)
		}
		if !valid || terms[field] != "" {
			return nil, invalid("Unknown, invalid or repeated cloud location filter %q.", m[1])
		}
		terms[field] = value
		remaining = remaining[len(m[0]):]
	}
	return terms, nil
}
