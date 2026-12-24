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

const mpTestMaster = "#EXTM3U\n#EXT-X-STREAM-INF:PROGRAM-ID=1,BANDWIDTH=800000,CODECS=\"avc1.42c01e,mp4a.40.2\"\nchannel-a.m3u8\n"

func TestMediaPackageDeliversWhatTheEncoderSent(t *testing.T) {
	m := newMPHost(t, map[string]any{"hlsPackage": map[string]any{"playlistWindowSeconds": 6, "programDateTimeIntervalSeconds": 4, "adMarkers": "PASSTHROUGH"}, "startoverWindowSeconds": 60})
	delayed := m.endpoint("late", map[string]any{"hlsPackage": map[string]any{}, "timeDelaySeconds": 6})
	begin, arrival := m.now, mpArrival
	t.Cleanup(func() { mpArrival = arrival })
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
	mpArrival = 0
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
	if err := m.db.QueryRow("SELECT (SELECT count(*) FROM aws_mediapackage_segments)+(SELECT count(*) FROM aws_mediapackage_playlists)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	expect(t, m.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"}), 200, "")
	m.send("PUT", m.ingest+".m3u8", []byte(mpTestMaster), 404)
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
		{"-up.m3u8", media + "../channel-a-0.ts\n", 422}, {"-host.m3u8", media + "http://example.test/channel-a-0.ts\n", 422}, {"-two.m3u8", media + "channel-a-0.ts\n", 409},
	} {
		m.send("PUT", m.ingest+bad.file, []byte(bad.body), bad.want)
	}
	m.policy.deny = map[string]bool{mpIngestAction: true, mpEgressAction: true}
	m.send("PUT", m.ingest+"-z.ts", mpTestSegment(1, 1), 403)
	m.send("GET", m.play+".m3u8", nil, 403)
}

func TestMediaPackageStorageKeepsLiveContent(t *testing.T) {
	limit := mpChannelBytes
	t.Cleanup(func() { mpChannelBytes = limit })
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
	mpChannelBytes = 70*size + 70*100
	m.list(90, 90, "")
	if n := held(); n >= 81 || n < 61 {
		t.Fatalf("%d segments held in a full channel", n)
	}
	mpChannelBytes = 30 * size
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
