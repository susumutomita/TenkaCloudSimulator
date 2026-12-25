package kusto

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Type is a scalar type of the language. The type decimal is not supported.
type Type uint8

const (
	Bool Type = iota + 1
	Datetime
	Dynamic
	GUID
	Int
	Long
	Real
	String
	Timespan
)

var typeNames = [...]string{"", "bool", "datetime", "dynamic", "guid", "int", "long", "real", "string", "timespan"}

func (t Type) String() string { return typeNames[t] }

// TypeOf returns the type that has the name, which can also be the other name
// of a type, such as double for real.
func TypeOf(name string) (Type, bool) {
	if t, ok := raw[name]; ok {
		return t, true
	}
	t := slices.Index(typeNames[1:], name) + 1
	return Type(t), t > 0
}

func (t Type) integer() bool { return t == Int || t == Long }
func (t Type) number() bool  { return t.integer() || t == Real }

// orderable are the types whose values have an order.
func (t Type) orderable() bool { return t != Dynamic }

// A value is nil for null, or a bool, an int64 for int and long, a float64, a
// string, a Time, a Span or an ID. A dynamic value is one of these, a []any or
// a map[string]any. A string is never null.
type (
	Time int64  // in ticks of 100 nanoseconds since the start of the year 1
	Span int64  // in ticks
	ID   string // a GUID in lower case
)

const (
	second  = Span(10_000_000)
	day     = 24 * 3600 * second
	epoch   = 62135596800 // of Unix, in seconds since the start of the year 1
	maxTime = Time(3652059*int64(day) - 1)
)

// TimeOf returns the time of a value of the type datetime.
func TimeOf(t time.Time) Time {
	return Time((t.Unix()+epoch)*int64(second) + int64(t.Nanosecond()/100))
}

// Time returns the point in time in UTC.
func (t Time) Time() time.Time {
	return time.Unix(int64(t)/int64(second)-epoch, int64(t)%int64(second)*100).UTC()
}

// String writes the time as tostring() does. In a JSON result the zeros at the
// end are left out.
func (t Time) String() string { return t.Time().Format("2006-01-02T15:04:05.0000000Z") }

func (s Span) String() string {
	sign, n := "", uint64(s)
	if s < 0 {
		sign, n = "-", -n
	}
	two := func(v uint64) string { return string([]byte{byte('0' + v/10), byte('0' + v%10)}) }
	fraction, seconds := n%uint64(second), n/uint64(second)
	out := two(seconds/3600%24) + ":" + two(seconds/60%60) + ":" + two(seconds%60)
	if days := seconds / 86400; days > 0 {
		out = strconv.FormatUint(days, 10) + "." + out
	}
	if fraction > 0 {
		digits := strconv.FormatUint(uint64(second)+fraction, 10)
		out += "." + digits[1:]
	}
	return sign + out
}

// units are the lengths of time that can stand after a number.
var units = func() map[string]Span {
	out := map[string]Span{}
	for names, length := range map[string]Span{"d day days": day, "h hr hrs hour hours": 3600 * second, "m min minute minutes": 60 * second,
		"s sec second seconds": second, "ms milli millis millisecond milliseconds": second / 1000,
		"micro micros microsecond microseconds": 10, "tick ticks": 1} {
		for _, name := range strings.Fields(names) {
			out[name] = length
		}
	}
	return out
}()

func spanOf(number, unit string) (Span, bool) {
	length, ok := units[unit]
	if !ok || len(number) > 40 {
		return 0, false
	}
	if n, err := strconv.ParseInt(number, 10, 64); err == nil {
		product := n * int64(length)
		return Span(product), product/int64(length) == n
	}
	f, err := strconv.ParseFloat(number, 64)
	return whole[Span](f * float64(length)), err == nil && math.Abs(f*float64(length)) < math.MaxInt64
}

// whole cuts the fraction of a number. The caller knows that it is in range.
func whole[T ~int64](f float64) T {
	if !(math.Abs(f) < math.MaxInt64) {
		return 0
	}
	return T(f)
}

var (
	spanText = regexp.MustCompile(`^(-?)(?:(\d{1,8})\.)?(\d{1,2}):(\d{1,2})(?::(\d{1,2})(?:\.(\d{1,7}))?)?$`)
	unitText = regexp.MustCompile(`^(-?\d{1,18}(?:\.\d{1,18})?) ?([a-z]*)$`)
	guidText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func parseSpan(text string) (Span, bool) {
	if len(text) > 64 {
		return 0, false
	}
	if m := unitText.FindStringSubmatch(text); m != nil {
		if m[2] == "" {
			m[2] = "d"
		}
		return spanOf(m[1], m[2])
	}
	m := spanText.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	part := func(i int) Span { n, _ := strconv.ParseInt("0"+m[i], 10, 64); return Span(n) }
	if part(3) > 23 || part(4) > 59 || part(5) > 59 {
		return 0, false
	}
	fraction, _ := strconv.ParseInt((m[6] + "0000000")[:7], 10, 64)
	span := part(2)*day + (part(3)*3600+part(4)*60+part(5))*second + Span(fraction)
	if m[1] == "-" {
		span = -span
	}
	return span, true
}

// timeLayouts are the documented formats, without the day of the week and
// without the zone GMT.
var timeLayouts = func() []string {
	out := []string{"2006-1-2"}
	for _, date := range []string{"2006-1-2T", "2006-1-2 ", "2 Jan 06 ", "2-Jan-06 "} {
		for _, clock := range []string{"15:04:05Z07:00", "15:04:05", "15:04Z07:00", "15:04"} {
			out = append(out, date+clock)
		}
	}
	return out
}()

func parseTime(text string) (Time, bool) {
	if len(text) > 64 {
		return 0, false
	}
	text = strings.TrimSuffix(text, " GMT")
	if weekday, date, ok := strings.Cut(text, ", "); ok {
		if _, err := time.Parse("Mon", weekday[:min(3, len(weekday))]); err != nil {
			return 0, false
		}
		text = date
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			t = t.UTC()
			return TimeOf(t), t.Year() >= 1 && t.Year() <= 9999
		}
	}
	return 0, false
}

func formatReal(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 0):
		return strings.TrimPrefix(strconv.FormatFloat(f, 'f', -1, 64), "+") + "inity"
	}
	form := byte('g')
	if size := math.Abs(f); size >= 1e-4 && size < 1e15 {
		form = 'f' // 'g' has an exponent from 1e6
	}
	text := strconv.FormatFloat(f, form, -1, 64)
	if !strings.ContainsAny(text, ".e") {
		text += ".0"
	}
	return text
}

func number(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// cast converts a value to another type, as the functions tolong() and so on
// do. The result is null when that is not possible. An array or a property bag
// is written by the function tostring() and not here.
func cast(value any, to Type) any {
	text, isText := value.(string)
	switch to {
	case Dynamic:
		return value
	case String:
		switch v := value.(type) {
		case string:
			return v
		case bool:
			return strconv.FormatBool(v)
		case int64:
			return strconv.FormatInt(v, 10)
		case float64:
			return formatReal(v)
		case Time:
			return v.String()
		case Span:
			return v.String()
		case ID:
			return string(v)
		}
		return ""
	case Bool:
		switch v := value.(type) {
		case bool:
			return v
		case int64, float64:
			f, _ := number(v)
			return f != 0
		case string:
			switch strings.ToLower(v[:min(len(v), 6)]) {
			case "true", "1":
				return true
			case "false", "0":
				return false
			}
		}
	case Int, Long:
		var n int64
		switch v := value.(type) {
		case int64:
			n = v
		case float64:
			if n = whole[int64](v); n == 0 && !(math.Abs(v) < 1) {
				return nil
			}
		case bool:
			if v {
				n = 1
			}
		case Time:
			n = int64(v)
		case Span:
			n = int64(v)
		case string:
			var err error
			if n, err = strconv.ParseInt(v[:min(len(v), 32)], 10, 64); err != nil {
				return nil
			}
		default:
			return nil
		}
		if to == Int && int64(int32(n)) != n {
			return nil
		}
		return n
	case Real:
		if f, ok := number(value); ok {
			return f
		}
		if b, ok := value.(bool); ok {
			f, _ := number(cast(b, Long))
			return f
		}
		if s, ok := value.(Span); ok {
			return float64(s)
		}
		if isText && len(text) <= 400 && !strings.ContainsAny(text, "xX_") {
			if f, err := strconv.ParseFloat(text, 64); err == nil {
				return f
			}
		}
	case Datetime:
		switch v := value.(type) {
		case Time:
			return v
		case int64:
			if v >= 0 && Time(v) <= maxTime {
				return Time(v)
			}
		case string:
			if t, ok := parseTime(v); ok {
				return t
			}
		}
	case Timespan:
		switch v := value.(type) {
		case Span:
			return v
		case int64:
			return Span(v)
		case string:
			if s, ok := parseSpan(v); ok {
				return s
			}
		}
	case GUID:
		if v, ok := value.(ID); ok {
			return v
		}
		if isText && len(text) == 36 && guidText.MatchString(text) {
			return ID(strings.ToLower(text))
		}
	}
	return nil
}

// compare orders two values of one orderable type, which are not null. NaN
// stands before every number.
func compare(a, b any) int {
	order := func(less, more bool) int {
		switch {
		case less:
			return -1
		case more:
			return 1
		}
		return 0
	}
	switch x := a.(type) {
	case int64:
		if y, ok := b.(int64); ok {
			return order(x < y, x > y)
		}
	case string:
		return strings.Compare(x, b.(string))
	case ID:
		return strings.Compare(string(x), string(b.(ID)))
	case Time:
		return order(x < b.(Time), x > b.(Time))
	case Span:
		return order(x < b.(Span), x > b.(Span))
	case bool:
		return order(!x && b.(bool), x && !b.(bool))
	}
	x, _ := number(a)
	y, _ := number(b)
	return order(x < y || math.IsNaN(x) && !math.IsNaN(y), x > y || math.IsNaN(y) && !math.IsNaN(x))
}

const hexDigits = "0123456789abcdef"

// appendText writes a string as JSON. Invalid UTF-8 becomes U+FFFD. One byte can
// become six, so the limit is checked while it writes.
func appendText(out []byte, text string, limit int) ([]byte, error) {
	if len(out)+len(text) > limit {
		return nil, ErrMemory
	}
	out = append(out, '"')
	for i := 0; i < len(text); {
		if len(out) > limit {
			return nil, ErrMemory
		}
		c := text[i]
		if c >= utf8.RuneSelf {
			r, n := utf8.DecodeRuneInString(text[i:])
			out = utf8.AppendRune(out, r)
			i += n
			continue
		}
		switch {
		case c == '"' || c == '\\':
			out = append(out, '\\', c)
		case c == '\n':
			out = append(out, '\\', 'n')
		case c == '\r':
			out = append(out, '\\', 'r')
		case c == '\t':
			out = append(out, '\\', 't')
		case c < 0x20:
			out = append(out, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&15])
		default:
			out = append(out, c)
		}
		i++
	}
	return append(out, '"'), nil
}

// appendValue writes a value as JSON. A value can hold the same part many
// times, so what is written is counted, and limit bounds the length.
func (b *Budget) appendValue(out []byte, value any, limit, depth int) ([]byte, error) {
	switch value.(type) {
	case []any, map[string]any:
		if depth == maxNesting {
			return nil, ErrNested
		}
	}
	start := len(out)
	var err error
	switch v := value.(type) {
	case nil:
		out = append(out, "null"...)
	case bool:
		out = strconv.AppendBool(out, v)
	case int64:
		out = strconv.AppendInt(out, v, 10)
	case float64:
		text := formatReal(v)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			text = `"` + text + `"`
		}
		out = append(out, text...)
	case string:
		if out, err = appendText(out, v, limit); err != nil {
			return nil, err
		}
	case Time:
		out = append(out, v.Time().Format(`"2006-01-02T15:04:05.9999999Z"`)...)
	case Span:
		out = append(append(append(out, '"'), v.String()...), '"')
	case ID:
		out = append(append(append(out, '"'), v...), '"')
	case []any:
		out = append(out, '[')
		for i, item := range v {
			if i > 0 {
				out = append(out, ',')
			}
			if out, err = b.appendValue(out, item, limit, depth+1); err != nil {
				return nil, err
			}
		}
		out = append(out, ']')
	case map[string]any:
		names := make([]string, 0, len(v))
		n := 0
		for name := range v {
			names = append(names, name)
			n += 16 + len(name)
		}
		if err := b.spend(8 * n); err != nil {
			return nil, err
		}
		slices.Sort(names)
		out = append(out, '{')
		for i, name := range names {
			if i > 0 {
				out = append(out, ',')
			}
			if out, err = appendText(out, name, limit); err != nil {
				return nil, err
			}
			out = append(out, ':')
			if out, err = b.appendValue(out, v[name], limit, depth+1); err != nil {
				return nil, err
			}
		}
		out = append(out, '}')
	}
	if len(out) > limit {
		return nil, ErrMemory
	}
	return out, b.spend(8 + len(out) - start)
}
