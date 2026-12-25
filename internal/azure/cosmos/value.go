package cosmos

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxDepth  = 128     // levels of arrays and objects, the limit of Azure
	maxValues = 100_000 // values in one document or one request
)

// A value is undefined{}, nil, a bool, a float64, a string, an []any or an
// *object. Arrays and objects hold only values for which exists is true.
type undefined struct{}

// object keeps the order of its members.
type object struct {
	names  []string
	values []any
	index  map[string]int // of an object with many members
}

func (o *object) find(name string) int {
	if o.index == nil {
		return slices.Index(o.names, name)
	}
	if i, found := o.index[name]; found {
		return i
	}
	return -1
}

func (o *object) get(name string) any {
	if i := o.find(name); i >= 0 {
		return o.values[i]
	}
	return undefined{}
}

// add adds a member. It is false for a name that the object has already.
func (o *object) add(name string, v any) bool {
	if o.find(name) >= 0 {
		return false
	}
	if len(o.names) == 8 {
		o.index = make(map[string]int, 16)
		for i, name := range o.names {
			o.index[name] = i
		}
	}
	if o.index != nil {
		o.index[name] = len(o.names)
	}
	o.names, o.values = append(o.names, name), append(o.values, v)
	return true
}

// rank is the place of the type of a value in the order of all values.
func rank(v any) int {
	switch v := v.(type) {
	case undefined:
		return 0
	case nil:
		return 1
	case bool:
		return 2
	case float64:
		return 3
	case string:
		return 4
	case []any:
		return rankArray
	case ranked:
		return int(v)
	}
	return rankArray + 1
}

const rankArray = 5

// ranked stands for an array or an object where only its place in the order
// counts, so that the value itself need not be kept.
type ranked int

func badJSON(text string) error { return because("BadRequest", text) }

// decode reads exactly one JSON value. It counts levels and values while it
// reads. Its errors hold no part of the data.
func decode(data []byte) (any, error) {
	d := decoder{Decoder: json.NewDecoder(bytes.NewReader(data)), left: maxValues}
	d.UseNumber()
	if !utf8.Valid(data) {
		return nil, badJSON("The JSON is not valid UTF-8.")
	}
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, badJSON("The JSON has more than one value.")
	}
	return v, nil
}

type decoder struct {
	*json.Decoder
	left int
}

func (d *decoder) token() (json.Token, error) {
	token, err := d.Token()
	if err != nil {
		return nil, badJSON("The JSON is not valid.")
	}
	return token, nil
}

func (d *decoder) value(depth int) (any, error) {
	token, err := d.token()
	if err != nil {
		return nil, err
	}
	if d.left--; d.left < 0 {
		return nil, badJSON("The JSON has more than 100,000 values, the limit of the simulator.")
	}
	switch token := token.(type) {
	case json.Number:
		n, err := token.Float64()
		if err != nil {
			return nil, badJSON("The JSON has a number that is outside of the range of a double.")
		}
		return n, nil
	case json.Delim:
		if depth == maxDepth {
			return nil, badJSON("The JSON has more than 128 levels.")
		}
		if token == '[' {
			return d.array(depth + 1)
		}
		return d.object(depth + 1)
	}
	return token, nil
}

func (d *decoder) array(depth int) (any, error) {
	list := []any{}
	for d.More() {
		v, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	_, err := d.token()
	return list, err
}

func (d *decoder) object(depth int) (any, error) {
	o := &object{}
	for d.More() {
		token, err := d.token()
		if err != nil {
			return nil, err
		}
		name, _ := token.(string)
		v, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		if !o.add(name, v) {
			return nil, badJSON("The JSON has an object with a repeated member.")
		}
	}
	_, err := d.token()
	return o, err
}

// exists tells whether a value can be in JSON. NaN and the infinities cannot,
// so a query leaves them out as it leaves out what is undefined.
func exists(v any) bool {
	if n, ok := v.(float64); ok {
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return v != undefined{}
}

// encoder writes JSON up to a limit, because a query can name one value many
// times.
type encoder struct {
	data   []byte
	limit  int
	sorted bool // members in the order of their names, for a comparison of texts
	cut    bool // a text was left out, because the limit is less than its length
}

func (e *encoder) over() bool { return e.cut || len(e.data) > e.limit }

func (e *encoder) value(v any) {
	switch v := v.(type) {
	case nil:
		e.data = append(e.data, "null"...)
	case string:
		e.quote(v)
	case []any:
		e.data = append(e.data, '[')
		for i, item := range v {
			if e.over() {
				return
			}
			e.comma(i)
			e.value(item)
		}
		e.data = append(e.data, ']')
	case *object:
		order := make([]int, len(v.names))
		for i := range order {
			order[i] = i
		}
		if e.sorted {
			slices.SortFunc(order, func(a, b int) int { return strings.Compare(v.names[a], v.names[b]) })
		}
		e.data = append(e.data, '{')
		for n, i := range order {
			if e.over() {
				return
			}
			e.comma(n)
			e.quote(v.names[i])
			e.data = append(e.data, ':')
			e.value(v.values[i])
		}
		e.data = append(e.data, '}')
	default: // a bool or a number
		if v == 0.0 {
			v = 0 // also for -0
		}
		data, _ := json.Marshal(v)
		e.data = append(e.data, data...)
	}
}

func (e *encoder) comma(before int) {
	if before > 0 {
		e.data = append(e.data, ',')
	}
}

const hexDigits = "0123456789abcdef"

func (e *encoder) quote(s string) {
	// JSON is never shorter than its text, and up to six times as long.
	if len(e.data)+len(s) > e.limit {
		e.cut = true
		return
	}
	b := append(e.data, '"')
	start := 0
	for i := range len(s) {
		c := s[i]
		if c >= ' ' && c != '"' && c != '\\' {
			continue
		}
		b = append(b, s[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\n':
			b = append(b, `\n`...)
		case '\r':
			b = append(b, `\r`...)
		case '\t':
			b = append(b, `\t`...)
		default:
			b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&15])
		}
	}
	e.data = append(append(b, s[start:]...), '"')
}
