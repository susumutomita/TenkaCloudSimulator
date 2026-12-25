package eventfilter

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func parse(t *testing.T, text string) map[string]any {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var out map[string]any
	if err := d.Decode(&out); err != nil {
		t.Fatal(text, err)
	}
	return out
}

func TestFilters(t *testing.T) {
	event := parse(t, `{"subject":"/Blobs/A.JPG","type":"Created","counter":5,"data":{"Color":"Red","n":5,"half":2.5,"yes":true,"nothing":null,"list":["a","B",3],"deep":{"er":"X"}}}`)
	data := event["data"]
	delete(event, "data")
	e := New(event, data)
	for _, c := range []struct {
		filter string
		want   bool
	}{
		{`{}`, true},
		{`{"includedEventTypes":["other"]}`, false},
		{`{"includedEventTypes":["other","CREATED"]}`, true},
		{`{"includedEventTypes":["All"]}`, true},
		{`{"subjectBeginsWith":"/blobs/","subjectEndsWith":".jpg"}`, true},
		{`{"subjectBeginsWith":"/blobs/","isSubjectCaseSensitive":true}`, false},
		{`{"subjectBeginsWith":"/Blobs/","isSubjectCaseSensitive":true}`, true},
		{`{"subjectEndsWith":".png"}`, false},
		{`{"advancedFilters":[{"operatorType":"StringIn","key":"data.Color","values":["blue","RED"]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"StringIn","key":"data.color","values":["red"]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"StringNotIn","key":"data.Color","values":["blue","red"]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"StringNotIn","key":"data.none","values":["blue"]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"StringNotContains","key":"data.none","values":["blue"]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"StringBeginsWith","key":"Subject","values":["/x","/b"]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"StringNotEndsWith","key":"subject","values":["jpg"]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"StringContains","key":"data.deep.er","values":["x"]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"NumberIn","key":"data.n","values":[4,5]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"NumberNotIn","key":"data.n","values":[4,5]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"NumberLessThan","key":"data.half","value":2.5}]}`, false},
		{`{"advancedFilters":[{"operatorType":"NumberLessThanOrEquals","key":"data.half","value":2.5}]}`, true},
		{`{"advancedFilters":[{"operatorType":"NumberGreaterThan","key":"data.n","value":4}]}`, true},
		{`{"advancedFilters":[{"operatorType":"NumberGreaterThanOrEquals","key":"data.n","value":6}]}`, false},
		{`{"advancedFilters":[{"operatorType":"NumberInRange","key":"data.n","values":[[0,1],[5,6]]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"NumberNotInRange","key":"data.n","values":[[0,1],[5,6]]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"NumberIn","key":"data.Color","values":[5]}]}`, false},
		{`{"advancedFilters":[{"operatorType":"BoolEquals","key":"data.yes","value":true}]}`, true},
		{`{"advancedFilters":[{"operatorType":"BoolEquals","key":"data.yes","value":false}]}`, false},
		{`{"advancedFilters":[{"operatorType":"IsNullOrUndefined","key":"data.nothing"},{"operatorType":"IsNullOrUndefined","key":"data.none.of"}]}`, true},
		{`{"advancedFilters":[{"operatorType":"IsNotNull","key":"data.nothing"}]}`, false},
		// An attribute that is a number can be compared as text, data cannot.
		{`{"advancedFilters":[{"operatorType":"StringIn","key":"counter","values":["5"]}]}`, true},
		{`{"advancedFilters":[{"operatorType":"StringIn","key":"data.n","values":["5"]}]}`, false},
		// Arrays count only when the filter says so.
		{`{"advancedFilters":[{"operatorType":"StringIn","key":"data.list","values":["b"]}]}`, false},
		{`{"enableAdvancedFilteringOnArrays":true,"advancedFilters":[{"operatorType":"StringIn","key":"data.list","values":["b"]}]}`, true},
		{`{"enableAdvancedFilteringOnArrays":true,"advancedFilters":[{"operatorType":"StringNotIn","key":"data.list","values":["b"]}]}`, false},
		// All filters must select the event.
		{`{"advancedFilters":[{"operatorType":"NumberIn","key":"data.n","values":[5]},{"operatorType":"NumberIn","key":"data.n","values":[4]}]}`, false},
	} {
		f, err := Compile(parse(t, c.filter), false)
		if err != nil {
			t.Fatal(c.filter, err)
		}
		budget := Budget(1000)
		if got, err := f.Match(e, &budget); err != nil || got != c.want {
			t.Errorf("%s: %v %v", c.filter, got, err)
		}
	}
	f, err := Compile(parse(t, `{"filters":[{"operatorType":"StringIn","key":"data.list","values":["b"]}]}`), true)
	if err != nil {
		t.Fatal(err)
	}
	budget := Budget(1000)
	if ok, err := f.Match(e, &budget); !ok || err != nil {
		t.Error("a namespace looks into arrays", err)
	}
	budget = 2
	if _, err := f.Match(e, &budget); !errors.Is(err, ErrTooMuchWork) {
		t.Error(err)
	}
}

func TestLimits(t *testing.T) {
	values := func(n int) string { return `[` + strings.TrimSuffix(strings.Repeat(`"a",`, n), ",") + `]` }
	filters := func(n int, each string) string {
		return `{"advancedFilters":[` + strings.TrimSuffix(strings.Repeat(each+",", n), ",") + `]}`
	}
	null := `{"operatorType":"IsNotNull","key":"subject"}`
	in := func(n int) string { return `{"operatorType":"StringIn","key":"subject","values":` + values(n) + `}` }
	for text, valid := range map[string]bool{
		filters(25, null): true, filters(26, null): false, filters(1, in(25)): true, filters(1, in(26)): false, filters(2, in(13)): false, filters(1, in(0)): false,
		filters(1, `{"operatorType":"StringIn","key":"subject","values":["`+strings.Repeat("a", 513)+`"]}`): false,
		filters(1, `{"operatorType":"StringIn","key":"subject","values":[1]}`):                              false,
		filters(1, `{"operatorType":"StringIn","values":["a"]}`):                                            false,
		filters(1, `{"operatorType":"Like","key":"subject","values":["a"]}`):                                false,
		filters(1, `{"operatorType":"NumberInRange","key":"data.n","values":[[1]]}`):                        false,
		`{"includedEventTypes":[""]}`:                                                                       false, `{"subjectEndsWith":"` + strings.Repeat("a", 513) + `"}`: false,
	} {
		if _, err := Compile(parse(t, text), false); (err == nil) != valid {
			t.Errorf("%.120s: %v", text, err)
		}
	}
}
