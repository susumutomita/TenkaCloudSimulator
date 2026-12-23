package catalog

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func ampTestStore() []ampStored {
	point := func(v float64, ts int64) ampPoint { return ampPoint{ts: ts, bits: math.Float64bits(v)} }
	return []ampStored{
		{labels: []ampLabel{{"__name__", "http_requests"}, {"code", "200"}, {"job", "api"}}, samples: []ampPoint{point(10, 1000), point(12, 60_000)}},
		{labels: []ampLabel{{"__name__", "http_requests"}, {"code", "500"}, {"job", "api"}}, samples: []ampPoint{point(3, 60_000)}},
		{labels: []ampLabel{{"__name__", "http_requests"}, {"code", "200"}, {"job", "web"}}, samples: []ampPoint{point(5, 60_000)}},
		{labels: []ampLabel{{"__name__", "http_requests"}, {"code", "404"}, {"job", "web"}}, samples: []ampPoint{point(7, 60_000), {ts: 61_000, bits: ampStaleBits}}},
		{labels: []ampLabel{{"__name__", "old"}}, samples: []ampPoint{point(1, -300_000)}},
		{labels: []ampLabel{{"__name__", "errors"}, {"code", "500"}, {"job", "api"}}, samples: []ampPoint{point(1, 60_000)}},
	}
}

func ampRender(t *testing.T, query string, at int64) string {
	t.Helper()
	expr, err := ampParse(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	series, err := ampSelect(t.Context(), expr, ampTestStore())
	if err != nil {
		return "error: " + err.Error()
	}
	value, err := ampEval(expr, series, at)
	if err != nil {
		return "error: " + err.Error()
	}
	if value.scalar {
		return ampFormat(value.number)
	}
	ampSortVector(value.vector)
	var parts []string
	for _, s := range value.vector {
		parts = append(parts, ampEncodeLabels(s.labels)+"="+ampFormat(s.value))
	}
	return strings.Join(parts, " ")
}

func TestManagedPrometheusPromQLSubset(t *testing.T) {
	cases := map[string]string{
		`http_requests{job="api"}`:               `{"__name__":"http_requests","code":"200","job":"api"}=12 {"__name__":"http_requests","code":"500","job":"api"}=3`,
		`http_requests{job!="api", code=~"2.."}`: `{"__name__":"http_requests","code":"200","job":"web"}=5`,
		`http_requests{code!~"2..|5.."}`:         ``, // the 404 series ends with a staleness marker
		`{__name__="http_requests", job='web'}`:  `{"__name__":"http_requests","code":"200","job":"web"}=5`,
		`sum(http_requests)`:                     `{}=20`,
		`sum by (job) (http_requests)`:           `{"job":"api"}=15 {"job":"web"}=5`,
		`sum(http_requests) by (job)`:            `{"job":"api"}=15 {"job":"web"}=5`,
		`sum without (code) (http_requests)`:     `{"job":"api"}=15 {"job":"web"}=5`,
		`max by (job) (http_requests)`:           `{"job":"api"}=12 {"job":"web"}=5`,
		`min by (job) (http_requests)`:           `{"job":"api"}=3 {"job":"web"}=5`,
		`avg(http_requests)`:                     `{}=6.666666666666667`,
		`count(http_requests)`:                   `{}=3`,
		`http_requests > 4`:                      `{"__name__":"http_requests","code":"200","job":"api"}=12 {"__name__":"http_requests","code":"200","job":"web"}=5`,
		`4 < http_requests`:                      `{"__name__":"http_requests","code":"200","job":"api"}=12 {"__name__":"http_requests","code":"200","job":"web"}=5`,
		`http_requests{job="api"} >= bool 12`:    `{"code":"200","job":"api"}=1 {"code":"500","job":"api"}=0`,
		`http_requests{job="web"} * 2 - 1`:       `{"code":"200","job":"web"}=9`,
		`-http_requests{job="web"}`:              `{"code":"200","job":"web"}=-5`,
		`http_requests{code="500"} / 0`:          `{"code":"500","job":"api"}=+Inf`,
		`(1 + 2) * 3`:                            `9`,
		`2 == bool 2`:                            `1`,
		`0 / 0`:                                  `NaN`,
		`-Inf`:                                   `-Inf`,
		`1e3 + .5`:                               `1000.5`,
		`old`:                                    ``,
		`http_requests == 99 # comment`:          ``,
		`sum by (job) (http_requests) / 1`:       `{"job":"api"}=15 {"job":"web"}=5`,
		`http_requests{job="api"} - http_requests{job="api"} * 0 > 0`: `error: the simulator does not evaluate operators between two instant vectors`,
		`{code="500"} * 0`: `error: vector cannot contain metrics with the same labelset`,
		`2 > 1`:            `error: comparisons between scalars must use the bool modifier`,
		`sum(1)`:           `error: sum expects an instant vector`,
	}
	for query, want := range cases {
		if got := ampRender(t, query, 61_000); got != want {
			t.Errorf("%s\n got %s\nwant %s", query, got, want)
		}
	}
	// The lookback window is (t-5m, t].
	if got := ampRender(t, `http_requests{code="500"}`, 359_999); got != `{"__name__":"http_requests","code":"500","job":"api"}=3` {
		t.Fatal(got)
	}
	if got := ampRender(t, `http_requests{code="500"}`, 360_000); got != `` {
		t.Fatal(got)
	}
	if got := ampRender(t, `http_requests{code="200",job="api"}`, 59_999); got != `{"__name__":"http_requests","code":"200","job":"api"}=10` {
		t.Fatal(got)
	}
}

func TestManagedPrometheusPromQLRefusals(t *testing.T) {
	refused := map[string]string{
		`rate(up[5m])`:             "functions",
		`up[5m]`:                   "range vectors",
		`up offset 5m`:             "offset",
		`up @ 100`:                 "offset",
		`up and up`:                "set operators",
		`up + on(job) up`:          "vector matching",
		`up ^ 2`:                   "operator",
		`up % 2`:                   "operator",
		`topk(1, up)`:              "topk",
		`"text"`:                   "string",
		`{job=""}`:                 "non-empty matcher",
		`{job=~".*"}`:              "non-empty matcher",
		`up{job=~"("}`:             "regular expression",
		`up{job="a"`:               "unexpected",
		`up{job=a}`:                "unexpected",
		`up{"job"="a"}`:            "unexpected",
		`up{job~"a"}`:              "unexpected",
		`sum by job (up)`:          "unexpected",
		`sum by (job) (up) by (x)`: "one by or without",
		`sum(up, up)`:              "one argument",
		`(up`:                      "unexpected",
		`up)`:                      "unexpected",
		`up "x`:                    "unterminated",
		`up $`:                     "unexpected character",
		`1x`:                       "invalid number",
		``:                         "end of query",
		`by`:                       "unexpected",
		strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70): "nests deeper",
		strings.Repeat("-", 70) + "1":                           "nests deeper",
		strings.Repeat("x", ampMaxQueryBytes+1):                 "byte bound",
		`up{i=~"` + strings.Repeat(".{0,1000}", 450) + `"}`:     "10000 instructions",
		`up{` + strings.Repeat(`i=~".{0,1000}",`, 5) + `}`:      "10000 instructions",
	}
	for query, want := range refused {
		_, err := ampParse(query)
		var f *ampError
		if !errors.As(err, &f) || f.status != 400 || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %v (want %s)", query, err, want)
		}
	}
	for _, ok := range []string{`up{job="a",}`, "up{job=`a`}", `up{job='it\'s'}`, `sum without () (up)`, `+1`, `NaN`, `1e400`,
		`up{i=~".{0,1000}"}`, `up{i=~"` + strings.Repeat("|", ampMaxQueryBytes-20) + `",job="a"}`} {
		if _, err := ampParse(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

// A query may name a label in some 580 matchers: they keep nothing per value,
// and the search over the stored series ends with its context.
func TestManagedPrometheusSeriesSearchIsBounded(t *testing.T) {
	store := make([]ampStored, 1000)
	for i := range store {
		store[i].labels = []ampLabel{{"__name__", "up"}, {"i", strconv.Itoa(i)}}
	}
	expr, err := ampParse(`up{` + strings.Repeat(`i!~"b",`, 580) + `}`)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	series, err := ampSelect(t.Context(), expr, store)
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; err != nil || len(series) != len(store) || used > 4<<20 {
		t.Fatal(len(series), used, err)
	}
	late, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	var refusal *ampError
	if _, err := ampSelect(late, expr, store); !errors.As(err, &refusal) || refusal.status != 503 || refusal.kind != "timeout" {
		t.Fatal(err)
	}
	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, err := ampSelect(gone, expr, store); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestManagedPrometheusAlertReplay(t *testing.T) {
	store := []ampStored{{labels: []ampLabel{{"__name__", "up"}, {"job", "a"}}, samples: []ampPoint{
		{ts: 0, bits: math.Float64bits(0)}, {ts: 60_000, bits: math.Float64bits(0)}, {ts: 120_000, bits: math.Float64bits(1)}, {ts: 180_000, bits: math.Float64bits(0)},
	}}}
	expr, err := ampParse(`up == 0`)
	if err != nil {
		t.Fatal(err)
	}
	rule := ampRule{Alert: "Down", For: 60_000 * 1e6}
	alerts, err := ampEvaluateAlert(t.Context(), expr, rule, store, []int64{0, 60_000})
	if err != nil || len(alerts) != 1 || !alerts[0].firing || alerts[0].activeAt != 0 {
		t.Fatal(alerts, err)
	}
	// The run breaks at 120 s, so the alert restarts as pending at 180 s.
	alerts, err = ampEvaluateAlert(t.Context(), expr, rule, store, []int64{0, 60_000, 120_000, 180_000})
	if err != nil || len(alerts) != 1 || alerts[0].firing || alerts[0].activeAt != 180_000 {
		t.Fatal(alerts, err)
	}
	if _, err := ampEvaluateAlert(t.Context(), &ampNumber{1}, rule, store, []int64{0}); err == nil {
		t.Fatal("a scalar alert expression was accepted")
	}
	// Rule labels may collapse two series into one alert labelset.
	two := append(store, ampStored{labels: []ampLabel{{"__name__", "up"}, {"job", "b"}}, samples: []ampPoint{{ts: 0, bits: math.Float64bits(0)}}})
	if _, err := ampEvaluateAlert(t.Context(), expr, ampRule{Alert: "Down", Labels: map[string]string{"job": "x"}}, two, []int64{0}); err == nil {
		t.Fatal("duplicate alert labelsets were accepted")
	}
}

func TestManagedPrometheusSnappyAndProtobufDecoding(t *testing.T) {
	// "abcd" then copies: copy1 (length 4, offset 4), copy2 (length 8,
	// offset 4), copy4 (length 2, offset 1), and a 61-byte literal (tag 60).
	long := strings.Repeat("z", 61)
	block := []byte{4 + 4 + 8 + 2 + 61, 3 << 2, 'a', 'b', 'c', 'd', 0<<5 | 0<<2 | 1, 4, 7<<2 | 2, 4, 0, 1<<2 | 3, 1, 0, 0, 0, 60 << 2, 60}
	block = append(block, long...)
	got, err := ampSnappy(block)
	if err != nil || string(got) != "abcdabcdabcdabcddd"+long {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range [][]byte{
		{},                         // no length
		{4, 3 << 2, 'a'},           // truncated literal
		{4, 60 << 2},               // truncated long literal length
		{4, 1},                     // truncated copy1
		{4, 2, 0},                  // truncated copy2
		{4, 3, 0, 0},               // truncated copy4
		{4, 0, 'a', 1, 5},          // copy offset beyond output
		{2, 0, 'a', 1<<2 | 1, 1},   // copy longer than declared
		{3, 0, 'a'},                // shorter than declared
		{1, 4 << 2, 'a', 'b', 'c'}, // literal longer than declared
	} {
		if _, err := ampSnappy(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	for _, bad := range [][]byte{
		{0x80},                 // unterminated key
		{0},                    // field number 0
		{1 << 3, 0x80},         // unterminated varint
		{1<<3 | 1, 0},          // truncated fixed64
		{1<<3 | 2, 5, 0},       // truncated bytes
		{1<<3 | 5, 0, 0, 0, 0}, // fixed32 is not used by remote write
	} {
		if _, _, _, _, _, err := ampField(bad); err == nil {
			t.Errorf("accepted field %v", bad)
		}
	}
	label := func(fields ...[]byte) []byte { return pbBytes(1, pbBytes(1, bytesJoin(fields...))) }
	for name, bad := range map[string][]byte{
		"varint at top":     {1 << 3, 1},
		"unknown top field": pbBytes(2, nil),
		"bad series field":  pbBytes(1, []byte{5 << 3, 0}),
		"bad label field":   label(pbBytes(3, []byte("x"))),
		"repeated name":     label(pbBytes(1, []byte("a")), pbBytes(1, []byte("b"))),
		"bad sample field":  pbBytes(1, pbBytes(2, []byte{3 << 3, 0})),
		"bad nested series": pbBytes(1, []byte{0x80}),
		"bad nested label":  pbBytes(1, pbBytes(1, []byte{0x80})),
		"bad nested sample": pbBytes(1, pbBytes(2, []byte{0x80})),
		"broken top":        {0x80},
	} {
		if _, err := ampDecodeWrite(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func bytesJoin(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
