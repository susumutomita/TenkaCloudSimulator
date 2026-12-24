package catalog

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The data types of the Cassandra Query Language. A value is kept in the
// encoding of the native protocol, and nil is null.

const (
	cqlMaxTypeNodes = 5_000 // of one table, with every use of a user-defined type
	cqlMaxTypeDepth = 64
	cqlMaxDecimal   = 128 // bytes of the unscaled value
)

// cqlScalars are the type codes of the native protocol.
var cqlScalars = map[string]uint16{"ascii": 0x01, "bigint": 0x02, "blob": 0x03, "boolean": 0x04, "counter": 0x05, "decimal": 0x06, "double": 0x07, "float": 0x08, "int": 0x09,
	"timestamp": 0x0B, "uuid": 0x0C, "text": 0x0D, "varchar": 0x0D, "varint": 0x0E, "timeuuid": 0x0F, "inet": 0x10, "date": 0x11, "time": 0x12, "smallint": 0x13, "tinyint": 0x14}

// cqlVersion4 are the types that version 3 of the protocol has no code for.
var cqlVersion4 = map[uint16]string{0x11: "SimpleDateType", 0x12: "TimeType", 0x13: "ShortType", 0x14: "ByteType"}

const (
	cqlList  = 0x20
	cqlMap   = 0x21
	cqlSet   = 0x22
	cqlUDT   = 0x30
	cqlTuple = 0x31
)

// cqlWidths are the lengths of the types with a fixed one.
var cqlWidths = map[string]int{"bigint": 8, "boolean": 1, "counter": 8, "date": 4, "double": 8, "float": 4, "int": 4, "smallint": 2, "time": 8, "timestamp": 8, "timeuuid": 16, "tinyint": 1, "uuid": 16}

type cqlType struct {
	id       uint16
	name     string // a scalar, list, set, map, tuple, or a user-defined type
	keyspace string // of a user-defined type
	frozen   bool
	items    []*cqlType     // of a collection, tuple or user-defined type
	fields   []string       // names of the items of a user-defined type
	places   map[string]int // of the fields
	nodes    int
	levels   int // of items below it
}

func (t *cqlType) String() string {
	text := t.name
	if len(t.items) > 0 && t.id != cqlUDT {
		items := make([]string, len(t.items))
		for i, item := range t.items {
			items[i] = item.String()
		}
		text += "<" + strings.Join(items, ", ") + ">"
	}
	if t.frozen {
		return "frozen<" + text + ">"
	}
	return text
}

// cqlTypes reads the types of one keyspace. A user-defined type is read and
// made once, when something first names it, so the work grows neither with the
// paths to it nor with the types that nothing names.
type cqlTypes struct {
	keyspace string
	load     func(name string) (row, error)
	keep     func(bytes int) error // counts what the types take in memory
	made     map[string]*cqlType   // nil while it is being made, and when it cannot be
	parts    int                   // of data types, made since they were last counted
}

var errCQLType = cqlUnreadable("The simulator cannot read a data type of this table.")

func (ts *cqlTypes) parse(text string) (*cqlType, error) {
	words := strings.Fields(strings.NewReplacer("<", " < ", ">", " > ", ",", " , ").Replace(strings.ToLower(text)))
	t, rest, err := ts.next(words, 0)
	if err == nil && len(rest) > 0 {
		err = cqlUnreadable("The simulator cannot read the data type %.200q.", text)
	}
	return t, err
}

func (ts *cqlTypes) next(words []string, depth int) (*cqlType, []string, error) {
	if len(words) == 0 || depth > cqlMaxTypeDepth {
		return nil, nil, errCQLType
	}
	ts.parts++
	word, rest := words[0], words[1:]
	if len(rest) == 0 || rest[0] != "<" {
		if id, ok := cqlScalars[word]; ok {
			return &cqlType{id: id, name: word, nodes: 1}, rest, nil
		}
		t, err := ts.udt(word, depth)
		return t, rest, err
	}
	t := &cqlType{name: word, nodes: 1}
	for more := true; more; {
		item, left, err := ts.next(rest[1:], depth+1)
		if err != nil {
			return nil, nil, err
		}
		if len(left) == 0 || left[0] != "," && left[0] != ">" {
			return nil, nil, errCQLType
		}
		t.items, t.nodes, t.levels = append(t.items, item), t.nodes+item.nodes, max(t.levels, item.levels+1)
		rest, more = left, left[0] == ","
	}
	arguments := map[string]int{"frozen": 1, "list": 1, "set": 1, "map": 2, "tuple": len(t.items)}
	if arguments[word] != len(t.items) || t.nodes > cqlMaxTypeNodes {
		return nil, nil, errCQLType
	}
	if word == "frozen" {
		inner := *t.items[0]
		inner.frozen, inner.levels = len(inner.items) > 0, t.levels
		return &inner, rest[1:], nil
	}
	t.id = map[string]uint16{"list": cqlList, "set": cqlSet, "map": cqlMap, "tuple": cqlTuple}[word]
	return t, rest[1:], nil
}

// udt returns a user-defined type. Whether it can be made does not depend on
// the place that names it; whether it can be there does.
func (ts *cqlTypes) udt(name string, depth int) (*cqlType, error) {
	t, err := ts.made[name], error(nil)
	if t == nil {
		t, err = ts.define(name)
	}
	if err == nil && depth+t.levels > cqlMaxTypeDepth {
		err = errCQLType
	}
	return t, err
}

// define makes a user-defined type. Rows of earlier releases may name a type
// that does not exist, or that names itself.
func (ts *cqlTypes) define(name string) (*cqlType, error) {
	r, err := row{}, error(sql.ErrNoRows)
	if _, tried := ts.made[name]; !tried && ts.load != nil {
		r, err = ts.load(name)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cqlUnreadable("The user-defined type %s.%s does not exist or names itself.", ts.keyspace, name)
	}
	if err != nil {
		return nil, err
	}
	ts.made[name] = nil
	defer func(outer int) { ts.parts = outer }(ts.parts)
	ts.parts = 1
	fields, _ := r.Document["fieldDefinitions"].([]any)
	t := &cqlType{id: cqlUDT, name: name, keyspace: ts.keyspace, nodes: 1, items: make([]*cqlType, 0, len(fields)), fields: make([]string, 0, len(fields)), places: make(map[string]int, len(fields))}
	for _, item := range fields {
		field, _ := item.(map[string]any)
		words := strings.Fields(strings.NewReplacer("<", " < ", ">", " > ", ",", " , ").Replace(strings.ToLower(dataText(field["type"]))))
		inner, rest, err := ts.next(words, 1)
		if err != nil {
			return nil, err
		}
		t.places[dataText(field["name"])] = len(t.items)
		t.items, t.fields = append(t.items, inner), append(t.fields, dataText(field["name"]))
		t.nodes, t.levels = t.nodes+inner.nodes, max(t.levels, inner.levels+1)
		if len(rest) > 0 || t.nodes > cqlMaxTypeNodes {
			return nil, cqlUnreadable("The user-defined type %s.%s is too large for the simulator.", ts.keyspace, name)
		}
	}
	ts.made[name] = t
	return t, ts.keep(ts.parts * cqlPerTerm)
}

// option writes the type as the native protocol describes it.
func (t *cqlType) option(w *cqlWriter) {
	if class := cqlVersion4[t.id]; class != "" && w.version < 4 {
		w.short(0)
		w.string("org.apache.cassandra.db.marshal." + class)
		return
	}
	w.short(int(t.id))
	switch t.id {
	case cqlUDT:
		w.string(t.keyspace)
		w.string(t.name)
		w.short(len(t.items))
	case cqlTuple:
		w.short(len(t.items))
	}
	for i, item := range t.items {
		if t.id == cqlUDT {
			w.string(t.fields[i])
		}
		item.option(w)
	}
}

func (t *cqlType) collection() bool { return t.id == cqlList || t.id == cqlSet || t.id == cqlMap }

// width is how many parts an element of a collection has. A tuple and a
// user-defined type have none: each part has a type and a place of its own.
func (t *cqlType) width() int {
	return map[uint16]int{cqlList: 1, cqlSet: 1, cqlMap: 2}[t.id]
}

// split reads the parts of a value. A collection starts with the number of its
// elements; a tuple or a user-defined type may end before its last part.
func (t *cqlType) split(b []byte) ([][]byte, bool) {
	width, most := t.width(), len(t.items)
	if width > 0 {
		if len(b) < 4 {
			return nil, false
		}
		count := int64(int32(binary.BigEndian.Uint32(b)))
		b = b[4:]
		if count < 0 || count*int64(width)*4 > int64(len(b)) {
			return nil, false
		}
		most = int(count) * width
	}
	parts := make([][]byte, 0, min(most, len(b)/4)) // a part has four bytes at least
	for len(parts) < most && len(b) > 0 {
		if len(b) < 4 {
			return nil, false
		}
		size := int(int32(binary.BigEndian.Uint32(b)))
		b = b[4:]
		if size > len(b) {
			return nil, false
		}
		if size < 0 {
			parts = append(parts, nil)
			continue
		}
		parts = append(parts, b[:size:size])
		b = b[size:]
	}
	return parts, len(b) == 0 && (width == 0 || len(parts) == most)
}

// join writes what split reads.
func (t *cqlType) join(parts [][]byte) []byte {
	size := 4
	for _, part := range parts {
		size += 4 + len(part)
	}
	out := make([]byte, 0, size) // not nil: an empty value is not null
	if width := t.width(); width > 0 {
		out = binary.BigEndian.AppendUint32(out, uint32(len(parts)/width))
	}
	for _, part := range parts {
		if part == nil {
			out = binary.BigEndian.AppendUint32(out, math.MaxUint32)
			continue
		}
		out = append(binary.BigEndian.AppendUint32(out, uint32(len(part))), part...)
	}
	return out
}

// check returns the one encoding of a value that a client sent, so that equal
// values are equal bytes: sets and maps are sorted and hold no key twice.
func (t *cqlType) check(b []byte) ([]byte, error) {
	if b == nil {
		return nil, nil
	}
	checked, err := t.checked(b)
	if err == nil && checked == nil {
		err = cqlInvalid("Invalid value for the type %s.", t)
	}
	return checked, err
}

// checked is check for a value that is not null; it returns nil for one that
// is not of the type.
func (t *cqlType) checked(b []byte) ([]byte, error) {
	if width := cqlWidths[t.name]; t.items == nil && width != 0 && len(b) != width {
		return nil, nil
	}
	switch t.name {
	case "text", "varchar":
		if !utf8.Valid(b) {
			return nil, nil
		}
	case "ascii":
		if slices.ContainsFunc(b, func(c byte) bool { return c >= utf8.RuneSelf }) {
			return nil, nil
		}
	case "boolean":
		if b[0] != 0 {
			return []byte{1}, nil
		}
	case "float":
		if math.IsNaN(float64(math.Float32frombits(binary.BigEndian.Uint32(b)))) {
			return []byte{0x7f, 0xc0, 0, 0}, nil
		}
	case "double":
		if math.IsNaN(math.Float64frombits(binary.BigEndian.Uint64(b))) {
			return []byte{0x7f, 0xf8, 0, 0, 0, 0, 0, 0}, nil
		}
	case "time":
		if binary.BigEndian.Uint64(b) >= uint64(24*time.Hour) {
			return nil, nil
		}
	case "timeuuid":
		if b[6]>>4 != 1 {
			return nil, nil
		}
	case "inet":
		if len(b) != 4 && len(b) != 16 {
			return nil, nil
		}
	case "varint":
		if len(b) == 0 || len(b) > cqlMaxDecimal {
			return nil, nil
		}
		n := cqlInteger(b)
		if n.CmpAbs(cqlVarintLimit) > 0 {
			return nil, cqlInvalid("A varint is between -10^38 and 10^38.")
		}
		return cqlTwos(n), nil
	case "decimal":
		if len(b) < 5 || len(b) > cqlMaxDecimal+4 {
			return nil, nil
		}
		return append(b[:4:4], cqlTwos(cqlInteger(b[4:]))...), nil
	}
	if t.items == nil {
		return b, nil
	}
	parts, ok := t.split(b)
	if !ok {
		return nil, nil
	}
	for i, part := range parts {
		var err error
		if parts[i], err = t.items[i%len(t.items)].check(part); err != nil {
			return nil, err
		}
	}
	return t.compose(parts)
}

// compose makes the one encoding of a value from those of its parts.
func (t *cqlType) compose(parts [][]byte) ([]byte, error) {
	width := t.width()
	if width > 0 && slices.ContainsFunc(parts, func(part []byte) bool { return part == nil }) {
		return nil, cqlInvalid("null is not supported inside collections.")
	}
	if t.id == cqlSet || t.id == cqlMap {
		parts = t.sorted(parts, width)
	}
	for width == 0 && len(parts) > 0 && parts[len(parts)-1] == nil {
		parts = parts[:len(parts)-1] // readers take what is missing for null
	}
	return t.join(parts), nil
}

// sorted orders the elements of a set or the entries of a map; of two entries
// with the same key the last one stays.
func (t *cqlType) sorted(parts [][]byte, width int) [][]byte {
	type entry struct {
		key   []byte
		parts [][]byte
	}
	entries := make([]entry, 0, len(parts)/width)
	for i := 0; i < len(parts); i += width {
		entries = append(entries, entry{t.items[0].order(nil, parts[i]), parts[i : i+width]})
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return bytes.Compare(a.key, b.key) })
	out := make([][]byte, 0, len(parts))
	for i, e := range entries {
		if i+1 == len(entries) || !bytes.Equal(e.key, entries[i+1].key) {
			out = append(out, e.parts...)
		}
	}
	return out
}

// order appends bytes that compare as Cassandra compares the values of the
// type. No value's bytes are the start of another value's, so the bytes of
// several columns can follow each other.
func (t *cqlType) order(out, b []byte) []byte {
	start := len(out)
	flip := func(all bool) []byte {
		for i := start; i < len(out) && (all || i == start); i++ {
			if all {
				out[i] = ^out[i]
			} else {
				out[i] ^= 0x80
			}
		}
		return out
	}
	switch t.name {
	case "bigint", "counter", "int", "smallint", "tinyint", "time", "timestamp":
		out = append(out, b...)
		return flip(false)
	case "date", "boolean":
		return append(out, b...)
	case "float", "double":
		out = append(out, b...)
		return flip(b[0]&0x80 != 0)
	case "uuid", "timeuuid":
		version := b[6] >> 4
		if t.name == "uuid" {
			out = append(out, version)
		}
		if version == 1 { // the time, its high bits first
			out = append(append(append(out, b[6:8]...), b[4:6]...), b[:4]...)
		} else {
			out = append(out, b[:8]...)
		}
		if t.name == "uuid" {
			return append(out, b[8:]...)
		}
		for _, c := range b[8:] {
			out = append(out, c^0x80) // Cassandra compares these bytes as signed
		}
		return out
	case "varint":
		n := cqlInteger(b)
		out = append(append(out, 0x80+byte(len(n.Bytes()))), n.Bytes()...)
		if n.Sign() < 0 {
			return flip(true)
		}
		return out
	case "decimal":
		n := cqlInteger(b[4:])
		if n.Sign() == 0 {
			return append(out, 0x80)
		}
		digits := new(big.Int).Abs(n).String()
		exponent := int64(len(digits)) - int64(int32(binary.BigEndian.Uint32(b)))
		out = binary.BigEndian.AppendUint64(append(out, 0x81), uint64(exponent)^1<<63)
		out = append(append(out, strings.TrimRight(digits, "0")...), 0)
		if n.Sign() < 0 {
			return flip(true)
		}
		return out
	}
	if t.items == nil { // text, ascii, blob and inet
		for _, c := range b {
			if out = append(out, c); c == 0 {
				out = append(out, 0xff)
			}
		}
		return append(out, 0, 0)
	}
	parts, _ := t.split(b)
	for i, part := range parts {
		if part == nil {
			out = append(out, 1)
			continue
		}
		out = t.items[i%len(t.items)].order(append(out, 2), part)
	}
	return append(out, 0) // the shorter value comes first
}

var cqlVarintLimit = new(big.Int).Exp(big.NewInt(10), big.NewInt(38), nil)

func cqlInteger(b []byte) *big.Int {
	n := new(big.Int).SetBytes(b)
	if b[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(8*len(b))))
	}
	return n
}

// cqlTwos is the shortest two's complement of n.
func cqlTwos(n *big.Int) []byte {
	negative := n.Sign() < 0
	if negative {
		n = new(big.Int).Not(n)
	}
	b := n.FillBytes(make([]byte, n.BitLen()/8+1))
	if negative {
		for i := range b {
			b[i] = ^b[i]
		}
	}
	return b
}

// cqlEnv is what the terms of a statement are evaluated with.
type cqlEnv struct {
	values []cqlBound
	now    time.Time
}

type cqlBound struct {
	data  []byte
	unset bool
}

var errCQLUnset = cqlInvalid("A value that is not set is accepted only for a column to write.")

// cqlNotes is what assign learns from the terms of a statement.
type cqlNotes struct {
	marks   []cqlColumn // of the bind markers
	omitted int         // fields that literals of user-defined types leave out
}

// assign checks a term against the type before any value is known, and notes
// the type of every bind marker in it.
func (t *cqlType) assign(term *cqlTerm, name string, notes *cqlNotes) error {
	if term.kind == '?' {
		notes.marks[term.marker] = cqlColumn{name: cmp.Or(term.text, name), t: t}
		return nil
	}
	if len(term.items) == 0 || t.items == nil || term.kind == 'c' {
		_, err := t.value(term, &cqlEnv{now: time.Unix(0, 0)})
		return err
	}
	elements, count, err := t.elements(term)
	if err != nil {
		return err
	}
	// Each field that a literal leaves out is null in the value: the only bytes
	// of a row that the text of a statement does not have.
	if notes.omitted += count - len(elements); 4*notes.omitted > cqlMaxRow {
		return errCQLRow
	}
	for _, item := range elements {
		if err := t.items[item.place%len(t.items)].assign(item.cqlTerm, name, notes); err != nil {
			return err
		}
	}
	return nil
}

// cqlElement is a term of a collection literal, with its place in the value.
type cqlElement struct {
	place int
	*cqlTerm
}

// elements returns the terms of a collection literal, and the number of places
// that the value has. The literal of a user-defined type may leave out fields.
func (t *cqlType) elements(term *cqlTerm) (out []cqlElement, count int, err error) {
	pairs := term.kind == ':'
	switch {
	case t.id == cqlList && term.kind == '[', t.id == cqlSet && term.kind == '{', t.id == cqlMap && (pairs || term.kind == '{' && len(term.items) == 0),
		t.id == cqlTuple && term.kind == '(' && len(term.items) <= len(t.items):
		for i, item := range term.items {
			out = append(out, cqlElement{i, item})
		}
		return out, len(out), nil
	case t.id == cqlUDT && pairs:
		given := map[int]bool{}
		for i := 0; i < len(term.items); i += 2 {
			name, named := term.items[i].field()
			place, known := t.places[name]
			if !named || !known || given[place] {
				return nil, 0, cqlInvalid("Invalid field %.100q of the type %s.", term.items[i].text, t)
			}
			given[place] = true
			out, count = append(out, cqlElement{place, term.items[i+1]}), max(count, place+1)
		}
		return out, count, nil
	}
	return nil, 0, cqlInvalid("Invalid literal for the type %s.", t)
}

// value evaluates a term. It returns nil for null.
func (t *cqlType) value(term *cqlTerm, env *cqlEnv) ([]byte, error) {
	switch {
	case term.kind == '?':
		bound := env.values[term.marker]
		if bound.unset {
			return nil, errCQLUnset
		}
		return t.check(bound.data)
	case term.kind == 'w' && strings.EqualFold(term.text, "null"):
		return nil, nil
	case term.kind == 'c':
		return t.call(term, env)
	case t.items == nil:
		b, ok := t.literal(term)
		if !ok {
			return nil, cqlInvalid("Invalid %s constant %.100q for the type %s.", term.class(), term.text, t)
		}
		return t.check(b)
	}
	elements, count, err := t.elements(term)
	if err != nil {
		return nil, err
	}
	parts := make([][]byte, count) // assign counted those without an element
	for _, item := range elements {
		if parts[item.place], err = t.items[item.place%len(t.items)].value(item.cqlTerm, env); err != nil {
			return nil, err
		}
	}
	return t.compose(parts)
}

// call evaluates the functions that the simulator has.
func (t *cqlType) call(term *cqlTerm, env *cqlEnv) ([]byte, error) {
	name := strings.ToLower(term.text)
	timed := name == "totimestamp" && len(term.items) == 1 && term.items[0].kind == 'c' && strings.EqualFold(term.items[0].text, "now") && len(term.items[0].items) == 0
	switch {
	case t.name == "timestamp" && (timed || name == "currenttimestamp" && len(term.items) == 0):
		return binary.BigEndian.AppendUint64(nil, uint64(env.now.UnixMilli())), nil
	case len(term.items) > 0:
	case t.name == "uuid" && name == "uuid":
		id := cqlRandom(16)
		id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
		return id, nil
	case (t.name == "timeuuid" || t.name == "uuid") && name == "now":
		return cqlTimeUUID(env.now), nil
	}
	return nil, cqlInvalid("The simulator has no function %.100q for the type %s; it has uuid(), now(), currentTimestamp() and toTimestamp(now()).", term.text, t)
}

func cqlRandom(size int) []byte {
	b := make([]byte, size)
	_, _ = rand.Read(b) // never fails
	return b
}

func cqlTimeUUID(now time.Time) []byte {
	ticks := uint64(now.UnixNano()/100) + 0x01B21DD213814000 // since 1582-10-15
	id := binary.BigEndian.AppendUint32(nil, uint32(ticks))
	id = binary.BigEndian.AppendUint16(id, uint16(ticks>>32))
	id = binary.BigEndian.AppendUint16(id, uint16(ticks>>48)&0x0fff|0x1000)
	id = append(id, cqlRandom(8)...)
	id[8], id[10] = id[8]&0x3f|0x80, id[10]|1
	return id
}

var cqlZones = []string{"", "Z07:00", "Z0700", " Z07:00", " Z0700"}

// literal converts a constant to a scalar type.
func (t *cqlType) literal(term *cqlTerm) ([]byte, bool) {
	text := term.text
	fixed := func(v uint64) ([]byte, bool) {
		return binary.BigEndian.AppendUint64(nil, v)[8-cqlWidths[t.name]:], true
	}
	switch term.kind {
	case 's':
		switch t.name {
		case "text", "varchar", "ascii":
			return []byte(text), true
		case "inet":
			address, err := netip.ParseAddr(text)
			return address.AsSlice(), err == nil && address.Zone() == ""
		case "date":
			day, err := time.Parse(time.DateOnly, text)
			if err != nil {
				return nil, false
			}
			return fixed(uint64(day.Unix()/86400 + 1<<31))
		case "time":
			at, err := time.Parse(time.DateTime, "1970-01-01 "+text)
			if err != nil {
				return nil, false
			}
			return fixed(uint64(at.UnixNano()))
		case "timestamp":
			for _, layout := range []string{time.DateOnly, "2006-01-02 15:04", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02T15:04:05"} {
				for _, zone := range cqlZones {
					if at, err := time.Parse(layout+zone, text); err == nil {
						return fixed(uint64(at.UnixMilli()))
					}
				}
			}
		}
	case 'x':
		b, err := hex.DecodeString(text)
		return b, err == nil && t.name == "blob"
	case 'u':
		b, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
		return b, err == nil && (t.name == "uuid" || t.name == "timeuuid")
	case 'w', 'i', 'f':
		switch t.name {
		case "boolean":
			return []byte{map[bool]byte{true: 1}[strings.EqualFold(text, "true")]}, term.kind == 'w' && (strings.EqualFold(text, "true") || strings.EqualFold(text, "false"))
		case "float", "double":
			if term.kind == 'w' && !strings.EqualFold(text, "nan") && !strings.EqualFold(text, "infinity") && !strings.EqualFold(text, "-infinity") {
				return nil, false
			}
			v, err := strconv.ParseFloat(text, 8*cqlWidths[t.name])
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				return nil, false
			}
			if t.name == "float" {
				return fixed(uint64(math.Float32bits(float32(v))))
			}
			return fixed(math.Float64bits(v))
		case "decimal":
			return cqlDecimal(text), term.kind != 'w' && cqlDecimal(text) != nil
		}
		if term.kind != 'i' {
			return nil, false
		}
		switch t.name {
		case "varint":
			n, ok := new(big.Int).SetString(text[:min(len(text), 2*cqlMaxDecimal)], 10)
			if !ok || len(text) > 2*cqlMaxDecimal {
				return nil, false
			}
			return cqlTwos(n), true
		case "bigint", "int", "smallint", "tinyint", "timestamp", "time":
			n, err := strconv.ParseInt(text, 10, 8*cqlWidths[t.name])
			if err != nil {
				return nil, false
			}
			return fixed(uint64(n))
		case "date": // days, with 2^31 for 1970-01-01
			n, err := strconv.ParseUint(text, 10, 32)
			if err != nil {
				return nil, false
			}
			return fixed(n)
		}
	}
	return nil, false
}

// cqlDecimal reads a number, or returns nil when it is too long.
func cqlDecimal(text string) []byte {
	mantissa, exponent, _ := strings.Cut(strings.ToLower(text), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	shift, err := strconv.ParseInt(cmp.Or(exponent, "0"), 10, 32)
	if err != nil || len(mantissa) > 2*cqlMaxDecimal {
		return nil
	}
	n, ok := new(big.Int).SetString(whole+fraction, 10)
	scale := int64(len(fraction)) - shift
	if !ok || scale != int64(int32(scale)) {
		return nil
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(int32(scale))), cqlTwos(n)...)
}
