package catalog

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
)

// These selected facts come from Google's colocation and cross-cloud location
// tables dated 2026-11-10. See docs/gcp-interconnect-locations.md for sources.
// Both collections are immutable public reference data, sorted by resource name.
type interconnectLocation struct {
	name, city, zone, service string
	peers                     []string
}

var dedicatedLocations = []interconnectLocation{
	{name: "jnb-zone1-850", city: "Johannesburg", zone: "zone1"},
	{name: "jnb-zone2-850", city: "Johannesburg", zone: "zone2"},
	{name: "kix-zone1-1791", city: "Osaka", zone: "zone1"},
	{name: "kix-zone2-1791", city: "Osaka", zone: "zone2"},
	{name: "nrt-zone1-1893", city: "Tokyo", zone: "zone1"},
	{name: "nrt-zone2-1893", city: "Tokyo", zone: "zone2"},
}
var remoteLocations = []interconnectLocation{
	{name: "aws-eqos1", city: "Osaka", service: "Amazon Web Services", peers: []string{"kix-zone1-1791", "kix-zone2-1791"}},
	{name: "aws-tejb1", city: "Johannesburg", service: "Amazon Web Services", peers: []string{"jnb-zone1-850", "jnb-zone2-850"}},
	{name: "azure-equinix-osaka-os1", city: "Osaka", service: "Microsoft Azure", peers: []string{"kix-zone1-1791", "kix-zone2-1791"}},
	{name: "azure-equinix-tokyo-ty4", city: "Tokyo", service: "Microsoft Azure", peers: []string{"nrt-zone1-1893", "nrt-zone2-1893"}},
}

func (q *request) locationDocument(row interconnectLocation) map[string]any {
	root := q.root()
	result := map[string]any{
		"name": row.name, "city": row.city,
		"selfLink": q.link(root + "/" + q.bound.Collection + "/" + row.name),
	}
	defaults(q.b.model.Schemas[q.collection().Schema], result)
	if row.zone != "" {
		result["availabilityZone"] = row.zone
		return result
	}
	result["remoteService"] = row.service
	peers := make([]any, 0, len(row.peers))
	for _, name := range row.peers {
		peers = append(peers, map[string]any{"interconnectLocation": q.link(root + "/interconnectLocations/" + name)})
	}
	result["permittedConnections"] = peers
	return result
}

// A cursor belongs to this running team authority and to the exact read query.
// The data set is finite; checking the possible continuation offsets also
// rejects a well-formed token for any other path, page size or principal.
func (q *request) locationCursor(next int, size int64, selector string) string {
	mac := hmac.New(sha256.New, q.e.directoryPageKey)
	fmt.Fprintf(mac, "%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%d", q.subject, q.project, q.b.api.Key, q.path, size, selector, next)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (q *request) readInterconnectLocation() (any, error) {
	rows := dedicatedLocations
	if q.bound.Collection == "interconnectRemoteLocations" {
		rows = remoteLocations
	}
	if q.bound.Kind == Get {
		name := q.path[strings.LastIndexByte(q.path, '/')+1:]
		if !resourceID.MatchString(name) {
			return nil, invalid("Invalid location resource name.")
		}
		for _, row := range rows {
			if row.name == name {
				return q.locationDocument(row), nil
			}
		}
		return nil, &status{"NOT_FOUND", "Location not found in the published local directory."}
	}
	size, _ := q.params["maxResults"].(int64)
	if size < 0 || size > 500 {
		return nil, invalid("maxResults must be between 0 and 500.")
	}
	if size == 0 {
		size = 500
	}
	order, _ := q.params["orderBy"].(string)
	if order != "" && order != "name" {
		return nil, invalid("Only name ordering is supported for this directory.")
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, q.locationDocument(row))
	}
	out, err := q.directoryPage(items, "items", size, order)
	if err != nil {
		return nil, err
	}
	out["selfLink"] = q.link(q.path)
	defaults(q.b.model.Schemas[q.method.Response], out)
	return out, nil
}

// directoryPage is for small immutable directories. The selector includes
// the order or filter that determines which rows belong to this result.
func (q *request) directoryPage(rows []map[string]any, field string, size int64, selector string) (map[string]any, error) {
	start := 0
	if raw, present := q.params["pageToken"]; present {
		token, _ := raw.(string)
		for i := 1; i < len(rows); i++ {
			if hmac.Equal([]byte(token), []byte(q.locationCursor(i, size, selector))) {
				start = i
				break
			}
		}
		if start == 0 {
			return nil, invalid("Invalid or stale location page token.")
		}
	}
	end := start + int(min(size, int64(len(rows)-start)))
	out := map[string]any{field: rows[start:end]}
	if end < len(rows) {
		out["nextPageToken"] = q.locationCursor(end, size, selector)
	}
	return out, nil
}
