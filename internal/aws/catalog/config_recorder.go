package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"time"
)

// AWS Config keeps its recorder and rules as catalog rows (so the generic tag
// operations reach them by ARN) and everything it derives in its own tables.
// Nothing runs in the background: a recording pass (configSync) runs inside
// the write transaction of each AWS Config request that reads or changes
// recorded state, against the engine clock.
const (
	configModel        = "config"
	configRecorderKind = "configurationRecorder"
	configRuleKind     = "configRule"
	// configRuleQuota is "Maximum number of AWS Config Rules per Region per
	// account" on the AWS Config "Service Limits" page.
	configRuleQuota = 1000
	// configReevaluationInterval is the StartConfigRulesEvaluation limit the
	// API reference states for LimitExceededException: once per minute.
	configReevaluationInterval = time.Minute
	configDefaultName          = "default"
	configReservedPrefix       = "AWSConfigurationRecorderFor"
)

// The recorder and the rule are stored as catalog rows of these two kinds,
// written only by the native handlers. They are not generic resources of the
// specification, so the generic operations and the console descriptors do
// not offer them; the tag operations reach them by ARN. The recorder ID is
// 16 lowercase alphanumerics and the rule ID "config-rule-" with six of them;
// both formats are the simulator's choice.
var (
	configRecorderResource = &Resource{Kind: configRecorderKind, ID: "alnum:16",
		ARN: "arn:{partition}:config:{region}:{account}:configuration-recorder/{name}/{id}"}
	configRuleResource = &Resource{Kind: configRuleKind, ID: "alnum:6:config-rule-",
		ARN: "arn:{partition}:config:{region}:{account}:config-rule/{id}"}
)

// configHistoryLimit is the simulator's bound on configuration items per
// Region that are not the current item of a live resource. It is not an AWS
// quota. Tests lower it.
var configHistoryLimit = 1000

const configSchema = `CREATE TABLE IF NOT EXISTS aws_config_delivery_channels(
 region TEXT PRIMARY KEY, name TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT);
CREATE TABLE IF NOT EXISTS aws_config_recorder_status(
 region TEXT PRIMARY KEY, recording INTEGER NOT NULL, last_start_ms INTEGER, last_stop_ms INTEGER,
 last_status TEXT NOT NULL, last_change_ms INTEGER);
CREATE TABLE IF NOT EXISTS aws_config_reevaluations(region TEXT PRIMARY KEY, started_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_config_resources(
 region TEXT NOT NULL, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL, resource_name TEXT NOT NULL,
 arn TEXT NOT NULL, row_seq INTEGER NOT NULL, digest TEXT NOT NULL, deleted_ms INTEGER, latest_state INTEGER NOT NULL,
 PRIMARY KEY(region, resource_type, resource_id));
CREATE TABLE IF NOT EXISTS aws_config_items(
 state_id INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, resource_type TEXT NOT NULL,
 resource_id TEXT NOT NULL, resource_name TEXT NOT NULL, arn TEXT NOT NULL, capture_ms INTEGER NOT NULL,
 status TEXT NOT NULL, configuration TEXT NOT NULL, tags TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_config_items_resource ON aws_config_items(region, resource_type, resource_id, state_id);
CREATE TABLE IF NOT EXISTS aws_config_evaluations(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 rule_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL, compliance TEXT NOT NULL,
 state_id INTEGER NOT NULL, revision TEXT NOT NULL, ordering_ms INTEGER NOT NULL, recorded_ms INTEGER NOT NULL,
 UNIQUE(rule_arn, resource_type, resource_id));
CREATE TABLE IF NOT EXISTS aws_config_rule_status(
 rule_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 activated_ms INTEGER NOT NULL, invoked_ms INTEGER, started INTEGER NOT NULL)`

func (q *request) configProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode AWS Config output")
	}
	return raw.(map[string]any), nil
}

func configMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// configRecorderIn returns the Region's customer managed recorder, if any.
func configRecorderIn(db querier, region string) (row, bool, error) {
	rows, err := list(db, configModel, region, configRecorderKind, "")
	if err != nil || len(rows) == 0 {
		return row{}, false, err
	}
	return rows[0], true, nil
}

// configRecorderARN is the IAM resource of a recorder operation: the stored
// recorder's ARN when the request names it (or names none), otherwise the
// ARN pattern of the name the request carries.
func (q *request) configRecorderARN(recorder row, found bool, name string) string {
	if found && (name == "" || name == recorder.Name) {
		return recorder.ARN
	}
	if name == "" {
		return q.formatARN(configRecorderResource, "*", "*", nil)
	}
	return q.formatARN(configRecorderResource, "*", name, nil)
}

func configNoRecorder(name string) error {
	return &fault{kind: "notfound", code: "NoSuchConfigurationRecorderException", message: "Cannot find configuration recorder with the specified name '" + name + "'."}
}

// configSameRecorder re-reads the recorder inside the write transaction and
// requires the row the request authorized.
func configSameRecorder(tx *sql.Tx, authorized row) (row, error) {
	current, found, err := configRecorderIn(tx, authorized.Region)
	if err != nil {
		return row{}, err
	}
	if !found || current.ID != authorized.ID {
		return row{}, configNoRecorder(authorized.Name)
	}
	return current, nil
}

// configResourceTypes copies a resource type list, refusing duplicates.
func configResourceTypes(value any) ([]any, error) {
	list, _ := value.([]any)
	seen := map[string]bool{}
	out := make([]any, 0, len(list))
	for _, item := range list {
		name, _ := item.(string)
		if seen[name] {
			return nil, Failure("InvalidRecordingGroupException", "Resource type "+name+" is listed twice.")
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// configRecordingGroup applies the documented recording group rules and
// returns the group as DescribeConfigurationRecorders reports it. An absent
// group is the documented default: all supported resource types.
func configRecordingGroup(value any) (map[string]any, error) {
	bad := func(message string) (map[string]any, error) {
		return nil, Failure("InvalidRecordingGroupException", message)
	}
	group, supplied := value.(map[string]any)
	if !supplied {
		return map[string]any{"allSupported": true, "includeGlobalResourceTypes": false, "resourceTypes": []any{},
			"recordingStrategy": map[string]any{"useOnly": "ALL_SUPPORTED_RESOURCE_TYPES"}}, nil
	}
	all, _ := group["allSupported"].(bool)
	global, _ := group["includeGlobalResourceTypes"].(bool)
	included, err := configResourceTypes(group["resourceTypes"])
	if err != nil {
		return nil, err
	}
	exclusion, _ := group["exclusionByResourceTypes"].(map[string]any)
	excluded, err := configResourceTypes(exclusion["resourceTypes"])
	if err != nil {
		return nil, err
	}
	strategy, _ := group["recordingStrategy"].(map[string]any)
	useOnly, _ := strategy["useOnly"].(string)
	if !all && !global && len(included) == 0 && len(excluded) == 0 && useOnly == "" {
		return bad("Every recording group parameter is null, false or empty.")
	}
	if all && len(included) > 0 {
		return bad("allSupported cannot be true while resourceTypes lists resource types.")
	}
	if all && (useOnly == "EXCLUSION_BY_RESOURCE_TYPES" || len(excluded) > 0) {
		return bad("allSupported cannot be true with the EXCLUSION_BY_RESOURCE_TYPES strategy or excluded resource types.")
	}
	if global && !all {
		return bad("includeGlobalResourceTypes requires allSupported to be true.")
	}
	if len(excluded) > 0 && useOnly != "EXCLUSION_BY_RESOURCE_TYPES" {
		return bad("exclusionByResourceTypes requires the EXCLUSION_BY_RESOURCE_TYPES recording strategy.")
	}
	if len(included) > 0 && len(excluded) > 0 {
		return bad("Resource types cannot be both included and excluded.")
	}
	switch useOnly {
	case "":
		useOnly = "INCLUSION_BY_RESOURCE_TYPES"
		if all {
			useOnly = "ALL_SUPPORTED_RESOURCE_TYPES"
		}
	case "ALL_SUPPORTED_RESOURCE_TYPES":
		if !all {
			return bad("The ALL_SUPPORTED_RESOURCE_TYPES strategy requires allSupported to be true.")
		}
	case "INCLUSION_BY_RESOURCE_TYPES":
		if all {
			return bad("The INCLUSION_BY_RESOURCE_TYPES strategy cannot be used with allSupported.")
		}
	case "EXCLUSION_BY_RESOURCE_TYPES":
		if len(excluded) == 0 {
			return bad("The EXCLUSION_BY_RESOURCE_TYPES strategy needs resource types to exclude.")
		}
	}
	if useOnly == "INCLUSION_BY_RESOURCE_TYPES" && len(included) == 0 {
		return bad("The INCLUSION_BY_RESOURCE_TYPES strategy needs resource types to record.")
	}
	out := map[string]any{"allSupported": all, "includeGlobalResourceTypes": global, "resourceTypes": included,
		"recordingStrategy": map[string]any{"useOnly": useOnly}}
	if useOnly == "EXCLUSION_BY_RESOURCE_TYPES" {
		out["exclusionByResourceTypes"] = map[string]any{"resourceTypes": excluded}
	}
	return out, nil
}

// configRecordingMode accepts continuous recording only. Daily recording
// needs a 24-hour delivery schedule the simulator does not run.
func configRecordingMode(value any) (map[string]any, error) {
	mode, supplied := value.(map[string]any)
	if !supplied {
		return map[string]any{"recordingFrequency": "CONTINUOUS"}, nil
	}
	daily := &fault{kind: "unsupported", message: "The simulator records continuously only; DAILY recording is not implemented."}
	if mode["recordingFrequency"] != "CONTINUOUS" {
		return nil, daily
	}
	out := map[string]any{"recordingFrequency": "CONTINUOUS"}
	overrides, _ := mode["recordingModeOverrides"].([]any)
	for _, item := range overrides {
		if override, _ := item.(map[string]any); override["recordingFrequency"] != "CONTINUOUS" {
			return nil, daily
		}
	}
	if overrides != nil {
		out["recordingModeOverrides"] = overrides
	}
	return out, nil
}

// configScope reports which resource types a stored recording group records.
func configScope(document map[string]any) func(string) bool {
	group, _ := document["recordingGroup"].(map[string]any)
	strategy, _ := group["recordingStrategy"].(map[string]any)
	listed := func(value any) map[string]bool {
		set := map[string]bool{}
		list, _ := value.([]any)
		for _, item := range list {
			name, _ := item.(string)
			set[name] = true
		}
		return set
	}
	switch strategy["useOnly"] {
	case "INCLUSION_BY_RESOURCE_TYPES":
		included := listed(group["resourceTypes"])
		return func(resourceType string) bool { return included[resourceType] }
	case "EXCLUSION_BY_RESOURCE_TYPES":
		exclusion, _ := group["exclusionByResourceTypes"].(map[string]any)
		excluded := listed(exclusion["resourceTypes"])
		return func(resourceType string) bool { return !excluded[resourceType] }
	}
	return func(string) bool { return true }
}

func (q *request) configRecorderOutput(recorder row) map[string]any {
	return map[string]any{"arn": recorder.ARN, "name": recorder.Name, "roleARN": recorder.Document["roleARN"],
		"recordingGroup": recorder.Document["recordingGroup"], "recordingMode": recorder.Document["recordingMode"], "recordingScope": "PAID"}
}

func (q *request) configPutRecorder() (map[string]any, error) {
	input, _ := q.input["ConfigurationRecorder"].(map[string]any)
	name := configDefaultName
	if value, ok := input["name"].(string); ok {
		name = value
	}
	if strings.HasPrefix(name, configReservedPrefix) {
		return nil, Failure("InvalidConfigurationRecorderNameException", "The prefix "+configReservedPrefix+" is reserved for service-linked configuration recorders.")
	}
	if _, ok := input["servicePrincipal"]; ok {
		return nil, Failure("UnmodifiableEntityException", "PutConfigurationRecorder cannot create a service-linked configuration recorder.")
	}
	role, _ := input["roleARN"].(string)
	if role == "" {
		return nil, Failure("InvalidRoleException", "The roleARN of the configuration recorder is null or empty.")
	}
	group, err := configRecordingGroup(input["recordingGroup"])
	if err != nil {
		return nil, err
	}
	mode, err := configRecordingMode(input["recordingMode"])
	if err != nil {
		return nil, err
	}
	existing, found, err := configRecorderIn(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	update := found && existing.Name == name
	target := existing
	if !update {
		id, err := newID(configRecorderResource.ID, name)
		if err != nil {
			return nil, err
		}
		target = row{Service: configModel, Region: q.region, Kind: configRecorderKind, ID: id, Name: name, Tags: map[string]string{},
			ARN: q.formatARN(configRecorderResource, id, name, nil)}
		if tags, ok := q.input["Tags"]; ok {
			target.Tags = q.tagsFrom("TagsList", tags)
		}
	}
	if err := q.authorize(target.ARN); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	if !update && len(target.Tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", target.ARN); err != nil {
			return nil, err
		}
	}
	if found && !update {
		return nil, &fault{kind: "limit", code: "MaxNumberOfConfigurationRecordersExceededException", message: "This Region already has the one customer managed configuration recorder an account can create."}
	}
	// arn and recordingScope are output members. They are accepted only with
	// the values DescribeConfigurationRecorders returns for this recorder.
	if arn, ok := input["arn"].(string); ok && (!update || arn != existing.ARN) {
		return nil, invalid("arn is assigned by AWS Config; it can only repeat the ARN of the recorder being updated.")
	}
	if scope, ok := input["recordingScope"].(string); ok && scope != "PAID" {
		return nil, invalid("A customer managed configuration recorder has the recordingScope PAID.")
	}
	target.Document = map[string]any{"name": name, "roleARN": role, "recordingGroup": group, "recordingMode": mode}
	err = q.commit(func(tx *sql.Tx) error {
		current, present, err := configRecorderIn(tx, q.region)
		if err != nil {
			return err
		}
		if !update {
			if present {
				return &fault{kind: "limit", code: "MaxNumberOfConfigurationRecordersExceededException", message: "This Region already has the one customer managed configuration recorder an account can create."}
			}
			if target.Seq, err = nextSeq(tx); err != nil {
				return err
			}
			if err := insertRow(tx, target); err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO aws_config_recorder_status(region, recording, last_status) VALUES(?, 0, '')
 ON CONFLICT(region) DO UPDATE SET recording=0, last_start_ms=NULL, last_stop_ms=NULL, last_status='', last_change_ms=NULL`, q.region)
			return err
		}
		if !present || current.ID != existing.ID {
			return configNoRecorder(name)
		}
		// Changes made under the previous recording group are recorded before
		// the group is replaced, and the new group is applied at once.
		if err := q.configSync(tx); err != nil {
			return err
		}
		current.Document = target.Document
		if err := updateRow(tx, current); err != nil {
			return err
		}
		return q.configSync(tx)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// configNamedRecorder resolves the single recorder a describe request may
// name by ConfigurationRecorderNames or Arn, after authorization.
func (q *request) configNamedRecorder() (row, bool, error) {
	if _, ok := q.input["ServicePrincipal"]; ok {
		return row{}, false, &fault{kind: "unsupported", message: "The simulator has no service-linked configuration recorders, so ServicePrincipal is not supported."}
	}
	names, _ := q.input["ConfigurationRecorderNames"].([]any)
	arn, byARN := q.input["Arn"].(string)
	if len(names) > 1 || len(names) == 1 && byARN {
		return row{}, false, invalid("Specify one configuration recorder, by name or by ARN.")
	}
	name := ""
	if len(names) == 1 {
		name, _ = names[0].(string)
	}
	recorder, found, err := configRecorderIn(q.e.store.db, q.region)
	if err != nil {
		return row{}, false, err
	}
	resource := q.configRecorderARN(recorder, found, name)
	if byARN {
		resource = arn
	}
	if err := q.authorize(resource); err != nil {
		return row{}, false, err
	}
	if found && (byARN && arn != recorder.ARN || name != "" && name != recorder.Name) || !found && (byARN || name != "") {
		if byARN {
			name = arn
		}
		return row{}, false, configNoRecorder(name)
	}
	return recorder, found, nil
}

func (q *request) configDescribeRecorders() (map[string]any, error) {
	recorder, found, err := q.configNamedRecorder()
	if err != nil {
		return nil, err
	}
	recorders := []any{}
	if found {
		recorders = append(recorders, q.configRecorderOutput(recorder))
	}
	return q.configProject(map[string]any{"ConfigurationRecorders": recorders})
}

type configRecorderStatus struct {
	recording                 bool
	lastStart, lastStop, last sql.NullInt64
	status                    string
}

func configStatusIn(db querier, region string) (configRecorderStatus, error) {
	var s configRecorderStatus
	err := db.QueryRow(`SELECT recording, last_start_ms, last_stop_ms, last_status, last_change_ms FROM aws_config_recorder_status WHERE region=?`, region).
		Scan(&s.recording, &s.lastStart, &s.lastStop, &s.status, &s.last)
	return s, err
}

func (q *request) configDescribeRecorderStatus() (map[string]any, error) {
	authorized, found, err := q.configNamedRecorder()
	if err != nil {
		return nil, err
	}
	statuses := []any{}
	if found {
		var status configRecorderStatus
		var recorder row
		if err := q.commit(func(tx *sql.Tx) error {
			if recorder, err = configSameRecorder(tx, authorized); err != nil {
				return err
			}
			if err := q.configSync(tx); err != nil {
				return err
			}
			status, err = configStatusIn(tx, q.region)
			return err
		}); err != nil {
			return nil, err
		}
		item := map[string]any{"arn": recorder.ARN, "name": recorder.Name, "recording": status.recording}
		if status.lastStart.Valid {
			item["lastStartTime"] = configMillis(status.lastStart.Int64)
		}
		if status.lastStop.Valid {
			item["lastStopTime"] = configMillis(status.lastStop.Int64)
		}
		if status.status != "" {
			item["lastStatus"] = status.status
			item["lastStatusChangeTime"] = configMillis(status.last.Int64)
		}
		statuses = append(statuses, item)
	}
	return q.configProject(map[string]any{"ConfigurationRecordersStatus": statuses})
}

// configRecorderByName authorizes and resolves the recorder a start, stop or
// delete request names.
func (q *request) configRecorderByName() (row, error) {
	name, _ := q.input["ConfigurationRecorderName"].(string)
	recorder, found, err := configRecorderIn(q.e.store.db, q.region)
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(q.configRecorderARN(recorder, found, name)); err != nil {
		return row{}, err
	}
	if !found || recorder.Name != name {
		return row{}, configNoRecorder(name)
	}
	return recorder, nil
}

func (q *request) configStartRecorder() (map[string]any, error) {
	authorized, err := q.configRecorderByName()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := configSameRecorder(tx, authorized); err != nil {
			return err
		}
		var channels int
		if err := tx.QueryRow(`SELECT count(*) FROM aws_config_delivery_channels WHERE region=?`, q.region).Scan(&channels); err != nil {
			return err
		}
		if channels == 0 {
			return &fault{kind: "notfound", code: "NoAvailableDeliveryChannelException", message: "Delivery channel is not available to start configuration recorder."}
		}
		if _, err := tx.Exec(`UPDATE aws_config_recorder_status SET recording=1, last_start_ms=? WHERE region=? AND recording=0`, q.now().UnixMilli(), q.region); err != nil {
			return err
		}
		return q.configSync(tx)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) configStopRecorder() (map[string]any, error) {
	authorized, err := q.configRecorderByName()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := configSameRecorder(tx, authorized); err != nil {
			return err
		}
		// Changes made while the recorder was running are recorded before it stops.
		if err := q.configSync(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE aws_config_recorder_status SET recording=0, last_stop_ms=? WHERE region=? AND recording=1`, q.now().UnixMilli(), q.region)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) configDeleteRecorder() (map[string]any, error) {
	authorized, err := q.configRecorderByName()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := configSameRecorder(tx, authorized)
		if err != nil {
			return err
		}
		if err := q.configSync(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM aws_config_recorder_status WHERE region=?`, q.region); err != nil {
			return err
		}
		return deleteRow(tx, current)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

type configChannel struct {
	name, bucket string
	prefix       sql.NullString
}

func configChannelIn(db querier, region string) (configChannel, bool, error) {
	var c configChannel
	err := db.QueryRow(`SELECT name, bucket, prefix FROM aws_config_delivery_channels WHERE region=?`, region).Scan(&c.name, &c.bucket, &c.prefix)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

func configNoChannel(name string) error {
	return &fault{kind: "notfound", code: "NoSuchDeliveryChannelException", message: "Cannot find delivery channel with specified name '" + name + "'."}
}

// configPutChannel stores the delivery channel a recorder needs before it can
// start. Nothing is delivered, so the members that only shape deliveries are
// refused instead of being stored and ignored.
func (q *request) configPutChannel() (map[string]any, error) {
	input, _ := q.input["DeliveryChannel"].(map[string]any)
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		switch key {
		case "name", "s3BucketName", "s3KeyPrefix":
		default:
			return nil, &fault{kind: "unsupported", message: "Member " + key + " of DeliveryChannel is not supported: the simulator delivers no snapshots, history files or notifications."}
		}
	}
	channel := configChannel{name: configDefaultName}
	if value, ok := input["name"].(string); ok {
		channel.name = value
	}
	channel.bucket, _ = input["s3BucketName"].(string)
	if prefix, ok := input["s3KeyPrefix"].(string); ok {
		channel.prefix = sql.NullString{String: prefix, Valid: true}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if channel.bucket == "" {
		return nil, Failure("NoSuchBucketException", "Cannot find a S3 bucket with an empty bucket name.")
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, found, err := configRecorderIn(tx, q.region); err != nil || !found {
			if err != nil {
				return err
			}
			return &fault{kind: "notfound", code: "NoAvailableConfigurationRecorderException", message: "Configuration recorder is not available to put delivery channel."}
		}
		current, found, err := configChannelIn(tx, q.region)
		if err != nil {
			return err
		}
		if found && current.name != channel.name {
			return &fault{kind: "limit", code: "MaxNumberOfDeliveryChannelsExceededException", message: "This Region already has the one delivery channel an account can create."}
		}
		_, err = tx.Exec(`INSERT INTO aws_config_delivery_channels(region, name, bucket, prefix) VALUES(?,?,?,?)
 ON CONFLICT(region) DO UPDATE SET bucket=excluded.bucket, prefix=excluded.prefix`, q.region, channel.name, channel.bucket, channel.prefix)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) configDescribeChannels() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	channel, found, err := configChannelIn(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	names, _ := q.input["DeliveryChannelNames"].([]any)
	for _, item := range names {
		if name, _ := item.(string); !found || name != channel.name {
			return nil, configNoChannel(name)
		}
	}
	channels := []any{}
	if found {
		item := map[string]any{"name": channel.name, "s3BucketName": channel.bucket}
		if channel.prefix.Valid {
			item["s3KeyPrefix"] = channel.prefix.String
		}
		channels = append(channels, item)
	}
	return q.configProject(map[string]any{"DeliveryChannels": channels})
}

func (q *request) configDeleteChannel() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	name, _ := q.input["DeliveryChannelName"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		channel, found, err := configChannelIn(tx, q.region)
		if err != nil {
			return err
		}
		if !found || channel.name != name {
			return configNoChannel(name)
		}
		status, err := configStatusIn(tx, q.region)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if status.recording {
			return &fault{kind: "dependents", code: "LastDeliveryChannelDeleteFailedException", message: "The delivery channel '" + name + "' cannot be deleted while the configuration recorder is running."}
		}
		_, err = tx.Exec(`DELETE FROM aws_config_delivery_channels WHERE region=?`, q.region)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// configJSONObject decodes one complete JSON object, keeping numbers exact.
func configJSONObject(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil || value == nil {
		return nil, errors.New("not a JSON object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON object")
	}
	return value, nil
}
