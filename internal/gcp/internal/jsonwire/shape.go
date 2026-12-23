package jsonwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// Shape names the members that a service reads of a message. A nil Shape is a
// value, which the decoder of the message checks.
type Shape map[string]Shape

// integer is the shape of an Int64. No member has an empty name.
var integer = Shape{"": nil}

// Refusal is the reason, for the caller, why a message is refused.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// ShapeOf returns the shape of a message that is declared as a struct. A type
// with its own decoder is a value, of which only Int64 is checked here.
func ShapeOf(message reflect.Type) Shape {
	for message.Kind() == reflect.Pointer || message.Kind() == reflect.Slice {
		message = message.Elem()
	}
	if message == reflect.TypeFor[Int64]() {
		return integer
	}
	if message.Kind() != reflect.Struct || reflect.PointerTo(message).Implements(reflect.TypeFor[json.Unmarshaler]()) {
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
func (s Shape) Decode(raw []byte, name, why string, target any) error {
	if !ValidUnicode(raw) {
		return Refusal("The " + name + " must be valid UTF-8 JSON.")
	}
	err := s.check(json.NewDecoder(bytes.NewReader(raw)), name, why)
	if err == nil {
		err = json.Unmarshal(raw, target)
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

func (s Shape) check(d *json.Decoder, path, why string) error {
	if _, number := s[""]; number || s == nil {
		var value json.RawMessage
		err := d.Decode(&value)
		if err == nil && number && json.Unmarshal(value, new(Int64)) != nil {
			return Refusal(path + " must be a 64-bit integer.")
		}
		return err
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('['):
		if strings.HasSuffix(path, "]") {
			return Refusal(path + " must be an object.")
		}
		for i := 0; d.More(); i++ {
			if err := s.check(d, fmt.Sprintf("%s[%d]", path, i), why); err != nil {
				return err
			}
		}
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			child, read := s[name]
			if !read {
				return Refusal(fmt.Sprintf("%s.%.64s is not supported: %s", path, name, why))
			}
			if seen[name] {
				return Refusal(path + "." + name + " appears twice.")
			}
			seen[name] = true
			if err := child.check(d, path+"."+name, why); err != nil {
				return err
			}
		}
	default:
		return nil // The struct decoder checks the type of a scalar.
	}
	_, err = d.Token()
	return err
}
