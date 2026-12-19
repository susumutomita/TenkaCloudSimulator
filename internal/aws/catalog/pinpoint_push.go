package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// AWS End User Messaging Push keeps the Amazon Pinpoint API (model pinpoint,
// IAM prefix mobiletargeting). Projects stay generic catalog rows; push
// channels and local delivery records reference them and go with them.
const pushSchema = `
CREATE TABLE IF NOT EXISTS aws_push_channels(
 app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 platform TEXT NOT NULL CHECK(platform IN ('GCM','APNS')),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 method TEXT NOT NULL,
 has_key INTEGER NOT NULL CHECK(has_key IN (0,1)),
 has_token INTEGER NOT NULL CHECK(has_token IN (0,1)),
 created TEXT NOT NULL, modified TEXT NOT NULL, version INTEGER NOT NULL,
 PRIMARY KEY(app, platform));
CREATE TABLE IF NOT EXISTS aws_push_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 request_id TEXT NOT NULL, message_id TEXT NOT NULL, address TEXT NOT NULL, channel TEXT NOT NULL,
 status TEXT NOT NULL, status_code INTEGER NOT NULL, status_message TEXT NOT NULL,
 payload TEXT NOT NULL, trace_id TEXT NOT NULL, created TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_push_messages_app ON aws_push_messages(app, seq);
`

const (
	// pushRecipients is the documented SendMessages limit: "You can send a
	// direct message to as many as 100 recipients."
	pushRecipients = 100
	// pushPayloadBytes is the documented 4 KB APNs and FCM payload quota.
	pushPayloadBytes = 4096
	// pushSinkRecords is the simulator's retention bound per project.
	pushSinkRecords = 100
)

var pushAppID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// pushText refuses control characters in every string and map key a push
// request stores or delivers. The model has no patterns for these members.
func pushText(value any) error {
	switch v := value.(type) {
	case string:
		if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' }) >= 0 {
			return Failure("BadRequestException", "Text members must not contain control characters.")
		}
	case map[string]any:
		for k, item := range v {
			if err := pushText(k); err != nil {
				return err
			}
			if err := pushText(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := pushText(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func pushBad(format string, args ...any) error {
	f := invalid(format, args...)
	f.code = "BadRequestException"
	return f
}

func pushNotFound(message string) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: message}
}

func (q *request) pushAppARN(id string) string {
	return "arn:aws:mobiletargeting:" + q.region + ":" + q.e.cfg.Account + ":apps/" + id
}

// pushApp reads the project inside the write or read transaction. Only the
// documented identifier, the project ID in this Region, names it.
func (q *request) pushApp(tx querier) (string, error) {
	id, _ := q.input["ApplicationId"].(string)
	arn := q.pushAppARN(id)
	r, err := findARN(tx, "pinpoint", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "app" || r.Region != q.region || r.ID != id) {
		return "", pushNotFound("Application not found")
	}
	return arn, err
}

func pushTime(q *request) string { return q.now().Format("2006-01-02T15:04:05.000Z") }

// pushGetApps lists this Region's projects in creation order. The token is
// the creation sequence of the last project on the previous page.
func pushGetApps(q *request) (map[string]any, error) {
	limit := int64(-1)
	if text, ok := q.input["PageSize"].(string); ok {
		n, err := strconv.ParseInt(text, 10, 32)
		if err != nil || n < 1 {
			return nil, pushBad("PageSize must be a positive integer.")
		}
		limit = n
	}
	after := int64(0)
	if text, ok := q.input["Token"].(string); ok {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n < 1 || strconv.FormatInt(n, 10) != text {
			return nil, pushBad("The pagination token is not valid.")
		}
		after = n
	}
	if err := q.authorize("arn:aws:mobiletargeting:" + q.region + ":" + q.e.cfg.Account + ":apps/*"); err != nil {
		return nil, err
	}
	rows, err := list(mskReader{q.ctx, q.e.store.db}, "pinpoint", q.region, "app", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{}
	last := int64(0)
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if limit >= 0 && int64(len(items)) == limit {
			// The token names the last listed project, so a project created
			// or deleted between pages neither repeats nor skips a listed one.
			out["NextToken"] = strconv.FormatInt(last, 10)
			break
		}
		item := map[string]any{}
		for _, member := range []string{"Arn", "Id", "Name", "CreationDate"} {
			if v, ok := r.Document[member]; ok {
				item[member] = v
			}
		}
		items = append(items, item)
		last = r.Seq
	}
	out["Item"] = items
	return q.pushProject(map[string]any{"ApplicationsResponse": out})
}

// pushProject passes a native result through the official output shape.
func (q *request) pushProject(output map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid push output")
	}
	return value.(map[string]any), nil
}

type pushChannel struct {
	enabled, hasKey, hasToken bool
	method, created, modified string
	version                   int64
}

func pushPlatform(op string) (platform, path, member string) {
	if strings.HasSuffix(op, "GcmChannel") {
		return "GCM", "gcm", "GCMChannelResponse"
	}
	return "APNS", "apns", "APNSChannelResponse"
}

func readPushChannel(tx querier, app, platform string) (pushChannel, error) {
	var c pushChannel
	err := tx.QueryRow("SELECT enabled,has_key,has_token,method,created,modified,version FROM aws_push_channels WHERE app=? AND platform=?", app, platform).
		Scan(&c.enabled, &c.hasKey, &c.hasToken, &c.method, &c.created, &c.modified, &c.version)
	if err != nil {
		return c, err
	}
	valid := map[string][]string{"GCM": {"KEY", "TOKEN"}, "APNS": {"CERTIFICATE", "TOKEN"}}[platform]
	if (c.method != valid[0] || !c.hasKey) && (c.method != valid[1] || !c.hasToken) || c.version < 1 {
		return c, errors.New("invalid stored push channel")
	}
	return c, nil
}

func (c pushChannel) response(app, platform string) map[string]any {
	out := map[string]any{"ApplicationId": app, "Platform": platform, "Enabled": c.enabled, "IsArchived": false,
		"DefaultAuthenticationMethod": c.method, "CreationDate": c.created, "LastModifiedDate": c.modified, "Version": c.version}
	if platform == "GCM" {
		out["HasFcmServiceCredentials"] = c.hasToken
	} else {
		out["HasTokenKey"] = c.hasToken
	}
	return out
}

// pushChannelOp serves Get, Update and Delete of the GCM (FCM) and APNs
// channels. Credentials are checked for completeness and never stored: no
// request leaves the simulator, so only which credential kinds were supplied
// is kept.
func pushChannelOp(q *request) (map[string]any, error) {
	platform, path, member := pushPlatform(q.op.Name)
	update := strings.HasPrefix(q.op.Name, "Update")
	var change pushChannel
	var supplied struct{ key, token, method, enabled bool }
	if update {
		var err error
		if change, err = pushChannelRequest(q, platform, &supplied.key, &supplied.token, &supplied.method, &supplied.enabled); err != nil {
			return nil, err
		}
	}
	id, _ := q.input["ApplicationId"].(string)
	if err := q.authorize(q.pushAppARN(id) + "/channels/" + path); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		app, err := q.pushApp(tx)
		if err != nil {
			return err
		}
		current, err := readPushChannel(tx, app, platform)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case !update && !exists:
			return pushNotFound("Channel not found")
		case !update:
			out = current.response(id, platform)
			if strings.HasPrefix(q.op.Name, "Delete") {
				return exactlyOne(tx.Exec("DELETE FROM aws_push_channels WHERE app=? AND platform=?", app, platform))
			}
			return nil
		}
		next := current
		if !exists {
			defaultMethod := map[string]string{"GCM": "KEY", "APNS": "CERTIFICATE"}[platform]
			if platform == "APNS" && supplied.token && !supplied.key {
				defaultMethod = "TOKEN"
			}
			next = pushChannel{enabled: true, method: defaultMethod, created: pushTime(q)}
		}
		if supplied.enabled {
			next.enabled = change.enabled
		}
		if supplied.method {
			next.method = change.method
		}
		next.hasKey = next.hasKey || supplied.key
		next.hasToken = next.hasToken || supplied.token
		keyMethod := map[string]string{"GCM": "KEY", "APNS": "CERTIFICATE"}[platform]
		if next.method == keyMethod && !next.hasKey || next.method == "TOKEN" && !next.hasToken {
			return pushBad("The %s authentication method needs its credentials in this request or a previous one.", next.method)
		}
		next.modified = pushTime(q)
		next.version++
		if _, err := tx.Exec(`INSERT INTO aws_push_channels(app,platform,enabled,method,has_key,has_token,created,modified,version) VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(app,platform) DO UPDATE SET enabled=excluded.enabled,method=excluded.method,has_key=excluded.has_key,has_token=excluded.has_token,modified=excluded.modified,version=excluded.version`,
			app, platform, next.enabled, next.method, next.hasKey, next.hasToken, next.created, next.modified, next.version); err != nil {
			return err
		}
		out = next.response(id, platform)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.pushProject(map[string]any{member: out})
}

// pushChannelRequest validates the channel request before authorization.
func pushChannelRequest(q *request, platform string, key, token, method, enabled *bool) (pushChannel, error) {
	var c pushChannel
	member := map[string]string{"GCM": "GCMChannelRequest", "APNS": "APNSChannelRequest"}[platform]
	in, _ := q.input[member].(map[string]any)
	present := func(name string) (bool, error) {
		v, ok := in[name].(string)
		if ok && v == "" {
			return false, pushBad("%s must not be empty.", name)
		}
		return ok, nil
	}
	if v, ok := in["Enabled"].(bool); ok {
		c.enabled, *enabled = v, true
	}
	if v, ok := in["DefaultAuthenticationMethod"].(string); ok {
		c.method, *method = strings.ToUpper(v), true
	}
	if platform == "GCM" {
		if c.method != "" && c.method != "KEY" && c.method != "TOKEN" {
			return c, pushBad("DefaultAuthenticationMethod must be KEY or TOKEN.")
		}
		var err error
		if *key, err = present("ApiKey"); err != nil {
			return c, err
		}
		if *token, err = present("ServiceJson"); err != nil {
			return c, err
		}
		if *token && !pushJSONObject(in["ServiceJson"].(string)) {
			return c, pushBad("ServiceJson must be the JSON object of a service account key file.")
		}
		return c, nil
	}
	if c.method != "" && c.method != "CERTIFICATE" && c.method != "TOKEN" {
		return c, pushBad("DefaultAuthenticationMethod must be CERTIFICATE or TOKEN.")
	}
	count := func(names ...string) (int, error) {
		n := 0
		for _, name := range names {
			ok, err := present(name)
			if err != nil {
				return 0, err
			}
			if ok {
				n++
			}
		}
		return n, nil
	}
	certificate, err := count("Certificate", "PrivateKey")
	if err != nil {
		return c, err
	}
	tokens, err := count("TokenKey", "TokenKeyId", "TeamId", "BundleId")
	if err != nil {
		return c, err
	}
	if certificate == 1 {
		return c, pushBad("Certificate credentials need both Certificate and PrivateKey.")
	}
	if tokens > 0 && tokens < 4 {
		return c, pushBad("Token credentials need TokenKey, TokenKeyId, TeamId and BundleId.")
	}
	*key, *token = certificate == 2, tokens == 4
	return c, nil
}

// pushJSONObject reports whether text is exactly one JSON object.
func pushJSONObject(text string) bool {
	decoder := json.NewDecoder(strings.NewReader(text))
	var value map[string]any
	if err := decoder.Decode(&value); err != nil || value == nil {
		return false
	}
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

type pushTarget struct {
	address, channel string
	payload          map[string]any
}

var pushMessageMembers = map[string]bool{"DefaultMessage": true, "DefaultPushNotificationMessage": true, "GCMMessage": true, "APNSMessage": true}

// pushSendRequest validates a SendMessages request and renders one payload per
// address. A refused request records nothing.
func pushSendRequest(q *request) ([]pushTarget, string, error) {
	request, _ := q.input["MessageRequest"].(map[string]any)
	if _, ok := request["Endpoints"]; ok {
		return nil, "", pushBad("Sending to a stored endpoint ID is not supported: AWS ended Amazon Pinpoint endpoints on October 30, 2026. Send to device addresses instead.")
	}
	if _, ok := request["TemplateConfiguration"]; ok {
		return nil, "", pushBad("Message templates are not implemented by the simulator.")
	}
	config, _ := request["MessageConfiguration"].(map[string]any)
	for name, value := range config {
		if !pushMessageMembers[name] {
			return nil, "", pushBad("%s is not implemented by the simulator; only push messages are delivered.", name)
		}
		if message, _ := value.(map[string]any); message["Substitutions"] != nil {
			return nil, "", pushBad("Message variables (Substitutions) are not implemented by the simulator.")
		}
	}
	addresses, _ := request["Addresses"].(map[string]any)
	if len(addresses) == 0 {
		return nil, "", pushBad("Specify at least one address.")
	}
	if len(addresses) > pushRecipients {
		return nil, "", pushBad("You can send a direct message to as many as 100 recipients.")
	}
	keys := make([]string, 0, len(addresses))
	for k := range addresses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	targets := []pushTarget{}
	for _, address := range keys {
		item, _ := addresses[address].(map[string]any)
		channel, _ := item["ChannelType"].(string)
		if channel != "GCM" && channel != "APNS" {
			return nil, "", pushBad("Address %q: only the GCM and APNS channel types are implemented by the simulator.", address)
		}
		if strings.TrimSpace(address) == "" {
			return nil, "", pushBad("An address must not be empty.")
		}
		if item["Substitutions"] != nil {
			return nil, "", pushBad("Message variables (Substitutions) are not implemented by the simulator.")
		}
		message := map[string]any{}
		for _, layer := range []string{"DefaultMessage", "DefaultPushNotificationMessage", map[string]string{"GCM": "GCMMessage", "APNS": "APNSMessage"}[channel]} {
			source, _ := config[layer].(map[string]any)
			for k, v := range source {
				message[k] = v
			}
		}
		if v, ok := item["BodyOverride"]; ok {
			message["Body"] = v
		}
		if v, ok := item["TitleOverride"]; ok {
			message["Title"] = v
		}
		if v, ok := item["RawContent"]; ok {
			message = map[string]any{"RawContent": v}
		} else if raw, ok := message["RawContent"]; ok {
			message = map[string]any{"RawContent": raw}
		}
		if raw, ok := message["RawContent"].(string); ok && !pushJSONObject(raw) {
			return nil, "", pushBad("RawContent must be a JSON object.")
		}
		context := map[string]any{}
		for _, source := range []any{request["Context"], item["Context"]} {
			values, _ := source.(map[string]any)
			for k, v := range values {
				context[k] = v
			}
		}
		payload := map[string]any{"message": message}
		if len(context) > 0 {
			payload["context"] = context
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, "", err
		}
		if len(encoded) > pushPayloadBytes {
			return nil, "", pushBad("Address %q: the %s message payload exceeds 4 KB.", address, channel)
		}
		targets = append(targets, pushTarget{address: address, channel: channel, payload: payload})
	}
	trace, _ := request["TraceId"].(string)
	return targets, trace, nil
}

// pushSend records one local delivery receipt per address. An address whose
// channel is configured and enabled is delivered to the local sink; no APNs or
// FCM request is made. Any other address is a permanent failure.
func pushSend(q *request) (map[string]any, error) {
	targets, trace, err := pushSendRequest(q)
	if err != nil {
		return nil, err
	}
	id, _ := q.input["ApplicationId"].(string)
	if err := q.authorize(q.pushAppARN(id) + "/messages"); err != nil {
		return nil, err
	}
	requestID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	results := map[string]any{}
	err = q.commit(func(tx *sql.Tx) error {
		app, err := q.pushApp(tx)
		if err != nil {
			return err
		}
		created := pushTime(q)
		for _, target := range targets {
			result := map[string]any{"DeliveryStatus": "PERMANENT_FAILURE", "StatusCode": 400,
				"StatusMessage": "The " + target.channel + " channel is not enabled for this project."}
			channel, err := readPushChannel(tx, app, target.channel)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			messageID := ""
			if err == nil && channel.enabled {
				if messageID, err = newID("uuid", ""); err != nil {
					return err
				}
				result = map[string]any{"DeliveryStatus": "SUCCESSFUL", "StatusCode": 200, "MessageId": messageID,
					"StatusMessage": "Delivered to the simulator's local push sink; no device was contacted."}
			}
			payload, err := json.Marshal(target.payload)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO aws_push_messages(app,request_id,message_id,address,channel,status,status_code,status_message,payload,trace_id,created) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
				app, requestID, messageID, target.address, target.channel, result["DeliveryStatus"], result["StatusCode"], result["StatusMessage"], string(payload), trace, created); err != nil {
				return err
			}
			results[target.address] = result
		}
		_, err = tx.Exec("DELETE FROM aws_push_messages WHERE app=? AND seq NOT IN (SELECT seq FROM aws_push_messages WHERE app=? ORDER BY seq DESC LIMIT ?)", app, app, pushSinkRecords)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.pushProject(map[string]any{"MessageResponse": map[string]any{"ApplicationId": id, "RequestId": requestID, "Result": results}})
}

// PushReceipt is one local delivery record of the push sink. It is the
// simulator's record, not an AWS event type.
type PushReceipt struct {
	RequestID      string          `json:"requestId"`
	MessageID      string          `json:"messageId,omitempty"`
	Address        string          `json:"address"`
	ChannelType    string          `json:"channelType"`
	DeliveryStatus string          `json:"deliveryStatus"`
	StatusCode     int             `json:"statusCode"`
	StatusMessage  string          `json:"statusMessage"`
	TraceID        string          `json:"traceId,omitempty"`
	Payload        json.RawMessage `json:"payload"`
	RecordedAt     string          `json:"recordedAt"`
}

func (e *Engine) pushSinkApp(ctx context.Context, tx querier, region, app string) (string, error) {
	if !pushAppID.MatchString(app) {
		return "", sql.ErrNoRows
	}
	arn := "arn:aws:mobiletargeting:" + region + ":" + e.cfg.Account + ":apps/" + app
	var found int
	err := tx.QueryRow("SELECT 1 FROM aws_catalog_resources WHERE service='pinpoint' AND kind='app' AND region=? AND id=? AND arn=?", region, app, arn).Scan(&found)
	return arn, err
}

// PushSinkList returns a project's local delivery records, newest first. It
// answers sql.ErrNoRows when the Region has no such project.
func (e *Engine) PushSinkList(ctx context.Context, region, app string) ([]PushReceipt, error) {
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	arn, err := e.pushSinkApp(ctx, tx, region, app)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT request_id,message_id,address,channel,status,status_code,status_message,trace_id,payload,created FROM aws_push_messages WHERE app=? ORDER BY seq DESC", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PushReceipt{}
	for rows.Next() {
		var r PushReceipt
		var payload string
		if err := rows.Scan(&r.RequestID, &r.MessageID, &r.Address, &r.ChannelType, &r.DeliveryStatus, &r.StatusCode, &r.StatusMessage, &r.TraceID, &payload, &r.RecordedAt); err != nil {
			return nil, err
		}
		delivered := r.DeliveryStatus == "SUCCESSFUL" && r.StatusCode == 200 && r.MessageID != ""
		failed := r.DeliveryStatus == "PERMANENT_FAILURE" && r.StatusCode == 400 && r.MessageID == ""
		if !delivered && !failed || r.ChannelType != "GCM" && r.ChannelType != "APNS" || !pushJSONObject(payload) || len(out) == pushSinkRecords {
			return nil, errors.New("invalid stored push delivery record")
		}
		r.Payload = json.RawMessage(payload)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PushSinkClear removes a project's local delivery records.
func (e *Engine) PushSinkClear(ctx context.Context, region, app string) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	arn, err := e.pushSinkApp(ctx, tx, region, app)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_push_messages WHERE app=?", arn); err != nil {
		return err
	}
	return tx.Commit()
}

// pushInput is the Check hook of the push operations.
func pushInput(input map[string]any) error { return pushText(input) }
