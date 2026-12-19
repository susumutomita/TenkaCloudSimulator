package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type chimeLab struct{ *harness }

func newChimeLab(t *testing.T) *chimeLab {
	return &chimeLab{newHarness(t, chimeVoice, chimeIdentity, chimeMeetingsService, chimeMessagingService)}
}

// in sends one rest-json request signed for region, with an optional bearer.
func (l *chimeLab) in(region, method, path, bearer string, input any) reply {
	l.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "chime", region)
	if bearer != "" {
		req.Header.Set("x-amz-chime-bearer", bearer)
	}
	return l.do(req)
}

func (l *chimeLab) call(method, path string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", method, path, "", input)
}

func chimeMeetingInput(token string, extra map[string]any) map[string]any {
	in := map[string]any{"ClientRequestToken": token, "MediaRegion": "us-east-1", "ExternalMeetingId": "standup"}
	for k, v := range extra {
		if v == nil {
			delete(in, k)
			continue
		}
		in[k] = v
	}
	return in
}

func (l *chimeLab) meeting(token string, extra map[string]any) map[string]any {
	l.t.Helper()
	r := l.call("POST", "/meetings", chimeMeetingInput(token, extra))
	expect(l.t, r, 200, "")
	m, _ := r.body["Meeting"].(map[string]any)
	if m == nil {
		l.t.Fatalf("no meeting: %s", r.raw)
	}
	return m
}

func chimeCount(t *testing.T, h *harness, table string) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChimeMeetingLifecycleOverHTTP(t *testing.T) {
	l := newChimeLab(t)
	l.now = time.Date(2026, 12, 13, 1, 2, 3, 456_000_000, time.UTC)
	m := l.meeting("token-1", map[string]any{"MeetingHostId": "host-1", "TenantIds": []string{"tenant-a"},
		"MeetingFeatures": map[string]any{"Audio": map[string]any{"EchoReduction": "AVAILABLE"}}, "MediaPlacementNetworkType": "Ipv4Only"})
	id := str(m["MeetingId"])
	if m["MeetingArn"] != "arn:aws:chime:us-east-1:000000000000:meeting/"+id || m["MediaRegion"] != "us-east-1" || m["MeetingHostId"] != "host-1" {
		t.Fatalf("meeting %v", m)
	}
	if _, ok := m["MediaPlacement"]; ok {
		t.Fatal("a media placement was invented")
	}
	if tenants, _ := m["TenantIds"].([]any); len(tenants) != 1 || tenants[0] != "tenant-a" {
		t.Fatalf("tenants %v", m["TenantIds"])
	}
	// Replaying the token returns the same meeting; changed parameters are refused.
	if again := l.meeting("token-1", map[string]any{"MeetingHostId": "host-1", "TenantIds": []string{"tenant-a"},
		"MeetingFeatures": map[string]any{"Audio": map[string]any{"EchoReduction": "AVAILABLE"}}, "MediaPlacementNetworkType": "Ipv4Only"}); again["MeetingId"] != id {
		t.Fatalf("token replay created %v", again["MeetingId"])
	}
	expect(t, l.call("POST", "/meetings", chimeMeetingInput("token-1", map[string]any{"ExternalMeetingId": "other"})), 400, "BadRequestException")
	// A token is forgotten after 24 hours.
	l.now = l.now.Add(25 * time.Hour)
	if fresh := l.meeting("token-1", nil); fresh["MeetingId"] == id {
		t.Fatal("an expired token replayed its meeting")
	}
	got := l.call("GET", "/meetings/"+id, nil)
	expect(t, got, 200, "")
	if got.body["Meeting"].(map[string]any)["ExternalMeetingId"] != "standup" {
		t.Fatal(got.raw)
	}

	a := l.call("POST", "/meetings/"+id+"/attendees", map[string]any{"ExternalUserId": "Alice", "Capabilities": map[string]any{"Audio": "SendReceive", "Video": "Receive", "Content": "Receive"}})
	expect(t, a, 200, "")
	attendee := a.body["Attendee"].(map[string]any)
	aid, token := str(attendee["AttendeeId"]), str(attendee["JoinToken"])
	if len(token) < 2 || attendee["Capabilities"].(map[string]any)["Video"] != "Receive" {
		t.Fatalf("attendee %v", attendee)
	}
	// ExternalUserId is a case-insensitive idempotency token.
	same := l.call("POST", "/meetings/"+id+"/attendees", map[string]any{"ExternalUserId": "alice"})
	expect(t, same, 200, "")
	if same.body["Attendee"].(map[string]any)["AttendeeId"] != aid || same.body["Attendee"].(map[string]any)["JoinToken"] != token {
		t.Fatalf("repeat created another attendee: %s", same.raw)
	}
	b := l.call("POST", "/meetings/"+id+"/attendees?operation=batch-create", map[string]any{"Attendees": []any{
		map[string]any{"ExternalUserId": "bob"}, map[string]any{"ExternalUserId": "carol"}, map[string]any{"ExternalUserId": "ALICE"}}})
	expect(t, b, 200, "")
	if list, _ := b.body["Attendees"].([]any); len(list) != 3 || list[2].(map[string]any)["AttendeeId"] != aid {
		t.Fatalf("batch %s", b.raw)
	}
	if errs, _ := b.body["Errors"].([]any); len(errs) != 0 {
		t.Fatal(b.raw)
	}
	if chimeCount(t, l.harness, "aws_chime_attendees") != 3 {
		t.Fatal("attendee count")
	}
	// Pagination follows creation order with a signed token.
	page := l.call("GET", "/meetings/"+id+"/attendees?max-results=2", nil)
	expect(t, page, 200, "")
	next := str(page.body["NextToken"])
	if len(items(t, page, "Attendees")) != 2 || next == "" {
		t.Fatal(page.raw)
	}
	rest := l.call("GET", "/meetings/"+id+"/attendees?max-results=2&next-token="+next, nil)
	if expect(t, rest, 200, ""); len(items(t, rest, "Attendees")) != 1 || rest.body["NextToken"] != nil {
		t.Fatal(rest.raw)
	}
	expect(t, l.call("GET", "/meetings/"+id+"/attendees?next-token=bogus", nil), 400, "BadRequestException")
	other := l.meeting("token-2", nil)
	expect(t, l.call("GET", "/meetings/"+str(other["MeetingId"])+"/attendees?next-token="+next, nil), 400, "BadRequestException")

	expect(t, l.call("GET", "/meetings/"+id+"/attendees/"+aid, nil), 200, "")
	up := l.call("PUT", "/meetings/"+id+"/attendees/"+aid+"/capabilities", map[string]any{"Capabilities": map[string]any{"Audio": "Receive", "Video": "SendReceive", "Content": "None"}})
	expect(t, up, 200, "")
	if up.body["Attendee"].(map[string]any)["Capabilities"].(map[string]any)["Audio"] != "Receive" {
		t.Fatal(up.raw)
	}
	all := l.call("PUT", "/meetings/"+id+"/attendees/capabilities?operation=batch-update-except", map[string]any{
		"ExcludedAttendeeIds": []any{map[string]any{"AttendeeId": aid}}, "Capabilities": map[string]any{"Audio": "None", "Video": "None", "Content": "None"}})
	expect(t, all, 200, "")
	var muted int
	l.db.QueryRow(`SELECT count(*) FROM aws_chime_attendees WHERE capabilities LIKE '%"Audio":"None"%'`).Scan(&muted)
	if muted != 2 {
		t.Fatalf("batch update changed %d attendees", muted)
	}
	if got := l.call("GET", "/meetings/"+id+"/attendees/"+aid, nil); got.body["Attendee"].(map[string]any)["Capabilities"].(map[string]any)["Audio"] != "Receive" {
		t.Fatal("excluded attendee changed")
	}
	expect(t, l.call("DELETE", "/meetings/"+id+"/attendees/"+aid, nil), 204, "")
	expect(t, l.call("GET", "/meetings/"+id+"/attendees/"+aid, nil), 404, "NotFoundException")
	expect(t, l.call("DELETE", "/meetings/"+id+"/attendees/"+aid, nil), 404, "NotFoundException")
	expect(t, l.call("DELETE", "/meetings/"+id, nil), 204, "")
	expect(t, l.call("GET", "/meetings/"+id, nil), 404, "NotFoundException")
	expect(t, l.call("DELETE", "/meetings/"+id, nil), 404, "NotFoundException")
	expect(t, l.call("POST", "/meetings/"+id+"/attendees", map[string]any{"ExternalUserId": "dave"}), 404, "NotFoundException")
	expect(t, l.call("GET", "/meetings/"+id+"/attendees", nil), 404, "NotFoundException")
	var left int
	l.db.QueryRow("SELECT count(*) FROM aws_chime_attendees WHERE meeting=?", id).Scan(&left)
	if left != 0 {
		t.Fatal("deleting a meeting left its attendees")
	}
	// Transcription needs an engine the simulator does not have.
	expect(t, l.call("POST", "/meetings/"+str(other["MeetingId"])+"/transcription?operation=start", map[string]any{"TranscriptionConfiguration": map[string]any{}}), 501, "UnknownOperationException")
}

func TestChimeMeetingWithAttendeesIsAtomic(t *testing.T) {
	l := newChimeLab(t)
	r := l.call("POST", "/meetings?operation=create-attendees", chimeMeetingInput("with-1", map[string]any{"Attendees": []any{map[string]any{"ExternalUserId": "one"}, map[string]any{"ExternalUserId": "two"}}}))
	expect(t, r, 200, "")
	if len(items(t, r, "Attendees")) != 2 || r.body["Meeting"] == nil {
		t.Fatal(r.raw)
	}
	// One attendee over the meeting's MaxCount leaves no meeting behind.
	bad := l.call("POST", "/meetings?operation=create-attendees", chimeMeetingInput("with-2", map[string]any{
		"MeetingFeatures": map[string]any{"Attendee": map[string]any{"MaxCount": 1}},
		"Attendees":       []any{map[string]any{"ExternalUserId": "one"}, map[string]any{"ExternalUserId": "two"}}}))
	expect(t, bad, 400, "LimitExceededException")
	if chimeCount(t, l.harness, "aws_chime_meetings") != 1 || chimeCount(t, l.harness, "aws_chime_attendees") != 2 {
		t.Fatal("a refused create left rows")
	}
	capsBad := l.call("POST", "/meetings?operation=create-attendees", chimeMeetingInput("with-3", map[string]any{
		"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "None"}},
		"Attendees":       []any{map[string]any{"ExternalUserId": "one", "Capabilities": map[string]any{"Audio": "SendReceive", "Video": "Receive", "Content": "None"}}}}))
	expect(t, capsBad, 400, "BadRequestException")
	if chimeCount(t, l.harness, "aws_chime_meetings") != 1 {
		t.Fatal("a refused create stored a meeting")
	}
}

func TestChimeMeetingReplayDoesNotRestoreDeletedAttendees(t *testing.T) {
	l := newChimeLab(t)
	input := chimeMeetingInput("replay-attendees", map[string]any{
		"Attendees": []any{map[string]any{"ExternalUserId": "Alice"}, map[string]any{"ExternalUserId": "Bob"}},
	})
	create := func() reply {
		t.Helper()
		r := l.call("POST", "/meetings?operation=create-attendees", input)
		expect(t, r, 200, "")
		return r
	}
	first := create()
	mid := str(first.body["Meeting"].(map[string]any)["MeetingId"])
	path := "/meetings/" + mid + "/attendees"
	original := items(t, first, "Attendees")
	if len(original) != 2 {
		t.Fatal("expected two initial attendees")
	}
	// An attendee added later is outside the original request.
	expect(t, l.call("POST", path, map[string]any{"ExternalUserId": "Carol"}), 200, "")
	for i, item := range original {
		id := str(item.(map[string]any)["AttendeeId"])
		expect(t, l.call("DELETE", path+"/"+id, nil), 204, "")
		replay := create()
		got, ok := replay.body["Attendees"].([]any)
		if !ok || len(got) != 1-i || replay.body["Meeting"].(map[string]any)["MeetingId"] != mid {
			t.Fatalf("replay after deletion %d returned %d attendees or a different meeting", i+1, len(got))
		}
		if i == 0 {
			survivor := original[1].(map[string]any)
			a := got[0].(map[string]any)
			if a["AttendeeId"] != survivor["AttendeeId"] || a["JoinToken"] != survivor["JoinToken"] {
				t.Fatal("replay replaced the surviving attendee")
			}
		}
		if n := chimeCount(t, l.harness, "aws_chime_attendees"); n != 2-i {
			t.Fatalf("replay changed attendee count to %d", n)
		}
	}
}

func TestChimeMeetingRefusesWhatItCannotDo(t *testing.T) {
	l := newChimeLab(t)
	for name, extra := range map[string]map[string]any{
		"tags":          {"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"notifications": {"NotificationsConfiguration": map[string]any{"SnsTopicArn": "arn:aws:sns:us-east-1:000000000000:t"}},
		"replica":       {"PrimaryMeetingId": "11111111-1111-4111-8111-111111111111"},
		"dualstack":     {"MediaPlacementNetworkType": "DualStack"},
		"media region":  {"MediaRegion": "us-gov-west-1"},
		"unknown":       {"MediaRegion": "mars-1"},
		"reserved":      {"ExternalMeetingId": "AWS:x"},
		"pattern":       {"ExternalMeetingId": "a~b"},
		"nul":           {"ExternalMeetingId": "a\x00b"},
		"host control":  {"MeetingHostId": "h\x01"},
		"host reserved": {"MeetingHostId": "aws:host"},
		"fhd over 25":   {"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "FHD"}, "Attendee": map[string]any{"MaxCount": 26}}},
		"uhd over 25":   {"MeetingFeatures": map[string]any{"Content": map[string]any{"MaxResolution": "UHD"}, "Attendee": map[string]any{"MaxCount": 250}}},
		"tenant chars":  {"TenantIds": []string{"has space"}},
		"tenant repeat": {"TenantIds": []string{"abbbbc"}},
		"attendee":      {"Attendees": []any{map[string]any{"ExternalUserId": "aws:me"}}},
	} {
		op := "/meetings"
		if _, ok := extra["Attendees"]; ok {
			op += "?operation=create-attendees"
		}
		r := l.call("POST", op, chimeMeetingInput("refused", extra))
		if r.status != 400 || r.code() != "BadRequestException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if n := chimeCount(t, l.harness, "aws_chime_meetings"); n != 0 {
		t.Fatalf("refusals stored %d meetings", n)
	}
	if len(l.policy.calls) != 0 {
		t.Fatalf("refusals reached authorization: %v", l.policy.calls)
	}
	l.meeting("fhd-25", map[string]any{"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "FHD"}, "Attendee": map[string]any{"MaxCount": 25}}})
	// The repeated-character rule counts four in a row, not three.
	l.meeting("tenants", map[string]any{"TenantIds": []string{"abbbc", "a-b_c!@#$"}, "ExternalMeetingId": "Ünïcode (x) [y] «z» 'q' \"r\" #1"})
	// Requests signed for a Region without a meetings endpoint are refused.
	expect(t, l.in("eu-west-1", "POST", "/meetings", "", chimeMeetingInput("x", nil)), 400, "BadRequestException")
	expect(t, l.call("POST", "/meetings/11111111-1111-4111-8111-111111111111/attendees", map[string]any{"ExternalUserId": "aws:x"}), 400, "BadRequestException")
	expect(t, l.call("POST", "/meetings/11111111-1111-4111-8111-111111111111/attendees?operation=batch-create", map[string]any{"Attendees": []any{map[string]any{"ExternalUserId": "ok"}, map[string]any{"ExternalUserId": "bad*"}}}), 400, "BadRequestException")
}

func TestChimeAttendeeCapabilityCornerCases(t *testing.T) {
	l := newChimeLab(t)
	noVideo := str(l.meeting("nv", map[string]any{"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "None"}, "Content": map[string]any{"MaxResolution": "None"}}})["MeetingId"])
	open := str(l.meeting("open", nil)["MeetingId"])
	caps := func(a, v, c string) map[string]any { return map[string]any{"Audio": a, "Video": v, "Content": c} }
	for _, tc := range []struct {
		meeting string
		caps    map[string]any
		ok      bool
	}{
		{noVideo, caps("SendReceive", "Receive", "None"), false},
		{noVideo, caps("SendReceive", "None", "Send"), false},
		{noVideo, caps("SendReceive", "None", "None"), true},
		{open, caps("None", "Send", "Receive"), false},
		{open, caps("None", "None", "SendReceive"), false},
		{open, caps("None", "Receive", "Receive"), true},
		{open, caps("None", "SendReceive", "Send"), true},
		{open, caps("None", "None", "Send"), true},
	} {
		r := l.call("POST", "/meetings/"+tc.meeting+"/attendees", map[string]any{"ExternalUserId": fmt.Sprintf("u-%v-%v-%v", tc.caps["Audio"], tc.caps["Video"], tc.caps["Content"]) + tc.meeting[:4], "Capabilities": tc.caps})
		if tc.ok != (r.status == 200) {
			t.Errorf("%v on %s: %d %s", tc.caps, tc.meeting, r.status, r.raw)
		}
	}
	id := str(l.call("POST", "/meetings/"+noVideo+"/attendees", map[string]any{"ExternalUserId": "plain"}).body["Attendee"].(map[string]any)["AttendeeId"])
	before := chimeCount(t, l.harness, "aws_chime_attendees WHERE capabilities IS NULL")
	expect(t, l.call("PUT", "/meetings/"+noVideo+"/attendees/"+id+"/capabilities", map[string]any{"Capabilities": caps("Send", "Receive", "None")}), 400, "BadRequestException")
	expect(t, l.call("PUT", "/meetings/"+noVideo+"/attendees/capabilities?operation=batch-update-except", map[string]any{
		"ExcludedAttendeeIds": []any{map[string]any{"AttendeeId": id}}, "Capabilities": caps("Send", "Receive", "None")}), 400, "BadRequestException")
	if chimeCount(t, l.harness, "aws_chime_attendees WHERE capabilities IS NULL") != before {
		t.Fatal("a refused update changed capabilities")
	}
	expect(t, l.call("PUT", "/meetings/"+noVideo+"/attendees/11111111-1111-4111-8111-111111111111/capabilities", map[string]any{"Capabilities": caps("Send", "None", "None")}), 404, "NotFoundException")
	expect(t, l.call("PUT", "/meetings/11111111-1111-4111-8111-111111111111/attendees/capabilities?operation=batch-update-except", map[string]any{
		"ExcludedAttendeeIds": []any{map[string]any{"AttendeeId": id}}, "Capabilities": caps("Send", "None", "None")}), 404, "NotFoundException")
}

func TestChimeMeetingLimits(t *testing.T) {
	l := newChimeLab(t)
	hd := str(l.meeting("fhd", map[string]any{"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "FHD"}}})["MeetingId"])
	uhd := str(l.meeting("uhd", map[string]any{"MeetingFeatures": map[string]any{"Content": map[string]any{"MaxResolution": "UHD"}}})["MeetingId"])
	plain := str(l.meeting("plain", nil)["MeetingId"])
	batch := func(prefix string, n int) []any {
		var out []any
		for i := range n {
			out = append(out, map[string]any{"ExternalUserId": fmt.Sprintf("%s-%03d", prefix, i)})
		}
		return out
	}
	for _, m := range []string{hd, uhd} {
		expect(t, l.call("POST", "/meetings/"+m+"/attendees?operation=batch-create", map[string]any{"Attendees": batch("a", 25)}), 200, "")
		expect(t, l.call("POST", "/meetings/"+m+"/attendees", map[string]any{"ExternalUserId": "extra"}), 400, "LimitExceededException")
		// An existing attendee is still returned at the limit.
		expect(t, l.call("POST", "/meetings/"+m+"/attendees", map[string]any{"ExternalUserId": "a-000"}), 200, "")
	}
	for i := range 2 {
		expect(t, l.call("POST", "/meetings/"+plain+"/attendees?operation=batch-create", map[string]any{"Attendees": batch(fmt.Sprintf("p%d", i), 100)}), 200, "")
	}
	expect(t, l.call("POST", "/meetings/"+plain+"/attendees?operation=batch-create", map[string]any{"Attendees": batch("p2", 50)}), 200, "")
	before := chimeCount(t, l.harness, "aws_chime_attendees")
	expect(t, l.call("POST", "/meetings/"+plain+"/attendees?operation=batch-create", map[string]any{"Attendees": batch("p3", 1)}), 400, "LimitExceededException")
	if chimeCount(t, l.harness, "aws_chime_attendees") != before {
		t.Fatal("a refused batch stored attendees")
	}
	// The concurrent meeting limit counts this Region's meetings only.
	for i := 3; i < chimeConcurrentMeetings; i++ {
		l.meeting(fmt.Sprintf("bulk-%d", i), nil)
	}
	expect(t, l.call("POST", "/meetings", chimeMeetingInput("over", nil)), 400, "LimitExceededException")
	expect(t, l.in("ap-northeast-1", "POST", "/meetings", "", chimeMeetingInput("over", nil)), 200, "")
	expect(t, l.call("DELETE", "/meetings/"+plain, nil), 204, "")
	l.meeting("after-delete", nil)
}

func TestChimeMeetingAuthorizationAndRegions(t *testing.T) {
	l := newChimeLab(t)
	id := str(l.meeting("auth", nil)["MeetingId"])
	arn := "arn:aws:chime:us-east-1:000000000000:meeting/" + id
	missing := "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct{ action, method, path, resource string }{
		{"CreateMeeting", "POST", "/meetings", "*"},
		{"GetMeeting", "GET", "/meetings/" + id, arn},
		{"GetMeeting", "GET", "/meetings/" + missing, "arn:aws:chime:us-east-1:000000000000:meeting/" + missing},
		{"DeleteMeeting", "DELETE", "/meetings/" + id, arn},
		{"ListAttendees", "GET", "/meetings/" + id + "/attendees", arn},
		{"CreateAttendee", "POST", "/meetings/" + id + "/attendees", arn},
	} {
		l.policy.deny = map[string]bool{"chime:" + tc.action + " " + tc.resource: true}
		var input any
		switch tc.action {
		case "CreateMeeting":
			input = chimeMeetingInput("denied", nil)
		case "CreateAttendee":
			input = map[string]any{"ExternalUserId": "denied"}
		}
		r := l.call(tc.method, tc.path, input)
		expect(t, r, 403, "ForbiddenException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Fatalf("%s decision %q", tc.action, r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	l.policy.deny = map[string]bool{}
	// Implicit deny is refused alike; the meeting is untouched.
	l.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "chime:DeleteMeeting" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, l.call("DELETE", "/meetings/"+id, nil), 403, "ForbiddenException")
	expect(t, l.call("GET", "/meetings/"+id, nil), 200, "")
	l.engine.cfg.Authorize = l.policy.authorize
	if chimeCount(t, l.harness, "aws_chime_attendees") != 0 || chimeCount(t, l.harness, "aws_chime_meetings") != 1 {
		t.Fatal("refusals changed state")
	}
	// Regions are isolated: the meeting is not visible from Tokyo.
	expect(t, l.in("ap-northeast-1", "GET", "/meetings/"+id, "", nil), 404, "NotFoundException")
	expect(t, l.in("ap-northeast-1", "DELETE", "/meetings/"+id, "", nil), 404, "NotFoundException")
	expect(t, l.in("ap-northeast-1", "POST", "/meetings/"+id+"/attendees", "", map[string]any{"ExternalUserId": "xx"}), 404, "NotFoundException")
	expect(t, l.call("GET", "/meetings/"+id, nil), 200, "")
}

func TestChimeMeetingsSurviveRestart(t *testing.T) {
	l := newChimeLab(t)
	id := str(l.meeting("restart", map[string]any{"MeetingFeatures": map[string]any{"Attendee": map[string]any{"MaxCount": 2}}})["MeetingId"])
	a := l.call("POST", "/meetings/"+id+"/attendees", map[string]any{"ExternalUserId": "keep"})
	engine, err := New(l.db, l.engine.cfg, []*Service{chimeVoice, chimeIdentity, chimeMeetingsService, chimeMessagingService})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	got := l.call("GET", "/meetings/"+id+"/attendees/"+str(a.body["Attendee"].(map[string]any)["AttendeeId"]), nil)
	expect(t, got, 200, "")
	if got.body["Attendee"].(map[string]any)["JoinToken"] != a.body["Attendee"].(map[string]any)["JoinToken"] {
		t.Fatal("join token changed across restart")
	}
	if l.call("GET", "/meetings/"+id, nil).body["Meeting"].(map[string]any)["MeetingFeatures"].(map[string]any)["Attendee"].(map[string]any)["MaxCount"] != json.Number("2") {
		t.Fatal("features changed across restart")
	}
	expect(t, l.call("POST", "/meetings/"+id+"/attendees?operation=batch-create", map[string]any{"Attendees": []any{map[string]any{"ExternalUserId": "aa"}, map[string]any{"ExternalUserId": "bb"}}}), 400, "LimitExceededException")
	// A damaged stored row answers 500 and stays as it was.
	if _, err := l.db.Exec("UPDATE aws_chime_meetings SET features='not json' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("GET", "/meetings/"+id, nil), 500, "")
	if _, err := l.db.Exec("UPDATE aws_chime_meetings SET features='{}' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := l.db.Exec("UPDATE aws_chime_attendees SET capabilities='[' WHERE meeting=?", id); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("GET", "/meetings/"+id+"/attendees", nil), 500, "")
}

func TestChimeConcurrentAttendeeCreatesNeverFail(t *testing.T) {
	l := newChimeLab(t)
	id := str(l.meeting("race", map[string]any{"MeetingFeatures": map[string]any{"Attendee": map[string]any{"MaxCount": 5}}})["MeetingId"])
	var wg sync.WaitGroup
	statuses := make(chan int, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := l.call("POST", "/meetings/"+id+"/attendees", map[string]any{"ExternalUserId": fmt.Sprintf("user-%d", i%8)})
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 && s != 400 {
			t.Fatalf("concurrent create answered %d", s)
		}
	}
	if n := chimeCount(t, l.harness, "aws_chime_attendees"); n != 5 {
		t.Fatalf("%d attendees exceed MaxCount 5", n)
	}
	if !strings.HasPrefix(l.call("GET", "/meetings/"+id+"/attendees", nil).raw, "{") {
		t.Fatal("list failed")
	}
}

// TestChimeMeetingsRegionGate refuses an otherwise valid meeting signed for a
// Region the simulator serves but the meetings control plane does not.
func TestChimeMeetingsRegionGate(t *testing.T) {
	l := newChimeLab(t)
	l.engine.cfg.Regions = append(l.engine.cfg.Regions, "eu-west-1", "us-west-2")
	r := l.in("eu-west-1", "POST", "/meetings", "", chimeMeetingInput("token-eu-west-1", nil))
	if r.status != 400 || r.code() != "BadRequestException" || !strings.Contains(r.raw, "meetings has no endpoint in eu-west-1") {
		t.Fatalf("eu-west-1: %d %s", r.status, r.raw)
	}
	expect(t, l.in("us-west-2", "POST", "/meetings", "", chimeMeetingInput("token-us-west-2", nil)), 200, "")
	if n := chimeCount(t, l.harness, "aws_chime_meetings"); n != 1 {
		t.Fatalf("meetings %d", n)
	}
}

// TestChimeReachableRefusals covers refusals a client reaches on paths the
// lifecycle tests do not: capabilities refused at creation, attendee calls
// on a missing meeting, and a user's metadata on describe.
func TestChimeReachableRefusals(t *testing.T) {
	l := newChimeLab(t)
	noVideo := str(l.meeting("nv", map[string]any{"MeetingFeatures": map[string]any{"Video": map[string]any{"MaxResolution": "None"}}})["MeetingId"])
	bad := map[string]any{"Audio": "SendReceive", "Video": "SendReceive", "Content": "None"}
	expect(t, l.call("POST", "/meetings/"+noVideo+"/attendees", map[string]any{"ExternalUserId": "ab", "Capabilities": bad}), 400, "BadRequestException")
	r := l.call("POST", "/meetings/"+noVideo+"/attendees?operation=batch-create", map[string]any{"Attendees": []any{map[string]any{"ExternalUserId": "ab", "Capabilities": bad}}})
	if r.status == 200 && len(r.body["Attendees"].([]any)) != 0 || r.status != 200 && r.status != 400 {
		t.Fatalf("batch refused capabilities: %d %s", r.status, r.raw)
	}
	if n := chimeCount(t, l.harness, "aws_chime_attendees"); n != 0 {
		t.Fatalf("refused capabilities stored %d attendees", n)
	}
	missing := "11111111-1111-4111-8111-111111111111"
	expect(t, l.call("GET", "/meetings/"+missing+"/attendees/22222222-2222-4222-8222-222222222222", nil), 404, "NotFoundException")
	expect(t, l.call("DELETE", "/meetings/"+missing+"/attendees/22222222-2222-4222-8222-222222222222", nil), 404, "NotFoundException")
	app := l.appInstance("app")
	r = l.call("POST", "/app-instance-users", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "meta", "Name": "Meta", "Metadata": "role=lead", "ClientRequestToken": "token-meta"})
	expect(t, r, 201, "")
	described := l.call("GET", "/app-instance-users/"+chimeEsc(str(r.body["AppInstanceUserArn"])), nil)
	if user := described.body["AppInstanceUser"].(map[string]any); user["Metadata"] != "role=lead" {
		t.Fatalf("metadata %v", user)
	}
}

// TestChimeStorageFaultsFailCleanly makes SQLite refuse each write and read
// of the Chime tables and checks that the request answers HTTP 500 and the
// stored state is unchanged.
func TestChimeStorageFaultsFailCleanly(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice, bob := l.user(app, "alice"), l.user(app, "bob")
	ch := l.channel(alice, app, "c1", nil)
	m := str(l.meeting("m1", nil)["MeetingId"])
	a := l.call("POST", "/meetings/"+m+"/attendees", map[string]any{"ExternalUserId": "first"})
	expect(t, a, 200, "")
	attendee := str(a.body["Attendee"].(map[string]any)["AttendeeId"])
	snapshot := func() string {
		var out string
		for _, table := range []string{"aws_chime_meetings", "aws_chime_attendees", "aws_chime_app_users", "aws_chime_channels", "aws_chime_memberships"} {
			out += fmt.Sprint(chimeCount(t, l.harness, table))
		}
		return out
	}
	before := snapshot()
	cases := []struct {
		trigger, method, path, bearer string
		in                            any
	}{
		{"BEFORE INSERT ON aws_chime_meetings", "POST", "/meetings", "", chimeMeetingInput("fault-meeting", nil)},
		{"BEFORE INSERT ON aws_chime_attendees", "POST", "/meetings/" + m + "/attendees", "", map[string]any{"ExternalUserId": "second"}},
		{"BEFORE INSERT ON aws_chime_attendees", "POST", "/meetings/" + m + "/attendees?operation=batch-create", "", map[string]any{"Attendees": []any{map[string]any{"ExternalUserId": "third"}}}},
		{"BEFORE INSERT ON aws_chime_attendees", "POST", "/meetings?operation=create-attendees", "", map[string]any{"ClientRequestToken": "fault-with", "MediaRegion": "us-east-1", "ExternalMeetingId": "with", "Attendees": []any{map[string]any{"ExternalUserId": "x1"}}}},
		{"BEFORE DELETE ON aws_chime_attendees", "DELETE", "/meetings/" + m + "/attendees/" + attendee, "", nil},
		{"BEFORE DELETE ON aws_chime_meetings", "DELETE", "/meetings/" + m, "", nil},
		{"BEFORE UPDATE ON aws_chime_attendees", "PUT", "/meetings/" + m + "/attendees/" + attendee + "/capabilities", "", map[string]any{"Capabilities": map[string]any{"Audio": "Receive", "Video": "None", "Content": "None"}}},
		{"BEFORE INSERT ON aws_chime_app_users", "POST", "/app-instance-users", "", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "carol", "Name": "Carol", "ClientRequestToken": "token-carol"}},
		{"BEFORE DELETE ON aws_chime_app_users", "DELETE", "/app-instance-users/" + chimeEsc(bob), "", nil},
		{"BEFORE INSERT ON aws_chime_channels", "POST", "/channels", alice, map[string]any{"AppInstanceArn": app, "Name": "c2", "ClientRequestToken": "token-c2"}},
		{"BEFORE INSERT ON aws_chime_memberships", "POST", "/channels", alice, map[string]any{"AppInstanceArn": app, "Name": "c3", "ClientRequestToken": "token-c3", "MemberArns": []any{bob}}},
		{"BEFORE INSERT ON aws_chime_memberships", "POST", "/channels/" + chimeEsc(ch) + "/memberships", alice, map[string]any{"MemberArn": bob, "Type": "DEFAULT"}},
		{"BEFORE DELETE ON aws_chime_channels", "DELETE", "/channels/" + chimeEsc(ch), alice, nil},
	}
	for _, tc := range cases {
		if _, err := l.db.Exec("CREATE TRIGGER chime_fault " + tc.trigger + " BEGIN SELECT RAISE(ABORT,'injected fault'); END"); err != nil {
			t.Fatal(err)
		}
		r := l.in("us-east-1", tc.method, tc.path, tc.bearer, tc.in)
		if r.status != 500 {
			t.Errorf("%s %s with %s: %d %s", tc.method, tc.path, tc.trigger, r.status, r.raw)
		}
		if _, err := l.db.Exec("DROP TRIGGER chime_fault"); err != nil {
			t.Fatal(err)
		}
		if got := snapshot(); got != before {
			t.Fatalf("%s changed state %s -> %s", tc.trigger, before, got)
		}
	}
	// Reads fail cleanly when a table cannot be read.
	for _, table := range []string{"aws_chime_memberships", "aws_chime_attendees"} {
		if _, err := l.db.Exec("ALTER TABLE " + table + " RENAME TO " + table + "_hidden"); err != nil {
			t.Fatal(err)
		}
		for _, call := range []struct{ method, path, bearer string }{
			{"GET", "/meetings/" + m + "/attendees", ""},
			{"GET", "/meetings/" + m + "/attendees/" + attendee, ""},
			{"GET", "/channels/" + chimeEsc(ch) + "/memberships", alice},
			{"GET", "/channels?app-instance-arn=" + chimeEsc(app), alice},
			{"GET", "/app-instance-users?app-instance-arn=" + chimeEsc(app), ""},
		} {
			r := l.in("us-east-1", call.method, call.path, call.bearer, nil)
			if r.status != 500 && r.status/100 != 2 {
				t.Errorf("%s %s without %s: %d %s", call.method, call.path, table, r.status, r.raw)
			}
		}
		if _, err := l.db.Exec("ALTER TABLE " + table + "_hidden RENAME TO " + table); err != nil {
			t.Fatal(err)
		}
	}
	if got := snapshot(); got != before {
		t.Fatalf("reads changed state %s -> %s", before, got)
	}
}

// TestChimeCanceledRequestsChangeNothing sends creates on a context that is
// already canceled, as a client that gave up or timed out would, and checks
// that nothing is stored.
func TestChimeCanceledRequestsChangeNothing(t *testing.T) {
	l := newChimeLab(t)
	app := l.appInstance("app")
	alice := l.user(app, "alice")
	m := str(l.meeting("m1", nil)["MeetingId"])
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	send := func(method, path, bearer string, input any) {
		body, _ := json.Marshal(input)
		req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
		sign(req, "chime", "us-east-1")
		if bearer != "" {
			req.Header.Set("x-amz-chime-bearer", bearer)
		}
		if r := l.do(req); r.status/100 == 2 {
			t.Errorf("%s %s succeeded after cancellation: %s", method, path, r.raw)
		}
	}
	send("POST", "/meetings", "", chimeMeetingInput("canceled", nil))
	send("POST", "/meetings/"+m+"/attendees", "", map[string]any{"ExternalUserId": "late"})
	send("POST", "/app-instance-users", "", map[string]any{"AppInstanceArn": app, "AppInstanceUserId": "late", "Name": "Late", "ClientRequestToken": "token-late"})
	send("POST", "/channels", alice, map[string]any{"AppInstanceArn": app, "Name": "late", "ClientRequestToken": "token-late"})
	for table, want := range map[string]int{"aws_chime_meetings": 1, "aws_chime_attendees": 0, "aws_chime_app_users": 1, "aws_chime_channels": 0} {
		if n := chimeCount(t, l.harness, table); n != want {
			t.Fatalf("%s has %d rows after canceled requests, want %d", table, n, want)
		}
	}
}
