package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func ivsHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, ivs, ivsChat, ivsRealtime)
	h.now = h.now.Add(321 * time.Millisecond)
	return h
}

func ivsCall(h *harness, op string, input map[string]any) reply {
	if input == nil {
		input = map[string]any{}
	}
	return h.rest("ivs", "POST", "/"+op, input)
}

func ivsChannel(t *testing.T, h *harness, input map[string]any) (map[string]any, map[string]any) {
	t.Helper()
	r := ivsCall(h, "CreateChannel", input)
	expect(t, r, 200, "")
	return r.body["channel"].(map[string]any), r.body["streamKey"].(map[string]any)
}

// ivsSnapshot is every stored IVS row with document, tags and generation.
func ivsSnapshot(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT kind, arn, name, document, tags, generation FROM aws_catalog_resources WHERE service='ivs' ORDER BY arn")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var kind, arn, name, document, tags string
		var generation int64
		if err := rows.Scan(&kind, &arn, &name, &document, &tags, &generation); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s|%s|%s|%s|%s|%d\n", kind, arn, name, document, tags, generation)
	}
	return b.String()
}

var ivsKeyValue = regexp.MustCompile(`^sk_us-east-1_[A-Za-z0-9]{36}$`)

func TestIVSCreateChannelAppliesDocumentedDefaultsAndReturnsItsKey(t *testing.T) {
	h := ivsHarness(t)
	channel, key := ivsChannel(t, h, map[string]any{"name": "live-1", "tags": map[string]any{"team": "a"}})
	arn := str(channel["arn"])
	if !regexp.MustCompile(`^arn:aws:ivs:us-east-1:000000000000:channel/[A-Za-z0-9]{12}$`).MatchString(arn) {
		t.Fatalf("channel ARN %s", arn)
	}
	want := map[string]any{"name": "live-1", "type": "STANDARD", "latencyMode": "LOW", "authorized": false, "insecureIngest": false,
		"recordingConfigurationArn": "", "playbackRestrictionPolicyArn": "", "preset": "", "containerFormat": "TS"}
	for k, v := range want {
		if channel[k] != v {
			t.Fatalf("%s: want %v, got %v in %v", k, v, channel[k], channel)
		}
	}
	for _, absent := range []string{"ingestEndpoint", "playbackUrl", "srt"} {
		if _, ok := channel[absent]; ok {
			t.Fatalf("%s must not be reported: %v", absent, channel)
		}
	}
	if channel["tags"].(map[string]any)["team"] != "a" || key["channelArn"] != arn || !ivsKeyValue.MatchString(str(key["value"])) ||
		!strings.HasPrefix(str(key["arn"]), "arn:aws:ivs:us-east-1:000000000000:stream-key/") {
		t.Fatalf("channel %v key %v", channel, key)
	}
	advanced, _ := ivsChannel(t, h, map[string]any{"type": "ADVANCED_HD"})
	if advanced["preset"] != "HIGHER_BANDWIDTH_DELIVERY" {
		t.Fatalf("ADVANCED preset default: %v", advanced)
	}
	chosen, _ := ivsChannel(t, h, map[string]any{"type": "ADVANCED_SD", "preset": "CONSTRAINED_BANDWIDTH_DELIVERY", "latencyMode": "NORMAL", "authorized": true, "insecureIngest": true})
	if chosen["preset"] != "CONSTRAINED_BANDWIDTH_DELIVERY" || chosen["latencyMode"] != "NORMAL" || chosen["authorized"] != true || chosen["insecureIngest"] != true {
		t.Fatalf("given members are kept: %v", chosen)
	}
	multi, _ := ivsChannel(t, h, map[string]any{"containerFormat": "FRAGMENTED_MP4", "multitrackInputConfiguration": map[string]any{"enabled": true, "policy": "ALLOW", "maximumResolution": "HD"}})
	if multi["multitrackInputConfiguration"].(map[string]any)["policy"] != "ALLOW" {
		t.Fatalf("multitrack: %v", multi)
	}
	// The key is readable again, with its value, until it is deleted.
	got := ivsCall(h, "GetStreamKey", map[string]any{"arn": key["arn"]})
	expect(t, got, 200, "")
	if got.body["streamKey"].(map[string]any)["value"] != key["value"] {
		t.Fatalf("GetStreamKey value: %s", got.raw)
	}
	// Survives a restart.
	restarted, err := New(h.db, h.engine.cfg, []*Service{ivs, ivsChat, ivsRealtime})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if r := ivsCall(h, "GetChannel", map[string]any{"arn": arn}); r.status != 200 || r.body["channel"].(map[string]any)["name"] != "live-1" {
		t.Fatalf("after restart: %s", r.raw)
	}
}

func TestIVSChannelRefusalsWriteNothing(t *testing.T) {
	h := ivsHarness(t)
	recording := ivsCall(h, "CreateRecordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "rec-bucket"}}})
	expect(t, recording, 200, "")
	before := ivsSnapshot(t, h)
	cases := []struct {
		in     map[string]any
		status int
		code   string
	}{
		{map[string]any{"preset": "HIGHER_BANDWIDTH_DELIVERY"}, 400, "ValidationException"},
		{map[string]any{"type": "BASIC", "preset": "CONSTRAINED_BANDWIDTH_DELIVERY"}, 400, "ValidationException"},
		{map[string]any{"type": "BASIC", "containerFormat": "FRAGMENTED_MP4", "multitrackInputConfiguration": map[string]any{"enabled": true, "policy": "ALLOW", "maximumResolution": "HD"}}, 400, "ValidationException"},
		{map[string]any{"containerFormat": "FRAGMENTED_MP4", "multitrackInputConfiguration": map[string]any{"enabled": true, "maximumResolution": "HD"}}, 400, "ValidationException"},
		{map[string]any{"containerFormat": "FRAGMENTED_MP4", "multitrackInputConfiguration": map[string]any{"enabled": true, "policy": "ALLOW"}}, 400, "ValidationException"},
		{map[string]any{"multitrackInputConfiguration": map[string]any{"enabled": true, "policy": "ALLOW", "maximumResolution": "HD"}}, 400, "ValidationException"},
		{map[string]any{"tags": map[string]any{"aws:team": "a"}}, 400, "ValidationException"},
		{map[string]any{"tags": map[string]any{"AWS:team": "a"}}, 400, "ValidationException"},
		{map[string]any{"tags": map[string]any{"team": "a\x00b"}}, 400, "ValidationException"},
		{map[string]any{"tags": map[string]any{"te\x01am": "a"}}, 400, "ValidationException"},
		{map[string]any{"name": "has space"}, 400, "ValidationException"},
		{map[string]any{"recordingConfigurationArn": "arn:aws:ivs:us-east-1:000000000000:recording-configuration/missing"}, 404, "ResourceNotFoundException"},
		{map[string]any{"recordingConfigurationArn": strings.Replace(str(recording.body["recordingConfiguration"].(map[string]any)["arn"]), "us-east-1", "ap-northeast-1", 1)}, 404, "ResourceNotFoundException"},
		{map[string]any{"playbackRestrictionPolicyArn": "arn:aws:ivs:us-east-1:000000000000:playback-restriction-policy/missing"}, 404, "ResourceNotFoundException"},
	}
	for i, c := range cases {
		r := ivsCall(h, "CreateChannel", c.in)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("case %d %v: want %d %s, got %d %s", i, c.in, c.status, c.code, r.status, r.raw)
		}
	}
	// A multitrack configuration that is not enabled is stored on any channel type.
	ivsChannel(t, h, map[string]any{"type": "BASIC", "multitrackInputConfiguration": map[string]any{"enabled": false}})
	h.db.Exec("DELETE FROM aws_catalog_resources WHERE service='ivs' AND kind IN ('channel','streamKey')")
	if after := ivsSnapshot(t, h); after != before {
		t.Fatalf("refused CreateChannel wrote rows:\n%s", after)
	}
}

func TestIVSChannelReferencesBlockDeletionAndUpdateReplacesMembers(t *testing.T) {
	h := ivsHarness(t)
	rec := str(ivsCall(h, "CreateRecordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "rec-bucket"}}}).body["recordingConfiguration"].(map[string]any)["arn"])
	pol := str(ivsCall(h, "CreatePlaybackRestrictionPolicy", map[string]any{"allowedCountries": []any{"JP"}}).body["playbackRestrictionPolicy"].(map[string]any)["arn"])
	channel, _ := ivsChannel(t, h, map[string]any{"name": "a", "recordingConfigurationArn": rec, "playbackRestrictionPolicyArn": pol})
	arn := str(channel["arn"])
	expect(t, ivsCall(h, "DeleteRecordingConfiguration", map[string]any{"arn": rec}), 409, "ConflictException")
	expect(t, ivsCall(h, "DeletePlaybackRestrictionPolicy", map[string]any{"arn": pol}), 409, "ConflictException")
	u := ivsCall(h, "UpdateChannel", map[string]any{"arn": arn, "recordingConfigurationArn": "", "name": "b", "type": "ADVANCED_SD"})
	expect(t, u, 200, "")
	got := u.body["channel"].(map[string]any)
	if got["name"] != "b" || got["recordingConfigurationArn"] != "" || got["playbackRestrictionPolicyArn"] != pol || got["preset"] != "HIGHER_BANDWIDTH_DELIVERY" {
		t.Fatalf("update replaces only the supplied members: %v", got)
	}
	u = ivsCall(h, "UpdateChannel", map[string]any{"arn": arn, "type": "STANDARD"})
	if u.body["channel"].(map[string]any)["preset"] != "" {
		t.Fatalf("leaving ADVANCED clears the preset: %s", u.raw)
	}
	expect(t, ivsCall(h, "UpdateChannel", map[string]any{"arn": arn, "preset": "HIGHER_BANDWIDTH_DELIVERY"}), 400, "ValidationException")
	expect(t, ivsCall(h, "UpdateChannel", map[string]any{"arn": arn, "recordingConfigurationArn": "arn:aws:ivs:us-east-1:000000000000:recording-configuration/gone"}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "UpdateChannel", map[string]any{"arn": arn, "name": "a\x00"}), 400, "ValidationException") // the model pattern refuses it
	expect(t, ivsCall(h, "UpdateChannel", map[string]any{"arn": arn + "x", "name": "c"}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "DeleteRecordingConfiguration", map[string]any{"arn": rec}), 204, "")
	if r := ivsCall(h, "ListChannels", map[string]any{"filterByName": "b"}); len(r.body["channels"].([]any)) != 1 {
		t.Fatalf("name filter after update: %s", r.raw)
	}
	expect(t, ivsCall(h, "DeleteChannel", map[string]any{"arn": arn}), 204, "")
	expect(t, ivsCall(h, "DeletePlaybackRestrictionPolicy", map[string]any{"arn": pol}), 204, "")
	expect(t, ivsCall(h, "DeleteChannel", map[string]any{"arn": arn}), 404, "ResourceNotFoundException")
	var n int
	h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='ivs'").Scan(&n)
	if n != 0 {
		t.Fatalf("DeleteChannel removes the channel and its stream key: %d rows left", n)
	}
}

func TestIVSStreamKeyLimitAndLifecycle(t *testing.T) {
	h := ivsHarness(t)
	channel, key := ivsChannel(t, h, nil)
	arn := str(channel["arn"])
	expect(t, ivsCall(h, "CreateStreamKey", map[string]any{"channelArn": arn}), 402, "ServiceQuotaExceededException")
	expect(t, ivsCall(h, "DeleteStreamKey", map[string]any{"arn": key["arn"]}), 204, "")
	expect(t, ivsCall(h, "GetStreamKey", map[string]any{"arn": key["arn"]}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "DeleteStreamKey", map[string]any{"arn": key["arn"]}), 404, "ResourceNotFoundException")
	if r := ivsCall(h, "ListStreamKeys", map[string]any{"channelArn": arn}); len(r.body["streamKeys"].([]any)) != 0 {
		t.Fatalf("no key after delete: %s", r.raw)
	}
	created := ivsCall(h, "CreateStreamKey", map[string]any{"channelArn": arn, "tags": map[string]any{"k": "v"}})
	expect(t, created, 200, "")
	newKey := created.body["streamKey"].(map[string]any)
	if newKey["value"] == key["value"] || !ivsKeyValue.MatchString(str(newKey["value"])) || newKey["tags"].(map[string]any)["k"] != "v" {
		t.Fatalf("a new key has a new value: %v", newKey)
	}
	l := ivsCall(h, "ListStreamKeys", map[string]any{"channelArn": arn})
	items := l.body["streamKeys"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["value"] != nil {
		t.Fatalf("summaries carry no value: %s", l.raw)
	}
	expect(t, ivsCall(h, "CreateStreamKey", map[string]any{"channelArn": arn + "x"}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "CreateStreamKey", map[string]any{"channelArn": arn, "tags": map[string]any{"aws:k": "v"}}), 400, "ValidationException")
	expect(t, ivsCall(h, "ListStreamKeys", map[string]any{"channelArn": arn + "x"}), 404, "ResourceNotFoundException")
	b := ivsCall(h, "BatchGetStreamKey", map[string]any{"arns": []any{newKey["arn"], newKey["arn"], key["arn"]}})
	expect(t, b, 200, "")
	if len(b.body["streamKeys"].([]any)) != 1 || b.body["errors"].([]any)[0].(map[string]any)["code"] != "ResourceNotFoundException" {
		t.Fatalf("batch: %s", b.raw)
	}
}

func TestIVSStreamsAreOfflineWithoutAnIngestServer(t *testing.T) {
	h := ivsHarness(t)
	channel, _ := ivsChannel(t, h, nil)
	arn := str(channel["arn"])
	missing := arn + "x"
	for _, op := range []string{"GetStream", "StopStream"} {
		expect(t, ivsCall(h, op, map[string]any{"channelArn": arn}), 404, "ChannelNotBroadcasting")
		expect(t, ivsCall(h, op, map[string]any{"channelArn": missing}), 404, "ResourceNotFoundException")
	}
	expect(t, ivsCall(h, "PutMetadata", map[string]any{"channelArn": arn, "metadata": "hello"}), 404, "ChannelNotBroadcasting")
	expect(t, ivsCall(h, "PutMetadata", map[string]any{"channelArn": arn, "metadata": strings.Repeat("x", 1025)}), 400, "ValidationException")
	expect(t, ivsCall(h, "PutMetadata", map[string]any{"channelArn": arn, "metadata": strings.Repeat("x", 1024)}), 404, "ChannelNotBroadcasting")
	expect(t, ivsCall(h, "PutMetadata", map[string]any{"channelArn": missing, "metadata": "x"}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "GetStreamSession", map[string]any{"channelArn": arn}), 404, "ResourceNotFoundException")
	r := ivsCall(h, "ListStreamSessions", map[string]any{"channelArn": arn})
	expect(t, r, 200, "")
	if len(r.body["streamSessions"].([]any)) != 0 {
		t.Fatalf("no sessions: %s", r.raw)
	}
	expect(t, ivsCall(h, "ListStreamSessions", map[string]any{"channelArn": missing}), 404, "ResourceNotFoundException")
	expect(t, ivsCall(h, "ListStreamSessions", map[string]any{"channelArn": arn, "nextToken": "bogus"}), 400, "ValidationException")
	r = ivsCall(h, "ListStreams", map[string]any{"filterBy": map[string]any{"health": "HEALTHY"}})
	expect(t, r, 200, "")
	if len(r.body["streams"].([]any)) != 0 {
		t.Fatalf("no streams: %s", r.raw)
	}
	expect(t, ivsCall(h, "ListStreams", map[string]any{"nextToken": "bogus"}), 400, "ValidationException")
	expect(t, ivsCall(h, "ListStreams", map[string]any{"maxResults": 101}), 400, "ValidationException")
}

func TestIVSListChannelsFiltersAndPages(t *testing.T) {
	h := ivsHarness(t)
	rec := str(ivsCall(h, "CreateRecordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "rec-bucket"}}}).body["recordingConfiguration"].(map[string]any)["arn"])
	pol := str(ivsCall(h, "CreatePlaybackRestrictionPolicy", map[string]any{}).body["playbackRestrictionPolicy"].(map[string]any)["arn"])
	ivsChannel(t, h, map[string]any{"name": "x", "recordingConfigurationArn": rec})
	ivsChannel(t, h, map[string]any{"name": "x", "playbackRestrictionPolicyArn": pol})
	ivsChannel(t, h, map[string]any{"name": "y"})
	count := func(in map[string]any) int {
		r := ivsCall(h, "ListChannels", in)
		expect(t, r, 200, "")
		return len(r.body["channels"].([]any))
	}
	if count(map[string]any{}) != 3 || count(map[string]any{"filterByName": "x"}) != 2 || count(map[string]any{"filterByRecordingConfigurationArn": rec}) != 1 ||
		count(map[string]any{"filterByPlaybackRestrictionPolicyArn": pol}) != 1 || count(map[string]any{"filterByName": "z"}) != 0 {
		t.Fatal("filters")
	}
	expect(t, ivsCall(h, "ListChannels", map[string]any{"filterByName": "x", "filterByRecordingConfigurationArn": rec}), 409, "ConflictException")
	expect(t, ivsCall(h, "ListChannels", map[string]any{"filterByName": "x", "filterByPlaybackRestrictionPolicyArn": pol}), 409, "ConflictException")
	seen, in := []string{}, map[string]any{"maxResults": 1}
	for i := 0; i < 5; i++ {
		r := ivsCall(h, "ListChannels", in)
		expect(t, r, 200, "")
		for _, c := range r.body["channels"].([]any) {
			summary := c.(map[string]any)
			if _, ok := summary["preset"]; !ok {
				t.Fatalf("summary keeps preset: %v", summary)
			}
			seen = append(seen, str(summary["arn"]))
		}
		next, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		in = map[string]any{"maxResults": 1, "nextToken": next}
	}
	if len(seen) != 3 {
		t.Fatalf("paging twice reaches every channel once: %v", seen)
	}
	first := ivsCall(h, "ListChannels", map[string]any{"maxResults": 1})
	expect(t, ivsCall(h, "ListChannels", map[string]any{"filterByName": "x", "nextToken": first.body["nextToken"]}), 400, "ValidationException")
	expect(t, ivsCall(h, "ListChannels", map[string]any{"nextToken": "0000"}), 400, "ValidationException")
	b := ivsCall(h, "BatchGetChannel", map[string]any{"arns": []any{seen[0], seen[1], "arn:aws:ivs:us-east-1:000000000000:channel/missing"}})
	expect(t, b, 200, "")
	if len(b.body["channels"].([]any)) != 2 || len(b.body["errors"].([]any)) != 1 {
		t.Fatalf("batch: %s", b.raw)
	}
	many := []any{}
	for i := 0; i < 51; i++ {
		many = append(many, fmt.Sprintf("arn:aws:ivs:us-east-1:000000000000:channel/c%d", i))
	}
	expect(t, ivsCall(h, "BatchGetChannel", map[string]any{"arns": many}), 400, "ValidationException")
	expect(t, ivsCall(h, "BatchGetChannel", map[string]any{"arns": []any{}}), 400, "ValidationException")
}

func TestIVSDocumentedQuotas(t *testing.T) {
	h := ivsHarness(t)
	for i := 0; i < 3; i++ {
		expect(t, ivsCall(h, "CreatePlaybackRestrictionPolicy", map[string]any{}), 200, "")
	}
	expect(t, ivsCall(h, "CreatePlaybackRestrictionPolicy", map[string]any{}), 402, "ServiceQuotaExceededException")
	expect(t, ivsCall(h, "CreatePlaybackRestrictionPolicy", map[string]any{"tags": map[string]any{"aws:x": "y"}}), 400, "ValidationException")
	expect(t, ivsCall(h, "CreateRecordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "rec-bucket"}}, "tags": map[string]any{"Aws:x": "y"}}), 400, "ValidationException")
	// Fill the Region to 5,000 channels.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("q%011d", i)
		if _, err := tx.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
VALUES('ivs','us-east-1','channel','',?,'',?,'{}','{}',?,1)`, id, "arn:aws:ivs:us-east-1:000000000000:channel/"+id, 100000+i); err != nil {
			t.Fatal(err)
		}
	}
	tx.Commit()
	before := ivsSnapshot(t, h)
	expect(t, ivsCall(h, "CreateChannel", map[string]any{}), 402, "ServiceQuotaExceededException")
	if ivsSnapshot(t, h) != before {
		t.Fatal("a refused CreateChannel wrote rows")
	}
}

func TestIVSAuthorizationPrecedesLookup(t *testing.T) {
	h := ivsHarness(t)
	channel, key := ivsChannel(t, h, map[string]any{"tags": map[string]any{"k": "v"}})
	arn, keyARN := str(channel["arn"]), str(key["arn"])
	before := ivsSnapshot(t, h)
	cases := []struct {
		op   string
		in   map[string]any
		deny string
	}{
		{"CreateChannel", map[string]any{}, "ivs:CreateChannel"},
		{"CreateChannel", map[string]any{"tags": map[string]any{"k": "v"}}, "ivs:TagResource"},
		{"GetChannel", map[string]any{"arn": arn}, "ivs:GetChannel " + arn},
		{"GetChannel", map[string]any{"arn": arn + "x"}, "ivs:GetChannel"},
		{"UpdateChannel", map[string]any{"arn": arn, "name": "n"}, "ivs:UpdateChannel"},
		{"DeleteChannel", map[string]any{"arn": arn}, "ivs:DeleteChannel " + arn},
		{"DeleteChannel", map[string]any{"arn": arn}, "ivs:DeleteChannel " + keyARN},
		{"BatchGetChannel", map[string]any{"arns": []any{arn}}, "ivs:BatchGetChannel"},
		{"ListChannels", map[string]any{}, "ivs:ListChannels"},
		{"CreateStreamKey", map[string]any{"channelArn": arn}, "ivs:CreateStreamKey"},
		{"CreateStreamKey", map[string]any{"channelArn": arn, "tags": map[string]any{"k": "v"}}, "ivs:TagResource"},
		{"GetStreamKey", map[string]any{"arn": keyARN}, "ivs:GetStreamKey"},
		{"BatchGetStreamKey", map[string]any{"arns": []any{keyARN}}, "ivs:BatchGetStreamKey"},
		{"ListStreamKeys", map[string]any{"channelArn": arn}, "ivs:ListStreamKeys"},
		{"DeleteStreamKey", map[string]any{"arn": keyARN}, "ivs:DeleteStreamKey"},
		{"GetStream", map[string]any{"channelArn": arn + "x"}, "ivs:GetStream"},
		{"StopStream", map[string]any{"channelArn": arn}, "ivs:StopStream"},
		{"PutMetadata", map[string]any{"channelArn": arn, "metadata": "m"}, "ivs:PutMetadata"},
		{"GetStreamSession", map[string]any{"channelArn": arn}, "ivs:GetStreamSession"},
		{"ListStreamSessions", map[string]any{"channelArn": arn}, "ivs:ListStreamSessions"},
		{"ListStreams", map[string]any{}, "ivs:ListStreams"},
	}
	for _, c := range cases {
		h.policy.deny = map[string]bool{c.deny: true}
		r := ivsCall(h, c.op, c.in)
		if r.status != 403 || r.code() != "AccessDeniedException" {
			t.Fatalf("%s denied by %s: want 403 AccessDeniedException, got %s", c.op, c.deny, r.raw)
		}
		if ivsSnapshot(t, h) != before {
			t.Fatalf("%s denied changed rows", c.op)
		}
	}
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	ivsChannel(t, h, map[string]any{"tags": map[string]any{"k": "v"}})
	if len(h.policy.calls) != 3 || !strings.Contains(h.policy.calls[0], ":channel/") || !strings.Contains(h.policy.calls[1], "ivs:CreateChannel") ||
		!strings.Contains(h.policy.calls[1], ":stream-key/") || !strings.Contains(h.policy.calls[2], "ivs:TagResource") {
		t.Fatalf("CreateChannel authorizes the channel, the key and TagResource: %v", h.policy.calls)
	}
	h.policy.calls = nil
	ivsChannel(t, h, nil)
	if len(h.policy.calls) != 2 {
		t.Fatalf("without tags no TagResource: %v", h.policy.calls)
	}
}

func TestIVSChannelsAreRegional(t *testing.T) {
	h := ivsHarness(t)
	channel, key := ivsChannel(t, h, nil)
	b := h.binding("ivs")
	call := func(op string, in map[string]any) reply {
		data, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/"+op, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		sign(req, b.signingName(), "ap-northeast-1")
		return h.do(req)
	}
	expect(t, call("GetChannel", map[string]any{"arn": channel["arn"]}), 404, "ResourceNotFoundException")
	expect(t, call("DeleteStreamKey", map[string]any{"arn": key["arn"]}), 404, "ResourceNotFoundException")
	expect(t, call("GetStream", map[string]any{"channelArn": channel["arn"]}), 404, "ResourceNotFoundException")
	if r := call("ListChannels", map[string]any{}); len(r.body["channels"].([]any)) != 0 {
		t.Fatalf("other Region lists nothing: %s", r.raw)
	}
	expect(t, ivsCall(h, "GetStreamKey", map[string]any{"arn": key["arn"]}), 200, "")
}

func TestIVSConcurrentKeyCreationKeepsOneKey(t *testing.T) {
	h := ivsHarness(t)
	channel, key := ivsChannel(t, h, nil)
	expect(t, ivsCall(h, "DeleteStreamKey", map[string]any{"arn": key["arn"]}), 204, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 32)
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			statuses <- ivsCall(h, "CreateStreamKey", map[string]any{"channelArn": channel["arn"]}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- ivsCall(h, "UpdateChannel", map[string]any{"arn": channel["arn"], "name": "n"}).status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s >= 500 {
			t.Fatalf("a concurrent request answered %d", s)
		}
	}
	if r := ivsCall(h, "ListStreamKeys", map[string]any{"channelArn": channel["arn"], "maxResults": 50}); len(r.body["streamKeys"].([]any)) != 1 {
		t.Fatalf("one stream key per channel: %s", r.raw)
	}
}

func TestIVSUnboundOperationsStay501(t *testing.T) {
	h := ivsHarness(t)
	for _, op := range []string{"ImportPlaybackKeyPair", "ListPlaybackKeyPairs", "StartViewerSessionRevocation", "BatchStartViewerSessionRevocation"} {
		expect(t, ivsCall(h, op, map[string]any{}), 501, "UnknownOperationException")
	}
}

// Unsigned first-party requests (Scalar) need X-Simulator-Service on the IVS
// paths, and the served reference marks the header required.
func TestIVSUnsignedRequestsNeedTheServiceHeader(t *testing.T) {
	h := ivsHarness(t)
	req := httptest.NewRequest("POST", "/ListChannels", strings.NewReader(`{}`))
	if h.engine.Owns(req) {
		t.Fatal("an unsigned request without the header must not be routed")
	}
	req = httptest.NewRequest("POST", "/ListChannels", strings.NewReader(`{}`))
	req.Header.Set("X-Simulator-Service", "ivs")
	req.Header.Set("Content-Type", "application/json")
	expect(t, h.do(req), 200, "")
	doc := h.binding("ivs").openAPI()
	op := doc["paths"].(map[string]any)["/ListChannels"].(map[string]any)["post"].(map[string]any)
	header := op["parameters"].([]any)[0].(map[string]any)
	if header["name"] != "X-Simulator-Service" || header["required"] != true {
		t.Fatalf("served reference must require the routing header: %v", header)
	}
}
