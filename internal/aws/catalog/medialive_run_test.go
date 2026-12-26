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
// stream, whose times pass the end of the 33-bit clock. The program before it
// has no video.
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
	packets(0, section(0, 0, 7, 0xf0, 7, 0, 1, 0xf0, 0))
	packets(4103, section(2, 0xe7, 0, 0xf0, 0, 0x81, 0xe7, 0, 0xf0, 0))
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
	asked   int // how often the role was asked for the denied action
	worker  *mlWorker
}

func newLiveLab(t *testing.T) *liveLab {
	lab := &liveLab{harness: newHarness(t, mediaLive), objects: map[string][]byte{}}
	lab.engine.cfg.MediaLive = MediaLiveIO{
		Role: func(context.Context, *sql.Tx, string) (func(string, string) bool, error) {
			return func(action, _ string) bool {
				if action == lab.denied {
					lab.asked++
				}
				return action != lab.denied
			}, nil
		},
		Objects: B2BIObjects{
			Read: func(_ context.Context, _ *sql.Tx, _, bucket, key string, limit int) ([]byte, error) {
				if data := lab.objects[bucket+"/"+key]; data != nil && len(data) <= limit {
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

func (l *liveLab) restart() { l.worker = newMLWorker(l.engine) }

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

// liveOutputs has an output for each NameModifier, with a SegmentModifier after a plus sign.
func liveOutputs(group map[string]any, modifiers ...string) map[string]any {
	encoder, list := livePassThrough(group), []any{}
	for _, modifier := range modifiers {
		name, segment, _ := strings.Cut(modifier, "+")
		list = append(list, map[string]any{"audioDescriptionNames": []any{"a"}, "outputSettings": map[string]any{"hlsOutputSettings": map[string]any{"nameModifier": name, "segmentModifier": segment,
			"hlsSettings": map[string]any{"audioOnlyHlsSettings": map[string]any{"audioTrackType": mlVariant}}}}})
	}
	encoder["outputGroups"].([]any)[0].(map[string]any)["outputs"] = list
	return encoder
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
	if got := mlURI(mjObject{"b", "x/a:b c.m3u8"}); got != "./a:b%20c.m3u8" {
		t.Fatal(got)
	}
	if plan := (mlPlan{inputs: []mlInput{{name: "show"}, {}}}); plan.input("") != &plan.inputs[0] {
		t.Fatal("a channel without a switch starts with its first input, not with one without a name")
	}
	lab := newLiveLab(t)
	aac, dolby := testAC3("aac", 250), testAC3("show", 250) // 8 seconds
	lab.objects["in/a//show.ts"] = testStream(0, []byte{0x0f, 0x81}, aac, dolby)
	lab.objects["in/next.ts"] = testStream(0, []byte{0x81}, testAC3("next", 100))
	pid := func(name string, pid int) any {
		return map[string]any{"name": name, "selectorSettings": map[string]any{"audioPidSelection": map[string]any{"pid": pid}}}
	}
	show := attachFile(lab.file("show", "s3ssl://in/a//show.ts"), "show", map[string]any{"audioSelectors": []any{pid("s", 258), pid("aac", 257)}})
	next := attachFile(lab.file("next", "s3://in/next.ts"), "next", nil)

	// No output uses the second audio description, so nobody needs its audio.
	encoder := livePassThrough(map[string]any{"mode": "VOD"})
	encoder["audioDescriptions"] = append(encoder["audioDescriptions"].([]any),
		map[string]any{"name": "b", "audioSelectorName": "aac", "codecSettings": map[string]any{"passThroughSettings": map[string]any{}}})
	channel := lab.channel(encoder, show, next)
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	expect(t, lab.live("POST", channel+"/start", nil), 409, "ConflictException")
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
	lab.denied, lab.asked = "s3:PutObject", 0
	lab.pass(13)
	if got := lab.state(channel); got != "RUNNING" || !slices.Equal(lab.alerts(channel), []string{mlInaccessible + " CLEARED", mlNoWrite + " SET"}) || lab.asked != 1 {
		t.Fatal(got, lab.alerts(channel), lab.asked)
	}
	lab.denied = ""
	lab.pass(8)
	if playlist, _ = lab.listed(); !strings.Contains(playlist, "MEDIA-SEQUENCE:1\n") || !slices.Contains(lab.alerts(channel), mlNoWrite+" CLEARED") {
		t.Fatal(playlist, lab.alerts(channel))
	}
	// A channel that ran for a while recovers as before. One whose start ends the
	// simulator again and again does not begin a fourth time.
	lab.pass(30)
	for range mjMaxAttempts {
		lab.restart()
		if lab.pass(1); lab.state(channel) != "RUNNING" {
			t.Fatal(lab.state(channel), lab.alerts(channel))
		}
	}
	lab.restart()
	if lab.pass(1); lab.state(channel) != "IDLE" || !slices.Contains(lab.alerts(channel), mlInaccessible+" SET") {
		t.Fatal(lab.state(channel), lab.alerts(channel))
	}
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	if lab.pass(1); lab.state(channel) != "RUNNING" {
		t.Fatal(lab.state(channel), lab.alerts(channel))
	}
	// The last files are not written again, so their alert stays.
	lab.pass(3)
	lab.denied = "s3:PutObject"
	expect(t, lab.live("POST", channel+"/stop", nil), 200, "")
	if lab.pass(1); lab.state(channel) != "IDLE" || !slices.Equal(lab.alerts(channel), []string{mlNoWrite + " SET"}) {
		t.Fatal(lab.state(channel), lab.alerts(channel))
	}
}

// Files of the largest size that would cost a careless reader much more.
func TestMediaLiveBoundsWhatASourceCosts(t *testing.T) {
	frame := func(kind, size int) []byte { // an E-AC-3 substream of 256 samples
		words := size/2 - 1
		return append([]byte{0x0b, 0x77, byte(kind<<6 | words>>8), byte(words), 0, 0x80}, make([]byte, size-6)...)
	}
	main, dependent := frame(0, 8), frame(1, 8)
	content := mlElementary{data: slices.Concat(dependent, main, dependent, dependent, main, []byte{0}, dependent, main), marks: []mlMark{{8, 7}}}
	units, err := content.units("ec-3", 3)
	if err != nil || len(units) != 3 || len(units[0].data) != 24 || len(units[1].data) != 8 || units[0].pts != 7 || units[1].pts != -1 {
		t.Fatal(units, err)
	}
	clock := mlClock{started: true}
	if clock.play(mlUnit{samples: 48000, rate: 48000}); clock.play(mlUnit{samples: 16000, rate: 16000}).at != mlSecond || clock.next() != 2*mlSecond {
		t.Fatal(clock)
	}

	lab := newLiveLab(t)
	const most = mjMaxFile/188*184 - 1<<10
	// Two selections of one stream have their own times for its frames.
	twice := liveOutputs(nil, "-a", "-b")
	twice["audioDescriptions"] = append(twice["audioDescriptions"].([]any), map[string]any{"name": "b", "audioSelectorName": "t", "codecSettings": map[string]any{"passThroughSettings": map[string]any{}}})
	twice["outputGroups"].([]any)[0].(map[string]any)["outputs"].([]any)[1].(map[string]any)["audioDescriptionNames"] = []any{"b"}
	selectors := map[string]any{"audioSelectors": []any{
		map[string]any{"name": "s", "selectorSettings": map[string]any{"audioPidSelection": map[string]any{"pid": 257}}},
		map[string]any{"name": "t", "selectorSettings": map[string]any{"audioTrackSelection": map[string]any{"tracks": []any{map[string]any{"track": 1}}}}}}}
	pad := make([]byte, most-8*(mlMaxFrames/2+1))
	for name, test := range map[string]struct {
		audio    []byte
		message  string
		encoder  map[string]any
		settings map[string]any
	}{
		"small frames":      {bytes.Repeat(main, most/8), "more than 65536 frames", livePassThrough(nil), nil},
		"dependent streams": {append(slices.Clone(main), bytes.Repeat(dependent, most/8-1)...), "more than 16 bytes for each sample", livePassThrough(nil), nil},
		"one stream twice":  {append(bytes.Repeat(main, mlMaxFrames/2+1), pad...), "more than 65536 frames", twice, selectors},
	} {
		lab.objects["in/show.ts"] = testStream(0, []byte{0x87}, [][]byte{test.audio})
		channel := lab.channel(test.encoder, attachFile(lab.file(name, "s3ssl://in/show.ts"), "show", test.settings))
		expect(t, lab.live("POST", channel+"/start", nil), 200, "")
		began := time.Now()
		lab.pass(1)
		alerts := lab.live("GET", channel+"/alerts", nil).raw
		if lab.state(channel) != "IDLE" || !strings.Contains(alerts, test.message) || len(lab.objects["in/show.ts"]) < mjMaxFile-4<<10 || time.Since(began) > 20*time.Second {
			t.Fatal(name, len(lab.objects["in/show.ts"]), time.Since(began), alerts)
		}
		expect(t, lab.live("DELETE", channel, nil), 200, "")
	}
	// A segment is no larger than an object of Amazon S3: this playlist is one of 12 MB in 15 seconds.
	dense, text := bytes.Repeat(frame(0, 4096), 6), "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	for n := range 12 {
		lab.objects[fmt.Sprintf("in/s%d.ts", n)] = testStream(n*40, []byte{0x87}, slices.Repeat([][]byte{dense}, 40))
		text += fmt.Sprintf("#EXTINF:1.28,\ns%d.ts\n", n)
	}
	lab.objects["in/dense.m3u8"] = []byte(text + "#EXT-X-ENDLIST\n")
	pulled := func(name string, settings map[string]any) any {
		input := lab.live("POST", "/prod/inputs", map[string]any{"name": name, "type": "URL_PULL", "sources": []any{map[string]any{"url": "s3ssl://in/" + name}}})
		return attachFile(str(member(t, input.body, "input")["id"]), "live", settings)
	}
	channel := lab.channel(livePassThrough(map[string]any{"mode": "VOD", "segmentLength": 60}), pulled("dense.m3u8", nil))
	expect(t, lab.live("POST", channel+"/start", nil), 200, "")
	lab.pass(18)
	first, second := len(lab.objects["out/x/i-a_00001.eac3"]), len(lab.objects["out/x/i-a_00002.eac3"])
	if first > mjMaxFile || first < mlMaxPart-4096 || first+second != 12*40*len(dense)+2*73 {
		t.Fatal(first, second, lab.alerts(channel))
	}
	// A playlist is read only up to its own size and number of entries.
	const entry = "#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID=\"c\",NAME=\"c\"\n"
	for entries, message := range map[int]string{mpPlaylistBytes / len(entry): "more than 262144 bytes", mpPlaylistEntries + 1: "at most 200"} {
		name := fmt.Sprintf("%d.m3u8", entries)
		lab.objects["in/"+name] = []byte("#EXTM3U\n" + strings.Repeat(entry, entries) + "#EXT-X-STREAM-INF:BANDWIDTH=1\na.m3u8\n")
		channel := lab.channel(livePassThrough(nil), pulled(name, nil))
		expect(t, lab.live("POST", channel+"/start", nil), 200, "")
		lab.pass(1)
		if alerts := lab.live("GET", channel+"/alerts", nil).raw; !strings.Contains(alerts, message) {
			t.Fatal(message, alerts)
		}
	}
	// Every round of a loop ends a segment of each output, so 20 outputs need 5
	// seconds, also of a playlist whose end is not read at once.
	var modifiers []string
	for n := range mlMaxOutputs {
		modifiers = append(modifiers, fmt.Sprintf("-%d", n))
	}
	text = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n"
	for n := range 30 {
		lab.objects[fmt.Sprintf("in/t%d.ts", n)] = testStream(n*5, []byte{0x81}, testAC3("short", 5))
		text += fmt.Sprintf("#EXTINF:0.16,\nt%d.ts\n", n)
	}
	lab.objects["in/short.m3u8"], lab.objects["in/short.ts"] = []byte(text+"#EXT-X-ENDLIST\n"), testStream(0, []byte{0x81}, testAC3("short", 150))
	for state, loop := range map[string]string{"IDLE": "LOOP", "RUNNING": "CONTINUE"} {
		settings := map[string]any{"sourceEndBehavior": loop}
		for _, input := range []any{pulled("short.m3u8", settings), attachFile(lab.file("short", "s3ssl://in/short.ts"), "short", settings)} {
			channel := lab.channel(liveOutputs(map[string]any{"segmentLength": 10}, modifiers...), input)
			expect(t, lab.live("POST", channel+"/start", nil), 200, "")
			lab.pass(2)
			if alerts := lab.live("GET", channel+"/alerts", nil).raw; lab.state(channel) != state || strings.Contains(alerts, "has 4.80 seconds of frames that can be read, and the simulator needs at least 5.00") != (state == "IDLE") {
				t.Fatal(loop, lab.state(channel), alerts)
			}
			if state == "RUNNING" {
				expect(t, lab.live("POST", channel+"/stop", nil), 200, "")
			}
		}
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
	// The source has gone on without the channel, it has a discontinuity, which
	// leaves no trace, and a gap of 3.2 seconds, and then it ends.
	publish(20, 31, "#EXT-X-ENDLIST\n")
	list := string(lab.objects["in/live/high.m3u8"])
	list = strings.Replace(list, "#EXTINF:1.6,\ns22.ts\n#EXTINF:1.6,\ns23.ts\n#EXTINF:1.6,\ns24.ts\n", "#EXT-X-DISCONTINUITY\n", 1)
	lab.objects["in/live/high.m3u8"] = []byte(strings.Replace(list, "#EXTINF:1.6,\ns27.ts\n#EXTINF:1.6,\ns28.ts\n", "", 1))
	lab.pass(18)
	playlist, got = lab.listed()
	var seconds float64
	for line := range strings.Lines(playlist) {
		var length float64
		_, _ = fmt.Sscanf(line, "#EXTINF:%f,", &length)
		seconds += length
	}
	want := slices.Concat(frames(3, 15), frames(20, 22), frames(25, 27), frames(29, 32))
	if !bytes.Equal(got, want) || math.Abs(seconds-float64(len(want)/128)*0.032) > 0.001 || strings.Count(playlist, "#EXT-X-DISCONTINUITY\n") != 2 || !slices.Equal(lab.alerts(channel), []string{mlPaused + " CLEARED", mlPaused + " SET"}) {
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
	roleless := lab.channel(livePassThrough(nil), attached("show", "s3ssl://in/show.ts"))
	expect(t, lab.live("PUT", roleless, map[string]any{"name": "without a role"}), 200, "")
	named := lab.channel(livePassThrough(nil), attached("show", "s3ssl://in/show.ts"))
	expect(t, lab.live("PUT", named+"/schedule", map[string]any{"creates": map[string]any{"scheduleActions": []any{
		liveSchedule(strings.Repeat("n", mlMaxName+1), map[string]any{"immediateModeScheduleActionStartSettings": map[string]any{}}, switchTo("show"))}}}), 200, "")
	large := lab.channel(livePassThrough(nil), attached("show", "s3ssl://in/show.ts"))
	expect(t, lab.live("PUT", large, map[string]any{"roleArn": "arn:aws:iam::000000000000:role/live", "destinations": []any{
		map[string]any{"id": "d", "settings": []any{map[string]any{"url": "s3ssl://out/x/i"}}}, map[string]any{"id": strings.Repeat("x", 63700)}}}), 200, "")
	for want, channel := range map[string]string{
		"AacSettings":         lab.channel(encoded, attached("show", "s3ssl://in/show.ts")),
		"PAUSE_OUTPUT":        lab.channel(livePassThrough(map[string]any{"inputLossAction": "EMIT_OUTPUT"}), attached("show", "s3ssl://in/show.ts")),
		"RedundantManifest":   lab.channel(livePassThrough(map[string]any{"redundantManifest": "ENABLED"}), attached("show", "s3ssl://in/show.ts")),
		"KeepSegments":        lab.channel(livePassThrough(map[string]any{"indexNSegments": 9, "keepSegments": 9}), attached("show", "s3ssl://in/show.ts")),
		"needs an input":      lab.channel(livePassThrough(nil)),
		"RoleArn is required": roleless,
		"at most 255 bytes":   named,
		"InputAttachmentName": lab.channel(livePassThrough(nil), attachFile(lab.file("long", "s3ssl://in/show.ts"), strings.Repeat("n", mlMaxName+1), nil)),
		"too large to run":    large,
		"the same location":   lab.channel(liveOutputs(nil, "-a+b", "-ab"), attached("show", "s3ssl://in/show.ts")),
		"at most 240":         lab.channel(liveOutputs(map[string]any{"segmentLength": 1}, "-a", "-b", "-c", "-d", "-e"), attached("show", "s3ssl://in/show.ts")),
		"https://example.com": lab.channel(livePassThrough(nil), attached("outside", "https://example.com/a.ts")),
	} {
		got := lab.live("POST", channel+"/start", nil)
		if expect(t, got, 400, "BadRequestException"); !strings.Contains(fmt.Sprint(got.body), want) || lab.state(channel) != "IDLE" {
			t.Fatal(want, got.body)
		}
		expect(t, lab.live("POST", channel+"/stop", nil), 409, "ConflictException")
	}
}
