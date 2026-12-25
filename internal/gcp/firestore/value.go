package firestore

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Limits of Firestore for the values of a document.
const (
	maxNesting    = 20                 // maps and arrays inside each other
	maxFieldName  = 1500               // bytes, also of a field path
	maxFieldValue = 1<<20 - 89         // bytes of a text or of bytes
	maxIndexed    = 1500               // bytes of a text or of bytes that a query looks at
	maxDimensions = 2048               // of a vector
	typeField     = "__type__"         // marks a map that is a vector
	vectorType    = "__vector__"       // and this is the value of that field
	nameField     = "__name__"         // stands for the name of the document in queries
	maxTimeMicros = 253402300799999999 // 9999-12-31T23:59:59.999999Z
)

type kind byte

const (
	null kind = iota + 1
	boolean
	integer
	double
	timestamp
	text
	blob
	reference
	point
	array
	object
	edge // of a collection, only in queries, see edgeOf
)

// value is a value of a field. Only the members of its kind are set.
type value struct {
	kind   kind
	n      int64   // a boolean, an integer, or microseconds since 1970
	f, g   float64 // a double, or a latitude and a longitude
	s      string  // a text, bytes, or the name of a document or a collection
	list   []value
	fields fields
}

type fields map[string]value

// reader reads values from JSON as it goes, so a body with too much of
// something is refused before the rest of it takes memory. The caller has
// checked that the body is valid UTF-8.
type reader struct{ *json.Decoder }

func read[T any](raw []byte, one func(reader) (T, error)) (T, error) {
	r := reader{json.NewDecoder(bytes.NewReader(raw))}
	r.UseNumber()
	return one(r)
}

func (v *value) UnmarshalJSON(raw []byte) (err error) {
	*v, err = read(raw, func(r reader) (value, error) { return r.value(0) })
	return err
}

func (f *fields) UnmarshalJSON(raw []byte) (err error) {
	*f, err = read(raw, func(r reader) (fields, error) {
		open, err := r.Token()
		if err != nil || open == nil {
			return nil, err
		}
		return r.fields(open, 0)
	})
	return err
}

// arrayValue is an ArrayValue message.
type arrayValue []value

func (a *arrayValue) UnmarshalJSON(raw []byte) (err error) {
	*a, err = read(raw, func(r reader) (arrayValue, error) {
		v, err := r.container("arrayValue", 0)
		return v.list, err
	})
	return err
}

// operand is a Value in a cursor.
type operand struct{ value }

func (o *operand) UnmarshalJSON(raw []byte) (err error) {
	o.value, err = read(raw, func(r reader) (value, error) { return r.value(-1) })
	return err
}

// value reads a Value inside depth maps and arrays. A depth of -1 is for an
// operand of a query, which can be a list of arrays or an edge.
func (r reader) value(depth int) (value, error) {
	const one = jsonwire.Refusal(`A value must have exactly one type, as in {"stringValue": "a"}.`)
	open, err := r.Token()
	if err != nil {
		return value{}, err
	}
	if open != json.Delim('{') {
		return value{}, one
	}
	token, err := r.Token()
	if err != nil {
		return value{}, err
	}
	name, ok := token.(string)
	if !ok {
		return value{}, one
	}
	var v value
	switch name {
	case "arrayValue", "mapValue":
		v, err = r.container(name, depth)
	case "geoPointValue":
		v, err = r.point()
	default:
		if token, err = r.Token(); err != nil {
			break
		}
		if name == "referenceValue" && depth < 0 {
			if text, _ := token.(string); len(text) <= maxNameSize {
				if v, ok = edgeOf(text); ok {
					break
				}
			}
		}
		v, err = scalar(name, token)
	}
	if err != nil {
		return value{}, err
	}
	if token, err = r.Token(); err == nil && token != json.Delim('}') {
		err = one
	}
	return v, err
}

// container reads an arrayValue or a mapValue, which has at most one member.
func (r reader) container(name string, depth int) (value, error) {
	if depth++; depth > maxNesting {
		return value{}, jsonwire.Refusal(fmt.Sprintf("Maps and arrays can be at most %d levels deep.", maxNesting))
	}
	v, member, inner, opening := value{kind: array}, "values", json.Delim('['), "a list"
	if name == "mapValue" {
		v, member, inner, opening = value{kind: object, fields: fields{}}, "fields", json.Delim('{'), "an object"
	}
	wrong := jsonwire.Refusal(name + " must be an object whose only member is " + member + ", " + opening + ".")
	if token, err := r.Token(); err != nil || token != json.Delim('{') {
		return v, orRefuse(err, wrong)
	}
	token, err := r.Token()
	if err != nil || token == json.Delim('}') {
		return v, err
	}
	if token != member {
		return v, wrong
	}
	if token, err = r.Token(); err != nil || token != inner {
		return v, orRefuse(err, wrong)
	}
	if v.kind == object {
		if v.fields, err = r.fields(token, depth); err != nil {
			return v, err
		}
	} else {
		for r.More() {
			item, err := r.value(depth)
			if err != nil {
				return v, err
			}
			if item.kind == array && depth > 0 {
				return v, jsonwire.Refusal("An array cannot directly hold another array. Put the inner one in a map.")
			}
			v.list = append(v.list, item)
		}
		if _, err = r.Token(); err != nil {
			return v, err
		}
	}
	if token, err = r.Token(); err != nil || token != json.Delim('}') {
		return v, orRefuse(err, wrong)
	}
	return v, nil
}

// orRefuse is the error of the input, if there is one, and otherwise the refusal.
func orRefuse(err error, refusal jsonwire.Refusal) error {
	if err != nil {
		return err
	}
	return refusal
}

// fields reads the fields of a document or of a map after their opening token.
func (r reader) fields(open json.Token, depth int) (fields, error) {
	if open != json.Delim('{') {
		return nil, jsonwire.Refusal("fields must be an object of values.")
	}
	read, special := fields{}, false
	for r.More() {
		token, err := r.Token()
		if err != nil {
			return nil, err
		}
		name, _ := token.(string)
		special = special || name == typeField
		if name != typeField {
			if err := checkFieldName(name); err != nil {
				return nil, err
			}
		}
		if _, twice := read[name]; twice {
			return nil, jsonwire.Refusal(fmt.Sprintf("The field %.64q appears twice.", name))
		}
		if read[name], err = r.value(depth); err != nil {
			return nil, err
		}
	}
	if special && (depth == 0 || !read.vector()) {
		return nil, jsonwire.Refusal(fmt.Sprintf("The field name %s is reserved. A map can hold it only as a vector: with the text %s and an array named value of 1 to %d doubles.", typeField, vectorType, maxDimensions))
	}
	_, err := r.Token()
	return read, err
}

func checkFieldName(name string) error {
	switch {
	case name == "" || len(name) > maxFieldName:
		return jsonwire.Refusal(fmt.Sprintf("A field name must have 1 to %d bytes.", maxFieldName))
	case reserved(name):
		return jsonwire.Refusal(fmt.Sprintf("The field name %.64q is reserved: names cannot begin and end with two underscores.", name))
	}
	return nil
}

// reserved reports a name that matches __.*__.
func reserved(name string) bool {
	return len(name) >= 4 && strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

// vector reports whether a map is a vector embedding.
func (f fields) vector() bool {
	list := f["value"]
	return len(f) == 2 && f[typeField].kind == text && f[typeField].s == vectorType && list.kind == array &&
		len(list.list) > 0 && len(list.list) <= maxDimensions && !slices.ContainsFunc(list.list, func(v value) bool { return v.kind != double })
}

// point reads a google.type.LatLng, which leaves out a zero.
func (r reader) point() (value, error) {
	const wrong = jsonwire.Refusal("geoPointValue must be an object with a latitude from -90 to 90 and a longitude from -180 to 180.")
	v := value{kind: point}
	if token, err := r.Token(); err != nil || token != json.Delim('{') {
		return v, orRefuse(err, wrong)
	}
	seen := ""
	for r.More() {
		name, err := r.Token()
		if err != nil {
			return v, err
		}
		token, err := r.Token()
		if err != nil {
			return v, err
		}
		number, err := scalar("doubleValue", token)
		switch {
		case err != nil || name == seen:
			return v, wrong
		case name == "latitude" && math.Abs(number.f) <= 90:
			v.f = number.f
		case name == "longitude" && math.Abs(number.f) <= 180:
			v.g = number.f
		default:
			return v, wrong
		}
		seen, _ = name.(string)
	}
	_, err := r.Token()
	return v, err
}

// scalar reads a value that is not an object. Its refusals never repeat the value.
func scalar(name string, token json.Token) (value, error) {
	given, isText := token.(string)
	number, isNumber := token.(json.Number)
	if isNumber {
		given = string(number)
	}
	refuse := func(what string) (value, error) { return value{}, jsonwire.Refusal(name + " must be " + what + ".") }
	switch name {
	case "nullValue":
		if token != nil && given != "NULL_VALUE" && number != "0" {
			return refuse("null")
		}
		return value{kind: null}, nil
	case "booleanValue":
		set, ok := token.(bool)
		if !ok {
			return refuse("true or false")
		}
		v := value{kind: boolean}
		if set {
			v.n = 1
		}
		return v, nil
	case "integerValue":
		n, err := strconv.ParseInt(given, 10, 64)
		if err != nil {
			return refuse("a 64-bit integer")
		}
		return value{kind: integer, n: n}, nil
	case "doubleValue":
		f, err := parseDouble(given, isNumber)
		if err != nil {
			return refuse(`a number, "NaN", "Infinity" or "-Infinity"`)
		}
		return value{kind: double, f: f}, nil
	case "timestampValue":
		at, err := parseTime(given)
		if err != nil {
			return refuse("an RFC 3339 text of a year from 1 to 9999")
		}
		return value{kind: timestamp, n: at.UnixMicro()}, nil
	case "stringValue", "bytesValue":
		v := value{kind: text, s: given}
		if !isText {
			return refuse("a text")
		}
		if name == "bytesValue" {
			var data rest.Bytes
			if err := data.UnmarshalJSON(quote(nil, given)); err != nil {
				return refuse("a base64 text")
			}
			v = value{kind: blob, s: string(data)}
		}
		if len(v.s) > maxFieldValue {
			return refuse(fmt.Sprintf("at most %d bytes long", maxFieldValue))
		}
		return v, nil
	case "referenceValue":
		if !isDocumentName(given) {
			return refuse("the name of a document, projects/{project}/databases/{database}/documents/{path}")
		}
		return value{kind: reference, s: given}, nil
	}
	return value{}, jsonwire.Refusal(fmt.Sprintf("%.64q is not a type of a value that the simulator stores.", name))
}

func parseDouble(given string, number bool) (float64, error) {
	switch given {
	case "NaN":
		return math.NaN(), nil
	case "Infinity":
		return math.Inf(1), nil
	case "-Infinity":
		return math.Inf(-1), nil
	}
	// ParseFloat knows more forms than JSON has.
	if !number && (len(given) > 1024 || given == "" || given[0] != '-' && (given[0] < '0' || given[0] > '9') || !json.Valid([]byte(given))) {
		return 0, strconv.ErrSyntax
	}
	return strconv.ParseFloat(given, 64)
}

func parseTime(given string) (time.Time, error) {
	if len(given) > 64 {
		return time.Time{}, strconv.ErrSyntax
	}
	at, err := time.Parse(time.RFC3339Nano, given)
	if err == nil && (at.UTC().Year() < 1 || at.UTC().Year() > 9999) {
		err = strconv.ErrRange
	}
	return at, err
}

func quote(out []byte, s string) []byte {
	quoted, _ := json.Marshal(s) // cannot fail: s is a string
	return append(out, quoted...)
}

// json appends the value as protobuf JSON, with the fields of a map in the
// order of their names. Equal values have equal texts.
func (v value) json(out []byte) []byte {
	member := func(name string) { out = append(append(append(out, `{"`...), name...), `":`...) }
	switch v.kind {
	case boolean:
		member("booleanValue")
		out = strconv.AppendBool(out, v.n == 1)
	case integer:
		member("integerValue")
		out = append(strconv.AppendInt(append(out, '"'), v.n, 10), '"')
	case double:
		member("doubleValue")
		out = appendDouble(out, v.f)
	case timestamp:
		member("timestampValue")
		out = append(append(append(out, '"'), rest.Stamp(time.UnixMicro(v.n))...), '"')
	case text:
		member("stringValue")
		out = quote(out, v.s)
	case blob:
		member("bytesValue")
		out = append(base64.StdEncoding.AppendEncode(append(out, '"'), []byte(v.s)), '"')
	case reference:
		member("referenceValue")
		out = quote(out, v.s)
	case point:
		member("geoPointValue")
		out = append(out, '{')
		if v.f != 0 {
			out = appendDouble(append(out, `"latitude":`...), v.f)
		}
		if v.g != 0 {
			if v.f != 0 {
				out = append(out, ',')
			}
			out = appendDouble(append(out, `"longitude":`...), v.g)
		}
		out = append(out, '}')
	case array:
		member("arrayValue")
		out = append(out, '{')
		for i, item := range v.list {
			out = append(out, map[bool]string{true: `"values":[`, false: `,`}[i == 0]...)
			out = item.json(out)
		}
		if len(v.list) > 0 {
			out = append(out, ']')
		}
		out = append(out, '}')
	case object:
		member("mapValue")
		out = append(out, '{')
		if len(v.fields) > 0 {
			out = v.fields.json(append(out, `"fields":`...))
		}
		out = append(out, '}')
	default:
		out = append(out, `{"nullValue":null`...)
	}
	return append(out, '}')
}

func appendDouble(out []byte, f float64) []byte {
	switch {
	case math.IsNaN(f):
		return append(out, `"NaN"`...)
	case math.IsInf(f, 1):
		return append(out, `"Infinity"`...)
	case math.IsInf(f, -1):
		return append(out, `"-Infinity"`...)
	}
	number, _ := json.Marshal(f) // cannot fail: f is finite
	return append(out, number...)
}

func (f fields) json(out []byte) []byte {
	out = append(out, '{')
	for i, name := range slices.Sorted(maps.Keys(f)) {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(quote(out, name), ':')
		out = f[name].json(out)
	}
	return append(out, '}')
}

// The labels of index keys, in the order that Firestore gives to values of
// different types. closed ends a list, before every other label.
const (
	closed byte = iota + 1
	nullLabel
	booleanLabel
	numberLabel
	timestampLabel
	textLabel
	blobLabel
	referenceLabel
	pointLabel
	arrayLabel
	vectorLabel
	objectLabel
)

// maxKey is the most bytes of a key for a query. It holds every text and bytes
// up to maxIndexed; a longer array or map is known by its first part.
const maxKey = 4 << 10

// key returns bytes whose order is the order of values in Firestore. Values
// that Firestore takes for equal, such as 3 and 3.0, have the same key. No key
// is the beginning of another, unless it was cut. With cut it looks only at
// the part of a value that Firestore indexes.
func (v value) key(cut bool) []byte {
	out := v.appendKey(nil, cut)
	if cut && len(out) > maxKey {
		out = out[:maxKey]
	}
	return out
}

func (v value) appendKey(out []byte, cut bool) []byte {
	if cut && len(out) > maxKey {
		return out
	}
	switch v.kind {
	case boolean:
		return append(out, booleanLabel, byte(v.n))
	case integer, double:
		return v.appendNumber(append(out, numberLabel))
	case timestamp:
		return binary.BigEndian.AppendUint64(append(out, timestampLabel), uint64(v.n)^1<<63)
	case text:
		return appendText(append(out, textLabel), v.s, cut)
	case blob:
		return appendText(append(out, blobLabel), v.s, cut)
	case reference:
		return append(appendName(append(out, referenceLabel), strings.ReplaceAll(v.s, "/", separator)), nameEnd...)
	case point:
		return value{kind: double, f: v.g}.appendNumber(value{kind: double, f: v.f}.appendNumber(append(out, pointLabel)))
	case array:
		return appendList(append(out, arrayLabel), v.list, cut)
	case object:
		if v.fields.vector() {
			list := v.fields["value"].list
			return appendList(binary.BigEndian.AppendUint32(append(out, vectorLabel), uint32(len(list))), list, cut)
		}
		out = append(out, objectLabel)
		for _, name := range slices.Sorted(maps.Keys(v.fields)) {
			if cut && len(out) > maxKey {
				return out
			}
			out = v.fields[name].appendKey(appendText(append(out, textLabel), name, cut), cut)
		}
		return append(out, closed)
	}
	return append(out, nullLabel)
}

func appendList(out []byte, list []value, cut bool) []byte {
	for _, item := range list {
		if cut && len(out) > maxKey {
			return out
		}
		out = item.appendKey(out, cut)
	}
	return append(out, closed)
}

// appendNumber puts integers and doubles in one order: first the nearest
// double, then how far an integer lies from it. NaN comes before every number.
func (v value) appendNumber(out []byte) []byte {
	near, off := v.f, int64(0)
	if v.kind == integer {
		if near = float64(v.n); near == 1<<63 {
			off = v.n - math.MaxInt64 - 1
		} else {
			off = v.n - int64(near)
		}
	}
	order := uint64(0)
	switch bits := math.Float64bits(near + 0); { // -0 and 0 are the same
	case math.IsNaN(near):
	case bits>>63 == 1:
		order = ^bits
	default:
		order = bits | 1<<63
	}
	return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint64(out, order), uint16(off+1<<15))
}

// appendText writes text so that a longer one with the same beginning follows.
func appendText(out []byte, text string, cut bool) []byte {
	if cut && len(text) > maxIndexed {
		text = text[:maxIndexed]
	}
	return append(append(out, strings.ReplaceAll(text, "\x00", "\x00\xff")...), 0, 1)
}

// size is the storage size of a value as Firestore counts it.
func (v value) size() int {
	switch v.kind {
	case text:
		return len(v.s) + 1
	case blob:
		return len(v.s)
	case reference:
		return nameSize(v.s[strings.Index(v.s, documentsPart)+len(documentsPart):])
	case integer, double, timestamp:
		return 8
	case point:
		return 16
	case array:
		size := 0
		for _, item := range v.list {
			size += item.size()
		}
		return size
	case object:
		if v.fields.vector() {
			return 8 * len(v.fields["value"].list)
		}
		return 32 + v.fields.size()
	}
	return 1
}

func (f fields) size() int {
	size := 0
	for name, v := range f {
		size += len(name) + 1 + v.size()
	}
	return size
}

// levels is the depth of the maps and arrays in the fields.
func (f fields) levels() int {
	deepest := 0
	for _, v := range f {
		deepest = max(deepest, v.levels())
	}
	return deepest
}

func (v value) levels() int {
	deepest := 0
	switch v.kind {
	case object:
		return 1 + v.fields.levels()
	case array:
		for _, item := range v.list {
			deepest = max(deepest, item.levels())
		}
		return 1 + deepest
	}
	return 0
}

// decodeFields reads the stored fields of a document.
func decodeFields(raw []byte) (fields, error) {
	f, err := read(raw, func(r reader) (fields, error) {
		open, err := r.Token()
		if err != nil {
			return nil, err
		}
		return r.fields(open, 0)
	})
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return f, err
}
