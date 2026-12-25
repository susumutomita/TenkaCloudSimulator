package catalog

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// The documented bounds of the filters of one request.
	// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/Using_Filtering.html
	ec2FilterLimit      = 50
	ec2FilterValueLimit = 200 // of all its filters together
	ec2FilterCharacters = 255
	// ec2WildcardCharacters bounds the values with a wildcard together, because
	// the time of a listing grows with their length and with its facts. It is a
	// limit of the simulator.
	ec2WildcardCharacters = 1000
)

// EC2Filter is one Filter of a Describe operation, of this catalog or of the
// native stores: a resource is selected when any of its facts matches any value.
type EC2Filter struct {
	Name    string
	Values  []string
	matches []func(string) bool
}

// ParseEC2Filters checks the filters of a request against the names that the
// operation evaluates beside tag:<key> and tag-key, and prepares them for
// EC2Selected.
func ParseEC2Filters(filters []EC2Filter, known []string) error {
	values, wildcards := 0, 0
	for i, filter := range filters {
		if !slices.Contains(known, filter.Name) && filter.Name != "tag-key" && (!strings.HasPrefix(filter.Name, "tag:") || filter.Name == "tag:") {
			return invalid("The filter '%s' is invalid or is not evaluated by the simulator; use %s, tag-key or tag:<key>.", clip(filter.Name), strings.Join(slices.Sorted(slices.Values(known)), ", "))
		}
		if len(filter.Values) == 0 {
			return invalid("The filter '%s' needs a value.", clip(filter.Name))
		}
		values += len(filter.Values)
		for _, value := range filter.Values {
			length := utf8.RuneCountInString(value)
			if length > ec2FilterCharacters {
				return invalid("A value of the filter '%s' has more than %d characters.", clip(filter.Name), ec2FilterCharacters)
			}
			match, wild := ec2FilterValue(value)
			if wild {
				wildcards += length
			}
			filters[i].matches = append(filters[i].matches, match)
		}
	}
	if len(filters) > ec2FilterLimit || values > ec2FilterValueLimit || wildcards > ec2WildcardCharacters {
		return &fault{kind: "limit", code: "FilterLimitExceeded", message: fmt.Sprintf("A request has at most %d filters with %d values together, and its values with wildcards at most %d characters together.", ec2FilterLimit, ec2FilterValueLimit, ec2WildcardCharacters)}
	}
	return nil
}

// The wildcards of a pattern are numbers that are no character.
const ec2AnyCharacters, ec2OneCharacter = rune(-1), rune(-2)

// ec2FilterValue reads * as any characters, ? as at most one, and a character
// after a backslash as itself.
func ec2FilterValue(value string) (match func(string) bool, wild bool) {
	var pattern []rune
	literal := false
	for _, c := range value {
		switch {
		case literal:
			literal = false
		case c == '\\':
			literal = true
			continue
		case c == '*':
			c, wild = ec2AnyCharacters, true
		case c == '?':
			c, wild = ec2OneCharacter, true
		}
		pattern = append(pattern, c)
	}
	if exact := string(pattern); !wild {
		return func(text string) bool { return text == exact }, false
	}
	return func(text string) bool { return ec2WildcardMatch(pattern, []rune(text)) }, true
}

// ec2WildcardMatch takes at most len(pattern) times len(text) steps, whatever
// the wildcards are. ends marks where the pattern so far can end in the text.
func ec2WildcardMatch(pattern, text []rune) bool {
	ends := make([]bool, len(text)+1)
	ends[0] = true
	for _, c := range pattern {
		first := slices.Index(ends, true)
		if first < 0 {
			return false
		}
		if c == ec2AnyCharacters {
			for i := first; i < len(ends); i++ {
				ends[i] = true
			}
			continue
		}
		for i := len(text); i > first; i-- {
			ends[i] = ends[i-1] && text[i-1] == c || c == ec2OneCharacter && (ends[i-1] || ends[i])
		}
		ends[first] = c == ec2OneCharacter
	}
	return ends[len(text)]
}

// EC2Selected reports whether a resource passes every filter. facts answers the
// values that a filter which is not about tags reads.
func EC2Selected(filters []EC2Filter, tags map[string]string, facts func(name string) []string) bool {
	return !slices.ContainsFunc(filters, func(filter EC2Filter) bool {
		var found []string
		if key, tagged := strings.CutPrefix(filter.Name, "tag:"); tagged {
			if value, set := tags[key]; set {
				found = []string{value}
			}
		} else if filter.Name == "tag-key" {
			found = slices.Collect(maps.Keys(tags))
		} else {
			found = facts(filter.Name)
		}
		return !slices.ContainsFunc(filter.matches, func(match func(string) bool) bool { return slices.ContainsFunc(found, match) })
	})
}
