package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mpTestSegment is a transport stream of one H.264 program and fill packets.
func mpTestSegment(fill byte, packets int) []byte {
	section := func(pid byte, body ...byte) []byte {
		packet := append([]byte{0x47, 0x40, pid, 0x10, 0}, body...)
		return append(packet, bytes.Repeat([]byte{0xff}, 188-len(packet))...)
	}
	out := section(0, 0x00, 0xb0, 13, 0, 1, 0xc1, 0, 0, 0, 1, 0xe0, 0x10, 0, 0, 0, 0)
	out = append(out, section(0x10, 0x02, 0xb0, 18, 0, 1, 0xc1, 0, 0, 0xe1, 0, 0xf0, 0, 0x1b, 0xe1, 0, 0xf0, 0, 0, 0, 0, 0)...)
	for range packets {
		out = append(out, append([]byte{0x47, 0x01, 0x00, 0x10}, bytes.Repeat([]byte{fill}, 184)...)...)
	}
	return out
}

type mpHost struct {
	*harness
	ingest, play string
}

func newMPHost(t *testing.T, endpoint map[string]any) *mpHost {
	h := newHarness(t, mediaPackage)
	h.ctx = context.WithValue(context.Background(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
	created := h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"})
	expect(t, created, 200, "")
	ingest := lookupPath(created.body, "hlsIngest.ingestEndpoints").([]any)[0].(map[string]any)
	if ingest["username"] != nil || ingest["password"] != nil {
		t.Fatal("a credential was returned")
	}
	m := &mpHost{harness: h, ingest: str(ingest["url"])}
	limits := mpLimits
	t.Cleanup(func() {
		if mpLimits = limits; len(h.engine.mediaPackage.arriving) != 0 || len(h.engine.mediaPackage.waiting) != 0 {
			t.Error("an answered request keeps its memory or its place")
		}
	})
	m.play = m.endpoint("web", endpoint)
	return m
}

func (m *mpHost) endpoint(id string, extra map[string]any) string {
	created := m.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint(id, "live", extra))
	expect(m.t, created, 200, "")
	return strings.TrimSuffix(str(created.body["url"]), ".m3u8")
}

func (m *mpHost) send(method, url string, body []byte, want int) string {
	m.t.Helper()
	got := m.do(httptest.NewRequest(method, url, bytes.NewReader(body)))
	if got.status != want {
		m.t.Fatalf("%s %s: want %d got %d %s", method, url, want, got.status, got.raw)
	}
	return got.raw
}

// list sends segments first to last, two seconds apart, each with the
// playlist of the last three.
func (m *mpHost) list(first, last int, tail string) {
	m.t.Helper()
	for i := first; i <= last; i++ {
		m.now = m.now.Add(2 * time.Second)
		m.send("PUT", fmt.Sprintf("%s-a-%d.ts", m.ingest, i), mpTestSegment(byte(i), 20), 201)
		from := max(first, i-2)
		text := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", from)
		for n := from; n <= i; n++ {
			text += fmt.Sprintf("#EXT-X-UNKNOWN:1\n#EXT-X-CUE-OUT:%d\n#EXTINF:2.0,\nchannel-a-%d.ts\n", n, n)
		}
		if i == last {
			text += tail
		}
		m.send("PUT", m.ingest+"-a.m3u8", []byte(text), 201)
	}
}

// mpTestPlaylist lists segments of two seconds, between tags.
func mpTestPlaylist(sequence int, lines ...string) []byte {
	text := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
	for _, line := range lines {
		if line[0] != '#' {
			line = "#EXTINF:2,\nchannel" + line + ".ts"
		}
		text += line + "\n"
	}
	return []byte(text)
}

// shows checks a delivered media playlist: its EXT-X-DISCONTINUITY-SEQUENCE and
// segment numbers, with | for a discontinuity.
func (m *mpHost) shows(rendition int, want string) {
	m.t.Helper()
	got := []string{}
	for _, line := range strings.Split(m.send("GET", fmt.Sprintf("%s_%d.m3u8", m.play, rendition), nil, 200), "\n") {
		if sequence, ok := strings.CutPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"); ok {
			got = append(got, sequence+":")
		} else if number, ok := strings.CutPrefix(line, fmt.Sprintf("index_%d_", rendition)); ok {
			got = append(got, strings.TrimSuffix(number, ".ts"))
		} else if line == "#EXT-X-DISCONTINUITY" {
			got = append(got, "|")
		} else if line == "#EXT-X-ENDLIST" {
			got = append(got, "end")
		}
	}
	if strings.Join(got, " ") != want {
		m.t.Fatalf("got %s want %s", got, want)
	}
}

const mpTestMaster = "#EXTM3U\n#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=800000,CODECS=\"avc1.42c01e,mp4a.40.2\"\nchannel-a.m3u8\n"

func TestMediaPackageDeliversWhatTheEncoderSent(t *testing.T) {
	m := newMPHost(t, map[string]any{"hlsPackage": map[string]any{"playlistWindowSeconds": 6, "programDateTimeIntervalSeconds": 4, "adMarkers": "PASSTHROUGH"}, "startoverWindowSeconds": 60})
	delayed := m.endpoint("late", map[string]any{"hlsPackage": map[string]any{}, "timeDelaySeconds": 6})
	begin := m.now
	m.send("PUT", m.ingest+".m3u8", []byte(mpTestMaster), 201)
	m.send("GET", m.play+".m3u8", nil, 404)
	m.list(0, 3, "")
	if master := m.send("GET", m.play+".m3u8", nil, 200); !strings.HasSuffix(master, "#EXT-X-STREAM-INF:BANDWIDTH=800000,CODECS=\"avc1.42c01e,mp4a.40.2\"\nindex_1.m3u8\n") {
		t.Fatal(master)
	}
	at := func(seconds int) string { return begin.Add(time.Duration(seconds) * time.Second).Format(mpClock) }
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXT-X-DISCONTINUITY-SEQUENCE:0\n" +
		"#EXT-X-PROGRAM-DATE-TIME:" + at(2) + "\n#EXT-X-CUE-OUT:1\n#EXTINF:2,\nindex_1_2.ts\n#EXT-X-CUE-OUT:2\n#EXTINF:2,\nindex_1_3.ts\n" +
		"#EXT-X-PROGRAM-DATE-TIME:" + at(6) + "\n#EXT-X-CUE-OUT:3\n#EXTINF:2,\nindex_1_4.ts\n"
	if got := m.send("GET", m.play+"_1.m3u8", nil, 200); got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	if got := m.send("GET", m.play+"_1_1.ts", nil, 200); got != string(mpTestSegment(0, 20)) {
		t.Fatal("the segment changed")
	}
	if got := m.send("GET", delayed+"_1.m3u8", nil, 200); !strings.HasSuffix(got, "index_1_1.ts\n") {
		t.Fatalf("the time delay shows %s", got)
	}
	m.send("GET", delayed+"_1_2.ts", nil, 404)

	// A playlist that lists a segment that did not arrive changes nothing.
	mpLimits.arrival = 0
	m.send("PUT", m.ingest+"-a.m3u8", []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:3\n#EXTINF:2,\nchannel-a-3.ts\n#EXTINF:2,\nchannel-a-4.ts\n#EXT-X-ENDLIST\n"), 409)
	if got := m.send("GET", m.play+"_1.m3u8", nil, 200); got != want {
		t.Fatalf("got %s want %s", got, want)
	}

	// The encoder ends and starts again: one stream with a discontinuity.
	m.list(4, 4, "#EXT-X-ENDLIST\n")
	if got := m.send("GET", m.play+"_1.m3u8", nil, 200); !strings.HasSuffix(got, "index_1_5.ts\n#EXT-X-ENDLIST\n") {
		t.Fatal(got)
	}
	m.now = m.now.Add(10 * time.Second)
	m.list(0, 0, "")
	if got := m.send("GET", m.play+"_1.m3u8", nil, 200); !strings.HasSuffix(got, "index_1_5.ts\n#EXT-X-DISCONTINUITY\n#EXT-X-PROGRAM-DATE-TIME:"+at(20)+"\n#EXT-X-CUE-OUT:0\n#EXTINF:2,\nindex_1_6.ts\n") {
		t.Fatal(got)
	}
	shifted := m.send("GET", m.play+"_1.m3u8?start="+at(2)+"&end="+at(6), nil, 200)
	if strings.Count(shifted, "#EXTINF") != 2 || !strings.HasSuffix(shifted, "index_1_3.ts\n#EXT-X-ENDLIST\n") {
		t.Fatal(shifted)
	}
	m.send("GET", m.play+"_1.m3u8?start="+at(-60), nil, 404)
	m.send("GET", m.play+"_1.m3u8?aws.manifestfilter=video_codec:h264", nil, 400)

	// The channel takes its media along.
	for _, id := range []string{"web", "late"} {
		expect(t, m.mp("mediapackage", "us-east-1", "DELETE", "/origin_endpoints/"+id, nil), 202, "")
	}
	expect(t, m.mp("mediapackage", "us-east-1", "DELETE", "/channels/live", nil), 202, "")
	var left int
	if err := m.db.QueryRow("SELECT (SELECT count(*) FROM aws_mediapackage_segments)+(SELECT count(*) FROM aws_mediapackage_playlists)+(SELECT count(*) FROM aws_mediapackage_parts)+(SELECT count(*) FROM aws_mediapackage_channels)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	expect(t, m.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"}), 200, "")
	m.send("PUT", m.ingest+".m3u8", []byte(mpTestMaster), 404)
}

func TestMediaPackageTakesTheSameStreamAgain(t *testing.T) {
	m := newMPHost(t, map[string]any{"hlsPackage": map[string]any{"playlistWindowSeconds": 300}})
	mpLimits.arrival = 0
	m.send("PUT", m.ingest+".m3u8", []byte(mpTestMaster), 201)
	segment := func(i int) { m.send("PUT", fmt.Sprintf("%s-a-%d.ts", m.ingest, i), mpTestSegment(byte(i), 20), 201) }
	playlist := m.ingest + "-a.m3u8"
	const end = "#EXT-X-ENDLIST"
	m.list(0, 3, end+"\n")
	m.list(0, 3, "")
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8")
	m.list(0, 3, end+"\n")
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 end")
	// A retry of the last requests, and a playlist that a later one overtook.
	segment(1)
	segment(3)
	m.send("PUT", playlist, mpTestPlaylist(1, "-a-1", "-a-2", "-a-3", end), 201)
	m.send("PUT", playlist, mpTestPlaylist(1, "-a-1", "-a-2", "-a-3"), 201)
	m.send("PUT", playlist, mpTestPlaylist(0, "-a-0", "-a-1", "-a-2"), 201)
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 end")
	var unlisted int
	if err := m.db.QueryRow("SELECT count(*) FROM aws_mediapackage_segments WHERE rendition IS NULL").Scan(&unlisted); err != nil || unlisted != 0 {
		t.Fatal(unlisted, err)
	}
	// Everything again in one playlist, and the end in one of its own.
	for i := range 4 {
		segment(i)
	}
	m.send("PUT", playlist, mpTestPlaylist(0, "-a-0", "-a-1", "-a-2", "-a-3"), 201)
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 | 13 14 15 16")
	// Segment 4 is lost. The playlist that ends with it is refused; the next
	// goes on after it, and those that follow do not wait.
	m.send("PUT", playlist, mpTestPlaylist(2, "-a-2", "-a-3", "-a-4"), 409)
	segment(5)
	m.send("PUT", playlist, mpTestPlaylist(2, "-a-2", "-a-3", "-a-4", "-a-5"), 201)
	mpLimits.arrival, mpLimits.waiting = time.Hour, 2
	segment(6)
	m.send("PUT", playlist, mpTestPlaylist(2, "-a-2", "-a-3", "-a-4", "-a-5", "-a-6"), 201)
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 | 13 14 15 16 | 17 18")
	// The last two again, for this playlist and not for another.
	segment(5)
	segment(6)
	mpLimits.arrival = 0
	m.send("PUT", m.ingest+"-new.m3u8", mpTestPlaylist(3, "-a-3", "-a-6"), 409)
	m.send("PUT", playlist, mpTestPlaylist(3, "-a-3", "-a-4", "-a-5", "-a-6"), 201)
	m.send("PUT", playlist, mpTestPlaylist(7, end), 201)
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 | 13 14 15 16 | 17 18 end")
	// Segment 1 of the next run may still come: that of an earlier run is another.
	segment(0)
	segment(2)
	missing := mpTestPlaylist(0, "-a-0", "-a-1", "-a-2")
	mpLimits.arrival = time.Hour
	wait := func() (leave func(), status chan int) {
		ctx, leave := context.WithCancel(m.ctx)
		status = make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			m.engine.ServeHTTP(w, httptest.NewRequest("PUT", playlist, bytes.NewReader(missing)).WithContext(ctx))
			status <- w.Code
		}()
		return leave, status
	}
	waits := func(connected bool) {
		t.Helper()
		for range 10000 {
			found := false
			m.engine.mediaPackage.mu.Lock()
			for w := range m.engine.mediaPackage.waiting {
				found = found || w.name != "" && (w.ctx.Err() == nil) == connected
			}
			m.engine.mediaPackage.mu.Unlock()
			if found {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("no playlist waits")
	}
	leave, first := wait()
	waits(true)
	m.send("PUT", playlist, missing, 503)
	leave()
	waits(false)
	leave, second := wait()
	waits(true)
	leave()
	segment(1)
	if a, b := <-first, <-second; a != 503 || b != 201 {
		t.Fatal(a, b)
	}
	// The only playlist of the same run again overtakes one of its segments.
	for overtaken := range 3 {
		for i := range 3 {
			if i != overtaken {
				segment(i)
			}
		}
		_, status := wait()
		waits(true)
		segment(overtaken)
		if got := <-status; got != 201 {
			t.Fatal(overtaken, got)
		}
	}
	m.shows(1, "0: 1 2 3 4 | 5 6 7 8 | 9 10 11 12 | 13 14 15 16 | 17 18 | 19 20 21 | 22 23 24 | 25 26 27 | 28 29 30")
	var overlaps int
	if err := m.db.QueryRow("SELECT count(*) FROM aws_mediapackage_segments AS a JOIN aws_mediapackage_segments AS b ON b.number=a.number+1 WHERE b.at_ms<a.at_ms+1000*a.duration").Scan(&overlaps); err != nil || overlaps != 0 {
		t.Fatal(overlaps, err)
	}
	// The next run loses segment 1; the one held is of the run before.
	mpLimits.arrival = 0
	segment(0)
	m.send("PUT", playlist, mpTestPlaylist(0, "-a-0"), 201)
	m.send("PUT", playlist, mpTestPlaylist(0, "-a-0", "-a-1"), 409)

	// Another name is another rendition; its URLs were never used before. It
	// may begin with segments sent before the channel took part.
	rename := func(name string) {
		m.send("PUT", m.ingest+".m3u8", []byte(strings.Replace(mpTestMaster, "channel-a.m3u8", name, 1)), 201)
	}
	rename("channel-b.m3u8")
	segment(8)
	segment(9)
	long := []string{"-a-7", "-a-8"}
	for i := range 150 {
		long = append(long, fmt.Sprintf("-lost-%d", i))
	}
	m.send("PUT", m.ingest+"-b.m3u8", mpTestPlaylist(7, append(long, "-a-9")...), 201)
	m.shows(2, "0: 1 | 2")
	// The only playlist of each rendition of a presentation comes at its end.
	rename("channel-a.m3u8")
	m.send("PUT", m.ingest+"-c-0.ts", mpTestSegment(1, 1), 201)
	for i := range 4 {
		if m.now = m.now.Add(4 * time.Minute); i != 1 {
			segment(i)
		}
	}
	m.send("PUT", playlist, mpTestPlaylist(0, "-a-0", "-a-1", "-a-2", "-a-3", end), 201)
	m.send("PUT", m.ingest+"-c.m3u8", mpTestPlaylist(0, "-c-0", end), 201)
	m.shows(3, "0: 1 | 2 3 end")
	// The next segment with the same name and content, one with other content, and
	// one with another name.
	segment(3)
	m.send("PUT", playlist, mpTestPlaylist(4, "-a-3"), 201)
	m.send("PUT", m.ingest+"-a-3.ts", mpTestSegment(90, 20), 201)
	m.send("PUT", playlist, mpTestPlaylist(4, "-a-3", end), 201)
	segment(6)
	m.send("PUT", playlist, mpTestPlaylist(5, "-a-6"), 201)
	m.send("PUT", m.ingest+"-a-5.ts", mpTestSegment(6, 20), 201)
	m.send("PUT", playlist, mpTestPlaylist(5, "-a-5"), 201)
	m.shows(3, "0: 1 | 2 3 | 4 | 5 | 6 | 7")
	m.send("GET", m.play+"_1_1.ts", nil, 404)
}

// TestMediaPackageShares takes the places and the memory that ingest requests
// share: each channel gets half of what the others leave.
func TestMediaPackageShares(t *testing.T) {
	limits := mpLimits
	t.Cleanup(func() { mpLimits = limits })
	mpLimits.arriving, mpLimits.waiting = 100, 8
	m := &mpIngesting{}
	for i, step := range []struct {
		owner, bytes int64
		ok           bool
	}{{1, 50, true}, {1, 1, false}, {2, 25, true}, {2, 1, false}, {1, -50, true}, {2, 25, true}, {2, 1, false}, {2, -50, true}, {1, 51, false}} {
		if m.room(step.owner, step.bytes) != step.ok {
			t.Errorf("step %d", i)
		}
	}
	ctx, leave := context.WithCancel(t.Context())
	first := m.wait(ctx, 1)
	for range 3 {
		m.wait(t.Context(), 1)
	}
	full, other := m.wait(t.Context(), 1), m.wait(t.Context(), 2)
	if full != nil || other == nil || other.turn == first.turn || m.wait(t.Context(), 2) == nil || m.wait(t.Context(), 2) != nil {
		t.Error("a channel has another number of places than its share")
	}
	leave()
	if w := m.wait(t.Context(), 1); w == nil || w.turn != first.turn {
		t.Fatal("no place, or another turn")
	}
	<-first.gone
}

// TestMediaPackageDetails covers one rule per line that no other test needs.
func TestMediaPackageDetails(t *testing.T) {
	m := newMPHost(t, map[string]any{"hlsPackage": map[string]any{"playlistWindowSeconds": 2, "programDateTimeIntervalSeconds": 60, "useAudioRenditionGroup": true,
		"streamSelection": map[string]any{"streamOrder": "VIDEO_BITRATE_DESCENDING"}}})
	mpLimits.arrival = 0
	m.send("PUT", m.ingest+".m3u8", []byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"s\",NAME=\"x\",DEFAULT=NO,URI=\"channel-c.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"s\",NAME=\"y\",DEFAULT=YES,URI=\"channel-d.m3u8\"\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"s\"\nchannel-a.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2,AUDIO=\"s\"\nchannel-b.m3u8\n"), 201)
	for i := range mpStreams {
		name := fmt.Sprintf("%s-%c", m.ingest, 'a'+i)
		m.send("PUT", name+"-0.ts", mpTestSegment(byte(i), 20), 201)
		m.send("PUT", name+".m3u8", mpTestPlaylist(0, "#EXT-X-PROGRAM-DATE-TIME:2026-01-01T00:00:00Z", fmt.Sprintf("-%c-0", 'a'+i)), 201)
	}
	m.send("PUT", m.ingest+"-z.m3u8", mpTestPlaylist(0, "-a-0"), 429)
	if got, want := m.send("GET", m.play+".m3u8", nil, 200), "#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"s\",NAME=\"x\",DEFAULT=YES,AUTOSELECT=YES,URI=\"index_3.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"s\",NAME=\"y\",URI=\"index_4.m3u8\"\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=2,AUDIO=\"s\"\nindex_2.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"s\"\nindex_1.m3u8\n"; got != want {
		t.Fatalf("got %s want %s", got, want)
	}

	// Three target durations, discontinuities of the encoder and its clock.
	big := mpTestSegment(9, 3000)
	for i := 1; i < 5; i++ {
		m.send("PUT", fmt.Sprintf("%s-a-%d.ts", m.ingest, i), big, 201)
	}
	m.send("PUT", m.ingest+"-a.m3u8", mpTestPlaylist(0, "-a-0", "#EXT-X-DISCONTINUITY", "-a-1", "-a-2", "-a-3"), 201)
	m.shows(1, "1: 2 3 4")
	if got := m.send("GET", m.play+"_1.m3u8", nil, 200); !strings.Contains(got, "#EXT-X-PROGRAM-DATE-TIME:2026-01-01T00:00:02") {
		t.Fatal(got)
	}
	m.send("PUT", m.ingest+"-a.m3u8", mpTestPlaylist(9, "-a-4"), 201)
	m.shows(1, "1: 3 4 | 5")

	// A period keeps what lies between, when the clock of the encoder goes back.
	shift := m.endpoint("shift", map[string]any{"startoverWindowSeconds": 60, "hlsPackage": map[string]any{"useAudioRenditionGroup": true}})
	at := func(second int) string { return fmt.Sprintf("2026-01-01T00:00:%02dZ", second) }
	clock := []string{}
	for i, second := range []int{20, 4, 30} {
		m.send("PUT", fmt.Sprintf("%s-b-%d.ts", m.ingest, i+1), mpTestSegment(byte(i), 1), 201)
		clock = append(clock, "#EXT-X-DISCONTINUITY", "#EXT-X-PROGRAM-DATE-TIME:"+at(second), fmt.Sprintf("-b-%d", i+1))
	}
	m.send("PUT", m.ingest+"-b.m3u8", mpTestPlaylist(1, clock...), 201)
	if got := m.send("GET", shift+"_2.m3u8?start="+at(20)+"&end="+at(32), nil, 200); strings.Count(got, "#EXTINF") != 3 {
		t.Fatal(got)
	}

	// Content is stored in parts.
	get := func(url string, headers ...string) reply {
		r := httptest.NewRequest("GET", url, nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		return m.do(r)
	}
	if whole, part := get(m.play+"_1_5.ts").raw, get(m.play+"_1_5.ts", "Range", "bytes=262000-262200").raw; whole != string(big) || part != string(big[262000:262201]) {
		t.Fatalf("%d and %d bytes", len(whole), len(part))
	}

	if got := get(m.play+".m3u8", "X-Simulator-Region", "ap-northeast-1"); got.status != 400 {
		t.Fatal(got.status, got.raw)
	}
	slash := m.endpoint("slash", map[string]any{"manifestName": "a/b", "hlsPackage": map[string]any{}})
	if got := m.send("GET", slash+".m3u8", nil, 501); !strings.Contains(got, "ManifestName") {
		t.Fatal(got)
	}

	count := func(name string) (n int) {
		if err := m.db.QueryRow("SELECT count(*) FROM aws_mediapackage_segments WHERE name=?", name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	m.send("PUT", m.ingest+"-x.ts", mpTestSegment(1, 1), 201)
	unlisted := func(x, y int) {
		t.Helper()
		if count("channel-x.ts") != x || count("channel-y.ts") != y {
			t.Fatalf("%d and %d unlisted segments", count("channel-x.ts"), count("channel-y.ts"))
		}
	}
	// It goes 10 minutes after the last segment of its channel, or when a
	// playlist lists segments that are 10 minutes younger.
	later := func(minutes int, name string) {
		m.now = m.now.Add(time.Duration(minutes) * time.Minute)
		m.send("PUT", m.ingest+name, mpTestSegment(1, 1), 201)
	}
	later(9, "-y.ts")
	later(9, "-y.ts")
	unlisted(1, 1)
	m.send("PUT", m.ingest+"-b.m3u8", mpTestPlaylist(4, "-y"), 201)
	unlisted(0, 1)
	later(0, "-x.ts")
	later(11, "-y.ts")
	unlisted(0, 2)

	expect(t, m.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "other"}), 200, "")
	other := str(lookupPath(m.mp("mediapackage", "us-east-1", "GET", "/channels/other", nil).body, "hlsIngest.ingestEndpoints").([]any)[0].(map[string]any)["url"])
	for _, limit := range []struct {
		lower  func()
		url    string
		status int
		reason string
	}{
		{func() { mpLimits.arriving = 64 << 10 }, m.ingest, 503, "Send this one again"},
		{func() { mpLimits.storedBytes = int64(len(big)) }, other, 507, "other channels hold"},
		{func() { mpLimits.channelSegments = 20 }, m.ingest, 507, "live manifest"},
	} {
		limits := mpLimits
		limit.lower()
		if got := m.send("PUT", limit.url+"-w.ts", big, limit.status); !strings.Contains(got, limit.reason) {
			t.Error(got)
		}
		mpLimits = limits
	}

	// A caller without the permission does not learn what exists.
	absent := []string{strings.Replace(m.ingest, "/bGl2ZQ/", "/bm9uZQ/", 1) + "-x.ts", strings.Replace(m.play, "/d2Vi/", "/bm9uZQ/", 1) + ".m3u8"}
	m.send("PUT", absent[0], nil, 404)
	m.send("GET", absent[1], nil, 404)
	m.policy.deny = map[string]bool{mpIngestAction: true, mpEgressAction: true}
	m.send("PUT", absent[0], nil, 403)
	m.send("GET", absent[1], nil, 403)
}

func TestMediaPackageRefusesWhatItCannotDeliver(t *testing.T) {
	m := newMPHost(t, map[string]any{"whitelist": []any{"10.0.0.0/8"}})
	m.send("PUT", m.ingest+".m3u8", []byte(mpTestMaster), 201)
	m.list(0, 1, "")
	// httptest requests come from 192.0.2.1.
	m.send("GET", m.play+"_1.m3u8", nil, 403)
	for reason, setting := range map[string]map[string]any{
		"":                       {"whitelist": []any{"10.0.0.0/8", "192.0.2.0/24"}, "hlsPackage": map[string]any{"streamSelection": map[string]any{"minVideoBitsPerSecond": 800000}}},
		"DENY":                   {"origination": "DENY"},
		"leaves no variant":      {"hlsPackage": map[string]any{"streamSelection": map[string]any{"maxVideoBitsPerSecond": 799999}}},
		"Secrets Manager":        {"authorization": map[string]any{"cdnIdentifierSecret": mpSecret, "secretsRoleArn": mpRole}},
		"AdMarkers":              {"hlsPackage": map[string]any{"adMarkers": "DATERANGE"}},
		"I-frame":                {"hlsPackage": map[string]any{"includeIframeOnlyStream": true}},
		"UseAudioRenditionGroup": {"hlsPackage": map[string]any{"useAudioRenditionGroup": true}},
		"SegmentDurationSeconds": {"hlsPackage": map[string]any{"segmentDurationSeconds": 3}},
		"no HlsPackage":          {"description": "nothing packaged"},
	} {
		if len(setting) == 1 && setting["hlsPackage"] == nil && setting["description"] == nil {
			setting["hlsPackage"] = map[string]any{}
		}
		expect(t, m.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/web", setting), 200, "")
		got := m.do(httptest.NewRequest("GET", m.play+"_1.m3u8", nil))
		if (got.status == 200) != (reason == "") || !strings.Contains(str(got.body["message"]), reason) {
			t.Errorf("%v: %d %s", setting, got.status, got.raw)
		}
	}
	media := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n"
	encrypted, codec := mpTestSegment(1, 1), mpTestSegment(1, 1)
	encrypted[2*188+3] |= 0x80
	codec[188+5+12] = 0x03
	for _, bad := range []struct {
		file, body string
		want       int
	}{
		{"-x.ts", "text", 422}, {"-encrypted.ts", string(encrypted), 422}, {"-mp3.ts", string(codec), 422}, {"-x.m4s", "", 400},
		{".m3u8", media + "channel-a-0.ts\n", 422}, {"-key.m3u8", strings.Replace(media, "#EXTINF", "#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF", 1) + "channel-a-0.ts\n", 422},
		{"-up.m3u8", media + "../channel-a-0.ts\n", 422}, {"-host.m3u8", media + "http://example.test/channel-a-0.ts\n", 422}, {"-two.m3u8", media + "channel-a-0.ts\n", 409}, {"-end.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-ENDLIST\n", 409},
	} {
		m.send("PUT", m.ingest+bad.file, []byte(bad.body), bad.want)
	}
	m.policy.deny = map[string]bool{mpIngestAction: true, mpEgressAction: true}
	m.send("PUT", m.ingest+"-z.ts", mpTestSegment(1, 1), 403)
	m.send("GET", m.play+".m3u8", nil, 403)
}

func TestMediaPackageStorageKeepsLiveContent(t *testing.T) {
	size := int64(len(mpTestSegment(0, 20)))
	m := newMPHost(t, map[string]any{"hlsPackage": map[string]any{"playlistWindowSeconds": 2}, "startoverWindowSeconds": 40})
	held := func() (n int) {
		if err := m.db.QueryRow("SELECT count(*) FROM aws_mediapackage_segments").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// 40 seconds to start over, 2 windows of the 60 second minimum kept for
	// live players and one target duration, in segments of 2 seconds.
	m.list(0, 89, "")
	if n := held(); n != 81 {
		t.Fatalf("%d segments held", n)
	}
	mpLimits.channelBytes = 70*size + 70*100
	m.list(90, 90, "")
	if n := held(); n >= 81 || n < 61 {
		t.Fatalf("%d segments held in a full channel", n)
	}
	mpLimits.channelBytes = 30 * size
	if got := m.send("PUT", m.ingest+"-a-91.ts", mpTestSegment(91, 20), 507); !strings.Contains(got, "live manifest") {
		t.Fatal(got)
	}
	if n := held(); n < 61 {
		t.Fatalf("a refused segment removed live content: %d", n)
	}
	var state string
	if err := m.db.QueryRow("SELECT state FROM aws_mediapackage_playlists WHERE number=1").Scan(&state); err != nil || !json.Valid([]byte(state)) {
		t.Fatal(state, err)
	}
}
