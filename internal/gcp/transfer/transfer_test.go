package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

type bench struct {
	*testing.T
	db      *sql.DB
	engine  *Engine
	subject string
	now     time.Time
}

func newBench(t *testing.T) *bench {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := &bench{T: t, db: store.Database(), subject: "owner", now: time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)}
	if _, err := storage.New(b.db, storage.Config{Environment: "local", Projects: []storage.Project{{ID: "local-project", Number: "1"}},
		AuthorizeTx: func(context.Context, *sql.Tx, storage.Actor, string, storage.Resource) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{"from", "into"} {
		if _, err := b.db.Exec("INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES('local',?,'local-project','US','2026-01-01T00:00:00Z')", bucket); err != nil {
			t.Fatal(err)
		}
	}
	b.start()
	return b
}

func (b *bench) start() {
	var err error
	if b.engine, err = New(b.db, Config{Environment: "local", Project: "local-project", Owner: "owner",
		Subject: func(context.Context) (string, bool) { return b.subject, true }, Now: func() time.Time { return b.now }}); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) call(method, path, body string, code int, parts ...string) string {
	b.Helper()
	r := httptest.NewRequest(method, Prefix+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	b.engine.ServeHTTP(w, r)
	for _, part := range append(parts, "") {
		if w.Code != code || !strings.Contains(w.Body.String(), part) {
			b.Errorf("%s %s %.300s: %d %.900s, not %s", method, path, body, w.Code, w.Body, part)
		}
	}
	return w.Body.String()
}

func (b *bench) put(bucket string, names ...string) {
	b.Helper()
	for _, name := range names {
		name, text, _ := strings.Cut(name, "=")
		if err := b.engine.inside(b.Context(), func(tx *sql.Tx) error {
			return storage.WriteProjectText(b.Context(), tx, "local", "local-project", bucket, name, []byte(text))
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// has compares the names and contents of all objects of a bucket.
func (b *bench) has(bucket, want string) {
	b.Helper()
	found := []string{}
	objects, err := storage.ListProjectObjects(b.Context(), b.db, "local", "local-project", bucket, "")
	for _, o := range objects {
		data, wrong := storage.ReadProjectObject(b.Context(), b.db, "local", "local-project", bucket, o.Name, 100)
		if found = append(found, o.Name+"="+string(data)); wrong != nil {
			err = wrong
		}
	}
	if got := strings.Join(found, " "); err != nil || got != want {
		b.Errorf("%s has %s, not %s (%v)", bucket, got, want, err)
	}
}

// work lets the worker do all that is due.
func (b *bench) work() {
	b.Helper()
	for wait := time.Duration(0); wait == 0; {
		var err error
		if wait, err = b.engine.turn(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

const project = `"projectId":"local-project"`

// job makes a transfer job between the buckets with more members of its spec.
func (b *bench) job(name, more string) {
	b.Helper()
	b.call("POST", "transferJobs", `{"name":"transferJobs/`+name+`",`+project+`,"status":"ENABLED","transferSpec":{"gcsDataSource":{"bucketName":"from"},"gcsDataSink":{"bucketName":"into"}`+more+`}}`, 200, `"name":"transferJobs/`+name+`"`)
}

// run starts an operation of a job and returns its path.
func (b *bench) run(name string) string {
	b.Helper()
	var o struct{ Name string }
	if err := json.Unmarshal([]byte(b.call("POST", "transferJobs/"+name+":run", "{"+project+"}", 200, `"status":"QUEUED"`)), &o); err != nil {
		b.Fatal(err)
	}
	return o.Name
}

func TestTransfers(t *testing.T) {
	b := newBench(t)
	b.put("from", "a=1", "logs/b=22", "logs/old/c=333")
	b.job("all", "")
	b.work()
	b.has("into", "") // a job without a schedule waits for run
	first := b.run("all")
	b.call("POST", "transferJobs/all:run", "{"+project+"}", 400, "FAILED_PRECONDITION", first)
	b.work()
	b.has("into", "a=1 logs/b=22 logs/old/c=333")
	b.call("GET", first, "", 200, `"done":true`, `"status":"SUCCESS"`, `"transferJobName":"transferJobs/all"`, `"counters":{"objectsFoundFromSource":"3","bytesFoundFromSource":"6","objectsCopiedToSink":"3","bytesCopiedToSink":"6"}`, "google.protobuf.Empty")
	b.call("GET", "transferJobs/all?projectId=local-project", "", 200, `"latestOperationName":"`+first+`"`)

	// Only what differs is copied again, unless the options say otherwise.
	b.put("from", "a=4")
	b.put("into", "logs/more=5", "x=6")
	for _, test := range []struct{ name, more, counters, from, into string }{
		{"differs", "", `{"objectsFoundFromSource":"1","bytesFoundFromSource":"1","objectsFromSourceSkippedBySync":"2","bytesFromSourceSkippedBySync":"5","objectsCopiedToSink":"1","bytesCopiedToSink":"1"}`,
			"a=4 logs/b=22 logs/old/c=333", "a=4 logs/b=22 logs/more=5 logs/old/c=333 x=6"},
		{"always", `,"transferOptions":{"overwriteWhen":"ALWAYS"},"objectConditions":{"includePrefixes":["a"]}`, `{"objectsFoundFromSource":"1","bytesFoundFromSource":"1","objectsCopiedToSink":"1","bytesCopiedToSink":"1"}`,
			"a=4 logs/b=22 logs/old/c=333", "a=4 logs/b=22 logs/more=5 logs/old/c=333 x=6"},
		{"young", `,"objectConditions":{"minTimeElapsedSinceLastModification":"172800s"}`, `{}`, "a=4 logs/b=22 logs/old/c=333", "a=4 logs/b=22 logs/more=5 logs/old/c=333 x=6"},
		{"unique", `,"transferOptions":{"deleteObjectsUniqueInSink":true},"objectConditions":{"includePrefixes":["logs/"],"excludePrefixes":["logs/old"]}`,
			`{"objectsFoundOnlyFromSink":"1","bytesFoundOnlyFromSink":"1","objectsFromSourceSkippedBySync":"1","bytesFromSourceSkippedBySync":"2","objectsDeletedFromSink":"1","bytesDeletedFromSink":"1"}`,
			"a=4 logs/b=22 logs/old/c=333", "a=4 logs/b=22 logs/old/c=333 x=6"},
		{"move", `,"gcsDataSource":{"bucketName":"from","path":"logs/"},"gcsDataSink":{"bucketName":"into","path":"moved/"},"transferOptions":{"deleteObjectsFromSourceAfterTransfer":true}`,
			`{"objectsFoundFromSource":"2","bytesFoundFromSource":"5","objectsCopiedToSink":"2","bytesCopiedToSink":"5","objectsDeletedFromSource":"2","bytesDeletedFromSource":"5"}`,
			"a=4", "a=4 logs/b=22 logs/old/c=333 moved/b=22 moved/old/c=333 x=6"},
	} {
		if test.name == "move" { // with paths of its own
			b.call("POST", "transferJobs", `{"name":"transferJobs/move",`+project+`,"status":"DISABLED","transferSpec":{`+test.more[1:]+`}}`, 200)
		} else {
			b.job(test.name, test.more)
		}
		o := b.run(test.name)
		b.work()
		b.call("GET", o, "", 200, `"counters":`+test.counters)
		b.has("from", test.from)
		b.has("into", test.into)
	}

	// Without its bucket an operation fails, and so does one whose new names
	// are too long, after it has copied the rest.
	b.put("from", strings.Repeat("n", 900)+"=1")
	b.call("PATCH", "transferJobs/all", `{`+project+`,"transferJob":{"description":"d","transferSpec":{"gcsDataSource":{"bucketName":"from"},"gcsDataSink":{"bucketName":"into","path":"`+strings.Repeat("p", 200)+`/"}}},"updateTransferJobFieldMask":"transfer_spec"}`, 200)
	long := b.run("all")
	b.work()
	b.call("GET", long, "", 200, `"status":"FAILED"`, `"objectsCopiedToSink":"1"`, `"objectsFromSourceFailed":"1"`, `"errorCode":"RESOURCE_EXHAUSTED","errorCount":"1"`, `"error":{"code":8`)
	if _, err := b.db.Exec("DELETE FROM gcp_storage_objects WHERE bucket='into'; DELETE FROM gcp_storage_buckets WHERE name='into'"); err != nil {
		t.Fatal(err)
	}
	gone := b.run("all")
	b.work()
	b.call("GET", gone, "", 200, `"errorCode":"NOT_FOUND"`, `"url":"gs://into/"`)
	b.call("GET", "transferOperations?filter="+url.QueryEscape(`{`+project+`,"jobNames":["transferJobs/all"],"transferStatuses":["failed"]}`), "", 200, `{"operations":[{`, gone, long)
}

// TestInterruptions stops operations in every way.
func TestInterruptions(t *testing.T) {
	b := newBench(t)
	b.put("from", "a=1", "b=2", "c=3")
	b.job("j", "")
	o := b.run("j")
	b.call("POST", o+":pause", "{}", 200)
	b.work()
	b.has("into", "")
	b.call("POST", o+":resume", "{}", 200)

	// The process stops after the first object, which then is not counted twice.
	running, err := b.engine.take(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s := &spec{Source: &gcsData{Bucket: "from"}, Sink: &gcsData{Bucket: "into"}}
	if err := b.engine.step(t.Context(), running.seq, "1a", func(tx *sql.Tx, p *progress) error {
		return b.engine.move(t.Context(), tx, s, item{"1a", "a", 1, false}, &p.Counters)
	}); err != nil {
		t.Fatal(err)
	}
	// A pause during the work stops it at the next object.
	b.call("POST", o+":pause", "{}", 200)
	if err := b.engine.step(t.Context(), running.seq, "1b", func(*sql.Tx, *progress) error { return nil }); !errors.Is(err, errStopped) {
		t.Error(err)
	}
	b.call("POST", o+":resume", "{}", 200)
	b.start()
	b.work()
	b.has("into", "a=1 b=2 c=3")
	b.call("GET", o, "", 200, `"status":"SUCCESS"`, `"counters":{"objectsFoundFromSource":"3","bytesFoundFromSource":"3","objectsCopiedToSink":"3","bytesCopiedToSink":"3"}`)
	b.call("POST", o+":cancel", "{}", 200, "{}") // does nothing
	b.call("POST", o+":pause", "{}", 400, "SUCCESS")

	o = b.run("j")
	b.call("POST", o+":cancel", "", 200)
	b.call("GET", o, "", 200, `"status":"ABORTED"`, `"error":{"code":1`)
	o = b.run("j")
	b.call("DELETE", "transferJobs/j?projectId=local-project", "", 200, "{}")
	b.call("GET", o, "", 200, `"status":"ABORTED"`)
	b.call("POST", "transferJobs/j:run", "{"+project+"}", 400, "deleted")
	b.call("GET", "transferJobs?filter="+url.QueryEscape("{"+project+"}"), "", 200, "{}")
	b.call("GET", "transferJobs?filter="+url.QueryEscape("{"+project+`,"jobStatuses":["DELETED"]}`), "", 200, `"status":"DELETED"`, "deletionTime")
	b.call("POST", "transferJobs", `{"name":"transferJobs/j",`+project+`,"status":"ENABLED","transferSpec":{"gcsDataSource":{"bucketName":"from"},"gcsDataSink":{"bucketName":"into"}}}`, 409, "ALREADY_EXISTS")
	b.now = b.now.Add(forgotten + time.Second)
	b.work()
	b.call("GET", "transferJobs/j?projectId=local-project", "", 404)
	b.call("GET", o, "", 404)
}

func TestSchedules(t *testing.T) {
	b := newBench(t)
	at := func(clock string) time.Time {
		parsed, err := time.Parse(time.RFC3339, "2027-01-"+clock+":00Z")
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	const from, until = `"scheduleStartDate":{"year":2027,"month":1,"day":10}`, `"scheduleEndDate":{"year":2027,"month":1,"day":12}`
	for _, test := range []struct{ given, now, isNew, after string }{ // when it is due if it is new now, and if it is not
		{from, "10T12:00", "10T12:00", "11T00:00"},
		{from, "08T12:00", "10T00:00", "10T00:00"},
		{from + `,"startTimeOfDay":{"hours":9}`, "10T12:00", "11T09:00", "11T09:00"},
		{from + `,"startTimeOfDay":{"hours":9},"repeatInterval":"21600s"`, "10T15:00", "10T21:00", "10T21:00"},
		{from + `,` + until, "12T12:00", "12T12:00", ""},
		{from + `,` + until + `,"endTimeOfDay":{"hours":8},"startTimeOfDay":{"hours":9}`, "11T12:00", "", ""},
		{from + `,"scheduleEndDate":{"year":2027,"month":1,"day":10}`, "10T12:00", "10T12:00", ""},
	} {
		s := &schedule{}
		if err := json.Unmarshal([]byte("{"+test.given+"}"), s); err != nil {
			t.Fatal(err)
		}
		if err := s.check(); err != nil {
			t.Fatal(test.given, err)
		}
		for isNew, want := range map[bool]string{true: test.isNew, false: test.after} {
			due := int64(0)
			if want != "" {
				due = at(want).UnixMicro()
			}
			if got := s.next(at(test.now), isNew); got != due {
				t.Errorf("%s at %s: %s, not %s", test.given, test.now, time.UnixMicro(got).UTC(), want)
			}
		}
	}

	b.put("from", "a=1")
	today := fmt.Sprintf(`{"scheduleStartDate":{"year":%d,"month":%d,"day":%d}}`, b.now.Year(), b.now.Month(), b.now.Day())
	b.call("POST", "transferJobs", `{"name":"transferJobs/daily",`+project+`,"status":"ENABLED","schedule":`+today+`,"transferSpec":{"gcsDataSource":{"bucketName":"from"},"gcsDataSink":{"bucketName":"into"}}}`, 200)
	operations := func(want int) {
		t.Helper()
		b.work()
		if reply := b.call("GET", "transferOperations?filter="+url.QueryEscape("{"+project+"}"), "", 200); strings.Count(reply, `"done":true`) != want {
			t.Errorf("not %d operations: %s", want, reply)
		}
	}
	operations(1)
	b.now = b.now.Add(11 * time.Hour)
	operations(1)
	b.now = b.now.Add(50 * time.Hour) // the transfers that were due while nothing ran become one
	operations(2)
	b.call("PATCH", "transferJobs/daily", "{"+project+`,"transferJob":{"status":"DISABLED"}}`, 200, "DISABLED")
	b.now = b.now.Add(24 * time.Hour)
	operations(2)
	b.call("PATCH", "transferJobs/daily", "{"+project+`,"transferJob":{"status":"ENABLED"},"updateTransferJobFieldMask":"status"}`, 200)
	operations(2)
	b.now = b.now.Add(24 * time.Hour)
	operations(3)
}

func TestRefusals(t *testing.T) {
	b := newBench(t)
	job := func(name, status, more string) string {
		return `{"name":"` + name + `",` + project + `,"status":"` + status + `","transferSpec":{"gcsDataSource":{"bucketName":"from"},"gcsDataSink":{"bucketName":"into"}` + more + `}`
	}
	conditions := func(text string) string { return job("", "ENABLED", `,"objectConditions":{`+text+`}`) + "}" }
	scheduled := func(text string) string { return job("", "ENABLED", "") + `,"schedule":{` + text + `}}` }
	for body, reason := range map[string]string{
		job("transferJobs/OPI1", "ENABLED", "") + "}": "OPI", job("transferJobs/a.", "ENABLED", "") + "}": "ends with", job("", "STATUS_UNSPECIFIED", "") + "}": "ENABLED or DISABLED", job("", "DELETED", "") + "}": "ENABLED or DISABLED",
		`{` + project + `,"status":"ENABLED"}`:                                                                                        "gcsDataSource",
		strings.Replace(job("", "ENABLED", "")+"}", "into", "from", 1):                                                                "must not be the same",
		strings.Replace(job("", "ENABLED", "")+"}", "into", "nowhere", 1):                                                             "nowhere",
		strings.Replace(job("", "ENABLED", "")+"}", `"into"`, `"into","path":"a"`, 1):                                                 "slash",
		job("", "ENABLED", `,"awsS3DataSource":{"bucketName":"x"}`) + "}":                                                             "transferSpec.awsS3DataSource",
		job("", "ENABLED", `,"objectConditions":{"matchGlob":"*"}`) + "}":                                                             "matchGlob",
		conditions(`"includePrefixes":["a","a/b"]`):                                                                                   "begin with another",
		conditions(`"includePrefixes":["a"],"excludePrefixes":["b"]`):                                                                 "excludePrefixes must begin",
		conditions(`"includePrefixes":["/a"]`):                                                                                        "slash",
		conditions(`"lastModifiedSince":"2026-01-01T00:00:00Z"},"transferOptions":{"deleteObjectsUniqueInSink":true`):                 "last modification",
		job("", "ENABLED", `,"transferOptions":{"deleteObjectsUniqueInSink":true,"deleteObjectsFromSourceAfterTransfer":true}`) + "}": "exclude each other",
		scheduled(``): "scheduleStartDate", scheduled(`"scheduleStartDate":{"year":2027,"month":2,"day":30}`): "exist",
		scheduled(`"scheduleStartDate":{"year":2027,"month":2,"day":3},"endTimeOfDay":{"hours":1}`):                        "scheduleEndDate",
		scheduled(`"scheduleStartDate":{"year":2027,"month":2,"day":3},"scheduleEndDate":{"year":2027,"month":2,"day":2}`): "end before",
		scheduled(`"scheduleStartDate":{"year":2027,"month":2,"day":3},"repeatInterval":"60s"`):                            "an hour",
	} {
		b.call("POST", "transferJobs", body, 400, reason)
	}
	b.call("POST", "transferJobs", strings.Replace(job("", "ENABLED", "")+"}", "local-project", "other", 1), 403, "PERMISSION_DENIED")
	b.call("GET", "transferJobs?filter="+url.QueryEscape(`{"projectId":"other"}`), "", 403)
	b.call("GET", "transferJobs", "", 400, "projectId")
	b.call("GET", "googleServiceAccounts/local-project", "", 501, "service accounts")
	b.call("GET", "projects/local-project/agentPools", "", 501, "agents")
	b.call("GET", "transferOperations/transferJobs-x-1", "", 404)
	b.job("keep", "")
	b.subject = "somebody"
	b.call("POST", "transferJobs/keep:run", "{"+project+"}", 403, "storagetransfer.jobs.run")
	b.subject = "owner"

	// Deleted jobs make room for new ones, others do not.
	if _, err := b.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1) INSERT INTO gcp_transfer_jobs SELECT project, i, document, 0, CASE i WHEN 1 THEN ?2 ELSE 0 END FROM gcp_transfer_jobs, n`, maxJobs-1, math.MaxInt32); err != nil {
		t.Fatal(err)
	}
	b.job("last", "")
	b.call("POST", "transferJobs", job("", "ENABLED", "")+"}", 429, "RESOURCE_EXHAUSTED")
}
