package cloudwatchmetrics

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const alarmSchema = `CREATE TABLE IF NOT EXISTS aws_cloudwatch_alarms(region TEXT NOT NULL,name TEXT NOT NULL,generation TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(region,name));
CREATE TABLE IF NOT EXISTS aws_cloudwatch_alarm_settings(id INTEGER PRIMARY KEY CHECK(id=1),secret TEXT NOT NULL);`

func initializeAlarms(tx *sql.Tx) ([]byte, error) {
	if _, err := tx.Exec(alarmSchema); err != nil {
		return nil, err
	}
	var key string
	err := tx.QueryRow("SELECT secret FROM aws_cloudwatch_alarm_settings WHERE id=1").Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		var raw [32]byte
		_, _ = rand.Read(raw[:])
		key = hex.EncodeToString(raw[:])
		if _, err = tx.Exec("INSERT INTO aws_cloudwatch_alarm_settings VALUES(1,?)", key); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("invalid alarm cursor authority")
	}
	return raw, nil
}
func alarmWrite(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	var before, after int64
	if err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after); err != nil {
		return err
	}
	if count != 1 || after-before != 1 {
		return errors.New("alarm mutation was not acknowledged exactly")
	}
	return nil
}
func readAlarm(ctx context.Context, tx *sql.Tx, region, name string) (metricAlarm, error) {
	var a metricAlarm
	var generation, data string
	err := tx.QueryRowContext(ctx, "SELECT generation,document FROM aws_cloudwatch_alarms WHERE region=? AND name=?", region, name).Scan(&generation, &data)
	if err != nil {
		return a, err
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(data)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&a) != nil || decoder.Decode(new(any)) != io.EOF || !typedAlarmDocument([]byte(data), a) || !validSavedAlarm(a) || a.AlarmName != name || a.AlarmArn != alarmARN(region, name) || a.Generation != generation || len(generation) != 32 {
		return a, errors.New("invalid saved alarm identity")
	}
	if raw, err := hex.DecodeString(generation); err != nil || len(raw) != 16 {
		return a, errors.New("invalid saved alarm generation")
	}
	return a, nil
}
func storeAlarm(ctx context.Context, tx *sql.Tx, region string, a metricAlarm, create bool) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	query := "UPDATE aws_cloudwatch_alarms SET document=? WHERE region=? AND name=? AND generation=?"
	args := []any{string(raw), region, a.AlarmName, a.Generation}
	if create {
		query = "INSERT INTO aws_cloudwatch_alarms(region,name,generation,document) VALUES(?,?,?,?)"
		args = []any{region, a.AlarmName, a.Generation, string(raw)}
	}
	if err = alarmWrite(ctx, tx, query, args...); err != nil {
		return err
	}
	var saved string
	if err = tx.QueryRowContext(ctx, "SELECT document FROM aws_cloudwatch_alarms WHERE region=? AND name=? AND generation=?", region, a.AlarmName, a.Generation).Scan(&saved); err != nil {
		return err
	}
	if saved != string(raw) {
		return errors.New("alarm write readback mismatch")
	}
	return nil
}
func (s *Store) saveAlarm(ctx context.Context, region string, c alarmConfig, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := readAlarm(ctx, tx, region, c.AlarmName)
	create := errors.Is(err, sql.ErrNoRows)
	if err != nil && !create {
		return err
	}
	if create {
		var count, total int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FILTER (WHERE region=?), count(*) FROM aws_cloudwatch_alarms", region).Scan(&count, &total); err != nil {
			return err
		}
		if count >= 100 || total >= 1000 {
			return requestError{"LimitExceeded", "Local alarm limits are 100 per Region and 1000 per team.", 400}
		}
		var raw [16]byte
		_, _ = rand.Read(raw[:])
		a = metricAlarm{AlarmArn: alarmARN(region, c.AlarmName), StateValue: "INSUFFICIENT_DATA", StateReason: "No completed local minute has been evaluated.", StateReasonData: `{"version":"1.0","reason":"created"}`, StateUpdatedTimestamp: now.Format(time.RFC3339Nano), StateTransitionedTimestamp: now.Format(time.RFC3339Nano), Generation: hex.EncodeToString(raw[:])}
	}
	a.alarmConfig = c
	a.AlarmConfigurationUpdatedTimestamp = now.Format(time.RFC3339Nano)
	if err = storeAlarm(ctx, tx, region, a, create); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// AlarmObservation contains only the values used in one threshold comparison.
// A nil Value means no matching sample in the completed minute.
type AlarmObservation struct {
	Namespace, MetricName, Unit, Statistic string
	Start, End                             time.Time
	SampleCount                            int
	Value                                  *float64
	ComparisonOperator, State              string
	Threshold                              float64
}

// ObserveAlarm reads the named alarm and samples in the authorized caller's
// transaction. It cannot update the alarm, dispatch actions or start incidents.
func ObserveAlarm(ctx context.Context, tx *sql.Tx, region, name string, now time.Time) (AlarmObservation, error) {
	a, err := readAlarm(ctx, tx, region, name)
	if err != nil {
		return AlarmObservation{}, err
	}
	return measureAlarm(ctx, tx, region, a, now.UTC())
}

func measureAlarm(ctx context.Context, tx *sql.Tx, region string, a metricAlarm, now time.Time) (AlarmObservation, error) {
	end := now.Truncate(time.Minute)
	start := end.Add(-time.Minute)
	rows, err := tx.QueryContext(ctx, `SELECT value FROM aws_cloudwatch_samples WHERE region=? AND namespace=? AND metric=? AND dimensions=? AND unit=? AND at_ns>=? AND at_ns<? ORDER BY at_ns,id`, region, a.Namespace, a.MetricName, a.DimensionsJSON, a.Unit, start.UnixNano(), end.UnixNano())
	if err != nil {
		return AlarmObservation{}, err
	}
	var aggregate aggregate
	for rows.Next() {
		var value float64
		if err = rows.Scan(&value); err != nil {
			rows.Close()
			return AlarmObservation{}, err
		}
		aggregate.add(value)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return AlarmObservation{}, err
	}
	if closeErr != nil {
		return AlarmObservation{}, closeErr
	}
	state := "INSUFFICIENT_DATA"
	value := 0.0
	if aggregate.count > 0 {
		sum := aggregate.sum + aggregate.correction
		switch a.Statistic {
		case "Average":
			value = sum / float64(aggregate.count)
		case "Sum":
			value = sum
		case "SampleCount":
			value = float64(aggregate.count)
		case "Minimum":
			value = aggregate.min
		case "Maximum":
			value = aggregate.max
		default:
			return AlarmObservation{}, errors.New("unsupported saved alarm statistic")
		}
		breach := false
		switch a.ComparisonOperator {
		case "GreaterThanThreshold":
			breach = value > a.Threshold
		case "GreaterThanOrEqualToThreshold":
			breach = value >= a.Threshold
		case "LessThanThreshold":
			breach = value < a.Threshold
		case "LessThanOrEqualToThreshold":
			breach = value <= a.Threshold
		default:
			return AlarmObservation{}, errors.New("unsupported saved alarm comparison")
		}
		state = "OK"
		if breach {
			state = "ALARM"
		}
	}
	observation := AlarmObservation{Namespace: a.Namespace, MetricName: a.MetricName, Unit: a.Unit, Statistic: a.Statistic,
		Start: start, End: end, SampleCount: aggregate.count, ComparisonOperator: a.ComparisonOperator, State: state, Threshold: a.Threshold}
	if aggregate.count > 0 {
		observation.Value = &value
	}
	return observation, nil
}

// evaluateAlarm brings an alarm to its state now and performs its actions in the
// same transaction when it goes into ALARM. performed counts the actions of the
// transaction, which Incident Manager limits.
func (s *Store) evaluateAlarm(ctx context.Context, tx *sql.Tx, region string, a metricAlarm, now time.Time, performed *int) (metricAlarm, error) {
	observation, err := measureAlarm(ctx, tx, region, a, now)
	if err != nil {
		return a, err
	}
	state := observation.State
	reason := "Local completed-minute evaluation: no eligible observations; no statistic was measured."
	if observation.Value != nil {
		reason = fmt.Sprintf("Local completed-minute evaluation: %d samples, %s=%g, %s %g.", observation.SampleCount, a.Statistic, *observation.Value, a.ComparisonOperator, a.Threshold)
	}
	data, err := json.Marshal(struct {
		Version, Start, End, Statistic string
		SampleCount                    int
		Value                          *float64
		Threshold                      float64
	}{"1.0", observation.Start.Format(time.RFC3339), observation.End.Format(time.RFC3339), a.Statistic, observation.SampleCount, observation.Value, a.Threshold})
	if err != nil {
		return a, err
	}
	if state != a.StateValue || reason != a.StateReason || string(data) != a.StateReasonData {
		alarmed := state == "ALARM" && a.StateValue != "ALARM" && a.ActionsEnabled
		if state != a.StateValue {
			a.StateTransitionedTimestamp = now.Format(time.RFC3339Nano)
		}
		a.StateValue, a.StateReason, a.StateReasonData = state, reason, string(data)
		a.StateUpdatedTimestamp = now.Format(time.RFC3339Nano)
		if err = storeAlarm(ctx, tx, region, a, false); err != nil || !alarmed || s.startIncident == nil {
			return a, err
		}
		for _, plan := range a.AlarmActions {
			if err = s.startIncident(ctx, tx, a.AlarmArn, plan, *performed); err != nil {
				return a, err
			}
			*performed++
		}
	}
	return a, nil
}
func (s *Store) evaluateAlarms(ctx context.Context, tx *sql.Tx, region, namespace string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM aws_cloudwatch_alarms WHERE region=? ORDER BY name", region)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	performed := 0
	for _, name := range names {
		a, err := readAlarm(ctx, tx, region, name)
		if err != nil {
			return err
		}
		if a.Namespace == namespace {
			if _, err = s.evaluateAlarm(ctx, tx, region, a, now, &performed); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Store) deleteAlarm(ctx context.Context, region, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := readAlarm(ctx, tx, region, name)
	if errors.Is(err, sql.ErrNoRows) {
		return requestError{"ResourceNotFound", "The named alarm does not exist.", 404}
	}
	if err != nil {
		return err
	}
	if err = alarmWrite(ctx, tx, "DELETE FROM aws_cloudwatch_alarms WHERE region=? AND name=? AND generation=?", region, name, a.Generation); err != nil {
		return err
	}
	var remains int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cloudwatch_alarms WHERE region=? AND name=?", region, name).Scan(&remains); err != nil {
		return err
	}
	if remains != 0 {
		return errors.New("alarm deletion readback mismatch")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

type alarmCursor struct {
	Region, Name, Prefix, State, Last string
	Limit                             int
}

func (s *Store) cursor(q alarmCursor) string {
	raw, _ := json.Marshal(q)
	mac := hmac.New(sha256.New, s.alarmKey)
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), raw...))
}
func (s *Store) marker(region string, q alarmDescribe) (string, error) {
	if q.token == "" {
		return "", nil
	}
	bad := requestError{"InvalidNextToken", "Invalid or differently scoped alarm continuation.", 400}
	raw, err := base64.RawURLEncoding.DecodeString(q.token)
	if err != nil || len(raw) <= sha256.Size {
		return "", bad
	}
	mac := hmac.New(sha256.New, s.alarmKey)
	mac.Write(raw[sha256.Size:])
	if !hmac.Equal(raw[:sha256.Size], mac.Sum(nil)) {
		return "", bad
	}
	var c alarmCursor
	if json.Unmarshal(raw[sha256.Size:], &c) != nil || c.Region != region || c.Name != q.name || c.Prefix != q.prefix || c.State != q.state || c.Limit != q.limit || !printable(c.Last, 255) {
		return "", bad
	}
	return c.Last, nil
}
func (s *Store) describeAlarms(ctx context.Context, region string, q alarmDescribe, now time.Time) ([]metricAlarm, string, error) {
	marker, err := s.marker(region, q)
	if err != nil {
		return nil, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT name FROM aws_cloudwatch_alarms WHERE region=? ORDER BY name", region)
	if err != nil {
		return nil, "", err
	}
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return nil, "", err
		}
		names = append(names, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", err
	}
	var result []metricAlarm
	performed := 0
	for _, name := range names {
		if q.name != "" && name != q.name || !strings.HasPrefix(name, q.prefix) {
			continue
		}
		a, err := readAlarm(ctx, tx, region, name)
		if err != nil {
			return nil, "", err
		}
		a, err = s.evaluateAlarm(ctx, tx, region, a, now, &performed)
		if err != nil {
			return nil, "", err
		}
		if name > marker && (q.state == "" || a.StateValue == q.state) {
			result = append(result, a)
		}
	}
	token := ""
	if len(result) > q.limit {
		result = result[:q.limit]
		token = s.cursor(alarmCursor{region, q.name, q.prefix, q.state, result[len(result)-1].AlarmName, q.limit})
	}
	if err = ctx.Err(); err != nil {
		return nil, "", err
	}
	if err = tx.Commit(); err != nil {
		return nil, "", err
	}
	return result, token, nil
}

// evaluateAllAlarms evaluates the alarms of every Region: those with an action,
// or those without.
func (s *Store) evaluateAllAlarms(ctx context.Context, tx *sql.Tx, now time.Time, withActions bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT region,name FROM aws_cloudwatch_alarms ORDER BY region,name")
	if err != nil {
		return err
	}
	var keys [][2]string
	for rows.Next() {
		var key [2]string
		if err = rows.Scan(&key[0], &key[1]); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(keys) > 1000 {
		return errors.New("saved alarm quota exceeded")
	}
	performed := 0
	for _, key := range keys {
		a, err := readAlarm(ctx, tx, key[0], key[1])
		if err != nil {
			return err
		}
		if withActions != (len(a.AlarmActions) > 0) {
			continue
		}
		if _, err = s.evaluateAlarm(ctx, tx, key[0], a, now, &performed); err != nil {
			return err
		}
	}
	return nil
}

// All private alarm fields are emitted by this provider. A present JSON null
// must not be mistaken for a measured zero, false, or an omitted configuration.
func typedAlarmDocument(data []byte, a metricAlarm) bool {
	var actual, expected map[string]json.RawMessage
	if json.Unmarshal(data, &actual) != nil {
		return false
	}
	canonical, err := json.Marshal(a)
	if err != nil || json.Unmarshal(canonical, &expected) != nil || len(actual) != len(expected) {
		return false
	}
	for key := range expected {
		value, exists := actual[key]
		if !exists || key != "Dimensions" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return false
		}
	}
	return true
}
