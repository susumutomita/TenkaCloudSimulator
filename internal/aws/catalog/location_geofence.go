package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Native Amazon Location Service geofences, device positions, tracker
// consumers and the local geofence event log. Collections and trackers stay
// rows of aws_catalog_resources; their children cascade with them.
const locationSchema = `
CREATE TABLE IF NOT EXISTS aws_location_geofences(collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, geometry TEXT NOT NULL, properties TEXT NOT NULL, created INTEGER NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(collection, id));
CREATE TABLE IF NOT EXISTS aws_location_inside(collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 device TEXT NOT NULL, geofences TEXT NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(collection, device));
CREATE TABLE IF NOT EXISTS aws_location_positions(seq INTEGER PRIMARY KEY AUTOINCREMENT, tracker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 device TEXT NOT NULL, sample INTEGER NOT NULL, received INTEGER NOT NULL, position TEXT NOT NULL, accuracy TEXT NOT NULL, properties TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_location_positions_device ON aws_location_positions(tracker, device, sample);
CREATE TABLE IF NOT EXISTS aws_location_consumers(tracker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 collection TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, PRIMARY KEY(tracker, collection));
CREATE INDEX IF NOT EXISTS aws_location_consumers_collection ON aws_location_consumers(collection);
CREATE TABLE IF NOT EXISTS aws_location_events(seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, at INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_location_events_region ON aws_location_events(region, seq);
CREATE TABLE IF NOT EXISTS aws_location_places(seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, document TEXT NOT NULL);
`

const (
	locationGeofencesPerCollection = 50000               // quota page: Geofences per Geofence Collection
	locationConsumersPerTracker    = 5                   // quota page: Tracker consumers per tracker
	locationRetention              = 30 * 24 * time.Hour // BatchUpdateDevicePosition and BatchEvaluateGeofences documentation
	locationGeofenceBytes          = 16 << 20            // simulator budget for stored geofence geometry and properties per team
	locationPositionsPerTracker    = 10000               // simulator budget for retained positions per tracker
	locationDevicesPerCollection   = 10000               // simulator budget for tracked geofence membership per collection
	locationEventHistory           = 1000                // simulator budget for kept geofence and position events per Region
	locationEventListMax           = 100
	locationDefaultPage            = 100 // documented default of every native list member here
)

var locationResourceName = regexp.MustCompile(`^[-._\w]{1,100}$`)

func (q *request) locationARN(kind, name string) string {
	return "arn:aws:geo:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + name
}

func locationNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// locationRow resolves a collection, tracker or place index by its documented name only.
func (q *request) locationRow(db querier, kind, name string) (row, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service='location' AND region=? AND kind=? AND parent='' AND name=?", q.region, kind, name))
	if errors.Is(err, sql.ErrNoRows) {
		label := map[string]string{"geofenceCollection": "Geofence collection", "tracker": "Tracker", "placeIndex": "Place index"}[kind]
		return row{}, locationNotFound("%s %s does not exist.", label, name)
	}
	return r, err
}

// locationRead runs a multi-statement read in one transaction so a
// concurrent delete answers not found, never a partial result.
func (q *request) locationRead(read func(tx *sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// locationPage reads MaxResults and NextToken. A token is bound to the
// operation and resource it was issued for and carries the last key served.
func (q *request) locationPage(scope string) (after string, limit int, err error) {
	limit = locationDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return "", limit, nil
	}
	raw, decodeErr := base64.RawURLEncoding.DecodeString(token)
	prefix := q.op.Name + "\x00" + scope + "\x00"
	if decodeErr != nil || !strings.HasPrefix(string(raw), prefix) || len(raw) == len(prefix) {
		return "", 0, invalid("The NextToken does not belong to this request.")
	}
	return strings.TrimPrefix(string(raw), prefix), limit, nil
}

func (q *request) locationToken(scope, key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(q.op.Name + "\x00" + scope + "\x00" + key))
}

// locationProject passes a native result through the official output shape.
// Results hold only JSON values (strings, float64, int64, lists and maps).
func (q *request) locationProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, fmt.Errorf("location %s output is not representable", q.op.Name)
	}
	return projected.(map[string]any), nil
}

func locationTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func batchItemError(code, message string) map[string]any {
	return map[string]any{"Code": code, "Message": message}
}

func locationMessage(err error) string {
	var f *fault
	if errors.As(err, &f) {
		return f.message
	}
	return err.Error()
}

// --- Geofences ---

type locFence struct {
	id         string
	shape      locShape
	properties map[string]any
}

func (q *request) locationCollectionTarget() (string, string) {
	name, _ := q.input["CollectionName"].(string)
	return name, q.locationARN("geofence-collection", name)
}

// locationStoreFence inserts or replaces one geofence after the documented
// quota and the simulator's storage budget are checked in the transaction.
func locationStoreFence(tx *sql.Tx, collection, id string, geometry, properties any, now int64) (created int64, err error) {
	geometryText, err := json.Marshal(stored(geometry))
	if err != nil {
		return 0, err
	}
	if properties == nil {
		properties = map[string]any{}
	}
	propertiesText, err := json.Marshal(properties)
	if err != nil {
		return 0, err
	}
	var existing sql.NullInt64
	var count, used int64
	if err := tx.QueryRow(`SELECT (SELECT created FROM aws_location_geofences WHERE collection=? AND id=?), (SELECT count(*) FROM aws_location_geofences WHERE collection=?),
 (SELECT COALESCE(sum(length(geometry)+length(properties)),0) FROM aws_location_geofences WHERE NOT (collection=? AND id=?))`, collection, id, collection, collection, id).Scan(&existing, &count, &used); err != nil {
		return 0, err
	}
	if !existing.Valid && count >= locationGeofencesPerCollection {
		return 0, invalid("A geofence collection holds at most %d geofences.", locationGeofencesPerCollection)
	}
	if used+int64(len(geometryText)+len(propertiesText)) > locationGeofenceBytes {
		return 0, invalid("The simulator keeps at most 16 MiB of geofence geometry and properties per team.")
	}
	created = now
	if existing.Valid {
		created = existing.Int64
	}
	_, err = tx.Exec(`INSERT INTO aws_location_geofences(collection, id, geometry, properties, created, updated) VALUES(?,?,?,?,?,?)
 ON CONFLICT(collection, id) DO UPDATE SET geometry=excluded.geometry, properties=excluded.properties, updated=excluded.updated`,
		collection, id, string(geometryText), string(propertiesText), created, now)
	return created, err
}

func locationPutGeofence(q *request) (map[string]any, error) {
	if _, err := locationGeometry(q.input["Geometry"], "Geometry"); err != nil {
		return nil, err
	}
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	id, _ := q.input["GeofenceId"].(string)
	now := q.now().UnixMilli()
	var created int64
	err := q.commit(func(tx *sql.Tx) error {
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		created, err = locationStoreFence(tx, collection.ARN, id, q.input["Geometry"], q.input["GeofenceProperties"], now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"GeofenceId": id, "CreateTime": locationTime(created), "UpdateTime": locationTime(now)})
}

func locationBatchPutGeofence(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	entries, _ := q.input["Entries"].([]any)
	now := q.now().UnixMilli()
	var successes, failures []any
	err := q.commit(func(tx *sql.Tx) error {
		successes, failures = []any{}, []any{}
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		for i, item := range entries {
			entry, _ := item.(map[string]any)
			id, _ := entry["GeofenceId"].(string)
			if _, err := locationGeometry(entry["Geometry"], fmt.Sprintf("Entries[%d].Geometry", i)); err != nil {
				failures = append(failures, map[string]any{"GeofenceId": id, "Error": batchItemError("ValidationError", locationMessage(err))})
				continue
			}
			created, err := locationStoreFence(tx, collection.ARN, id, entry["Geometry"], entry["GeofenceProperties"], now)
			var f *fault
			if errors.As(err, &f) {
				failures = append(failures, map[string]any{"GeofenceId": id, "Error": batchItemError("ValidationError", f.message)})
				continue
			}
			if err != nil {
				return err
			}
			successes = append(successes, map[string]any{"GeofenceId": id, "CreateTime": locationTime(created), "UpdateTime": locationTime(now)})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"Successes": successes, "Errors": failures})
}

func locationFenceView(id, geometry, properties string, created, updated int64) (map[string]any, error) {
	view := map[string]any{"GeofenceId": id, "Status": "ACTIVE", "CreateTime": locationTime(created), "UpdateTime": locationTime(updated)}
	var g, p any
	if err := json.Unmarshal([]byte(geometry), &g); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(properties), &p); err != nil {
		return nil, err
	}
	view["Geometry"] = g
	if m, _ := p.(map[string]any); len(m) > 0 {
		view["GeofenceProperties"] = m
	}
	return view, nil
}

func locationGetGeofence(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	id, _ := q.input["GeofenceId"].(string)
	var view map[string]any
	err := q.locationRead(func(tx *sql.Tx) error {
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		var geometry, properties string
		var created, updated int64
		err = tx.QueryRow("SELECT geometry, properties, created, updated FROM aws_location_geofences WHERE collection=? AND id=?", collection.ARN, id).Scan(&geometry, &properties, &created, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			return locationNotFound("Geofence %s does not exist in geofence collection %s.", id, name)
		}
		if err != nil {
			return err
		}
		view, err = locationFenceView(id, geometry, properties, created, updated)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(view)
}

func locationListGeofences(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	after, limit, err := q.locationPage(arn)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Entries": []any{}}
	err = q.locationRead(func(tx *sql.Tx) error {
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT id, geometry, properties, created, updated FROM aws_location_geofences WHERE collection=? AND id>? ORDER BY id LIMIT ?", collection.ARN, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		entries := []any{}
		for rows.Next() {
			var id, geometry, properties string
			var created, updated int64
			if err := rows.Scan(&id, &geometry, &properties, &created, &updated); err != nil {
				return err
			}
			if len(entries) == limit {
				last := entries[len(entries)-1].(map[string]any)["GeofenceId"].(string)
				out["NextToken"] = q.locationToken(arn, last)
				break
			}
			view, err := locationFenceView(id, geometry, properties, created, updated)
			if err != nil {
				return err
			}
			entries = append(entries, view)
		}
		out["Entries"] = entries
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(out)
}

func locationBatchDeleteGeofence(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	ids, _ := q.input["GeofenceIds"].([]any)
	var failures []any
	err := q.commit(func(tx *sql.Tx) error {
		failures = []any{}
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		for _, item := range ids {
			id, _ := item.(string)
			result, err := tx.Exec("DELETE FROM aws_location_geofences WHERE collection=? AND id=?", collection.ARN, id)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				failures = append(failures, map[string]any{"GeofenceId": id, "Error": batchItemError("ResourceNotFoundError", "Geofence "+id+" does not exist.")})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"Errors": failures})
}

// locationDescribeCollection reports the stored collection with the number
// of geofences it holds, read in the same transaction.
func locationDescribeCollection(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.locationRead(func(tx *sql.Tx) error {
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		var count int64
		if err := tx.QueryRow("SELECT count(*) FROM aws_location_geofences WHERE collection=?", collection.ARN).Scan(&count); err != nil {
			return err
		}
		document := make(map[string]any, len(collection.Document)+1)
		for k, v := range collection.Document {
			document[k] = v
		}
		document["GeofenceCount"] = count
		collection.Document = document
		out = q.output(collection, nil)
		return nil
	})
	return out, err
}

// --- Evaluation and events ---

type locUpdate struct {
	device     string
	sample     int64
	point      locPoint
	position   []any
	accuracy   map[string]any
	properties map[string]any
}

func locationUpdateOf(entry map[string]any, at string) (locUpdate, error) {
	u := locUpdate{}
	u.device, _ = entry["DeviceId"].(string)
	if sample, ok := entry["SampleTime"].(time.Time); ok {
		u.sample = sample.UnixMilli()
	}
	point, err := locationPoint(entry["Position"], at+".Position")
	if err != nil {
		return u, err
	}
	u.point = point
	u.position = []any{point.lon, point.lat}
	u.accuracy, _ = entry["Accuracy"].(map[string]any)
	u.properties, _ = entry["PositionProperties"].(map[string]any)
	return u, nil
}

// locationEvaluator evaluates positions against geofence collections inside
// one write transaction and appends the resulting ENTER and EXIT events.
type locationEvaluator struct {
	q      *request
	tx     *sql.Tx
	now    int64
	fences map[string][]locFence
}

func (v *locationEvaluator) load(collection string) ([]locFence, error) {
	if fences, ok := v.fences[collection]; ok {
		return fences, nil
	}
	rows, err := v.tx.Query("SELECT id, geometry, properties FROM aws_location_geofences WHERE collection=? ORDER BY id", collection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var fences []locFence
	for rows.Next() {
		var id, geometry, properties string
		if err := rows.Scan(&id, &geometry, &properties); err != nil {
			return nil, err
		}
		var g any
		if err := json.Unmarshal([]byte(geometry), &g); err != nil {
			return nil, err
		}
		shape, err := locationShapeOf(g, "stored geofence "+id, false)
		if err != nil {
			return nil, fmt.Errorf("stored geofence %s is not valid; preserved for explicit repair: %s", id, locationMessage(err))
		}
		fence := locFence{id: id, shape: shape}
		if err := json.Unmarshal([]byte(properties), &fence.properties); err != nil {
			return nil, err
		}
		fences = append(fences, fence)
	}
	if v.fences == nil {
		v.fences = map[string][]locFence{}
	}
	v.fences[collection] = fences
	return fences, rows.Err()
}

// evaluate compares the geofences that hold a position with the ones the
// device was last observed within (kept for 30 days after its most recent
// update) and records an EXIT for each it left and an ENTER for each it
// entered. A geofence deleted since is forgotten without an event.
func (v *locationEvaluator) evaluate(collection, tracker string, u locUpdate) error {
	fences, err := v.load(collection)
	if err != nil {
		return err
	}
	var previous []string
	var raw string
	var updated int64
	err = v.tx.QueryRow("SELECT geofences, updated FROM aws_location_inside WHERE collection=? AND device=?", collection, u.device).Scan(&raw, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err := v.tx.QueryRow("SELECT count(*) FROM aws_location_inside WHERE collection=? AND updated>?", collection, v.now-locationRetention.Milliseconds()).Scan(&n); err != nil {
			return err
		}
		if n >= locationDevicesPerCollection {
			return invalid("The simulator tracks geofence membership of at most %d devices per geofence collection within the 30-day window.", locationDevicesPerCollection)
		}
	case err != nil:
		return err
	case updated > v.now-locationRetention.Milliseconds():
		if err := json.Unmarshal([]byte(raw), &previous); err != nil {
			return err
		}
	}
	inside := []string{}
	byID := map[string]locFence{}
	for _, fence := range fences {
		byID[fence.id] = fence
		if fence.shape.covers(u.point) {
			inside = append(inside, fence.id)
		}
	}
	resources := []string{collection}
	if tracker != "" {
		resources = append(resources, tracker)
	}
	for _, id := range previous {
		if fence, ok := byID[id]; ok && !slices.Contains(inside, id) {
			if err := v.event(resources, "Location Geofence Event", v.fenceDetail("EXIT", fence, u)); err != nil {
				return err
			}
		}
	}
	for _, id := range inside {
		if !slices.Contains(previous, id) {
			if err := v.event(resources, "Location Geofence Event", v.fenceDetail("ENTER", byID[id], u)); err != nil {
				return err
			}
		}
	}
	text, err := json.Marshal(inside)
	if err != nil {
		return err
	}
	_, err = v.tx.Exec(`DELETE FROM aws_location_inside WHERE collection=? AND updated<=?`, collection, v.now-locationRetention.Milliseconds())
	if err != nil {
		return err
	}
	_, err = v.tx.Exec(`INSERT INTO aws_location_inside(collection, device, geofences, updated) VALUES(?,?,?,?)
 ON CONFLICT(collection, device) DO UPDATE SET geofences=excluded.geofences, updated=excluded.updated`, collection, u.device, string(text), v.now)
	return err
}

func (v *locationEvaluator) fenceDetail(kind string, fence locFence, u locUpdate) map[string]any {
	detail := map[string]any{"EventType": kind, "GeofenceId": fence.id, "DeviceId": u.device, "SampleTime": locationTime(u.sample), "Position": u.position}
	if u.accuracy != nil {
		detail["Accuracy"] = u.accuracy
	}
	if len(fence.properties) > 0 {
		detail["GeofenceProperties"] = fence.properties
	}
	if len(u.properties) > 0 {
		detail["PositionProperties"] = u.properties
	}
	return detail
}

// event appends one EventBridge-shaped event to the bounded local log.
func (v *locationEvaluator) event(resources []string, detailType string, detail map[string]any) error {
	id, err := eventsNewID()
	if err != nil {
		return err
	}
	document, err := json.Marshal(map[string]any{"version": "0", "id": id, "detail-type": detailType, "source": "aws.geo", "account": v.q.e.cfg.Account,
		"time": time.UnixMilli(v.now).UTC().Format(time.RFC3339), "region": v.q.region, "resources": resources, "detail": detail})
	if err != nil {
		return err
	}
	if _, err := v.tx.Exec("INSERT INTO aws_location_events(region, at, document) VALUES(?,?,?)", v.q.region, v.now, string(document)); err != nil {
		return err
	}
	_, err = v.tx.Exec(`DELETE FROM aws_location_events WHERE region=? AND seq <= COALESCE((SELECT seq FROM aws_location_events WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)`,
		v.q.region, v.q.region, locationEventHistory)
	return err
}

func locationBatchEvaluateGeofences(q *request) (map[string]any, error) {
	name, arn := q.locationCollectionTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	updates, _ := q.input["DevicePositionUpdates"].([]any)
	var failures []any
	err := q.commit(func(tx *sql.Tx) error {
		failures = []any{}
		collection, err := q.locationRow(tx, "geofenceCollection", name)
		if err != nil {
			return err
		}
		evaluator := &locationEvaluator{q: q, tx: tx, now: q.now().UnixMilli()}
		for i, item := range updates {
			entry, _ := item.(map[string]any)
			u, err := locationUpdateOf(entry, fmt.Sprintf("DevicePositionUpdates[%d]", i))
			if err == nil {
				err = evaluator.evaluate(collection.ARN, "", u)
			}
			var f *fault
			if errors.As(err, &f) {
				failures = append(failures, map[string]any{"DeviceId": u.device, "SampleTime": locationTime(u.sample), "Error": batchItemError("ValidationError", f.message)})
				continue
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"Errors": failures})
}

// LocationEvents lists the newest local Amazon Location events of a Region,
// newest first. They are the ENTER, EXIT and UPDATE events AWS would publish
// to the EventBridge default event bus; the simulator keeps them here.
func (e *Engine) LocationEvents(ctx context.Context, region string) ([]json.RawMessage, error) {
	rows, err := e.store.db.QueryContext(ctx, "SELECT document FROM aws_location_events WHERE region=? ORDER BY seq DESC LIMIT ?", region, locationEventListMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var document string
		if err := rows.Scan(&document); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(document))
	}
	return out, rows.Err()
}
