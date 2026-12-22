package delegation

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestLineEndingsDoNotHideStatements(t *testing.T) {
	const (
		override = "// Services that moved\nforbid (principal == Emulator::\"aws\", action == Action::\"serve\", resource == Service::\"s3\");\n"
		permit   = "permit (principal == Emulator::\"tenka\", action == Action::\"serve\", resource == Service::\"s3\");\n"
	)
	position := fmt.Sprintf("at line:column 1:%d", len(base)) // the end of the first statement
	for ending, accepted := range map[string]bool{"\n": true, "\r\n": true, "\r": false} {
		moved := strings.ReplaceAll(base+override+permit, "\n", ending)
		p, err := Parse("test.cedar", []byte(moved), universe)
		if !accepted {
			if want := `invalid delegation policy "test.cedar" ` + position; err == nil || err.Error() != want {
				t.Errorf("%q: error %v, want %s", ending, err, want)
			}
		} else if err != nil {
			t.Errorf("%q: %v", ending, err)
		} else if owner, err := p.Serve("s3"); owner != Tenka || err != nil {
			t.Errorf("%q: serve s3: %q %v", ending, owner, err)
		}
		orphan := strings.ReplaceAll(base+override, "\n", ending)
		message := `no emulator may serve Service::"s3"`
		if !accepted {
			message = position
		}
		if _, err := Parse("test.cedar", []byte(orphan), universe); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("%q without the permit: error %v, want %q", ending, err, message)
		}
	}
}

// Each document is one condition of a statement that moves nothing.
func TestOnlyTheCedarGrammarIsAccepted(t *testing.T) {
	const head = `forbid (principal == Emulator::"tenka", action, resource) when { `
	condition := func(text string) []byte { return []byte(base + head + text + " };") }
	for _, valid := range []string{
		"!!!!true", "!!(!!!false)", "!!!!(!!!!true)", "[!!!!true, !!!!false].contains(!!!!true)", "!!!!true || !!!!false && !!!!true", "if !!!!true then !!!!true else !!!!false",
		"----1 == 1", "1 ----- 2 == 3", "1 - ----1 * ----1 == 0", "-(----1) < 0", "(1) ----- 1 == 2", `"a" ----- 1 == 2`, "{a: 1} ----- 1 == 2", "{_a: 1}._a ----- 1 == 2", "{a: 1}.a ----- 1 == 2", `{"a": 1}["a"] ----- 1 == 2`, "if true then ----1 == 1 else false",
		"!(-1 == 1)", "! ! // two of four\n ! !\ttrue", "1 - 2 - 3 - 4 - 5 - 6 < 0",
		`"// no comment" != "/* no comment */"`, `"\"!!!!!" != "\\"`, `"所有者" != "a"`, "true // 所有者 /* !!!!! \"", "true // a\r\n && true", "// \ufffd\n true",
		`"a*b" like "a\*b" && "ab" like "a*"`, `{"if": 1, then: 2}.then <= 2 && 1 >= 1 && 1 > 0 && 0 < 1 && 1 + 1 != 3`, `ip("127.0.0.1").isLoopback() && [] has a == false || true`,
	} {
		if at := refused(condition(valid)); at >= 0 {
			t.Errorf("%s: refused at %q", valid, condition(valid)[at:])
		}
	}
	for _, valid := range []string{"!!!!true", "!!(!!!false)", "1 ----- 2 == 3", "// a /* \" !!!!!\r\n true", `"/* */" == "//"`, "// 所有者\n true"} {
		if _, err := Parse("test.cedar", condition(valid), universe); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
	// The mark ‸ stands in front of the refused character.
	for name, text := range map[string]string{
		"five not":               "!!!!‸!false",
		"five negations":         "----‸-1 < 0",
		"five after an operator": "1 - ----‸-1 < 0",
		"five after a word":      "if ----‸-1 < 0 then true else false",
		"five after then":        "if true then ----‸-1 < 0 else false",
		"five after else":        "if true then true else ----‸-1 < 0",
		"five after in":          "resource in ----‸-1",
		"five with a comment":    "!! // two\n !!‸!true",
		"five in a list":         "[1, ----‸-1].contains(1)",
		"mixed":                  "!‸-1 == 1",
		"mixed the other way":    "-‸!true == 1",
		"block comment":          "true ‸/* forbid (principal, action, resource); */",
		"open block comment":     "true ‸/* a",
		"block after a comment":  "// a\n ‸/* b */ true",
		"division":               "4 ‸/ 2 == 2",
		"remainder":              "4 ‸% 2 == 2",
		"assignment":             "1 ‸= 1",
		"slot":                   "resource == ‸?resource",
		"single and":             "true ‸& true",
		"single or":              "true ‸| true",
		"open string":            "resource == ‸\"a",
		"string over two lines":  "\"a\" == ‸\"a\nb\"",
		"escaped line break":     "\"a\" == ‸\"a\\\nb\"",
		"wide letter":            "‸é == 1",
		"wide space":             "true‸\u00a0",
		"line separator":         "true‸\u2028",
		"byte order mark":        "‸\ufefftrue",
		"form feed":              "true‸\f",
		"vertical tab":           "true‸\v",
		"return":                 "true‸\r && true",
		"return in a comment":    "true // a‸\r && true",
		"return in a string":     "\"a‸\rb\" == \"a\"",
		"two returns":            "true‸\r\r\n",
		"NUL":                    "true ‸\x00",
		"NUL in a comment":       "// ‸\x00\n true",
		"NUL in a string":        "\"‸\x00\" == \"a\"",
		"delete":                 "// ‸\x7f\n true",
		"next line":              "// ‸\u0085\n true",
		"escape":                 "\"‸\x1b[2J\" == \"a\"",
		"half a letter":          "// 所‸\xe6\n true",
		"half a letter in text":  "\"‸\xff\" == \"a\"",
		"quote":                  "‸'a' == 'a'",
		"dollar":                 "‸$a == 1",
	} {
		before, after, _ := strings.Cut(text, "‸")
		document := condition(before + after)
		if at := refused(document); at != len(base+head+before) {
			t.Errorf("%s: refused at %d, want %d", name, at, len(base+head+before))
		}
		if _, err := Parse("test.cedar", document, universe); err == nil || !strings.HasPrefix(err.Error(), `invalid delegation policy "test.cedar" at line:column `) {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestPositionsCountLinesAndCharacters(t *testing.T) {
	for document, want := range map[string]string{
		"\x00": "1:1", "\n\x00": "2:1", "// 所有者\x00": "1:7", "\r\n\r\n /*": "3:2", base + "\x00": "2:1", base + "// 所\n  $": "3:3", "permit (": "1:9", "\"所\" $": "1:5",
	} {
		_, err := Parse("test.cedar", []byte(document), universe)
		if want := `invalid delegation policy "test.cedar" at line:column ` + want; err == nil || err.Error() != want {
			t.Errorf("%q: error %v, want %s", document, err, want)
		}
	}
}

func TestDocumentSizeIsCheckedFirst(t *testing.T) {
	if _, err := Parse("test.cedar", slices.Repeat([]byte{0}, MaxPolicyBytes+1), universe); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error %v", err)
	}
	padded := base + "//" + strings.Repeat(" ", MaxPolicyBytes-len(base)-2)
	if _, err := Parse("test.cedar", []byte(padded), universe); err != nil {
		t.Errorf("%d bytes: %v", len(padded), err)
	}
}
