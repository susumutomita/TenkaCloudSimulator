package iaas

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

const zonePath = "/cloud/zone/is1a/api/cloud/1.1/"

// zone returns the handlers of a new database. Each request meets the storage faults first.
func zone(t *testing.T) (db *sql.DB, disks, servers, resources http.Handler) {
	t.Helper()
	store := storagefault.Open(t)
	disk, err := NewDiskStore(store.DB, testConfig)
	if err != nil {
		t.Fatal(err)
	}
	server := serverContractHandler(t, store.DB)
	sweep := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { store.Serve(h, w, r) })
	}
	return store.DB, sweep(testHandler(t, disk)), sweep(server), sweep(NewResourceHandler(server))
}

// One network from creation to cleanup: what holds a resource, what a refusal leaves and
// what goes away with a server.
func TestNetworkRelations(t *testing.T) {
	db, _, servers, resources := zone(t)
	create := func(path, body string) string {
		t.Helper()
		for _, v := range diskCall(t, resources, "POST", zonePath+path, body, 201) {
			if m, ok := v.(map[string]any); ok {
				return m["ID"].(string)
			}
		}
		t.Fatal("no resource in the answer")
		return ""
	}
	lan, spare := create("switch", `{"Switch":{"Name":"lan"}}`), create("switch", `{"Switch":{"Name":"spare"}}`)
	server := func(more string, status int) map[string]any {
		t.Helper()
		answer := diskCall(t, servers, "POST", zonePath+"server", `{"Server":{"Name":"web","ServerPlan":{"CPU":2,"MemoryMB":4096}`+more+`}}`, status)
		row, _ := answer["Server"].(map[string]any)
		return row
	}
	before := frame(t, db)
	server(`,"ConnectedSwitches":[{"ID":`+lan+`},{"ID":7}]`, 400)
	server(`,"ConnectedSwitches":[null,{"Scope":"shared"}]`, 400)
	server(`,"InterfaceNum":11`, 400)
	if frame(t, db) != before {
		t.Fatal("a refused server left something behind")
	}
	web := server(`,"ConnectedSwitches":[{"Scope":"shared"},{"ID":`+lan+`}]`, 201)
	id := func(i int) string { return web["Interfaces"].([]any)[i].(map[string]any)["ID"].(string) }

	diskCall(t, resources, "DELETE", zonePath+"switch/"+lan, "", 409)
	diskCall(t, resources, "PUT", zonePath+"interface/"+id(1)+"/to/switch/"+spare, "", 409)
	diskCall(t, resources, "DELETE", zonePath+"interface/"+id(1)+"/to/switch", "", 200)
	diskCall(t, resources, "PUT", zonePath+"interface/"+id(1)+"/to/switch/shared", "", 409)
	diskCall(t, resources, "PUT", zonePath+"interface/"+id(1)+"/to/switch/"+spare, "", 200)
	diskCall(t, resources, "DELETE", zonePath+"switch/"+lan, "", 200)

	diskCall(t, servers, "DELETE", zonePath+"server/"+web["ID"].(string), "", 200)
	diskCall(t, resources, "GET", zonePath+"interface/"+id(0), "", 404)
	diskCall(t, resources, "DELETE", zonePath+"switch/"+spare, "", 200)
}

// Disks and labels of a server: one place for a disk, and nothing in use goes away.
func TestDiskConnectionAndLabels(t *testing.T) {
	db, disks, servers, resources := zone(t)
	kinds := NewResourceHandler(serverContractHandler(t, db))
	if !kinds.Serves(zonePath+"icon") || kinds.Serves(zonePath+"disk") || kinds.Serves("/cloud/zone/tk1a/api/cloud/1.1/icon") {
		t.Fatal("wrong routes")
	}
	diskCall(t, resources, "POST", zonePath+"icon", `{"Icon":{"Name":"i","Image":"`+testIcon(t)+`"}}`, 201)
	const icon = "100000000001"
	server := `{"Server":{"Name":"web","ServerPlan":{"CPU":2,"MemoryMB":4096},"InterfaceNum":1,"Tags":["web"],"Icon":{"ID":` + icon + `}}}`
	diskCall(t, servers, "POST", zonePath+"server", server, 201)
	diskCall(t, servers, "POST", zonePath+"server", server, 201)
	for i := 1; i <= maxServerDisks+1; i++ {
		diskCall(t, disks, "POST", diskPath, validDiskJSON, 201)
		diskCall(t, disks, "PUT", fmt.Sprintf("%s/%d/to/server/9", diskPath, i), "", 404)
		status := 200
		if i > maxServerDisks {
			status = 406
		}
		diskCall(t, disks, "PUT", fmt.Sprintf("%s/%d/to/server/1", diskPath, i), "", status)
	}
	diskCall(t, disks, "PUT", diskPath+"/1/to/server/2", "", 409)
	diskCall(t, disks, "DELETE", diskPath+"/1", "", 409)
	diskCall(t, resources, "DELETE", zonePath+"icon/"+icon, "", 409)
	diskCall(t, disks, "DELETE", diskPath+"/1/to/server", "", 200)
	diskCall(t, disks, "DELETE", diskPath+"/1/to/server", "", 409)
	diskCall(t, servers, "DELETE", zonePath+"server/1", `{"WithDisk":[1]}`, 409)
	if page := diskCall(t, servers, "GET", zonePath+`server/1/interface`, "", 200); page["Total"] != 1.0 {
		t.Fatal(page)
	}
	diskCall(t, servers, "DELETE", zonePath+"server/1", `{"WithDisk":[2]}`, 200)
	if page := diskCall(t, disks, "GET", diskPath, "", 200); page["Total"] != 3.0 {
		t.Fatal("WithDisk deletes exactly the named disk", page)
	}
	diskCall(t, servers, "PUT", zonePath+"server/2", `{"Server":{"Icon":null}}`, 200)
	diskCall(t, resources, "DELETE", zonePath+"icon/"+icon, "", 200)
}
func testIcon(t *testing.T) string {
	t.Helper()
	var b bytes.Buffer
	if e := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 4))); e != nil {
		t.Fatal(e)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

// Each kind keeps the fields that it accepts and refuses the others without a change.
func TestResourceFields(t *testing.T) {
	db, _, _, h := zone(t)
	for kind, c := range map[string]struct {
		create, update string
		refused        map[string]int
	}{
		"switch": {`{"Name":"a","Tags":["x"],"UserSubnet":{"DefaultRoute":"10.0.0.1","NetworkMaskLen":24}}`, `{"UserSubnet":{"DefaultRoute":"","NetworkMaskLen":0}}`,
			map[string]int{`{"UserSubnet":{"DefaultRoute":"10.0.0.1","NetworkMaskLen":33}}`: 400, `{"Name":""}`: 400, `{"Internet":{"ID":1}}`: 501, `{"Tags":[1]}`: 400}},
		"interface": {`{}`, `{"UserIPAddress":"10.0.0.9","Index":0}`, map[string]int{`{"UserIPAddress":"::1"}`: 400, `{"Index":1}`: 501, `{"Server":{"ID":1}}`: 501}},
		"note":      {`{"Name":"a","Content":"#!/bin/sh"}`, `{"Class":"yaml_cloud_config"}`, map[string]int{`{"Class":"perl"}`: 400, `{"Content":""}`: 400, `{"Icon":{"ID":1}}`: 400}},
		"icon":      {`{"Name":"a","Image":"` + testIcon(t) + `"}`, `{"Name":"b"}`, map[string]int{`{"Image":"` + testIcon(t) + `"}`: 501}},
		"bridge":    {`{"Name":"a"}`, `{"Description":"b"}`, map[string]int{`{"Region":{}}`: 501}},
		"sshkey": {`{"Name":"a","PublicKey":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`, `{"Name":"b"}`,
			map[string]int{`{"PublicKey":"x"}`: 501}},
		"packetfilter": {`{"Name":"a","Expression":[{"Protocol":"ip","Action":"deny"}]}`, `{"Expression":[]}`, map[string]int{`{"Expression":[{"Protocol":"gre","Action":"deny"}]}`: 400}},
	} {
		wrap := func(body string) string { return `{"` + kinds[kind].one + `":` + body + `}` }
		row := diskCall(t, h, "POST", zonePath+kind, wrap(c.create), 201)[kinds[kind].one].(map[string]any)
		path := zonePath + kind + "/" + row["ID"].(string)
		before := frame(t, db)
		for body, status := range c.refused {
			diskCall(t, h, "PUT", path, wrap(body), status)
		}
		diskCall(t, h, "GET", path+"/monitor", "", 501)
		diskCall(t, h, "POST", path, "", 405)
		if frame(t, db) != before {
			t.Fatal(kind, "changed by a refused request")
		}
		updated := diskCall(t, h, "PUT", path, wrap(c.update), 200)[kinds[kind].one]
		if got := diskCall(t, h, "GET", path, "", 200)[kinds[kind].one]; !reflect.DeepEqual(got, updated) || reflect.DeepEqual(got, row) {
			t.Error(kind, "update was not kept", got)
		}
		if page := diskCall(t, h, "GET", zonePath+kind, "", 200); page["Total"] != 1.0 {
			t.Error(kind, page)
		}
		if kind == "icon" {
			r := diskRequest("GET", path, "")
			r.URL.RawQuery = `{"Size":"large"}`
			if b, e := base64.StdEncoding.DecodeString(diskResult(t, h, r, 200)["Image"].(string)); e != nil || !bytes.HasPrefix(b, []byte("\x89PNG")) {
				t.Fatal("no PNG", e)
			}
		}
		diskCall(t, h, "DELETE", path, "", 200)
		diskCall(t, h, "GET", path, "", 404)
	}
}

// Requests that must not look accepted, and the example of the reference that must work.
func TestCreationBoundaries(t *testing.T) {
	_, disks, servers, resources := zone(t)
	var photo bytes.Buffer
	if e := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil); e != nil {
		t.Fatal(e)
	}
	icon := func(b []byte) string {
		return `{"Icon":{"Name":"i","Image":"` + base64.StdEncoding.EncodeToString(b) + `"}}`
	}
	whole, _ := base64.StdEncoding.DecodeString(testIcon(t))
	key := `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA`
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"icon", icon(photo.Bytes()), 201},
		{"icon", icon(whole[:33]), 400}, // the header alone
		{"icon", icon(append(photo.Bytes(), bytes.Repeat([]byte{0xFF, 0xDA}, maxScans)...)), 400},
		{"sshkey", `{"SSHKey":{"Name":"k","PublicKey":"` + key + `\n"}}`, 201},
		{"sshkey", `{"SSHKey":{"Name":"k","PublicKey":"` + key + `\n` + key + `"}}`, 400},
		{"sshkey", `{"SSHKey":{"Name":"k","PublicKey":"` + key + `\r` + key + `"}}`, 400},
		{"sshkey", `{"SSHKey":{"Name":"k","PublicKey":"note\n` + key + `"}}`, 400},
		{"sshkey", `{"SSHKey":{"Name":"k","PublicKey":"note ` + key + `"}}`, 400},
		{"switch", `{"Switch":{"Name":"a"},"Count":"abc"}`, 400},
		{"switch", `{"Switch":{"Name":"a"},"Count":-5}`, 400},
		{"switch", `{"Switch":{"Name":"a"},"Count":1}`, 501},
		{"switch/tag", `{}`, 501},
		{"archive", `{}`, 501},
	} {
		diskCall(t, resources, "POST", zonePath+c.path, c.body, c.status)
	}
	example := `{"Server":{"Name":"New Server","Description":"Hello Sakura Cloud!","ServerPlan":{"CPU":2,"MemoryMB":4096,"GPU":0,"Commitment":"standard","CPUModel":"uncategorized"},
"Icon":{"ID":100000000001},"Tags":["My Server"],"ConnectedSwitches":[{"Scope":"shared"}],"InterfaceDriver":"virtio"},"Count":0}`
	diskCall(t, servers, "POST", zonePath+"server", example, 201)
	diskCall(t, servers, "POST", zonePath+"server", strings.Replace(example, `"GPU":0`, `"GPU":1`, 1), 400)
	r := diskRequest("GET", zonePath+"server", "")
	r.URL.RawQuery = `{"Filter":{"ServerPlan.ID":1}}`
	if page := diskResult(t, servers, r, 200); page["Total"] != 0.0 {
		t.Fatal("no server has the ID of a plan", page)
	}
	diskCall(t, disks, "POST", diskPath, validDiskJSON, 201)
	diskCall(t, disks, "PUT", diskPath+"/1/to/server/1", "", 200)
	diskCall(t, servers, "DELETE", zonePath+"server/9", `{"WithDisk":1}`, 404)
	diskCall(t, servers, "DELETE", zonePath+"server/1", `{"WithDisk":[1,1]}`, 200)
	diskCall(t, disks, "GET", diskPath+"/1", "", 404)
}

// A failed read or write is an internal error, never "not found" or "in use".
func TestStorageFaultsAreNotRefusals(t *testing.T) {
	sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
		if _, e := NewDiskStore(db, testConfig); e != nil {
			t.Fatal(e)
		}
		servers := serverContractHandler(t, db)
		resources := NewResourceHandler(servers)
		diskCall(t, resources, "POST", zonePath+"switch", `{"Switch":{"Name":"lan"}}`, 201)
		return func(context.Context) error {
			for _, step := range []struct {
				h                  http.Handler
				method, path, body string
			}{
				{servers, "POST", "server", `{"Server":{"Name":"web","ServerPlan":{"CPU":2,"MemoryMB":4096},"ConnectedSwitches":[{"ID":100000000001}]}}`},
				{resources, "DELETE", "interface/100000000002/to/switch", ""},
				{servers, "DELETE", "server/1", ""},
			} {
				w := httptest.NewRecorder()
				step.h.ServeHTTP(w, diskRequest(step.method, zonePath+step.path, step.body))
				if w.Code >= 500 {
					return errors.New(w.Body.String())
				} else if w.Code >= 400 {
					t.Fatal(step.method, step.path, w.Body.String())
				}
			}
			return nil
		}
	})
}

func TestPacketFilterRules(t *testing.T) {
	for rule, ok := range map[string]bool{
		`{"Protocol":"tcp","SourceNetwork":"10.0.0.0/8","SourcePort":"1024-65535","DestinationPort":22,"Action":"allow"}`: true,
		`{"Protocol":"icmp","SourceNetwork":"10.0.0.0/255.0.0.0","Action":"deny"}`:                                        true,
		`{"Protocol":"tcp","SourcePort":"1-2","DestinationPort":"3-4","Action":"allow"}`:                                  false,
		`{"Protocol":"icmp","DestinationPort":"1","Action":"allow"}`:                                                      false,
		`{"Protocol":"udp","DestinationPort":"65536","Action":"allow"}`:                                                   false,
		`{"Protocol":"udp","DestinationPort":"9-1","Action":"allow"}`:                                                     false,
		`{"Protocol":"ip","SourceNetwork":"10.0.0.0/255.0.255.0","Action":"deny"}`:                                        false,
		`{"Protocol":"ip","Action":"drop"}`:                                                                               false,
	} {
		v, e := parseObject([]byte(rule))
		if e != nil {
			t.Fatal(e)
		}
		if e := setExpression(&resource{}, []any{v}); (e == nil) != ok {
			t.Errorf("%s: %v", rule, e)
		}
	}
}

func TestSearchConditions(t *testing.T) {
	type row struct {
		ID, Name  string
		SizeMB    int
		Tags      []string
		CreatedAt string
		Switch    *switchRef
	}
	rows := kind{many: "Rows", limit: 100, row: row{}}
	all := []any{
		row{"1", "Web front", 20, []string{"prod", "web"}, "2026-01-01T00:00:00Z", nil},
		row{"2", "web back", 100, []string{"web"}, "2026-01-02T00:00:00Z", &switchRef{ID: "10", Name: "lan"}},
		row{"3", "db", 9, []string{}, "2026-01-03T00:00:00Z", &switchRef{ID: "9", Name: "wan"}},
	}
	words := func(n int) string { return strings.TrimSpace(strings.Repeat("k ", n)) }
	for query, want := range map[string][]string{
		``:                                     {"1", "2", "3"},
		`{"Filter":{"Name":"WEB fr"}}`:         {"1"},
		`{"Filter":{"Name":["db","web"]}}`:     {"3"},
		`{"Filter":{"ID":"1"}}`:                {"1"},
		`{"Filter":{"Name":[]}}`:               nil,
		`{"Filter":{"SizeMB":"2"}}`:            nil,
		`{"Filter":{"Tags.Name":["prod"]}}`:    {"1"},
		`{"Filter":{"Tags":[["prod","web"]]}}`: {"1"},
		`{"Filter":{"Switch.Name":"AN"},"Sort":["Switch.ID"]}`:       {"3", "2"},
		`{"Filter":{"SizeMB>=":20,"Name":"web"},"Sort":["-SizeMB"]}`: {"2", "1"},
		`{"Filter":{"CreatedAt <":"2026-01-02T09:00:00+0900"}}`:      {"1"},
		`{"Sort":"SizeMB","From":1,"Count":1}`:                       {"1"},
		`{"Count":101}`:                                              {"1", "2", "3"},
		`{"Filter":{"Name":"web%20back"}}`:                           {"2"},
		`{%22Filter%22:{%22Name%22:%22web%20back%22}}`:               {"2"}, // the form of a browser
		`{"Filter":{"Name":"` + words(maxSearchTerms) + `"}}`:        {"2"},
	} {
		s, e := parseSearch(query, rows)
		if e != nil {
			t.Fatal(query, e)
		}
		answer, e := s.page(rows, all)
		if e != nil {
			t.Fatal(query, e)
		}
		var got []string
		for _, r := range answer["Rows"].([]map[string]any) {
			got = append(got, r["ID"].(string))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", query, got, want)
		}
	}
	for _, query := range []string{`{"Filter":{"Nmae":"x"}}`, `{"Filter":{"Name~":"x"}}`, `{"Sort":["x"]}`, `{"Sort":["Switch"]}`,
		`{"Filter":{"Switch.Nmae":"x"}}`, `{"Filter":{"Name.x":"x"}}`, `{"Filter":{"Name":"a","Name ":"b"}}`,
		`{"Filter":{"Name":"` + words(maxSearchTerms+1) + `"}}`, `{"Filter":{"SizeMB":[0` + strings.Repeat(",0", maxSearchTerms) + `]}}`,
		`{"Sort":["ID"` + strings.Repeat(`,"ID"`, maxSearchTerms) + `]}`, `{"Exclude":["` + strings.Repeat("a*", maxSearchTerms) + `"]}`} {
		if _, e := parseSearch(query, rows); e == nil {
			t.Error(query, "was accepted")
		}
	}
	for query, want := range map[string]string{
		`{"Include":["Name","Tags"],"Exclude":["Ta***"]}`:            `{"Name":"db"}`,
		`{"Exclude":["Name","S*","Cr*"]}`:                            `{"ID":"3","Tags":[]}`,
		`{"Include":["Switch.*"],"Exclude":["*.Subnet","*.*User*"]}`: `{"Switch":{"ID":"9","Name":"wan","Scope":""}}`,
	} {
		s, e := parseSearch(query, rows)
		if e != nil {
			t.Fatal(e)
		}
		row, _ := plain(all[2])
		if b, _ := json.Marshal(s.trim(row)); string(b) != want {
			t.Error(query, string(b))
		}
	}
}
