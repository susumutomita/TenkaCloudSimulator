package catalog

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const mtTestOrigin = "https://media.s3.us-east-1.amazonaws.com/vod/"

var mtTestObjects = map[string]string{
	"media/vod/main.m3u8": `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="en",URI="audio/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=800000,AUDIO="aac"
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2400000,AUDIO="aac"
https://media.s3.us-east-1.amazonaws.com/vod/high/index.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=100000,URI="low/iframe.m3u8"
`,
	"media/vod/low/index.m3u8": "#EXTM3U\r\n#EXT-X-TARGETDURATION:6\r\n#EXT-X-MAP:URI=\"init.mp4\"\r\n#EXT-X-KEY:METHOD=AES-128,URI=\"../keys/k1\"\r\n" +
		"#EXTINF:6.0,\r\nseg0.ts\r\n#EXT-X-CUE-OUT:30\r\n#EXTINF:6.0,\r\nseg1.ts\r\n#EXT-X-CUE-OUT-CONT:6/30\r\n#EXTINF:6.0,\r\nseg2.ts\r\n" +
		"#EXT-X-CUE-IN\r\n#EXT-X-SPLICEPOINT-SCTE35:/DAgAAA=\r\n#EXT-X-DATERANGE:ID=\"1\",SCTE35-OUT=0xFC\r\n#EXTINF:6.0,\r\n../shared/seg3.ts\r\n#EXT-X-ENDLIST\r\n",
	"media/vod/high/index.m3u8":  "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nh0.ts\n#EXT-X-ENDLIST\n",
	"media/vod/audio/en.m3u8":    "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\na0.aac\n#EXT-X-ENDLIST\n",
	"media/vod/single.m3u8":      "\ufeff#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nonly.ts\n#EXT-X-ENDLIST\n",
	"media/vod/clip#?.m3u8":      "#EXTM3U\n#EXTINF:1,\nclip.ts\n",
	"media/vod/clip%2F.m3u8":     "#EXTM3U\n#EXTINF:1,\nclip.ts\n",
	"media/vod/badheader.m3u8":   "#EXTM3Utypo\n#EXTINF:1,\nx.ts\n",
	"media/vod/twice.m3u8":       "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n#EXT-X-STREAM-INF:BANDWIDTH=2\nlow/index.m3u8\n",
	"media/vod/named.m3u8":       "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"URI=en\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"French,URI=fr\",URI=\"audio/en.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"aac\"\nlow/index.m3u8\n",
	"media/vod/partial.m3u8":     "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\n",
	"media/vod/openmedia.m3u8":   "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/openiframe.m3u8":  "#EXTM3U\n#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"iframe.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/openkey.m3u8":     "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\n#EXTINF:1,\nx.ts\n",
	"media/vod/openmap.m3u8":     "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\n#EXTINF:1,\nx.ts\n",
	"media/vod/text.m3u8":        "hello",
	"media/vod/nested.m3u8":      "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nmain.m3u8\n",
	"media/vod/empty.m3u8":       "#EXTM3U\n#EXT-X-VERSION:3\n",
	"media/vod/badinf.m3u8":      "#EXTM3U\n#EXTINF:abc,\nx.ts\n",
	"media/vod/baduri.m3u8":      "#EXTM3U\n#EXTINF:1,\n%zz\n",
	"tokyo/vod/main.m3u8":        "#EXTM3U\n#EXTINF:1,\nx.ts\n",
	"media/vod/novariant.m3u8":   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n",
	"media/vod/many.m3u8":        "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/badmedia.m3u8":    "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI=\"%zz\"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/badiframe.m3u8":   "#EXTM3U\n#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"%zz\"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/badvariant.m3u8":  "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n%zz\n",
	"media/vod/sessiontags.m3u8": "#EXTM3U\n#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"keys/k1\"\n#EXT-X-SESSION-KEY:METHOD=NONE\n#EXT-X-SESSION-DATA:DATA-ID=\"com.example.title\",URI=\"data/title.json\"\n#EXT-X-SESSION-DATA:DATA-ID=\"com.example.lang\",VALUE=\"en\"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/opensession.m3u8": "#EXTM3U\n#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"keys/k1\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow/index.m3u8\n",
	"media/vod/badkey.m3u8":      "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"%zz\"\n#EXTINF:1,\nx.ts\n",
}

type mtLab struct {
	*harness
	hash string
}

func newMTLab(t *testing.T) *mtLab {
	t.Helper()
	h := newHarness(t, mediaTailor)
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		h.policy.mu.Lock()
		err := h.policy.err
		h.policy.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return func(action, resource string) string {
			decision, _ := h.policy.authorize(ctx, principal, action, resource)
			return decision
		}, nil
	}
	return seedMTLab(t, h)
}

// seedMTLab stores the origin buckets and objects and the "vod"
// configuration in a harness.
func seedMTLab(t *testing.T, h *harness) *mtLab {
	t.Helper()
	h.engine.cfg.MediaTailorOrigin = core.ReadObjectSnapshot
	for _, b := range [][2]string{{"media", "us-east-1"}, {"tokyo", "ap-northeast-1"}} {
		if _, err := h.db.Exec("INSERT INTO buckets(name,region,created) VALUES(?,?,?)", b[0], b[1], "2026-11-06T12:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range mtTestObjects {
		bucket, key, _ := strings.Cut(path, "/")
		if _, err := h.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?)`, bucket, key, "application/vnd.apple.mpegurl", "e", "2026-11-06T12:00:00Z", []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	l := &mtLab{harness: h, hash: mtAccountHash("000000000000")}
	l.put(map[string]any{"Name": "vod", "VideoContentSourceUrl": mtTestOrigin, "AdDecisionServerUrl": "https://ads.example.com/vast?id=[session.id]"})
	return l
}

func (l *mtLab) put(input map[string]any) reply {
	l.t.Helper()
	r := l.rest("mediatailor", "PUT", "/playbackConfiguration", input)
	expect(l.t, r, 200, "")
	return r
}

// play sends one data plane request; path may carry the endpoint base.
func (l *mtLab) play(method, path, region string, body []byte) reply {
	l.t.Helper()
	path = strings.TrimPrefix(path, mtEndpointBase)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "mediatailor", region)
	return l.do(req)
}

func (l *mtLab) master(asset string) reply {
	l.t.Helper()
	return l.play("GET", "/v1/master/"+l.hash+"/vod/"+asset, "us-east-1", nil)
}

// follow plays the session manifest that a new media-playlist session
// redirects to, and returns any other reply unchanged.
func (l *mtLab) follow(r reply) reply {
	l.t.Helper()
	if r.status != 302 {
		return r
	}
	return l.play("GET", r.header.Get("Location"), "us-east-1", nil)
}

func (l *mtLab) sessions() int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_mediatailor_sessions").Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

// uris lists the non-comment lines of a playlist and the URI attributes.
func mtURIs(playlist string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(playlist), "\n") {
		if m := mtAttributeURI.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		} else if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func TestMediaTailorPlaybackSessionsRewriteManifestsLocally(t *testing.T) {
	l := newMTLab(t)
	r := l.master("main.m3u8")
	if r.status != 200 || r.header.Get("Content-Type") != "application/vnd.apple.mpegurl" || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v %s", r.status, r.header, r.raw)
	}
	var session string
	if err := l.db.QueryRow("SELECT id FROM aws_mediatailor_sessions").Scan(&session); err != nil {
		t.Fatal(err)
	}
	base := mtEndpointBase + "/v1/manifest/" + l.hash + "/vod/" + session + "/"
	want := []string{base + "0.m3u8", base + "1.m3u8", base + "2.m3u8", "https://media.s3.us-east-1.amazonaws.com/vod/low/iframe.m3u8"}
	if got := mtURIs(r.raw); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("multivariant URIs\n%v\nwant\n%v", got, want)
	}
	if !strings.Contains(r.raw, "#EXT-X-STREAM-INF:BANDWIDTH=800000") || !strings.HasPrefix(r.raw, "#EXTM3U\n") {
		t.Fatalf("tags changed:\n%s", r.raw)
	}
	low := l.play("GET", base+"1.m3u8", "us-east-1", nil)
	if low.status != 200 {
		t.Fatalf("%d %s", low.status, low.raw)
	}
	wantURIs := []string{mtTestOrigin + "low/init.mp4", mtTestOrigin + "keys/k1", mtTestOrigin + "low/seg0.ts", mtTestOrigin + "low/seg1.ts", mtTestOrigin + "low/seg2.ts", mtTestOrigin + "shared/seg3.ts"}
	if got := mtURIs(low.raw); strings.Join(got, "|") != strings.Join(wantURIs, "|") {
		t.Fatalf("media URIs\n%v\nwant\n%v", got, wantURIs)
	}
	// No ad is inserted: markers go, the content between them stays.
	for _, marker := range []string{"CUE-OUT", "CUE-IN", "SPLICEPOINT", "DATERANGE", "\r"} {
		if strings.Contains(low.raw, marker) {
			t.Fatalf("%s kept:\n%s", marker, low.raw)
		}
	}
	if strings.Count(low.raw, "#EXTINF:6.0,") != 4 || strings.Contains(low.raw, "DISCONTINUITY") {
		t.Fatalf("content changed:\n%s", low.raw)
	}
	for i, file := range []string{"a0.aac", "h0.ts"} {
		other := l.play("GET", fmt.Sprintf("%s%d.m3u8", base, []int{0, 2}[i]), "us-east-1", nil)
		if other.status != 200 || !strings.Contains(other.raw, file) {
			t.Fatalf("rendition %d: %d %s", i, other.status, other.raw)
		}
	}
	// The low playlist lasts 24 s, so the session lives 240 s after it.
	expect(t, l.play("GET", base+"1.m3u8", "us-east-1", nil), 200, "")
	l.now = l.now.Add(239 * time.Second)
	expect(t, l.play("GET", base+"1.m3u8", "us-east-1", nil), 200, "")
	// The session survives a restart.
	engine, err := New(l.db, l.engine.cfg, []*Service{mediaTailor})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	// high lasts 4 s: this request leaves 40 s of life.
	expect(t, l.play("GET", base+"2.m3u8", "us-east-1", nil), 200, "")
	l.now = l.now.Add(40*time.Second - time.Millisecond)
	expect(t, l.play("GET", base+"1.m3u8", "us-east-1", nil), 200, "")
	l.now = l.now.Add(240 * time.Second)
	r = l.play("GET", base+"1.m3u8", "us-east-1", nil)
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "expired") {
		t.Fatalf("expiry %s", r.raw)
	}
	// A new session removes the expired one.
	expect(t, l.master("main.m3u8"), 200, "")
	if l.sessions() != 1 {
		t.Fatalf("sessions %d", l.sessions())
	}
	// A media playlist at the asset path is the only rendition. The new
	// session redirects to its own manifest, and reloads of that manifest
	// keep the one session instead of starting another per reload.
	before := l.sessions()
	single := l.master("single.m3u8")
	location := single.header.Get("Location")
	if single.status != 302 || !strings.HasPrefix(location, mtEndpointBase+"/v1/manifest/"+l.hash+"/vod/") || !strings.HasSuffix(location, "/0.m3u8") || single.raw != "" {
		t.Fatalf("single %d %q %s", single.status, location, single.raw)
	}
	if l.sessions() != before+1 {
		t.Fatalf("single sessions %d, want %d", l.sessions(), before+1)
	}
	for reload := 0; reload < 3; reload++ {
		media := l.play("GET", location, "us-east-1", nil)
		if media.status != 200 || strings.Join(mtURIs(media.raw), "|") != mtTestOrigin+"only.ts" {
			t.Fatalf("single reload %d %s", media.status, media.raw)
		}
	}
	if l.sessions() != before+1 {
		t.Fatalf("reloads started sessions: %d, want %d", l.sessions(), before+1)
	}
}

func TestMediaTailorURIIsASeparateAttribute(t *testing.T) {
	l := newMTLab(t)
	r := l.master("named.m3u8")
	if r.status != 200 || !strings.Contains(r.raw, `NAME="URI=en"`) || !strings.Contains(r.raw, `NAME="French,URI=fr",URI="`+mtEndpointBase+"/v1/manifest/") || len(mtURIs(r.raw)) != 2 {
		t.Fatalf("rendition attributes changed: %d %s", r.status, r.raw)
	}
}

func TestMediaTailorEscapedAssetNamesReadTheExactS3Key(t *testing.T) {
	l := newMTLab(t)
	for _, name := range []string{"clip#?.m3u8", "clip%2F.m3u8"} {
		asset := url.PathEscape(name)
		start := l.play("POST", "/v1/session/"+l.hash+"/vod/"+asset, "us-east-1", []byte("{} \n"))
		expect(t, start, 200, "")
		for _, r := range []reply{l.follow(l.master(asset)), l.play("GET", str(start.body["manifestUrl"]), "us-east-1", nil)} {
			expect(t, r, 200, "")
			if got := strings.Join(mtURIs(r.raw), "|"); got != mtTestOrigin+"clip.ts" {
				t.Fatalf("asset %q returned %q", name, got)
			}
		}
	}
}

// The CDN content segment prefix and ad marker passthrough are honoured;
// both values of the passthrough flag change the output.
func TestMediaTailorCDNPrefixAndAdMarkerPassthrough(t *testing.T) {
	l := newMTLab(t)
	for _, enabled := range []bool{true, false} {
		l.put(map[string]any{"Name": "vod", "CdnConfiguration": map[string]any{"ContentSegmentUrlPrefix": "https://cdn.example.com/content/"},
			"ManifestProcessingRules": map[string]any{"AdMarkerPassthrough": map[string]any{"Enabled": enabled}}})
		r := l.master("main.m3u8")
		expect(t, r, 200, "")
		if got := mtURIs(r.raw)[3]; got != "https://cdn.example.com/content/low/iframe.m3u8" {
			t.Fatalf("i-frame %s", got)
		}
		low := l.play("GET", mtURIs(r.raw)[1], "us-east-1", nil)
		expect(t, low, 200, "")
		if got := mtURIs(low.raw)[2]; got != "https://cdn.example.com/content/low/seg0.ts" {
			t.Fatalf("segment %s", got)
		}
		kept := strings.Contains(low.raw, "#EXT-X-CUE-OUT:30") && strings.Contains(low.raw, "#EXT-X-CUE-OUT-CONT:6/30") &&
			strings.Contains(low.raw, "#EXT-X-CUE-IN") && strings.Contains(low.raw, "#EXT-X-SPLICEPOINT-SCTE35:/DAgAAA=")
		if kept != enabled || strings.Contains(low.raw, "DATERANGE") {
			t.Fatalf("passthrough %v:\n%s", enabled, low.raw)
		}
	}
	// A segment outside the content origin keeps its absolute URL.
	l.put(map[string]any{"Name": "vod", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com/vod/low/"})
	r := l.follow(l.play("GET", "/v1/master/"+l.hash+"/vod/index.m3u8", "us-east-1", nil))
	if got := mtURIs(r.raw)[1]; got != "https://media.s3.us-east-1.amazonaws.com/vod/keys/k1" {
		t.Fatalf("outside the prefix %s", got)
	}
}

// Client-side reporting: POST initializes, the manifest URL carries the
// session, the tracking URL lists no avails.
func TestMediaTailorClientSideSessions(t *testing.T) {
	l := newMTLab(t)
	init := l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", []byte(`{"adsParams":{},"reportingMode":"client"}`))
	expect(t, init, 200, "")
	manifest, tracking := str(init.body["manifestUrl"]), str(init.body["trackingUrl"])
	parsed, _ := url.Parse(manifest)
	session := parsed.Query().Get("aws.sessionId")
	if !strings.HasPrefix(manifest, mtEndpointBase+"/v1/master/"+l.hash+"/vod/main.m3u8?aws.sessionId=") || tracking != mtEndpointBase+"/v1/tracking/"+l.hash+"/vod/"+session {
		t.Fatalf("initialization %v", init.body)
	}
	r := l.play("GET", manifest, "us-east-1", nil)
	expect(t, r, 200, "")
	if !strings.Contains(r.raw, "/"+session+"/1.m3u8") || l.sessions() != 1 {
		t.Fatalf("manifest %s", r.raw)
	}
	expect(t, l.play("GET", mtURIs(r.raw)[1], "us-east-1", nil), 200, "")
	track := l.play("GET", tracking, "us-east-1", nil)
	if track.status != 200 || track.raw != "{\"avails\":[]}\n" {
		t.Fatalf("tracking %d %s", track.status, track.raw)
	}
	// The session was initialized for main.m3u8.
	expect(t, l.play("GET", "/v1/master/"+l.hash+"/vod/single.m3u8?aws.sessionId="+session, "us-east-1", nil), 400, "BadRequestException")
	// A client session may also play a media playlist asset.
	single := l.play("POST", "/v1/session/"+l.hash+"/vod/single.m3u8", "us-east-1", nil)
	expect(t, l.play("GET", str(single.body["manifestUrl"]), "us-east-1", nil), 200, "")
	// Server-side reporting has no tracking URL.
	server := l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", []byte(`{"reportingMode":"server"}`))
	if server.status != 200 || server.body["trackingUrl"] != nil {
		t.Fatalf("server mode %v", server.body)
	}
	serverID := strings.TrimPrefix(str(server.body["manifestUrl"]), mtEndpointBase+"/v1/master/"+l.hash+"/vod/main.m3u8?aws.sessionId=")
	expect(t, l.play("GET", "/v1/tracking/"+l.hash+"/vod/"+serverID, "us-east-1", nil), 404, "NotFoundException")
	for name, body := range map[string]string{
		"ad parameters":    `{"adsParams":{"deviceType":"ipad"}}`,
		"ads not object":   `{"adsParams":"x"}`,
		"overlay avails":   `{"overlayAvails":"on"}`,
		"reporting mode":   `{"reportingMode":"both"}`,
		"not JSON":         `{`,
		"trailing bracket": "{}]",
		"trailing brace":   "{}}",
		"two objects":      `{} {}`,
		"array":            `[]`,
		"too large":        `{"reportingMode":"client","pad":"` + strings.Repeat("x", mtBodyLimit) + `"}`,
	} {
		before := l.sessions()
		r := l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", []byte(body))
		if r.status != 400 || r.code() != "BadRequestException" || l.sessions() != before {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

// Every refusal answers before a session is stored and reads nothing it
// is not allowed to read.
func TestMediaTailorPlaybackRefusals(t *testing.T) {
	l := newMTLab(t)
	l.put(map[string]any{"Name": "blank"})
	l.put(map[string]any{"Name": "elsewhere", "VideoContentSourceUrl": "https://origin.example.com/vod/"})
	l.put(map[string]any{"Name": "tokyo", "VideoContentSourceUrl": "https://tokyo.s3.ap-northeast-1.amazonaws.com/vod/"})
	l.put(map[string]any{"Name": "pathstyle", "VideoContentSourceUrl": "https://s3.us-east-1.amazonaws.com/media/vod/"})
	l.put(map[string]any{"Name": "legacy", "VideoContentSourceUrl": "https://media.s3.amazonaws.com/vod/"})
	l.put(map[string]any{"Name": "dynamic", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com/[player_params.path]/"})
	l.put(map[string]any{"Name": "port", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com:8443/vod/"})
	l.put(map[string]any{"Name": "nobucket", "VideoContentSourceUrl": "https://s3.us-east-1.amazonaws.com/"})
	l.put(map[string]any{"Name": "query", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com/vod/x?y="})
	h := l.hash
	cases := []struct {
		name, method, path string
		status             int
		code               string
	}{
		{"wrong hash", "GET", "/v1/master/00000000000000000000000000000000/vod/main.m3u8", 404, "NotFoundException"},
		{"unknown configuration", "GET", "/v1/master/" + h + "/ghost/main.m3u8", 404, "NotFoundException"},
		{"unknown path", "GET", "/v1/segment/" + h + "/vod/x", 404, "NotFoundException"},
		{"short path", "GET", "/v1/master/" + h, 404, "NotFoundException"},
		{"DASH", "GET", "/v1/dash/" + h + "/vod/main.mpd", 501, "UnknownOperationException"},
		{"POST on master", "POST", "/v1/master/" + h + "/vod/main.m3u8", 405, "MethodNotAllowedException"},
		{"GET on session", "GET", "/v1/session/" + h + "/vod/main.m3u8", 405, "MethodNotAllowedException"},
		{"not a manifest", "GET", "/v1/master/" + h + "/vod/main.mpd", 400, "BadRequestException"},
		{"control character", "GET", "/v1/master/" + h + "/vod/a%01.m3u8", 400, "BadRequestException"},
		{"session bad asset", "POST", "/v1/session/" + h + "/vod/main.mpd", 400, "BadRequestException"},
		{"ad parameter", "GET", "/v1/master/" + h + "/vod/main.m3u8?ads.deviceType=ipad", 400, "BadRequestException"},
		{"origin parameter", "GET", "/v1/master/" + h + "/vod/main.m3u8?token=1", 400, "BadRequestException"},
		{"session query", "POST", "/v1/session/" + h + "/vod/main.m3u8?ads.x=1", 400, "BadRequestException"},
		{"unknown session", "GET", "/v1/master/" + h + "/vod/main.m3u8?aws.sessionId=00000000000000000000000000000000", 404, "NotFoundException"},
		{"bad variant path", "GET", "/v1/manifest/" + h + "/vod/abc/0.m3u8", 404, "NotFoundException"},
		{"unknown variant session", "GET", "/v1/manifest/" + h + "/vod/00000000000000000000000000000000/0.m3u8", 404, "NotFoundException"},
		{"variant query", "GET", "/v1/manifest/" + h + "/vod/00000000000000000000000000000000/0.m3u8?x=1", 400, "BadRequestException"},
		{"bad tracking path", "GET", "/v1/tracking/" + h + "/vod/abc", 404, "NotFoundException"},
		{"tracking query", "GET", "/v1/tracking/" + h + "/vod/00000000000000000000000000000000?x=1", 400, "BadRequestException"},
		{"unknown tracking session", "GET", "/v1/tracking/" + h + "/vod/00000000000000000000000000000000", 404, "NotFoundException"},
		{"no origin", "GET", "/v1/master/" + h + "/blank/main.m3u8", 400, "BadRequestException"},
		{"no origin session", "POST", "/v1/session/" + h + "/blank/main.m3u8", 400, "BadRequestException"},
		{"no origin variant", "GET", "/v1/manifest/" + h + "/blank/00000000000000000000000000000000/0.m3u8", 400, "BadRequestException"},
		{"dynamic origin", "GET", "/v1/master/" + h + "/dynamic/main.m3u8", 400, "BadRequestException"},
		{"external origin", "GET", "/v1/master/" + h + "/elsewhere/main.m3u8", 502, "BadGatewayException"},
		{"other Region", "GET", "/v1/master/" + h + "/tokyo/main.m3u8", 502, "BadGatewayException"},
		{"origin port", "GET", "/v1/master/" + h + "/port/main.m3u8", 502, "BadGatewayException"},
		{"origin without bucket", "GET", "/v1/master/" + h + "/nobucket/main.m3u8", 502, "BadGatewayException"},
		{"origin with query", "GET", "/v1/master/" + h + "/query/main.m3u8", 502, "BadGatewayException"},
		{"missing object", "GET", "/v1/master/" + h + "/vod/ghost.m3u8", 502, "BadGatewayException"},
		{"not HLS", "GET", "/v1/master/" + h + "/vod/text.m3u8", 502, "BadGatewayException"},
		{"no renditions", "GET", "/v1/master/" + h + "/vod/empty.m3u8", 200, ""},
		{"invalid HLS header", "GET", "/v1/master/" + h + "/vod/badheader.m3u8", 502, "BadGatewayException"},
		{"missing first variant", "GET", "/v1/master/" + h + "/vod/twice.m3u8", 502, "BadGatewayException"},
		{"unfinished variant", "GET", "/v1/master/" + h + "/vod/partial.m3u8", 502, "BadGatewayException"},
		{"unclosed media URI", "GET", "/v1/master/" + h + "/vod/openmedia.m3u8", 502, "BadGatewayException"},
		{"unclosed i-frame URI", "GET", "/v1/master/" + h + "/vod/openiframe.m3u8", 502, "BadGatewayException"},
		{"unclosed key URI", "GET", "/v1/master/" + h + "/vod/openkey.m3u8", 502, "BadGatewayException"},
		{"unclosed map URI", "GET", "/v1/master/" + h + "/vod/openmap.m3u8", 502, "BadGatewayException"},
		{"bad duration", "GET", "/v1/master/" + h + "/vod/badinf.m3u8", 502, "BadGatewayException"},
		{"bad segment URI", "GET", "/v1/master/" + h + "/vod/baduri.m3u8", 502, "BadGatewayException"},
		{"no rendition URI", "GET", "/v1/master/" + h + "/vod/novariant.m3u8", 502, "BadGatewayException"},
		{"65 renditions", "GET", "/v1/master/" + h + "/vod/many.m3u8", 502, "BadGatewayException"},
		{"bad media URI", "GET", "/v1/master/" + h + "/vod/badmedia.m3u8", 502, "BadGatewayException"},
		{"bad i-frame URI", "GET", "/v1/master/" + h + "/vod/badiframe.m3u8", 502, "BadGatewayException"},
		{"bad rendition URI", "GET", "/v1/master/" + h + "/vod/badvariant.m3u8", 502, "BadGatewayException"},
		{"bad key URI", "GET", "/v1/master/" + h + "/vod/badkey.m3u8", 502, "BadGatewayException"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l.t = t
			before := l.sessions()
			r := l.follow(l.play(tc.method, tc.path, "us-east-1", nil))
			if r.status != tc.status || tc.code != "" && r.code() != tc.code {
				t.Fatalf("%d %s", r.status, r.raw)
			}
			if tc.status != 200 && l.sessions() != before {
				t.Fatal("a refused request stored a session")
			}
		})
	}
	l.t = t
	// Path-style and Region-less virtual-hosted S3 URLs of this Region work.
	for _, name := range []string{"pathstyle", "legacy"} {
		expect(t, l.play("GET", "/v1/master/"+h+"/"+name+"/main.m3u8", "us-east-1", nil), 200, "")
	}
	// The Tokyo configuration plays in Tokyo and is unknown in us-east-1 there.
	l.put(map[string]any{"Name": "vod-tokyo"})
	tokyo := l.rest("mediatailor", "GET", "/playbackConfiguration/tokyo", nil)
	expect(t, tokyo, 200, "")
	expect(t, l.play("GET", "/v1/master/"+h+"/tokyo/main.m3u8", "ap-northeast-1", nil), 404, "NotFoundException")
	// A rendition that is itself multivariant, and an out-of-range rendition.
	nested := l.master("nested.m3u8")
	expect(t, nested, 200, "")
	expect(t, l.play("GET", mtURIs(nested.raw)[0], "us-east-1", nil), 502, "BadGatewayException")
	session := strings.Split(mtURIs(nested.raw)[0], "/")[8]
	expect(t, l.play("GET", "/v1/manifest/"+h+"/vod/"+session+"/5.m3u8", "us-east-1", nil), 404, "NotFoundException")
	// A session belongs to its configuration: another one, or the same name
	// created again, does not find it.
	expect(t, l.play("GET", "/v1/manifest/"+h+"/pathstyle/"+session+"/0.m3u8", "us-east-1", nil), 404, "NotFoundException")
	expect(t, l.rest("mediatailor", "DELETE", "/playbackConfiguration/vod", nil), 204, "")
	l.put(map[string]any{"Name": "vod", "VideoContentSourceUrl": mtTestOrigin})
	expect(t, l.play("GET", "/v1/manifest/"+h+"/vod/"+session+"/0.m3u8", "us-east-1", nil), 404, "NotFoundException")
	// Without an S3 store the origin cannot be read.
	l.engine.cfg.MediaTailorOrigin = nil
	expect(t, l.master("main.m3u8"), 502, "BadGatewayException")
}

// A request the engine cannot place in a Region or identity is refused
// like a control plane request.
func TestMediaTailorPlaybackRouting(t *testing.T) {
	l := newMTLab(t)
	req := httptest.NewRequest("GET", "/v1/master/"+l.hash+"/vod/main.m3u8", nil)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAFOREIGN/20261106/us-east-1/mediatailor/aws4_request, SignedHeaders=host, Signature=0")
	r := l.do(req)
	expect(t, r, 403, "AccessDeniedException")
	req = httptest.NewRequest("GET", "/v1/master/"+l.hash+"/vod/main.m3u8", nil)
	sign(req, "mediatailor", "eu-west-9")
	expect(t, l.do(req), 400, "BadRequestException")
	// Control plane paths are not data plane paths.
	expect(t, l.rest("mediatailor", "GET", "/playbackConfigurations", nil), 200, "")
	// An engine without MediaTailor does not answer the paths.
	other := newHarness(t, networkManager)
	recorder := httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/v1/master/x/y/z.m3u8", nil)
	sign(req, "mediatailor", "us-east-1")
	if other.engine.serveMediaTailorPlayback(recorder, req) {
		t.Fatal("served without the service")
	}
}

// Reading an origin needs s3:GetObject on the object for the caller, which
// is decided before the object is read; a denial stores no session.
func TestMediaTailorOriginReadsNeedS3GetObject(t *testing.T) {
	for _, target := range []string{"s3:GetObject", "s3:GetObject arn:aws:s3:::media/vod/low/index.m3u8"} {
		l := newMTLab(t)
		l.policy.deny[target] = true
		r := l.master("main.m3u8")
		if target == "s3:GetObject" {
			expect(t, r, 403, "AccessDeniedException")
			if l.sessions() != 0 {
				t.Fatal("a denied read stored a session")
			}
			// A missing object is denied the same way: nothing is disclosed.
			expect(t, l.master("ghost.m3u8"), 403, "AccessDeniedException")
			continue
		}
		expect(t, r, 200, "")
		expect(t, l.play("GET", mtURIs(r.raw)[1], "us-east-1", nil), 403, "AccessDeniedException")
		expect(t, l.play("GET", mtURIs(r.raw)[2], "us-east-1", nil), 200, "")
	}
	l := newMTLab(t)
	l.policy.calls = nil
	expect(t, l.master("main.m3u8"), 200, "")
	if got := strings.Join(l.policy.calls, "|"); got != "simulator-admin s3:GetObject arn:aws:s3:::media/vod/main.m3u8" {
		t.Fatalf("authorized %s", got)
	}
	req := httptest.NewRequest("GET", "/v1/master/"+l.hash+"/vod/main.m3u8", nil)
	sign(req, "mediatailor", "us-east-1")
	req.Header.Set("X-Simulator-Principal", "participant")
	l.policy.calls = nil
	expect(t, l.do(req), 200, "")
	if !strings.HasPrefix(l.policy.calls[0], "participant s3:GetObject") {
		t.Fatalf("principal %v", l.policy.calls)
	}
	// An authorization failure is an internal error, not a guess.
	l.policy.err = fmt.Errorf("policy store unavailable")
	r := l.master("main.m3u8")
	if r.status != 500 || strings.Contains(r.raw, "unavailable") {
		t.Fatalf("%d %s", r.status, r.raw)
	}
}

func TestMediaTailorSessionLimit(t *testing.T) {
	if mtSessionsPerRegion != 1000 || mtVariantLimit != 64 || mtManifestLimit != 2<<20 || mtNameLimit != 512 || mtBodyLimit != 64<<10 {
		t.Fatalf("session limit %d", mtSessionsPerRegion)
	}
	l := newMTLab(t)
	limit := mtSessionsPerRegion
	t.Cleanup(func() { mtSessionsPerRegion = limit })
	mtSessionsPerRegion = 2
	expect(t, l.master("main.m3u8"), 200, "")
	expect(t, l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", nil), 200, "")
	expect(t, l.master("main.m3u8"), 429, "TooManyRequestsException")
	expect(t, l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", nil), 429, "TooManyRequestsException")
	// Expired sessions no longer count.
	l.now = l.now.Add(mtFirstLife)
	expect(t, l.master("main.m3u8"), 200, "")
}

// Damaged or unavailable storage answers an internal error, and a failing
// write leaves no session behind.
func TestMediaTailorPlaybackStorageFailures(t *testing.T) {
	l := newMTLab(t)
	r := l.master("main.m3u8")
	variant := mtURIs(r.raw)[1]
	session := strings.Split(variant, "/")[8]
	client := str(l.play("POST", "/v1/session/"+l.hash+"/vod/main.m3u8", "us-east-1", nil).body["manifestUrl"])
	tracking := "/v1/tracking/" + l.hash + "/vod/" + strings.Split(client, "aws.sessionId=")[1]
	inject(t, l.db, `CREATE TABLE mt_saved AS SELECT id, variants FROM aws_mediatailor_sessions`, `UPDATE aws_mediatailor_sessions SET variants='{' WHERE id='`+session+`'`)
	expect(t, l.play("GET", variant, "us-east-1", nil), 500, "InternalServerError")
	inject(t, l.db, `UPDATE aws_mediatailor_sessions SET variants=(SELECT variants FROM mt_saved WHERE mt_saved.id=aws_mediatailor_sessions.id)`)
	faults := []struct {
		name, fault, mend string
		method, path      string
	}{
		{"session read", `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN asset TO broken`, `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN broken TO asset`, "GET", variant},
		{"tracking read", `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN asset TO broken`, `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN broken TO asset`, "GET", tracking},
		{"client session read", `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN asset TO broken`, `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN broken TO asset`, "GET", client},
		{"session count", `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN region TO broken`, `ALTER TABLE aws_mediatailor_sessions RENAME COLUMN broken TO region`, "GET", "/v1/master/" + l.hash + "/vod/main.m3u8"},
		{"session insert", `CREATE TRIGGER mt_fault BEFORE INSERT ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER mt_fault`, "GET", "/v1/master/" + l.hash + "/vod/main.m3u8"},
		{"client session insert", `CREATE TRIGGER mt_fault BEFORE INSERT ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER mt_fault`, "POST", "/v1/session/" + l.hash + "/vod/main.m3u8"},
		{"expiry update", `CREATE TRIGGER mt_fault BEFORE UPDATE ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER mt_fault`, "GET", variant},
		{"variants update", `CREATE TRIGGER mt_fault BEFORE UPDATE ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER mt_fault`, "GET", client},
		{"single rendition insert", `CREATE TRIGGER mt_fault BEFORE INSERT ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER mt_fault`, "GET", "/v1/master/" + l.hash + "/vod/single.m3u8"},
		{"origin read", `ALTER TABLE objects RENAME COLUMN data TO broken`, `ALTER TABLE objects RENAME COLUMN broken TO data`, "GET", "/v1/master/" + l.hash + "/vod/main.m3u8"},
		{"configuration read", `ALTER TABLE aws_catalog_resources RENAME COLUMN document TO broken`, `ALTER TABLE aws_catalog_resources RENAME COLUMN broken TO document`, "GET", "/v1/master/" + l.hash + "/vod/main.m3u8"},
	}
	for _, f := range faults {
		t.Run(f.name, func(t *testing.T) {
			l.t = t
			var before string
			_ = l.db.QueryRow("SELECT group_concat(id||expires_ms||variants) FROM aws_mediatailor_sessions").Scan(&before)
			inject(t, l.db, f.fault)
			r := l.play(f.method, f.path, "us-east-1", nil)
			inject(t, l.db, f.mend)
			var after string
			_ = l.db.QueryRow("SELECT group_concat(id||expires_ms||variants) FROM aws_mediatailor_sessions").Scan(&after)
			if r.status != 500 || r.code() != "InternalServerError" || strings.Contains(r.raw, "broken") || strings.Contains(r.raw, "injected") || after != before {
				t.Fatalf("%d %s (state changed: %v)", r.status, r.raw, after != before)
			}
		})
	}
	l.t = t
	// Removing expired sessions can fail too.
	inject(t, l.db, `CREATE TRIGGER mt_fault BEFORE DELETE ON aws_mediatailor_sessions BEGIN SELECT RAISE(ABORT,'injected'); END`)
	l.now = l.now.Add(mtFirstLife)
	expect(t, l.master("main.m3u8"), 500, "InternalServerError")
	inject(t, l.db, `DROP TRIGGER mt_fault`)
	expect(t, l.master("main.m3u8"), 200, "")
}

// The control plane: endpoints on every read, the IAM resources and
// dependent actions of the service authorization reference, and the
// reserved aws: tag prefix.
func TestMediaTailorPlaybackConfigurationControlPlane(t *testing.T) {
	l := newMTLab(t)
	arn := "arn:aws:mediatailor:us-east-1:000000000000:playbackConfiguration/vod"
	check := func(r reply, name string) {
		t.Helper()
		if r.body["HlsConfiguration"].(map[string]any)["ManifestEndpointPrefix"] != mtEndpointBase+"/v1/master/"+l.hash+"/"+name+"/" ||
			r.body["SessionInitializationEndpointPrefix"] != mtEndpointBase+"/v1/session/"+l.hash+"/"+name+"/" || r.body["PlaybackEndpointPrefix"] != mtEndpointBase {
			t.Fatalf("endpoints %v", r.body)
		}
	}
	check(l.rest("mediatailor", "GET", "/playbackConfiguration/vod", nil), "vod")
	l.put(map[string]any{"Name": "a b/c", "VideoContentSourceUrl": mtTestOrigin})
	check(l.rest("mediatailor", "GET", "/playbackConfiguration/"+url.PathEscape("a b/c"), nil), url.PathEscape("a b/c"))
	expect(t, l.play("GET", "/v1/master/"+l.hash+"/"+url.PathEscape("a b/c")+"/main.m3u8", "us-east-1", nil), 200, "")
	list := l.rest("mediatailor", "GET", "/playbackConfigurations?MaxResults=1", nil)
	expect(t, list, 200, "")
	items := list.body["Items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["HlsConfiguration"] == nil {
		t.Fatalf("list %v", list.body)
	}
	// A configuration stored by the earlier generic entry, without any of
	// the new members, still loads and gets its endpoints.
	inject(t, l.db, `UPDATE aws_catalog_resources SET document='{"Name":"vod","PlaybackConfigurationArn":"`+arn+`","VideoContentSourceUrl":"`+mtTestOrigin+`"}' WHERE arn='`+arn+`'`)
	check(l.rest("mediatailor", "GET", "/playbackConfiguration/vod", nil), "vod")
	expect(t, l.master("main.m3u8"), 200, "")

	for name, input := range map[string]map[string]any{
		"empty name":        {"Name": ""},
		"long name":         {"Name": strings.Repeat("n", 513)},
		"control in name":   {"Name": "a\x01"},
		"relative origin":   {"Name": "x", "VideoContentSourceUrl": "/vod/"},
		"ftp origin":        {"Name": "x", "VideoContentSourceUrl": "ftp://media/vod/"},
		"long origin":       {"Name": "x", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com/" + strings.Repeat("v", 512)},
		"control in ads":    {"Name": "x", "AdDecisionServerUrl": "https://ads.example.com/\x01"},
		"bad slate":         {"Name": "x", "SlateAdUrl": "slate.mp4"},
		"long ads":          {"Name": "x", "AdDecisionServerUrl": "https://ads.example.com/" + strings.Repeat("a", 25000)},
		"reserved tag":      {"Name": "x", "tags": map[string]any{"aws:team": "a"}},
		"reserved any case": {"Name": "x", "tags": map[string]any{"AWS:Team": "a"}},
	} {
		r := l.rest("mediatailor", "PUT", "/playbackConfiguration", input)
		if r.status != 400 {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, l.rest("mediatailor", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"Aws:x": "1"}}), 400, "BadRequestException")
	expect(t, l.rest("mediatailor", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"awsx": "1"}}), 204, "")
	for _, create := range []struct {
		path  string
		input map[string]any
	}{
		{"/sourceLocation/src", map[string]any{"HttpConfiguration": map[string]any{"BaseUrl": "https://media.example.com"}, "tags": map[string]any{"aws:a": "b"}}},
		{"/channel/ch", map[string]any{"PlaybackMode": "LOOP", "Outputs": []any{}, "tags": map[string]any{"AWS:a": "b"}}},
	} {
		r := l.rest("mediatailor", "POST", create.path, create.input)
		if r.status != 400 || !strings.Contains(r.raw, "aws:") {
			t.Fatalf("%s: %d %s", create.path, r.status, r.raw)
		}
	}
	expect(t, l.rest("mediatailor", "POST", "/sourceLocation/src", map[string]any{"HttpConfiguration": map[string]any{"BaseUrl": "https://media.example.com"}}), 200, "")
	for _, child := range []string{"/sourceLocation/src/vodSource/v", "/sourceLocation/src/liveSource/v"} {
		r := l.rest("mediatailor", "POST", child, map[string]any{"HttpPackageConfigurations": []any{map[string]any{"Path": "/", "SourceGroup": "g", "Type": "HLS"}}, "tags": map[string]any{"aws:a": "b"}})
		if r.status != 400 {
			t.Fatalf("%s: %d %s", child, r.status, r.raw)
		}
	}
}

// Each playback configuration operation is authorized on the resource the
// service authorization reference names, and a tagged Put also needs
// mediatailor:TagResource on the configuration, whether it creates or
// replaces it.
func TestMediaTailorPlaybackConfigurationAuthorization(t *testing.T) {
	arn := "arn:aws:mediatailor:us-east-1:000000000000:playbackConfiguration/"
	cases := []struct {
		name, method, path string
		input              map[string]any
		action, resource   string
	}{
		{"put", "PUT", "/playbackConfiguration", map[string]any{"Name": "new"}, "mediatailor:PutPlaybackConfiguration", "*"},
		{"replace", "PUT", "/playbackConfiguration", map[string]any{"Name": "vod"}, "mediatailor:PutPlaybackConfiguration", "*"},
		{"get", "GET", "/playbackConfiguration/vod", nil, "mediatailor:GetPlaybackConfiguration", arn + "vod"},
		{"list", "GET", "/playbackConfigurations", nil, "mediatailor:ListPlaybackConfigurations", "*"},
		{"delete", "DELETE", "/playbackConfiguration/vod", nil, "mediatailor:DeletePlaybackConfiguration", arn + "vod"},
		{"tagged create", "PUT", "/playbackConfiguration", map[string]any{"Name": "new", "tags": map[string]any{"k": "v"}}, "mediatailor:TagResource", arn + "new"},
		{"tagged replace", "PUT", "/playbackConfiguration", map[string]any{"Name": "vod", "tags": map[string]any{"k": "v"}}, "mediatailor:TagResource", arn + "vod"},
		{"tag", "POST", "/tags/" + url.PathEscape(arn+"vod"), map[string]any{"tags": map[string]any{"k": "v"}}, "mediatailor:TagResource", arn + "vod"},
		{"untag", "DELETE", "/tags/" + url.PathEscape(arn+"vod") + "?tagKeys=k", nil, "mediatailor:UntagResource", arn + "vod"},
		{"list tags", "GET", "/tags/" + url.PathEscape(arn+"vod"), nil, "mediatailor:ListTagsForResource", arn + "vod"},
	}
	for _, tc := range cases {
		for _, decision := range []string{"allowed", "explicit-deny", "implicitDeny"} {
			t.Run(tc.name+"/"+decision, func(t *testing.T) {
				l := newMTLab(t)
				var calls []string
				l.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
					calls = append(calls, action+" "+resource)
					if action == tc.action && resource == tc.resource {
						return decision, nil
					}
					return "allowed", nil
				}
				var before string
				_ = l.db.QueryRow("SELECT group_concat(arn||document||tags) FROM aws_catalog_resources").Scan(&before)
				var input any
				if tc.input != nil {
					input = tc.input
				}
				r := l.rest("mediatailor", tc.method, tc.path, input)
				found := false
				for _, c := range calls {
					found = found || c == tc.action+" "+tc.resource
				}
				if !found {
					t.Fatalf("never checked %s %s: %v", tc.action, tc.resource, calls)
				}
				var after string
				_ = l.db.QueryRow("SELECT group_concat(arn||document||tags) FROM aws_catalog_resources").Scan(&after)
				if decision == "allowed" {
					if r.status >= 300 {
						t.Fatalf("%d %s", r.status, r.raw)
					}
					return
				}
				if r.status != 403 || r.code() != "AccessDeniedException" || after != before {
					t.Fatalf("%d %s (state changed: %v)", r.status, r.raw, after != before)
				}
			})
		}
	}
	// An untagged Put never asks for TagResource.
	l := newMTLab(t)
	l.policy.calls = nil
	l.put(map[string]any{"Name": "vod", "SlateAdUrl": "https://media.s3.us-east-1.amazonaws.com/slate.mp4"})
	for _, c := range l.policy.calls {
		if strings.Contains(c, "TagResource") {
			t.Fatalf("untagged put checked %s", c)
		}
	}
	// Tagged creates of the other resources also need TagResource.
	l.policy.deny["mediatailor:TagResource"] = true
	r := l.rest("mediatailor", "POST", "/sourceLocation/src", map[string]any{"HttpConfiguration": map[string]any{"BaseUrl": "https://media.example.com"}, "tags": map[string]any{"k": "v"}})
	expect(t, r, 403, "AccessDeniedException")
	expect(t, l.rest("mediatailor", "POST", "/sourceLocation/src", map[string]any{"HttpConfiguration": map[string]any{"BaseUrl": "https://media.example.com"}}), 200, "")
	for _, create := range []struct {
		path  string
		input map[string]any
	}{
		{"/sourceLocation/src/vodSource/v", map[string]any{"HttpPackageConfigurations": []any{map[string]any{"Path": "/", "SourceGroup": "g", "Type": "HLS"}}, "tags": map[string]any{"k": "v"}}},
		{"/sourceLocation/src/liveSource/v", map[string]any{"HttpPackageConfigurations": []any{map[string]any{"Path": "/", "SourceGroup": "g", "Type": "HLS"}}, "tags": map[string]any{"k": "v"}}},
		{"/channel/ch", map[string]any{"PlaybackMode": "LOOP", "Outputs": []any{}, "tags": map[string]any{"k": "v"}}},
	} {
		expect(t, l.rest("mediatailor", "POST", create.path, create.input), 403, "AccessDeniedException")
	}
}

// Parallel session starts at the quota never fail internally and never
// store more sessions than the limit.
func TestMediaTailorConcurrentSessionStarts(t *testing.T) {
	l := newMTLab(t)
	l.faults = nil // Requests run at the same time.
	limit := mtSessionsPerRegion
	t.Cleanup(func() { mtSessionsPerRegion = limit })
	mtSessionsPerRegion = 3
	const workers = 12
	statuses := make([]int, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/v1/master/"+l.hash+"/vod/main.m3u8", nil)
			sign(req, "mediatailor", "us-east-1")
			recorder := httptest.NewRecorder()
			l.engine.ServeHTTP(recorder, req)
			statuses[i] = recorder.Code
		}()
	}
	wg.Wait()
	served := 0
	for _, status := range statuses {
		switch status {
		case 200:
			served++
		case 429:
		default:
			t.Fatalf("unexpected status %d in %v", status, statuses)
		}
	}
	if served != 3 || l.sessions() != 3 {
		t.Fatalf("served %d, stored %d", served, l.sessions())
	}
}

// The composed server evaluates a participant through the stored policy,
// which reads the team database. That database has one connection, so the
// origin read must not authorize while the playback transaction holds it:
// a participant allowed s3:GetObject plays, and one without it is refused,
// for a multivariant playlist, a rendition and a direct media playlist.
func TestMediaTailorParticipantPlaybackUsesTheStoredPolicy(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "team.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ids := core.NewIdentities(store)
	engine, err := New(store.Database(), Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: ids.DecisionContext, AuthorizeSnapshot: ids.DecisionSnapshot}, []*Service{mediaTailor})
	if err != nil {
		t.Fatal(err)
	}
	l := seedMTLab(t, &harness{t: t, db: store.Database(), engine: engine})
	allow := func(actions ...string) core.Policy {
		return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList(actions), Resource: core.StringList{"*"}}}}
	}
	if err := ids.Set("viewer", allow("s3:GetObject")); err != nil {
		t.Fatal(err)
	}
	if err := ids.Set("stranger", allow("mediatailor:GetPlaybackConfiguration")); err != nil {
		t.Fatal(err)
	}
	as := func(principal, path string) reply {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req := httptest.NewRequest("GET", strings.TrimPrefix(path, mtEndpointBase), nil).WithContext(ctx)
		sign(req, "mediatailor", "us-east-1")
		req.Header.Set("X-Simulator-Principal", principal)
		return l.do(req)
	}
	master := as("viewer", "/v1/master/"+l.hash+"/vod/main.m3u8")
	expect(t, master, 200, "")
	if master.header.Get("X-Simulator-IAM-Decision") != "allowed" {
		t.Fatalf("decision %q", master.header.Get("X-Simulator-IAM-Decision"))
	}
	expect(t, as("viewer", mtURIs(master.raw)[1]), 200, "")
	single := as("viewer", "/v1/master/"+l.hash+"/vod/single.m3u8")
	if single.status != 302 {
		t.Fatalf("single %d %s", single.status, single.raw)
	}
	expect(t, as("viewer", single.header.Get("Location")), 200, "")
	before := l.sessions()
	for _, path := range []string{"/v1/master/" + l.hash + "/vod/main.m3u8", "/v1/master/" + l.hash + "/vod/single.m3u8", mtURIs(master.raw)[1]} {
		denied := as("stranger", path)
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("decision %q", denied.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	if l.sessions() != before {
		t.Fatal("a refused participant stored a session")
	}
}

// Playback without a usable policy view is refused before any state changes.
func TestMediaTailorPlaybackNeedsAPolicySnapshot(t *testing.T) {
	l := newMTLab(t)
	master := l.master("main.m3u8")
	expect(t, master, 200, "")
	rendition := mtURIs(master.raw)[1]
	before := l.sessions()
	for name, snapshot := range map[string]func(context.Context, string) (func(string, string) string, error){
		"missing": nil,
		"empty":   func(context.Context, string) (func(string, string) string, error) { return nil, nil },
		"failed": func(context.Context, string) (func(string, string) string, error) {
			return nil, fmt.Errorf("policy store unavailable")
		},
	} {
		l.engine.cfg.AuthorizeSnapshot = snapshot
		for _, path := range []string{"/v1/master/" + l.hash + "/vod/main.m3u8", rendition} {
			expect(t, l.play("GET", path, "us-east-1", nil), 500, "InternalServerError")
		}
		if l.sessions() != before {
			t.Fatalf("%s snapshot stored a session", name)
		}
	}
}

// Session-level keys and data of a multivariant playlist keep pointing at
// the origin (or the CDN content prefix); entries without a URI are kept.
func TestMediaTailorSessionKeyAndDataURIs(t *testing.T) {
	l := newMTLab(t)
	for _, cdn := range []string{"", "https://cdn.example.com/content/"} {
		input := map[string]any{"Name": "vod", "VideoContentSourceUrl": mtTestOrigin}
		if cdn != "" {
			input["CdnConfiguration"] = map[string]any{"ContentSegmentUrlPrefix": cdn}
		}
		l.put(input)
		base := mtTestOrigin
		if cdn != "" {
			base = cdn
		}
		r := l.master("sessiontags.m3u8")
		expect(t, r, 200, "")
		for _, want := range []string{`#EXT-X-SESSION-KEY:METHOD=AES-128,URI="` + base + `keys/k1"`, "#EXT-X-SESSION-KEY:METHOD=NONE\n",
			`#EXT-X-SESSION-DATA:DATA-ID="com.example.title",URI="` + base + `data/title.json"`, `#EXT-X-SESSION-DATA:DATA-ID="com.example.lang",VALUE="en"` + "\n"} {
			if !strings.Contains(r.raw, want) {
				t.Fatalf("cdn %q: missing %s in\n%s", cdn, want, r.raw)
			}
		}
	}
	before := l.sessions()
	expect(t, l.master("opensession.m3u8"), 502, "BadGatewayException")
	if l.sessions() != before {
		t.Fatal("a refused playlist stored a session")
	}
}

func TestMediaTailorHostOnlyOriginReadsEscapedKey(t *testing.T) {
	l := newMTLab(t)
	l.put(map[string]any{"Name": "vod", "VideoContentSourceUrl": "https://media.s3.us-east-1.amazonaws.com"})
	for _, key := range []string{"clip#?.m3u8", "clip%2F.m3u8"} {
		r := l.follow(l.master("vod/" + url.PathEscape(key)))
		expect(t, r, 200, "")
		if got := strings.Join(mtURIs(r.raw), "|"); got != mtTestOrigin+"clip.ts" {
			t.Fatalf("host-only origin read %q as %q", key, got)
		}
	}
}

func TestMediaTailorConfigGenerationIsRecheckedAfterPolicySnapshot(t *testing.T) {
	l := newMTLab(t)
	oldSnapshot := l.engine.cfg.AuthorizeSnapshot
	called := false
	l.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		if !called {
			called = true
			expect(t, l.rest("mediatailor", "DELETE", "/playbackConfiguration/vod", nil), 204, "")
			l.put(map[string]any{"Name": "vod", "VideoContentSourceUrl": mtTestOrigin})
		}
		return oldSnapshot(ctx, principal)
	}
	expect(t, l.master("main.m3u8"), 404, "NotFoundException")
	if !called || l.sessions() != 0 {
		t.Fatal("superseded configuration generation produced a session")
	}
	expect(t, l.master("main.m3u8"), 200, "")
	if l.sessions() != 1 {
		t.Fatal("current configuration generation did not produce its session")
	}
}
