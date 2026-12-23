package provision

import "bytes"

const (
	restAPIType = "AWS::ApiGateway::RestApi"
	pathType    = "AWS::ApiGateway::Resource"

	// PathType is one part of a path of a REST API.
	PathType = pathType

	// plannedLevels is how deep the paths of an API can be for the emulator to
	// plan an update of their stack. It looks up the parent of a deeper part with
	// an ID that the parent does not have.
	plannedLevels = 3
)

// pathPart is a part of a path whose place in the API the template states.
type pathPart struct {
	api, text string
	parent    string // the logical ID; empty for a part at the root
	parentID  string // the physical ID, which KeepParents writes
}

// part reads the part id. ok is false if anything but the template decides its
// place or whether it exists.
func (t *Template) part(id string) (part pathPart, ok bool) {
	resource := fields(t.resources[id])
	properties := fields(resource["Properties"])
	if resource["Type"] != pathType || resource["Condition"] != nil || resource["Fn::Transform"] != nil || len(properties) != 3 {
		return part, false
	}
	part.api, _ = fields(properties["RestApiId"])["Ref"].(string)
	part.text, ok = properties["PathPart"].(string)
	if !ok || fields(t.resources[part.api])["Type"] != restAPIType {
		return part, false
	}
	if part.parentID, ok = properties["ParentId"].(string); ok {
		return part, true
	}
	if api, attribute := attributeOf(properties["ParentId"]); attribute == "RootResourceId" {
		return part, api == part.api
	}
	part.parent, ok = fields(properties["ParentId"])["Ref"].(string)
	return part, ok
}

// level counts the parts of a path of the template from the root to the part id.
func (t *Template) level(id string) int {
	seen := map[string]bool{}
	for !seen[id] && t.resources[id] != nil {
		seen[id] = true
		id, _ = fields(fields(fields(t.resources[id])["Properties"])["ParentId"])["Ref"].(string)
	}
	return len(seen)
}

// deepParts returns the parts whose parent the emulator cannot plan.
func (t *Template) deepParts() (found map[string]map[string]any) {
	found = map[string]map[string]any{}
	_ = t.each([]string{pathType}, func(id, _ string, _, properties map[string]any) error {
		if t.level(id) > plannedLevels {
			found[id] = properties
		}
		return nil
	})
	return found
}

// HasDeepPaths reports a path that is too deep for an update by the emulator.
func (t *Template) HasDeepPaths() bool { return len(t.deepParts()) != 0 }

// KeepParents names the parent of each deep part by its physical ID, if the
// update that leads from present to t leaves that parent as it is. ids are the
// parts that the stack has now, by logical ID.
func (t *Template) KeepParents(present []byte, ids map[string]string) (bool, error) {
	old, err := Parse(present, t.region)
	if err != nil {
		return false, err
	}
	kept := map[string]bool{}
	var keeps func(id string) bool
	keeps = func(id string) bool {
		if result, known := kept[id]; known {
			return result
		}
		kept[id] = false // A part cannot be above itself.
		now, ok := t.part(id)
		was, existed := old.part(id)
		if was.parentID != "" && was.parentID == ids[now.parent] {
			was.parent, was.parentID = now.parent, ""
		}
		kept[id] = ok && existed && ids[id] != "" && now == was && (now.parent == "" || keeps(now.parent))
		return kept[id]
	}
	named := map[string]string{} // Decide everything before the first change.
	parts := t.deepParts()
	for id, properties := range parts {
		if parent, _ := fields(properties["ParentId"])["Ref"].(string); keeps(parent) {
			named[id] = ids[parent]
		}
	}
	for id, parent := range named {
		parts[id]["ParentId"] = parent
	}
	return len(named) != 0, nil
}

// Is reports whether text is the source of the template.
func (t *Template) Is(text []byte) bool { return bytes.Equal(t.source, text) }
