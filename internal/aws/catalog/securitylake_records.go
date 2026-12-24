package catalog

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// slCollectionSchema holds, per Region, how far the CloudTrail event history
// has been written to the data lake and what that has used. A data lake's bucket
// and a new source both start with the next event. refused says that the last write failed, so
// the events after seq still wait.
const slCollectionSchema = `
CREATE TABLE IF NOT EXISTS aws_securitylake_collection(
 region TEXT PRIMARY KEY, seq INTEGER NOT NULL, tried_s INTEGER NOT NULL DEFAULT 0,
 objects INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0, refused INTEGER NOT NULL DEFAULT 0);`

const (
	// slTrailSource is the one AWS source whose records the simulator has.
	slTrailSource = "CLOUD_TRAIL_MGMT"
	// slRecordVersion is the source version that is written. The User Guide
	// ties it to OCSF 1.1.0, and version 1.0 to OCSF 1.0.0-rc.2.
	slRecordVersion = "2.0"
	// Simulator limits. AWS states no interval between objects; this one keeps
	// a busy Region from filling the local S3 store with small objects.
	slDeliveryInterval = 30 * time.Second
	slDeliveryEvents   = 1000
	slObjectBytes      = 1 << 20
	slLakeObjects      = 2000
	slLakeBytes        = 8 << 20
)

// slSourceVersion is the version a source is stored under in the bucket. The
// User Guide says that the latest version is ingested by default.
func slSourceVersion(version string) string {
	if version == "" || version == "latest" {
		return slRecordVersion
	}
	return version
}

// slCollects reports whether the simulator has records of an AWS source.
func (e *Engine) slCollects(name, version string) bool {
	return e.cfg.SecurityLake != nil && e.cloudTrailEvents && name == slTrailSource && slSourceVersion(version) == slRecordVersion
}

// slStartCollection gives a Region without a position the one after the events
// that are already recorded.
func (q *request) slStartCollection(tx *sql.Tx, region string) error {
	_, err := tx.ExecContext(q.ctx, `INSERT INTO aws_securitylake_collection(region, seq)
		SELECT ?, COALESCE(max(seq),0) FROM aws_cloudtrail_events WHERE region=? ON CONFLICT DO NOTHING`, region, region)
	return err
}

func (q *request) slStopCollection(tx *sql.Tx, region string) error {
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_securitylake_collection WHERE region=?", region)
	return err
}

// slSourceStatus is the status of one AWS source of a Region: COLLECTING only
// while its events reach the bucket, MISCONFIGURED when the last write was
// refused.
func (q *request) slSourceStatus(tx querier, s slAwsSource, bucketARN string) (string, error) {
	if bucketARN == "" || !q.e.slCollects(s.name, s.version) {
		return "NOT_COLLECTING", nil
	}
	var refused bool
	err := tx.QueryRow("SELECT refused FROM aws_securitylake_collection WHERE region=?", s.region).Scan(&refused)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "NOT_COLLECTING", nil
	case refused:
		return "MISCONFIGURED", err
	}
	return "COLLECTING", err
}

// RunSecurityLake delivers until the simulator stops. Shutdown cancels the
// current transaction and leaves its events for the next run.
func (e *Engine) RunSecurityLake(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.DeliverSecurityLake(ctx)
		}
	}
}

// DeliverSecurityLake writes the CloudTrail events recorded since the last
// delivery to the data lake of every Region that collects them.
func (e *Engine) DeliverSecurityLake(ctx context.Context) {
	if e.cfg.SecurityLake == nil || !e.cloudTrailEvents {
		return
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT s.region, s.version FROM aws_securitylake_aws_sources s
		JOIN aws_securitylake_lakes l ON l.region=s.region WHERE s.source=? AND s.account=?`, slTrailSource, e.cfg.Account)
	if err != nil {
		return
	}
	var regions []string
	for rows.Next() {
		var region, version string
		if rows.Scan(&region, &version) == nil && e.slCollects(slTrailSource, version) {
			regions = append(regions, region)
		}
	}
	rows.Close()
	for _, region := range regions {
		q := &request{e: e, ctx: ctx, region: region}
		// What cannot be stored now is still pending at the next turn.
		_ = q.slTx(q.slDeliver)
	}
}

// slDeliver writes the pending events of one UTC day as one object of JSON
// lines, tells the subscribers of the source, and advances the position in the
// same transaction. A refused write keeps the position.
func (q *request) slDeliver(tx *sql.Tx) error {
	bucketARN, err := slBucketARN(tx, q.region)
	if err != nil || bucketARN == "" {
		return err
	}
	var seq, tried int64
	var objects, stored int
	err = tx.QueryRowContext(q.ctx, "SELECT seq, tried_s, objects, bytes FROM aws_securitylake_collection WHERE region=?", q.region).Scan(&seq, &tried, &objects, &stored)
	if err != nil {
		return err
	}
	now := q.now().UTC()
	if wait := now.Sub(time.Unix(tried, 0)); wait >= 0 && wait < slDeliveryInterval {
		return nil
	}
	refuse := func() error {
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_securitylake_collection SET tried_s=?, refused=1 WHERE region=?", now.Unix(), q.region))
	}
	data, day, last, err := q.slPending(tx, seq)
	if errors.Is(err, errSLRecord) {
		return refuse()
	}
	if err != nil || len(data) == 0 {
		return err
	}
	if objects >= slLakeObjects || stored+len(data) > slLakeBytes {
		return refuse()
	}
	id, err := newID("uuid", "")
	if err != nil {
		return err
	}
	bucket := strings.TrimPrefix(bucketARN, "arn:aws:s3:::")
	key := slSourcePrefix("awsLogSource", slTrailSource, slRecordVersion) + "region=" + q.region + "/accountId=" + q.e.cfg.Account + "/eventDay=" + day + "/" + id + ".json"
	refusal, err := q.e.cfg.SecurityLake.Objects.store(q.ctx, tx, q.region, bucket, key, data)
	if err != nil {
		return err
	}
	if refusal != "" {
		return refuse()
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_securitylake_collection SET seq=?, tried_s=?, objects=objects+1, bytes=bytes+?, refused=0 WHERE region=?",
		last, now.Unix(), len(data), q.region)); err != nil {
		return err
	}
	return q.slNotify(tx, bucketARN, key, data, now)
}

// errSLRecord is an event whose stored record cannot be read. It is never
// skipped: the source stops with the status MISCONFIGURED.
var errSLRecord = errors.New("a recorded CloudTrail event is damaged")

// slPending maps the oldest recorded events after a position to OCSF, all of
// one UTC day, because the day is part of the object key. Supplied synthetic
// events are records of no call, so they do not reach the data lake.
func (q *request) slPending(tx *sql.Tx, after int64) (data []byte, day string, last int64, err error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT seq, event_s, record, resources FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 AND seq>? ORDER BY seq LIMIT ?", q.region, after, slDeliveryEvents)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq, second int64
		var record, resources string
		if err := rows.Scan(&seq, &second, &record, &resources); err != nil {
			return nil, "", 0, err
		}
		at := time.Unix(second, 0).UTC()
		if day == "" {
			day = at.Format("20060102")
		} else if day != at.Format("20060102") {
			break
		}
		line, err := slAPIActivity(record, resources, at)
		if len(data) > 0 && (err != nil || len(data)+len(line) >= slObjectBytes) {
			break
		}
		if err != nil {
			return nil, "", 0, errSLRecord
		}
		data, last = append(append(data, line...), '\n'), seq
	}
	return data, day, last, rows.Err()
}

// slTrailRecord holds the members of a recorded CloudTrail event that the
// mapping uses.
type slTrailRecord struct {
	EventVersion, EventSource, EventName, AwsRegion string
	SourceIPAddress, UserAgent                      string
	RequestID, EventID, RecipientAccountID          string
	ErrorCode, ErrorMessage                         string
	ReadOnly                                        bool
	RequestParameters                               json.RawMessage
	UserIdentity                                    struct{ Type, PrincipalID, AccountID, UserName, AccessKeyID string }
}

// slActivity classifies an event by the readOnly member and the verb of its
// name. AWS publishes the OCSF values but no table for every operation.
func slActivity(event slTrailRecord) (int, string) {
	if event.ReadOnly {
		return 2, "Read"
	}
	for _, rule := range []struct {
		id         int
		name, verb string
	}{{1, "Create", "Create"}, {3, "Update", "Update"}, {3, "Update", "Put"}, {3, "Update", "Modify"}, {4, "Delete", "Delete"}} {
		if strings.HasPrefix(event.EventName, rule.verb) {
			return rule.id, rule.name
		}
	}
	return 99, "Other"
}

// slAPIActivity maps one management event to the simulator's subset of the
// OCSF 1.1.0 class API Activity (https://schema.ocsf.io/1.1.0/classes/api_activity).
// Every required attribute is present, and a value that the event does not hold
// is left out.
func slAPIActivity(record, resources string, at time.Time) ([]byte, error) {
	var event slTrailRecord
	if err := json.Unmarshal([]byte(record), &event); err != nil {
		return nil, err
	}
	var named []NativeResource
	if err := json.Unmarshal([]byte(resources), &named); err != nil {
		return nil, err
	}
	const class = 6003
	activity, activityName := slActivity(event)
	request, response := map[string]any{"uid": event.RequestID}, map[string]any{}
	if len(event.RequestParameters) > 0 && string(event.RequestParameters) != "null" {
		request["data"] = event.RequestParameters
	}
	status, statusID := "Success", 1
	if event.ErrorCode != "" {
		status, statusID = "Failure", 2
		response["error"] = event.ErrorCode
		if event.ErrorMessage != "" {
			response["message"] = event.ErrorMessage
		}
	}
	user := map[string]any{"type": event.UserIdentity.Type, "account": map[string]any{"uid": event.UserIdentity.AccountID}}
	for name, value := range map[string]string{"uid": event.UserIdentity.PrincipalID, "name": event.UserIdentity.UserName, "credential_uid": event.UserIdentity.AccessKeyID} {
		if value != "" {
			user[name] = value
		}
	}
	source := map[string]any{"ip": event.SourceIPAddress}
	if _, err := netip.ParseAddr(event.SourceIPAddress); err != nil {
		source = map[string]any{"domain": event.SourceIPAddress}
	}
	out := map[string]any{
		"class_uid": class, "class_name": "API Activity", "category_uid": 6, "category_name": "Application Activity",
		"activity_id": activity, "activity_name": activityName, "type_uid": class*100 + activity, "type_name": "API Activity: " + activityName,
		"severity_id": 1, "severity": "Informational", "status_id": statusID, "status": status,
		"time": at.UnixMilli(), "time_dt": at.Format(time.RFC3339),
		"metadata": map[string]any{"version": "1.1.0", "uid": event.EventID, "profiles": []string{"cloud", "datetime"},
			"product": map[string]any{"name": "CloudTrail", "vendor_name": "AWS", "version": event.EventVersion, "feature": map[string]any{"name": "Management"}}},
		"cloud": map[string]any{"provider": "AWS", "region": event.AwsRegion, "account": map[string]any{"uid": event.RecipientAccountID}},
		"api":   map[string]any{"operation": event.EventName, "service": map[string]any{"name": event.EventSource}, "request": request, "response": response},
		"actor": map[string]any{"user": user}, "src_endpoint": source,
	}
	if event.UserAgent != "" {
		out["http_request"] = map[string]any{"user_agent": event.UserAgent}
	}
	if len(named) > 0 {
		var list []any
		for _, resource := range named {
			list = append(list, map[string]any{"type": resource.Type, "name": resource.Name})
		}
		out["resources"] = list
	}
	return json.Marshal(out)
}

// slNotify sends the documented object notification to the queue of every
// subscriber of the source. A queue that is full or was deleted misses it, and
// another queue that has the name of a deleted one gets nothing.
func (q *request) slNotify(tx *sql.Tx, bucketARN, key string, data []byte, at time.Time) error {
	subscribers, err := q.slDataSubscribers(tx, q.region)
	if err != nil || q.e.cfg.EventQueueSend == nil {
		return err
	}
	sum := md5.Sum(data)
	body, err := slJSON(map[string]any{"source": "aws.s3", "time": at.Format(time.RFC3339), "account": q.e.cfg.Account, "region": q.region, "resources": []string{bucketARN},
		"detail": map[string]any{"bucket": map[string]any{"name": strings.TrimPrefix(bucketARN, "arn:aws:s3:::")},
			"object": map[string]any{"key": key, "size": len(data), "etag": hex.EncodeToString(sum[:])}, "requester": "securitylake.amazonaws.com"}})
	if err != nil {
		return err
	}
	for _, sub := range subscribers {
		wanted := slices.ContainsFunc(slList(sub.document["sources"]), func(item any) bool {
			source := slObject(slObject(item)["awsLogSource"])
			return source["sourceName"] == slTrailSource && slSourceVersion(slString(source["sourceVersion"])) == slRecordVersion
		})
		if !wanted || sub.document["subscriberEndpoint"] == nil {
			continue
		}
		if stands, err := q.e.cfg.SecurityLake.QueueStands(q.ctx, tx, q.region, slQueueName(sub.id), slString(sub.document[slQueueMade])); err != nil {
			return err
		} else if !stands {
			continue
		}
		var lost *EventDeliveryFailure
		if _, err := q.e.cfg.EventQueueSend(q.ctx, tx, q.region, slQueueName(sub.id), body); err != nil && !errors.As(err, &lost) {
			return err
		}
	}
	return nil
}
