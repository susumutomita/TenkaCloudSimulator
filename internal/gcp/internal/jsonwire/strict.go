package jsonwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
)

// maxDepth is far above the nesting of every Google API message served here.
const maxDepth = 32

var errObject = errors.New("one JSON object without repeated or unknown members is required")

// Object decodes data as exactly one JSON object into target. It refuses
// unknown and repeated members and trailing values. The standard decoder
// matches member names without regard to case, so two spellings of one name
// are a repetition as well.
func Object(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return errObject
	}
	if err := members(d, json.Delim('{'), 1); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errObject
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil {
		return errObject
	}
	return nil
}

// members reads the rest of an object or array whose opening token was read.
func members(d *json.Decoder, open json.Delim, depth int) error {
	if depth > maxDepth {
		return errObject
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err == nil && open == '{' {
			name, _ := token.(string)
			if name = fold(name); seen[name] {
				return errObject
			}
			seen[name] = true
			token, err = d.Token()
		}
		if err != nil {
			return errObject
		}
		if inner, nested := token.(json.Delim); nested {
			if err := members(d, inner, depth+1); err != nil {
				return err
			}
		}
	}
	if _, err := d.Token(); err != nil {
		return errObject
	}
	return nil
}

// fold gives two names the same text when encoding/json reads them into the
// same member. Lower case alone would miss "ſ", which counts as an "s".
func fold(name string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next // the smallest of the runes that are the same but for case
			}
			r = next
		}
	}, name)
}
