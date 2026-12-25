package dlp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// A name is the location and the ID. Times are microseconds. spec is the
// message without its name and times.
const schema = `CREATE TABLE IF NOT EXISTS gcp_dlp_templates(
 project TEXT NOT NULL, kind TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY(project, kind, location, id)) WITHOUT ROWID`

// templateKind is one of the two collections of templates.
type templateKind struct {
	collection, member, config string
	check                      func(*templateMessage) error
}

// templateMessage is an InspectTemplate or a DeidentifyTemplate.
type templateMessage struct {
	Name             string            `json:"name,omitempty"`
	DisplayName      string            `json:"displayName,omitempty"`
	Description      string            `json:"description,omitempty"`
	CreateTime       string            `json:"createTime,omitempty"`
	UpdateTime       string            `json:"updateTime,omitempty"`
	InspectConfig    *inspectConfig    `json:"inspectConfig,omitempty"`
	DeidentifyConfig *deidentifyConfig `json:"deidentifyConfig,omitempty"`
}

var (
	inspectTemplates = templateKind{"inspectTemplates", "inspectTemplate", "inspectConfig", func(m *templateMessage) error {
		if m.InspectConfig == nil || m.DeidentifyConfig != nil {
			return rest.Invalid("inspectTemplate requires an inspectConfig.")
		}
		_, err := newPlan(m.InspectConfig)
		return err
	}}
	deidentifyTemplates = templateKind{"deidentifyTemplates", "deidentifyTemplate", "deidentifyConfig", func(m *templateMessage) error {
		if m.DeidentifyConfig == nil || m.InspectConfig != nil {
			return rest.Invalid("deidentifyTemplate requires a deidentifyConfig.")
		}
		_, err := newChanges(m.DeidentifyConfig, "deidentifyConfig", true, false, &keys{transient: map[string][]byte{}, stored: true})
		return err
	}}
)

// template is the place of a template. A path without a location means global,
// and the names in its replies have none either.
type template struct {
	*templateKind
	base, location, id string
}

func (k *templateKind) named(regional bool, ids []string) template {
	t := template{templateKind: k, location: "global"}
	if regional {
		t.location, ids = ids[0], ids[1:]
		t.base = "locations/" + t.location + "/"
	}
	if len(ids) > 0 {
		t.id = ids[0]
	}
	return t
}

// checked returns the configuration of a template as it is stored. It has its
// turn among the requests about content, because a large one takes a while.
func (e *Engine) checked(ctx context.Context, t template, m *templateMessage) (string, error) {
	leave, err := e.enter(ctx)
	if err != nil {
		return "", err
	}
	defer leave()
	if utf8.RuneCountInString(m.DisplayName) > maxTemplateText || utf8.RuneCountInString(m.Description) > maxTemplateText {
		return "", rest.Invalid("The displayName and the description of a template must have at most %d characters.", maxTemplateText)
	}
	if err := t.check(m); err != nil {
		return "", err
	}
	spec, err := json.Marshal(templateMessage{DisplayName: m.DisplayName, Description: m.Description, InspectConfig: m.InspectConfig, DeidentifyConfig: m.DeidentifyConfig})
	return string(spec), err
}

func (e *Engine) shown(t template, spec string, created, updated int64) (*templateMessage, error) {
	m := &templateMessage{}
	err := json.Unmarshal([]byte(spec), m)
	m.Name = "projects/" + e.config.Project + "/" + t.base + t.collection + "/" + t.id
	m.CreateTime, m.UpdateTime = rest.Stamp(time.UnixMicro(created)), rest.Stamp(time.UnixMicro(updated))
	return m, err
}

func (e *Engine) createTemplate(q *rest.Request, t template) (any, error) {
	var given struct {
		InspectTemplate    *templateMessage `json:"inspectTemplate"`
		DeidentifyTemplate *templateMessage `json:"deidentifyTemplate"`
		TemplateID         string           `json:"templateId"`
		LocationID         string           `json:"locationId"` // documented to have no effect
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	m, other := given.InspectTemplate, given.DeidentifyTemplate
	if t.templateKind == &deidentifyTemplates {
		m, other = other, m
	}
	if m == nil || other != nil {
		return nil, rest.Invalid("The request requires a %s.", t.member)
	}
	if t.id = given.TemplateID; t.id == "" {
		t.id = strings.ToLower(rand.Text())
	} else if len(t.id) > 100 || !templateID.MatchString(t.id) {
		return nil, rest.Invalid("templateId must have 1 to 100 of the characters a-z, A-Z, 0-9, - and _.")
	}
	spec, err := e.checked(q.Context, t, m)
	if err != nil {
		return nil, err
	}
	at := q.Now.UnixMicro()
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		if err := e.room(tx, t, spec); err != nil {
			return err
		}
		made, err := tx.Exec("INSERT OR IGNORE INTO gcp_dlp_templates(project, kind, location, id, spec, created, updated) VALUES(?,?,?,?,?,?,?)", e.config.Project, t.collection, t.location, t.id, spec, at, at)
		if err != nil {
			return err
		}
		if n, err := made.RowsAffected(); n == 0 || err != nil {
			return rest.Exists("The template %s already exists.", t.id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return e.shown(t, spec, at, at)
}

// room refuses a configuration for which there is no place among the other ones.
func (e *Engine) room(tx *sql.Tx, t template, spec string) error {
	var count, bytes int
	if err := tx.QueryRow("SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(spec AS BLOB))),0) FROM gcp_dlp_templates WHERE project=? AND kind=? AND NOT (location=? AND id=?)", e.config.Project, t.collection, t.location, t.id).Scan(&count, &bytes); err != nil {
		return err
	}
	if count >= maxTemplates || bytes+len(spec) > maxTemplateBytes {
		return rest.Exhausted("The simulator keeps at most %d %s with %d bytes.", maxTemplates, t.collection, maxTemplateBytes)
	}
	return nil
}

func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (e *Engine) read(ctx context.Context, from querier, t template) (spec string, created, updated int64, err error) {
	err = from.QueryRowContext(ctx, "SELECT spec, created, updated FROM gcp_dlp_templates WHERE project=? AND kind=? AND location=? AND id=?", e.config.Project, t.collection, t.location, t.id).Scan(&spec, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		err = rest.NotFound("The template %s does not exist in %s of the location %s.", t.id, t.collection, t.location)
	}
	return spec, created, updated, err
}

func (e *Engine) getTemplate(q *rest.Request, t template) (any, error) {
	spec, created, updated, err := e.read(q.Context, e.db, t)
	if err != nil {
		return nil, err
	}
	return e.shown(t, spec, created, updated)
}

func (e *Engine) listTemplates(q *rest.Request, t template) (any, error) {
	rows, err := e.db.QueryContext(q.Context, "SELECT id, spec, created, updated FROM gcp_dlp_templates WHERE project=? AND kind=? AND location=? ORDER BY id", e.config.Project, t.collection, t.location)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type stored struct {
		id, spec         string
		created, updated int64
	}
	found := []stored{} // the only connection to the database is free again before they are decoded
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.id, &s.spec, &s.created, &s.updated); err != nil {
			return nil, err
		}
		found = append(found, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	all := make([]*templateMessage, len(found))
	for i, s := range found {
		t.id = s.id
		if all[i], err = e.shown(t, s.spec, s.created, s.updated); err != nil {
			return nil, err
		}
	}
	return rest.List(q, t.collection, maxPage, all, func(m *templateMessage) string { return m.Name })
}

func (e *Engine) patchTemplate(q *rest.Request, t template) (any, error) {
	var given struct {
		InspectTemplate    *templateMessage `json:"inspectTemplate"`
		DeidentifyTemplate *templateMessage `json:"deidentifyTemplate"`
		UpdateMask         string           `json:"updateMask"`
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	m, other := given.InspectTemplate, given.DeidentifyTemplate
	if t.templateKind == &deidentifyTemplates {
		m, other = other, m
	}
	if m == nil || other != nil {
		return nil, rest.Invalid("The request requires a %s.", t.member)
	}
	mask := given.UpdateMask
	if mask == "" { // means the fields that are set
		set := []string{}
		for name, is := range map[string]bool{"displayName": m.DisplayName != "", "description": m.Description != "", t.config: m.InspectConfig != nil || m.DeidentifyConfig != nil} {
			if is {
				set = append(set, name)
			}
		}
		mask = strings.Join(set, ",")
	}
	// The check of a configuration is outside the transaction, so another change
	// between the two is noticed by the time of the last one.
	spec, created, before, err := e.read(q.Context, e.db, t)
	if err != nil {
		return nil, err
	}
	stored, merged := templateMessage{}, templateMessage{}
	if err := json.Unmarshal([]byte(spec), &stored); err != nil {
		return nil, err
	}
	if err := rest.Merge(mask, []string{"displayName", "description", t.config}, stored, *m, &merged); err != nil {
		return nil, err
	}
	if spec, err = e.checked(q.Context, t, &merged); err != nil {
		return nil, err
	}
	at := max(q.Now.UnixMicro(), before+1)
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		if err := e.room(tx, t, spec); err != nil {
			return err
		}
		changed, err := tx.Exec("UPDATE gcp_dlp_templates SET spec=?, updated=? WHERE project=? AND kind=? AND location=? AND id=? AND created=? AND updated=?", spec, at, e.config.Project, t.collection, t.location, t.id, created, before)
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); n == 0 || err != nil {
			return &rest.Error{Code: 409, Status: "ABORTED", Message: "Another request changed the template at the same time. Try again."}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return e.shown(t, spec, created, at)
}

func (e *Engine) deleteTemplate(q *rest.Request, t template) (any, error) {
	deleted, err := e.db.ExecContext(q.Context, "DELETE FROM gcp_dlp_templates WHERE project=? AND kind=? AND location=? AND id=?", e.config.Project, t.collection, t.location, t.id)
	if err != nil {
		return nil, err
	}
	if n, err := deleted.RowsAffected(); n == 0 || err != nil {
		return nil, rest.NotFound("The template %s does not exist in %s of the location %s.", t.id, t.collection, t.location)
	}
	return struct{}{}, nil
}

// withTemplate returns the configuration of a request together with that of the
// template that it names. As documented, a single field of the request replaces
// that of the template, a repeated one is added to it, and messages are merged.
func withTemplate[C any](e *Engine, q *rest.Request, k *templateKind, member, name string, given *C) (*C, error) {
	if name == "" {
		if given == nil {
			given = new(C)
		}
		return given, nil
	}
	parts := strings.Split(name, "/")
	t := k.named(false, nil)
	switch {
	case len(name) > 500 || len(parts) < 4 || parts[0] != "projects" || parts[1] != e.config.Project:
		parts = nil
	case len(parts) == 4 && parts[2] == k.collection:
		t = k.named(false, parts[3:])
	case len(parts) == 6 && parts[2] == "locations" && parts[4] == k.collection:
		t = k.named(true, []string{parts[3], parts[5]})
	default:
		parts = nil
	}
	if parts == nil {
		return nil, rest.Invalid("%s must be the name of one of the %s of this project.", member, k.collection)
	}
	spec, _, _, err := e.read(q.Context, e.db, t)
	if err != nil {
		return nil, err
	}
	stored := map[string]any{}
	d := json.NewDecoder(strings.NewReader(spec))
	d.UseNumber()
	if err := d.Decode(&stored); err != nil {
		return nil, err
	}
	config, _ := stored[k.config].(map[string]any)
	if given != nil {
		raw, err := json.Marshal(given)
		if err != nil {
			return nil, err
		}
		added := map[string]any{}
		d := json.NewDecoder(strings.NewReader(string(raw)))
		d.UseNumber()
		if err := d.Decode(&added); err != nil {
			return nil, err
		}
		merge(config, added)
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	both := new(C)
	return both, json.Unmarshal(raw, both)
}

// merge adds a message to another one, as protobuf does. An unset field is not in the maps.
func merge(into, from map[string]any) {
	for name, value := range from {
		switch new := value.(type) {
		case map[string]any:
			if old, ok := into[name].(map[string]any); ok {
				merge(old, new)
				continue
			}
		case []any:
			if old, ok := into[name].([]any); ok {
				into[name] = append(old, new...)
				continue
			}
		}
		into[name] = value
	}
}
