package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const pollyEntry = "<lexeme><grapheme>W3C</grapheme><alias>World Wide Web Consortium</alias></lexeme>"

// regional sends a REST request signed for another Region.
func (h *harness) regional(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "polly", region)
	return h.do(req)
}

func pollyPut(h *harness, name, content string) reply {
	return h.rest("polly", "PUT", "/v1/lexicons/"+name, map[string]any{"Content": content})
}

func pollyRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_polly_lexicons").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPollyLexiconLifecycleReportsDerivedAttributes(t *testing.T) {
	h := newHarness(t, polly)
	content := lexicon("x-sampa", "en-GB", pollyEntry+"<lexeme><grapheme>é</grapheme><grapheme>e</grapheme><phoneme>e</phoneme></lexeme>")
	expect(t, pollyPut(h, "W3C", content), 200, "")
	got := h.rest("polly", "GET", "/v1/lexicons/W3C", nil)
	expect(t, got, 200, "")
	attrs := got.body["LexiconAttributes"].(map[string]any)
	want := map[string]any{"Alphabet": "x-sampa", "LanguageCode": "en-GB", "LexemesCount": json.Number("2"),
		"Size": json.Number(fmt.Sprint(len([]rune(content)))), "LexiconArn": "arn:aws:polly:us-east-1:000000000000:lexicon/W3C",
		"LastModified": json.Number("1793966400")}
	for key, value := range want {
		if attrs[key] != value {
			t.Fatalf("%s = %v, want %v", key, attrs[key], value)
		}
	}
	if lex := got.body["Lexicon"].(map[string]any); lex["Content"] != content || lex["Name"] != "W3C" {
		t.Fatalf("lexicon %v", lex)
	}
	// Replacement keeps one lexicon and refreshes every derived attribute.
	h.now = h.now.Add(time.Hour)
	expect(t, pollyPut(h, "W3C", lexicon("ipa", "ja-JP", "")), 200, "")
	listed := h.rest("polly", "GET", "/v1/lexicons", nil)
	expect(t, listed, 200, "")
	items := listed.body["Lexicons"].([]any)
	attrs = items[0].(map[string]any)["Attributes"].(map[string]any)
	if len(items) != 1 || attrs["Alphabet"] != "ipa" || attrs["LanguageCode"] != "ja-JP" || attrs["LexemesCount"] != json.Number("0") || attrs["LastModified"] != json.Number("1793970000") {
		t.Fatalf("replaced lexicon %v", items)
	}
	if listed.body["NextToken"] != nil {
		t.Fatal("a single page must not carry a token")
	}
	expect(t, h.rest("polly", "DELETE", "/v1/lexicons/W3C", nil), 200, "")
	expect(t, h.rest("polly", "GET", "/v1/lexicons/W3C", nil), 404, "LexiconNotFoundException")
	expect(t, h.rest("polly", "DELETE", "/v1/lexicons/W3C", nil), 404, "LexiconNotFoundException")
}

func TestPollyListIsSortedAndRefusesTokens(t *testing.T) {
	h := newHarness(t, polly)
	for _, name := range []string{"b", "a", "B"} { // not in sorted order
		expect(t, pollyPut(h, name, lexicon("ipa", "en-US", "")), 200, "")
	}
	items := h.rest("polly", "GET", "/v1/lexicons", nil).body["Lexicons"].([]any)
	var names []string
	for _, item := range items {
		names = append(names, item.(map[string]any)["Name"].(string))
	}
	if strings.Join(names, ",") != "B,a,b" {
		t.Fatalf("names %v", names)
	}
	expect(t, h.rest("polly", "GET", "/v1/lexicons?NextToken=abc", nil), 400, "InvalidNextTokenException")
	expect(t, h.rest("polly", "GET", "/v1/lexicons?NextToken=", nil), 200, "")
}

func TestPollyRefusedLexiconsChangeNothing(t *testing.T) {
	h := newHarness(t, polly)
	expect(t, pollyPut(h, "keep", lexicon("ipa", "en-US", pollyEntry)), 200, "")
	before := h.rest("polly", "GET", "/v1/lexicons/keep", nil).raw
	alias := func(n int) string {
		return "<lexeme><grapheme>a</grapheme><alias>" + strings.Repeat("w", n) + "</alias></lexeme>"
	}
	const ns = `xmlns="http://www.w3.org/2005/01/pronunciation-lexicon"`
	cases := map[string]struct{ content, code string }{
		"not xml":           {"not xml", "InvalidLexiconException"},
		"empty":             {"", "InvalidLexiconException"},
		"wrong namespace":   {`<lexicon version="1.0" xmlns="urn:x" alphabet="ipa" xml:lang="en-US"></lexicon>`, "InvalidLexiconException"},
		"wrong root":        {`<speak ` + ns + `/>`, "InvalidLexiconException"},
		"missing version":   {`<lexicon ` + ns + ` alphabet="ipa" xml:lang="en-US"></lexicon>`, "InvalidLexiconException"},
		"version 2":         {`<lexicon version="2.0" ` + ns + ` alphabet="ipa" xml:lang="en-US"></lexicon>`, "InvalidLexiconException"},
		"missing lang":      {`<lexicon version="1.0" ` + ns + ` alphabet="ipa"></lexicon>`, "InvalidLexiconException"},
		"unprefixed lang":   {`<lexicon version="1.0" ` + ns + ` alphabet="ipa" lang="en-US"></lexicon>`, "InvalidLexiconException"},
		"two roots":         {lexicon("ipa", "en-US", "") + lexicon("ipa", "en-US", ""), "InvalidLexiconException"},
		"text after root":   {lexicon("ipa", "en-US", "") + "tail", "InvalidLexiconException"},
		"unclosed":          {`<lexicon version="1.0" ` + ns + ` alphabet="ipa" xml:lang="en-US">`, "InvalidLexiconException"},
		"no grapheme":       {lexicon("ipa", "en-US", "<lexeme><alias>x</alias></lexeme>"), "InvalidLexiconException"},
		"no pronunciation":  {lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme></lexeme>"), "InvalidLexiconException"},
		"nested markup":     {lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme><alias>a<b/></alias></lexeme>"), "InvalidLexiconException"},
		"bad alphabet":      {lexicon("arpabet", "en-US", pollyEntry), "UnsupportedPlsAlphabetException"},
		"no alphabet":       {`<lexicon version="1.0" ` + ns + ` xml:lang="en-US"></lexicon>`, "UnsupportedPlsAlphabetException"},
		"bad phoneme alpha": {lexicon("ipa", "en-US", `<lexeme><grapheme>x</grapheme><phoneme alphabet="cmu">x</phoneme></lexeme>`), "UnsupportedPlsAlphabetException"},
		"unsupported lang":  {lexicon("ipa", "xx-XX", pollyEntry), "UnsupportedPlsLanguageException"},
		"bare language":     {lexicon("ipa", "fr", pollyEntry), "UnsupportedPlsLanguageException"},
		"alias too long":    {lexicon("ipa", "en-US", alias(101)), "MaxLexemeLengthExceededException"},
		"phoneme too long":  {lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme><phoneme>"+strings.Repeat("é", 101)+"</phoneme></lexeme>"), "MaxLexemeLengthExceededException"},
		"too many chars":    {lexicon("ipa", "en-US", strings.Repeat("<!--"+strings.Repeat("x", 996)+"-->", 40)), "LexiconSizeExceededException"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			expect(t, pollyPut(h, "keep", tc.content), 400, tc.code)
			expect(t, pollyPut(h, "fresh", tc.content), 400, tc.code)
		})
	}
	if h.rest("polly", "GET", "/v1/lexicons/keep", nil).raw != before || pollyRows(t, h) != 1 {
		t.Fatal("a refused PutLexicon changed stored state")
	}
	for _, name := range []string{"has-dash", strings.Repeat("a", 21), "a%20b"} {
		r := pollyPut(h, name, lexicon("ipa", "en-US", ""))
		expect(t, r, 400, "ValidationException")
	}
	// Boundaries that are accepted: 100-character entries and exactly 40,000 characters.
	expect(t, pollyPut(h, "edge", lexicon("ipa", "en-US", alias(100))), 200, "")
	head := lexicon("ipa", "en-US", "")
	filler := strings.Repeat("<!--"+strings.Repeat("x", 996)+"-->", 39)
	exact := strings.Replace(head, "</lexicon>", filler, 1)
	exact += strings.Repeat(" ", 40000-len([]rune(exact))-len("</lexicon>")) + "</lexicon>"
	expect(t, pollyPut(h, "full", exact), 200, "")
	if got := h.rest("polly", "GET", "/v1/lexicons/full", nil).body["LexiconAttributes"].(map[string]any)["Size"]; got != json.Number("40000") {
		t.Fatalf("size %v", got)
	}
}

// The model documents that a code such as "en" applies to every English variant.
func TestPollyAcceptsTheDocumentedBareEnglishCode(t *testing.T) {
	h := newHarness(t, polly)
	expect(t, pollyPut(h, "en", lexicon("ipa", "en", pollyEntry)), 200, "")
	got := h.rest("polly", "GET", "/v1/lexicons/en", nil)
	if got.body["LexiconAttributes"].(map[string]any)["LanguageCode"] != "en" {
		t.Fatalf("attributes %v", got.body)
	}
}

func TestPollyLexiconCountIsPerRegion(t *testing.T) {
	h := newHarness(t, polly)
	for i := range pollyMaxLexicons {
		expect(t, pollyPut(h, fmt.Sprintf("n%d", i), lexicon("ipa", "en-US", "")), 200, "")
	}
	expect(t, pollyPut(h, "extra", lexicon("ipa", "en-US", "")), 400, "MaxLexiconsNumberExceededException")
	expect(t, pollyPut(h, "n7", lexicon("ipa", "en-GB", "")), 200, "")
	if pollyRows(t, h) != pollyMaxLexicons {
		t.Fatal("limit refusal stored a row")
	}
	other := h.regional("ap-northeast-1", "PUT", "/v1/lexicons/extra", map[string]any{"Content": lexicon("ipa", "en-US", "")})
	expect(t, other, 200, "")
	expect(t, h.rest("polly", "GET", "/v1/lexicons/extra", nil), 404, "LexiconNotFoundException")
	got := h.regional("ap-northeast-1", "GET", "/v1/lexicons/extra", nil)
	if got.body["LexiconAttributes"].(map[string]any)["LexiconArn"] != "arn:aws:polly:ap-northeast-1:000000000000:lexicon/extra" {
		t.Fatalf("regional lexicon %v", got.body)
	}
	if n := len(h.regional("ap-northeast-1", "GET", "/v1/lexicons", nil).body["Lexicons"].([]any)); n != 1 {
		t.Fatalf("other Region lists %d lexicons", n)
	}
	expect(t, h.regional("ap-northeast-1", "DELETE", "/v1/lexicons/n1", nil), 404, "LexiconNotFoundException")
}

func TestPollyLexiconsSurviveRestartAndStartupStoresNothing(t *testing.T) {
	h := newHarness(t, polly)
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n); err != nil || n != 0 {
		t.Fatalf("start-up stored %d catalog rows (%v)", n, err)
	}
	expect(t, pollyPut(h, "W3C", lexicon("ipa", "en-US", pollyEntry)), 200, "")
	restarted, err := New(h.db, h.engine.cfg, []*Service{polly})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	got := h.rest("polly", "GET", "/v1/lexicons/W3C", nil)
	expect(t, got, 200, "")
	if got.body["LexiconAttributes"].(map[string]any)["LexemesCount"] != json.Number("1") {
		t.Fatalf("after restart %v", got.body)
	}
}

// Earlier releases kept lexicons as shared catalog rows with no derived attributes
// and checked fewer rules, so every lexicon they accepted must still start.
func TestPollyLegacyRowsAreMigrated(t *testing.T) {
	h := newHarness(t, polly)
	const ns = `xmlns="http://www.w3.org/2005/01/pronunciation-lexicon"`
	legacy := map[string]struct {
		content  string
		modified any // stored LastModified, nil when the row has none
		lexemes  string
	}{
		"plain":        {lexicon("ipa", "en-US", pollyEntry), "2026-11-01T00:00:00Z", "1"},
		"noversion":    {`<lexicon ` + ns + ` alphabet="ipa" xml:lang="en-US">` + pollyEntry + `</lexicon>`, "2026-11-01T00:00:00Z", "1"},
		"trailing":     {lexicon("x-sampa", "en-GB", pollyEntry) + "<unclosed", "2026-11-01T00:00:00Z", "1"},
		"phonemealpha": {lexicon("ipa", "en-US", `<lexeme><grapheme>x</grapheme><phoneme alphabet="cmu">k</phoneme></lexeme>`), "2026-11-01T00:00:00Z", "1"},
		"nested":       {lexicon("ipa", "en-US", `<lexeme><grapheme>x</grapheme><alias>a<b>c</b></alias></lexeme>`), "2026-11-01T00:00:00Z", "1"},
		"nomodified":   {lexicon("ipa", "en-US", ""), nil, "0"},
		"bom":          {"\uFEFF" + lexicon("ipa", "en-US", pollyEntry), "2026-11-01T00:00:00Z", "1"},
		"junkbefore":   {"junk" + lexicon("ipa", "en-US", pollyEntry), "2026-11-01T00:00:00Z", "1"},
		"nestedlong":   {lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme><alias>a<b>"+strings.Repeat("c", 150)+"</b></alias></lexeme>"), "2026-11-01T00:00:00Z", "1"},
		"prefixedalph": {`<lexicon version="1.0" ` + ns + ` xmlns:p="urn:p" p:alphabet="ipa" xml:lang="en-US">` + pollyEntry + `</lexicon>`, "2026-11-01T00:00:00Z", "1"},
	}
	for name, row := range legacy {
		arn := "arn:aws:polly:ap-northeast-1:000000000000:lexicon/" + name
		attributes := map[string]any{"LexiconArn": arn}
		document := map[string]any{"Name": name, "Content": row.content}
		if row.modified != nil {
			attributes["LastModified"] = row.modified
		}
		document["LexiconAttributes"], document["Attributes"] = attributes, attributes
		encoded, _ := json.Marshal(document)
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('polly','ap-northeast-1','lexicon','','%s','%s','%s','%s','{}',%d,1)`, name, name, arn, strings.ReplaceAll(string(encoded), "'", "''"), len(name)+10))
	}
	restarted, err := New(h.db, h.engine.cfg, []*Service{polly})
	if err != nil {
		t.Fatal("a lexicon the previous release accepted stopped start-up:", err)
	}
	h.engine = restarted
	for name, row := range legacy {
		got := h.regional("ap-northeast-1", "GET", "/v1/lexicons/"+name, nil)
		expect(t, got, 200, "")
		attrs := got.body["LexiconAttributes"].(map[string]any)
		wantTime := json.Number("1793491200")
		if row.modified == nil {
			wantTime = json.Number("1793966400") // the engine clock, not the wall clock
		}
		if got.body["Lexicon"].(map[string]any)["Content"] != row.content || attrs["LexemesCount"] != json.Number(row.lexemes) || attrs["LastModified"] != wantTime {
			t.Fatalf("%s migrated as %v", name, got.body)
		}
		if size := json.Number(fmt.Sprint(utf8.RuneCountInString(row.content))); attrs["Size"] != size {
			t.Fatalf("%s migrated with Size %v, want %s", name, attrs["Size"], size)
		}
	}
	// Served as stored; a new PutLexicon applies the current rules.
	expect(t, h.regional("ap-northeast-1", "PUT", "/v1/lexicons/noversion", map[string]any{"Content": legacy["noversion"].content}), 400, "InvalidLexiconException")
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='polly'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("legacy rows left: %d %v", left, err)
	}
	// A row the previous release could not have written never stops start-up:
	// it is kept untouched and is not served.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		VALUES('polly','us-east-1','lexicon','','bad','bad','arn:x','{"Content":"nope"}','{}',99,1),
		('polly','us-east-1','lexicon','','dmg','dmg','arn:y','not json','{}',100,1)`)
	for i, content := range []string{
		lexicon("arpabet", "en-US", pollyEntry),
		lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme></lexeme>"),
		lexicon("ipa", "en-US", "<lexeme><grapheme>x</grapheme><alias>"+strings.Repeat("w", 101)+"</alias></lexeme>"),
	} {
		document, _ := json.Marshal(map[string]any{"Content": content})
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('polly','us-east-1','lexicon','','x%d','x%d','arn:x%d','%s','{}',%d,1)`, i, i, i, document, 200+i))
	}
	previous, logged := log.Writer(), new(bytes.Buffer)
	log.SetOutput(logged)
	restarted, err = New(h.db, h.engine.cfg, []*Service{polly})
	log.SetOutput(previous)
	if err != nil {
		t.Fatal("an unreadable legacy row stopped start-up:", err)
	}
	h.engine = restarted
	// Every row left behind is named in the log with its Region.
	for _, name := range []string{"bad", "dmg", "x0", "x1", "x2"} {
		if !slices.ContainsFunc(strings.Split(logged.String(), "\n"), func(line string) bool {
			return strings.Contains(line, name) && strings.Contains(line, "us-east-1")
		}) {
			t.Errorf("the log does not name the kept row %s:\n%s", name, logged)
		}
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='polly'").Scan(&left); err != nil || left != 5 {
		t.Fatalf("unreadable rows were changed: %d %v", left, err)
	}
	expect(t, h.rest("polly", "GET", "/v1/lexicons/bad", nil), 404, "LexiconNotFoundException")
}

// A byte order mark before the XML declaration is accepted, as it was by the previous release.
func TestPollyAcceptsAByteOrderMark(t *testing.T) {
	h := newHarness(t, polly)
	content := "\uFEFF" + lexicon("ipa", "en-US", pollyEntry)
	expect(t, pollyPut(h, "bom", content), 200, "")
	got := h.rest("polly", "GET", "/v1/lexicons/bom", nil)
	expect(t, got, 200, "")
	if got.body["Lexicon"].(map[string]any)["Content"] != content {
		t.Fatalf("the lexicon was not returned exactly as stored, with its byte order mark: %q", got.body["Lexicon"])
	}
	if size := json.Number(fmt.Sprint(utf8.RuneCountInString(content))); got.body["LexiconAttributes"].(map[string]any)["Size"] != size {
		t.Fatalf("Size %v, want %s", got.body["LexiconAttributes"].(map[string]any)["Size"], size)
	}
}

func TestPollyAuthorization(t *testing.T) {
	h := newHarness(t, polly)
	expect(t, pollyPut(h, "W3C", lexicon("ipa", "en-US", pollyEntry)), 200, "")
	arn := "arn:aws:polly:us-east-1:000000000000:lexicon/W3C"
	h.policy.calls = nil
	h.rest("polly", "GET", "/v1/lexicons", nil)
	h.rest("polly", "GET", "/v1/lexicons/W3C", nil)
	if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin polly:ListLexicons *|simulator-admin polly:GetLexicon "+arn {
		t.Fatalf("authorization calls %s", got)
	}
	before := h.rest("polly", "GET", "/v1/lexicons/W3C", nil).raw
	for _, action := range []string{"PutLexicon", "GetLexicon", "DeleteLexicon", "ListLexicons"} {
		h.policy.deny["polly:"+action] = true
	}
	// A denied caller learns nothing: missing names answer like present ones.
	for _, name := range []string{"W3C", "missing"} {
		expect(t, pollyPut(h, name, lexicon("ipa", "ja-JP", "")), 403, "")
		expect(t, h.rest("polly", "GET", "/v1/lexicons/"+name, nil), 403, "")
		expect(t, h.rest("polly", "DELETE", "/v1/lexicons/"+name, nil), 403, "")
	}
	expect(t, h.rest("polly", "GET", "/v1/lexicons", nil), 403, "")
	h.policy.deny = map[string]bool{"polly:GetLexicon " + arn: true}
	expect(t, h.rest("polly", "GET", "/v1/lexicons/W3C", nil), 403, "")
	h.policy.deny = map[string]bool{}
	if h.rest("polly", "GET", "/v1/lexicons/W3C", nil).raw != before || pollyRows(t, h) != 1 {
		t.Fatal("a denied call changed state")
	}
}

func TestPollySynthesisAndVoicesAreRefused(t *testing.T) {
	h := newHarness(t, polly)
	for _, call := range []struct{ method, path string }{
		{"POST", "/v1/speech"}, {"GET", "/v1/voices"}, {"POST", "/v1/synthesisTasks"},
		{"GET", "/v1/synthesisTasks"}, {"GET", "/v1/synthesisTasks/abc"},
	} {
		r := h.rest("polly", call.method, call.path, map[string]any{"Text": "hi", "VoiceId": "Joanna", "OutputFormat": "mp3", "OutputS3BucketName": "b"})
		if call.method == "GET" {
			r = h.rest("polly", call.method, call.path, nil)
		}
		expect(t, r, 501, "UnknownOperationException")
	}
	if pollyRows(t, h) != 0 {
		t.Fatal("a refused call stored state")
	}
}

func TestPollyPutStorageFailuresAreAtomic(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{polly})
		if err != nil {
			t.Fatal(err)
		}
		b := e.bindings[0]
		return func(ctx context.Context) error {
			q := &request{e: e, b: b, op: b.ops["PutLexicon"], official: b.model.Operations["PutLexicon"], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1",
				input: map[string]any{"Name": "W3C", "Content": lexicon("ipa", "en-US", pollyEntry)}}
			_, err := q.execute()
			return err
		}
	})
}

func TestPollyMigrationStorageFailuresAreAtomic(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		if _, err := newStoreAt(db, time.Now()); err != nil {
			t.Fatal(err)
		}
		document, _ := json.Marshal(map[string]any{"Content": lexicon("ipa", "en-US", pollyEntry)})
		if _, err := db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('polly','us-east-1','lexicon','','old','old','arn:x',?,'{}',3,1)`, string(document)); err != nil {
			t.Fatal(err)
		}
		return func(context.Context) error { return initPolly(db, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) }
	})
}
