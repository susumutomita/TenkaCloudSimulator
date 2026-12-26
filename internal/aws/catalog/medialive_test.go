package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func (h *harness) liveIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "medialive", region)
	return h.do(req)
}

func (h *harness) live(method, path string, input any) reply {
	h.t.Helper()
	return h.liveIn("us-east-1", method, path, input)
}

func liveSources(n int) []any {
	out := []any{}
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{"url": fmt.Sprintf("s3ssl://media-bucket/clip-%d.mp4", i)})
	}
	return out
}

// liveInput creates a pull input and returns its ID.
func (h *harness) liveInput(name string, sources int) string {
	h.t.Helper()
	r := h.live("POST", "/prod/inputs", map[string]any{"name": name, "type": "MP4_FILE", "sources": liveSources(sources)})
	expect(h.t, r, 201, "")
	return str(member(h.t, r.body, "input")["id"])
}

func (h *harness) liveChannel(name, class string, attachments ...[2]string) reply {
	h.t.Helper()
	list := []any{}
	for _, a := range attachments {
		list = append(list, map[string]any{"inputId": a[0], "inputAttachmentName": a[1]})
	}
	return h.live("POST", "/prod/channels", map[string]any{"name": name, "channelClass": class, "inputAttachments": list})
}

func liveSchedule(name string, start, settings map[string]any) map[string]any {
	return map[string]any{"actionName": name, "scheduleActionStartSettings": start, "scheduleActionSettings": settings}
}

func fixedAt(text string) map[string]any {
	return map[string]any{"fixedModeScheduleActionStartSettings": map[string]any{"time": text}}
}

func followOf(name string) map[string]any {
	return map[string]any{"followModeScheduleActionStartSettings": map[string]any{"referenceActionName": name, "followPoint": "END"}}
}

func switchTo(attachment string) map[string]any {
	return map[string]any{"inputSwitchSettings": map[string]any{"inputAttachmentNameReference": attachment}}
}

func pause() map[string]any {
	return map[string]any{"pauseStateSettings": map[string]any{"pipelines": []any{map[string]any{"pipelineId": "PIPELINE_0"}}}}
}

func (h *harness) batch(channel string, creates []any, deletes []any) reply {
	h.t.Helper()
	body := map[string]any{}
	if creates != nil {
		body["creates"] = map[string]any{"scheduleActions": creates}
	}
	if deletes != nil {
		body["deletes"] = map[string]any{"actionNames": deletes}
	}
	return h.live("PUT", "/prod/channels/"+channel+"/schedule", body)
}

func scheduleNames(t *testing.T, h *harness, channel string) []string {
	t.Helper()
	r := h.live("GET", "/prod/channels/"+channel+"/schedule", nil)
	expect(t, r, 200, "")
	var names []string
	for _, item := range r.body["scheduleActions"].([]any) {
		names = append(names, str(item.(map[string]any)["actionName"]))
	}
	return names
}

func TestMediaLivePullInputsLifecycle(t *testing.T) {
	h := newHarness(t, mediaLive)
	created := h.live("POST", "/prod/inputs", map[string]any{"name": "studio", "type": "URL_PULL", "sources": liveSources(2), "tags": map[string]any{"team": "a"}, "requestId": "req-1"})
	expect(t, created, 201, "")
	input := member(t, created.body, "input")
	id := str(input["id"])
	if input["inputClass"] != "STANDARD" || input["state"] != "DETACHED" || input["inputSourceType"] != "STATIC" || len(input["attachedChannels"].([]any)) != 0 ||
		input["arn"] != "arn:aws:medialive:us-east-1:000000000000:input:"+id || input["type"] != "URL_PULL" || len(input["sources"].([]any)) != 2 || input["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("input %v", input)
	}
	// RequestId makes the create idempotent.
	again := h.live("POST", "/prod/inputs", map[string]any{"name": "studio", "type": "URL_PULL", "sources": liveSources(2), "tags": map[string]any{"team": "a"}, "requestId": "req-1"})
	if member(t, again.body, "input")["id"] != id {
		t.Fatalf("a repeated RequestId created another input: %s", again.raw)
	}
	expect(t, h.live("POST", "/prod/inputs", map[string]any{"name": "other", "type": "URL_PULL", "sources": liveSources(2), "requestId": "req-1"}), 400, "")
	single := h.liveInput("single", 1)
	described := h.live("GET", "/prod/inputs/"+single, nil)
	expect(t, described, 200, "")
	if described.body["inputClass"] != "SINGLE_PIPELINE" || described.body["name"] != "single" {
		t.Fatalf("describe %v", described.body)
	}
	updated := h.live("PUT", "/prod/inputs/"+single, map[string]any{"name": "upgraded", "sources": liveSources(2)})
	expect(t, updated, 200, "")
	if member(t, updated.body, "input")["inputClass"] != "STANDARD" || member(t, updated.body, "input")["name"] != "upgraded" {
		t.Fatalf("update %s", updated.raw)
	}
	listed := h.live("GET", "/prod/inputs?maxResults=1", nil)
	if len(listed.body["inputs"].([]any)) != 1 || listed.body["nextToken"] == nil {
		t.Fatalf("list page %s", listed.raw)
	}
	rest := h.live("GET", "/prod/inputs?maxResults=1&nextToken="+str(listed.body["nextToken"]), nil)
	if len(rest.body["inputs"].([]any)) != 1 || rest.body["nextToken"] != nil {
		t.Fatalf("second page %s", rest.raw)
	}
	expect(t, h.live("GET", "/prod/inputs?nextToken=bogus", nil), 400, "BadRequestException")
	expect(t, h.live("DELETE", "/prod/inputs/"+single, nil), 200, "")
	expect(t, h.live("GET", "/prod/inputs/"+single, nil), 404, "NotFoundException")
	expect(t, h.live("DELETE", "/prod/inputs/"+single, nil), 404, "NotFoundException")
}

func TestMediaLiveInputRefusalsStoreNothing(t *testing.T) {
	h := newHarness(t, mediaLive)
	for name, body := range map[string]map[string]any{
		"push type":        {"type": "RTMP_PUSH", "destinations": []any{map[string]any{"streamName": "a/b"}}},
		"mediaconnect":     {"type": "MEDIACONNECT", "mediaConnectFlows": []any{map[string]any{"flowArn": "arn:aws:mediaconnect:us-east-1:000000000000:flow:1:f"}}},
		"no type":          {"sources": liveSources(1)},
		"no sources":       {"type": "MP4_FILE"},
		"three sources":    {"type": "MP4_FILE", "sources": liveSources(3)},
		"empty sources":    {"type": "MP4_FILE", "sources": []any{}},
		"no scheme":        {"type": "MP4_FILE", "sources": []any{map[string]any{"url": "media-bucket/clip.mp4"}}},
		"empty location":   {"type": "MP4_FILE", "sources": []any{map[string]any{"url": "s3://"}}},
		"control":          {"type": "MP4_FILE", "sources": []any{map[string]any{"url": "s3://bucket/a\u0001b"}}},
		"dynamic":          {"type": "MP4_FILE", "sources": []any{map[string]any{"url": "s3ssl://bucket/$urlPath$"}}},
		"user":             {"type": "URL_PULL", "sources": []any{map[string]any{"url": "https://h/x.m3u8", "username": "u"}}},
		"password":         {"type": "URL_PULL", "sources": []any{map[string]any{"url": "https://h/x.m3u8", "passwordParam": "/p"}}},
		"role":             {"type": "MP4_FILE", "sources": liveSources(1), "roleArn": "arn:aws:iam::000000000000:role/r"},
		"security group":   {"type": "MP4_FILE", "sources": liveSources(1), "inputSecurityGroups": []any{"123"}},
		"on premises":      {"type": "MP4_FILE", "sources": liveSources(1), "inputNetworkLocation": "ON_PREMISES"},
		"reserved tag":     {"type": "MP4_FILE", "sources": liveSources(1), "tags": map[string]any{"AWS:team": "a"}},
		"reserved tag low": {"type": "MP4_FILE", "sources": liveSources(1), "tags": map[string]any{"aws:x": "a"}},
	} {
		body["name"] = "x"
		if r := h.live("POST", "/prod/inputs", body); r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	id := h.liveInput("kept", 1)
	expect(t, h.live("PUT", "/prod/inputs/"+id, map[string]any{"sources": liveSources(3)}), 400, "BadRequestException")
	expect(t, h.live("PUT", "/prod/inputs/"+id, map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r"}), 400, "BadRequestException")
	expect(t, h.live("PUT", "/prod/inputs/missing", map[string]any{"name": "y"}), 404, "NotFoundException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='input'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("refused inputs stored rows: %d %v", n, err)
	}
	for i := 1; i < mediaLiveInputLimit; i++ {
		h.liveInput(fmt.Sprintf("i%d", i), 1)
	}
	expect(t, h.live("POST", "/prod/inputs", map[string]any{"name": "over", "type": "MP4_FILE", "sources": liveSources(1)}), 400, "")
	if mediaLiveInputLimit != 50 || mediaLiveAttachmentLimit != 20 || mediaLiveActionLimit != 1500 {
		t.Fatal("documented limits changed")
	}
}

func TestMediaLiveChannelAttachmentRules(t *testing.T) {
	h := newHarness(t, mediaLive)
	standard := h.liveInput("standard", 2)
	single := h.liveInput("single", 1)
	expect(t, h.liveChannel("bad-class", "STANDARD", [2]string{single, "a"}), 422, "UnprocessableEntityException")
	missing := h.liveChannel("missing", "STANDARD", [2]string{"nope", "a"})
	expect(t, missing, 422, "UnprocessableEntityException")
	if v := missing.body["validationErrors"].([]any)[0].(map[string]any); v["elementPath"] != "inputAttachments[0].inputId" || v["errorMessage"] == "" {
		t.Fatalf("validation errors %s", missing.raw)
	}
	expect(t, h.liveChannel("twice", "SINGLE_PIPELINE", [2]string{single, "a"}, [2]string{single, "b"}), 422, "UnprocessableEntityException")
	expect(t, h.liveChannel("names", "SINGLE_PIPELINE", [2]string{single, "a"}, [2]string{standard, "a"}), 422, "UnprocessableEntityException")
	expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "noid", "inputAttachments": []any{map[string]any{"inputAttachmentName": "a"}}}), 422, "UnprocessableEntityException")
	created := h.liveChannel("main", "SINGLE_PIPELINE", [2]string{single, "primary"}, [2]string{standard, "backup"})
	expect(t, created, 201, "")
	channel := member(t, created.body, "channel")
	channelID := str(channel["id"])
	if channel["channelClass"] != "SINGLE_PIPELINE" || len(channel["inputAttachments"].([]any)) != 2 {
		t.Fatalf("channel %v", channel)
	}
	for _, id := range []string{single, standard} {
		in := h.live("GET", "/prod/inputs/"+id, nil).body
		if in["state"] != "ATTACHED" || fmt.Sprint(in["attachedChannels"]) != "["+channelID+"]" {
			t.Fatalf("input %s %v", id, in)
		}
	}
	listed := h.live("GET", "/prod/inputs", nil).body["inputs"].([]any)
	if listed[0].(map[string]any)["state"] != "ATTACHED" {
		t.Fatalf("list view %v", listed)
	}
	// An input belongs to one channel.
	expect(t, h.liveChannel("second", "SINGLE_PIPELINE", [2]string{single, "a"}), 422, "UnprocessableEntityException")
	expect(t, h.live("DELETE", "/prod/inputs/"+single, nil), 409, "ConflictException")
	// A STANDARD input attached to a channel cannot become single-pipeline while that channel is STANDARD.
	std := h.liveInput("std2", 2)
	stdChannel := member(t, h.liveChannel("std", "STANDARD", [2]string{std, "a"}).body, "channel")
	expect(t, h.live("PUT", "/prod/inputs/"+std, map[string]any{"sources": liveSources(1)}), 400, "BadRequestException")
	expect(t, h.live("PUT", "/prod/inputs/"+standard, map[string]any{"sources": liveSources(1)}), 200, "")
	// UpdateChannel replaces the attachments; the dropped input is detached.
	expect(t, h.live("PUT", "/prod/channels/"+channelID, map[string]any{"inputAttachments": []any{map[string]any{"inputId": standard, "inputAttachmentName": "backup"}}}), 200, "")
	if h.live("GET", "/prod/inputs/"+single, nil).body["state"] != "DETACHED" {
		t.Fatal("a dropped attachment leaves the input attached")
	}
	expect(t, h.live("DELETE", "/prod/inputs/"+single, nil), 200, "")
	expect(t, h.live("PUT", "/prod/channels/"+str(stdChannel["id"]), map[string]any{"inputAttachments": []any{map[string]any{"inputId": standard, "inputAttachmentName": "x"}}}), 422, "UnprocessableEntityException")
	many := []any{}
	for i := 0; i <= mediaLiveAttachmentLimit; i++ {
		many = append(many, map[string]any{"inputId": h.liveInput(fmt.Sprintf("m%d", i), 1)})
	}
	expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "many", "channelClass": "SINGLE_PIPELINE", "inputAttachments": many}), 422, "UnprocessableEntityException")
	expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "enough", "channelClass": "SINGLE_PIPELINE", "inputAttachments": many[:mediaLiveAttachmentLimit]}), 201, "")
	// Deleting the channel detaches its inputs.
	expect(t, h.live("DELETE", "/prod/channels/"+channelID, nil), 200, "")
	if h.live("GET", "/prod/inputs/"+standard, nil).body["state"] != "DETACHED" {
		t.Fatal("a deleted channel keeps its input attached")
	}
}

func TestMediaLiveScheduleLifecycle(t *testing.T) {
	h := newHarness(t, mediaLive)
	a, b := h.liveInput("a", 1), h.liveInput("b", 1)
	channel := str(member(t, h.liveChannel("main", "SINGLE_PIPELINE", [2]string{a, "first"}, [2]string{b, "second"}).body, "channel")["id"])
	created := h.batch(channel, []any{
		liveSchedule("open", fixedAt("2026-12-24T09:00:00.000Z"), switchTo("first")),
		liveSchedule("next", followOf("open"), switchTo("second")),
		liveSchedule("now", map[string]any{"immediateModeScheduleActionStartSettings": map[string]any{}}, pause()),
	}, nil)
	expect(t, created, 200, "")
	out := member(t, created.body, "creates")["scheduleActions"].([]any)
	if len(out) != 3 || out[1].(map[string]any)["scheduleActionStartSettings"].(map[string]any)["followModeScheduleActionStartSettings"].(map[string]any)["followPoint"] != "END" {
		t.Fatalf("created %s", created.raw)
	}
	if len(member(t, created.body, "deletes")["scheduleActions"].([]any)) != 0 {
		t.Fatalf("deletes %s", created.raw)
	}
	before := scheduleNames(t, h, channel)
	if fmt.Sprint(before) != "[open next now]" {
		t.Fatalf("schedule %v", before)
	}
	for name, creates := range map[string][]any{
		"duplicate":        {liveSchedule("open", fixedAt("2026-12-24T10:00:00.000Z"), pause())},
		"duplicate batch":  {liveSchedule("x", fixedAt("2026-12-24T10:00:00.000Z"), pause()), liveSchedule("x", fixedAt("2026-12-24T10:00:00.000Z"), pause())},
		"missing follow":   {liveSchedule("y", followOf("ghost"), pause())},
		"branch":           {liveSchedule("y", followOf("open"), switchTo("first"))},
		"missing switch":   {liveSchedule("y", fixedAt("2026-12-24T10:00:00.000Z"), switchTo("third"))},
		"time format":      {liveSchedule("y", fixedAt("2026-12-24T10:00:00Z"), pause())},
		"time value":       {liveSchedule("y", fixedAt("2026-13-24T10:00:00.000Z"), pause())},
		"two starts":       {liveSchedule("y", map[string]any{"fixedModeScheduleActionStartSettings": map[string]any{"time": "2026-12-24T10:00:00.000Z"}, "immediateModeScheduleActionStartSettings": map[string]any{}}, pause())},
		"no start":         {liveSchedule("y", map[string]any{}, pause())},
		"no settings":      {liveSchedule("y", fixedAt("2026-12-24T10:00:00.000Z"), map[string]any{})},
		"two settings":     {liveSchedule("y", fixedAt("2026-12-24T10:00:00.000Z"), map[string]any{"inputSwitchSettings": map[string]any{"inputAttachmentNameReference": "first"}, "pauseStateSettings": map[string]any{}})},
		"dynamic switch":   {liveSchedule("y", fixedAt("2026-12-24T10:00:00.000Z"), map[string]any{"inputSwitchSettings": map[string]any{"inputAttachmentNameReference": "first", "urlPath": []any{"a"}}})},
		"no name":          {liveSchedule("", fixedAt("2026-12-24T10:00:00.000Z"), pause())},
		"control name":     {liveSchedule("a\u0007", fixedAt("2026-12-24T10:00:00.000Z"), pause())},
		"valid then wrong": {liveSchedule("ok", fixedAt("2026-12-24T10:00:00.000Z"), pause()), liveSchedule("bad", followOf("ghost"), pause())},
	} {
		if r := h.batch(channel, creates, nil); r.status != 422 || r.code() != "UnprocessableEntityException" || len(r.body["validationErrors"].([]any)) != 1 {
			t.Fatalf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	// A follow action may reference an action created in the same batch.
	expect(t, h.batch(channel, []any{liveSchedule("later", followOf("late"), pause()), liveSchedule("late", fixedAt("2026-12-25T00:00:00.000Z"), pause())}, nil), 200, "")
	expect(t, h.batch(channel, nil, nil), 400, "BadRequestException")
	expect(t, h.batch(channel, nil, []any{"ghost"}), 422, "UnprocessableEntityException")
	expect(t, h.batch(channel, nil, []any{"now", "now"}), 400, "BadRequestException")
	// A follow chain is deleted whole.
	expect(t, h.batch(channel, nil, []any{"open"}), 422, "UnprocessableEntityException")
	deleted := h.batch(channel, []any{liveSchedule("open", fixedAt("2026-12-24T11:00:00.000Z"), switchTo("second"))}, []any{"open", "next"})
	expect(t, deleted, 200, "")
	if len(member(t, deleted.body, "deletes")["scheduleActions"].([]any)) != 2 {
		t.Fatalf("deleted %s", deleted.raw)
	}
	if got := fmt.Sprint(scheduleNames(t, h, channel)); got != "[now later late open]" {
		t.Fatalf("a name freed by Deletes can be created in the same batch: %v", got)
	}
	// An attachment the schedule switches to cannot be removed.
	expect(t, h.live("PUT", "/prod/channels/"+channel, map[string]any{"inputAttachments": []any{map[string]any{"inputId": a, "inputAttachmentName": "first"}}}), 422, "UnprocessableEntityException")
	expect(t, h.live("DELETE", "/prod/channels/"+channel+"/schedule", nil), 200, "")
	if got := scheduleNames(t, h, channel); len(got) != 0 {
		t.Fatalf("delete schedule left %v", got)
	}
	expect(t, h.live("PUT", "/prod/channels/"+channel, map[string]any{"inputAttachments": []any{map[string]any{"inputId": a, "inputAttachmentName": "first"}}}), 200, "")
	for _, path := range []string{"/prod/channels/ghost/schedule"} {
		expect(t, h.live("GET", path, nil), 404, "NotFoundException")
		expect(t, h.live("DELETE", path, nil), 404, "NotFoundException")
		expect(t, h.live("PUT", path, map[string]any{"deletes": map[string]any{"actionNames": []any{"x"}}}), 404, "NotFoundException")
	}
	// Deleting the channel deletes its schedule in the same transaction.
	expect(t, h.batch(channel, []any{liveSchedule("kept", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 200, "")
	expect(t, h.live("DELETE", "/prod/channels/"+channel, nil), 200, "")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_medialive_schedule").Scan(&n); err != nil || n != 0 {
		t.Fatalf("schedule rows outlived the channel: %d %v", n, err)
	}
	expect(t, h.live("POST", "/prod/channels/"+channel+"/start", nil), 404, "NotFoundException")
	expect(t, h.live("POST", "/prod/channels/"+channel+"/stop", nil), 404, "NotFoundException")
}

func TestMediaLiveSchedulePagingAndLimit(t *testing.T) {
	h := newHarness(t, mediaLive)
	channel := str(member(t, h.live("POST", "/prod/channels", map[string]any{"name": "pager"}).body, "channel")["id"])
	actions := []any{}
	for i := 0; i < mediaLiveActionLimit; i++ {
		actions = append(actions, liveSchedule(fmt.Sprintf("a%04d", i), fixedAt("2026-12-24T09:00:00.000Z"), pause()))
	}
	for i := 0; i < len(actions); i += 300 {
		// The simulator bounds a request body to 256 KiB.
		expect(t, h.batch(channel, actions[i:i+300], nil), 200, "")
	}
	expect(t, h.batch(channel, []any{liveSchedule("over", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 422, "UnprocessableEntityException")
	expect(t, h.batch(channel, []any{liveSchedule("swap", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, []any{"a0000"}), 200, "")
	seen, token, pages := 0, "", 0
	for {
		path := "/prod/channels/" + channel + "/schedule"
		if token != "" {
			path += "?nextToken=" + token
		}
		r := h.live("GET", path, nil)
		expect(t, r, 200, "")
		items := r.body["scheduleActions"].([]any)
		if len(items) > mediaLiveSchedulePage {
			t.Fatalf("page of %d", len(items))
		}
		if pages == 0 && items[0].(map[string]any)["actionName"] != "a0001" {
			t.Fatalf("first page starts with %v", items[0])
		}
		seen += len(items)
		pages++
		token = str(r.body["nextToken"])
		if token == "" {
			if items[len(items)-1].(map[string]any)["actionName"] != "swap" {
				t.Fatal("creation order is kept across pages")
			}
			break
		}
	}
	if seen != mediaLiveActionLimit || pages != 15 {
		t.Fatalf("paged %d actions in %d pages", seen, pages)
	}
	small := h.live("GET", "/prod/channels/"+channel+"/schedule?maxResults=2", nil)
	if len(small.body["scheduleActions"].([]any)) != 2 {
		t.Fatalf("maxResults %s", small.raw)
	}
	next := h.live("GET", "/prod/channels/"+channel+"/schedule?maxResults=2&nextToken="+str(small.body["nextToken"]), nil)
	if next.body["scheduleActions"].([]any)[0].(map[string]any)["actionName"] != "a0003" {
		t.Fatalf("second small page %s", next.raw)
	}
	expect(t, h.live("GET", "/prod/channels/"+channel+"/schedule?maxResults=0", nil), 400, "BadRequestException")
	expect(t, h.live("GET", "/prod/channels/"+channel+"/schedule?nextToken=bogus", nil), 400, "BadRequestException")
	other := str(member(t, h.live("POST", "/prod/channels", map[string]any{"name": "other"}).body, "channel")["id"])
	expect(t, h.live("GET", "/prod/channels/"+other+"/schedule?nextToken="+str(small.body["nextToken"]), nil), 400, "BadRequestException")
}

func TestMediaLiveAuthorizationPrecedesReads(t *testing.T) {
	h := newHarness(t, mediaLive)
	input := h.liveInput("in", 1)
	channel := str(member(t, h.liveChannel("main", "SINGLE_PIPELINE", [2]string{input, "a"}).body, "channel")["id"])
	channelARN := "arn:aws:medialive:us-east-1:000000000000:channel:" + channel
	role := "arn:aws:iam::000000000000:role/MediaLiveAccessRole"
	h.policy.calls = nil
	expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "roled", "roleArn": role}), 201, "")
	if fmt.Sprint(h.policy.calls[0]) != "simulator-admin iam:PassRole "+role {
		t.Fatalf("PassRole first: %v", h.policy.calls)
	}
	for _, deny := range []string{"iam:PassRole", "iam:PassRole " + role} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "denied", "roleArn": role}), 403, "ForbiddenException")
		expect(t, h.live("PUT", "/prod/channels/"+channel, map[string]any{"roleArn": role}), 403, "ForbiddenException")
	}
	// Who may not pass the role can change the channel, but only without the role.
	h.policy.deny = nil
	if got := h.live("PUT", "/prod/channels/"+channel, map[string]any{"roleArn": role}); member(t, got.body, "channel")["roleArn"] != role {
		t.Fatal(got.raw)
	}
	h.policy.deny = map[string]bool{"iam:PassRole": true}
	expect(t, h.live("PUT", "/prod/channels/"+channel, map[string]any{"name": "renamed"}), 200, "")
	if got := h.live("GET", "/prod/channels/"+channel, nil); got.body["name"] != "renamed" || got.body["roleArn"] != nil {
		t.Fatal(got.raw)
	}
	// Tags on create need medialive:CreateTags.
	for _, deny := range []string{"medialive:CreateTags"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.live("POST", "/prod/inputs", map[string]any{"name": "t", "type": "MP4_FILE", "sources": liveSources(1), "tags": map[string]any{"k": "v"}}), 403, "ForbiddenException")
		expect(t, h.live("POST", "/prod/channels", map[string]any{"name": "t", "tags": map[string]any{"k": "v"}}), 403, "ForbiddenException")
		expect(t, h.live("POST", "/prod/inputSecurityGroups", map[string]any{"whitelistRules": []any{map[string]any{"cidr": "10.0.0.0/8"}}, "tags": map[string]any{"k": "v"}}), 403, "ForbiddenException")
		h.liveInput("untagged", 1)
	}
	h.policy.deny = map[string]bool{}
	expect(t, h.live("POST", "/prod/tags/"+escapeARN(channelARN), map[string]any{"tags": map[string]any{"aws:x": "v"}}), 400, "BadRequestException")
	// Schedule operations authorize the channel ARN before reading it, whether or not it exists.
	for _, op := range []struct{ method, action string }{{"GET", "DescribeSchedule"}, {"DELETE", "DeleteSchedule"}, {"PUT", "BatchUpdateSchedule"}} {
		var body any
		if op.method == "PUT" {
			body = map[string]any{"deletes": map[string]any{"actionNames": []any{"x"}}}
		}
		for _, deny := range []string{"medialive:" + op.action, "medialive:" + op.action + " " + channelARN} {
			h.policy.deny = map[string]bool{deny: true}
			expect(t, h.live(op.method, "/prod/channels/"+channel+"/schedule", body), 403, "ForbiddenException")
		}
		h.policy.deny = map[string]bool{"medialive:" + op.action: true}
		expect(t, h.live(op.method, "/prod/channels/ghost/schedule", body), 403, "ForbiddenException")
	}
	h.policy.deny = map[string]bool{"medialive:BatchUpdateSchedule": true}
	expect(t, h.batch(channel, []any{liveSchedule("x", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 403, "ForbiddenException")
	h.policy.deny = map[string]bool{}
	if got := scheduleNames(t, h, channel); len(got) != 0 {
		t.Fatalf("a denied batch wrote %v", got)
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='medialive' AND (name IN ('t', 'denied') OR document LIKE '%10.0.0.0/8%')").Scan(&n); err != nil || n != 0 {
		t.Fatalf("denied creates stored %d rows: %v", n, err)
	}
}

func TestMediaLiveRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, mediaLive)
	input := h.liveInput("east", 1)
	channel := str(member(t, h.liveChannel("east", "SINGLE_PIPELINE", [2]string{input, "a"}).body, "channel")["id"])
	expect(t, h.batch(channel, []any{liveSchedule("x", fixedAt("2026-12-24T09:00:00.000Z"), switchTo("a"))}, nil), 200, "")
	expect(t, h.liveIn("ap-northeast-1", "GET", "/prod/inputs/"+input, nil), 404, "NotFoundException")
	expect(t, h.liveIn("ap-northeast-1", "GET", "/prod/channels/"+channel+"/schedule", nil), 404, "NotFoundException")
	expect(t, h.liveIn("ap-northeast-1", "POST", "/prod/channels", map[string]any{"name": "west", "channelClass": "SINGLE_PIPELINE",
		"inputAttachments": []any{map[string]any{"inputId": input}}}), 422, "UnprocessableEntityException")
	if items := h.liveIn("ap-northeast-1", "GET", "/prod/inputs", nil).body["inputs"].([]any); len(items) != 0 {
		t.Fatalf("Tokyo lists %v", items)
	}
}

func TestMediaLiveStateSurvivesRestartAndEarlierRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	p := &policy{deny: map[string]bool{}}
	open := func() *harness {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		h := &harness{t: t, db: store.Database(), policy: p, now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		engine, err := New(store.Database(), Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: p.authorize, Now: func() time.Time { return h.now }}, []*Service{mediaLive})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		return h
	}
	h := open()
	// A channel exactly as the earlier generic release stored it: no InputAttachments member.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	old := row{Service: "medialive", Region: "us-east-1", Kind: "channel", ID: "oldchan", Name: "legacy", ARN: "arn:aws:medialive:us-east-1:000000000000:channel:oldchan",
		Document: map[string]any{"Arn": "arn:aws:medialive:us-east-1:000000000000:channel:oldchan", "Id": "oldchan", "Name": "legacy", "State": "IDLE",
			"PipelinesRunningCount": 0, "ChannelClass": "STANDARD", "EgressEndpoints": []any{}}, Tags: map[string]string{}}
	if err := insertNewResource(tx, mediaLive.resource("channel"), &old, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	input := h.liveInput("in", 1)
	channel := str(member(t, h.liveChannel("main", "SINGLE_PIPELINE", [2]string{input, "a"}).body, "channel")["id"])
	expect(t, h.batch(channel, []any{liveSchedule("x", fixedAt("2026-12-24T09:00:00.000Z"), switchTo("a"))}, nil), 200, "")
	expect(t, h.batch("oldchan", []any{liveSchedule("p", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 200, "")
	expect(t, h.batch("oldchan", []any{liveSchedule("s", fixedAt("2026-12-24T09:00:00.000Z"), switchTo("a"))}, nil), 422, "UnprocessableEntityException")
	h = open()
	if got := fmt.Sprint(scheduleNames(t, h, channel)); got != "[x]" {
		t.Fatalf("schedule after restart %v", got)
	}
	if h.live("GET", "/prod/inputs/"+input, nil).body["state"] != "ATTACHED" {
		t.Fatal("attachment after restart")
	}
	legacy := h.live("GET", "/prod/channels/oldchan", nil)
	expect(t, legacy, 200, "")
	if legacy.body["name"] != "legacy" || legacy.body["state"] != "IDLE" {
		t.Fatalf("earlier channel %s", legacy.raw)
	}
	expect(t, h.live("PUT", "/prod/channels/oldchan", map[string]any{"name": "renamed"}), 200, "")
	expect(t, h.live("DELETE", "/prod/channels/oldchan", nil), 200, "")
}

func TestMediaLiveConcurrentScheduleWritesNeverFailInternally(t *testing.T) {
	h := newHarness(t, mediaLive)
	channel := str(member(t, h.live("POST", "/prod/channels", map[string]any{"name": "busy"}).body, "channel")["id"])
	var wg sync.WaitGroup
	statuses := make([]int, 30)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = h.batch(channel, []any{liveSchedule(fmt.Sprintf("n%d", i%10), fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil).status
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		switch s {
		case 200:
			ok++
		case 422:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if ok != 10 || len(scheduleNames(t, h, channel)) != 10 {
		t.Fatalf("%d creates succeeded", ok)
	}
	if !strings.HasPrefix(scheduleNames(t, h, channel)[0], "n") {
		t.Fatal("names")
	}
}

func TestMediaLiveServedReferenceMatchesTheWire(t *testing.T) {
	h := newHarness(t, mediaLive)
	doc := h.engine.OpenAPI()["medialive"]
	paths := doc["paths"].(map[string]any)
	responses := func(path, method string) map[string]any {
		return paths[path].(map[string]any)[method].(map[string]any)["responses"].(map[string]any)
	}
	for _, c := range []struct{ path, method, status, text string }{
		{"/prod/channels/{channelId}/schedule", "put", "422", "UnprocessableEntityException"},
		{"/prod/channels", "post", "422", "UnprocessableEntityException"},
		{"/prod/channels/{channelId}", "put", "422", "UnprocessableEntityException"},
		{"/prod/inputs/{inputId}", "delete", "409", "ConflictException"},
		{"/prod/channels/{channelId}/schedule", "get", "403", "ForbiddenException"},
	} {
		entry, ok := responses(c.path, c.method)[c.status].(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(entry["description"]), c.text) {
			t.Fatalf("%s %s %s: %v", c.method, c.path, c.status, responses(c.path, c.method))
		}
	}
	params := paths["/prod/inputs"].(map[string]any)["post"].(map[string]any)["parameters"].([]any)
	if header := params[0].(map[string]any); header["name"] != "X-Simulator-Service" || header["required"] != true {
		t.Fatalf("routing header %v", header)
	}
	// The wire agrees: an unsigned request routes only with the header.
	req := httptest.NewRequest("GET", "/prod/inputs", nil)
	if h.engine.Owns(req) {
		t.Fatal("an unsigned request without the header is routed")
	}
	req.Header.Set("X-Simulator-Service", "medialive")
	if !h.engine.Owns(req) {
		t.Fatal("an unsigned request with the header is not routed")
	}
}

func TestMediaLiveDamagedScheduleFailsWithoutChange(t *testing.T) {
	h := newHarness(t, mediaLive)
	channel := str(member(t, h.live("POST", "/prod/channels", map[string]any{"name": "c"}).body, "channel")["id"])
	expect(t, h.batch(channel, []any{liveSchedule("a", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 200, "")
	if _, err := h.db.Exec("UPDATE aws_medialive_schedule SET document='{' WHERE name='a'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.live("GET", "/prod/channels/"+channel+"/schedule", nil), 500, "")
	expect(t, h.batch(channel, []any{liveSchedule("b", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 500, "")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_medialive_schedule").Scan(&n); err != nil || n != 1 {
		t.Fatalf("a failed batch wrote rows: %d %v", n, err)
	}
}

// liveFaultSetup prepares a channel attaching one input, with one schedule
// action, then returns the request the sweep repeats.
func liveFaultSetup(method string, path func(input, channel string) string, body func(input, channel string) any) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }}, []*Service{mediaLive})
		if err != nil {
			t.Fatal(err)
		}
		h := &harness{t: t, engine: e, db: db}
		input := h.liveInput("in", 1)
		spare := h.liveInput("spare", 1)
		channel := str(member(t, h.liveChannel("c", "SINGLE_PIPELINE", [2]string{input, "a"}).body, "channel")["id"])
		expect(t, h.batch(channel, []any{liveSchedule("p", fixedAt("2026-12-24T09:00:00.000Z"), pause())}, nil), 200, "")
		return func(ctx context.Context) error {
			var raw []byte
			if b := body(spare, channel); b != nil {
				raw, _ = json.Marshal(b)
			}
			req := httptest.NewRequest(method, path(spare, channel), bytes.NewReader(raw)).WithContext(ctx)
			sign(req, "medialive", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			if recorder.Code >= 300 {
				return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
			}
			return nil
		}
	}
}

func TestMediaLiveWritesAreAtomicUnderStorageFaults(t *testing.T) {
	none := func(string, string) any { return nil }
	for name, setup := range map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"create channel": liveFaultSetup("POST", func(string, string) string { return "/prod/channels" }, func(spare, _ string) any {
			return map[string]any{"name": "d", "channelClass": "SINGLE_PIPELINE", "inputAttachments": []any{map[string]any{"inputId": spare, "inputAttachmentName": "s"}}}
		}),
		"update channel": liveFaultSetup("PUT", func(_, channel string) string { return "/prod/channels/" + channel }, func(spare, _ string) any {
			return map[string]any{"inputAttachments": []any{map[string]any{"inputId": spare, "inputAttachmentName": "s"}}}
		}),
		"delete channel": liveFaultSetup("DELETE", func(_, channel string) string { return "/prod/channels/" + channel }, none),
		"delete input":   liveFaultSetup("DELETE", func(spare, _ string) string { return "/prod/inputs/" + spare }, none),
		"batch schedule": liveFaultSetup("PUT", func(_, channel string) string { return "/prod/channels/" + channel + "/schedule" }, func(string, string) any {
			return map[string]any{"deletes": map[string]any{"actionNames": []any{"p"}}, "creates": map[string]any{"scheduleActions": []any{liveSchedule("q", fixedAt("2026-12-24T09:00:00.000Z"), switchTo("a"))}}}
		}),
		"delete schedule": liveFaultSetup("DELETE", func(_, channel string) string { return "/prod/channels/" + channel + "/schedule" }, none),
	} {
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
	t.Run("describe schedule", func(t *testing.T) {
		sweepFaultsMode(t, faultReported, liveFaultSetup("GET", func(_, channel string) string { return "/prod/channels/" + channel + "/schedule" }, none))
	})
}

// The console edits a channel with UpdateChannel, and then sends the role that it shows.
func TestMediaLiveDescriptors(t *testing.T) {
	for _, res := range newHarness(t, mediaLive).engine.Describe()[0].Resources {
		if update := res.Ops["update"]; res.Kind == "channel" && (update.Name != "UpdateChannel" || update.Replaces || !slices.Equal(update.Clears, []string{"RoleArn"})) {
			t.Fatalf("%+v", update)
		}
	}
}
