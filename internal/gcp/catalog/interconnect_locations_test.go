package catalog

import (
	"net/url"
	"strings"
	"testing"
)

func TestPublishedInterconnectLocationDirectories(t *testing.T) {
	h := newHarness(t, compute)
	root := ce + "/global/"
	tables := []struct {
		name string
		size int
		kind string
	}{
		{"interconnectLocations", 6, "compute#interconnectLocation"},
		{"interconnectRemoteLocations", 4, "compute#interconnectRemoteLocation"},
	}
	for _, tc := range tables {
		t.Run(tc.name, func(t *testing.T) {
			base := root + tc.name
			first := h.ok("GET", base+"?maxResults=2&orderBy=name", nil)
			cursor := first["nextPageToken"].(string)
			rows := first["items"].([]any)
			if first["kind"] != tc.kind+"List" || len(rows) != 2 {
				t.Fatal(first)
			}
			for cursor != "" {
				page := h.ok("GET", base+"?maxResults=2&orderBy=name&pageToken="+url.QueryEscape(cursor), nil)
				rows = append(rows, page["items"].([]any)...)
				cursor, _ = page["nextPageToken"].(string)
			}
			if len(rows) != tc.size {
				t.Fatal(rows)
			}
			last := ""
			for _, raw := range rows {
				item := raw.(map[string]any)
				name := item["name"].(string)
				if name <= last {
					t.Fatal("not in resource name order", name)
				}
				last = name
				detail := h.ok("GET", base+"/"+name, nil)
				if detail["name"] != name || detail["kind"] != tc.kind || detail["selfLink"] != computeLink("global/"+tc.name+"/"+name) || detail["status"] != nil || detail["id"] != nil {
					t.Fatal(detail)
				}
				if tc.name == "interconnectRemoteLocations" {
					if detail["remoteService"] == nil {
						t.Fatal(detail)
					}
					peers := detail["permittedConnections"].([]any)
					if len(peers) != 2 {
						t.Fatal(detail)
					}
					for _, peer := range peers {
						link := peer.(map[string]any)["interconnectLocation"].(string)
						value := h.ok("GET", strings.Replace(link, compute.SelfLink, "/compute/compute/v1/", 1), nil)
						if value["city"] != detail["city"] || value["availabilityZone"] == nil {
							t.Fatal(value, detail)
						}
					}
				}
			}
			missing := h.call("owner", "GET", base+"/absent", nil)
			expect(t, missing, 404, "NOT_FOUND")
			expect(t, h.call("other", "GET", base, nil), 403, "PERMISSION_DENIED")
			expect(t, h.call("owner", "GET", strings.Replace(base, "tenkacloud-local", "another-project", 1), nil), 403, "PERMISSION_DENIED")
			for _, suffix := range []string{"filter=name", "returnPartialSuccess=true", "orderBy=creationTimestamp", "maxResults=501", "maxResults=-2", "pageToken=", "pageToken=%zz", "pageToken=bad"} {
				expect(t, h.call("owner", "GET", base+"?"+suffix, nil), 400, "INVALID_ARGUMENT")
			}
			tok := first["nextPageToken"].(string)
			expect(t, h.call("owner", "GET", base+"?maxResults=1&orderBy=name&pageToken="+tok, nil), 400, "INVALID_ARGUMENT")
			other := newHarness(t, compute)
			expect(t, other.call("owner", "GET", base+"?maxResults=2&orderBy=name&pageToken="+tok, nil), 400, "INVALID_ARGUMENT")
		})
	}
}
