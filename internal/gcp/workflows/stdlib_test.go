package workflows

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// More values of the reference of the standard library, and what it refuses.
func TestMoreFunctions(t *testing.T) {
	for expression, want := range map[string]string{
		`text.decode(json.encode(m.b))`: `"[2,3]"`, `json.encode_to_string([1], true)`: `"[\n    1\n]"`, `json.encode_to_string([1], json.decode("{\"prefix\":\"-\",\"indent\":\" \"}"))`: `"[\n- 1\n-]"`,
		`math.abs(-1.5)`: `1.5`, `math.floor(3)`: `3`, `int(7)`: `7`, `len(m)`: `2`, `default(1, 2)`: `1`, `if(null, 1, 2)`: `2`, `text.to_lower("AB")`: `"ab"`,
		`text.decode(text.encode("é", "ISO-8859-1"), "LATIN1")`: `"é"`, `text.decode(text.encode("é"), "US-ASCII")`: "\"\uFFFD\uFFFD\"",
		`base64.encode(text.encode("a"), false)`: `"YQ"`, `text.decode(base64.decode("YQ", false))`: `"a"`, `map.get(m, ["a", "x", "y"])`: `null`,
		`http.default_retry_predicate(json.decode("{\"tags\":[\"ConnectionError\"]}"))`: `true`, `http.default_retry_predicate_non_idempotent(json.decode("{\"code\":502}"))`: `false`,
		`http.default_retry_predicate("x")`: `false`,

		`math.abs(-9223372036854775807 - 1)`: `The integer has no absolute value of 64 bits`, `math.floor(1e300)`: `The number does not fit into an integer of 64 bits`,
		`int("4x")`: `The string is not an integer: "4x"`, `double("x")`: `The string is not a double: "x"`, `text.url_decode("%zz")`: `The text has a % that no two hexadecimal characters follow`,
		`hash.compute_checksum(text.encode("a"), "CRC")`: `The hashing algorithm is not supported: "CRC"`, `time.parse("2024")`: `The time is not one of RFC 3339: "2024"`,
		`time.format(1e15)`: `The time is not in the years 1 to 9999`, `text.encode("a", "EBCDIC")`: `The simulator does not support the charset "EBCDIC". It has UTF-8, US-ASCII and ISO-8859-1`,
	} {
		source := `{"main": {"params": ["m"], "steps": [{"s": {"return": ` + quote(t, "${"+expression+"}") + `}}]}}`
		got, _ := result(t, source, `{"b": [2, 3], "a": {"c": 7}}`)
		if got, _, _ = strings.Cut(got, "\nin step"); got != want {
			t.Errorf("%s: %s, want %s", expression, got, want)
		}
	}
}

// Every function answers arguments of any type with a value or with an error
// that a workflow can catch, also when the run has no computation left.
func TestFunctionsTakeOrRefuseAnyArguments(t *testing.T) {
	of := func(text string) value {
		v, err := decodeJSON([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	samples := []value{nil, true, int64(-1), int64(3), 2.5, "", "a", "UTF-8", "SHA256", "2026-01-02T03:04:05Z", []byte("a"), of(`[]`), of(`["a", 1]`), of(`{"a": {"b": 1}}`)}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for name, f := range functions {
		if f.blocks && name != "sys.log" { // the others need a thread that runs
			continue
		}
		at := make([]int, min(len(f.params), 3))
		for {
			args := make([]value, len(f.params))
			for i, sample := range at {
				args[i] = samples[sample]
			}
			for left := range 4 {
				m := &machine{began: now, now: now, clock: time.Now, work: maxWork}
				if left == 3 {
					m.work = 0
				} else {
					m.work -= left * costNode
				}
				_, err := f.run(&thread{m: m}, slices.Clone(args))
				if r := (*raised)(nil); err != nil && !errors.As(err, &r) {
					t.Fatalf("%s of %v: %v", name, at, err)
				}
			}
			i := slices.IndexFunc(at, func(i int) bool { return i < len(samples)-1 })
			if i < 0 {
				break
			}
			at[i]++
			clear(at[:i])
		}
	}
}
