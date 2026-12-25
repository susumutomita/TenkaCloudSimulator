// Package servicebus carries the messages of the Azure Service Bus queues,
// topics and subscriptions that exist in the local resource catalog. It serves
// the runtime REST API: sending, receiving, peek-lock and settlement.
package servicebus

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/busrule"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

const (
	batchType     = "application/vnd.microsoft.servicebus.json"
	maxMessage    = 256 << 10 // a message with its properties, and a batch
	maxProperty   = 32 << 10
	maxProperties = 64 << 10
	maxIdentifier = 128
	maxUser       = 64
	maxBatch      = 100
	maxRequest    = 512 << 10
)

// fault is an error of the service in its own form.
type fault struct {
	status int
	detail string
	why    string // the outcome for Event Grid when the status does not say it
}

func (f *fault) Error() string { return f.detail }

func refuse(status int, format string, args ...any) error {
	return &fault{status, fmt.Sprintf(format, args...), ""}
}

// because names the outcome of a delivery that fails with a refusal.
func because(why string, refusal error) error {
	refusal.(*fault).why = why
	return refusal
}

// respondFault writes the error document of the Service Bus specification.
func respondFault(w http.ResponseWriter, err error) {
	var f *fault
	if !errors.As(err, &f) {
		f = refuse(500, "The simulator could not read or write its state.").(*fault)
	}
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"Error"`
		Code    int
		Detail  string
	}{Code: f.status, Detail: f.detail})
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(f.status)
	_, _ = w.Write(body)
}

// message is a message with what the broker keeps for it.
type message struct {
	busrule.Message
	body []byte
}

// size is what counts against the documented limits.
func (m message) size() int { return len(m.body) + len(m.header()) }

// stored is the JSON form of the properties in the state file.
type stored struct {
	Text map[string]string `json:"text,omitempty"`
	User []storedProperty  `json:"user,omitempty"`
}

type storedProperty struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

func (m message) header() string {
	s := stored{Text: m.Text}
	for _, key := range sortedKeys(m.User) {
		p := m.User[key]
		kind, value := "", ""
		switch v := p.Value.(type) {
		case string:
			kind, value = "string", v
		case int64:
			kind, value = "int", strconv.FormatInt(v, 10)
		case float64:
			kind, value = "double", strconv.FormatFloat(v, 'g', -1, 64)
		case bool:
			kind, value = "bool", strconv.FormatBool(v)
		case time.Time:
			kind, value = "date", v.UTC().Format(http.TimeFormat)
		}
		s.User = append(s.User, storedProperty{p.Name, kind, value})
	}
	data, _ := json.Marshal(s)
	return string(data)
}

func readHeader(data string) (busrule.Message, error) {
	var s stored
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return busrule.Message{}, err
	}
	m := busrule.Message{Text: s.Text, User: map[string]busrule.Property{}}
	if m.Text == nil {
		m.Text = map[string]string{}
	}
	for _, p := range s.User {
		var value any = p.Value
		var err error
		switch p.Kind {
		case "int":
			value, err = strconv.ParseInt(p.Value, 10, 64)
		case "double":
			value, err = strconv.ParseFloat(p.Value, 64)
		case "bool":
			value = p.Value == "true"
		case "date":
			value, err = http.ParseTime(p.Value)
		}
		if err != nil {
			return m, err
		}
		m.User[strings.ToLower(p.Name)] = busrule.Property{Name: p.Name, Value: value}
	}
	return m, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// single reads the message of a request that is not a batch.
func single(r *http.Request, body []byte) (message, error) {
	m := message{Message: busrule.Message{Text: map[string]string{}, User: map[string]busrule.Property{}}, body: body}
	if values := r.Header.Values("BrokerProperties"); len(values) > 1 {
		return m, refuse(400, "The header BrokerProperties must appear once.")
	} else if len(values) == 1 {
		if err := m.broker([]byte(values[0])); err != nil {
			return m, err
		}
	}
	if kind := r.Header.Get("Content-Type"); kind != "" {
		m.Text[busrule.ContentType] = kind
	}
	for name, values := range r.Header {
		if busrule.ReservedName(name) || len(values) == 1 && values[0] == "null" {
			continue
		}
		if len(values) != 1 {
			return m, refuse(400, "The header %s must appear once.", name)
		}
		value, err := headerValue(values[0])
		if err != nil {
			return m, refuse(400, "The header %s is not a property value: write text in double quotes, or true, false or a number.", name)
		}
		m.User[strings.ToLower(name)] = busrule.Property{Name: name, Value: value}
	}
	return m, errors.Join(m.few(), m.check())
}

func (m message) few() error {
	if len(m.User) > maxUser {
		return refuse(400, "A message has at most %d user properties in the simulator.", maxUser)
	}
	return nil
}

var errValue = errors.New("not a property value")

// headerValue infers the type of a custom property from its header.
func headerValue(text string) (any, error) {
	switch {
	case len(text) > maxProperty:
		return nil, errValue
	case strings.HasPrefix(text, `"`):
		var value string
		if !utf8.ValidString(text) || json.Unmarshal([]byte(text), &value) != nil {
			return nil, errValue
		}
		if at, err := time.Parse(http.TimeFormat, value); err == nil {
			return at, nil
		}
		return value, nil
	case text == "true" || text == "false":
		return text == "true", nil
	}
	return numberValue(text)
}

func numberValue(text string) (any, error) {
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, nil
	}
	// ParseFloat also reads names such as "inf" and hexadecimal numbers.
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || strings.Trim(text, "0123456789+-.eE") != "" || math.IsInf(n, 0) {
		return nil, errValue
	}
	return n, nil
}

type batchMessage struct {
	Body             string
	BrokerProperties json.RawMessage
	UserProperties   map[string]json.RawMessage
	IsBodyBase64     bool
}

// batch reads the JSON array of a batch request.
func batch(body []byte) ([]message, error) {
	var request struct{ Messages []batchMessage }
	if err := dataplane.Object(slices.Concat([]byte(`{"Messages":`), body, []byte(`}`)), &request); err != nil {
		return nil, refuse(400, "The body of a batch must be a JSON array of objects with the members Body, BrokerProperties, UserProperties and IsBodyBase64.")
	}
	if len(request.Messages) == 0 || len(request.Messages) > maxBatch {
		return nil, refuse(400, "A batch has 1 to %d messages in the simulator.", maxBatch)
	}
	out := make([]message, 0, len(request.Messages))
	total := 0
	for _, item := range request.Messages {
		m := message{Message: busrule.Message{Text: map[string]string{}, User: map[string]busrule.Property{}}, body: []byte(item.Body)}
		if item.IsBodyBase64 {
			decoded, err := base64.StdEncoding.DecodeString(item.Body)
			if err != nil {
				return nil, refuse(400, "The Body of a message is not valid base64.")
			}
			m.body = decoded
		}
		if len(item.BrokerProperties) > 0 && string(item.BrokerProperties) != "null" {
			if err := m.broker(item.BrokerProperties); err != nil {
				return nil, err
			}
		}
		for name, raw := range item.UserProperties {
			value, err := jsonValue(raw)
			if err != nil {
				return nil, refuse(400, "A user property is text, a number, true, false or null.")
			}
			if value == nil {
				continue
			}
			if err := busrule.PropertyName(name); err != nil {
				return nil, refuse(400, "%s.", err)
			}
			m.User[strings.ToLower(name)] = busrule.Property{Name: name, Value: value}
		}
		if err := errors.Join(m.few(), m.check()); err != nil {
			return nil, err
		}
		if total += m.size(); total > maxMessage {
			return nil, refuse(403, "The batch is larger than 256 KB.")
		}
		out = append(out, m)
	}
	return out, nil
}

func jsonValue(raw json.RawMessage) (any, error) {
	switch raw[0] {
	case '"':
		var text string
		err := json.Unmarshal(raw, &text)
		return text, err
	case 't', 'f':
		return raw[0] == 't', nil
	case 'n':
		return nil, nil
	case '{', '[':
		return nil, errValue
	}
	return numberValue(string(raw))
}

// broker reads BrokerProperties. As in Azure, properties that are unknown or
// that only a response has are ignored.
func (m *message) broker(data []byte) error {
	var members map[string]json.RawMessage
	if err := dataplane.Object(data, &members); err != nil {
		return refuse(400, "BrokerProperties must be one JSON object without repeated members.")
	}
	for name, raw := range members {
		if string(raw) == "null" {
			continue
		}
		invalid := refuse(400, "The broker property %.64q has an invalid value.", name)
		var text string
		isText := json.Unmarshal(raw, &text) == nil
		switch name {
		case busrule.CorrelationID, busrule.Label, busrule.MessageID, busrule.PartitionKey, busrule.ReplyTo, busrule.ReplyToSessionID, busrule.SessionID, busrule.To:
			if !isText {
				return invalid
			}
			if text != "" {
				m.Text[name] = text
			}
		case "TimeToLive":
			seconds, err := strconv.ParseFloat(string(raw), 64)
			if err != nil || !(seconds > 0) {
				return invalid
			}
			m.TTL = clampSeconds(seconds)
		case "TimeToLiveTimeSpan":
			d, ok := timeSpan(text)
			if !isText || !ok || d <= 0 {
				return invalid
			}
			m.TTL = d
		case "ScheduledEnqueueTimeUtc":
			at, err := http.ParseTime(text)
			if !isText || err != nil {
				return invalid
			}
			m.Scheduled = at.UTC()
		}
	}
	return nil
}

func clampSeconds(seconds float64) time.Duration {
	if seconds >= float64(math.MaxInt64)/1e9 {
		return math.MaxInt64
	}
	return time.Duration(seconds * 1e9)
}

// timeSpan reads the .NET form [d.]hh:mm:ss[.fffffff].
func timeSpan(text string) (time.Duration, bool) {
	parts := strings.Split(text, ":")
	if len(text) > 32 || len(parts) != 3 {
		return 0, false
	}
	days, hours, dotted := strings.Cut(parts[0], ".")
	if !dotted {
		days, hours = "0", parts[0]
	}
	total := 0.0
	for i, part := range []struct {
		text  string
		limit float64
		unit  float64
	}{{days, 10675200, 86400}, {hours, 24, 3600}, {parts[1], 60, 60}, {parts[2], 60, 1}} {
		n, err := strconv.ParseFloat(part.text, 64)
		if err != nil || strings.Trim(part.text, "0123456789.") != "" || i < 3 && strings.Contains(part.text, ".") || n >= part.limit {
			return 0, false
		}
		total += n * part.unit
	}
	return clampSeconds(total), true
}

// check applies the documented limits of a message.
func (m message) check() error {
	for _, name := range []string{busrule.MessageID, busrule.SessionID, busrule.PartitionKey} {
		if utf8.RuneCountInString(m.Text[name]) > maxIdentifier {
			return refuse(400, "The broker property %s has more than %d characters.", name, maxIdentifier)
		}
	}
	for _, text := range m.Text {
		if len(text) > maxProperty || !utf8.ValidString(text) {
			return refuse(400, "A broker property is larger than 32 KB or is not UTF-8 text.")
		}
	}
	for _, p := range m.User {
		if text, ok := p.Value.(string); ok && len(text) > maxProperty {
			return refuse(400, "A user property is larger than 32 KB.")
		}
	}
	if len(m.header()) > maxProperties {
		return refuse(400, "The properties of a message are larger than 64 KB.")
	}
	if m.size() > maxMessage {
		return because("PayloadTooLarge", refuse(403, "The message is larger than 256 KB."))
	}
	return nil
}

// quoted is JSON in ASCII, so that any text fits into a header.
func quoted(value any) string {
	var data, out strings.Builder
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	for _, c := range strings.TrimSuffix(data.String(), "\n") {
		switch {
		case c > 0xffff:
			c -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xd800+c>>10, 0xdc00+c&0x3ff)
		case c > 0x7e:
			fmt.Fprintf(&out, `\u%04x`, c)
		default:
			out.WriteRune(c)
		}
	}
	return out.String()
}

// respond writes a received message.
func (d *delivery) respond(w http.ResponseWriter, status int, location string) {
	broker := map[string]any{"DeliveryCount": d.deliveries, "EnqueuedSequenceNumber": 0, "EnqueuedTimeUtc": httpDate(d.Enqueued), "SequenceNumber": d.sequence, "State": "Active"}
	for name, value := range d.Text {
		if name != busrule.ContentType {
			broker[name] = value
		}
	}
	if d.TTL > 0 {
		broker["TimeToLive"] = d.TTL.Seconds()
	}
	if !d.Scheduled.IsZero() {
		broker["ScheduledEnqueueTimeUtc"] = httpDate(d.Scheduled)
	}
	header := w.Header()
	for _, p := range d.User {
		text := ""
		switch v := p.Value.(type) {
		case string:
			text = quoted(v)
		case time.Time:
			text = `"` + httpDate(v) + `"`
		case float64:
			// A whole number keeps its point, so that it stays a double.
			if text = strconv.FormatFloat(v, 'g', -1, 64); strings.Trim(text, "0123456789-") == "" {
				text += ".0"
			}
		default:
			text = fmt.Sprint(v)
		}
		header[p.Name] = []string{text}
	}
	if d.token != "" {
		broker["LockToken"], broker["LockedUntilUtc"] = d.token, httpDate(d.locked)
		header.Set("Location", location)
	}
	header["BrokerProperties"] = []string{quoted(broker)}
	kind := d.Text[busrule.ContentType]
	if kind == "" {
		kind = "application/octet-stream"
	}
	header.Set("Content-Type", kind)
	// The body and its type are the sender's. A browser must never run them as
	// a page of the simulator.
	header.Set("Content-Disposition", "attachment")
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox; frame-ancestors 'none'")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Length", strconv.Itoa(len(d.body)))
	w.WriteHeader(status)
	_, _ = w.Write(d.body)
}

func httpDate(t time.Time) string { return t.UTC().Format(http.TimeFormat) }

// waitTime reads the timeout of a receive request.
func waitTime(text string) (time.Duration, error) {
	d, ok := arm.Duration(text)
	if n, err := strconv.ParseInt(text, 10, 32); err == nil && n >= 0 {
		d, ok = time.Duration(n)*time.Second, true
	}
	if !ok || d > maxWait {
		return 0, refuse(400, "The timeout must be whole seconds or an XML duration such as PT5S, and at most %d seconds in the simulator.", maxWait/time.Second)
	}
	return d, nil
}
