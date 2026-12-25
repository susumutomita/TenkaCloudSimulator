package arm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Action is the kind of an operation below one resource that another package
// serves, such as a start or a list of records. The engine still checks the
// caller, the api-version, the parameters and the body, and that the resource
// exists.
const Action Kind = "action"

// Call is a checked request of an Action. No transaction is open.
type Call struct {
	Context context.Context
	// Key is the lower-case ID of the resource, which a table can refer to.
	Key      string
	Document map[string]any    // the resource when the request came in
	Values   map[string]string // the variables of the official path
	Query    map[string]any    // the accepted parameters, by lower-case name
	Body     map[string]any
	Text     string // the body of an operation that takes plain text
	Now      time.Time
	// Base is the address of the resource manager in the simulator.
	Base string
}

// Text is a response in plain text.
type Text string

// Written is a create or an update of a resource inside its transaction.
type Written struct {
	Key, Name string
	Created   bool
	Request   map[string]any // what the caller sent, with its write-only members
	Document  map[string]any // what is stored
}

// Refuse is an error answer of the resource manager. Every other error is
// shown as a failure of the simulator, without its text.
func Refuse(status int, code, format string, args ...any) error {
	return fail(status, code, format, args...)
}

// NewID is a random ID in the form of those that the resource manager gives.
func NewID() string { return newUUID() }

func (b *bound) action() bool { return b != nil && b.binding != nil && b.binding.Kind == Action }

// Serve sets the function behind an Action, such as "Microsoft.Web/WebApps_Stop".
func (e *Engine) Serve(operation string, do func(*Call) (int, any, error)) error {
	namespace, id, _ := strings.Cut(operation, "/")
	p := e.providers[strings.ToLower(namespace)]
	if p == nil || !p.ops[id].action() || p.ops[id].serve != nil || do == nil {
		return fmt.Errorf("azure ARM operation %s is not an action or is served twice", operation)
	}
	p.ops[id].serve = do
	return nil
}

// After calls a function at the end of every write of a type, before its
// commit. An error of the function undoes the write.
func (e *Engine) After(resourceType string, do func(*sql.Tx, Written) error) error {
	t := e.types[strings.ToLower(resourceType)]
	if t == nil || t.after != nil || do == nil {
		return fmt.Errorf("azure ARM type %s is unknown or is followed twice", resourceType)
	}
	t.after = do
	return nil
}

// Complete reports an Action that nothing serves.
func (e *Engine) Complete() error {
	for _, p := range e.order {
		for id, b := range p.ops {
			if b.action() && b.serve == nil {
				return fmt.Errorf("azure ARM %s operation %s is not served", p.spec.Namespace, id)
			}
		}
	}
	return nil
}

// Edit changes the stored document of a resource. It is for members that the
// simulator itself sets, such as a state.
func (e *Engine) Edit(tx *sql.Tx, key string, change func(document map[string]any)) error {
	r, err := find(tx, key)
	if err != nil {
		return err
	}
	change(r.Document)
	data, err := encode(r.Document)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE azure_arm_resources SET document=?, generation=generation+1 WHERE key=? AND generation=?", data, r.Key, r.Generation))
}

// Lookup returns the document of a resource by its ID, or sql.ErrNoRows.
func (e *Engine) Lookup(tx *sql.Tx, id string) (map[string]any, error) {
	r, err := find(tx, strings.ToLower(id))
	return r.Document, err
}

// act runs the function of an Action. An operation that nothing serves cannot
// be reached: Complete is checked when the simulator starts.
func (q *request) act() (int, any, error) {
	if q.b.serve == nil {
		return 0, nil, errors.New("the action is not served")
	}
	r, err := q.read(q.e.store.db)
	if err != nil {
		return 0, nil, err
	}
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	return q.b.serve(&Call{Context: q.r.Context(), Key: r.Key, Document: r.Document, Values: q.values, Query: q.params, Body: q.body, Text: q.text, Now: q.now,
		Base: scheme + "://" + q.r.Host + q.e.cfg.BasePath})
}

// plain reports whether a definition is a text and not JSON, as the content of
// a runbook is.
func (m *Model) plain(name string) bool {
	s := m.resolve(m.Definitions[name])
	return s != nil && s.Type == "string"
}

func writeText(w http.ResponseWriter, status int, value Text) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(value))
}
