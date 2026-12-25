package rest

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Only the owner reaches a method, which then sees checked IDs, parameters and
// a body within its limit. Everything else has the reply of a Google API.
func TestRequestsAreCheckedBeforeAMethod(t *testing.T) {
	subject, served := "owner", []string{}
	a := API{Name: "Test", Prefix: "/test/v1/", ValidID: func(_, id string) bool { return id != "" && id != "bad" },
		Config: Config{Project: "demo", Owner: "owner", Locations: []string{"here"}, Now: time.Now, Subject: func(context.Context) (string, bool) { return subject, subject != "" }},
		Methods: map[string]Method{
			"POST locations/*/things/*:run": {ID: "things.run", Permission: "test.things.run", Query: []string{"mode"}, Body: 20,
				Serve: func(q *Request) (any, error) { served = q.IDs; return struct{}{}, nil }},
			"DELETE locations/*/things/*": {ID: "things.delete", Permission: "test.things.delete", Serve: func(*Request) (any, error) { return struct{}{}, nil }},
		},
		Unserved: map[string]string{"GET locations/*/things/*": "Not here."}}
	if err := a.Check(); err != nil {
		t.Fatal(err)
	}
	const run = "/test/v1/projects/demo/locations/here/things/a%2Db:run"
	for _, c := range []struct {
		subject, method, path, body, status string
	}{
		{"owner", "POST", run, `{}`, ""},
		{"owner", "POST", run + "?mode=x&$alt=json%3Benum-encoding%3Dint", ``, ""},
		{"other", "POST", run, `{}`, "PERMISSION_DENIED"},
		{"", "POST", run, `{}`, "PERMISSION_DENIED"},
		{"other", "GET", "/test/v1/projects/demo/locations/here/things/a", ``, "PERMISSION_DENIED"},
		{"owner", "POST", strings.Replace(run, "demo", "else", 1), `{}`, "PERMISSION_DENIED"},
		{"owner", "POST", strings.Replace(run, "here", "there", 1), `{}`, "INVALID_ARGUMENT"},
		{"owner", "POST", strings.Replace(run, "a%2Db", "bad", 1), `{}`, "INVALID_ARGUMENT"},
		{"owner", "POST", run + "?other=1", `{}`, "INVALID_ARGUMENT"},
		{"owner", "POST", run + "?mode=1&mode=2", `{}`, "INVALID_ARGUMENT"},
		{"owner", "POST", run, strings.Repeat("x", 21), "INVALID_ARGUMENT"},
		{"owner", "DELETE", "/test/v1/projects/demo/locations/here/things/a", `{}`, "INVALID_ARGUMENT"},
		{"owner", "GET", "/test/v1/projects/demo/locations/here/things/a", ``, "UNIMPLEMENTED"},
		{"owner", "POST", "/test/v1/projects/demo/locations/here/things/a:getIamPolicy", ``, "UNIMPLEMENTED"},
		{"owner", "GET", "/test/v1/" + strings.Repeat("projects/", 50), ``, "UNIMPLEMENTED"},
	} {
		subject, served = c.subject, nil
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		var reply struct {
			Error struct{ Status, Message string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Error.Status != c.status || (c.status == "") != (len(served) == 2 && served[1] == "a-b") {
			t.Errorf("%s %s as %q: %d %s, served %v, want %q", c.method, c.path, c.subject, w.Code, w.Body, served, c.status)
		}
	}
}

// A field mask changes what it names and no more, in either spelling.
func TestMergeChangesTheNamedFields(t *testing.T) {
	type inner struct {
		A int `json:"a,omitempty"`
		B int `json:"b,omitempty"`
	}
	type message struct {
		Fixed    int       `json:"fixed,omitempty"`
		TimeLeft *Duration `json:"timeLeft,omitempty"`
		Labels   Labels    `json:"labels,omitempty"`
		Inner    *inner    `json:"inner,omitempty"`
		None     *inner    `json:"none,omitempty"`
	}
	fields := []string{"timeLeft", "labels", "inner", "none"}
	stored := message{Fixed: 1, Labels: Labels{"k": "v"}, Inner: &inner{A: 1, B: 2}}
	var given message
	if err := json.Unmarshal([]byte(`{"timeLeft":"1.500s","inner":{"a":5}}`), &given); err != nil {
		t.Fatal(err)
	}
	for mask, want := range map[string]string{
		"time_left,inner.a": `{"fixed":1,"timeLeft":"1.500s","labels":{"k":"v"},"inner":{"a":5,"b":2}}`,
		"labels,inner.b":    `{"fixed":1,"inner":{"a":1}}`,
		"inner":             `{"fixed":1,"labels":{"k":"v"},"inner":{"a":5}}`,
		"none.b":            `{"fixed":1,"labels":{"k":"v"},"inner":{"a":1,"b":2}}`,
		"fixed":             "", "": "", "inner.c": "", "labels.k": "", "timeLeft.": "", "inner.": "",
	} {
		var merged message
		err := Merge(mask, fields, stored, given, &merged)
		raw, _ := json.Marshal(merged)
		if (err != nil) != (want == "") || err == nil && string(raw) != want {
			t.Errorf("%q: %s %v, want %s", mask, raw, err, want)
		}
	}
}

func TestEnumOfAQuery(t *testing.T) {
	for given, want := range map[string]string{"": "NONE", "FULL": "FULL", "1": "FULL", "2": "", "full": "", "-1": "", "\"": ""} {
		q := &Request{Query: url.Values{"view": {given}}}
		if got, err := q.Enum("view", []string{"NONE", "FULL"}); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q %v", given, got, err)
		}
	}
}

func TestDurations(t *testing.T) {
	for given, want := range map[string]string{
		"0s": "0s", "-0.0s": "0s", "1.5s": "1.500s", "0.000000001s": "0.000000001s",
		"3153600000s":           "3153600000s", // 100 years, the longest rotation period of Cloud KMS
		"9223372035.999999999s": "9223372035.999999999s",
		"9223372036s":           "", "315576000000s": "", "315576000000.1s": "", "-1s": "", "1": "", "s": "", "1e3s": "", "1.0000000001s": "",
	} {
		var d Duration
		err := json.Unmarshal([]byte(strconv.Quote(given)), &d)
		if text, _ := json.Marshal(d); (err != nil) != (want == "") || err == nil && string(text) != strconv.Quote(want) {
			t.Errorf("%s: %s %v", given, text, err)
		}
	}
}

// The values 1 and 3 of this enum have no name.
func TestEnumsWithGaps(t *testing.T) {
	for given, want := range map[string]string{`null`: "NONE", `0`: "NONE", `2`: "TWO", `"FOUR"`: "FOUR", `4`: "FOUR", `1`: "", `3`: "", `5`: "", `""`: "", `"ONE"`: ""} {
		if got, err := Enum(json.RawMessage(given), "e", []string{"NONE", "", "TWO", "", "FOUR"}); got != want || (err != nil) != (want == "") {
			t.Errorf("%s: %q %v", given, got, err)
		}
	}
}

func TestTextsHaveALimit(t *testing.T) {
	for _, count := range []int{maxTexts, maxTexts + 1} {
		given := map[string]string{}
		for i := range count {
			given[strconv.Itoa(i)] = ""
		}
		raw, _ := json.Marshal(given)
		if err := json.Unmarshal(raw, new(Texts)); (err != nil) != (count > maxTexts) {
			t.Error(count, err)
		}
	}
}
