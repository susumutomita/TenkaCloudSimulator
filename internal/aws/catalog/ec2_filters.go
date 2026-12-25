package catalog

import (
	"fmt"
	"maps"
	"math"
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
	// the time of a listing grows with their length. It is a limit of the
	// simulator.
	ec2WildcardCharacters = 1000
)

// EC2Filter is one Filter of a Describe operation, of this catalog or of the
// native stores: a resource is selected when any of its facts matches any value.
type EC2Filter struct {
	Name     string
	Values   []string
	exact    []string
	patterns [][]rune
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
			if pattern := ec2FilterValue(value); slices.ContainsFunc(pattern, func(c rune) bool { return c < 0 }) {
				wildcards += length
				filters[i].patterns = append(filters[i].patterns, pattern)
			} else {
				filters[i].exact = append(filters[i].exact, string(pattern))
			}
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
func ec2FilterValue(value string) (pattern []rune) {
	literal := false
	for _, c := range value {
		switch {
		case literal:
			literal = false
		case c == '\\':
			literal = true
			continue
		case c == '*':
			c = ec2AnyCharacters
		case c == '?':
			c = ec2OneCharacter
		}
		pattern = append(pattern, c)
	}
	return pattern
}

// ec2Text is a fact that patterns are matched with, 64 of its places in a step.
// Bit i is the place after i characters: ends has the places after each character.
type ec2Text struct {
	length int
	ends   map[rune][]uint64
}

func newEC2Text(text string) ec2Text {
	characters := []rune(text)
	out := ec2Text{len(characters), map[rune][]uint64{}}
	for i, c := range characters {
		if out.ends[c] == nil {
			out.ends[c] = make([]uint64, out.length/64+1)
		}
		out.ends[c][(i+1)/64] |= 1 << ((i + 1) % 64)
	}
	return out
}

// matches keeps the places that the pattern so far can reach, so it never goes
// back, whatever the wildcards are.
func (t ec2Text) matches(pattern []rune) bool {
	reached := make([]uint64, t.length/64+1)
	reached[0] = 1
	for _, c := range pattern {
		ends := t.ends[c]
		if c >= 0 && ends == nil {
			return false
		}
		var carry, later uint64
		for i, word := range reached {
			next := word<<1 | carry
			carry = word >> 63
			switch c {
			case ec2AnyCharacters:
				reached[i] = word | -word | later // every place from the first one on
				if reached[i] != 0 {
					later = math.MaxUint64
				}
			case ec2OneCharacter:
				reached[i] = word | next
			default:
				reached[i] = next & ends[i]
			}
		}
	}
	return reached[t.length/64]>>(t.length%64)&1 == 1
}

// EC2Selected reports whether a resource passes every filter. facts answers the
// values that a filter which is not about tags reads.
func EC2Selected(filters []EC2Filter, tags map[string]string, facts func(name string) []string) bool {
	texts := map[string]ec2Text{} // of this resource: more than one value can ask for a fact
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
		return !slices.ContainsFunc(found, func(fact string) bool {
			if slices.Contains(filter.exact, fact) {
				return true
			}
			if len(filter.patterns) == 0 {
				return false
			}
			text, known := texts[fact]
			if !known {
				text = newEC2Text(fact)
				texts[fact] = text
			}
			return slices.ContainsFunc(filter.patterns, text.matches)
		})
	})
}
