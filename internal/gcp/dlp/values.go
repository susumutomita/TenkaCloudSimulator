package dlp

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// value is one cell of a table. At most one member is set.
type value struct {
	Integer   *jsonwire.Int64 `json:"integerValue,omitempty"`
	Float     *float64        `json:"floatValue,omitempty"`
	Text      *string         `json:"stringValue,omitempty"`
	Boolean   *bool           `json:"booleanValue,omitempty"`
	Timestamp *rest.Time      `json:"timestampValue,omitempty"`
	Time      *timeOfDay      `json:"timeValue,omitempty"`
	Date      *date           `json:"dateValue,omitempty"`
	DayOfWeek enum[weekdays]  `json:"dayOfWeekValue,omitempty"`
}

type timeOfDay struct {
	Hours   int32 `json:"hours,omitempty"`
	Minutes int32 `json:"minutes,omitempty"`
	Seconds int32 `json:"seconds,omitempty"`
	Nanos   int32 `json:"nanos,omitempty"`
}

// date is a google.type.Date, in which a part that is 0 is not known.
type date struct {
	Year  int32 `json:"year,omitempty"`
	Month int32 `json:"month,omitempty"`
	Day   int32 `json:"day,omitempty"`
}

func texted(text string) value { return value{Text: &text} }

func (v *value) set() bool { return *v != value{} }

// check refuses a value with two members and one with an impossible date or time.
func (v *value) check(where string) error {
	members := 0
	for _, set := range []bool{v.Integer != nil, v.Float != nil, v.Text != nil, v.Boolean != nil, v.Timestamp != nil, v.Time != nil, v.Date != nil, v.DayOfWeek != ""} {
		if set {
			members++
		}
	}
	if members > 1 {
		return rest.Invalid("%s must have one kind of value.", where)
	}
	if t := v.Time; t != nil && (t.Hours < 0 || t.Hours > 23 || t.Minutes < 0 || t.Minutes > 59 || t.Seconds < 0 || t.Seconds > 59 || t.Nanos < 0 || t.Nanos > 999_999_999) {
		return rest.Invalid("%s.timeValue is not a time of day.", where)
	}
	if d := v.Date; d != nil && (d.Year < 0 || d.Year > 9999 || d.Month < 0 || d.Month > 12 || d.Day < 0 || d.Day > 31 || d.Year > 0 && d.Month > 0 && d.Day > 0 && time.Date(int(d.Year), time.Month(d.Month), int(d.Day), 0, 0, 0, 0, time.UTC).Day() != int(d.Day)) {
		return rest.Invalid("%s.dateValue is not a date.", where)
	}
	return nil
}

// String is the value as the text that is inspected and transformed.
func (v *value) String() string {
	switch {
	case v.Integer != nil:
		return strconv.FormatInt(int64(*v.Integer), 10)
	case v.Float != nil:
		return strconv.FormatFloat(*v.Float, 'f', -1, 64)
	case v.Text != nil:
		return *v.Text
	case v.Boolean != nil:
		return strconv.FormatBool(*v.Boolean)
	case v.Timestamp != nil:
		return rest.Stamp(v.Timestamp.Time)
	case v.Time != nil:
		text := fmt.Sprintf("%02d:%02d:%02d", v.Time.Hours, v.Time.Minutes, v.Time.Seconds)
		if v.Time.Nanos > 0 {
			text += strings.TrimRight(fmt.Sprintf(".%09d", v.Time.Nanos), "0")
		}
		return text
	case v.Date != nil:
		return fmt.Sprintf("%04d-%02d-%02d", v.Date.Year, v.Date.Month, v.Date.Day)
	}
	return string(v.DayOfWeek)
}

// number is the value as a number, when it is one or a text of one.
func (v *value) number() (float64, bool) {
	switch {
	case v.Integer != nil:
		return float64(*v.Integer), true
	case v.Float != nil:
		return *v.Float, true
	case v.Text != nil && len(*v.Text) <= 64:
		n, err := strconv.ParseFloat(strings.TrimSpace(*v.Text), 64)
		return n, err == nil && !math.IsInf(n, 0) && !math.IsNaN(n)
	}
	return 0, false
}

// The forms of dates and times in a text. A date with slashes has the month
// first, as in the examples of Google.
var (
	dateForms  = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02", "2006/1/2", "1/2/2006", "January 2, 2006", "Jan 2, 2006", "2 January 2006", "2 Jan 2006"}
	clockForms = []string{"15:04:05", "15:04"}
)

// moment is the value as a date, with the form to write it again.
func (v *value) moment() (at time.Time, form string, ok bool) {
	switch {
	case v.Timestamp != nil:
		return v.Timestamp.UTC(), "", true
	case v.Date != nil:
		d := v.Date
		return time.Date(int(d.Year), time.Month(d.Month), int(d.Day), 0, 0, 0, 0, time.UTC), "", d.Year > 0 && d.Month > 0 && d.Day > 0
	case v.Text != nil && len(*v.Text) <= 64:
		return parse(*v.Text, dateForms)
	}
	return time.Time{}, "", false
}

func parse(text string, forms []string) (time.Time, string, bool) {
	for _, form := range forms {
		if at, err := time.Parse(form, text); err == nil {
			return at, form, true
		}
	}
	return time.Time{}, "", false
}

// clock is the time of day of a value, since midnight.
func (v *value) clock() (time.Duration, bool) {
	since := func(at time.Time) time.Duration {
		return time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute + time.Duration(at.Second())*time.Second + time.Duration(at.Nanosecond())
	}
	if t := v.Time; t != nil {
		return time.Duration(t.Hours)*time.Hour + time.Duration(t.Minutes)*time.Minute + time.Duration(t.Seconds)*time.Second + time.Duration(t.Nanos), true
	}
	if v.Text != nil && len(*v.Text) <= 64 {
		if at, _, ok := parse(*v.Text, clockForms); ok {
			return since(at), true
		}
	}
	if v.Timestamp != nil {
		return since(v.Timestamp.UTC()), true
	}
	return 0, false
}

// compare orders two values of kinds that the documentation compares: a text
// with all, numbers with texts of numbers, times with texts of times. The
// others have no order.
func compare(a, b *value) (int, bool) {
	both := func(kind func(v *value) bool) bool { return kind(a) || kind(b) }
	switch {
	case !a.set() || !b.set():
		return 0, false
	case a.Integer != nil && b.Integer != nil:
		return cmp.Compare(*a.Integer, *b.Integer), true
	case both(func(v *value) bool { return v.Time != nil }):
		x, ok := a.clock()
		y, too := b.clock()
		return cmp.Compare(x, y), ok && too
	case both(func(v *value) bool { return v.Timestamp != nil || v.Date != nil }):
		x, _, ok := a.moment()
		y, _, too := b.moment()
		return x.Compare(y), ok && too
	case both(func(v *value) bool { return v.Integer != nil || v.Float != nil }):
		x, ok := a.number()
		y, too := b.number()
		return cmp.Compare(x, y), ok && too
	case both(func(v *value) bool { return v.Boolean != nil }):
		return strings.Compare(strings.ToLower(a.String()), strings.ToLower(b.String())), a.logical() && b.logical()
	case a.DayOfWeek != "" && b.DayOfWeek != "":
		return 0, a.DayOfWeek == b.DayOfWeek
	}
	return strings.Compare(a.String(), b.String()), true
}

func (v *value) logical() bool {
	return v.Boolean != nil || v.Text != nil && (strings.EqualFold(*v.Text, "true") || strings.EqualFold(*v.Text, "false"))
}
