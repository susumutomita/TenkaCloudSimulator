package cosmos

import (
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/textsearch"
)

// function is a function of the query language. Without any, a call with an
// argument that is undefined is undefined. A wrong type gives the same.
type function struct {
	least, most int // arguments
	any         bool
	eval        func(ev *evaluator, args []any) any
}

const (
	maxArguments = 1000
	maxReplicate = 10_000 // characters, the limit of Azure
)

var functions = map[string]function{
	"IS_ARRAY":         is(func(v any) bool { return rank(v) == rankArray }),
	"IS_BOOL":          is(func(v any) bool { _, ok := v.(bool); return ok }),
	"IS_DEFINED":       is(func(v any) bool { return rank(v) > 0 }),
	"IS_NULL":          is(func(v any) bool { return v == nil }),
	"IS_NUMBER":        is(func(v any) bool { _, ok := v.(float64); return ok }),
	"IS_OBJECT":        is(func(v any) bool { return rank(v) > rankArray }),
	"IS_STRING":        is(func(v any) bool { _, ok := v.(string); return ok }),
	"IS_PRIMITIVE":     is(func(v any) bool { return rank(v) > 0 && rank(v) < rankArray }),
	"IS_FINITE_NUMBER": is(func(v any) bool { _, ok := v.(float64); return ok && exists(v) }),
	"IS_INTEGER": is(func(v any) bool {
		n, ok := v.(float64)
		return ok && n == math.Trunc(n) && math.Abs(n) <= 1<<63 // the range of 64 bits
	}),

	"ABS":     number(math.Abs),
	"CEILING": number(math.Ceil),
	"FLOOR":   number(math.Floor),
	"SQRT":    number(math.Sqrt),
	"SQUARE":  number(func(n float64) float64 { return n * n }),
	"TRUNC":   number(math.Trunc),
	"SIGN": number(func(n float64) float64 {
		switch {
		case n > 0:
			return 1
		case n < 0:
			return -1
		}
		return n
	}),
	"PI": {0, 0, false, func(*evaluator, []any) any { return math.Pi }},
	"POWER": {2, 2, false, func(_ *evaluator, args []any) any {
		x, first := args[0].(float64)
		y, second := args[1].(float64)
		if !first || !second {
			return undefined{}
		}
		return math.Pow(x, y)
	}},
	"ROUND": {1, 2, false, round},

	"CONCAT":       {2, maxArguments, false, (*evaluator).concat},
	"CONTAINS":     search(func(ev *evaluator, s, part string) bool { return ev.index(s, part) >= 0 }),
	"ENDSWITH":     search(func(_ *evaluator, s, end string) bool { return strings.HasSuffix(s, end) }),
	"STARTSWITH":   search(func(_ *evaluator, s, start string) bool { return strings.HasPrefix(s, start) }),
	"STRINGEQUALS": search(func(_ *evaluator, a, b string) bool { return a == b }),
	"INDEX_OF":     text(2, 3, indexOf),
	"LEFT": text(2, 2, func(_ *evaluator, s string, args []any) any {
		n, ok := whole(args[0])
		return cut(s, 0, n, ok)
	}),
	"RIGHT": text(2, 2, func(_ *evaluator, s string, args []any) any {
		n, ok := whole(args[0])
		n = max(n, 0)
		return cut(s, max(utf8.RuneCountInString(s)-n, 0), n, ok)
	}),
	"SUBSTRING": text(3, 3, func(_ *evaluator, s string, args []any) any {
		start, first := whole(args[0])
		n, second := whole(args[1])
		return cut(s, start, n, first && second && start >= 0)
	}),
	"LENGTH": text(1, 1, func(_ *evaluator, s string, _ []any) any { return float64(utf8.RuneCountInString(s)) }),
	"LOWER":  text(1, 1, func(ev *evaluator, s string, _ []any) any { return ev.lower(s) }),
	"UPPER": text(1, 1, func(ev *evaluator, s string, _ []any) any {
		ev.make(len(s))
		return strings.ToUpper(s)
	}),
	"LTRIM":     trim(true, false),
	"RTRIM":     trim(false, true),
	"TRIM":      trim(true, true),
	"REPLACE":   text(3, 3, replace),
	"REPLICATE": text(2, 2, replicate),
	"REVERSE": text(1, 1, func(ev *evaluator, s string, _ []any) any {
		if !ev.make(4 * len(s)) {
			return undefined{}
		}
		characters := []rune(s)
		slices.Reverse(characters)
		return string(characters)
	}),
	"STRINGTOBOOLEAN": text(1, 1, func(_ *evaluator, s string, _ []any) any {
		switch strings.TrimSpace(s) {
		case "true":
			return true
		case "false":
			return false
		}
		return undefined{}
	}),
	"STRINGTONUMBER": text(1, 1, func(_ *evaluator, s string, _ []any) any {
		if s = strings.TrimSpace(s); s == "" || !digit(s[len(s)-1]) || !digit(s[0]) && s[0] != '-' {
			return undefined{}
		}
		v, err := decode([]byte(s))
		if n, ok := v.(float64); err == nil && ok {
			return n
		}
		return undefined{}
	}),
	"TOSTRING": {1, 1, false, toString},

	"ARRAY_CONCAT":   {2, maxArguments, false, arrayConcat},
	"ARRAY_CONTAINS": array(2, 3, arrayContains),
	"ARRAY_LENGTH":   array(1, 1, func(_ *evaluator, list []any, _ []any) any { return float64(len(list)) }),
	"ARRAY_SLICE":    array(2, 3, arraySlice),

	"IIF": {3, 3, true, func(_ *evaluator, args []any) any {
		if args[0] == any(true) {
			return args[1]
		}
		return args[2]
	}},
	"GETCURRENTDATETIME": {0, 0, false, func(ev *evaluator, _ []any) any {
		return ev.now.UTC().Format("2006-01-02T15:04:05.0000000Z")
	}},
	"GETCURRENTTIMESTAMP": {0, 0, false, func(ev *evaluator, _ []any) any { return float64(ev.now.UnixMilli()) }},
}

func is(test func(any) bool) function {
	return function{1, 1, true, func(_ *evaluator, args []any) any { return test(args[0]) }}
}

func number(f func(float64) float64) function {
	return function{1, 1, false, func(_ *evaluator, args []any) any { return numeric(args[0], f) }}
}

// text is a function of a text and other arguments.
func text(least, most int, f func(*evaluator, string, []any) any) function {
	return function{least, most, false, func(ev *evaluator, args []any) any {
		if s, ok := args[0].(string); ok {
			return f(ev, s, args[1:])
		}
		return undefined{}
	}}
}

// array is a function of an array and other arguments.
func array(least, most int, f func(*evaluator, []any, []any) any) function {
	return function{least, most, false, func(ev *evaluator, args []any) any {
		if list, ok := args[0].([]any); ok {
			return f(ev, list, args[1:])
		}
		return undefined{}
	}}
}

// search is a test of two texts, whose third argument ignores the case.
func search(test func(*evaluator, string, string) bool) function {
	return text(2, 3, func(ev *evaluator, s string, args []any) any {
		other, ok := args[0].(string)
		if !ok {
			return undefined{}
		}
		if len(args) == 2 {
			ignore, ok := args[1].(bool)
			if !ok {
				return undefined{}
			}
			if ignore {
				s, other = ev.lower(s), ev.lower(other)
			}
		}
		return test(ev, s, other)
	})
}

// index is the place of the first part in s, or -1. It is also -1 when the
// query must end.
func (ev *evaluator) index(s, part string) int {
	first := -1
	if part == "" {
		return 0
	}
	ev.search(s, part, func(at int) bool { first = at; return false })
	return first
}

// search calls found for each place of a part in s. It is false when the query
// must end. The call of the function has paid for the length of s.
func (ev *evaluator) search(s, part string, found func(at int) bool) bool {
	if len(part) > len(s) {
		return ev.err == nil
	}
	if !ev.make(4 * len(part)) {
		return false
	}
	textsearch.Each(s, part, false, found)
	return true
}

func (ev *evaluator) lower(s string) string {
	ev.make(len(s))
	return strings.ToLower(s)
}

// cut is a number of characters after the first ones.
func cut(s string, start, count int, valid bool) any {
	if !valid {
		return undefined{}
	}
	rest := s[offset(s, start):]
	return rest[:offset(rest, count)]
}

// offset is the byte where the character with a number begins, or the end.
func offset(s string, number int) int {
	if number <= 0 {
		return 0
	}
	for i := range s {
		if number--; number < 0 {
			return i
		}
	}
	return len(s)
}

func indexOf(ev *evaluator, s string, args []any) any {
	part, ok := args[0].(string)
	start := 0
	if ok && len(args) == 2 {
		start, ok = whole(args[1])
	}
	if !ok || start < 0 {
		return undefined{}
	}
	from := offset(s, start)
	at := ev.index(s[from:], part)
	if at < 0 {
		return -1.0
	}
	return float64(utf8.RuneCountInString(s[:from+at]))
}

// trim removes white space, or the characters of its second argument.
func trim(left, right bool) function {
	return text(1, 2, func(ev *evaluator, s string, args []any) any {
		remove := unicode.IsSpace
		if len(args) == 1 {
			characters, ok := args[0].(string)
			if !ok || !ev.make(32*len(characters)) {
				return undefined{}
			}
			set := map[rune]bool{}
			for _, c := range characters {
				set[c] = true
			}
			remove = func(c rune) bool { return set[c] }
		}
		if left {
			s = strings.TrimLeftFunc(s, remove)
		}
		if right {
			s = strings.TrimRightFunc(s, remove)
		}
		return s
	})
}

func replace(ev *evaluator, s string, args []any) any {
	old, first := args[0].(string)
	by, second := args[1].(string)
	if !first || !second {
		return undefined{}
	}
	if old == "" {
		return s
	}
	size := len(s)
	if !ev.search(s, old, func(int) bool { size += len(by) - len(old); return true }) || !ev.make(size) {
		return undefined{}
	}
	var b strings.Builder
	b.Grow(size)
	done := 0
	ev.search(s, old, func(at int) bool {
		b.WriteString(s[done:at])
		b.WriteString(by)
		done = at + len(old)
		return true
	})
	b.WriteString(s[done:])
	return b.String()
}

func replicate(ev *evaluator, s string, args []any) any {
	n, ok := whole(args[0])
	if !ok || n < 0 || !exists(args[0]) || utf8.RuneCountInString(s)*n > maxReplicate || !ev.make(len(s)*n) {
		return undefined{}
	}
	return strings.Repeat(s, n)
}

// round rounds to a number of digits after the point, or before it when the
// number is negative. A half goes away from zero.
func round(_ *evaluator, args []any) any {
	n, ok := args[0].(float64)
	digits := 0
	if ok && len(args) == 2 {
		digits, ok = whole(args[1])
	}
	if !ok {
		return undefined{}
	}
	scale := math.Pow10(max(digits, -digits))
	scaled, back := n*scale, func(n float64) float64 { return n / scale }
	if digits < 0 {
		scaled, back = n/scale, func(n float64) float64 { return n * scale }
	}
	if math.IsInf(scale, 0) || math.IsInf(scaled, 0) {
		return n // more digits than the number has
	}
	return back(math.Round(scaled))
}

func toString(ev *evaluator, args []any) any {
	switch v := args[0].(type) {
	case string:
		return v
	case float64:
		switch {
		case math.IsNaN(v):
			return "NaN"
		case math.IsInf(v, 1):
			return "Infinity"
		case math.IsInf(v, -1):
			return "-Infinity"
		}
	}
	data := ev.encode(args[0], false)
	ev.make(len(data))
	return string(data)
}

func arrayConcat(ev *evaluator, args []any) any {
	size := 0
	for _, arg := range args {
		list, ok := arg.([]any)
		if !ok {
			return undefined{}
		}
		size += len(list)
	}
	if !ev.make(24 + 16*size) {
		return undefined{}
	}
	all := make([]any, 0, size)
	for _, arg := range args {
		list, _ := arg.([]any)
		all = append(all, list...)
	}
	return all
}

// arrayContains can also look for an object with some of the members.
func arrayContains(ev *evaluator, list []any, args []any) any {
	partial := false
	if len(args) == 2 {
		var ok bool
		if partial, ok = args[1].(bool); !ok {
			return undefined{}
		}
	}
	part, isObject := args[0].(*object)
	return slices.ContainsFunc(list, func(v any) bool {
		if whole, ok := v.(*object); ok && isObject && partial {
			return ev.within(part, whole)
		}
		return ev.equal(args[0], v)
	})
}

func arraySlice(_ *evaluator, list []any, args []any) any {
	start, ok := whole(args[0])
	count := len(list)
	if ok && len(args) == 2 {
		count, ok = whole(args[1])
	}
	if !ok {
		return undefined{}
	}
	if start < 0 {
		start = max(start+len(list), 0)
	}
	start = min(start, len(list))
	end := start + max(min(count, len(list)-start), 0)
	return list[start:end:end]
}
