// Package errorreporting implements the local project-global Error Reporting API
// and its native Cloud Logging source log. Both are owned by the project actor.
package errorreporting

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	maxWire     = 32 << 10
	maxLogs     = 1024
	maxGroups   = 256
	retention   = 30 * 24 * time.Hour
	stampLayout = "2006-01-02T15:04:05.000000000Z"
)

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
var groupID = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
var timePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

type failure struct {
	code            int
	status, message string
}

func (f *failure) Error() string { return f.message }
func invalid(s string) error     { return &failure{400, "INVALID_ARGUMENT", s} }
func unsupported(s string) error { return &failure{501, "UNIMPLEMENTED", s} }
func forbidden() error {
	return &failure{403, "PERMISSION_DENIED", "This operation requires the configured local project owner."}
}
func absent() error { return &failure{404, "NOT_FOUND", "The requested error group does not exist."} }
func exhausted() error {
	return &failure{429, "RESOURCE_EXHAUSTED", "The local project has reached its Error Reporting storage limit."}
}
func write(w http.ResponseWriter, data any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		var f *failure
		if !errors.As(err, &f) {
			f = &failure{500, "INTERNAL", "The local Error Reporting operation could not be committed."}
		}
		w.WriteHeader(f.code)
		data = map[string]any{"error": map[string]any{"code": f.code, "status": f.status, "message": f.message}}
	}
	_ = json.NewEncoder(w).Encode(data)
}

type serviceContext struct {
	Service string `json:"service"`
	Version string `json:"version,omitempty"`
}
type sourceLocation struct {
	Function string `json:"functionName"`
	File     string `json:"filePath,omitempty"`
	Line     int32  `json:"lineNumber,omitempty"`
}
type eventContext struct {
	Location sourceLocation `json:"reportLocation"`
	User     string         `json:"user,omitempty"`
}
type event struct {
	Time    string         `json:"eventTime"`
	Service serviceContext `json:"serviceContext"`
	Message string         `json:"message"`
	Context eventContext   `json:"context"`
}
type issue struct {
	URL string `json:"url"`
}
type group struct {
	Name   string  `json:"name"`
	ID     string  `json:"groupId"`
	Status string  `json:"resolutionStatus"`
	Issues []issue `json:"trackingIssues,omitempty"`
}

// Exact wire validation rejects repeated fields, nulls and unimplemented
// nested members before the normal struct decoder can normalize them away.
var wireNames = map[string][]string{
	"event": {"eventTime", "serviceContext", "message", "context"}, "serviceContext": {"service", "version"},
	"context": {"reportLocation", "user"}, "reportLocation": {"functionName", "filePath", "lineNumber"},
	"group": {"name", "groupId", "resolutionStatus", "trackingIssues"}, "trackingIssues": {"url"},
	"logs": {"resourceNames", "filter", "orderBy", "pageSize", "pageToken"},
}

func shape(raw json.RawMessage, kind string) error {
	if !json.Valid(raw) || !jsonwire.ValidUnicode(raw) {
		return invalid("Use a valid UTF-8 JSON object.")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	v, _ := d.Token()
	if v != json.Delim('{') {
		return invalid("Expected a JSON object.")
	}
	seen := make(map[string]bool)
	for d.More() {
		token, _ := d.Token()
		name := token.(string)
		if seen[name] || !slices.Contains(wireNames[kind], name) {
			return invalid("Unknown or repeated request field.")
		}
		seen[name] = true
		var child json.RawMessage
		if err := d.Decode(&child); err != nil || bytes.Equal(child, []byte("null")) {
			return invalid("Null or malformed request field.")
		}
		switch name {
		case "serviceContext", "context", "reportLocation":
			if err := shape(child, name); err != nil {
				return err
			}
		case "trackingIssues":
			var list []json.RawMessage
			if json.Unmarshal(child, &list) != nil || len(list) > 5 {
				return invalid("Use up to five tracking issues.")
			}
			for _, i := range list {
				if err := shape(i, name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func scalar(v string, max int, required bool) bool {
	return len(v) <= max && (!required || strings.TrimSpace(v) != "") && strings.IndexFunc(v, unicode.IsControl) < 0
}
func decodeEvent(raw []byte, now time.Time) (event, error) {
	var e event
	if err := shape(raw, "event"); err != nil {
		return e, err
	}
	if json.Unmarshal(raw, &e) != nil || !scalar(e.Message, 8192, true) || !scalar(e.Service.Service, 128, true) || !scalar(e.Service.Version, 128, false) ||
		!scalar(e.Context.Location.Function, 256, true) || !scalar(e.Context.Location.File, 512, false) || e.Context.Location.Line < 0 || !scalar(e.Context.User, 256, false) {
		return event{}, invalid("Supply a single-line message, a service, and an explicit reportLocation with functionName.")
	}
	ts := now
	if e.Time != "" {
		t, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || !timePattern.MatchString(e.Time) || t.UTC().Year() < 1 || t.UTC().Year() > 9999 || t.Before(now.Add(-retention)) || t.After(now.Add(24*time.Hour)) {
			return event{}, invalid("Invalid event timestamp or time outside the local ingestion window.")
		}
		ts = t
	}
	e.Time = ts.UTC().Format(stampLayout)
	return e, nil
}
func (e event) groupingKey() string {
	words := strings.FieldsFunc(e.Message, func(r rune) bool { return !unicode.IsLetter(r) })
	words = words[:min(len(words), 3)]
	key, _ := json.Marshal([]any{e.Context.Location.Function, words})
	sum := sha256.Sum256(key)
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}
func updatedGroup(raw []byte, project, id string) (group, error) {
	var g group
	if err := shape(raw, "group"); err != nil {
		return g, err
	}
	if json.Unmarshal(raw, &g) != nil || g.Name != "projects/"+project+"/groups/"+id || g.ID != "" && g.ID != id {
		return g, invalid("Group name must match the selected resource.")
	}
	if g.Status == "" || g.Status == "RESOLUTION_STATUS_UNSPECIFIED" {
		g.Status = "OPEN"
	}
	if !slices.Contains([]string{"OPEN", "ACKNOWLEDGED", "RESOLVED", "MUTED"}, g.Status) {
		return g, invalid("Unknown resolution status.")
	}
	for _, i := range g.Issues {
		u, err := url.Parse(i.URL)
		if err != nil || !scalar(i.URL, 512, true) || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return g, invalid("Use an HTTP or HTTPS tracking issue URL without credentials.")
		}
	}
	g.ID = id
	return g, nil
}
