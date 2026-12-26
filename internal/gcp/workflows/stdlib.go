package workflows

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// function is a function of the standard library.
type function struct {
	params    []param
	blocks    bool // it waits or writes, so only a call step can call it
	predicate bool // it can decide whether a try runs again
	run       func(*thread, []value) (value, error)
}

const (
	maxSleep = 31536000 // seconds
	costZone = 100000   // of reading a time zone
)

// need is a list of required parameters, the ones after a "?" are optional.
func need(names string) []param {
	params, optional := []param{}, false
	for _, name := range strings.Fields(names) {
		if name == "?" {
			optional = true
			continue
		}
		p := param{name: name}
		if optional {
			p.fallback = &template{fixed: true}
		}
		params = append(params, p)
	}
	return params
}

var functions map[string]*function

func init() {
	define := func(params string, run func(*thread, []value) (value, error)) *function {
		return &function{params: need(params), run: run}
	}
	pure := func(params string, run func([]value) (value, error)) *function {
		return define(params, func(_ *thread, a []value) (value, error) { return run(a) })
	}
	// texts is a function of texts, whose lengths it charges.
	texts := func(params string, run func(*thread, []string) (value, error)) *function {
		return define(params, func(t *thread, a []value) (value, error) {
			given, size := make([]string, len(a)), costNode
			for i, v := range a {
				s, ok := v.(string)
				if !ok {
					return nil, typeError("The argument %d must be a string; got: %s", i+1, typeOf(v))
				}
				given[i], size = s, size+4*len(s)
			}
			if err := t.m.charge(size); err != nil {
				return nil, err
			}
			return run(t, given)
		})
	}
	waits := func(f *function) *function { f.blocks = true; return f }
	decides := func(retry func(value) bool) *function {
		f := define("exception", func(t *thread, a []value) (value, error) { return retry(a[0]), t.m.charge(2 * sizeOf(a[0])) })
		f.predicate = true
		return f
	}
	functions = map[string]*function{
		"double": pure("x", toDoubleValue), "int": pure("x", toInteger), "string": pure("x", toText),
		"keys": define("map", func(t *thread, a []value) (value, error) {
			o, ok := a[0].(*object)
			if !ok {
				return nil, typeError("The argument of 'keys' must be a map; got: %s", typeOf(a[0]))
			}
			if err := t.m.charge(costNode + 16*o.size); err != nil {
				return nil, err
			}
			items := make([]value, 0, len(o.members))
			for _, name := range o.keys() {
				items = append(items, name)
			}
			return t.list(items)
		}),
		"len": define("x", length),
		"default": pure("val defaultVal", func(a []value) (value, error) {
			if a[0] == nil {
				return a[1], nil
			}
			return a[0], nil
		}),
		"if": pure("condition ifTrue ifFalse", func(a []value) (value, error) {
			yes, ok := a[0].(bool)
			if !ok && a[0] != nil {
				return nil, typeError("The condition of 'if' must be a boolean; got: %s", typeOf(a[0]))
			}
			if yes {
				return a[1], nil
			}
			return a[2], nil
		}),
		"get_type": pure("arg", func(a []value) (value, error) { return typeOf(a[0]), nil }),

		"base64.decode": define("data ? padding", fromBase64), "base64.encode": define("data ? padding", toBase64),
		"hash.compute_checksum": define("data algorithm", func(t *thread, a []value) (value, error) { return digest(t, a[0], a[1], nil, false) }),
		"hash.compute_hmac":     define("key data algorithm", func(t *thread, a []value) (value, error) { return digest(t, a[1], a[2], a[0], true) }),

		"json.decode": define("data", func(t *thread, a []value) (value, error) {
			data, ok := a[0].([]byte)
			if s, is := a[0].(string); is {
				data, ok = []byte(s), true
			}
			if !ok {
				return nil, typeError("The argument of json.decode must be bytes or a string; got: %s", typeOf(a[0]))
			}
			if err := t.m.charge(costNode + 64*len(data)); err != nil {
				return nil, err
			}
			return decodeJSON(data)
		}),
		"json.encode": define("data ? indent", func(t *thread, a []value) (value, error) {
			s, err := indented(t, a)
			return []byte(s), err
		}),
		"json.encode_to_string": define("data ? indent", func(t *thread, a []value) (value, error) {
			s, err := indented(t, a)
			if err != nil {
				return nil, err
			}
			return newString(s)
		}),

		"list.concat":  define("objs val", func(t *thread, a []value) (value, error) { return extended(t, a, false) }),
		"list.prepend": define("objs val", func(t *thread, a []value) (value, error) { return extended(t, a, true) }),

		"map.get": define("map keys", lookUp),
		"map.delete": define("map key", func(t *thread, a []value) (value, error) {
			o, ok := a[0].(*object)
			key, is := a[1].(string)
			if !ok || !is {
				return nil, typeError("map.delete takes a map and a string; got: %s and %s", typeOf(a[0]), typeOf(a[1]))
			}
			return t.changed(o, func(members map[string]value) error { delete(members, key); return nil })
		}),
		"map.merge":        define("first second", func(t *thread, a []value) (value, error) { return merge(t, a[0], a[1], false) }),
		"map.merge_nested": define("first second", func(t *thread, a []value) (value, error) { return merge(t, a[0], a[1], true) }),

		"math.abs": pure("x", func(a []value) (value, error) {
			switch v := a[0].(type) {
			case int64:
				if v == math.MinInt64 {
					return nil, valueError("The integer has no absolute value of 64 bits")
				}
				return max(v, -v), nil
			case float64:
				return math.Abs(v), nil
			}
			return nil, typeError("The argument must be a number; got: %s", typeOf(a[0]))
		}),
		"math.floor": pure("x", func(a []value) (value, error) {
			switch v := a[0].(type) {
			case int64:
				return v, nil
			case float64:
				return whole(math.Floor(v))
			}
			return nil, typeError("The argument must be a number; got: %s", typeOf(a[0]))
		}),
		"math.max": pure("x y", func(a []value) (value, error) { return extreme(">", a) }),
		"math.min": pure("x y", func(a []value) (value, error) { return extreme("<", a) }),

		"retry.always": decides(func(value) bool { return true }), "retry.never": decides(func(value) bool { return false }),
		"http.default_retry_predicate":                decides(transient([]int64{429, 502, 503, 504}, "ConnectionError", "ConnectionFailedError", "TimeoutError")),
		"http.default_retry_predicate_non_idempotent": decides(transient([]int64{429, 503}, "ConnectionFailedError")),

		"sys.get_env": define("name ? default", func(t *thread, a []value) (value, error) {
			name, ok := a[0].(string)
			_, is := a[1].(string)
			if !ok || !is && a[1] != nil {
				return nil, typeError("sys.get_env takes strings; got: %s and %s", typeOf(a[0]), typeOf(a[1]))
			}
			if v, set := t.m.environment[name]; set {
				return v, nil
			}
			return a[1], t.m.charge(len(name))
		}),
		"sys.now": define("", func(t *thread, _ []value) (value, error) { return seconds(t.m.now), nil }),
		"sys.log": waits(define("? data severity text json timeout", logged)),
		"sys.sleep": waits(define("seconds", func(t *thread, a []value) (value, error) {
			n, ok := toDouble(a[0])
			if !ok {
				return nil, typeError("The seconds of sys.sleep must be a number; got: %s", typeOf(a[0]))
			}
			if !(n >= 0 && n <= maxSleep) {
				return nil, valueError("The seconds of sys.sleep must be from 0 to %d", maxSleep)
			}
			return nil, t.sleep(t.m.now.Add(time.Duration(n * float64(time.Second))))
		})),
		"sys.sleep_until": waits(define("time", func(t *thread, a []value) (value, error) {
			until, err := parseTime(a[0])
			if err != nil {
				return nil, err
			}
			if until.After(t.m.now.Add(maxSleep * time.Second)) {
				return nil, valueError("sys.sleep_until waits at most one year")
			}
			return nil, t.sleep(until)
		})),

		"text.decode": define("data ? charset", decodeText), "text.encode": define("text ? charset", encodeText),
		"text.find_all": texts("source substr", func(t *thread, a []string) (value, error) {
			found, err := t.places(a[0], a[1])
			if err != nil {
				return nil, err
			}
			items, runes, last := make([]value, len(found)), 0, 0
			for i, m := range found {
				runes, last = runes+utf8.RuneCountInString(a[0][last:m.from]), m.from
				items[i] = int64(runes)
			}
			return t.list(items)
		}),
		"text.replace_all": texts("source substr repl", func(t *thread, a []string) (value, error) {
			found, err := t.places(a[0], a[1])
			if err != nil {
				return nil, err
			}
			return replaced(a[0], found, a[2])
		}),
		"text.find_all_regex": texts("source regexp", func(t *thread, a []string) (value, error) {
			found, err := t.search(a[0], a[1], -1)
			if err != nil {
				return nil, err
			}
			items, runes, last, size := []value{}, 0, 0, 0
			for _, m := range found {
				runes, last = runes+utf8.RuneCountInString(a[0][last:m.from]), m.from
				o, err := newObject(map[string]value{"index": int64(runes), "match": a[0][m.from:m.to]})
				if err == nil {
					size += o.size
					err = fits(size, 0)
				}
				if err == nil {
					err = t.m.charge(10 * costNode)
				}
				if err != nil {
					return nil, err
				}
				items = append(items, o)
			}
			return t.list(items)
		}),
		"text.match_regex": texts("source regexp", func(t *thread, a []string) (value, error) {
			found, err := t.search(a[0], a[1], 1)
			return len(found) > 0, err
		}),
		"text.replace_all_regex": texts("source regexp repl", replaceRegex),
		"text.split": texts("source separator", func(t *thread, a []string) (value, error) {
			if a[1] == "" {
				return nil, valueError("The separator must not be an empty string")
			}
			found, err := t.places(a[0], a[1])
			if err != nil {
				return nil, err
			}
			items, last := make([]value, 0, len(found)+1), 0
			for _, m := range found {
				items, last = append(items, a[0][last:m.from]), m.to
			}
			return t.list(append(items, a[0][last:]))
		}),
		"text.substring": define("source start end", substring),
		"text.to_lower":  texts("source", func(_ *thread, a []string) (value, error) { return newString(strings.ToLower(a[0])) }),
		"text.to_upper":  texts("source", func(_ *thread, a []string) (value, error) { return newString(strings.ToUpper(a[0])) }),
		"text.url_decode": texts("source", func(_ *thread, a []string) (value, error) {
			s, err := url.QueryUnescape(a[0])
			if err != nil {
				return nil, valueError("The text has a %% that no two hexadecimal characters follow")
			}
			return newString(strings.ToValidUTF8(s, "\uFFFD"))
		}),
		"text.url_encode":      texts("source", func(_ *thread, a []string) (value, error) { return escapeURL(a[0], "%20") }),
		"text.url_encode_plus": texts("source", func(_ *thread, a []string) (value, error) { return escapeURL(a[0], "+") }),

		"time.format": define("seconds ? timezone", formatTime),
		"time.parse": pure("value", func(a []value) (value, error) {
			at, err := parseTime(a[0])
			if err != nil {
				return nil, err
			}
			return seconds(at), nil
		}),
		"uuid.generate": define("", func(t *thread, _ []value) (value, error) { return t.m.uuid(), t.m.charge(40 * costNode) }),
	}
}

// list is newList for a list that a function made, which it charges.
func (t *thread) list(items []value) (value, error) {
	if err := t.m.charge(costNode + len(items)*word); err != nil {
		return nil, err
	}
	return newList(items)
}

// changed returns a copy of o after a change.
func (t *thread) changed(o *object, change func(map[string]value) error) (value, error) {
	if err := t.m.charge(costNode + len(o.members)*4*word); err != nil {
		return nil, err
	}
	members := maps.Clone(o.members)
	if err := change(members); err != nil {
		return nil, err
	}
	return newObject(members)
}

func whole(f float64) (value, error) {
	if f < -(1<<63) || f >= 1<<63 {
		return nil, valueError("The number does not fit into an integer of 64 bits")
	}
	return int64(f), nil
}

func toInteger(a []value) (value, error) {
	switch v := a[0].(type) {
	case int64:
		return v, nil
	case float64:
		return whole(math.Trunc(v))
	case string:
		if len(v) <= 32 {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n, nil
			}
		}
		return nil, valueError("The string is not an integer: %.40q", v)
	}
	return nil, typeError("The argument of 'int' must be a number or a string; got: %s", typeOf(a[0]))
}

func toDoubleValue(a []value) (value, error) {
	if f, ok := toDouble(a[0]); ok {
		return f, nil
	}
	if v, ok := a[0].(string); ok {
		// 400 characters are more than the longest double needs.
		if len(v) <= 400 {
			if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
				return f, nil
			}
		}
		return nil, valueError("The string is not a double: %.40q", v)
	}
	return nil, typeError("The argument of 'double' must be a number or a string; got: %s", typeOf(a[0]))
}

func toText(a []value) (value, error) {
	s, ok := text(a[0])
	if !ok {
		return nil, typeError("The argument of 'string' must be a number, a boolean or a string; got: %s", typeOf(a[0]))
	}
	return s, nil
}

func length(t *thread, a []value) (value, error) {
	switch v := a[0].(type) {
	case string:
		return int64(utf8.RuneCountInString(v)), t.m.charge(len(v))
	case *list:
		return int64(len(v.items)), nil
	case *object:
		return int64(len(v.members)), nil
	}
	return nil, typeError("The argument of 'len' must be a list, a map or a string; got: %s", typeOf(a[0]))
}

func bytesOf(t *thread, v value) ([]byte, error) {
	data, ok := v.([]byte)
	if !ok {
		return nil, typeError("The data must be bytes; got: %s", typeOf(v))
	}
	return data, t.m.charge(costNode + 8*len(data))
}

func alphabet(v value) (*base64.Encoding, error) {
	padding, ok := v.(bool)
	if !ok && v != nil {
		return nil, typeError("The padding must be a boolean; got: %s", typeOf(v))
	}
	if ok && !padding {
		return base64.RawStdEncoding, nil
	}
	return base64.StdEncoding, nil
}

func fromBase64(t *thread, a []value) (value, error) {
	s, ok := a[0].(string)
	if !ok {
		return nil, typeError("The data of base64.decode must be a string; got: %s", typeOf(a[0]))
	}
	encoding, err := alphabet(a[1])
	if err != nil {
		return nil, err
	}
	if err := t.m.charge(costNode + 2*len(s)); err != nil {
		return nil, err
	}
	data, err := encoding.DecodeString(s) // It ignores line ends.
	if err != nil {
		return nil, valueError("The data is not valid Base64")
	}
	return data, nil
}

func toBase64(t *thread, a []value) (value, error) {
	data, err := bytesOf(t, a[0])
	if err != nil {
		return nil, err
	}
	encoding, err := alphabet(a[1])
	if err != nil {
		return nil, err
	}
	return newString(encoding.EncodeToString(data))
}

func digest(t *thread, of, algorithm, key value, keyed bool) (value, error) {
	data, err := bytesOf(t, of)
	if err != nil {
		return nil, err
	}
	name, ok := algorithm.(string)
	if !ok {
		return nil, typeError("The algorithm must be a string; got: %s", typeOf(algorithm))
	}
	made := map[string]func() hash.Hash{"MD5": md5.New, "SHA1": sha1.New, "SHA224": sha256.New224, "SHA256": sha256.New, "SHA384": sha512.New384, "SHA512": sha512.New}[name]
	if made == nil {
		return nil, valueError("The hashing algorithm is not supported: %.40q", name)
	}
	h := made
	if keyed {
		secret, err := bytesOf(t, key)
		if err != nil {
			return nil, err
		}
		h = func() hash.Hash { return hmac.New(made, secret) }
	}
	sum := h()
	sum.Write(data)
	return sum.Sum(nil), nil
}

func indented(t *thread, a []value) (string, error) {
	prefix, indent := "", ""
	switch v := a[1].(type) {
	case nil:
	case bool:
		if v {
			indent = "    "
		}
	case *object:
		indent = "    "
		for name, to := range map[string]*string{"prefix": &prefix, "indent": &indent} {
			if given, there := v.members[name]; there {
				s, ok := given.(string)
				if !ok {
					return "", typeError("The %s of indent must be a string; got: %s", name, typeOf(given))
				}
				*to = s
			}
		}
	default:
		return "", typeError("The indent must be a boolean or a map; got: %s", typeOf(a[1]))
	}
	// Every element has a line of its own with the prefix and its depth in indents.
	lines := sizeOf(a[0])/word + 2
	whitespace := lines * (len(prefix) + depthOf(a[0])*len(indent))
	if whitespace > 8*maxString {
		return "", memoryError("The JSON text would be larger than the limit of %d bytes", maxString)
	}
	if err := t.m.charge(costNode + 16*sizeOf(a[0]) + whitespace); err != nil {
		return "", err
	}
	s, err := encodeJSON(a[0], prefix, indent)
	if err == nil && len(s) > maxString {
		err = memoryError("The JSON text is larger than the limit of %d bytes", maxString)
	}
	return s, err
}

func extended(t *thread, a []value, front bool) (value, error) {
	l, ok := a[0].(*list)
	if !ok {
		return nil, typeError("The first argument must be a list; got: %s", typeOf(a[0]))
	}
	if front {
		return t.list(append([]value{a[1]}, l.items...))
	}
	return t.list(append(slices.Clip(l.items), a[1]))
}

func lookUp(t *thread, a []value) (value, error) {
	if err := t.m.charge(costNode + 4*sizeOf(a[1])); err != nil {
		return nil, err
	}
	keys := []value{a[1]}
	if l, ok := a[1].(*list); ok {
		keys = l.items
	}
	at := a[0]
	for _, key := range keys {
		name, ok := key.(string)
		if !ok {
			return nil, typeError("The key of map.get must be a string or a list of strings; got: %s", typeOf(key))
		}
		o, ok := at.(*object)
		if !ok {
			return nil, nil
		}
		at = o.members[name]
	}
	return at, nil
}

func merge(t *thread, first, second value, nested bool) (value, error) {
	a, ok := first.(*object)
	b, is := second.(*object)
	if !ok || !is {
		return nil, typeError("Only two maps can be merged; got: %s and %s", typeOf(first), typeOf(second))
	}
	if err := t.m.charge(costNode + len(b.members)*4*word); err != nil {
		return nil, err
	}
	return t.changed(a, func(members map[string]value) error {
		for name, v := range b.members {
			_, left := members[name].(*object)
			if _, right := v.(*object); nested && left && right {
				var err error
				if v, err = merge(t, members[name], v, true); err != nil {
					return err
				}
			}
			members[name] = v
		}
		return nil
	})
}

func extreme(op string, a []value) (value, error) {
	first, err := ordered(op, a[0], a[1])
	if err != nil {
		return nil, err
	}
	v := a[1]
	if first.(bool) {
		v = a[0]
	}
	_, x := a[0].(int64)
	_, y := a[1].(int64)
	if f, _ := toDouble(v); !x || !y {
		return f, nil
	}
	return v, nil
}

// transient tells whether an error has one of the HTTP codes or tags.
func transient(codes []int64, tags ...string) func(value) bool {
	return func(v value) bool {
		o, ok := v.(*object)
		if !ok {
			return false
		}
		if code, ok := o.members["code"].(int64); ok && slices.Contains(codes, code) {
			return true
		}
		l, ok := o.members["tags"].(*list)
		return ok && slices.ContainsFunc(l.items, func(v value) bool {
			tag, ok := v.(string)
			return ok && slices.Contains(tags, tag)
		})
	}
}

// logged checks a log entry. There is no Cloud Logging that would keep it.
func logged(_ *thread, a []value) (value, error) {
	data, severity, text, tree, timeout := a[0], a[1], a[2], a[3], a[4]
	given := 0
	for _, v := range []value{data, text, tree} {
		if v != nil {
			given++
		}
	}
	if given != 1 {
		return nil, typeError("sys.log needs exactly one of data, text and json")
	}
	if _, ok := data.([]byte); ok {
		return nil, typeError("The data of sys.log cannot be bytes")
	}
	if _, ok := text.([]byte); ok {
		return nil, typeError("The text of sys.log cannot be bytes")
	}
	if _, ok := tree.(*object); !ok && tree != nil {
		return nil, typeError("The json of sys.log must be a map; got: %s", typeOf(tree))
	}
	if _, ok := toDouble(timeout); !ok && timeout != nil {
		return nil, typeError("The timeout of sys.log must be a number; got: %s", typeOf(timeout))
	}
	name, ok := severity.(string)
	if severity != nil && (!ok || !slices.Contains([]string{"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}, name)) {
		return nil, valueError("The severity of sys.log is not one of Cloud Logging")
	}
	return nil, nil
}

func decodeText(t *thread, a []value) (value, error) {
	data, err := bytesOf(t, a[0])
	if err != nil {
		return nil, err
	}
	latin, highest, err := charset(a[1])
	if err != nil {
		return nil, err
	}
	if !latin {
		return newString(strings.ToValidUTF8(string(data), "\uFFFD"))
	}
	var b strings.Builder
	for _, c := range data {
		if rune(c) > highest {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteRune(rune(c))
		}
	}
	return newString(b.String())
}

// charset tells whether the named one has a byte for each character, and then
// which character is its highest.
func charset(v value) (bytes bool, highest rune, err error) {
	name, ok := v.(string)
	if !ok && v != nil {
		return false, 0, typeError("The charset must be a string; got: %s", typeOf(v))
	}
	if len(name) <= 32 {
		switch strings.ToUpper(name) {
		case "", "UTF-8", "UTF8":
			return false, 0, nil
		case "US-ASCII", "ASCII":
			return true, 0x7F, nil
		case "ISO-8859-1", "LATIN1":
			return true, 0xFF, nil
		}
	}
	return false, 0, valueError("The simulator does not support the charset %.40q. It has UTF-8, US-ASCII and ISO-8859-1", name)
}

func encodeText(t *thread, a []value) (value, error) {
	s, ok := a[0].(string)
	if !ok {
		return nil, typeError("The text must be a string; got: %s", typeOf(a[0]))
	}
	latin, highest, err := charset(a[1])
	if err != nil {
		return nil, err
	}
	if err := t.m.charge(costNode + 8*len(s)); err != nil {
		return nil, err
	}
	if !latin {
		return []byte(s), nil
	}
	data := make([]byte, 0, len(s))
	for _, r := range s {
		if r > highest {
			return nil, valueError("The charset does not have the character %q", r)
		}
		data = append(data, byte(r))
	}
	return data, nil
}

// places finds where sub stands in s, one after another. Package strings can
// compare all of a long sub at each place. This search (Knuth, Morris, Pratt)
// reads each text once.
func (t *thread) places(s, sub string) ([]span, error) {
	if err := t.m.charge(16 * (len(s) + len(sub))); err != nil {
		return nil, err
	}
	found := []span{}
	if sub == "" { // It stands before every character and at the end.
		for i := range s {
			found = append(found, span{i, i})
		}
		return append(found, span{len(s), len(s)}), nil
	}
	if len(sub) > len(s) {
		return found, nil
	}
	// The length of the longest start of sub that ends at each of its bytes.
	starts := make([]int32, len(sub))
	same := int32(0)
	follow := func(c byte) {
		for same > 0 && c != sub[same] {
			same = starts[same-1]
		}
		if c == sub[same] {
			same++
		}
	}
	for i := 1; i < len(sub); i++ {
		follow(sub[i])
		starts[i] = same
	}
	same = 0
	for i := range len(s) {
		if follow(s[i]); int(same) == len(sub) {
			found, same = append(found, span{i + 1 - len(sub), i + 1}), 0
		}
	}
	return found, nil
}

func replaceRegex(t *thread, a []string) (value, error) {
	found, err := t.search(a[0], a[1], -1)
	if err != nil {
		return nil, err
	}
	return replaced(a[0], found, a[2])
}

// replaced is s with another text in the place of each span.
func replaced(s string, found []span, by string) (value, error) {
	size := len(s)
	for _, m := range found {
		size += len(by) - (m.to - m.from)
	}
	if size > maxString {
		return nil, memoryError("The string is larger than the limit of %d bytes", maxString)
	}
	var b strings.Builder
	last := 0
	for _, m := range found {
		b.WriteString(s[last:m.from])
		b.WriteString(by)
		last = m.to
	}
	return b.String() + s[last:], nil
}

func substring(t *thread, a []value) (value, error) {
	s, ok := a[0].(string)
	start, first := a[1].(int64)
	end, second := a[2].(int64)
	if !ok || !first || !second {
		return nil, typeError("text.substring takes a string and two integers; got: %s, %s and %s", typeOf(a[0]), typeOf(a[1]), typeOf(a[2]))
	}
	if err := t.m.charge(costNode + 8*len(s)); err != nil {
		return nil, err
	}
	runes := []rune(s)
	clamp := func(i int64) int64 {
		if i < 0 {
			i = max(i, -int64(len(runes))) + int64(len(runes))
		}
		return min(i, int64(len(runes)))
	}
	from, to := clamp(start), clamp(end)
	return string(runes[from:max(from, to)]), nil
}

func escapeURL(s, space string) (value, error) {
	// url.QueryEscape leaves the tilde alone, which is not in the list of the service.
	escaped := strings.ReplaceAll(url.QueryEscape(s), "~", "%7E")
	return newString(strings.ReplaceAll(escaped, "+", space))
}

func seconds(at time.Time) float64 { return float64(at.UnixMicro()) / 1e6 }

func parseTime(v value) (time.Time, error) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, typeError("The time must be a string; got: %s", typeOf(v))
	}
	if len(s) > 64 {
		return time.Time{}, valueError("The time is not one of RFC 3339")
	}
	at, err := time.Parse(time.RFC3339Nano, strings.ToUpper(s))
	if err != nil {
		return time.Time{}, valueError("The time is not one of RFC 3339: %q", s)
	}
	return at, nil
}

func formatTime(t *thread, a []value) (value, error) {
	n, ok := toDouble(a[0])
	if !ok {
		return nil, typeError("The seconds of time.format must be a number; got: %s", typeOf(a[0]))
	}
	zone, is := a[1].(string)
	if !is && a[1] != nil {
		return nil, typeError("The timezone of time.format must be a string; got: %s", typeOf(a[1]))
	}
	const first, last = -62135596800, 253402300799 // the years 1 to 9999
	if !(n >= first && n <= last) {
		return nil, valueError("The time is not in the years 1 to 9999")
	}
	// The three names are no zones of the database: they say where the host is.
	if len(zone) > 64 || zone == "Local" || zone == "localtime" || zone == "posixrules" {
		return nil, valueError("The timezone is not one of the tz database: %.40q", zone)
	}
	location := t.m.zones[zone]
	if location == nil {
		if err := t.m.charge(costZone); err != nil {
			return nil, err
		}
		var err error
		if location, err = time.LoadLocation(zone); err != nil {
			return nil, valueError("The timezone is not one of the tz database: %.40q", zone)
		}
		if t.m.zones == nil {
			t.m.zones = map[string]*time.Location{}
		}
		t.m.zones[zone] = location
	}
	if err := t.m.charge(20 * costNode); err != nil {
		return nil, err
	}
	at := time.UnixMicro(int64(math.Round(n * 1e6))).In(location)
	return at.Format("2006-01-02T15:04:05.000000Z07:00"), nil
}

// uuid makes the next UUID of the execution. A run that starts again after a
// stop makes the same ones.
func (m *machine) uuid() string {
	m.uuids++
	b := hmac.New(sha256.New, m.seed)
	_ = binary.Write(b, binary.BigEndian, m.uuids)
	id := b.Sum(nil)[:16]
	id[6], id[8] = id[6]&0x0F|0x40, id[8]&0x3F|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
