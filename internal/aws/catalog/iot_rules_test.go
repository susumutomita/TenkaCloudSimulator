package catalog

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// iotRuleHarness runs rules with targets that only write down what they get.
// Every write goes into a table of the same database, so that an undone
// transaction is seen as one.
func iotRuleHarness(t *testing.T) (h *harness, sent func() []string, role *func(service, action, resource string) bool) {
	h = newHarness(t)
	if _, err := h.db.Exec("CREATE TABLE test_sent(seq INTEGER PRIMARY KEY, text TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	role = new(func(service, action, resource string) bool)
	*role = func(string, string, string) bool { return true }
	write := func(tx *sql.Tx, text string) error {
		_, err := tx.Exec("INSERT INTO test_sent(text) VALUES(?)", text)
		return err
	}
	h.engine.cfg.IoTRules = &IoTRuleTargets{
		Role: func(_ context.Context, _ *sql.Tx, _, service string) (func(action, resource string) bool, error) {
			return func(action, resource string) bool { return (*role)(service, action, resource) }, nil
		},
		Send: func(_ context.Context, tx *sql.Tx, _, queue, body string) error {
			if err := write(tx, queue+" "+body); err != nil {
				return err
			}
			switch queue {
			case "panic":
				panic("a fault in a target")
			case "full":
				return iotActionRefusal("OverLimit")
			case "broken":
				return errors.New("disk failure")
			}
			return nil
		},
		Function:  func(context.Context, *sql.Tx, string, string) error { return nil },
		Elsewhere: func(service string) bool { return service == "sns" },
	}
	return h, func() []string {
		t.Helper()
		rows, err := h.db.Query("SELECT text FROM test_sent ORDER BY seq")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				t.Fatal(err)
			}
			out = append(out, text)
		}
		return out
	}, role
}

func iotTestSQS(queue string) map[string]any {
	return map[string]any{"sqs": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/rules", "queueUrl": "http://127.0.0.1:4566/000000000000/" + queue}}
}

func (h *harness) iotRule(method, name, sql string, actions []any, more map[string]any) reply {
	rule := map[string]any{"sql": sql, "actions": actions}
	for member, value := range more {
		rule[member] = value
	}
	return h.rest("iot", method, "/rules/"+name, rule)
}

func (h *harness) iotSend(topic, payload string) reply {
	h.t.Helper()
	req := httptest.NewRequest("POST", "/topics/"+url.PathEscape(topic), strings.NewReader(payload))
	sign(req, h.binding("iot-data").signingName(), "us-east-1")
	return h.do(req)
}

func (h *harness) runIoTRules() {
	for h.engine.runIoTRule(h.t.Context()) {
	}
}

func TestIoTRulesRunTheirActionsOncePerMessage(t *testing.T) {
	h, sent, role := iotRuleHarness(t)
	h.engine.cfg.Scheduler = &SchedulerTargets{}
	want := func(texts ...string) {
		t.Helper()
		h.runIoTRules()
		if got := sent(); !slices.Equal(got, texts) {
			t.Fatalf("sent %q, want %q", got, texts)
		}
		if _, err := h.db.Exec("DELETE FROM test_sent"); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.iotRule("POST", "hot", "SELECT t FROM 'dev/+/up' WHERE t > 30", []any{iotTestSQS("hot"), iotTestSQS("${upper(id)}")}, nil), 200, "")
	expect(t, h.iotRule("POST", "hot", "SELECT * FROM 'a'", []any{}, nil), 409, "ResourceAlreadyExistsException")
	expect(t, h.iotSend("dev/1/up", `{"t":31,"id":"b"}`), 200, "")
	expect(t, h.iotSend("dev/1/up", `{"t":30}`), 200, "")
	expect(t, h.iotSend("dev/1", `{"t":31}`), 200, "")
	want(`hot {"t":31}`, `B {"t":31}`)

	// Basic Ingest reaches one rule whatever its FROM says.
	expect(t, h.iotRule("POST", "other", "SELECT *, topic(1) AS first", []any{iotTestSQS("other")}, nil), 200, "")
	expect(t, h.iotSend("$aws/rules/other/x/y", `{}`), 200, "")
	expect(t, h.iotSend("$aws/rules/missing/x", `{}`), 200, "")
	want(`other {"first":"x"}`)

	// A refused action undoes what it wrote, leaves the others alone and
	// reaches the error action.
	failing := map[string]any{"errorAction": iotTestSQS("errors"), "awsIotSqlVersion": iotSQL2016}
	expect(t, h.iotRule("PATCH", "hot", "SELECT * FROM 'dev/#'", []any{iotTestSQS("full"), iotTestSQS("hot")}, failing), 200, "")
	expect(t, h.iotSend("dev/1", "x"), 200, "")
	h.runIoTRules()
	got := sent()
	if len(got) != 2 || got[0] != "hot x" || !strings.HasPrefix(got[1], `errors {"base64OriginalPayload":"eA==","clientId":"n/a"`) ||
		!strings.Contains(got[1], `"failures":[{"errorMessage":"OverLimit","failedAction":"SqsAction","failedResource":"arn:aws:sqs:us-east-1:000000000000:full"}],"ruleName":"hot","topic":"dev/1"`) {
		t.Fatalf("sent %q", got)
	}
	_, _ = h.db.Exec("DELETE FROM test_sent")
	*role = func(service, action, resource string) bool {
		return service == "iot.amazonaws.com" && action == "sqs:SendMessage" && !strings.HasSuffix(resource, ":hot")
	}
	expect(t, h.iotRule("PATCH", "hot", "SELECT * FROM 'dev/#'", []any{iotTestSQS("hot"), iotTestSQS("open")}, nil), 200, "")
	expect(t, h.iotSend("dev/1", "x"), 200, "")
	want("open x")

	// A stop keeps the message; an error of the store drops only that message.
	*role = func(string, string, string) bool { return true }
	expect(t, h.iotSend("dev/1", "y"), 200, "")
	stopping, stop := context.WithCancel(t.Context())
	*role = func(_, _, resource string) bool {
		if strings.HasSuffix(resource, ":open") {
			stop() // after the first action wrote its message
		}
		return true
	}
	if h.engine.runIoTRule(stopping) || len(sent()) != 0 {
		t.Fatalf("a stopped run left %q", sent())
	}
	*role = func(string, string, string) bool { return true }
	want("hot y", "open y")
	expect(t, h.iotRule("PATCH", "hot", "SELECT * FROM 'dev/#'", []any{iotTestSQS("hot"), iotTestSQS("broken")}, nil), 200, "")
	expect(t, h.iotSend("dev/1", "z"), 200, "")
	expect(t, h.iotSend("$aws/rules/other/x", `{}`), 200, "")
	want(`other {"first":"x"}`)

	// Disabling or deleting a rule ends the wait of its messages.
	expect(t, h.iotRule("PATCH", "hot", "SELECT * FROM 'dev/#'", []any{iotTestSQS("hot")}, nil), 200, "")
	expect(t, h.iotSend("dev/1", "z"), 200, "")
	expect(t, h.iotSend("$aws/rules/other/x", `{}`), 200, "")
	expect(t, h.rest("iot", "POST", "/rules/hot/disable", nil), 200, "")
	expect(t, h.rest("iot", "POST", "/rules/hot/enable", nil), 200, "")
	expect(t, h.rest("iot", "DELETE", "/rules/other", nil), 200, "")
	want()
	expect(t, h.rest("iot", "GET", "/rules/other", nil), 401, "UnauthorizedException")

	// So does a change while the SQL is evaluated, which holds no transaction.
	for _, change := range []struct {
		method, path string
		body         any
		sent         []string
	}{
		{"PATCH", "", map[string]any{"sql": "SELECT * FROM 'dev/#'", "actions": []any{iotTestSQS("new")}}, []string{"new z"}},
		{"POST", "/disable", nil, nil},
	} {
		expect(t, h.iotSend("dev/1", "z"), 200, "")
		h.engine.cfg.IoTRules.Elsewhere = func(string) bool {
			h.engine.cfg.IoTRules.Elsewhere = nil
			expect(t, h.rest("iot", change.method, "/rules/hot"+change.path, change.body), 200, "")
			return false
		}
		want(change.sent...)
	}

	// A republish loop ends.
	loop := []any{map[string]any{"republish": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/rules", "topic": "dev/1"}}, iotTestSQS("hot")}
	expect(t, h.iotRule("PATCH", "hot", "SELECT * FROM 'dev/#'", loop, nil), 200, "")
	expect(t, h.iotSend("dev/1", "x"), 200, "")
	want(slices.Repeat([]string{"hot x"}, iotRuleHops+1)...)
	records, err := h.engine.IoTRuleActions(t.Context(), IoTRuleActionsQuery{"us-east-1"})
	if last := records["actions"][1]; err != nil || last.Action != "republish" || last.Status != "FAILED" || !strings.Contains(last.Detail, "10 times") {
		t.Fatalf("record %+v, %v", last, err)
	}
}

func TestIoTRulesAreCheckedBeforeTheyAreStored(t *testing.T) {
	h, _, _ := iotRuleHarness(t)
	role := "arn:aws:iam::000000000000:role/rules"
	for _, c := range []struct {
		sql    string
		action map[string]any
		code   string
	}{
		{"SELECT * FROM", iotTestSQS("q"), "SqlParseException"},
		{"SELECT * FROM 'a'", iotTestSQS("${nope(}"), "InvalidRequestException"},
		{"SELECT * FROM 'a'", iotTestSQS("q.fifo"), "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"sqs": map[string]any{"roleArn": role, "queueUrl": "https://sqs.eu-west-1.amazonaws.com/000000000000/q"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"sqs": map[string]any{"roleArn": "rules", "queueUrl": "http://127.0.0.1/000000000000/q"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"sns": map[string]any{"roleArn": role, "targetArn": "arn:aws:sns:us-east-1:000000000000:elsewhere"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"republish": map[string]any{"roleArn": role, "topic": "a/#"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"republish": map[string]any{"roleArn": role, "topic": "$$aws/rules/r/x"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"kinesis": map[string]any{"roleArn": role, "streamName": "s"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"s3": map[string]any{"roleArn": role, "bucketName": "b", "key": "k", "cannedAcl": "public-read"}}, "InvalidRequestException"},
		{"SELECT * FROM 'a'", map[string]any{"republish": map[string]any{"roleArn": role, "topic": "t", "headers": map[string]any{"contentType": "x"}}}, "InvalidRequestException"},
	} {
		expect(t, h.iotRule("POST", "r", c.sql, []any{c.action}, nil), 400, c.code)
	}
	h.policy.deny["iam:PassRole"] = true
	if r := h.iotRule("POST", "r", "SELECT * FROM 'a'", []any{}, map[string]any{"errorAction": iotTestSQS("q")}); r.status != 403 {
		t.Fatalf("a role was passed without permission: %d %s", r.status, r.raw)
	}
}

// Whatever a rule makes of one message, the message leaves the queue, its
// records stay small and the next message runs.
func TestIoTRulesLimitWhatOneMessageCosts(t *testing.T) {
	h, sent, _ := iotRuleHarness(t)
	digits := `{"a":"` + strings.Repeat("9", 120000) + `"}`
	lambda := func(arn string) map[string]any { return map[string]any{"lambda": map[string]any{"functionArn": arn}} }
	republish := map[string]any{"republish": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/rules", "topic": "dev/2"}}
	reads := iotTestSQS("q" + strings.Repeat("${startswith(a, 'x')}", 5)) // more than half of what one message may use
	for _, c := range []struct {
		name, sql string
		actions   []any
		more      map[string]any
		details   []string // newest first
	}{
		{"parameter", "*", []any{lambda(strings.Repeat("${a}", 2000))}, nil, []string{"functionArn: an action parameter"}},
		{"record", "*", []any{lambda("${substring(a, 0, 2000)}")}, nil, []string{"functionArn must be"}},
		{"budget", "*", []any{reads, reads}, nil, []string{"queueUrl: the expressions of the rule read", "The action succeeded."}},
		{"compare", "*", []any{iotTestSQS("q" + strings.Repeat("${a = a}", 5))}, nil, []string{"queueUrl: the expressions of the rule read"}},
		{"selection", "a AS a, a AS b, a AS c, a AS d, a AS e, a AS f, a AS g, a AS h, a AS i", []any{iotTestSQS("q")}, nil, []string{"SQL: the expressions of the rule read"}},
		{"body", "*", []any{iotTestSQS("full")}, map[string]any{"errorAction": republish}, []string{"The message for the action holds more than 128 KB", "OverLimit"}},
		{"panic", "*", []any{iotTestSQS("before"), iotTestSQS("panic")}, nil, []string{"The simulator could not finish"}},
		{"stops", "*", []any{iotTestSQS("q")}, nil, []string{"The simulator stopped 3 times"}},
	} {
		expect(t, h.iotRule("POST", c.name, "SELECT "+c.sql+" FROM 'dev/1'", c.actions, c.more), 200, "")
		expect(t, h.iotSend("dev/1", digits), 200, "")
		if c.name == "stops" {
			for range iotRuleStarts {
				if err := h.engine.countIoTStart(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		h.runIoTRules()
		records, err := h.engine.IoTRuleActions(t.Context(), IoTRuleActionsQuery{"us-east-1"})
		if err != nil || len(records["actions"]) < len(c.details) {
			t.Fatalf("%s: %v, %v", c.name, records, err)
		}
		for i, detail := range c.details {
			got := records["actions"][i]
			if !strings.HasPrefix(got.Detail, detail) || got.RuleARN != "arn:aws:iot:us-east-1:000000000000:rule/"+c.name || len(got.Resource)+len(got.Detail) > 2*(iotRecordBytes+len("…")) {
				t.Errorf("%s: record %+v, want %s", c.name, got, detail)
			}
		}
		if iotQueued := h.iotWaiting(); iotQueued != 0 {
			t.Fatalf("%s: %d messages wait", c.name, iotQueued)
		}
		expect(t, h.rest("iot", "DELETE", "/rules/"+c.name, nil), 200, "")
	}
	if got := sent(); len(got) != 1 || !strings.HasPrefix(got[0], "qfalsefalsefalsefalsefalse {") {
		t.Errorf("sent %.60q", got)
	}
}

func (h *harness) iotWaiting() (n int) {
	h.t.Helper()
	if err := h.db.QueryRow("SELECT count(*) FROM aws_iot_rule_messages").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestIoTWirelessUplinkReachesTheRuleOfItsDestination(t *testing.T) {
	h, sent, role := iotRuleHarness(t)
	iw := iwHarness{h}
	dp, sp := iw.iwBase("us-east-1", "uplinks") // RuleName ProcessUplinks
	eui := iwHex(10, 16)
	id := iw.device("us-east-1", "uplinks", eui, dp, sp)
	test := func(want string) {
		t.Helper()
		r := iw.call("POST", "/wireless-devices/"+id+"/test", nil)
		expect(t, r, 200, "")
		if !strings.Contains(str(r.body["Result"]), want) {
			t.Fatalf("result %s, want %s", r.raw, want)
		}
		h.runIoTRules()
	}
	test("Nothing was delivered: RuleNotFound: The rule ProcessUplinks does not exist")
	expect(t, h.iotRule("POST", "ProcessUplinks", "SELECT *, topic() AS t FROM 'elsewhere'", []any{iotTestSQS("up")}, nil), 200, "")
	*role = func(service, action, resource string) bool { return service == "iot.amazonaws.com" }
	test("Nothing was delivered: The role")
	*role = func(service, action, resource string) bool {
		return service == "iot.amazonaws.com" || service == "iotwireless.amazonaws.com" && action == "iot:Publish" && resource == "arn:aws:iot:us-east-1:000000000000:topic/$aws/rules/ProcessUplinks"
	}
	test("The rule accepted the message.")
	want := []string{`up {"PayloadData":"SGVsbG8=","WirelessDeviceId":"` + id + `","WirelessMetadata":{"LoRaWAN":{"DevEui":"` + eui + `","Timestamp":"2026-11-06T12:00:00Z"}},"t":""}`}
	if got := sent(); !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO aws_iot_rule_messages(rule, region, topic, payload, client, hops) SELECT arn, region, '', x'', '', 0 FROM aws_catalog_resources, n WHERE name='ProcessUplinks'`, iotRuleWaiting); err != nil {
		t.Fatal(err)
	}
	test("Nothing was delivered: RuleMessageThrottled")
}
