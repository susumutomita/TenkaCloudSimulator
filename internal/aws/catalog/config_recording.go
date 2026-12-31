package catalog

import (
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"time"
)

// configRecordedType maps one stored catalog kind onto the AWS Config resource
// type of the same resource. Only these kinds are recorded: services outside
// the catalog (S3, IAM, EC2, Lambda and others) keep their own stores, which
// AWS Config does not read.
type configRecordedType struct {
	service, kind, resourceType string
	// byARN uses the resource ARN as resourceId and reports no resourceName;
	// otherwise both are the resource name, which is unique for these kinds.
	byARN bool
}

var configRecordedTypes = []configRecordedType{
	{"acm", "certificate", "AWS::ACM::Certificate", true},
	{"athena", "workGroup", "AWS::Athena::WorkGroup", false},
	{"cloudtrail", "trail", "AWS::CloudTrail::Trail", false},
	{"codebuild", "project", "AWS::CodeBuild::Project", false},
	{"events", "eventBus", "AWS::Events::EventBus", false},
	{"rds", "dbSubnetGroup", "AWS::RDS::DBSubnetGroup", false},
	{"redshift", "clusterParameterGroup", "AWS::Redshift::ClusterParameterGroup", false},
	{"redshift", "clusterSubnetGroup", "AWS::Redshift::ClusterSubnetGroup", false},
}

// configItemVersion is the configuration item version the pinned model names
// ("As of Version 1.3, the relatedEvents field is empty").
const configItemVersion = "1.3"

type configKey struct{ resourceType, id string }

func configNotDiscovered(key configKey) error {
	return &fault{kind: "notfound", code: "ResourceNotDiscoveredException", message: "Resource " + key.id + " of resourceType:" + key.resourceType + " is unknown or has not been discovered."}
}

type configLive struct {
	name, arn, document, tags, digest string
	seq                               int64
}

type configTracked struct {
	name, arn, digest string
	rowSeq, latest    int64
	deleted           bool
}

// configSync is one recording pass followed by one rule evaluation pass for
// the request's Region. It runs inside the caller's write transaction.
func (q *request) configSync(tx *sql.Tx) error {
	now := q.now().UnixMilli()
	recorder, found, err := configRecorderIn(tx, q.region)
	if err != nil {
		return err
	}
	if found {
		status, err := configStatusIn(tx, q.region)
		if err != nil {
			return err
		}
		if status.recording {
			if err := configCapture(tx, q.region, configScope(recorder.Document), now); err != nil {
				return err
			}
		}
	}
	return configEvaluate(tx, q.region, now)
}

// configCapture compares the stored resources of the recorded kinds with what
// the recorder last saw and writes one configuration item per difference:
// ResourceDiscovered for a new resource, OK for a changed document or tag
// set, ResourceDeleted for a missing one. Changes between two passes are
// therefore coalesced into the state at the later pass.
func configCapture(tx *sql.Tx, region string, inScope func(string) bool, now int64) error {
	live := map[configKey]configLive{}
	for _, t := range configRecordedTypes {
		if !inScope(t.resourceType) {
			continue
		}
		rows, err := tx.Query(`SELECT name, arn, document, tags, seq FROM aws_catalog_resources WHERE service=? AND kind=? AND region=? ORDER BY seq`, t.service, t.kind, region)
		if err != nil {
			return err
		}
		for rows.Next() {
			var l configLive
			if err := rows.Scan(&l.name, &l.arn, &l.document, &l.tags, &l.seq); err != nil {
				rows.Close()
				return err
			}
			tags := map[string]string{}
			if !json.Valid([]byte(l.document)) || json.Unmarshal([]byte(l.tags), &tags) != nil || tags == nil {
				rows.Close()
				return errors.New("catalog resource " + l.arn + " is corrupt; preserved for explicit repair")
			}
			if l.document, err = withoutStackMember(l.document); err != nil {
				rows.Close()
				return err
			}
			sum := sha256.Sum256([]byte(l.document + "\x00" + l.tags))
			l.digest = hex.EncodeToString(sum[:])
			key := configKey{t.resourceType, l.name}
			if t.byARN {
				key.id, l.name = l.arn, ""
			}
			live[key] = l
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	tracked := map[configKey]configTracked{}
	rows, err := tx.Query(`SELECT resource_type, resource_id, resource_name, arn, row_seq, digest, deleted_ms IS NOT NULL, latest_state FROM aws_config_resources WHERE region=?`, region)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key configKey
		var t configTracked
		if err := rows.Scan(&key.resourceType, &key.id, &t.name, &t.arn, &t.rowSeq, &t.digest, &t.deleted, &t.latest); err != nil {
			rows.Close()
			return err
		}
		tracked[key] = t
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	item := func(key configKey, name, arn, status, document, tags string) (int64, error) {
		result, err := tx.Exec(`INSERT INTO aws_config_items(region, resource_type, resource_id, resource_name, arn, capture_ms, status, configuration, tags) VALUES(?,?,?,?,?,?,?,?,?)`,
			region, key.resourceType, key.id, name, arn, now, status, document, tags)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}
	// A tracked resource whose row is gone, or was replaced by a new row with
	// the same identity, is recorded as deleted first.
	gone := make([]configKey, 0)
	for key, t := range tracked {
		if l, ok := live[key]; inScope(key.resourceType) && !t.deleted && (!ok || l.seq != t.rowSeq) {
			gone = append(gone, key)
		}
	}
	sort.Slice(gone, func(i, j int) bool { return tracked[gone[i]].latest < tracked[gone[j]].latest })
	for _, key := range gone {
		t := tracked[key]
		state, err := item(key, t.name, t.arn, "ResourceDeleted", "", "{}")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE aws_config_resources SET deleted_ms=?, latest_state=? WHERE region=? AND resource_type=? AND resource_id=?`, now, state, region, key.resourceType, key.id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM aws_config_evaluations WHERE region=? AND resource_type=? AND resource_id=?`, region, key.resourceType, key.id); err != nil {
			return err
		}
		t.deleted = true
		tracked[key] = t
	}
	keys := make([]configKey, 0, len(live))
	for key := range live {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return live[keys[i]].seq < live[keys[j]].seq })
	for _, key := range keys {
		l := live[key]
		t, known := tracked[key]
		status := "OK"
		switch {
		case !known || t.deleted:
			status = "ResourceDiscovered"
		case t.digest == l.digest:
			continue
		}
		state, err := item(key, l.name, l.arn, status, l.document, l.tags)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO aws_config_resources(region, resource_type, resource_id, resource_name, arn, row_seq, digest, deleted_ms, latest_state) VALUES(?,?,?,?,?,?,?,NULL,?)
 ON CONFLICT(region, resource_type, resource_id) DO UPDATE SET resource_name=excluded.resource_name, arn=excluded.arn, row_seq=excluded.row_seq, digest=excluded.digest, deleted_ms=NULL, latest_state=excluded.latest_state`,
			region, key.resourceType, key.id, l.name, l.arn, l.seq, l.digest, state); err != nil {
			return err
		}
	}
	// History bound: beyond configHistoryLimit, the oldest items that are not
	// the current item of a live resource are removed, and a deleted resource
	// with no item left is forgotten.
	if _, err := tx.Exec(`DELETE FROM aws_config_items WHERE state_id IN (
 SELECT i.state_id FROM aws_config_items i JOIN aws_config_resources r
  ON r.region=i.region AND r.resource_type=i.resource_type AND r.resource_id=i.resource_id
 WHERE i.region=? AND (r.deleted_ms IS NOT NULL OR r.latest_state<>i.state_id)
 ORDER BY i.state_id DESC LIMIT -1 OFFSET ?)`, region, configHistoryLimit); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM aws_config_resources WHERE region=? AND deleted_ms IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM aws_config_items i WHERE i.region=aws_config_resources.region AND i.resource_type=aws_config_resources.resource_type AND i.resource_id=aws_config_resources.resource_id)`, region); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE aws_config_recorder_status SET last_change_ms=CASE WHEN last_status='Success' THEN last_change_ms ELSE ? END, last_status='Success' WHERE region=?`, now, region)
	return err
}

type configItem struct {
	state, capture                                   int64
	resourceType, id, name, arn, status, config, tag string
}

const configItemColumns = "state_id, capture_ms, resource_type, resource_id, resource_name, arn, status, configuration, tags"

func scanConfigItem(s scanner) (configItem, error) {
	var i configItem
	err := s.Scan(&i.state, &i.capture, &i.resourceType, &i.id, &i.name, &i.arn, &i.status, &i.config, &i.tag)
	return i, err
}

// configItemOutput renders the members shared by ConfigurationItem and
// BaseConfigurationItem; full adds the two members only the former has.
func (q *request) configItemOutput(i configItem, full bool) (map[string]any, error) {
	out := map[string]any{"version": configItemVersion, "accountId": q.e.cfg.Account, "configurationItemCaptureTime": configMillis(i.capture),
		"configurationItemStatus": i.status, "configurationStateId": strconv.FormatInt(i.state, 10), "arn": i.arn,
		"resourceType": i.resourceType, "resourceId": i.id, "awsRegion": q.region}
	if i.name != "" {
		out["resourceName"] = i.name
	}
	if i.status != "ResourceDeleted" {
		out["configuration"] = i.config
	}
	if full {
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(i.tag), &tags); err != nil || tags == nil {
			return nil, errors.New("AWS Config item tags are corrupt; preserved for explicit repair")
		}
		rendered := map[string]any{}
		for key, value := range tags {
			rendered[key] = value
		}
		sum := md5.Sum([]byte(i.config + "\x00" + i.tag))
		out["tags"], out["configurationItemMD5Hash"] = rendered, hex.EncodeToString(sum[:])
	}
	return out, nil
}

// configPage reads the page size and continuation of a request whose limit
// member treats an absent value and 0 as the default.
func (q *request) configPage(limitMember, tokenMember, scope string, fallback int) (int, int64, error) {
	limit := fallback
	if value, ok := q.input[limitMember].(int64); ok && value > 0 {
		limit = int(value)
	}
	var after int64
	if token, ok := q.input[tokenMember].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", message: "The specified next token is not valid for this operation, Region and filter."}
		}
	}
	return limit, after, nil
}

func (q *request) configHistory() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	key := configKey{dataText(q.input["resourceType"]), dataText(q.input["resourceId"])}
	// An absent laterTime is the current time; the token scope keeps it
	// absent, so a token stays valid while the clock moves.
	// It also sets no upper bound on the query: the pass of this very request
	// may capture an item at a clock reading later than the one taken here.
	later, bound, upper := q.now().UnixMilli(), "now", int64(math.MaxInt64)
	if value, ok := q.input["laterTime"].(time.Time); ok {
		later = value.UnixMilli()
		bound, upper = strconv.FormatInt(later, 10), later
	}
	earlier := int64(-1)
	if value, ok := q.input["earlierTime"].(time.Time); ok {
		earlier = value.UnixMilli()
		if earlier >= later {
			return nil, Failure("InvalidTimeRangeException", "The earlier time is not chronologically before the later time.")
		}
	}
	forward := q.input["chronologicalOrder"] == "Forward"
	scope := key.resourceType + "\x00" + key.id + "\x00" + strconv.FormatInt(earlier, 10) + "\x00" + bound + "\x00" + strconv.FormatBool(forward)
	limit, after, err := q.configPage("limit", "nextToken", scope, 10)
	if err != nil {
		return nil, err
	}
	var items []configItem
	err = q.commit(func(tx *sql.Tx) error {
		discovered := false
		if err := q.configSync(tx); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_config_resources WHERE region=? AND resource_type=? AND resource_id=?)`, q.region, key.resourceType, key.id).Scan(&discovered); err != nil {
			return err
		}
		if !discovered {
			// Refused inside the transaction, so the pass above rolls back.
			return configNotDiscovered(key)
		}
		// Reverse order (the default) pages downwards from the newest item.
		query := "SELECT " + configItemColumns + " FROM aws_config_items WHERE region=? AND resource_type=? AND resource_id=? AND capture_ms>=? AND capture_ms<=?"
		if forward {
			query += " AND state_id>? ORDER BY state_id LIMIT ?"
		} else {
			query += " AND (?=0 OR state_id<?) ORDER BY state_id DESC LIMIT ?"
		}
		args := []any{q.region, key.resourceType, key.id, earlier, upper, after}
		if !forward {
			args = append(args, after)
		}
		rows, err := tx.Query(query, append(args, limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanConfigItem(rows)
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(items) > limit {
		items = items[:limit]
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, items[limit-1].state)
	}
	rendered := make([]any, 0, len(items))
	for _, item := range items {
		value, err := q.configItemOutput(item, true)
		if err != nil {
			return nil, err
		}
		rendered = append(rendered, value)
	}
	out["configurationItems"] = rendered
	return q.configProject(out)
}

func (q *request) configDiscovered() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	resourceType := dataText(q.input["resourceType"])
	ids, byID := q.input["resourceIds"].([]any)
	name, byName := q.input["resourceName"].(string)
	if byID && byName {
		return nil, invalid("Specify either resourceIds or resourceName, not both.")
	}
	if byID && (len(ids) < 1 || len(ids) > 20) {
		return nil, invalid("resourceIds lists a minimum of 1 and a maximum of 20 resource IDs.")
	}
	deleted, _ := q.input["includeDeletedResources"].(bool)
	wanted := map[string]bool{}
	sorted := make([]string, 0, len(ids))
	for _, item := range ids {
		id, _ := item.(string)
		if !wanted[id] {
			sorted = append(sorted, id)
		}
		wanted[id] = true
	}
	sort.Strings(sorted)
	scope := resourceType + "\x00" + strconv.FormatBool(deleted) + "\x00" + strconv.FormatBool(byName) + "\x00" + name
	for _, id := range sorted {
		scope += "\x00" + id
	}
	limit, after, err := q.configPage("limit", "nextToken", scope, 100)
	if err != nil {
		return nil, err
	}
	identifiers := []any{}
	var last int64
	more := false
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.configSync(tx); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT rowid, resource_id, resource_name, deleted_ms FROM aws_config_resources WHERE region=? AND resource_type=? AND rowid>? ORDER BY rowid`, q.region, resourceType, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rowid int64
			var id, resourceName string
			var gone sql.NullInt64
			if err := rows.Scan(&rowid, &id, &resourceName, &gone); err != nil {
				return err
			}
			if gone.Valid && !deleted || byID && !wanted[id] || byName && resourceName != name {
				continue
			}
			if len(identifiers) == limit {
				more = true
				break
			}
			item := map[string]any{"resourceType": resourceType, "resourceId": id}
			if resourceName != "" {
				item["resourceName"] = resourceName
			}
			if gone.Valid {
				item["resourceDeletionTime"] = configMillis(gone.Int64)
			}
			identifiers, last = append(identifiers, item), rowid
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"resourceIdentifiers": identifiers}
	if more {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return q.configProject(out)
}

func (q *request) configBatchGet() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	keys, _ := q.input["resourceKeys"].([]any)
	var items []configItem
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.configSync(tx); err != nil {
			return err
		}
		seen := map[configKey]bool{}
		for _, value := range keys {
			member, _ := value.(map[string]any)
			key := configKey{dataText(member["resourceType"]), dataText(member["resourceId"])}
			if seen[key] {
				continue
			}
			seen[key] = true
			// One query joins the tracked resource with its current item, so a
			// deleted or unknown resource simply contributes nothing.
			item, err := scanConfigItem(tx.QueryRow(`SELECT i.state_id, i.capture_ms, i.resource_type, i.resource_id, i.resource_name, i.arn, i.status, i.configuration, i.tags
 FROM aws_config_resources r JOIN aws_config_items i ON i.state_id=r.latest_state
 WHERE r.region=? AND r.resource_type=? AND r.resource_id=? AND r.deleted_ms IS NULL`, q.region, key.resourceType, key.id))
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rendered := make([]any, 0, len(items))
	for _, item := range items {
		value, err := q.configItemOutput(item, false)
		if err != nil {
			return nil, err
		}
		rendered = append(rendered, value)
	}
	return q.configProject(map[string]any{"baseConfigurationItems": rendered, "unprocessedResourceKeys": []any{}})
}
