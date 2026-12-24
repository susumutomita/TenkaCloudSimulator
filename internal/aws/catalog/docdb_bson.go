package catalog

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The BSON of the MongoDB wire protocol (https://bsonspec.org/spec.html). It
// has the data types that Amazon DocumentDB supports: DBPointer, JavaScript,
// Symbol and Undefined are refused.

const (
	docdbMaxDepth = 200 // the nesting that Amazon DocumentDB documents
	// docdbEnvelope is how many levels a message has above a document of 200
	// levels, or above a value in one: updates, one of them, u and $set, or
	// writeErrors, one of them, keyValue and its field.
	docdbEnvelope = 4
)

// A value is nil, bool, int32, int64, float64, string, bsonD, []any or one of
// these types.
type (
	bsonD []bsonE
	bsonE struct {
		name  string
		value any
	}
	bsonID     [12]byte
	bsonDate   int64 // milliseconds
	bsonStamp  uint64
	bsonBinary struct {
		kind byte
		data string
	}
	bsonRegex   struct{ pattern, options string }
	bsonDecimal struct{ high, low uint64 }
	bsonMin     struct{}
	bsonMax     struct{}

	// Never stored or sent: a field that a document does not have, and what an
	// index holds for an empty array.
	bsonNone  struct{}
	bsonEmpty struct{}
	// bsonRaw is an encoded document inside a reply.
	bsonRaw []byte
)

func (d bsonD) index(name string) int {
	return slices.IndexFunc(d, func(e bsonE) bool { return e.name == name })
}

// get returns a field, or bsonNone.
func (d bsonD) get(name string) any {
	if i := d.index(name); i >= 0 {
		return d[i].value
	}
	return bsonNone{}
}

var errBSON = docdbFail(docdbCorrupt, "The message is not valid BSON of the types that Amazon DocumentDB supports.")

// bsonDecode reads one document that fills data.
func bsonDecode(data []byte) (bsonD, error) {
	d, size, err := bsonDocument(data, 1)
	if err == nil && size != len(data) {
		err = errBSON
	}
	return d, err
}

// bsonDocument reads the document at the start of data and returns its size.
func bsonDocument(data []byte, depth int) (bsonD, int, error) {
	if depth > docdbMaxDepth {
		return nil, 0, docdbFail(docdbOverflow, "A document is nested more than %d levels deep.", docdbMaxDepth)
	}
	if len(data) < 5 {
		return nil, 0, errBSON
	}
	size := int(int32(binary.LittleEndian.Uint32(data)))
	if size < 5 || size > len(data) || data[size-1] != 0 {
		return nil, 0, errBSON
	}
	d := bsonD{}
	for in := data[4 : size-1]; len(in) > 0; {
		name, rest, found := bytes.Cut(in[1:], []byte{0})
		if !found || !utf8.Valid(name) {
			return nil, 0, errBSON
		}
		value, width, err := bsonValue(in[0], rest, depth)
		if err != nil {
			return nil, 0, err
		}
		d = append(d, bsonE{string(name), value})
		in = rest[width:]
	}
	return d, size, nil
}

// bsonWidths are the types whose values have one size.
var bsonWidths = map[byte]int{0x01: 8, 0x07: 12, 0x08: 1, 0x09: 8, 0x0a: 0, 0x10: 4, 0x11: 8, 0x12: 8, 0x13: 16, 0x7f: 0, 0xff: 0}

func bsonValue(kind byte, in []byte, depth int) (any, int, error) {
	width, fixed := bsonWidths[kind]
	if fixed && len(in) < width || kind == 0x02 && len(in) < 5 || kind == 0x05 && len(in) < 5 {
		return nil, 0, errBSON
	}
	word := func(at int) uint64 { return binary.LittleEndian.Uint64(in[at:]) }
	switch kind {
	case 0x01:
		return math.Float64frombits(word(0)), width, nil
	case 0x02:
		size := int(int32(binary.LittleEndian.Uint32(in)))
		if size < 1 || size > len(in)-4 || in[3+size] != 0 || !utf8.Valid(in[4:3+size]) {
			return nil, 0, errBSON
		}
		return string(in[4 : 3+size]), 4 + size, nil
	case 0x03:
		d, size, err := bsonDocument(in, depth+1)
		return d, size, err
	case 0x04:
		d, size, err := bsonDocument(in, depth+1)
		list := make([]any, len(d))
		for i, e := range d {
			list[i] = e.value
		}
		return list, size, err
	case 0x05:
		size := int(int32(binary.LittleEndian.Uint32(in)))
		if size < 0 || size > len(in)-5 {
			return nil, 0, errBSON
		}
		return bsonBinary{in[4], string(in[5 : 5+size])}, 5 + size, nil
	case 0x07:
		return bsonID(in[:12]), width, nil
	case 0x08:
		if in[0] > 1 {
			return nil, 0, errBSON
		}
		return in[0] == 1, width, nil
	case 0x09:
		return bsonDate(word(0)), width, nil
	case 0x0a:
		return nil, width, nil
	case 0x0b:
		pattern, rest, found := bytes.Cut(in, []byte{0})
		options, _, ended := bytes.Cut(rest, []byte{0})
		if !found || !ended || !utf8.Valid(pattern) || !utf8.Valid(options) {
			return nil, 0, errBSON
		}
		return bsonRegex{string(pattern), string(options)}, len(pattern) + len(options) + 2, nil
	case 0x10:
		return int32(binary.LittleEndian.Uint32(in)), width, nil
	case 0x11:
		return bsonStamp(word(0)), width, nil
	case 0x12:
		return int64(word(0)), width, nil
	case 0x13:
		return bsonDecimal{high: word(8), low: word(0)}, width, nil
	case 0x7f:
		return bsonMax{}, width, nil
	case 0xff:
		return bsonMin{}, width, nil
	}
	return nil, 0, errBSON
}

// bsonWriter encodes at most limit bytes: a document that a command built can
// name the same value many times.
type bsonWriter struct {
	out   []byte
	limit int
	depth int
	err   error
}

func bsonEncode(d bsonD, limit int) ([]byte, error) { return bsonEncodeIn(d, limit, 0) }

func bsonEncodeReply(d bsonD) ([]byte, error) { return bsonEncodeIn(d, docdbMaxMessage, docdbEnvelope) }

func bsonEncodeIn(d bsonD, limit, above int) ([]byte, error) {
	w := &bsonWriter{limit: limit, depth: -above}
	w.document(len(d), func(i int) (string, any) { return d[i].name, d[i].value })
	if w.err == nil && len(w.out) > limit {
		w.err = docdbFail(docdbTooLarge, "A document is larger than the %d bytes that the simulator allows.", limit)
	}
	return w.out, w.err
}

func (w *bsonWriter) document(n int, field func(int) (string, any)) {
	if w.depth++; w.depth > docdbMaxDepth {
		w.err = docdbFail(docdbOverflow, "A document is nested more than %d levels deep.", docdbMaxDepth)
	}
	start := len(w.out)
	w.out = append(w.out, 0, 0, 0, 0)
	for i := 0; i < n && w.err == nil && len(w.out) <= w.limit; i++ {
		name, value := field(i)
		w.field(name, value)
	}
	w.out = append(w.out, 0)
	binary.LittleEndian.PutUint32(w.out[start:], uint32(len(w.out)-start))
	w.depth--
}

func (w *bsonWriter) field(name string, value any) {
	head := func(kind byte) {
		if strings.IndexByte(name, 0) >= 0 {
			w.err = docdbFail(docdbBadValue, "A field name must not contain a null character.")
		}
		w.out = append(append(append(w.out, kind), name...), 0)
	}
	word := func(kind byte, v uint64) { head(kind); w.out = binary.LittleEndian.AppendUint64(w.out, v) }
	size := func(n int) { w.out = binary.LittleEndian.AppendUint32(w.out, uint32(n)) }
	switch v := value.(type) {
	case float64:
		word(0x01, math.Float64bits(v))
	case string:
		head(0x02)
		size(len(v) + 1)
		w.out = append(append(w.out, v...), 0)
	case bsonD:
		head(0x03)
		w.document(len(v), func(i int) (string, any) { return v[i].name, v[i].value })
	case bsonRaw:
		head(0x03)
		w.out = append(w.out, v...)
	case []any:
		head(0x04)
		w.document(len(v), func(i int) (string, any) { return strconv.Itoa(i), v[i] })
	case bsonBinary:
		head(0x05)
		size(len(v.data))
		w.out = append(append(w.out, v.kind), v.data...)
	case bsonID:
		head(0x07)
		w.out = append(w.out, v[:]...)
	case bool:
		head(0x08)
		w.out = append(w.out, map[bool]byte{true: 1}[v])
	case bsonDate:
		word(0x09, uint64(v))
	case nil:
		head(0x0a)
	case bsonRegex:
		head(0x0b)
		w.out = append(append(append(append(w.out, v.pattern...), 0), v.options...), 0)
	case int32:
		head(0x10)
		size(int(v))
	case bsonStamp:
		word(0x11, uint64(v))
	case int64:
		word(0x12, uint64(v))
	case bsonDecimal:
		word(0x13, v.low)
		w.out = binary.LittleEndian.AppendUint64(w.out, v.high)
	case bsonMax:
		head(0x7f)
	case bsonMin:
		head(0xff)
	default:
		w.err = errBSON
	}
}

// bsonTypes are the names and numbers that $type takes.
var bsonTypes = map[string]int{"double": 1, "string": 2, "object": 3, "array": 4, "binData": 5, "objectId": 7, "bool": 8, "date": 9,
	"null": 10, "regex": 11, "int": 16, "timestamp": 17, "long": 18, "decimal": 19, "minKey": -1, "maxKey": 127}

// bsonKind returns the number of a value's type and its place in the order of
// types: https://www.mongodb.com/docs/manual/reference/bson-type-comparison-order/
func bsonKind(v any) (kind, order int) {
	switch v.(type) {
	case bsonMin:
		return -1, 0
	case bsonNone, bsonEmpty:
		return 0, 1
	case nil:
		return 10, 2
	case float64:
		return 1, 3
	case int32:
		return 16, 3
	case int64:
		return 18, 3
	case bsonDecimal:
		return 19, 3
	case string:
		return 2, 4
	case bsonD:
		return 3, 5
	case []any:
		return 4, 6
	case bsonBinary:
		return 5, 7
	case bsonID:
		return 7, 8
	case bool:
		return 8, 9
	case bsonDate:
		return 9, 10
	case bsonStamp:
		return 17, 11
	case bsonRegex:
		return 11, 12
	}
	return 127, 13
}

// bsonCompare orders values as MongoDB sorts them. It is 0 for exactly the
// values that have one bsonKey.
func bsonCompare(a, b any) int {
	_, first := bsonKind(a)
	_, second := bsonKind(b)
	if first != second {
		return cmp.Compare(first, second)
	}
	switch a := a.(type) {
	case float64, int32, int64, bsonDecimal:
		x, first := a.(float64)
		y, second := b.(float64)
		if first && second {
			return cmp.Compare(x, y)
		}
		return bsonNumberOf(a).compare(bsonNumberOf(b))
	case string:
		return strings.Compare(a, b.(string))
	case bsonD:
		b := b.(bsonD)
		for i := range min(len(a), len(b)) {
			_, first := bsonKind(a[i].value)
			_, second := bsonKind(b[i].value)
			if order := cmp.Or(cmp.Compare(first, second), strings.Compare(a[i].name, b[i].name)); order != 0 {
				return order
			}
			if order := bsonCompare(a[i].value, b[i].value); order != 0 {
				return order
			}
		}
		return cmp.Compare(len(a), len(b))
	case []any:
		return slices.CompareFunc(a, b.([]any), bsonCompare)
	case bsonBinary:
		b := b.(bsonBinary)
		return cmp.Or(cmp.Compare(len(a.data), len(b.data)), cmp.Compare(a.kind, b.kind), strings.Compare(a.data, b.data))
	case bsonID:
		b := b.(bsonID)
		return bytes.Compare(a[:], b[:])
	case bool:
		return cmp.Compare(map[bool]int{true: 1}[a], map[bool]int{true: 1}[b.(bool)])
	case bsonDate:
		return cmp.Compare(a, b.(bsonDate))
	case bsonStamp:
		return cmp.Compare(a, b.(bsonStamp))
	case bsonRegex:
		b := b.(bsonRegex)
		return cmp.Or(strings.Compare(a.pattern, b.pattern), strings.Compare(a.options, b.options))
	}
	return 0
}

// bsonKey appends an encoding that two values share when MongoDB takes them for
// equal, such as 1, 1.0 and Decimal128("1.00"). No key is the start of another.
func bsonKey(out []byte, v any) []byte {
	_, order := bsonKind(v)
	out = append(out, byte(order))
	text := func(s string) { out = append(binary.AppendUvarint(out, uint64(len(s))), s...) }
	switch v := v.(type) {
	case float64, int32, int64, bsonDecimal:
		text(bsonNumberOf(v).String())
	case string:
		text(v)
	case bsonD:
		for _, e := range v {
			out = append(out, 1)
			text(e.name)
			out = bsonKey(out, e.value)
		}
		out = append(out, 0)
	case []any:
		for _, item := range v {
			out = bsonKey(append(out, 1), item)
		}
		out = append(out, 0)
	case bsonBinary:
		out = append(out, v.kind)
		text(v.data)
	case bsonID:
		out = append(out, v[:]...)
	case bool:
		out = append(out, map[bool]byte{true: 1}[v])
	case bsonDate:
		out = binary.BigEndian.AppendUint64(out, uint64(v))
	case bsonStamp:
		out = binary.BigEndian.AppendUint64(out, uint64(v))
	case bsonRegex:
		text(v.pattern)
		text(v.options)
	}
	return out
}

// bsonNumber is the exact value of a number: an infinity, NaN, whole, or
// digits * 2^two * 5^five.
type bsonNumber struct {
	special   float64
	whole     int64
	digits    *big.Int
	two, five int
}

func bsonNumberOf(v any) bsonNumber {
	switch v := v.(type) {
	case int32:
		return bsonNumber{whole: int64(v)}
	case int64:
		return bsonNumber{whole: v}
	case float64:
		switch {
		case math.IsNaN(v) || math.IsInf(v, 0):
			return bsonNumber{special: v}
		case v == math.Trunc(v) && math.Abs(v) < 1<<62:
			return bsonNumber{whole: int64(v)}
		}
		fraction, exponent := math.Frexp(v)
		return bsonNumber{digits: big.NewInt(int64(math.Ldexp(fraction, 53))), two: exponent - 53}
	}
	return v.(bsonDecimal).number()
}

// integer returns the number when it is a whole one of 63 bits.
func (n bsonNumber) integer() (int64, bool) {
	return n.whole, n.digits == nil && n.special == 0
}

func (n bsonNumber) exact() *big.Int {
	if n.digits != nil {
		return new(big.Int).Set(n.digits)
	}
	return big.NewInt(n.whole)
}

func (n bsonNumber) compare(m bsonNumber) int {
	switch {
	case n.special != 0 || m.special != 0:
		return cmp.Compare(n.special, m.special) // NaN comes before every number
	case n.digits == nil && m.digits == nil:
		return cmp.Compare(n.whole, m.whole)
	}
	a, b := n.exact(), m.exact()
	if a.Sign() != b.Sign() || a.Sign() == 0 {
		return cmp.Compare(a.Sign(), b.Sign())
	}
	// Only numbers of about the same size are multiplied, and so none is large.
	two, five := n.two-m.two, n.five-m.five
	if size := float64(a.BitLen()-b.BitLen()+two) + float64(five)*math.Log2(5); math.Abs(size) > 2 {
		return cmp.Compare(size, 0) * a.Sign()
	}
	a.Lsh(a, uint(max(two, 0))).Mul(a, bsonFives(five))
	b.Lsh(b, uint(max(-two, 0))).Mul(b, bsonFives(-five))
	return a.Cmp(b)
}

func bsonFives(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(5), big.NewInt(int64(max(n, 0))), nil)
}

// String is the same for equal numbers: the digits have no factor 2 or 5 left.
func (n bsonNumber) String() string {
	if n.special != 0 {
		return strconv.FormatFloat(n.special, 'g', -1, 64)
	}
	digits, five, rest := n.exact(), big.NewInt(5), new(big.Int)
	if digits.Sign() == 0 {
		return "0"
	}
	zeros := digits.TrailingZeroBits()
	n.two += int(zeros)
	for next := digits.Rsh(digits, zeros); ; n.five++ {
		if next, rest = new(big.Int).QuoRem(digits, five, rest); rest.Sign() != 0 {
			break
		}
		digits = next
	}
	return digits.Text(36) + "," + strconv.Itoa(n.two) + "," + strconv.Itoa(n.five)
}

var bsonDecimalMost = new(big.Int).Exp(big.NewInt(10), big.NewInt(34), nil)

// number decodes the binary integer format of IEEE 754-2008, as
// https://github.com/mongodb/specifications/blob/master/source/bson-decimal128/decimal128.md
// describes it. A coefficient of more than 34 digits counts as 0.
func (d bsonDecimal) number() bsonNumber {
	digits := new(big.Int)
	switch top := d.high >> 58 & 0x1f; {
	case top == 0x1f:
		return bsonNumber{special: math.NaN()}
	case top == 0x1e && d.high>>63 == 1:
		return bsonNumber{special: math.Inf(-1)}
	case top == 0x1e:
		return bsonNumber{special: math.Inf(1)}
	case top < 0x18:
		digits.SetUint64(d.high & (1<<49 - 1))
		digits.Or(digits.Lsh(digits, 64), new(big.Int).SetUint64(d.low))
	}
	if digits.Sign() == 0 || digits.Cmp(bsonDecimalMost) >= 0 {
		return bsonNumber{}
	}
	if d.high>>63 == 1 {
		digits.Neg(digits)
	}
	exponent := int(d.high>>49&0x3fff) - 6176
	return bsonNumber{digits: digits, two: exponent, five: exponent}
}
