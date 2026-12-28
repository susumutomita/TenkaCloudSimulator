package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type functionLogFixture struct {
	t    *testing.T
	g    *Gateway
	logs *CloudWatchLogsStore
}

func newFunctionLogFixture(t *testing.T) functionLogFixture {
	db, store, identities := lambdaState(t)
	logs, err := NewCloudWatchLogsStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	return functionLogFixture{t, &Gateway{Store: db, Identities: identities, Lambdas: store, CloudWatchLogs: logs, FunctionLogs: logs}, logs}
}

func (x functionLogFixture) allow(statements string) {
	x.t.Helper()
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + statements + `]}`))
	if err == nil {
		err = x.g.Identities.Set("executor", policy)
	}
	if err != nil {
		x.t.Fatal(err)
	}
}

func (x functionLogFixture) request(method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Simulator-Service", "lambda")
	w := httptest.NewRecorder()
	x.g.ServeHTTP(w, r)
	return w
}

// create sends CreateFunction and returns its answer.
func (x functionLogFixture) create(name, source, fields string) *httptest.ResponseRecorder {
	x.t.Helper()
	return x.request("POST", "/2015-03-31/functions", fmt.Sprintf(`{"FunctionName":%q,"Runtime":"python3.12","Role":"arn:aws:iam::000000000000:role/executor","Handler":"app.handler","Code":{"ZipFile":%q}%s}`,
		name, base64.StdEncoding.EncodeToString(elbZIP(x.t, "def handler(event, context):\n    "+source+"\n")), fields))
}

func (x functionLogFixture) invoke(name string) string {
	x.t.Helper()
	w := x.request("POST", "/2015-03-31/functions/"+name+"/invocations", "{}")
	if w.Code != 200 {
		x.t.Fatalf("%s: %d %s", name, w.Code, w.Body)
	}
	return w.Body.String()
}

// events returns "<group> <stream>" and the messages of the only stream.
func (x functionLogFixture) events() (where string, messages []string) {
	x.t.Helper()
	rows, err := x.logs.db.Query("SELECT s.group_name||' '||s.name,COALESCE(e.message,'') FROM aws_logs_streams s LEFT JOIN aws_logs_events e ON e.region=s.region AND e.group_name=s.group_name AND e.stream_name=s.name ORDER BY e.id")
	if err != nil {
		x.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var stream, message string
		if err = rows.Scan(&stream, &message); err != nil {
			x.t.Fatal(err)
		}
		if where != "" && where != stream {
			x.t.Fatalf("two streams: %q and %q", where, stream)
		}
		where, messages = stream, append(messages, message)
	}
	if err = rows.Err(); err != nil {
		x.t.Fatal(err)
	}
	return where, messages
}

func (x functionLogFixture) clear() {
	x.t.Helper()
	if _, err := x.logs.db.Exec("DELETE FROM aws_logs_groups"); err != nil {
		x.t.Fatal(err)
	}
}

const functionLogPolicy = `{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:PutLogEvents"],"Resource":"arn:aws:logs:us-east-1:000000000000:*"}`

func TestFunctionsWriteTheirOutputToTheirLogGroup(t *testing.T) {
	x := newFunctionLogFixture(t)
	x.allow(functionLogPolicy)
	const environment = `[0-9a-f]{32}`
	day := time.Now().UTC().Format("2006/01/02")
	for _, tc := range []struct{ name, source, fields, group, stream, printed, end string }{
		{"tide", "print('first\\n\\nsecond')\n    import sys; print('third', file=sys.stderr)\n    return [context.aws_request_id, context.log_group_name, context.log_stream_name, context.memory_limit_in_mb]", "",
			"/aws/lambda/tide", `\[\$LATEST\]` + environment, "first|second|third", ""},
		{"ebb", "raise KeyError('buoy')", `,"LoggingConfig":{"LogGroup":"/harbour/shared","LogFormat":"Text"}`,
			"/harbour/shared", `ebb\[\$LATEST\]\[` + environment + `\]`, "", `\[ERROR\] KeyError: 'buoy'`},
		{"neap", "pass", `,"LoggingConfig":{"LogGroup":"/aws/lambda/neap"}`, "/aws/lambda/neap", `\[\$LATEST\]` + environment, "", ""},
		{"swell", "print('waiting', flush=True)\n    while True: pass", `,"Timeout":1`,
			"/aws/lambda/swell", `\[\$LATEST\]` + environment, "waiting", `\S+Z ID Task timed out after 1\.\d\d seconds`},
		{"surge", "print('\\x1eTCSIM_RESULT {}\\nkept\\x1eTCSIM_CALL no', flush=True)\n    import os; os._exit(3)", "",
			"/aws/lambda/surge", `\[\$LATEST\]` + environment, "kept", `RequestId: ID Error: The simulator stopped the function: .*`},
		{"spray", "print('x\\n' * 1200)", "", "/aws/lambda/spray", `\[\$LATEST\]` + environment,
			strings.TrimSuffix(strings.Repeat("x|", 1000), "|"), `Simulator: the log has at most the first 1000 lines and 65536 bytes of one run\.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := x
			x.t = t
			x.clear()
			created := x.create(tc.name, tc.source, tc.fields)
			if created.Code != 201 || !strings.Contains(created.Body.String(), `"LoggingConfig":{"LogFormat":"Text","LogGroup":"`+tc.group+`"}`) {
				t.Fatalf("CreateFunction: %d %s", created.Code, created.Body)
			}
			answer := x.invoke(tc.name)
			where, messages := x.events()
			if !regexp.MustCompile("^" + tc.group + " " + day + "/" + tc.stream + "$").MatchString(where) {
				t.Fatalf("the log is in %q", where)
			}
			id := strings.TrimSuffix(strings.TrimPrefix(messages[0], "START RequestId: "), " Version: $LATEST")
			if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
				t.Fatalf("start: %q", messages[0])
			}
			want := "^" + strings.TrimPrefix(tc.printed+"|", "|")
			if tc.end != "" {
				want += strings.ReplaceAll(tc.end, "ID", id) + "|"
			}
			want += "END RequestId: " + id + "|" + `REPORT RequestId: ` + id + `\tDuration: \d+\.\d\d ms\tBilled Duration: \d+ ms\tMemory Size: 128 MB\t$`
			if got := strings.Join(messages[1:], "|"); !regexp.MustCompile(strings.ReplaceAll(want, "|", `\|`)).MatchString(got) {
				t.Fatalf("log %.600q\nwant %.600q", got, want)
			}
			if tc.name == "tide" {
				var values []string
				if err := json.Unmarshal([]byte(answer), &values); err != nil || strings.Join(values, " ") != id+" "+where+" 128" {
					t.Fatalf("the context names %s, the log %s %s", answer, id, where)
				}
				x.invoke(tc.name)
				if _, all := x.events(); len(all) != 2*len(messages) {
					t.Fatalf("two runs wrote %d events, one %d", len(all), len(messages))
				}
			}
		})
	}
	for _, config := range []string{`{"LogFormat":"JSON"}`, `{"LogGroup":"aws/reserved"}`, `{"LogGroup":"two words"}`, `{"LogGroup":1}`, `{"SystemLogLevel":"WARN"}`, `null`, `"Text"`} {
		if w := x.create("refused", "pass", `,"LoggingConfig":`+config); w.Code != 400 {
			t.Errorf("LoggingConfig %s: %d %s", config, w.Code, w.Body)
		}
	}
}

func TestFunctionLogsNeedTheExecutionRole(t *testing.T) {
	x := newFunctionLogFixture(t)
	if w := x.create("tide", "print('hello')", ""); w.Code != 201 {
		t.Fatalf("CreateFunction: %d %s", w.Code, w.Body)
	}
	const (
		stream = `{"Effect":"Allow","Action":"logs:CreateLogStream","Resource":"arn:aws:logs:us-east-1:000000000000:log-group:/aws/lambda/tide:*"}`
		put    = `{"Effect":"Allow","Action":"logs:PutLogEvents","Resource":"arn:aws:logs:us-east-1:000000000000:log-group:/aws/lambda/tide:*"}`
		other  = `{"Effect":"Allow","Action":"logs:*","Resource":"arn:aws:logs:us-east-1:000000000000:log-group:/aws/lambda/other:*"}`
	)
	for _, tc := range []struct {
		name, statements string
		group            bool // exists before
		streams, events  bool
	}{
		{"no permission", other, true, false, false},
		{"no permission for the group", stream + "," + put, false, false, false},
		{"only streams", stream, true, true, false},
		{"streams and events", stream + "," + put, true, true, true},
		{"only events", put, true, false, false},
	} {
		x.clear()
		x.allow(tc.statements)
		if tc.group {
			if err := x.logs.CreateGroup(t.Context(), "us-east-1", "/aws/lambda/tide"); err != nil {
				t.Fatal(err)
			}
		}
		if answer := x.invoke("tide"); answer != "null" {
			t.Fatalf("%s: answer %s", tc.name, answer)
		}
		var groups int
		if err := x.logs.db.QueryRow("SELECT count(*) FROM aws_logs_groups").Scan(&groups); err != nil {
			t.Fatal(err)
		}
		where, messages := x.events()
		if (groups == 1) != tc.group || (where != "") != tc.streams || (strings.Join(messages, "") != "") != tc.events {
			t.Errorf("%s: %d groups, stream %q, events %q", tc.name, groups, where, messages)
		}
	}
	// The simulator has no log groups when CloudWatch Logs is delegated.
	x.allow(functionLogPolicy)
	x.clear()
	routes := &ServiceRoutes{external: map[string]bool{"logs": true}}
	if x.g.FunctionLogs = LocalFunctionLog(routes, x.logs); x.g.FunctionLogs != nil {
		t.Fatal("a delegated service keeps logs here")
	}
	x.invoke("tide")
	if where, _ := x.events(); where != "" {
		t.Fatalf("a delegated service has the stream %q", where)
	}
}

// The logs of functions stay within their part of the store and never stop a run.
func TestFunctionLogsLeaveTheStoreToTheTeam(t *testing.T) {
	x := newFunctionLogFixture(t)
	ctx := context.Background()
	all := func(string, string) bool { return true }
	stream := func(i int) string { return fmt.Sprintf("2026/12/28/[$LATEST]%032x", i) }
	putTo := func(group, stream string, messages ...string) error {
		events := make([]LogsInputEvent, len(messages))
		for i, message := range messages {
			events[i] = LogsInputEvent{Timestamp: x.logs.now().UnixMilli(), Message: message}
		}
		return x.logs.putFunctionLog(ctx, "us-east-1", group, stream, events, all)
	}
	put := func(group, stream string, messages ...string) {
		t.Helper()
		if err := putTo(group, stream, messages...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := x.logs.db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	mine := stream(1 << 20) // The team can choose the name of a function's stream.
	seedLogs(t, x.logs, "team", mine)
	if _, err := x.logs.PutEvents(ctx, "us-east-1", "team", mine, []LogsInputEvent{{x.logs.now().UnixMilli(), "team"}}); err != nil {
		t.Fatal(err)
	}
	for i := range functionLogStreams + 1 {
		put("/aws/lambda/tide", stream(i), "one")
	}
	if n := count("SELECT count(*) FROM aws_logs_streams WHERE group_name='/aws/lambda/tide'"); n != functionLogStreams || count("SELECT count(*) FROM aws_logs_streams WHERE name='"+stream(0)+"'") != 0 {
		t.Fatalf("%d streams, or not the oldest was removed", n)
	}
	for range functionLogEvents / 5000 {
		put("/aws/lambda/tide", stream(1), strings.Split(strings.Repeat("x,", 4999)+"x", ",")...)
	}
	if n := count("SELECT count(*) FROM aws_logs_events WHERE message='x'"); n != functionLogEvents || count("SELECT count(*) FROM aws_logs_events") != n+1 {
		t.Fatalf("%d events of functions of %d", n, count("SELECT count(*) FROM aws_logs_events"))
	}
	for i := range functionLogBytes/(750<<10) + 2 {
		put("/aws/lambda/tide", stream(i+2), strings.Repeat("b", 250<<10), strings.Repeat("b", 250<<10), strings.Repeat("b", 250<<10))
	}
	if n := count("SELECT sum(length(message)) FROM aws_logs_events"); n > functionLogBytes+4 || n < functionLogBytes-750<<10 || count("SELECT count(*) FROM aws_logs_events WHERE message='team'") != 1 {
		t.Fatalf("%d bytes, or the event of the team is gone", n)
	}
	for i := count("SELECT count(*) FROM aws_logs_groups"); i < functionLogGroups; i++ {
		put(fmt.Sprintf("/aws/lambda/tide-%d", i), stream(i), "one")
	}
	if err := putTo("/aws/lambda/one-more", stream(9), "one"); err == nil {
		t.Fatal("nothing tells why this function has no log")
	}
	if n := count("SELECT count(*) FROM aws_logs_groups"); n != functionLogGroups {
		t.Fatalf("functions created groups up to %d", n)
	}
	// The time limit of a function is not the patience of its caller.
	x.clear()
	x.allow(functionLogPolicy)
	if w := x.create("swell", "while True: pass", ""); w.Code != http.StatusCreated {
		t.Fatalf("CreateFunction: %d %s", w.Code, w.Body)
	}
	if runner, err := x.g.Lambdas.runner(ctx); err != nil {
		t.Fatal(err)
	} else if f, err := x.g.Lambdas.get("us-east-1", "swell"); err != nil {
		t.Fatal(err)
	} else {
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, _ = x.g.runFunction(short, runner, f, x.g.savedInvocation(f, []byte("{}"), 3*time.Second))
	}
	if _, messages := x.events(); len(messages) != 4 || !strings.HasPrefix(messages[1], "Simulator: the caller stopped waiting after 1.") {
		t.Fatalf("%q", messages)
	}
	// A store that cannot be written does not change the answer.
	if w := x.create("tide", "return 'answer'", ""); w.Code != http.StatusCreated {
		t.Fatalf("CreateFunction: %d %s", w.Code, w.Body)
	}
	if _, err := x.logs.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON aws_logs_events BEGIN SELECT RAISE(ABORT,'disk failure'); END"); err != nil {
		t.Fatal(err)
	}
	if answer := x.invoke("tide"); answer != `"answer"` {
		t.Fatalf("answer %s", answer)
	}
}
