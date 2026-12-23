package catalog

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func pollyVoiceList(t *testing.T, h *harness, region string, query url.Values) []map[string]any {
	t.Helper()
	path := "/v1/voices"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	got := h.regional(region, "GET", path, nil)
	expect(t, got, 200, "")
	if _, ok := got.body["NextToken"]; ok {
		t.Fatal("a single page must not carry a token")
	}
	voices := []map[string]any{}
	for _, v := range got.body["Voices"].([]any) {
		voices = append(voices, v.(map[string]any))
	}
	return voices
}

func pollyVoiceIDs(voices []map[string]any) string {
	ids := []string{}
	for _, v := range voices {
		ids = append(ids, v["Id"].(string))
	}
	return strings.Join(ids, " ")
}

// The expected values are read from the Developer Guide pages by hand, not
// from the table under test.
func TestPollyVoicesReportThePublishedAttributes(t *testing.T) {
	h := newHarness(t, polly)
	voices := pollyVoiceList(t, h, "us-east-1", nil)
	byID := map[string]map[string]any{}
	for _, v := range voices {
		byID[v["Id"].(string)] = v
	}
	if len(voices) != 100 || len(byID) != 100 {
		t.Fatalf("%d voices, %d distinct", len(voices), len(byID))
	}
	if !slices.IsSorted(strings.Fields(pollyVoiceIDs(voices))) {
		t.Fatal("voices are not ordered by ID")
	}
	for id, want := range map[string]string{
		"Ruth":     "Ruth Female en-US English (US) [generative long-form neural] <nil>",
		"Amy":      "Amy Female en-GB English (British) [generative neural standard] <nil>",
		"Celine":   "Céline Female fr-FR French [generative standard] <nil>",
		"Aditi":    "Aditi Female en-IN English (Indian) [standard] [hi-IN]",
		"Kajal":    "Kajal Female en-IN English (Indian) [generative neural] [hi-IN]",
		"Hala":     "Hala Female ar-AE Arabic (Gulf) [neural] <nil>",
		"Kevin":    "Kevin Male en-US English (US) [neural] <nil>",
		"Geraint":  "Geraint Male en-GB-WLS English (Welsh) [standard] <nil>",
		"Penelope": "Penélope Female es-US Spanish (US) [standard] <nil>",
	} {
		v := byID[id]
		got := fmt.Sprint(v["Name"], " ", v["Gender"], " ", v["LanguageCode"], " ", v["LanguageName"], " ", v["SupportedEngines"], " ", v["AdditionalLanguageCodes"])
		if got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
	for _, v := range voices {
		if v["LanguageName"] == "" || v["LanguageName"] == nil {
			t.Errorf("%v has no language name", v["Id"])
		}
	}
}

func TestPollyVoiceFilters(t *testing.T) {
	h := newHarness(t, polly)
	for _, c := range []struct{ query, want string }{
		{"LanguageCode=en-IN", "Aditi Kajal Raveena"},
		{"LanguageCode=hi-IN", ""},
		{"LanguageCode=hi-IN&IncludeAdditionalLanguageCodes=false", ""},
		{"LanguageCode=hi-IN&IncludeAdditionalLanguageCodes=true", "Aditi Kajal"},
		{"LanguageCode=hi-IN&IncludeAdditionalLanguageCodes=true&Engine=neural", "Kajal"},
		{"LanguageCode=en-IN&IncludeAdditionalLanguageCodes=true", "Aditi Kajal Raveena"},
		{"Engine=long-form", "Danielle Gregory Ruth"},
		{"Engine=standard&LanguageCode=ko-KR", "Seoyeon"},
		{"Engine=long-form&LanguageCode=ko-KR", ""},
	} {
		query, _ := url.ParseQuery(c.query)
		if got := pollyVoiceIDs(pollyVoiceList(t, h, "us-east-1", query)); got != c.want {
			t.Errorf("%s: %q, want %q", c.query, got, c.want)
		}
	}
	for _, query := range []string{"Engine=turbo", "LanguageCode=xx-XX"} {
		expect(t, h.rest("polly", "GET", "/v1/voices?"+query, nil), 400, "ValidationException")
	}
	expect(t, h.rest("polly", "GET", "/v1/voices?NextToken=abc", nil), 400, "InvalidNextTokenException")
}

func TestPollyVoiceEnginesFollowTheRegion(t *testing.T) {
	h := newHarness(t, polly)
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: h.engine.cfg.Now}, []*Service{polly})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	for region, want := range map[string]string{
		"us-east-1":      "[generative long-form neural]",
		"us-west-2":      "[generative neural]",
		"ap-northeast-1": "[generative neural]",
		"eu-west-1":      "[neural]",
	} {
		voices := pollyVoiceList(t, h, region, nil)
		i := slices.IndexFunc(voices, func(v map[string]any) bool { return v["Id"] == "Ruth" })
		if i < 0 || fmt.Sprint(voices[i]["SupportedEngines"]) != want {
			t.Errorf("%s: %v, want %s", region, voices[max(i, 0)], want)
		}
		generative := len(pollyVoiceList(t, h, region, url.Values{"Engine": {"generative"}}))
		if (generative == 0) != (region == "eu-west-1") {
			t.Errorf("%s: %d generative voices", region, generative)
		}
	}
}

func TestPollyVoicesNeedTheirOwnPermission(t *testing.T) {
	h := newHarness(t, polly)
	h.policy.deny = map[string]bool{"polly:DescribeVoices": true}
	expect(t, h.rest("polly", "GET", "/v1/voices", nil), 403, "AccessDeniedException")
	// A denied caller is not told whether its token is valid.
	expect(t, h.rest("polly", "GET", "/v1/voices?NextToken=abc", nil), 403, "AccessDeniedException")
	expect(t, h.rest("polly", "GET", "/v1/lexicons", nil), 200, "")
	h.policy.deny = map[string]bool{"polly:ListLexicons": true}
	h.policy.calls = nil
	expect(t, h.rest("polly", "GET", "/v1/voices", nil), 200, "")
	if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin polly:DescribeVoices *" {
		t.Fatalf("authorization calls %s", got)
	}
}
