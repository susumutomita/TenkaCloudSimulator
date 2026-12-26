package rest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Duration is a google.protobuf.Duration that is not negative, in protobuf JSON.
// It reads the whole range of protobuf and refuses, instead of a wrong value,
// what a time.Duration cannot hold. The limits of a field are those of its service.
type Duration time.Duration

var durationText = regexp.MustCompile(`^(-?)([0-9]{1,12})(?:\.([0-9]{1,9}))?s$`)

const (
	// protobufSeconds is the largest number of seconds of a google.protobuf.Duration, about 10,000 years.
	protobufSeconds = 315_576_000_000
	// heldSeconds is that of a time.Duration, about 292 years.
	heldSeconds = int64(math.MaxInt64/time.Second) - 1
)

func (d Duration) MarshalJSON() ([]byte, error) {
	text := strconv.FormatInt(int64(d)/int64(time.Second), 10)
	if part := int64(d) % int64(time.Second); part != 0 {
		digits := fmt.Sprintf("%09d", part)
		for strings.HasSuffix(digits, "000") {
			digits = digits[:len(digits)-3]
		}
		text += "." + digits
	}
	return json.Marshal(text + "s")
}

func (d *Duration) UnmarshalJSON(raw []byte) error {
	var text string
	if string(raw) == "null" {
		return nil
	}
	if len(raw) > 64 || json.Unmarshal(raw, &text) != nil {
		return jsonwire.Refusal("A duration must be a text such as \"10s\" or \"0.5s\".")
	}
	parts := durationText.FindStringSubmatch(text)
	if parts == nil {
		return jsonwire.Refusal("A duration must be a number of seconds with at most nine decimals and an s, such as \"10s\" or \"0.5s\".")
	}
	seconds, _ := strconv.ParseInt(parts[2], 10, 64)
	nanos, _ := strconv.ParseInt((parts[3] + "000000000")[:9], 10, 64)
	switch {
	case seconds > protobufSeconds || seconds == protobufSeconds && nanos > 0:
		return jsonwire.Refusal("A duration must be from -315576000000s to 315576000000s.")
	case parts[1] != "" && (seconds > 0 || nanos > 0):
		return jsonwire.Refusal("The duration must not be negative.")
	case seconds > heldSeconds:
		return jsonwire.Refusal(fmt.Sprintf("The duration is longer than %d seconds, about 292 years, the most that the simulator holds.", heldSeconds))
	}
	*d = Duration(time.Duration(seconds)*time.Second + time.Duration(nanos))
	return nil
}

func (d Duration) Milliseconds() int64 { return time.Duration(d).Milliseconds() }

// Time is a google.protobuf.Timestamp in protobuf JSON.
type Time struct{ time.Time }

func (t *Time) UnmarshalJSON(raw []byte) error {
	var text string
	if string(raw) == "null" {
		return nil
	}
	if len(raw) > 64 || json.Unmarshal(raw, &text) != nil {
		return jsonwire.Refusal("A time must be an RFC 3339 text.")
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || at.Year() < 1 || at.UTC().Year() > 9999 {
		return jsonwire.Refusal("A time must be an RFC 3339 text such as \"2026-01-02T03:04:05Z\".")
	}
	t.Time = at
	return nil
}

func (t Time) MarshalJSON() ([]byte, error) { return json.Marshal(Stamp(t.Time)) }

// Zone finds a time zone of the tz database. It refuses the names that say
// where the host is.
func Zone(name string) (*time.Location, error) {
	if len(name) > 64 || name == "Local" || name == "localtime" || name == "posixrules" {
		return nil, strconv.ErrRange
	}
	return time.LoadLocation(name)
}

// Stamp writes a time as protobuf JSON does, with 0, 3 or 6 decimals.
func Stamp(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	switch {
	case t.Nanosecond() == 0:
		return t.Format("2006-01-02T15:04:05Z")
	case t.Nanosecond()%int(time.Millisecond) == 0:
		return t.Format("2006-01-02T15:04:05.000Z")
	}
	return t.Format("2006-01-02T15:04:05.000000Z")
}

// Bytes is a bytes field, which protobuf JSON reads from both alphabets of
// base64, with and without padding.
type Bytes []byte

func (b *Bytes) UnmarshalJSON(raw []byte) error {
	var text string
	if string(raw) == "null" {
		return nil
	}
	if json.Unmarshal(raw, &text) != nil {
		return jsonwire.Refusal("Bytes must be a base64 text.")
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(text, "=")))
	if err != nil {
		return jsonwire.Refusal("Bytes must be a base64 text.")
	}
	*b = data
	return nil
}

// Enum reads an enum value as its name or its number. names begins with the
// value 0, the unspecified one. A number without a name has an empty text in it.
func Enum(raw json.RawMessage, member string, names []string) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return names[0], nil
	}
	name, known := "", false
	if len(raw) <= 64 {
		if n, err := strconv.Atoi(string(raw)); err == nil && n >= 0 && n < len(names) {
			name, known = names[n], n == 0
		} else if name, err = strconv.Unquote(string(raw)); err == nil {
			known = name == names[0]
		}
	}
	if !known && (name == "" || !slices.Contains(names, name)) {
		return "", Invalid("%s must be one of %s.", member, strings.Join(slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == "" }), ", "))
	}
	return name, nil
}

// Enum reads the query parameter of an enum as its name or its number.
func (q *Request) Enum(parameter string, names []string) (string, error) {
	text := q.Query.Get(parameter)
	if text == "" {
		return names[0], nil
	}
	if text[0] < '0' || text[0] > '9' {
		text = strconv.Quote(text)
	}
	return Enum(json.RawMessage(text), parameter, names)
}

// Texts is a map of texts without repeated keys.
type Texts map[string]string

// maxTexts is more than any map of these APIs may have. The limit of a field is
// that of its service.
const maxTexts = 1000

func (t *Texts) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	open, err := d.Token()
	if err == nil && open == nil {
		return nil // null
	}
	if err != nil || open != json.Delim('{') {
		return jsonwire.Refusal("A map must be an object of texts.")
	}
	*t = Texts{}
	for d.More() {
		if len(*t) == maxTexts {
			return jsonwire.Refusal(fmt.Sprintf("A map must have at most %d entries.", maxTexts))
		}
		// The syntax is correct: the decoder checked it before this call.
		key, _ := d.Token()
		value, _ := d.Token()
		name, _ := key.(string)
		text, ok := value.(string)
		if _, twice := (*t)[name]; !ok || twice {
			return jsonwire.Refusal("A map must be an object of texts without repeated keys.")
		}
		(*t)[name] = text
	}
	return nil
}

// Labels are the labels of a resource.
type Labels map[string]string

const maxLabels = 64

var (
	labelKey   = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]*$`)
	labelValue = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]*$`)
)

func (l *Labels) UnmarshalJSON(raw []byte) error {
	var given Texts
	if err := given.UnmarshalJSON(raw); err != nil {
		return err
	}
	if len(given) > maxLabels {
		return jsonwire.Refusal("A resource has at most 64 labels.")
	}
	for key, value := range given {
		// The length comes first: nothing else looks at a long text.
		if len(key) > 252 || len(value) > 252 || utf8.RuneCountInString(key) > 63 || utf8.RuneCountInString(value) > 63 || !labelKey.MatchString(key) || !labelValue.MatchString(value) {
			return jsonwire.Refusal("A label has at most 63 characters in its key and in its value. They hold lowercase letters, digits, underscores and dashes, and a key begins with a letter.")
		}
	}
	if *l = Labels(given); len(given) == 0 {
		*l = nil
	}
	return nil
}

// Name returns the ID in a resource name projects/{project}/{collection}/{id}
// of this project.
func (c Config) Name(collection, name string) (string, bool) {
	id, ours := strings.CutPrefix(name, "projects/"+c.Project+"/"+collection+"/")
	return id, ours && id != "" && !strings.Contains(id, "/")
}

// maxPaths is more than any resource has fields.
const maxPaths = 32

// Merge writes into target, a pointer to the message type of stored and given,
// the message stored with the fields of given that mask names. fields are the
// ones that can change, in lowerCamelCase.
func Merge(mask string, fields []string, stored, given, target any) error {
	paths := strings.Split(mask, ",")
	if mask == "" || len(paths) > maxPaths {
		return Invalid("updateMask must name the fields to change, at most %d.", maxPaths)
	}
	to, err := members(stored)
	if err != nil {
		return err
	}
	from, err := members(given)
	if err != nil {
		return err
	}
	shape := jsonwire.ShapeOf(reflect.TypeOf(target))
	for _, path := range paths {
		if len(path) > 128 {
			return Invalid("updateMask holds a path that is too long.")
		}
		top, inner, nested := strings.Cut(camel(strings.TrimSpace(path)), ".")
		if !slices.Contains(fields, top) {
			return Invalid("updateMask: %.64s cannot be changed. The fields that can are %s.", path, strings.Join(fields, ", "))
		}
		if !nested {
			move(from, to, top)
			continue
		}
		// One level down is enough for the messages of these APIs.
		if _, known := shape[top][inner]; !known || inner == "" {
			return Invalid("updateMask: %.64s does not name a field.", path)
		}
		source, err := members(from[top])
		if err != nil {
			return err
		}
		_, given := source[inner]
		if _, stored := to[top]; !given && !stored {
			continue // Clearing a field makes no empty message around it.
		}
		sink, err := members(to[top])
		if err != nil {
			return err
		}
		move(source, sink, inner)
		if to[top], err = json.Marshal(sink); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(to)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func members(message any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil { // null
		fields = map[string]json.RawMessage{}
	}
	return fields, nil
}

// move sets the field name, or clears it when from does not have it.
func move(from, to map[string]json.RawMessage, name string) {
	if value, given := from[name]; given {
		to[name] = value
	} else {
		delete(to, name)
	}
}

// camel writes the snake_case path of a field mask in lowerCamelCase.
func camel(path string) string {
	parts := strings.Split(path, "_")
	for i, part := range parts[1:] {
		if part != "" {
			parts[i+1] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, "")
}
