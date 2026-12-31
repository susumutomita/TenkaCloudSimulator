package iaas

import (
	"net/http"
	"slices"
)

// These are reference records, not writable IaaS resources. The zone names
// and IDs follow the SDK's types.ZoneIDs. The plans describe only the inputs
// the local Disk and Server handlers accept. There is no capacity signal.
type regionRow struct {
	ref
	Description string
}

type zoneRow struct {
	ref
	Description string
	IsDummy     bool
	Region      regionRow
}

type diskPlanSize struct {
	SizeMB, DisplaySize int
	DisplaySuffix       string
}

type diskPlanRow struct {
	ref
	Size []diskPlanSize
}

type serverPlanRow struct {
	ref
	CPU, MemoryMB int
	Commitment    string
}

var (
	tokyo    = regionRow{ref{"210", "東京"}, "東京"}
	ishikari = regionRow{ref{"310", "石狩"}, "石狩"}

	directories = map[string]directory{
		"region": newDirectory("Region", tokyo, ishikari),
		"zone": newDirectory("Zone",
			zoneRow{ref{"21001", "tk1a"}, "東京第1ゾーン", false, tokyo},
			zoneRow{ref{"21002", "tk1b"}, "東京第2ゾーン", false, tokyo},
			zoneRow{ref{"31001", "is1a"}, "石狩第1ゾーン", false, ishikari},
			zoneRow{ref{"31002", "is1b"}, "石狩第2ゾーン", false, ishikari},
			zoneRow{ref{"31003", "is1c"}, "石狩第3ゾーン", false, ishikari},
			zoneRow{ref{"29001", "tk1v"}, "Sandbox", true, tokyo}),
		"product/disk": newDirectory("DiskPlan",
			diskPlanRow{ref{"4", "SSDプラン"}, []diskPlanSize{{20480, 20, "GB"}}}),
		// ID 1 is a local lookup key. Server creation takes CPU and MemoryMB.
		"product/server": newDirectory("ServerPlan",
			serverPlanRow{ref{"1", "2コア 4GB"}, 2, 4096, "standard"}),
	}
)

// DirectoryOperations reports only GET routes backed by a directory.
func DirectoryOperations() []string {
	operations := make([]string, 0, 2*len(directories))
	for name := range directories {
		operations = append(operations, "GET /"+name, "GET /"+name+"/{id}")
	}
	slices.Sort(operations)
	return operations
}

type directory struct {
	kind
	rows []any
	byID map[string]any
}

func (r ref) directoryID() string { return r.ID }

// List, lookup and the search column schema share a single set of typed rows.
func newDirectory[T interface{ directoryID() string }](name string, first T, rest ...T) directory {
	d := directory{
		kind: kind{one: name, many: name + "s", limit: int64(1 + len(rest)), row: first},
		byID: make(map[string]any),
	}
	for _, row := range append([]T{first}, rest...) {
		d.rows = append(d.rows, row)
		d.byID[row.directoryID()] = row
	}
	return d
}

func (h *ResourceHandler) directoryRead(d directory, id int64, rest []string, method string) (action, string) {
	if len(rest) != 0 {
		return nil, ""
	}
	if method != http.MethodGet {
		return nil, http.MethodGet
	}
	if id == 0 {
		return h.search(d.kind, func(unit) ([]any, error) { return d.rows, nil }), http.MethodGet
	}
	return h.inside(func(unit, map[string]any) (reply, error) {
		row, ok := d.byID[idText(id)]
		if !ok {
			return reply{}, missing("%s not found", d.one)
		}
		return done(d.one, row), nil
	}), http.MethodGet
}
