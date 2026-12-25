package dlp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// changes is a deidentifyConfig that is ready to run.
type changes struct {
	member       string // of the request
	everywhere   *byType
	fields       []fieldChange
	suppressions []suppression
	lenient      bool // a value that cannot be changed stays
}

// oneChange is a transformation with its configuration, for the reply.
type oneChange struct {
	change change
	cost   int64
	config json.RawMessage
}

// byType has the transformations of findings.
type byType struct {
	of    map[string]*oneChange
	other *oneChange // of the infoTypes without one of their own
}

func (b *byType) find(k *kind) *oneChange {
	if one := b.of[k.name]; one != nil {
		return one
	}
	return b.other
}

type fieldChange struct {
	fields    []string
	condition []condition
	whole     *oneChange
	findings  *byType
	config    json.RawMessage
}

type suppression struct {
	condition []condition
	config    json.RawMessage
}

// newChanges checks a configuration completely before anything is changed.
// table says that the item is a table, or that there is no item yet.
func newChanges(c *deidentifyConfig, member string, table, reverse bool, k *keys) (*changes, error) {
	if c == nil || (c.InfoTypeTransformations == nil) == (c.RecordTransformations == nil) {
		return nil, rest.Invalid("%s requires one of infoTypeTransformations and recordTransformations. The simulator does not change images.", member)
	}
	d := &changes{member: member}
	if h := c.TransformationErrorHandling; h != nil {
		if (h.ThrowError == nil) == (h.LeaveUntransformed == nil) {
			return nil, rest.Invalid("%s.transformationErrorHandling must have one of throwError and leaveUntransformed.", member)
		}
		d.lenient = h.LeaveUntransformed != nil
	}
	count := 0
	at := place{table: table, reverse: reverse}
	var err error
	if t := c.InfoTypeTransformations; t != nil {
		at.where = member + ".infoTypeTransformations"
		d.everywhere, err = t.prepare(at, k, &count)
		return d, err
	}
	at.where = member + ".recordTransformations"
	r := c.RecordTransformations
	switch {
	case !table:
		return nil, rest.Invalid("%s requires a table as the item.", at.where)
	case len(r.FieldTransformations)+len(r.RecordSuppressions) == 0:
		return nil, rest.Invalid("%s requires fieldTransformations or recordSuppressions.", at.where)
	case reverse && len(r.RecordSuppressions) > 0:
		return nil, rest.Invalid("%s.recordSuppressions cannot be reversed.", at.where)
	case len(r.RecordSuppressions) > maxTransformations:
		return nil, rest.Invalid("%s.recordSuppressions has more than %d elements.", at.where, maxTransformations)
	}
	base := at.where
	for i := range r.FieldTransformations {
		at.where = fmt.Sprintf("%s.fieldTransformations[%d]", base, i)
		f, err := r.FieldTransformations[i].prepare(at, k, &count)
		if err != nil {
			return nil, err
		}
		d.fields = append(d.fields, f)
	}
	for i := range r.RecordSuppressions {
		s := suppression{}
		if s.condition, err = r.RecordSuppressions[i].Condition.prepare(fmt.Sprintf("%s.recordSuppressions[%d].condition", base, i)); err != nil {
			return nil, err
		}
		if len(s.condition) == 0 {
			return nil, rest.Invalid("%s.recordSuppressions[%d] requires a condition.", base, i)
		}
		if s.config, err = json.Marshal(r.RecordSuppressions[i]); err != nil {
			return nil, err
		}
		d.suppressions = append(d.suppressions, s)
	}
	return d, nil
}

func (p *primitive) prepare(at place, k *keys, count *int) (*oneChange, error) {
	if *count++; *count > maxTransformations {
		return nil, rest.Invalid("A request can have at most %d transformations.", maxTransformations)
	}
	if p == nil {
		return nil, rest.Invalid("%s requires a primitiveTransformation.", at.where)
	}
	one := &oneChange{cost: 500}
	if p.BucketingConfig != nil {
		one.cost *= int64(len(p.BucketingConfig.Buckets))
	}
	var err error
	if one.change, err = p.change(at, k); err != nil {
		return nil, err
	}
	one.config, err = json.Marshal(p)
	return one, err
}

func (t *infoTypeTransformations) prepare(at place, k *keys, count *int) (*byType, error) {
	if len(t.Transformations) == 0 {
		return nil, rest.Invalid("%s requires transformations.", at.where)
	}
	b := &byType{of: map[string]*oneChange{}}
	base := at.where
	for i, one := range t.Transformations {
		at.where = fmt.Sprintf("%s.transformations[%d]", base, i)
		prepared, err := one.PrimitiveTransformation.prepare(at, k, count)
		if err != nil {
			return nil, err
		}
		if len(one.InfoTypes) == 0 {
			if b.other != nil {
				return nil, rest.Invalid("%s: only one transformation can be without infoTypes.", base)
			}
			b.other = prepared
		}
		if err := atMost(len(one.InfoTypes), maxInfoTypes, at.where+".infoTypes"); err != nil {
			return nil, err
		}
		for _, name := range one.InfoTypes {
			if err := name.check(at.where + ".infoTypes"); err != nil {
				return nil, err
			}
			if b.of[name.Name] != nil {
				return nil, rest.Invalid("%s: %s has more than one transformation.", base, name.Name)
			}
			b.of[name.Name] = prepared
		}
	}
	return b, nil
}

func (f *fieldTransformation) prepare(at place, k *keys, count *int) (c fieldChange, err error) {
	if len(f.Fields) == 0 || len(f.Fields) > maxColumns || (f.PrimitiveTransformation == nil) == (f.InfoTypeTransformations == nil) {
		return c, rest.Invalid("%s requires fields and one of primitiveTransformation and infoTypeTransformations.", at.where)
	}
	for _, field := range f.Fields {
		if field.Name == "" || slices.Contains(c.fields, field.Name) {
			return c, rest.Invalid("%s.fields must have different names.", at.where)
		}
		c.fields = append(c.fields, field.Name)
	}
	if c.condition, err = f.Condition.prepare(at.where + ".condition"); err != nil {
		return c, err
	}
	if f.PrimitiveTransformation != nil {
		at.cell = true
		c.whole, err = f.PrimitiveTransformation.prepare(at, k, count)
	} else {
		at.where += ".infoTypeTransformations"
		c.findings, err = f.InfoTypeTransformations.prepare(at, k, count)
	}
	if err == nil {
		c.config, err = json.Marshal(f)
	}
	return c, err
}

func (c *recordCondition) prepare(where string) ([]condition, error) {
	if c == nil {
		return nil, nil
	}
	if c.Expressions == nil || c.Expressions.Conditions == nil || len(c.Expressions.Conditions.Conditions) == 0 || len(c.Expressions.Conditions.Conditions) > maxTransformations {
		return nil, rest.Invalid("%s requires expressions with 1 to %d conditions.", where, maxTransformations)
	}
	all := c.Expressions.Conditions.Conditions
	for _, one := range all {
		if one.Field.Name == "" || one.Operator == "" || one.Operator != "EXISTS" && (one.Value == nil || !one.Value.set()) {
			return nil, rest.Invalid("%s: a condition requires a field, an operator and, except for EXISTS, a value.", where)
		}
		if one.Value != nil {
			if err := one.Value.check(where + ".value"); err != nil {
				return nil, err
			}
		}
	}
	return all, nil
}

// holds reports that a row meets all conditions. Values that have no order make
// a condition false.
func (r *record) holds(all []condition, w *work) bool {
	for _, c := range all {
		v := r.field(c.Field.Name)
		if v == nil {
			return false
		}
		if c.Operator == "EXISTS" {
			continue
		}
		if !w.spend(300) {
			return false
		}
		order, ok := compare(v, c.Value)
		switch c.Operator {
		case "EQUAL_TO":
			ok = ok && order == 0
		case "NOT_EQUAL_TO":
			ok = ok && order != 0
		case "GREATER_THAN":
			ok = ok && order > 0
		case "LESS_THAN":
			ok = ok && order < 0
		case "GREATER_THAN_OR_EQUALS":
			ok = ok && order >= 0
		case "LESS_THAN_OR_EQUALS":
			ok = ok && order <= 0
		}
		if !ok {
			return false
		}
	}
	return true
}

type (
	summary struct {
		InfoType             *foundType        `json:"infoType,omitempty"`
		Field                *fieldID          `json:"field,omitempty"`
		Transformation       json.RawMessage   `json:"transformation,omitempty"`
		FieldTransformations []json.RawMessage `json:"fieldTransformations,omitempty"`
		RecordSuppress       json.RawMessage   `json:"recordSuppress,omitempty"`
		Results              []summaryResult   `json:"results"`
		TransformedBytes     jsonwire.Int64    `json:"transformedBytes,omitempty"`
	}
	summaryResult struct {
		Count   jsonwire.Int64 `json:"count"`
		Code    string         `json:"code"`
		Details string         `json:"details,omitempty"`
	}
	overview struct {
		TransformedBytes        jsonwire.Int64 `json:"transformedBytes,omitempty"`
		TransformationSummaries []*summary     `json:"transformationSummaries,omitempty"`
	}
	// about names a summary.
	about struct {
		kind     *kind
		column   string
		suppress int // the number of a suppression, from 1
	}
)

// changing is the work on one item.
type changing struct {
	*changes
	plan      *plan
	work      *work
	text      text
	findings  int
	overview  overview
	summaries map[about]*summary
	columns   map[string][]json.RawMessage // the transformations of each field
}

// count adds a result to the summary of what it is about. reason says why the
// value could not be changed.
func (c *changing) count(what about, one *oneChange, bytes int, reason string) error {
	if reason != "" && !c.lenient {
		return rest.Invalid("A value cannot be changed as %s says: %s. transformationErrorHandling.leaveUntransformed leaves such values as they are.", c.member, reason)
	}
	s := c.summaries[what]
	if s == nil {
		s = &summary{}
		size := 200
		if what.kind != nil {
			s.InfoType = what.kind.reply()
		}
		switch {
		case what.suppress > 0:
			s.RecordSuppress = c.suppressions[what.suppress-1].config
			size += len(s.RecordSuppress)
		case what.column != "":
			s.Field, s.FieldTransformations = &fieldID{what.column}, c.columns[what.column]
			for _, config := range s.FieldTransformations {
				size += len(config)
			}
		default:
			s.Transformation = one.config
			size += len(one.config)
		}
		if !c.work.produce(size) {
			return c.work.err
		}
		c.summaries[what] = s
		c.overview.TransformationSummaries = append(c.overview.TransformationSummaries, s)
	}
	code := "SUCCESS"
	if reason != "" {
		code = "ERROR"
	} else {
		s.TransformedBytes += jsonwire.Int64(bytes)
		c.overview.TransformedBytes += jsonwire.Int64(bytes)
	}
	i := slices.IndexFunc(s.Results, func(r summaryResult) bool { return r.Code == code && r.Details == reason })
	if i < 0 {
		i = len(s.Results)
		s.Results = append(s.Results, summaryResult{Code: code, Details: reason})
	}
	s.Results[i].Count++
	return nil
}

// replace changes the findings in a text. Of two findings that overlap, the
// second one is only what the first one leaves.
func (c *changing) replace(s string, by *byType, column string, header *string, r *record) (string, error) {
	found, err := c.plan.scan(&c.text, s, header, c.work)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	at := 0
	for _, f := range found {
		one := by.find(f.kind)
		f.from = max(f.from, at)
		if one == nil || f.from >= f.to {
			continue
		}
		if c.findings++; c.findings > maxFindings {
			return "", rest.Invalid("Too many findings to de-identify. Retry with a smaller request.")
		}
		old := texted(s[f.from:f.to])
		if !c.work.spend(one.cost + int64(f.to-f.from)*20) {
			return "", c.work.err
		}
		changed, reason := one.change(&old, f.kind, r)
		if err := c.count(about{kind: f.kind, column: column}, one, f.to-f.from, reason); err != nil {
			return "", err
		}
		if reason != "" {
			continue
		}
		text := changed.String()
		if !c.work.produce(len(text)) {
			return "", c.work.err
		}
		out.WriteString(s[at:f.from])
		out.WriteString(text)
		at = f.to
	}
	out.WriteString(s[at:])
	c.work.produce(len(s))
	return out.String(), c.work.err
}

// row changes one row. Conditions and contexts see the values of the request,
// also after another transformation changed them. It returns nil for a row that
// is suppressed.
func (c *changing) row(headers []fieldID, r *record) ([]value, error) {
	for i, s := range c.suppressions {
		if r.holds(s.condition, c.work) {
			bytes := 0
			for j := range r.values {
				bytes += len(r.values[j].String())
			}
			return nil, c.count(about{suppress: i + 1}, nil, bytes, "")
		}
	}
	out := slices.Clone(r.values)
	if c.everywhere != nil {
		for i := range out {
			if err := c.cell(&out[i], c.everywhere, "", &headers[i].Name, r); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range c.fields {
		if !r.holds(f.condition, c.work) {
			continue
		}
		for _, name := range f.fields {
			v := &out[r.columns[name]]
			if !v.set() {
				continue
			}
			if f.findings != nil {
				if err := c.cell(v, f.findings, name, &name, r); err != nil {
					return nil, err
				}
				continue
			}
			size := len(v.String())
			if !c.work.spend(f.whole.cost + int64(size)*20) {
				return nil, c.work.err
			}
			changed, reason := f.whole.change(v, nil, r)
			if err := c.count(about{column: name}, f.whole, size, reason); err != nil {
				return nil, err
			}
			if reason == "" {
				*v = changed
			}
		}
	}
	for i := range out {
		c.work.produce(30 + len(out[i].String()))
	}
	return out, c.work.err
}

func (c *changing) cell(v *value, by *byType, column string, header *string, r *record) error {
	if !v.set() {
		return nil
	}
	old := v.String()
	text, err := c.replace(old, by, column, header, r)
	if err == nil && text != old { // so that a number without a finding stays one
		*v = texted(text)
	}
	return err
}

func (c *changing) item(given *contentItem) (*contentItem, error) {
	if given.Table == nil {
		text, err := c.replace(given.plain(), c.everywhere, "", nil, nil)
		if given.ByteItem != nil {
			return &contentItem{ByteItem: &byteItem{Type: given.ByteItem.Type, Data: []byte(text)}}, err
		}
		return &contentItem{Value: &text}, err
	}
	headers := given.Table.Headers
	r := &record{columns: map[string]int{}}
	for i, h := range headers {
		r.columns[h.Name] = i
	}
	c.columns = map[string][]json.RawMessage{}
	for _, f := range c.fields {
		for _, name := range f.fields {
			if _, known := r.columns[name]; !known {
				return nil, rest.Invalid("%s.recordTransformations names a field that the table does not have.", c.member)
			}
			c.columns[name] = append(c.columns[name], f.config)
		}
	}
	out := &table{Headers: headers}
	for i := range given.Table.Rows {
		r.row, r.values = i, given.Table.Rows[i].Values
		values, err := c.row(headers, r)
		if err != nil {
			return nil, err
		}
		if values != nil {
			out.Rows = append(out.Rows, row{values})
		}
	}
	return &contentItem{Table: out}, nil
}

func (e *Engine) deidentify(q *rest.Request) (any, error) {
	var given struct {
		DeidentifyConfig       *deidentifyConfig `json:"deidentifyConfig"`
		DeidentifyTemplateName string            `json:"deidentifyTemplateName"`
		InspectConfig          *inspectConfig    `json:"inspectConfig"`
		InspectTemplateName    string            `json:"inspectTemplateName"`
		Item                   *contentItem      `json:"item"`
		LocationID             string            `json:"locationId"` // documented to have no effect
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	return e.change(q, given.Item, given.InspectConfig, given.InspectTemplateName, given.DeidentifyConfig, "deidentify", given.DeidentifyTemplateName)
}

func (e *Engine) reidentify(q *rest.Request) (any, error) {
	var given struct {
		ReidentifyConfig       *deidentifyConfig `json:"reidentifyConfig"`
		ReidentifyTemplateName string            `json:"reidentifyTemplateName"`
		InspectConfig          *inspectConfig    `json:"inspectConfig"`
		InspectTemplateName    string            `json:"inspectTemplateName"`
		Item                   *contentItem      `json:"item"`
		LocationID             string            `json:"locationId"`
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	return e.change(q, given.Item, given.InspectConfig, given.InspectTemplateName, given.ReidentifyConfig, "reidentify", given.ReidentifyTemplateName)
}

func (e *Engine) change(q *rest.Request, item *contentItem, inspect *inspectConfig, inspectTemplate string, config *deidentifyConfig, verb, template string) (any, error) {
	if err := item.check(); err != nil {
		return nil, err
	}
	inspect, err := withTemplate(e, q, &inspectTemplates, "inspectTemplateName", inspectTemplate, inspect)
	if err != nil {
		return nil, err
	}
	if config, err = withTemplate(e, q, &deidentifyTemplates, verb+"TemplateName", template, config); err != nil {
		return nil, err
	}
	return e.about(q.Context, func(w *work) (any, error) {
		reverse := verb == "reidentify"
		d, err := newChanges(config, verb+"Config", item.Table != nil, reverse, &keys{transient: map[string][]byte{}})
		if err != nil {
			return nil, err
		}
		c := &changing{changes: d, work: w, summaries: map[about]*summary{}}
		if err := c.look(inspect, reverse); err != nil {
			return nil, err
		}
		changed, err := c.item(item)
		return map[string]any{"item": changed, "overview": c.overview}, err
	})
}

// look prepares the inspection, which transformations of whole cells do not need.
func (c *changing) look(inspect *inspectConfig, reverse bool) error {
	uses := []*byType{}
	if c.everywhere != nil {
		uses = append(uses, c.everywhere)
	}
	for _, f := range c.fields {
		if f.findings != nil {
			uses = append(uses, f.findings)
		}
	}
	if len(uses) == 0 {
		return nil
	}
	p, err := newPlan(inspect)
	if err != nil {
		return err
	}
	if reverse && !slices.ContainsFunc(p.custom, func(one *custom) bool { return one.surrogate }) {
		return rest.Invalid("inspectConfig requires customInfoTypes with a surrogateType, by which the surrogates in a text are found.")
	}
	for _, use := range uses {
		for name := range use.of {
			if k := p.kind(name); k == nil || !k.reported {
				return rest.Invalid("%s has a transformation for %s, which is not an infoType of inspectConfig.", c.member, name)
			}
		}
	}
	c.plan = p
	return nil
}
