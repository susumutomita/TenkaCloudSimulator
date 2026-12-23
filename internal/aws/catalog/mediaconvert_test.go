package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// testWAV builds a WAV file with a chunk of an odd size before the audio.
func testWAV(tag, channels, bits int, data []byte) []byte {
	le := binary.LittleEndian
	format := le.AppendUint16(nil, uint16(tag))
	format = le.AppendUint32(le.AppendUint16(format, uint16(channels)), 48000)
	format = le.AppendUint32(format, uint32(48000*channels*bits/8))
	format = le.AppendUint16(le.AppendUint16(format, uint16(channels*bits/8)), uint16(bits))
	if tag == wavExtensible {
		format = append(append(format, 22, 0, byte(bits), 0, 3, 0, 0, 0, wavPCM, 0), wavGUID...)
	}
	out := []byte("RIFF\x00\x00\x00\x00WAVELIST\x03\x00\x00\x00abc\x00fmt ")
	out = append(le.AppendUint32(out, uint32(len(format))), format...)
	return append(le.AppendUint32(append(out, "data"...), uint32(len(data))), data...)
}

func TestMediaConvertConvertsPCM(t *testing.T) {
	stereo := testWAV(wavExtensible, 2, 24, []byte{0x80, 0, 0, 0x80, 0, 0, 0x80, 1, 0, 0x80, 1, 0, 0xFF, 0xFF, 0x7F, 0xFF, 0xFF, 0x7F, 0, 0, 0x80, 1, 0, 0x80})
	for name, c := range map[string]struct {
		file []byte
		to   wavTarget
		want []byte // the samples of the output
		code int
	}{
		// 0.5 rounds to 0, 1.5 to 2, the largest sample saturates and -32767.99 rounds to -32768.
		"24 to 16 bits, mono": {stereo, wavTarget{Bits: 16, Channels: 1}, []byte{0, 0, 2, 0, 0xFF, 0x7F, 0, 0x80}, 0},
		"8 to 24 bits, stereo": {testWAV(wavPCM, 1, 8, []byte{0, 0x81}), wavTarget{Bits: 24, Channels: 2},
			[]byte{0, 0, 0x80, 0, 0, 0x80, 0, 0, 1, 0, 0, 1}, 0},
		"odd length":      {testWAV(wavPCM, 1, 16, []byte{1, 2}), wavTarget{Bits: 24, Extensible: true}, []byte{0, 1, 2}, 0},
		"truncated":       {stereo[:len(stereo)-1], wavTarget{}, nil, 1076},
		"wrong header":    {append([]byte("RIFX"), stereo[4:]...), wavTarget{}, nil, 1010},
		"float":           {testWAV(3, 1, 32, make([]byte, 4)), wavTarget{}, nil, 1030},
		"part of a frame": {testWAV(wavPCM, 2, 16, make([]byte, 6)), wavTarget{}, nil, 1075},
		"resampling":      {stereo, wavTarget{Rate: 44100}, nil, 1040},
	} {
		audio, err := parseWAV(c.file)
		if err == nil {
			c.to, err = c.to.resolve(audio)
		}
		var failure *MediaConvertFailure
		if errors.As(err, &failure); c.code != 0 || err != nil {
			if failure == nil || failure.Code != c.code {
				t.Errorf("%s: want %d, got %v", name, c.code, err)
			}
			continue
		}
		out := c.to.write(audio)
		again, err := parseWAV(out)
		if err != nil || !bytes.Equal(again.data, c.want) || again.rate != 48000 || len(out)%2 != 0 || int(binary.LittleEndian.Uint32(out[4:])) != len(out)-8 {
			t.Errorf("%s: %v % x", name, err, out)
		}
	}
}

func TestMediaConvertRunsJobs(t *testing.T) {
	h, ctx := newHarness(t, mediaConvert), context.Background()
	input := testWAV(wavPCM, 2, 16, []byte{2, 0, 4, 0})
	objects, denied := map[string][]byte{"in/a$1.wav": input}, ""
	h.engine.cfg.MediaConvert = MediaConvertIO{
		Role: func(context.Context, *sql.Tx, string) (func(string, string) bool, error) {
			return func(action, resource string) bool { return action+" "+resource != denied }, nil
		},
		Objects: B2BIObjects{
			Read: func(_ context.Context, _ *sql.Tx, _, _, key string, _ int) ([]byte, error) {
				if objects[key] == nil {
					return nil, sql.ErrNoRows
				}
				return objects[key], nil
			},
			Bucket: func(context.Context, *sql.Tx, string, string) error { return nil },
			Write: func(_ context.Context, _ *sql.Tx, _, _, key string, data []byte) error {
				objects[key] = data
				return nil
			}},
	}
	const base = "/2017-08-29"
	call := func(method, path string, body any, status int, code string) map[string]any {
		t.Helper()
		got := h.rest("mediaconvert", method, base+path, body)
		expect(t, got, status, code)
		job, _ := got.body["job"].(map[string]any)
		return job
	}
	request := func(key, codec string) any {
		return json.RawMessage(fmt.Sprintf(`{"role":"arn:aws:iam::000000000000:role/media","queue":"held","clientRequestToken":%q,"settings":{
			"inputs":[{"fileInput":"s3://media/in/%s","audioSelectors":{"Audio Selector 1":{}}}],
			"outputGroups":[{"outputGroupSettings":{"type":"FILE_GROUP_SETTINGS","fileGroupSettings":{"destination":"s3://media/out/"}},"outputs":[{"nameModifier":"-mono",
			"containerSettings":{"container":"RAW"},"audioDescriptions":[{"codecSettings":{"codec":%q,"wavSettings":{"channels":1}}}]}]}]}}`, key+codec, key, codec))
	}
	submit := func(key string) string {
		t.Helper()
		return str(call("POST", "/jobs", request(key, "WAV"), 201, "")["id"])
	}
	status := func(id, member string) any { t.Helper(); return call("GET", "/jobs/"+id, nil, 200, "")[member] }
	w := &transcoder{e: h.engine, unreadable: map[string]bool{}}
	call("POST", "/queues", map[string]any{"name": "held", "status": "PAUSED"}, 201, "")
	call("POST", "/jobs", request("a$1.wav", "AAC"), 400, "BadRequestException")
	for from, to := range map[string]string{`"-mono"`: `"-$dt$"`, `{"role"`: `{"userMetadata":{"aws:x":""},"role"`} {
		call("POST", "/jobs", json.RawMessage(strings.Replace(string(request("a$1.wav", "WAV").(json.RawMessage)), from, to, 1)), 400, "BadRequestException")
	}
	// An older version let a caller pause a queue named Default.
	expect(t, h.rest("mediaconvert", "GET", base+"/queues/Default", nil), 200, "")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document, '$.Status', 'PAUSED') WHERE name='Default'"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(h.db, h.engine.cfg, []*Service{mediaConvert}); err != nil {
		t.Fatal(err)
	}
	if queue := h.rest("mediaconvert", "GET", base+"/queues/Default", nil).body["queue"].(map[string]any); queue["status"] != "ACTIVE" {
		t.Fatalf("the system queue stays paused: %v", queue)
	}
	far := httptest.NewRequest("GET", base+"/queues", nil)
	sign(far, "mediaconvert", "ap-northeast-1")
	expect(t, h.do(far), 200, "")
	call("POST", "/jobs", map[string]any{"role": "r", "queue": "arn:aws:mediaconvert:ap-northeast-1:000000000000:queues/Default", "settings": map[string]any{}}, 404, "NotFoundException")
	h.policy.deny["iam:PassRole arn:aws:iam::000000000000:role/media"] = true
	call("POST", "/jobs", request("a$1.wav", "WAV"), 403, "AccessDeniedException")
	clear(h.policy.deny)
	id, again, missing, stopped := submit("a$1.wav"), submit("a$1.wav"), submit("b.wav"), submit("c.wav")
	if again != id || w.next(ctx) || status(id, "status") != "SUBMITTED" {
		t.Fatal("a repeated token made another job, or a paused queue started one")
	}
	// A retry gets the first job even when its template has changed or is gone.
	call("POST", "/queues", map[string]any{"name": "idle", "status": "PAUSED"}, 201, "")
	call("POST", "/jobTemplates", map[string]any{"name": "t", "queue": "arn:aws:mediaconvert:us-east-1:000000000000:queues/idle", "priority": 1, "settings": map[string]any{}}, 201, "")
	templated := json.RawMessage(strings.Replace(string(request("t", "WAV").(json.RawMessage)), `"queue":"held"`, `"jobTemplate":"t"`, 1))
	first := call("POST", "/jobs", templated, 201, "")
	for _, change := range []func(){
		func() { call("PUT", "/jobTemplates/t", map[string]any{"priority": 2}, 200, "") },
		func() { expect(t, h.rest("mediaconvert", "DELETE", base+"/jobTemplates/t", nil), 202, "") },
	} {
		change()
		if retried := call("POST", "/jobs", templated, 201, ""); retried["id"] != first["id"] || retried["priority"] != json.Number("1") {
			t.Fatalf("the retry gave %v", retried)
		}
	}
	h.policy.deny["mediaconvert:CreateJob arn:aws:mediaconvert:us-east-1:000000000000:jobTemplates/t"] = true
	call("POST", "/jobs", templated, 403, "AccessDeniedException")
	clear(h.policy.deny)
	call("PUT", "/queues/held", map[string]any{"status": "ACTIVE"}, 200, "")
	// The first start is interrupted; the job runs again and says so.
	if job, err := w.start(ctx); err != nil || job == nil || status(id, "status") != "PROGRESSING" {
		t.Fatalf("start: %v", err)
	}
	if done := w.next(ctx); !done || !bytes.Equal(objects["out/a$1-mono.wav"][44:], []byte{3, 0}) {
		t.Fatalf("output % x", objects["out/a$1-mono.wav"])
	}
	if job := call("GET", "/jobs/"+id, nil, 200, ""); job["status"] != "COMPLETE" || job["retryCount"] != json.Number("1") || job["outputGroupDetails"] == nil {
		t.Fatalf("complete %v", job)
	}
	call("DELETE", "/jobs/"+id, nil, 409, "ConflictException")
	call("DELETE", "/queues/held", nil, 409, "ConflictException")
	if w.next(ctx); status(missing, "errorCode") != json.Number("1404") {
		t.Fatal("a missing input did not end the job")
	}
	// A job that is canceled while it runs writes nothing.
	objects["in/c.wav"] = input
	job, err := w.start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, err := w.convert(ctx, job)
	call("DELETE", "/jobs/"+stopped, nil, 202, "")
	if err = w.finish(ctx, job, files, err); err != nil || objects["out/c-mono.wav"] != nil || status(stopped, "status") != "CANCELED" {
		t.Fatalf("canceled job: %v", err)
	}
	denied = "s3:PutObject arn:aws:s3:::media/out/a$1-mono.wav"
	h.now = h.now.Add(61e9)
	refused := submit("a$1.wav")
	if w.next(ctx); refused == id || status(refused, "errorCode") != json.Number("1401") {
		t.Fatal("the role wrote without permission")
	}
	page := h.rest("mediaconvert", "GET", base+"/jobs?maxResults=3&queue=held", nil)
	list := page.body["jobs"].([]any)
	rest := h.rest("mediaconvert", "GET", base+"/jobs?maxResults=3&queue=held&nextToken="+str(page.body["nextToken"]), nil).body["jobs"].([]any)
	if len(list) != 3 || list[0].(map[string]any)["id"] != refused || len(rest) != 1 || rest[0].(map[string]any)["id"] != id {
		t.Fatalf("list %v then %v", list, rest)
	}
}
