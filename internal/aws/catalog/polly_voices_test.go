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
// from the table under test. The language names are those of published sample
// responses: the DescribeVoices example of the pinned model (en-GB), the CLI
// exercise of the guide (en-US) and the AWS code examples (nb-NO).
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
		"Ruth":     "Ruth Female en-US US English [generative long-form neural] <nil>",
		"Amy":      "Amy Female en-GB British English [generative neural standard] <nil>",
		"Celine":   "Céline Female fr-FR French [generative standard] <nil>",
		"Aditi":    "Aditi Female en-IN Indian English [standard] [hi-IN]",
		"Kajal":    "Kajal Female en-IN Indian English [generative neural] [hi-IN]",
		"Hala":     "Hala Female ar-AE Gulf Arabic [neural] <nil>",
		"Ida":      "Ida Female nb-NO Norwegian [neural] <nil>",
		"Kevin":    "Kevin Male en-US US English [neural] <nil>",
		"Geraint":  "Geraint Male en-GB-WLS Welsh English [standard] <nil>",
		"Penelope": "Penélope Female es-US US Spanish [standard] <nil>",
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

// Every voice once more, from other pages than the table: the engine pages of
// the guide list each engine's voices with language and gender. They agree with
// "Available voices" but for three rows: the standard page has Kevin where that
// table has Matthew, and has Filiz as male.
func TestPollyVoicesAgreeWithTheEnginePages(t *testing.T) {
	h := newHarness(t, polly)
	for engine, want := range map[string]string{
		"generative": "Amy Andres Aria Ayanda Bianca Brian Camila Celine Daniel Danielle Ewa Gabrielle Hannah Isabelle Jasmine Joanna Kajal Laura Lea Liam Lisa Lucia Lupe Matthew Mia Niamh Ola Olivia Pedro Remi Russell Ruth Sabrina Salli Seoyeon Sergio Stephen Suvi Vicki",
		"long-form":  "Danielle Gregory Ruth",
		"neural":     "Adriano Amy Andres Aria Arlet Arthur Ayanda Bianca Brian Burcu Camila Daniel Danielle Elin Emma Gabrielle Gregory Hala Hannah Hiujin Ida Ines Isabelle Ivy Jasmine Jihye Jitka Joanna Joey Justin Kajal Kazuha Kendra Kevin Kimberly Laura Lea Liam Lisa Lucia Lupe Matthew Mia Niamh Ola Olivia Pedro Remi Ruth Sabrina Salli Seoyeon Sergio Sofie Stephen Suvi Takumi Thiago Tomoko Vicki Vitoria Zayd Zhiyu",
		"standard":   "Aditi Amy Astrid Bianca Brian Camila Carla Carmen Celine Chantal Conchita Cristiano Dora Emma Enrique Ewa Filiz Geraint Giorgio Gwyneth Hans Ines Ivy Jacek Jan Joanna Joey Karl Kendra Kimberly Lea Liv Lotte Lucia Lupe Mads Maja Marlene Mathieu Matthew Maxim Mia Miguel Mizuki Naja Nicole Penelope Raveena Ricardo Ruben Russell Salli Seoyeon Takumi Tatyana Vicki Vitoria Zeina Zhiyu",
	} {
		if got := pollyVoiceIDs(pollyVoiceList(t, h, "us-east-1", url.Values{"Engine": {engine}})); got != want {
			t.Errorf("%s voices:\n%s\nwant\n%s", engine, got, want)
		}
	}
	languages := map[string][]string{}
	var men, spelled []string
	for _, v := range pollyVoiceList(t, h, "us-east-1", nil) {
		id, language := v["Id"].(string), v["LanguageCode"].(string)+" "+v["LanguageName"].(string)
		languages[language] = append(languages[language], id)
		if v["Gender"] == "Male" {
			men = append(men, id)
		}
		if v["Name"] != id {
			spelled = append(spelled, v["Name"].(string))
		}
	}
	for language, want := range map[string]string{
		"ar-AE Gulf Arabic": "Hala Zayd", "arb Arabic": "Zeina", "ca-ES Catalan": "Arlet", "cmn-CN Chinese Mandarin": "Zhiyu", "cs-CZ Czech": "Jitka", "cy-GB Welsh": "Gwyneth",
		"da-DK Danish": "Mads Naja Sofie", "de-AT Austrian German": "Hannah", "de-CH Swiss German": "Sabrina", "de-DE German": "Daniel Hans Marlene Vicki",
		"en-AU Australian English": "Nicole Olivia Russell", "en-GB British English": "Amy Arthur Brian Emma", "en-GB-WLS Welsh English": "Geraint", "en-IE Irish English": "Niamh",
		"en-IN Indian English": "Aditi Kajal Raveena", "en-NZ New Zealand English": "Aria", "en-SG Singaporean English": "Jasmine",
		"en-US US English":            "Danielle Gregory Ivy Joanna Joey Justin Kendra Kevin Kimberly Matthew Ruth Salli Stephen",
		"en-ZA South African English": "Ayanda", "es-ES Castilian Spanish": "Conchita Enrique Lucia Sergio", "es-MX Mexican Spanish": "Andres Mia", "es-US US Spanish": "Lupe Miguel Pedro Penelope",
		"fi-FI Finnish": "Suvi", "fr-BE Belgian French": "Isabelle", "fr-CA Canadian French": "Chantal Gabrielle Liam", "fr-FR French": "Celine Lea Mathieu Remi",
		"is-IS Icelandic": "Dora Karl", "it-IT Italian": "Adriano Bianca Carla Giorgio", "ja-JP Japanese": "Kazuha Mizuki Takumi Tomoko", "ko-KR Korean": "Jihye Seoyeon",
		"nb-NO Norwegian": "Ida Liv", "nl-BE Belgian Dutch": "Lisa", "nl-NL Dutch": "Laura Lotte Ruben", "pl-PL Polish": "Ewa Jacek Jan Maja Ola",
		"pt-BR Brazilian Portuguese": "Camila Ricardo Thiago Vitoria", "pt-PT Portuguese": "Cristiano Ines", "ro-RO Romanian": "Carmen", "ru-RU Russian": "Maxim Tatyana",
		"sv-SE Swedish": "Astrid Elin", "tr-TR Turkish": "Burcu Filiz", "yue-CN Cantonese": "Hiujin",
	} {
		if got := strings.Join(languages[language], " "); got != want {
			t.Errorf("%s: %q, want %q", language, got, want)
		}
		delete(languages, language)
	}
	if len(languages) != 0 {
		t.Errorf("unexpected languages %v", languages)
	}
	if got, want := strings.Join(men, " "), "Adriano Andres Arthur Brian Cristiano Daniel Enrique Geraint Giorgio Gregory Hans Jacek Jan Joey Justin Karl Kevin Liam Mads Mathieu Matthew Maxim Miguel Pedro Remi Ricardo Ruben Russell Sergio Stephen Takumi Thiago Zayd"; got != want {
		t.Errorf("male voices:\n%s\nwant\n%s", got, want)
	}
	if got, want := strings.Join(spelled, " "), "Andrés Céline Dóra Inês Léa Penélope Rémi Vitória"; got != want {
		t.Errorf("names %s, want %s", got, want)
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
		for _, v := range voices {
			if len(v["SupportedEngines"].([]any)) == 0 {
				t.Errorf("%s: %v has no engine", region, v["Id"])
			}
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
