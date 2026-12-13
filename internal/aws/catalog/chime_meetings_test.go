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
