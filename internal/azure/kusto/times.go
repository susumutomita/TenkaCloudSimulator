package kusto

import (
	"slices"
	"strings"
	"time"
)

const (
	errRange = problem("a result is outside of the range of its type")
	errLong  = problem("the query makes a string that is longer than the simulator allows, which is 1 MiB")
)

// periods are the parts of a time, in the order of their length.
var periods = []string{"year", "quarter", "month", "week", "day", "hour", "minute", "second", "millisecond", "microsecond", "nanosecond"}

// ticks are the lengths of the parts that always have one.
var ticks = map[string]Span{"week": 7 * day, "day": day, "hour": 3600 * second, "minute": 60 * second, "second": second,
	"millisecond": second / 1000, "microsecond": 10}

func fromTime(t time.Time) any {
	if t.Year() < 1 || t.Year() > 9999 {
		return nil
	}
	return TimeOf(t)
}

// startOf goes to the start of a day, week, month or year, and on by a number
// of them.
func startOf(period string, t Time, offset int64) any {
	at := t.Time()
	year, month, date := at.Date()
	n := int(min(max(offset, -4_000_000), 4_000_000))
	switch period {
	case "day":
		date += n
	case "week":
		date += 7*n - int(at.Weekday())
	case "month":
		month, date = month+time.Month(n), 1
	case "year":
		year, month, date = year+n, 1, 1
	}
	return fromTime(time.Date(year, month, date, 0, 0, 0, 0, time.UTC))
}

func bound(period string, end bool) function {
	return function{"d?i", Datetime, "=", func(_ *compiler, v []any) (any, error) {
		offset := int64(0)
		if len(v) > 1 {
			offset = v[1].(int64)
		}
		if !end {
			return startOf(period, v[0].(Time), offset), nil
		}
		if next, ok := startOf(period, v[0].(Time), offset+1).(Time); ok {
			return next - 1, nil
		}
		return nil, nil
	}}
}

func timePart(f func(time.Time) int) function {
	return function{"d", Int, "", func(_ *compiler, v []any) (any, error) { return int64(f(v[0].(Time).Time())), nil }}
}

func isoWeek(t time.Time) int { _, week := t.ISOWeek(); return week }

var parts = map[string]func(time.Time) int{
	"year": time.Time.Year, "quarter": func(t time.Time) int { return (int(t.Month()) + 2) / 3 }, "month": func(t time.Time) int { return int(t.Month()) },
	"week_of_year": isoWeek, "day": time.Time.Day, "dayofyear": time.Time.YearDay, "hour": time.Time.Hour, "minute": time.Time.Minute,
	"second": time.Time.Second, "millisecond": func(t time.Time) int { return t.Nanosecond() / 1e6 },
	"microsecond": func(t time.Time) int { return t.Nanosecond() / 1e3 }, "nanosecond": time.Time.Nanosecond,
}

var timeFunctions = map[string]function{
	"now": {"?t", Datetime, "", func(c *compiler, v []any) (any, error) {
		if len(v) == 0 {
			return c.now, nil
		}
		return moved(c.now, v[0].(Span))
	}},
	"ago": {"t", Datetime, "", func(c *compiler, v []any) (any, error) { return moved(c.now, -v[0].(Span)) }},

	"startofday": bound("day", false), "startofweek": bound("week", false), "startofmonth": bound("month", false), "startofyear": bound("year", false),
	"endofday": bound("day", true), "endofweek": bound("week", true), "endofmonth": bound("month", true), "endofyear": bound("year", true),

	"dayofweek": {"d", Timespan, "", func(_ *compiler, v []any) (any, error) {
		return Span(v[0].(Time).Time().Weekday()) * day, nil
	}},
	"dayofmonth": timePart(time.Time.Day), "dayofyear": timePart(time.Time.YearDay), "weekofyear": timePart(isoWeek),
	"hourofday": timePart(time.Time.Hour), "getmonth": timePart(parts["month"]), "getyear": timePart(time.Time.Year),

	"datetime_part": {"Sd", Int, "", func(_ *compiler, v []any) (any, error) {
		part, ok := parts[strings.ToLower(v[0].(string)[:min(20, len(v[0].(string)))])]
		if !ok {
			return nil, problem("datetime_part() does not know the part")
		}
		return int64(part(v[1].(Time).Time())), nil
	}},
	"datetime_add":  {"Sid", Datetime, "", addPeriods},
	"datetime_diff": {"Sdd", Long, "", countPeriods},
	"make_datetime": {"nnn?nnn", Datetime, "", makeTime},
	"format_datetime": {"dS", String, "=", func(c *compiler, v []any) (any, error) {
		return formatTime(v[0].(Time), v[1].(string))
	}},
	"unixtime_seconds_todatetime":      unixTime(second),
	"unixtime_milliseconds_todatetime": unixTime(second / 1000),
	"unixtime_microseconds_todatetime": unixTime(10),
}

func moved(t Time, by Span) (any, error) {
	r, ok := integerResult("+", int64(t), int64(by))
	if !ok || r.(int64) < 0 || Time(r.(int64)) > maxTime {
		return nil, errRange
	}
	return Time(r.(int64)), nil
}

func unixTime(unit Span) function {
	return function{"n", Datetime, "", func(_ *compiler, v []any) (any, error) {
		n, _ := number(v[0])
		if t := n*float64(unit) + float64(epoch*int64(second)); !(t >= 0 && t <= float64(maxTime)) {
			return nil, nil
		}
		if n, ok := v[0].(int64); ok {
			return Time(n*int64(unit) + epoch*int64(second)), nil
		}
		return Time(int64(n*float64(unit)) + epoch*int64(second)), nil
	}}
}

func period(value any) (string, error) {
	text := value.(string)
	name := strings.ToLower(text[:min(20, len(text))])
	if !slices.Contains(periods, name) {
		return "", problem("the period must be one of " + strings.Join(periods, ", "))
	}
	return name, nil
}

func addPeriods(_ *compiler, v []any) (any, error) {
	name, err := period(v[0])
	if err != nil {
		return nil, err
	}
	n, t := v[1].(int64), v[2].(Time)
	months := map[string]int64{"year": 12, "quarter": 3, "month": 1}[name]
	switch {
	case months > 0:
		if n < -120000 || n > 120000 {
			return nil, nil
		}
		at := t.Time()
		// A day that the month does not have becomes its last one.
		first := time.Date(at.Year(), at.Month()+time.Month(n*months), 1, 0, 0, 0, 0, time.UTC)
		last := first.AddDate(0, 1, -1).Day()
		start, ok := fromTime(first).(Time)
		if !ok {
			return nil, nil
		}
		return start + Time(min(at.Day(), last)-1)*Time(day) + t%Time(day), nil
	case name == "nanosecond":
		return moved(t, Span(n/100))
	}
	by, ok := integerResult("*", n, int64(ticks[name]))
	if !ok {
		return nil, errRange
	}
	return moved(t, Span(by.(int64)))
}

// countPeriods counts the starts of periods between two times.
func countPeriods(_ *compiler, v []any) (any, error) {
	name, err := period(v[0])
	if err != nil {
		return nil, err
	}
	at := func(t Time) int64 {
		date := t.Time()
		months := int64(date.Year())*12 + int64(date.Month()) - 1
		switch name {
		case "year":
			return months / 12
		case "quarter":
			return months / 3
		case "month":
			return months
		case "week":
			// The first day of the year 1 was a Monday, and a week starts on Sunday.
			t += Time(day)
		case "nanosecond":
			return int64(t)
		}
		return int64(t) / int64(ticks[name])
	}
	n := at(v[1].(Time)) - at(v[2].(Time))
	if name == "nanosecond" {
		r, ok := integerResult("*", n, 100)
		if !ok {
			return nil, errRange
		}
		return r, nil
	}
	return n, nil
}

func makeTime(_ *compiler, v []any) (any, error) {
	part := [6]float64{}
	for i, value := range v {
		part[i], _ = number(value)
	}
	for i, most := range []float64{9999, 12, 31, 23, 59, 59.9999999} {
		if !(part[i] >= 0 && part[i] <= most) || i < 3 && part[i] < 1 {
			return nil, nil
		}
	}
	date := time.Date(int(part[0]), time.Month(part[1]), int(part[2]), int(part[3]), int(part[4]), 0, 0, time.UTC)
	if date.Day() != int(part[2]) {
		return nil, nil
	}
	return TimeOf(date) + Time(part[5]*float64(second)+0.5), nil
}

// formats are the documented elements of format_datetime. Go has no names for
// all of them.
var formats = map[string]string{"d": "2", "dd": "02", "h": "3", "hh": "03", "HH": "15", "m": "4", "mm": "04", "M": "1", "MM": "01",
	"s": "5", "ss": "05", "yy": "06", "yyyy": "2006", "tt": "PM"}

func formatTime(t Time, format string) (any, error) {
	if len(format) > 200 {
		return nil, problem("the format of format_datetime() has at most 200 characters in the simulator")
	}
	at := t.Time()
	fraction := cast(int64(second)+int64(t)%int64(second), String).(string)[1:]
	var out strings.Builder
	for i := 0; i < len(format); {
		n := i + 1
		for n < len(format) && format[n] == format[i] {
			n++
		}
		part := format[i:n]
		switch layout := formats[part]; {
		case strings.IndexByte(" /-:,._[]", format[i]) >= 0:
			out.WriteString(part)
		case layout != "":
			out.WriteString(at.Format(layout))
		case part == "H":
			out.WriteString(cast(int64(at.Hour()), String).(string))
		case part == "y":
			out.WriteString(cast(int64(at.Year()%100), String).(string))
		case format[i] == 'f' && len(part) <= 7:
			out.WriteString(fraction[:len(part)])
		case format[i] == 'F' && len(part) <= 7:
			out.WriteString(strings.TrimRight(fraction[:len(part)], "0"))
		default:
			return nil, problem("the format of format_datetime() has an element that is not known: " + part[:min(len(part), 8)])
		}
		i = n
	}
	return out.String(), nil
}
