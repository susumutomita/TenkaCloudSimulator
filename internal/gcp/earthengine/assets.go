package earthengine

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// The root folder has the empty path and no row. pixels holds the bands one
// after another, each in rows from the top, in the type of the source and in
// little endian. size counts pixels and document, for the quota.
const schema = `CREATE TABLE IF NOT EXISTS gcp_earthengine_assets(
 project TEXT NOT NULL, path TEXT NOT NULL, parent TEXT NOT NULL, type TEXT NOT NULL CHECK(type IN ('FOLDER','IMAGE')), updated TEXT NOT NULL,
 size INTEGER NOT NULL, document TEXT NOT NULL, pixels BLOB NOT NULL, PRIMARY KEY(project, path));
CREATE INDEX IF NOT EXISTS gcp_earthengine_children ON gcp_earthengine_assets(project, parent, path);
CREATE TABLE IF NOT EXISTS gcp_earthengine_operations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, request TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(project, id))`

const (
	folder = "FOLDER"
	raster = "IMAGE"

	maxAssets     = 1000
	maxStored     = 32 << 20 // bytes of all assets of the project
	maxDocument   = 64 << 10
	maxProperties = 100
)

var (
	assetPath = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}(?:/[A-Za-z0-9_-]{1,100})*$`)
	bandName  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
)

func validPath(path string) bool { return len(path) <= 500 && assetPath.MatchString(path) }

// document is what a stored asset holds beside its pixels.
type document struct {
	StartTime  string       `json:"startTime,omitempty"`
	EndTime    string       `json:"endTime,omitempty"`
	Properties properties   `json:"properties,omitempty"`
	Grid       *grid        `json:"grid,omitempty"` // of an image
	Type       string       `json:"type,omitempty"` // of the pixels of an image
	Bands      []storedBand `json:"bands,omitempty"`
}

type storedBand struct {
	ID      string   `json:"id"`
	Missing []number `json:"missing,omitempty"`
}

type asset struct {
	path, kind, updated string
	size                int64
	document            document
}

// number is a double in protobuf JSON, which writes NaN as a string.
type number float64

func (n number) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(n)) {
		return []byte(`"NaN"`), nil
	}
	return json.Marshal(float64(n))
}

func (n *number) UnmarshalJSON(raw []byte) error {
	if string(raw) == `"NaN"` {
		*n = number(math.NaN())
		return nil
	}
	var value *float64
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return jsonwire.Refusal(`A value of missingData must be a number or "NaN".`)
	}
	*n = number(*value)
	return nil
}

// properties are the user-defined properties of an asset. A null deletes one.
type properties map[string]any

func (p *properties) UnmarshalJSON(raw []byte) error {
	value, err := parseJSON(raw)
	given, ok := value.(map[string]any)
	if err != nil || !ok {
		return jsonwire.Refusal("properties must be an object without repeated keys.")
	}
	for key, value := range given {
		switch value.(type) {
		case string, float64, nil:
		default:
			return jsonwire.Refusal("The property " + strconv.Quote(clip(key)) + " must be a text or a number.")
		}
		if key == "" || len(key) > 100 || key == "system:time_start" || key == "system:time_end" {
			return jsonwire.Refusal("A property name has 1 to 100 bytes. The times of an asset are its startTime and endTime.")
		}
	}
	*p = given
	return nil
}

func clip(text string) string { return text[:min(len(text), 64)] }

// moment normalizes a time of an asset, which is empty when absent.
func moment(name, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", invalid(name + " must be an RFC 3339 time.")
	}
	return at.UTC().Format(time.RFC3339Nano), nil
}

// settle checks a document before it is stored and drops deleted properties.
func (d *document) settle() (string, error) {
	var err error
	if d.StartTime, err = moment("startTime", d.StartTime); err != nil {
		return "", err
	}
	if d.EndTime, err = moment("endTime", d.EndTime); err != nil {
		return "", err
	}
	start, _ := time.Parse(time.RFC3339Nano, d.StartTime)
	if end, err := time.Parse(time.RFC3339Nano, d.EndTime); err == nil && end.Before(start) {
		return "", invalid("endTime is before startTime.")
	}
	for key, value := range d.Properties {
		if value == nil {
			delete(d.Properties, key)
		}
	}
	text, err := json.Marshal(d)
	if err == nil && (len(d.Properties) > maxProperties || len(text) > maxDocument) {
		err = invalid(fmt.Sprintf("An asset has at most %d properties and %d bytes of metadata.", maxProperties, maxDocument))
	}
	return string(text), err
}

func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func missing(name string) error {
	return &apiError{404, "NOT_FOUND", "The asset " + strconv.Quote(clip(name)) + " does not exist in the project. The simulator has no public catalogue."}
}

// load reads an asset and, on request, its pixels.
func (e *Engine) load(tx *sql.Tx, path string, pixels *[]byte) (asset, error) {
	a := asset{path: path, kind: folder}
	if path == "" {
		return a, nil
	}
	if !validPath(path) {
		return a, missing(path)
	}
	var text string
	err := tx.QueryRow("SELECT type, updated, size, document FROM gcp_earthengine_assets WHERE project=? AND path=?", e.config.Project, path).Scan(&a.kind, &a.updated, &a.size, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return a, missing(path)
	}
	if err == nil {
		err = json.Unmarshal([]byte(text), &a.document)
	}
	if err == nil && a.kind == raster && (a.document.Grid == nil || a.document.Grid.Width < 1 || a.document.Grid.Height < 1 || len(a.document.Bands) == 0 || sampleTypes[a.document.Type].size == 0) {
		err = errors.New("the stored image is damaged")
	}
	if err == nil && pixels != nil {
		if err = tx.QueryRow("SELECT pixels FROM gcp_earthengine_assets WHERE project=? AND path=?", e.config.Project, path).Scan(pixels); err == nil && len(*pixels) != a.document.stored() {
			err = errors.New("the stored pixels are damaged")
		}
	}
	return a, err
}

// stored is the number of bytes of the pixels.
func (d *document) stored() int {
	if d.Grid == nil {
		return 0
	}
	return d.Grid.cells() * len(d.Bands) * sampleTypes[d.Type].size
}

// save writes an asset, new or not, within the quota of the project.
func (e *Engine) save(tx *sql.Tx, a *asset, pixels []byte) error {
	text, err := a.document.settle()
	if err != nil {
		return err
	}
	a.updated = e.stamp()
	parent, err := e.parent(tx, a.path)
	if err != nil {
		return err
	}
	if pixels != nil {
		a.size = int64(len(pixels) + len(text))
		_, err = tx.Exec(`INSERT INTO gcp_earthengine_assets(project, path, parent, type, updated, size, document, pixels) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(project, path) DO UPDATE SET updated=excluded.updated, size=excluded.size, document=excluded.document, pixels=excluded.pixels`, e.config.Project, a.path, parent, a.kind, a.updated, a.size, text, pixels)
	} else {
		a.size = int64(a.document.stored() + len(text))
		_, err = tx.Exec("UPDATE gcp_earthengine_assets SET updated=?, size=?, document=? WHERE project=? AND path=?", a.updated, a.size, text, e.config.Project, a.path)
	}
	if err != nil {
		return err
	}
	count, bytes, err := e.usage(tx)
	if err == nil && (count > maxAssets || bytes > maxStored) {
		err = &apiError{429, "RESOURCE_EXHAUSTED", fmt.Sprintf("The project may store %d assets and %d bytes in the simulator. Delete an asset first.", maxAssets, maxStored)}
	}
	return err
}

// parent returns the folder of an asset, which must exist.
func (e *Engine) parent(tx *sql.Tx, path string) (string, error) {
	parent := path[:max(strings.LastIndexByte(path, '/'), 0)]
	holder, err := e.load(tx, parent, nil)
	if err == nil && holder.kind != folder {
		err = invalid("The parent " + strconv.Quote(clip(parent)) + " is not a folder.")
	}
	return parent, err
}

func (e *Engine) usage(tx *sql.Tx) (count, bytes int64, err error) {
	err = tx.QueryRow("SELECT count(*), coalesce(sum(size), 0) FROM gcp_earthengine_assets WHERE project=?", e.config.Project).Scan(&count, &bytes)
	return count, bytes, err
}

func (e *Engine) assetName(path string) string {
	return "projects/" + e.config.Project + "/assets/" + path
}

// basic is an asset in the BASIC view.
func (e *Engine) basic(path, kind string) object {
	return object{"type": kind, "name": e.assetName(path), "id": e.assetName(path)}
}

func (e *Engine) resource(a *asset) object {
	o := e.basic(a.path, a.kind)
	for name, value := range map[string]string{"updateTime": a.updated, "startTime": a.document.StartTime, "endTime": a.document.EndTime} {
		if value != "" {
			o[name] = value
		}
	}
	if len(a.document.Properties) > 0 {
		o["properties"] = a.document.Properties
	}
	if a.kind == raster {
		o["sizeBytes"] = strconv.FormatInt(a.size, 10)
		bands := []object{}
		for _, b := range a.document.Bands {
			band := object{"id": b.ID, "dataType": sampleTypes[a.document.Type].describe(), "grid": a.document.Grid.describe()}
			if len(b.Missing) > 0 {
				band["missingData"] = object{"values": b.Missing}
			}
			bands = append(bands, band)
		}
		o["bands"] = bands
	}
	return o
}

func (e *Engine) createAsset(q *request) (any, error) {
	var given struct {
		Type string `json:"type"`
	}
	if err := decode(q.body, "EarthEngineAsset", &given); err != nil {
		return nil, err
	}
	a := asset{path: q.query.Get("assetId"), kind: given.Type}
	switch {
	case given.Type == raster:
		return nil, unserved("An image asset is made with image:import, from a GeoTIFF object of Cloud Storage.")
	case given.Type != folder:
		return nil, unserved("The simulator creates only assets of the type FOLDER with this method.")
	case q.query.Has("overwrite") && q.query.Get("overwrite") != "false":
		return nil, invalid("overwrite applies to image assets, and this method of the simulator creates folders.")
	case !validPath(a.path):
		return nil, invalid("assetId must have parts of 1 to 100 letters, digits, hyphens and underscores, separated by /, with at most 500 bytes.")
	}
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		if err := e.vacant(tx, a.path); err != nil {
			return err
		}
		return e.save(tx, &a, []byte{})
	})
	return e.resource(&a), err
}

func (e *Engine) vacant(tx *sql.Tx, path string) error {
	var taken bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_earthengine_assets WHERE project=? AND path=?)", e.config.Project, path).Scan(&taken)
	if err == nil && taken {
		err = &apiError{409, "ALREADY_EXISTS", "The asset " + strconv.Quote(e.assetName(path)) + " already exists."}
	}
	return err
}

func (e *Engine) getAsset(q *request) (any, error) {
	var reply object
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		a, err := e.load(tx, q.path, nil)
		if err != nil {
			return err
		}
		reply = e.resource(&a)
		if q.path == "" {
			count, bytes, err := e.usage(tx)
			reply["quota"] = object{"assetCount": strconv.FormatInt(count, 10), "maxAssets": strconv.Itoa(maxAssets), "sizeBytes": strconv.FormatInt(bytes, 10), "maxSizeBytes": strconv.Itoa(maxStored)}
			return err
		}
		return nil
	})
	return reply, err
}

// listAssets lists a folder. The API ignores a filter there and always answers
// in the BASIC view.
func (e *Engine) listAssets(q *request) (any, error) {
	if view := q.query.Get("view"); view != "" && !slices.Contains([]string{"EARTH_ENGINE_ASSET_VIEW_UNSPECIFIED", "FULL", "BASIC"}, view) {
		return nil, invalid("view must be FULL or BASIC.")
	}
	list := "assets " + q.path
	size, last, err := q.page(list, maxAssets)
	if err != nil {
		return nil, err
	}
	reply := object{"assets": []object{}}
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		if a, err := e.load(tx, q.path, nil); err != nil {
			return err
		} else if a.kind != folder {
			return invalid("The asset is an image. Only a folder has assets to list.")
		}
		rows, err := tx.Query("SELECT path, type FROM gcp_earthengine_assets WHERE project=? AND parent=? AND path>? ORDER BY path LIMIT ?", e.config.Project, q.path, last, size+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		found := []object{}
		for rows.Next() {
			var path, kind string
			if err := rows.Scan(&path, &kind); err != nil {
				return err
			}
			if len(found) == size {
				reply["nextPageToken"] = pageToken(list, last)
				break
			}
			found, last = append(found, e.basic(path, kind)), path
		}
		reply["assets"] = found
		return rows.Err()
	})
	return reply, err
}

// fieldMask is a FieldMask. REST clients send its paths as one text; the
// official Python client sends an object with the member paths.
type fieldMask []string

func (m *fieldMask) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		*m = nil
		quoted := false
		for path := range strings.FieldsFuncSeq(text, func(r rune) bool { quoted = quoted != (r == '"'); return r == ',' && !quoted }) {
			*m = append(*m, path)
		}
		return nil
	}
	var message struct {
		Paths []string `json:"paths"`
	}
	if jsonwire.Object(raw, &message) != nil {
		return jsonwire.Refusal("updateMask must be a text of paths separated by commas.")
	}
	*m = message.Paths
	return nil
}

func (e *Engine) patchAsset(q *request) (any, error) {
	var given struct {
		Asset struct {
			StartTime  string     `json:"startTime"`
			EndTime    string     `json:"endTime"`
			Start      string     `json:"start_time"` // as the guide of the Python client writes it
			End        string     `json:"end_time"`
			Properties properties `json:"properties"`
		} `json:"asset"`
		UpdateMask fieldMask `json:"updateMask"`
	}
	if err := decode(q.body, "UpdateAssetRequest", &given); err != nil {
		return nil, err
	}
	if len(given.UpdateMask) == 0 {
		given.UpdateMask = fieldMask{"startTime", "endTime", "properties"}
	}
	var a asset
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		var err error
		if a, err = e.load(tx, q.path, nil); err != nil {
			return err
		}
		if q.path == "" {
			return invalid("The root folder cannot be changed.")
		}
		for _, path := range given.UpdateMask {
			field, key, one := strings.Cut(path, ".")
			switch {
			case path == "startTime" || path == "start_time":
				a.document.StartTime = cmp.Or(given.Asset.StartTime, given.Asset.Start)
			case path == "endTime" || path == "end_time":
				a.document.EndTime = cmp.Or(given.Asset.EndTime, given.Asset.End)
			case path == "properties":
				a.document.Properties = given.Asset.Properties
			case one && field == "properties" && key != "":
				if len(key) > 1 && key[0] == '"' && key[len(key)-1] == '"' {
					key = key[1 : len(key)-1]
				}
				if a.document.Properties == nil {
					a.document.Properties = properties{}
				}
				a.document.Properties[key] = given.Asset.Properties[key] // nil deletes it
			default:
				return invalid("updateMask can name startTime, endTime, properties and properties.NAME, not " + strconv.Quote(clip(path)) + ".")
			}
		}
		return e.save(tx, &a, nil)
	})
	if err != nil {
		return nil, err
	}
	return e.resource(&a), nil
}

func (e *Engine) deleteAsset(q *request) (any, error) {
	return object{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		if q.path == "" {
			return invalid("The root folder cannot be deleted.")
		}
		var parent bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_earthengine_assets WHERE project=? AND parent=?)", e.config.Project, q.path).Scan(&parent); err != nil {
			return err
		}
		if parent {
			return &apiError{400, "FAILED_PRECONDITION", "The folder is not empty. Delete its assets first."}
		}
		result, err := tx.Exec("DELETE FROM gcp_earthengine_assets WHERE project=? AND path=?", e.config.Project, q.path)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, missing(q.path))
		}
		return nil
	})
}
