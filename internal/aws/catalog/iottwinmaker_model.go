package catalog

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS IoT TwinMaker component types, entities and static property values.
// Component types and entities are rows of aws_catalog_resources under their
// workspace, so tags, Region isolation and the workspace's child check are
// shared with the generic catalog. Every operation reads and writes the rows
// it depends on inside one transaction.

const tmModel = "iottwinmaker"

// Quotas from the AWS IoT TwinMaker endpoints and quotas page.
const (
	tmMaxComponentTypes = 1000  // component types per workspace
	tmMaxEntities       = 50000 // entities per workspace
	tmMaxComponents     = 30    // components per entity
	tmMaxProperties     = 800   // properties per component type or component
	tmMaxParents        = 10    // parent component types per child component type
	tmMaxTypeDepth      = 10    // depth of the component type hierarchy
	tmMaxEntityDepth    = 30    // depth of the entity hierarchy
	tmDefaultPage       = 25    // documented default of maxResults
	tmRoot              = "$ROOT"
)

func tmMissing(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: what + " does not exist."}
}

func (q *request) tmWorkspaceARN(ws string) string {
	return "arn:aws:iottwinmaker:" + q.region + ":" + q.e.cfg.Account + ":workspace/" + ws
}

func (q *request) tmTypeARN(ws, id string) string {
	return q.tmWorkspaceARN(ws) + "/component-type/" + id
}

func (q *request) tmEntityARN(ws, id string) string {
	return q.tmWorkspaceARN(ws) + "/entity/" + id
}

func tmString(value any) string {
	text, _ := value.(string)
	return text
}

// tmAuthorize checks the action on each ARN in order, as the service
// authorization reference lists every resource type for these actions.
func (q *request) tmAuthorize(arns ...string) error {
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) tmWorkspace(tx querier, ws string) (row, error) {
	r, err := findBy(tx, tmModel, q.region, "workspace", "", ws, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, tmMissing("The workspace " + ws)
	}
	return r, err
}

func (q *request) tmRow(tx querier, ws, kind, id string) (row, error) {
	r, err := findBy(tx, tmModel, q.region, kind, ws, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		name := map[string]string{"componentType": "The component type ", "entity": "The entity "}[kind]
		return row{}, tmMissing(name + id)
	}
	return r, err
}

// tmNormalize turns a decoded input value into the form it has after a
// round trip through SQLite, so stored and new values compare alike.
func tmNormalize(value any) (any, error) {
	raw, err := json.Marshal(stored(value))
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out any
	err = decoder.Decode(&out)
	return out, err
}

func tmCanonical(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

// tmText refuses control characters; JSON decoding already replaced any
// invalid UTF-8.
func tmText(text, at string) error {
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return invalid("%s must not contain control characters.", at)
		}
	}
	return nil
}

// tmCheckType validates a DataType. A LIST or MAP without nestedType accepts
// elements of any type.
func tmCheckType(dt map[string]any, at string, depth int) error {
	if depth > 8 {
		return invalid("%s nests data types deeper than the simulator's 8 levels.", at)
	}
	kind := tmString(dt["type"]) // the model's Type enum is checked on decoding
	if nested, ok := dt["nestedType"].(map[string]any); ok {
		if kind != "LIST" && kind != "MAP" {
			return invalid("%s.nestedType applies only to LIST and MAP.", at)
		}
		if err := tmCheckType(nested, at+".nestedType", depth+1); err != nil {
			return err
		}
	}
	if _, ok := dt["relationship"]; ok && kind != "RELATIONSHIP" {
		return invalid("%s.relationship applies only to RELATIONSHIP.", at)
	}
	if unit, ok := dt["unitOfMeasure"].(string); ok {
		if err := tmText(unit, at+".unitOfMeasure"); err != nil {
			return err
		}
	}
	allowed, _ := dt["allowedValues"].([]any)
	for i, value := range allowed {
		if err := tmCheckValue(value, map[string]any{"type": kind, "nestedType": dt["nestedType"]}, fmt.Sprintf("%s.allowedValues[%d]", at, i), nil); err != nil {
			return err
		}
	}
	return nil
}

var tmValueMembers = map[string]string{"STRING": "stringValue", "LONG": "longValue", "BOOLEAN": "booleanValue", "INTEGER": "integerValue",
	"DOUBLE": "doubleValue", "LIST": "listValue", "MAP": "mapValue", "RELATIONSHIP": "relationshipValue"}

// tmRef is a relationship target that must exist when the value is stored.
type tmRef struct{ entity, component, at string }

// tmCheckValue validates a normalized DataValue against a DataType and
// collects its relationship targets.
func tmCheckValue(value any, dt map[string]any, at string, refs *[]tmRef) error {
	object, ok := value.(map[string]any)
	if !ok || len(object) != 1 {
		return invalid("%s must set exactly one value member.", at)
	}
	if _, ok := object["expression"]; ok {
		return invalid("%s: parameter expressions are not evaluated by the simulator.", at)
	}
	kind := tmString(dt["type"])
	member := tmValueMembers[kind]
	raw, ok := object[member]
	if !ok {
		return invalid("%s must be a %s for data type %s.", at, member, kind)
	}
	switch kind {
	case "STRING":
		if err := tmText(tmString(raw), at); err != nil {
			return err
		}
	case "INTEGER", "LONG":
		number, _ := raw.(json.Number)
		n, err := strconv.ParseInt(string(number), 10, 64)
		if err != nil || kind == "INTEGER" && (n < math.MinInt32 || n > math.MaxInt32) {
			return invalid("%s must be an integer in the range of %s.", at, kind)
		}
	case "LIST":
		nested, typed := dt["nestedType"].(map[string]any)
		for i, item := range raw.([]any) {
			if !typed {
				nested = tmAnyType(item)
			}
			if err := tmCheckValue(item, nested, fmt.Sprintf("%s[%d]", at, i), refs); err != nil {
				return err
			}
		}
	case "MAP":
		nested, typed := dt["nestedType"].(map[string]any)
		for key, item := range raw.(map[string]any) {
			if err := tmText(key, at+" key"); err != nil {
				return err
			}
			if !typed {
				nested = tmAnyType(item)
			}
			if err := tmCheckValue(item, nested, at+"."+key, refs); err != nil {
				return err
			}
		}
	case "RELATIONSHIP":
		target := raw.(map[string]any)
		entity := tmString(target["targetEntityId"])
		if entity == "" {
			return invalid("%s.targetEntityId is required.", at)
		}
		if refs != nil {
			*refs = append(*refs, tmRef{entity, tmString(target["targetComponentName"]), at})
		}
	}
	if allowed, _ := dt["allowedValues"].([]any); len(allowed) > 0 {
		canonical := tmCanonical(value)
		if !slices.ContainsFunc(allowed, func(a any) bool { return tmCanonical(a) == canonical }) {
			return invalid("%s is not one of the allowed values of its data type.", at)
		}
	}
	return nil
}

// tmAnyType names the data type of an element whose collection has no
// nestedType, so the element is still checked as a well-formed DataValue.
func tmAnyType(value any) map[string]any {
	if object, ok := value.(map[string]any); ok && len(object) == 1 {
		for kind, member := range tmValueMembers {
			if _, ok := object[member]; ok {
				return map[string]any{"type": kind}
			}
		}
	}
	return map[string]any{"type": "STRING"}
}

// tmProp is one effective property definition of a component type.
type tmProp struct {
	def       map[string]any
	inherited bool
	origin    string
}

func (q *request) tmTypes(tx querier, ws string) (map[string]row, error) {
	rows, err := list(tx, tmModel, q.region, "componentType", ws)
	if err != nil {
		return nil, err
	}
	out := make(map[string]row, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out, nil
}

// tmEffective resolves the property definitions of a component type with
// those inherited through extendsFrom. A name declared by two different
// component types on one inheritance path is refused.
func tmEffective(types map[string]row, id string, depth int, path []string) (map[string]tmProp, error) {
	if slices.Contains(path, id) {
		return nil, invalid("Component type %s would extend itself.", id)
	}
	if depth > tmMaxTypeDepth {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("The component type hierarchy may be at most %d deep.", tmMaxTypeDepth)}
	}
	r, ok := types[id]
	if !ok {
		return nil, invalid("Component type %s does not exist in the workspace.", id)
	}
	out := map[string]tmProp{}
	own, _ := r.Document["propertyDefinitions"].(map[string]any)
	for name, def := range own {
		out[name] = tmProp{def: def.(map[string]any), origin: id}
	}
	parents, _ := r.Document["extendsFrom"].([]any)
	for _, parent := range parents {
		inherited, err := tmEffective(types, tmString(parent), depth+1, append(path, id))
		if err != nil {
			return nil, err
		}
		for name, prop := range inherited {
			if have, ok := out[name]; ok && have.origin != prop.origin {
				return nil, invalid("Property %s of component type %s is also defined by %s.", name, have.origin, prop.origin)
			}
			prop.inherited = true
			out[name] = prop
		}
	}
	if len(out) > tmMaxProperties {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A component type may have at most %d properties.", tmMaxProperties)}
	}
	return out, nil
}

// tmAbstract follows the user guide: a property stored externally without a
// function to retrieve it makes the component type abstract. The simulator
// accepts no functions, so any such property does.
func tmAbstract(props map[string]tmProp) bool {
	for _, p := range props {
		if b, _ := p.def["isStoredExternally"].(bool); b {
			return true
		}
	}
	return false
}

func tmDefinitionResponse(p tmProp) map[string]any {
	out := map[string]any{"dataType": p.def["dataType"], "isInherited": p.inherited, "isFinal": false, "isImported": false}
	for _, flag := range []string{"isTimeSeries", "isRequiredInEntity", "isExternalId", "isStoredExternally"} {
		b, _ := p.def[flag].(bool)
		out[flag] = b
	}
	for _, member := range []string{"defaultValue", "configuration", "displayName"} {
		if v, ok := p.def[member]; ok {
			out[member] = v
		}
	}
	return out
}

// tmCheckDefinitions validates the propertyDefinitions member of a create
// or update and returns it normalized for storage.
func tmCheckDefinitions(raw any) (map[string]any, error) {
	defs := map[string]any{}
	input, _ := raw.(map[string]any)
	if len(input) > tmMaxProperties {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A component type may have at most %d properties.", tmMaxProperties)}
	}
	for name, value := range input {
		normalized, err := tmNormalize(value)
		if err != nil {
			return nil, err
		}
		def := normalized.(map[string]any)
		at := "propertyDefinitions." + name
		if b, _ := def["isTimeSeries"].(bool); b {
			return nil, invalid("%s: time-series properties are not supported by the simulator.", at)
		}
		dt, ok := def["dataType"].(map[string]any)
		if !ok {
			return nil, invalid("%s.dataType is required.", at)
		}
		if err := tmCheckType(dt, at+".dataType", 0); err != nil {
			return nil, err
		}
		if value, ok := def["defaultValue"]; ok {
			if err := tmCheckValue(value, dt, at+".defaultValue", nil); err != nil {
				return nil, err
			}
		}
		if text, ok := def["displayName"].(string); ok {
			if err := tmText(text, at+".displayName"); err != nil {
				return nil, err
			}
		}
		config, _ := def["configuration"].(map[string]any)
		for key, v := range config {
			if err := tmText(key+tmString(v), at+".configuration"); err != nil {
				return nil, err
			}
		}
		defs[name] = def
	}
	return defs, nil
}

// tmRefuseUnsupported refuses component type members that need a data
// connector, a composite or a property group the simulator does not serve.
func tmRefuseUnsupported(input map[string]any, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported by the simulator.", member)
		}
	}
	return nil
}

func tmCheckExtends(raw any) ([]any, error) {
	parents, _ := raw.([]any)
	if len(parents) > tmMaxParents {
		return nil, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A component type may extend at most %d component types.", tmMaxParents)}
	}
	seen := map[string]bool{}
	out := []any{}
	for _, p := range parents {
		id := tmString(p)
		if seen[id] {
			return nil, invalid("extendsFrom names %s twice.", id)
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// tmRevalidate checks every entity component whose component type is one of
// changed or extends one of them against the new definitions.
func (q *request) tmRevalidate(tx querier, ws string, types map[string]row) error {
	for id := range types {
		if _, err := tmEffective(types, id, 0, nil); err != nil {
			return err
		}
	}
	entities, err := list(tx, tmModel, q.region, "entity", ws)
	if err != nil {
		return err
	}
	for _, e := range entities {
		if err := q.tmCheckEntity(tx, ws, e.ID, e.Document, types); err != nil {
			var f *fault
			if errors.As(err, &f) {
				return invalid("Entity %s would no longer be valid: %s", e.ID, f.message)
			}
			return err
		}
	}
	return nil
}

func tmCreateComponentType(q *request) (map[string]any, error) {
	ws, id := tmString(q.input["workspaceId"]), tmString(q.input["componentTypeId"])
	if err := q.tmAuthorize(q.tmWorkspaceARN(ws)); err != nil {
		return nil, err
	}
	if err := tmRefuseUnsupported(q.input, "functions", "compositeComponentTypes", "propertyGroups"); err != nil {
		return nil, err
	}
	defs, err := tmCheckDefinitions(q.input["propertyDefinitions"])
	if err != nil {
		return nil, err
	}
	parents, err := tmCheckExtends(q.input["extendsFrom"])
	if err != nil {
		return nil, err
	}
	if err := q.tmTextMembers("description", "componentTypeName"); err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	arn := q.tmTypeARN(ws, id)
	doc := map[string]any{"workspaceId": ws, "componentTypeId": id, "arn": arn, "propertyDefinitions": defs, "extendsFrom": parents,
		"isSingleton": q.input["isSingleton"] == true, "creationDateTime": now, "updateDateTime": now}
	for _, member := range []string{"description", "componentTypeName"} {
		if v, ok := q.input[member]; ok {
			doc[member] = v
		}
	}
	tags, err := tmTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		types, err := q.tmTypes(tx, ws)
		if err != nil {
			return err
		}
		// A duplicate ID fails the insert below as a conflict.
		if len(types) >= tmMaxComponentTypes {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A workspace may have at most %d component types.", tmMaxComponentTypes)}
		}
		r := row{Service: tmModel, Region: q.region, Kind: "componentType", Parent: ws, ID: id, Name: id, ARN: arn, Document: doc, Tags: tags}
		types[id] = r
		if _, err := tmEffective(types, id, 0, nil); err != nil {
			return err
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"arn": arn, "creationDateTime": now, "state": "CREATING"})
}

func tmTags(raw any) (map[string]string, error) {
	tags := map[string]string{}
	input, _ := raw.(map[string]any)
	for k, v := range input {
		if err := tmText(k+tmString(v), "tags"); err != nil {
			return nil, err
		}
		tags[k] = tmString(v)
	}
	return tags, nil
}

func (q *request) tmTextMembers(members ...string) error {
	for _, member := range members {
		if text, ok := q.input[member].(string); ok {
			if err := tmText(text, member); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *request) tmTypeTarget() (string, string, error) {
	ws, id := tmString(q.input["workspaceId"]), tmString(q.input["componentTypeId"])
	return ws, id, q.tmAuthorize(q.tmWorkspaceARN(ws), q.tmTypeARN(ws, id))
}

func tmGetComponentType(q *request) (map[string]any, error) {
	ws, id, err := q.tmTypeTarget()
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.tmWorkspace(tx, ws); err != nil {
		return nil, err
	}
	types, err := q.tmTypes(tx, ws)
	if err != nil {
		return nil, err
	}
	r, ok := types[id]
	if !ok {
		return nil, tmMissing("The component type " + id)
	}
	props, err := tmEffective(types, id, 0, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"status": map[string]any{"state": "ACTIVE"}, "isAbstract": tmAbstract(props), "isSchemaInitialized": false}
	for _, member := range []string{"workspaceId", "componentTypeId", "arn", "description", "componentTypeName", "isSingleton", "extendsFrom", "creationDateTime", "updateDateTime"} {
		if v, ok := r.Document[member]; ok {
			out[member] = v
		}
	}
	defs := map[string]any{}
	for name, p := range props {
		defs[name] = tmDefinitionResponse(p)
	}
	out["propertyDefinitions"] = defs
	return q.tmOutput(out)
}

func tmUpdateComponentType(q *request) (map[string]any, error) {
	ws, id, err := q.tmTypeTarget()
	if err != nil {
		return nil, err
	}
	if err := tmRefuseUnsupported(q.input, "functions", "compositeComponentTypes", "propertyGroups"); err != nil {
		return nil, err
	}
	if err := q.tmTextMembers("description", "componentTypeName"); err != nil {
		return nil, err
	}
	changes := map[string]any{}
	if raw, ok := q.input["propertyDefinitions"]; ok {
		if changes["propertyDefinitions"], err = tmCheckDefinitions(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := q.input["extendsFrom"]; ok {
		if changes["extendsFrom"], err = tmCheckExtends(raw); err != nil {
			return nil, err
		}
	}
	for _, member := range []string{"description", "componentTypeName", "isSingleton"} {
		if v, ok := q.input[member]; ok {
			changes[member] = v
		}
	}
	var arn string
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		types, err := q.tmTypes(tx, ws)
		if err != nil {
			return err
		}
		r, ok := types[id]
		if !ok {
			return tmMissing("The component type " + id)
		}
		for k, v := range changes {
			r.Document[k] = v
		}
		r.Document["updateDateTime"] = q.now().Format(time.RFC3339Nano)
		types[id] = r
		if err := q.tmRevalidate(tx, ws, types); err != nil {
			return err
		}
		arn = r.ARN
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"workspaceId": ws, "arn": arn, "componentTypeId": id, "state": "UPDATING"})
}

func tmDeleteComponentType(q *request) (map[string]any, error) {
	ws, id, err := q.tmTypeTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		types, err := q.tmTypes(tx, ws)
		if err != nil {
			return err
		}
		r, ok := types[id]
		if !ok {
			return tmMissing("The component type " + id)
		}
		for _, other := range types {
			if parents, _ := other.Document["extendsFrom"].([]any); slices.Contains(parents, any(id)) {
				return invalid("Component type %s extends %s; delete or change it first.", other.ID, id)
			}
		}
		entities, err := list(tx, tmModel, q.region, "entity", ws)
		if err != nil {
			return err
		}
		for _, e := range entities {
			for name, c := range tmComponents(e.Document) {
				if tmString(c["componentTypeId"]) == id {
					return invalid("Component %s of entity %s uses %s; remove it first.", name, e.ID, id)
				}
			}
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"state": "DELETING"})
}

func tmComponents(doc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	components, _ := doc["components"].(map[string]any)
	for name, c := range components {
		out[name], _ = c.(map[string]any)
	}
	return out
}

// tmPage reads the page size and the opaque continuation of a native list.
// A token carries the sequence number or name of the last item returned,
// prefixed with a digest of the operation, Region and list scope.
func (q *request) tmPage(scope string) (int, string, error) {
	size := tmDefaultPage
	if n, ok := Number(q.input["maxResults"]); ok && n > 0 {
		size = int(n)
	}
	token, ok := q.input["nextToken"].(string)
	if !ok {
		return size, "", nil
	}
	digest := pageDigest(q.op.Name, q.region, scope)
	after, found := strings.CutPrefix(token, digest)
	raw, err := base64.RawURLEncoding.DecodeString(after)
	if !found || err != nil || len(raw) == 0 {
		return 0, "", invalid("The nextToken does not belong to this list.")
	}
	return size, string(raw), nil
}

func (q *request) tmToken(scope, last string) string {
	return pageDigest(q.op.Name, q.region, scope) + base64.RawURLEncoding.EncodeToString([]byte(last))
}

func tmListComponentTypes(q *request) (map[string]any, error) {
	ws := tmString(q.input["workspaceId"])
	if err := q.tmAuthorize(q.tmWorkspaceARN(ws)); err != nil {
		return nil, err
	}
	filters, _ := q.input["filters"].([]any)
	if len(filters) > 1 {
		return nil, invalid("ListComponentTypes accepts one filter.")
	}
	var filter map[string]any
	if len(filters) == 1 {
		filter, _ = filters[0].(map[string]any)
		if len(filter) != 1 {
			return nil, invalid("A component type filter sets exactly one member.")
		}
	}
	size, after, err := q.tmPage(ws + "\x00" + tmCanonical(filter))
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.tmWorkspace(tx, ws); err != nil {
		return nil, err
	}
	types, err := q.tmTypes(tx, ws)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(types))
	for id := range types {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	items := []any{}
	next := ""
	for _, id := range ids {
		if after != "" && id <= after {
			continue
		}
		r := types[id]
		props, err := tmEffective(types, id, 0, nil)
		if err != nil {
			return nil, err
		}
		if !tmTypeMatches(r, props, filter) {
			continue
		}
		if len(items) == size {
			next = q.tmToken(ws+"\x00"+tmCanonical(filter), tmString(items[len(items)-1].(map[string]any)["componentTypeId"]))
			break
		}
		summary := map[string]any{"status": map[string]any{"state": "ACTIVE"}}
		for _, member := range []string{"arn", "componentTypeId", "creationDateTime", "updateDateTime", "description", "componentTypeName"} {
			if v, ok := r.Document[member]; ok {
				summary[member] = v
			}
		}
		items = append(items, summary)
	}
	out := map[string]any{"workspaceId": ws, "componentTypeSummaries": items}
	if v, ok := q.input["maxResults"]; ok {
		out["maxResults"] = v
	}
	if next != "" {
		out["nextToken"] = next
	}
	return q.tmOutput(out)
}

// tmTypeMatches applies one ListComponentTypes filter. extendsFrom matches
// a direct parent; namespace matches the component type ID up to its last
// period. Both readings are the simulator's.
func tmTypeMatches(r row, props map[string]tmProp, filter map[string]any) bool {
	if v, ok := filter["extendsFrom"]; ok {
		parents, _ := r.Document["extendsFrom"].([]any)
		return slices.Contains(parents, v)
	}
	if v, ok := filter["namespace"]; ok {
		cut := strings.LastIndex(r.ID, ".")
		return cut > 0 && r.ID[:cut] == v
	}
	if v, ok := filter["isAbstract"]; ok {
		return tmAbstract(props) == v
	}
	return true
}

func (q *request) tmOutput(value map[string]any) (map[string]any, error) {
	normalized, err := tmNormalize(value)
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("cannot encode IoT TwinMaker output")
	}
	return out.(map[string]any), nil
}
