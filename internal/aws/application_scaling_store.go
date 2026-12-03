package aws

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A target belongs to one physical DynamoDB table generation and exactly one dimension.
// Both scaling services consult this table before they acquire a dimension.
const appScalingTargetSchema = `CREATE TABLE IF NOT EXISTS aws_app_scaling_targets(
 region TEXT NOT NULL, resource TEXT NOT NULL, dimension TEXT NOT NULL, uid TEXT NOT NULL UNIQUE,
 table_id TEXT NOT NULL,min_cap INTEGER NOT NULL CHECK(min_cap>=1),max_cap INTEGER NOT NULL CHECK(max_cap BETWEEN min_cap AND 40000),
 created_ms INTEGER NOT NULL,PRIMARY KEY(region,resource,dimension));`
const appScalingSchema = appScalingTargetSchema + `
 CREATE TABLE IF NOT EXISTS aws_app_scaling_policies(target_uid TEXT PRIMARY KEY REFERENCES aws_app_scaling_targets(uid) ON DELETE CASCADE,
 name TEXT NOT NULL,uid TEXT NOT NULL UNIQUE,config TEXT NOT NULL,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL,last_minute INTEGER NOT NULL DEFAULT 0,last_change_ms INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS aws_app_scaling_schedules(target_uid TEXT NOT NULL REFERENCES aws_app_scaling_targets(uid) ON DELETE CASCADE,name TEXT NOT NULL,uid TEXT NOT NULL UNIQUE,
 at_ms INTEGER NOT NULL,min_cap INTEGER,max_cap INTEGER,created_ms INTEGER NOT NULL,executed INTEGER NOT NULL DEFAULT 0 CHECK(executed IN(0,1)),PRIMARY KEY(target_uid,name));
 CREATE INDEX IF NOT EXISTS aws_app_scaling_due ON aws_app_scaling_schedules(executed,at_ms);
 CREATE TABLE IF NOT EXISTS aws_app_scaling_activities(seq INTEGER PRIMARY KEY AUTOINCREMENT,uid TEXT UNIQUE NOT NULL,region TEXT NOT NULL,resource TEXT NOT NULL,dimension TEXT NOT NULL,
 cause TEXT NOT NULL,description TEXT NOT NULL,at_ms INTEGER NOT NULL,status TEXT NOT NULL DEFAULT 'Successful' CHECK(status IN ('Successful','Failed')));
 CREATE TABLE IF NOT EXISTS aws_app_scaling_settings(id INTEGER PRIMARY KEY CHECK(id=1),page_key BLOB NOT NULL CHECK(length(page_key)=32));`

type ApplicationScaling struct {
	db       *sql.DB
	now      func() time.Time
	pageKey  [32]byte
	snapshot func(context.Context, string) (func(string, string) string, error)
}
type appScalingTarget struct {
	Region, Resource, Dimension, UID, TableID string
	Min, Max, Created                         int64
}

func NewApplicationScaling(db *sql.DB, plans *AutoScalingPlansStore, snapshot func(context.Context, string) (func(string, string) string, error)) (*ApplicationScaling, error) {
	if db == nil || plans == nil || plans.db != db || snapshot == nil {
		return nil, errors.New("Application Auto Scaling requires the local scaling plan store and caller policy")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(appScalingSchema); err != nil {
		return nil, err
	}
	// Earlier snapshots stored only successful capacity changes.
	var hasActivityStatus bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('aws_app_scaling_activities') WHERE name='status')`).Scan(&hasActivityStatus); err != nil {
		return nil, err
	}
	if !hasActivityStatus {
		if _, err = tx.Exec(`ALTER TABLE aws_app_scaling_activities ADD COLUMN status TEXT NOT NULL DEFAULT 'Successful' CHECK(status IN ('Successful','Failed'))`); err != nil {
			return nil, err
		}
	}
	var key [32]byte
	rand.Read(key[:])
	if _, err = tx.Exec(`INSERT INTO aws_app_scaling_settings(id,page_key) VALUES(1,?) ON CONFLICT(id) DO NOTHING`, key[:]); err != nil {
		return nil, err
	}
	var stored []byte
	if err = tx.QueryRow(`SELECT page_key FROM aws_app_scaling_settings WHERE id=1`).Scan(&stored); err != nil {
		return nil, err
	}
	if len(stored) != len(key) {
		return nil, errors.New("invalid Application Auto Scaling page key")
	}
	copy(key[:], stored)
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &ApplicationScaling{db: db, now: time.Now, pageKey: key, snapshot: snapshot}, nil
}

func loadAppScalingTarget(ctx context.Context, tx *sql.Tx, region, resource, dimension string) (appScalingTarget, error) {
	t := appScalingTarget{Region: region, Resource: resource, Dimension: dimension}
	err := tx.QueryRowContext(ctx, `SELECT uid,table_id,min_cap,max_cap,created_ms FROM aws_app_scaling_targets WHERE region=? AND resource=? AND dimension=?`, region, resource, dimension).Scan(&t.UID, &t.TableID, &t.Min, &t.Max, &t.Created)
	return t, err
}

// SQLite reports rows affected by the statement itself. Related writes and
// triggers can still change its result before the transaction ends.
type appScalingWrite struct {
	*sql.Tx
	checks []appScalingPostcondition
}
type appScalingPostcondition struct {
	query string
	args  []any
}

func (tx *appScalingWrite) expect(query string, args ...any) {
	tx.checks = append(tx.checks, appScalingPostcondition{query, args})
}
func (tx *appScalingWrite) expectTarget(t appScalingTarget) {
	tx.expect(`SELECT EXISTS(SELECT 1 FROM aws_app_scaling_targets WHERE uid=? AND region=? AND resource=? AND dimension=? AND table_id=? AND min_cap=? AND max_cap=? AND created_ms=?)`, t.UID, t.Region, t.Resource, t.Dimension, t.TableID, t.Min, t.Max, t.Created)
}
func (tx *appScalingWrite) expectTable(table DynamoDBTable) {
	tx.expect(`SELECT EXISTS(SELECT 1 FROM aws_dynamodb_tables WHERE region=? AND name=? AND table_id=? AND billing='PROVISIONED' AND read_units=? AND write_units=?)`, table.Region, table.Name, table.TableID, table.ReadUnits, table.WriteUnits)
}
func (tx *appScalingWrite) expectPolicy(t appScalingTarget, name, uid, config string, created, updated, minute, lastChange int64) {
	tx.expect(`SELECT EXISTS(SELECT 1 FROM aws_app_scaling_policies WHERE target_uid=? AND name=? AND uid=? AND config=? AND created_ms=? AND updated_ms=? AND last_minute=? AND last_change_ms=?)`, t.UID, name, uid, config, created, updated, minute, lastChange)
}
func (tx *appScalingWrite) expectSchedule(t appScalingTarget, name, uid string, at, created int64, lower, upper sql.NullInt64, executed bool) {
	tx.expect(`SELECT EXISTS(SELECT 1 FROM aws_app_scaling_schedules WHERE target_uid=? AND name=? AND uid=? AND at_ms=? AND created_ms=? AND min_cap IS ? AND max_cap IS ? AND executed=?)`, t.UID, name, uid, at, created, lower, upper, executed)
}
func (tx *appScalingWrite) commit(ctx context.Context) error {
	for _, check := range tx.checks {
		var persisted bool
		if err := tx.QueryRowContext(ctx, check.query, check.args...).Scan(&persisted); err != nil {
			return err
		}
		if !persisted {
			return errors.New("Application Auto Scaling did not persist the requested change")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func appScalingTable(ctx context.Context, tx *appScalingWrite, t appScalingTarget) (DynamoDBTable, error) {
	if err := ctx.Err(); err != nil {
		return DynamoDBTable{}, err
	}
	table, err := readDynamoTable(tx, t.Region, aspTableName(t.Resource))
	var missing dynamoFailure
	if errors.As(err, &missing) || err == nil && (table.TableID != t.TableID || table.BillingMode != "PROVISIONED") {
		return DynamoDBTable{}, aspNotFound("The registered provisioned table generation is unavailable.")
	}
	if err == nil && !appScalingDimension(t.Dimension) {
		return DynamoDBTable{}, errors.New("invalid stored scalable dimension")
	}
	return table, err
}

func (t appScalingTarget) capacity(table DynamoDBTable) int64 {
	if t.Dimension == autoScalingWriteDimension {
		return table.WriteUnits
	}
	return table.ReadUnits
}

func appScalingExec(ctx context.Context, tx *appScalingWrite, query string, args ...any) error {
	r, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("Application Auto Scaling write did not change the expected row")
	}
	return nil
}
func setAppScalingCapacity(ctx context.Context, tx *appScalingWrite, t appScalingTarget, table DynamoDBTable, desired int64, cause string, now time.Time) error {
	if desired < t.Min || desired > t.Max {
		return aspInvalid("Desired capacity must be inside the registered bounds.")
	}
	current := t.capacity(table)
	if t.Dimension == autoScalingWriteDimension {
		table.WriteUnits = desired
	} else {
		table.ReadUnits = desired
	}
	tx.expectTable(table)
	if current == desired {
		return nil
	}
	update := `UPDATE aws_dynamodb_tables SET read_units=? WHERE region=? AND name=? AND table_id=? AND billing='PROVISIONED' AND read_units=?`
	if t.Dimension == autoScalingWriteDimension {
		update = `UPDATE aws_dynamodb_tables SET write_units=? WHERE region=? AND name=? AND table_id=? AND billing='PROVISIONED' AND write_units=?`
	}
	if err := appScalingExec(ctx, tx, update, desired, t.Region, aspTableName(t.Resource), t.TableID, current); err != nil {
		return err
	}
	description := fmt.Sprintf("Set %s from %d to %d capacity units.", t.Dimension, current, desired)
	return recordAppScalingActivity(ctx, tx, t, cause, description, "Successful", now)
}

func recordAppScalingActivity(ctx context.Context, tx *appScalingWrite, t appScalingTarget, cause, description, status string, now time.Time) error {
	uid, err := ssmNewCommandID()
	if err != nil {
		return err
	}
	if err = appScalingExec(ctx, tx, `INSERT INTO aws_app_scaling_activities(uid,region,resource,dimension,cause,description,status,at_ms) VALUES(?,?,?,?,?,?,?,?)`, uid, t.Region, t.Resource, t.Dimension, cause, description, status, now.UnixMilli()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM aws_app_scaling_activities WHERE seq <= (SELECT seq FROM aws_app_scaling_activities ORDER BY seq DESC LIMIT 1 OFFSET 1024)`); err != nil {
		return err
	}
	tx.expect(`SELECT EXISTS(SELECT 1 FROM aws_app_scaling_activities WHERE uid=? AND region=? AND resource=? AND dimension=? AND cause=? AND description=? AND status=? AND at_ms=?)
        AND NOT EXISTS(SELECT 1 FROM aws_app_scaling_activities LIMIT 1 OFFSET 1024)`, uid, t.Region, t.Resource, t.Dimension, cause, description, status, now.UnixMilli())
	return nil
}

func applyAppScalingBounds(ctx context.Context, tx *appScalingWrite, t appScalingTarget, table DynamoDBTable, lower, upper int64, cause string, now time.Time) error {
	if lower < 1 || upper > maxAutoScalingCapacity || upper < lower {
		return aspInvalid("Minimum and maximum capacity must be ordered and between 1 and 40000.")
	}
	current := t.capacity(table)
	if t.Min != lower || t.Max != upper {
		if err := appScalingExec(ctx, tx, `UPDATE aws_app_scaling_targets SET min_cap=?,max_cap=? WHERE uid=? AND table_id=? AND min_cap=? AND max_cap=?`, lower, upper, t.UID, t.TableID, t.Min, t.Max); err != nil {
			return err
		}
		t.Min, t.Max = lower, upper
	}
	tx.expectTarget(t)
	return setAppScalingCapacity(ctx, tx, t, table, min(max(current, lower), upper), cause, now)
}
func (t appScalingTarget) arn() string {
	return "arn:aws:application-autoscaling:" + t.Region + ":000000000000:scalable-target/" + strings.ReplaceAll(t.UID, "-", "")
}
func (t appScalingTarget) dependentARN(kind, uid, name string) string {
	return "arn:aws:autoscaling:" + t.Region + ":000000000000:" + kind + ":" + uid + ":resource/dynamodb/" + t.Resource + ":" + map[string]string{"scalingPolicy": "policyName", "scheduledAction": "scheduledActionName"}[kind] + "/" + name
}
