package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	project = "projects/local-project"
	list    = "/logging/v2/entries:list"
	write   = "/logging/v2/entries:write"
)

// keeper is another service of the simulator with entries of its own.
type keeper []string

func (k keeper) LogEntries(context.Context, *sql.Tx, time.Time) ([]json.RawMessage, error) {
	entries := []json.RawMessage{}
	for _, entry := range k {
		entries = append(entries, json.RawMessage(entry))
	}
	return entries, nil
}

type bench struct {
	*testing.T
	path    string
	store   *core.Store
	engine  *Engine
	subject string
	now     time.Time
}

func newBench(t *testing.T, others ...string) *bench {
	b := &bench{T: t, path: filepath.Join(t.TempDir(), "state.db"), subject: "owner", now: time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)}
	b.open(others...)
	t.Cleanup(func() { b.store.Close() })
	return b
}

func (b *bench) open(others ...string) {
	b.Helper()
	var err error
	if b.store, err = core.New(b.path); err != nil {
		b.Fatal(err)
	}
	b.engine, err = New(b.store.Database(), Config{Project: "local-project", Number: "100000000001", Owner: "owner", Sources: []Source{keeper(others)},
		Subject: func(context.Context) (string, bool) { return b.subject, true }, Now: func() time.Time { return b.now }})
	if err != nil {
		b.Fatal(err)
	}
}

func (b *bench) call(method, path, body string, code int, part string) string {
	b.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if !Owns(r) {
		b.Fatal(path)
	}
	b.engine.ServeHTTP(w, r)
	if reply := w.Body.String(); w.Code != code || !strings.Contains(reply, part) {
		b.Errorf("%s %s %.300s: %d %.600s, not %s", method, path, body, w.Code, reply, part)
	}
	return w.Body.String()
}

var insertIDs = regexp.MustCompile(`"insertId":"([^"]+)"`)

// ids lists entries and returns the IDs that they were written with.
func (b *bench) ids(filter, more string) string {
	b.Helper()
	quoted, _ := json.Marshal(filter)
	found := []string{}
	for _, match := range insertIDs.FindAllStringSubmatch(b.call("POST", list, `{"resourceNames":["`+project+`"],"filter":`+string(quoted)+more+`}`, 200, ""), -1) {
		found = append(found, match[1])
	}
	return strings.Join(found, " ")
}

// TestEntries follows entries from writing them to the end of their log.
func TestEntries(t *testing.T) {
	b := newBench(t, `{"logName":"projects/local-project/logs/errors.example%2Freported","insertId":"other","timestamp":"2027-01-15T07:30:00Z","severity":"ERROR","resource":{"type":"global"}}`)
	b.call("POST", write, `{"logName":"`+project+`/logs/app%2Fweb","resource":{"type":"global"},"labels":{"a":"1","b":"1"},"entries":[
		{"insertId":"one","timestamp":"2027-01-15T07:00:00Z","textPayload":"","labels":{"b":"2"},"metadata":{"userLabels":{"x":"y"}}},
		{"insertId":"two","severity":500,"jsonPayload":{"n":1.5},"httpRequest":{"status":404,"latency":"1.500s","responseSize":"12"}},
		{"insertId":"old","timestamp":"2026-12-01T00:00:00Z"},{"insertId":"one","timestamp":"2027-01-15T07:00:00Z","textPayload":"a duplicate"}]}`, 200, "{}")
	reply := b.call("POST", list, `{"resourceNames":["projects/100000000001"]}`, 200, `{"logName":"projects/local-project/logs/app%2Fweb","resource":{"type":"global","labels":{"project_id":"local-project"}},"timestamp":"2027-01-15T07:00:00Z","receiveTimestamp":"2027-01-15T08:00:00Z","insertId":"one","textPayload":"","labels":{"a":"1","b":"2"}}`)
	for _, part := range []string{`"severity":"ERROR","insertId":"two","jsonPayload":{"n":1.5},"httpRequest":{"status":404,"responseSize":"12","latency":"1.500s"}`, `"insertId":"other"`} {
		if !strings.Contains(reply, part) {
			t.Error(part, "is missing in", reply)
		}
	}
	if order := b.ids("", ""); order != "one other two" {
		t.Error(order)
	}
	b.call("GET", "/logging/v2/"+project+"/logs", "", 200, `{"logNames":["projects/local-project/logs/app%2Fweb","projects/local-project/logs/errors.example%2Freported"]}`)

	// A page goes on after the last entry of the one before, in both directions.
	for order, want := range map[string]string{"asc": "one other two", "desc": "two other one"} {
		found, token := []string{}, ""
		for range 3 {
			reply := b.call("POST", list, `{"resourceNames":["`+project+`"],"orderBy":"timestamp `+order+`","pageSize":1,"pageToken":"`+token+`"}`, 200, "insertId")
			var page struct{ NextPageToken string }
			if err := json.Unmarshal([]byte(reply), &page); err != nil {
				t.Fatal(err)
			}
			found, token = append(found, insertIDs.FindStringSubmatch(reply)[1]), page.NextPageToken
		}
		if strings.Join(found, " ") != want || token != "" {
			t.Error(order, found, token)
		}
	}
	b.call("POST", list, `{"resourceNames":["`+project+`"],"pageToken":"AAAA"}`, 400, "page token")
	token := regexp.MustCompile(`"nextPageToken":"([^"]+)"`).FindStringSubmatch(b.call("POST", list, `{"resourceNames":["`+project+`"],"pageSize":1}`, 200, ""))[1]
	b.call("POST", list, `{"resourceNames":["`+project+`"],"filter":"a","pageToken":"`+token+`"}`, 400, "page token")
	b.call("DELETE", "/logging/v2/"+project+"/logs/errors.example%2Freported", "", 400, "Another service")
	var stored int // without the duplicate and the one that is too old
	if err := b.store.Database().QueryRow("SELECT count(*) FROM gcp_log_entries").Scan(&stored); err != nil || stored != 2 {
		t.Error(stored, err)
	}

	// Without partialSuccess one bad entry stops all, and dryRun stores none.
	bad := `"logName":"` + project + `/logs/x","resource":{"type":"global"},"entries":[{"insertId":"good"},{"logName":"projects/other/logs/x"}]}`
	b.call("POST", write, `{`+bad, 403, "PERMISSION_DENIED")
	for _, name := range []string{"dryRun", "dry_run"} {
		b.call("POST", write, `{"`+name+`":true,"partialSuccess":true,`+bad, 403, "")
	}
	if found := b.ids(`log_id("x")`, ""); found != "" {
		t.Error(found)
	}
	b.call("POST", write, `{"partialSuccess":true,`+bad, 403, `"logEntryErrors":{"1":{"code":7,`)
	if found := b.ids(`log_id("x")`, ""); found != "good" {
		t.Error(found)
	}
	labels := []string{}
	for i := range maxLabels + 1 {
		labels = append(labels, fmt.Sprintf(`"%d":""`, i))
	}
	for body, reason := range map[string]string{
		`{"logName":"` + project + `/logs/x","resource":{"type":"global"},"entries":[{"labels":{` + strings.Join(labels, ",") + `}}]}`: "64 labels",
		`{"entries":[]}`: "at least one", `{"entries":[{"resource":{"type":"global"}}]}`: "logName", `{"entries":[{"logName":"` + project + `/logs/x"}]}`: "resource",
		`{"entries":[{"logName":"` + project + `/logs/a b","resource":{"type":"global"}}]}`:                                                     "URL-encoded",
		`{"entries":[{"logName":"` + project + `/logs/x","resource":{"type":"global"},"textPayload":"a","jsonPayload":{}}]}`:                    "only one",
		`{"entries":[{"logName":"` + project + `/logs/x","resource":{"type":"global"},"protoPayload":{}}]}`:                                     "protoPayload",
		`{"entries":[{"logName":"` + project + `/logs/x","resource":{"type":"global"},"severity":"LOUD"}]}`:                                     "severity",
		`{"entries":[{"logName":"` + project + `/logs/x","resource":{"type":"global"},"textPayload":"` + strings.Repeat("a", maxEntry) + `"}]}`: "size",
	} {
		b.call("POST", write, body, 400, reason)
	}

	b.store.Close()
	b.open()
	b.call("DELETE", "/logging/v2/"+project+"/logs/app%2Fweb", "", 200, "{}")
	b.call("DELETE", "/logging/v2/"+project+"/logs/app%2Fweb", "", 404, "no entries")
	if order := b.ids("", ""); order != "good" {
		t.Error(order)
	}
	b.now = b.now.Add(retention + time.Hour)
	if order := b.ids("", ""); order != "" {
		t.Error("30 days later:", order)
	}
	b.call("POST", "/logging/v2/entries:tail", `{}`, 501, "UNIMPLEMENTED")
	b.call("POST", list, `{"resourceNames":["projects/other"]}`, 403, "PERMISSION_DENIED")
	b.subject = "somebody"
	b.call("POST", list, `{"resourceNames":["`+project+`"]}`, 403, "PERMISSION_DENIED")
}

// TestFilters selects between three entries.
func TestFilters(t *testing.T) {
	b := newBench(t)
	b.call("POST", write, `{"logName":"`+project+`/logs/app%2Fweb","entries":[
		{"insertId":"a","timestamp":"2027-01-15T01:00:00Z","resource":{"type":"global"},"severity":"ERROR","textPayload":"Disk FULL on host-1","labels":{"k8s.io/app":"web"},"httpRequest":{"latency":"3s","status":500}},
		{"insertId":"b","timestamp":"2027-01-15T02:00:00Z","resource":{"type":"gce_instance","labels":{"zone":"z1"}},"severity":"INFO","jsonPayload":{"message":"disk ok","n":10,"tags":["x","y"],"in":{"none":null,"up":true}},"trace":"t1"},
		{"insertId":"c","timestamp":"2027-01-15T03:00:00Z","resource":{"type":"global"},"jsonPayload":{"message":"\"quoted\"","n":9}}]}`, 200, "{}")
	for filter, want := range map[string]string{
		"": "a b c", "-- all\n": "a b c", "disk": "a b", `"disk full"`: "a", "disk NOT ok": "a", "-disk": "c", "disk -ok": "a",
		// NOT binds more than OR, and OR more than AND.
		`insertId=a OR insertId=b AND severity=INFO`: "b", `NOT insertId=a OR insertId=a`: "a b c", `insertId=(a OR c) insertId!=a`: "c", `(insertId=a) OR (insertId=b severity=ERROR)`: "a",
		`severity>=ERROR`: "a", `severity<info`: "c", `severity=200`: "b", `SEVERITY:*`: "a b", `severity>=LOUD`: "",
		`timestamp>="2027-01-15T02:00:00Z" timestamp<"2027-01-15T03:00:00Z"`: "b", `timestamp>"2027-01-15T10:00:00+09:00"`: "b c", `timestamp<"2027-01-15"`: "", `timestamp<"2027-01-15T02:00:01Z"`: "a b",
		`textPayload="disk full on host-1"`: "a", `textPayload:FULL`: "a", `textPayload=""`: "b c", `textPayload=~"disk"`: "", `textPayload=~"^Disk .*\d$"`: "a", `textPayload!~"Disk"`: "b c",
		`labels."k8s.io/app"=WEB`: "a", `labels.other!=x`: "", `NOT labels.other=x`: "a b c", `labels:*`: "a", `resource.labels.zone=z1`: "b", `resource.labels.project_id=local-project`: "a b c",
		`httpRequest.latency>2.5s`: "a", `httpRequest.status>=400`: "a", `httpRequest.status<400`: "b c", `httpRequest:*`: "a", `httprequest.remoteip=""`: "a b c",
		`jsonPayload.n>9`: "b", `jsonPayload.n="9"`: "c", `jsonPayload.n!=9`: "b", `jsonPayload.N=9`: "", `jsonPayload.tags=y`: "b", `jsonPayload.in.up=True`: "b", `jsonPayload.in.none=NULL_VALUE`: "b",
		`jsonPayload.message="\"quoted\""`: "c", `jsonPayload:quoted`: "c", `jsonPayload.message:("disk" AND "ok")`: "b", `trace:*`: "b", `split.index=0`: "a b c",
		`log_id("app/web")`: "a b c", `log_id("app%2Fweb")`: "", `logName="` + project + `/logs/app%2Fweb" AND severity=DEFAULT`: "c", `source(` + project + `)`: "a b c", `source(folders/1)`: "",
	} {
		if found := b.ids(filter, ""); found != want {
			t.Errorf("%s: %q, not %q", filter, found, want)
		}
	}
	for filter, reason := range map[string]string{
		`thud=1`: "thud", `textPayload.thud=1`: "thud", `labels=x`: "fields of its own", `severity=`: "missing", `(a`: "parenthesis", `a)`: "parenthesis", `"a`: "quotation", `a AND`: "missing", `a, b`: "missing",
		`textPayload=~foo`: "double quotes", `textPayload=~"("`: "RE2", `textPayload=~"a{900}b{900}"`: "large", `textPayload=-x`: "hyphen", `textPayload:a*`: "asterisk", `sample(insertId, 0.1)`: "functions",
		strings.Repeat("(", 60) + "a": "levels", strings.Repeat("a ", 501): "500 values", strings.Repeat("a", maxFilter+1): "characters",
	} {
		quoted, _ := json.Marshal(filter)
		b.call("POST", list, `{"resourceNames":["`+project+`"],"filter":`+string(quoted)+`}`, 400, reason)
	}
}

// TestRoom fills the store: the entries written first make room for later ones.
func TestRoom(t *testing.T) {
	b := newBench(t)
	if _, err := b.store.Database().Exec(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<?1)
		INSERT INTO gcp_log_entries(project, stamp, insert_id, log, size, entry) SELECT 'local-project', ?2+i, 's'||i, 'x', 300, CAST('{}' AS BLOB) FROM s`, maxEntries, b.now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	b.call("POST", write, `{"logName":"`+project+`/logs/x","resource":{"type":"global"},"entries":[{"insertId":"new","timestamp":"2027-01-15T00:00:00Z"}]}`, 200, "{}")
	var left, first int
	if err := b.store.Database().QueryRow("SELECT count(*), min(seq) FROM gcp_log_entries").Scan(&left, &first); err != nil {
		t.Fatal(err)
	}
	if left != maxEntries-maxEntries/10 || b.ids("insertId=new", "") != "new" {
		t.Error(left, first)
	}
	// A search whose budget ends after some entries tells where to go on.
	filter, err := b.engine.parse("nothing")
	if err != nil {
		t.Fatal(err)
	}
	work, cancel := budget.New(t.Context())
	defer cancel()
	if err := work.Spend(budget.Work - 100*rowBytes); err != nil {
		t.Fatal(err)
	}
	s := search{limit: math.MaxInt64}
	if found, more, err := b.engine.find(work, &s, &rest.Request{Now: b.now}, filter, 1); err != nil || len(found) != 0 || !more || s.last.stamp == 0 {
		t.Error(len(found), more, err, s.last)
	}
}
