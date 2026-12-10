package catalog

import (
	"fmt"
	"strings"
)

// The Resource Explorer query subset implemented by the simulator. The
// official syntax (using-search-query-syntax) also has free-form keywords with
// relevance ranking, quoted phrases, keyword wildcards, the application:
// filter and resourcetype.supports:. Their matching is not specified in a way
// the simulator can reproduce, so every one of them is refused instead of
// answered with an empty or partial result.
//
// Accepted: whitespace-separated terms, each [-]filter:value[,value...] where
// filter is one of reFilterNames. A value may be double-quoted, may end in one
// unescaped * (prefix match), and may escape one of ` *"-:=\,` with a
// backslash. Terms are joined with AND, the values of one term with OR, and a
// leading - negates the term. All comparisons ignore case.
const (
	reMaxTerms  = 50
	reMaxValues = 50
)

var reFilterNames = []string{"accountid", "id", "region", "resourcetype", "service", "tag", "tag.key", "tag.value"}

const reSyntaxHint = "The simulator supports only terms of the form [-]filter:value[,value] with the filters accountid, id, region, resourcetype, service, tag, tag.key and tag.value; free-form keywords, quoted phrases, other filters and a * anywhere but at the end of a value are not supported."

type reValue struct {
	// text is the lowercased value; key is the tag key of a tag: value.
	text, key string
	prefix    bool
	// special is "all" or "none" for tag:all and tag:none.
	special string
}

type reTerm struct {
	negate bool
	name   string
	values []reValue
}

type reQuery struct{ terms []reTerm }

func (q reQuery) usesTags() bool {
	for _, t := range q.terms {
		if strings.HasPrefix(t.name, "tag") {
			return true
		}
	}
	return false
}

func reRefuse(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...)+" "+reSyntaxHint)
}

// parseResourceQuery parses the supported subset; any text outside it fails.
func parseResourceQuery(text string) (reQuery, error) {
	var query reQuery
	runes := []rune(text)
	i := 0
	for {
		for i < len(runes) && strings.ContainsRune(" \t\r\n", runes[i]) {
			i++
		}
		if i >= len(runes) {
			return query, nil
		}
		if len(query.terms) == reMaxTerms {
			return reQuery{}, reRefuse("A query holds at most %d terms.", reMaxTerms)
		}
		term := reTerm{}
		if runes[i] == '-' {
			term.negate = true
			i++
		}
		start := i
		for i < len(runes) && runes[i] != ':' && !strings.ContainsRune(" \t\r\n\"\\*,", runes[i]) {
			i++
		}
		term.name = strings.ToLower(string(runes[start:i]))
		known := false
		for _, name := range reFilterNames {
			known = known || name == term.name
		}
		if i >= len(runes) || runes[i] != ':' || !known {
			return reQuery{}, reRefuse("The term starting at position %d is not a supported filter.", start+1)
		}
		i++
		for {
			if len(term.values) == reMaxValues {
				return reQuery{}, reRefuse("A filter holds at most %d values.", reMaxValues)
			}
			value, next, err := parseReValue(runes, i, term.name)
			if err != nil {
				return reQuery{}, err
			}
			term.values = append(term.values, value)
			i = next
			if i < len(runes) && runes[i] == ',' {
				i++
				continue
			}
			break
		}
		if i < len(runes) && !strings.ContainsRune(" \t\r\n", runes[i]) {
			return reQuery{}, reRefuse("Unexpected text after the value of filter %s.", term.name)
		}
		query.terms = append(query.terms, term)
	}
}

// parseReValue reads one value starting at i and returns the index after it.
func parseReValue(runes []rune, i int, name string) (reValue, int, error) {
	var parts []strings.Builder
	parts = append(parts, strings.Builder{})
	quoted := i < len(runes) && runes[i] == '"'
	if quoted {
		i++
	}
	prefix, closed, empty := false, false, true
	for i < len(runes) && !closed {
		c := runes[i]
		terminator := !quoted && strings.ContainsRune(" \t\r\n,", c)
		if terminator {
			break
		}
		if quoted && c == '"' {
			closed = true
			i++
			continue
		}
		if prefix {
			return reValue{}, 0, reRefuse("A * is allowed only at the end of a value.")
		}
		switch {
		case c == '\\':
			if i+1 >= len(runes) || !strings.ContainsRune(" *\"-:=\\,", runes[i+1]) {
				return reValue{}, 0, reRefuse("A backslash must precede one of the characters  *\"-:=\\,")
			}
			parts[len(parts)-1].WriteRune(runes[i+1])
			i += 2
			empty = false
		case c == '*':
			prefix = true
			i++
		case c == '"':
			return reValue{}, 0, reRefuse("A quote must open a value.")
		case c == '=' && name == "tag" && len(parts) == 1:
			parts = append(parts, strings.Builder{})
			i++
		default:
			parts[len(parts)-1].WriteRune(c)
			i++
			empty = false
		}
	}
	if quoted && !closed {
		return reValue{}, 0, reRefuse("A quoted value is not closed.")
	}
	if empty && !prefix {
		return reValue{}, 0, reRefuse("Filter %s has an empty value.", name)
	}
	value := reValue{prefix: prefix}
	switch {
	case name != "tag":
		value.text = strings.ToLower(parts[0].String())
	case len(parts) == 2:
		value.key, value.text = strings.ToLower(parts[0].String()), strings.ToLower(parts[1].String())
		if value.key == "" {
			return reValue{}, 0, reRefuse("A tag filter needs a key before =.")
		}
	default:
		switch strings.ToLower(parts[0].String()) {
		case "all", "none":
			if prefix || quoted {
				return reValue{}, 0, reRefuse("tag:all and tag:none take no wildcard or quotes.")
			}
			value.special = strings.ToLower(parts[0].String())
		default:
			return reValue{}, 0, reRefuse("A tag filter is tag:key=value, tag:all or tag:none.")
		}
	}
	return value, i, nil
}

// reResource is one indexed resource as the query sees it.
type reResource struct {
	arn, service, resourceType, region, account string
	tags                                        map[string]string
}

func (v reValue) matches(field string) bool {
	field = strings.ToLower(field)
	if v.prefix {
		return strings.HasPrefix(field, v.text)
	}
	return field == v.text
}

func (t reTerm) matches(r reResource) bool {
	for _, v := range t.values {
		var hit bool
		switch t.name {
		case "accountid":
			hit = v.matches(r.account)
		case "id":
			hit = v.matches(r.arn)
		case "region":
			hit = v.matches(r.region)
		case "resourcetype":
			hit = v.matches(r.resourceType)
		case "service":
			hit = v.matches(r.service)
		case "tag.key":
			for key := range r.tags {
				hit = hit || v.matches(key)
			}
		case "tag.value":
			for _, value := range r.tags {
				hit = hit || v.matches(value)
			}
		case "tag":
			switch v.special {
			case "all":
				hit = len(r.tags) > 0
			case "none":
				hit = len(r.tags) == 0
			default:
				for key, value := range r.tags {
					if strings.ToLower(key) == v.key && v.matches(value) {
						hit = true
					}
				}
			}
		}
		if hit {
			return !t.negate
		}
	}
	return t.negate
}

// matches reports whether every term of the query accepts the resource.
func (q reQuery) matches(r reResource) bool {
	for _, t := range q.terms {
		if !t.matches(r) {
			return false
		}
	}
	return true
}
