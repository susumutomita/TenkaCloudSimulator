package earthengine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

const (
	keptOperations = 100 // the newest are kept
	maxMissing     = 16
)

var (
	requestID = regexp.MustCompile(`^[a-zA-Z0-9-]{0,60}$`)
	objectURI = regexp.MustCompile(`^gs://([^/]+)/(.+)$`)
)

type missingData struct {
	Values gaps `json:"values"`
}

// gaps are the values that mark missing data.
type gaps []number

func (g *gaps) UnmarshalJSON(raw []byte) error {
	if json.Unmarshal(raw, (*[]number)(g)) != nil || len(*g) > maxMissing {
		return jsonwire.Refusal(fmt.Sprintf(`missingData.values must be a list of at most %d numbers or "NaN".`, maxMissing))
	}
	return nil
}

type importRequest struct {
	RequestID   string `json:"requestId"`
	Description string `json:"description"`
	Overwrite   bool   `json:"overwrite"`
	Manifest    struct {
		Name     string `json:"name"`
		Tilesets []struct {
			ID      string `json:"id"`
			Sources []struct {
				URIs []string `json:"uris"`
			} `json:"sources"`
		} `json:"tilesets"`
		Bands []struct {
			ID          string       `json:"id"`
			Tileset     string       `json:"tilesetId"`
			Index       int32        `json:"tilesetBandIndex"`
			MissingData *missingData `json:"missingData"`
		} `json:"bands"`
		MissingData *missingData `json:"missingData"`
		Properties  properties   `json:"properties"`
		StartTime   string       `json:"startTime"`
		EndTime     string       `json:"endTime"`
	} `json:"imageManifest"`
}

// importImage reads a GeoTIFF object and stores its pixels as an asset. The
// operation that it returns has ended. A file that cannot be used makes it
// fail; a request that cannot be met makes none.
func (e *Engine) importImage(q *request) (any, error) {
	var given importRequest
	if err := decode(q.body, "ImportImageRequest", &given); err != nil {
		return nil, err
	}
	m := &given.Manifest
	a := asset{kind: raster, document: document{StartTime: m.StartTime, EndTime: m.EndTime, Properties: m.Properties}}
	var own bool
	if a.path, own = strings.CutPrefix(m.Name, e.assetName("")); !own || !validPath(a.path) {
		return nil, invalid("imageManifest.name must be " + e.assetName("") + " and parts of 1 to 100 letters, digits, hyphens and underscores, separated by /.")
	}
	if !requestID.MatchString(given.RequestID) || len(given.Description) > 1000 {
		return nil, invalid("requestId has at most 60 letters, digits and hyphens, and description at most 1000 bytes.")
	}
	if len(m.Tilesets) != 1 || len(m.Tilesets[0].Sources) != 1 || len(m.Tilesets[0].Sources[0].URIs) != 1 {
		return nil, invalid("The simulator reads one tileset with one source and one URI. It makes no mosaic and reads no sidecar files.")
	}
	uri := m.Tilesets[0].Sources[0].URIs[0]
	if !objectURI.MatchString(uri) {
		return nil, invalid("The URI of the source must be gs://BUCKET/OBJECT.")
	}
	seen := map[string]bool{}
	for i, b := range m.Bands {
		if !bandName.MatchString(b.ID) || seen[b.ID] || b.Tileset != m.Tilesets[0].ID || b.Index < 0 || i >= maxBands {
			return nil, invalid(fmt.Sprintf("imageManifest.bands[%d] needs an id of its own of 1 to 100 letters, digits, hyphens and underscores, the tilesetId of the tileset and a tilesetBandIndex. An image has at most %d bands.", i, maxBands))
		}
		seen[b.ID] = true
	}
	if _, err := a.document.settle(); err != nil {
		return nil, err
	}
	// The destination is checked before the object is read, and again with the
	// write, because no transaction is open in between.
	if err := e.transact(q.ctx, func(tx *sql.Tx) error { return e.free(tx, &given, a.path) }); err != nil {
		return nil, err
	}
	began := e.stamp()
	pixels, said, failure, err := e.readSource(q.ctx, uri, &given, &a.document)
	if err != nil {
		return nil, err
	}
	metadata := object{"@type": "type.googleapis.com/google.earthengine.v1.OperationMetadata", "type": "INGEST_IMAGE", "state": "SUCCEEDED", "attempt": 1, "priority": 100, "progress": 1,
		"description": given.Description, "createTime": began, "startTime": began, "stages": []object{{"displayName": "Read the source", "description": said, "completeWorkUnits": 1, "totalWorkUnits": "1"}}}
	if given.Description == "" {
		metadata["description"] = `Ingest image: "` + m.Name + `"`
	}
	id := rand.Text()
	operation := object{"name": "projects/" + e.config.Project + "/operations/" + id, "done": true, "metadata": metadata}
	if failure != "" {
		metadata["state"], metadata["progress"] = "FAILED", 0
		delete(metadata, "stages")
		operation["error"] = object{"code": 3, "message": failure}
	} else {
		operation["response"] = object{"@type": "type.googleapis.com/google.protobuf.Empty"}
	}
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		if err := e.free(tx, &given, a.path); err != nil {
			return err
		}
		if failure == "" {
			if err := e.save(tx, &a, pixels); err != nil {
				return err
			}
		}
		metadata["updateTime"], metadata["endTime"] = e.stamp(), e.stamp()
		text, err := json.Marshal(operation)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO gcp_earthengine_operations(project, id, request, document) VALUES(?,?,?,?)", e.config.Project, id, given.RequestID, text); err != nil {
			return err
		}
		return retention.Newest(tx, "gcp_earthengine_operations", e.config.Project, keptOperations, "true")
	})
	if err != nil {
		return nil, err
	}
	return operation, nil
}

// free checks that an import may write its asset.
func (e *Engine) free(tx *sql.Tx, given *importRequest, path string) error {
	if given.RequestID != "" {
		var used bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_earthengine_operations WHERE project=? AND request=?)", e.config.Project, given.RequestID).Scan(&used); err != nil {
			return err
		}
		if used {
			return &apiError{409, "ALREADY_EXISTS", "An operation with this requestId already exists. List the operations to find it."}
		}
	}
	if !given.Overwrite {
		if err := e.vacant(tx, path); err != nil {
			return err
		}
	}
	old, err := e.load(tx, path, nil)
	var refusal *apiError
	if errors.As(err, &refusal) && refusal.code == 404 {
		_, err := e.parent(tx, path)
		return err
	}
	if err == nil && old.kind != raster {
		err = invalid("The asset is a folder. overwrite replaces only an image.")
	}
	return err
}

// readSource reads the object into the document and the pixels of an asset. It
// says what it read, or why the file cannot be used.
func (e *Engine) readSource(ctx context.Context, uri string, given *importRequest, d *document) (pixels []byte, said, failure string, err error) {
	parts := objectURI.FindStringSubmatch(uri)
	data, err := storage.ReadProjectObject(ctx, e.db, e.config.Environment, e.config.Project, parts[1], parts[2], maxObject)
	switch {
	case errors.Is(err, storage.ErrObjectNotFound):
		return nil, "", "The object " + clip(uri) + " does not exist in the Cloud Storage of the project.", nil
	case errors.Is(err, storage.ErrObjectTooLarge):
		return nil, "", fmt.Sprintf("The object %s is larger than %d bytes.", clip(uri), maxObject), nil
	case err != nil:
		return nil, "", "", err
	}
	s, refusal := readGeoTIFF(data)
	if refusal != nil {
		return nil, "", "The simulator cannot read " + clip(uri) + ": " + refusal.Error() + ".", nil
	}
	missing := s.nodata
	if given.Manifest.MissingData != nil {
		missing = given.Manifest.MissingData.Values
	}
	indices := []int{}
	for i, b := range given.Manifest.Bands {
		own := missing
		if b.MissingData != nil {
			own = b.MissingData.Values
		}
		if int(b.Index) >= s.bands {
			return nil, "", fmt.Sprintf("The band %s reads the band at index %d, and %s has %d bands.", b.ID, b.Index, clip(uri), s.bands), nil
		}
		indices, d.Bands = append(indices, int(b.Index)), append(d.Bands, storedBand{given.Manifest.Bands[i].ID, own})
	}
	if len(indices) == 0 {
		for i := range s.bands {
			indices, d.Bands = append(indices, i), append(d.Bands, storedBand{"b" + strconv.Itoa(i+1), missing})
		}
	}
	size := s.grid.cells() * sampleTypes[s.kind].size
	if total := size * len(indices); total > maxObject {
		return nil, "", fmt.Sprintf("The bands take %d bytes, more than %d.", total, maxObject), nil
	}
	d.Grid, d.Type = &s.grid, s.kind
	pixels = make([]byte, 0, size*len(indices))
	for i, index := range indices {
		if refusal := s.check(index, d.Bands[i].Missing); refusal != nil {
			return nil, "", "The simulator cannot use " + clip(uri) + ": " + refusal.Error() + ".", nil
		}
		pixels = append(pixels, s.pixels[index*size:][:size]...)
	}
	return pixels, fmt.Sprintf("%d bytes of %s: a GeoTIFF of %d by %d pixels, %d bands of the type %s, %s. Stored are %d bands.",
		len(data), uri, s.grid.Width, s.grid.Height, s.bands, s.kind, s.grid.String(), len(indices)), "", nil
}

func (e *Engine) getOperation(q *request) (any, error) {
	var text string
	err := e.db.QueryRowContext(q.ctx, "SELECT document FROM gcp_earthengine_operations WHERE project=? AND id=?", e.config.Project, q.path).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &apiError{404, "NOT_FOUND", fmt.Sprintf("The operation does not exist. The simulator keeps the newest %d.", keptOperations)}
	}
	return json.RawMessage(text), err
}

func (e *Engine) listOperations(q *request) (any, error) {
	const list = "operations"
	size, last, err := q.page(list, keptOperations)
	if err != nil {
		return nil, err
	}
	before := int64(math.MaxInt64)
	if last != "" {
		if before, err = strconv.ParseInt(last, 10, 64); err != nil {
			return nil, invalid("The page token is not one of this list.")
		}
	}
	rows, err := e.db.QueryContext(q.ctx, "SELECT seq, document FROM gcp_earthengine_operations WHERE seq<? AND project=? ORDER BY seq DESC LIMIT ?", before, e.config.Project, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found, reply := []json.RawMessage{}, object{}
	for rows.Next() {
		var text string
		var seq int64
		if err := rows.Scan(&seq, &text); err != nil {
			return nil, err
		}
		if len(found) == size {
			reply["nextPageToken"] = pageToken(list, strconv.FormatInt(before, 10))
			break
		}
		found, before = append(found, json.RawMessage(text)), seq
	}
	reply["operations"] = slices.Clip(found)
	return reply, rows.Err()
}
