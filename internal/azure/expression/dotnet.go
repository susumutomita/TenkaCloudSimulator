package expression

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Both languages format numbers and dates with .NET format strings in the
// invariant culture. This file supports the specifiers their documents use.

const maxPrecision = 30

// grouped writes the digits of a non-negative decimal with thousands commas.
func grouped(digits string) string {
	whole, fraction, _ := strings.Cut(digits, ".")
	var b strings.Builder
	for i, digit := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(digit)
	}
	if fraction != "" {
		b.WriteString("." + fraction)
	}
	return b.String()
}

// FormatNumber applies a standard .NET numeric format such as N2, D4 or X.
func FormatNumber(value any, format string) (string, error) {
	f, ok := toFloat(value)
	if !ok {
		return "", Errorf("a number format needs a number, got %s.", kindOf(value))
	}
	if format == "" {
		format = "G"
	}
	precision := -1
	if len(format) > 1 {
		n, err := strconv.Atoi(format[1:])
		if err != nil || n < 0 || n > maxPrecision {
			return "", Errorf("the number format is not supported.")
		}
		precision = n
	}
	n, whole := value.(int64)
	magnitude := math.Abs(f)
	digits := func(places int, scale float64) string {
		if precision >= 0 {
			places = precision
		}
		if whole && scale == 1 {
			text := strings.TrimPrefix(strconv.FormatInt(n, 10), "-")
			if places > 0 {
				text += "." + strings.Repeat("0", places)
			}
			return text
		}
		return strconv.FormatFloat(magnitude*scale, 'f', places, 64)
	}
	sign := ""
	if f < 0 {
		sign = "-"
	}
	switch format[0] {
	case 'N', 'n':
		return sign + grouped(digits(2, 1)), nil
	case 'F', 'f':
		return sign + digits(2, 1), nil
	case 'P', 'p':
		return sign + grouped(digits(2, 100)) + " %", nil
	case 'C', 'c':
		if sign != "" {
			return "(¤" + grouped(digits(2, 1)) + ")", nil
		}
		return "¤" + grouped(digits(2, 1)), nil
	case 'D', 'd', 'X', 'x':
		if !whole {
			return "", Errorf("the number format needs an integer.")
		}
		text := strings.TrimPrefix(strconv.FormatInt(n, 10), "-")
		if format[0] == 'X' || format[0] == 'x' {
			sign, text = "", strconv.FormatUint(uint64(n), 16)
			if n < 0 && n >= math.MinInt32 {
				text = strconv.FormatUint(uint64(uint32(n)), 16)
			}
			if format[0] == 'X' {
				text = strings.ToUpper(text)
			}
		}
		return sign + strings.Repeat("0", max(precision-len(text), 0)) + text, nil
	case 'G', 'g':
		if whole && precision <= 0 {
			return strconv.FormatInt(n, 10), nil
		}
		if precision == 0 {
			precision = -1
		}
		return strconv.FormatFloat(f, 'g', precision, 64), nil
	}
	return "", Errorf("the number format is not supported.")
}

// standardDates expands the one-letter .NET date formats.
var standardDates = map[string]string{
	"d": "MM/dd/yyyy", "D": "dddd, dd MMMM yyyy", "t": "HH:mm", "T": "HH:mm:ss",
	"f": "dddd, dd MMMM yyyy HH:mm", "F": "dddd, dd MMMM yyyy HH:mm:ss", "g": "MM/dd/yyyy HH:mm", "G": "MM/dd/yyyy HH:mm:ss",
	"M": "MMMM dd", "m": "MMMM dd", "Y": "yyyy MMMM", "y": "yyyy MMMM",
	"o": "yyyy-MM-ddTHH:mm:ss.fffffffK", "O": "yyyy-MM-ddTHH:mm:ss.fffffffK",
	"r": "ddd, dd MMM yyyy HH:mm:ss 'GMT'", "R": "ddd, dd MMM yyyy HH:mm:ss 'GMT'",
	"s": "yyyy-MM-ddTHH:mm:ss", "u": "yyyy-MM-dd HH:mm:ssZ",
}

// FormatDate applies a standard or custom .NET date format.
func FormatDate(t time.Time, format string) (string, error) {
	if len(format) > 128 {
		return "", Errorf("the date format is longer than 128 characters.")
	}
	if len(format) == 1 {
		expanded, ok := standardDates[format]
		if !ok {
			return "", Errorf("the date format is not supported.")
		}
		if format == "u" || format == "r" || format == "R" {
			t = t.UTC()
		}
		format = expanded
	} else if len(format) == 2 && format[0] == '%' {
		format = format[1:]
	}
	var b strings.Builder
	for i := 0; i < len(format); {
		c := format[i]
		run := 1
		for i+run < len(format) && format[i+run] == c {
			run++
		}
		switch c {
		case 'y':
			b.WriteString(padded(yearPart(t.Year(), run), run))
		case 'M':
			b.WriteString(named(t, run, int(t.Month()), "Jan", "January"))
		case 'd':
			b.WriteString(named(t, run, t.Day(), "Mon", "Monday"))
		case 'H':
			b.WriteString(padded(t.Hour(), min(run, 2)))
		case 'h':
			b.WriteString(padded((t.Hour()+11)%12+1, min(run, 2)))
		case 'm':
			b.WriteString(padded(t.Minute(), min(run, 2)))
		case 's':
			b.WriteString(padded(t.Second(), min(run, 2)))
		case 'f', 'F':
			if run > 7 {
				return "", Errorf("the date format has more than seven fraction digits.")
			}
			fraction := padded(t.Nanosecond()/100, 7)[:run]
			if c == 'F' {
				fraction = strings.TrimRight(fraction, "0")
			}
			b.WriteString(fraction)
		case 't':
			b.WriteString(t.Format("PM")[:min(run, 2)])
		case 'K':
			b.WriteString(strings.Repeat(t.Format("Z07:00"), run))
		case 'z':
			b.WriteString(t.Format([]string{"-07", "-07", "-07:00"}[min(run, 3)-1]))
		case '\'', '"':
			end := strings.IndexByte(format[i+1:], c)
			if end < 0 {
				return "", Errorf("the date format has an unterminated quote.")
			}
			b.WriteString(format[i+1 : i+1+end])
			run = end + 2
		case '\\':
			if i+1 < len(format) {
				b.WriteByte(format[i+1])
			}
			run = 2
		default:
			b.WriteString(format[i : i+run])
		}
		i += run
	}
	return b.String(), nil
}

func yearPart(year, run int) int {
	if run <= 2 {
		return year % 100
	}
	return year
}

func padded(n, width int) string {
	text := strconv.Itoa(n)
	return strings.Repeat("0", max(width-len(text), 0)) + text
}

// named writes a month or day as a number, a short name or a full name.
func named(t time.Time, run, n int, short, full string) string {
	switch {
	case run <= 2:
		return padded(n, run)
	case run == 3:
		return t.Format(short)
	}
	return t.Format(full)
}

var dateLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04Z07:00", "2006-01-02T15:04", "2006-01-02", "20060102T150405Z07:00", "20060102T150405", "01/02/2006 15:04:05", "01/02/2006"}

// ParseDate reads a timestamp; one without an offset is UTC.
func ParseDate(text string) (time.Time, error) {
	if len(text) <= 64 {
		for _, layout := range dateLayouts {
			if t, err := time.Parse(layout, text); err == nil {
				return t, nil
			}
		}
	}
	return time.Time{}, Errorf("the value is not a supported date and time.")
}

// composite expands the placeholders of a .NET composite format string.
func composite(b *Budget, format string, args []any) (string, error) {
	var parts []string
	for format != "" {
		at := strings.IndexAny(format, "{}")
		if at < 0 {
			parts = append(parts, format)
			break
		}
		if err := b.Step(1); err != nil {
			return "", err
		}
		parts = append(parts, format[:at])
		if at+1 < len(format) && format[at+1] == format[at] {
			parts, format = append(parts, format[at:at+1]), format[at+2:]
			continue
		}
		end := strings.IndexByte(format, '}')
		if format[at] == '}' || end < at {
			return "", Errorf("the format string has an unbalanced brace.")
		}
		item, specifier, formatted := strings.Cut(format[at+1:end], ":")
		position, alignment, aligned := strings.Cut(item, ",")
		index, err := strconv.Atoi(strings.TrimSpace(position))
		if err != nil || index < 0 || index >= len(args) {
			return "", Errorf("a format item does not name an argument.")
		}
		var text string
		if _, isText := args[index].(string); formatted && !isText {
			text, err = FormatNumber(args[index], specifier)
		} else {
			text, err = b.String(args[index])
		}
		if err != nil {
			return "", err
		}
		if aligned {
			width, err := strconv.Atoi(strings.TrimSpace(alignment))
			if err != nil || width < -1000 || width > 1000 {
				return "", Errorf("a format alignment is not supported.")
			}
			if width < 0 {
				text += strings.Repeat(" ", max(-width-len(text), 0))
			} else {
				text = strings.Repeat(" ", max(width-len(text), 0)) + text
			}
		}
		if err := b.Grow(len(text)); err != nil {
			return "", err
		}
		parts, format = append(parts, text), format[end+1:]
	}
	return joinTexts(b, parts, "")
}

// Duration is an ISO 8601 duration in the fixed units both languages use: a
// year is 365 days and a month 30 days.
func Duration(text string) (time.Duration, error) {
	invalid := Errorf("the value is not an ISO 8601 duration.")
	rest := text
	negative := strings.HasPrefix(rest, "-")
	rest = strings.TrimPrefix(rest, "-")
	if len(rest) > 64 || !strings.HasPrefix(rest, "P") || len(rest) < 3 {
		return 0, invalid
	}
	rest = rest[1:]
	const day = 24 * time.Hour
	units, order := map[byte]time.Duration{'Y': 365 * day, 'M': 30 * day, 'W': 7 * day, 'D': day}, "YMWD"
	total := 0.0
	for rest != "" {
		if rest[0] == 'T' && units['H'] == 0 {
			units, order, rest = map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second}, "HMS", rest[1:]
			if rest == "" {
				return 0, invalid
			}
			continue
		}
		end := strings.IndexFunc(rest, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
		if end <= 0 {
			return 0, invalid
		}
		at := strings.IndexByte(order, rest[end])
		n, err := strconv.ParseFloat(rest[:end], 64)
		if at < 0 || err != nil {
			return 0, invalid
		}
		total += n * float64(units[rest[end]])
		order, rest = order[at+1:], rest[end+1:]
	}
	if total > float64(math.MaxInt64)/2 {
		return 0, Errorf("the duration is too long.")
	}
	if negative {
		total = -total
	}
	return time.Duration(total), nil
}
