package catalog

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// IVS channels and stream keys are rows of aws_catalog_resources (kind
// "channel", and "streamKey" with the channel ID as parent). The simulator
// has no RTMPS or SRT ingest server and no playback server: no stream is ever
// live, so the stream operations answer from that fact (ChannelNotBroadcasting,
// empty lists, no stream session). Ingest endpoints, playback URLs and SRT
// endpoints are not reported, rather than pointing clients at AWS hosts.
const (
	ivsAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	// ivsKeysPerChannel is the documented limit of one stream key per channel.
	ivsKeysPerChannel = 1
	// ivsChannelsPerRegion is the documented default quota of channels per Region.
	ivsChannelsPerRegion = 5000
	// ivsMetadataMax is the documented 1 KB PutMetadata payload limit.
	ivsMetadataMax = 1024
)

func ivsRandom(n int) (string, error) {
	out := make([]byte, n)
	limit := big.NewInt(int64(len(ivsAlphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		out[i] = ivsAlphabet[v.Int64()]
	}
	return string(out), nil
}

func (q *request) ivsARN(kind, id string) string {
	return fmt.Sprintf("arn:aws:ivs:%s:%s:%s/%s", q.region, q.e.cfg.Account, kind, id)
}

func ivsNotFound(arn string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Request references a resource which does not exist: " + arn}
}

func ivsInvalid(message string) error {
	return &fault{kind: "validation", code: "ValidationException", message: message}
}

func ivsConflict(message string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message}
}

// ivsTags validates a tag map: no aws: prefix in any letter case and no
// control characters in a key or value.
func ivsTags(value any) (map[string]string, error) {
	tags := map[string]string{}
	given, _ := value.(map[string]any)
	for key, item := range given {
		text, _ := item.(string)
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, ivsInvalid("Tag keys starting with aws: are reserved for AWS.")
		}
		if ivsControl(key) || ivsControl(text) {
			return nil, ivsInvalid("Tags must not contain control characters.")
		}
		tags[key] = text
	}
	return tags, nil
}

func ivsControl(text string) bool {
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ivsReservedTags is the Check of the generic IVS creates.
func ivsReservedTags(input map[string]any) error {
	_, err := ivsTags(input["tags"])
	return err
}

// ivsStored reads a row of this Region by its ARN, the documented identifier.
func (q *request) ivsStored(db querier, kind, arn string) (row, bool, error) {
	r, err := findARN(db, "ivs", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	return r, r.Kind == kind && r.Region == q.region, nil
}

// ivsChannelSettings applies the documented defaults and cross-member rules to
// the settings of a new channel (previous nil) or an updated one.
func (q *request) ivsChannelSettings(previous map[string]any) (map[string]any, error) {
	doc := map[string]any{"name": "", "type": "STANDARD", "latencyMode": "LOW", "authorized": false, "insecureIngest": false,
		"recordingConfigurationArn": "", "playbackRestrictionPolicyArn": "", "preset": "", "containerFormat": "TS"}
	for key, value := range previous {
		doc[key] = value
	}
	for _, key := range []string{"name", "type", "latencyMode", "authorized", "insecureIngest", "recordingConfigurationArn",
		"playbackRestrictionPolicyArn", "preset", "containerFormat", "multitrackInputConfiguration"} {
		if value, ok := q.input[key]; ok {
			doc[key] = value
		}
	}
	advanced := doc["type"] == "ADVANCED_SD" || doc["type"] == "ADVANCED_HD"
	_, presetGiven := q.input["preset"]
	switch {
	case !advanced && doc["preset"] != "":
		if presetGiven {
			return nil, ivsInvalid("preset is selectable only for ADVANCED_HD and ADVANCED_SD channel types.")
		}
		doc["preset"] = ""
	case advanced && doc["preset"] == "":
		doc["preset"] = "HIGHER_BANDWIDTH_DELIVERY"
	}
	if multitrack, ok := doc["multitrackInputConfiguration"].(map[string]any); ok && multitrack["enabled"] == true {
		if doc["type"] != "STANDARD" {
			return nil, ivsInvalid("multitrackInputConfiguration can be enabled only for STANDARD channels.")
		}
		if multitrack["policy"] == nil || multitrack["maximumResolution"] == nil {
			return nil, ivsInvalid("policy and maximumResolution are required when multitrack input is enabled.")
		}
		if doc["containerFormat"] != "FRAGMENTED_MP4" {
			return nil, ivsInvalid("containerFormat must be FRAGMENTED_MP4 when multitrack input is enabled.")
		}
	}
	return doc, nil
}

// ivsReferences checks inside the write transaction that the recording
// configuration and playback restriction policy a channel names exist in
// this Region, so a concurrent delete cannot leave a dangling reference.
func (q *request) ivsReferences(tx *sql.Tx, doc map[string]any) error {
	for member, kind := range map[string]string{"recordingConfigurationArn": "recordingConfiguration", "playbackRestrictionPolicyArn": "playbackRestrictionPolicy"} {
		arn, _ := doc[member].(string)
		if arn == "" {
			continue
		}
		if _, found, err := q.ivsStored(tx, kind, arn); err != nil {
			return err
		} else if !found {
			return ivsNotFound(arn)
		}
	}
	return nil
}

func (q *request) ivsChannelView(r row) map[string]any {
	out := map[string]any{"arn": r.ARN}
	for key, value := range r.Document {
		out[key] = value
	}
	tags := map[string]any{}
	for k, v := range r.Tags {
		tags[k] = v
	}
	out["tags"] = tags
	return out
}

func (q *request) ivsKeyView(r row) map[string]any {
	tags := map[string]any{}
	for k, v := range r.Tags {
		tags[k] = v
	}
	return map[string]any{"arn": r.ARN, "channelArn": r.Document["channelArn"], "value": r.Document["value"], "tags": tags}
}

func (q *request) ivsOutput(value map[string]any) map[string]any {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, value, 0)
	projected, _ := out.(map[string]any)
	return projected
}

// ivsNewKey builds a stream key row for a channel. The value is a random
// secret of the simulator's own form "sk_<region>_<36 characters>".
func (q *request) ivsNewKey(channel row) (row, error) {
	id, err := ivsRandom(12)
	if err != nil {
		return row{}, err
	}
	secret, err := ivsRandom(36)
	if err != nil {
		return row{}, err
	}
	arn := q.ivsARN("stream-key", id)
	return row{Service: "ivs", Region: q.region, Kind: "streamKey", Parent: channel.ID, ID: id, Name: id, ARN: arn,
		Document: map[string]any{"channelArn": channel.ARN, "value": "sk_" + q.region + "_" + secret}, Tags: map[string]string{}}, nil
}

func ivsCreateChannel(q *request) (map[string]any, error) {
	tags, err := ivsTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	doc, err := q.ivsChannelSettings(nil)
	if err != nil {
		return nil, err
	}
	id, err := ivsRandom(12)
	if err != nil {
		return nil, err
	}
	channel := row{Service: "ivs", Region: q.region, Kind: "channel", ID: id, ARN: q.ivsARN("channel", id), Document: doc, Tags: tags}
	channel.Name, _ = doc["name"].(string)
	key, err := q.ivsNewKey(channel)
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists the channel and stream-key
	// resources for CreateChannel, and ivs:TagResource when tags are given.
	for _, arn := range []string{channel.ARN, key.ARN} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("ivs:TagResource", channel.ARN); err != nil {
			return nil, err
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.ivsReferences(tx, doc); err != nil {
			return err
		}
		if n, err := countKind(tx, "ivs", q.region, "channel", ""); err != nil {
			return err
		} else if n >= ivsChannelsPerRegion {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A Region holds at most %d channels.", ivsChannelsPerRegion)}
		}
		for _, r := range []*row{&channel, &key} {
			if r.Seq, err = nextSeq(tx); err != nil {
				return err
			}
			if err := insertRow(tx, *r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"channel": q.ivsChannelView(channel), "streamKey": q.ivsKeyView(key)}), nil
}

// ivsChannelTarget authorizes the channel the request names, then reads it.
func (q *request) ivsChannelTarget(member string) (row, error) {
	arn, _ := q.input[member].(string)
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	r, found, err := q.ivsStored(q.e.store.db, "channel", arn)
	if err != nil {
		return row{}, err
	}
	if !found {
		return row{}, ivsNotFound(arn)
	}
	return r, nil
}

func ivsGetChannel(q *request) (map[string]any, error) {
	r, err := q.ivsChannelTarget("arn")
	if err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"channel": q.ivsChannelView(r)}), nil
}

func ivsUpdateChannel(q *request) (map[string]any, error) {
	r, err := q.ivsChannelTarget("arn")
	if err != nil {
		return nil, err
	}
	doc, err := q.ivsChannelSettings(r.Document)
	if err != nil {
		return nil, err
	}
	r.Document = doc
	r.Name, _ = doc["name"].(string)
	// No channel is ever live, so the documented live-channel conflict never applies.
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.ivsReferences(tx, doc); err != nil {
			return err
		}
		return ivsUpdateNamed(tx, r)
	}); err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"channel": q.ivsChannelView(r)}), nil
}

// ivsUpdateNamed writes a row whose name may change, guarded by generation.
func ivsUpdateNamed(tx *sql.Tx, r row) error {
	document, tags, err := encodeRow(r)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_catalog_resources SET name=?, document=?, tags=?, generation=generation+1 WHERE service=? AND arn=? AND seq=? AND generation=?",
		r.Name, document, tags, r.Service, r.ARN, r.Seq, r.Generation))
}

func ivsDeleteChannel(q *request) (map[string]any, error) {
	r, err := q.ivsChannelTarget("arn")
	if err != nil {
		return nil, err
	}
	keys, err := list(q.e.store.db, "ivs", q.region, "streamKey", r.ID)
	if err != nil {
		return nil, err
	}
	// DeleteChannel also deletes the channel's stream keys; the reference
	// lists the stream-key resource for it.
	for _, key := range keys {
		if err := q.authorize(key.ARN); err != nil {
			return nil, err
		}
	}
	if err := q.commit(func(tx *sql.Tx) error {
		current, err := list(tx, "ivs", q.region, "streamKey", r.ID)
		if err != nil {
			return err
		}
		authorized := map[string]int64{}
		for _, key := range keys {
			authorized[key.ARN] = key.Seq
		}
		for _, key := range current {
			if seq, ok := authorized[key.ARN]; !ok || seq != key.Seq {
				return ivsConflict("The channel's stream keys changed during deletion; retry.")
			}
		}
		for _, key := range current {
			if err := deleteRow(tx, key); err != nil {
				return err
			}
		}
		return deleteRow(tx, r)
	}); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// ivsBatchArns removes repeated ARNs; the official model bounds arns to 1-50.
func ivsBatchArns(input map[string]any) ([]string, error) {
	items, _ := input["arns"].([]any)
	out := []string{}
	seen := map[string]bool{}
	for _, item := range items {
		arn, _ := item.(string)
		if !seen[arn] {
			seen[arn] = true
			out = append(out, arn)
		}
	}
	return out, nil
}

func ivsBatchGet(q *request, kind, member string, view func(row) map[string]any) (map[string]any, error) {
	arns, err := ivsBatchArns(q.input)
	if err != nil {
		return nil, err
	}
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	found, failures := []any{}, []any{}
	for _, arn := range arns {
		r, ok, err := q.ivsStored(q.e.store.db, kind, arn)
		if err != nil {
			return nil, err
		}
		if !ok {
			failures = append(failures, map[string]any{"arn": arn, "code": "ResourceNotFoundException", "message": "Request references a resource which does not exist."})
			continue
		}
		found = append(found, view(r))
	}
	return q.ivsOutput(map[string]any{member: found, "errors": failures}), nil
}

func ivsBatchGetChannel(q *request) (map[string]any, error) {
	return ivsBatchGet(q, "channel", "channels", func(r row) map[string]any { return q.ivsChannelView(r) })
}

func ivsBatchGetStreamKey(q *request) (map[string]any, error) {
	return ivsBatchGet(q, "streamKey", "streamKeys", q.ivsKeyView)
}

// ivsPage validates maxResults and nextToken and returns the page size and
// the sequence the page continues after. Tokens bind the operation, Region
// and filters.
func (q *request) ivsPage(fallback int, scope string) (int, int64, error) {
	limit := fallback
	if value, ok := q.input["maxResults"].(int64); ok {
		limit = int(value) // The official model bounds maxResults.
	}
	token, ok := q.input["nextToken"].(string)
	if !ok || token == "" {
		return limit, 0, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, 0, ivsInvalid("The nextToken is not valid for this request.")
	}
	return limit, after, nil
}

func ivsPaged(q *request, rows []row, keep func(row) bool, limit int, after int64, scope string) ([]row, string) {
	page, next := []row{}, ""
	for _, r := range rows {
		if r.Seq <= after || !keep(r) {
			continue
		}
		if len(page) == limit {
			next = pageToken(q.op.Name, q.region, scope, page[len(page)-1].Seq)
			break
		}
		page = append(page, r)
	}
	return page, next
}

func ivsListChannels(q *request) (map[string]any, error) {
	filters := 0
	for _, key := range []string{"filterByName", "filterByRecordingConfigurationArn", "filterByPlaybackRestrictionPolicyArn"} {
		if _, ok := q.input[key]; ok {
			filters++
		}
	}
	if filters > 1 {
		return nil, ivsConflict("Filters are mutually exclusive and cannot be used together.")
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := q.ivsPage(100, scope)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "ivs", q.region, "channel", "")
	if err != nil {
		return nil, err
	}
	name, byName := q.input["filterByName"].(string)
	recording, byRecording := q.input["filterByRecordingConfigurationArn"].(string)
	policy, byPolicy := q.input["filterByPlaybackRestrictionPolicyArn"].(string)
	page, next := ivsPaged(q, rows, func(r row) bool {
		return (!byName || r.Document["name"] == name) && (!byRecording || r.Document["recordingConfigurationArn"] == recording) &&
			(!byPolicy || r.Document["playbackRestrictionPolicyArn"] == policy)
	}, limit, after, scope)
	items := []any{}
	for _, r := range page {
		items = append(items, q.ivsChannelView(r))
	}
	out := map[string]any{"channels": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.ivsOutput(out), nil
}

func ivsCreateStreamKey(q *request) (map[string]any, error) {
	tags, err := ivsTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	channelARN, _ := q.input["channelArn"].(string)
	id := strings.TrimPrefix(channelARN, q.ivsARN("channel", ""))
	key, err := q.ivsNewKey(row{ID: id, ARN: channelARN})
	if err != nil {
		return nil, err
	}
	key.Tags = tags
	if err := q.authorize(key.ARN); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("ivs:TagResource", key.ARN); err != nil {
			return nil, err
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		channel, found, err := q.ivsStored(tx, "channel", channelARN)
		if err != nil {
			return err
		}
		if !found {
			return ivsNotFound(channelARN)
		}
		key.Parent = channel.ID
		if n, err := countKind(tx, "ivs", q.region, "streamKey", channel.ID); err != nil {
			return err
		} else if n >= ivsKeysPerChannel {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "A channel has at most 1 stream key; delete it with DeleteStreamKey first."}
		}
		if key.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, key)
	})
	if err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"streamKey": q.ivsKeyView(key)}), nil
}

func (q *request) ivsKeyTarget() (row, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	r, found, err := q.ivsStored(q.e.store.db, "streamKey", arn)
	if err != nil {
		return row{}, err
	}
	if !found {
		return row{}, ivsNotFound(arn)
	}
	return r, nil
}

func ivsGetStreamKey(q *request) (map[string]any, error) {
	r, err := q.ivsKeyTarget()
	if err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"streamKey": q.ivsKeyView(r)}), nil
}

func ivsDeleteStreamKey(q *request) (map[string]any, error) {
	r, err := q.ivsKeyTarget()
	if err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error { return deleteRow(tx, r) }); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func ivsListStreamKeys(q *request) (map[string]any, error) {
	scope := fingerprint(q.input, "nextToken", "maxResults")
	limit, after, err := q.ivsPage(1, scope)
	if err != nil {
		return nil, err
	}
	channel, err := q.ivsChannelTarget("channelArn")
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "ivs", q.region, "streamKey", channel.ID)
	if err != nil {
		return nil, err
	}
	// A channel holds at most one stream key, so a page never continues.
	page, _ := ivsPaged(q, rows, func(row) bool { return true }, limit, after, scope)
	items := []any{}
	for _, r := range page {
		items = append(items, q.ivsKeyView(r))
	}
	return q.ivsOutput(map[string]any{"streamKeys": items}), nil
}

// ivsOffline answers the stream operations of an existing channel: no
// ingest server exists, so the channel never broadcasts.
func ivsOffline(q *request) (map[string]any, error) {
	if q.op.Name == "PutMetadata" {
		if metadata, _ := q.input["metadata"].(string); len(metadata) > ivsMetadataMax {
			return nil, ivsInvalid("metadata is limited to 1 KB per request.")
		}
	}
	if _, err := q.ivsChannelTarget("channelArn"); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "ListStreamSessions":
		if _, _, err := q.ivsPage(100, fingerprint(q.input, "nextToken", "maxResults")); err != nil {
			return nil, err
		}
		return q.ivsOutput(map[string]any{"streamSessions": []any{}}), nil
	case "GetStreamSession":
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The channel has no stream session: the simulator has no ingest server."}
	}
	return nil, &fault{kind: "notfound", code: "ChannelNotBroadcasting", message: "The stream is offline for the given channel ARN: the simulator has no ingest server."}
}

func ivsListStreams(q *request) (map[string]any, error) {
	if _, _, err := q.ivsPage(100, fingerprint(q.input, "nextToken", "maxResults")); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return q.ivsOutput(map[string]any{"streams": []any{}}), nil
}

// ivsReferencedBy refuses deleting a recording configuration or playback
// restriction policy that a channel of the Region names (ConflictException).
func ivsReferencedBy(member string) func(*request, querier, row) error {
	return func(q *request, db querier, r row) error {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service='ivs' AND region=? AND kind='channel'
AND json_extract(document,'$.`+member+`')=?`, r.Region, r.ARN).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ivsConflict("A channel references this resource; set the channel's " + member + " to an empty string first.")
		}
		return nil
	}
}
