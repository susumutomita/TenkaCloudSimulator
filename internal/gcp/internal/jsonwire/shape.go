package jsonwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// Shape names the members that a service reads of a message. A nil Shape is a
// value, which the decoder of the message checks.
type Shape map[string]Shape

// The shapes of numbers. No member has an empty name.
var (
	integer = Shape{"": nil}
	decimal = Shape{"": {}}
)

func (s Shape) number() bool { _, is := s[""]; return is }

// Refusal is the reason, for the caller, why a message is refused.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// ShapeOf returns the shape of a message that is declared as a struct. A type
// with its own decoder is a value, of which only Int64 is checked here, and so
// is a map. A message must not contain itself, except inside such a type.
func ShapeOf(message reflect.Type) Shape {
	for message.Kind() == reflect.Pointer || message.Kind() == reflect.Slice {
		message = message.Elem()
	}
	if message == reflect.TypeFor[Int64]() {
		return integer
	}
	if reflect.PointerTo(message).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return nil
	}
	switch message.Kind() {
	case reflect.Struct:
	case reflect.Int, reflect.Int32, reflect.Int64:
		return integer
	case reflect.Float32, reflect.Float64:
		return decimal
	default:
		return nil
	}
	shape := Shape{}
	for i := range message.NumField() {
		if name, _, _ := strings.Cut(message.Field(i).Tag.Get("json"), ","); name != "" {
			shape[name] = ShapeOf(message.Field(i).Type)
		}
	}
	return shape
}

// Decode reads raw, one JSON object that the caller knows as name, into target.
// It refuses, by its path, the first member that is not in the shape; why
// completes that sentence. The decoder of encoding/json alone would accept a
// repeated member and one in another letter case, and could not name the path.
// It also would refuse a number that is written as a text, which protobuf JSON
// allows.
func (s Shape) Decode(raw []byte, name, why string, target any) error {
	if !ValidUnicode(raw) {
		return Refusal("The " + name + " must be valid UTF-8 JSON.")
	}
	r := reader{Decoder: json.NewDecoder(bytes.NewReader(raw)), raw: raw, why: why}
	r.UseNumber()
	err := r.check(s, &place{member: name})
	if err == nil {
		err = json.Unmarshal(r.plain(), target)
	}
	var wrong *json.UnmarshalTypeError
	var syntax *json.SyntaxError
	switch {
	case errors.As(err, &wrong):
		return Refusal(strings.TrimSuffix(name+"."+wrong.Field, ".") + " has the wrong JSON type.")
	case errors.As(err, &syntax), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return Refusal("The request body must be one JSON object, the " + name + ".")
	}
	return err
}

// maxElements is more than any repeated message of these APIs may have. It ends
// the reading of a body that is full of empty ones.
const maxElements = 10_000

// reader checks a message, and collects its numbers that are written in another
// way than the one that encoding/json reads.
type reader struct {
	*json.Decoder
	raw     []byte
	why     string
	numbers []number
}

type number struct {
	from, to int64 // in the message
	text     string
}

// place is where a value is. Its text is needed only for a refusal.
type place struct {
	in      *place
	member  string
	element int // when member is empty
}

func (p *place) String() string {
	switch {
	case p.in == nil:
		return p.member
	case p.member == "":
		return fmt.Sprintf("%s[%d]", p.in, p.element)
	}
	return p.in.String() + "." + p.member
}

// scalar checks a value of the shape of a number. Protobuf JSON takes a number
// or a text that holds one, and an exponent in both.
func (r *reader) scalar(token json.Token, s Shape, at *place) error {
	if token == nil { // null
		return nil
	}
	text, quote := "", int64(0) // quote is the length of one quotation mark around it
	switch given := token.(type) {
	case json.Number:
		text = string(given)
	case string:
		text, quote = given, 1
	}
	to := r.InputOffset()
	from := to - int64(len(text)) - 2*quote
	isInteger := s[""] == nil
	plain, ok := digits(text, isInteger)
	// A text with escapes is longer in the message, so it does not begin at from.
	if !ok || quote > 0 && r.raw[from] != '"' || string(r.raw[from+quote:to-quote]) != text {
		if isInteger {
			return Refusal(at.String() + " must be a 64-bit integer.")
		}
		return Refusal(at.String() + " must be a number.")
	}
	if quote > 0 || plain != text {
		r.numbers = append(r.numbers, number{from, to, plain})
	}
	return nil
}

// digits returns the number in text as encoding/json reads it.
func digits(text string, isInteger bool) (string, bool) {
	if text == "" || text[0] != '-' && (text[0] < '0' || text[0] > '9') || !json.Valid([]byte(text)) {
		return "", false
	}
	if isInteger {
		if _, err := strconv.ParseInt(text, 10, 64); err == nil {
			return text, true
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || !isInteger {
		return text, err == nil
	}
	// Up to here a float64 holds every integer.
	return strconv.FormatFloat(value, 'f', 0, 64), value == math.Trunc(value) && math.Abs(value) <= 1<<53
}

// plain is the message with its numbers as encoding/json reads them.
func (r *reader) plain() []byte {
	if len(r.numbers) == 0 {
		return r.raw
	}
	out, from := make([]byte, 0, len(r.raw)), int64(0)
	for _, n := range r.numbers {
		out = append(append(out, r.raw[from:n.from]...), n.text...)
		from = n.to
	}
	return append(out, r.raw[from:]...)
}

func (r *reader) check(s Shape, at *place) error {
	if s == nil {
		return r.Decode(new(json.RawMessage))
	}
	token, err := r.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('['):
		if at.member == "" {
			return Refusal(at.String() + " must not be a list.")
		}
		for i := 0; r.More(); i++ {
			if i == maxElements {
				return Refusal(fmt.Sprintf("%s has more than %d elements.", at, maxElements))
			}
			if err := r.check(s, &place{in: at, element: i}); err != nil {
				return err
			}
		}
	case json.Delim('{'):
		if s.number() {
			return Refusal(at.String() + " must be a number.")
		}
		seen := map[string]bool{}
		for r.More() {
			key, err := r.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			child, read := s[name]
			if !read {
				return Refusal(fmt.Sprintf("%s.%.64s is not supported: %s", at, name, r.why))
			}
			if seen[name] {
				return Refusal(at.String() + "." + name + " appears twice.")
			}
			seen[name] = true
			if err := r.check(child, &place{in: at, member: name}); err != nil {
				return err
			}
		}
	default:
		if s.number() {
			return r.scalar(token, s, at)
		}
		return nil // The struct decoder checks the type.
	}
	_, err = r.Token()
	return err
}
