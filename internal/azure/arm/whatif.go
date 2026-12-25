package arm

import (
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

// whatIf predicts the changes of a deployment by rehearsing it, so the
// prediction follows the same rules as the deployment itself.
func whatIf(q *request) (int, any, error) {
	d, err := newDeployment(q.r.Context(), q)
	if err != nil {
		return 0, nil, err
	}
	outcomes, err := d.rehearse()
	if err != nil {
		return 0, nil, err
	}
	if details := failures(outcomes); len(details) > 0 {
		return 0, nil, d.refused(details...)
	}
	d.budget = expression.NewBudget(d.ctx, evaluationTime, templateSteps, templateText)
	full := !strings.EqualFold(text(q.body, "properties.whatIfSettings.resultFormat"), "ResourceIdOnly")
	changes := []any{}
	named := map[string]bool{}
	for _, o := range outcomes {
		named[o.planned.key()] = true
		change := map[string]any{"resourceId": o.planned.id, "changeType": "Deploy"}
		if full {
			change = d.change(o)
		}
		changes = append(changes, change)
	}
	// Incremental mode leaves every other resource of the group alone.
	others, err := q.resourceIDs()
	if err != nil {
		return 0, nil, err
	}
	for _, id := range others {
		if !named[strings.ToLower(id)] {
			changes = append(changes, map[string]any{"resourceId": id, "changeType": "Ignore"})
		}
	}
	return 200, map[string]any{"status": "Succeeded", "properties": map[string]any{"changes": changes}}, nil
}

// resourceIDs lists the IDs of the catalog resources in the request's group.
func (q *request) resourceIDs() ([]string, error) {
	result, err := q.e.store.db.Query(`SELECT id FROM azure_arm_resources WHERE key LIKE ? ESCAPE '\' ORDER BY seq`, escapeLike(q.groupKey())+"/%")
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var out []string
	for result.Next() {
		var id string
		if err := result.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, result.Err()
}

// change compares the stored resource with the one the deployment writes.
func (d *deployment) change(o outcome) map[string]any {
	p := o.planned
	after := unresolved(p.payload(o.stored.Document), p.body).(map[string]any)
	out := map[string]any{"resourceId": p.id, "changeType": "Create", "after": after}
	if o.before == nil {
		return out
	}
	before := p.payload(o.before)
	out["before"] = before
	out["changeType"] = "NoChange"
	if delta := d.differences(before, after, ""); len(delta) > 0 {
		out["changeType"], out["delta"] = "Modify", delta
	}
	return out
}

// payload is the part of a document that a client writes, with its identity.
func (p *planned) payload(document map[string]any) map[string]any {
	m := p.bound.provider.model
	out, _ := writable(m, &Schema{Ref: p.bound.rt.response}, document).(map[string]any)
	out["id"], out["name"], out["type"], out["apiVersion"] = p.id, p.names[len(p.names)-1], p.bound.rt.full, p.version
	return out
}

// writable drops the read-only members of a document.
func writable(m *Model, s *Schema, value any) any {
	s = m.resolve(s)
	switch v := value.(type) {
	case map[string]any:
		if s == nil || !m.isObject(s) {
			return value
		}
		properties := m.merged(s).properties
		out := map[string]any{}
		for name, item := range v {
			field := properties[name]
			switch {
			case field == nil:
				out[name] = item
			case !readOnly(field, m.resolve(field)):
				out[name] = writable(m, field, item)
			}
		}
		return out
	case []any:
		if s == nil || s.Items == nil {
			return value
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = writable(m, s.Items, item)
		}
		return out
	}
	return value
}

// unresolved shows the expression text of members that depend on reference(),
// because their value is known only during the real deployment.
func unresolved(value, planned any) any {
	switch p := planned.(type) {
	case *deferred:
		return p.text
	case map[string]any:
		v, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := map[string]any{}
		for name, item := range v {
			if source, ok := p[name]; ok {
				item = unresolved(item, source)
			}
			out[name] = item
		}
		return out
	case []any:
		v, ok := value.([]any)
		if !ok || len(v) != len(p) {
			return value
		}
		out := make([]any, len(v))
		for i := range v {
			out[i] = unresolved(v[i], p[i])
		}
		return out
	}
	return value
}

// differences lists the property changes from before to after.
func (d *deployment) differences(before, after map[string]any, at string) []any {
	names := sortedKeys(before)
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := []any{}
	for _, name := range names {
		old, had := before[name]
		value, has := after[name]
		path := joinPath(at, name)
		switch {
		case !had:
			out = append(out, map[string]any{"path": path, "propertyChangeType": "Create", "after": value})
		case !has:
			out = append(out, map[string]any{"path": path, "propertyChangeType": "Delete", "before": old})
		default:
			out = append(out, d.compared(path, old, value)...)
		}
	}
	return out
}

// itemize pays for reporting the members of an object or array one by one,
// each with the path above it. Without the means, the caller reports the
// change of the whole value, so long names cannot multiply the answer.
func (d *deployment) itemize(members int, path string) bool {
	return len(path) <= maxPathText && d.budget.Step(members) == nil && d.budget.Grow(members*len(path)) == nil
}

func (d *deployment) compared(path string, old, value any) []any {
	if reflect.DeepEqual(old, value) {
		return nil
	}
	if x, ok := old.(map[string]any); ok {
		if y, ok := value.(map[string]any); ok && d.itemize(len(x)+len(y), path) {
			return d.differences(x, y, path)
		}
	}
	if x, ok := old.([]any); ok {
		if y, ok := value.([]any); ok && d.itemize(len(x)+len(y), "") {
			return []any{map[string]any{"path": path, "propertyChangeType": "Array", "children": d.elements(x, y)}}
		}
	}
	return []any{map[string]any{"path": path, "propertyChangeType": "Modify", "before": old, "after": value}}
}

// elements compares arrays by position; the path of a child is its index.
func (d *deployment) elements(old, value []any) []any {
	out := []any{}
	for i := 0; i < max(len(old), len(value)); i++ {
		path := strconv.Itoa(i)
		switch {
		case i >= len(old):
			out = append(out, map[string]any{"path": path, "propertyChangeType": "Create", "after": value[i]})
		case i >= len(value):
			out = append(out, map[string]any{"path": path, "propertyChangeType": "Delete", "before": old[i]})
		default:
			children := d.compared("", old[i], value[i])
			if len(children) == 0 {
				continue
			}
			if first := children[0].(map[string]any); len(children) == 1 && first["path"] == "" {
				first["path"] = path
				out = append(out, first)
				continue
			}
			out = append(out, map[string]any{"path": path, "propertyChangeType": "Modify", "children": children})
		}
	}
	return out
}

// external is the absolute URL of a provider-relative path on this simulator.
// The path is not escaped yet; names can have letters outside ASCII.
func (q *request) external(path, version string) string {
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s%s?api-version=%s", scheme, q.r.Host, (&url.URL{Path: q.e.cfg.BasePath + path}).EscapedPath(), version)
}
