package expression

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Values are the JSON kinds nil, bool, int64, float64, string, []any and
// map[string]any. Evaluation shares them, so functions never change one.

func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "a null value"
	case bool:
		return "a boolean"
	case int64:
		return "an integer"
	case float64:
		return "a number"
	case string:
		return "a string"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return "an unsupported value"
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// integer accepts an integer and a whole number.
func integer(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
			return int64(v), true
		}
	}
	return 0, false
}

func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// Encode writes a value as compact JSON after charging its size. Object keys
// are sorted, because values do not keep the order of the source text.
func (b *Budget) Encode(value any) (string, error) {
	if err := b.Measure(value); err != nil {
		return "", err
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", Errorf("The value cannot be written as JSON.")
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// Decode reads JSON text into the package's value kinds.
func (b *Budget) Decode(text string) (any, error) {
	if err := b.Grow(len(text)); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil || decoder.More() {
		return nil, Errorf("The value is not valid JSON.")
	}
	return b.normalize(value, 0)
}

func (b *Budget) normalize(value any, depth int) (any, error) {
	if err := b.Step(1); err != nil {
		return nil, err
	}
	if depth > maxNesting {
		return nil, Errorf("The JSON value nests deeper than %d levels.", maxNesting)
	}
	var err error
	switch v := value.(type) {
	case json.Number:
		return Number(v)
	case []any:
		for i := range v {
			if v[i], err = b.normalize(v[i], depth+1); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for key := range v {
			if v[key], err = b.normalize(v[key], depth+1); err != nil {
				return nil, err
			}
		}
	}
	return value, nil
}

// Number converts a JSON number to int64 when it is one, else to float64.
func Number(n json.Number) (any, error) {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
		return i, nil
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) {
		return nil, Errorf("The JSON value has a number that is out of range.")
	}
	return f, nil
}

// String converts a value to a string as string() does.
func (b *Budget) String(value any) (string, error) {
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case bool:
		if v {
			return "True", nil
		}
		return "False", nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), nil
	}
	return b.Encode(value)
}

// Equal compares two values, charging for what it visits.
func (b *Budget) Equal(x, y any) (bool, error) {
	if err := b.Step(1); err != nil {
		return false, err
	}
	switch a := x.(type) {
	case []any:
		c, ok := y.([]any)
		if !ok || len(a) != len(c) {
			return false, nil
		}
		for i := range a {
			if same, err := b.Equal(a[i], c[i]); !same || err != nil {
				return false, err
			}
		}
		return true, nil
	case map[string]any:
		c, ok := y.(map[string]any)
		if !ok || len(a) != len(c) {
			return false, nil
		}
		for key, value := range a {
			other, ok, err := b.Property(c, key)
			if !ok || err != nil {
				return false, err
			}
			if same, err := b.Equal(value, other); !same || err != nil {
				return false, err
			}
		}
		return true, nil
	case string:
		c, ok := y.(string)
		if !ok || len(a) != len(c) {
			return false, nil
		}
		return a == c, b.Step(len(a) / 256)
	case bool, nil:
		return x == y, nil
	}
	a, okA := toFloat(x)
	c, okC := toFloat(y)
	if i, ok := x.(int64); ok {
		if j, ok := y.(int64); ok {
			return i == j, nil
		}
	}
	return okA && okC && a == c, nil
}

// search calls found for each place where part occurs in text, until found
// returns false. strings.Index compares a long part anew at every place that
// looks alike, for minutes when the texts are chosen for it. This search
// (Knuth, Morris and Pratt) reads each byte once, so its price is known before
// it starts.
func (b *Budget) search(text, part string, overlap bool, found func(at int) bool) error {
	if err := b.Step(1 + (len(text)+len(part))/64); err != nil || part == "" || len(part) > len(text) {
		return err
	}
	// again[i] is how much of part still fits after a mismatch behind part[i].
	again := make([]int32, len(part))
	for i, k := 1, 0; i < len(part); i++ {
		for k > 0 && part[i] != part[k] {
			k = int(again[k-1])
		}
		if part[i] == part[k] {
			k++
		}
		again[i] = int32(k)
	}
	for i, k := 0, 0; i < len(text); i++ {
		for k > 0 && text[i] != part[k] {
			k = int(again[k-1])
		}
		if text[i] == part[k] {
			k++
		}
		if k < len(part) {
			continue
		}
		if !found(i + 1 - k) {
			return nil
		}
		if k = 0; overlap {
			k = int(again[len(part)-1])
		}
	}
	return nil
}

// Contains reports whether part occurs in text.
func (b *Budget) Contains(text, part string) (bool, error) {
	found := part == ""
	err := b.search(text, part, false, func(int) bool { found = true; return false })
	return found, err
}

// compare orders two numbers or two strings.
func (b *Budget) compare(x, y any) (int, error) {
	if a, ok := x.(string); ok {
		if c, ok := y.(string); ok {
			return strings.Compare(a, c), b.Step(min(len(a), len(c)) / 256)
		}
	}
	if a, ok := x.(int64); ok {
		if c, ok := y.(int64); ok {
			switch {
			case a < c:
				return -1, nil
			case a > c:
				return 1, nil
			}
			return 0, nil
		}
	}
	a, okA := toFloat(x)
	c, okC := toFloat(y)
	if !okA || !okC {
		return 0, Errorf("%s cannot be compared with %s.", kindOf(x), kindOf(y))
	}
	switch {
	case a < c:
		return -1, nil
	case a > c:
		return 1, nil
	}
	return 0, nil
}
