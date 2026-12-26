package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	eiRole    = "arn:aws:iam::000000000000:role/inference"
	eiUnknown = "0000000000000000000"
)

type eiCall func(method, path string, input any) reply

func eiHarness(t *testing.T) (*harness, eiCall) {
	h := newHarness(t, elementalInference)
	return h, func(method, path string, input any) reply {
		t.Helper()
		if members, ok := input.(map[string]any); ok && members == nil {
			input = nil
		}
		return h.rest(eiModel, method, "/v1/"+path, input)
	}
}

// made sends a create request and returns the ID of the new resource.
func (call eiCall) made(t *testing.T, path string, input any) string {
	t.Helper()
	r := call("POST", path, input)
	if r.status/100 != 2 {
		t.Fatalf("%s: %d %s", path, r.status, r.raw)
	}
	return str(r.body["id"])
}

func (call eiCall) refuses(t *testing.T, method, path string, status int, code string, inputs ...map[string]any) {
	t.Helper()
	for i, input := range inputs {
		if r := call(method, path, input); r.status != status || r.code() != code {
			t.Errorf("%s %s input %d: want %d %s, got %d %s", method, path, i, status, code, r.status, r.raw)
		}
	}
}

// has compares members of a GET answer, given as path and value in turn.
func (call eiCall) has(t *testing.T, path string, want ...any) {
	t.Helper()
	r := call("GET", path, nil)
	expect(t, r, 200, "")
	for i := 0; i < len(want); i += 2 {
		if got := lookupPath(r.body, want[i].(string)); fmt.Sprint(got) != fmt.Sprint(want[i+1]) {
			t.Errorf("%s: %s is %v, want %v", path, want[i], got, want[i+1])
		}
	}
}

func eiOutput(name, status, kind string, settings map[string]any) map[string]any {
	return map[string]any{"name": name, "status": status, "outputConfig": map[string]any{kind: settings}}
}

func eiCrop(name string) map[string]any {
	return eiOutput(name, "ENABLED", "cropping", map[string]any{})
}

func eiFeed(outputs ...map[string]any) map[string]any {
	return map[string]any{"name": "feed", "accessRoleArn": eiRole, "outputs": outputs}
}

func (h *harness) eiRows(kind string) (n int) {
	h.t.Helper()
	if err := h.engine.store.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind=?", kind).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestElementalInferenceDictionaryEntries(t *testing.T) {
	h, call := eiHarness(t)
	entry := func(content, sound string) string {
		return fmt.Sprintf(`[{"content":%q,"sounds_like":[%q]}]`, content, sound)
	}
	// The longest text, with characters that take the most room in a row.
	long := entry("<", "a")
	long = strings.Replace(long, "<", strings.Repeat("<\U00020000", (40960-len(long)+1)/2), 1)
	created := call("POST", "dictionary", map[string]any{"name": "terms", "language": "eng", "entries": long, "tags": map[string]any{"team": "a"}})
	expect(t, created, 202, "")
	if created.body["status"] != "CREATING" || fmt.Sprint(created.body["references"]) != "[]" {
		t.Fatalf("created %s", created.raw)
	}
	path := "dictionary/" + str(created.body["id"])
	call.has(t, path, "status", "AVAILABLE", "tags.team", "a", "entries", nil)
	call.has(t, path+"/entries/export", "entries", long)

	create := func(language, entries string) map[string]any {
		return map[string]any{"name": "x", "language": language, "entries": entries}
	}
	call.refuses(t, "POST", "dictionary", 400, "ValidationException", create("eng", `{"content":"a"}`), create("eng", "null"), create("eng", `[{"sounds_like":["a"]}]`),
		create("eng", entry(" ", "a")), create("eng", entry("a", " ")), create("eng", entry("a", "д")), create("ara", entry("a", "b")), create("eng", long+" "))
	expect(t, call("POST", "dictionary", create("ara", entry("Kubernetes", "كوبر"))), 202, "")
	expect(t, call("POST", "dictionary", create("fra", entry("Kubernetes", "kou-bér, nète"))), 202, "")

	// A new language must fit the entries that stay, and new entries replace all.
	call.refuses(t, "PATCH", path, 400, "ValidationException", map[string]any{"language": "ara"})
	expect(t, call("PATCH", path, map[string]any{"name": "terms-2", "language": "ara", "entries": entry("b", "ب")}), 200, "")
	call.has(t, path+"/entries/export", "entries", entry("b", "ب"))
	expect(t, call("PATCH", path, map[string]any{"entries": ""}), 200, "")
	call.has(t, path+"/entries/export", "entries", "")
	call.has(t, path, "name", "terms-2", "language", "ara")

	for h.eiRows("dictionary") < 10 {
		call.made(t, "dictionary", create("eng", "[]"))
	}
	call.refuses(t, "POST", "dictionary", 402, "ServiceQuotaExceededException", create("eng", "[]"))
	for _, item := range call("GET", "dictionaries", nil).body["dictionaries"].([]any) {
		deleted := call("DELETE", "dictionary/"+str(item.(map[string]any)["id"]), nil)
		if expect(t, deleted, 202, ""); deleted.body["status"] != "DELETING" {
			t.Fatalf("deleted %s", deleted.raw)
		}
	}
	if left := h.eiRows("dictionary") + h.eiRows("dictionaryEntries"); left != 0 {
		t.Fatalf("%d rows are left", left)
	}
}

func eiQuestions(n int, option string) map[string]any {
	options := make([]any, n)
	for i := range options {
		options[i] = map[string]any{"name": fmt.Sprintf("o%d", i), "text": fmt.Sprint(i)}
	}
	perOption := map[string]any{"name": "teams", "question": "Is this team on screen?", "options": options}
	return map[string]any{"name": "set", "yesNo": []any{map[string]any{"name": "goal", "question": "Is there a goal?"}}, "yesNoPerOption": []any{perOption},
		"chooseOne": []any{map[string]any{"name": "mood", "question": "Which mood?", "options": []any{map[string]any{"name": "calm", "text": option}, map[string]any{"name": "loud", "text": "Loud"}}}}}
}

func TestElementalInferenceQuestionSetVersions(t *testing.T) {
	h, call := eiHarness(t)
	change := func(edit func(map[string]any)) map[string]any {
		set := eiQuestions(2, "Calm")
		edit(set)
		return set
	}
	question := func(name, text string) []any { return []any{map[string]any{"name": name, "question": text}} }
	many := func(options int) func(map[string]any) {
		return func(set map[string]any) {
			set["yesNoPerOption"] = append(eiQuestions(50, "")["yesNoPerOption"].([]any), map[string]any{"name": "more", "question": "And?", "options": lookupPath(eiQuestions(options, ""), "yesNoPerOption").([]any)[0].(map[string]any)["options"]})
		}
	}
	call.refuses(t, "POST", "question-set", 400, "ValidationException", map[string]any{"name": "none", "yesNo": []any{}},
		change(func(set map[string]any) { set["yesNo"] = question("mood", "Twice?") }), change(func(set map[string]any) { set["yesNo"] = question("long", strings.Repeat("é", 129)) }),
		eiQuestions(2, "LOUD"), eiQuestions(2, strings.Repeat("é", 9)), change(many(49)))
	call.made(t, "question-set", change(many(48)))
	call.made(t, "question-set", change(func(set map[string]any) { set["yesNo"] = question("long", strings.Repeat("é", 128)) }))

	created := call("POST", "question-set", eiQuestions(2, "Calm"))
	expect(t, created, 200, "")
	path := "question-set/" + str(created.body["id"])
	first := created.body["sha256"]
	if created.body["version"] != "DRAFT" || created.body["latestVersion"] != nil {
		t.Fatalf("created %s", created.raw)
	}
	publish := func(input map[string]any) string {
		t.Helper()
		h.now = h.now.Add(time.Minute)
		r := call("POST", path+"/versions", input)
		expect(t, r, 200, "")
		return fmt.Sprint(r.body["version"], r.body["latestVersion"], " ", r.body["description"])
	}
	// The same questions give the same version, and a digest of another draft none.
	if got := publish(map[string]any{"sha256": first, "description": "one"}) + "," + publish(map[string]any{"description": "two"}); got != "11 one,11 one" {
		t.Fatalf("published %s", got)
	}
	expect(t, call("PATCH", path, map[string]any{"chooseOne": []any{}}), 200, "")
	call.has(t, path, "chooseOne", nil, "yesNo", created.body["yesNo"], "latestVersion", "1")
	call.refuses(t, "POST", path+"/versions", 409, "ConflictException", map[string]any{"sha256": first})
	call.refuses(t, "PATCH", path, 400, "ValidationException", map[string]any{"yesNo": question("teams", "Twice?")})
	if got := publish(nil); got != "22 <nil>" {
		t.Fatalf("second version %s", got)
	}
	call.has(t, path+"?questionSetVersion=1", "version", "1", "sha256", first, "chooseOne", created.body["chooseOne"], "latestVersion", "2")
	call.refuses(t, "GET", path+"?questionSetVersion=3", 404, "ResourceNotFoundException", nil)

	// A deleted number does not return, and the time of the draft is that of its change.
	expect(t, call("DELETE", path+"/versions/2", nil), 200, "")
	expect(t, call("DELETE", path+"/versions/2", nil), 404, "ResourceNotFoundException")
	if got := publish(nil); got != "33 <nil>" {
		t.Fatalf("version after a deletion %s", got)
	}
	listed, times, query := "", map[string]bool{}, "?maxResults=1"
	for query != "" {
		page := call("GET", path+"/versions"+query, nil)
		expect(t, page, 200, "")
		for _, item := range page.body["versions"].([]any) {
			version := item.(map[string]any)
			listed += str(version["version"]) + " "
			times[fmt.Sprint(version["lastModifiedAt"])] = true
		}
		query = ""
		if next := str(page.body["nextToken"]); next != "" {
			query = "?maxResults=1&nextToken=" + next
		}
	}
	if listed != "DRAFT 3 1 " || len(times) != 3 {
		t.Fatalf("versions %s at %v", listed, times)
	}
	if _, err := h.engine.store.db.Exec("WITH RECURSIVE n(i) AS (SELECT 100 UNION ALL SELECT i+1 FROM n WHERE i<195) INSERT INTO aws_catalog_resources(" + columns + ") SELECT service,region,kind,parent,i,i,arn||'/'||i,document,tags,seq+i,1 FROM aws_catalog_resources, n WHERE id='1' AND kind='questionSetVersion'"); err != nil {
		t.Fatal(err)
	}
	expect(t, call("PATCH", path, map[string]any{"name": "renamed"}), 200, "")
	call.refuses(t, "POST", path+"/versions", 402, "ServiceQuotaExceededException", nil)
	expect(t, call("DELETE", path, nil), 200, "")
	if h.eiRows("questionSetVersion") != 0 {
		t.Fatal("versions stay after their question set")
	}
}

func eiFunction(request string, more ...any) map[string]any {
	out := map[string]any{"name": "function", "target": map[string]any{"bedrock": map[string]any{"api": "INVOKE_MODEL", "model": "example.model-v1"}}, "requestExpression": request}
	for i := 0; i < len(more); i += 2 {
		out[more[i].(string)] = more[i+1]
	}
	return out
}

func TestElementalInferenceFunctionContext(t *testing.T) {
	_, call := eiHarness(t)
	passthrough := map[string]any{"passthrough": map[string]any{}}
	for expression, want := range map[string]string{
		`{"a": media.frames.{"data": $}, "b": media.transcript}`: "[FRAMES SUBTITLES]", "$$.media . `contextual`.shot": "[CONTEXTUAL_METADATA]", `media.clip.events[0]`: "[CLIP_METADATA]",
		`"media.frames" & 'it\'s media.clip' /* media.transcript */`: "[]", `other.media.frames`: "[]", `media.framesize`: "[]",
		`$match(x, /[/"]media.clip/) ? 4 / 2 : media.frames`: "[FRAMES]",
	} {
		r := call("POST", "function", eiFunction(expression))
		if expect(t, r, 202, ""); fmt.Sprint(r.body["contextTypes"]) != want || r.body["eventBridgeDelivery"] != "DISABLED" {
			t.Errorf("%s: %s", expression, r.raw)
		}
	}
	call.refuses(t, "POST", "function", 400, "ValidationException", eiFunction(`[media.transcript, media.clip]`), eiFunction(`media.frames`, "target", passthrough),
		eiFunction(`{"a": 1`), eiFunction(`(1]`), eiFunction(`"a`), eiFunction(`1 /* a`), eiFunction("`a"), eiFunction(`1`, "responseExpression", `)`), eiFunction(`1`, "eventBridgeDelivery", "ENABLED"))
	expect(t, call("POST", "function", eiFunction(`1`, "eventBridgeDelivery", "ENABLED", "target", passthrough)), 202, "")

	made := call("POST", "function", eiFunction(`media.frames`, "responseExpression", `$`))
	path, arn := "function/"+str(made.body["id"]), made.body["arn"]
	expect(t, call("PATCH", path, map[string]any{"responseExpression": "", "requestExpression": "media.transcript"}), 200, "")
	call.has(t, path, "responseExpression", nil, "contextTypes", "[SUBTITLES]", "name", "function")
	expect(t, call("PATCH", path, map[string]any{"responseExpression": "$", "requestExpression": "media.frames"}), 200, "")

	feed := call.made(t, "feed", eiFeed(eiCrop("crop"), eiOutput("ask", "DISABLED", "function", map[string]any{"functionArn": arn, "trigger": map[string]any{"perShot": map[string]any{}}})))
	call.has(t, path, "status", "REFERENCED", "references", "["+feed+"]")
	call.refuses(t, "PATCH", path, 400, "ValidationException", map[string]any{"name": "new"}, map[string]any{"target": map[string]any{"bedrock": map[string]any{"api": "INVOKE_MODEL", "model": "example.other"}}},
		map[string]any{"requestExpression": "media.clip"}, map[string]any{"eventBridgeDelivery": "ENABLED"})
	expect(t, call("PATCH", path, map[string]any{"requestExpression": "[media.frames]", "description": "same input"}), 200, "")
	call.refuses(t, "DELETE", path, 409, "ConflictException", nil)
	expect(t, call("DELETE", "feed/"+feed, nil), 202, "")
	expect(t, call("DELETE", path, nil), 202, "")
}

func TestElementalInferenceFeedOutputs(t *testing.T) {
	_, call := eiHarness(t)
	function := func(request string, more ...any) any {
		return call("POST", "function", eiFunction(request, more...)).body["arn"]
	}
	ask := func(arn any, trigger string, from ...string) map[string]any {
		settings := map[string]any{"functionArn": arn, "trigger": map[string]any{trigger: map[string]any{}}}
		if trigger == "fixedInterval" {
			settings["trigger"] = map[string]any{trigger: map[string]any{"intervalSeconds": 3}}
		}
		for i := 0; i < len(from); i += 2 {
			settings[from[i]] = map[string]any{"outputName": from[i+1]}
		}
		return eiOutput("ask", "ENABLED", "function", settings)
	}
	set := call.made(t, "question-set", eiQuestions(1, "Calm"))
	expect(t, call("POST", "question-set/"+set+"/versions", nil), 200, "")
	dictionary := call.made(t, "dictionary", map[string]any{"name": "terms", "language": "eng"})
	metadata := func(analysis, level, version string) map[string]any {
		return eiOutput("shots", "ENABLED", "contextualMetadata", map[string]any{"extendedAnalysis": analysis, "customQuestions": map[string]any{level: map[string]any{"questionSetId": set, "version": version}}})
	}
	subtitles := func(more ...any) map[string]any {
		settings := map[string]any{"language": "eng-gb"}
		for i := 0; i < len(more); i += 2 {
			settings[more[i].(string)] = more[i+1]
		}
		return eiOutput("words", "ENABLED", "subtitling", settings)
	}
	images := func(first, second, image string) map[string]any {
		group := func(name string, uris ...any) any { return map[string]any{"name": name, "templateUris": uris} }
		return eiOutput("crop", "ENABLED", "cropping", map[string]any{"templateGroups": []any{group(first, "s3://bucket/a.png"), group(second, image)}})
	}
	clips := eiOutput("clips", "ENABLED", "clipping", map[string]any{})
	off := func(output map[string]any) map[string]any {
		out := ibClone(output)
		out["status"] = "DISABLED"
		return out
	}
	frames, words, scenes, game := function("media.frames"), function("media.transcript"), function("media.contextual"), function("media.clip")
	event, plain := function("1", "eventBridgeDelivery", "ENABLED", "responseExpression", "$"), function("1", "target", map[string]any{"passthrough": map[string]any{}})
	roleless := func(outputs ...map[string]any) map[string]any {
		feed := eiFeed(outputs...)
		delete(feed, "accessRoleArn")
		return feed
	}
	call.refuses(t, "POST", "feed", 400, "ValidationException", eiFeed([]map[string]any{}...), eiFeed(eiCrop("a"), eiCrop("a")),
		eiFeed(clips, eiOutput("more", "DISABLED", "clipping", map[string]any{})), eiFeed(eiOutput("clips", "ENABLED", "clipping", map[string]any{"dataSourceConfiguration": map[string]any{"fixtureId": "x"}})),
		eiFeed(subtitles("dictionary", eiUnknown)), eiFeed(subtitles("dictionary", dictionary, "language", "fra")), eiFeed(subtitles("language", "deu", "profanityFilter", "DROP")),
		eiFeed(subtitles("aspectRatio", map[string]any{"width": 4, "height": 3})), roleless(images("a", "b", "s3://bucket/b.png")), eiFeed(images("a", "a", "s3://bucket/b.png")), eiFeed(images("a", "b", "s3://bucket/a.png")),
		eiFeed(metadata("ENABLED", "shot", "1")), eiFeed(metadata("DISABLED", "shot", "2")), eiFeed(eiOutput("shots", "ENABLED", "contextualMetadata", map[string]any{"extendedAnalysis": "DISABLED", "customQuestions": map[string]any{}})),
		eiFeed(ask(frames, "perShot")), eiFeed(off(eiCrop("crop")), ask(frames, "perShot")), roleless(eiCrop("crop"), ask(frames, "perShot")),
		eiFeed(eiCrop("crop"), ask(strings.Replace(str(frames), "us-east-1", "us-west-2", 1), "perShot")), eiFeed(eiCrop("crop"), ask("function/"+eiUnknown, "perShot")),
		eiFeed(subtitles(), ask(words, "fixedInterval")), eiFeed(subtitles(), ask(words, "perShot", "subtitlingSettings", "words")), eiFeed(eiCrop("words"), ask(words, "fixedInterval", "subtitlingSettings", "words")),
		eiFeed(eiCrop("crop"), off(subtitles()), ask(words, "fixedInterval", "subtitlingSettings", "words")), eiFeed(clips, ask(scenes, "fixedInterval", "contextualMetadataSettings", "clips")),
		eiFeed(eiCrop("crop"), ask(frames, "perScene")), eiFeed(clips, ask(frames, "perClip")), eiFeed(clips, ask(game, "perShot", "clippingSettings", "clips")), eiFeed(eiCrop("crop"), ask(event, "fixedInterval")))
	for _, feed := range []map[string]any{roleless(subtitles("dictionary", dictionary, "profanityFilter", "CENSOR", "aspectRatio", map[string]any{"width": 9, "height": 16})), eiFeed(images("a", "b", "s3://bucket/b.png")),
		eiFeed(metadata("DISABLED", "scene", "DRAFT"), ask(scenes, "perScene", "contextualMetadataSettings", "shots")), eiFeed(eiCrop("crop"), off(subtitles()), off(ask(words, "fixedInterval", "subtitlingSettings", "words"))),
		eiFeed(clips, ask(game, "perClip", "clippingSettings", "clips")), roleless(eiCrop("crop"), ask(plain, "fixedInterval"))} {
		id := call.made(t, "feed", feed)
		call.has(t, "feed/"+id, "status", "AVAILABLE", "dataEndpoints", "[https://"+id+".data.elemental-inference.us-east-1.invalid]")
		expect(t, call("DELETE", "feed/"+id, nil), 202, "")
	}

	// 30 outputs, 5 of them enabled, 2 of those functions.
	outputs := func(total, enabled, functions int) map[string]any {
		var out []map[string]any
		for i := range total {
			output := eiCrop(fmt.Sprintf("o%d", i))
			if i < functions {
				output["outputConfig"] = ask(frames, "perShot")["outputConfig"]
			}
			if i >= enabled {
				output["status"] = "DISABLED"
			}
			out = append(out, output)
		}
		return eiFeed(out...)
	}
	call.made(t, "feed", outputs(30, 5, 2))
	call.refuses(t, "POST", "feed", 402, "ServiceQuotaExceededException", outputs(31, 5, 0), outputs(6, 6, 0), outputs(4, 4, 3))

	// What a feed refers to stays until no output names it.
	id := call.made(t, "feed", eiFeed(metadata("DISABLED", "shot", "1"), subtitles("dictionary", dictionary)))
	version := "question-set/" + set + "/versions/1"
	for _, path := range []string{version, "question-set/" + set, "dictionary/" + dictionary} {
		call.refuses(t, "DELETE", path, 409, "ConflictException", nil)
	}
	call.refuses(t, "PATCH", "dictionary/"+dictionary, 400, "ValidationException", map[string]any{"language": "fra"})
	expect(t, call("PUT", "feed/"+id, eiFeed(metadata("DISABLED", "shot", "DRAFT"), subtitles())), 200, "")
	expect(t, call("DELETE", version, nil), 200, "")
	expect(t, call("DELETE", "dictionary/"+dictionary, nil), 202, "")
	call.has(t, "question-set/"+set, "references", "["+id+"]")
	call.refuses(t, "DELETE", "question-set/"+set, 409, "ConflictException", nil)
	expect(t, call("DELETE", "feed/"+id, nil), 202, "")
	expect(t, call("DELETE", "question-set/"+set, nil), 200, "")
}

func TestElementalInferenceFeedAssociation(t *testing.T) {
	h, call := eiHarness(t)
	associate := func(resource string, dry bool, outputs ...map[string]any) map[string]any {
		return map[string]any{"associatedResourceName": resource, "dryRun": dry, "outputs": append([]map[string]any{}, outputs...)}
	}
	var feeds []string
	for range 3 {
		feeds = append(feeds, "feed/"+call.made(t, "feed", eiFeed(eiCrop("crop"))))
	}
	path, clips := feeds[0], eiOutput("clips", "ENABLED", "clipping", map[string]any{})
	before := call("GET", path, nil).raw
	expect(t, call("POST", path+"/associate", associate("channel", true, clips)), 200, "")
	if after := call("GET", path, nil).raw; after != before {
		t.Fatalf("a dry run changed %s to %s", before, after)
	}
	call.refuses(t, "POST", path+"/associate", 400, "ValidationException", associate("arn:aws:medialive:us-east-1:000000000000:channel:1", false))
	call.refuses(t, "POST", path+"/associate", 409, "ConflictException", associate("channel", true, eiCrop("crop")))
	call.refuses(t, "POST", path+"/disassociate", 409, "ConflictException", map[string]any{"associatedResourceName": "channel"})
	expect(t, call("POST", path+"/associate", associate("channel", false, clips)), 200, "")
	expect(t, call("POST", path+"/associate", associate("channel", false)), 200, "")
	call.refuses(t, "POST", path+"/associate", 409, "ConflictException", associate("other", false))
	call.has(t, path, "status", "ACTIVE", "association.associatedResourceName", "channel")
	expect(t, call("POST", feeds[1]+"/associate", associate("second", false)), 200, "")
	call.refuses(t, "POST", feeds[2]+"/associate", 402, "ServiceQuotaExceededException", associate("third", true))

	// An update replaces the outputs and the role, and says which outputs the association made.
	kept := ibClone(clips)
	kept["fromAssociation"] = true
	update := eiFeed(kept)
	delete(update, "accessRoleArn")
	other := eiOutput("clips", "ENABLED", "cropping", map[string]any{})
	other["fromAssociation"] = true
	call.refuses(t, "PUT", path, 400, "ValidationException", eiFeed(clips), eiFeed(other), eiFeed(func() map[string]any { o := eiCrop("new"); o["fromAssociation"] = true; return o }()))
	expect(t, call("PUT", path, update), 200, "")
	call.has(t, path, "accessRoleArn", nil, "status", "ACTIVE", "association.associatedResourceName", "channel")

	action := map[string]any{"actionName": "later", "startConfiguration": eiAt(h.now.Add(2 * time.Hour)), "operations": []any{eiSwitch("clips", "DISABLED")}}
	expect(t, call("POST", path+"/schedule-actions", action), 201, "")
	leave := map[string]any{"associatedResourceName": "channel"}
	call.refuses(t, "POST", path+"/disassociate", 400, "ValidationException", map[string]any{"associatedResourceName": "other"})
	expect(t, call("POST", path+"/disassociate", map[string]any{"associatedResourceName": "channel", "dryRun": true}), 200, "")
	if h.eiRows("scheduleAction") != 1 {
		t.Fatal("a dry run deleted the schedule")
	}
	expect(t, call("POST", path+"/disassociate", leave), 200, "")
	archived := call("GET", path, nil)
	if archived.body["status"] != "ARCHIVED" || archived.body["association"] != nil || strings.Contains(archived.raw, "ENABLED") || h.eiRows("scheduleAction") != 0 {
		t.Fatalf("archived %s", archived.raw)
	}
	call.refuses(t, "PUT", path, 400, "ValidationException", update)
	call.refuses(t, "POST", path+"/schedule-actions", 400, "ValidationException", action)
	call.refuses(t, "POST", path+"/associate", 409, "ConflictException", associate("channel", false))
	call.refuses(t, "POST", path+"/disassociate", 409, "ConflictException", leave)
	expect(t, call("POST", feeds[2]+"/associate", associate("third", false)), 200, "")
}

func eiAt(at time.Time) map[string]any {
	return map[string]any{"fixedModeScheduleActionStartSettings": map[string]any{"scheduledAt": float64(at.UnixMilli()) / 1000}}
}

func eiSwitch(output, status string) map[string]any {
	return map[string]any{"updateOutputStatus": map[string]any{"outputName": output, "status": status}}
}

func TestElementalInferenceSchedule(t *testing.T) {
	h, call := eiHarness(t)
	start := h.now
	path := "feed/" + call.made(t, "feed", eiFeed(eiCrop("a"), eiCrop("b")))
	action := func(name string, after time.Duration, operations ...any) map[string]any {
		return map[string]any{"actionName": name, "startConfiguration": eiAt(start.Add(after)), "operations": operations}
	}
	plan := func(input map[string]any) {
		t.Helper()
		expect(t, call("POST", path+"/schedule-actions", input), 201, "")
	}
	statuses := func() string {
		t.Helper()
		var out []string
		for _, item := range call("GET", path+"/schedule-actions", nil).body["scheduleActions"].([]any) {
			a := item.(map[string]any)
			out = append(out, strings.TrimSpace(fmt.Sprint(str(a["actionName"]), " ", a["status"], " ", str(lookupPath(a, "error.errorCode")))))
		}
		return strings.Join(out, ", ")
	}
	outputs := func() string {
		t.Helper()
		var out []string
		for _, item := range call("GET", path, nil).body["outputs"].([]any) {
			out = append(out, str(item.(map[string]any)["status"]))
		}
		return strings.Join(out, " ")
	}
	off, game := eiSwitch("a", "DISABLED"), map[string]any{"removeClippingDataSourceConfiguration": map[string]any{"outputName": "a"}}
	call.refuses(t, "POST", path+"/schedule-actions", 400, "ValidationException", action("x", time.Hour-time.Second, off), action("x", 2*time.Hour+time.Millisecond, off), action("x", start.AddDate(3, 0, 0).Sub(start)+time.Second, off),
		action("x", 2*time.Hour, eiSwitch("none", "DISABLED")), action("x", 2*time.Hour, game),
		action("x", 2*time.Hour, map[string]any{"updateClippingDataSourceConfiguration": map[string]any{"outputName": "a", "dataSourceConfiguration": map[string]any{"fixtureId": "x"}}}))
	plan(action("on", 3*time.Hour, eiSwitch("a", "ENABLED")))
	plan(action("half", 4*time.Hour, eiSwitch("a", "DISABLED"), eiSwitch("b", "DISABLED")))
	plan(action("off", time.Hour, off, eiSwitch("b", "DISABLED")))
	call.refuses(t, "POST", path+"/schedule-actions", 400, "ValidationException", action("off", 2*time.Hour, off))
	plan(action("never", 2*time.Hour, eiSwitch("b", "ENABLED")))
	expect(t, call("DELETE", path+"/schedule-actions?actionName=never", nil), 200, "")
	expect(t, call("DELETE", path+"/schedule-actions?actionName=never", nil), 404, "ResourceNotFoundException")

	h.now = start.Add(time.Hour - time.Second)
	if got := outputs(); got != "ENABLED ENABLED" {
		t.Fatalf("before the first action %s", got)
	}
	h.now = start.Add(time.Hour)
	if got := outputs(); got != "DISABLED DISABLED" {
		t.Fatalf("after the first action %s", got)
	}
	call.refuses(t, "DELETE", path+"/schedule-actions?actionName=off", 400, "ValidationException", nil)
	h.now = start.Add(3 * time.Hour)
	if got := outputs(); got != "ENABLED DISABLED" {
		t.Fatalf("after the second action %s", got)
	}
	// Without output b the third action changes nothing at all.
	expect(t, call("PUT", path, eiFeed(eiCrop("a"))), 200, "")
	h.now = start.Add(4 * time.Hour)
	if got := statuses() + "; " + outputs(); got != "on COMPLETED, half FAILED INVALID_ACTION_TARGET, off COMPLETED; ENABLED" {
		t.Fatalf("after the third action %s", got)
	}

	// Finished actions count until their records end, 48 hours after their time.
	fill := 0
	for ; fill < 97; fill++ {
		plan(action(fmt.Sprintf("n%d", fill), 200*time.Hour, off))
	}
	call.refuses(t, "POST", path+"/schedule-actions", 402, "ServiceQuotaExceededException", action("more", 200*time.Hour, off))
	h.now = start.Add(49 * time.Hour)
	// Created last and due before the others, so its ENABLED must not win below.
	plan(action("more", 100*time.Hour, eiSwitch("a", "ENABLED")))
	if got := statuses(); !strings.HasPrefix(got, "on COMPLETED, half FAILED INVALID_ACTION_TARGET, n0 PENDING") || strings.Count(got, ",") != 9 {
		t.Fatalf("after 48 hours %s", got)
	}
	// Actions that nobody asked about in time still ran, in the order of their times.
	h.now = start.Add(300 * time.Hour)
	if got := outputs(); got != "DISABLED" || h.eiRows("scheduleAction") != 0 {
		t.Fatalf("after a long time %s, %d actions", got, h.eiRows("scheduleAction"))
	}
}

// The console edits, lists and hides what the descriptors say.
func TestElementalInferenceDescriptors(t *testing.T) {
	h, _ := eiHarness(t)
	kinds := map[string]map[string]OpDescriptor{}
	for _, res := range h.engine.Describe()[0].Resources {
		kinds[res.Kind] = res.Ops
	}
	if len(kinds) != 8 || !kinds["feed"]["update"].Replaces || kinds["function"]["update"].Replaces {
		t.Fatalf("%d kinds; UpdateFeed is %+v", len(kinds), kinds["feed"]["update"])
	}
	if read, list := kinds["questionSet"]["read"], kinds["questionSetVersion"]["list"]; read.Name != "GetQuestionSet" || list.Name != "ListQuestionSetVersions" || list.Items != "versions" || list.Parent != "id" {
		t.Fatalf("read %+v, list %+v", read, list)
	}
}

func TestElementalInferenceAuthorization(t *testing.T) {
	h, call := eiHarness(t)
	set := "question-set/" + call.made(t, "question-set", eiQuestions(1, "Calm"))
	feed := "feed/" + call.made(t, "feed", eiFeed(eiCrop("a")))
	expect(t, call("POST", set+"/versions", nil), 200, "")
	arn := "arn:aws:elemental-inference:us-east-1:000000000000:"
	action := map[string]any{"actionName": "x", "startConfiguration": eiAt(h.now.Add(2 * time.Hour)), "operations": []any{eiSwitch("a", "DISABLED")}}
	for _, c := range []struct {
		denied, method, path string
		input                map[string]any
	}{
		{"iam:PassRole " + eiRole, "POST", "feed", eiFeed(eiCrop("a"))}, {"iam:PassRole " + eiRole, "PUT", feed, eiFeed(eiCrop("a"))}, {"elemental-inference:TagResource", "POST", "dictionary", map[string]any{"name": "a", "language": "eng", "tags": map[string]any{"a": "b"}}},
		{"elemental-inference:ListFeeds *", "GET", "feeds", nil}, {"elemental-inference:ListTagsForResource *", "GET", "tags/" + strings.ReplaceAll(arn+feed, "/", "%2F"), nil},
		{"elemental-inference:GetQuestionSet " + arn + set, "GET", set + "?questionSetVersion=1", nil}, {"elemental-inference:CreateQuestionSetVersion " + arn + set, "POST", set + "/versions", nil},
		{"elemental-inference:ListQuestionSetVersions " + arn + set, "GET", set + "/versions", nil}, {"elemental-inference:DeleteQuestionSetVersion " + arn + set, "DELETE", set + "/versions/1", nil},
		{"elemental-inference:AssociateFeed " + arn + feed, "POST", feed + "/associate", map[string]any{"associatedResourceName": "a", "outputs": []any{}}}, {"elemental-inference:DisassociateFeed " + arn + feed, "POST", feed + "/disassociate", map[string]any{"associatedResourceName": "a"}},
		{"elemental-inference:CreateScheduleAction " + arn + feed, "POST", feed + "/schedule-actions", action}, {"elemental-inference:ListScheduleActions " + arn + feed, "GET", feed + "/schedule-actions", nil},
		{"elemental-inference:DeleteScheduleAction " + arn + feed, "DELETE", feed + "/schedule-actions?actionName=x", nil},
		{"elemental-inference:PutFeedPolicy " + arn + feed, "PUT", feed + "/policy", eiPolicyText(t, "2012-10-17", eiStatement(func(map[string]any) {}))},
		{"elemental-inference:GetFeedPolicy " + arn + feed, "GET", feed + "/policy", nil}, {"elemental-inference:DeleteFeedPolicy " + arn + feed, "DELETE", feed + "/policy", nil},
		{"elemental-inference:SearchFixtures *", "POST", "fixtures", map[string]any{"sport": "soccer", "startDate": "2026-11-06"}}, {"elemental-inference:GetFixture *", "GET", "fixtures/g1", nil},
	} {
		h.policy.deny = map[string]bool{c.denied: true}
		if r := call(c.method, c.path, c.input); r.status != 403 || r.code() != "AccessDeniedException" {
			t.Errorf("%s denied: %d %s", c.denied, r.status, r.raw)
		}
	}
	h.policy.deny = map[string]bool{}
	if kinds := []int{h.eiRows("feed"), h.eiRows("questionSetVersion"), h.eiRows("scheduleAction"), h.eiRows("dictionary")}; !slices.Equal(kinds, []int{1, 1, 0, 0}) {
		t.Fatalf("a denied request changed something: %v", kinds)
	}
}

func eiStatement(edit func(map[string]any)) map[string]any {
	statement := map[string]any{"Sid": "Ads", "Effect": "Allow", "Principal": map[string]any{"Service": "mediatailor.amazonaws.com"},
		"Action": "elemental-inference:GetMetadata", "Resource": "arn:aws:elemental-inference:us-east-1:000000000000:feed/x"}
	edit(statement)
	return statement
}

func eiPolicyText(t *testing.T, version string, statements ...any) map[string]any {
	t.Helper()
	text, err := json.Marshal(map[string]any{"Version": version, "Statement": statements})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"policy": string(text)}
}

func TestElementalInferenceFeedPolicy(t *testing.T) {
	h, call := eiHarness(t)
	id := call.made(t, "feed", eiFeed(eiCrop("a")))
	path := "feed/" + id + "/policy"
	same := func(map[string]any) {}
	set := func(name string, value any) map[string]any {
		return eiStatement(func(statement map[string]any) { statement[name] = value })
	}
	call.refuses(t, "GET", path, 404, "ResourceNotFoundException", nil)
	call.refuses(t, "DELETE", path, 404, "ResourceNotFoundException", nil)
	call.refuses(t, "PUT", "feed/"+eiUnknown+"/policy", 404, "ResourceNotFoundException", eiPolicyText(t, "2012-10-17", eiStatement(same)))

	call.refuses(t, "PUT", path, 400, "ValidationException", map[string]any{"policy": "{} {}"}, map[string]any{"policy": "[]"}, map[string]any{"policy": strings.Repeat(" ", 2049)},
		eiPolicyText(t, "", eiStatement(same)), eiPolicyText(t, "2012-10-17"), eiPolicyText(t, "2012-10-17", eiStatement(same), eiStatement(same)),
		eiPolicyText(t, "2012-10-17", set("Sid", "")), eiPolicyText(t, "2012-10-17", set("Effect", "Maybe")), eiPolicyText(t, "2012-10-17", set("NotAction", "x")),
		eiPolicyText(t, "2012-10-17", set("Action", []any{eiPolicyAction, "elemental-inference:GetFeed"})), eiPolicyText(t, "2012-10-17", set("Resource", nil)),
		eiPolicyText(t, "2012-10-17", set("Condition", "x")), eiPolicyText(t, "2012-10-17", set("Principal", "*")), eiPolicyText(t, "2012-10-17", set("Principal", map[string]any{"AWS": "*"})),
		eiPolicyText(t, "2012-10-17", set("Principal", map[string]any{"AWS": []any{"111111111111", "arn:aws:iam::111111111111:group/x"}})))
	if h.eiRows("feedPolicy") != 0 {
		t.Fatal("a refused policy was stored")
	}
	for _, input := range []map[string]any{eiPolicyText(t, "2012-10-17", eiStatement(same)),
		eiPolicyText(t, "2012-10-17", set("Condition", map[string]any{"StringEquals": map[string]any{"aws:SourceAccount": "111111111111"}}), set("Sid", "Other"))} {
		expect(t, call("PUT", path, input), 200, "")
		call.has(t, path, "policy", input["policy"])
	}
	expect(t, call("DELETE", path, nil), 204, "")
	call.refuses(t, "GET", path, 404, "ResourceNotFoundException", nil)
	expect(t, call("PUT", path, eiPolicyText(t, "2012-10-17", eiStatement(same))), 200, "")
	expect(t, call("DELETE", "feed/"+id, nil), 202, "")
	if h.eiRows("feedPolicy") != 0 {
		t.Fatal("the policy outlived its feed")
	}
}

const eiGamesFile = `{"fixtures": [
 {"fixtureId": "g1", "sport": "soccer", "name": "Blue - Red", "fixtureGroup": "Cup", "scheduledStart": "2026-11-06T23:30:00-01:00", "status": "Scheduled", "competitors": [{"name": "Blue", "isHome": true}, {"name": "Red", "isHome": false}]},
 {"fixtureId": "g2", "sport": "soccer", "name": "Green - Red", "scheduledStart": "2026-11-13T23:59:59Z", "status": "Scheduled", "competitors": [{"name": "Green"}, {"name": "Red"}]},
 {"fixtureId": "g3", "sport": "basketball", "name": "Blue - Red", "scheduledStart": "2026-11-07T10:00:00Z", "status": "Completed", "competitors": []}]}`

func TestElementalInferenceGames(t *testing.T) {
	read := func(text string) (*ElementalInferenceGames, error) {
		path := filepath.Join(t.TempDir(), "games.json")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadElementalInferenceGames(path)
	}
	for _, change := range [][2]string{{`"sport": "basketball"`, `"sport": "chess"`}, {`"sport": "basketball", `, ``}, {`"g3"`, `"g1"`}, {`"name": "Green - Red", `, ``}, {`"status": "Completed"`, `"result": "1:0", "status": "Completed"`},
		{`"scheduledStart": "2026-11-07T10:00:00Z", `, ``}, {`{"fixtures"`, `{"games"`}, {`"g3"`, `"` + strings.Repeat("g", 129) + `"`}} {
		if _, err := read(strings.Replace(eiGamesFile, change[0], change[1], 1)); err == nil {
			t.Errorf("a file with %s is accepted", change[1])
		}
	}
	games, err := read(eiGamesFile)
	if err != nil {
		t.Fatal(err)
	}
	h, call := eiHarness(t)
	search := func(from, until string, more ...any) map[string]any {
		in := map[string]any{"sport": "soccer", "startDate": from}
		if until != "" {
			in["endDate"] = until
		}
		for i := 0; i < len(more); i += 2 {
			in[more[i].(string)] = more[i+1]
		}
		return in
	}
	found := func(in map[string]any) string {
		t.Helper()
		answer := call("POST", "fixtures", in)
		expect(t, answer, 200, "")
		var ids []string
		for _, game := range answer.body["fixtures"].([]any) {
			ids = append(ids, str(game.(map[string]any)["fixtureId"]))
		}
		return strings.Join(ids, " ")
	}
	attached := eiOutput("clips", "ENABLED", "clipping", map[string]any{"dataSourceConfiguration": map[string]any{"fixtureId": "g1"}})
	// Without the file there is no game.
	if got := found(search("2026-11-07", "2026-11-13")); got != "" {
		t.Fatalf("games without a file: %s", got)
	}
	call.refuses(t, "GET", "fixtures/g1", 400, "ValidationException", nil)
	call.refuses(t, "POST", "feed", 400, "ValidationException", eiFeed(attached))

	h.engine.cfg.ElementalInference = games
	teams := func(names ...any) []any {
		return []any{map[string]any{"name": "COMPETITOR", "values": names}}
	}
	for _, c := range []struct {
		in   map[string]any
		want string
	}{
		{search("2026-11-07", "2026-11-13"), "g1 g2"}, {search("2026-11-07", ""), "g1"}, {search("2026-11-08", "2026-11-12"), ""}, {search("2026-11-07", "", "sport", "basketball"), "g3"},
		{search("2026-11-07", "2026-11-13", "filters", teams("blue", "Green")), "g1 g2"}, {search("2026-11-07", "2026-11-13", "filters", append(teams("Red"), teams("Green")...)), "g2"},
		{search("2026-11-07", "2026-11-13", "filters", teams("Re")), ""},
	} {
		if got := found(c.in); got != c.want {
			t.Errorf("%v finds %q, want %q", c.in, got, c.want)
		}
	}
	page := call("POST", "fixtures", search("2026-11-07", "2026-11-13", "maxResults", 1))
	if got := found(search("2026-11-07", "2026-11-13", "maxResults", 1, "nextToken", page.body["nextToken"])); got != "g2" {
		t.Fatalf("second page %s", got)
	}
	call.refuses(t, "POST", "fixtures", 400, "ValidationException", search("2026-11-07", "2026-11-14"), search("2026-11-07", "2026-11-06"), search("2026-02-30", ""), search("2026-11-07", "", "sport", "chess"))
	call.has(t, "fixtures/g1", "fixtureId", "g1", "fixtureGroup", "Cup", "scheduledStart", "2026-11-07T00:30:00.000Z", "sport", nil)

	// A schedule action attaches another game and takes it away again.
	path := "feed/" + call.made(t, "feed", eiFeed(attached))
	holds := func(want any) {
		t.Helper()
		output := call("GET", path, nil).body["outputs"].([]any)[0].(map[string]any)
		if got := lookupPath(output, "outputConfig.clipping.dataSourceConfiguration.fixtureId"); got != want {
			t.Fatalf("the output has the game %v, want %v", got, want)
		}
	}
	start := h.now
	plan := func(name string, after time.Duration, operation string, more map[string]any) map[string]any {
		more["outputName"] = "clips"
		return map[string]any{"actionName": name, "startConfiguration": eiAt(start.Add(after)), "operations": []any{map[string]any{operation: more}}}
	}
	other := func(id string) map[string]any {
		return map[string]any{"dataSourceConfiguration": map[string]any{"fixtureId": id}}
	}
	call.refuses(t, "POST", path+"/schedule-actions", 400, "ValidationException", plan("x", 2*time.Hour, "updateClippingDataSourceConfiguration", other("g9")))
	expect(t, call("POST", path+"/schedule-actions", plan("next", 2*time.Hour, "updateClippingDataSourceConfiguration", other("g2"))), 201, "")
	expect(t, call("POST", path+"/schedule-actions", plan("end", 3*time.Hour, "removeClippingDataSourceConfiguration", map[string]any{})), 201, "")
	holds("g1")
	h.now = start.Add(2 * time.Hour)
	holds("g2")
	h.now = start.Add(3 * time.Hour)
	holds(nil)
}
