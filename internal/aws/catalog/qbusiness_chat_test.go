package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

// qbFixedModel is a double that no test function holds, so the harness also
// sends its requests with storage and authorization failures.
func qbFixedModel(context.Context, http.ResponseWriter, inference.Request) (inference.Result, error) {
	return inference.Result{Text: "Three nights.", Stop: inference.StopEnd}, nil
}

// A double stands in for the local model: it records what it is sent and
// returns what a case sets. No real model runs here.
func TestQBusinessChatSyncAttributesExactlyWhatTheModelWasGiven(t *testing.T) {
	h, _ := qbHarness(t)
	s := h.qbSceneIn("us-east-1")
	receipts := strings.Repeat("領収書を添えて申請する。", 80)
	expect(t, h.qbPut(s,
		qbDoc("handbook", "Travel\nhandbook", "Hotel stays are limited to three nights.\n\nThe cafeteria serves soup.", qbAttr("_source_uri", map[string]any{"stringValue": "https://intranet.example.com/travel"})),
		qbDoc("ja", "", "宿泊は三泊までです。", qbAttr("lang", map[string]any{"stringValue": "ja"})),
		qbDoc("long", "", receipts+"\n\n"+receipts)), 200, "")
	path := "/applications/" + s.app + "/conversations?sync"
	h.engine.cfg.QBusinessModel = qbFixedModel
	expect(t, h.qb("POST", path, map[string]any{"userMessage": "How many hotel nights?"}), 200, "")
	var sent []inference.Request
	answer, failure := inference.Result{Text: "Three nights.", Stop: inference.StopEnd}, error(nil)
	h.engine.cfg.QBusinessModel = func(_ context.Context, _ http.ResponseWriter, request inference.Request) (inference.Result, error) {
		// The store has one connection: this blocks if ChatSync still holds it.
		if err := h.db.QueryRow("SELECT 1").Scan(new(int)); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, request)
		return answer, failure
	}
	written := func() (n int) {
		if err := h.db.QueryRow("SELECT total_changes()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ask := func(input map[string]any) reply {
		t.Helper()
		sent = nil
		return h.qb("POST", path, input)
	}
	before := written()

	got := ask(map[string]any{"userMessage": "How many hotel nights?", "clientToken": "t"})
	expect(t, got, 200, "")
	want := []any{map[string]any{"citationNumber": json.Number("1"), "title": "Travel\nhandbook", "snippet": "Hotel stays are limited to three nights.",
		"url": "https://intranet.example.com/travel", "documentId": "handbook", "indexId": s.index}}
	if got.body["systemMessage"] != "Three nights." || !reflect.DeepEqual(got.body["sourceAttributions"], want) {
		t.Fatalf("answer %s", got.raw)
	}
	if prompt := sent[0].Messages[0].Text; len(sent) != 1 || prompt != "[1] Travel handbook\nHotel stays are limited to three nights.\n\nQuestion: How many hotel nights?" || sent[0].System != qbChatGround {
		t.Fatalf("sent %+v", sent)
	}
	got = ask(map[string]any{"userMessage": "何泊まで宿泊できますか", "attributeFilter": map[string]any{"equalsTo": qbAttr("lang", map[string]any{"stringValue": "ja"})}})
	if sources := items(t, got, "sourceAttributions"); len(sources) != 1 || !strings.Contains(sent[0].Messages[0].Text, "宿泊は三泊までです。") {
		t.Fatalf("Japanese question %s", got.raw)
	}
	// The second passage no longer fits, and a long question cuts the first.
	for question, whole := range map[string]bool{"領収書": true, "領収書 " + strings.Repeat("a", qbQuestionBytes-10): false} {
		got = ask(map[string]any{"userMessage": question})
		sources, prompt := items(t, got, "sourceAttributions"), sent[0].Messages[0].Text
		text := str(sources[0].(map[string]any)["snippet"])
		if len(sources) != 1 || prompt != "[1] \n"+text+"\n\nQuestion: "+question || len(prompt) > qbPromptBytes || !strings.HasPrefix(receipts, text) || (text == receipts) != whole {
			t.Fatalf("long passages %d %s", len(prompt), got.raw)
		}
	}
	got = ask(map[string]any{"userMessage": "submarine"})
	if got.body["systemMessage"] != "No Answer Found" || len(items(t, got, "sourceAttributions")) != 0 || sent != nil {
		t.Fatalf("no passage %s", got.raw)
	}
	got = ask(map[string]any{"userMessage": "How many hotel nights?", "chatMode": "CREATOR_MODE"})
	if len(items(t, got, "sourceAttributions")) != 0 || sent[0].Messages[0].Text != "How many hotel nights?" {
		t.Fatalf("creator mode %s %+v", got.raw, sent)
	}

	id := strings.Repeat("c", 36)
	for name, input := range map[string]map[string]any{
		"continued":     {"conversationId": id},
		"parent":        {"parentMessageId": id},
		"attachment":    {"attachments": []any{map[string]any{"name": "a"}}},
		"plugin":        {"chatMode": "PLUGIN_MODE"},
		"blank":         {"userMessage": " \n"},
		"long":          {"userMessage": strings.Repeat("a", qbQuestionBytes+1)},
		"filter unused": {"chatMode": "CREATOR_MODE", "attributeFilter": map[string]any{"equalsTo": qbAttr("k", map[string]any{"longValue": 1})}},
	} {
		if _, ok := input["userMessage"]; !ok {
			input["userMessage"] = "hotel"
		}
		if got := ask(input); got.status != 400 || got.code() != "ValidationException" || sent != nil {
			t.Fatalf("%s: %d %s", name, got.status, got.raw)
		}
	}
	hotel := map[string]any{"userMessage": "hotel"}
	for name, c := range map[string]struct {
		answer inference.Result
		err    error
		status int
		code   string
	}{
		"busy":        {err: &inference.Error{Kind: inference.Busy, Message: "busy"}, status: 429, code: "ThrottlingException"},
		"unreachable": {err: &inference.Error{Kind: inference.Unavailable, Message: "unreachable"}, status: 424, code: "ExternalResourceException"},
		"cut":         {answer: inference.Result{Text: "Three", Stop: inference.StopLength}, status: 424, code: "ExternalResourceException"},
		"context":     {answer: inference.Result{Text: "Three", Stop: inference.StopEnd, InputTokens: 4000, OutputTokens: 96}, status: 424, code: "ExternalResourceException"},
		"too long":    {answer: inference.Result{Text: strings.Repeat("a", qbAnswerRunes+1), Stop: inference.StopEnd}, status: 424, code: "ExternalResourceException"},
	} {
		answer, failure = c.answer, c.err
		if got := ask(hotel); got.status != c.status || got.code() != c.code {
			t.Fatalf("%s: %d %s", name, got.status, got.raw)
		}
	}
	h.policy.deny["qbusiness:ChatSync"] = true
	expect(t, ask(hotel), 403, "AccessDeniedException")
	delete(h.policy.deny, "qbusiness:ChatSync")
	if n := written(); n != before || sent != nil {
		t.Fatalf("a conversation changed %d rows of the store, denied caller sent %v", n-before, sent)
	}
	expect(t, h.qb("POST", "/applications/"+s.app+"/retrievers", map[string]any{"type": "NATIVE_INDEX", "displayName": "second", "configuration": map[string]any{"nativeIndexConfiguration": map[string]any{"indexId": s.index}}}), 200, "")
	expect(t, ask(hotel), 409, "ConflictException")
	path = "/applications/" + id + "/conversations?sync"
	expect(t, ask(hotel), 404, "ResourceNotFoundException")
}
