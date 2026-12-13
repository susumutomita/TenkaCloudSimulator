package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The Lex tests drive the REST JSON wire of lexv2-models and lexv2-runtime,
// both signed as lex, through one engine.

func newLexHarness(t *testing.T) *harness {
	h := newHarness(t, lexModels, lexRuntime)
	// Non-zero milliseconds, so a timestamp compared at second precision fails.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	return h
}

func (h *harness) lexIn(region, model, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if m, isMap := input.(map[string]any); input != nil && !(isMap && m == nil) {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "lex", region)
	return h.do(req)
}

func (h *harness) lex(method, path string, input any) reply {
	h.t.Helper()
	return h.lexIn("us-east-1", "lexv2-models", method, path, input)
}

func lexMust(t *testing.T, r reply, status int) map[string]any {
	t.Helper()
	if r.status != status {
		t.Fatalf("want %d, got %d: %s", status, r.status, r.raw)
	}
	return r.body
}

func plain(text string) map[string]any {
	return map[string]any{"messageGroups": []any{map[string]any{"message": map[string]any{"plainTextMessage": map[string]any{"value": text}}}}, "maxRetries": 1}
}

// lexFlowerBot builds a bot with an OrderFlowers intent (FlowerType from a
// custom slot type, Count as AMAZON.Number), builds it and publishes version
// 1 behind alias live. It returns the bot and alias IDs.
type lexFixture struct{ bot, alias, intent, flower, count, slotType string }

func (h *harness) lexFlowerBot() lexFixture {
	t := h.t
	t.Helper()
	var b lexFixture
	created := lexMust(t, h.lex("PUT", "/bots/", map[string]any{"botName": "Flowers", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false},
		"idleSessionTTLInSeconds": 300}), 202)
	b.bot = str(created["botId"])
	base := "/bots/" + b.bot + "/botversions/DRAFT/botlocales/"
	lexMust(t, h.lex("PUT", base, map[string]any{"localeId": "en_US", "nluIntentConfidenceThreshold": 0.4}), 202)
	locale := base + "en_US/"
	st := lexMust(t, h.lex("PUT", locale+"slottypes/", map[string]any{"slotTypeName": "FlowerTypes", "valueSelectionSetting": map[string]any{"resolutionStrategy": "TopResolution"},
		"slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "roses"}, "synonyms": []any{map[string]any{"value": "red roses"}}},
			map[string]any{"sampleValue": map[string]any{"value": "tulips"}}}}), 200)
	b.slotType = str(st["slotTypeId"])
	in := lexMust(t, h.lex("PUT", locale+"intents/", map[string]any{"intentName": "OrderFlowers",
		"sampleUtterances": []any{map[string]any{"utterance": "I want flowers"}, map[string]any{"utterance": "I want {Count} {FlowerType}"}}}), 200)
	b.intent = str(in["intentId"])
	slots := locale + "intents/" + b.intent + "/slots/"
	f := lexMust(t, h.lex("PUT", slots, map[string]any{"slotName": "FlowerType", "slotTypeId": b.slotType,
		"valueElicitationSetting": map[string]any{"slotConstraint": "Required", "promptSpecification": plain("Which flowers?")}}), 200)
	b.flower = str(f["slotId"])
	c := lexMust(t, h.lex("PUT", slots, map[string]any{"slotName": "Count", "slotTypeId": "AMAZON.Number",
		"valueElicitationSetting": map[string]any{"slotConstraint": "Required", "promptSpecification": plain("How many?")}}), 200)
	b.count = str(c["slotId"])
	lexMust(t, h.lex("PUT", locale+"intents/"+b.intent+"/", map[string]any{"intentName": "OrderFlowers",
		"sampleUtterances": []any{map[string]any{"utterance": "I want flowers"}, map[string]any{"utterance": "I want {Count} {FlowerType}"}},
		"slotPriorities":   []any{map[string]any{"priority": 1, "slotId": b.flower}, map[string]any{"priority": 2, "slotId": b.count}}}), 200)
	lexMust(t, h.lex("POST", locale, nil), 202)
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 202)
	h.now = h.now.Add(lexTransition())
	alias := lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/", map[string]any{"botAliasName": "live", "botVersion": "1",
		"botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)
	b.alias = str(alias["botAliasId"])
	return b
}

func (h *harness) say(b lexFixture, session, text string) reply {
	h.t.Helper()
	return h.lex("POST", fmt.Sprintf("/bots/%s/botAliases/%s/botLocales/en_US/sessions/%s/text", b.bot, b.alias, session), map[string]any{"text": text})
}

func dialogOf(t *testing.T, r reply) (action, slot, state, intent, message string) {
	t.Helper()
	body := lexMust(t, r, 200)
	ss, _ := body["sessionState"].(map[string]any)
	da, _ := ss["dialogAction"].(map[string]any)
	in, _ := ss["intent"].(map[string]any)
	msgs, _ := body["messages"].([]any)
	if len(msgs) > 0 {
		message = str(msgs[0].(map[string]any)["content"])
	}
	return str(da["type"]), str(da["slotToElicit"]), str(in["state"]), str(in["name"]), message
}

func TestLexDialogElicitsSlotsThenCloses(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	action, slot, state, intent, msg := dialogOf(t, h.say(b, "s-1", "I want flowers!"))
	if action != "ElicitSlot" || slot != "FlowerType" || state != "InProgress" || intent != "OrderFlowers" || msg != "Which flowers?" {
		t.Fatalf("first turn %s %s %s %s %q", action, slot, state, intent, msg)
	}
	action, slot, _, _, msg = dialogOf(t, h.say(b, "s-1", "Red Roses"))
	if action != "ElicitSlot" || slot != "Count" || msg != "How many?" {
		t.Fatalf("second turn %s %s %q", action, slot, msg)
	}
	r := h.say(b, "s-1", "3")
	action, _, state, _, msg = dialogOf(t, r)
	if action != "Close" || state != "ReadyForFulfillment" || msg != "" {
		t.Fatalf("third turn %s %s %q: %s", action, state, msg, r.raw)
	}
	slots := r.body["sessionState"].(map[string]any)["intent"].(map[string]any)["slots"].(map[string]any)
	flower := slots["FlowerType"].(map[string]any)["value"].(map[string]any)
	if flower["interpretedValue"] != "roses" || flower["originalValue"] != "Red Roses" {
		t.Fatalf("flower %v", flower)
	}
	// One utterance can fill both slots.
	action, _, state, _, _ = dialogOf(t, h.say(b, "s-2", "i want 12 tulips"))
	if action != "Close" || state != "ReadyForFulfillment" {
		t.Fatalf("one-shot %s %s", action, state)
	}
	// No match is the fallback intent.
	action, _, state, intent, _ = dialogOf(t, h.say(b, "s-3", "what is the weather"))
	if action != "Close" || intent != "FallbackIntent" || state != "ReadyForFulfillment" {
		t.Fatalf("fallback %s %s %s", action, intent, state)
	}
	got := lexMust(t, h.lex("GET", fmt.Sprintf("/bots/%s/botAliases/%s/botLocales/en_US/sessions/s-1", b.bot, b.alias), nil), 200)
	if got["sessionState"].(map[string]any)["intent"].(map[string]any)["state"] != "ReadyForFulfillment" {
		t.Fatalf("get session %v", got)
	}
}

func lexPath(b lexFixture, rest string) string {
	return "/bots/" + b.bot + "/botversions/DRAFT/botlocales/en_US/" + rest
}

func (h *harness) sessionPath(b lexFixture, session string) string {
	return fmt.Sprintf("/bots/%s/botAliases/%s/botLocales/en_US/sessions/%s", b.bot, b.alias, session)
}

func TestLexWireShapesAndTimestamps(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	intent := lexMust(t, h.lex("GET", lexPath(b, "intents/"+b.intent+"/"), nil), 200)
	if _, ok := intent["creationDateTime"].(json.Number); !ok || intent["intentName"] != "OrderFlowers" || intent["botVersion"] != "DRAFT" {
		t.Fatalf("intent wire %v", intent)
	}
	if n, _ := intent["creationDateTime"].(json.Number).Float64(); n != float64(time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC).UnixMilli())/1000 {
		t.Fatalf("timestamp %v", intent["creationDateTime"])
	}
	locale := lexMust(t, h.lex("GET", lexPath(b, ""), nil), 200)
	if locale["botLocaleStatus"] != "Built" {
		t.Fatalf("locale %v", locale)
	}
	if _, ok := locale["lastBuildSubmittedDateTime"].(json.Number); !ok {
		t.Fatalf("build time %v", locale["lastBuildSubmittedDateTime"])
	}
	version := lexMust(t, h.lex("GET", "/bots/"+b.bot+"/botversions/1/", nil), 200)
	if version["botStatus"] != "Available" || version["botName"] != "Flowers" || asText(version["idleSessionTTLInSeconds"]) != "300" {
		t.Fatalf("version %v", version)
	}
	alias := lexMust(t, h.lex("GET", "/bots/"+b.bot+"/botaliases/"+b.alias+"/", nil), 200)
	if alias["botAliasStatus"] != "Available" || alias["botVersion"] != "1" {
		t.Fatalf("alias %v", alias)
	}
	intents := lexMust(t, h.lex("POST", lexPath(b, "intents/"), map[string]any{}), 200)["intentSummaries"].([]any)
	if len(intents) != 2 || intents[0].(map[string]any)["intentId"] != lexFallbackID || intents[0].(map[string]any)["parentIntentSignature"] != "AMAZON.FallbackIntent" {
		t.Fatalf("intents %v", intents)
	}
	slots := lexMust(t, h.lex("POST", lexPath(b, "intents/"+b.intent+"/slots/"), map[string]any{}), 200)["slotSummaries"].([]any)
	if len(slots) != 2 || slots[0].(map[string]any)["slotConstraint"] != "Required" {
		t.Fatalf("slots %v", slots)
	}
	fallback := lexMust(t, h.lex("GET", lexPath(b, "intents/"+lexFallbackID+"/"), nil), 200)
	if fallback["intentName"] != lexFallbackName {
		t.Fatalf("fallback %v", fallback)
	}
}

func TestLexRetriesEndInFallbackAndCloseStartsANewIntent(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	dialogOf(t, h.say(b, "s1", "i want flowers"))
	action, slot, _, _, msg := dialogOf(t, h.say(b, "s1", "daisies"))
	if action != "ElicitSlot" || slot != "FlowerType" || msg != "Which flowers?" {
		t.Fatalf("retry %s %s %q", action, slot, msg)
	}
	action, _, state, intent, msg := dialogOf(t, h.say(b, "s1", "lilies"))
	if action != "Close" || intent != lexFallbackName || state != "ReadyForFulfillment" || msg != "" {
		t.Fatalf("after maxRetries %s %s %s %q", action, intent, state, msg)
	}
	// After Close, the next input is recognized as a new intent.
	action, slot, _, intent, _ = dialogOf(t, h.say(b, "s1", "I want 2 roses"))
	if action != "Close" || intent != "OrderFlowers" || slot != "" {
		t.Fatalf("new intent %s %s %s", action, intent, slot)
	}
	// Count accepts digits only; words are not converted.
	dialogOf(t, h.say(b, "t1", "I want flowers"))
	dialogOf(t, h.say(b, "t1", "tulips"))
	if action, slot, _, _, _ := dialogOf(t, h.say(b, "t1", "three")); action != "ElicitSlot" || slot != "Count" {
		t.Fatalf("number words %s %s", action, slot)
	}
	if action, _, _, _, _ := dialogOf(t, h.say(b, "t1", "3.5")); action != "Close" {
		t.Fatal("decimal number refused")
	}
}

func TestLexSessionsExpireAndKeepAttributes(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	r := h.lex("POST", h.sessionPath(b, "s1")+"/text", map[string]any{"text": "i want flowers", "sessionState": map[string]any{"sessionAttributes": map[string]any{"user": "a"}},
		"requestAttributes": map[string]any{"channel": "web"}})
	body := lexMust(t, r, 200)
	if body["requestAttributes"].(map[string]any)["channel"] != "web" || body["sessionState"].(map[string]any)["sessionAttributes"].(map[string]any)["user"] != "a" {
		t.Fatalf("attributes %v", body)
	}
	got := lexMust(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 200)
	if got["sessionState"].(map[string]any)["sessionAttributes"].(map[string]any)["user"] != "a" || got["messages"].([]any)[0].(map[string]any)["content"] != "Which flowers?" {
		t.Fatalf("get %v", got)
	}
	for round := 0; round < 2; round++ {
		h.now = h.now.Add(300*time.Second - time.Millisecond)
		lexMust(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 200)
		h.now = h.now.Add(time.Millisecond)
		expect(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 404, "ResourceNotFoundException")
		expect(t, h.lex("DELETE", h.sessionPath(b, "s1"), nil), 404, "ResourceNotFoundException")
		// The expired session starts again from a new intent.
		if action, slot, _, _, _ := dialogOf(t, h.say(b, "s1", "i want flowers")); action != "ElicitSlot" || slot != "FlowerType" {
			t.Fatalf("round %d: %s %s", round, action, slot)
		}
	}
	gone := lexMust(t, h.lex("DELETE", h.sessionPath(b, "s1"), nil), 200)
	if gone["sessionId"] != "s1" || gone["botAliasId"] != b.alias {
		t.Fatalf("delete %v", gone)
	}
	expect(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 404, "ResourceNotFoundException")
	// Expired sessions of the bot are removed by its next RecognizeText.
	h.say(b, "old", "i want flowers")
	h.now = h.now.Add(301 * time.Second)
	h.say(b, "new", "i want flowers")
	if n := h.rows("SELECT count(*) FROM aws_lex_sessions"); n != 1 {
		t.Fatalf("sessions %d", n)
	}
}

func TestLexRuntimeRefusesWhatItCannotHonour(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	text := h.sessionPath(b, "s1") + "/text"
	for _, input := range []map[string]any{
		{"text": "hi", "sessionState": map[string]any{"intent": map[string]any{"name": "OrderFlowers"}}},
		{"text": "hi", "sessionState": map[string]any{"dialogAction": map[string]any{"type": "Close"}}},
		{"text": "hi", "requestAttributes": map[string]any{"x-amz-lex:channels:platform": "x"}},
		{"text": "?!"},
		{"text": "hi\x00there"},
	} {
		expect(t, h.lex("POST", text, input), 400, "ValidationException")
	}
	if n := h.rows("SELECT count(*) FROM aws_lex_sessions"); n != 0 {
		t.Fatal("a refused input stored a session")
	}
	for _, path := range []string{
		fmt.Sprintf("/bots/%s/botAliases/MISSING123/botLocales/en_US/sessions/s1/text", b.bot),
		fmt.Sprintf("/bots/%s/botAliases/%s/botLocales/fr_FR/sessions/s1/text", b.bot, b.alias),
		fmt.Sprintf("/bots/MISSING123/botAliases/%s/botLocales/en_US/sessions/s1/text", b.alias),
		fmt.Sprintf("/bots/%s/botAliases/TSTALIASID/botLocales/en_US/sessions/s1/text", b.bot),
	} {
		expect(t, h.lex("POST", path, map[string]any{"text": "hi"}), 404, "ResourceNotFoundException")
	}
	// An alias without a version, and one whose version was deleted.
	bare := lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/", map[string]any{"botAliasName": "bare"}), 202)
	expect(t, h.lex("POST", fmt.Sprintf("/bots/%s/botAliases/%s/botLocales/en_US/sessions/s1/text", b.bot, str(bare["botAliasId"])), map[string]any{"text": "hi"}), 404, "ResourceNotFoundException")
	expect(t, h.lex("DELETE", "/bots/"+b.bot+"/botversions/1/", nil), 412, "PreconditionFailedException")
	lexMust(t, h.lex("DELETE", "/bots/"+b.bot+"/botversions/1/?skipResourceInUseCheck=true", nil), 202)
	expect(t, h.say(b, "s1", "i want flowers"), 404, "ResourceNotFoundException")
	for _, op := range []struct{ method, path string }{
		{"POST", h.sessionPath(b, "s1")},
		{"POST", h.sessionPath(b, "s1") + "/utterance"},
	} {
		expect(t, h.lex(op.method, op.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestLexModelInputRulesAreEnforced(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	intents := lexPath(b, "intents/")
	for _, input := range []map[string]any{
		{"intentName": "A", "dialogCodeHook": map[string]any{"enabled": true}},
		{"intentName": "A", "fulfillmentCodeHook": map[string]any{"enabled": true}},
		{"intentName": "A", "fulfillmentCodeHook": map[string]any{"enabled": false, "active": true}},
		{"intentName": "A", "intentConfirmationSetting": map[string]any{"promptSpecification": plain("Sure?")}},
		{"intentName": "A", "inputContexts": []any{map[string]any{"name": "ctx"}}},
		{"intentName": "A", "parentIntentSignature": "AMAZON.HelpIntent"},
		{"intentName": "A", "sampleUtterances": []any{map[string]any{"utterance": "I want {Size pizza"}}},
		{"intentName": "A", "sampleUtterances": []any{map[string]any{"utterance": "I want {} pizza"}}},
		{"intentName": "A", "sampleUtterances": []any{map[string]any{"utterance": "I want {Bad Name} pizza"}}},
		{"intentName": "A", "sampleUtterances": []any{map[string]any{"utterance": "   "}}},
		{"intentName": "A", "sampleUtterances": []any{map[string]any{"utterance": string(make([]byte, 501))}}},
		{"intentName": "A", "description": "x\x00y"},
		{"intentName": "A", "intentClosingSetting": map[string]any{"closingResponse": map[string]any{"messageGroups": []any{}}}},
		{"intentName": "A", "intentClosingSetting": map[string]any{"nextStep": map[string]any{}}},
	} {
		expect(t, h.lex("PUT", intents, input), 400, "ValidationException")
	}
	expect(t, h.lex("PUT", intents, map[string]any{"intentName": "OrderFlowers"}), 409, "ConflictException")
	expect(t, h.lex("PUT", intents, map[string]any{"intentName": lexFallbackName}), 409, "ConflictException")
	expect(t, h.lex("PUT", intents+lexFallbackID+"/", map[string]any{"intentName": lexFallbackName}), 400, "ValidationException")
	expect(t, h.lex("DELETE", intents+lexFallbackID+"/", nil), 400, "ValidationException")
	closing := lexMust(t, h.lex("PUT", intents, map[string]any{"intentName": "Thanks", "intentClosingSetting": map[string]any{"closingResponse": plainResponse("Bye")}}), 200)
	if closing["intentClosingSetting"] == nil {
		t.Fatalf("closing response not kept: %v", closing)
	}
	slots := intents + b.intent + "/slots/"
	prompt := func(groups []any) map[string]any {
		return map[string]any{"slotName": "Size", "slotTypeId": b.slotType, "valueElicitationSetting": map[string]any{"slotConstraint": "Required",
			"promptSpecification": map[string]any{"messageGroups": groups, "maxRetries": 1}}}
	}
	msg := map[string]any{"message": map[string]any{"plainTextMessage": map[string]any{"value": "Size?"}}}
	for _, input := range []map[string]any{
		prompt([]any{msg, msg}),
		prompt([]any{map[string]any{"message": msg["message"], "variations": []any{msg["message"]}}}),
		prompt([]any{map[string]any{"message": map[string]any{"ssmlMessage": map[string]any{"value": "<speak>x</speak>"}}}}),
		{"slotName": "Size", "slotTypeId": b.slotType, "valueElicitationSetting": map[string]any{"slotConstraint": "Required"}},
		{"slotName": "Size", "slotTypeId": "AMAZON.Date", "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}},
		{"slotName": "Size", "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}},
		{"slotName": "Size", "slotTypeId": b.slotType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional", "defaultValueSpecification": map[string]any{"defaultValueList": []any{}}}},
		{"slotName": "Size", "slotTypeId": b.slotType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}, "obfuscationSetting": map[string]any{"obfuscationSettingType": "None"}},
		{"slotName": "Size", "slotTypeId": b.slotType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}, "multipleValuesSetting": map[string]any{"allowMultipleValues": true}},
	} {
		expect(t, h.lex("PUT", slots, input), 400, "ValidationException")
	}
	expect(t, h.lex("PUT", slots, map[string]any{"slotName": "Size", "slotTypeId": "abcdefghij", "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", slots, map[string]any{"slotName": "Count", "slotTypeId": lexNumberType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 409, "ConflictException")
	expect(t, h.lex("PUT", intents+"abcdefghij/slots/", map[string]any{"slotName": "X", "slotTypeId": lexNumberType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 412, "PreconditionFailedException")
	types := lexPath(b, "slottypes/")
	for _, input := range []map[string]any{
		{"slotTypeName": "T"},
		{"slotTypeName": "T", "slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "a"}}}, "valueSelectionSetting": map[string]any{"resolutionStrategy": "Concatenation"}},
		{"slotTypeName": "T", "slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "a"}}}, "valueSelectionSetting": map[string]any{"resolutionStrategy": "OriginalValue", "regexFilter": map[string]any{"pattern": "a"}}},
		{"slotTypeName": "T", "slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": " "}}}},
		{"slotTypeName": "T", "slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "a"}, "synonyms": []any{map[string]any{"value": "b\x01"}}}}},
		{"slotTypeName": "T", "parentSlotTypeSignature": "AMAZON.AlphaNumeric"},
	} {
		expect(t, h.lex("PUT", types, input), 400, "ValidationException")
	}
	expect(t, h.lex("DELETE", types+b.slotType+"/", nil), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", "/bots/MISSING123/botversions/DRAFT/botlocales/en_US/intents/", map[string]any{"intentName": "A"}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/DRAFT/botlocales/fr_FR/intents/", map[string]any{"intentName": "A"}), 412, "PreconditionFailedException")
	expect(t, h.lex("GET", "/bots/"+b.bot+"/botversions/1/botlocales/en_US/intents/"+b.intent+"/", nil), 404, "ResourceNotFoundException")
	expect(t, h.lex("GET", intents+"abcdefghij/", nil), 404, "ResourceNotFoundException")
	// slotPriorities must name the intent's own slots, once.
	update := func(priorities []any) reply {
		return h.lex("PUT", intents+b.intent+"/", map[string]any{"intentName": "OrderFlowers", "slotPriorities": priorities})
	}
	expect(t, update([]any{map[string]any{"priority": 1, "slotId": "abcdefghij"}}), 412, "PreconditionFailedException")
	expect(t, update([]any{map[string]any{"priority": 1, "slotId": b.count}, map[string]any{"priority": 2, "slotId": b.count}}), 400, "ValidationException")
	// Deleting a slot drops it from slotPriorities; deleting an intent deletes its slots.
	lexMust(t, h.lex("DELETE", slots+b.count+"/", nil), 204)
	priorities := lexMust(t, h.lex("GET", intents+b.intent+"/", nil), 200)["slotPriorities"].([]any)
	if len(priorities) != 1 || priorities[0].(map[string]any)["slotId"] != b.flower {
		t.Fatalf("priorities %v", priorities)
	}
	expect(t, h.lex("DELETE", slots+b.count+"/", nil), 412, "PreconditionFailedException")
	lexMust(t, h.lex("DELETE", intents+b.intent+"/", nil), 204)
	if n := h.rows("SELECT count(*) FROM aws_lex_elements WHERE kind='slot'"); n != 0 {
		t.Fatalf("slots left %d", n)
	}
	lexMust(t, h.lex("DELETE", types+b.slotType+"/", nil), 204)
}

func plainResponse(text string) map[string]any {
	return map[string]any{"messageGroups": []any{map[string]any{"message": map[string]any{"plainTextMessage": map[string]any{"value": text}}}}}
}

func TestLexQuotas(t *testing.T) {
	h := newLexHarness(t)
	created := lexMust(t, h.lex("PUT", "/bots/", map[string]any{"botName": "Quota", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false},
		"idleSessionTTLInSeconds": 300}), 202)
	bot := str(created["botId"])
	// fr_FR has the smaller quotas: 250 intents (with the fallback) and 100 slot types.
	lexMust(t, h.lex("PUT", "/bots/"+bot+"/botversions/DRAFT/botlocales/", map[string]any{"localeId": "fr_FR", "nluIntentConfidenceThreshold": 0.4}), 202)
	base := "/bots/" + bot + "/botversions/DRAFT/botlocales/fr_FR/"
	for i := 0; i < 249; i++ {
		lexMust(t, h.lex("PUT", base+"intents/", map[string]any{"intentName": fmt.Sprintf("I%d", i)}), 200)
	}
	expect(t, h.lex("PUT", base+"intents/", map[string]any{"intentName": "Over"}), 402, "ServiceQuotaExceededException")
	value := []any{map[string]any{"sampleValue": map[string]any{"value": "a"}}}
	for i := 0; i < 100; i++ {
		lexMust(t, h.lex("PUT", base+"slottypes/", map[string]any{"slotTypeName": fmt.Sprintf("T%d", i), "slotTypeValues": value}), 200)
	}
	expect(t, h.lex("PUT", base+"slottypes/", map[string]any{"slotTypeName": "Over", "slotTypeValues": value}), 402, "ServiceQuotaExceededException")
	utterances := []any{}
	for i := 0; i < lexUtterancesPerIntent+1; i++ {
		utterances = append(utterances, map[string]any{"utterance": fmt.Sprintf("say %d", i)})
	}
	expect(t, h.lex("PUT", base+"intents/", map[string]any{"intentName": "Many", "sampleUtterances": utterances}), 402, "ServiceQuotaExceededException")
	// A request holds at most 4096 JSON values, so the 50,000 values and
	// synonyms of a locale are reached with 25 slot types of 2,000 each.
	synonyms := []any{}
	for i := 1; i < 2000; i++ {
		synonyms = append(synonyms, map[string]any{"value": fmt.Sprintf("v%d", i)})
	}
	values := []any{map[string]any{"sampleValue": map[string]any{"value": "v0"}, "synonyms": synonyms}}
	lexMust(t, h.lex("PUT", "/bots/"+bot+"/botversions/DRAFT/botlocales/", map[string]any{"localeId": "en_US", "nluIntentConfidenceThreshold": 0.4}), 202)
	en := "/bots/" + bot + "/botversions/DRAFT/botlocales/en_US/"
	var last string
	for i := 0; i < 25; i++ {
		last = str(lexMust(t, h.lex("PUT", en+"slottypes/", map[string]any{"slotTypeName": fmt.Sprintf("Big%d", i), "slotTypeValues": values}), 200)["slotTypeId"])
	}
	expect(t, h.lex("PUT", en+"slottypes/", map[string]any{"slotTypeName": "One", "slotTypeValues": value}), 402, "ServiceQuotaExceededException")
	// An update counts the other slot types, not the one it replaces.
	lexMust(t, h.lex("PUT", en+"slottypes/"+last+"/", map[string]any{"slotTypeName": "Big24", "slotTypeValues": values}), 202)
	expect(t, h.lex("PUT", en+"slottypes/"+last+"/", map[string]any{"slotTypeName": "Big24", "slotTypeValues": append(append([]any{}, values...), value...)}), 402, "ServiceQuotaExceededException")
	intent := str(lexMust(t, h.lex("PUT", en+"intents/", map[string]any{"intentName": "Slots"}), 200)["intentId"])
	for i := 0; i < lexSlotsPerIntent; i++ {
		lexMust(t, h.lex("PUT", en+"intents/"+intent+"/slots/", map[string]any{"slotName": fmt.Sprintf("S%d", i), "slotTypeId": lexNumberType,
			"valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 200)
	}
	expect(t, h.lex("PUT", en+"intents/"+intent+"/slots/", map[string]any{"slotName": "Over", "slotTypeId": lexNumberType,
		"valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 402, "ServiceQuotaExceededException")
}

func TestLexVersionsQuotaNumberingAndSnapshots(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	spec := map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}
	// The DRAFT is changed after the build: the next version still copies the build.
	lexMust(t, h.lex("PUT", lexPath(b, "intents/"+b.intent+"/"), map[string]any{"intentName": "OrderFlowers", "sampleUtterances": []any{map[string]any{"utterance": "flowers please"}}}), 200)
	v2 := lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", spec), 202)
	if v2["botVersion"] != "2" || v2["botStatus"] != "Creating" {
		t.Fatalf("v2 %v", v2)
	}
	if lexMust(t, h.lex("GET", "/bots/"+b.bot+"/botversions/2/", nil), 200)["botStatus"] != "Creating" {
		t.Fatal("version not creating")
	}
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/"+b.alias+"/", map[string]any{"botAliasName": "live", "botVersion": "2",
		"botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)
	if action, _, _, intent, _ := dialogOf(t, h.say(b, "s1", "I want flowers")); action != "ElicitSlot" || intent != "OrderFlowers" {
		t.Fatalf("version 2 did not copy the build: %s %s", action, intent)
	}
	// Version 2 copied from version 1 is the same; a source version must hold the locale.
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "1"}}}), 202)
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"fr_FR": map[string]any{"sourceBotVersion": "1"}}}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "77"}}}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "01"}}}), 400, "ValidationException")
	// Numbers are never reused after a delete.
	lexMust(t, h.lex("DELETE", "/bots/"+b.bot+"/botversions/3/", nil), 202)
	if v := lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", spec), 202)["botVersion"]; v != "4" {
		t.Fatalf("reused %v", v)
	}
	expect(t, h.lex("GET", "/bots/"+b.bot+"/botversions/3/", nil), 404, "ResourceNotFoundException")
	expect(t, h.lex("GET", "/bots/"+b.bot+"/botversions/DRAFT/", nil), 400, "ValidationException")
	expect(t, h.lex("DELETE", "/bots/"+b.bot+"/botversions/3/", nil), 412, "PreconditionFailedException")
	for live := 3; live < lexVersionsPerBot; live++ {
		lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", spec), 202)
	}
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", spec), 402, "ServiceQuotaExceededException")
	// Paging and descending order.
	seen := map[string]bool{}
	token := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"maxResults": 30, "sortBy": map[string]any{"attribute": "BotVersion", "order": "Descending"}}
		if token != "" {
			input["nextToken"] = token
		}
		page := lexMust(t, h.lex("POST", "/bots/"+b.bot+"/botversions/", input), 200)
		list := page["botVersionSummaries"].([]any)
		if pages == 0 && list[0].(map[string]any)["botVersion"] != "101" {
			t.Fatalf("descending %v", list[0])
		}
		for _, v := range list {
			seen[str(v.(map[string]any)["botVersion"])] = true
		}
		if token = str(page["nextToken"]); token == "" {
			if pages != 3 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
	}
	if len(seen) != lexVersionsPerBot {
		t.Fatalf("listed %d", len(seen))
	}
	expect(t, h.lex("POST", "/bots/"+b.bot+"/botversions/", map[string]any{"nextToken": "bogus"}), 400, "ValidationException")
}

func TestLexBuildStatesAndFailures(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	lexMust(t, h.lex("POST", lexPath(b, ""), nil), 202)
	if lexMust(t, h.lex("GET", lexPath(b, ""), nil), 200)["botLocaleStatus"] != "Building" {
		t.Fatal("not building")
	}
	expect(t, h.lex("POST", lexPath(b, ""), nil), 409, "ConflictException")
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 412, "PreconditionFailedException")
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", lexPath(b, "intents/"), map[string]any{"intentName": "Broken", "sampleUtterances": []any{map[string]any{"utterance": "go to {City}"}}}), 200)
	lexMust(t, h.lex("POST", lexPath(b, ""), nil), 202)
	h.now = h.now.Add(lexTransition())
	locale := lexMust(t, h.lex("GET", lexPath(b, ""), nil), 200)
	if locale["botLocaleStatus"] != "Failed" || len(locale["failureReasons"].([]any)) != 1 {
		t.Fatalf("failed build %v", locale)
	}
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 412, "PreconditionFailedException")
	expect(t, h.lex("POST", "/bots/"+b.bot+"/botversions/1/botlocales/en_US/", nil), 400, "ValidationException")
	expect(t, h.lex("POST", "/bots/"+b.bot+"/botversions/DRAFT/botlocales/fr_FR/", nil), 412, "PreconditionFailedException")
	// A locale never built cannot be versioned.
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/DRAFT/botlocales/", map[string]any{"localeId": "de_DE", "nluIntentConfidenceThreshold": 0.4}), 202)
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"de_DE": map[string]any{"sourceBotVersion": "DRAFT"}}}), 412, "PreconditionFailedException")
}

func TestLexAliasesNeedTheirVersionAndLocales(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	aliases := "/bots/" + b.bot + "/botaliases/"
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "a", "botVersion": "9"}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "a", "botVersion": "1", "botAliasLocaleSettings": map[string]any{"fr_FR": map[string]any{"enabled": true}}}), 412, "PreconditionFailedException")
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "a", "botVersion": "1", "conversationLogSettings": map[string]any{}}), 400, "ValidationException")
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "a", "sentimentAnalysisSettings": map[string]any{"detectSentiment": true}}), 400, "ValidationException")
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "a", "botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true, "codeHookSpecification": map[string]any{}}}}), 400, "ValidationException")
	expect(t, h.lex("PUT", aliases, map[string]any{"botAliasName": "live"}), 409, "ConflictException")
	expect(t, h.lex("PUT", aliases+b.alias+"/", map[string]any{"botAliasName": "live", "botVersion": "9"}), 412, "PreconditionFailedException")
	// Update replaces the alias: omitted settings are cleared.
	cleared := lexMust(t, h.lex("PUT", aliases+b.alias+"/", map[string]any{"botAliasName": "live"}), 202)
	if cleared["botVersion"] != nil || cleared["botAliasLocaleSettings"] != nil {
		t.Fatalf("update kept %v", cleared)
	}
	expect(t, h.say(b, "s1", "i want flowers"), 404, "ResourceNotFoundException")
	list := lexMust(t, h.lex("POST", aliases, map[string]any{}), 200)["botAliasSummaries"].([]any)
	if len(list) != 1 {
		t.Fatalf("aliases %v", list)
	}
	h.say(b, "s1", "i want flowers")
	lexMust(t, h.lex("PUT", aliases+b.alias+"/", map[string]any{"botAliasName": "live", "botVersion": "1", "botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)
	h.say(b, "s1", "i want flowers")
	gone := lexMust(t, h.lex("DELETE", aliases+b.alias+"/", nil), 202)
	if gone["botAliasStatus"] != "Deleting" || h.rows("SELECT count(*) FROM aws_lex_sessions") != 0 {
		t.Fatalf("alias delete %v", gone)
	}
	expect(t, h.lex("GET", aliases+b.alias+"/", nil), 404, "ResourceNotFoundException")
}

func TestLexAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	botARN := "arn:aws:lex:us-east-1:000000000000:bot/" + b.bot
	aliasARN := "arn:aws:lex:us-east-1:000000000000:bot-alias/" + b.bot + "/" + b.alias
	before := h.rows("SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_lex_elements)+(SELECT count(*) FROM aws_lex_versions)+(SELECT count(*) FROM aws_lex_sessions)")
	for _, c := range []struct {
		deny         string
		method, path string
		input        map[string]any
	}{
		{"lex:CreateIntent " + botARN, "PUT", lexPath(b, "intents/"), map[string]any{"intentName": "New"}},
		{"lex:BuildBotLocale " + botARN, "POST", lexPath(b, ""), nil},
		{"lex:UpdateBotLocale " + botARN, "PUT", lexPath(b, ""), map[string]any{"nluIntentConfidenceThreshold": 0.5}},
		{"lex:CreateBotVersion " + botARN, "PUT", "/bots/" + b.bot + "/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}},
		{"lex:DeleteBotVersion " + botARN, "DELETE", "/bots/" + b.bot + "/botversions/1/?skipResourceInUseCheck=true", nil},
		{"lex:DeleteSlot " + botARN, "DELETE", lexPath(b, "intents/"+b.intent+"/slots/"+b.count+"/"), nil},
		{"lex:RecognizeText " + aliasARN, "POST", h.sessionPath(b, "s1") + "/text", map[string]any{"text": "i want flowers"}},
		{"lex:DeleteBotAlias " + aliasARN, "DELETE", "/bots/" + b.bot + "/botaliases/" + b.alias + "/", nil},
		// A denied caller learns nothing about a bot or alias that does not exist.
		{"lex:RecognizeText arn:aws:lex:us-east-1:000000000000:bot-alias/MISSING123/MISSING123", "POST", "/bots/MISSING123/botAliases/MISSING123/botLocales/en_US/sessions/s1/text", map[string]any{"text": "hi"}},
		{"lex:DescribeIntent arn:aws:lex:us-east-1:000000000000:bot/MISSING123", "GET", "/bots/MISSING123/botversions/DRAFT/botlocales/en_US/intents/abcdefghij/", nil},
		{"lex:CreateBot", "PUT", "/bots/", map[string]any{"botName": "Other", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300}},
		{"iam:PassRole arn:aws:iam::000000000000:role/lex", "PUT", "/bots/", map[string]any{"botName": "Other", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300}},
		{"iam:PassRole arn:aws:iam::000000000000:role/other", "PUT", "/bots/" + b.bot + "/", map[string]any{"botName": "Flowers", "roleArn": "arn:aws:iam::000000000000:role/other", "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300}},
		{"lex:TagResource", "PUT", "/bots/", map[string]any{"botName": "Other", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300, "botTags": map[string]any{"k": "v"}}},
		{"lex:TagResource", "PUT", "/bots/" + b.bot + "/botaliases/", map[string]any{"botAliasName": "tagged", "tags": map[string]any{"k": "v"}}},
	} {
		h.policy.deny = map[string]bool{c.deny: true}
		expect(t, h.lex(c.method, c.path, c.input), 403, "AccessDeniedException")
		if after := h.rows("SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_lex_elements)+(SELECT count(*) FROM aws_lex_versions)+(SELECT count(*) FROM aws_lex_sessions)"); after != before {
			t.Fatalf("denied %s changed state", c.deny)
		}
	}
	h.policy.deny = map[string]bool{}
	if lexMust(t, h.lex("GET", "/bots/"+b.bot+"/", nil), 200)["roleArn"] != "arn:aws:iam::000000000000:role/lex" {
		t.Fatal("a denied update changed the bot")
	}
	// Implicit deny is refused like an explicit one.
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "lex:GetSession" {
			return "implicit-deny", nil
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 403, "AccessDeniedException")
	// Untagged creates check no tag action.
	h.policy.calls = nil
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/", map[string]any{"botAliasName": "untagged"}), 202)
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/", map[string]any{"botAliasName": "tagged", "tags": map[string]any{"k": "v"}}), 202)
	tags := 0
	for _, call := range h.policy.calls {
		if strings.Contains(call, "lex:TagResource") {
			tags++
		}
	}
	if tags != 1 {
		t.Fatalf("tag checks %v", h.policy.calls)
	}
	h.policy.calls = nil
	h.lex("GET", lexPath(b, ""), nil)
	if fmt.Sprint(h.policy.calls) != "[simulator-admin lex:DescribeBotLocale "+botARN+"]" {
		t.Fatalf("locale authorized as %v", h.policy.calls)
	}
}

func TestLexStateSurvivesRestartAndIsRegional(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	dialogOf(t, h.say(b, "s1", "I want flowers"))
	restarted := &harness{t: t, db: h.db, policy: &policy{deny: map[string]bool{}}, now: h.now}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: restarted.policy.authorize, Now: func() time.Time { return restarted.now }}, []*Service{lexModels, lexRuntime})
	if err != nil {
		t.Fatal(err)
	}
	restarted.engine = engine
	if action, slot, _, _, _ := dialogOf(t, restarted.say(b, "s1", "roses")); action != "ElicitSlot" || slot != "Count" {
		t.Fatalf("session after restart %s %s", action, slot)
	}
	if lexMust(t, restarted.lex("GET", "/bots/"+b.bot+"/botversions/1/", nil), 200)["botStatus"] != "Available" {
		t.Fatal("version lost")
	}
	// The other Region sees none of it.
	other := func(method, path string, input any) reply {
		return restarted.lexIn("ap-northeast-1", "lexv2-models", method, path, input)
	}
	expect(t, other("POST", h.sessionPath(b, "s1")+"/text", map[string]any{"text": "hi"}), 404, "ResourceNotFoundException")
	expect(t, other("GET", lexPath(b, "intents/"+b.intent+"/"), nil), 404, "ResourceNotFoundException")
	expect(t, other("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 412, "PreconditionFailedException")
	expect(t, other("POST", "/bots/"+b.bot+"/botversions/", map[string]any{}), 400, "ValidationException")
}

func TestLexOldLocaleRowsAndCascadingDeletes(t *testing.T) {
	h := newLexHarness(t)
	created := lexMust(t, h.lex("PUT", "/bots/", map[string]any{"botName": "Old", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false},
		"idleSessionTTLInSeconds": 300}), 202)
	bot := str(created["botId"])
	// A locale exactly as the previous release stored it.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('lexv2-models','us-east-1','botLocale','`+bot+`','en_US','en_US','arn:aws:lex:us-east-1:000000000000:bot/`+bot+`/DRAFT/en_US','{"botId":"`+bot+`","botLocaleStatus":"NotBuilt","botVersion":"DRAFT","creationDateTime":"2026-11-01T00:00:00Z","lastUpdatedDateTime":"2026-11-01T00:00:00Z","localeId":"en_US","nluIntentConfidenceThreshold":0.4}','{}',900,1)`)
	base := "/bots/" + bot + "/botversions/DRAFT/botlocales/en_US/"
	if lexMust(t, h.lex("GET", base, nil), 200)["botLocaleStatus"] != "NotBuilt" {
		t.Fatal("old locale changed")
	}
	intent := str(lexMust(t, h.lex("PUT", base+"intents/", map[string]any{"intentName": "Hello", "sampleUtterances": []any{map[string]any{"utterance": "hello"}}}), 200)["intentId"])
	lexMust(t, h.lex("POST", base, nil), 202)
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", "/bots/"+bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 202)
	alias := str(lexMust(t, h.lex("PUT", "/bots/"+bot+"/botaliases/", map[string]any{"botAliasName": "a", "botVersion": "1", "botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)["botAliasId"])
	f := lexFixture{bot: bot, alias: alias}
	if action, _, state, name, _ := dialogOf(t, h.say(f, "s1", "Hello!")); action != "Close" || state != "ReadyForFulfillment" || name != "Hello" {
		t.Fatalf("intent without slots %s %s %s", action, state, name)
	}
	lexMust(t, h.lex("DELETE", base, nil), 202)
	if h.rows("SELECT count(*) FROM aws_lex_elements")+h.rows("SELECT count(*) FROM aws_lex_builds") != 0 {
		t.Fatal("locale delete left rows")
	}
	_ = intent
	expect(t, h.lex("DELETE", "/bots/"+bot+"/", nil), 412, "PreconditionFailedException")
	expect(t, h.lex("DELETE", "/bots/"+bot+"/?skipResourceInUseCheck=false", nil), 412, "PreconditionFailedException")
	if n := h.rows("SELECT count(*) FROM aws_lex_versions") + h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='botAlias'"); n != 2 {
		t.Fatalf("a refused bot delete changed %d rows", 2-n)
	}
	lexMust(t, h.lex("DELETE", "/bots/"+bot+"/?skipResourceInUseCheck=true", nil), 202)
	for _, table := range []string{"aws_lex_versions", "aws_lex_version_counters", "aws_lex_sessions", "aws_catalog_resources"} {
		if n := h.rows("SELECT count(*) FROM " + table); n != 0 {
			t.Fatalf("%s left %d", table, n)
		}
	}
}

func TestLexDamagedRowsAreReported(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	h.say(b, "s1", "I want flowers")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.SimulatorBuildSubmitted','yesterday') WHERE kind='botLocale'`)
	expect(t, h.lex("GET", lexPath(b, ""), nil), 500, "")
	expect(t, h.lex("POST", lexPath(b, ""), nil), 500, "")
	inject(t, h.db, `UPDATE aws_lex_sessions SET state='{"intent":'`)
	expect(t, h.say(b, "s1", "roses"), 500, "")
	expect(t, h.lex("GET", h.sessionPath(b, "s1"), nil), 500, "")
	inject(t, h.db, `UPDATE aws_lex_versions SET doc='[]'`)
	expect(t, h.say(b, "t1", "roses"), 500, "")
}

func TestLexConcurrentWritesNeverFailInternally(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	var wg sync.WaitGroup
	statuses := make(chan int, 32)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = h.say(b, "shared", "I want flowers")
			case 1:
				r = h.lex("PUT", lexPath(b, "intents/"), map[string]any{"intentName": fmt.Sprintf("C%d", i)})
			default:
				r = h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "1"}}})
			}
			statuses <- r.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status >= 500 {
			t.Fatal("a concurrent write failed internally")
		}
	}
	if n := h.rows("SELECT count(DISTINCT version) FROM aws_lex_versions"); n != 9 {
		t.Fatalf("versions %d", n)
	}
}

func TestLexWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, c := range []struct {
		name         string
		method, path string
		input        map[string]any
		status       int
	}{
		{"recognize", "POST", "/bots/{bot}/botAliases/{alias}/botLocales/en_US/sessions/s1/text", map[string]any{"text": "I want 3 roses"}, 200},
		{"version", "PUT", "/bots/{bot}/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}, 202},
		{"build", "POST", "/bots/{bot}/botversions/DRAFT/botlocales/en_US/", nil, 202},
		{"intent", "PUT", "/bots/{bot}/botversions/DRAFT/botlocales/en_US/intents/", map[string]any{"intentName": "More"}, 200},
		{"delete slot", "DELETE", "/bots/{bot}/botversions/DRAFT/botlocales/en_US/intents/{intent}/slots/{count}/", nil, 204},
		{"delete bot", "DELETE", "/bots/{bot}/?skipResourceInUseCheck=true", nil, 202},
	} {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{lexModels, lexRuntime})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				f := h.lexFlowerBot()
				path := strings.NewReplacer("{bot}", f.bot, "{alias}", f.alias, "{intent}", f.intent, "{count}", f.count).Replace(c.path)
				return func(ctx context.Context) error {
					var body []byte
					if c.input != nil {
						body, _ = json.Marshal(c.input)
					}
					req := httptest.NewRequest(c.method, path, bytes.NewReader(body)).WithContext(ctx)
					sign(req, "lex", "us-east-1")
					recorder := httptest.NewRecorder()
					engine.ServeHTTP(recorder, req)
					if recorder.Code != c.status {
						return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
					}
					return nil
				}
			})
		})
	}
}

func TestLexUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newLexHarness(t)
	for _, c := range []struct{ method, path string }{
		{"PUT", "/bots/ABCDEFGHIJ/botversions/DRAFT/botlocales/en_US/customvocabulary/DEFAULT/batchcreate"},
		{"POST", "/builtins/locales/en_US/intents/"},
		{"PUT", "/exports/"},
		{"POST", "/policy/ABCDEFGHIJ/"},
	} {
		expect(t, h.lex(c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestLexListsSortFilterAndPage(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	intents := lexPath(b, "intents/")
	for _, name := range []string{"Beta", "Alpha", "Gamma", "orderflowers"} {
		h.now = h.now.Add(time.Millisecond)
		lexMust(t, h.lex("PUT", intents, map[string]any{"intentName": name}), 200)
	}
	names := func(input map[string]any) ([]string, string) {
		body := lexMust(t, h.lex("POST", intents, input), 200)
		var out []string
		for _, item := range body["intentSummaries"].([]any) {
			out = append(out, str(item.(map[string]any)["intentName"]))
		}
		return out, str(body["nextToken"])
	}
	got, _ := names(map[string]any{"sortBy": map[string]any{"attribute": "IntentName", "order": "Ascending"}})
	if strings.Join(got, ",") != "Alpha,Beta,FallbackIntent,Gamma,OrderFlowers,orderflowers" {
		t.Fatalf("ascending %v", got)
	}
	got, _ = names(map[string]any{"sortBy": map[string]any{"attribute": "IntentName", "order": "Descending"}})
	if got[0] != "orderflowers" || got[5] != "Alpha" {
		t.Fatalf("descending %v", got)
	}
	got, _ = names(map[string]any{"sortBy": map[string]any{"attribute": "LastUpdatedDateTime", "order": "Descending"}})
	if got[0] != "orderflowers" {
		t.Fatalf("by update %v", got)
	}
	got, _ = names(map[string]any{"filters": []any{map[string]any{"name": "IntentName", "values": []any{"Gamma"}, "operator": "EQ"}}})
	if strings.Join(got, ",") != "Gamma" {
		t.Fatalf("EQ %v", got)
	}
	got, _ = names(map[string]any{"filters": []any{map[string]any{"name": "IntentName", "values": []any{"lowers"}, "operator": "CO"}}})
	if strings.Join(got, ",") != "OrderFlowers,orderflowers" {
		t.Fatalf("CO %v", got)
	}
	seen := []string{}
	token := ""
	for pages := 1; ; pages++ {
		input := map[string]any{"maxResults": 2, "sortBy": map[string]any{"attribute": "IntentName", "order": "Ascending"}}
		if token != "" {
			input["nextToken"] = token
		}
		var page []string
		page, token = names(input)
		seen = append(seen, page...)
		if token == "" {
			if pages != 3 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
	}
	if len(seen) != 6 {
		t.Fatalf("paged %v", seen)
	}
	_, next := names(map[string]any{"maxResults": 2})
	// A token is bound to the request that issued it.
	expect(t, h.lex("POST", intents, map[string]any{"maxResults": 2, "nextToken": next, "sortBy": map[string]any{"attribute": "IntentName", "order": "Ascending"}}), 400, "ValidationException")
	expect(t, h.lex("POST", intents, map[string]any{"nextToken": next[:31] + "x"}), 400, "ValidationException")
	types := lexMust(t, h.lex("POST", lexPath(b, "slottypes/"), map[string]any{"filters": []any{map[string]any{"name": "SlotTypeName", "values": []any{"Flower"}, "operator": "CO"}}}), 200)
	if len(types["slotTypeSummaries"].([]any)) != 1 {
		t.Fatalf("slot types %v", types)
	}
	// The list operations model no ResourceNotFoundException: a missing parent is a ValidationException.
	expect(t, h.lex("POST", lexPath(b, "intents/abcdefghij/slots/"), map[string]any{}), 400, "ValidationException")
	expect(t, h.lex("POST", "/bots/"+b.bot+"/botversions/DRAFT/botlocales/fr_FR/intents/", map[string]any{}), 400, "ValidationException")
	// OriginalValue returns the words the user said.
	lexMust(t, h.lex("PUT", lexPath(b, "slottypes/"+b.slotType+"/"), map[string]any{"slotTypeName": "FlowerTypes",
		"slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "roses"}, "synonyms": []any{map[string]any{"value": "red roses"}}}}}), 202)
	lexMust(t, h.lex("POST", lexPath(b, ""), nil), 202)
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 202)
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/"+b.alias+"/", map[string]any{"botAliasName": "live", "botVersion": "2",
		"botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)
	r := h.say(b, "o1", "I want 2 red roses")
	value := r.body["sessionState"].(map[string]any)["intent"].(map[string]any)["slots"].(map[string]any)["FlowerType"].(map[string]any)["value"].(map[string]any)
	if value["interpretedValue"] != "red roses" || value["resolvedValues"].([]any)[0] != "roses" {
		t.Fatalf("original value %v", value)
	}
}

func TestLexOptionalSlotsOrderAndBacktracking(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	slots := lexPath(b, "intents/"+b.intent+"/slots/")
	// Two optional slots outside slotPriorities are never elicited and sort after the ranked ones.
	for _, name := range []string{"Note", "Wrap"} {
		lexMust(t, h.lex("PUT", slots, map[string]any{"slotName": name, "slotTypeId": lexNumberType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}), 200)
	}
	// A required slot outside slotPriorities is elicited after the ranked ones.
	lexMust(t, h.lex("PUT", slots, map[string]any{"slotName": "Vase", "slotTypeId": b.slotType,
		"valueElicitationSetting": map[string]any{"slotConstraint": "Required", "promptSpecification": plain("Which vase?")}}), 200)
	lexMust(t, h.lex("POST", lexPath(b, ""), nil), 202)
	h.now = h.now.Add(lexTransition())
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"en_US": map[string]any{"sourceBotVersion": "DRAFT"}}}), 202)
	lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/"+b.alias+"/", map[string]any{"botAliasName": "live", "botVersion": "2",
		"botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)
	dialogOf(t, h.say(b, "o1", "I want flowers"))
	dialogOf(t, h.say(b, "o1", "roses"))
	if action, slot, _, _, msg := dialogOf(t, h.say(b, "o1", "2")); action != "ElicitSlot" || slot != "Vase" || msg != "Which vase?" {
		t.Fatalf("unranked required slot %s %s %q", action, slot, msg)
	}
	if action, _, state, _, _ := dialogOf(t, h.say(b, "o1", "tulips")); action != "Close" || state != "ReadyForFulfillment" {
		t.Fatalf("optional slots elicited: %s %s", action, state)
	}
	// "12" fills Count but "daisies" is no flower, and "12 daisies" is no number: no match.
	if _, _, _, intent, _ := dialogOf(t, h.say(b, "o2", "I want 12 daisies")); intent != lexFallbackName {
		t.Fatalf("backtracking matched %s", intent)
	}
	// Numbered versions are written in plain digits.
	expect(t, h.lex("GET", "/bots/"+b.bot+"/botversions/01/", nil), 404, "ResourceNotFoundException")
	expect(t, h.lex("DELETE", "/bots/"+b.bot+"/botversions/01/", nil), 400, "ValidationException")
	expect(t, h.lex("PUT", "/bots/"+b.bot+"/botversions/", map[string]any{"botVersionLocaleSpecification": map[string]any{"de_DE": map[string]any{"sourceBotVersion": "DRAFT"}}}), 412, "PreconditionFailedException")
	// Refusals of updates and of control characters.
	expect(t, h.lex("PUT", lexPath(b, "intents/abcdefghij/"), map[string]any{"intentName": "Missing"}), 412, "PreconditionFailedException")
	expect(t, h.lex("GET", lexPath(b, "intents/abcdefghij/slots/"+b.count+"/"), nil), 404, "ResourceNotFoundException")
	for _, c := range []struct {
		path  string
		input map[string]any
	}{
		{lexPath(b, "intents/"), map[string]any{"intentName": "X", "sampleUtterances": []any{map[string]any{"utterance": "a\x07b"}}}},
		{lexPath(b, "intents/"), map[string]any{"intentName": "X", "intentClosingSetting": map[string]any{"closingResponse": map[string]any{"messageGroups": []any{map[string]any{"message": map[string]any{}}}}}}},
		{lexPath(b, "intents/"), map[string]any{"intentName": "X", "intentClosingSetting": map[string]any{"closingResponse": map[string]any{"messageGroups": plainResponse("a")["messageGroups"], "extra": true}}}},
		{lexPath(b, "slottypes/"), map[string]any{"slotTypeName": "X", "description": "a\x07b", "slotTypeValues": []any{map[string]any{"sampleValue": map[string]any{"value": "a"}}}}},
		{slots, map[string]any{"slotName": "X", "description": "a\x07b", "slotTypeId": lexNumberType, "valueElicitationSetting": map[string]any{"slotConstraint": "Optional"}}},
		{slots, map[string]any{"slotName": "X", "slotTypeId": lexNumberType, "valueElicitationSetting": map[string]any{"slotConstraint": "Required",
			"promptSpecification": map[string]any{"messageGroups": plain("a")["messageGroups"], "maxRetries": 1, "promptAttemptsSpecification": map[string]any{}}}}},
		{"/bots/" + b.bot + "/botaliases/", map[string]any{"botAliasName": "x", "description": "a\x07b"}},
		{"/bots/" + b.bot + "/botaliases/" + b.alias + "/", map[string]any{"botAliasName": "live", "conversationLogSettings": map[string]any{}}},
	} {
		expect(t, h.lex("PUT", c.path, c.input), 400, "ValidationException")
	}
	// Deleting a slot that is not in slotPriorities leaves them unchanged.
	note := lexMust(t, h.lex("POST", slots, map[string]any{"filters": []any{map[string]any{"name": "SlotName", "values": []any{"Note"}, "operator": "EQ"}}}), 200)["slotSummaries"].([]any)
	lexMust(t, h.lex("DELETE", slots+str(note[0].(map[string]any)["slotId"])+"/", nil), 204)
	if len(lexMust(t, h.lex("GET", lexPath(b, "intents/"+b.intent+"/"), nil), 200)["slotPriorities"].([]any)) != 2 {
		t.Fatal("priorities changed")
	}
}

// Every further action the service authorization reference lists for an
// operation is checked; a caller denied one of them changes nothing.
func TestLexDependentActionsAreCheckedBeforeChange(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	botARN := "arn:aws:lex:us-east-1:000000000000:bot/" + b.bot
	aliasARN := "arn:aws:lex:us-east-1:000000000000:bot-alias/" + b.bot + "/" + b.alias
	state := "SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_lex_elements)+(SELECT count(*) FROM aws_lex_versions)+(SELECT count(*) FROM aws_lex_builds)"
	before := h.rows(state)
	deleteBot := "/bots/" + b.bot + "/?skipResourceInUseCheck=true"
	bot := map[string]any{"botName": "Flowers", "roleArn": "arn:aws:iam::000000000000:role/lex", "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300}
	type call struct{ deny, method, path string }
	cases := []call{
		{"lex:DeleteBotAlias " + aliasARN, "DELETE", deleteBot},
		{"lex:DeleteResourcePolicy " + aliasARN, "DELETE", "/bots/" + b.bot + "/botaliases/" + b.alias + "/"},
		{"lex:DescribeBotVersion " + botARN, "GET", "/bots/" + b.bot + "/"},
		{"lex:DescribeBotAlias " + aliasARN, "GET", "/bots/" + b.bot + "/"},
		{"lex:DescribeBotAlias " + aliasARN, "GET", "/bots/" + b.bot + "/botversions/1/"},
		{"lex:DescribeBotVersion " + botARN, "PUT", "/bots/" + b.bot + "/"},
		{"lex:DescribeBotAlias " + aliasARN, "PUT", "/bots/" + b.bot + "/"},
		{"lex:DescribeBotVersion", "PUT", "/bots/"},
	}
	for _, action := range []string{"DeleteBotChannel", "DeleteBotLocale", "DeleteBotVersion", "DeleteCustomVocabulary", "DeleteIntent", "DeleteResourcePolicy", "DeleteSlot", "DeleteSlotType"} {
		cases = append(cases, call{"lex:" + action + " " + botARN, "DELETE", deleteBot})
	}
	for _, action := range []string{"DeleteCustomVocabulary", "DeleteIntent", "DeleteSlot", "DeleteSlotType"} {
		cases = append(cases, call{"lex:" + action + " " + botARN, "DELETE", lexPath(b, "")})
	}
	for _, c := range cases {
		h.policy.deny = map[string]bool{c.deny: true}
		var input map[string]any
		if c.method == "PUT" {
			input = bot
		}
		expect(t, h.lex(c.method, c.path, input), 403, "AccessDeniedException")
		if after := h.rows(state); after != before {
			t.Fatalf("denied %s for %s %s changed state", c.deny, c.method, c.path)
		}
	}
	h.policy.deny = map[string]bool{}
	// DescribeBot checks its own action, the version action and the alias action on every alias.
	h.policy.calls = nil
	lexMust(t, h.lex("GET", "/bots/"+b.bot+"/", nil), 200)
	if fmt.Sprint(h.policy.calls) != "[simulator-admin lex:DescribeBot "+botARN+" simulator-admin lex:DescribeBotVersion "+botARN+" simulator-admin lex:DescribeBotAlias "+aliasARN+"]" {
		t.Fatalf("DescribeBot authorized as %v", h.policy.calls)
	}
	lexMust(t, h.lex("DELETE", deleteBot, nil), 202)
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources"); n != 0 {
		t.Fatalf("bot delete left %d rows", n)
	}
}

// An alias created after DeleteBot authorized lex:DeleteBotAlias on the bot's
// aliases is not deleted without its own check.
func TestLexDeleteBotRefusesAliasesItDidNotAuthorize(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	added := false
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "lex:DeleteBotAlias" && !added {
			added = true
			lexMust(t, h.lex("PUT", "/bots/"+b.bot+"/botaliases/", map[string]any{"botAliasName": "late"}), 202)
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, h.lex("DELETE", "/bots/"+b.bot+"/?skipResourceInUseCheck=true", nil), 409, "ConflictException")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='botAlias'"); n != 2 {
		t.Fatalf("aliases %d", n)
	}
	lexMust(t, h.lex("DELETE", "/bots/"+b.bot+"/?skipResourceInUseCheck=true", nil), 202)
}

// skipResourceInUseCheck deletes a slot type its slots still use; the locale
// then fails to build until the slots change.
func TestLexDeleteSlotTypeInUseNeedsSkipAndFailsTheBuild(t *testing.T) {
	h := newLexHarness(t)
	b := h.lexFlowerBot()
	path := lexPath(b, "slottypes/"+b.slotType+"/")
	expect(t, h.lex("DELETE", path, nil), 412, "PreconditionFailedException")
	expect(t, h.lex("DELETE", path+"?skipResourceInUseCheck=false", nil), 412, "PreconditionFailedException")
	lexMust(t, h.lex("DELETE", path+"?skipResourceInUseCheck=true", nil), 204)
	if h.rows("SELECT count(*) FROM aws_lex_elements WHERE kind='slotType'") != 0 || h.rows("SELECT count(*) FROM aws_lex_elements WHERE kind='slot'") != 2 {
		t.Fatal("skip did not delete only the slot type")
	}
	lexMust(t, h.lex("POST", lexPath(b, ""), nil), 202)
	h.now = h.now.Add(lexTransition())
	locale := lexMust(t, h.lex("GET", lexPath(b, ""), nil), 200)
	reasons, _ := locale["failureReasons"].([]any)
	if locale["botLocaleStatus"] != "Failed" || len(reasons) != 1 || !strings.Contains(fmt.Sprint(reasons[0]), "no longer exists") {
		t.Fatalf("build after slot type delete %v", locale)
	}
}
