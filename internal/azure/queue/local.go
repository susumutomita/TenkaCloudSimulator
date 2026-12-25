package queue

import (
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Local is Queue Storage for the other services of the simulator that act for
// the owner of the account, inside their own transactions. The rules and the
// bounds are those of the protocol. The tables must exist.
type Local struct{ h Handler }

// NewLocal uses the clock of its caller.
func NewLocal(now func() time.Time) *Local { return &Local{Handler{cfg: Config{Now: now}}} }

// Message is a message that was received. Its receipt is good until another
// receiver gets the message.
type Message struct {
	ID, Text, Receipt                    string
	Inserted, Expires, Visible, Dequeues int64
}

// Valid reports whether a queue can have the name.
func Valid(name string) bool { return queueName.MatchString(name) && !strings.Contains(name, "--") }

// Code is the error code of the protocol, or "" for a failure of the storage.
func Code(err error) string {
	var known *apiError
	if errors.As(err, &known) {
		return known.Code
	}
	return ""
}

// Receive takes the next message and hides it for a time. It returns nil when
// there is none, or no such queue.
func (l *Local) Receive(tx *sql.Tx, name string, hidden time.Duration) (*Message, error) {
	_, body, _, err := l.h.execute(tx, "GET", []string{"", name, "messages"}, url.Values{"visibilitytimeout": {seconds(hidden)}}, nil)
	if Code(err) == "QueueNotFound" {
		return nil, nil
	}
	list, _ := body.(messageList)
	if err != nil || len(list.Messages) == 0 {
		return nil, err
	}
	got := list.Messages[0]
	m, err := liveMessage(tx, name, got.ID, got.Receipt, l.h.cfg.Now().Unix())
	return &Message{m.ID, m.Text, m.Receipt, m.Inserted, m.Expires, m.Visible, m.Count}, err
}

// Delete removes a message that was received.
func (l *Local) Delete(tx *sql.Tx, name string, m *Message) error {
	return l.settle(tx, "DELETE", name, m, url.Values{})
}

// Return makes a message that was received visible after a time.
func (l *Local) Return(tx *sql.Tx, name string, m *Message, after time.Duration) error {
	if left := time.Duration(m.Expires-l.h.cfg.Now().Unix()) * time.Second; after > left {
		after = max(left, 0)
	}
	return l.settle(tx, "PUT", name, m, url.Values{"visibilitytimeout": {seconds(after)}})
}

// settle ignores a message that expired, was deleted or went to another
// receiver meanwhile: it is no longer the caller's.
func (l *Local) settle(tx *sql.Tx, method, name string, m *Message, q url.Values) error {
	q.Set("popreceipt", m.Receipt)
	_, _, _, err := l.h.execute(tx, method, []string{"", name, "messages", m.ID}, q, nil)
	switch Code(err) {
	case "QueueNotFound", "MessageNotFound", "PopReceiptMismatch":
		return nil
	}
	return err
}

// Send adds a message. It creates the queue when there is none.
func (l *Local) Send(tx *sql.Tx, name, text string) error {
	switch {
	case !Valid(name):
		return problem(400, "InvalidResourceName")
	case len(text) > maxMessage:
		return problem(413, "RequestBodyTooLarge")
	case strings.ContainsFunc(text, unreadable):
		return problem(400, "InvalidXmlDocument")
	}
	_, _, _, err := l.h.execute(tx, "PUT", []string{"", name}, nil, nil)
	if err == nil {
		_, _, _, err = l.h.execute(tx, "POST", []string{"", name, "messages"}, url.Values{}, &text)
	}
	return err
}

// unreadable are the characters that XML cannot carry. A byte that is not
// UTF-8 is read as U+FFFD, which a text can also hold; nobody would miss it.
func unreadable(r rune) bool {
	return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == 0xFFFD || r == 0xFFFE || r == 0xFFFF
}

func seconds(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) }
