package earthengine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

// geotiff makes a big-endian GeoTIFF of 4 by 2 pixels of 10 metres in UTM zone
// 54N, with two interleaved UINT16 bands and 0 as its nodata value.
func geotiff(pixels [2][8]uint16) []byte {
	order, entries, extra := binary.BigEndian, []byte{}, []byte{}
	const tags = 11
	const after = 8 + 2 + tags*12 + 4 // the directory
	add := func(tag, kind uint16, count int, value any) {
		raw, _ := binary.Append(nil, order, value)
		if len(raw) > 4 {
			raw, extra = order.AppendUint32(nil, uint32(after+len(extra))), append(extra, raw...)
		}
		entries = order.AppendUint32(order.AppendUint16(order.AppendUint16(entries, tag), kind), uint32(count))
		entries = append(entries, append(raw, 0, 0, 0)[:4]...)
	}
	samples := []uint16{}
	for i := range 8 {
		samples = append(samples, pixels[0][i], pixels[1][i])
	}
	add(270, 3, 16, samples) // The strip lies in the data of an informative tag.
	add(273, 4, 1, uint32(after))
	add(256, 3, 1, uint16(4))
	add(257, 3, 1, uint16(2))
	add(258, 3, 2, []uint16{16, 16})
	add(277, 3, 1, uint16(2))
	add(279, 4, 1, uint32(32))
	add(33550, 12, 3, []float64{10, 10, 0})
	add(33922, 12, 6, []float64{0, 0, 0, 500000, 4000000, 0})
	add(34735, 3, 12, []uint16{1, 1, 0, 2, 1024, 0, 1, 1, 3072, 0, 1, 32654})
	add(42113, 2, 2, []byte("0\x00"))
	return slices.Concat([]byte("MM\x00*\x00\x00\x00\x08\x00"), []byte{tags}, entries, make([]byte, 4), extra)
}

func TestExpressionsRunOverImportedPixels(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.db")
	db, err := core.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	if _, err := storage.New(db.Database(), storage.Config{Environment: "local", Projects: []storage.Project{{ID: "demo-project", Number: "1"}},
		AuthorizeTx: func(context.Context, *sql.Tx, storage.Actor, string, storage.Resource) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	subject, project := "owner", "demo-project" // of the next request
	during := func() {}                         // what another request does while the simulator reads a clock
	open := func(project string) *Engine {
		e, err := New(db.Database(), Config{Environment: "local", Project: project, Owner: "owner", Endpoint: "/gcp/earthengine", Subject: func(context.Context) (string, bool) { return subject, true },
			Now: func() time.Time { during(); return time.Now() }})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open(project)
	send := func(code int, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r, w := httptest.NewRequest(method, Prefix+"v1/projects/"+project+path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if e.ServeHTTP(w, r); w.Code != code {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
		}
		return w
	}
	says := func(w *httptest.ResponseRecorder, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%s does not say %s", w.Body, want)
			}
		}
	}
	if _, err := db.Database().Exec("INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES('local','scenes','demo-project','US','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	file := geotiff([2][8]uint16{{30, 10, 0, 40, 60, 20, 80, 10}, {10, 10, 10, 10, 20, 20, 20, 30}})
	if err := e.transact(t.Context(), func(tx *sql.Tx) error {
		return storage.WriteProjectText(t.Context(), tx, "local", "demo-project", "scenes", "a.tif", file)
	}); err != nil {
		t.Fatal(err)
	}
	send(200, "POST", "/assets?assetId=field", `{"type":"FOLDER"}`)
	source := func(object string) string {
		return `{"requestId":"` + object[:1] + `","imageManifest":{"name":"projects/demo-project/assets/field/scene","tilesets":[{"id":"t","sources":[{"uris":["gs://scenes/` + object + `"]}]}],"bands":[{"id":"NIR","tilesetId":"t"},{"id":"RED","tilesetId":"t","tilesetBandIndex":1}]}}`
	}
	says(send(200, "POST", "/image:import", source("missing.tif")), `"state":"FAILED"`, "gs://scenes/missing.tif does not exist")
	send(404, "GET", "/assets/field/scene", "")
	// The name is taken after the first check of the import. Then the import has no operation, so its requestId stays free.
	during = func() {
		during = func() {}
		send(200, "POST", "/assets?assetId=field/scene", `{"type":"FOLDER"}`)
	}
	says(send(409, "POST", "/image:import", source("a.tif")), "ALREADY_EXISTS")
	send(200, "DELETE", "/assets/field/scene", "")
	says(send(200, "POST", "/image:import", source("a.tif")), `"state":"SUCCEEDED"`, "4 by 2 pixels")
	says(send(409, "POST", "/image:import", source("a.tif")), "ALREADY_EXISTS")
	says(send(200, "GET", "/assets/field/scene", ""), `"crsCode":"EPSG:32654"`, `"missingData":{"values":[0]}`, `"range":{"max":65535,"min":0}`)
	says(send(400, "DELETE", "/assets/field", ""), "FAILED_PRECONDITION")

	call := func(name, arguments string) string {
		return `{"functionInvocationValue":{"functionName":"` + name + `","arguments":{` + arguments + `}}}`
	}
	index := `"i":` + call("Image.load", `"id":{"constantValue":"projects/demo-project/assets/field/scene"}`) + `,"n":` + call("Image.normalizedDifference", `"input":{"valueReference":"i"}`)
	compute := func(code int, node string) *httptest.ResponseRecorder {
		t.Helper()
		return send(code, "POST", "/value:compute", `{"expression":{"result":"r","values":{`+index+`,"r":`+node+`}}}`)
	}
	reduce := func(reducer, image string) string { // One and a half columns and both rows.
		return call("Image.reduceRegion", `"image":{"valueReference":"`+image+`"},"reducer":`+call("Reducer."+reducer, "")+`,"geometry":`+
			call("GeometryConstructors.Rectangle", `"coordinates":{"constantValue":[500010,3999980,500025,4000000]},"geodesic":{"constantValue":false},"crs":`+call("Projection", `"crs":{"constantValue":"EPSG:32654"}`)))
	}
	// The values are 10 and masked above 20 and 80; the last column has the weight 128/255.
	half := 128.0 / 255
	for reducer, want := range map[string]float64{"sum": 30 + 80*half, "mean": (30 + 80*half) / (2 + half), "min": 10, "max": 20, "count": 2} {
		var got struct{ Result map[string]float64 }
		if err := json.Unmarshal(compute(200, reduce(reducer, "i")).Body.Bytes(), &got); err != nil || math.Abs(got.Result["NIR"]-want) > 1e-9 {
			t.Fatal(reducer, got, want, err)
		}
	}
	pixels := send(200, "POST", "/image:computePixels", `{"fileFormat":"NPY","expression":{"result":"n","values":{`+index+`}}}`).Body.Bytes()
	want, _ := binary.Append(nil, binary.LittleEndian, []float32{0.5, 0, 0, 0.6, 0.5, 0, 0.6, -0.5})
	if len(pixels) != 128+32 || !bytes.Contains(pixels, []byte(`[('nd', '<f4')], 'fortran_order': False, 'shape': (2, 4)`)) || !bytes.Equal(pixels[128:], want) {
		t.Fatalf("pixels %q", pixels)
	}
	says(compute(501, call("Image.focal_mean", `"image":{"valueReference":"i"}`)), "UNIMPLEMENTED", "Image.focal_mean")
	says(compute(400, call("Number.add", `"left":{"valueReference":"r"},"right":{"constantValue":1}`)), "refers to itself")
	says(compute(400, call("Image.select", `"input":{"valueReference":"i"},"bandSelectors":{"constantValue":[".{1000}.{1000}.{1000}"]}`)), "2000 instructions")
	says(compute(400, call("Image.select", `"input":{"valueReference":"i"},"bandSelectors":{"constantValue":["none)|(?:NIR"]}`)), "is not an RE2 expression")

	// A folder may have the name of another collection.
	for _, path := range []string{"empty", "operations", "operations/empty"} {
		send(200, "POST", "/assets?assetId="+path, `{"type":"FOLDER"}`)
	}
	send(200, "DELETE", "/assets/operations/empty", "")
	send(404, "GET", "/assets/operations/empty", "")
	send(200, "GET", "/assets/empty", "")
	for _, project = range []string{"other-project", ":x", "demo-project:x"} {
		says(send(403, "GET", "/assets/empty", ""), "Permission earthengine.assets.get denied")
	}

	// The state outlives the process, and another project of it has its own.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = core.New(state); err != nil {
		t.Fatal(err)
	}
	project = "other-project"
	e = open(project)
	send(404, "GET", "/assets/field/scene", "")
	says(send(200, "GET", ":listAssets", ""), `"assets":[]`)
	says(send(200, "GET", "/operations", ""), `"operations":[]`)
	project = "demo-project"
	e = open(project)
	says(compute(200, reduce("max", "i")), `{"result":{"NIR":20,"RED":20}}`)
	says(send(200, "GET", "/operations?pageSize=1", ""), `"totalWorkUnits":"1"`, "nextPageToken")
	subject = "participant"
	for _, path := range []string{"/assets/field/scene", "/assets/none"} {
		says(send(403, "GET", path, ""), "PERMISSION_DENIED", "Permission earthengine.assets.get denied")
	}
}
