package logging

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Limits of Cloud Logging for an entry, and the age at which its bucket
// _Default forgets one.
const (
	maxEntry      = 256 << 10 // bytes
	maxLabels     = 64
	maxLabelKey   = 512
	maxLabelValue = 64 << 10
	maxInsertID   = 512 // a local bound
	retention     = 30 * 24 * time.Hour
	maxAhead      = 24 * time.Hour
)

type resource struct {
	Type   string     `json:"type"`
	Labels rest.Texts `json:"labels,omitempty"`
}

// entry is a LogEntry message. Its text in the store is what clients receive.
type entry struct {
	LogName     string          `json:"logName"`
	Resource    *resource       `json:"resource"`
	Timestamp   *rest.Time      `json:"timestamp"`
	Received    *rest.Time      `json:"receiveTimestamp"`
	Severity    severity        `json:"severity,omitempty"`
	InsertID    string          `json:"insertId"`
	TextPayload *string         `json:"textPayload,omitempty"`
	JSONPayload *map[string]any `json:"jsonPayload,omitempty"`
	HTTPRequest *struct {
		RequestMethod  string         `json:"requestMethod,omitempty"`
		RequestURL     string         `json:"requestUrl,omitempty"`
		RequestSize    jsonwire.Int64 `json:"requestSize,omitempty"`
		Status         int32          `json:"status,omitempty"`
		ResponseSize   jsonwire.Int64 `json:"responseSize,omitempty"`
		UserAgent      string         `json:"userAgent,omitempty"`
		RemoteIP       string         `json:"remoteIp,omitempty"`
		ServerIP       string         `json:"serverIp,omitempty"`
		Referer        string         `json:"referer,omitempty"`
		Latency        *rest.Duration `json:"latency,omitempty"`
		CacheLookup    bool           `json:"cacheLookup,omitempty"`
		CacheHit       bool           `json:"cacheHit,omitempty"`
		CacheValidated bool           `json:"cacheValidatedWithOriginServer,omitempty"`
		CacheFillBytes jsonwire.Int64 `json:"cacheFillBytes,omitempty"`
		Protocol       string         `json:"protocol,omitempty"`
	} `json:"httpRequest,omitempty"`
	Labels    rest.Texts `json:"labels,omitempty"`
	Operation *struct {
		ID       string `json:"id,omitempty"`
		Producer string `json:"producer,omitempty"`
		First    bool   `json:"first,omitempty"`
		Last     bool   `json:"last,omitempty"`
	} `json:"operation,omitempty"`
	Trace          string `json:"trace,omitempty"`
	SpanID         string `json:"spanId,omitempty"`
	TraceSampled   bool   `json:"traceSampled,omitempty"`
	SourceLocation *struct {
		File     string         `json:"file,omitempty"`
		Line     jsonwire.Int64 `json:"line,omitempty"`
		Function string         `json:"function,omitempty"`
	} `json:"sourceLocation,omitempty"`
	Split *struct {
		UID         string `json:"uid,omitempty"`
		Index       int32  `json:"index,omitempty"`
		TotalSplits int32  `json:"totalSplits,omitempty"`
	} `json:"split,omitempty"`

	ProtoPayload any `json:"protoPayload,omitempty"` // refused
	// Google sets these. What a client gives is cleared, as the reference says.
	Metadata    any `json:"metadata,omitempty"`
	ErrorGroups any `json:"errorGroups,omitempty"`
	AppHub      any `json:"apphub,omitempty"`
	Source      any `json:"apphubSource,omitempty"`
	Destination any `json:"apphubDestination,omitempty"`
}

// severity is a LogSeverity, whose numbers are 0, 100 and so on, divided by 100.
type severity int

var severities = []string{"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}

func (s severity) MarshalJSON() ([]byte, error) { return json.Marshal(severities[s]) }

func (s *severity) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(string(raw), `"`)
	at := slices.Index(severities, text)
	if n, err := strconv.Atoi(text); err == nil && n%100 == 0 && n/100 >= 0 && n/100 < len(severities) {
		at = n / 100
	}
	if text == "null" {
		at = 0
	}
	if at < 0 {
		return jsonwire.Refusal("severity must be one of " + strings.Join(severities, ", ") + ", or its number.")
	}
	*s = severity(at)
	return nil
}

var logID = regexp.MustCompile(`^[A-Za-z0-9/_.-]{1,511}$`)

// logNameOf returns the name of a log in the one form that it has in replies.
func (e *Engine) logNameOf(id string) string {
	return "projects/" + e.api.Config.Project + "/logs/" + url.QueryEscape(id)
}

// parseLog returns the ID of a log of this project from its name.
func (e *Engine) parseLog(name string) (string, error) {
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "logs" {
		return "", rest.Invalid("logName must be projects/{project}/logs/{log}, with the ID of the log URL-encoded.")
	}
	if !e.ours(parts[1]) {
		return "", denied("logging.logEntries.create")
	}
	id, err := url.PathUnescape(parts[3])
	if err != nil || !logID.MatchString(id) {
		return "", rest.Invalid("The ID of a log must have 1 to 511 letters, digits, slashes, underscores, hyphens and periods, and be URL-encoded.")
	}
	return id, nil
}

// key is the place of an entry in the order of the results. Two entries of a
// project with the same key are duplicates.
type key struct {
	stamp int64 // nanoseconds since 1970
	id    string
}

// record is an entry as it is stored.
type record struct {
	key
	log  string
	data []byte
}

// complete checks an entry and adds what its writer left to the service. i is
// its place in the request. The record is nil if the bucket does not keep an
// entry of its time; Cloud Logging accepts it as well, and never returns it.
func (e *Engine) complete(given entry, body *writeRequest, now time.Time, i int) (*record, error) {
	r := &record{}
	var err error
	if given.LogName == "" {
		given.LogName = body.LogName
	}
	if r.log, err = e.parseLog(given.LogName); err != nil {
		return nil, err
	}
	given.LogName = e.logNameOf(r.log)
	if given.Resource == nil {
		given.Resource = body.Resource
	}
	if given.Resource == nil || given.Resource.Type == "" {
		return nil, rest.Invalid("An entry must have a resource with a type, such as {\"type\": \"global\"}, or the request one for all entries.")
	}
	payloads := 0
	for _, has := range []bool{given.TextPayload != nil, given.JSONPayload != nil} {
		if has {
			payloads++
		}
	}
	switch {
	case given.ProtoPayload != nil:
		return nil, rest.Invalid("The simulator does not store protoPayload. It holds audit logs and the request logs of App Engine, which Google writes. Use jsonPayload or textPayload.")
	case payloads > 1:
		return nil, rest.Invalid("An entry must have only one of textPayload and jsonPayload.")
	case len(given.InsertID) > maxInsertID:
		return nil, rest.Invalid("insertId can have at most %d bytes in the simulator.", maxInsertID)
	}
	labels := rest.Texts{}
	for _, set := range []rest.Texts{body.Labels, given.Labels} {
		for name, text := range set {
			if len(name) > maxLabelKey || len(text) > maxLabelValue {
				return nil, rest.Invalid("The key of a label can have %d bytes and its value %d. Google cuts longer ones; the simulator refuses them.", maxLabelKey, maxLabelValue)
			}
			labels[name] = text
		}
	}
	if len(labels) > maxLabels {
		return nil, rest.Invalid("An entry can have at most %d labels.", maxLabels)
	}
	// The resource can be the one of the request, which other entries share.
	owned := &resource{Type: given.Resource.Type, Labels: rest.Texts{"project_id": e.api.Config.Project}}
	for name, text := range given.Resource.Labels {
		owned.Labels[name] = text
	}
	at := now.Truncate(time.Microsecond)
	if given.Timestamp != nil {
		at = given.Timestamp.Truncate(time.Microsecond) // as it is written in replies
	}
	if given.InsertID == "" {
		// Later entries of a request sort after earlier ones.
		given.InsertID = fmt.Sprintf("%016x%05x%s", now.UnixNano(), i, rand.Text()[:8])
	}
	given.Labels, given.Resource = labels, owned
	given.Metadata, given.ErrorGroups, given.AppHub, given.Source, given.Destination = nil, nil, nil, nil, nil
	given.Timestamp, given.Received = &rest.Time{Time: at.UTC()}, &rest.Time{Time: now.UTC()}
	r.key = key{at.UnixNano(), given.InsertID}
	if r.data, err = json.Marshal(given); err != nil {
		return nil, err
	}
	if len(r.data) > maxEntry {
		return nil, rest.Invalid("The entry has a size of %d bytes. The most is %d.", len(r.data), maxEntry)
	}
	if at.Before(now.Add(-retention)) || at.After(now.Add(maxAhead)) {
		return nil, nil
	}
	return r, nil
}
