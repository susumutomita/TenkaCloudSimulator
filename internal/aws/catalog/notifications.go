package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// AWS User Notifications: notification configurations stay rows of the
// shared catalog store (the shape every earlier release wrote); event rules,
// channel associations and the notification events emitted from actual
// simulator events live in the tables below and are removed with their
// configuration through the foreign keys.
const notificationsSchema = `CREATE TABLE IF NOT EXISTS aws_notifications_rules(
 arn TEXT PRIMARY KEY, config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 source TEXT NOT NULL, event_type TEXT NOT NULL, pattern TEXT NOT NULL, regions TEXT NOT NULL,
 created TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
 CREATE INDEX IF NOT EXISTS aws_notifications_rules_config ON aws_notifications_rules(config, seq);
 CREATE TABLE IF NOT EXISTS aws_notifications_channels(
 config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 channel TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, PRIMARY KEY(config, channel));
 CREATE TABLE IF NOT EXISTS aws_notifications_events(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL,
 config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 source TEXT NOT NULL, created_ms INTEGER NOT NULL, content TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
 CREATE INDEX IF NOT EXISTS aws_notifications_events_region ON aws_notifications_events(region, seq)`

// Documented quotas of the User Notifications endpoints and quotas page; none
// is adjustable.
const (
	notifConfigsPerService     = 20 // notification configurations for a single service
	notifConfigsPerServiceType = 10 // notification configurations per service and event type
	notifRulesPerConfig        = 10 // event rules for a given notification configuration
	notifChannelsPerConfig     = 50 // channels for a given notification configuration
	notifDefaultPage           = 20 // "Defaults to 20" in each list operation
)

// The only AWS service event the simulator produces for User Notifications.
const (
	notifCodeCommitSource = "aws.codecommit"
	notifCodeCommitType   = "CodeCommit Repository State Change"
)

// notifNotFound names the missing resource in the members the model requires.
func notifNotFound(id, resourceType, format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceType": resourceType}}
}

// notifQuota names the counted resource type and the resource it is counted on.
func notifQuota(id, resourceType, format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceType": resourceType}}
}

// notifSubject is the resource an operation acts on, named in a fault that
// carries no resource members of its own (the generic configuration and tag
// operations, and concurrent-change conflicts).
func notifSubject(q *request) (id, resourceType string) {
	switch q.op.Name {
	case "CreateNotificationConfiguration":
		return "", "NotificationConfiguration"
	case "GetEventRule", "UpdateEventRule", "DeleteEventRule":
		return dataText(q.input["arn"]), "EventRule"
	case "CreateEventRule", "ListEventRules", "AssociateChannel", "DisassociateChannel", "ListChannels":
		return dataText(q.input["notificationConfigurationArn"]), "NotificationConfiguration"
	case "GetNotificationEvent":
		return dataText(q.input["arn"]), "NotificationEvent"
	}
	return dataText(q.input["arn"]), "NotificationConfiguration"
}

// notifHandle runs an operation and completes the resourceId and resourceType
// members that ResourceNotFoundException, ConflictException and
// ServiceQuotaExceededException require. Only the modeled members of the
// chosen exception are written; AccessDeniedException carries none.
func notifHandle(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		var out map[string]any
		var err error
		if handle != nil {
			out, err = handle(q)
		} else {
			out, err = q.executeKind()
		}
		var f *fault
		if err == nil || !errors.As(err, &f) || f.kind == "denied" {
			return out, err
		}
		annotated := *f
		annotated.fields = maps.Clone(f.fields)
		if annotated.fields == nil {
			annotated.fields = map[string]any{}
		}
		id, resourceType := notifSubject(q)
		if _, ok := annotated.fields["resourceId"]; !ok && id != "" {
			annotated.fields["resourceId"] = id
		}
		if _, ok := annotated.fields["resourceType"]; !ok {
			annotated.fields["resourceType"] = resourceType
		}
		return nil, &annotated
	}
}

// notifAggregation refuses every aggregation preference except NONE: the
// simulator does not aggregate notifications, and the default AWS applies to
// an omitted preference is not documented, so creation must state NONE.
func notifAggregation(input map[string]any) error {
	value, present := input["aggregationDuration"]
	if _, updating := input["arn"]; !present && updating {
		return nil
	}
	if value != "NONE" {
		return invalid("The simulator does not aggregate notifications; aggregationDuration must be NONE.")
	}
	return nil
}

// notifAnyResource authorizes an operation for which the service
// authorization reference lists no resource type on every resource.
func notifAnyResource(*request, string) string { return "*" }

// notifConfig reads a notification configuration by its ARN.
func (q *request) notifConfig(db querier, arn string) (row, error) {
	r, err := findARN(db, "notifications", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != "notificationConfiguration" {
		return row{}, notifNotFound(arn, "NotificationConfiguration", "Notification configuration %s does not exist.", arn)
	}
	return r, err
}

type notifRule struct {
	ARN, Config, Source, EventType, Pattern, Created string
	Regions                                          []string
	Seq                                              int64
}

func scanNotifRule(s scanner) (notifRule, error) {
	var r notifRule
	var regions string
	if err := s.Scan(&r.ARN, &r.Config, &r.Source, &r.EventType, &r.Pattern, &regions, &r.Created, &r.Seq); err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(regions), &r.Regions); err != nil || len(r.Regions) == 0 {
		return r, errors.New("invalid stored notification event rule regions")
	}
	return r, nil
}

const notifRuleColumns = "arn,config,source,event_type,pattern,regions,created,seq"

func notifRules(db querier, query string, args ...any) ([]notifRule, error) {
	rows, err := db.Query("SELECT "+notifRuleColumns+" FROM aws_notifications_rules "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []notifRule
	for rows.Next() {
		r, err := scanNotifRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// notifRuleStatus evaluates one Region of a rule: ACTIVE only when the
// simulator produces the rule's events there and the configuration asks for
// no aggregation.
func (e *Engine) notifRuleStatus(aggregation any, r notifRule, region string) map[string]any {
	reason := ""
	switch {
	case aggregation != "NONE":
		reason = "The simulator does not aggregate notifications; set aggregationDuration to NONE."
	case !slices.Contains(e.cfg.Regions, region):
		reason = "The simulator does not serve this Region."
	case r.Source != notifCodeCommitSource || r.EventType != notifCodeCommitType:
		reason = "The simulator emits no events of this source and event type."
	}
	if reason != "" {
		return map[string]any{"status": "INACTIVE", "reason": reason}
	}
	return map[string]any{"status": "ACTIVE", "reason": "The simulator emits CodeCommit Repository State Change events from this Region."}
}

func (e *Engine) notifStatusByRegion(aggregation any, r notifRule) map[string]any {
	out := map[string]any{}
	for _, region := range r.Regions {
		out[region] = e.notifRuleStatus(aggregation, r, region)
	}
	return out
}

// notifConfigStatus derives the documented configuration status from the
// status of every Region of every event rule.
func (e *Engine) notifConfigStatus(db querier, config row) (string, error) {
	rules, err := notifRules(db, "WHERE config=?", config.ARN)
	if err != nil {
		return "", err
	}
	active, total := 0, 0
	for _, r := range rules {
		for _, status := range e.notifStatusByRegion(config.Document["aggregationDuration"], r) {
			total++
			if status.(map[string]any)["status"] == "ACTIVE" {
				active++
			}
		}
	}
	switch {
	case total > 0 && active == total:
		return "ACTIVE", nil
	case active > 0:
		return "PARTIALLY_ACTIVE", nil
	}
	return "INACTIVE", nil
}

func (q *request) notifProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode User Notifications output")
	}
	return out.(map[string]any), nil
}

// notifPage reads maxResults and the token of a newest-first or oldest-first
// list bound to the operation and its filters.
func (q *request) notifPage(scope string) (limit int, after int64, err error) {
	limit = notifDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	after = -1
	if text, ok := q.input["nextToken"].(string); ok {
		value, valid := pageAfter(text, q.op.Name, q.callerRegion, scope)
		if !valid {
			return 0, 0, invalid("The nextToken is not valid for this request.")
		}
		after = value
	}
	return limit, after, nil
}

func notifPageOf[T any](items []T, seq func(T) int64, limit int, after int64, newestFirst bool, token func(int64) string) ([]T, string) {
	start := 0
	if after >= 0 {
		start = len(items)
		for i, item := range items {
			if newestFirst && seq(item) < after || !newestFirst && seq(item) > after {
				start = i
				break
			}
		}
	}
	end := min(len(items), start+limit)
	next := ""
	if end < len(items) {
		next = token(seq(items[end-1]))
	}
	return items[start:end], next
}

// Notification configurations

func notifGetConfiguration(q *request) (map[string]any, error) {
	out, err := q.read()
	if err != nil {
		return nil, err
	}
	config, err := q.notifConfig(q.e.store.db, q.input["arn"].(string))
	if err != nil {
		return nil, err
	}
	status, err := q.e.notifConfigStatus(q.e.store.db, config)
	if err != nil {
		return nil, err
	}
	out["status"] = status
	return out, nil
}

func notifListConfigurations(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope, _ := json.Marshal([]any{q.input["eventRuleSource"], q.input["channelArn"], q.input["status"], q.input["subtype"]})
	limit, after, err := q.notifPage(string(scope))
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	configs, err := list(db, "notifications", q.region, "notificationConfiguration", "")
	if err != nil {
		return nil, err
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Seq > configs[j].Seq })
	var kept []row
	for _, c := range configs {
		status, err := q.e.notifConfigStatus(db, c)
		if err != nil {
			return nil, err
		}
		c.Document["status"] = status
		if want, ok := q.input["status"]; ok && want != status {
			continue
		}
		if want, ok := q.input["subtype"]; ok && want != c.Document["subtype"] {
			continue
		}
		if source, ok := q.input["eventRuleSource"].(string); ok {
			var n int
			if err := db.QueryRow("SELECT count(*) FROM aws_notifications_rules WHERE config=? AND source=?", c.ARN, source).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
		}
		if channel, ok := q.input["channelArn"].(string); ok {
			var n int
			if err := db.QueryRow("SELECT count(*) FROM aws_notifications_channels WHERE config=? AND channel=?", c.ARN, channel).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
		}
		kept = append(kept, c)
	}
	page, next := notifPageOf(kept, func(r row) int64 { return r.Seq }, limit, after, true, func(seq int64) string {
		return pageToken(q.op.Name, q.callerRegion, string(scope), seq)
	})
	items := []any{}
	for _, c := range page {
		items = append(items, c.Document)
	}
	out := map[string]any{"notificationConfigurations": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.notifProject(out)
}

// Event rules

func (q *request) notifRuleOutput(r notifRule, config row, full bool) map[string]any {
	out := map[string]any{"arn": r.ARN, "notificationConfigurationArn": r.Config,
		"statusSummaryByRegion": q.e.notifStatusByRegion(config.Document["aggregationDuration"], r)}
	if full {
		regions := make([]any, len(r.Regions))
		for i, region := range r.Regions {
			regions[i] = region
		}
		out["creationTime"], out["source"], out["eventType"], out["eventPattern"] = r.Created, r.Source, r.EventType, r.Pattern
		out["regions"], out["managedRules"] = regions, []any{}
	}
	return out
}

// notifServiceRegions are the commercial Regions of the User Notifications
// endpoints in the pinned botocore 1.41.6 endpoints.json.
var notifServiceRegions = []string{"af-south-1", "ap-east-1", "ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1",
	"ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7",
	"ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2", "eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3",
	"il-central-1", "me-central-1", "me-south-1", "mx-central-1", "sa-east-1", "us-east-1", "us-east-2", "us-west-1", "us-west-2"}

// notifRegions refuses a Region User Notifications does not serve and a
// Region named twice, since statusSummaryByRegion keys each Region once.
func notifRegions(value any) ([]string, string, error) {
	items, _ := value.([]any)
	regions := make([]string, len(items))
	for i, item := range items {
		regions[i] = item.(string)
		if !slices.Contains(notifServiceRegions, regions[i]) {
			return nil, "", invalid("Region %s is not a Region of AWS User Notifications.", regions[i])
		}
		if slices.Contains(regions[:i], regions[i]) {
			return nil, "", invalid("Region %s is listed more than once.", regions[i])
		}
	}
	encoded, err := json.Marshal(regions)
	return regions, string(encoded), err
}

func notifPattern(input map[string]any) (string, error) {
	pattern, _ := input["eventPattern"].(string)
	if pattern != "" {
		if err := validEventPattern(pattern); err != nil {
			return "", invalid("eventPattern is not a valid Amazon EventBridge event pattern: %s", err.Error())
		}
	}
	return pattern, nil
}

func notifCreateEventRule(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	pattern, err := notifPattern(q.input)
	if err != nil {
		return nil, err
	}
	regions, encoded, err := notifRegions(q.input["regions"])
	if err != nil {
		return nil, err
	}
	configARN, source, eventType := q.input["notificationConfigurationArn"].(string), q.input["source"].(string), q.input["eventType"].(string)
	id, err := newID("alnum:27", "")
	if err != nil {
		return nil, err
	}
	rule := notifRule{ARN: configARN + "/rule/" + id, Config: configARN, Source: source, EventType: eventType, Pattern: pattern,
		Regions: regions, Created: q.now().Format("2006-01-02T15:04:05.000Z")}
	var config row
	err = q.commit(func(tx *sql.Tx) error {
		if config, err = q.notifConfig(tx, configARN); err != nil {
			return err
		}
		var rules, sameService, sameType int
		if err := tx.QueryRow("SELECT count(*) FROM aws_notifications_rules WHERE config=?", configARN).Scan(&rules); err != nil {
			return err
		}
		if rules >= notifRulesPerConfig {
			return notifQuota(configARN, "EventRule", "A notification configuration has at most %d event rules.", notifRulesPerConfig)
		}
		if err := tx.QueryRow("SELECT count(DISTINCT config) FROM aws_notifications_rules WHERE source=? AND config<>? AND NOT EXISTS (SELECT 1 FROM aws_notifications_rules WHERE config=? AND source=?)",
			source, configARN, configARN, source).Scan(&sameService); err != nil {
			return err
		}
		if sameService >= notifConfigsPerService {
			return notifQuota(configARN, "NotificationConfiguration", "At most %d notification configurations have event rules for one service.", notifConfigsPerService)
		}
		if err := tx.QueryRow("SELECT count(DISTINCT config) FROM aws_notifications_rules WHERE source=? AND event_type=? AND config<>? AND NOT EXISTS (SELECT 1 FROM aws_notifications_rules WHERE config=? AND source=? AND event_type=?)",
			source, eventType, configARN, configARN, source, eventType).Scan(&sameType); err != nil {
			return err
		}
		if sameType >= notifConfigsPerServiceType {
			return notifQuota(configARN, "NotificationConfiguration", "At most %d notification configurations have event rules for one service and event type.", notifConfigsPerServiceType)
		}
		if rule.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_notifications_rules("+notifRuleColumns+") VALUES(?,?,?,?,?,?,?,?)",
			rule.ARN, rule.Config, rule.Source, rule.EventType, rule.Pattern, encoded, rule.Created, rule.Seq))
	})
	if err != nil {
		return nil, err
	}
	return q.notifProject(q.notifRuleOutput(rule, config, false))
}

func (q *request) notifFindRule(db querier, arn string) (notifRule, row, error) {
	rules, err := notifRules(db, "WHERE arn=?", arn)
	if err != nil {
		return notifRule{}, row{}, err
	}
	if len(rules) == 0 {
		return notifRule{}, row{}, notifNotFound(arn, "EventRule", "Event rule %s does not exist.", arn)
	}
	config, err := q.notifConfig(db, rules[0].Config)
	return rules[0], config, err
}

func notifGetEventRule(q *request) (map[string]any, error) {
	arn := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	rule, config, err := q.notifFindRule(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return q.notifProject(q.notifRuleOutput(rule, config, true))
}

func notifUpdateEventRule(q *request) (map[string]any, error) {
	arn := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	pattern, err := notifPattern(q.input)
	if err != nil {
		return nil, err
	}
	var regions []string
	if value, ok := q.input["regions"]; ok {
		if regions, _, err = notifRegions(value); err != nil {
			return nil, err
		}
	}
	var rule notifRule
	var config row
	err = q.commit(func(tx *sql.Tx) error {
		if rule, config, err = q.notifFindRule(tx, arn); err != nil {
			return err
		}
		if _, ok := q.input["eventPattern"]; ok {
			rule.Pattern = pattern
		}
		if regions != nil {
			rule.Regions = regions
		}
		encoded, err := json.Marshal(rule.Regions)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_notifications_rules SET pattern=?, regions=? WHERE arn=?", rule.Pattern, string(encoded), arn))
	})
	if err != nil {
		return nil, err
	}
	return q.notifProject(q.notifRuleOutput(rule, config, false))
}

func notifDeleteEventRule(q *request) (map[string]any, error) {
	arn := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, _, err := q.notifFindRule(tx, arn); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_notifications_rules WHERE arn=?", arn))
	})
	return map[string]any{}, err
}

func notifListEventRules(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	configARN := q.input["notificationConfigurationArn"].(string)
	limit, after, err := q.notifPage(configARN)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	config, err := q.notifConfig(db, configARN)
	if err != nil {
		return nil, err
	}
	rules, err := notifRules(db, "WHERE config=? ORDER BY seq DESC", configARN)
	if err != nil {
		return nil, err
	}
	page, next := notifPageOf(rules, func(r notifRule) int64 { return r.Seq }, limit, after, true, func(seq int64) string {
		return pageToken(q.op.Name, q.callerRegion, configARN, seq)
	})
	items := []any{}
	for _, r := range page {
		items = append(items, q.notifRuleOutput(r, config, true))
	}
	out := map[string]any{"eventRules": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.notifProject(out)
}

// Channels

// notifChannel refuses a channel ARN of another account: the
// simulator has one account and cannot resolve another account's channel.
func (q *request) notifChannel() (string, error) {
	channel := q.input["arn"].(string)
	if parts := strings.SplitN(channel, ":", 6); len(parts) < 6 || parts[4] != q.e.cfg.Account {
		return "", invalid("The channel ARN must name a channel of the simulator account %s.", q.e.cfg.Account)
	}
	return channel, nil
}

func notifAssociateChannel(q *request) (map[string]any, error) {
	configARN := q.input["notificationConfigurationArn"].(string)
	if err := q.authorize(configARN); err != nil {
		return nil, err
	}
	channel, err := q.notifChannel()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.notifConfig(tx, configARN); err != nil {
			return err
		}
		var present, total int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(channel=?),0) FROM aws_notifications_channels WHERE config=?", channel, configARN).Scan(&total, &present); err != nil {
			return err
		}
		if present > 0 {
			return nil
		}
		if total >= notifChannelsPerConfig {
			return notifQuota(configARN, "Channel", "A notification configuration has at most %d channels.", notifChannelsPerConfig)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_notifications_channels(config,channel,seq) VALUES(?,?,?)", configARN, channel, seq))
	})
	return map[string]any{}, err
}

func notifDisassociateChannel(q *request) (map[string]any, error) {
	configARN := q.input["notificationConfigurationArn"].(string)
	if err := q.authorize(configARN); err != nil {
		return nil, err
	}
	channel := q.input["arn"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.notifConfig(tx, configARN); err != nil {
			return err
		}
		result, err := tx.Exec("DELETE FROM aws_notifications_channels WHERE config=? AND channel=?", configARN, channel)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = notifNotFound(channel, "Channel", "Channel %s is not associated with %s.", channel, configARN)
			}
			return err
		}
		return nil
	})
	return map[string]any{}, err
}

func notifListChannels(q *request) (map[string]any, error) {
	configARN := q.input["notificationConfigurationArn"].(string)
	if err := q.authorize(configARN); err != nil {
		return nil, err
	}
	limit, after, err := q.notifPage(configARN)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.notifConfig(db, configARN); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT channel, seq FROM aws_notifications_channels WHERE config=? ORDER BY seq", configARN)
	if err != nil {
		return nil, err
	}
	type channel struct {
		arn string
		seq int64
	}
	var channels []channel
	for rows.Next() {
		var c channel
		if err := rows.Scan(&c.arn, &c.seq); err != nil {
			rows.Close()
			return nil, err
		}
		channels = append(channels, c)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return nil, err
	}
	page, next := notifPageOf(channels, func(c channel) int64 { return c.seq }, limit, after, false, func(seq int64) string {
		return pageToken(q.op.Name, q.callerRegion, configARN, seq)
	})
	items := []any{}
	for _, c := range page {
		items = append(items, c.arn)
	}
	out := map[string]any{"channels": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.notifProject(out)
}

// callerRegion is the Region a request was sent to before a global service
// collapses it to the partition scope. The engine has already validated it.
func callerRegion(r *http.Request) string {
	region := r.Header.Get("X-Simulator-Region")
	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	credential, _, _ = strings.Cut(credential, ",")
	if parts := strings.Split(strings.TrimSpace(credential), "/"); len(parts) == 5 {
		region = parts[2]
	}
	if region == "" {
		region = "us-east-1"
	}
	return region
}
