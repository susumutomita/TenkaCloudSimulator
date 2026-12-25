package expression

import (
	"encoding/base64"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxRange is the official element limit of range().
const maxRange = 10000

func call(low, high int, f func(s *Scope, args []any) (any, error)) *Function {
	return &Function{Min: low, Max: high, Call: f}
}

func stringArgument(value any) (string, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	return "", Errorf("expected a string, got %s.", kindOf(value))
}

func integerArgument(value any) (int64, error) {
	if n, ok := integer(value); ok {
		return n, nil
	}
	return 0, Errorf("expected an integer, got %s.", kindOf(value))
}

func arrayArgument(value any) ([]any, error) {
	if items, ok := value.([]any); ok {
		return items, nil
	}
	return nil, Errorf("expected an array, got %s.", kindOf(value))
}

func objectArgument(value any) (map[string]any, error) {
	if object, ok := value.(map[string]any); ok {
		return object, nil
	}
	return nil, Errorf("expected an object, got %s.", kindOf(value))
}

// texts adapts a function of strings; every argument costs its length.
func texts(low, high int, f func(b *Budget, args []string) (any, error)) *Function {
	return call(low, high, func(s *Scope, args []any) (any, error) {
		out := make([]string, len(args))
		for i, arg := range args {
			text, err := stringArgument(arg)
			if err != nil {
				return nil, err
			}
			if err := s.Budget.Grow(len(text)); err != nil {
				return nil, err
			}
			out[i] = text
		}
		return f(s.Budget, out)
	})
}

// condition evaluates an argument that must be a boolean.
func condition(s *Scope, n *Node) (bool, error) {
	value, err := s.Eval(n)
	if err != nil {
		return false, err
	}
	truth, ok := value.(bool)
	if !ok {
		return false, Errorf("The template function expects a boolean condition, got %s.", kindOf(value))
	}
	return truth, nil
}

// connective is and() when stop is false and or() when stop is true.
func connective(stop bool) *Function {
	return &Function{Min: 1, Max: -1, Lazy: func(s *Scope, args []*Node) (any, error) {
		for _, arg := range args {
			truth, err := condition(s, arg)
			if err != nil {
				return nil, err
			}
			if truth == stop {
				return stop, nil
			}
		}
		return !stop, nil
	}}
}

func comparison(accept func(int) bool) *Function {
	return call(2, 2, func(s *Scope, args []any) (any, error) {
		order, err := s.Budget.compare(args[0], args[1])
		return accept(order), err
	})
}

// arithmetic applies an integer operation, or the decimal one when either
// operand is not an integer. An integer overflow is an error.
func arithmetic(whole func(a, b int64) (int64, bool), decimal func(a, b float64) float64) *Function {
	return call(2, 2, func(s *Scope, args []any) (any, error) {
		a, okA := args[0].(int64)
		b, okB := args[1].(int64)
		if okA && okB {
			n, ok := whole(a, b)
			if !ok {
				return nil, Errorf("the result is undefined or outside the range of integers.")
			}
			return n, nil
		}
		x, okX := toFloat(args[0])
		y, okY := toFloat(args[1])
		if !okX || !okY {
			return nil, Errorf("expected two numbers, got %s and %s.", kindOf(args[0]), kindOf(args[1]))
		}
		f := decimal(x, y)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, Errorf("the result is undefined.")
		}
		return f, nil
	})
}

func addWhole(a, b int64) (int64, bool) { n := a + b; return n, (n > a) == (b > 0) || b == 0 }

func subWhole(a, b int64) (int64, bool) { n := a - b; return n, (n < a) == (b > 0) || b == 0 }

func mulWhole(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	n := a * b
	return n, n/b == a && !(a == math.MinInt64 && b == -1) && !(b == math.MinInt64 && a == -1)
}

func divWhole(a, b int64) (int64, bool) {
	if b == 0 || a == math.MinInt64 && b == -1 {
		return 0, false
	}
	return a / b, true
}

func modWhole(a, b int64) (int64, bool) {
	if b == 0 || b == -1 {
		return 0, b == -1
	}
	return a % b, true
}

// extreme returns the largest or smallest argument or element of one array.
func extreme(sign int) *Function {
	return call(1, -1, func(s *Scope, args []any) (any, error) {
		if items, ok := args[0].([]any); ok && len(args) == 1 {
			args = items
		}
		if err := s.Budget.Step(len(args)); err != nil {
			return nil, err
		}
		if len(args) == 0 {
			return nil, Errorf("expected at least one number.")
		}
		best := args[0]
		for _, arg := range args {
			if _, ok := toFloat(arg); !ok {
				return nil, Errorf("expected numbers, got %s.", kindOf(arg))
			}
			if order, _ := s.Budget.compare(arg, best); order == sign {
				best = arg
			}
		}
		return best, nil
	})
}

// joinTexts writes texts one after another once their total is charged.
func joinTexts(b *Budget, parts []string, separator string) (string, error) {
	total := len(separator) * max(len(parts)-1, 0)
	for _, part := range parts {
		total += len(part)
	}
	if err := b.Grow(total); err != nil {
		return "", err
	}
	return strings.Join(parts, separator), nil
}

func concat(s *Scope, args []any) (any, error) {
	if len(args) > 0 {
		if _, ok := args[0].([]any); ok {
			out := []any{}
			for _, arg := range args {
				items, err := arrayArgument(arg)
				if err != nil {
					return nil, err
				}
				if err := s.Budget.Step(len(items)); err != nil {
					return nil, err
				}
				out = append(out, items...)
			}
			return out, nil
		}
	}
	parts := make([]string, len(args))
	for i, arg := range args {
		switch arg.(type) {
		case string, int64, float64, bool:
		default:
			return nil, Errorf("expected strings or arrays, got %s.", kindOf(arg))
		}
		parts[i], _ = s.Budget.String(arg)
	}
	return joinTexts(s.Budget, parts, "")
}

func contains(s *Scope, args []any) (any, error) {
	switch container := args[0].(type) {
	case string:
		needle, err := s.Budget.String(args[1])
		if err != nil {
			return nil, err
		}
		if err := s.Budget.Grow(len(container)); err != nil {
			return nil, err
		}
		return s.Budget.Contains(container, needle)
	case []any:
		for _, item := range container {
			if same, err := s.Budget.Equal(item, args[1]); same || err != nil {
				return same, err
			}
		}
		return false, nil
	case map[string]any:
		name, err := s.Budget.String(args[1])
		if err != nil {
			return nil, err
		}
		_, found, err := s.Budget.Property(container, name)
		return found, err
	}
	return nil, Errorf("expected an array, an object or a string, got %s.", kindOf(args[0]))
}

func length(s *Scope, args []any) (any, error) {
	switch v := args[0].(type) {
	case string:
		return int64(utf8.RuneCountInString(v)), s.Budget.Grow(len(v))
	case []any:
		return int64(len(v)), nil
	case map[string]any:
		return int64(len(v)), nil
	}
	return nil, Errorf("expected an array, an object or a string, got %s.", kindOf(args[0]))
}

func empty(s *Scope, args []any) (any, error) {
	switch v := args[0].(type) {
	case nil:
		return true, nil
	case string:
		return v == "", nil
	case []any:
		return len(v) == 0, nil
	case map[string]any:
		return len(v) == 0, nil
	}
	return nil, Errorf("expected an array, an object or a string, got %s.", kindOf(args[0]))
}

// end returns the first or the last element or character.
func end(last bool) *Function {
	return call(1, 1, func(s *Scope, args []any) (any, error) {
		switch v := args[0].(type) {
		case string:
			r, size := utf8.DecodeRuneInString(v)
			if last {
				r, size = utf8.DecodeLastRuneInString(v)
			}
			if size == 0 {
				return "", nil
			}
			return string(r), nil
		case []any:
			switch {
			case len(v) == 0:
				return nil, nil
			case last:
				return v[len(v)-1], nil
			}
			return v[0], nil
		}
		return nil, Errorf("expected an array or a string, got %s.", kindOf(args[0]))
	})
}

// portion is take() or skip(); a count beyond either end stops there.
func portion(skip bool) *Function {
	return call(2, 2, func(s *Scope, args []any) (any, error) {
		n, err := integerArgument(args[1])
		if err != nil {
			return nil, err
		}
		cut := func(size int) (int, int) {
			at := int(min(max(n, 0), int64(size)))
			if skip {
				return at, size
			}
			return 0, at
		}
		switch v := args[0].(type) {
		case string:
			if err := s.Budget.Grow(len(v)); err != nil {
				return nil, err
			}
			runes := []rune(v)
			from, to := cut(len(runes))
			return string(runes[from:to]), nil
		case []any:
			from, to := cut(len(v))
			return v[from:to:to], nil
		}
		return nil, Errorf("expected an array or a string, got %s.", kindOf(args[0]))
	})
}

// identity is the comparable form of a value, for set functions.
func identity(b *Budget, value any) (string, error) {
	if f, ok := value.(float64); ok {
		if n, ok := integer(f); ok {
			value = n
		}
	}
	return b.Encode(value)
}

func distinct(b *Budget, lists ...[]any) ([]any, error) {
	seen := map[string]bool{}
	out := []any{}
	for _, list := range lists {
		for _, item := range list {
			key, err := identity(b, item)
			if err != nil {
				return nil, err
			}
			if !seen[key] {
				seen[key] = true
				out = append(out, item)
			}
		}
	}
	return out, nil
}

// sameKinds reads arguments that are all arrays or all objects.
func sameKinds(args []any) ([][]any, []map[string]any, error) {
	var lists [][]any
	var objects []map[string]any
	for _, arg := range args {
		switch v := arg.(type) {
		case []any:
			lists = append(lists, v)
		case map[string]any:
			objects = append(objects, v)
		default:
			return nil, nil, Errorf("expected arrays or objects, got %s.", kindOf(arg))
		}
	}
	if len(lists) > 0 && len(objects) > 0 {
		return nil, nil, Errorf("arrays and objects cannot be combined.")
	}
	return lists, objects, nil
}

func union(s *Scope, args []any) (any, error) {
	lists, objects, err := sameKinds(args)
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return distinct(s.Budget, lists...)
	}
	out := map[string]any{}
	for _, object := range objects {
		if err := overlay(s.Budget, out, object); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// overlay copies the members of from into the new object into. Objects of the
// same name merge; anything else is replaced.
func overlay(b *Budget, into, from map[string]any) error {
	if err := b.Step(len(from)); err != nil {
		return err
	}
	for key, value := range from {
		prior, okPrior := into[key].(map[string]any)
		next, okNext := value.(map[string]any)
		if okPrior && okNext {
			merged := map[string]any{}
			if err := overlay(b, merged, prior); err != nil {
				return err
			}
			if err := overlay(b, merged, next); err != nil {
				return err
			}
			value = merged
		}
		into[key] = value
	}
	return nil
}

func intersection(s *Scope, args []any) (any, error) {
	lists, objects, err := sameKinds(args)
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		common, err := distinct(s.Budget, lists[0])
		if err != nil {
			return nil, err
		}
		for _, list := range lists[1:] {
			present := map[string]bool{}
			for _, item := range list {
				key, err := identity(s.Budget, item)
				if err != nil {
					return nil, err
				}
				present[key] = true
			}
			kept := []any{}
			for _, item := range common {
				key, err := identity(s.Budget, item)
				if err != nil {
					return nil, err
				}
				if present[key] {
					kept = append(kept, item)
				}
			}
			common = kept
		}
		return common, nil
	}
	if err := s.Budget.Step(len(objects[0])); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for key, value := range objects[0] {
		shared := true
		for _, other := range objects[1:] {
			if err := s.Budget.Step(1); err != nil {
				return nil, err
			}
			candidate, ok := other[key]
			if !ok {
				shared = false
				break
			}
			if shared, err = s.Budget.Equal(value, candidate); err != nil {
				return nil, err
			} else if !shared {
				break
			}
		}
		if shared {
			out[key] = value
		}
	}
	return out, nil
}

func numbers(s *Scope, args []any) (any, error) {
	start, err := integerArgument(args[0])
	if err != nil {
		return nil, err
	}
	count, err := integerArgument(args[1])
	if err != nil {
		return nil, err
	}
	if count < 0 || count > maxRange || start > math.MaxInt32 || start < math.MinInt32 || start+count > math.MaxInt32 {
		return nil, Errorf("the count must be 0 to %d and the numbers must be 32-bit integers.", maxRange)
	}
	if err := s.Budget.Step(int(count)); err != nil {
		return nil, err
	}
	out := make([]any, count)
	for i := range out {
		out[i] = start + int64(i)
	}
	return out, nil
}

// find locates text inside text without case, as both languages do.
func find(last bool) *Function {
	return call(2, 2, func(s *Scope, args []any) (any, error) {
		if items, ok := args[0].([]any); ok {
			found := int64(-1)
			for i, item := range items {
				same, err := s.Budget.Equal(item, args[1])
				if err != nil {
					return nil, err
				}
				if same {
					found = int64(i)
					if !last {
						break
					}
				}
			}
			return found, nil
		}
		text, err := stringArgument(args[0])
		if err != nil {
			return nil, err
		}
		part, err := stringArgument(args[1])
		if err != nil {
			return nil, err
		}
		if err := s.Budget.Grow(len(text) + len(part)); err != nil {
			return nil, err
		}
		text, part = strings.ToLower(text), strings.ToLower(part)
		at := -1
		if part == "" {
			at = 0
			if last {
				at = len(text)
			}
		}
		if err := s.Budget.search(text, part, true, func(i int) bool { at = i; return last }); err != nil {
			return nil, err
		}
		if at < 0 {
			return int64(-1), nil
		}
		return int64(utf8.RuneCountInString(text[:at])), nil
	})
}

func substring(s *Scope, args []any) (any, error) {
	text, err := stringArgument(args[0])
	if err != nil {
		return nil, err
	}
	start, err := integerArgument(args[1])
	if err != nil {
		return nil, err
	}
	if err := s.Budget.Grow(len(text)); err != nil {
		return nil, err
	}
	runes := []rune(text)
	size := int64(len(runes)) - start
	if len(args) == 3 {
		if size, err = integerArgument(args[2]); err != nil {
			return nil, err
		}
	}
	if start < 0 || size < 0 || start > int64(len(runes)) || size > int64(len(runes))-start {
		return nil, Errorf("the index and length parameters must refer to a location within the string.")
	}
	return string(runes[start : start+size]), nil
}

func split(s *Scope, args []any) (any, error) {
	text, err := stringArgument(args[0])
	if err != nil {
		return nil, err
	}
	separators := []any{args[1]}
	if list, ok := args[1].([]any); ok {
		separators = list
	}
	if err := s.Budget.Step(len(separators)); err != nil {
		return nil, err
	}
	pieces := []string{text}
	for _, separator := range separators {
		by, err := stringArgument(separator)
		if err != nil {
			return nil, err
		}
		if by == "" {
			continue
		}
		if err := s.Budget.Grow(len(text)); err != nil {
			return nil, err
		}
		var next []string
		for _, piece := range pieces {
			from := 0
			if err := s.Budget.search(piece, by, false, func(at int) bool {
				next, from = append(next, piece[from:at]), at+len(by)
				return s.Budget.Step(1) == nil
			}); err != nil {
				return nil, err
			}
			next = append(next, piece[from:])
		}
		if err := s.Budget.Spent(); err != nil {
			return nil, err
		}
		pieces = next
	}
	out := make([]any, len(pieces))
	for i, piece := range pieces {
		out[i] = piece
	}
	return out, nil
}

func join(s *Scope, args []any) (any, error) {
	items, err := arrayArgument(args[0])
	if err != nil {
		return nil, err
	}
	separator, err := stringArgument(args[1])
	if err != nil {
		return nil, err
	}
	if err := s.Budget.Step(len(items)); err != nil {
		return nil, err
	}
	parts := make([]string, len(items))
	for i, item := range items {
		if parts[i], err = s.Budget.String(item); err != nil {
			return nil, err
		}
	}
	return joinTexts(s.Budget, parts, separator)
}

func toInteger(value any) (any, error) {
	switch v := value.(type) {
	case int64:
		return v, nil
	case float64:
		if n, ok := integer(math.Trunc(v)); ok {
			return n, nil
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(excerpt(v)), 10, 64); err == nil {
			return n, nil
		}
	}
	return nil, Errorf("%s cannot be converted to an integer.", kindOf(value))
}

func toDecimal(value any) (any, error) {
	if f, ok := toFloat(value); ok {
		return f, nil
	}
	if text, ok := value.(string); ok && len(text) <= 64 {
		if f, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f, nil
		}
	}
	return nil, Errorf("%s cannot be converted to a number.", kindOf(value))
}

func toBoolean(value any) (any, error) {
	switch v := value.(type) {
	case bool:
		return v, nil
	case int64:
		return v != 0, nil
	case string:
		switch {
		case strings.EqualFold(v, "true") || v == "1":
			return true, nil
		case strings.EqualFold(v, "false") || v == "0":
			return false, nil
		}
	}
	return nil, Errorf("%s cannot be converted to a boolean.", kindOf(value))
}

func convert(f func(any) (any, error)) *Function {
	return call(1, 1, func(s *Scope, args []any) (any, error) { return f(args[0]) })
}

const dataPrefix = "data:text/plain;charset=utf8;base64,"

func decodeBase64(text string) (any, error) {
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil || !utf8.Valid(data) {
		return nil, Errorf("the value is not base64 of UTF-8 text.")
	}
	return string(data), nil
}

func decodeDataURI(text string) (any, error) {
	header, data, found := strings.Cut(text, ",")
	if !found || !strings.HasPrefix(header, "data:") {
		return nil, Errorf("the value is not a data URI.")
	}
	if strings.HasSuffix(header, ";base64") {
		return decodeBase64(data)
	}
	return unescape(data)
}

func unescape(text string) (any, error) {
	out, err := url.PathUnescape(text)
	if err != nil || !utf8.ValidString(out) {
		return nil, Errorf("the value is not a URI-encoded string.")
	}
	return out, nil
}

// escape keeps only the unreserved characters of RFC 3986.
func escape(text string) string {
	return strings.ReplaceAll(url.QueryEscape(text), "+", "%20")
}

// common holds the functions both languages define alike.
var common = Functions{
	"if": {Min: 3, Max: 3, Lazy: func(s *Scope, args []*Node) (any, error) {
		truth, err := condition(s, args[0])
		if err != nil {
			return nil, err
		}
		if truth {
			return s.Eval(args[1])
		}
		return s.Eval(args[2])
	}},
	"and": connective(false),
	"or":  connective(true),
	"coalesce": {Min: 1, Max: -1, Lazy: func(s *Scope, args []*Node) (any, error) {
		for _, arg := range args {
			if value, err := s.Eval(arg); value != nil || err != nil {
				return value, err
			}
		}
		return nil, nil
	}},
	"not": call(1, 1, func(s *Scope, args []any) (any, error) {
		truth, ok := args[0].(bool)
		if !ok {
			return nil, Errorf("expected a boolean, got %s.", kindOf(args[0]))
		}
		return !truth, nil
	}),
	"equals": call(2, 2, func(s *Scope, args []any) (any, error) {
		return s.Budget.Equal(args[0], args[1])
	}),
	"less":            comparison(func(o int) bool { return o < 0 }),
	"lessorequals":    comparison(func(o int) bool { return o <= 0 }),
	"greater":         comparison(func(o int) bool { return o > 0 }),
	"greaterorequals": comparison(func(o int) bool { return o >= 0 }),

	"add": arithmetic(addWhole, func(a, b float64) float64 { return a + b }),
	"sub": arithmetic(subWhole, func(a, b float64) float64 { return a - b }),
	"mul": arithmetic(mulWhole, func(a, b float64) float64 { return a * b }),
	"div": arithmetic(divWhole, func(a, b float64) float64 { return a / b }),
	"mod": arithmetic(modWhole, math.Mod),
	"max": extreme(1),
	"min": extreme(-1),

	"array": call(1, 1, func(s *Scope, args []any) (any, error) {
		if items, ok := args[0].([]any); ok {
			return items, nil
		}
		return []any{args[0]}, nil
	}),
	"createarray":  call(0, -1, func(s *Scope, args []any) (any, error) { return args, nil }),
	"concat":       call(1, -1, concat),
	"contains":     call(2, 2, contains),
	"length":       call(1, 1, length),
	"empty":        call(1, 1, empty),
	"first":        end(false),
	"last":         end(true),
	"skip":         portion(true),
	"take":         portion(false),
	"union":        call(1, -1, union),
	"intersection": call(1, -1, intersection),
	"range":        call(2, 2, numbers),
	"join":         call(2, 2, join),

	"int":   convert(toInteger),
	"float": convert(toDecimal),
	"bool":  convert(toBoolean),
	"string": call(1, 1, func(s *Scope, args []any) (any, error) {
		return s.Budget.String(args[0])
	}),
	"json": call(1, 1, func(s *Scope, args []any) (any, error) {
		text, err := stringArgument(args[0])
		if err != nil {
			return nil, err
		}
		return s.Budget.Decode(text)
	}),

	"indexof":     find(false),
	"lastindexof": find(true),
	"substring":   call(2, 3, substring),
	"split":       call(2, 2, split),
	"tolower":     texts(1, 1, func(_ *Budget, a []string) (any, error) { return strings.ToLower(a[0]), nil }),
	"toupper":     texts(1, 1, func(_ *Budget, a []string) (any, error) { return strings.ToUpper(a[0]), nil }),
	"trim":        texts(1, 1, func(_ *Budget, a []string) (any, error) { return strings.TrimSpace(a[0]), nil }),
	"startswith": texts(2, 2, func(_ *Budget, a []string) (any, error) {
		return strings.HasPrefix(strings.ToLower(a[0]), strings.ToLower(a[1])), nil
	}),
	"endswith": texts(2, 2, func(_ *Budget, a []string) (any, error) {
		return strings.HasSuffix(strings.ToLower(a[0]), strings.ToLower(a[1])), nil
	}),
	"replace": texts(3, 3, func(b *Budget, a []string) (any, error) {
		if a[1] == "" {
			return nil, Errorf("the text to replace is empty.")
		}
		var out strings.Builder
		from := 0
		if err := b.search(a[0], a[1], false, func(at int) bool {
			if b.Grow(len(a[2])) != nil {
				return false
			}
			out.WriteString(a[0][from:at])
			out.WriteString(a[2])
			from = at + len(a[1])
			return true
		}); err != nil {
			return nil, err
		}
		out.WriteString(a[0][from:])
		return out.String(), b.Spent()
	}),
	"base64":         texts(1, 1, func(_ *Budget, a []string) (any, error) { return base64.StdEncoding.EncodeToString([]byte(a[0])), nil }),
	"base64tostring": texts(1, 1, func(_ *Budget, a []string) (any, error) { return decodeBase64(a[0]) }),
	"datauri": texts(1, 1, func(_ *Budget, a []string) (any, error) {
		return dataPrefix + base64.StdEncoding.EncodeToString([]byte(a[0])), nil
	}),
	"datauritostring":      texts(1, 1, func(_ *Budget, a []string) (any, error) { return decodeDataURI(a[0]) }),
	"uricomponent":         texts(1, 1, func(_ *Budget, a []string) (any, error) { return escape(a[0]), nil }),
	"uricomponenttostring": texts(1, 1, func(_ *Budget, a []string) (any, error) { return unescape(a[0]) }),
}
