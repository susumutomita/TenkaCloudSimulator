package busrule

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func sql(t *testing.T, filter, action string) *Rule {
	t.Helper()
	r, err := Compile("r", map[string]any{"sqlFilter": map[string]any{"sqlExpression": filter}, "action": map[string]any{"sqlExpression": action}})
	if err != nil {
		t.Fatalf("%s | %s: %v", filter, action, err)
	}
	return r
}

func message() Message {
	return Message{Text: map[string]string{Label: "M1", To: "Store5"}, Enqueued: time.Unix(100, 0).UTC(), TTL: time.Minute, User: map[string]Property{
		"color": {"Color", "red"}, "quantity": {"quantity", int64(10)}, "price": {"price", 2.5}, "rush": {"rush", true}, "hr-id": {"HR-Id", "50%_x"},
		"due": {"due", time.Unix(50, 0).UTC()}, "o'k": {"o'k", "it's"}}}
}

// The results come from the tables and remarks of the SQL filter syntax: yes,
// no, unknown, or an evaluation error.
func TestFilters(t *testing.T) {
	const failed = truth(9)
	for text, want := range map[string]truth{
		"1=1": yes, "color='red'": yes, "COLOR = 'Red'": no, "user.color<>'red'": no, "color != 'blue' AND quantity>=10": yes,
		"sys.Label='M1'": yes, "sys.label = 'm1'": no, "sys.CorrelationId='x'": unknown, "sys.CorrelationId IS NULL": yes, "sys.Nothing = 1": failed, "sys.SequenceNumber = 1": unknown,
		"missing=1": unknown, "NOT missing=1": unknown, "missing=1 OR color='red'": yes, "color='red' OR missing=1": yes, "missing=1 AND color='blue'": no, "missing=1 AND color='red'": unknown,
		"missing IS NULL": yes, "color IS NOT NULL": yes, "EXISTS(color) AND NOT EXISTS([missing])": yes,
		"quantity / 4 = 2": yes, "quantity / 4.0 = 2.5": yes, "-quantity + 1 = -9": yes, "quantity % 3 = 1 AND price * 2 = 5": yes, "2 + 3 * 2 = 8": yes, "quantity / 0 = 1": failed,
		"9223372036854775807 + 1 = 0": failed, "-9223372036854775808 / -1 = 0": failed, "-9223372036854775808 < 0": yes, "1e2 = 100": yes,
		"color IN ('blue','red')": yes, "color NOT IN ('blue')": yes, "color NOT IN ('blue', missing)": unknown, "missing IN (1)": unknown, "sys.To IN ('Store5')": yes,
		"color LIKE 'r%'": yes, "color LIKE '_e_'": yes, "color NOT LIKE '%x%'": yes, "color LIKE missing": unknown, "[HR-Id] LIKE '50\\%\\_%' ESCAPE '\\'": yes, "[HR-Id] LIKE '50\\_%' ESCAPE '\\'": no,
		"color LIKE 'red\\' ESCAPE '\\'": failed, "quantity LIKE '1%'": failed, "color = 1": failed, "color > 'a'": failed, "rush = TRUE": yes, "rush": failed,
		"\"color\" = 'red'": yes, "[o'k] = 'it''s'": yes, "p('co' + 'lor') = 'red'": yes, "property(quantity)=1": failed, "newid() = newid()": no,
		"due < sys.EnqueuedTimeUtc AND sys.TimeToLive = sys.TimeToLive AND sys.ExpiresAtUtc IS NULL": yes, "(color='red') AND ((quantity)=10)": yes, "NULL = NULL": unknown,
	} {
		n, err := parseFilter(text)
		if text == "rush" {
			if err == nil {
				t.Errorf("%s is not a condition", text)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		budget := Budget(1000)
		got, err := evaluation{message(), &budget}.test(n)
		if err != nil {
			got = failed
		}
		if got != want {
			t.Errorf("%s: %d %v, want %d", text, got, err, want)
		}
	}
}

func TestInvalidExpressions(t *testing.T) {
	for _, text := range []string{"", "color", "color=", "color='red", "color = 'a' 'b'", "color = @p", "a = 1 AND", "a = (b = 1)", "other.color = 1", "foo(1) = 1", "a NOT = 1", "1 IS NULL",
		"NOT 1", "sys = = 1", "a IN 1", "a IN ()", "a = 1.2.3", "a = 99999999999999999999", "[a] = $", "IN = 1", "a = '\xff'", "-(a=1) = 1", "a = 1; b = 2", strings.Repeat("(", 1025), "a = '" + strings.Repeat("é", 1024) + "'"} {
		if _, err := parseFilter(text); err == nil {
			t.Errorf("filter %q is accepted", text)
		}
	}
	for _, text := range []string{";", "color = 1", "SET color", "SET color = (a = 1)", "REMOVE sys.Label", "SET sys.SequenceNumber = 1", "SET sys.Label = 1 REMOVE", "SET [a b] = 1", "SET [Set-Cookie] = 'a'", "SET [x-simulator-token] = 'a'", strings.Repeat("REMOVE a;", 33)} {
		if _, err := parseAction(text); err == nil {
			t.Errorf("action %q is accepted", text)
		}
	}
	for _, filter := range []map[string]any{{}, {"properties": map[string]any{"a": 1}}} {
		if _, err := Compile("r", map[string]any{"filterType": "CorrelationFilter", "correlationFilter": filter}); err == nil {
			t.Errorf("correlation filter %v is accepted", filter)
		}
	}
}

func TestCorrelationFilter(t *testing.T) {
	budget := Budget(0)
	for _, c := range []struct {
		filter map[string]any
		want   bool
	}{
		{map[string]any{"label": "M1", "properties": map[string]any{"COLOR": "red"}}, true},
		{map[string]any{"label": "M1", "properties": map[string]any{"color": "blue"}}, false},
		{map[string]any{"label": "m1"}, false},
		{map[string]any{"sessionId": "s"}, false},
		{map[string]any{"properties": map[string]any{"quantity": "10"}}, false},
	} {
		r, err := Compile("r", map[string]any{"filterType": "CorrelationFilter", "correlationFilter": c.filter})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.Match(message(), &budget); got != c.want || err != nil {
			t.Errorf("%v: %v %v", c.filter, got, err)
		}
	}
}

func TestActions(t *testing.T) {
	budget := Budget(1000)
	m := message()
	r := sql(t, "color='red'", "SET quantity = quantity / 2; REMOVE Color, SET sys.CorrelationId = 'low' SET note = 'a' + p('hr-id'); SET due = 'Fri, 04 Mar 2011 08:49:37 GMT'; SET gone = missing; SET price = 'x'")
	got, err := r.Apply(m, &budget)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Property{"rulename": {"RuleName", "r"}, "quantity": {"quantity", int64(5)}, "price": {"price", "x"}, "rush": {"rush", true}, "hr-id": {"HR-Id", "50%_x"}, "note": {"note", "a50%_x"},
		"due": {"due", time.Date(2011, 3, 4, 8, 49, 37, 0, time.UTC)}, "o'k": {"o'k", "it's"}}
	if len(got.User) != len(want) || got.Text[CorrelationID] != "low" {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got.User[k] != v {
			t.Errorf("%s: %v, want %v", k, got.User[k], v)
		}
	}
	if m.User["quantity"].Value != int64(10) || m.Text[CorrelationID] != "" || len(m.User) != 7 {
		t.Fatalf("the action changed the original message: %v", m)
	}
	for _, action := range []string{"SET due = 'tomorrow'", "SET sys.Label = 1", "SET a = 1 / 0", "SET a = sys.Nothing", "SET a = sys.TimeToLive"} {
		if _, err := sql(t, "1=1", action).Apply(m, &budget); err == nil {
			t.Errorf("%s succeeds", action)
		}
	}
}

// One request cannot make the filters compare text without a limit, or build
// a text that is larger than a property.
func TestWorkIsBounded(t *testing.T) {
	m := message()
	m.User["big"] = Property{"big", strings.Repeat("a", maxText)}
	budget := Budget(100_000)
	if _, err := sql(t, "big LIKE '%"+strings.Repeat("a", 500)+"b%'", "").Match(m, &budget); !errors.Is(err, ErrTooMuchWork) {
		t.Fatal(err)
	}
	budget = 100_000
	if _, err := sql(t, "big + big = 'a'", "").Match(m, &budget); !errors.Is(err, errLongText) {
		t.Fatal(err)
	}
}
