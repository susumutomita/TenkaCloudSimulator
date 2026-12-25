// Package busrule evaluates the subscription rules of Azure Service Bus: SQL
// filters, correlation filters and SQL actions. The grammar and the meaning of
// unknown values follow the documentation of the subscription rule SQL syntax.
package busrule

import (
	"errors"
	"strings"
	"time"
)

// The system properties of a message that hold text, as BrokerProperties
// spells them. ContentType is the Content-Type header.
const (
	ContentType      = "ContentType"
	CorrelationID    = "CorrelationId"
	Label            = "Label"
	MessageID        = "MessageId"
	PartitionKey     = "PartitionKey"
	ReplyTo          = "ReplyTo"
	ReplyToSessionID = "ReplyToSessionId"
	SessionID        = "SessionId"
	To               = "To"
)

var textNames = []string{ContentType, CorrelationID, Label, MessageID, PartitionKey, ReplyTo, ReplyToSessionID, SessionID, To}

// unset are the system properties that exist but have no value while a topic
// selects messages: the service assigns them later, or this service has no
// such feature. The values of the others are in value.
var unset = []string{"DeadLetterSource", "DeliveryCount", "EnqueuedSequenceNumber", "LockedUntilUtc", "LockToken", "SequenceNumber", "ViaPartitionKey", "ForcePersistence"}

// Property is a user property. The value is a string, int64, float64, bool or
// time.Time.
type Property struct {
	Name  string
	Value any
}

// Message is what a rule can see of a message. The body is not part of it.
type Message struct {
	Text      map[string]string   // by the names above; absent when not set
	User      map[string]Property // by the lower-case name
	TTL       time.Duration       // zero when the message never expires
	Enqueued  time.Time
	Expires   time.Time // zero when the message never expires
	Scheduled time.Time // zero when the message was not scheduled
}

// Copy returns a message whose maps can be changed.
func (m Message) Copy() Message {
	text, user := make(map[string]string, len(m.Text)), make(map[string]Property, len(m.User)+1)
	for k, v := range m.Text {
		text[k] = v
	}
	for k, v := range m.User {
		user[k] = v
	}
	m.Text, m.User = text, user
	return m
}

// textName returns the spelling of a system property that holds text.
func textName(name string) string {
	for _, known := range textNames {
		if strings.EqualFold(known, name) {
			return known
		}
	}
	return ""
}

var errNoSuchProperty = errors.New("the expression uses a system property that does not exist")

// system returns the value of a system property, nil when it is not set.
func (m Message) system(name string) (any, error) {
	if known := textName(name); known != "" {
		if value, ok := m.Text[known]; ok {
			return value, nil
		}
		return nil, nil
	}
	var at time.Time
	switch strings.ToLower(name) {
	case "timetolive":
		if m.TTL == 0 {
			return nil, nil
		}
		return m.TTL, nil
	case "state":
		return "Active", nil
	case "enqueuedtimeutc":
		at = m.Enqueued
	case "expiresatutc":
		at = m.Expires
	case "scheduledenqueuetimeutc":
		at = m.Scheduled
	default:
		for _, known := range unset {
			if strings.EqualFold(known, name) {
				return nil, nil
			}
		}
		return nil, errNoSuchProperty
	}
	if at.IsZero() {
		return nil, nil
	}
	return at, nil
}

func (m Message) user(name string) any {
	return m.User[strings.ToLower(name)].Value
}
