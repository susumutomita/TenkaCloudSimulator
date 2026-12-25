package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	locationTimeWindow     = 30 * time.Second // TimeBased: at most one stored position per 30 seconds
	locationDistanceFilter = 30.0             // DistanceBased: updates within 30 m are ignored
	locationHistoryDefault = 24 * time.Hour   // GetDevicePositionHistory StartTimeInclusive default
)

func (q *request) locationTrackerTarget() (string, string) {
	name, _ := q.input["TrackerName"].(string)
	return name, q.locationARN("tracker", name)
}

// locationRetained is the oldest receipt time of a retained position.
func (q *request) locationRetained() int64 {
	return q.now().Add(-locationRetention).UnixMilli()
}

type locPosition struct {
	device     string
	sample     int64
	received   int64
	seq        int64
	position   []any
	accuracy   map[string]any
	properties map[string]any
}

func (p locPosition) point() locPoint {
	lon, _ := p.position[0].(float64)
	lat, _ := p.position[1].(float64)
	return locPoint{lon, lat}
}

func (p locPosition) horizontal() float64 {
	h, _ := p.accuracy["Horizontal"].(float64)
	return h
}

func (p locPosition) view(withReceived bool) map[string]any {
	view := map[string]any{"DeviceId": p.device, "SampleTime": locationTime(p.sample), "Position": p.position}
	if withReceived {
		view["ReceivedTime"] = locationTime(p.received)
	}
	if p.accuracy != nil {
		view["Accuracy"] = p.accuracy
	}
	if len(p.properties) > 0 {
		view["PositionProperties"] = p.properties
	}
	return view
}

const locationPositionColumns = "device, sample, received, seq, position, accuracy, properties"

func scanPosition(s scanner) (locPosition, error) {
	var p locPosition
	var position, accuracy, properties string
	if err := s.Scan(&p.device, &p.sample, &p.received, &p.seq, &position, &accuracy, &properties); err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(position), &p.position); err != nil || len(p.position) != 2 {
		return p, errors.New("stored device position is corrupt; preserved for explicit repair")
	}
	if err := json.Unmarshal([]byte(accuracy), &p.accuracy); err != nil {
		return p, errors.New("stored device position accuracy is corrupt; preserved for explicit repair")
	}
	if err := json.Unmarshal([]byte(properties), &p.properties); err != nil {
		return p, errors.New("stored device position properties are corrupt; preserved for explicit repair")
	}
	return p, nil
}

// locationLatest is the retained position with the latest sample time.
func (q *request) locationLatest(db querier, tracker, device string) (locPosition, bool, error) {
	p, err := scanPosition(db.QueryRow("SELECT "+locationPositionColumns+" FROM aws_location_positions WHERE tracker=? AND device=? AND received>? ORDER BY sample DESC, seq DESC LIMIT 1",
		tracker, device, q.locationRetained()))
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

// locationFiltered applies the tracker's PositionFiltering. It reports
// whether the update is evaluated and whether it is stored.
func (q *request) locationFiltered(tx *sql.Tx, tracker row, u locUpdate) (evaluate, store bool, err error) {
	latest, found, err := q.locationLatest(tx, tracker.ARN, u.device)
	if err != nil || !found {
		return true, true, err
	}
	switch tracker.Document["PositionFiltering"] {
	case "DistanceBased":
		moved := haversine(latest.point(), u.point) >= locationDistanceFilter
		return moved, moved, nil
	case "AccuracyBased":
		h, _ := u.accuracy["Horizontal"].(float64)
		moved := haversine(latest.point(), u.point) >= latest.horizontal()+h
		return moved, moved, nil
	}
	var near int
	window := locationTimeWindow.Milliseconds()
	if err := tx.QueryRow("SELECT count(*) FROM aws_location_positions WHERE tracker=? AND device=? AND received>? AND sample>? AND sample<?",
		tracker.ARN, u.device, q.locationRetained(), u.sample-window, u.sample+window).Scan(&near); err != nil {
		return false, false, err
	}
	return true, near == 0, nil
}

func (q *request) locationStorePosition(tx *sql.Tx, tracker string, u locUpdate, received int64) error {
	if _, err := tx.Exec("DELETE FROM aws_location_positions WHERE tracker=? AND received<=?", tracker, q.locationRetained()); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM aws_location_positions WHERE tracker=?", tracker).Scan(&n); err != nil {
		return err
	}
	if n >= locationPositionsPerTracker {
		return invalid("The simulator retains at most %d positions per tracker; delete position history before storing more.", locationPositionsPerTracker)
	}
	position, err := json.Marshal(u.position)
	if err != nil {
		return err
	}
	accuracy, err := json.Marshal(u.accuracy)
	if err != nil {
		return err
	}
	properties := u.properties
	if properties == nil {
		properties = map[string]any{}
	}
	props, err := json.Marshal(properties)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_location_positions(tracker, device, sample, received, position, accuracy, properties) VALUES(?,?,?,?,?,?,?)",
		tracker, u.device, u.sample, received, string(position), string(accuracy), string(props))
	return err
}

func locationBatchUpdateDevicePosition(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	updates, _ := q.input["Updates"].([]any)
	var failures []any
	err := q.commit(func(tx *sql.Tx) error {
		failures = []any{}
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		consumers, err := locationConsumerARNs(tx, tracker.ARN)
		if err != nil {
			return err
		}
		evaluator := &locationEvaluator{q: q, tx: tx, now: q.now().UnixMilli()}
		for i, item := range updates {
			entry, _ := item.(map[string]any)
			u, err := locationUpdateOf(entry, fmt.Sprintf("Updates[%d]", i))
			if err == nil {
				err = q.locationApply(tx, evaluator, tracker, consumers, u)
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

// locationApply filters, stores and evaluates one update. A refused update
// leaves no trace: it runs under a savepoint that is rolled back on refusal.
func (q *request) locationApply(tx *sql.Tx, evaluator *locationEvaluator, tracker row, consumers []string, u locUpdate) error {
	if _, err := tx.Exec("SAVEPOINT location_update"); err != nil {
		return err
	}
	err := q.locationApplyUpdate(tx, evaluator, tracker, consumers, u)
	if err != nil {
		if _, rollback := tx.Exec("ROLLBACK TO location_update"); rollback != nil {
			return rollback
		}
		evaluator.fences = nil
	}
	if _, release := tx.Exec("RELEASE location_update"); release != nil && err == nil {
		return release
	}
	return err
}

func (q *request) locationApplyUpdate(tx *sql.Tx, evaluator *locationEvaluator, tracker row, consumers []string, u locUpdate) error {
	evaluate, store, err := q.locationFiltered(tx, tracker, u)
	if err != nil || !evaluate {
		return err
	}
	if store {
		if err := q.locationStorePosition(tx, tracker.ARN, u, evaluator.now); err != nil {
			return err
		}
		if tracker.Document["EventBridgeEnabled"] == true {
			detail := map[string]any{"EventType": "UPDATE", "TrackerName": tracker.Name, "DeviceId": u.device, "SampleTime": locationTime(u.sample),
				"ReceivedTime": locationTime(evaluator.now), "Position": u.position}
			if u.accuracy != nil {
				detail["Accuracy"] = u.accuracy
			}
			if len(u.properties) > 0 {
				detail["PositionProperties"] = u.properties
			}
			if err := evaluator.event([]string{tracker.ARN}, "Location Device Position Event", detail); err != nil {
				return err
			}
		}
	}
	for _, collection := range consumers {
		if err := evaluator.evaluate(collection, tracker.ARN, u); err != nil {
			return err
		}
	}
	return nil
}

func locationGetDevicePosition(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	device, _ := q.input["DeviceId"].(string)
	var view map[string]any
	err := q.locationRead(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		latest, found, err := q.locationLatest(tx, tracker.ARN, device)
		if err != nil {
			return err
		}
		if !found {
			return locationNotFound("Device %s has no position in tracker %s.", device, name)
		}
		view = latest.view(true)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(view)
}

func locationBatchGetDevicePosition(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	devices, _ := q.input["DeviceIds"].([]any)
	positions, failures := []any{}, []any{}
	err := q.locationRead(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		for _, item := range devices {
			device, _ := item.(string)
			latest, found, err := q.locationLatest(tx, tracker.ARN, device)
			if err != nil {
				return err
			}
			if !found {
				failures = append(failures, map[string]any{"DeviceId": device, "Error": batchItemError("ResourceNotFoundError", "Device "+device+" has no position.")})
				continue
			}
			positions = append(positions, latest.view(true))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"DevicePositions": positions, "Errors": failures})
}

func locationGetDevicePositionHistory(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	device, _ := q.input["DeviceId"].(string)
	now := q.now()
	start, end := now.Add(-locationHistoryDefault), now
	if t, ok := q.input["StartTimeInclusive"].(time.Time); ok {
		start = t
	}
	if t, ok := q.input["EndTimeExclusive"].(time.Time); ok {
		end = t
	}
	if !start.Before(end) {
		return nil, invalid("StartTimeInclusive must be before EndTimeExclusive.")
	}
	scope := arn + "\x00" + device
	after, limit, err := q.locationPage(scope)
	if err != nil {
		return nil, err
	}
	afterSample, afterSeq := int64(-1<<62), int64(0)
	if after != "" {
		sample, seq, ok := strings.Cut(after, ":")
		var e1, e2 error
		afterSample, e1 = strconv.ParseInt(sample, 10, 64)
		afterSeq, e2 = strconv.ParseInt(seq, 10, 64)
		if !ok || e1 != nil || e2 != nil {
			return nil, invalid("The NextToken does not belong to this request.")
		}
	}
	out := map[string]any{}
	err = q.locationRead(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+locationPositionColumns+` FROM aws_location_positions WHERE tracker=? AND device=? AND received>? AND sample>=? AND sample<?
 AND (sample>? OR sample=? AND seq>?) ORDER BY sample, seq LIMIT ?`,
			tracker.ARN, device, q.locationRetained(), start.UnixMilli(), end.UnixMilli(), afterSample, afterSample, afterSeq, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		positions := []any{}
		var last locPosition
		for rows.Next() {
			p, err := scanPosition(rows)
			if err != nil {
				return err
			}
			if len(positions) == limit {
				out["NextToken"] = q.locationToken(scope, fmt.Sprintf("%d:%d", last.sample, last.seq))
				break
			}
			positions = append(positions, p.view(true))
			last = p
		}
		out["DevicePositions"] = positions
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(out)
}

// locationFilterGeometry parses the TrackingFilterGeometry polygon: closed
// rings of 4 to 1000 vertices in all.
func locationFilterGeometry(value any) (locPolygon, error) {
	filter, ok := value.(map[string]any)
	if !ok {
		return nil, nil
	}
	polygon, err := locationPolygon(filter["Polygon"], "FilterGeometry.Polygon", false)
	if err != nil {
		return nil, err
	}
	if polygon.vertices() > locationMaxVertices {
		return nil, invalid("FilterGeometry.Polygon can have between 4 and 1000 vertices.")
	}
	return polygon, nil
}

func locationListDevicePositions(q *request) (map[string]any, error) {
	filter, err := locationFilterGeometry(q.input["FilterGeometry"])
	if err != nil {
		return nil, err
	}
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	after, limit, err := q.locationPage(arn)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.locationRead(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT DISTINCT device FROM aws_location_positions WHERE tracker=? AND received>? AND device>? ORDER BY device", tracker.ARN, q.locationRetained(), after)
		if err != nil {
			return err
		}
		var devices []string
		for rows.Next() {
			var device string
			if err := rows.Scan(&device); err != nil {
				rows.Close()
				return err
			}
			devices = append(devices, device)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		entries := []any{}
		for _, device := range devices {
			latest, found, err := q.locationLatest(tx, tracker.ARN, device)
			if err != nil {
				return err
			}
			if !found || filter != nil && !filter.covers(latest.point()) {
				continue
			}
			if len(entries) == limit {
				out["NextToken"] = q.locationToken(arn, entries[len(entries)-1].(map[string]any)["DeviceId"].(string))
				break
			}
			entries = append(entries, latest.view(false))
		}
		out["Entries"] = entries
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(out)
}

func locationBatchDeleteDevicePositionHistory(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	devices, _ := q.input["DeviceIds"].([]any)
	err := q.commit(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		for _, item := range devices {
			device, _ := item.(string)
			if _, err := tx.Exec("DELETE FROM aws_location_positions WHERE tracker=? AND device=?", tracker.ARN, device); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(map[string]any{"Errors": []any{}})
}

// --- Tracker consumers ---

func locationConsumerARNs(db querier, tracker string) ([]string, error) {
	rows, err := db.Query("SELECT collection FROM aws_location_consumers WHERE tracker=? ORDER BY collection", tracker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var arn string
		if err := rows.Scan(&arn); err != nil {
			return nil, err
		}
		out = append(out, arn)
	}
	return out, rows.Err()
}

// locationConsumer checks that a consumer ARN names a geofence collection of
// this Region and account; cross-account associations are not supported.
func (q *request) locationConsumer() (string, error) {
	consumer, _ := q.input["ConsumerArn"].(string)
	name, ok := strings.CutPrefix(consumer, q.locationARN("geofence-collection", ""))
	if !ok || name == "" || !locationResourceName.MatchString(name) {
		return "", invalid("ConsumerArn must be the ARN of a geofence collection in Region %s of account %s.", q.region, q.e.cfg.Account)
	}
	return consumer, nil
}

func locationAssociateTrackerConsumer(q *request) (map[string]any, error) {
	consumer, err := q.locationConsumer()
	if err != nil {
		return nil, err
	}
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		if _, err := findARN(tx, "location", consumer); errors.Is(err, sql.ErrNoRows) {
			return locationNotFound("Geofence collection %s does not exist.", consumer)
		} else if err != nil {
			return err
		}
		existing, err := locationConsumerARNs(tx, tracker.ARN)
		if err != nil {
			return err
		}
		for _, current := range existing {
			if current == consumer {
				return &fault{kind: "conflict", code: "ConflictException", message: "The geofence collection is already associated with tracker " + name + "."}
			}
		}
		if len(existing) >= locationConsumersPerTracker {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A tracker can be associated with at most %d geofence collections.", locationConsumersPerTracker)}
		}
		_, err = tx.Exec("INSERT INTO aws_location_consumers(tracker, collection) VALUES(?,?)", tracker.ARN, consumer)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func locationDisassociateTrackerConsumer(q *request) (map[string]any, error) {
	consumer, err := q.locationConsumer()
	if err != nil {
		return nil, err
	}
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		result, err := tx.Exec("DELETE FROM aws_location_consumers WHERE tracker=? AND collection=?", tracker.ARN, consumer)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return locationNotFound("Geofence collection %s is not associated with tracker %s.", consumer, name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func locationListTrackerConsumers(q *request) (map[string]any, error) {
	name, arn := q.locationTrackerTarget()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	after, limit, err := q.locationPage(arn)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.locationRead(func(tx *sql.Tx) error {
		tracker, err := q.locationRow(tx, "tracker", name)
		if err != nil {
			return err
		}
		all, err := locationConsumerARNs(tx, tracker.ARN)
		if err != nil {
			return err
		}
		consumers := []any{}
		for _, consumer := range all {
			if consumer <= after {
				continue
			}
			if len(consumers) == limit {
				out["NextToken"] = q.locationToken(arn, consumers[len(consumers)-1].(string))
				break
			}
			consumers = append(consumers, consumer)
		}
		out["ConsumerArns"] = consumers
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.locationProject(out)
}
