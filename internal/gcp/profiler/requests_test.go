package profiler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// wire returns a length-delimited field of a protocol buffer.
func wire(number byte, data ...byte) []byte {
	return append([]byte{number<<3 | 2, byte(len(data))}, data...)
}

// Only a gzip-compressed pprof profile whose references resolve is accepted.
func TestOtherContentIsRefused(t *testing.T) {
	pack := func(parts ...[]byte) []byte {
		var out bytes.Buffer
		zw := gzip.NewWriter(&out)
		_, _ = zw.Write(bytes.Join(parts, nil))
		_ = zw.Close()
		return out.Bytes()
	}
	first, name := wire(6), wire(6, 'c', 'p', 'u')
	timed := []byte{9 << 3, 0x80, 0x94, 0xeb, 0xdc, 0x03} // 1e9 ns
	good := [][]byte{first, name, wire(1, 8, 1, 16, 1), wire(3, 8, 1), wire(4, 8, 1, 16, 1), wire(5, 8, 1, 16, 1), wire(2, 8, 1, 16, 9),
		{7<<3 | 1, 0, 0, 0, 0, 0, 0, 0, 0}, wire(13, 0, 1)}
	for want, data := range map[string][]byte{
		"at most 1 MiB":                 nil,
		"is not gzip data":              []byte("text"),
		"is not complete gzip data":     pack(first)[:12],
		"larger than 8 MiB":             pack(make([]byte, 8<<20+1)),
		"must start with an empty":      pack(name),
		"malformed protocol buffer":     pack(first, []byte{0x2a, 9}),
		"IDs must be unique":            pack(first, wire(4, 8, 1), wire(4, 8, 1)),
		"IDs must be unique and nonz":   pack(first, wire(5)),
		"refers to a missing string":    pack(first, wire(1, 8, 3)),
		"one value for each sample":     pack(first, name, wire(1, 8, 1), wire(2, 16, 1, 16, 2)),
		"malformed protocol buffer.":    pack(first, []byte{4 << 3, 1}),
		"does not hold a pprof profile": pack(first, []byte{4<<3 | 3}),
	} {
		if _, err := readContent(data); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
	if recorded, err := readContent(pack(append(good[:7:7], timed)...)); err != nil || recorded != 1e9 {
		t.Error(recorded, err)
	}
}

// Agents and other clients get a reason for what the service does not take.
func TestRequestsAreChecked(t *testing.T) {
	db, err := core.New(filepath.Join(t.TempDir(), "team.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e, err := New(db.Database(), Config{Project: "profiler-local", Owner: "owner", Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) },
		Subject: func(context.Context) (string, bool) { return "owner", true }})
	if err != nil {
		t.Fatal(err)
	}
	send := func(code int, method, path, body, want string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		if e.ServeHTTP(w, r); w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s %.200s: %d %s, want %d with %s", method, path, body, w.Code, w.Body, code, want)
		}
		return w.Body.String()
	}
	const shop = `"deployment":{"projectId":"profiler-local","target":"shop"}`
	var session profile
	if err := json.Unmarshal([]byte(send(200, "POST", base, `{`+shop+`,"profileType":["WALL"]}`, "WALL")), &session); err != nil {
		t.Fatal(err)
	}
	member, bytes := "/cloudprofiler/v2/"+session.Name, `"profileBytes":"`+pprof(t, 1)+`"`
	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{501, "DELETE", member, "", "Unsupported local Cloud Profiler method"},
		{501, "GET", "/cloudprofiler/v1", "", "Unsupported local Cloud Profiler method"},
		{403, "GET", strings.Replace(base, "profiler-local", "other", 1), "", "PERMISSION_DENIED"},
		{400, "GET", base + "?why=1", "", "Unsupported or repeated query parameter."},
		{400, "GET", base + "?pageSize=-1", "", "Invalid pageSize."},
		{400, "GET", base + "?pageToken=x", "", "The page token does not belong to this list request."},
		{400, "GET", base + "?pageToken=" + base64.RawURLEncoding.EncodeToString([]byte("{}")), "", "The page token does not belong to this list request."},
		{400, "GET", base, "{}", "The request body must be empty."},
		{400, "POST", base, `[]`, "Supply one JSON object"},
		{400, "POST", base, `{` + shop + `}`, "Name between one and seven profile types."},
		{400, "POST", base, `{` + shop + `,"profileType":["GPU"]}`, "Unknown profile type."},
		{400, "POST", base, `{"deployment":{"projectId":"profiler-local","target":"Shop"},"profileType":["CPU"]}`, "a target of 1 to 255 lowercase letters"},
		{400, "POST", base, `{"deployment":{"projectId":"profiler-local","target":"shop","labels":{"A":""}},"profileType":["CPU"]}`, "Label names have 1 to 63 lowercase letters"},
		{403, "POST", base, `{"deployment":{"projectId":"other-project","target":"shop"},"profileType":["CPU"]}`, "PERMISSION_DENIED"},
		{400, "POST", base + ":createOffline", `{` + shop + `,"profileType":"PROFILE_TYPE_UNSPECIFIED"}`, "An offline profile needs a profileType."},
		{400, "POST", base + ":createOffline", `{` + shop + `,"profileType":"CPU","duration":"1m"}`, "A duration is a number of seconds"},
		{400, "PATCH", member, `{"name":"projects/profiler-local/profiles/x"}`, "The profile name must match the path."},
		{400, "PATCH", member, `{"profileType":"CPU",` + bytes + `}`, "Only profileBytes and labels can be updated."},
		{404, "PATCH", strings.TrimSuffix(member, session.Name[len(session.Name)-1:]) + "?updateMask=labels", `{}`, "Profile not found."},
		{200, "PATCH", member + "?updateMask=profile_bytes,labels", `{` + bytes + `,"labels":{"version":"2"}}`, session.Name},
		{200, "GET", base, "", `"labels":{"version":"2"}`},
	} {
		send(step.code, step.method, step.path, step.body, step.want)
	}
}
