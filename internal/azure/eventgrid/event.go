// Package eventgrid takes the events for the Azure Event Grid topics that
// exist in the local resource catalog, and hands them to the event
// subscriptions whose filters select them. Nothing leaves the simulator: a
// push goes to its own Queue Storage and Service Bus.
package eventgrid

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/eventfilter"
)

const (
	maxEvent     = 1 << 20 // an event, and the array of one request
	maxAttribute = 4096
	// maxDepth keeps an event far from the depth at which encoding/json fails,
	// also inside a response or a dead letter.
	maxDepth = 100

	cloudType = "application/cloudevents+json"
	batchType = "application/cloudevents-batch+json"
)

// fault is an error in the form of the Event Grid specification.
type fault struct {
	status        int
	code, message string
}

func (f *fault) Error() string { return f.message }

func refuse(status int, code, format string, args ...any) error {
	return &fault{status, code, fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) error { return refuse(400, "BadRequest", format, args...) }

// event is a published event.
type event struct {
	cloud    bool
	document map[string]json.RawMessage
	values   map[string]any // the decoded members, apart from the data
	data     any            // nil when the data is not JSON
	filter   eventfilter.Event
}

func (e event) text(name string) string {
	text, _ := e.values[name].(string)
	return text
}

// members reads one JSON object and keeps the values as they are. The names in
// the data are the business of the publisher; those of the event are unique.
func members(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, invalid("An event must be a JSON object.")
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		token, err := d.Token()
		name, _ := token.(string)
		var value json.RawMessage
		if err != nil || d.Decode(&value) != nil {
			return nil, invalid("The event is not valid JSON.")
		}
		if _, repeated := out[name]; repeated {
			return nil, invalid("The event has the member '%.64s' twice.", name)
		}
		if tooDeep(value) {
			return nil, errDepth
		}
		out[name] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, invalid("The event is not valid JSON.")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid("The event is not valid JSON.")
	}
	return out, nil
}

var errDepth = invalid("The data of an event has at most %d levels of arrays and objects in the simulator.", maxDepth)

// tooDeep reports whether valid JSON has more than maxDepth levels.
func tooDeep(data []byte) bool {
	depth, text := 0, false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case text && c == '\\':
			i++
		case c == '"':
			text = !text
		case text:
		case c == '{' || c == '[':
			if depth++; depth > maxDepth {
				return true
			}
		case c == '}' || c == ']':
			depth--
		}
	}
	return false
}

func decode(raw json.RawMessage) any {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value any
	_ = d.Decode(&value) // it was checked as valid JSON with few levels
	return value
}

// publication reads the events of a request. The topic is the ID that a topic
// writes into its events, and cloud says which schema it takes.
func publication(r *http.Request, body []byte, topic string, cloud bool, limit int) ([]event, error) {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil && r.Header.Get("Content-Type") != "" {
		return nil, invalid("The Content-Type is not valid.")
	}
	read := func(data []byte) (event, error) { return gridEvent(data, topic) }
	switch {
	case !cloud && (kind == cloudType || kind == batchType || r.Header.Get("Ce-Specversion") != ""):
		return nil, invalid("The topic takes events in the Event Grid schema, not CloudEvents.")
	case cloud && r.Header.Get("Ce-Specversion") != "":
		e, err := binaryEvent(r.Header, body)
		return []event{e}, err
	case cloud && kind == cloudType:
		e, err := cloudEvent(body)
		return []event{e}, err
	case cloud && kind != batchType:
		return nil, refuse(415, "UnsupportedMediaType", "Send CloudEvents as %s or %s, or in the binary content mode with ce- headers.", cloudType, batchType)
	case cloud:
		read = cloudEvent
	}
	var list []json.RawMessage
	if !utf8.Valid(body) || json.Unmarshal(body, &list) != nil || len(list) == 0 {
		return nil, invalid("The body must be a JSON array of events.")
	}
	if len(list) > limit {
		return nil, refuse(413, "PayloadTooLarge", "A request has at most %d events.", limit)
	}
	out := make([]event, 0, len(list))
	for i, data := range list {
		e, err := read(data)
		if f, ok := err.(*fault); ok {
			err = refuse(f.status, f.code, "Event %d: %s", i, f.message)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// gridEvent checks an event in the Event Grid schema and adds what the topic
// writes into it.
func gridEvent(data []byte, topic string) (event, error) {
	document, err := members(data)
	if err != nil {
		return event{}, err
	}
	e := event{document: document, values: map[string]any{}}
	for name, raw := range document {
		switch name {
		case "id", "subject", "eventType", "eventTime", "dataVersion", "topic", "metadataVersion":
			value := decode(raw)
			if _, ok := value.(string); !ok && (value != nil || name == "id" || name == "subject" || name == "eventType" || name == "eventTime") {
				return e, invalid("The member '%s' must be text.", name)
			}
			e.values[name] = value
		case "data":
			e.data = decode(raw)
		default:
			return e, invalid("The Event Grid schema has no member '%.64s'.", name)
		}
	}
	for _, name := range []string{"id", "eventType", "eventTime", "subject"} {
		if text := e.text(name); text == "" && name != "subject" || document[name] == nil || len(text) > maxAttribute {
			return e, invalid("The member '%s' is required and has at most %d bytes.", name, maxAttribute)
		}
	}
	if document["data"] == nil {
		return e, invalid("The member 'data' is required.")
	}
	if !gridTime(e.text("eventTime")) {
		return e, invalid("The member 'eventTime' must be a date and time in ISO 8601.")
	}
	if given := e.text("topic"); given != "" && !strings.EqualFold(given, topic) {
		return e, invalid("The member 'topic' must be absent or the resource ID of the topic.")
	}
	if given := e.text("metadataVersion"); given != "" && given != "1" {
		return e, invalid("The member 'metadataVersion' must be absent or 1.")
	}
	if len(e.text("dataVersion")) > maxAttribute {
		return e, invalid("The member 'dataVersion' has at most %d bytes.", maxAttribute)
	}
	for name, value := range map[string]string{"topic": topic, "metadataVersion": "1", "dataVersion": e.text("dataVersion")} {
		e.values[name] = value
		document[name], _ = json.Marshal(value)
	}
	e.filter = eventfilter.New(e.values, e.data)
	return e, nil
}

// gridTime accepts a time without a zone or with a zone such as +0900, which
// the examples of the documentation send.
func gridTime(text string) bool {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05.999999999-0700"} {
		if _, err := time.Parse(layout, text); err == nil {
			return true
		}
	}
	return false
}

var attributeName = regexp.MustCompile(`^[a-z0-9]{1,64}$`)

// cloudEvent checks an event in the JSON format of CloudEvents 1.0.
func cloudEvent(data []byte) (event, error) {
	if !utf8.Valid(data) {
		return event{}, invalid("An event must be UTF-8 text.")
	}
	document, err := members(data)
	if err != nil {
		return event{}, err
	}
	e := event{cloud: true, document: document, values: map[string]any{}}
	for name, raw := range document {
		value := decode(raw)
		switch {
		case value == nil && name != "data":
			delete(document, name) // the format gives null the meaning of absent
			continue
		case name == "data":
			e.data = value
			continue
		case name == "data_base64":
			text, _ := value.(string)
			if _, err := base64.StdEncoding.DecodeString(text); err != nil || text == "" {
				return e, invalid("The member 'data_base64' must be base64 text.")
			}
			continue
		case !attributeName.MatchString(name):
			return e, invalid("The attribute name '%.64s' must consist of lower-case letters and digits.", name)
		}
		switch v := value.(type) {
		case string:
			if len(v) > maxAttribute {
				return e, invalid("The attribute '%s' has more than %d bytes.", name, maxAttribute)
			}
		case json.Number, bool:
			if defined(name) {
				return e, invalid("The attribute '%s' must be text.", name)
			}
		default:
			return e, invalid("The attribute '%s' must be text, a number or a boolean.", name)
		}
		e.values[name] = value
	}
	return e, e.complete()
}

func defined(name string) bool {
	switch name {
	case "id", "source", "type", "specversion", "time", "subject", "dataschema", "datacontenttype":
		return true
	}
	return false
}

func (e *event) complete() error {
	for _, name := range []string{"id", "source", "type", "specversion"} {
		if e.text(name) == "" {
			return invalid("The attribute '%s' is required.", name)
		}
	}
	if e.text("specversion") != "1.0" {
		return invalid("The attribute 'specversion' must be 1.0.")
	}
	if at, set := e.values["time"]; set {
		if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(at)); err != nil {
			return invalid("The attribute 'time' must be a time in RFC 3339.")
		}
	}
	if e.document["data"] != nil && e.document["data_base64"] != nil {
		return invalid("An event has 'data' or 'data_base64', not both.")
	}
	// The documentation of filters also names the attributes like this.
	names := maps.Clone(e.values)
	for alias, name := range map[string]string{"eventid": "id", "eventtype": "type"} {
		if names[alias] == nil {
			names[alias] = e.values[name]
		}
	}
	e.filter = eventfilter.New(names, e.data)
	return nil
}

// binaryEvent reads the binary content mode, in which the attributes are
// headers and the body is the data.
func binaryEvent(header http.Header, body []byte) (event, error) {
	e := event{cloud: true, document: map[string]json.RawMessage{}, values: map[string]any{}}
	set := func(name, value string) {
		e.values[name] = value
		e.document[name], _ = json.Marshal(value)
	}
	for name, values := range header {
		attribute, ok := strings.CutPrefix(strings.ToLower(name), "ce-")
		if !ok {
			continue
		}
		value, err := url.PathUnescape(values[0])
		if err != nil || len(values) != 1 || len(value) > maxAttribute || !utf8.ValidString(value) || !attributeName.MatchString(attribute) || attribute == "data" || attribute == "datacontenttype" {
			return e, invalid("The header %.64s is not a valid attribute.", name)
		}
		set(attribute, value)
	}
	kind := header.Get("Content-Type")
	if kind != "" {
		set("datacontenttype", kind)
	}
	media, _, _ := mime.ParseMediaType(kind)
	switch {
	case len(body) == 0:
	case media == "application/json" || strings.HasSuffix(media, "+json"):
		if !utf8.Valid(body) || !json.Valid(body) {
			return e, invalid("The body is not valid JSON.")
		}
		if tooDeep(body) {
			return e, errDepth
		}
		e.document["data"], e.data = body, decode(body)
	case strings.HasPrefix(media, "text/") && utf8.Valid(body):
		e.document["data"], _ = json.Marshal(string(body))
		e.data = string(body)
	default:
		e.document["data_base64"], _ = json.Marshal(body)
	}
	return e, e.complete()
}

// output is the event in the schema of an event subscription.
func (e event) output(cloud bool) ([]byte, error) {
	document := e.document
	if cloud && !e.cloud {
		document = map[string]json.RawMessage{"specversion": json.RawMessage(`"1.0"`), "id": e.document["id"], "source": e.document["topic"],
			"type": e.document["eventType"], "time": e.document["eventTime"], "subject": e.document["subject"], "data": e.document["data"]}
		if e.text("dataVersion") != "" {
			document["dataversion"] = e.document["dataVersion"]
		}
	}
	return encode(document)
}

// encode writes JSON as it came: escaping text for HTML would make an event
// larger.
func encode(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
}
