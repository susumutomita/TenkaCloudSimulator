package catalog

import (
	"slices"
	"strings"
	"testing"
)

// A filter value means what the EC2 user guide says, and a request cannot ask
// for more matching than the bounds allow.
func TestEC2FiltersFollowTheirWildcardsAndBounds(t *testing.T) {
	a := func(count int) string { return strings.Repeat("a", count) }
	for _, c := range []struct {
		value, text string
		want        bool
	}{
		{"web", "web", true}, {"web", "web1", false}, {"", "", true},
		{"web?", "web", true}, {"web?", "web1", true}, {"web?", "web12", false}, {"*b?", "bab", true},
		{"*b", "web", true}, {"w*", "Web", false}, {"a*b?*c", "a--bc", true}, {"a*b", "a--bc", false}, {"*", "", true},
		{`\*\?\\`, `*?\`, true}, {`\*`, "web", false},
		// More than the 64 places of one step.
		{a(70) + "*b", a(130) + "b", true}, {"*b", a(63) + "b", true}, {a(70) + "*b", a(69) + "b", false},
		{strings.Repeat("a?", 40) + "b", a(80) + "b", true}, {strings.Repeat("a?", 40) + "b", a(81) + "b", false},
	} {
		filters := []EC2Filter{{Name: "name", Values: []string{c.value}}}
		if err := ParseEC2Filters(filters, []string{"name"}); err != nil {
			t.Fatal(c.value, err)
		}
		if got := EC2Selected(filters, nil, func(string) []string { return []string{c.text} }); got != c.want {
			t.Errorf("%q selects %q: %v", c.value, c.text, got)
		}
	}
	values := func(value string, count int) EC2Filter {
		return EC2Filter{Name: "tag:a", Values: slices.Repeat([]string{value}, count)}
	}
	for _, c := range []struct {
		code    string
		filters []EC2Filter
	}{
		{"", []EC2Filter{values(strings.Repeat("a", 255), 200)}},
		{"", []EC2Filter{values(strings.Repeat("*", 250), 4)}},
		{"InvalidParameterValue", []EC2Filter{values(strings.Repeat("a", 256), 1)}},
		{"FilterLimitExceeded", []EC2Filter{values("a", 101), values("a", 100)}},
		{"FilterLimitExceeded", slices.Repeat([]EC2Filter{values("a", 1)}, 51)},
		{"FilterLimitExceeded", []EC2Filter{values(strings.Repeat("a", 250)+"*", 4)}},
	} {
		if code, _, _, _ := EC2ErrorCode(ParseEC2Filters(c.filters, nil)); code != c.code {
			t.Errorf("%d filters: %q, want %q", len(c.filters), code, c.code)
		}
	}
}
