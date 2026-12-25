package transfer

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxPrefixes = 1000 // these are limits of Storage Transfer
	maxPath     = 1024
	minRepeat   = time.Hour
	day         = 24 * time.Hour
)

// gcsData is a GcsData message.
type gcsData struct {
	Bucket string `json:"bucketName"`
	Path   string `json:"path,omitempty"`
}

// conditions is an ObjectConditions message.
type conditions struct {
	MinAge  *rest.Duration `json:"minTimeElapsedSinceLastModification,omitempty"`
	MaxAge  *rest.Duration `json:"maxTimeElapsedSinceLastModification,omitempty"`
	Since   *rest.Time     `json:"lastModifiedSince,omitempty"`
	Before  *rest.Time     `json:"lastModifiedBefore,omitempty"`
	Include []string       `json:"includePrefixes,omitempty"`
	Exclude []string       `json:"excludePrefixes,omitempty"`
}

type overwriteWhen string

func (o *overwriteWhen) UnmarshalJSON(raw []byte) error {
	return readEnum(o, raw, "overwriteWhen", []string{"OVERWRITE_WHEN_UNSPECIFIED", "DIFFERENT", "NEVER", "ALWAYS"})
}

// options is a TransferOptions message.
type options struct {
	Overwrite    bool          `json:"overwriteObjectsAlreadyExistingInSink,omitempty"`
	When         overwriteWhen `json:"overwriteWhen,omitempty"`
	DeleteUnique bool          `json:"deleteObjectsUniqueInSink,omitempty"`
	DeleteSource bool          `json:"deleteObjectsFromSourceAfterTransfer,omitempty"`
}

// spec is a TransferSpec message.
type spec struct {
	Source     *gcsData   `json:"gcsDataSource"`
	Sink       *gcsData   `json:"gcsDataSink"`
	Conditions conditions `json:"objectConditions,omitzero"`
	Options    options    `json:"transferOptions,omitzero"`
}

func (s *spec) check() error {
	if s == nil || s.Source == nil || s.Sink == nil || s.Source.Bucket == "" || s.Sink.Bucket == "" {
		return rest.Invalid("transferSpec must have a gcsDataSource and a gcsDataSink, each with a bucketName.")
	}
	for _, at := range []*gcsData{s.Source, s.Sink} {
		if len(at.Bucket) > 222 || len(at.Path) > maxPath || at.Path != "" && (at.Path[0] == '/' || !strings.HasSuffix(at.Path, "/")) {
			return rest.Invalid("A path must be empty, or have at most %d bytes, end with a slash and not begin with one.", maxPath)
		}
	}
	c, o := &s.Conditions, &s.Options
	switch {
	case *s.Source == *s.Sink:
		return rest.Invalid("The source and the sink must not be the same.")
	case o.DeleteUnique && o.DeleteSource:
		return rest.Invalid("deleteObjectsUniqueInSink and deleteObjectsFromSourceAfterTransfer exclude each other.")
	case o.DeleteUnique && (c.MinAge != nil || c.MaxAge != nil || c.Since != nil || c.Before != nil):
		return rest.Invalid("deleteObjectsUniqueInSink cannot be used with conditions on the time of the last modification.")
	}
	if err := distinct("includePrefixes", c.Include); err != nil {
		return err
	}
	if err := distinct("excludePrefixes", c.Exclude); err != nil {
		return err
	}
	for _, prefix := range c.Exclude {
		if len(c.Include) > 0 && !begins(prefix, c.Include) {
			return rest.Invalid("Each of excludePrefixes must begin with one of includePrefixes.")
		}
	}
	return nil
}

// distinct checks a list of prefixes.
func distinct(member string, prefixes []string) error {
	if len(prefixes) > maxPrefixes {
		return rest.Invalid("%s can have at most %d prefixes.", member, maxPrefixes)
	}
	for _, prefix := range prefixes {
		if prefix == "" || len(prefix) > maxPath || prefix[0] == '/' || strings.ContainsAny(prefix, "\r\n") {
			return rest.Invalid("Each of %s must have 1 to %d bytes without line breaks and must not begin with a slash.", member, maxPath)
		}
	}
	// In the order of texts, what begins with a prefix comes right after it.
	sorted := slices.Sorted(slices.Values(prefixes))
	for i := 1; i < len(sorted); i++ {
		if strings.HasPrefix(sorted[i], sorted[i-1]) {
			return rest.Invalid("No one of %s can begin with another one.", member)
		}
	}
	return nil
}

func begins(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// names reports whether the prefixes select an object, whose name is relative
// to the path of the source or the sink.
func (c *conditions) names(name string) bool {
	return (len(c.Include) == 0 || begins(name, c.Include)) && !begins(name, c.Exclude)
}

// times reports whether an object of this age is selected by an operation that
// began at this time.
func (c *conditions) times(updated, began time.Time) bool {
	age := began.Sub(updated)
	return (c.MinAge == nil || age >= time.Duration(*c.MinAge)) && (c.MaxAge == nil || age < time.Duration(*c.MaxAge)) &&
		(c.Since == nil || !updated.Before(c.Since.Time)) && (c.Before == nil || updated.Before(c.Before.Time))
}

// overwrites reports whether an object replaces one in the sink.
func (o *options) overwrites(same bool) bool {
	switch {
	case o.When == "ALWAYS" || o.When == "" && o.Overwrite:
		return true
	case o.When == "NEVER":
		return false
	}
	return !same
}

type date struct {
	Year  int32 `json:"year"`
	Month int32 `json:"month"`
	Day   int32 `json:"day"`
}

type timeOfDay struct {
	Hours   int32 `json:"hours,omitempty"`
	Minutes int32 `json:"minutes,omitempty"`
	Seconds int32 `json:"seconds,omitempty"`
	Nanos   int32 `json:"nanos,omitempty"`
}

func (d *date) at(t *timeOfDay) time.Time {
	return time.Date(int(d.Year), time.Month(d.Month), int(d.Day), int(t.Hours), int(t.Minutes), int(t.Seconds), int(t.Nanos), time.UTC)
}

// schedule is a Schedule message.
type schedule struct {
	StartDate *date          `json:"scheduleStartDate,omitempty"`
	EndDate   *date          `json:"scheduleEndDate,omitempty"`
	Start     *timeOfDay     `json:"startTimeOfDay,omitempty"`
	End       *timeOfDay     `json:"endTimeOfDay,omitempty"`
	Repeat    *rest.Duration `json:"repeatInterval,omitempty"`
}

func (s *schedule) check() error {
	for _, d := range []*date{s.StartDate, s.EndDate} {
		if d != nil {
			if at := d.at(&timeOfDay{}); d.Year < 1970 || d.Year > 9999 || at.Month() != time.Month(d.Month) || at.Day() != int(d.Day) {
				return rest.Invalid("A date of the schedule must exist and have a year from 1970 to 9999.")
			}
		}
	}
	for _, t := range []*timeOfDay{s.Start, s.End} {
		if t != nil && (t.Hours < 0 || t.Hours > 23 || t.Minutes < 0 || t.Minutes > 59 || t.Seconds < 0 || t.Seconds > 59 || t.Nanos < 0 || t.Nanos >= int32(time.Second)) {
			return rest.Invalid("A time of day of the schedule must be from 00:00:00 to 23:59:59.")
		}
	}
	switch {
	case s.StartDate == nil:
		return rest.Invalid("A schedule must have a scheduleStartDate.")
	case s.EndDate == nil && s.End != nil:
		return rest.Invalid("endTimeOfDay needs a scheduleEndDate.")
	case s.EndDate != nil && s.last().Before(s.first()):
		return rest.Invalid("The schedule must not end before it starts.")
	case s.Repeat != nil && time.Duration(*s.Repeat) < minRepeat:
		return rest.Invalid("repeatInterval must be at least an hour.")
	}
	return nil
}

func (s *schedule) first() time.Time {
	if s.Start == nil {
		return s.StartDate.at(&timeOfDay{})
	}
	return s.StartDate.at(s.Start)
}

func (s *schedule) last() time.Time {
	switch {
	case s.EndDate == nil:
		return time.UnixMicro(math.MaxInt64)
	case s.End == nil:
		return s.EndDate.at(&timeOfDay{Hours: 23, Minutes: 59, Seconds: 59})
	}
	return s.EndDate.at(s.End)
}

// next returns when a transfer is due after now, in microseconds since 1970, or
// 0 if none is. A schedule without a time of day starts at once when it is new.
func (s *schedule) next(now time.Time, isNew bool) int64 {
	if s == nil {
		return 0
	}
	due, every := s.first(), day
	if s.Repeat != nil {
		every = time.Duration(*s.Repeat)
	}
	switch {
	case due.After(now):
	case isNew && s.Start == nil:
		due = now
	case s.EndDate != nil && *s.EndDate == *s.StartDate: // runs only once
		return 0
	default:
		due = due.Add(now.Sub(due) / every * every).Add(every)
	}
	if due.After(s.last()) {
		return 0
	}
	return due.UnixMicro()
}
