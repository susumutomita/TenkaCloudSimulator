package arm

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

// policyField is a resolved field name of a policy rule: a tag, a common
// member such as location, or an alias.
type policyField struct {
	name     string
	tag      string // set for one tag
	location bool
	bt       *boundType // the only type that an alias applies to
	steps    []policyStep
	schema   *Schema // of the member or, after "[*]", of its elements
	fixed    bool    // the member is server-owned
	computed bool    // an expression gave the name
}

// shown is the name for error messages, which never repeat a computed value.
func (f policyField) shown() string {
	if f.computed {
		return "(computed)"
	}
	return f.name
}

// policyStep descends into one member and, for "[*]", into its elements.
type policyStep struct {
	name string
	each bool
}

// policyFields are the members that every type may have.
var policyFields = map[string]string{"name": "name", "fullname": "fullName", "kind": "kind", "type": "type", "location": "location", "id": "id", "tags": "tags",
	"identity.type": "identity.type", "identity.userassignedidentities": "identity.userAssignedIdentities",
	"extendedlocation": "extendedLocation", "extendedlocation.name": "extendedLocation.name", "extendedlocation.type": "extendedLocation.type"}

// policyField resolves a field name. Azure publishes its aliases as a list.
// The simulator derives them from the official definition of each type: an
// alias names the members below the resource, and "properties" is implied.
func (e *Engine) policyField(name string) (policyField, error) {
	field := policyField{name: name}
	if len(name) > policyFieldLength {
		return field, invalidRule("a field name has at most %d characters.", policyFieldLength)
	}
	lower := strings.ToLower(name)
	if path, ok := policyFields[lower]; ok {
		for _, part := range strings.Split(path, ".") {
			field.steps = append(field.steps, policyStep{name: part})
		}
		field.location, field.fixed = lower == "location", lower != "tags" && lower != "location"
		return field, nil
	}
	if strings.HasPrefix(lower, "tags.") {
		field.tag = name[len("tags."):]
	} else if strings.HasPrefix(lower, "tags[") && strings.HasSuffix(name, "]") {
		field.tag = name[len("tags[") : len(name)-1]
		if len(field.tag) > 1 && field.tag[0] == '\'' && strings.HasSuffix(field.tag, "'") {
			field.tag = strings.ReplaceAll(field.tag[1:len(field.tag)-1], "''", "'")
		}
	}
	if field.tag != "" {
		return field, nil
	}
	at := strings.LastIndex(name, "/")
	if at < 0 {
		return field, invalidRule("the field '%s' is neither a common field, a tag nor an alias.", name)
	}
	if field.bt = e.types[lower[:at]]; field.bt == nil || field.bt.group {
		return field, fail(400, "InvalidPolicyAlias", "The policy rule is invalid. The simulator has no resource type for the alias '%s'.", name)
	}
	m := field.bt.provider.model
	schema := &Schema{Ref: field.bt.response}
	for _, part := range strings.Split(name[at+1:], ".") {
		part, each := strings.CutSuffix(part, "[*]")
		member, next := m.member(schema, part)
		if next == nil {
			if inner, properties := m.member(schema, "properties"); properties != nil {
				if member, next = m.member(properties, part); next != nil {
					field.steps = append(field.steps, policyStep{name: inner})
				}
			}
		}
		if next != nil {
			field.fixed = field.fixed || readOnly(next, m.resolve(next))
			schema = next
			if each {
				schema = m.resolve(next).Items
				if schema == nil && m.resolve(next).Type == "" {
					schema = &Schema{}
				}
			}
		}
		if next == nil || schema == nil {
			return field, fail(400, "InvalidPolicyAlias", "The policy rule is invalid. The field '%s' does not exist as an alias of the resource type '%s'.", name, field.bt.full)
		}
		field.steps = append(field.steps, policyStep{member, each})
	}
	field.schema = schema
	return field, nil
}

// member finds a member of a definition or of its subtypes by name, without
// case. Members of a free-form object have an empty schema.
func (m *Model) member(property *Schema, name string) (string, *Schema) {
	s := m.resolve(property)
	if s == nil || name == "" {
		return "", nil
	}
	views := []view{m.merged(s)}
	for _, kind := range sortedKeys(s.Subtypes) {
		views = append(views, m.merged(m.Definitions[s.Subtypes[kind]]))
	}
	known := false
	for _, v := range views {
		if field := v.properties[name]; field != nil {
			return name, field
		}
		for _, official := range sortedKeys(v.properties) {
			known = true
			if strings.EqualFold(official, name) {
				return official, v.properties[official]
			}
		}
	}
	switch {
	case s.additional != nil:
		return name, s.additional
	case s.openMap || !known && s.Items == nil && (s.Type == "" || s.Type == "object"):
		return name, &Schema{}
	}
	return "", nil
}

// named resolves a field name that may be an expression.
func (c *policyCase) named(operand any) (policyField, error) {
	value, err := c.resolve(operand)
	if err != nil {
		return policyField{}, err
	}
	name, ok := value.(string)
	if !ok {
		return policyField{}, expression.Errorf("A field name must be a string.")
	}
	if field, ok := c.fields[name]; ok {
		return field, nil
	}
	// A computed name is looked up in the definitions of its type.
	if err := c.budget.Step(200); err != nil {
		return policyField{}, err
	}
	field, err := c.e.policyField(name)
	if err != nil {
		return field, expression.Errorf("The computed name is not that of a field or alias that the simulator knows.")
	}
	field.computed = true
	return field, nil
}

// policyPick is one selected value and the array members on its path.
type policyPick struct {
	value any
	at    map[string]int
}

// choose selects the values of a field in the evaluated resource. An alias of
// another type selects nothing.
func (c *policyCase) choose(field policyField) ([]policyPick, error) {
	var out []policyPick
	if field.tag != "" {
		tags, _ := c.subject.content["tags"].(map[string]any)
		value, _ := expression.Property(tags, field.tag)
		return []policyPick{{value: value}}, c.budget.Step(1 + len(tags)/32)
	}
	var root any = c.subject.content
	if field.bt != nil && field.bt != c.subject.bt {
		root = nil
	}
	err := c.descend(root, field.steps, "", nil, &out)
	if field.location && err == nil {
		if location, ok := out[0].value.(string); ok {
			out[0].value = normalizeLocation(location)
		}
	}
	return out, err
}

func (c *policyCase) descend(value any, steps []policyStep, path string, at map[string]int, out *[]policyPick) error {
	if err := c.budget.Step(1); err != nil {
		return err
	}
	if len(steps) == 0 {
		*out = append(*out, policyPick{value, at})
		return nil
	}
	object, _ := value.(map[string]any)
	if err := c.budget.Step(len(object) / 32); err != nil {
		return err
	}
	next, _ := expression.Property(object, steps[0].name)
	path += "." + strings.ToLower(steps[0].name)
	if !steps[0].each {
		return c.descend(next, steps[1:], path, at, out)
	}
	path += "[*]"
	items, _ := next.([]any)
	first, end := 0, len(items)
	if pinned, ok := c.pins[path]; ok {
		first, end = min(pinned, end), min(pinned+1, end)
	}
	for i := first; i < end; i++ {
		position := map[string]int{path: i}
		for outer, n := range at {
			position[outer] = n
		}
		if err := c.descend(items[i], steps[1:], path, position, out); err != nil {
			return err
		}
	}
	return nil
}

func listed(picks []policyPick) []any {
	out := make([]any, len(picks))
	for i, p := range picks {
		out[i] = p.value
	}
	return out
}

// values are the values that a field condition must hold for.
func (c *policyCase) values(field policyField) ([]any, error) {
	picks, err := c.choose(field)
	return listed(picks), err
}

// fieldValue is the result of field(): an array for "[*]" aliases, and an
// empty string for a missing member.
func (c *policyCase) fieldValue(field policyField) (any, error) {
	values, err := c.values(field)
	if err != nil {
		return nil, err
	}
	for _, step := range field.steps {
		if step.each {
			return values, nil
		}
	}
	if values[0] == nil {
		return "", nil
	}
	return values[0], nil
}

// policyEdit is one change that a matching append or modify policy requests.
type policyEdit struct {
	use       *policyUse
	field     policyField
	operation string // append, add, addorreplace or remove
	value     any
	conflict  string // the conflictEffect: deny, audit or disabled
}

// key groups the edits of one member.
func (e policyEdit) key() string {
	if e.field.tag != "" {
		return "tags." + strings.ToLower(e.field.tag)
	}
	return strings.ToLower(e.field.name)
}

// extends reports whether the edit adds a member to an array.
func (e policyEdit) extends() bool {
	return len(e.field.steps) > 0 && e.field.steps[len(e.field.steps)-1].each && e.operation != "addorreplace"
}

// probe is a document that holds only the changed member, for the checks that
// a request with that member would meet.
func (e policyEdit) probe(content map[string]any) map[string]any {
	if e.field.tag != "" {
		return map[string]any{"tags": content["tags"]}
	}
	path := []string{}
	for _, step := range e.field.steps {
		path = append(path, step.name)
	}
	out := map[string]any{}
	assign(out, strings.Join(path, "."), e.value)
	return out
}

// apply changes the content of the subject, or explains why it cannot.
func (c *policyCase) apply(e policyEdit) (string, error) {
	content := c.subject.content
	model := c.subject.bt.provider.model
	if e.field.tag != "" || e.key() == "tags" || e.field.location {
		name, official := model.member(&Schema{Ref: c.subject.bt.response}, strings.ToLower(strings.SplitN(e.key(), ".", 2)[0]))
		if official == nil || readOnly(official, model.resolve(official)) {
			return "the resource type has no writable member '" + name + "'", nil
		}
		if e.field.tag == "" {
			return c.set(content, e.key(), official, e)
		}
		tags, _ := content["tags"].(map[string]any)
		copied := map[string]any{}
		name = e.field.tag
		for tag, value := range tags {
			copied[tag] = value
			if strings.EqualFold(tag, name) {
				name = tag
			}
		}
		content["tags"] = copied
		if e.operation == "remove" {
			delete(copied, name)
			return "", nil
		}
		return c.set(copied, name, &Schema{Type: "string"}, e)
	}
	if e.field.bt == nil || e.field.fixed {
		return "the field cannot be changed", nil
	}
	if e.field.bt != c.subject.bt {
		return "the alias belongs to another resource type", nil
	}
	return c.place(content, e.field.steps, e)
}

// place walks to the member of an alias and sets it.
func (c *policyCase) place(parent map[string]any, steps []policyStep, e policyEdit) (string, error) {
	if err := c.budget.Step(1); err != nil {
		return "", err
	}
	step := steps[0]
	if len(steps) == 1 && !step.each {
		return c.set(parent, step.name, e.field.schema, e)
	}
	if !step.each {
		next, ok := parent[step.name].(map[string]any)
		if !ok {
			// A modify operation leaves out what the request left out.
			if e.operation != "append" && step.name != "properties" {
				return "", nil
			}
		}
		// The previous document may share the value, so only a copy changes.
		copied := maps.Clone(next)
		if copied == nil {
			copied = map[string]any{}
		}
		parent[step.name] = copied
		return c.place(copied, steps[1:], e)
	}
	items, _ := parent[step.name].([]any)
	if len(steps) == 1 {
		value, problem := c.typed(e.field.schema, e.value)
		if problem != "" {
			return problem, nil
		}
		if e.operation == "addorreplace" {
			items = nil
		}
		if found, err := c.among(value, items); err != nil || found {
			return "", err
		}
		parent[step.name] = append(slices.Clone(items), value)
		return "", nil
	}
	if len(items) == 0 {
		return "", nil
	}
	items = slices.Clone(items)
	parent[step.name] = items
	for i, item := range items {
		if object, ok := item.(map[string]any); ok {
			copied := maps.Clone(object)
			items[i] = copied
			if problem, err := c.place(copied, steps[1:], e); problem != "" || err != nil {
				return problem, err
			}
		}
	}
	return "", nil
}

// set writes one member. Only addOrReplace changes a different value.
func (c *policyCase) set(parent map[string]any, name string, schema *Schema, e policyEdit) (string, error) {
	value, problem := c.typed(schema, e.value)
	if problem != "" {
		return problem, nil
	}
	if existing := parent[name]; existing != nil && e.operation != "addorreplace" {
		same, err := c.same(existing, value)
		if err != nil || same {
			return "", err
		}
		return "the request has another value for the field", nil
	}
	parent[name] = value
	return "", nil
}

// typed checks a policy value against the definition of its member.
func (c *policyCase) typed(schema *Schema, value any) (any, string) {
	encoded, err := c.budget.Encode(value)
	if err != nil {
		return nil, "the value is too large"
	}
	parser := json.NewDecoder(bytes.NewReader([]byte(encoded)))
	parser.UseNumber()
	var raw any
	if err := parser.Decode(&raw); err != nil {
		return nil, "the value is not JSON"
	}
	out, err := (&decoder{model: c.subject.bt.provider.model, large: true}).decode(schema, raw, "", 0)
	if err != nil {
		return nil, "the value does not have the type of the field"
	}
	return out, ""
}
