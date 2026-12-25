package kusto

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
)

var errNoJSON = errors.New("the text is no JSON value")

// ParseJSON reads a value of the type dynamic. A whole number of 64 bits is an
// int64 and any other number a float64.
func (b *Budget) ParseJSON(text []byte) (any, error) {
	// Short parts such as {} take much more memory than text.
	if err := b.spend(16 * len(text)); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var value any
	if err := d.Decode(&value); err != nil || len(bytes.TrimLeft(text[d.InputOffset():], " \t\r\n")) > 0 {
		return nil, errNoJSON
	}
	return numbers(value)
}

func numbers(value any) (any, error) {
	var err error
	switch v := value.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsInf(f, 0) {
			return nil, errNoJSON
		}
		return f, nil
	case []any:
		for i := range v {
			if v[i], err = numbers(v[i]); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for name := range v {
			if v[name], err = numbers(v[name]); err != nil {
				return nil, err
			}
		}
	}
	return value, nil
}
