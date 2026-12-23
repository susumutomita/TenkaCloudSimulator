// Package profiler stores profiles for the local Google Cloud Profiler v2 API.
package profiler

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	maxContent   = 1 << 20    // compressed bytes of one profile
	maxProfile   = 8 << 20    // the same profile after decompression
	maxBody      = 1536 << 10 // base64 of maxContent and the other members
	maxProfiles  = 1024       // stored profiles and open sessions per project
	maxStored    = 64 << 20   // compressed bytes per project
	maxPage      = 4 << 20    // compressed bytes after which a page ends early
	pageLimit    = 1000       // documented default and maximum of pageSize
	retention    = 30 * 24 * time.Hour
	uploadWindow = time.Hour   // an online session without profile bytes ends then
	sessionGap   = time.Minute // between sessions of one deployment and type
	stampLayout  = "2006-01-02T15:04:05.000000000Z"
)

// sessions holds the duration the service asks an agent for. Heap usage and
// threads are snapshots, every other type covers ten seconds.
// https://docs.cloud.google.com/profiler/docs/concepts-profiling#profile_collection
var sessions = map[string]time.Duration{
	"CPU": 10 * time.Second, "WALL": 10 * time.Second, "HEAP": 0, "THREADS": 0,
	"CONTENTION": 10 * time.Second, "PEAK_HEAP": 10 * time.Second, "HEAP_ALLOC": 10 * time.Second,
}

// Patterns of the Deployment message in the v2 reference.
var (
	projectName  = regexp.MustCompile(`^[a-z][-a-z0-9:.]{4,61}[a-z0-9]$`)
	targetName   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9_.]{0,253}[a-z0-9])?$`)
	labelName    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	durationText = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?s$`)
)

type deployment struct {
	Project string            `json:"projectId"`
	Target  string            `json:"target"`
	Labels  map[string]string `json:"labels,omitempty"`
}

type profile struct {
	Name       string            `json:"name,omitempty"`
	Type       string            `json:"profileType,omitempty"`
	Deployment *deployment       `json:"deployment,omitempty"`
	Duration   string            `json:"duration,omitempty"`
	Content    content           `json:"profileBytes,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Start      string            `json:"startTime,omitempty"`
}

type sessionRequest struct {
	Deployment *deployment `json:"deployment"`
	Types      []string    `json:"profileType"`
}

// content reads both base64 alphabets, padded or not, as the protobuf JSON
// mapping does. It is written with the standard alphabet and padding.
type content []byte

var standardAlphabet = strings.NewReplacer("-", "+", "_", "/")

func (c *content) UnmarshalText(text []byte) (err error) {
	*c, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(standardAlphabet.Replace(string(text)), "="))
	return err
}

type apiError struct {
	code            int
	status, message string
	details         []any
}

func (e *apiError) Error() string { return e.message }
func invalid(message string) error {
	return &apiError{http.StatusBadRequest, "INVALID_ARGUMENT", message, nil}
}
func unsupported() error {
	return &apiError{http.StatusNotImplemented, "UNIMPLEMENTED", "Unsupported local Cloud Profiler method or path.", nil}
}
func denied(permission string) error {
	return &apiError{http.StatusForbidden, "PERMISSION_DENIED", "Permission '" + permission + "' denied on the project (or it may not exist).", nil}
}
func exhausted() error {
	return &apiError{http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "Local profile storage is full.", nil}
}

// aborted is the documented answer when no session is due: the client creates
// the profile again after the delay.
func aborted(delay time.Duration) error {
	return &apiError{http.StatusConflict, "ABORTED", "No profiling session is due for this deployment. Retry after " + wireDuration(delay) + ".",
		[]any{map[string]string{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": wireDuration(delay)}}}
}

func checkLabels(labels map[string]string) error {
	total := 0
	for name, value := range labels {
		total += len(name) + len(value)
		if !labelName.MatchString(name) || len(value) > 512 || total > 1024 {
			return invalid("Label names have 1 to 63 lowercase letters, digits or hyphens. A value has at most 512 bytes, all names and values together 1024.")
		}
	}
	return nil
}

func (d *deployment) check() error {
	if d == nil || !projectName.MatchString(d.Project) || !targetName.MatchString(d.Target) {
		return invalid("The deployment needs a projectId and a target of 1 to 255 lowercase letters, digits, hyphens, underscores or periods.")
	}
	return checkLabels(d.Labels)
}

// key is the identity of a deployment: its project, target and labels.
func (d deployment) key() (string, error) {
	raw, err := json.Marshal(d)
	return string(raw), err
}

func parseDuration(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil || !durationText.MatchString(raw) {
		return 0, invalid("A duration is a number of seconds with at most nine fractional digits, such as 10s.")
	}
	return d, nil
}

// wireDuration writes 0, 3, 6 or 9 fractional digits.
func wireDuration(d time.Duration) string {
	fraction := fmt.Sprintf("%09d", d%time.Second)
	for strings.HasSuffix(fraction, "000") {
		fraction = fraction[:len(fraction)-3]
	}
	if fraction != "" {
		fraction = "." + fraction
	}
	return fmt.Sprintf("%d%ss", d/time.Second, fraction)
}

func decode(raw []byte, target any) error {
	if !jsonwire.ValidUnicode(raw) || jsonwire.Object(raw, target) != nil {
		return invalid("Supply one JSON object with the documented members of this method.")
	}
	return nil
}

func decodeProfile(raw []byte) (profile, error) {
	var p profile
	if err := decode(raw, &p); err != nil {
		return p, err
	}
	if p.Type == "PROFILE_TYPE_UNSPECIFIED" {
		p.Type = ""
	}
	if p.Duration != "" {
		d, err := parseDuration(p.Duration)
		if err != nil {
			return p, err
		}
		p.Duration = wireDuration(d)
	}
	return p, checkLabels(p.Labels)
}

// position is the last profile of a page. The token is only a position in the
// caller's own project, so it carries no authority and survives a restart.
type position struct {
	Project  string
	PageSize int
	Start    string
	Sequence int64
}

func (p position) token() (string, error) {
	raw, err := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func (p *position) resume(token string) error {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	var last position
	if err != nil || jsonwire.Object(raw, &last) != nil || last.Project != p.Project || last.PageSize != p.PageSize || last.Sequence <= 0 {
		return invalid("The page token does not belong to this list request.")
	}
	if _, err := time.Parse(stampLayout, last.Start); err != nil {
		return invalid("The page token does not belong to this list request.")
	}
	*p = last
	return nil
}
