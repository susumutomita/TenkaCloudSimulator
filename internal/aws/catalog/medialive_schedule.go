package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The schedule of a MediaLive channel: actions are stored in their own table,
// keyed by the channel record's sequence number, in the order they were
// created. A running channel carries out its input switches (medialive_run.go);
// no action is cleaned up afterwards.

const medialiveScheduleSchema = `CREATE TABLE IF NOT EXISTS aws_medialive_schedule(
 channel_seq INTEGER NOT NULL, ord INTEGER NOT NULL, name TEXT NOT NULL, document TEXT NOT NULL,
 created_ms INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(channel_seq, name));
CREATE UNIQUE INDEX IF NOT EXISTS aws_medialive_schedule_order ON aws_medialive_schedule(channel_seq, ord);`

// mediaLivePrepare creates the tables, and adds the time of creation, from
// which an immediate switch is due, to a schedule of an earlier release.
func mediaLivePrepare(db *sql.DB) error {
	if _, err := db.Exec(medialiveScheduleSchema + medialiveRunSchema); err != nil {
		return err
	}
	var present int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_medialive_schedule') WHERE name='created_ms'").Scan(&present); err != nil || present > 0 {
		return err
	}
	_, err := db.Exec("ALTER TABLE aws_medialive_schedule ADD COLUMN created_ms INTEGER NOT NULL DEFAULT 0")
	return err
}

const (
	// mediaLiveActionLimit is the documented constraint "The schedule can
	// contain a maximum of 1500 actions." (MediaLive limitations and rules).
	mediaLiveActionLimit = 1500
	// mediaLiveSchedulePage is the simulator's default and largest page:
	// the model gives MaxResults no range and the API reference no default.
	mediaLiveSchedulePage = 100
)

// mediaLiveFixedTime is the documented FixedModeScheduleActionStartSettings
// Time format "yyyy-mm-ddThh:mm:ss.nnnZ".
var mediaLiveFixedTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

type mediaLiveAction struct {
	name         string
	ord, created int64 // created is in milliseconds
	document     map[string]any
}

func mediaLiveScheduleActions(tx querier, channel int64) ([]mediaLiveAction, error) {
	rows, err := tx.Query("SELECT name, ord, created_ms, document FROM aws_medialive_schedule WHERE channel_seq=? ORDER BY ord", channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mediaLiveAction
	for rows.Next() {
		var a mediaLiveAction
		var text string
		if err := rows.Scan(&a.name, &a.ord, &a.created, &text); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(text), &a.document); err != nil || a.document == nil {
			return nil, errors.New("stored MediaLive schedule action is unreadable")
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// mediaLiveSwitchReference names the input attachment an input switch action uses.
func mediaLiveSwitchReference(action map[string]any) string {
	settings, _ := action["ScheduleActionSettings"].(map[string]any)
	switchTo, _ := settings["InputSwitchSettings"].(map[string]any)
	name, _ := switchTo["InputAttachmentNameReference"].(string)
	return name
}

func mediaLiveFollowReference(action map[string]any) string {
	start, _ := action["ScheduleActionStartSettings"].(map[string]any)
	follow, _ := start["FollowModeScheduleActionStartSettings"].(map[string]any)
	name, _ := follow["ReferenceActionName"].(string)
	return name
}

// mediaLiveScheduleInput is the Check of BatchUpdateSchedule: it validates
// what the official shapes cannot express.
func mediaLiveScheduleInput(input map[string]any) error {
	creates, _ := input["Creates"].(map[string]any)
	deletes, _ := input["Deletes"].(map[string]any)
	actions, _ := creates["ScheduleActions"].([]any)
	names, _ := deletes["ActionNames"].([]any)
	if len(actions) == 0 && len(names) == 0 {
		return mediaLiveBad("BatchUpdateSchedule needs at least one action to create or delete.")
	}
	seen := map[string]bool{}
	for _, item := range names {
		name, _ := item.(string)
		if seen[name] {
			return mediaLiveBad("The action %s is named twice in Deletes.", name)
		}
		seen[name] = true
	}
	created := map[string]bool{}
	for i, item := range actions {
		path := fmt.Sprintf("creates.scheduleActions[%d]", i)
		action, _ := item.(map[string]any)
		name, _ := action["ActionName"].(string)
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return mediaLiveInvalid(path+".actionName", "Every action needs an ActionName without control characters.")
		}
		if created[name] {
			return mediaLiveInvalid(path+".actionName", "The action name "+name+" is used twice in Creates.")
		}
		created[name] = true
		start, _ := action["ScheduleActionStartSettings"].(map[string]any)
		if len(start) != 1 {
			return mediaLiveInvalid(path+".scheduleActionStartSettings", "Exactly one of fixed, follow or immediate start settings is required.")
		}
		if fixed, ok := start["FixedModeScheduleActionStartSettings"].(map[string]any); ok {
			text, _ := fixed["Time"].(string)
			if _, err := time.Parse("2006-01-02T15:04:05.000Z", text); err != nil || !mediaLiveFixedTime.MatchString(text) {
				return mediaLiveInvalid(path+".scheduleActionStartSettings.fixedModeScheduleActionStartSettings.time", "Time must be a UTC time of the form yyyy-mm-ddThh:mm:ss.nnnZ.")
			}
		}
		settings, _ := action["ScheduleActionSettings"].(map[string]any)
		if len(settings) != 1 {
			return mediaLiveInvalid(path+".scheduleActionSettings", "Exactly one action setting is required.")
		}
		if switchTo, ok := settings["InputSwitchSettings"].(map[string]any); ok {
			if _, dynamic := switchTo["UrlPath"]; dynamic {
				return mediaLiveInvalid(path+".scheduleActionSettings.inputSwitchSettings.urlPath", "UrlPath is for dynamic inputs, which the simulator does not support.")
			}
		}
	}
	return nil
}

// mediaLiveChannel resolves the channel a schedule operation names, after
// authorizing the action on its ARN.
func (q *request) mediaLiveScheduleChannel(tx querier) (row, error) {
	id, _ := q.input["ChannelId"].(string)
	channel, err := findBy(tx, "medialive", q.region, "channel", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "NotFoundException", message: "The channel " + id + " does not exist."}
	}
	return channel, err
}

func (q *request) mediaLiveScheduleARN() string {
	id, _ := q.input["ChannelId"].(string)
	return q.formatARN(q.b.spec.resource("channel"), id, id, nil)
}

func (q *request) mediaLiveProject(shape string, value any) any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(shape, value, 0)
	return projected
}

// mediaLiveBatchUpdateSchedule applies Deletes, then Creates, in one
// transaction: either every change is made or none.
func mediaLiveBatchUpdateSchedule(q *request) (map[string]any, error) {
	if err := q.authorize(q.mediaLiveScheduleARN()); err != nil {
		return nil, err
	}
	creates, _ := q.input["Creates"].(map[string]any)
	deletes, _ := q.input["Deletes"].(map[string]any)
	actions, _ := creates["ScheduleActions"].([]any)
	names, _ := deletes["ActionNames"].([]any)
	created, deleted := []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		channel, err := q.mediaLiveScheduleChannel(tx)
		if err != nil {
			return err
		}
		existing, err := mediaLiveScheduleActions(tx, channel.Seq)
		if err != nil {
			return err
		}
		byName := map[string]mediaLiveAction{}
		next := int64(1)
		for _, a := range existing {
			byName[a.name] = a
			next = a.ord + 1
		}
		now, protected := q.now(), map[string]bool{}
		if !mlIdle(channel) {
			for i, item := range actions {
				if err := mlExecutable(item.(map[string]any)); err != nil {
					return mediaLiveInvalid(fmt.Sprintf("creates.scheduleActions[%d]", i), err.Error())
				}
			}
			// "You can delete input switch actions while the channel is recovering."
			if channel.Document["State"] != "RECOVERING" {
				protected = mlProtected(existing, mlTicks(now))
			}
		}
		removed := map[string]bool{}
		for i, item := range names {
			name, _ := item.(string)
			if protected[name] {
				return mediaLiveInvalid(fmt.Sprintf("deletes.actionNames[%d]", i), "The channel is running: the most recent fixed or immediate input switch and the actions of its follow chain cannot be deleted.")
			}
			a, ok := byName[name]
			if !ok {
				return mediaLiveInvalid(fmt.Sprintf("deletes.actionNames[%d]", i), "The action "+name+" is not in the schedule.")
			}
			removed[name] = true
			deleted = append(deleted, a.document)
		}
		for _, a := range existing {
			if reference := mediaLiveFollowReference(a.document); !removed[a.name] && removed[reference] {
				return mediaLiveInvalid("deletes.actionNames", "The action "+a.name+" follows "+reference+"; delete the whole follow chain.")
			}
		}
		// "Branching is not allowed in the chain."
		followed := map[string]bool{}
		for _, a := range existing {
			if mediaLiveSwitchReference(a.document) != "" && !removed[a.name] {
				followed[mediaLiveFollowReference(a.document)] = true
			}
		}
		attachments := map[string]bool{}
		attached, _ := channel.Document["InputAttachments"].([]any)
		for _, item := range attached {
			attachment, _ := item.(map[string]any)
			if name, _ := attachment["InputAttachmentName"].(string); name != "" {
				attachments[name] = true
			}
		}
		present := map[string]bool{}
		for name := range byName {
			present[name] = !removed[name]
		}
		for _, item := range actions {
			action := item.(map[string]any)
			present[action["ActionName"].(string)+"\x00new"] = true
		}
		for i, item := range actions {
			path := fmt.Sprintf("creates.scheduleActions[%d]", i)
			action := item.(map[string]any)
			name := action["ActionName"].(string)
			if present[name] {
				return mediaLiveInvalid(path+".actionName", "The schedule already has an action named "+name+".")
			}
			if reference := mediaLiveFollowReference(action); reference != "" && !present[reference] && !present[reference+"\x00new"] {
				return mediaLiveInvalid(path+".scheduleActionStartSettings.followModeScheduleActionStartSettings.referenceActionName", "The reference action "+reference+" is not in the schedule.")
			}
			if reference := mediaLiveSwitchReference(action); reference != "" {
				if !attachments[reference] {
					return mediaLiveInvalid(path+".scheduleActionSettings.inputSwitchSettings.inputAttachmentNameReference", "The channel has no input attachment named "+reference+".")
				}
				if previous := mediaLiveFollowReference(action); previous != "" {
					if followed[previous] {
						return mediaLiveInvalid(path+".scheduleActionStartSettings.followModeScheduleActionStartSettings.referenceActionName", "Another input switch already follows "+previous+": a follow chain has no branches.")
					}
					followed[previous] = true
				}
			}
		}
		total := len(existing) - len(names) + len(actions)
		if total > mediaLiveActionLimit {
			return mediaLiveInvalid("creates.scheduleActions", fmt.Sprintf("The schedule can contain a maximum of %d actions.", mediaLiveActionLimit))
		}
		for name := range removed {
			if _, err := tx.Exec("DELETE FROM aws_medialive_schedule WHERE channel_seq=? AND name=?", channel.Seq, name); err != nil {
				return err
			}
		}
		for _, item := range actions {
			action := item.(map[string]any)
			text, err := json.Marshal(action)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO aws_medialive_schedule(channel_seq, ord, name, document, created_ms) VALUES(?,?,?,?,?)", channel.Seq, next, action["ActionName"], string(text), now.UnixMilli()); err != nil {
				return err
			}
			next++
			created = append(created, action)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"Creates": q.mediaLiveProject("BatchScheduleActionCreateResult", map[string]any{"ScheduleActions": created}),
		"Deletes": q.mediaLiveProject("BatchScheduleActionDeleteResult", map[string]any{"ScheduleActions": deleted}),
	}, nil
}

// mediaLiveDescribeSchedule lists the actions in creation order. A NextToken
// is bound to the channel and Region.
func mediaLiveDescribeSchedule(q *request) (map[string]any, error) {
	if err := q.authorize(q.mediaLiveScheduleARN()); err != nil {
		return nil, err
	}
	limit := mediaLiveSchedulePage
	if n, given := q.input["MaxResults"].(int64); given {
		if n < 1 {
			return nil, mediaLiveBad("MaxResults must be at least 1.")
		}
		if n < int64(limit) {
			limit = int(n)
		}
	}
	db := q.readStore()
	channel, err := q.mediaLiveScheduleChannel(db)
	if err != nil {
		return nil, err
	}
	scope := fmt.Sprint(channel.Seq)
	after := int64(0)
	if text, given := q.input["NextToken"].(string); given && text != "" {
		var ok bool
		if after, ok = pageAfter(text, q.op.Name, q.region, scope); !ok {
			return nil, mediaLiveBad("Invalid NextToken for this schedule.")
		}
	}
	actions, err := mediaLiveScheduleActions(db, channel.Seq)
	if err != nil {
		return nil, err
	}
	var page []mediaLiveAction
	out := map[string]any{}
	for _, a := range actions {
		if a.ord <= after {
			continue
		}
		if len(page) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, scope, page[len(page)-1].ord)
			break
		}
		page = append(page, a)
	}
	items := make([]any, len(page))
	for i, a := range page {
		items[i] = q.mediaLiveProject("ScheduleAction", a.document)
	}
	out["ScheduleActions"] = items
	return out, nil
}

// mediaLiveDeleteSchedule removes every action of the channel's schedule.
func mediaLiveDeleteSchedule(q *request) (map[string]any, error) {
	if err := q.authorize(q.mediaLiveScheduleARN()); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		channel, err := q.mediaLiveScheduleChannel(tx)
		if err != nil {
			return err
		}
		if !mlIdle(channel) && channel.Document["State"] != "RECOVERING" {
			actions, err := mediaLiveScheduleActions(tx, channel.Seq)
			if err != nil {
				return err
			}
			if len(mlProtected(actions, mlTicks(q.now()))) > 0 {
				return mediaLiveBad("The channel is running: the most recent fixed or immediate input switch and the actions of its follow chain cannot be deleted.")
			}
		}
		_, err = tx.Exec("DELETE FROM aws_medialive_schedule WHERE channel_seq=?", channel.Seq)
		return err
	})
	return map[string]any{}, err
}

// mediaLiveChannelDeletable is the CheckInUse of DeleteChannel: "you can edit
// or delete a channel only when it is not running". The schedule and the alerts
// go with the channel in the same transaction, and its inputs become DETACHED
// in it.
func mediaLiveChannelDeletable(_ *request, tx querier, channel row) error {
	write, ok := tx.(*sql.Tx)
	if !ok {
		return errors.New("a MediaLive channel delete needs its write transaction")
	}
	if !mlIdle(channel) {
		return mlConflict("The channel %s is %v; stop it before you delete it.", channel.ID, channel.Document["State"])
	}
	for _, table := range []string{"aws_medialive_schedule", "aws_medialive_alerts", "aws_medialive_starts"} {
		if _, err := write.Exec("DELETE FROM "+table+" WHERE channel_seq=?", channel.Seq); err != nil {
			return err
		}
	}
	return mediaLiveSync(tx, channel.Region, channel.ID, mediaLiveAttachedIDs(channel), nil)
}
