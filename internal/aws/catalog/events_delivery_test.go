package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	evAccount = "arn:aws:events:us-east-1:000000000000:"
	evQueue   = "arn:aws:sqs:us-east-1:000000000000:orders"
)

type fakeQueues struct {
	messages map[string][]string
	failure  map[string]error // queue -> error returned instead of storing
}

func newEventsHarness(t *testing.T) (*harness, *fakeQueues) {
	t.Helper()
	h := newHarness(t, eventBridge)
	queues := &fakeQueues{messages: map[string][]string{}, failure: map[string]error{}}
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if h.policy.deny[action] || h.policy.deny[action+" "+resource] {
				return "explicit-deny"
			}
			return "allowed"
		}, nil
	}
	h.engine.cfg.EventQueueSend = func(_ context.Context, tx *sql.Tx, region, queue, body string) (string, error) {
		if err := queues.failure[queue]; err != nil {
			return "", err
		}
		queues.messages[queue] = append(queues.messages[queue], body)
		return fmt.Sprintf("msg-%d", len(queues.messages[queue])), nil
	}
	return h, queues
}

func (h *harness) bus(name string) {
	h.t.Helper()
	expect(h.t, h.json1("events", "CreateEventBus", map[string]any{"Name": name}), 200, "")
}

func (h *harness) rule(bus, name, pattern string) {
	h.t.Helper()
	expect(h.t, h.json1("events", "PutRule", map[string]any{"Name": name, "EventBusName": bus, "EventPattern": pattern}), 200, "")
}

func (h *harness) target(bus, rule string, targets ...map[string]any) reply {
	h.t.Helper()
	list := make([]any, len(targets))
	for i, target := range targets {
		list[i] = target
	}
	return h.json1("events", "PutTargets", map[string]any{"Rule": rule, "EventBusName": bus, "Targets": list})
}

func entry(bus, source, detailType, detail string) map[string]any {
	return map[string]any{"EventBusName": bus, "Source": source, "DetailType": detailType, "Detail": detail}
}

func (h *harness) put(entries ...map[string]any) reply {
	h.t.Helper()
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = e
	}
	return h.json1("events", "PutEvents", map[string]any{"Entries": list})
}

func (h *harness) deliveries() []EventDelivery {
	h.t.Helper()
	out, err := h.engine.EventDeliveries(context.Background(), "us-east-1")
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func TestEventPatternMatchesDocumentedOperators(t *testing.T) {
	event := `{"id":"1","account":"000000000000","source":"shop","time":"2026-11-06T12:00:00Z","region":"us-east-1","resources":["arn:a","arn:b"],"detail-type":"Order","detail":{"status":"PAID","amount":150,"tags":["x","y"],"note":null,"empty":"","file":"Report.PNG","items":[{"sku":"a","qty":1},{"sku":"b","qty":9}],"big":9007199254740993,"nested":{"a":1},"grid":[["x",1],["y"]],"deep":[[{"sku":"c"}]],"mixed":[{"a":1},"m"],"lines":[{"code":"a","tier":1,"meta":{"k":"v"}},{"code":"b","color":"red","tier":2,"meta-x":1,"meta_x":1}],"boxes":[[{"code":"a"}],[{"code":"b","color":"red"}]],"groups":[{"id":"g1","lines":[{"code":"a"},{"code":"b","color":"red"}]},{"id":"g2","lines":[{"code":"c"}]}]}}`
	cases := []struct {
		pattern string
		want    bool
	}{
		{`{"source":["shop"]}`, true},
		{`{"source":["Shop"]}`, false},
		{`{"source":["other","shop"]}`, true},
		{`{"source":["shop"],"detail-type":["Order"]}`, true},
		{`{"source":["shop"],"detail-type":["Refund"]}`, false},
		{`{"resources":["arn:b"]}`, true},
		{`{"resources":["arn:c"]}`, false},
		{`{"detail":{"status":["PAID"]}}`, true},
		{`{"detail":{"status":["NEW"]}}`, false},
		{`{"detail":{"status":[{"prefix":"PA"}]}}`, true},
		{`{"detail":{"status":[{"prefix":"pa"}]}}`, false},
		{`{"detail":{"status":[{"suffix":"ID"}]}}`, true},
		{`{"detail":{"status":[{"equals-ignore-case":"paid"}]}}`, true},
		{`{"detail":{"status":[{"equals-ignore-case":"nope"}]}}`, false},
		{`{"detail":{"status":[{"anything-but":"NEW"}]}}`, true},
		{`{"detail":{"status":[{"anything-but":"PAID"}]}}`, false},
		{`{"detail":{"status":[{"anything-but":["NEW","OLD"]}]}}`, true},
		{`{"detail":{"status":[{"anything-but":["NEW","PAID"]}]}}`, false},
		{`{"detail":{"amount":[{"anything-but":[1,2]}]}}`, true},
		{`{"detail":{"amount":[150]}}`, true},
		{`{"detail":{"amount":[150.0]}}`, true},
		{`{"detail":{"amount":["150"]}}`, false},
		{`{"detail":{"amount":[{"numeric":[">",100]}]}}`, true},
		{`{"detail":{"amount":[{"numeric":[">",150]}]}}`, false},
		{`{"detail":{"amount":[{"numeric":[">=",150,"<",151]}]}}`, true},
		{`{"detail":{"amount":[{"numeric":[">",10,"<=",100]}]}}`, false},
		{`{"detail":{"amount":[{"numeric":["=",150]}]}}`, true},
		{`{"detail":{"amount":[{"numeric":["<",200]}]}}`, true},
		{`{"detail":{"amount":[{"numeric":["<",150]}]}}`, false},
		{`{"detail":{"amount":[{"numeric":["<=",150]}]}}`, true},
		{`{"detail":{"amount":[{"numeric":[">=",151]}]}}`, false},
		{`{"detail":{"amount":[{"numeric":[">",149,"<",150]}]}}`, false},
		{`{"detail":{"amount":[{"numeric":[">=",150,"<=",150]}]}}`, true},
		// Ruler treats the objects of an array as the field's value, so an
		// array of objects is not a leaf either.
		{`{"detail":{"items":[{"exists":false}]}}`, true},
		{`{"detail":{"items":[{"exists":true}]}}`, false},
		{`{"detail":{"deep":[{"exists":false}]}}`, true},
		{`{"detail":{"mixed":[{"exists":true}]}}`, true},
		{`{"detail":{"mixed":[{"exists":false}]}}`, false},
		{`{"detail":{"mixed":["m"]}}`, true},
		// Nested arrays are crushed out at any depth.
		{`{"detail":{"grid":["x"]}}`, true},
		{`{"detail":{"grid":["y"]}}`, true},
		{`{"detail":{"grid":[1]}}`, true},
		{`{"detail":{"grid":["z"]}}`, false},
		{`{"detail":{"grid":[{"prefix":"y"}]}}`, true},
		{`{"detail":{"grid":[{"numeric":[">",0]}]}}`, true},
		{`{"detail":{"grid":[{"exists":true}]}}`, true},
		{`{"detail":{"deep":{"sku":["c"]}}}`, true},
		{`{"detail":{"deep":{"sku":["a"]}}}`, false},
		{`{"detail":{"detail2":[{"exists":false}]}}`, true},
		{`{"detail":{"nested":[{"exists":false}]}}`, true},
		{`{"detail":{"nested":[{"exists":true}]}}`, false},
		{`{"detail":{"status":[{"numeric":[">",1]}]}}`, false},
		{`{"detail":{"tags":["y"]}}`, true},
		{`{"detail":{"tags":["z"]}}`, false},
		{`{"detail":{"tags":[{"anything-but":["z"]}]}}`, true},
		{`{"detail":{"tags":[{"anything-but":["x"]}]}}`, true},
		{`{"detail":{"tags":[{"anything-but":["x","y"]}]}}`, false},
		{`{"detail":{"note":[null]}}`, true},
		{`{"detail":{"note":[""]}}`, false},
		{`{"detail":{"empty":[""]}}`, true},
		{`{"detail":{"empty":[null]}}`, false},
		{`{"detail":{"missing":[{"exists":false}]}}`, true},
		{`{"detail":{"status":[{"exists":false}]}}`, false},
		{`{"detail":{"status":[{"exists":true}]}}`, true},
		{`{"detail":{"missing":[{"exists":true}]}}`, false},
		{`{"detail":{"missing":["x"]}}`, false},
		{`{"detail":{"missing":[{"anything-but":"x"}]}}`, false},
		{`{"absent":{"deeper":[{"exists":false}]}}`, true},
		{`{"absent":{"deeper":["x"]}}`, false},
		{`{"detail":{"status":{"x":["y"]}}}`, false},
		// A scalar, null or an array holding no object has no field below it:
		// the event has no detail.status.x key, so exists:false holds there, as
		// it does when detail.status is missing, and exists:true does not.
		{`{"detail":{"status":{"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"status":{"x":[{"exists":true}]}}}`, false},
		{`{"detail":{"status":{"x":{"y":[{"exists":false}]}}}}`, true},
		{`{"detail":{"note":{"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"tags":{"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"tags":{"x":[{"exists":true}]}}}`, false},
		{`{"detail":{"tags":{"x":["y"]}}}`, false},
		{`{"detail":{"grid":{"x":[{"exists":false}]}}}`, true},
		// Beside an object, a scalar element adds no field: mixed.a exists.
		{`{"detail":{"mixed":{"a":[{"exists":false}]}}}`, false},
		{`{"detail":{"mixed":{"b":[{"exists":false}]}}}`, true},
		{`{"detail":{"items":{"sku":["b"],"qty":[{"numeric":[">",5]}]}}}`, true},
		{`{"detail":{"items":{"sku":["a"],"qty":[{"numeric":[">",5]}]}}}`, false},
		// exists over an array of objects, as event-ruler matches it: fields of
		// one match come from one element of each array, and a key is checked
		// for absence against the elements bound so far by the value matches of
		// keys that sort before it. While no such match has bound an element,
		// the key is present if any element has it.
		{`{"detail":{"lines":{"color":[{"exists":false}]}}}`, false},
		{`{"detail":{"lines":{"color":[{"exists":true}]}}}`, true},
		{`{"detail":{"items":{"color":[{"exists":false}]}}}`, true},
		{`{"detail":{"items":{"color":[{"exists":true}]}}}`, false},
		{`{"detail":{"items":{"sku":[{"exists":false}]}}}`, false},
		{`{"detail":{"items":{"sku":[{"exists":true}]}}}`, true},
		{`{"detail":{"boxes":{"color":[{"exists":false}]}}}`, false},
		{`{"detail":{"boxes":{"color":[{"exists":true}]}}}`, true},
		{`{"detail":{"lines":{"code":["a"],"color":[{"exists":false}]}}}`, true},
		{`{"detail":{"lines":{"code":["b"],"color":[{"exists":false}]}}}`, false},
		{`{"detail":{"lines":{"code":["a"],"color":[{"exists":true}]}}}`, false},
		{`{"detail":{"lines":{"code":["b"],"color":[{"exists":true}]}}}`, true},
		{`{"detail":{"lines":{"code":[{"exists":true}],"color":[{"exists":false}]}}}`, true},
		{`{"detail":{"boxes":{"code":["a"],"color":[{"exists":false}]}}}`, true},
		// "color" sorts before "tier", so no element is bound when color is
		// checked, and the second element's color makes the key present.
		{`{"detail":{"lines":{"tier":[1],"color":[{"exists":false}]}}}`, false},
		{`{"detail":{"lines":{"tier":[1],"color":["red"]}}}`, false},
		// Keys sort as Ruler's flattened paths do: lines.meta-x comes before
		// lines.meta.k, and lines.meta_x after it.
		{`{"detail":{"lines":{"meta":{"k":["v"]},"meta-x":[{"exists":false}]}}}`, false},
		{`{"detail":{"lines":{"meta":{"k":["v"]},"meta_x":[{"exists":false}]}}}`, true},
		// The bound outer element limits the check to its own inner array.
		{`{"detail":{"groups":{"lines":{"color":[{"exists":false}]}}}}`, false},
		{`{"detail":{"groups":{"id":["g2"],"lines":{"color":[{"exists":false}]}}}}`, true},
		{`{"detail":{"groups":{"id":["g1"],"lines":{"color":[{"exists":false}]}}}}`, false},
		{`{"detail":{"groups":{"lines":{"code":["a"],"color":[{"exists":false}]}}}}`, true},
		{`{"detail":{"groups":{"lines":{"code":["c"],"color":[{"exists":false}]}}}}`, true},
		{`{"detail":{"groups":{"id":["g2"],"lines":{"code":["a"]}}}}`, false},
		{`{"detail":{"file":[{"suffix":".png"}]}}`, false},
		{`{"detail":{"big":[{"numeric":[">",1]}]}}`, false},
	}
	for _, c := range cases {
		pattern, err := parseEventPattern(c.pattern)
		if err != nil {
			t.Fatalf("%s: %v", c.pattern, err)
		}
		doc, err := parseEventDocument(event)
		if err != nil {
			t.Fatal(err)
		}
		if got := eventMatches(pattern, doc); got != c.want {
			t.Errorf("%s: matched %v, want %v", c.pattern, got, c.want)
		}
	}
}

// An empty array holds no leaf. Inside an array of objects it counts as
// absent, as in event-ruler 2.3.0 (StructuredFinder and ACFinder give the
// results below), both in the element being matched and in the other
// elements that an unbound exists:false looks at. Outside an array of
// objects the simulator keeps counting it as present (docs/aws-eventbridge.md).
func TestEventPatternEmptyArrayInsideAnObjectArrayIsAbsent(t *testing.T) {
	event := `{"detail":{"rows":[{"code":"a","x":[]},{"code":"b"}],"nest":[{"x":[[]]},{"y":1}],"pair":[{"x":[]},{"x":"v"}],"top":[],"solo":{"x":[]}}}`
	doc, err := parseEventDocument(event)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pattern string
		want    bool
	}{
		// The other element's [] does not make rows.x present.
		{`{"detail":{"rows":{"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"rows":{"x":[{"exists":true}]}}}`, false},
		// The bound element's own [] is absent as well.
		{`{"detail":{"rows":{"code":["a"],"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"rows":{"code":["a"],"x":[{"exists":true}]}}}`, false},
		{`{"detail":{"rows":{"code":["b"],"x":[{"exists":false}]}}}`, true},
		// A nested empty array offers no leaf either.
		{`{"detail":{"nest":{"x":[{"exists":false}]}}}`, true},
		{`{"detail":{"nest":{"x":[{"exists":true}]}}}`, false},
		// A value in another element still makes the field present.
		{`{"detail":{"pair":{"x":[{"exists":false}]}}}`, false},
		{`{"detail":{"pair":{"x":[{"exists":true}]}}}`, true},
		// Outside an array of objects the documented choice holds.
		{`{"detail":{"top":[{"exists":true}]}}`, true},
		{`{"detail":{"top":[{"exists":false}]}}`, false},
		{`{"detail":{"solo":{"x":[{"exists":true}]}}}`, true},
		{`{"detail":{"solo":{"x":[{"exists":false}]}}}`, false},
	} {
		pattern, err := parseEventPattern(c.pattern)
		if err != nil {
			t.Fatalf("%s: %v", c.pattern, err)
		}
		if got := eventMatches(pattern, doc); got != c.want {
			t.Errorf("%s: matched %v, want %v", c.pattern, got, c.want)
		}
	}
}

func TestEventPatternRefusesOperatorsOutsideTheSubset(t *testing.T) {
	refused := []string{
		`not json`, `[1]`, `{}`, `{"a":"x"}`, `{"a":[]}`, `{"a":{}}`, `{"a":[1]} {"b":[2]}`,
		`{"$or":[{"a":["x"]}]}`, `{"detail":{"$or":[{"a":["x"]}]}}`,
		`{"a":[{"cidr":"10.0.0.0/24"}]}`, `{"a":[{"wildcard":"x*"}]}`,
		`{"a":[{"prefix":{"equals-ignore-case":"x"}}]}`, `{"a":[{"suffix":{"equals-ignore-case":"x"}}]}`, `{"a":[{"prefix":1}]}`,
		`{"a":[{"anything-but":{"prefix":"x"}}]}`, `{"a":[{"anything-but":[]}]}`, `{"a":[{"anything-but":["x",1]}]}`, `{"a":[{"anything-but":[true]}]}`,
		`{"a":[{"anything-but":9007199254740993}]}`,
		`{"a":[{"numeric":["=",1,"<",2]}]}`, `{"a":[{"numeric":[">",5,"<",1,">",2]}]}`, `{"a":[{"numeric":["~",1]}]}`, `{"a":[{"numeric":["="]}]}`,
		`{"a":[{"numeric":["=",9007199254740993]}]}`, `{"a":[{"numeric":["<",1,">",0]}]}`,
		`{"a":[{"exists":"yes"}]}`, `{"a":[{"exists":true,"prefix":"x"}]}`, `{"a":[{}]}`, `{"a":[{"unknown":"x"}]}`, `{"a":[[1]]}`,
		`{"a":[9007199254740993]}`,
		`{"a":[` + strings.Repeat(`"v",`, 100) + `"v"]}`,
		`{"a":{"b":{"c":{"d":{"e":{"f":{"g":{"h":{"i":{"j":{"k":["x"]}}}}}}}}}}}`,
		`{"a":["` + strings.Repeat("x", 2048) + `"]}`,
	}
	for _, text := range refused {
		if _, err := parseEventPattern(text); err == nil {
			t.Errorf("accepted %.60s", text)
		}
	}
	h, _ := newEventsHarness(t)
	h.bus("orders")
	for _, text := range refused[:6] {
		expect(t, h.json1("events", "PutRule", map[string]any{"Name": "r", "EventBusName": "orders", "EventPattern": text}), 400, "InvalidEventPatternException")
	}
	expect(t, h.json1("events", "PutRule", map[string]any{"Name": "r", "EventBusName": "orders", "EventPattern": `{"a":[{"wildcard":"x*"}]}`}), 400, "InvalidEventPatternException")
	expect(t, h.json1("events", "CreateArchive", map[string]any{"ArchiveName": "a", "EventSourceArn": evAccount + "event-bus/orders", "EventPattern": `{"a":[{"cidr":"10.0.0.0/24"}]}`}), 400, "InvalidEventPatternException")
	if rows := h.deliveries(); len(rows) != 0 {
		t.Fatal(rows)
	}
}

// A pattern or a Detail with text after its one JSON value is malformed:
// Decoder.More stops at a closing bracket, so only reaching the end of the
// input proves the value is whole.
func TestEventBridgeRefusesJSONWithTrailingText(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	trailing := []string{`{"source":["shop"]}]`, `{"source":["shop"]}}`, `{"source":["shop"]} {"source":["shop"]}`, `{"source":["shop"]}x`}
	for _, text := range trailing {
		if _, err := parseEventPattern(text); err == nil {
			t.Errorf("parseEventPattern accepted %s", text)
		}
		expect(t, h.json1("events", "PutRule", map[string]any{"Name": "r", "EventBusName": "orders", "EventPattern": text}), 400, "InvalidEventPatternException")
	}
	expect(t, h.json1("events", "DescribeRule", map[string]any{"Name": "r", "EventBusName": "orders"}), 400, "ResourceNotFoundException")
	// A refused update keeps the stored pattern.
	h.rule("orders", "r", `{"source":["shop"]}`)
	expect(t, h.json1("events", "PutRule", map[string]any{"Name": "r", "EventBusName": "orders", "EventPattern": `{"source":["other"]}]`}), 400, "InvalidEventPatternException")
	if got := h.json1("events", "DescribeRule", map[string]any{"Name": "r", "EventBusName": "orders"}); got.body["EventPattern"] != `{"source":["shop"]}` {
		t.Fatalf("stored pattern changed: %v", got.body)
	}
	expect(t, h.target("orders", "r", map[string]any{"Id": "q", "Arn": evQueue}), 200, "")
	event := `{"id":"1","account":"000000000000","source":"shop","time":"2026-11-06T12:00:00Z","region":"us-east-1","resources":[],"detail-type":"Order","detail":{}}`
	expect(t, h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"source":["shop"]}`, "Event": event + "]"}), 400, "InvalidEventPatternException")
	put := h.put(entry("orders", "shop", "Order", `{}]`), entry("orders", "shop", "Order", `{} {}`), entry("orders", "shop", "Order", `{"a":1}}`))
	expect(t, put, 200, "")
	if fmt.Sprint(put.body["FailedEntryCount"]) != "3" {
		t.Fatalf("failed %v", put.body)
	}
	for i, item := range put.body["Entries"].([]any) {
		if got := item.(map[string]any); got["ErrorCode"] != "MalformedDetail" || got["EventId"] != nil {
			t.Errorf("entry %d: %v", i, got)
		}
	}
	if rows := h.deliveries(); len(rows) != 0 {
		t.Fatalf("a malformed Detail was routed: %v", rows)
	}
}

func TestTestEventPatternAnswersFromTheRealMatcher(t *testing.T) {
	h, _ := newEventsHarness(t)
	event := `{"id":"1","account":"000000000000","source":"shop","time":"2026-11-06T12:00:00Z","region":"us-east-1","resources":[],"detail-type":"Order","detail":{"n":3}}`
	yes := h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"detail":{"n":[{"numeric":[">",2]}]}}`, "Event": event})
	expect(t, yes, 200, "")
	no := h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"detail":{"n":[{"numeric":[">",3]}]}}`, "Event": event})
	if yes.body["Result"] != true || no.body["Result"] != false {
		t.Fatalf("results %v %v", yes.body, no.body)
	}
	expect(t, h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"a":[{"wildcard":"*"}]}`, "Event": event}), 400, "InvalidEventPatternException")
	expect(t, h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"a":["x"]}`, "Event": `[1]`}), 400, "InvalidEventPatternException")
	expect(t, h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"a":["x"]}`, "Event": `{"id":"1"}`}), 400, "InvalidEventPatternException")
	h.policy.deny["events:TestEventPattern"] = true
	expect(t, h.json1("events", "TestEventPattern", map[string]any{"EventPattern": `{"a":["x"]}`, "Event": event}), 403, "")
}

func TestPutTargetsRefusesWhatCannotBeDeliveredAndKeepsTheRule(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.bus("audit")
	h.rule("orders", "paid", `{"source":["shop"]}`)
	sqs := map[string]any{"Id": "q", "Arn": evQueue}
	refusals := []map[string]any{
		{"Id": "l", "Arn": "arn:aws:lambda:us-east-1:000000000000:function:f"},
		{"Id": "s", "Arn": "arn:aws:sns:us-east-1:000000000000:t"},
		{"Id": "k", "Arn": "arn:aws:kinesis:us-east-1:000000000000:stream/s"},
		{"Id": "f", "Arn": "arn:aws:sqs:us-east-1:000000000000:orders.fifo"},
		{"Id": "r", "Arn": "arn:aws:sqs:ap-northeast-1:000000000000:orders"},
		{"Id": "a", "Arn": "arn:aws:sqs:us-east-1:111111111111:orders"},
		{"Id": "d", "Arn": evAccount + "event-bus/default"},
		{"Id": "g", "Arn": "arn:aws:events:us-east-1:000000000000:rule/x/y"},
		{"Id": "role", "Arn": evQueue, "RoleArn": "arn:aws:iam::000000000000:role/r"},
		{"Id": "dlq", "Arn": evQueue, "DeadLetterConfig": map[string]any{"Arn": evQueue}},
		{"Id": "retry", "Arn": evQueue, "RetryPolicy": map[string]any{"MaximumRetryAttempts": 1}},
		{"Id": "fifo", "Arn": evQueue, "SqsParameters": map[string]any{"MessageGroupId": "g"}},
		{"Id": "both", "Arn": evQueue, "Input": "{}", "InputPath": "$.detail"},
		{"Id": "badjson", "Arn": evQueue, "Input": "{"},
		{"Id": "bracket", "Arn": evQueue, "InputPath": "$['detail']"},
		{"Id": "wild", "Arn": evQueue, "InputPath": "$.detail.*"},
		{"Id": "self", "Arn": evAccount + "event-bus/orders"},
		{"Id": "busin", "Arn": evAccount + "event-bus/audit", "Input": "{}"},
		{"Id": "plain", "Arn": evQueue, "InputTransformer": map[string]any{"InputTemplate": "hello <x>"}},
		{"Id": "undef", "Arn": evQueue, "InputTransformer": map[string]any{"InputTemplate": `{"a":<x>}`}},
		{"Id": "aws", "Arn": evQueue, "InputTransformer": map[string]any{"InputPathsMap": map[string]any{"aws.events.x": "$.id"}, "InputTemplate": `{"a":1}`}},
		{"Id": "badpath", "Arn": evQueue, "InputTransformer": map[string]any{"InputPathsMap": map[string]any{"x": "detail"}, "InputTemplate": `{"a":<x>}`}},
		{"Id": "invalid", "Arn": evQueue, "InputTransformer": map[string]any{"InputPathsMap": map[string]any{"x": "$.id"}, "InputTemplate": `{"a":<x>,}`}},
		{"Id": "event-in-string", "Arn": evQueue, "InputTransformer": map[string]any{"InputTemplate": `{"a":"<aws.events.event.json>"}`}},
		{"Id": "name", "Arn": evQueue, "InputTransformer": map[string]any{"InputPathsMap": map[string]any{"bad name": "$.id"}, "InputTemplate": `{"a":1}`}},
	}
	for _, target := range refusals {
		r := h.target("orders", "paid", target)
		if r.status != 400 {
			t.Errorf("%v accepted: %d %s", target["Id"], r.status, r.raw)
		}
	}
	over := make([]map[string]any, 11)
	for i := range over {
		over[i] = map[string]any{"Id": fmt.Sprintf("t%d", i), "Arn": evQueue}
	}
	expect(t, h.target("orders", "paid", over...), 400, "")
	expect(t, h.target("orders", "paid", sqs, sqs), 400, "")
	expect(t, h.target("missing", "paid", sqs), 400, "ResourceNotFoundException")
	expect(t, h.target("orders", "missing", sqs), 400, "ResourceNotFoundException")
	expect(t, h.target("default", "paid", sqs), 400, "ValidationException")
	expect(t, h.target(evAccount+"event-bus/orders", "paid", sqs), 200, "")
	expect(t, h.target("arn:aws:events:ap-northeast-1:000000000000:event-bus/orders", "paid", sqs), 400, "ValidationException")
	listed := h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders"})
	if targets := listed.body["Targets"].([]any); len(targets) != 1 || targets[0].(map[string]any)["Id"] != "q" {
		t.Fatalf("refused entries must change nothing: %v", listed.body)
	}
	h.engine.cfg.EventQueueSend = nil
	refused := h.target("orders", "paid", map[string]any{"Id": "n", "Arn": evQueue + "2"})
	expect(t, refused, 400, "")
}

// Two target Ids of one rule may name the same ARN; the rule is still
// listed once, and pages do not repeat it.
func TestListRuleNamesByTargetListsEachRuleOnce(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.rule("orders", "paid", `{"source":["shop"]}`)
	h.rule("orders", "other", `{"source":["shop"]}`)
	expect(t, h.target("orders", "paid", map[string]any{"Id": "a", "Arn": evQueue}, map[string]any{"Id": "b", "Arn": evQueue}), 200, "")
	expect(t, h.target("orders", "other", map[string]any{"Id": "c", "Arn": evQueue}), 200, "")
	names := h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue, "EventBusName": "orders"})
	expect(t, names, 200, "")
	if got := fmt.Sprint(names.body["RuleNames"]); got != "[paid other]" || names.body["NextToken"] != nil {
		t.Fatalf("rule names %v", names.body)
	}
	listed := []string{}
	input := map[string]any{"TargetArn": evQueue, "EventBusName": "orders", "Limit": 1}
	for page := 0; page < 4; page++ {
		r := h.json1("events", "ListRuleNamesByTarget", input)
		expect(t, r, 200, "")
		for _, name := range r.body["RuleNames"].([]any) {
			listed = append(listed, fmt.Sprint(name))
		}
		if r.body["NextToken"] == nil {
			break
		}
		input["NextToken"] = r.body["NextToken"]
	}
	if fmt.Sprint(listed) != "[paid other]" {
		t.Fatalf("pages of one listed %v", listed)
	}
}

func TestPutTargetsLimitsListingsAndRuleDeletion(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.rule("orders", "paid", `{"source":["shop"]}`)
	h.rule("orders", "other", `{"source":["shop"]}`)
	for i := 0; i < 5; i++ {
		expect(t, h.target("orders", "paid", map[string]any{"Id": fmt.Sprintf("t%d", i), "Arn": fmt.Sprintf("%s%d", evQueue, i)}), 200, "")
	}
	expect(t, h.target("orders", "paid", map[string]any{"Id": "t5", "Arn": evQueue + "5"}), 400, "LimitExceededException")
	// An update of an existing Id does not count against the limit and keeps its place.
	updated := h.target("orders", "paid", map[string]any{"Id": "t0", "Arn": evQueue + "0", "Input": `{"x":1}`})
	expect(t, updated, 200, "")
	if updated.body["FailedEntryCount"] != float64(0) && fmt.Sprint(updated.body["FailedEntryCount"]) != "0" {
		t.Fatalf("failed entries %v", updated.body)
	}
	listed := h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders", "Limit": 2})
	first := listed.body["Targets"].([]any)
	if len(first) != 2 || first[0].(map[string]any)["Id"] != "t0" || first[0].(map[string]any)["Input"] != `{"x":1}` || str(listed.body["NextToken"]) == "" {
		t.Fatalf("first page %v", listed.body)
	}
	second := h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders", "Limit": 4, "NextToken": listed.body["NextToken"]})
	if got := second.body["Targets"].([]any); len(got) != 3 || second.body["NextToken"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	for _, token := range []string{"x", "events-v1-99", "events-v1--1", "events-v1-01"} {
		expect(t, h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders", "NextToken": token}), 400, "ValidationException")
	}
	expect(t, h.target("orders", "other", map[string]any{"Id": "x", "Arn": evQueue + "1"}), 200, "")
	names := h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue + "1", "EventBusName": "orders"})
	if got := names.body["RuleNames"].([]any); len(got) != 2 || got[0] != "paid" || got[1] != "other" {
		t.Fatalf("rule names %v", names.body)
	}
	paged := h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue + "1", "EventBusName": "orders", "Limit": 1})
	if str(paged.body["NextToken"]) == "" || len(paged.body["RuleNames"].([]any)) != 1 {
		t.Fatalf("paged %v", paged.body)
	}
	if none := h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue + "9", "EventBusName": "orders"}); len(none.body["RuleNames"].([]any)) != 0 {
		t.Fatalf("unrelated target %v", none.body)
	}
	expect(t, h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue, "EventBusName": "missing"}), 400, "ResourceNotFoundException")

	// A rule with targets cannot be deleted; removing every target allows it.
	expect(t, h.json1("events", "DeleteRule", map[string]any{"Name": "paid", "EventBusName": "orders"}), 400, "ValidationException")
	remove := h.json1("events", "RemoveTargets", map[string]any{"Rule": "paid", "EventBusName": "orders", "Ids": []any{"t0", "t1", "t2", "t3", "t4", "unknown"}})
	expect(t, remove, 200, "")
	if fmt.Sprint(remove.body["FailedEntryCount"]) != "0" {
		t.Fatalf("remove %v", remove.body)
	}
	expect(t, h.json1("events", "RemoveTargets", map[string]any{"Rule": "missing", "EventBusName": "orders", "Ids": []any{"t0"}}), 400, "ResourceNotFoundException")
	expect(t, h.json1("events", "DeleteRule", map[string]any{"Name": "paid", "EventBusName": "orders"}), 200, "")
	// Targets of a rule that is gone do not remain.
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_events_targets").Scan(&left); err != nil || left != 1 {
		t.Fatalf("targets left %d %v", left, err)
	}
}

func TestPutEventsDeliversToSQSWithInputShaping(t *testing.T) {
	h, queues := newEventsHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.bus("orders")
	h.rule("orders", "paid", `{"source":["shop"],"detail":{"status":["PAID"]}}`)
	h.rule("orders", "off", `{"source":["shop"]}`)
	h.rule("orders", "never", `{"source":["elsewhere"]}`)
	expect(t, h.json1("events", "DisableRule", map[string]any{"Name": "off", "EventBusName": "orders"}), 200, "")
	h.target("orders", "paid",
		map[string]any{"Id": "whole", "Arn": evQueue},
		map[string]any{"Id": "const", "Arn": evQueue + "-const", "Input": `{"fixed":true}`},
		map[string]any{"Id": "path", "Arn": evQueue + "-path", "InputPath": "$.detail.items[1]"},
		map[string]any{"Id": "shape", "Arn": evQueue + "-shape", "InputTransformer": map[string]any{
			"InputPathsMap": map[string]any{"who": "$.detail.customer", "n": "$.detail.amount", "tags": "$.detail.tags", "rid": "$.resources[0]"},
			"InputTemplate": `{"msg":"order of <who> (<n>)","amount":<n>,"customer":<who>,"tags":<tags>,"resource":<rid>,"rule":<aws.events.rule-name>,"arn":"<aws.events.rule-arn>","event":<aws.events.event.json>}`,
		}})
	h.target("orders", "off", map[string]any{"Id": "x", "Arn": evQueue + "-off"})
	h.target("orders", "never", map[string]any{"Id": "x", "Arn": evQueue + "-never"})
	detail := `{"status":"PAID","customer":"Ann","amount":42,"tags":["a","b"],"items":[{"n":0},{"n":1}]}`
	res := h.json1("events", "PutEvents", map[string]any{"Entries": []any{
		map[string]any{"EventBusName": "orders", "Source": "shop", "DetailType": "Order", "Detail": detail, "Resources": []any{"arn:aws:s3:::b"}, "Time": 1700000000},
		entry("orders", "shop", "Order", `{"status":"NEW"}`),
	}})
	expect(t, res, 200, "")
	entries := res.body["Entries"].([]any)
	if fmt.Sprint(res.body["FailedEntryCount"]) != "0" || len(entries) != 2 || str(entries[0].(map[string]any)["EventId"]) == "" || entries[0].(map[string]any)["EventId"] == entries[1].(map[string]any)["EventId"] {
		t.Fatalf("response %v", res.body)
	}
	whole := queues.messages[evQueue[strings.LastIndex(evQueue, ":")+1:]]
	if len(whole) != 1 {
		t.Fatalf("queue messages %v", queues.messages)
	}
	event, err := parseEventDocument(whole[0])
	if err != nil {
		t.Fatal(err)
	}
	if event["source"] != "shop" || event["detail-type"] != "Order" || event["account"] != "000000000000" || event["region"] != "us-east-1" || event["version"] != "0" ||
		event["time"] != "2023-11-14T22:13:20Z" || event["id"] != entries[0].(map[string]any)["EventId"] || event["detail"].(map[string]any)["amount"].(interface{ String() string }).String() != "42" {
		t.Fatalf("event %v", event)
	}
	if got := queues.messages["orders-const"]; len(got) != 1 || got[0] != `{"fixed":true}` {
		t.Fatalf("constant input %v", got)
	}
	if got := queues.messages["orders-path"]; len(got) != 1 || got[0] != `{"n":1}` {
		t.Fatalf("input path %v", got)
	}
	shaped := queues.messages["orders-shape"]
	if len(shaped) != 1 {
		t.Fatalf("transformer %v", shaped)
	}
	body, err := parseEventDocument(shaped[0])
	if err != nil {
		t.Fatalf("transformed body is not JSON: %s", shaped[0])
	}
	if body["msg"] != "order of Ann (42)" || fmt.Sprint(body["amount"]) != "42" || body["customer"] != "Ann" || fmt.Sprint(body["tags"]) != "[a b]" ||
		body["resource"] != "arn:aws:s3:::b" || body["rule"] != "paid" || body["arn"] != evAccount+"rule/orders/paid" || body["event"].(map[string]any)["id"] != event["id"] {
		t.Fatalf("transformed %v", body)
	}
	if len(queues.messages["orders-off"])+len(queues.messages["orders-never"]) != 0 {
		t.Fatal("a disabled or non-matching rule delivered")
	}
	records := h.deliveries()
	if len(records) != 4 {
		t.Fatalf("records %v", records)
	}
	for _, r := range records {
		if r.Status != "DELIVERED" || r.EventID != event["id"] || r.Bus != "orders" || r.Rule != "paid" || !strings.HasPrefix(r.Detail, "SQS message ") {
			t.Fatalf("record %+v", r)
		}
	}
}

func TestPutEventsRecordsFailedDeliveriesAndNeverReportsThemDelivered(t *testing.T) {
	h, queues := newEventsHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.bus("orders")
	h.rule("orders", "all", `{"source":["shop"]}`)
	h.target("orders", "all",
		map[string]any{"Id": "gone", "Arn": evQueue + "-gone"},
		map[string]any{"Id": "denied", "Arn": evQueue + "-denied"},
		map[string]any{"Id": "bad-path", "Arn": evQueue + "-badpath", "InputPath": "$.detail.nothing"},
		map[string]any{"Id": "bad-var", "Arn": evQueue + "-badvar", "InputTransformer": map[string]any{"InputPathsMap": map[string]any{"x": "$.detail.nothing"}, "InputTemplate": `{"a":<x>}`}},
		map[string]any{"Id": "ok", "Arn": evQueue})
	queues.failure["orders-gone"] = &EventDeliveryFailure{Reason: "AWS.SimpleQueueService.NonExistentQueue: The specified queue does not exist."}
	h.policy.deny["sqs:SendMessage "+evQueue+"-denied"] = true
	res := h.put(entry("orders", "shop", "Order", `{}`))
	expect(t, res, 200, "")
	if len(queues.messages["orders"]) != 1 || len(queues.messages["orders-gone"])+len(queues.messages["orders-denied"])+len(queues.messages["orders-badpath"])+len(queues.messages["orders-badvar"]) != 0 {
		t.Fatalf("messages %v", queues.messages)
	}
	byTarget := map[string]EventDelivery{}
	for _, r := range h.deliveries() {
		byTarget[r.TargetID] = r
	}
	for id, fragment := range map[string]string{"gone": "NonExistentQueue", "denied": "AccessDenied", "bad-path": "InputError", "bad-var": "not valid JSON", "ok": "SQS message"} {
		r := byTarget[id]
		want := "FAILED"
		if id == "ok" {
			want = "DELIVERED"
		}
		if r.Status != want || !strings.Contains(r.Detail, fragment) {
			t.Errorf("%s: %+v", id, r)
		}
	}

	// A storage error aborts the request and leaves no record or message behind.
	before := len(h.deliveries())
	queues.failure["orders-gone"] = errors.New("disk")
	expect(t, h.put(entry("orders", "shop", "Order", `{}`)), 500, "")
	if len(h.deliveries()) != before {
		t.Fatal("an aborted request left delivery records")
	}
}

func TestPutEventsEntriesAreValidatedAuthorizedAndBounded(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.rule("orders", "all", `{"source":["shop"]}`)
	h.target("orders", "all", map[string]any{"Id": "q", "Arn": evQueue})
	bad := h.put(
		entry("orders", "", "Order", `{}`),
		entry("orders", "shop", "", `{}`),
		entry("orders", "shop", "Order", ``),
		entry("orders", "shop", "Order", `[1]`),
		entry("orders", "shop", strings.Repeat("d", 129), `{}`),
		entry("orders", "shop", "Order", `{}`),
	)
	expect(t, bad, 200, "")
	entries := bad.body["Entries"].([]any)
	if fmt.Sprint(bad.body["FailedEntryCount"]) != "5" {
		t.Fatalf("failed %v", bad.body)
	}
	for i, wantCode := range []string{"InvalidArgument", "InvalidArgument", "InvalidArgument", "MalformedDetail", "InvalidArgument"} {
		if got := entries[i].(map[string]any); got["ErrorCode"] != wantCode || got["EventId"] != nil {
			t.Errorf("entry %d: %v", i, got)
		}
	}
	if entries[5].(map[string]any)["EventId"] == nil {
		t.Fatalf("the valid entry was not accepted: %v", entries[6])
	}
	if got := len(h.deliveries()); got != 1 {
		t.Fatalf("only the valid entry may be delivered, got %d records", got)
	}
	// The engine's 256 KiB request limit bounds every entry and the whole request.
	big := `{"pad":"` + strings.Repeat("x", 300000) + `"}`
	expect(t, h.put(entry("orders", "shop", "Order", big)), 400, "ValidationException")
	for _, refused := range []map[string]any{
		{"Source": "shop", "DetailType": "Order", "Detail": "{}"},
		entry("default", "shop", "Order", "{}"),
		{"EventBusName": "orders", "Source": "shop", "DetailType": "Order", "Detail": "{}", "TraceHeader": "Root=1-1-1"},
	} {
		expect(t, h.put(refused), 400, "")
	}
	expect(t, h.json1("events", "PutEvents", map[string]any{"Entries": []any{entry("orders", "shop", "Order", "{}")}, "EndpointId": "abc.def"}), 400, "")
	expect(t, h.put(entry("arn:aws:events:eu-west-1:000000000000:event-bus/orders", "shop", "Order", "{}")), 400, "ValidationException")
	// Authorization precedes the lookup of a bus that may not exist.
	h.policy.deny["events:PutEvents"] = true
	expect(t, h.put(entry("ghost", "shop", "Order", "{}")), 403, "")
	expect(t, h.put(entry("orders", "shop", "Order", "{}")), 403, "")
	h.policy.deny["events:PutEvents"] = false
	expect(t, h.put(entry("ghost", "shop", "Order", "{}")), 400, "ResourceNotFoundException")
	h.policy.err = errors.New("policy store down")
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return nil, errors.New("policy store down")
	}
	h.policy.err = nil
	expect(t, h.put(entry("orders", "shop", "Order", "{}")), 500, "")
	h.engine.cfg.AuthorizeSnapshot = nil
	expect(t, h.put(entry("orders", "shop", "Order", "{}")), 500, "")
}

func TestPutEventsForwardsToAnotherBusOnlyOneHop(t *testing.T) {
	h, queues := newEventsHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	for _, name := range []string{"edge", "core", "third"} {
		h.bus(name)
	}
	h.rule("edge", "up", `{"source":["shop"]}`)
	h.rule("core", "down", `{"source":["shop"]}`)
	h.rule("third", "save", `{"source":["shop"]}`)
	h.target("edge", "up", map[string]any{"Id": "core", "Arn": evAccount + "event-bus/core"}, map[string]any{"Id": "missing", "Arn": evAccount + "event-bus/missing"})
	h.target("core", "down", map[string]any{"Id": "third", "Arn": evAccount + "event-bus/third"}, map[string]any{"Id": "q", "Arn": evQueue})
	h.target("third", "save", map[string]any{"Id": "q3", "Arn": evQueue + "3"})
	expect(t, h.put(entry("edge", "shop", "Order", `{}`)), 200, "")
	if len(queues.messages["orders"]) != 1 || len(queues.messages["orders3"]) != 0 {
		t.Fatalf("the event must reach the queue of the second bus and stop there: %v", queues.messages)
	}
	status := map[string]string{}
	for _, r := range h.deliveries() {
		status[r.Bus+"/"+r.TargetID] = r.Status + " " + r.Detail
	}
	for key, want := range map[string]string{
		"edge/core":    "DELIVERED Accepted by event bus core",
		"edge/missing": "FAILED Event bus missing does not exist",
		"core/q":       "DELIVERED SQS message",
		"core/third":   "FAILED EventBridge can't route events received from a sender event bus to a third event bus",
	} {
		if !strings.HasPrefix(status[key], want) {
			t.Errorf("%s: %q, want %q", key, status[key], want)
		}
	}
	if _, reached := status["third/q3"]; reached {
		t.Fatal("a third bus must not receive the event")
	}
	h.policy.deny["events:PutEvents "+evAccount+"event-bus/core"] = true
	h.put(entry("edge", "shop", "Order", `{}`))
	var denied bool
	for _, r := range h.deliveries() {
		denied = denied || r.Bus == "edge" && r.TargetID == "core" && r.Status == "FAILED" && strings.Contains(r.Detail, "AccessDenied")
	}
	if !denied {
		t.Fatal("denied forwarding was not recorded")
	}
}

// A rule stored by the release before pattern validation was tightened may use
// wildcard, cidr or $or. It must still load, and must not break the bus.
func TestRulesStoredByTheEarlierReleaseNeverBreakTheBus(t *testing.T) {
	h, queues := newEventsHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.bus("orders")
	h.rule("orders", "old", `{"source":["shop"]}`)
	h.rule("orders", "good", `{"source":["shop"]}`)
	h.target("orders", "old", map[string]any{"Id": "old-q", "Arn": evQueue + "-old"})
	h.target("orders", "good", map[string]any{"Id": "good-q", "Arn": evQueue})
	for _, legacy := range []string{`{"source":[{"wildcard":"sh*"}]}`, `{"source":[{"cidr":"10.0.0.0/24"}]}`, `{"$or":[{"source":["shop"]}]}`, `not json`} {
		// Written the way the earlier release stored it: the pattern text unchanged in the rule document.
		inject(t, h.db, "UPDATE aws_catalog_resources SET document=json_set(document,'$.EventPattern',json('"+strings.ReplaceAll(string(eventJSON(legacy)), "'", "''")+"')) WHERE service='events' AND kind='rule' AND name='old'")
		expect(t, h.put(entry("orders", "shop", "Order", `{}`)), 200, "")
		expect(t, h.json1("events", "DescribeRule", map[string]any{"Name": "old", "EventBusName": "orders"}), 200, "")
		expect(t, h.json1("events", "ListRules", map[string]any{"EventBusName": "orders"}), 200, "")
	}
	if len(queues.messages["orders"]) != 4 || len(queues.messages["orders-old"]) != 0 {
		t.Fatalf("the healthy rule must keep delivering and the legacy one must not: %v", queues.messages)
	}
	failed := 0
	for _, r := range h.deliveries() {
		if r.TargetID == "old-q" {
			failed++
			if r.Status != "FAILED" || !strings.Contains(r.Detail, "not supported by this simulator") {
				t.Fatalf("record %+v", r)
			}
		}
	}
	if failed != 4 {
		t.Fatalf("each legacy delivery must be recorded as failed, got %d", failed)
	}
}

func TestEventTargetOperationsAreAuthorizedBeforeAnyLookup(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.rule("orders", "paid", `{"source":["shop"]}`)
	rule := evAccount + "rule/orders/paid"
	target := map[string]any{"Id": "q", "Arn": evQueue}
	h.target("orders", "paid", target)
	calls := map[string]func() reply{
		"events:PutTargets": func() reply { return h.target("orders", "paid", map[string]any{"Id": "n", "Arn": evQueue + "2"}) },
		"events:RemoveTargets": func() reply {
			return h.json1("events", "RemoveTargets", map[string]any{"Rule": "paid", "EventBusName": "orders", "Ids": []any{"q"}})
		},
		"events:ListTargetsByRule": func() reply {
			return h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders"})
		},
		"events:ListRuleNamesByTarget": func() reply {
			return h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue, "EventBusName": "orders"})
		},
	}
	resources := map[string]string{"events:PutTargets": rule, "events:RemoveTargets": rule, "events:ListTargetsByRule": rule, "events:ListRuleNamesByTarget": "*"}
	for action, call := range calls {
		h.policy.calls = nil
		expect(t, call(), 200, "")
		want := "simulator-admin " + action + " " + resources[action]
		if !slices.Contains(h.policy.calls, want) {
			t.Errorf("%s was not authorized on its resource; calls %v", action, h.policy.calls)
		}
		h.target("orders", "paid", target)
		for _, rule := range []string{action, action + " " + resources[action]} {
			before := h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders"}).raw
			h.policy.deny[rule] = true
			denied := call()
			expect(t, denied, 403, "")
			delete(h.policy.deny, rule)
			// A refused call changes nothing.
			if after := h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "paid", "EventBusName": "orders"}).raw; after != before {
				t.Fatalf("%s denied but changed the targets: %s -> %s", action, before, after)
			}
		}
	}
	// A missing rule or bus is not disclosed before authorization.
	h.policy.deny["events:PutTargets"] = true
	expect(t, h.target("orders", "ghost", target), 403, "")
	expect(t, h.target("ghost", "paid", target), 403, "")
	h.policy.deny["events:RemoveTargets"] = true
	expect(t, h.json1("events", "RemoveTargets", map[string]any{"Rule": "ghost", "EventBusName": "orders", "Ids": []any{"q"}}), 403, "")
	h.policy.deny["events:ListTargetsByRule"] = true
	expect(t, h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "ghost", "EventBusName": "orders"}), 403, "")
	h.policy.deny["events:ListRuleNamesByTarget"] = true
	expect(t, h.json1("events", "ListRuleNamesByTarget", map[string]any{"TargetArn": evQueue, "EventBusName": "ghost"}), 403, "")
}

func TestPutEventsBoundsDeliveryAttemptsAndHistory(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	for i := 0; i < 100; i++ {
		h.rule("orders", fmt.Sprintf("r%d", i), `{"source":["shop"]}`)
		for j := 0; j < 5; j++ {
			h.target("orders", fmt.Sprintf("r%d", i), map[string]any{"Id": fmt.Sprintf("t%d", j), "Arn": evQueue})
		}
	}
	// 500 attempts per entry: five entries reach the bound of 2000 and the request is atomic.
	res := h.put(entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`))
	expect(t, res, 400, "LimitExceededException")
	if len(h.deliveries()) != 0 {
		t.Fatal("a refused request must publish nothing")
	}
	expect(t, h.put(entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`)), 200, "")
	expect(t, h.put(entry("orders", "shop", "O", `{}`), entry("orders", "shop", "O", `{}`)), 200, "")
	var kept int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_events_deliveries").Scan(&kept); err != nil || kept != eventsDeliveryHistory {
		t.Fatalf("history kept %d records, want %d (%v)", kept, eventsDeliveryHistory, err)
	}
	// The newest record is first; the oldest were trimmed.
	records := h.deliveries()
	if len(records) != eventsDeliveryListMax || records[0].Sequence <= records[len(records)-1].Sequence {
		t.Fatalf("the listing must hold the newest %d records, newest first", eventsDeliveryListMax)
	}
}

func TestEventTargetsAreScopedToTheirRuleAndCascade(t *testing.T) {
	h, _ := newEventsHarness(t)
	h.bus("orders")
	h.rule("orders", "paid", `{"source":["shop"]}`)
	h.target("orders", "paid", map[string]any{"Id": "q", "Arn": evQueue})
	// A bus with a rule cannot be deleted, and deleting the rule's targets first is required.
	expect(t, h.json1("events", "DeleteEventBus", map[string]any{"Name": "orders"}), 400, "")
	expect(t, h.json1("events", "RemoveTargets", map[string]any{"Rule": "paid", "EventBusName": "orders", "Ids": []any{"q"}}), 200, "")
	expect(t, h.json1("events", "DeleteRule", map[string]any{"Name": "paid", "EventBusName": "orders"}), 200, "")
	expect(t, h.json1("events", "DeleteEventBus", map[string]any{"Name": "orders"}), 200, "")
	// A damaged target row is reported, not hidden.
	h.bus("again")
	h.rule("again", "r", `{"source":["shop"]}`)
	h.target("again", "r", map[string]any{"Id": "q", "Arn": evQueue})
	inject(t, h.db, "UPDATE aws_events_targets SET document='not json'")
	expect(t, h.json1("events", "ListTargetsByRule", map[string]any{"Rule": "r", "EventBusName": "again"}), 500, "")
	expect(t, h.put(entry("again", "shop", "O", `{}`)), 500, "")
}

func TestTargetInputRendering(t *testing.T) {
	event := map[string]any{"id": "e", "detail": map[string]any{"a": "x", "list": []any{"p", map[string]any{"q": "r"}}}}
	context := eventsInputContext{event: event, ruleARN: "arn", ruleName: "n", ingestion: "t"}
	if _, ok := eventsResolve(event, "$.detail.list[1].q"); !ok {
		t.Fatal("index then member must resolve")
	}
	for _, path := range []string{"$.detail.list[5]", "$.detail.a.b", "$.nothing", "$.detail.list[0].q"} {
		if _, ok := eventsResolve(event, path); ok {
			t.Errorf("%s resolved", path)
		}
	}
	if v, _ := eventsResolve(event, "$"); v == nil {
		t.Fatal("root")
	}
	// A string placeholder inside a quoted string is not quoted twice; an object loses its inner quotes.
	body, err := eventsTargetBody(map[string]any{"InputTransformer": map[string]any{
		"InputPathsMap": map[string]any{"a": "$.detail.a", "o": "$.detail.list[1]"},
		"InputTemplate": `{"s":"v=<a> o=<o>","k":<a>,"escaped":"\"<a>\"","not-a-var":"1 < 2"}`}}, context)
	if err != nil || string(body) != `{"s":"v=x o={q:r}","k":"x","escaped":"\"x\"","not-a-var":"1 < 2"}` {
		t.Fatalf("%s %v", body, err)
	}
	if _, err := eventsTargetBody(map[string]any{"InputTransformer": map[string]any{"InputPathsMap": map[string]any{"a": "$.detail.a"}, "InputTemplate": `{"s":<a>x}`}}, context); err == nil {
		t.Fatal("output that is not JSON must fail the delivery")
	}
	// A variable that does not resolve is not created: inside a string its
	// placeholder becomes empty text and the output stays valid JSON.
	unresolved, err := eventsTargetBody(map[string]any{"InputTransformer": map[string]any{"InputPathsMap": map[string]any{"gone": "$.detail.nothing"}, "InputTemplate": `{"s":"before <gone> after","n":1}`}}, context)
	if err != nil || string(unresolved) != `{"s":"before  after","n":1}` {
		t.Fatalf("unresolved variable in a string: %s %v", unresolved, err)
	}
	noEvent, err := eventsTargetBody(map[string]any{"InputTransformer": map[string]any{"InputTemplate": `{"e":<aws.events.event>,"t":<aws.events.event.ingestion-time>}`}}, context)
	if err != nil || strings.Contains(string(noEvent), "detail") || !strings.Contains(string(noEvent), `"t":"t"`) {
		t.Fatalf("%s %v", noEvent, err)
	}
}

func TestBoundsStatePatternAndTargetLimits(t *testing.T) {
	for _, fragment := range []string{"prefix, suffix, equals-ignore-case", "$or, cidr, wildcard", "Scheduled rules are refused", "/_simulator/v1/events/{region}/deliveries", "at most 10 per request and 5 per rule"} {
		found := false
		for _, bound := range eventBridge.Bounds {
			found = found || strings.Contains(bound, fragment)
		}
		if !found {
			t.Errorf("Bounds do not state %q", fragment)
		}
	}
}

func TestEventBridgeStorageFaultsLeaveNoPartialTargetsOrDeliveries(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	serve := func(t *testing.T, db *sql.DB) *harness {
		h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
		engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now },
			AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) {
				return func(string, string) string { return "allowed" }, nil
			},
			EventQueueSend: func(_ context.Context, tx *sql.Tx, _, queue, _ string) (string, error) {
				_, err := tx.Exec("INSERT INTO aws_events_deliveries(region, bus, rule, target_id, target_arn, event_id, status, detail, at) VALUES('x','x','x','x','x','x','DELIVERED','sent to " + queue + "','x')")
				return "m", err
			}}, []*Service{eventBridge})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		return h
	}
	prepare := func(t *testing.T, h *harness) {
		h.bus("orders")
		h.bus("audit")
		h.rule("orders", "paid", `{"source":["shop"]}`)
		h.target("orders", "paid", map[string]any{"Id": "old", "Arn": evAccount + "event-bus/audit"})
		h.rule("audit", "all", `{"source":["shop"]}`)
		h.target("audit", "all", map[string]any{"Id": "q", "Arn": evQueue})
	}
	cases := []struct {
		name, op string
		input    map[string]any
	}{
		{"PutTargets", "PutTargets", map[string]any{"Rule": "paid", "EventBusName": "orders", "Targets": []any{map[string]any{"Id": "new", "Arn": evQueue}}}},
		{"RemoveTargets", "RemoveTargets", map[string]any{"Rule": "paid", "EventBusName": "orders", "Ids": []any{"old"}}},
		{"PutEvents", "PutEvents", map[string]any{"Entries": []any{entry("orders", "shop", "Order", `{}`)}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := serve(t, db)
				prepare(t, h)
				return func(context.Context) error {
					r := h.json1("events", c.op, c.input)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%d", r.status)
				}
			})
		})
	}
}
