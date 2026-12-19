package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// tmCheckEntity validates the components and relationship targets of an
// entity document against the component types of its workspace.
func (q *request) tmCheckEntity(tx querier, ws, id string, doc map[string]any, types map[string]row) error {
	components := tmComponents(doc)
	if len(components) > tmMaxComponents {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("An entity may have at most %d components.", tmMaxComponents)}
	}
	singletons := map[string]string{}
	var refs []tmRef
	for name, c := range components {
		typeID := tmString(c["componentTypeId"])
		r, ok := types[typeID]
		if !ok {
			return invalid("Component %s names component type %s, which does not exist in the workspace.", name, typeID)
		}
		props, err := tmEffective(types, typeID, 0, nil)
		if err != nil {
			return err
		}
		if tmAbstract(props) {
			return invalid("Component %s names the abstract component type %s.", name, typeID)
		}
		if r.Document["isSingleton"] == true {
			if other, ok := singletons[typeID]; ok {
				return invalid("Components %s and %s both use the singleton component type %s.", other, name, typeID)
			}
			singletons[typeID] = name
		}
		// Values name defined properties only, so they stay within the property quota.
		values, _ := c["properties"].(map[string]any)
		for prop, value := range values {
			p, ok := props[prop]
			if !ok {
				return invalid("Component %s sets property %s, which component type %s does not define.", name, prop, typeID)
			}
			if err := tmCheckValue(value, p.def["dataType"].(map[string]any), "components."+name+".properties."+prop, &refs); err != nil {
				return err
			}
		}
		for prop, p := range props {
			_, set := values[prop]
			_, fallback := p.def["defaultValue"]
			if required, _ := p.def["isRequiredInEntity"].(bool); required && !set && !fallback {
				return invalid("Component %s must set the required property %s.", name, prop)
			}
		}
	}
	for _, ref := range refs {
		target := doc
		if ref.entity != id {
			e, err := q.tmRow(tx, ws, "entity", ref.entity)
			var f *fault
			if errors.As(err, &f) && f.kind == "notfound" {
				return invalid("%s names entity %s, which does not exist in the workspace.", ref.at, ref.entity)
			}
			if err != nil {
				return err
			}
			target = e.Document
		}
		if ref.component != "" {
			if _, ok := tmComponents(target)[ref.component]; !ok {
				return invalid("%s names component %s, which entity %s does not have.", ref.at, ref.component, ref.entity)
			}
		}
	}
	return nil
}

// tmComponentInput converts the components of a CreateEntity request or a
// CREATE component update to stored form.
func tmComponentInput(name string, raw map[string]any) (map[string]any, error) {
	if _, ok := raw["propertyGroups"]; ok {
		return nil, invalid("Component %s: propertyGroups are not supported by the simulator.", name)
	}
	typeID := tmString(raw["componentTypeId"])
	if typeID == "" {
		return nil, invalid("Component %s needs a componentTypeId.", name)
	}
	c := map[string]any{"componentTypeId": typeID, "properties": map[string]any{}}
	if d, ok := raw["description"].(string); ok {
		if err := tmText(d, "description"); err != nil {
			return nil, err
		}
		c["description"] = d
	}
	props, _ := raw["properties"].(map[string]any)
	for prop, value := range props {
		request, _ := value.(map[string]any)
		if err := tmPropertyRequest(name, prop, request, c, true); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// tmPropertyRequest applies one PropertyRequest to a stored component. A
// component property definition of its own is not supported; RESET_VALUE
// and DELETE remove the stored value so the definition's default applies.
func tmPropertyRequest(component, prop string, request map[string]any, c map[string]any, creating bool) error {
	if _, ok := request["definition"]; ok {
		return invalid("Component %s property %s: property definitions on a component are not supported by the simulator; define them on the component type.", component, prop)
	}
	values := c["properties"].(map[string]any)
	switch kind := tmString(request["updateType"]); kind {
	case "DELETE", "RESET_VALUE":
		if creating {
			return invalid("Component %s property %s: updateType %s applies to an existing component.", component, prop, kind)
		}
		if _, ok := request["value"]; ok {
			return invalid("Component %s property %s: updateType %s takes no value.", component, prop, kind)
		}
		delete(values, prop)
	default:
		value, ok := request["value"]
		if !ok {
			return invalid("Component %s property %s needs a value.", component, prop)
		}
		normalized, err := tmNormalize(value)
		if err != nil {
			return err
		}
		values[prop] = normalized
	}
	return nil
}

// tmParent is the stored parent; CreateEntity stores $ROOT for a root entity.
func tmParent(doc map[string]any) string {
	return tmString(doc["parentEntityId"])
}

// tmCheckParent verifies that parent exists, is not id or one of its
// descendants, and that id stays within the entity hierarchy depth quota.
func (q *request) tmCheckParent(tx querier, ws, id, parent string) error {
	depth := 1
	for current := parent; current != tmRoot; depth++ {
		if current == id {
			return invalid("Entity %s cannot be its own ancestor.", id)
		}
		if depth >= tmMaxEntityDepth {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("The entity hierarchy may be at most %d deep.", tmMaxEntityDepth)}
		}
		e, err := q.tmRow(tx, ws, "entity", current)
		var f *fault
		if errors.As(err, &f) && f.kind == "notfound" {
			return invalid("The parent entity %s does not exist in the workspace.", current)
		}
		if err != nil {
			return err
		}
		current = tmParent(e.Document)
	}
	return nil
}

func tmCreateEntity(q *request) (map[string]any, error) {
	ws := tmString(q.input["workspaceId"])
	if err := q.tmAuthorize(q.tmWorkspaceARN(ws)); err != nil {
		return nil, err
	}
	if _, ok := q.input["compositeComponents"]; ok {
		return nil, invalid("compositeComponents are not supported by the simulator.")
	}
	if err := q.tmTextMembers("entityName", "description"); err != nil {
		return nil, err
	}
	id := tmString(q.input["entityId"])
	if id == "" {
		var err error
		if id, err = newID("uuid", ""); err != nil {
			return nil, err
		}
	}
	parent := tmString(q.input["parentEntityId"])
	if parent == "" {
		parent = tmRoot
	}
	components := map[string]any{}
	input, _ := q.input["components"].(map[string]any)
	for name, raw := range input {
		c, err := tmComponentInput(name, raw.(map[string]any))
		if err != nil {
			return nil, err
		}
		components[name] = c
	}
	tags, err := tmTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	arn := q.tmEntityARN(ws, id)
	doc := map[string]any{"workspaceId": ws, "entityId": id, "entityName": q.input["entityName"], "arn": arn, "parentEntityId": parent,
		"components": components, "creationDateTime": now, "updateDateTime": now}
	if d, ok := q.input["description"]; ok {
		doc["description"] = d
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		_, err := q.tmRow(tx, ws, "entity", id)
		if err == nil {
			return &fault{kind: "conflict", code: "ConflictException", message: "The entity " + id + " already exists."}
		}
		var missing *fault
		if !errors.As(err, &missing) || missing.kind != "notfound" {
			return err
		}
		n, err := countKind(tx, tmModel, q.region, "entity", ws)
		if err != nil {
			return err
		}
		if n >= tmMaxEntities {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A workspace may have at most %d entities.", tmMaxEntities)}
		}
		if err := q.tmCheckParent(tx, ws, id, parent); err != nil {
			return err
		}
		types, err := q.tmTypes(tx, ws)
		if err != nil {
			return err
		}
		if err := q.tmCheckEntity(tx, ws, id, doc, types); err != nil {
			return err
		}
		r := row{Service: tmModel, Region: q.region, Kind: "entity", Parent: ws, ID: id, Name: id, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"entityId": id, "arn": arn, "creationDateTime": now, "state": "CREATING"})
}

func (q *request) tmEntityTarget() (string, string, error) {
	ws, id := tmString(q.input["workspaceId"]), tmString(q.input["entityId"])
	return ws, id, q.tmAuthorize(q.tmWorkspaceARN(ws), q.tmEntityARN(ws, id))
}

// tmEntityView reads a workspace's component types, one entity and whether
// it has children, in one read transaction.
type tmEntityView struct {
	entity   row
	types    map[string]row
	children bool
}

func (q *request) tmReadEntity(ws, id string) (tmEntityView, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return tmEntityView{}, err
	}
	defer tx.Rollback()
	if _, err := q.tmWorkspace(tx, ws); err != nil {
		return tmEntityView{}, err
	}
	var v tmEntityView
	if v.entity, err = q.tmRow(tx, ws, "entity", id); err != nil {
		return tmEntityView{}, err
	}
	if v.types, err = q.tmTypes(tx, ws); err != nil {
		return tmEntityView{}, err
	}
	err = tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND region=? AND kind='entity' AND parent=? AND json_extract(document,'$.parentEntityId')=?)", tmModel, q.region, ws, id).Scan(&v.children)
	return v, err
}

func (v tmEntityView) component(name string) (map[string]any, map[string]tmProp, error) {
	c, ok := tmComponents(v.entity.Document)[name]
	if !ok {
		return nil, nil, tmMissing("The component " + name + " of entity " + v.entity.ID)
	}
	props, err := tmEffective(v.types, tmString(c["componentTypeId"]), 0, nil)
	return c, props, err
}

func tmComponentResponse(name string, c map[string]any, props map[string]tmProp) map[string]any {
	values, _ := c["properties"].(map[string]any)
	properties := map[string]any{}
	for prop, p := range props {
		response := map[string]any{"definition": tmDefinitionResponse(p), "areAllPropertyValuesReturned": true}
		if v, ok := values[prop]; ok {
			response["value"] = v
		}
		properties[prop] = response
	}
	out := map[string]any{"componentName": name, "componentTypeId": c["componentTypeId"], "status": map[string]any{"state": "ACTIVE"},
		"properties": properties, "areAllPropertiesReturned": true}
	if d, ok := c["description"]; ok {
		out["description"] = d
	}
	return out
}

func tmGetEntity(q *request) (map[string]any, error) {
	ws, id, err := q.tmEntityTarget()
	if err != nil {
		return nil, err
	}
	v, err := q.tmReadEntity(ws, id)
	if err != nil {
		return nil, err
	}
	components := map[string]any{}
	for name := range tmComponents(v.entity.Document) {
		c, props, err := v.component(name)
		if err != nil {
			return nil, err
		}
		components[name] = tmComponentResponse(name, c, props)
	}
	out := map[string]any{"status": map[string]any{"state": "ACTIVE"}, "hasChildEntities": v.children, "components": components, "areAllComponentsReturned": true}
	for _, member := range []string{"entityId", "entityName", "arn", "workspaceId", "description", "parentEntityId", "creationDateTime", "updateDateTime"} {
		if value, ok := v.entity.Document[member]; ok {
			out[member] = value
		}
	}
	return q.tmOutput(out)
}

func tmUpdateEntity(q *request) (map[string]any, error) {
	ws, id, err := q.tmEntityTarget()
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["compositeComponentUpdates"]; ok {
		return nil, invalid("compositeComponentUpdates are not supported by the simulator.")
	}
	if err := q.tmTextMembers("entityName", "description"); err != nil {
		return nil, err
	}
	now := q.now().Format(time.RFC3339Nano)
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		r, err := q.tmRow(tx, ws, "entity", id)
		if err != nil {
			return err
		}
		doc := r.Document
		for _, member := range []string{"entityName", "description"} {
			if v, ok := q.input[member]; ok {
				doc[member] = v
			}
		}
		components := map[string]any{}
		for name, c := range tmComponents(doc) {
			components[name] = c
		}
		updates, _ := q.input["componentUpdates"].(map[string]any)
		for name, raw := range updates {
			if err := tmComponentUpdate(name, raw.(map[string]any), components); err != nil {
				return err
			}
		}
		doc["components"] = components
		if update, ok := q.input["parentEntityUpdate"].(map[string]any); ok {
			parent := tmRoot
			if tmString(update["updateType"]) == "UPDATE" {
				if parent = tmString(update["parentEntityId"]); parent == "" {
					return invalid("parentEntityUpdate UPDATE needs a parentEntityId.")
				}
			} else if _, ok := update["parentEntityId"]; ok {
				return invalid("parentEntityUpdate DELETE takes no parentEntityId.")
			}
			if err := q.tmCheckParent(tx, ws, id, parent); err != nil {
				return err
			}
			doc["parentEntityId"] = parent
		}
		types, err := q.tmTypes(tx, ws)
		if err != nil {
			return err
		}
		if err := q.tmCheckEntity(tx, ws, id, doc, types); err != nil {
			return err
		}
		doc["updateDateTime"] = now
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"updateDateTime": now, "state": "UPDATING"})
}

// tmComponentUpdate applies one ComponentUpdateRequest. Without updateType a
// request updates the component.
func tmComponentUpdate(name string, raw map[string]any, components map[string]any) error {
	if _, ok := raw["propertyGroupUpdates"]; ok {
		return invalid("Component %s: propertyGroupUpdates are not supported by the simulator.", name)
	}
	existing, present := components[name].(map[string]any)
	switch tmString(raw["updateType"]) {
	case "CREATE":
		if present {
			return invalid("Component %s already exists.", name)
		}
		request := map[string]any{"componentTypeId": raw["componentTypeId"], "properties": map[string]any{}}
		if d, ok := raw["description"]; ok {
			request["description"] = d
		}
		c, err := tmComponentInput(name, request)
		if err != nil {
			return err
		}
		props, _ := raw["propertyUpdates"].(map[string]any)
		for prop, value := range props {
			if err := tmPropertyRequest(name, prop, value.(map[string]any), c, true); err != nil {
				return err
			}
		}
		components[name] = c
	case "DELETE":
		if !present {
			return tmMissing("The component " + name)
		}
		delete(components, name)
	default:
		if !present {
			return tmMissing("The component " + name)
		}
		c := map[string]any{"componentTypeId": existing["componentTypeId"], "properties": map[string]any{}}
		if t, ok := raw["componentTypeId"]; ok && t != existing["componentTypeId"] {
			return invalid("Component %s cannot change its component type; delete it and create it again.", name)
		}
		for k, v := range existing["properties"].(map[string]any) {
			c["properties"].(map[string]any)[k] = v
		}
		if d, ok := existing["description"]; ok {
			c["description"] = d
		}
		if d, ok := raw["description"].(string); ok {
			if err := tmText(d, "description"); err != nil {
				return err
			}
			c["description"] = d
		}
		props, _ := raw["propertyUpdates"].(map[string]any)
		for prop, value := range props {
			if err := tmPropertyRequest(name, prop, value.(map[string]any), c, false); err != nil {
				return err
			}
		}
		components[name] = c
	}
	return nil
}

func tmDeleteEntity(q *request) (map[string]any, error) {
	ws, id, err := q.tmEntityTarget()
	if err != nil {
		return nil, err
	}
	recursive := q.input["isRecursive"] == true
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.tmWorkspace(tx, ws); err != nil {
			return err
		}
		target, err := q.tmRow(tx, ws, "entity", id)
		if err != nil {
			return err
		}
		entities, err := list(tx, tmModel, q.region, "entity", ws)
		if err != nil {
			return err
		}
		children := map[string][]row{}
		for _, e := range entities {
			parent := tmParent(e.Document)
			children[parent] = append(children[parent], e)
		}
		if len(children[id]) > 0 && !recursive {
			return invalid("Entity %s has child entities; delete them first or set isRecursive.", id)
		}
		doomed := []row{target}
		for i := 0; i < len(doomed); i++ {
			doomed = append(doomed, children[doomed[i].ID]...)
		}
		for i := len(doomed) - 1; i >= 0; i-- {
			if err := deleteRow(tx, doomed[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.tmOutput(map[string]any{"state": "DELETING"})
}

// tmEntityMatches applies the ListEntities filters; several filters must
// all match, which is the simulator's reading.
func tmEntityMatches(e row, types map[string]row, filters []any) (bool, error) {
	for _, raw := range filters {
		filter, _ := raw.(map[string]any)
		if len(filter) != 1 {
			return false, invalid("An entity filter sets exactly one member.")
		}
		switch {
		case filter["parentEntityId"] != nil:
			if tmParent(e.Document) != filter["parentEntityId"] {
				return false, nil
			}
		case filter["componentTypeId"] != nil:
			found := false
			for _, c := range tmComponents(e.Document) {
				found = found || c["componentTypeId"] == filter["componentTypeId"]
			}
			if !found {
				return false, nil
			}
		default:
			found := false
			for _, c := range tmComponents(e.Document) {
				props, err := tmEffective(types, tmString(c["componentTypeId"]), 0, nil)
				if err != nil {
					return false, err
				}
				values, _ := c["properties"].(map[string]any)
				for name, p := range props {
					value, _ := values[name].(map[string]any)
					if external, _ := p.def["isExternalId"].(bool); external && value != nil && value["stringValue"] == filter["externalId"] {
						found = true
					}
				}
			}
			if !found {
				return false, nil
			}
		}
	}
	return true, nil
}

func tmListEntities(q *request) (map[string]any, error) {
	ws := tmString(q.input["workspaceId"])
	if err := q.tmAuthorize(q.tmWorkspaceARN(ws)); err != nil {
		return nil, err
	}
	filters, _ := q.input["filters"].([]any)
	scope := ws + "\x00" + tmCanonical(filters)
	size, after, err := q.tmPage(scope)
	if err != nil {
		return nil, err
	}
	var afterSeq int64
	if after != "" {
		if afterSeq, err = strconv.ParseInt(after, 10, 64); err != nil {
			return nil, invalid("The nextToken does not belong to this list.")
		}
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
	entities, err := list(tx, tmModel, q.region, "entity", ws)
	if err != nil {
		return nil, err
	}
	parents := map[string]bool{}
	for _, e := range entities {
		parents[tmParent(e.Document)] = true
	}
	items := []any{}
	out := map[string]any{}
	var last int64
	for _, e := range entities {
		if e.Seq <= afterSeq {
			continue
		}
		ok, err := tmEntityMatches(e, types, filters)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if len(items) == size {
			out["nextToken"] = q.tmToken(scope, strconv.FormatInt(last, 10))
			break
		}
		summary := map[string]any{"status": map[string]any{"state": "ACTIVE"}, "hasChildEntities": parents[e.ID]}
		for _, member := range []string{"entityId", "entityName", "arn", "parentEntityId", "description", "creationDateTime", "updateDateTime"} {
			if v, ok := e.Document[member]; ok {
				summary[member] = v
			}
		}
		items = append(items, summary)
		last = e.Seq
	}
	out["entitySummaries"] = items
	return q.tmOutput(out)
}

// tmRefuseComposite refuses members that address composite components.
func (q *request) tmRefuseComposite(members ...string) error {
	for _, member := range members {
		if _, ok := q.input[member]; ok {
			return invalid("%s is not supported by the simulator, which serves no composite components or property groups.", member)
		}
	}
	return nil
}

// tmNamePage pages sorted names after the token's last name.
func (q *request) tmNamePage(scope string, names []string) ([]string, string, error) {
	size, after, err := q.tmPage(scope)
	if err != nil {
		return nil, "", err
	}
	slices.Sort(names)
	start, _ := slices.BinarySearch(names, after)
	if after != "" && start < len(names) && names[start] == after {
		start++
	}
	end := min(start+size, len(names))
	next := ""
	if end < len(names) {
		next = q.tmToken(scope, names[end-1])
	}
	return names[start:end], next, nil
}

func tmListComponents(q *request) (map[string]any, error) {
	ws, id, err := q.tmEntityTarget()
	if err != nil {
		return nil, err
	}
	if err := q.tmRefuseComposite("componentPath"); err != nil {
		return nil, err
	}
	v, err := q.tmReadEntity(ws, id)
	if err != nil {
		return nil, err
	}
	components := tmComponents(v.entity.Document)
	names := make([]string, 0, len(components))
	for name := range components {
		names = append(names, name)
	}
	page, next, err := q.tmNamePage(ws+"\x00"+id, names)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, name := range page {
		c := components[name]
		summary := map[string]any{"componentName": name, "componentTypeId": c["componentTypeId"], "status": map[string]any{"state": "ACTIVE"}}
		if d, ok := c["description"]; ok {
			summary["description"] = d
		}
		items = append(items, summary)
	}
	out := map[string]any{"componentSummaries": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.tmOutput(out)
}

func tmListProperties(q *request) (map[string]any, error) {
	ws, id, err := q.tmEntityTarget()
	if err != nil {
		return nil, err
	}
	if err := q.tmRefuseComposite("componentPath"); err != nil {
		return nil, err
	}
	component := tmString(q.input["componentName"])
	if component == "" {
		return nil, invalid("The simulator lists the properties of one component: specify componentName.")
	}
	v, err := q.tmReadEntity(ws, id)
	if err != nil {
		return nil, err
	}
	c, props, err := v.component(component)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	page, next, err := q.tmNamePage(ws+"\x00"+id+"\x00"+component, names)
	if err != nil {
		return nil, err
	}
	values, _ := c["properties"].(map[string]any)
	items := []any{}
	for _, name := range page {
		summary := map[string]any{"propertyName": name, "definition": tmDefinitionResponse(props[name]), "areAllPropertyValuesReturned": true}
		if value, ok := values[name]; ok {
			summary["value"] = value
		}
		items = append(items, summary)
	}
	out := map[string]any{"propertySummaries": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.tmOutput(out)
}

// tmGetPropertyValue answers the latest value of static properties of one
// entity component: the stored value, or else the definition's default.
func tmGetPropertyValue(q *request) (map[string]any, error) {
	ws := tmString(q.input["workspaceId"])
	if err := q.tmRefuseComposite("componentPath", "propertyGroupName", "tabularConditions", "maxResults", "nextToken"); err != nil {
		return nil, err
	}
	id, component := tmString(q.input["entityId"]), tmString(q.input["componentName"])
	if id == "" || component == "" {
		return nil, invalid("The simulator answers entity-specific queries only: specify entityId and componentName.")
	}
	if err := q.tmAuthorize(q.tmWorkspaceARN(ws), q.tmEntityARN(ws, id)); err != nil {
		return nil, err
	}
	v, err := q.tmReadEntity(ws, id)
	if err != nil {
		return nil, err
	}
	c, props, err := v.component(component)
	if err != nil {
		return nil, err
	}
	typeID := tmString(c["componentTypeId"])
	if requested, ok := q.input["componentTypeId"].(string); ok && requested != typeID {
		return nil, invalid("Component %s has component type %s, not %s.", component, typeID, requested)
	}
	// The read transaction is closed; the component type is authorized
	// before any value is returned.
	if err := q.tmAuthorize(q.tmTypeARN(ws, typeID)); err != nil {
		return nil, err
	}
	values, _ := c["properties"].(map[string]any)
	selected, _ := q.input["selectedProperties"].([]any)
	out := map[string]any{}
	for _, raw := range selected {
		name := tmString(raw)
		p, ok := props[name]
		if !ok {
			return nil, invalid("Component %s has no property %s.", component, name)
		}
		latest := map[string]any{"propertyReference": map[string]any{"entityId": id, "componentName": component, "propertyName": name}}
		if value, ok := values[name]; ok {
			latest["propertyValue"] = value
		} else if value, ok := p.def["defaultValue"]; ok {
			latest["propertyValue"] = value
		}
		out[name] = latest
	}
	return q.tmOutput(map[string]any{"propertyValues": out})
}
