package iaas

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestFacilityAndPlanDirectory(t *testing.T) {
	db, _, _, h := zone(t)
	list := func(path, one string, count int) map[string]map[string]any {
		t.Helper()
		page := diskCall(t, h, "GET", zonePath+path, "", 200)
		rows, _ := page[one+"s"].([]any)
		if page["is_ok"] != true || page["From"] != 0.0 || page["Count"] != float64(count) ||
			page["Total"] != page["Count"] || len(rows) != count {
			t.Fatal(path, page)
		}
		// The directory describes configurations, without live capacity or endpoints.
		data, _ := json.Marshal(page)
		for _, field := range []string{"Availability", "NameServers", "VNCProxy", "FTPServer"} {
			if strings.Contains(string(data), `"`+field+`":`) {
				t.Fatal(path, "unexpected field", field)
			}
		}
		byID := map[string]map[string]any{}
		for _, item := range rows {
			row, _ := item.(map[string]any)
			id, _ := row["ID"].(string)
			if id == "" || byID[id] != nil {
				t.Fatal(path, "missing or duplicate ID", row)
			}
			detail := diskCall(t, h, "GET", zonePath+path+"/"+id, "", 200)
			delete(row, "Index")
			if detail["is_ok"] != true || !reflect.DeepEqual(detail[one], row) {
				t.Fatal(path, "list and detail disagree", row, detail)
			}
			byID[id] = row
		}
		return byID
	}
	regions := list("region", "Region", 2)
	if regions["210"]["Name"] != "東京" || regions["310"]["Name"] != "石狩" {
		t.Fatal(regions)
	}
	zones := list("zone", "Zone", 6)
	for id, name := range map[string]string{
		"21001": "tk1a", "21002": "tk1b", "29001": "tk1v",
		"31001": "is1a", "31002": "is1b", "31003": "is1c",
	} {
		if zones[id]["Name"] != name {
			t.Fatal(id, zones[id])
		}
	}
	disk := list("product/disk", "DiskPlan", 1)["4"]
	sizes, _ := disk["Size"].([]any)
	if name, _ := disk["Name"].(string); !strings.Contains(name, "SSD") || len(sizes) != 1 {
		t.Fatal(disk)
	}
	if size, _ := sizes[0].(map[string]any); size["SizeMB"] != 20480.0 {
		t.Fatal(disk)
	}
	server := list("product/server", "ServerPlan", 1)["1"]
	if server["CPU"] != 2.0 || server["MemoryMB"] != 4096.0 || server["Commitment"] != "standard" {
		t.Fatal(server)
	}

	query := `?{"Filter":{"Region.ID":"310"},"Sort":["-ID"],"Count":1,"Include":["Name"]}`
	page := diskCall(t, h, "GET", zonePath+"zone"+query, "", 200)
	if page["Total"] != 3.0 || page["Count"] != 1.0 || !reflect.DeepEqual(page["Zones"], []any{map[string]any{"Name": "is1c"}}) {
		t.Fatal(page)
	}
	// zone's server fixture always supplies the owner. Exercise admission with
	// a request-scoped actor as well, before reading any directory record.
	withActor, err := NewServerHandler(db, testConfig, func(ctx context.Context) (Actor, bool) {
		actor, ok := ctx.Value(actorKey{}).(Actor)
		return actor, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	r := diskRequest("GET", zonePath+"region", "")
	diskResult(t, NewResourceHandler(withActor), r.WithContext(context.Background()), 403)
	r.Header.Del("Authorization")
	diskResult(t, h, r, 401)
	for path, status := range map[string]int{
		`region?{"Count":-1}`: 400, `zone?{"Filter":{"Unknown":"x"}}`: 400,
		"zone/31001" + query: 400, "region/0210": 400, "product/disk/0": 400,
		"product/server/999": 404, "product/internet": 501, "zone/31001/monitor": 501,
	} {
		diskCall(t, h, "GET", zonePath+path, "", status)
	}
	diskCall(t, h, "POST", zonePath+"zone", "{}", 405)
	diskCall(t, h, "PUT", zonePath+"product/server/1", "{}", 405)
	diskCall(t, h, "DELETE", zonePath+"product/disk/4", "", 405)
}
