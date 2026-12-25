package jsonwire

import (
	"reflect"
	"strings"
	"testing"
)

type inner struct {
	Size  int      `json:"size"`
	Rate  *float64 `json:"rate"`
	Many  []int32  `json:"many"`
	Total Int64    `json:"total"`
	Text  string   `json:"text"`
}

type outer struct {
	Inner inner   `json:"inner"`
	List  []inner `json:"list"`
}

// A number can be a number or a text, with an exponent in both.
func TestNumbers(t *testing.T) {
	decode := func(raw string) (outer, error) {
		var got outer
		return got, ShapeOf(reflect.TypeFor[outer]()).Decode([]byte(raw), "m", "why.", &got)
	}
	got, err := decode(`{ "inner" : {"size": "10" , "rate":"2.5e1","many":[1,"2" , 3e0],"total":"9007199254740993","text":"7"},"list":[{"size":1.0},{"size":null,"rate":-0.5}]}`)
	rate, less := 25.0, -0.5
	want := outer{Inner: inner{Size: 10, Rate: &rate, Many: []int32{1, 2, 3}, Total: 9007199254740993, Text: "7"}, List: []inner{{Size: 1}, {Rate: &less}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
	for value, reason := range map[string]string{
		`"size":""`: "m.list[1].size must be a 64-bit integer.", `"size":" 1"`: "", `"size":"1.5"`: "", `"size":"x"`: "", `"size":true`: "", `"size":{}`: "m.list[1].size must be a number.",
		`"size":"9223372036854775808"`: "", `"size":"\u0031"`: "", `"rate":"NaN"`: "m.list[1].rate must be a number.", `"rate":"1e999"`: "", `"many":[1,"x"]`: "m.list[1].many[1] must be a 64-bit integer.",
		`"many":[[1]]`: "m.list[1].many[0] must not be a list.", `"many":[4294967296]`: "m.list.many has the wrong JSON type.", `"text":7`: "m.list.text has the wrong JSON type.",
		`"size":1,"size":2`: "m.list[1].size appears twice.", `"Size":1`: "m.list[1].Size is not supported: why.",
	} {
		if _, err := decode(`{"list":[{},{` + value + `}]}`); err == nil || !strings.HasPrefix(err.Error(), "m.list") || reason != "" && err.Error() != reason {
			t.Errorf("%s: %v", value, err)
		}
	}
	if _, err := decode(`{"list":[` + strings.Repeat("{},", maxElements) + `{}]}`); err == nil || err.Error() != "m.list has more than 10000 elements." {
		t.Error(err)
	}
}
