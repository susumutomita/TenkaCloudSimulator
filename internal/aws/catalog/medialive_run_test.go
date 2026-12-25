package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// testAC3 is n numbered AC-3 frames of 32 ms.
func testAC3(name string, n int) (frames [][]byte) {
	for i := range n {
		frame := append([]byte{0x0b, 0x77, 0, 0, 0x00, 0x40}, fmt.Appendf(nil, "%s %d", name, i)...)
		frames = append(frames, append(frame, make([]byte, 128-len(frame))...))
	}
	return frames
}

// testStream is a transport stream with H.264 in PID 256 and one audio stream
// of a type in each PID after it. The audio begins with a frame of a longer
// stream, whose times pass the end of the 33-bit clock.
func testStream(first int, kinds []byte, audio ...[][]byte) []byte {
	var out []byte
	counters := map[int]byte{}
	packets := func(pid int, payload []byte) {
		for first := true; len(payload) > 0; first = false {
			packet := []byte{0x47, byte(pid >> 8), byte(pid), 0x10 | counters[pid]&0x0f}
			counters[pid]++
			if first {
				packet[1] |= 0x40
			}
			if room := 184 - len(payload); room > 0 {
				packet[3] |= 0x20
				packet = append(packet, byte(room-1))
				if room > 1 {
					packet = append(append(packet, 0), bytes.Repeat([]byte{0xff}, room-2)...)
				}
			}
			n := min(len(payload), 188-len(packet))
			out, payload = append(append(out, packet...), payload[:n]...), payload[n:]
		}
	}
	section := func(table byte, body ...byte) []byte {
		return slices.Concat([]byte{0, table, 0xb0, byte(len(body) + 9), 0, 1, 0xc1, 0, 0}, body, make([]byte, 4))
	}
	packets(0, section(0, 0, 1, 0xf0, 0))
	streams := []byte{0xe1, 0, 0xf0, 0, 0x1b, 0xe1, 0, 0xf0, 0}
	for i, kind := range kinds {
		streams = append(streams, kind, 0xe1, byte(i+1), 0xf0, 6, 0x0a, 4, 'a', 'a', 'a'+byte(i), 0)
	}
	packets(4096, section(2, streams...))
	for i := range len(audio[0]) {
		for j := range audio {
			at := (1<<33 - 10*2880 + int64(first+i)*2880) & (1<<33 - 1)
			packets(257+j, slices.Concat([]byte{0, 0, 1, 0xbd, 0, 0, 0x80, 0x80, 5, 0x21 | byte(at>>29&0x0e), byte(at >> 22), byte(at>>14 | 1), byte(at >> 7), byte(at<<1 | 1)}, audio[j][i]))
		}
	}
	return out
}

type liveLab struct {
	*harness
	objects map[string][]byte
	denied  string
	worker  *mlWorker
}

func newLiveLab(t *testing.T) *liveLab {
	lab := &liveLab{harness: newHarness(t, mediaLive), objects: map[string][]byte{}}
	lab.engine.cfg.MediaLive = MediaLiveIO{
		Role: func(context.Context, *sql.Tx, string) (func(string, string) bool, error) {
			return func(action, _ string) bool { return action != lab.denied }, nil
		},
		Objects: B2BIObjects{
			Read: func(_ context.Context, _ *sql.Tx, _, bucket, key string, _ int) ([]byte, error) {
				if data := lab.objects[bucket+"/"+key]; data != nil {
					return data, nil
				}
				return nil, sql.ErrNoRows
			},
			Write: func(_ context.Context, _ *sql.Tx, _, bucket, key string, data []byte) error {
				lab.objects[bucket+"/"+key] = data
				return nil
			}},
		Delete: func(_ context.Context, _ *sql.Tx, _, bucket, key string) error {
			delete(lab.objects, bucket+"/"+key)
			return nil
		},
	}
	lab.restart()
	return lab
}

func (l *liveLab) restart() { l.worker = &mlWorker{e: l.engine, live: map[int64]*mlChannel{}} }

// pass lets the loop run once a second.
func (l *liveLab) pass(seconds int) {
	for range seconds {
		l.now = l.now.Add(time.Second)
		l.worker.pass(context.Background())
	}
}

func (l *liveLab) file(name, url string) string {
	return str(member(l.t, l.live("POST", "/prod/inputs", map[string]any{"name": name, "type": "TS_FILE", "sources": []any{map[string]any{"url": url}}}).body, "input")["id"])
}

func livePassThrough(group map[string]any) map[string]any {
	settings := map[string]any{"destination": map[string]any{"destinationRefId": "d"}, "inputLossAction": "PAUSE_OUTPUT", "segmentLength": 2, "programDateTime": "INCLUDE"}
	maps.Copy(settings, group)
	return map[string]any{"timecodeConfig": map[string]any{"source": "ZEROBASED"}, "videoDescriptions": []any{},
		"audioDescriptions": []any{map[string]any{"name": "a", "audioSelectorName": "s", "codecSettings": map[string]any{"passThroughSettings": map[string]any{}}}},
		"outputGroups": []any{map[string]any{"outputGroupSettings": map[string]any{"hlsGroupSettings": settings}, "outputs": []any{map[string]any{"audioDescriptionNames": []any{"a"},
			"outputSettings": map[string]any{"hlsOutputSettings": map[string]any{"nameModifier": "-a", "hlsSettings": map[string]any{
				"audioOnlyHlsSettings": map[string]any{"audioTrackType": mlVariant}}}}}}}}}
}

func (l *liveLab) channel(encoder map[string]any, attachments ...any) string {
	got := l.live("POST", "/prod/channels", map[string]any{"name": "c", "channelClass": "SINGLE_PIPELINE", "roleArn": "arn:aws:iam::000000000000:role/live", "encoderSettings": encoder,
		"destinations": []any{map[string]any{"id": "d", "settings": []any{map[string]any{"url": "s3ssl://out/x/i"}}}}, "inputAttachments": append([]any{}, attachments...)})
	expect(l.t, got, 201, "")
	return "/prod/channels/" + str(member(l.t, got.body, "channel")["id"])
}

func attachFile(id, name string, settings map[string]any) any {
	if settings == nil {
		settings = map[string]any{}
	}
	return map[string]any{"inputId": id, "inputAttachmentName": name, "inputSettings": settings}
}

func (l *liveLab) state(channel string) string {
	return str(l.live("GET", channel, nil).body["state"])
}

func (l *liveLab) alerts(channel string) (list []string) {
	for _, item := range l.live("GET", channel+"/alerts", nil).body["alerts"].([]any) {
		alert := item.(map[string]any)
		list = append(list, alert["alertType"].(string)+" "+alert["state"].(string))
	}
	return list
}

// listed is the playlist and the frames of the segments that it names.
func (l *liveLab) listed() (playlist string, frames []byte) {
	playlist = string(l.objects["out/x/i-a.m3u8"])
	for line := range strings.Lines(playlist) {
		if line[0] != '#' {
			frames = append(frames, l.objects["out/x/"+strings.TrimSpace(line)][73:]...)
		}
	}
	return playlist, frames
}

func TestMediaLiveChannelPassesAudioThrough(t *testing.T) {
	if mlSpan(1<<33-5, 5) != 10 || mlSpan(5, 1<<33-5) != -10 {
		t.Fatal("the 33-bit clock starts again at 0")
	}
	lab := newLiveLab(t)
	aac, dolby := testAC3("aac", 250), testAC3("show", 250) // 8 seconds
	lab.objects["in/show.ts"] = testStream(0, []byte{0x0f, 0x81}, aac, dolby)
	lab.objects["in/next.ts"] = testStream(0, []byte{0x81}, testAC3("next", 100))
	pid := map[string]any{"audioSelectors": []any{map[string]any{"name": "s", "selectorSettings": map[string]any{"audioPidSelection": map[string]any{"pid": 258}}}}}
	show, next := attachFile(lab.file("show", "s3ssl://in/show.ts"), "show", pid), attachFile(lab.file("next", "s3://in/next.ts"), "next", nil)

	channel := lab.channel(livePassThrough(map[string]any{"mode": "VOD"}), show, next)
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	expect(t, lab.live("DELETE", channel, nil), 409, "ConflictException")
	lab.pass(1)
	if got := lab.state(channel); got != "RUNNING" || len(lab.objects) != 2 {
		t.Fatal(got, len(lab.objects))
	}
	lab.pass(3)
	playlist, frames := lab.listed()
	if want := bytes.Join(dolby[:63], nil); !bytes.Equal(frames, want) || !strings.Contains(playlist, "#EXTINF:2.01600,\ni-a_00001.ac3\n") || strings.Contains(playlist, "ENDLIST") {
		t.Fatalf("%d bytes for %d: %s", len(frames), len(want), playlist)
	}
	if got, want := string(lab.objects["out/x/i.m3u8"]), "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=32290,CODECS=\"ac-3\"\ni-a.m3u8\n"; got != want {
		t.Fatal(got)
	}
	// A follow switch goes on where the file ends, and the input loss comes after it.
	expect(t, lab.live("PUT", channel+"/schedule", map[string]any{"creates": map[string]any{"scheduleActions": []any{
		liveSchedule("now", map[string]any{"immediateModeScheduleActionStartSettings": map[string]any{}}, switchTo("show")), liveSchedule("then", followOf("now"), switchTo("next"))}}}), 200, "")
	lab.pass(14)
	expect(t, lab.live("PUT", channel+"/schedule", map[string]any{"deletes": map[string]any{"actionNames": []any{"now", "then"}}}), 422, "UnprocessableEntityException")
	if got := lab.alerts(channel); !slices.Equal(got, []string{mlPaused + " SET"}) {
		t.Fatal(got)
	}
	expect(t, lab.live("POST", channel+"/stop", nil), 200, "")
	lab.pass(1)
	playlist, frames = lab.listed()
	want := slices.Concat(bytes.Join(dolby[:93], nil), bytes.Join(dolby, nil), bytes.Join(testAC3("next", 100), nil))
	if !bytes.Equal(frames, want) || strings.Count(playlist, "#EXT-X-DISCONTINUITY\n") != 2 || !strings.HasSuffix(playlist, "#EXT-X-ENDLIST\n") || !strings.Contains(playlist, "TYPE:VOD") {
		t.Fatalf("%d bytes for %d: %s", len(frames), len(want), playlist)
	}
	if got := lab.state(channel); got != "IDLE" || !slices.Equal(lab.alerts(channel), []string{mlPaused + " CLEARED"}) {
		t.Fatal(got, lab.alerts(channel))
	}
	expect(t, lab.live("DELETE", channel, nil), 200, "")
	var left int
	if err := lab.db.QueryRow("SELECT (SELECT count(*) FROM aws_medialive_alerts)+(SELECT count(*) FROM aws_medialive_schedule)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}

func TestMediaLiveLivePlaylistRecoversAndForgets(t *testing.T) {
	lab := newLiveLab(t)
	lab.objects["in/show.ts"] = testStream(0, []byte{0x81}, testAC3("show", 100)) // 3.2 seconds
	loop := attachFile(lab.file("show", "s3ssl://in/show.ts"), "show", map[string]any{"sourceEndBehavior": "LOOP"})
	channel := lab.channel(livePassThrough(map[string]any{"segmentLength": 1, "indexNSegments": 3, "keepSegments": 5}), loop)
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	lab.pass(21)
	playlist, _ := lab.listed()
	segments := slices.DeleteFunc(slices.Sorted(maps.Keys(lab.objects)), func(key string) bool { return !strings.HasSuffix(key, ".ac3") })
	// Each round of 3.2 seconds has four segments.
	if want := "out/x/i-a_00024.ac3"; len(segments) != 5 || segments[4] != want || !strings.Contains(playlist, "SEQUENCE:22\n#EXT-X-DISCONTINUITY-SEQUENCE:5\n") {
		t.Fatal(segments, playlist)
	}
	lab.restart()
	lab.denied = "s3:GetObject"
	lab.pass(2)
	if got := lab.state(channel); got != "RECOVERING" || !slices.Equal(lab.alerts(channel), []string{mlInaccessible + " SET"}) {
		t.Fatal(got, lab.alerts(channel))
	}
	lab.denied = "s3:PutObject"
	lab.pass(13)
	if got := lab.state(channel); got != "RUNNING" || !slices.Equal(lab.alerts(channel), []string{mlInaccessible + " CLEARED", mlNoWrite + " SET"}) {
		t.Fatal(got, lab.alerts(channel))
	}
	lab.denied = ""
	lab.pass(2)
	if playlist, _ = lab.listed(); !strings.Contains(playlist, "MEDIA-SEQUENCE:1\n") || !slices.Contains(lab.alerts(channel), mlNoWrite+" CLEARED") {
		t.Fatal(playlist, lab.alerts(channel))
	}
}

func TestMediaLiveFollowsALivePlaylist(t *testing.T) {
	lab := newLiveLab(t)
	const each = 50 // frames of a segment: 1.6 seconds
	source := testAC3("live", 60*each)
	frames := func(from, to int) []byte { return bytes.Join(source[from*each:to*each], nil) }
	publish := func(first, last int, end string) {
		text := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		for n := first; n <= last; n++ {
			text += fmt.Sprintf("#EXTINF:1.6,\ns%d.ts\n", n)
			lab.objects[fmt.Sprintf("in/live/s%d.ts", n)] = testStream(n*each, []byte{0x81}, source[n*each:(n+1)*each])
		}
		lab.objects["in/live/high.m3u8"] = []byte(text + end)
	}
	lab.objects["in/live/main.m3u8"] = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100000\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=900000\nhigh.m3u8\n")
	input := lab.live("POST", "/prod/inputs", map[string]any{"name": "live", "type": "URL_PULL", "sources": []any{map[string]any{"url": "s3ssl://in/live/main.m3u8"}}})
	hls := map[string]any{"networkInputSettings": map[string]any{"hlsInputSettings": map[string]any{"bandwidth": 800000, "bufferSegments": 2}}}
	channel := lab.channel(livePassThrough(map[string]any{"mode": "VOD"}), attachFile(str(member(t, input.body, "input")["id"]), "live", hls))
	publish(0, 4, "")
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	for second := 1; second <= 16; second++ {
		lab.pass(1)
		publish(second*10/16, 4+second*10/16, "")
	}
	// It is played from the second segment before the end, without a break.
	playlist, got := lab.listed()
	if want := frames(3, 14); !bytes.HasPrefix(want, got) || len(got) < len(frames(3, 11)) || strings.Contains(playlist, "DISCONTINUITY") || len(lab.alerts(channel)) != 0 {
		t.Fatal(len(got), len(want), playlist, lab.alerts(channel))
	}
	lab.pass(10)
	if playlist, got = lab.listed(); !bytes.Equal(got, frames(3, 15)) || !slices.Equal(lab.alerts(channel), []string{mlPaused + " SET"}) {
		t.Fatal(len(got), playlist, lab.alerts(channel))
	}
	// The source has gone on without the channel, it has a discontinuity, and then it ends.
	publish(20, 26, "#EXT-X-ENDLIST\n")
	list := string(lab.objects["in/live/high.m3u8"])
	lab.objects["in/live/high.m3u8"] = []byte(strings.Replace(list, "#EXTINF:1.6,\ns22.ts\n#EXTINF:1.6,\ns23.ts\n#EXTINF:1.6,\ns24.ts\n", "#EXT-X-DISCONTINUITY\n", 1))
	lab.pass(12)
	playlist, got = lab.listed()
	var seconds float64
	for line := range strings.Lines(playlist) {
		var length float64
		_, _ = fmt.Sscanf(line, "#EXTINF:%f,", &length)
		seconds += length
	}
	want := slices.Concat(frames(3, 15), frames(20, 22), frames(25, 27))
	if !bytes.Equal(got, want) || math.Abs(seconds-float64(len(want)/128)*0.032) > 0.001 || strings.Count(playlist, "#EXT-X-DISCONTINUITY\n") != 1 || !slices.Equal(lab.alerts(channel), []string{mlPaused + " CLEARED", mlPaused + " SET"}) {
		t.Fatal(len(got), len(want), playlist, lab.alerts(channel))
	}
}

func TestMediaLiveStartRefusals(t *testing.T) {
	lab := newLiveLab(t)
	silent, dolby := testStream(0, []byte{0x0f}, testAC3("aac", 100)), testStream(0, []byte{0x81}, testAC3("show", 100))
	audioOnly := bytes.Replace(dolby, []byte{0x1b, 0xe1, 0, 0xf0, 0}, []byte{0x15, 0xe1, 0, 0xf0, 0}, 1)
	for name, test := range map[string]struct {
		file  []byte
		alert string
	}{"no file": {nil, mlInaccessible}, "not a stream": {[]byte("text"), mlInaccessible}, "not Dolby": {silent, mlNoAudio}, "no video": {audioOnly, mlNoVideo}, "cut": {dolby[:188*20], mlNoAudio}} {
		if test.file != nil {
			lab.objects["in/show.ts"] = test.file
		}
		channel := lab.channel(livePassThrough(nil), attachFile(lab.file("show", "s3ssl://in/show.ts"), "show", nil))
		expect(t, lab.live("POST", channel+"/start", nil), 200, "")
		lab.pass(1)
		if got := lab.state(channel); got != "IDLE" || !slices.Equal(lab.alerts(channel), []string{test.alert + " SET"}) {
			t.Fatal(name, got, lab.alerts(channel))
		}
		delete(lab.objects, "in/show.ts")
		expect(t, lab.live("DELETE", channel, nil), 200, "")
	}
	encoded := livePassThrough(nil)
	encoded["audioDescriptions"].([]any)[0].(map[string]any)["codecSettings"] = map[string]any{"aacSettings": map[string]any{}}
	attached := func(name, url string) any { return attachFile(lab.file(name, url), name, nil) }
	for want, channel := range map[string]string{
		"AacSettings":         lab.channel(encoded, attached("show", "s3ssl://in/show.ts")),
		"PAUSE_OUTPUT":        lab.channel(livePassThrough(map[string]any{"inputLossAction": "EMIT_OUTPUT"}), attached("show", "s3ssl://in/show.ts")),
		"RedundantManifest":   lab.channel(livePassThrough(map[string]any{"redundantManifest": "ENABLED"}), attached("show", "s3ssl://in/show.ts")),
		"KeepSegments":        lab.channel(livePassThrough(map[string]any{"indexNSegments": 9, "keepSegments": 9}), attached("show", "s3ssl://in/show.ts")),
		"needs an input":      lab.channel(livePassThrough(nil)),
		"https://example.com": lab.channel(livePassThrough(nil), attached("outside", "https://example.com/a.ts")),
	} {
		got := lab.live("POST", channel+"/start", nil)
		if expect(t, got, 400, "BadRequestException"); !strings.Contains(fmt.Sprint(got.body), want) || lab.state(channel) != "IDLE" {
			t.Fatal(want, got.body)
		}
		expect(t, lab.live("POST", channel+"/stop", nil), 409, "ConflictException")
	}
}
