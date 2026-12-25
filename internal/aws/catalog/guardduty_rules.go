package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"
)

// guardDutyEventSchema links a finding that a rule made to its source event.
// The key makes one event give at most one finding. The record is a copy,
// because the event history can drop an event before the finding expires.
const guardDutyEventSchema = `
CREATE TABLE IF NOT EXISTS aws_guardduty_finding_events(
 event_id TEXT PRIMARY KEY,
 finding_id TEXT NOT NULL UNIQUE REFERENCES aws_guardduty_findings(id) ON DELETE CASCADE,
 rule TEXT NOT NULL, record TEXT NOT NULL);`

// guardDutyEvent holds the members of a CloudTrail record that rules and
// findings use.
type guardDutyEvent struct {
	EventName, EventSource, SourceIPAddress, UserAgent string

	UserIdentity struct{ Type, PrincipalID, UserName, AccessKeyID string }

	RequestParameters struct {
		BucketName                     string
		PublicAccessBlockConfiguration map[string]bool
	}
}

// guardDutyRule is one detection rule of the simulator. AWS publishes what a
// finding type means, not how GuardDuty detects it.
type guardDutyRule struct {
	// name is reported in the finding, so nobody takes it for AWS detection.
	name string
	// finding is the official type whose documented meaning the event has.
	finding string
	// matches looks at the request of the event. Without it every call matches.
	matches func(guardDutyEvent) bool
}

// guardDutyRules are keyed by the source and name of a management event that
// the simulator records. Only calls that succeeded are evaluated.
// https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_finding-types-iam.html#stealth-iam-cloudtrailloggingdisabled
// https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_finding-types-s3.html#policy-s3-bucketblockpublicaccessdisabled
var guardDutyRules = map[string]guardDutyRule{
	"cloudtrail.amazonaws.com/StopLogging":           {name: "trail-logging-stopped", finding: "Stealth:IAMUser/CloudTrailLoggingDisabled"},
	"cloudtrail.amazonaws.com/DeleteTrail":           {name: "trail-deleted", finding: "Stealth:IAMUser/CloudTrailLoggingDisabled"},
	"s3.amazonaws.com/DeleteBucketPublicAccessBlock": {name: "bucket-public-access-block-deleted", finding: "Policy:S3/BucketBlockPublicAccessDisabled"},
	"s3.amazonaws.com/PutBucketPublicAccessBlock": {name: "bucket-public-access-block-all-off", finding: "Policy:S3/BucketBlockPublicAccessDisabled",
		matches: func(event guardDutyEvent) bool {
			settings := event.RequestParameters.PublicAccessBlockConfiguration
			return len(settings) > 0 && !slices.Contains(slices.Collect(maps.Values(settings)), true)
		}},
}

// guardDutyEnabled is the event of enabling GuardDuty: what the history holds
// before it happened without a detector. guardDutyDisabled ends that detector.
const (
	guardDutyEnabled  = "guardduty.amazonaws.com/CreateDetector"
	guardDutyDisabled = "guardduty.amazonaws.com/DeleteDetector"
)

// guardDutyEvaluate turns the recorded events that no finding names yet into
// findings of the Region's detector. Every GuardDuty transaction starts with
// it, so an event meets the suppression rules that were stored when it
// happened, and a request that is refused stores no finding either.
func (q *request) guardDutyEvaluate(tx *sql.Tx) error {
	if !q.e.cloudTrailEvents {
		return nil
	}
	detectors, err := list(tx, "guardduty", q.region, "detector", "")
	if err != nil || len(detectors) == 0 {
		return err
	}
	detector := detectors[0]
	pending, err := q.guardDutyPending(tx, detector)
	if err != nil || len(pending) == 0 {
		return err
	}
	suppression, err := q.guardDutySuppression(tx, detector)
	var unreadable *fault
	if errors.As(err, &unreadable) {
		// Reading findings reports the filter. The events wait, so that the
		// request can also be the one that repairs or deletes the filter.
		q.guardDutyRefused = err
		return nil
	}
	if err != nil {
		return err
	}
	room, err := q.guardDutyRoom(tx, detector)
	if err != nil {
		return err
	}
	for _, f := range pending[:min(room, len(pending))] {
		if err := q.guardDutyStore(tx, detector, suppression, f); err != nil {
			return err
		}
	}
	return nil
}

// guardDutyPending reads the matching events of the detector's lifetime and of
// the retention period that have no finding, oldest first.
func (q *request) guardDutyPending(tx querier, detector row) ([]gdFinding, error) {
	created, _ := detector.Document["CreatedAt"].(string)
	enabled, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return nil, fmt.Errorf("the creation time of detector %s cannot be read: %w", detector.ID, err)
	}
	watched, _ := json.Marshal(append(slices.Collect(maps.Keys(guardDutyRules)), guardDutyEnabled, guardDutyDisabled))
	rows, err := tx.Query(`SELECT e.event_id, e.event_s, e.source||'/'||e.name, e.record FROM aws_cloudtrail_events e
		WHERE e.region=? AND e.synthetic=0 AND e.event_s>=? AND e.source||'/'||e.name IN (SELECT value FROM json_each(?))
		AND json_extract(e.record,'$.errorCode') IS NULL
		AND NOT EXISTS (SELECT 1 FROM aws_guardduty_finding_events f WHERE f.event_id=e.event_id) ORDER BY e.seq`,
		q.region, max(enabled.Unix(), q.guardDutyCutoff()/1000+1), string(watched))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []gdFinding
	started := false
	for rows.Next() {
		var id, key, record string
		var second int64
		if err := rows.Scan(&id, &second, &key, &record); err != nil {
			return nil, err
		}
		// Event times are whole seconds: the order decides within one. The first
		// event after a deletion made the detector, later ones replay its token.
		if key == guardDutyEnabled || key == guardDutyDisabled {
			if key == guardDutyDisabled || !started {
				pending = nil
			}
			started = key == guardDutyEnabled
			continue
		}
		var event guardDutyEvent
		if err := json.Unmarshal([]byte(record), &event); err != nil {
			return nil, err
		}
		rule := guardDutyRules[key]
		if rule.matches == nil || rule.matches(event) {
			pending = append(pending, gdFinding{kind: rule.finding, created: second * 1000, eventID: id, rule: rule.name, record: record})
		}
	}
	return pending, rows.Err()
}

// provenance describes a finding of a rule from its source event.
func (f gdFinding) provenance(resource, service map[string]any) error {
	var event guardDutyEvent
	if err := json.Unmarshal([]byte(f.record), &event); err != nil {
		return err
	}
	info, err := json.Marshal(map[string]any{"simulatorRule": f.rule, "cloudTrailEvent": json.RawMessage(f.record)})
	if err != nil {
		return err
	}
	service["AdditionalInfo"] = map[string]any{"Value": string(info)}
	call := map[string]any{"Api": event.EventName, "ServiceName": event.EventSource}
	if event.UserAgent != "" {
		call["UserAgent"] = event.UserAgent
	}
	if ip, err := netip.ParseAddr(event.SourceIPAddress); err == nil {
		member := "IpAddressV6"
		if ip.Is4() {
			member = "IpAddressV4"
		}
		call["RemoteIpDetails"] = map[string]any{member: ip.String()}
	}
	service["Action"] = map[string]any{"ActionType": "AWS_API_CALL", "AwsApiCallAction": call}
	identity := map[string]any{"PrincipalId": event.UserIdentity.PrincipalID, "UserName": event.UserIdentity.UserName, "UserType": event.UserIdentity.Type}
	if key := event.UserIdentity.AccessKeyID; key != "" {
		identity["AccessKeyId"] = key
	}
	resource["AccessKeyDetails"] = identity
	if bucket := event.RequestParameters.BucketName; bucket != "" {
		resource["S3BucketDetails"] = []any{map[string]any{"Arn": "arn:aws:s3:::" + bucket, "Name": bucket}}
	}
	return nil
}
