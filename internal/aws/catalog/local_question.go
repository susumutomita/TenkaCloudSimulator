package catalog

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// question finds the declared Question that r asks. JSON protocol services own
// requests by X-Amz-Target alone, so these paths are claimed here by the
// signing name of the service that declares them.
func (e *Engine) question(r *http.Request) (*binding, *Question) {
	if !strings.HasPrefix(r.URL.Path, "/_") || r.Header.Get("X-Amz-Target") != "" {
		return nil, nil
	}
	service := restService(r)
	for _, b := range e.bindings {
		for i := range b.spec.Questions {
			if question := &b.spec.Questions[i]; question.Path == r.URL.Path && b.signingName() == service {
				return b, question
			}
		}
	}
	return nil, nil
}

// serveQuestion answers a Question behind the local token perimeter. Nothing
// is written.
func (e *Engine) serveQuestion(w http.ResponseWriter, r *http.Request) bool {
	b, question := e.question(r)
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		code, _ := b.errorCode(question.Op, "validation")
		writeError(w, b.model, code, http.StatusMethodNotAllowed, "Use GET.")
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: b, op: b.ops[question.Op], principal: principal, ctx: r.Context(), header: r.Header, w: w}
	var answer any
	query, err := question.parameters(r.URL.RawQuery)
	if err == nil {
		q.region, err = e.region(r, b)
	}
	if err == nil {
		answer, err = question.Answer(q, query)
	}
	if err != nil {
		e.fail(w, b, q.op, err)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
	return true
}

// parameters refuses a missing, repeated, empty or unknown parameter.
func (question *Question) parameters(raw string) (url.Values, error) {
	query, err := url.ParseQuery(raw)
	valid := err == nil
	for _, name := range question.Required {
		valid = valid && query.Has(name)
	}
	for name, values := range query {
		valid = valid && len(values) == 1 && values[0] != "" && (slices.Contains(question.Required, name) || slices.Contains(question.Optional, name))
	}
	if !valid {
		message := "Send " + strings.Join(question.Required, ", ")
		if len(question.Optional) > 0 {
			message += " and optionally " + strings.Join(question.Optional, ", ")
		}
		return nil, &fault{kind: "validation", message: message + ", each once and with a value."}
	}
	return query, nil
}

// readTogether runs the reads of one answer in one transaction, so a
// concurrent write cannot fall between them.
func (q *request) readTogether(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}
