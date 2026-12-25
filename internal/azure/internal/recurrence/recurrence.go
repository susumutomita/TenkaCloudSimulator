// Package recurrence finds the times of the schedules of Azure Automation.
package recurrence

import (
	"fmt"
	"math"
	"strings"
	"time"

	// The binary must know the IANA time zones on a host without them.
	_ "time/tzdata"
)

// Forever is the end of a schedule that does not name one, as Azure shows it.
const Forever = "9999-12-31T23:59:59.999Z"

const (
	maxInterval = 100
	maxDays     = 40 // entries of one list of days
	minMinutes  = 15
)

// Rule is a schedule that was read. A day, a week and a month keep the time of
// the clock in the time zone, while minutes and hours count real time.
type Rule struct {
	Start, End time.Time // in the time zone of the schedule
	frequency  string
	interval   int
	weekDays   map[time.Weekday]bool
	monthDays  []int // -1 is the last day
	nth        []nthDay
}

// nthDay is a day of the week in a month, such as the second Tuesday. The
// occurrence -1 is the last one.
type nthDay struct {
	occurrence int
	day        time.Weekday
}

// Parse reads the properties of a schedule. The error says to the caller what
// is wrong with them.
func Parse(properties map[string]any) (*Rule, error) {
	zone := time.UTC
	if name, _ := properties["timeZone"].(string); name != "" {
		var err error
		// The name "Local" would show the time zone of the host.
		if len(name) > 64 || strings.EqualFold(name, "local") {
			err = fmt.Errorf("unknown time zone")
		} else {
			zone, err = time.LoadLocation(name)
		}
		if err != nil {
			return nil, fmt.Errorf("timeZone '%.64s' is unknown. Use an IANA name such as Asia/Tokyo; the names of Windows are not supported", name)
		}
	}
	r := &Rule{}
	for member, at := range map[string]*time.Time{"startTime": &r.Start, "expiryTime": &r.End} {
		text, _ := properties[member].(string)
		if text == "" && member == "expiryTime" {
			text = Forever
		}
		parsed, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, fmt.Errorf("%s must be a time with its offset, such as 2027-01-31T09:00:00+09:00", member)
		}
		*at = parsed.Truncate(time.Millisecond).In(zone)
	}
	if !r.End.After(r.Start) {
		return nil, fmt.Errorf("expiryTime must be after startTime")
	}
	r.frequency, _ = properties["frequency"].(string)
	given, there := properties["interval"]
	r.interval = whole(given)
	switch r.frequency {
	case "OneTime":
	case "Minute", "Hour", "Day", "Week", "Month":
		if r.interval < 1 || r.interval > maxInterval {
			return nil, fmt.Errorf("interval must be a whole number from 1 to %d for the frequency %s", maxInterval, r.frequency)
		}
		if r.frequency == "Minute" && r.interval < minMinutes {
			return nil, fmt.Errorf("interval must be at least %d for the frequency Minute", minMinutes)
		}
	default:
		return nil, fmt.Errorf("frequency must be OneTime, Minute, Hour, Day, Week or Month")
	}
	if r.frequency == "OneTime" && there && given != nil && r.interval != 1 {
		return nil, fmt.Errorf("interval must be 1 or left out for the frequency OneTime")
	}
	advanced, _ := properties["advancedSchedule"].(map[string]any)
	return r, r.days(advanced)
}

// days reads the days of a week or of a month.
func (r *Rule) days(advanced map[string]any) error {
	lists := map[string][]any{}
	for _, member := range []string{"weekDays", "monthDays", "monthlyOccurrences"} {
		lists[member], _ = advanced[member].([]any)
		frequency := "Month"
		if member == "weekDays" {
			frequency = "Week"
		}
		if len(lists[member]) > 0 && r.frequency != frequency {
			return fmt.Errorf("advancedSchedule.%s is for the frequency %s only", member, frequency)
		}
		if len(lists[member]) > maxDays {
			return fmt.Errorf("advancedSchedule.%s has at most %d entries", member, maxDays)
		}
	}
	for _, one := range lists["weekDays"] {
		day, ok := weekday(one)
		if !ok {
			return fmt.Errorf("advancedSchedule.weekDays has the names of days, such as Monday")
		}
		if r.weekDays == nil {
			r.weekDays = map[time.Weekday]bool{}
		}
		r.weekDays[day] = true
	}
	for _, one := range lists["monthDays"] {
		day := whole(one)
		if day != -1 && (day < 1 || day > 31) {
			return fmt.Errorf("advancedSchedule.monthDays has days from 1 to 31, or -1 for the last day")
		}
		r.monthDays = append(r.monthDays, day)
	}
	for _, one := range lists["monthlyOccurrences"] {
		entry, _ := one.(map[string]any)
		day, ok := weekday(entry["day"])
		occurrence := whole(entry["occurrence"])
		if !ok || occurrence != -1 && (occurrence < 1 || occurrence > 5) {
			return fmt.Errorf("advancedSchedule.monthlyOccurrences has a day such as Monday and an occurrence from 1 to 5, or -1 for the last one")
		}
		r.nth = append(r.nth, nthDay{occurrence, day})
	}
	return nil
}

func weekday(value any) (time.Weekday, bool) {
	name, _ := value.(string)
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(name, day.String()) {
			return day, true
		}
	}
	return 0, false
}

// whole reads a number as JSON gives it. Everything else is 0.
func whole(value any) int {
	switch n := value.(type) {
	case int64:
		if n > math.MinInt32 && n < math.MaxInt32 {
			return int(n)
		}
	case float64:
		if n == math.Trunc(n) && math.Abs(n) < math.MaxInt32 {
			return int(n)
		}
	}
	return 0
}

// maxSteps bounds the search for the next day. Every rule that has one finds it
// in far fewer: the rarest are the 29 February and a fifth day of the week.
const maxSteps = 500

// Next is the first time of the schedule after a time, or the zero time when
// there is none.
func (r *Rule) Next(after time.Time) time.Time {
	next := r.next(after.In(r.Start.Location()))
	if next.After(r.End) {
		return time.Time{}
	}
	return next
}

func (r *Rule) next(after time.Time) time.Time {
	due := func(t time.Time) bool { return t.After(after) && !t.Before(r.Start) }
	if r.frequency == "OneTime" {
		if due(r.Start) {
			return r.Start
		}
		return time.Time{}
	}
	if unit := map[string]time.Duration{"Minute": time.Minute, "Hour": time.Hour}[r.frequency]; unit > 0 {
		if due(r.Start) {
			return r.Start
		}
		step := time.Duration(r.interval) * unit
		return r.Start.Add((after.Sub(r.Start)/step + 1) * step)
	}
	// The count of intervals that have surely gone by.
	length := map[string]time.Duration{"Day": 24 * time.Hour, "Week": 7 * 24 * time.Hour, "Month": 31 * 24 * time.Hour}[r.frequency]
	first := max(0, int(after.Sub(r.Start)/(length*time.Duration(r.interval)))-1)
	for step := first; step < first+maxSteps; step++ {
		for _, day := range r.period(step * r.interval) {
			if due(day) {
				return day
			}
		}
	}
	return time.Time{}
}

// period are the times in the n-th day, week or month from the start, in order.
func (r *Rule) period(n int) []time.Time {
	year, month, day := r.Start.Date()
	hour, minute, second := r.Start.Clock()
	at := func(month time.Month, day int) time.Time {
		return time.Date(year, month, day, hour, minute, second, r.Start.Nanosecond(), r.Start.Location())
	}
	out := []time.Time{}
	switch r.frequency {
	case "Day":
		out = append(out, at(month, day+n))
	case "Week":
		sunday := day - int(r.Start.Weekday()) + 7*n
		for one := time.Sunday; one <= time.Saturday; one++ {
			if r.weekDays[one] || r.weekDays == nil && one == r.Start.Weekday() {
				out = append(out, at(month, sunday+int(one)))
			}
		}
	case "Month":
		month += time.Month(n)
		last := at(month+1, 0).Day()
		for one := 1; one <= last; one++ {
			if r.monthly(one, last, at(month, one).Weekday()) {
				out = append(out, at(month, one))
			}
		}
	}
	return out
}

// monthly reports whether a day of a month with so many days is on the schedule.
// A day that a month does not have is left out in that month.
func (r *Rule) monthly(day, last int, name time.Weekday) bool {
	if r.monthDays == nil && r.nth == nil {
		return day == r.Start.Day()
	}
	for _, one := range r.monthDays {
		if one == day || one == -1 && day == last {
			return true
		}
	}
	for _, one := range r.nth {
		if one.day == name && (one.occurrence == (day+6)/7 || one.occurrence == -1 && day+7 > last) {
			return true
		}
	}
	return false
}
