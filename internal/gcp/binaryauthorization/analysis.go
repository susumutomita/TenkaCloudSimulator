package binaryauthorization

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// note is a Note of the kind ATTESTATION, the only one here.
type note struct {
	Name             string           `json:"name,omitempty"`
	ShortDescription string           `json:"shortDescription,omitempty"`
	LongDescription  string           `json:"longDescription,omitempty"`
	Kind             enum[noteKinds]  `json:"kind,omitempty"`
	RelatedURL       []relatedURL     `json:"relatedUrl,omitempty"`
	CreateTime       string           `json:"createTime,omitempty"`
	UpdateTime       string           `json:"updateTime,omitempty"`
	Attestation      *attestationNote `json:"attestation,omitempty"`
}

type noteKinds struct{}

func (noteKinds) names() []string {
	return []string{"NOTE_KIND_UNSPECIFIED", "", "", "", "", "", "", attestationKind}
}

const attestationKind = "ATTESTATION"

type relatedURL struct {
	URL   string `json:"url,omitempty"`
	Label string `json:"label,omitempty"`
}

type attestationNote struct {
	Hint *struct {
		HumanReadableName string `json:"humanReadableName,omitempty"`
	} `json:"hint,omitempty"`
}

// occurrence is an attestation of one image.
type occurrence struct {
	Name        string          `json:"name,omitempty"`
	ResourceURI string          `json:"resourceUri,omitempty"`
	NoteName    string          `json:"noteName,omitempty"`
	Kind        enum[noteKinds] `json:"kind,omitempty"`
	CreateTime  string          `json:"createTime,omitempty"`
	UpdateTime  string          `json:"updateTime,omitempty"`
	Attestation *attestation    `json:"attestation,omitempty"`
}

func (e *Engine) shownNote(r record) (*note, error) {
	n := &note{}
	err := json.Unmarshal([]byte(r.spec), n)
	n.Name, n.Kind = e.name(notes, r.id), attestationKind
	n.CreateTime, n.UpdateTime = r.times()
	return n, err
}

func (e *Engine) createNote(q *rest.Request) (any, error) {
	id, n := q.Query.Get("noteId"), &note{}
	if !isID(id) {
		return nil, rest.Invalid("The query parameter noteId is required. It has at most 100 letters, digits, dashes, underscores and dots.")
	}
	if err := decode(q, "note", n); err != nil {
		return nil, err
	}
	if err := e.named(notes, id, n.Name); err != nil {
		return nil, err
	}
	if n.Attestation == nil {
		return nil, rest.Invalid("A note requires an attestation. The simulator keeps only notes of this kind.")
	}
	texts := []string{n.ShortDescription, n.LongDescription}
	if hint := n.Attestation.Hint; hint != nil {
		if hint.HumanReadableName == "" {
			return nil, rest.Invalid("attestation.hint requires a humanReadableName.")
		}
		texts = append(texts, hint.HumanReadableName)
	}
	if len(n.RelatedURL) > 10 {
		return nil, rest.Invalid("A note has at most 10 URLs in the simulator.")
	}
	for _, related := range n.RelatedURL {
		texts = append(texts, related.URL, related.Label)
	}
	if err := checkText("A text of a note", texts...); err != nil {
		return nil, err
	}
	n.Name, n.Kind, n.CreateTime, n.UpdateTime = "", "", "", ""
	r := record{id: id}
	if err := e.save(q, notes, &r, n, nil, nil); err != nil {
		return nil, err
	}
	return e.shownNote(r)
}

func (e *Engine) getNote(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, notes, q.IDs[0])
	if err != nil {
		return nil, err
	}
	return e.shownNote(r)
}

func (e *Engine) listNotes(q *rest.Request) (any, error) {
	keep, err := e.filter(q.Query.Get("filter"), "kind")
	if err != nil {
		return nil, err
	}
	all, err := e.all(q.Context, notes)
	if err != nil {
		return nil, err
	}
	return page(q, "notes", slices.DeleteFunc(all, func(r record) bool { return !keep(r) }), e.shownNote)
}

func (e *Engine) shownOccurrence(r record) (*occurrence, error) {
	o := &occurrence{}
	err := json.Unmarshal([]byte(r.spec), o)
	o.Name, o.Kind, o.ResourceURI, o.NoteName = e.name(occurrences, r.id), attestationKind, r.uri, e.name(notes, r.note)
	o.CreateTime, o.UpdateTime = r.times()
	return o, err
}

// createOccurrence stores an attestation. Like Google, it does not verify it:
// only a policy knows the keys to trust.
func (e *Engine) createOccurrence(q *rest.Request) (any, error) {
	o := &occurrence{}
	if err := decode(q, "occurrence", o); err != nil {
		return nil, err
	}
	of, ours := e.config.Name("notes", o.NoteName)
	if !ours || !isID(of) {
		return nil, rest.Invalid("noteName must be a note of this project, projects/%s/notes/ID.", e.config.Project)
	}
	if len(o.ResourceURI) > maxURI || !printable.MatchString(o.ResourceURI) {
		return nil, rest.Invalid("An occurrence requires a resourceUri of at most %d characters.", maxURI)
	}
	if err := o.Attestation.check("attestation"); err != nil {
		return nil, err
	}
	raw := [16]byte{}
	rand.Read(raw[:]) // never fails
	raw[6], raw[8] = raw[6]&0x0f|0x40, raw[8]&0x3f|0x80
	r := record{id: fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:]), note: of, uri: o.ResourceURI, digest: digestOf(o.ResourceURI)}
	err := e.save(q, occurrences, &r, occurrence{Attestation: o.Attestation}, nil, func(tx *sql.Tx) error {
		_, err := e.read(q.Context, tx, notes, of)
		return err
	})
	if err != nil {
		return nil, err
	}
	return e.shownOccurrence(r)
}

func (e *Engine) getOccurrence(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, occurrences, q.IDs[0])
	if err != nil {
		return nil, err
	}
	return e.shownOccurrence(r)
}

func (e *Engine) getOccurrenceNote(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, occurrences, q.IDs[0])
	if err != nil {
		return nil, err
	}
	if r, err = e.read(q.Context, e.db, notes, r.note); err != nil {
		return nil, err
	}
	return e.shownNote(r)
}

func (e *Engine) listOccurrences(q *rest.Request) (any, error) {
	return e.occurrencesOf(q, func(record) bool { return true })
}

func (e *Engine) listNoteOccurrences(q *rest.Request) (any, error) {
	if _, err := e.read(q.Context, e.db, notes, q.IDs[0]); err != nil {
		return nil, err
	}
	return e.occurrencesOf(q, func(r record) bool { return r.note == q.IDs[0] })
}

func (e *Engine) occurrencesOf(q *rest.Request, of func(record) bool) (any, error) {
	keep, err := e.filter(q.Query.Get("filter"), "kind", "resourceUrl", "noteProjectId", "noteId")
	if err != nil {
		return nil, err
	}
	all, err := e.all(q.Context, occurrences)
	if err != nil {
		return nil, err
	}
	return page(q, "occurrences", slices.DeleteFunc(all, func(r record) bool { return !of(r) || !keep(r) }), e.shownOccurrence)
}

var comparison = regexp.MustCompile(`^([A-Za-z]+) ?= ?"([^"\\]*)"$`)

// filter reads the form that the guides of Google use: fields that are equal to
// a text, joined with AND, all in parentheses or not.
func (e *Engine) filter(text string, fields ...string) (func(record) bool, error) {
	refusal := rest.Invalid("The simulator reads a filter only in the form %s=\"…\" AND …, with the fields %s.", fields[len(fields)-1], strings.Join(fields, ", "))
	if len(text) > 2*maxURI {
		return nil, refusal
	}
	want := map[string]string{}
	text = strings.TrimSpace(text)
	if inner, open := strings.CutPrefix(text, "("); open {
		text, open = strings.CutSuffix(inner, ")")
		if !open || strings.TrimSpace(text) == "" {
			return nil, refusal
		}
	}
	for _, part := range strings.Split(text, " AND ") {
		if text == "" {
			break
		}
		found := comparison.FindStringSubmatch(strings.TrimSpace(part))
		if found == nil || !slices.Contains(fields, found[1]) {
			return nil, refusal
		}
		if _, twice := want[found[1]]; twice {
			return nil, refusal
		}
		want[found[1]] = found[2]
	}
	if kind, given := want["kind"]; given && kind != attestationKind {
		// An empty list would say that there are no vulnerabilities, for example.
		return nil, rest.Invalid("The simulator keeps only the kind %s.", attestationKind)
	}
	return func(r record) bool {
		for field, value := range want {
			switch field {
			case "resourceUrl":
				if r.uri != value {
					return false
				}
			case "noteId":
				if r.note != value {
					return false
				}
			case "noteProjectId":
				if e.config.Project != value {
					return false
				}
			}
		}
		return true
	}, nil
}

// attestationsOf returns the attestations of the images with a digest.
func (e *Engine) attestationsOf(ctx context.Context, w *work, digest string) ([]*attestation, error) {
	rows, err := e.db.QueryContext(ctx, "SELECT spec FROM gcp_binauthz_resources WHERE project=? AND digest=? AND kind=? ORDER BY id", e.config.Project, digest, occurrences.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	specs := []string{} // the only connection to the database is free again before they are decoded
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		if err := w.spend(0, len(spec)); err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	all := make([]*attestation, len(specs))
	for i, spec := range specs {
		o := occurrence{}
		if err := json.Unmarshal([]byte(spec), &o); err != nil {
			return nil, err
		}
		all[i] = o.Attestation
	}
	return all, nil
}
