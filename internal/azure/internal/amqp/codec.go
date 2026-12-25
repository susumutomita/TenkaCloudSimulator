// Package amqp is the server side of AMQP 1.0 (OASIS amqp-core) over a
// WebSocket, as far as the messaging services of Azure use it: SASL, sessions,
// links with credit and windows, and the request and response nodes that Azure
// adds. A service decides what an address means and stores the messages.
package amqp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// The types of AMQP that Go has no type for. The others are nil, bool, uint8,
// uint16, uint32, uint64, int8, int16, int32, int64, float32, float64, []byte
// and string.
type (
	Symbol    string
	Timestamp int64 // milliseconds since 1970
	UUID      [16]byte
	List      []any
	Array     []any
	// Map keeps the order of its pairs.
	Map []Pair
	// Pair is one entry of a map.
	Pair struct{ Key, Value any }
	// Described is a value with the number of its descriptor.
	Described struct {
		Descriptor uint64
		Value      any
	}
	// Raw is a value that is already encoded. The decoder returns it for the
	// types that nothing here looks into: char and the decimals.
	Raw []byte
)

// Get returns the value of a key that is a symbol or a string.
func (m Map) Get(name string) any {
	for _, p := range m {
		if key, ok := Text(p.Key); ok && key == name {
			return p.Value
		}
	}
	return nil
}

// Text reads a string, a symbol, or bytes that hold a text: clients mix them.
func Text(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case Symbol:
		return string(v), true
	case []byte:
		return string(v), utf8.Valid(v)
	}
	return "", false
}

const (
	maxDepth = 16
	// maxValues bounds the values of one decoded frame or message. It also
	// bounds an array of values that take no bytes.
	maxValues = 1 << 16
)

var errDecode = errors.New("the AMQP encoding is not valid")

// decoder reads values from data. With skip it checks the values and returns
// nothing, so that a message can be checked without a copy of it.
type decoder struct {
	data   []byte
	skip   bool
	values int
}

func newDecoder(data []byte) *decoder { return &decoder{data: data, values: maxValues} }

func (d *decoder) take(n int) ([]byte, error) {
	if n < 0 || len(d.data) < n {
		return nil, errDecode
	}
	taken := d.data[:n:n]
	d.data = d.data[n:]
	return taken, nil
}

// size reads a length or a count of 1 or 4 bytes.
func (d *decoder) size(width int) (int, error) {
	b, err := d.take(width)
	if err != nil {
		return 0, err
	}
	if width == 1 {
		return int(b[0]), nil
	}
	n := binary.BigEndian.Uint32(b)
	if n > math.MaxInt32 {
		return 0, errDecode
	}
	return int(n), nil
}

// value reads one value with its constructor.
func (d *decoder) value(depth int) (any, error) {
	if depth > maxDepth {
		return nil, errDecode
	}
	if len(d.data) > 0 && d.data[0] == 0 {
		descriptor, err := d.descriptor()
		if err != nil {
			return nil, err
		}
		inner, err := d.value(depth + 1)
		return Described{descriptor, inner}, err
	}
	code, err := d.take(1)
	if err != nil {
		return nil, err
	}
	return d.body(code[0], depth)
}

// descriptor reads the start of a described value. The descriptors of AMQP are
// numbers; those of its own types also have names, which count as the number. A
// descriptor that nothing here knows is 0.
func (d *decoder) descriptor() (uint64, error) {
	start, err := d.take(1)
	if err != nil || start[0] != 0 {
		return 0, errDecode
	}
	if d.values--; d.values < 0 || len(d.data) == 0 {
		return 0, errDecode
	}
	outer := d.skip
	defer func() { d.skip = outer }()
	d.skip = false
	switch code := d.data[0]; code {
	case 0x44, 0x53, 0x80, 0xa3, 0xb3:
	default:
		return 0, errDecode
	}
	value, err := d.value(maxDepth)
	if name, ok := value.(Symbol); ok {
		return symbolic[name], err
	}
	number, _ := value.(uint64)
	return number, err
}

// body reads one value whose constructor was read.
func (d *decoder) body(code byte, depth int) (any, error) {
	if d.values--; d.values < 0 {
		return nil, errDecode
	}
	// The upper half of a constructor says how wide the value is.
	width := 0
	switch code >> 4 {
	case 0x4:
	case 0x5:
		width = 1
	case 0x6:
		width = 2
	case 0x7:
		width = 4
	case 0x8:
		width = 8
	case 0x9:
		width = 16
	case 0xa, 0xc, 0xe:
		n, err := d.size(1)
		if err != nil {
			return nil, err
		}
		width = n
	case 0xb, 0xd, 0xf:
		n, err := d.size(4)
		if err != nil {
			return nil, err
		}
		width = n
	default:
		return nil, errDecode
	}
	b, err := d.take(width)
	if err != nil {
		return nil, err
	}
	switch code {
	case 0x40:
		return nil, nil
	case 0x41:
		return true, nil
	case 0x42:
		return false, nil
	case 0x56:
		if b[0] > 1 {
			return nil, errDecode
		}
		return b[0] == 1, nil
	case 0x50:
		return b[0], nil
	case 0x60:
		return binary.BigEndian.Uint16(b), nil
	case 0x43:
		return uint32(0), nil
	case 0x52:
		return uint32(b[0]), nil
	case 0x70:
		return binary.BigEndian.Uint32(b), nil
	case 0x44:
		return uint64(0), nil
	case 0x53:
		return uint64(b[0]), nil
	case 0x80:
		return binary.BigEndian.Uint64(b), nil
	case 0x51:
		return int8(b[0]), nil
	case 0x61:
		return int16(binary.BigEndian.Uint16(b)), nil
	case 0x54:
		return int32(int8(b[0])), nil
	case 0x71:
		return int32(binary.BigEndian.Uint32(b)), nil
	case 0x55:
		return int64(int8(b[0])), nil
	case 0x81:
		return int64(binary.BigEndian.Uint64(b)), nil
	case 0x72:
		return math.Float32frombits(binary.BigEndian.Uint32(b)), nil
	case 0x82:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
	case 0x83:
		return Timestamp(binary.BigEndian.Uint64(b)), nil
	case 0x98:
		return UUID(b), nil
	case 0x73, 0x74, 0x84, 0x94:
		return Raw(append([]byte{code}, b...)), nil
	case 0xa0, 0xb0:
		if d.skip {
			return nil, nil
		}
		return append([]byte{}, b...), nil
	case 0xa1, 0xb1:
		if !utf8.Valid(b) {
			return nil, errDecode
		}
		if d.skip {
			return nil, nil
		}
		return string(b), nil
	case 0xa3, 0xb3:
		for _, c := range b {
			if c > 127 {
				return nil, errDecode
			}
		}
		if d.skip {
			return nil, nil
		}
		return Symbol(b), nil
	case 0x45:
		return List{}, nil
	case 0xc0, 0xd0, 0xc1, 0xd1, 0xe0, 0xf0:
		return d.compound(code, b, depth)
	}
	return nil, errDecode
}

// compound reads the items of a list, a map or an array, which fill b exactly.
func (d *decoder) compound(code byte, b []byte, depth int) (any, error) {
	in := &decoder{data: b, skip: d.skip, values: d.values}
	defer func() { d.values = in.values }()
	width := 4
	if code < 0xd0 || code == 0xe0 {
		width = 1
	}
	count, err := in.size(width)
	// Every item takes one of the values that are left.
	if err != nil || count > in.values {
		return nil, errDecode
	}
	next := func() (any, error) { return in.value(depth + 1) }
	if code >= 0xe0 {
		if next, err = in.elements(depth + 1); err != nil {
			return nil, err
		}
	}
	var items []any
	if !d.skip {
		items = make([]any, 0, min(count, len(b)))
	}
	for range count {
		item, err := next()
		if err != nil {
			return nil, err
		}
		if !d.skip {
			items = append(items, item)
		}
	}
	if len(in.data) > 0 {
		return nil, errDecode
	}
	switch code {
	case 0xc0, 0xd0:
		return List(items), nil
	case 0xe0, 0xf0:
		return Array(items), nil
	}
	if count%2 != 0 {
		return nil, errDecode
	}
	pairs := make(Map, 0, len(items)/2)
	for i := 0; i+1 < len(items); i += 2 {
		pairs = append(pairs, Pair{items[i], items[i+1]})
	}
	return pairs, nil
}

// elements reads the constructor that all items of an array share.
func (d *decoder) elements(depth int) (func() (any, error), error) {
	if depth > maxDepth {
		return nil, errDecode
	}
	if len(d.data) == 0 || d.data[0] != 0 {
		code, err := d.take(1)
		return func() (any, error) { return d.body(code[0], depth) }, err
	}
	descriptor, err := d.descriptor()
	if err != nil {
		return nil, err
	}
	inner, err := d.elements(depth + 1)
	if err != nil {
		return nil, err
	}
	return func() (any, error) {
		value, err := inner()
		return Described{descriptor, value}, err
	}, nil
}

// Append encodes a value. Every type of this package and the Go types named
// above have an encoding; another type is a mistake of the caller.
func Append(b []byte, value any) []byte {
	switch v := value.(type) {
	case nil:
		return append(b, 0x40)
	case bool:
		if v {
			return append(b, 0x41)
		}
		return append(b, 0x42)
	case uint8:
		return append(b, 0x50, v)
	case uint16:
		return binary.BigEndian.AppendUint16(append(b, 0x60), v)
	case uint32:
		switch {
		case v == 0:
			return append(b, 0x43)
		case v < 256:
			return append(b, 0x52, byte(v))
		}
		return binary.BigEndian.AppendUint32(append(b, 0x70), v)
	case uint64:
		switch {
		case v == 0:
			return append(b, 0x44)
		case v < 256:
			return append(b, 0x53, byte(v))
		}
		return binary.BigEndian.AppendUint64(append(b, 0x80), v)
	case int8:
		return append(b, 0x51, byte(v))
	case int16:
		return binary.BigEndian.AppendUint16(append(b, 0x61), uint16(v))
	case int32:
		return binary.BigEndian.AppendUint32(append(b, 0x71), uint32(v))
	case int64:
		return binary.BigEndian.AppendUint64(append(b, 0x81), uint64(v))
	case float32:
		return binary.BigEndian.AppendUint32(append(b, 0x72), math.Float32bits(v))
	case float64:
		return binary.BigEndian.AppendUint64(append(b, 0x82), math.Float64bits(v))
	case Timestamp:
		return binary.BigEndian.AppendUint64(append(b, 0x83), uint64(v))
	case UUID:
		return append(append(b, 0x98), v[:]...)
	case []byte:
		return append(sized(b, 0xa0, len(v)), v...)
	case string:
		return append(sized(b, 0xa1, len(v)), v...)
	case Symbol:
		return append(sized(b, 0xa3, len(v)), v...)
	case Raw:
		return append(b, v...)
	case Described:
		return Append(Append(append(b, 0), v.Descriptor), v.Value)
	case List:
		if len(v) == 0 {
			return append(b, 0x45)
		}
		return appendItems(b, 0xd0, v)
	case Map:
		items := make([]any, 0, 2*len(v))
		for _, p := range v {
			items = append(items, p.Key, p.Value)
		}
		return appendItems(b, 0xd1, items)
	case Array:
		return appendArray(b, v)
	}
	panic(fmt.Sprintf("amqp: no encoding for %T", value))
}

// sized starts a value of variable width: its short constructor and one byte
// of length, or the long constructor, which is 16 above, and four bytes.
func sized(b []byte, short byte, n int) []byte {
	if n < 256 {
		return append(b, short, byte(n))
	}
	return binary.BigEndian.AppendUint32(append(b, short+16), uint32(n))
}

func appendItems(b []byte, code byte, items []any) []byte {
	start := len(b)
	b = append(b, code, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(len(items)))
	for _, item := range items {
		b = Append(b, item)
	}
	binary.BigEndian.PutUint32(b[start+1:], uint32(len(b)-start-5))
	return b
}

// appendArray encodes an array of strings or symbols, the only ones that a
// server here sends. All items have the constructor with four bytes of length.
func appendArray(b []byte, items Array) []byte {
	start := len(b)
	code := byte(0xb1)
	if len(items) > 0 {
		if _, symbols := items[0].(Symbol); symbols {
			code = 0xb3
		}
	}
	b = append(b, 0xf0, 0, 0, 0, 0)
	b = append(binary.BigEndian.AppendUint32(b, uint32(len(items))), code)
	for _, item := range items {
		text, ok := Text(item)
		if _, symbol := item.(Symbol); !ok || symbol != (code == 0xb3) {
			panic(fmt.Sprintf("amqp: no array encoding for %T", item))
		}
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(text))), text...)
	}
	binary.BigEndian.PutUint32(b[start+1:], uint32(len(b)-start-5))
	return b
}
