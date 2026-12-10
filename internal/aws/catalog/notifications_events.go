package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	// notifRetention is the documented lifetime of a notification: "notifications
	// expire 90 days after they are generated" (User Notifications User Guide).
	notifRetention = 90 * 24 * time.Hour
	// notifEventsPerRegion bounds the kept notifications of one Region. It is a
	// simulator limit: the oldest notification is removed first.
	notifEventsPerRegion = 10000
)

// notifCodeCommit turns one actual CodeCommit branch change into the
// EventBridge event AWS documents for it and stores one notification for every
// notification configuration whose ACTIVE event rule matches it in the Region of
// the change. It runs inside the transaction that records the change, so the
// notification exists exactly when the branch moved.
func (e *Engine) notifCodeCommit(ctx context.Context, tx *sql.Tx, now time.Time, c CodeCommitRefChange) error {
	if !e.notifications {
		return nil
	}
	repository := c.RepositoryARN[strings.LastIndex(c.RepositoryARN, ":")+1:]
	event, change := "referenceCreated", "created"
	if c.OldCommit != "" {
		event, change = "referenceUpdated", "updated"
	}
	detail := map[string]any{"event": event, "repositoryName": repository, "repositoryId": c.RepositoryID, "referenceType": "branch",
		"referenceName": c.Branch, "referenceFullName": "refs/heads/" + c.Branch, "commitId": c.Commit}
	if c.OldCommit != "" {
		detail["oldCommitId"] = c.OldCommit
	}
	sourceID, err := newID("uuid", "")
	if err != nil {
		return err
	}
	at := now.UTC().Format("2006-01-02T15:04:05.000Z")
	source := map[string]any{"version": "0", "id": sourceID, "detail-type": notifCodeCommitType, "source": notifCodeCommitSource,
		"account": e.cfg.Account, "time": now.UTC().Format(time.RFC3339), "region": c.Region, "resources": []any{c.RepositoryARN}, "detail": detail}
	rules, err := notifRules(tx, "WHERE source=? AND event_type=? ORDER BY seq", notifCodeCommitSource, notifCodeCommitType)
	if err != nil {
		return err
	}
	matched := map[string]bool{}
	var configs []string
	for _, r := range rules {
		if matched[r.Config] {
			continue
		}
		config, err := findARN(tx, "notifications", r.Config)
		if err != nil {
			return err
		}
		if e.notifRuleStatus(config.Document["aggregationDuration"], r, c.Region)["status"] != "ACTIVE" || !slices.Contains(r.Regions, c.Region) {
			continue
		}
		if r.Pattern != "" {
			pattern, err := parseEventPattern(r.Pattern)
			if err != nil {
				// A stored pattern was validated on write; a damaged row is a storage fault.
				return errors.New("invalid stored notification event rule pattern")
			}
			if !pattern.matches(source) {
				continue
			}
		}
		matched[r.Config] = true
		configs = append(configs, r.Config)
	}
	if len(configs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_notifications_events WHERE region=? AND created_ms<=?", c.Region, now.Add(-notifRetention).UnixMilli()); err != nil {
		return err
	}
	headline := notifBound("CodeCommit branch "+c.Branch+" "+change+" in "+repository, notifHeadlineMax)
	for _, config := range configs {
		id, err := newID("alnum:27", "")
		if err != nil {
			return err
		}
		arn := "arn:aws:notifications:" + c.Region + ":" + e.cfg.Account + ":configuration/" + config[strings.LastIndex(config, "/")+1:] + "/event/" + id
		text := func(value string) map[string]any {
			return map[string]any{"type": "LOCALIZED_TEXT", "textByLocale": map[string]any{"en_US": value}}
		}
		content := map[string]any{
			"schemaVersion": "v1.0", "id": id,
			"sourceEventMetadata": map[string]any{"eventTypeVersion": "0", "sourceEventId": sourceID, "eventOriginRegion": c.Region,
				"relatedAccount": e.cfg.Account, "source": notifCodeCommitSource, "eventOccurrenceTime": at, "eventType": notifCodeCommitType,
				"relatedResources": []any{map[string]any{"id": c.RepositoryID, "arn": c.RepositoryARN}}},
			"messageComponents": map[string]any{"headline": "headline", "paragraphSummary": "summary", "completeDescription": "description",
				"dimensions": []any{map[string]any{"name": "repositoryLabel", "value": "repository"}, map[string]any{"name": "branchLabel", "value": "branch"},
					map[string]any{"name": "commitLabel", "value": "commit"}}},
			"notificationType": "INFORMATIONAL", "eventStatus": "HEALTHY", "aggregationEventType": "NONE",
			"textParts": map[string]any{
				"headline":        text(headline),
				"summary":         text(headline + " (commit " + c.Commit + ")."),
				"description":     text(headline + ": " + event + " of refs/heads/" + c.Branch + " to commit " + c.Commit + "."),
				"repositoryLabel": text("Repository"), "repository": text(repository),
				"branchLabel": text("Branch"), "branch": text(c.Branch),
				"commitLabel": text("Commit"), "commit": text(c.Commit),
			},
			"media": []any{},
		}
		encoded, err := json.Marshal(content)
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_notifications_events(arn,region,config,source,created_ms,content,seq) VALUES(?,?,?,?,?,?,?)",
			arn, c.Region, config, notifCodeCommitSource, now.UnixMilli(), string(encoded), seq)); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM aws_notifications_events WHERE region=? AND seq NOT IN
 (SELECT seq FROM aws_notifications_events WHERE region=? ORDER BY seq DESC LIMIT ?)`, c.Region, c.Region, notifEventsPerRegion)
	return err
}

type notifEvent struct {
	ARN, Config string
	Created     int64
	Content     map[string]any
	Seq         int64
}

func (q *request) notifEvents(query string, args ...any) ([]notifEvent, error) {
	args = append([]any{q.callerRegion, q.now().Add(-notifRetention).UnixMilli()}, args...)
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT arn,config,created_ms,content,seq FROM aws_notifications_events WHERE region=? AND created_ms>? "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []notifEvent
	for rows.Next() {
		var ev notifEvent
		var content string
		if err := rows.Scan(&ev.ARN, &ev.Config, &ev.Created, &content, &ev.Seq); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(content), &ev.Content); err != nil || ev.Content == nil || notifMeta(ev) == nil {
			return nil, errors.New("invalid stored notification event")
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// notifLocale refuses a locale the simulator has no text for.
func (q *request) notifLocale() error {
	if locale, ok := q.input["locale"]; ok && locale != "en_US" {
		return invalid("The simulator renders notifications only in en_US.")
	}
	return nil
}

// notifHeadlineMax is the maximum length of the headline that
// ListNotificationEvents returns (MessageComponentsSummaryHeadlineString).
const notifHeadlineMax = 256

// notifBound shortens text to at most limit characters, ending it with "..."
// when it had to be cut.
func notifBound(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-3]) + "..."
}

func notifMeta(ev notifEvent) map[string]any {
	meta, _ := ev.Content["sourceEventMetadata"].(map[string]any)
	return meta
}

func notifCreation(ev notifEvent) string {
	return time.UnixMilli(ev.Created).UTC().Format("2006-01-02T15:04:05.000Z")
}

func notifGetEvent(q *request) (map[string]any, error) {
	arn := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.notifLocale(); err != nil {
		return nil, err
	}
	events, err := q.notifEvents("AND arn=?", arn)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, notifNotFound(arn, "NotificationEvent", "Notification event %s does not exist in %s.", arn, q.callerRegion)
	}
	ev := events[0]
	return q.notifProject(map[string]any{"arn": ev.ARN, "notificationConfigurationArn": ev.Config, "creationTime": notifCreation(ev), "content": ev.Content})
}

func notifText(content map[string]any, part string) string {
	parts, _ := content["textParts"].(map[string]any)
	value, _ := parts[part].(map[string]any)
	locales, _ := value["textByLocale"].(map[string]any)
	text, _ := locales["en_US"].(string)
	return text
}

func notifListEvents(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.notifLocale(); err != nil {
		return nil, err
	}
	var start, end *time.Time
	if t, ok := q.input["startTime"].(time.Time); ok {
		start = &t
	}
	if t, ok := q.input["endTime"].(time.Time); ok {
		end = &t
	}
	if start != nil && end != nil && end.Before(*start) {
		return nil, invalid("endTime must not be earlier than startTime.")
	}
	filters := []any{q.input["source"], q.input["includeChildEvents"], q.input["aggregateNotificationEventArn"], q.input["organizationalUnitId"]}
	for _, t := range []*time.Time{start, end} {
		if t != nil {
			filters = append(filters, t.UnixMilli())
		} else {
			filters = append(filters, nil)
		}
	}
	scope, _ := json.Marshal(filters)
	limit, after, err := q.notifPage(string(scope))
	if err != nil {
		return nil, err
	}
	events, err := q.notifEvents("ORDER BY seq DESC")
	if err != nil {
		return nil, err
	}
	var kept []notifEvent
	for _, ev := range events {
		created := time.UnixMilli(ev.Created)
		switch {
		case start != nil && created.Before(*start), end != nil && created.After(*end):
			continue
		case q.input["source"] != nil && q.input["source"] != notifMeta(ev)["source"]:
			continue
		// The simulator emits no aggregate, child or organizational notification.
		case q.input["aggregateNotificationEventArn"] != nil, q.input["organizationalUnitId"] != nil:
			continue
		}
		kept = append(kept, ev)
	}
	page, next := notifPageOf(kept, func(ev notifEvent) int64 { return ev.Seq }, limit, after, true, func(seq int64) string {
		return pageToken(q.op.Name, q.callerRegion, string(scope), seq)
	})
	items := []any{}
	for _, ev := range page {
		meta := notifMeta(ev)
		items = append(items, map[string]any{"arn": ev.ARN, "notificationConfigurationArn": ev.Config, "relatedAccount": q.e.cfg.Account,
			"creationTime": notifCreation(ev), "aggregationEventType": ev.Content["aggregationEventType"],
			"notificationEvent": map[string]any{"schemaVersion": ev.Content["schemaVersion"],
				"sourceEventMetadata": map[string]any{"eventOriginRegion": meta["eventOriginRegion"], "source": meta["source"], "eventType": meta["eventType"]},
				"messageComponents":   map[string]any{"headline": notifText(ev.Content, "headline")},
				"eventStatus":         ev.Content["eventStatus"], "notificationType": ev.Content["notificationType"]}})
	}
	out := map[string]any{"notificationEvents": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.notifProject(out)
}
