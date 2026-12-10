package catalog

import (
	"math"
	"strings"
	"testing"
)

func cedarTestEnv() *cedarEnv {
	alice, bob := cedarUID{"User", "alice"}, cedarUID{"User", "bob"}
	staff, all := cedarUID{"Group", "staff"}, cedarUID{"Group", "everyone"}
	photo := cedarUID{"Photo", "p1"}
	return &cedarEnv{
		principal: alice, action: cedarUID{"Action", "view"}, resource: photo,
		context: cedarRecord{"m": int64(0), "m2": int64(math.MinInt64), "mfa": true, "count": int64(3), "ip": "10.0.0.1", "tags": cedarSet{"a", "b"}, "nested": cedarRecord{"depth": int64(2)}},
		entities: cedarEntities{
			alice:                      {attrs: cedarRecord{"age": int64(30), "name": "Alice", "friends": cedarSet{bob}}, parents: []cedarUID{staff}},
			bob:                        {attrs: cedarRecord{"age": int64(17)}},
			staff:                      {attrs: cedarRecord{}, parents: []cedarUID{all}},
			photo:                      {attrs: cedarRecord{"owner": alice, "public": false}},
			cedarUID{"Action", "view"}: {attrs: cedarRecord{}, parents: []cedarUID{{"Action", "readOnly"}}},
		},
	}
}

func cedarEvalWhen(t *testing.T, env *cedarEnv, expr string) (bool, error) {
	t.Helper()
	policy, err := cedarParsePolicy("permit(principal, action, resource) when { " + expr + " };")
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	return env.satisfied(policy)
}

func TestCedarExpressionsFollowCedarSemantics(t *testing.T) {
	env := cedarTestEnv()
	for expr, want := range map[string]bool{
		`true`:                                           true,
		`false || true`:                                  true,
		`1 + 2 * 3 == 7`:                                 true,
		`10 - 2 - 3 == 5`:                                true,
		`-5 < -4 && 3 >= 3 && 3 <= 3 && 4 > 3`:           true,
		`principal.age >= 18`:                            true,
		`principal == User::"alice"`:                     true,
		`principal != User::"bob"`:                       true,
		`principal in Group::"staff"`:                    true,
		`principal in Group::"everyone"`:                 true,
		`principal in [Group::"nobody", Group::"staff"]`: true,
		`principal in Group::"nobody"`:                   false,
		`principal in principal`:                         true,
		`principal is User`:                              true,
		`principal is Group`:                             false,
		`principal is User in Group::"everyone"`:         true,
		`resource.owner == principal`:                    true,
		`resource.public`:                                false,
		`!resource.public`:                               true,
		`principal has age && !(principal has height)`:   true,
		`principal has "name"`:                           true,
		`resource has owner`:                             true,
		`context.mfa && context.count == 3`:              true,
		`context["ip"] like "10.0.*"`:                    true,
		`context.ip like "*.1"`:                          true,
		`context.ip like "10.*.0.*"`:                     true,
		`context.ip like "10.0.0.2"`:                     false,
		`context.ip like "*"`:                            true,
		`"a*b" like "a\*b"`:                              true,
		`"axb" like "a\*b"`:                              false,
		`context.tags.contains("a")`:                     true,
		`context.tags.contains("z")`:                     false,
		`context.tags.containsAll(["a", "b"])`:           true,
		`context.tags.containsAll(["a", "z"])`:           false,
		`context.tags.containsAny(["z", "b"])`:           true,
		`context.tags.containsAny([])`:                   false,
		`[1, 2, 2] == [2, 1]`:                            true,
		`{a: 1, "b": 2} == {b: 2, a: 1}`:                 true,
		`{a: 1} == {a: 2}`:                               false,
		`context.nested.depth == 2`:                      true,
		`(if context.mfa then 1 else 2) == 1`:            true,
		`1 == "1"`:                                       false,
		`User::"alice" == principal`:                     true,
		`resource.owner.age == 30`:                       true,
		`principal.friends.contains(User::"bob")`:        true,
		`principal.friends.contains(User::"alice")`:      false,
		`action in Action::"readOnly"`:                   true,
		`action in Action::"write"`:                      false,
		`"\u{41}\n" == "A\n"`:                            true,
		`9223372036854775807 == 9223372036854775807`:     true,
		`-9223372036854775808 < 0`:                       true,
		`false && principal.height > 1`:                  false,
		`true || principal.height > 1`:                   true,
		`User::"ghost" has name`:                         false,
		`!!true`:                                         true,
		`(1 < 2) == true`:                                true,
	} {
		got, err := cedarEvalWhen(t, env, expr)
		if err != nil || got != want {
			t.Errorf("%s: got %v, %v want %v", expr, got, err, want)
		}
	}
}

func TestCedarEvaluationErrorsAreReportedNotHidden(t *testing.T) {
	env := cedarTestEnv()
	for expr, fragment := range map[string]string{
		`principal.height > 1`:             "does not have the attribute `height`",
		`User::"ghost".age > 1`:            "does not exist",
		`context.missing`:                  "does not have the attribute `missing`",
		`1 + "a" == 2`:                     "expected long",
		`1 && true`:                        "expected bool",
		`true && 1`:                        "expected bool",
		`"a" in User::"alice"`:             "expected an entity",
		`principal in 1`:                   "expected an entity or set",
		`principal in [1]`:                 "set of entities",
		`1.foo`:                            "",
		`context.mfa.contains(1)`:          "expects a set",
		`context.tags.containsAll(1)`:      "expects a set argument",
		`1 like "a"`:                       "expected string",
		`1 is User`:                        "expected an entity",
		`1 has a`:                          "expected an entity or record",
		`1.a`:                              "",
		`if 1 then 2 else 3`:               "expected bool",
		`9223372036854775807 + 1 == 0`:     "overflow",
		`-9223372036854775807 - 2 == 0`:    "overflow",
		`9223372036854775807 * 2 == 0`:     "overflow",
		`-(-9223372036854775807 - 1) == 0`: "overflow",
		`principal.name < 3`:               "expected long",
		`!1`:                               "expected bool",
		`0 - -9223372036854775808 < 0`:     "overflow",
		`context.m - context.m2 < 0`:       "overflow",
		`principal in [principal, 1]`:      "set of entities",
		`principal in [User::"nobody", 1]`: "set of entities",
		`1`:                                "expected bool",
	} {
		policy, err := cedarParsePolicy("permit(principal, action, resource) when { " + expr + " };")
		if err != nil {
			if fragment != "" {
				t.Errorf("%s did not parse: %v", expr, err)
			}
			continue
		}
		ok, err := env.satisfied(policy)
		if ok || err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%s: got %v, %v want error containing %q", expr, ok, err, fragment)
		}
	}
}

func TestCedarRefusesConstructsOutsideTheSubset(t *testing.T) {
	for src, fragment := range map[string]string{
		`@id("x") permit(principal, action, resource);`:                                                                 "annotations",
		`permit(principal == ?principal, action, resource);`:                                                            "slots",
		`permit(principal, action, resource) when { ip("1.2.3.4").isIpv4() };`:                                          "extension function ip",
		`permit(principal, action, resource) when { principal.getTag("a") == 1 };`:                                      "method getTag",
		`permit(principal, action, resource) when { principal.hasTag("a") };`:                                           "method hasTag",
		`permit(principal, action, resource) when { context.a.isEmpty() };`:                                             "method isEmpty",
		`permit(principal, action, resource) when { context.a has b.c };`:                                               "",
		`permit(principal, action, resource) when { 1 < 2 < 3 };`:                                                       "",
		`permit(principal, action, resource) when { 1 == 2 == true };`:                                                  "",
		`permit(principal, action, resource) when { "a\*" == "a" };`:                                                    "like pattern",
		`permit(principal, action, resource) when { "a" like "\q" };`:                                                   "unsupported escape",
		`permit(principal, action, resource) when { {a: 1, a: 2} == {} };`:                                              "duplicate record key",
		`permit(principal, action, resource) when { 9223372036854775808 == 1 };`:                                        "out of range",
		`permit(principal, action, resource) when { 1 };permit(principal, action, resource);`:                           "exactly one",
		`permit(principal, action, resource)`:                                                                           "expected \";\"",
		`permit(action, principal, resource);`:                                                                          "expected principal",
		`permit(principal, action == User::"a", resource);`:                                                             "not an action entity",
		`permit(principal, action in [User::"a"], resource);`:                                                           "not an action entity",
		`permit(principal, action in User::"a", resource);`:                                                             "not an action entity",
		`allow(principal, action, resource);`:                                                                           "permit or forbid",
		`permit(principal, action, resource) when { principal.if };`:                                                    "",
		`permit(principal, action, resource) when { "unterminated };`:                                                   "unterminated",
		`permit(principal, action, resource) when { # };`:                                                               "unexpected character",
		`permit(principal, action, resource) unless { };`:                                                               "unexpected",
		`permit(principal, action, resource) when { principal in Group:: };`:                                            "",
		`permit(principal, action, resource) when { 1 + };`:                                                             "",
		`permit(principal, action, resource) when { (1 };`:                                                              "",
		`permit(principal, action, resource) when { [1, 2 };`:                                                           "",
		`permit(principal, action, resource) when { {a 1} };`:                                                           "",
		`permit(principal, action, resource) when { principal.contains(1 };`:                                            "",
		`permit(principal, action, resource) when { if true then 1 };`:                                                  "expected else",
		`permit(principal, action, resource) when { 1 + if true then 1 else 2 };`:                                       "parenthesized",
		`permit(principal, action, resource) when { principal like 1 };`:                                                "like needs",
		`permit(principal, action, resource) when { principal has 1 };`:                                                 "has needs",
		`permit(principal, action, resource) when { principal["a\*"] };`:                                                "",
		"permit(principal, action, resource) when { \"a\nb\" };":                                                        "line break",
		strings.Repeat(" ", 3) + `forbid(principal is, action, resource);`:                                              "expected a name",
		`permit(principal, action, resource) when { ` + strings.Repeat("(", 40) + `1` + strings.Repeat(")", 40) + ` };`: "nested",
		`permit(principal, action, resource) when { ` + strings.Repeat("!", 40) + `true };`:                             "nested",
	} {
		if _, err := cedarParsePolicy(src); err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%.80s: got %v, want an error containing %q", src, err, fragment)
		}
	}
	long := `permit(principal, action, resource) when { ` + strings.Repeat("1,", 4100) + ` };`
	if _, err := cedarParsePolicy(long); err == nil {
		t.Error("accepted a policy with too many tokens")
	}
}

func TestCedarParsesEveryScopeForm(t *testing.T) {
	src := `// comment
		forbid(principal is User in Group::"staff", action in [Action::"a", NS::Action::"b"], resource in Album::"x")
		when { true } unless { false };`
	p, err := cedarParsePolicy(src)
	if err != nil || p.effect != "Forbid" || p.principal.op != "isin" || p.action.op != "inset" || p.resource.op != "in" || len(p.conditions) != 2 || !p.conditions[1].unless {
		t.Fatalf("%+v %v", p, err)
	}
	for _, scope := range []string{`principal is User`, `principal == User::"a"`, `principal in Group::"g"`, `principal`} {
		if _, err := cedarParsePolicy("permit(" + scope + ", action == Action::\"x\", resource);"); err != nil {
			t.Errorf("%s: %v", scope, err)
		}
	}
	if p, err := cedarParsePolicy(`permit(principal, action == NS::Action::"x", resource is NS::Photo);`); err != nil || p.resource.typ != "NS::Photo" {
		t.Fatal(p, err)
	}
	if !vpSameScope(p.action, p.action) || vpSameScope(p.action, cedarScope{op: "in"}) {
		t.Fatal("scope comparison")
	}
}

func TestCedarDecisionDefaultDenyAndForbidOverridesPermit(t *testing.T) {
	env := cedarTestEnv()
	parse := func(id, src string) cedarNamedPolicy {
		t.Helper()
		p, err := cedarParsePolicy(src)
		if err != nil {
			t.Fatal(err)
		}
		return cedarNamedPolicy{id: id, policy: p}
	}
	permit := parse("permit1", `permit(principal == User::"alice", action, resource);`)
	permit2 := parse("permit2", `permit(principal, action == Action::"view", resource) when { context.mfa };`)
	forbid := parse("forbid1", `forbid(principal, action, resource) when { context.count > 2 };`)
	miss := parse("miss", `permit(principal == User::"bob", action, resource);`)
	broken := parse("broken", `permit(principal, action, resource) when { principal.height > 1 };`)
	unlessForbid := parse("unless1", `forbid(principal, action, resource) unless { context.mfa };`)

	if d := cedarDecide(env, nil); d.allow || len(d.determining) != 0 || len(d.errors) != 0 {
		t.Errorf("no policies must deny by default: %+v", d)
	}
	if d := cedarDecide(env, []cedarNamedPolicy{miss}); d.allow || len(d.determining) != 0 {
		t.Errorf("an unmatched permit must deny with no determining policy: %+v", d)
	}
	if d := cedarDecide(env, []cedarNamedPolicy{permit, miss, permit2}); !d.allow || strings.Join(d.determining, ",") != "permit1,permit2" {
		t.Errorf("all satisfied permits determine an allow: %+v", d)
	}
	if d := cedarDecide(env, []cedarNamedPolicy{permit, permit2, forbid}); d.allow || strings.Join(d.determining, ",") != "forbid1" {
		t.Errorf("a satisfied forbid overrides every permit: %+v", d)
	}
	if d := cedarDecide(env, []cedarNamedPolicy{permit, unlessForbid}); !d.allow || strings.Join(d.determining, ",") != "permit1" {
		t.Errorf("an unless condition that holds leaves the forbid unsatisfied: %+v", d)
	}
	d := cedarDecide(env, []cedarNamedPolicy{broken, permit})
	if !d.allow || len(d.errors) != 1 || !strings.Contains(d.errors[0], "`broken`") || strings.Join(d.determining, ",") != "permit1" {
		t.Errorf("an erroring policy is reported and never determines: %+v", d)
	}
	if d := cedarDecide(env, []cedarNamedPolicy{broken}); d.allow || len(d.errors) != 1 {
		t.Errorf("an erroring permit alone must deny: %+v", d)
	}
	brokenForbid := parse("bf", `forbid(principal, action, resource) when { principal.height > 1 };`)
	if d := cedarDecide(env, []cedarNamedPolicy{permit, brokenForbid}); !d.allow || len(d.errors) != 1 {
		t.Errorf("an erroring forbid must not deny: %+v", d)
	}
}

func TestCedarIntegerBoundsAndLike(t *testing.T) {
	env := &cedarEnv{context: cedarRecord{}, entities: cedarEntities{}}
	for _, c := range []struct {
		expr string
		want int64
	}{{"-9223372036854775808 + 0", math.MinInt64}, {"9223372036854775806 + 1", math.MaxInt64}, {"-1 * 5", -5}, {"0 * 9223372036854775807", 0}} {
		expr, err := (&cedarParser{toks: mustLex(t, c.expr)}).expr()
		if err != nil {
			t.Fatal(err)
		}
		if v, err := env.eval(expr); err != nil || v != c.want {
			t.Errorf("%s = %v, %v", c.expr, v, err)
		}
	}
	for s, patterns := range map[string][]string{"": {"*"}, "abc": {"abc", "a*", "*c", "a*c", "*b*", "***", "a*b*c"}, "ab": {"*a*b*"}} {
		for _, p := range patterns {
			expr, err := (&cedarParser{toks: mustLex(t, `"`+s+`" like "`+p+`"`)}).expr()
			if err != nil {
				t.Fatal(err)
			}
			if v, _ := env.eval(expr); v != true {
				t.Errorf("%q like %q", s, p)
			}
		}
	}
	for _, c := range [][2]string{{"abc", "ab"}, {"ab", "abc"}, {"abc", "b*"}, {"", "a*"}, {"abcabd", "*abc"}} {
		s, p := c[0], c[1]
		expr, _ := (&cedarParser{toks: mustLex(t, `"`+s+`" like "`+p+`"`)}).expr()
		if v, _ := env.eval(expr); v != false {
			t.Errorf("%q like %q must not match", s, p)
		}
	}
}

func mustLex(t *testing.T, src string) []cedarToken {
	t.Helper()
	toks, err := cedarLex(src)
	if err != nil {
		t.Fatal(err)
	}
	return toks
}

func TestCedarScopesMatchByTypeHierarchyAndActionSets(t *testing.T) {
	env := cedarTestEnv()
	alice, staff := cedarUID{"User", "alice"}, cedarUID{"Group", "staff"}
	for _, c := range []struct {
		scope cedarScope
		uid   cedarUID
		want  bool
	}{
		{cedarScope{}, alice, true},
		{cedarScope{op: "==", uid: alice}, alice, true},
		{cedarScope{op: "==", uid: staff}, alice, false},
		{cedarScope{op: "in", uid: cedarUID{"Group", "everyone"}}, alice, true},
		{cedarScope{op: "is", typ: "User"}, alice, true},
		{cedarScope{op: "is", typ: "Group"}, alice, false},
		{cedarScope{op: "isin", typ: "User", uid: staff}, alice, true},
		{cedarScope{op: "isin", typ: "Group", uid: staff}, alice, false},
		{cedarScope{op: "inset", set: []cedarUID{{"Action", "x"}, {"Action", "readOnly"}}}, cedarUID{"Action", "view"}, true},
		{cedarScope{op: "inset", set: []cedarUID{{"Action", "x"}}}, cedarUID{"Action", "view"}, false},
	} {
		if got := env.scopeMatches(c.scope, c.uid); got != c.want {
			t.Errorf("%+v %v: got %v", c.scope, c.uid, got)
		}
	}
	for _, c := range []struct {
		v    any
		want string
	}{{true, "bool"}, {int64(1), "long"}, {"s", "string"}, {alice, "entity"}, {cedarSet{}, "set"}, {cedarRecord{}, "record"}, {1.5, "unknown"}} {
		if got := cedarTypeName(c.v); got != c.want {
			t.Errorf("%v: %s", c.v, got)
		}
	}
	if !cedarEqual(cedarRecord{"a": cedarSet{int64(1)}}, cedarRecord{"a": cedarSet{int64(1), int64(1)}}) || cedarEqual(cedarSet{int64(1)}, int64(1)) || cedarEqual(cedarRecord{"a": int64(1)}, cedarRecord{"b": int64(1)}) {
		t.Error("structural equality")
	}
}

func TestCedarAcceptsValidNamesAndLongStatementsAndRefusesKeywordKeys(t *testing.T) {
	env := cedarTestEnv()
	env.context["action"] = int64(1)
	for expr, want := range map[string]bool{
		`context.action == 1`:           true,
		`context.principal has x`:       false,
		`{principal: 1}.principal == 1`: true,
		`{resource: 2}.resource == 2`:   true,
	} {
		env.context["principal"] = cedarRecord{}
		got, err := cedarEvalWhen(t, env, expr)
		if err != nil || got != want {
			t.Errorf("%s: %v %v", expr, got, err)
		}
	}
	for _, expr := range []string{`{if: 1} == {}`, `{in: 1} == {}`, `context has if`, `context.has`, `context.like`, `{true: 1} == {}`} {
		if _, err := cedarParsePolicy("permit(principal, action, resource) when { " + expr + " };"); err == nil {
			t.Errorf("%s was accepted", expr)
		}
	}
	long := `permit(principal, action, resource) when { ` + strings.Repeat("true && ", 1200) + `true };`
	if len(long) < 9000 || len(long) > 10000 {
		t.Fatal(len(long))
	}
	if _, err := cedarParsePolicy(long); err != nil {
		t.Fatalf("a statement within the 10000 character limit was refused: %v", err)
	}
	// Nearly one token per character: the token bound must admit every
	// statement that fits the 10000 character limit, not only sparse ones.
	head, tail := `permit(principal, action, resource) when { [1`, `].contains(1) };`
	dense := head + strings.Repeat(",1", (10000-len(head)-len(tail))/2) + tail
	if len(dense) < 9990 || len(dense) > 10000 {
		t.Fatal(len(dense))
	}
	policy, err := cedarParsePolicy(dense)
	if err != nil {
		t.Fatalf("a dense statement within the 10000 character limit was refused: %v", err)
	}
	if ok, err := env.satisfied(policy); err != nil || !ok {
		t.Fatalf("the dense statement evaluated to %v, %v", ok, err)
	}
}
