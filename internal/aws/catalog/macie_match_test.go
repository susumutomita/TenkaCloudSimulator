package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func macieTestCriteria(t *testing.T, document map[string]any) *macieCriteria {
	t.Helper()
	c, err := macieCriteriaFrom(document)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMacieMatcherAppliesKeywordsDistanceAndIgnoreWords(t *testing.T) {
	list := func(words ...string) []any {
		var out []any
		for _, word := range words {
			out = append(out, word)
		}
		return out
	}
	for _, c := range []struct {
		name     string
		criteria map[string]any
		text     string
		want     int
	}{
		{"every successive match counts", map[string]any{"regex": `\d{3}`}, "123 456789 12", 3},
		{"an empty match is no occurrence", map[string]any{"regex": `x*`}, "abc", 0},
		{"anchors bind to the file, not to a line", map[string]any{"regex": `^id`}, "id\nid\nid", 1},
		{"a keyword before the match admits it", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "pin 1234", 1},
		{"no keyword, no occurrence", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "code 1234", 0},
		{"a keyword after the match does not count", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "1234 pin", 0},
		{"a keyword must be complete before the match starts", map[string]any{"regex": `in\d{4}`, "keywords": list("pin")}, "pin1234", 0},
		{"a keyword may end where the match starts", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "pin1234", 1},
		{"keywords ignore case", map[string]any{"regex": `\d{4}`, "keywords": list("PiN")}, "pIn 1234", 1},
		{"any keyword suffices", map[string]any{"regex": `\d{4}`, "keywords": list("code", "pin")}, "pin 1234", 1},
		{"the end of the match is exactly the distance away", map[string]any{"regex": `\d{4}`, "keywords": list("pin"), "maximumMatchDistance": int64(6)}, "pin: 1234", 1},
		{"the end of the match is one character too far", map[string]any{"regex": `\d{4}`, "keywords": list("pin"), "maximumMatchDistance": int64(5)}, "pin: 1234", 0},
		{"the default distance is 50", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "pin" + strings.Repeat(" ", 46) + "1234", 1},
		{"the default distance is not 51", map[string]any{"regex": `\d{4}`, "keywords": list("pin")}, "pin" + strings.Repeat(" ", 47) + "1234", 0},
		{"distance counts characters, not bytes", map[string]any{"regex": `\d{4}`, "keywords": list("pin"), "maximumMatchDistance": int64(6)}, "pin：é1234", 1},
		{"the nearest earlier keyword decides", map[string]any{"regex": `\d{4}`, "keywords": list("pin"), "maximumMatchDistance": int64(5)}, "pin ........ pin 1234", 1},
		{"overlapping keyword occurrences are all seen", map[string]any{"regex": `\d`, "keywords": list("aaa"), "maximumMatchDistance": int64(1)}, "aaaa1", 1},
		{"a keyword inside a longer keyword still ends", map[string]any{"regex": `\d`, "keywords": list("abcd", "bcx"), "maximumMatchDistance": int64(1)}, "abcd1", 1},
		{"multi-byte keywords fold case", map[string]any{"regex": `\d{2}`, "keywords": list("ÉCOLE")}, "école 42", 1},
		{"an ignore word inside the match drops it", map[string]any{"regex": `[A-Z]+-\d+`, "ignoreWords": list("TEST")}, "TEST-1 PROD-2", 1},
		{"ignore words are case sensitive", map[string]any{"regex": `[A-Za-z]+-\d+`, "ignoreWords": list("TEST")}, "test-1 PROD-2", 2},
		{"an ignore word outside the match is irrelevant", map[string]any{"regex": `\d+`, "ignoreWords": list("TEST")}, "TEST 1", 1},
		{"case-insensitive groups work", map[string]any{"regex": `(?i)emp-\d`}, "EMP-1 emp-2", 2},
	} {
		if got := len(macieTestCriteria(t, c.criteria).occurrences(c.text)); got != c.want {
			t.Errorf("%s: %d occurrences, want %d", c.name, got, c.want)
		}
	}
}

func TestMacieRegexRefusesWhatMacieOrRE2DoNotSupport(t *testing.T) {
	for expression, fragment := range map[string]string{
		`(\d{3})-\d`:     "capturing group",
		`(?P<n>\d)`:      "capturing group",
		`a(?:b(c))`:      "capturing group",
		`\d(?=x)`:        "RE2",
		`(?<!x)\d`:       "RE2",
		`(\d)\1`:         "RE2",
		`[`:              "RE2",
		`\d{1,1001}`:     "RE2",
		`(?:a{1000}){3}`: "RE2",
		// A program over 1,000 instructions is refused: this one has 1,003.
		`a{1000}`: "1000",
		// The review's expression: thirty-nine bounded repeats of a thousand.
		strings.Repeat(`[a-z]{0,1000}`, 39) + `X`: "more than 1000",
		`(?:[a-z]{0,100}){5}X`:                    "more than 1000",
	} {
		_, _, err := macieRegex(expression)
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%s: %v, want a refusal naming %s", expression, err, fragment)
		}
	}
	for _, expression := range []string{`(?:ab)+`, `(?i)x`, `[A-Z]{2}-\d{4,}`, `\bword\b`, `a{997}`, `\d{100,}`} {
		if _, _, err := macieRegex(expression); err != nil {
			t.Errorf("%s: %v", expression, err)
		}
	}
}

func TestMacieSeverityFollowsTheHighestReachedThreshold(t *testing.T) {
	level := func(threshold any, severity string) any {
		return map[string]any{"occurrencesThreshold": threshold, "severity": severity}
	}
	stored := macieTestCriteria(t, map[string]any{"regex": "a", "severityLevels": []any{level(json.Number("2"), "LOW"), level(json.Number("5"), "MEDIUM"), level(json.Number("9"), "HIGH")}})
	for count, want := range map[int]int64{0: 0, 1: 0, 2: 1, 4: 1, 5: 2, 8: 2, 9: 3, 100: 3} {
		if got := stored.severity(count); got != want {
			t.Errorf("%d occurrences: severity %d, want %d", count, got, want)
		}
	}
	if got := macieTestCriteria(t, map[string]any{"regex": "a"}).severity(1); got != 2 {
		t.Errorf("default severity %d, want Medium", got)
	}
	// Levels a previous release stored without order checks still resolve to the highest reached.
	unordered := macieTestCriteria(t, map[string]any{"regex": "a", "severityLevels": []any{level(int64(3), "HIGH"), level(int64(1), "LOW")}})
	if unordered.severity(2) != 1 || unordered.severity(3) != 3 {
		t.Error("unordered levels")
	}
	// A stored threshold of zero cannot make a finding out of no occurrence.
	zero := macieTestCriteria(t, map[string]any{"regex": "a", "severityLevels": []any{level(int64(0), "HIGH")}})
	if result, _, _ := macieClassify(context.Background(), "bbb", []*macieCriteria{zero}); result != nil {
		t.Error("a finding without an occurrence")
	}
}

func TestMacieClassifyLocatesAtMostFifteenOccurrencesPerFinding(t *testing.T) {
	digits := macieTestCriteria(t, map[string]any{"regex": `\d`})
	digits.name = "digits"
	letters := macieTestCriteria(t, map[string]any{"regex": `[a-z]`, "severityLevels": []any{map[string]any{"occurrencesThreshold": int64(1), "severity": "HIGH"}}})
	letters.name = "letters"
	absent := macieTestCriteria(t, map[string]any{"regex": `#`})
	text := strings.Repeat("1", 14) + "\n" + "ab\ncd"
	result, severity, _ := macieClassify(context.Background(), text, []*macieCriteria{digits, absent, letters})
	if severity != 3 || result["additionalOccurrences"] != true || at(result, "customDataIdentifiers.totalCount") != int64(18) {
		t.Fatalf("%v severity %d", result, severity)
	}
	detections := at(result, "customDataIdentifiers.detections").([]any)
	if len(detections) != 2 || at(detections, "0.name") != "digits" || at(detections, "1.name") != "letters" || at(detections, "1.count") != int64(4) {
		t.Fatalf("detections %v", detections)
	}
	first, second := at(detections, "0.occurrences.lineRanges").([]any), at(detections, "1.occurrences.lineRanges").([]any)
	if len(first) != 14 || len(second) != 1 || fmt.Sprint(second[0]) != "map[end:2 start:2 startColumn:1]" {
		t.Fatalf("locations %d and %v", len(first), second)
	}
	// An identifier with occurrences but no location left reports its count without occurrences.
	result, _, _ = macieClassify(context.Background(), strings.Repeat("1", 15)+"a", []*macieCriteria{digits, letters})
	if _, has := at(result, "customDataIdentifiers.detections.1").(map[string]any)["occurrences"]; has || result["additionalOccurrences"] != true {
		t.Fatalf("sixteenth location %v", result)
	}
	if result, _, _ := macieClassify(context.Background(), strings.Repeat("1", 15), []*macieCriteria{digits}); result["additionalOccurrences"] != false || len(at(result, "customDataIdentifiers.detections.0.occurrences.lineRanges").([]any)) != 15 {
		t.Fatalf("fifteen locations %v", result)
	}
}

func TestMacieLineRangeCountsLinesAndCharacters(t *testing.T) {
	text := "één 12\r\nline two A\nB end\n"
	for _, c := range []struct {
		match string
		want  string
	}{
		{"12", "map[end:1 start:1 startColumn:5]"},
		{"two", "map[end:2 start:2 startColumn:6]"},
		{"A\nB", "map[end:3 start:2 startColumn:10]"},
		{"end\n", "map[end:3 start:3 startColumn:3]"},
		{"één", "map[end:1 start:1 startColumn:1]"},
	} {
		start := strings.Index(text, c.match)
		if got := fmt.Sprint(macieLineRange(text, []int{start, start + len(c.match)})); got != c.want {
			t.Errorf("%q: %s, want %s", c.match, got, c.want)
		}
	}
}

func TestMacieClassifiableObjectsAreUnstructuredTextByExtension(t *testing.T) {
	for key, want := range map[string]bool{
		"a.txt": true, "dir/b.html": true, "c.htm": true, "d.xml": true, "e.yaml": true, "f.yml": true, "dir.txt/g.yml": true,
		"h.csv": false, "i.json": false, "j.jsonl": false, "k.tsv": false, "l.pdf": false, "m": false, "txt": false, "n.TXT": false, "dir.txt/o": false, "p.txt.gz": false,
		"dir.txt/": false, ".txt": false, "dir/.yml": false, "a.b.txt/": false, "": false,
	} {
		if macieClassifiable(key) != want {
			t.Errorf("%s classifiable = %v", key, !want)
		}
	}
	if macieExtension("a/b.tar.gz") != "gz" || macieExtension("a.b/c") != "" || macieExtension(".hidden") != "" || macieExtension("x.hidden.txt") != "txt" || macieExtension("a.") != "" {
		t.Error("extension")
	}
}
