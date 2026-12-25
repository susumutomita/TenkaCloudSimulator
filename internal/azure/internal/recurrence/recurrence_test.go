package recurrence

import (
	"testing"
	"time"
)

// Each schedule names the times that follow its start. "-" says that no more
// follow.
func TestSchedules(t *testing.T) {
	week := func(days ...any) map[string]any { return map[string]any{"weekDays": days} }
	month := func(days ...any) map[string]any { return map[string]any{"monthDays": days} }
	nth := func(day string, occurrence int64) map[string]any {
		return map[string]any{"monthlyOccurrences": []any{map[string]any{"day": day, "occurrence": occurrence}}}
	}
	for name, c := range map[string]struct {
		start, frequency string
		interval         any
		zone, end        string
		advanced         map[string]any
		want             []string
	}{
		"once":              {"2027-01-05T09:00:00Z", "OneTime", nil, "", "", nil, []string{"2027-01-05T09:00:00Z", "-"}},
		"minutes":           {"2027-01-05T09:00:00Z", "Minute", int64(15), "", "2027-01-05T09:20:00Z", nil, []string{"2027-01-05T09:00:00Z", "2027-01-05T09:15:00Z", "-"}},
		"hours over DST":    {"2027-03-14T01:30:00-05:00", "Hour", float64(1), "America/New_York", "", nil, []string{"2027-03-14T01:30:00-05:00", "2027-03-14T03:30:00-04:00"}},
		"days over DST":     {"2027-03-13T09:00:00-05:00", "Day", int64(1), "America/New_York", "", nil, []string{"2027-03-13T09:00:00-05:00", "2027-03-14T09:00:00-04:00"}},
		"week days":         {"2027-01-05T09:00:00Z", "Week", int64(2), "", "", week("Friday", "monday"), []string{"2027-01-08T09:00:00Z", "2027-01-18T09:00:00Z", "2027-01-22T09:00:00Z"}},
		"week":              {"2027-01-05T09:00:00Z", "Week", int64(1), "", "", nil, []string{"2027-01-05T09:00:00Z", "2027-01-12T09:00:00Z"}},
		"month days":        {"2027-01-20T09:00:00Z", "Month", int64(1), "", "", month(int64(31), int64(-1), int64(1)), []string{"2027-01-31T09:00:00Z", "2027-02-01T09:00:00Z", "2027-02-28T09:00:00Z", "2027-03-01T09:00:00Z"}},
		"missing month day": {"2027-01-31T09:00:00Z", "Month", int64(1), "", "", nil, []string{"2027-01-31T09:00:00Z", "2027-03-31T09:00:00Z"}},
		"second Tuesday":    {"2027-01-20T09:00:00Z", "Month", int64(1), "", "", nth("Tuesday", 2), []string{"2027-02-09T09:00:00Z", "2027-03-09T09:00:00Z"}},
		"last Friday":       {"2027-01-20T09:00:00Z", "Month", int64(1), "", "", nth("Friday", -1), []string{"2027-01-29T09:00:00Z", "2027-02-26T09:00:00Z"}},
		"leap day":          {"2027-02-01T09:00:00Z", "Month", int64(12), "", "", month(int64(29)), []string{"2028-02-29T09:00:00Z", "2032-02-29T09:00:00Z"}},
		"never":             {"2027-02-01T09:00:00Z", "Month", int64(12), "", "", month(int64(30)), []string{"-"}},
	} {
		r, err := Parse(map[string]any{"startTime": c.start, "frequency": c.frequency, "interval": c.interval, "timeZone": c.zone, "expiryTime": c.end, "advancedSchedule": c.advanced})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		after := r.Start.Add(-time.Hour)
		for i, want := range c.want {
			got := "-"
			if next := r.Next(after); !next.IsZero() {
				got, after = next.Format(time.RFC3339), next
			}
			if got != want {
				t.Errorf("%s: time %d is %s, not %s", name, i, got, want)
			}
		}
	}
	good := map[string]any{"startTime": "2027-01-05T09:00:00Z", "frequency": "Day", "interval": int64(1)}
	for name, change := range map[string]map[string]any{
		"no start": {"startTime": nil}, "frequency": {"frequency": "Year"}, "no interval": {"interval": nil}, "part of a day": {"interval": 1.5}, "often": {"frequency": "Minute", "interval": int64(14)},
		"rare": {"interval": int64(101)}, "end": {"expiryTime": "2027-01-05T09:00:00Z"}, "zone": {"timeZone": "Tokyo Standard Time"}, "zone of the host": {"timeZone": "Local"}, "file": {"timeZone": "../../etc/passwd"},
		"week days of a day": {"advancedSchedule": week("Monday")}, "day name": {"frequency": "Week", "advancedSchedule": week("Mon")}, "day 0": {"frequency": "Month", "advancedSchedule": month(int64(0))},
		"sixth": {"frequency": "Month", "advancedSchedule": nth("Monday", 6)}, "too many": {"frequency": "Week", "advancedSchedule": week(make([]any, maxDays+1)...)},
	} {
		given := map[string]any{}
		for _, from := range []map[string]any{good, change} {
			for member, value := range from {
				given[member] = value
			}
		}
		if _, err := Parse(given); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
