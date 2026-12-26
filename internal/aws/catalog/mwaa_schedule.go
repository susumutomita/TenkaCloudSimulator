package catalog

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The schedules of Amazon MWAA follow the data interval timetables of Apache
// Airflow 2 without catch-up: a run covers an interval and starts when the
// interval has ended, and only the latest ended interval is taken. Every time
// is in UTC.

// mwaaSchedule is the schedule that a DAG file gives, as mwaa_airflow.py reads it.
type mwaaSchedule struct {
	Kind    string  `json:"kind"` // none, once, delta or cron
	Text    string  `json:"text,omitempty"`
	Cron    string  `json:"cron,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
}

// mwaaIntervals are the boundaries between data intervals.
type mwaaIntervals struct {
	cron  *cronSchedule
	delta time.Duration
}

// mwaaCronYears is how far a boundary can lie back: 29 February can be eight
// years apart.
const mwaaCronYears = 9

// mwaaDeltaMax keeps the boundaries around a moment in the range of a time.
const mwaaDeltaMax = 3650 * mwaaDay

// intervals refuses a schedule that the simulator cannot follow. A schedule
// without intervals has none.
func (s mwaaSchedule) intervals() (mwaaIntervals, error) {
	switch s.Kind {
	case "none", "once":
		return mwaaIntervals{}, nil
	case "delta":
		if s.Seconds < 60 || s.Seconds > mwaaDeltaMax.Seconds() {
			return mwaaIntervals{}, errors.New("a schedule needs a timedelta of a minute to 3650 days.")
		}
		return mwaaIntervals{delta: time.Duration(s.Seconds * float64(time.Second))}, nil
	case "cron":
		c, err := mwaaCron(s.Cron)
		return mwaaIntervals{cron: c}, err
	}
	return mwaaIntervals{}, errors.New("its schedule is not known.")
}

// mwaaCron reads the five fields of a cron expression of Airflow. A day
// matches either day field when both are restricted.
func mwaaCron(text string) (*cronSchedule, error) {
	refuse := func(why string) (*cronSchedule, error) {
		return nil, fmt.Errorf("the cron expression %q is not supported: %s.", text, why)
	}
	fields := strings.Fields(text)
	if len(fields) != 5 {
		return refuse("it needs the five fields minute, hour, day of month, month and day of week")
	}
	c := &cronSchedule{}
	var days, weekdays map[int]bool
	for _, field := range []struct {
		text      string
		low, high int
		names     []string
		values    *map[int]bool
	}{{fields[0], 0, 59, nil, &c.minutes}, {fields[1], 0, 23, nil, &c.hours}, {fields[2], 1, 31, nil, &days},
		{fields[3], 1, 12, cronMonths, &c.months}, {fields[4], 0, 7, cronDays, &weekdays}, {"*", 1970, cronLastYear, nil, &c.years}} {
		values, err := cronField(field.text, field.low, field.high, field.names)
		if err != nil {
			return refuse(err.Error())
		}
		*field.values = values
	}
	weekdays[0] = weekdays[0] || weekdays[7]
	either := fields[2] != "*" && fields[4] != "*"
	c.day = func(day time.Time) bool {
		inMonth, inWeek := days[day.Day()], weekdays[int(day.Weekday())]
		return inMonth && inWeek || either && (inMonth || inWeek)
	}
	if _, ever := c.next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); !ever {
		return refuse("no day matches it")
	}
	return c, nil
}

// after is the first boundary after a moment.
func (i mwaaIntervals) after(t time.Time) time.Time {
	if i.cron == nil {
		return t.Add(i.delta)
	}
	at, _ := i.cron.next(t, time.UTC)
	return at
}

// before is the last boundary before a moment.
func (i mwaaIntervals) before(t time.Time) time.Time {
	if i.cron == nil {
		return t.Add(-i.delta)
	}
	clock := i.cron.clock()
	for day := t.Truncate(24 * time.Hour); day.Year() >= t.Year()-mwaaCronYears; day = day.AddDate(0, 0, -1) {
		if !i.cron.matchesDay(day) {
			continue
		}
		for n := len(clock) - 1; n >= 0; n-- {
			if at := day.Add(time.Duration(clock[n]) * time.Minute); at.Before(t) {
				return at
			}
		}
	}
	return time.Time{}
}

// until is the last boundary that is not after a moment, and from the first
// that is not before it. An interval of a time delta can start at any moment.
func (i mwaaIntervals) until(t time.Time) time.Time {
	if i.cron == nil {
		return t
	}
	return i.before(i.after(t))
}

func (i mwaaIntervals) from(t time.Time) time.Time {
	if at := i.until(t); !at.Equal(t) {
		return i.after(t)
	}
	return t
}

// latest starts the interval that ended last. A cron interval that starts right
// now counts as the current one, as in Airflow.
func (i mwaaIntervals) latest(now time.Time) time.Time {
	if i.cron == nil {
		return i.before(now.Truncate(0).Add(-time.Duration(now.UnixNano() % int64(i.delta))))
	}
	last := i.before(now)
	if i.after(last).Equal(now) {
		return last
	}
	return i.before(last)
}

// next is the data interval of the next scheduled run, which starts at to. last
// is the end of the interval before it, or zero.
func (d *mwaaDag) next(last, now time.Time) (from, to time.Time, due bool) {
	switch {
	case d.Schedule.Kind == "none" || d.Start == nil || d.Schedule.Kind == "once" && !last.IsZero():
		return from, to, false
	case d.Schedule.Kind == "once":
		from, to = *d.Start, *d.Start
	default:
		intervals, err := d.Schedule.intervals()
		if err != nil {
			return from, to, false
		}
		from = mwaaLater(intervals.latest(now), intervals.from(*d.Start))
		if !last.IsZero() {
			from = mwaaLater(from, intervals.until(last))
		}
		to = intervals.after(from)
	}
	return from, to, d.End == nil || !from.After(*d.End)
}

// manual is the data interval of a run that a request starts at a moment.
func (d *mwaaDag) manual(at time.Time) (from, to time.Time) {
	if d.Schedule.Kind != "cron" && d.Schedule.Kind != "delta" {
		return at, at
	}
	intervals, err := d.Schedule.intervals()
	if err != nil {
		return at, at
	}
	to = intervals.until(at)
	return intervals.before(to), to
}

func mwaaLater(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
