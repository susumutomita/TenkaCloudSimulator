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
	for ending, accepted := range map[string]bool{"\n": true, "\r\n": true, "\r": false, "\u2028": false, "\u2029": false} {
		moved := strings.ReplaceAll(base+override+permit, "\n", ending)
		p, err := Parse("test.cedar", []byte(moved), universe)
		if !accepted {
			if want := `unsupported syntax in delegation policy "test.cedar" ` + position; err == nil || err.Error() != want {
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

func TestPermittedStatements(t *testing.T) {
	for _, valid := range []string{
		`forbid (principal, action, resource);`,
		`forbid (principal in Emulator::"tenka", action == Action::"serve", resource in Service::"s3");`,
		`forbid (principal is Emulator, action in Action::"serve", resource is Service);`,
		`forbid (principal is Emulator in Emulator::"tenka", action in [Action::"serve", Action::"expose"], resource is Operation in Service::"codebuild");`,
		`forbid (principal, action, resource) when { principal == Emulator::"tenka" } unless { action != Action::"serve" };`,
		`forbid (principal, action, resource) when { resource in principal && !(resource is Service) || !([Service::"s3"].contains(resource)) };`,
		`forbid (principal, action, resource) when { resource in [Service::"s3", Service::"iam"] && resource is Service in [Service::"s3"] && resource is Service in resource };`,
		`forbid (principal, action, resource) when { ![Service::"s3", Service::"iam"].contains(resource) };`,
		"forbid(principal,action,resource)when{resource==Service::\"s3\"};",
		"\tforbid // \"所有者\"\u3000e\u0301\u00a0🚀 /* { ' \\ \ufffd\r\n\t( principal ,\taction , resource )\r\n when { resource // }\n == Service // a\n :: // b\n \"s3\" } ;// the end",
	} {
		if at := refused([]byte(base + valid)); at >= 0 {
			t.Errorf("%s: refused at %q", valid, (base + valid)[at:])
		}
	}
}

// The subset leaves out valid Cedar on purpose: numbers, attributes, patterns,
// extension calls and escapes can mean something else to another Cedar tool.
// The mark ‸ stands in front of the refused text.
func TestEverythingElseIsRefused(t *testing.T) {
	const head = `forbid (principal == Emulator::"tenka", action, resource) `
	for name, text := range map[string]string{
		"annotation":              `‸@id("one") forbid (principal, action, resource);`,
		"other effect":            `‸allow (principal, action, resource);`,
		"wrong order":             `forbid (‸action, principal, resource);`,
		"missing resource":        `forbid (principal, action‸);`,
		"second comma":            `forbid (principal, action, resource‸,);`,
		"no semicolon":            `forbid (principal, action, resource) ‸`,
		"slot":                    `forbid (principal == ‸?principal, action, resource);`,
		"slot in":                 `forbid (principal, action, resource in ‸?resource);`,
		"principal list":          `forbid (principal in ‸[Emulator::"aws"], action, resource);`,
		"resource list":           `forbid (principal, action, resource in ‸[Service::"s3"]);`,
		"action kind":             `forbid (principal, action ‸is Action, resource);`,
		"equal action list":       `forbid (principal, action == ‸[Action::"serve"], resource);`,
		"parentheses in a scope":  `forbid (principal, action, resource == ‸(Service::"s3"));`,
		"not in a scope":          `forbid (principal, action, resource ‸!= Service::"s3");`,
		"nested type":             `forbid (principal, action, resource is Service‸::Other);`,
		"entity without a name":   `forbid (principal, action, resource == Service‸);`,
		"entity with a word":      `forbid (principal, action, resource == Service::‸s3);`,
		"text as a type":          `forbid (principal, action, resource is ‸"Service");`,
		"no colons":               `forbid (principal, action, resource == Service‸"s3");`,
		"type in a list":          `forbid (principal is Emulator in ‸[Emulator::"aws"], action, resource);`,
		"action in a variable":    `forbid (principal, action in action‸, resource);`,
		"open action list":        `forbid (principal, action in [Action::"serve", resource‸);`,
		"empty action list":       `forbid (principal, action in [‸], resource);`,
		"trailing comma":          `forbid (principal, action in [Action::"serve", ‸], resource);`,
		"variable in a list":      `forbid (principal, action in [action‸], resource);`,
		"other clause":            head + `‸if { resource == Service::"s3" };`,
		"empty condition":         head + `when { ‸};`,
		"open condition":          head + `when { resource == Service::"s3" ‸; };`,
		"boolean":                 head + `when { ‸true };`,
		"variable alone":          head + `when { resource ‸};`,
		"entity alone":            head + `when { Service::"s3" ‸};`,
		"list alone":              head + `when { [Service::"s3"] ‸};`,
		"text":                    head + `when { ‸"a" == "a" };`,
		"pattern":                 head + `when { ‸"ssm" like "s*" };`,
		"like":                    head + `when { resource ‸like "s*" };`,
		"attribute":               head + `when { resource‸.tier == Service::"s3" };`,
		"index":                   head + `when { resource‸["tier"] == Service::"s3" };`,
		"has":                     head + `when { resource ‸has tier };`,
		"tag":                     head + `when { resource‸.hasTag("tier") };`,
		"context alone":           head + `when { context ‸== Service::"s3" };`,
		"context":                 head + `when { context‸.tier == Service::"s3" };`,
		"number":                  head + `when { ‸1 == 1 };`,
		"negative number":         head + `when { ‸-1 < 0 };`,
		"order":                   head + `when { resource ‸< Service::"s3" };`,
		"sum":                     head + `when { resource ‸+ resource == resource };`,
		"record":                  head + `when { ‸{a: resource} == resource };`,
		"if":                      head + `when { ‸if resource == resource then resource == resource else resource == resource };`,
		"extension":               head + `when { decimal‸("+1.0") == decimal("1.0") };`,
		"two negations":           head + `when { !‸!(resource == Service::"s3") };`,
		"not without parentheses": head + `when { !‸resource == Service::"s3" };`,
		"chain":                   head + `when { resource == Service::"s3" ‸== resource };`,
		"parentheses as a value":  head + `when { (resource ‸) == Service::"s3" };`,
		"test as a value":         head + `when { (resource == Service::"s3") ‸== resource };`,
		"missing operand":         head + `when { resource == ‸};`,
		"missing test":            head + `when { resource == Service::"s3" && ‸};`,
		"equal list":              head + `when { resource == ‸[Service::"s3"] };`,
		"empty list":              head + `when { [‸].contains(resource) };`,
		"other method":            head + `when { [Service::"s3"].‸containsAll([Service::"s3"]) };`,
		"contains of a test":      head + `when { [Service::"s3"].contains(resource ‸== resource) };`,
		"contains without a list": head + `when { resource‸.contains(resource) };`,
		"result of contains":      head + `when { [Service::"s3"].contains(resource) ‸== resource };`,
		"open list":               head + `when { [Service::"s3" ‸.contains(resource) };`,
		"later variable":          head + `when { [Service::"s3", resource‸].contains(resource) };`,
		"mixed list":              head + `when { [Service::"s3", ‸1].contains(resource) };`,
		"single and":              head + `when { resource == resource ‸& resource == resource };`,
		"single or":               head + `when { resource == resource ‸| resource == resource };`,
		"assignment":              head + `when { resource ‸= resource };`,
		"escape":                  head + `when { resource == Service::‸"s\x33" };`,
		"escaped quote":           head + `when { resource == Service::‸"s3\"" };`,
		"open string":             head + `when { resource == Service::‸"s3 };`,
		"tab in a string":         head + "when { resource == Service::‸\"s\t3\" };",
		"string over two lines":   head + "when { resource == Service::‸\"s\n3\" };",
		"single quotes":           head + `when { resource == Service::‸'s3' };`,
		"split colons":            head + `when { resource == Service‸: :"s3" };`,
		"block comment":           head + `‸/* unless { resource == resource } */;`,
		"wide letter":             `forbid (principal, action, resource is ‸é);`,
		"wide space":              "forbid‸\u00a0(principal, action, resource);",
		"line separator":          "forbid‸\u2028(principal, action, resource);",
		"byte order mark":         "‸\ufeffforbid (principal, action, resource);",
		"form feed":               "forbid‸\f(principal, action, resource);",
		"vertical tab":            "forbid‸\v(principal, action, resource);",
		"return":                  "forbid‸\r(principal, action, resource);",
		"return in a comment":     "// a‸\rforbid (principal, action, resource);",
		"return in a string":      "forbid (principal, action, resource == Service::\"s‸\r3\");",
		"two returns":             "‸\r\r\nforbid (principal, action, resource);",
		"separator in a comment":  "// move‸\u2028forbid (principal, action, resource);",
		"paragraph in a comment":  "// move‸\u2029forbid (principal, action, resource);",
		"line separator in text":  "forbid (principal, action, resource == Service::\"s‸\u20283\");",
		"right to left override":  "// ‸\u202e\n",
		"right to left isolate":   "// ‸\u2067\n",
		"zero width space":        "// ‸\u200b\n",
		"byte order mark later":   "// ‸\ufeff\n",
		"soft hyphen":             "// ‸\u00ad\n",
		"private character":       "// ‸\ue000\n",
		"NUL":                     "// ‸\x00\n",
		"NUL in a string":         "forbid (principal, action, resource == Service::\"‸\x00\");",
		"delete":                  "// ‸\x7f\n",
		"next line":               "// ‸\u0085\n",
		"terminal escape":         "// ‸\x1b[2J\n",
		"half a letter":           "// 所‸\xe6\n",
	} {
		before, after, _ := strings.Cut(text, "‸")
		document := []byte(base + before + after)
		if at := refused(document); at != len(base+before) {
			t.Errorf("%s: refused at %d, want %d", name, at-len(base), len(before))
		}
		if _, err := Parse("test.cedar", document, universe); err == nil || !strings.HasPrefix(err.Error(), `unsupported syntax in delegation policy "test.cedar" at line:column 2:`) {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

func TestReservedWordsAreNoTypes(t *testing.T) {
	for _, word := range []string{"__cedar", "else", "false", "has", "if", "in", "is", "like", "then", "true"} {
		for _, text := range []string{`resource is ‸` + word + ` };`, `resource == ‸` + word + `::"x" };`, `‸` + word + `::"x" == resource };`, `resource in [‸` + word + `::"x"] };`} {
			before, after, _ := strings.Cut(base+`forbid (principal, action, resource) when { `+text, "‸")
			if at := refused([]byte(before + after)); at != len(before) {
				t.Errorf("%s: refused at %d, want %d", text, at, len(before))
			}
		}
	}
	for _, word := range []string{"principal", "when", "context", "_", "iff", "T1"} {
		if _, err := Parse("test.cedar", []byte(base+`forbid (principal, action, resource == `+word+`::"x");`), universe); err == nil || !strings.Contains(err.Error(), "unknown name "+word+`::"x"`) {
			t.Errorf("%s: error %v", word, err)
		}
	}
}

func TestParenthesesAreBounded(t *testing.T) {
	nested := func(depth int) []byte {
		return []byte(base + `forbid (principal, action, resource) when { ` + strings.Repeat("(", depth) + `resource == Feature::"stack.extension"` + strings.Repeat(")", depth) + ` && (resource == resource) };`)
	}
	if _, err := Parse("test.cedar", nested(16), universe); err != nil {
		t.Error(err)
	}
	if at := refused(nested(17)); at != strings.Index(string(nested(17)), "((")+16 {
		t.Errorf("refused at %d", at)
	}
}

func TestTheTestsOfAStatementAreBounded(t *testing.T) {
	const one = `resource == Feature::"stack.extension"`
	statement := func(conditions string) string {
		return "forbid (principal, action, resource) when { " + conditions + " };\n"
	}
	for name, full := range map[string]string{
		"or":          strings.Repeat(one+" || ", 99) + one,
		"and":         strings.Repeat(one+" && ", 99) + one,
		"clauses":     strings.Repeat(one+" } unless { ", 99) + one,
		"parentheses": strings.Repeat("!("+one+") && ", 99) + "((" + one + "))",
		"lists":       strings.Repeat(`[Service::"s3"].contains(resource) || `, 99) + one,
	} {
		// The count starts again with each statement.
		if at := refused([]byte(base + statement(full) + statement(full))); at >= 0 {
			t.Errorf("%s: refused at %d", name, at)
		}
		document := base + statement(full+" && resource is Service")
		if at := refused([]byte(document)); at != strings.Index(document, "resource is Service") {
			t.Errorf("%s: one more test: refused at %d", name, at)
		}
	}
	names := strings.Repeat(`Service::"s3", `, 2000) + `Service::"s3"`
	if _, err := Parse("test.cedar", []byte(base+`forbid (principal == Emulator::"tenka", action, resource) when { resource in [`+names+`] };`), universe); err != nil {
		t.Error(err)
	}
}

// The conditions decide the same with cedar-policy 4.16.0.
func TestConditionsSelectTheOwner(t *testing.T) {
	for condition, moved := range map[string][]string{
		`resource == Service::"s3"`:                                                                            {"s3"},
		`resource != Service::"s3"`:                                                                            {"*", "codebuild", "dynamodb", "ec2", "iam"},
		`resource in Service::"codebuild"`:                                                                     {"codebuild", "codebuild:CreateProject", "codebuild:ListProjects"},
		`resource in [Service::"s3", Service::"iam"]`:                                                          {"iam", "s3"},
		`[Service::"s3", Service::"codebuild"].contains(resource)`:                                             {"codebuild", "s3"},
		`resource is Operation`:                                                                                {"codebuild:CreateProject", "codebuild:ListProjects"},
		`resource is Service in Service::"codebuild"`:                                                          {"codebuild"},
		`resource is Operation in [Service::"s3", Service::"codebuild"]`:                                       {"codebuild:CreateProject", "codebuild:ListProjects"},
		`resource == Service::"s3" || resource == Service::"iam" && action == Action::"provision"`:             {"s3"},
		`(resource == Service::"s3" || resource == Service::"iam") && action == Action::"serve"`:               {"iam", "s3"},
		`!(resource is Operation) && ![Service::"s3", Service::"iam", Service::"ec2"].contains(resource)`:      {"*", "codebuild", "dynamodb"},
		`action == Action::"provision" || resource == Service::"s3" // || resource == Service::"iam"` + "\n":   {"s3"},
		`Operation::"codebuild:ListProjects" in resource && principal in [Emulator::"aws", Emulator::"tenka"]`: {"codebuild", "codebuild:ListProjects"},
	} {
		if strings.Contains(condition, "!=") {
			condition += " && resource is Service"
		}
		moves := ` when { ` + condition + ` } when { action == Action::"serve" };`
		rows, err := parse(t, base+`forbid (principal == Emulator::"aws", action, resource)`+moves+`permit (principal == Emulator::"tenka", action, resource)`+moves).Table()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			if row.Owner == Tenka {
				got = append(got, row.Resource)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, moved) {
			t.Errorf("%s: moved %v, want %v", condition, got, moved)
		}
	}
}

// The scope leaves the principal open, so only the condition tells the two
// owners apart.
func TestConditionsOnThePrincipalSelectTheOwner(t *testing.T) {
	const open = `permit (principal, action in [Action::"serve", Action::"provision"], resource) `
	for condition, want := range map[string]Owner{
		`when { principal == Emulator::"aws" }`:            AWS,
		`when { principal != Emulator::"aws" }`:            Tenka,
		`unless { principal == Emulator::"tenka" }`:        AWS,
		`when { [Emulator::"tenka"].contains(principal) }`: Tenka,
	} {
		if owner, err := parse(t, open+condition+";").Serve("s3"); owner != want || err != nil {
			t.Errorf("%s: serve s3: %q %v, want %q", condition, owner, err, want)
		}
	}
}

func TestPositionsCountLinesAndCharacters(t *testing.T) {
	for document, want := range map[string]string{
		"\x00": "1:1", "\n\x00": "2:1", "// 所有者\x00": "1:7", "\r\n\r\n /*": "3:2", base + "\x00": "2:1", base + "// 所\n  $": "3:3", "permit (": "1:9", "permit (principal == Emulator::\"所\" $": "1:36",
	} {
		_, err := Parse("test\n.cedar", []byte(document), universe)
		if want := `unsupported syntax in delegation policy "test\n.cedar" at line:column ` + want; err == nil || err.Error() != want {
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
