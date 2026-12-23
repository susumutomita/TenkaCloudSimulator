package aws

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
	"go.yaml.in/yaml/v3"
)

const routedLoggingType = "AWS::WAFv2::LoggingConfiguration"

type routedStackLeaf struct {
	LogicalID, Type string
	Properties      map[string]any
}

// Keep the backend's syntax tree intact. Only detached leaf properties are
// converted to the local resolver's intrinsic representation.
func planRoutedStack(template string) (string, []routedStackLeaf, error) {
	doc, err := routedStackTree(template, routedLoggingType, routedLoggingType)
	if err != nil {
		return "", nil, err
	}
	if doc == nil {
		return template, nil, nil
	}
	root := doc.Content[0]
	sections := routedStackFields(root)
	resources := sections["Resources"]
	entries := routedStackFields(resources)
	removed := map[string]bool{}
	for id, node := range entries {
		fields := routedStackFields(node)
		if fields == nil && routedStackHasType(node, routedLoggingType) {
			return "", nil, errors.New("expected a direct routed logging resource declaration")
		}
		kind := fields["Type"]
		if kind != nil && kind.Value == routedLoggingType {
			removed[id] = true
		}
	}
	if len(removed) == 0 {
		if entries == nil && routedStackHasType(resources, routedLoggingType) {
			return "", nil, errors.New("invalid routed logging resource declaration")
		}
		return template, nil, nil
	}
	if len(entries) > stackConditionalLimit || sections["Transform"] != nil || sections["Globals"] != nil {
		return "", nil, errors.New("routed stacks do not support transforms, globals or oversized resource lists")
	}
	for _, section := range []string{"Parameters", "Rules", "Conditions", "Mappings", "Outputs"} {
		if node := sections[section]; node != nil && routedStackFields(node) == nil {
			return "", nil, errors.New("invalid routed stack section")
		}
	}
	parameters := routedStackFields(sections["Parameters"])
	types := map[string]string{}
	for id, node := range entries {
		fields := routedStackFields(node)
		kind := fields["Type"]
		if !stackConditionalName.MatchString(id) || parameters[id] != nil || kind == nil || kind.ShortTag() != "!!str" || kind.Value == "" ||
			(fields["Properties"] != nil && routedStackFields(fields["Properties"]) == nil) {
			return "", nil, errors.New("invalid routed stack resource declaration")
		}
		if fields["Condition"] == nil {
			types[id] = kind.Value
		}
	}
	var leaves []routedStackLeaf
	owners := map[string]bool{}
	var keep []*yaml.Node
	for i := 0; i < len(resources.Content); i += 2 {
		key, resource := resources.Content[i], resources.Content[i+1]
		if !removed[key.Value] {
			keep = append(keep, key, resource)
			continue
		}
		fields := routedStackFields(resource)
		props := fields["Properties"]
		if len(fields) != 2 || props == nil || !routedLoggingStrings(props) {
			return "", nil, errors.New("routed WAF logging requires only Type and literal or intrinsic Properties")
		}
		value, err := taggedYAML(props)
		if err != nil {
			return "", nil, err
		}
		properties := object(value)
		owner := routedLoggingOwner(properties, types)
		if owner == "" || owners[owner] {
			return "", nil, errors.New("unsupported or conflicting routed WAF logging configuration")
		}
		owners[owner] = true
		leaves = append(leaves, routedStackLeaf{LogicalID: key.Value, Type: routedLoggingType, Properties: properties})
	}
	resources.Content = keep
	if routedStackReferencesLeaf(root, "", removed) {
		return "", nil, errors.New("routed stack cannot transform or refer to a delegated logging resource")
	}
	remaining, err := routedStackEncode(template, doc, removed)
	if err != nil || len(remaining) > stackIntrinsicStringBytes {
		return "", nil, errors.New("could not preserve a bounded backend template")
	}
	return remaining, leaves, nil
}

// routedStackTree reads a template for one resource provider, which owns resources of
// a type with a value in them. Quoted YAML and JSON can spell both with escapes, and a
// description can contain them, so the tree decides. Only a text that is no tree, or
// too long for one, is judged by its letters. The result is nil if the provider has
// nothing to do.
func routedStackTree(template, kind, value string) (*yaml.Node, error) {
	err := errors.New("the template is too long")
	var doc *yaml.Node
	if len(template) <= stackIntrinsicStringBytes {
		doc, err = provision.Document([]byte(template))
	}
	if err != nil {
		if strings.Contains(template, kind) && strings.Contains(template, value) {
			return nil, errors.New("expected one valid routed template within the byte limit")
		}
		return nil, nil
	}
	root := doc.Content[0]
	if !routedStackHasType(root, kind) || !routedStackAny(root, "", func(_ string, n *yaml.Node) bool { return n.Value == value }) {
		return nil, nil
	}
	nodes := 0
	if !validRoutedStackTree(root, 1, &nodes) {
		return nil, errors.New("routed stack contains invalid, duplicate, aliased or oversized nodes")
	}
	return doc, nil
}

// routedStackAny reports whether a node of the tree meets a condition. key is the one
// that the node is the value of, or empty. It never expands an alias.
func routedStackAny(n *yaml.Node, key string, meets func(key string, n *yaml.Node) bool) bool {
	if n == nil {
		return false
	}
	if meets(key, n) {
		return true
	}
	for i, child := range n.Content {
		name := ""
		if n.Kind == yaml.MappingNode && i%2 == 1 {
			name = n.Content[i-1].Value
		}
		if routedStackAny(child, name, meets) {
			return true
		}
	}
	return false
}

func routedStackHasType(n *yaml.Node, kind string) bool {
	return routedStackAny(n, "", func(key string, n *yaml.Node) bool {
		return key == "Type" && (n.Value == kind || n.Alias != nil && n.Alias.Value == kind)
	})
}

func routedStackFields(n *yaml.Node) map[string]*yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode || n.ShortTag() != "!!map" {
		return nil
	}
	fields := make(map[string]*yaml.Node, len(n.Content)/2)
	for i := 0; i < len(n.Content); i += 2 {
		fields[n.Content[i].Value] = n.Content[i+1]
	}
	return fields
}

func validRoutedStackTree(n *yaml.Node, depth int, count *int) bool {
	*count++
	if depth > stackConditionalDepth || *count > stackConditionalNodes || n.Kind == yaml.AliasNode || n.Anchor != "" {
		return false
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || seen[key.Value] {
				return false
			}
			seen[key.Value] = true
		}
	}
	for _, child := range n.Content {
		if !validRoutedStackTree(child, depth+1, count) {
			return false
		}
	}
	return true
}

// taggedYAML intentionally returns numeric scalars as strings. Do not let
// those become header names or logical IDs on this string-only interface.
func routedLoggingStrings(n *yaml.Node) bool {
	if n.Kind == yaml.ScalarNode {
		return n.ShortTag() == "!!str" || n.Tag == "!Sub" || n.Tag == "!GetAtt"
	}
	if (n.Kind != yaml.MappingNode || n.ShortTag() != "!!map") && (n.Kind != yaml.SequenceNode || n.ShortTag() != "!!seq") {
		return false
	}
	for _, child := range n.Content {
		if !routedLoggingStrings(child) {
			return false
		}
	}
	return true
}

func routedStackARN(value any) string {
	field := object(value)
	if len(field) != 1 {
		return ""
	}
	switch raw := field["Fn::GetAtt"].(type) {
	case string:
		if name, ok := strings.CutSuffix(raw, ".Arn"); ok {
			return name
		}
	case []any:
		if len(raw) == 2 && raw[1] == "Arn" {
			return stringValue(raw[0])
		}
	}
	return ""
}

func routedLoggingOwner(p map[string]any, types map[string]string) string {
	acl := routedStackARN(p["ResourceArn"])
	destinations, _ := p["LogDestinationConfigs"].([]any)
	if types[acl] != stackWebACL || len(destinations) != 1 {
		return ""
	}
	if redactions, ok := p["RedactedFields"]; ok {
		if len(p) != 3 || !validRoutedWAFRedactions(redactions) {
			return ""
		}
	} else if len(p) != 2 {
		return ""
	}
	destination := object(destinations[0])
	group := routedStackARN(destination)
	if source, ok := destination["Fn::Sub"].(string); ok && len(destination) == 1 {
		const prefix = "arn:${AWS::Partition}:logs:${AWS::Region}:${AWS::AccountId}:log-group:${"
		if rest, ok := strings.CutPrefix(source, prefix); ok && strings.HasSuffix(rest, "}") {
			group = strings.TrimSuffix(rest, "}")
		}
	}
	if types[group] != "AWS::Logs::LogGroup" {
		return ""
	}
	return acl
}

// Check all backend sections, including Outputs and unselected branches.
func routedStackReferencesLeaf(n *yaml.Node, field string, removed map[string]bool) bool {
	if field == "Fn::Transform" || n.Tag == "!Transform" {
		return true
	}
	switch n.Tag {
	case "!Ref", "!Condition", "!GetAtt", "!Sub", "!If":
		field = "Fn::" + n.Tag[1:]
	}
	first := n
	if n.Kind == yaml.SequenceNode && len(n.Content) > 0 {
		first = n.Content[0]
	}
	switch field {
	case "DependsOn":
		if removed[n.Value] {
			return true
		}
		for _, dep := range n.Content {
			if removed[dep.Value] {
				return true
			}
		}
	case "Ref", "Condition", "Fn::Ref", "Fn::Condition", "Fn::If", "Fn::GetAtt":
		id, _, _ := strings.Cut(first.Value, ".")
		if removed[id] {
			return true
		}
	case "Fn::Sub":
		parts, err := stackSubParts(first.Value)
		if err != nil {
			return true
		}
		for _, part := range parts {
			id, _, _ := strings.Cut(part.name, ".")
			if !part.escaped && removed[id] {
				return true
			}
		}
	}
	for i, child := range n.Content {
		key := ""
		if n.Kind == yaml.MappingNode {
			if i%2 == 0 {
				continue
			}
			key = n.Content[i-1].Value
		}
		if routedStackReferencesLeaf(child, key, removed) {
			return true
		}
	}
	return false
}

// Raw JSON values retain number spelling and JSON-only escapes. Re-emitting
// them as YAML could otherwise change the input language seen by the backend.
func routedStackEncode(original string, doc *yaml.Node, removed map[string]bool) (string, error) {
	if json.Valid([]byte(original)) {
		var sections, resources map[string]json.RawMessage
		if err := json.Unmarshal([]byte(original), &sections); err != nil {
			return "", err
		}
		if err := json.Unmarshal(sections["Resources"], &resources); err != nil {
			return "", err
		}
		for id := range removed {
			delete(resources, id)
		}
		var err error
		sections["Resources"], err = json.Marshal(resources)
		if err != nil {
			return "", err
		}
		data, err := json.Marshal(sections)
		return string(data), err
	}
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}
