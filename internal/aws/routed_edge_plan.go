package aws

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

var routedEdgeResourceType = regexp.MustCompile(`^(?:Custom::|[A-Za-z0-9_-]+::[A-Za-z0-9_-]+::)[A-Za-z0-9_-]+$`)

// Called only for opted-in new stacks after the logging leaves are removed.
// The backend owns every other resource and the original parameter declarations.
func planRoutedEdge(template string) (string, []routedStackLeaf, map[string]any, error) {
	hint := strings.Contains(template, stackWebACL) && strings.Contains(template, "CLOUDFRONT")
	if !hint && !strings.Contains(template, "\\") {
		return template, nil, nil, nil
	}
	var doc, extra yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(template))
	if len(template) > stackIntrinsicStringBytes || decoder.Decode(&doc) != nil || len(doc.Content) != 1 || decoder.Decode(&extra) != io.EOF {
		if !hint {
			return template, nil, nil, nil
		}
		return "", nil, nil, errors.New("expected one bounded routed edge template")
	}
	root := doc.Content[0]
	sections := routedStackFields(root)
	resources := sections["Resources"]
	entries := routedStackFields(resources)
	removed := map[string]bool{}
	for id, entry := range entries {
		fields := routedStackFields(entry)
		kind := fields["Type"]
		scope := routedStackFields(fields["Properties"])["Scope"]
		if kind != nil && kind.Value == stackWebACL && scope != nil && scope.Value == "CLOUDFRONT" {
			removed[id] = true
		}
	}
	nodes := 0
	if (hint || len(removed) > 0) && !validRoutedStackTree(root, 1, &nodes) {
		return "", nil, nil, errors.New("invalid, duplicate, aliased or oversized routed edge nodes")
	}
	if len(removed) == 0 {
		return template, nil, nil, nil
	}
	if len(entries) <= len(removed) || len(entries) > stackConditionalLimit || sections["Transform"] != nil || sections["Globals"] != nil {
		return "", nil, nil, errors.New("routed edge stacks require backend resources and cannot use transforms or globals")
	}
	for _, key := range []string{"Parameters", "Mappings", "Rules", "Conditions", "Outputs"} {
		if node := sections[key]; node != nil && routedStackFields(node) == nil {
			return "", nil, nil, errors.New("invalid routed edge section")
		}
	}
	// Link the ACLs against symbols, never parameter values or resources.
	refs := map[string]string{"AWS::AccountId": "", "AWS::Region": "", "AWS::StackName": "", "AWS::StackId": "", "AWS::Partition": "", "AWS::URLSuffix": ""}
	for id := range routedStackFields(sections["Parameters"]) {
		if !stackConditionalName.MatchString(id) || entries[id] != nil {
			return "", nil, nil, errors.New("invalid or ambiguous routed edge parameter")
		}
		refs[id] = ""
	}
	var acls []routedStackLeaf
	for i := 0; i < len(resources.Content); i += 2 {
		id := resources.Content[i].Value
		fields := routedStackFields(resources.Content[i+1])
		kind := fields["Type"]
		if !stackConditionalName.MatchString(id) || kind == nil || kind.Kind != yaml.ScalarNode || kind.ShortTag() != "!!str" ||
			!routedEdgeResourceType.MatchString(kind.Value) || (fields["Properties"] != nil && routedStackFields(fields["Properties"]) == nil) {
			return "", nil, nil, errors.New("invalid resource type or declaration in routed edge template")
		}
		if !removed[id] {
			if kind.Value == stackWebACL {
				scope := routedStackFields(fields["Properties"])["Scope"]
				if scope == nil || scope.Kind != yaml.ScalarNode || scope.ShortTag() != "!!str" || scope.Value != "REGIONAL" {
					return "", nil, nil, errors.New("delegated WebACL scope must be explicitly regional in a routed edge stack")
				}
			}
			continue
		}
		props, err := routedEdgeProperties(fields, refs)
		if err != nil {
			return "", nil, nil, err
		}
		acls = append(acls, routedStackLeaf{LogicalID: id, Type: stackWebACL, Properties: props})
	}
	outputs, err := routedEdgeOutputs(sections["Outputs"], removed)
	if err != nil {
		return "", nil, nil, err
	}
	routedEdgeOmit(resources, removed)
	if out := sections["Outputs"]; out != nil {
		routedEdgeOmit(out, outputs)
		if len(out.Content) == 0 {
			routedEdgeOmit(root, map[string]bool{"Outputs": true})
		}
	}
	if routedStackReferencesLeaf(root, "", removed) {
		return "", nil, nil, errors.New("backend template cannot transform or depend on native WebACLs")
	}
	remaining, err := routedStackEncode(template, &doc, removed)
	if err == nil && sections["Outputs"] != nil && json.Valid([]byte(template)) {
		remaining, err = routedEdgeJSONOutputs(remaining, outputs)
	}
	if err != nil || len(remaining) > stackIntrinsicStringBytes {
		return "", nil, nil, errors.New("could not preserve a bounded backend edge template")
	}
	return remaining, acls, outputs, nil
}

func routedEdgeProperties(fields map[string]*yaml.Node, refs map[string]string) (map[string]any, error) {
	refused := errors.New("unsupported routed edge WebACL attribute, property or dependency")
	if len(fields) != 2 || fields["Properties"] == nil || !routedEdgeValues(fields["Properties"]) {
		return nil, refused
	}
	value, err := taggedYAML(fields["Properties"])
	props := object(value)
	if err != nil || props["Scope"] != "CLOUDFRONT" {
		return nil, refused
	}
	for key := range props {
		switch key {
		case "Name", "Scope", "DefaultAction", "Description", "Rules", "VisibilityConfig", "DataProtectionConfig", "Tags":
		default:
			return nil, refused
		}
	}
	if _, omit, err := stackSelectConditional(props, nil); err != nil || omit {
		return nil, refused
	}
	if stackConditionalLinks(props, nil, refs, nil, false) != nil {
		return nil, refused
	}
	return props, nil
}

// Keep decimal text for the existing WAF numeric conversion. Reject implicit
// timestamps, floating-point, null and tagged values that would lose their type.
func routedEdgeValues(n *yaml.Node) bool {
	switch n.Kind {
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str", "!Ref", "!Sub":
			return true
		case "!!int":
			return !strings.ContainsAny(n.Value, ".eE") && stackDecimal.MatchString(n.Value)
		case "!!bool":
			return strings.EqualFold(n.Value, "true") || strings.EqualFold(n.Value, "false")
		}
		return false
	case yaml.MappingNode:
		if n.ShortTag() != "!!map" {
			return false
		}
	case yaml.SequenceNode:
		if n.ShortTag() != "!!seq" {
			return false
		}
	default:
		return false
	}
	for _, child := range n.Content {
		if !routedEdgeValues(child) {
			return false
		}
	}
	return true
}

func routedEdgeOutputs(node *yaml.Node, removed map[string]bool) (map[string]any, error) {
	result := make(map[string]any)
	entries := routedStackFields(node)
	refused := errors.New("only direct Ref or GetAtt Arn outputs without export or condition may refer to native WebACLs")
	if len(entries) > stackConditionalLimit {
		return nil, refused
	}
	for id, entry := range entries {
		if !routedStackReferencesLeaf(entry, "", removed) {
			continue
		}
		fields := routedStackFields(entry)
		value, description := fields["Value"], fields["Description"]
		if !stackConditionalName.MatchString(id) || value == nil || (value.Tag != "!Ref" && !routedLoggingStrings(value)) ||
			len(fields) > 2 || (len(fields) == 2 && description == nil) ||
			(description != nil && (description.Kind != yaml.ScalarNode || description.ShortTag() != "!!str" || len(description.Value) > 1024)) {
			return nil, refused
		}
		raw, err := taggedYAML(value)
		intrinsic := object(raw)
		if err != nil || len(intrinsic) != 1 || !(removed[stringValue(intrinsic["Ref"])] || removed[routedStackARN(intrinsic)]) {
			return nil, refused
		}
		result[id] = raw
	}
	return result, nil
}

func routedEdgeOmit[V any](node *yaml.Node, removed map[string]V) {
	keep := node.Content[:0]
	for i := 0; i < len(node.Content); i += 2 {
		if _, drop := removed[node.Content[i].Value]; !drop {
			keep = append(keep, node.Content[i], node.Content[i+1])
		}
	}
	node.Content = keep
}

// routedStackEncode preserves the original JSON values in non-resource
// sections, so detach the selected outputs separately for JSON input.
func routedEdgeJSONOutputs(body string, removed map[string]any) (string, error) {
	var sections, outputs map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &sections); err != nil {
		return "", err
	}
	if err := json.Unmarshal(sections["Outputs"], &outputs); err != nil {
		return "", err
	}
	for id := range removed {
		delete(outputs, id)
	}
	if len(outputs) == 0 {
		delete(sections, "Outputs")
	} else {
		raw, err := json.Marshal(outputs)
		if err != nil {
			return "", err
		}
		sections["Outputs"] = raw
	}
	raw, err := json.Marshal(sections)
	return string(raw), err
}
