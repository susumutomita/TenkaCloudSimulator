package bigquery

import (
	"cmp"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// kind is a data type.
type kind uint8

const (
	nullKind kind = iota // the type of the literal NULL
	intKind
	floatKind
	boolKind
	stringKind
	dateKind
	timestampKind
)

// sqlNames are the GoogleSQL names of the types and apiNames those that the
// API returns in a schema.
var sqlNames = [...]string{"NULL", "INT64", "FLOAT64", "BOOL", "STRING", "DATE", "TIMESTAMP"}
var apiNames = [...]string{"INTEGER", "INTEGER", "FLOAT", "BOOLEAN", "STRING", "DATE", "TIMESTAMP"}

// kindOf reads the type of a schema field, which the API accepts by both names.
func kindOf(name string) (kind, bool) {
	for k := intKind; k <= timestampKind; k++ {
		if strings.EqualFold(name, sqlNames[k]) || strings.EqualFold(name, apiNames[k]) {
			return k, true
		}
	}
	return nullKind, false
}

// value is one cell; the zero value is NULL. n holds an integer, the bits of
// a float, 0 or 1, days or microseconds since 1970.
type value struct {
	kind kind
	n    int64
	s    string
}

func intValue(n int64) value     { return value{kind: intKind, n: n} }
func floatValue(f float64) value { return value{kind: floatKind, n: int64(math.Float64bits(f))} }
func stringValue(s string) value { return value{kind: stringKind, s: s} }
func boolValue(b bool) value {
	v := value{kind: boolKind}
	if b {
		v.n = 1
	}
	return v
}

func (v value) float() float64 { return math.Float64frombits(uint64(v.n)) }

// size is the documented logical size of the value.
func (v value) size() int64 {
	switch v.kind {
	case nullKind:
		return 0
	case boolKind:
		return 1
	case stringKind:
		return 2 + int64(len(v.s))
	}
	return 8
}

// compareValues orders two values of one type that are not NULL; NaN is the
// lowest number.
func compareValues(a, b value) int {
	switch a.kind {
	case stringKind:
		return strings.Compare(a.s, b.s)
	case floatKind:
		return cmp.Compare(a.float(), b.float())
	}
	return cmp.Compare(a.n, b.n)
}

const dateLayout = "2006-01-02"

// text writes a value as it is stored; stored reads it back.
func (v value) text() string {
	switch v.kind {
	case floatKind:
		return strconv.FormatFloat(v.float(), 'g', -1, 64)
	case boolKind:
		return strconv.FormatBool(v.n == 1)
	case stringKind:
		return v.s
	case dateKind:
		return time.Unix(v.n*86400, 0).UTC().Format(dateLayout)
	}
	return strconv.FormatInt(v.n, 10)
}

func stored(k kind, text string) (value, error) {
	v := value{kind: k}
	var err error
	switch k {
	case floatKind:
		var f float64
		f, err = strconv.ParseFloat(text, 64)
		v = floatValue(f)
	case boolKind:
		v = boolValue(text == "true")
	case stringKind:
		v.s = text
	case dateKind:
		var day time.Time
		day, err = time.Parse(dateLayout, text)
		v.n = day.Unix() / 86400
	default:
		v.n, err = strconv.ParseInt(text, 10, 64)
	}
	return v, err
}

// wire writes a value as the API returns it in a cell. The default form of a
// TIMESTAMP is a number of seconds in a float, as in BigQuery.
func (v value) wire(int64Timestamp bool) any {
	switch {
	case v.kind == nullKind:
		return nil
	case v.kind == floatKind:
		return floatText(v.float())
	case v.kind == timestampKind && !int64Timestamp:
		return floatText(float64(v.n) / 1e6)
	}
	return v.text()
}

func floatText(f float64) string {
	size := math.Abs(f)
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 0):
		return strings.TrimPrefix(strconv.FormatFloat(f, 'g', -1, 64), "+") + "inity"
	case size != 0 && (size < 1e-3 || size >= 1e7):
		digits, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'E', -1, 64), "E")
		if !strings.Contains(digits, ".") {
			digits += ".0"
		}
		power, _ := strconv.Atoi(exponent)
		return digits + "E" + strconv.Itoa(power)
	}
	text := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(text, ".") {
		text += ".0"
	}
	return text
}

var dateText = regexp.MustCompile(`^([0-9]{4})-([0-9]{1,2})-([0-9]{1,2})$`)
var timestampText = regexp.MustCompile(`^([0-9]{4}-[0-9]{1,2}-[0-9]{1,2})(?:[ Tt]([0-9]{1,2}):([0-9]{1,2}):([0-9]{1,2})(?:\.([0-9]{1,6}))?)?(?: ?(?:[Zz]|UTC)| ?([+-])([0-9]{1,2})(?::([0-9]{1,2}))?)?$`)

// parseDay reads a date from 0001-01-01 to 9999-12-31 as days since 1970.
func parseDay(text string) (int64, bool) {
	parts := dateText.FindStringSubmatch(text)
	if parts == nil {
		return 0, false
	}
	year, _ := strconv.Atoi(parts[1])
	month, _ := strconv.Atoi(parts[2])
	day, _ := strconv.Atoi(parts[3])
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return date.Unix() / 86400, year > 0 && int(date.Month()) == month && date.Day() == day
}

// parseMoment reads a timestamp as microseconds since 1970. The time zone is
// UTC, Z or an offset, and UTC when there is none.
func parseMoment(text string) (int64, bool) {
	parts := timestampText.FindStringSubmatch(text)
	if parts == nil {
		return 0, false
	}
	days, ok := parseDay(parts[1])
	field := func(i, below int) int64 {
		n, _ := strconv.Atoi("0" + parts[i])
		ok = ok && n < below
		return int64(n)
	}
	seconds := days*86400 + field(2, 24)*3600 + field(3, 60)*60 + field(4, 60)
	offset := field(7, 15)*3600 + field(8, 60)*60
	if parts[6] == "+" {
		offset = -offset
	}
	fraction, _ := strconv.ParseInt((parts[5] + "000000")[:6], 10, 64)
	micros := (seconds+offset)*1e6 + fraction
	first, _ := parseDay("0001-01-01")
	last, _ := parseDay("9999-12-31")
	return micros, ok && micros >= first*86400e6 && micros < (last+1)*86400e6
}
