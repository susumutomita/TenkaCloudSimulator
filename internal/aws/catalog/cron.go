package catalog

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	// The binary must know the IANA time zones on a host without them.
	_ "time/tzdata"
)

// cronSchedule is a parsed six-field AWS cron expression:
// cron(minutes hours day-of-month month day-of-week year).
type cronSchedule struct {
	minutes, hours, months, years map[int]bool
	// day matches the one day field that is not "?".
	day func(time.Time) bool
	// special reports that the day field uses L, W or #.
	special bool
}

var (
	cronForm      = regexp.MustCompile(`^cron\(([^\n]+)\)$`)
	cronDigits    = regexp.MustCompile(`^[0-9]+$`)
	cronWeekday   = regexp.MustCompile(`^([0-9]{1,2})W$`)
	cronLastDay   = regexp.MustCompile(`^([1-7]|[A-Za-z]{3})L$`)
	cronNthDay    = regexp.MustCompile(`^([1-7]|[A-Za-z]{3})#([1-5])$`)
	cronMonths    = []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	cronDays      = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
	errCronFields = errors.New("the form is cron(minutes hours day-of-month month day-of-week year)")
)

// cronLastYear is the last year that the year field can name.
const cronLastYear = 2199

// cronField expands one field to the set of values it matches: a comma list of
// *, a, a-b, */n, a/n and a-b/n. names are accepted for the values from low on.
func cronField(text string, low, high int, names []string) (map[int]bool, error) {
	value := func(s string) (int, error) {
		if cronDigits.MatchString(s) {
			return strconv.Atoi(s)
		}
		if i := slices.Index(names, strings.ToUpper(s)); i >= 0 {
			return i + low, nil
		}
		return 0, fmt.Errorf("value %q is not supported", s)
	}
	out := map[int]bool{}
	for _, part := range strings.Split(text, ",") {
		body, tail, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			n, err := strconv.Atoi(tail)
			if !cronDigits.MatchString(tail) || err != nil || n < 1 || n > high-low {
				return nil, fmt.Errorf("step %q is invalid", tail)
			}
			step = n
		}
		first, last := low, high
		if body != "*" {
			from, to, ranged := strings.Cut(body, "-")
			var err error
			if first, err = value(from); err != nil {
				return nil, err
			}
			if ranged {
				if last, err = value(to); err != nil {
					return nil, err
				}
			} else if !stepped {
				last = first
			}
		}
		if first < low || last > high || first > last {
			return nil, fmt.Errorf("range %q is outside %d-%d or reversed", part, low, high)
		}
		for v := first; v <= last; v += step {
			out[v] = true
		}
	}
	return out, nil
}

func parseCron(expression string) (*cronSchedule, error) {
	form := cronForm.FindStringSubmatch(expression)
	if form == nil {
		return nil, errCronFields
	}
	fields := strings.Fields(form[1])
	if len(fields) != 6 {
		return nil, errCronFields
	}
	c := &cronSchedule{}
	for _, field := range []struct {
		name      string
		text      string
		low, high int
		names     []string
		values    *map[int]bool
	}{
		{"minutes", fields[0], 0, 59, nil, &c.minutes}, {"hours", fields[1], 0, 23, nil, &c.hours},
		{"month", fields[3], 1, 12, cronMonths, &c.months}, {"year", fields[5], 1970, cronLastYear, nil, &c.years},
	} {
		values, err := cronField(field.text, field.low, field.high, field.names)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field.name, err)
		}
		*field.values = values
	}
	if (fields[2] == "?") == (fields[4] == "?") {
		return nil, errors.New("exactly one of day-of-month and day-of-week must be ?")
	}
	name, err := "day-of-month", error(nil)
	if fields[4] == "?" {
		c.day, c.special, err = cronMonthDay(fields[2])
	} else {
		name = "day-of-week"
		c.day, c.special, err = cronWeekDay(fields[4])
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return c, nil
}

// cronMonthDay reads the day-of-month field: a list of values, L for the last
// day of the month, or nW for the weekday closest to day n of the same month.
func cronMonthDay(text string) (func(time.Time) bool, bool, error) {
	if text == "L" {
		return func(day time.Time) bool { return day.Day() == lastOfMonth(day) }, true, nil
	}
	if closest := cronWeekday.FindStringSubmatch(text); closest != nil {
		n, _ := strconv.Atoi(closest[1])
		if n < 1 || n > 31 {
			return nil, false, fmt.Errorf("day %d is outside 1-31", n)
		}
		return func(day time.Time) bool {
			last := lastOfMonth(day)
			target := n
			switch day.AddDate(0, 0, n-day.Day()).Weekday() {
			case time.Saturday:
				if target--; target == 0 {
					target = 3
				}
			case time.Sunday:
				if target++; target > last {
					target = last - 2
				}
			}
			return n <= last && day.Day() == target
		}, true, nil
	}
	days, err := cronField(text, 1, 31, nil)
	return func(day time.Time) bool { return days[day.Day()] }, false, err
}

// cronWeekDay reads the day-of-week field, 1 being Sunday: a list of values, L
// for the last day of the week, dL for the last day d of the month, or d#n for
// the n-th day d of the month.
func cronWeekDay(text string) (func(time.Time) bool, bool, error) {
	number := func(day string) (int, error) {
		days, err := cronField(day, 1, 7, cronDays)
		for d := range days {
			return d, err
		}
		return 0, err
	}
	if text == "L" {
		return func(day time.Time) bool { return day.Weekday() == time.Saturday }, true, nil
	}
	if last := cronLastDay.FindStringSubmatch(text); last != nil {
		d, err := number(last[1])
		return func(day time.Time) bool {
			return int(day.Weekday())+1 == d && day.Day()+7 > lastOfMonth(day)
		}, true, err
	}
	if nth := cronNthDay.FindStringSubmatch(text); nth != nil {
		d, err := number(nth[1])
		n, _ := strconv.Atoi(nth[2])
		return func(day time.Time) bool { return int(day.Weekday())+1 == d && (day.Day()+6)/7 == n }, true, err
	}
	days, err := cronField(text, 1, 7, cronDays)
	return func(day time.Time) bool { return days[int(day.Weekday())+1] }, false, err
}

func lastOfMonth(day time.Time) int {
	return time.Date(day.Year(), day.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func (c *cronSchedule) matchesDay(day time.Time) bool {
	return c.years[day.Year()] && c.months[int(day.Month())] && c.day(day)
}

// clock lists the matching minutes of a matching day, as minutes after midnight.
func (c *cronSchedule) clock() []int {
	var out []int
	for minute := range 24 * 60 {
		if c.hours[minute/60] && c.minutes[minute%60] {
			out = append(out, minute)
		}
	}
	return out
}

// next returns the first matching time after a moment. The expression names
// wall clock times of the zone.
func (c *cronSchedule) next(after time.Time, zone *time.Location) (time.Time, bool) {
	local, clock := after.In(zone), c.clock()
	for day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC); day.Year() <= cronLastYear; day = day.AddDate(0, 0, 1) {
		if !c.matchesDay(day) {
			continue
		}
		for _, minute := range clock {
			if at, exists := wallTime(day.Add(time.Duration(minute)*time.Minute), zone); exists && at.After(after) {
				return at, true
			}
		}
	}
	return time.Time{}, false
}

// wallTime returns the moment at which clocks of the zone show the date and
// time that wall holds in UTC. A time that clocks skip in spring does not
// exist; of a time they show twice in autumn it is the second.
func wallTime(wall time.Time, zone *time.Location) (time.Time, bool) {
	var latest time.Time
	for _, near := range []time.Time{wall.Add(-24 * time.Hour), wall.Add(24 * time.Hour)} {
		_, offset := near.In(zone).Zone()
		at := wall.Add(-time.Duration(offset) * time.Second)
		if _, actual := at.In(zone).Zone(); actual == offset && at.After(latest) {
			latest = at
		}
	}
	return latest, !latest.IsZero()
}
