package appconfig

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// APIVersion is the one version of the protocol that is served.
const APIVersion = "2026-04-01"

// maxName is the limit of Azure for a key, a label, and a name and value of a tag.
const maxName = 256

const errorType = "https://azconfig.io/errors/"

// problem is an answer other than success. Without a Title it has no body, as
// for a missing resource and a condition that does not hold.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail,omitempty"`
	Policy string `json:"policy,omitempty"`
	Status int    `json:"status"`
	// challenge is the header WWW-Authenticate.
	challenge string
}

func (p *problem) Error() string { return p.Title + ": " + p.Detail }

var (
	notFound  = &problem{Status: http.StatusNotFound}
	forbidden = &problem{Status: 403, Type: "about:blank", Title: "Forbidden", Detail: "The store has publicNetworkAccess Disabled. The simulator has no private endpoint, so nothing reaches its key-values."}
	// Azure deletes the access keys of a store that turns them off.
	noKeys = &problem{Status: 401, Type: "about:blank", Title: "Unauthorized", Detail: "The store has disableLocalAuth: a request that is signed with an access key is refused.",
		challenge: `HMAC-SHA256 error="invalid_token" error_description="Invalid Credential", Bearer`}
	unmet     = &problem{Status: http.StatusPreconditionFailed}
	unchanged = &problem{Status: http.StatusNotModified}
	overQuota = &problem{Status: 429, Type: errorType + "too-many-requests", Title: "Resource utilization has surpassed the assigned quota", Policy: "Storage"}
	exists    = &problem{Status: 409, Type: errorType + "already-exists", Title: "The resource already exists."}
)

func locked(key string) error {
	return &problem{Status: 409, Type: errorType + "key-locked", Title: "Modifying key '" + key + "' is not allowed", Name: key,
		Detail: "The key is read-only. To allow modification unlock it first."}
}

func invalid(name, detail string) error {
	return &problem{Status: 400, Type: errorType + "invalid-argument", Title: "Invalid request parameter '" + name + "'", Name: name, Detail: detail}
}

// problemOf turns every other error into a failure of the simulator, without
// its text. A failure of the storage is never "not found".
func problemOf(err error) *problem {
	var p *problem
	switch {
	case errors.As(err, &p):
		return p
	case errors.Is(err, dataplane.ErrTooLarge):
		return &problem{Status: 413, Type: "about:blank", Title: "The request body is too large"}
	}
	return &problem{Status: 500, Type: "about:blank", Title: "Local storage operation failed"}
}

func newETag() string { return rand.Text() }

// text checks a key, a label, or a name or value of a tag.
func text(name, value string) error {
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxName || strings.Contains(value, "\x00") {
		return invalid(name, fmt.Sprintf("%s has at most %d characters, without a null character.", name, maxName))
	}
	return nil
}

func keyName(key string) error {
	if key == "" || key == "." || key == ".." || strings.Contains(key, "%") {
		return invalid("key", "A key is not empty, '.' or '..', and has no '%'.")
	}
	return text("key", key)
}

// labelName reads the label of one key-value. None and "\0" are no label.
func labelName(value string) (string, error) {
	if value == "\x00" {
		return "", nil
	}
	return value, text("label", value)
}

func checkTags(tags map[string]*string) error {
	for name, value := range tags {
		if err := text("tags", name); err != nil {
			return err
		}
		if value != nil {
			if err := text("tags", *value); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxFilter bounds a filter before it is read: five names of 256 characters of
// four bytes, each of which can be escaped.
const maxFilter = 5 * (2*4*maxName + 3)

// pattern is one value of a filter. The wildcard '*' stands at its end, and for
// revisions also at its start.
type pattern struct {
	text         string
	open, prefix bool // a wildcard at the start and at the end
}

type filter []pattern

func (f filter) matches(value string) bool {
	for _, p := range f {
		switch {
		case p.open && p.prefix && strings.Contains(value, p.text), !p.open && p.prefix && strings.HasPrefix(value, p.text),
			p.open && !p.prefix && strings.HasSuffix(value, p.text), value == p.text:
			return true
		}
	}
	return false
}

// single tells whether at most one value can match.
func (f filter) single() bool { return len(f) == 1 && !f[0].open && !f[0].prefix }

// parseFilter reads up to five values with commas between them. A backslash
// takes the special meaning from '*', ',' and itself. The value "\0" is the
// empty name, which only a label can have.
func parseFilter(name, value string, openStart bool) (filter, error) {
	if len(value) > maxFilter {
		return nil, invalid(name, name+" is too long.")
	}
	var out filter
	var word strings.Builder
	p, escaped := pattern{}, false
	bad := func(at int) error { return invalid(name, fmt.Sprintf("%s(%d): Invalid character", name, at+1)) }
	for i := 0; i <= len(value); i++ {
		if i == len(value) || value[i] == ',' && !escaped {
			if escaped {
				return nil, bad(i - 1)
			}
			if p.text = word.String(); p.text == "\x00" && !p.open && !p.prefix {
				p.text = ""
			}
			if err := text(name, p.text); err != nil {
				return nil, err
			}
			if out = append(out, p); len(out) > 5 {
				return nil, invalid(name, name+" has at most 5 values.")
			}
			word.Reset()
			p = pattern{}
			continue
		}
		switch c := value[i]; {
		case p.prefix: // nothing follows the wildcard at the end
			return nil, bad(i)
		case escaped:
			word.WriteByte(c)
			escaped = false
		case c == '\\':
			escaped = true
		case c != '*':
			word.WriteByte(c)
		case word.Len() == 0 && !p.open && openStart && i+1 < len(value) && value[i+1] != ',':
			p.open = true
		default:
			p.prefix = true
		}
	}
	return out, nil
}

// matcher selects key-values by key, label and tags.
type matcher struct {
	key, label filter
	tags       []tagFilter
}

// tagFilter asks for a tag with exactly this value; nil is the null value.
type tagFilter struct {
	name  string
	value *string
}

// newMatcher reads the filters of a request or of a snapshot, whose parameters
// are named with the prefix at. A label of nil is any label.
func newMatcher(at, key string, label *string, tags []string, revisions bool) (*matcher, error) {
	var m matcher
	var err error
	if key == "" {
		key = "*"
	}
	if m.key, err = parseFilter(at+"key", key, revisions); err != nil {
		return nil, err
	}
	if label == nil {
		m.label = filter{{prefix: true}}
	} else if m.label, err = parseFilter(at+"label", *label, revisions); err != nil {
		return nil, err
	}
	if len(tags) > 5 {
		return nil, invalid(at+"tags", "There are at most 5 tag filters.")
	}
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		name, value, found := strings.Cut(tag, "=")
		if !found {
			return nil, invalid(at+"tags", "A tag filter is name=value.")
		}
		var words [2]string
		for i, part := range []string{name, value} {
			f, err := parseFilter(at+"tags", part, false)
			if err != nil {
				return nil, err
			}
			if !f.single() {
				return nil, invalid(at+"tags", "A tag filter names one value.")
			}
			words[i] = f[0].text
		}
		want := tagFilter{words[0], &words[1]}
		if value == "\x00" {
			want.value = nil
		}
		m.tags = append(m.tags, want)
	}
	return &m, nil
}

func (m *matcher) matches(kv *keyValue) bool {
	if !m.key.matches(kv.Key) || !m.label.matches(kv.Label) {
		return false
	}
	for _, want := range m.tags {
		have, tagged := kv.Tags[want.name]
		if !tagged || (have == nil) != (want.value == nil) || have != nil && *have != *want.value {
			return false
		}
	}
	return true
}

// condition checks the headers If-Match and If-None-Match against the current
// entity tag, which is "" when there is nothing. The official documentation
// writes the wildcard with quotes, and the official clients without them.
func condition(r *http.Request, etag string) error {
	names := func(header string) (given, matches bool) {
		for _, tag := range strings.Split(strings.Join(r.Header.Values(header), ","), ",") {
			if tag = strings.Trim(strings.TrimSpace(tag), `"`); tag != "" {
				given = true
				matches = matches || etag != "" && (tag == "*" || tag == etag)
			}
		}
		return given, matches
	}
	if given, matches := names("If-Match"); given && !matches {
		return unmet
	}
	if _, matches := names("If-None-Match"); matches {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return unchanged
		}
		return unmet
	}
	return nil
}

// pastTime reads Accept-Datetime. The protocol names the form of an HTTP date;
// the official clients send ISO 8601. A time without a fraction means the end
// of its second, because the times in responses have no fraction.
func pastTime(value string) (int64, error) {
	for _, layout := range []string{http.TimeFormat, time.RFC3339, "2006-01-02 15:04:05Z07:00", "2006-01-02T15:04:05", time.DateTime} {
		if at, err := time.Parse(layout, value); err == nil && at.UnixMilli() > 0 {
			if at.Nanosecond() == 0 {
				at = at.Add(time.Second - time.Millisecond)
			}
			return at.UnixMilli(), nil
		}
	}
	return 0, invalid("Accept-Datetime", "The time must be an HTTP date or ISO 8601.")
}
