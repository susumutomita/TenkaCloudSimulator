package table

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The limits of an entity are those of Azure.
const (
	maxProperties = 255 // with PartitionKey, RowKey and Timestamp
	maxNameLength = 255
	maxKeyLength  = 1024
	maxValueBytes = 64 << 10
	maxEntity     = 1 << 20
)

const (
	edmBinary   = "Edm.Binary"
	edmBoolean  = "Edm.Boolean"
	edmDateTime = "Edm.DateTime"
	edmDouble   = "Edm.Double"
	edmGuid     = "Edm.Guid"
	edmInt32    = "Edm.Int32"
	edmInt64    = "Edm.Int64"
	edmString   = "Edm.String"
)

// value is a typed value. Text is its canonical form: equal values of a type
// have equal texts.
type value struct {
	Type string `json:"t"`
	Text string `json:"v"`
}

// entity is a row of a table. Its properties do not include the keys and the
// time of its last change, which counts 100 nanoseconds since 1970.
type entity struct {
	partition, row string
	tick           int64
	properties     map[string]value
}

// instant has a fixed width, so that texts are ordered as the times are.
const instant = "2006-01-02T15:04:05.0000000Z"

func timestamp(tick int64) value {
	return value{edmDateTime, time.Unix(tick/1e7, tick%1e7*100).UTC().Format(instant)}
}

// tag is the entity tag. Clients that get no tag, because the response has no
// full metadata, build it from Timestamp in this form.
func (e *entity) tag() string {
	text, _ := timestamp(e.tick).wire().(string)
	return `W/"datetime'` + url.QueryEscape(text) + `'"`
}

// get finds a property by its name, which is case-sensitive.
func (e *entity) get(name string) (value, bool) {
	switch name {
	case "PartitionKey":
		return value{edmString, e.partition}, true
	case "RowKey":
		return value{edmString, e.row}, true
	case "Timestamp":
		return timestamp(e.tick), true
	}
	v, found := e.properties[name]
	return v, found
}

// size counts an entity as Azure does: texts in UTF-16.
func (e *entity) size() int {
	n := 2 * (units(e.partition) + units(e.row))
	for name, v := range e.properties {
		n += 2*units(name) + v.size()
	}
	return n
}

func (v value) size() int {
	switch v.Type {
	case edmBinary:
		return base64.StdEncoding.DecodedLen(len(v.Text))
	case edmBoolean:
		return 1
	case edmInt32:
		return 4
	case edmGuid:
		return 16
	case edmString:
		return 2 * units(v.Text)
	}
	return 8
}

// units is the length of a text in UTF-16.
func units(text string) int {
	n := 0
	for _, r := range text {
		if n++; r > 0xffff {
			n++
		}
	}
	return n
}

// wire is the value in JSON.
func (v value) wire() any {
	switch {
	case v.Type == edmBoolean || v.Type == edmInt32 || v.Type == edmDouble && !v.annotated():
		return json.RawMessage(v.Text)
	case v.Type == edmDateTime:
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSuffix(v.Text, "Z"), "0"), ".") + "Z"
	}
	return v.Text
}

// annotated tells whether a client needs the type next to the JSON value.
func (v value) annotated() bool {
	switch v.Type {
	case edmString, edmBoolean, edmInt32:
		return false
	case edmDouble:
		return v.Text == "NaN" || strings.HasSuffix(v.Text, "Infinity")
	}
	return true
}

// compare orders two values of one type. Values of different types, and a
// value that is not a number, have no order.
func (v value) compare(other value) (order int, ok bool) {
	if v.Type != other.Type {
		return 0, false
	}
	switch v.Type {
	case edmInt32, edmInt64:
		a, _ := strconv.ParseInt(v.Text, 10, 64)
		b, _ := strconv.ParseInt(other.Text, 10, 64)
		return cmp.Compare(a, b), true
	case edmDouble:
		a, _ := strconv.ParseFloat(v.Text, 64)
		b, _ := strconv.ParseFloat(other.Text, 64)
		return cmp.Compare(a, b), !math.IsNaN(a) && !math.IsNaN(b)
	case edmBinary:
		a, _ := base64.StdEncoding.DecodeString(v.Text)
		b, _ := base64.StdEncoding.DecodeString(other.Text)
		return bytes.Compare(a, b), true
	}
	return strings.Compare(v.Text, other.Text), true
}

var (
	number  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
	integer = regexp.MustCompile(`^-?[0-9]+$`)
	guid    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	// The documented forms of a time; a fraction of a second is always allowed.
	times = []string{"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02"}
)

// maxShortText is above the length of every number, time and GUID in use.
const maxShortText = 64

// newValue reads the text of a value of the type.
func newValue(kind, text string) (value, error) {
	invalid := refuse("InvalidInput")
	switch kind {
	case edmString:
		if len(text) > 2*maxValueBytes || 2*units(text) > maxValueBytes {
			return value{}, refuse("PropertyValueTooLarge")
		}
		return value{kind, text}, nil
	case edmBinary:
		if len(text) > base64.StdEncoding.EncodedLen(maxValueBytes) {
			return value{}, refuse("PropertyValueTooLarge")
		}
		data, err := base64.StdEncoding.DecodeString(text)
		switch {
		case err != nil:
			return value{}, invalid
		case len(data) > maxValueBytes:
			return value{}, refuse("PropertyValueTooLarge")
		}
		return value{kind, base64.StdEncoding.EncodeToString(data)}, nil
	}
	if len(text) > maxShortText {
		return value{}, invalid
	}
	switch kind {
	case edmBoolean:
		if text == "true" || text == "false" {
			return value{kind, text}, nil
		}
	case edmInt32, edmInt64:
		bits := 64
		if kind == edmInt32 {
			bits = 32
		}
		if n, err := strconv.ParseInt(text, 10, bits); err == nil && integer.MatchString(text) {
			return value{kind, strconv.FormatInt(n, 10)}, nil
		}
	case edmDouble:
		if text == "NaN" || text == "Infinity" || text == "-Infinity" {
			return value{kind, text}, nil
		}
		if f, err := strconv.ParseFloat(text, 64); err == nil && number.MatchString(text) {
			return value{kind, decimal(f)}, nil
		}
	case edmGuid:
		if guid.MatchString(text) {
			return value{kind, strings.ToLower(text)}, nil
		}
	case edmDateTime:
		for _, layout := range times {
			at, err := time.Parse(layout, text)
			if err != nil {
				continue
			}
			if at = at.UTC(); at.Year() < 1601 || at.Year() > 9999 {
				return value{}, refuse("OutOfRangeInput")
			}
			return value{kind, at.Format(instant)}, nil
		}
	}
	return value{}, invalid
}

// decimal writes a number so that JSON shows that it is a Double: always with a
// decimal point, and without a negative zero.
func decimal(f float64) string {
	if f == 0 {
		return "0.0"
	}
	format := byte('f')
	if size := math.Abs(f); size < 1e-6 || size >= 1e21 {
		format = 'e'
	}
	digits, exponent, _ := strings.Cut(strconv.FormatFloat(f, format, -1, 64), "e")
	if !strings.Contains(digits, ".") {
		digits += ".0"
	}
	if exponent != "" {
		digits += "e" + exponent
	}
	return digits
}

// fromJSON reads a JSON value with the type that its annotation names, or with
// the type that belongs to the JSON type.
func fromJSON(kind string, given any) (value, error) {
	natural, text := edmString, ""
	switch v := given.(type) {
	case bool:
		natural, text = edmBoolean, strconv.FormatBool(v)
	case json.Number:
		if natural, text = edmInt32, v.String(); strings.ContainsAny(text, ".eE") {
			natural = edmDouble
		}
	case string:
		text = v
	}
	switch {
	case kind == "" || kind == natural || kind == edmDouble && natural == edmInt32:
	case natural == edmString && kind != edmBoolean && kind != edmInt32:
	default:
		return value{}, refuse("InvalidInput")
	}
	if kind == "" {
		kind = natural
	}
	return newValue(kind, text)
}

// readEntity reads the entity in the body. The address of an entity already
// gave the keys; the body may repeat them, and may not change them.
func (c *call) readEntity(addressed bool) error {
	properties, err := readProperties(c.body)
	if err != nil {
		return err
	}
	for name, key := range map[string]*string{"PartitionKey": &c.partition, "RowKey": &c.row} {
		v, given := properties[name]
		delete(properties, name)
		switch {
		case !given && !addressed:
			return refuse("PropertiesNeedValue")
		case !given:
			continue
		case v.Type != edmString || addressed && v.Text != *key:
			return because("InvalidInput", "The keys must be texts, and the same in the address and in the body.")
		}
		if err := checkKey(v.Text); err != nil {
			return err
		}
		*key = v.Text
	}
	c.properties = properties
	return nil
}

// readProperties reads a JSON object as typed properties. It keeps no null
// value and no annotation, and ignores Timestamp, which the service sets.
func readProperties(data []byte) (map[string]value, error) {
	invalid := because("InvalidInput", "The body must be one JSON object with simple values.")
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if open, err := d.Token(); err != nil || open != json.Delim('{') || !utf8.Valid(data) {
		return nil, invalid
	}
	seen, given, types := map[string]bool{}, map[string]any{}, map[string]string{}
	for d.More() {
		token, err := d.Token()
		name, _ := token.(string)
		if err != nil {
			return nil, invalid
		}
		content, err := d.Token()
		if _, nested := content.(json.Delim); err != nil || nested {
			return nil, invalid
		}
		// Every property can have an annotation, and the object has five.
		if len(seen) > 2*maxProperties+5 {
			return nil, refuse("TooManyProperties")
		}
		if seen[name] {
			return nil, refuse("DuplicatePropertiesSpecified")
		}
		seen[name] = true
		about, annotation := strings.CutSuffix(name, "@odata.type")
		switch {
		case annotation:
			kind, ok := content.(string)
			if !ok {
				return nil, invalid
			}
			types[about] = kind
		case !strings.HasPrefix(name, "odata.") && content != nil && name != "Timestamp":
			given[name] = content
		}
	}
	if _, err := d.Token(); err != nil {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	out := map[string]value{}
	for name, content := range given {
		if err := checkName(name); err != nil {
			return nil, err
		}
		v, err := fromJSON(types[name], content)
		if err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, nil
}

// The names follow the rules for C# identifiers.
var identifier = regexp.MustCompile(`^[\p{L}\p{Nl}_][\p{L}\p{Nl}\p{Nd}\p{Mn}\p{Mc}\p{Pc}\p{Cf}]*$`)

func checkName(name string) error {
	switch {
	case len(name) > 4*maxNameLength || units(name) > maxNameLength:
		return refuse("PropertyNameTooLong")
	case !identifier.MatchString(name):
		return refuse("PropertyNameInvalid")
	}
	return nil
}

func checkKey(key string) error {
	if len(key) > 4*maxKeyLength || units(key) > maxKeyLength {
		return refuse("PropertyValueTooLarge")
	}
	for _, r := range key {
		if r < 0x20 || r >= 0x7f && r <= 0x9f || strings.ContainsRune(`/\#?`, r) {
			return because("OutOfRangeInput", "A key holds a character that is not allowed.")
		}
	}
	return nil
}
