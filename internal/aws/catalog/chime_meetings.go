package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Amazon Chime SDK meetings: meetings and attendees are control-plane records
// in their own tables. No media server exists: a meeting has no media
// placement, and the join token an attendee receives is accepted by nothing.
const chimeMeetingsModel = "chime-sdk-meetings"

const chimeMeetingsSchema = `
CREATE TABLE IF NOT EXISTS aws_chime_meetings(id TEXT PRIMARY KEY, region TEXT NOT NULL, external_id TEXT NOT NULL, host_id TEXT, media_region TEXT NOT NULL, features TEXT NOT NULL, tenants TEXT NOT NULL, max_attendees INTEGER NOT NULL CHECK(max_attendees BETWEEN 1 AND 250), token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_chime_meetings_token ON aws_chime_meetings(region, token);
CREATE TABLE IF NOT EXISTS aws_chime_attendees(seq INTEGER PRIMARY KEY AUTOINCREMENT, meeting TEXT NOT NULL REFERENCES aws_chime_meetings(id) ON DELETE CASCADE, id TEXT NOT NULL UNIQUE, external_user_id TEXT NOT NULL, external_key TEXT NOT NULL, join_token TEXT NOT NULL, capabilities TEXT, UNIQUE(meeting, external_key));
`

const (
	// chimeConcurrentMeetings is the "Concurrent meeting limit" quota (250 per
	// Region) of the Amazon Chime SDK endpoints and quotas page.
	chimeConcurrentMeetings = 250
	// chimeAttendeesDefault is the documented default of AttendeeFeatures
	// MaxCount; FHD video or UHD content lowers the default to 25.
	chimeAttendeesDefault     = 250
	chimeAttendeesHighQuality = 25
	// chimeAttendeePage is the simulator's default ListAttendees page size;
	// the reference documents only the 1 to 100 range of MaxResults.
	chimeAttendeePage = 100
)

// chimeMediaRegions are the commercial MediaRegion values the CreateMeeting
// reference lists. The GovCloud values belong to another partition.
var chimeMediaRegions = []string{"af-south-1", "ap-northeast-1", "ap-northeast-2", "ap-south-1", "ap-southeast-1", "ap-southeast-2", "ca-central-1",
	"eu-central-1", "eu-north-1", "eu-south-1", "eu-west-1", "eu-west-2", "eu-west-3", "sa-east-1", "us-east-1", "us-east-2", "us-west-1", "us-west-2"}

// chimeMeetingControlRegions are the commercial Regions with a meetings-chime
// endpoint on the Amazon Chime SDK endpoints and quotas page.
var chimeMeetingControlRegions = map[string]bool{"us-east-1": true, "us-west-2": true, "af-south-1": true, "ap-south-1": true, "ap-northeast-2": true,
	"ap-southeast-1": true, "ap-southeast-2": true, "ap-northeast-1": true, "ca-central-1": true, "eu-central-1": true, "eu-west-2": true, "il-central-1": true}

var (
	// The documented pattern of ExternalMeetingId and ExternalUserId. The
	// official model carries only the length, so the engine checks the rest.
	chimeExternalPattern = regexp.MustCompile(`^[-_&@+=,(){}\[\]/«».:|'"#a-zA-Z0-9À-ÿ\s]*$`)
	// TenantId's model pattern ^(?!.*?(.)\1{3})[-_!@#$a-zA-Z0-9]*$ uses a
	// lookahead and a back reference that RE2 cannot compile.
	chimeTenantCharacters = regexp.MustCompile(`^[-_!@#$a-zA-Z0-9]*$`)
)

func chimeExternal(member, value string) error {
	if !chimeExternalPattern.MatchString(value) {
		return invalid("%s contains characters outside the documented pattern.", member)
	}
	if strings.HasPrefix(strings.ToLower(value), "aws:") {
		return invalid("%s values that begin with aws: are reserved.", member)
	}
	return nil
}

func chimeTenant(value string) error {
	if !chimeTenantCharacters.MatchString(value) {
		return invalid("TenantIds contain characters outside the documented pattern.")
	}
	runes := []rune(value)
	for i := 3; i < len(runes); i++ {
		if runes[i] == runes[i-1] && runes[i] == runes[i-2] && runes[i] == runes[i-3] {
			return invalid("A TenantId must not repeat one character four times in a row.")
		}
	}
	return nil
}

// chimeMeetingCheck refuses, before authorization and storage, the
// CreateMeeting members whose effect the simulator cannot produce.
func chimeMeetingCheck(input map[string]any) error {
	if _, ok := input["Tags"]; ok {
		return Failure("BadRequestException", "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only.")
	}
	if _, ok := input["NotificationsConfiguration"]; ok {
		return Failure("BadRequestException", "NotificationsConfiguration is not supported: the simulator delivers no meeting events to Lambda, SNS or SQS.")
	}
	if _, ok := input["PrimaryMeetingId"]; ok {
		return Failure("BadRequestException", "PrimaryMeetingId is not supported: the simulator has no media to replicate into a replica meeting.")
	}
	if network, ok := input["MediaPlacementNetworkType"].(string); ok && network != "Ipv4Only" {
		return Failure("BadRequestException", "MediaPlacementNetworkType DualStack is not supported: the simulator returns no media placement.")
	}
	region, _ := input["MediaRegion"].(string)
	if !slices.Contains(chimeMediaRegions, region) {
		return invalid("MediaRegion %q is not an available commercial media Region.", region)
	}
	external, _ := input["ExternalMeetingId"].(string)
	if err := chimeExternal("ExternalMeetingId", external); err != nil {
		return err
	}
	if host, ok := input["MeetingHostId"].(string); ok {
		if err := chimeExternal("MeetingHostId", host); err != nil {
			return err
		}
	}
	features, _ := input["MeetingFeatures"].(map[string]any)
	if attendee, ok := features["Attendee"].(map[string]any); ok && chimeHighQuality(features) {
		if n, _ := attendee["MaxCount"].(int64); n > chimeAttendeesHighQuality {
			return invalid("With FHD video or UHD content a meeting allows at most %d attendees.", chimeAttendeesHighQuality)
		}
	}
	tenants, _ := input["TenantIds"].([]any)
	for _, tenant := range tenants {
		if err := chimeTenant(chimeStr(tenant)); err != nil {
			return err
		}
	}
	if attendees, ok := input["Attendees"].([]any); ok {
		for _, item := range attendees {
			if err := chimeAttendeeItem(features, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func chimeControl(r rune) bool { return r < 0x20 || r == 0x7f }

func chimeAttendeeCheck(input map[string]any) error {
	if attendees, ok := input["Attendees"].([]any); ok {
		for _, item := range attendees {
			if err := chimeAttendeeItem(nil, item); err != nil {
				return err
			}
		}
		return nil
	}
	return chimeAttendeeItem(nil, input)
}

// chimeAttendeeItem checks one attendee's external ID and, when the meeting
// features are known, its capabilities.
func chimeAttendeeItem(features map[string]any, item any) error {
	attendee, _ := item.(map[string]any)
	if err := chimeExternal("ExternalUserId", chimeStr(attendee["ExternalUserId"])); err != nil {
		return err
	}
	if caps, ok := attendee["Capabilities"].(map[string]any); ok && features != nil {
		return chimeCapabilities(features, caps)
	}
	return nil
}

func chimeResolution(features map[string]any, kind string) string {
	part, _ := features[kind].(map[string]any)
	return chimeStr(part["MaxResolution"])
}

// chimeCapabilities applies the corner cases the AttendeeCapabilities
// documentation lists.
func chimeCapabilities(features, caps map[string]any) error {
	video, content := chimeStr(caps["Video"]), chimeStr(caps["Content"])
	if chimeResolution(features, "Video") == "None" && video != "None" {
		return invalid("The meeting's MeetingFeatures:Video:MaxResolution is None, so the Video capability must be None.")
	}
	if chimeResolution(features, "Content") == "None" && content != "None" {
		return invalid("The meeting's MeetingFeatures:Content:MaxResolution is None, so the Content capability must be None.")
	}
	receives := func(v string) bool { return v == "SendReceive" || v == "Receive" }
	if receives(content) && !receives(video) {
		return invalid("Content SendReceive or Receive requires the Video capability SendReceive or Receive.")
	}
	return nil
}

func chimeMaxAttendees(features map[string]any) int64 {
	attendee, _ := features["Attendee"].(map[string]any)
	if n, ok := attendee["MaxCount"].(int64); ok {
		return n
	}
	if chimeHighQuality(features) {
		return chimeAttendeesHighQuality
	}
	return chimeAttendeesDefault
}

// chimeHighQuality reports FHD video or UHD content, which the AttendeeFeatures
// documentation says lowers the attendee maximum from 250 to 25.
func chimeHighQuality(features map[string]any) bool {
	return chimeResolution(features, "Video") == "FHD" || chimeResolution(features, "Content") == "UHD"
}

func (q *request) chimeMeetingARN(id string) string {
	return "arn:aws:chime:" + q.region + ":" + q.e.cfg.Account + ":meeting/" + id
}

type chimeMeeting struct {
	id, external, media string
	host                sql.NullString
	features, tenants   map[string]any
	tenantList          []any
	max                 int64
}

func (q *request) chimeLoadMeeting(db querier, id string) (*chimeMeeting, error) {
	m := &chimeMeeting{id: id}
	var features, tenants string
	err := db.QueryRow("SELECT external_id,host_id,media_region,features,tenants,max_attendees FROM aws_chime_meetings WHERE id=? AND region=?", id, q.region).
		Scan(&m.external, &m.host, &m.media, &features, &tenants, &m.max)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "The meeting " + id + " does not exist."}
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal([]byte(features), &m.features) != nil || json.Unmarshal([]byte(tenants), &m.tenantList) != nil || m.features == nil {
		return nil, errors.New("stored Amazon Chime SDK meeting is invalid")
	}
	return m, nil
}

func (q *request) chimeMeetingView(m *chimeMeeting) map[string]any {
	out := map[string]any{"MeetingId": m.id, "ExternalMeetingId": m.external, "MediaRegion": m.media, "MeetingArn": q.chimeMeetingARN(m.id)}
	if m.host.Valid {
		out["MeetingHostId"] = m.host.String
	}
	if len(m.features) > 0 {
		out["MeetingFeatures"] = m.features
	}
	if len(m.tenantList) > 0 {
		out["TenantIds"] = m.tenantList
	}
	return out
}

func chimeJoinToken() (string, error) {
	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

type chimeAttendee struct {
	id, external, token string
	caps                map[string]any
}

func (a chimeAttendee) view() map[string]any {
	out := map[string]any{"AttendeeId": a.id, "ExternalUserId": a.external, "JoinToken": a.token}
	if a.caps != nil {
		out["Capabilities"] = a.caps
	}
	return out
}

func scanChimeAttendee(scan func(...any) error) (chimeAttendee, int64, error) {
	var a chimeAttendee
	var seq int64
	var caps sql.NullString
	if err := scan(&seq, &a.id, &a.external, &a.token, &caps); err != nil {
		return a, 0, err
	}
	if caps.Valid {
		if json.Unmarshal([]byte(caps.String), &a.caps) != nil || a.caps == nil {
			return a, 0, errors.New("stored Amazon Chime SDK attendee capabilities are invalid")
		}
	}
	return a, seq, nil
}

const chimeAttendeeColumns = "seq,id,external_user_id,join_token,capabilities"

func (q *request) chimeAttendeeByKey(tx *sql.Tx, meeting, key string) (chimeAttendee, error) {
	a, _, err := scanChimeAttendee(tx.QueryRowContext(q.ctx, "SELECT "+chimeAttendeeColumns+" FROM aws_chime_attendees WHERE meeting=? AND external_key=?", meeting, key).Scan)
	return a, err
}

// chimeAddAttendee creates an attendee, or returns the existing one: the
// reference calls ExternalUserId an idempotency token and case insensitive.
func (q *request) chimeAddAttendee(tx *sql.Tx, m *chimeMeeting, item map[string]any) (chimeAttendee, error) {
	external := chimeStr(item["ExternalUserId"])
	key := strings.ToLower(external)
	a, err := q.chimeAttendeeByKey(tx, m.id, key)
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	caps, hasCaps := item["Capabilities"].(map[string]any)
	if hasCaps {
		if err := chimeCapabilities(m.features, caps); err != nil {
			return a, err
		}
	}
	var count int64
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_attendees WHERE meeting=?", m.id).Scan(&count); err != nil {
		return a, err
	}
	if count >= m.max {
		return a, &fault{kind: "limit", message: "The meeting already has its maximum number of attendees."}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return a, err
	}
	token, err := chimeJoinToken()
	if err != nil {
		return a, err
	}
	a = chimeAttendee{id: id, external: external, token: token}
	var stored any
	if hasCaps {
		a.caps = caps
		raw, _ := json.Marshal(caps)
		stored = string(raw)
	}
	_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_chime_attendees(meeting,id,external_user_id,external_key,join_token,capabilities) VALUES(?,?,?,?,?,?)", m.id, id, external, key, token, stored)
	return a, err
}

// chimeCreateMeeting serves CreateMeeting and CreateMeetingWithAttendees. A
// repeated ClientRequestToken within the idempotency lifetime returns the
// meeting it created if the parameters match, and is refused otherwise.
func (q *request) chimeCreateMeeting() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	token := chimeStr(q.input["ClientRequestToken"])
	sum := fingerprint(q.input, "ClientRequestToken")
	features, _ := q.input["MeetingFeatures"].(map[string]any)
	if features == nil {
		features = map[string]any{}
	}
	tenants, _ := q.input["TenantIds"].([]any)
	if tenants == nil {
		tenants = []any{}
	}
	items, _ := q.input["Attendees"].([]any)
	var meeting *chimeMeeting
	attendees := make([]any, 0, len(items))
	err := q.commit(func(tx *sql.Tx) error {
		var id, saved string
		err := tx.QueryRowContext(q.ctx, "SELECT id,fingerprint FROM aws_chime_meetings WHERE region=? AND token=? AND created_ms>? ORDER BY created_ms DESC LIMIT 1",
			q.region, token, q.now().UnixMilli()-idempotencyLifetime*1000).Scan(&id, &saved)
		switch {
		case err == nil && saved != sum:
			return invalid("The ClientRequestToken already created a meeting with different parameters.")
		case err == nil:
			meeting, err = q.chimeLoadMeeting(tx, id)
			if err != nil {
				return err
			}
			// A retry reads the requested attendees that still exist. It must
			// never undo a later DeleteAttendee or allocate a new join token.
			for _, item := range items {
				key := strings.ToLower(chimeStr(item.(map[string]any)["ExternalUserId"]))
				a, err := q.chimeAttendeeByKey(tx, id, key)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				attendees = append(attendees, a.view())
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		default:
			var live int64
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_meetings WHERE region=?", q.region).Scan(&live); err != nil {
				return err
			}
			if live >= chimeConcurrentMeetings {
				return &fault{kind: "limit", message: "The Region already has the maximum of 250 concurrent meetings."}
			}
			if id, err = newID("uuid", ""); err != nil {
				return err
			}
			meeting = &chimeMeeting{id: id, external: chimeStr(q.input["ExternalMeetingId"]), media: chimeStr(q.input["MediaRegion"]), features: features, tenantList: tenants, max: chimeMaxAttendees(features)}
			var host any
			if h, ok := q.input["MeetingHostId"].(string); ok {
				meeting.host = sql.NullString{String: h, Valid: true}
				host = h
			}
			rawFeatures, _ := json.Marshal(features)
			rawTenants, _ := json.Marshal(tenants)
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_chime_meetings(id,region,external_id,host_id,media_region,features,tenants,max_attendees,token,fingerprint,created_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
				id, q.region, meeting.external, host, meeting.media, string(rawFeatures), string(rawTenants), meeting.max, token, sum, q.now().UnixMilli()); err != nil {
				return err
			}
			// Read the stored row back so a new meeting and a replayed token
			// answer from the same decoded document.
			if meeting, err = q.chimeLoadMeeting(tx, id); err != nil {
				return err
			}
		}
		for _, item := range items {
			a, err := q.chimeAddAttendee(tx, meeting, item.(map[string]any))
			if err != nil {
				return err
			}
			attendees = append(attendees, a.view())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Meeting": q.chimeMeetingView(meeting)}
	if q.op.Name == "CreateMeetingWithAttendees" {
		out["Attendees"] = attendees
		out["Errors"] = []any{}
	}
	return q.mqOutput(out)
}

func chimeMeetings(q *request) (map[string]any, error) {
	if q.op.Name == "CreateMeeting" || q.op.Name == "CreateMeetingWithAttendees" {
		return q.chimeCreateMeeting()
	}
	id := chimeStr(q.input["MeetingId"])
	// The meeting ARN is derived from the requested ID alone, so the
	// decision discloses nothing about whether the meeting exists.
	if err := q.authorize(q.chimeMeetingARN(id)); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetMeeting":
		m, err := q.chimeLoadMeeting(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		return q.mqOutput(map[string]any{"Meeting": q.chimeMeetingView(m)})
	case "DeleteMeeting":
		return nil, q.commit(func(tx *sql.Tx) error {
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chime_meetings WHERE id=? AND region=?", id, q.region)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				if err == nil {
					err = &fault{kind: "notfound", message: "The meeting " + id + " does not exist."}
				}
				return err
			}
			return nil
		})
	case "CreateAttendee", "BatchCreateAttendee":
		items := []any{q.input}
		if q.op.Name == "BatchCreateAttendee" {
			items, _ = q.input["Attendees"].([]any)
		}
		var created []any
		err := q.commit(func(tx *sql.Tx) error {
			m, err := q.chimeLoadMeeting(tx, id)
			if err != nil {
				return err
			}
			for _, item := range items {
				a, err := q.chimeAddAttendee(tx, m, item.(map[string]any))
				if err != nil {
					return err
				}
				created = append(created, a.view())
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if q.op.Name == "CreateAttendee" {
			return q.mqOutput(map[string]any{"Attendee": created[0]})
		}
		return q.mqOutput(map[string]any{"Attendees": created, "Errors": []any{}})
	case "GetAttendee":
		tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := q.chimeLoadMeeting(tx, id); err != nil {
			return nil, err
		}
		a, err := q.chimeAttendeeOf(tx, id, chimeStr(q.input["AttendeeId"]))
		if err != nil {
			return nil, err
		}
		return q.mqOutput(map[string]any{"Attendee": a.view()})
	case "ListAttendees":
		return q.chimeListAttendees(id)
	case "DeleteAttendee":
		return nil, q.commit(func(tx *sql.Tx) error {
			if _, err := q.chimeLoadMeeting(tx, id); err != nil {
				return err
			}
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chime_attendees WHERE meeting=? AND id=?", id, chimeStr(q.input["AttendeeId"]))
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				if err == nil {
					err = &fault{kind: "notfound", message: "The attendee does not exist in this meeting."}
				}
				return err
			}
			return nil
		})
	case "UpdateAttendeeCapabilities", "BatchUpdateAttendeeCapabilitiesExcept":
		return q.chimeUpdateCapabilities(id)
	}
	return nil, errors.New("unknown Amazon Chime SDK meetings operation")
}

func (q *request) chimeAttendeeOf(db querier, meeting, id string) (chimeAttendee, error) {
	a, _, err := scanChimeAttendee(db.QueryRow("SELECT "+chimeAttendeeColumns+" FROM aws_chime_attendees WHERE meeting=? AND id=?", meeting, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return a, &fault{kind: "notfound", message: "The attendee does not exist in this meeting."}
	}
	return a, err
}

func (q *request) chimeListAttendees(id string) (map[string]any, error) {
	limit := int64(chimeAttendeePage)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, id); !valid {
			return nil, invalid("The NextToken does not belong to this request.")
		}
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.chimeLoadMeeting(tx, id); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+chimeAttendeeColumns+" FROM aws_chime_attendees WHERE meeting=? AND seq>? ORDER BY seq LIMIT ?", id, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []any{}
	last := int64(0)
	more := false
	for rows.Next() {
		if int64(len(list)) == limit {
			more = true
			break
		}
		a, seq, err := scanChimeAttendee(rows.Scan)
		if err != nil {
			return nil, err
		}
		list, last = append(list, a.view()), seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Attendees": list}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, id, last)
	}
	return q.mqOutput(out)
}

// chimeUpdateCapabilities validates the new capabilities against the
// meeting features, then writes every targeted attendee or none.
func (q *request) chimeUpdateCapabilities(id string) (map[string]any, error) {
	caps, _ := q.input["Capabilities"].(map[string]any)
	raw, _ := json.Marshal(caps)
	var updated chimeAttendee
	err := q.commit(func(tx *sql.Tx) error {
		m, err := q.chimeLoadMeeting(tx, id)
		if err != nil {
			return err
		}
		if err := chimeCapabilities(m.features, caps); err != nil {
			return err
		}
		if q.op.Name == "UpdateAttendeeCapabilities" {
			attendee := chimeStr(q.input["AttendeeId"])
			if _, err := q.chimeAttendeeOf(tx, id, attendee); err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_chime_attendees SET capabilities=? WHERE meeting=? AND id=?", string(raw), id, attendee)); err != nil {
				return err
			}
			updated, err = q.chimeAttendeeOf(tx, id, attendee)
			return err
		}
		excluded := []string{}
		list, _ := q.input["ExcludedAttendeeIds"].([]any)
		for _, item := range list {
			entry, _ := item.(map[string]any)
			excluded = append(excluded, chimeStr(entry["AttendeeId"]))
		}
		rawExcluded, _ := json.Marshal(excluded)
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_chime_attendees SET capabilities=? WHERE meeting=? AND id NOT IN (SELECT value FROM json_each(?))", string(raw), id, string(rawExcluded))
		return err
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "UpdateAttendeeCapabilities" {
		return q.mqOutput(map[string]any{"Attendee": updated.view()})
	}
	return nil, nil
}

func chimeStr(v any) string { s, _ := v.(string); return s }
