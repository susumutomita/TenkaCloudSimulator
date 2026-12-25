package earthengine

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

var walkPixels = [2][8]uint16{{30, 10, 0, 40, 60, 20, 80, 10}, {10, 10, 10, 10, 20, 20, 20, 30}}

// retagged is the GeoTIFF of geotiff with another entry in place of a tag.
func retagged(tag, as, kind uint16, count uint32, value ...byte) []byte {
	data := slices.Clone(geotiff(walkPixels))
	for at := 10; ; at += 12 {
		if binary.BigEndian.Uint16(data[at:]) == tag {
			binary.BigEndian.PutUint16(data[at:], as)
			binary.BigEndian.PutUint16(data[at+2:], kind)
			binary.BigEndian.PutUint32(data[at+4:], count)
			copy(data[at+8:at+12], append(value, 0, 0, 0, 0))
			return data
		}
	}
}

// Only an uncompressed GeoTIFF in strips with a known place is an image.
func TestOtherGeoTIFFsAreRefused(t *testing.T) {
	whole := geotiff(walkPixels)
	swap := func(old, new []uint16) []byte { // of the geographic keys
		a, _ := binary.Append(nil, binary.BigEndian, old)
		b, _ := binary.Append(nil, binary.BigEndian, new)
		return []byte(strings.Replace(string(whole), string(a), string(b), 1))
	}
	nan := binary.BigEndian.AppendUint64(nil, math.Float64bits(math.NaN()))
	for want, data := range map[string][]byte{
		"it is not a TIFF file":                            []byte("MM"),
		"it is not a classic TIFF file":                    []byte("MM\x00+12345678"),
		"the file ends before its data":                    whole[:60],
		"its TIFF tag 256 is not supported, appears twice": retagged(257, 256, 3, 1, 0, 4),
		"its TIFF tag 999 is not supported":                retagged(277, 999, 3, 1, 0, 2),
		"it is stored in tiles":                            retagged(277, 322, 3, 1, 0, 2),
		"its directory holds too many values":              retagged(277, 277, 3, 1<<31, 0, 2),
		"its width and height must be 1 to":                retagged(256, 256, 3, 1, 0, 0),
		"it is not placed by one ModelTiepoint":            retagged(33550, 269, 2, 1),
		"its place is not finite":                          []byte(strings.Replace(string(whole), string(binary.BigEndian.AppendUint64(nil, math.Float64bits(500000))), string(nan), 1)),
		"its reference system is not one of":               swap([]uint16{3072, 0, 1, 32654}, []uint16{3072, 0, 1, 2154}),
		"its Compression is 5. Only an uncompressed file":  retagged(270, 259, 3, 1, 0, 5),
		"its samples have 64 bits and the SampleFormat 1":  retagged(258, 258, 3, 1, 0, 64),
		"it has an alpha band":                             retagged(270, 338, 3, 1, 0, 2),
		"it must have 1 to 32 bands":                       retagged(277, 277, 3, 1, 0, 33),
		"its PlanarConfiguration is not supported":         retagged(270, 284, 3, 1, 0, 3),
		"its RowsPerStrip is 0":                            retagged(270, 278, 3, 1, 0, 0),
		"its list of strips does not fit its size":         retagged(270, 278, 3, 1, 0, 1),
		"the length of a strip does not fit its size":      retagged(279, 279, 4, 1, 0, 0, 0, 31),
		"its GDAL_NODATA is not a finite number or nan":    retagged(42113, 42113, 2, 2, 'x', 0),
	} {
		if _, err := readGeoTIFF(data); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}

// The requests of a project with one imported image.
func TestRequestsAreChecked(t *testing.T) {
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := storage.New(db.Database(), storage.Config{Environment: "local", Projects: []storage.Project{{ID: "demo-project", Number: "1"}},
		AuthorizeTx: func(context.Context, *sql.Tx, storage.Actor, string, storage.Resource) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	e, err := New(db.Database(), Config{Environment: "local", Project: "demo-project", Owner: "owner", Endpoint: "/gcp/earthengine",
		Subject: func(context.Context) (string, bool) { return "owner", true }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Database().Exec("INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES('local','scenes','demo-project','US','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	if err := e.transact(t.Context(), func(tx *sql.Tx) error {
		return storage.WriteProjectText(t.Context(), tx, "local", "demo-project", "scenes", "a.tif", geotiff(walkPixels))
	}); err != nil {
		t.Fatal(err)
	}
	send := func(code int, method, path, body, want string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, Prefix+path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if e.ServeHTTP(w, r); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s %s: %d %.400s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		return w.Body.String()
	}
	const project = "v1/projects/demo-project"
	manifest := func(name, rest string) string {
		return `{"imageManifest":{"name":"projects/demo-project/assets/` + name + `","tilesets":[{"id":"t","sources":[{"uris":["gs://scenes/a.tif"]}]}]` + rest + `}}`
	}
	send(200, "POST", project+"/assets?assetId=field", `{"type":"FOLDER"}`, `"type":"FOLDER"`)
	send(200, "PATCH", project+"/assets/field", `{"asset":{"properties":{"season":"dry"}}}`, `"season":"dry"`)
	imported := send(200, "POST", project+"/image:import", manifest("field/scene", `,"bands":[{"id":"NIR","tilesetId":"t"},{"id":"RED","tilesetId":"t","tilesetBandIndex":1}]`), `"state":"SUCCEEDED"`)
	operation := regexp.MustCompile(`projects/demo-project/operations/[A-Z0-9a-z-]+`).FindString(imported)

	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{200, "GET", "v1/" + operation, "", `"done":true`},
		{404, "GET", project + "/operations/none", "", "The operation does not exist."},
		{400, "GET", project + "/operations?pageToken=x", "", "The page token is not one of this list."},
		{400, "GET", project + "/operations?pageSize=-1", "", "pageSize must be a whole number"},
		{400, "GET", project + "/operations?why=1", "", "not supported by this method"},
		{200, "POST", project + "/image:import", manifest("all", ""), `"state":"SUCCEEDED"`}, // every band, named b1 and b2
		{200, "GET", project + "/assets/all", "", `"id":"b2"`},
		{200, "POST", project + "/image:import", manifest("third", `,"bands":[{"id":"x","tilesetId":"t","tilesetBandIndex":2}]`), "has 2 bands"},

		{501, "POST", project + "/assets?assetId=image", `{"type":"IMAGE"}`, "image:import"},
		{501, "POST", project + "/assets?assetId=table", `{"type":"TABLE"}`, "only assets of the type FOLDER"},
		{400, "POST", project + "/assets?assetId=again&overwrite=true", `{"type":"FOLDER"}`, "overwrite applies to image assets"},
		{400, "POST", project + "/assets?assetId=a%20b", `{"type":"FOLDER"}`, "assetId must have parts"},
		{400, "POST", project + "/assets?assetId=field/scene/below", `{"type":"FOLDER"}`, "is not a folder."},
		{400, "PATCH", project + "/assets/field", `{"asset":{"startTime":"2026-02-01T00:00:00Z","endTime":"2026-01-01T00:00:00Z"}}`, "endTime is before startTime."},
		{400, "PATCH", project + "/assets/field", `{"asset":{"startTime":"soon"}}`, "startTime must be an RFC 3339 time."},
		{400, "PATCH", project + "/assets/field", `{"asset":{"properties":{"list":[1]}}}`, "must be a text or a number."},
		{400, "PATCH", project + "/assets/field", `{"asset":{"properties":{"":1}}}`, "A property name has 1 to 100 bytes."},
		{200, "GET", project + "/assets/", "", `"quota"`},
		{200, "GET", project + ":listAssets?pageSize=1", "", `"nextPageToken"`},
		{200, "GET", project + "/assets/field:listAssets?view=BASIC", "", `"id":"projects/demo-project/assets/field/scene"`},
		{400, "GET", project + "/assets/field:listAssets?view=SOME", "", "view must be FULL or BASIC."},
		{400, "GET", project + "/assets/field/scene:listAssets", "", "Only a folder has assets to list."},
		{200, "PATCH", project + "/assets/field", `{"asset":{"startTime":"2026-01-01T09:00:00+09:00","properties":{"crop":"rice"}},"updateMask":"startTime,properties.crop,properties.\"season\""}`, `"properties":{"crop":"rice"},"startTime":"2026-01-01T00:00:00Z"`},
		{200, "PATCH", project + "/assets/field", `{"asset":{"end_time":"2026-02-01T00:00:00Z"},"updateMask":{"paths":["end_time"]}}`, `"endTime":"2026-02-01T00:00:00Z"`},
		{200, "PATCH", project + "/assets/field", `{"asset":{"properties":{"crop":"rice"}}}`, `"properties":{"crop":"rice"}`},
		{400, "PATCH", project + "/assets/field", `{"updateMask":"type"}`, "updateMask can name startTime"},
		{400, "PATCH", project + "/assets/field", `{"updateMask":3}`, "updateMask must be a text of paths"},
		{400, "PATCH", project + "/assets/", `{}`, "The root folder cannot be changed."},
		{404, "PATCH", project + "/assets/none", `{}`, "NOT_FOUND"},
		{400, "DELETE", project + "/assets/", "", "The root folder cannot be deleted."},
		{404, "DELETE", project + "/assets/none", "", "NOT_FOUND"},

		{200, "GET", "$discovery/rest", "", `"earthengine.projects.value.compute"`},
		{200, "GET", project + "/algorithms", "", `"name":"algorithms/Image.reduceRegion"`},
		{501, "POST", project + "/image:export", `{}`, "The simulator does not export."},
		{501, "POST", project + "/maps", `{}`, "The simulator renders no maps"},
		{501, "PUT", project + "/assets/field", `{}`, "UNIMPLEMENTED"},
		{400, "POST", project + "/value:compute", `{}`, "expression is required."},
		{400, "POST", project + "/image:computePixels", `{"fileFormat":"NPY"}`, "expression is required."},

		{200, "POST", project + "/assets/field/scene:getPixels", `{"fileFormat":"NPY","bandIds":["RED"],"grid":{"crsCode":"EPSG:32654","dimensions":{"width":2,"height":1},"affineTransform":{"scaleX":10,"scaleY":-10,"translateX":500020,"translateY":3999990}}}`, "'shape': (1, 2)"},
		{400, "POST", project + "/assets/field/scene:getPixels", `{"fileFormat":"NPY","grid":{"crsCode":"EPSG:32654","dimensions":{"width":2,"height":1},"affineTransform":{"scaleX":10,"scaleY":-10,"translateX":500025,"translateY":3999990}}}`, "The grid must lie on the pixels of the image"},
		{400, "POST", project + "/assets/field/scene:getPixels", `{"fileFormat":"NPY","grid":{"crsCode":"EPSG:32654"}}`, "A grid needs crsCode, affineTransform and dimensions."},
		{400, "POST", project + "/assets/field/scene:getPixels", `{"fileFormat":"NPY","bandIds":["BLUE"]}`, "did not match any bands."},
		{400, "POST", project + "/assets/field:getPixels", `{"fileFormat":"NPY"}`, "is not an image."},
		{501, "POST", project + "/assets/field/scene:getPixels", `{}`, "fileFormat must be NPY."},
	} {
		send(step.code, step.method, step.path, step.body, step.want)
	}

	call := func(name string, arguments ...string) string {
		list := []string{}
		for i := 0; i < len(arguments); i += 2 {
			list = append(list, `"`+arguments[i]+`":`+arguments[i+1])
		}
		return `{"functionInvocationValue":{"functionName":"` + name + `","arguments":{` + strings.Join(list, ",") + `}}}`
	}
	value := func(text string) string { return `{"constantValue":` + text + `}` }
	scene := call("Image.load", "id", value(`"projects/demo-project/assets/field/scene"`))
	greatest := func(image string, more ...string) string {
		return call("Image.reduceRegion", append([]string{"image", image, "reducer", call("Reducer.max")}, more...)...)
	}
	utm := call("Projection", "crs", value(`"EPSG:32654"`))
	polygon := func(points string) string {
		return call("GeometryConstructors.Polygon", "coordinates", value(points), "crs", utm, "geodesic", value("false"))
	}
	for _, step := range []struct {
		code       int
		node, want string
	}{
		{200, call("Number.add", "left", value("2"), "right", value("3")), `{"result":5}`},
		{400, call("Number.multiply", "left", value("1e300"), "right", value("1e300")), "too large for a double"},
		{200, `{"arrayValue":{"values":[{"constantValue":1},{"integerValue":"2"},{"constantValue":null}]}}`, `{"result":[1,2,null]}`},
		{200, `{"dictionaryValue":{"values":{"a":{"constantValue":"b"},"c":{"arrayValue":{}}}}}`, `{"result":{"a":"b","c":[]}}`},
		{400, `{"arrayValue":{"list":[]}}`, "have the member values."},
		{400, `{"integerValue":"x"}`, "integerValue must be an integer"},
		{501, `{"bytesValue":"AA=="}`, "The simulator does not evaluate bytesValue"},
		{400, `{"otherValue":1}`, `is not a member of a ValueNode.`},
		{400, `{"constantValue":1,"integerValue":"1"}`, "exactly one member"},
		{400, `{"functionInvocationValue":{"functionReference":"x"}}`, "A functionInvocationValue has functionName"},
		{400, call("Number.add", "left", value("2")), "Parameter 'right' is required and may not be null."},
		{400, call("Number.add", "left", value("2"), "right", value(`"3"`)), "Invalid type. Expected type: Number."},
		{400, call("Number.add", "left", value("2"), "right", value("3"), "more", value("4")), `Number.add has no argument \"more\".`},
		{400, scene, "Use image:computePixels for an image."},

		{200, greatest(scene), `{"result":{"NIR":80,"RED":30}}`},
		{200, greatest(call("Image.select", "input", scene, "bandSelectors", value("[1]"), "newNames", value(`["x"]`))), `{"result":{"x":30}}`},
		{200, greatest(call("Image.select", "input", scene, "bandSelectors", value(`["N.*"]`))), `{"result":{"NIR":80}}`},
		{400, call("Image.select", "input", scene, "bandSelectors", value(`["none"]`)), "Band pattern 'none' did not match any bands."},
		{400, call("Image.select", "input", scene, "bandSelectors", value(`[7]`)), "The image has no band with the index 7."},
		{400, call("Image.select", "input", scene, "bandSelectors", value(`[true]`)), "A band is selected by its name or index."},
		{400, call("Image.select", "input", scene, "bandSelectors", value(`[0]`), "newNames", value(`["a","b"]`)), "1 bands are selected and 2 new names are given."},
		{400, call("Image.select", "input", scene, "bandSelectors", value(`[0,0]`)), "is used twice"},
		{400, call("Image.normalizedDifference", "input", scene, "bandNames", value(`["NIR"]`)), "bandNames must have two names."},
		{200, greatest(call("Image.normalizedDifference", "input", scene, "bandNames", value(`["RED","NIR"]`))), `{"result":{"nd":0.5}}`},
		{200, greatest(call("Image.add", "image1", scene, "image2", call("Image.constant", "value", value("[1,2]")))), `{"result":{"NIR":81,"RED":32}}`},
		{400, call("Image.constant", "value", value(`"red"`)), "a number or a list of numbers"},
		{400, greatest(call("Image.constant", "value", value("5"))), "An image of constants has no pixel grid to reduce in."},
		{200, greatest(scene, "scale", value("10"), "crs", utm), `"NIR":80`},
		{200, greatest(scene, "crsTransform", value("[10,0,500000,0,-10,4000000]")), `"NIR":80`},
		{400, greatest(scene, "scale", value("30")), "The simulator reduces only in the pixels of the image"},
		{400, greatest(scene, "maxPixels", value("1")), "Too many pixels in the region."},
		{501, greatest(scene, "bestEffort", value("true")), "does not support this value of the argument bestEffort"},
		{200, greatest(scene, "geometry", polygon("[[[500000,3999980],[500010,3999980],[500010,4000000],[500000,4000000],[500000,3999980]]]")), `{"result":{"NIR":60,"RED":20}}`},
		{400, polygon("[[0,0],[1,0],[0,1]]"), "only polygons of one ring that are rectangles along the axes."},
		{400, greatest(scene, "geometry", call("GeometryConstructors.BBox", "west", value("140"), "south", value("35"), "east", value("141"), "north", value("36"))), "The simulator does not reproject."},
		{400, call("GeometryConstructors.BBox", "west", value("141"), "south", value("35"), "east", value("140"), "north", value("36")), "The rectangle must have its low corner first"},
		{400, call("GeometryConstructors.Rectangle", "coordinates", value("[1]"), "crs", utm, "geodesic", value("false")), "coordinates must be the low and the high corner"},
		{400, call("Projection", "crs", value(`"EPSG:2154"`)), "The simulator knows the systems"},
	} {
		send(step.code, "POST", project+"/value:compute", `{"expression":{"result":"r","values":{"r":`+step.node+`}}}`, step.want)
	}
	send(400, "POST", project+"/image:computePixels", `{"fileFormat":"NPY","expression":{"result":"r","values":{"r":{"constantValue":1}}}}`, "The result of the expression is not an image.")
}
