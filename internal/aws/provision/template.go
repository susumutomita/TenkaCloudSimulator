// Package provision prepares a CloudFormation template for an emulator that
// cannot create some of its resources yet. The emulator still creates every
// resource it understands. The package holds no network or storage code.
package provision

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Types lists the resource types this package can prepare.
var Types = []string{roleType, functionType, poolType, providerType, targetType, deploymentType, bucketPolicyType, permissionType, stateMachineType, urlType, webACLType, loggingType, distributionType, pathType, methodType, MethodResponsesType, pipelineType, ruleType, projectType, recordType, tableType}

const (
	roleType       = "AWS::IAM::Role"
	functionType   = "AWS::Lambda::Function"
	poolType       = "AWS::Cognito::UserPool"
	providerType   = "AWS::Cognito::UserPoolIdentityProvider"
	targetType     = "AWS::ApplicationAutoScaling::ScalableTarget"
	deploymentType = "Custom::CDKBucketDeployment"
	// The emulator writes this resource itself after Tenka adapts its text.
	bucketPolicyType = "AWS::S3::BucketPolicy"
	originIdentity   = "AWS::CloudFront::CloudFrontOriginAccessIdentity"
	permissionType   = "AWS::Lambda::Permission"
	urlType          = "AWS::Lambda::Url"

	// MFAType is the resource that applies a software token policy to a pool.
	MFAType = "Custom::TenkaUserPoolMfa"
	// MFASuffix ends its logical ID, after the pool's own.
	MFASuffix = "TenkaMfa"
	// TargetType is a scalable target.
	TargetType = targetType
	// TagsType is the resource that applies the tags of a scalable target.
	TagsType = "Custom::TenkaScalableTargetTags"
	// TagsSuffix ends its logical ID, after the target's own.
	TagsSuffix = "TenkaTags"
	// FunctionURLType takes the place of AWS::Lambda::Url. It has the same
	// physical ID and attributes.
	FunctionURLType = "Custom::TenkaFunctionUrl"
	// DeploymentType is CDK's bucket deployment, which Tenka performs itself.
	DeploymentType = deploymentType

	softwareToken = "SOFTWARE_TOKEN_MFA"

	metadataKey = "TenkaProvisioning"
	maxSource   = 1 << 20

	maxLogicalID = 255
)

// Template is a parsed template and the exact text it came from.
type Template struct {
	source    []byte
	document  map[string]any
	resources map[string]any
	region    string
	kept      map[string]map[string]any // the properties that a resource with a helper keeps, by logical ID
	gateways  map[string]keptStages     // by the logical ID of a REST API with a helper
	physical  map[string]string         // the IDs of the resources that the stack has, by logical ID
}

// ErrDuplicate reports a key that two parsers could read differently.
var ErrDuplicate = errors.New("duplicate key in template")

// ErrUnsupported reports a template that has no exact JSON form or that this
// package cannot read. Its owner may read some of it, such as a %YAML 1.2
// directive, and would then miss what Tenka does for the stack.
var ErrUnsupported = errors.New("unsupported JSON or YAML in a template that Tenka may prepare")

// Replacements maps an ARN the emulator lacks to a local equivalent.
type Replacements map[string]string

// Parse accepts JSON or YAML with CloudFormation short tags.
func Parse(source []byte, region string) (*Template, error) {
	if len(source) > maxSource {
		return nil, fmt.Errorf("template exceeds %d bytes", maxSource)
	}
	document, err := decode(source)
	if err != nil {
		return nil, err
	}
	resources, ok := document["Resources"].(map[string]any)
	if !ok {
		return nil, errors.New("template has no Resources")
	}
	return &Template{source: source, document: document, resources: resources, region: region, kept: map[string]map[string]any{}, gateways: map[string]keptStages{}}, nil
}

// Keep names the caller's own text, if it is not the one that Parse got. Original
// returns it.
func (t *Template) Keep(source []byte) { t.source = source }

// wholeCharacters matches a valid JSON text in which each \u escape for one half
// of a character, such as \ud83d, stands before or after the other half.
var wholeCharacters = regexp.MustCompile(`^(?:[^\\]|\\[^u]|\\u(?:[^dD]|[dD][0-7])|\\u[dD][89abAB]..\\u[dD][c-fC-F]..)*$`)

// isJSON reports whether the JSON reader has to read a text. A JSON object with a
// comment or another document after it is YAML. The reader would replace bytes
// that are not UTF-8, and half of a character, by another character.
func isJSON(source []byte) (bool, error) {
	if !json.Valid(source) {
		return false, nil
	}
	if !utf8.Valid(source) || !wholeCharacters.Match(source) {
		return true, fmt.Errorf("%w: a text with bytes that are not UTF-8, or with half of a surrogate pair", ErrUnsupported)
	}
	return true, nil
}

// Document reads the whole text as the tree of one document. The YAML reader
// lacks some escapes of JSON, such as \/ and the pair \ud83d\ude80.
func Document(source []byte) (*yaml.Node, error) {
	if valid, err := isJSON(source); err != nil {
		return nil, err
	} else if valid {
		decoder := json.NewDecoder(bytes.NewReader(source))
		decoder.UseNumber()
		return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{jsonNode(decoder)}}, nil
	}
	var root yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(source))
	if err := decoder.Decode(&root); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		return nil, fmt.Errorf("%w: more than one document", ErrUnsupported)
	}
	return &root, nil
}

// jsonNode reads one valid JSON value. Its nodes have the tags that the YAML
// reader gives to the same text.
func jsonNode(decoder *json.Decoder) *yaml.Node {
	token, _ := decoder.Token()
	node := &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprint(token)}
	switch token {
	case json.Delim('{'), json.Delim('['):
		node = &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
		if token == json.Delim('[') {
			node.Kind = yaml.SequenceNode
		}
		for decoder.More() { // A key and its value follow each other.
			node.Content = append(node.Content, jsonNode(decoder))
		}
		_, _ = decoder.Token()
	case nil:
		node.Value = "null"
	}
	if _, text := token.(string); text {
		node.Style = yaml.DoubleQuotedStyle
	}
	node.Tag = node.ShortTag()
	return node
}

// decode reads the whole text with one reader.
func decode(source []byte) (map[string]any, error) {
	if valid, err := isJSON(source); err != nil {
		return nil, err
	} else if valid {
		decoder := json.NewDecoder(bytes.NewReader(source))
		decoder.UseNumber()
		var document map[string]any
		if decoder.Decode(&document) != nil {
			return nil, errors.New("template is not an object")
		}
		if duplicateKey(json.NewDecoder(bytes.NewReader(source))) {
			return nil, ErrDuplicate
		}
		return document, nil
	}
	root, err := Document(source)
	if err != nil {
		return nil, err
	}
	value, err := fromYAML(root.Content[0])
	if err != nil {
		return nil, err
	}
	document, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("template is not an object")
	}
	return document, nil
}

// duplicateKey reads one valid JSON value.
func duplicateKey(decoder *json.Decoder) bool {
	token, _ := decoder.Token()
	seen := map[json.Token]bool{}
	for open := token == json.Delim('{'); (open || token == json.Delim('[')) && decoder.More(); {
		if open {
			key, _ := decoder.Token()
			if seen[key] {
				return true
			}
			seen[key] = true
		}
		if duplicateKey(decoder) {
			return true
		}
	}
	if token == json.Delim('{') || token == json.Delim('[') {
		_, _ = decoder.Token()
	}
	return false
}

// fromYAML produces the JSON form of a template. Unquoted dates stay strings,
// as CloudFormation treats a policy Version.
func fromYAML(node *yaml.Node) (any, error) {
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return nil, fmt.Errorf("%w: an anchor or alias on line %d", ErrUnsupported, node.Line)
	}
	value, err := yamlValue(node)
	if err != nil || strings.HasPrefix(node.Tag, "!!") || !strings.HasPrefix(node.Tag, "!") || node.Tag == "!" {
		return value, err
	}
	switch name := node.Tag[1:]; name {
	case "Ref", "Condition":
		return map[string]any{name: value}, nil
	case "GetAtt":
		if text, ok := value.(string); ok {
			resource, attribute, _ := strings.Cut(text, ".")
			value = []any{resource, attribute}
		}
		return map[string]any{"Fn::GetAtt": value}, nil
	default:
		return map[string]any{"Fn::" + name: value}, nil
	}
}

// tagged reports a tag that the template states itself.
func tagged(node *yaml.Node) bool { return node.Style&yaml.TaggedStyle != 0 }

// yamlValue accepts the standard tags that JSON has a form for. A short tag is
// a function, and its argument is a collection or text.
func yamlValue(node *yaml.Node) (any, error) {
	function := strings.HasPrefix(node.Tag, "!") && !strings.HasPrefix(node.Tag, "!!")
	unsupported := fmt.Errorf("%w: the tag %s with this value on line %d", ErrUnsupported, node.Tag, node.Line)
	switch node.Kind {
	case yaml.MappingNode:
		if !function && node.Tag != "!!map" {
			return nil, unsupported
		}
		result := make(map[string]any, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			name := node.Content[i]
			if name.Kind != yaml.ScalarNode || name.Anchor != "" || name.Tag == "!!merge" || !strings.HasPrefix(name.Tag, "!!") || tagged(name) && name.Tag != "!!str" {
				return nil, fmt.Errorf("%w: a key on line %d is not plain text", ErrUnsupported, name.Line)
			}
			key := name.Value
			if _, duplicate := result[key]; duplicate {
				return nil, ErrDuplicate
			}
			value, err := fromYAML(node.Content[i+1])
			if err != nil {
				return nil, err
			}
			result[key] = value
		}
		return result, nil
	case yaml.SequenceNode:
		if !function && node.Tag != "!!seq" {
			return nil, unsupported
		}
		result := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := fromYAML(child)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	}
	switch text := node.Value; {
	case function, node.Tag == "!!str", node.Tag == "!!timestamp" && !tagged(node):
		return text, nil
	case node.Tag == "!!bool" && slices.Contains([]string{"true", "True", "TRUE"}, text):
		return true, nil
	case node.Tag == "!!bool" && slices.Contains([]string{"false", "False", "FALSE"}, text):
		return false, nil
	case node.Tag == "!!null" && slices.Contains([]string{"", "~", "null", "Null", "NULL"}, text):
		return nil, nil
	case node.Tag == "!!int", node.Tag == "!!float":
		return yamlNumber(node)
	}
	return nil, unsupported
}

// exactNumber is a number that CloudFormation turns back into the same text.
var exactNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,8})(\.0|\.[0-9]{0,2}[1-9])?$`)

// yamlNumber keeps what the author wrote. CloudFormation passes plain YAML such
// as 010 or 1.50 on as text, but shortens a number in JSON.
func yamlNumber(node *yaml.Node) (any, error) {
	switch text := node.Value; {
	case exactNumber.MatchString(text) && text != "-0" && (node.Tag == "!!float" || !strings.Contains(text, ".")):
		return json.Number(text), nil
	case !tagged(node):
		return text, nil
	}
	return nil, fmt.Errorf("%w: the number %s on line %d", ErrUnsupported, node.Value, node.Line)
}

func fields(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

// each visits resources of the selected types in a stable order.
func (t *Template) each(selected []string, visit func(id, kind string, resource, properties map[string]any) error) error {
	for _, id := range slices.Sorted(maps.Keys(t.resources)) {
		resource := fields(t.resources[id])
		kind, _ := resource["Type"].(string)
		if !slices.Contains(selected, kind) {
			continue
		}
		if err := visit(id, kind, resource, fields(resource["Properties"])); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
	}
	return nil
}

// Untagged reports a scalable target of the template without tags. Render moves
// them to a helper.
func (t *Template) Untagged(id string) bool {
	resource, helper := fields(t.resources[id]), fields(t.resources[id+TagsSuffix])
	return resource["Type"] == targetType && fields(resource["Properties"])["Tags"] == nil && helper["Type"] != TagsType
}

// Prepared reports whether a text says that Render wrote it. Only Original shows
// whether that is true.
func Prepared(text []byte) bool {
	document, err := decode(text)
	return err == nil && fields(document["Metadata"])[metadataKey] != nil
}

// CheckMetadata refuses metadata that Render would replace.
func (t *Template) CheckMetadata() error {
	section, stated := t.document["Metadata"]
	metadata, object := section.(map[string]any)
	if stated && !object {
		return errors.New("the Metadata section of the template must be an object")
	}
	if _, found := metadata[metadataKey]; found {
		return errors.New("the template contains reserved metadata")
	}
	return nil
}

// Has reports a resource of this type.
func (t *Template) Has(kind string) bool {
	for _, resource := range t.resources {
		if fields(resource)["Type"] == kind {
			return true
		}
	}
	return false
}

// Nested reports a stack whose template the emulator would read by itself.
func (t *Template) Nested() bool { return t.Has("AWS::CloudFormation::Stack") }

// arnProperties names the property that refers to content outside the stack.
var arnProperties = map[string]struct{ property, prefix string }{
	roleType:     {"ManagedPolicyArns", "arn:aws:iam::aws:policy/"},
	functionType: {"Layers", "arn:aws:lambda:"},
}

// External returns the AWS managed policies and layers that the selected
// types use and whose ARN does not depend on another resource.
func (t *Template) External(selected []string) []string {
	found := map[string]bool{}
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		if source, ok := arnProperties[kind]; ok {
			t.replace(properties[source.property], func(arn string) (string, bool) {
				if strings.HasPrefix(arn, source.prefix) {
					found[arn] = true
				}
				return "", false
			})
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// replace returns value with each constant string that choose accepts. The
// arguments of a function whose result depends on the stack are no ARNs.
func (t *Template) replace(value any, choose func(string) (string, bool)) any {
	return results(value, func(value any) any {
		if text, ok := t.constant(value); ok {
			if replacement, ok := choose(text); ok {
				return replacement
			}
		}
		return value
	})
}

// conditional returns the arguments of Fn::If: a condition and two values.
func conditional(value map[string]any) []any {
	if arguments, _ := value["Fn::If"].([]any); len(value) == 1 && len(arguments) == 3 {
		return arguments
	}
	return nil
}

// eachBranch visits a value, or both results of a condition instead.
func eachBranch(value any, visit func(any)) {
	if branches := conditional(fields(value)); branches != nil {
		eachBranch(branches[1], visit)
		eachBranch(branches[2], visit)
		return
	}
	visit(value)
}

// results changes everything that value can become: both results of a condition
// and each item of a list, instead of the condition and the list.
func results(value any, change func(any) any) any {
	if branches := conditional(fields(value)); branches != nil {
		branches[1], branches[2] = results(branches[1], change), results(branches[2], change)
		return value
	}
	items, ok := value.([]any)
	if !ok {
		return change(value)
	}
	for i := range items {
		items[i] = results(items[i], change)
	}
	return value
}

// substitution matches a name in the text of Fn::Sub.
var substitution = regexp.MustCompile(`\$\{[^}]*\}`)

// maxConstant is more than an ARN needs. Without a limit, each level of nested
// calls could double the text.
const maxConstant = 2048

// joined puts constant texts together, unless the result is too long.
func joined(texts []string, separator string) (string, bool) {
	size := -len(separator)
	for _, text := range texts {
		size += len(separator) + len(text)
	}
	if size > maxConstant {
		return "", false
	}
	return strings.Join(texts, separator), true
}

// constant evaluates the forms CDK uses to build an ARN from pseudo
// parameters. Anything that depends on the stack is not constant.
func (t *Template) constant(value any) (string, bool) {
	pseudo := map[string]string{"AWS::Partition": "aws", "AWS::Region": t.region, "AWS::URLSuffix": "amazonaws.com"}
	if text, ok := value.(string); ok {
		return text, true
	}
	if number, ok := value.(json.Number); ok {
		return number.String(), exactNumber.MatchString(number.String())
	}
	call := fields(value)
	if len(call) != 1 {
		return "", false
	}
	if name, ok := call["Ref"].(string); ok {
		text, ok := pseudo[name]
		return text, ok
	}
	pattern, values := call["Fn::Sub"], map[string]any{}
	if pair, _ := pattern.([]any); len(pair) == 2 {
		pattern, values = pair[0], fields(pair[1])
	}
	if text, ok := pattern.(string); ok && values != nil {
		var texts []string
		end, known := 0, map[string]string{} // A name can be used often, and its value can be another call.
		for _, at := range substitution.FindAllStringIndex(text, -1) {
			name := text[at[0]+2 : at[1]-1]
			result, ok := known[name]
			if !ok {
				value, own := values[name]
				if !own {
					value = map[string]any{"Ref": name}
				}
				if result, ok = t.constant(value); !ok {
					return "", false
				}
				known[name] = result
			}
			texts = append(texts, text[end:at[0]], result)
			end = at[1]
		}
		return joined(append(texts, text[end:]), "")
	}
	arguments, _ := call["Fn::Join"].([]any)
	if len(arguments) != 2 {
		return "", false
	}
	separator, okSeparator := arguments[0].(string)
	parts, okParts := arguments[1].([]any)
	if !okSeparator || !okParts {
		return "", false
	}
	texts := make([]string, len(parts))
	for i, part := range parts {
		text, ok := t.constant(part)
		if !ok {
			return "", false
		}
		texts[i] = text
	}
	return joined(texts, separator)
}

// Adapt rewrites values that the emulator cannot read or run, and reports any
// change:
//   - Booleans and numbers in an identity provider's details become text, which
//     is what Cognito stores.
//   - Node.js and Python functions load a layer from layers, which maps each
//     name that CompatLayers returned to the ARN of the published layer.
//   - A bucket policy names a CloudFront origin access identity by its ARN. The
//     emulator denies its canonical user when the policy also has a Deny.
//   - A permission for API Gateway accepts any value of a path parameter. The
//     emulator compares it with the path of the request, not of the route.
//   - A record set gets a spelling of its name that no other one has.
func (t *Template) Adapt(selected []string, layers map[string]string) bool {
	changed := false
	text := func(value any) any {
		switch v := value.(type) {
		case bool:
			changed = true
			return strconv.FormatBool(v)
		case json.Number:
			changed = true
			return v.String()
		}
		return value
	}
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		switch kind {
		case providerType:
			eachBranch(properties["ProviderDetails"], func(value any) {
				details := fields(value)
				if computed(details) {
					return
				}
				for name, value := range details {
					details[name] = results(value, text)
				}
			})
		case functionType:
			if layer := layers[compatLayer(properties)]; layer != "" {
				changed = loadCompat(properties, layer) || changed
			}
		case bucketPolicyType:
			eachBranch(properties["PolicyDocument"], func(document any) {
				results(fields(document)["Statement"], func(statement any) any {
					eachBranch(fields(statement)["Principal"], func(principal any) {
						changed = t.nameIdentity(fields(principal)) || changed
					})
					return statement
				})
			})
		case permissionType:
			if source := properties["SourceArn"]; source != nil && properties["Principal"] == "apigateway.amazonaws.com" {
				properties["SourceArn"] = results(source, func(value any) any { return anyParameter(value, &changed) })
			}
		case recordType:
			changed = spellRecord(properties) || changed
		}
		return nil
	})
	return changed
}

// pathParameter matches {name} and {name+}. It also matches ${name}, which
// belongs to Fn::Sub, and a dynamic reference {{resolve:...}}. Both stay.
var pathParameter = regexp.MustCompile(`\{\{[^{}]*\}\}|\$?\{[^{}]+\}`)

// anyParameter changes only text that becomes a part of the result. Another
// function than Fn::Join and Fn::Sub can read its arguments in any way.
func anyParameter(value any, changed *bool) any {
	if text, ok := value.(string); ok {
		opened := pathParameter.ReplaceAllStringFunc(text, func(name string) string {
			if name[0] == '$' || strings.HasPrefix(name, "{{") {
				return name
			}
			return "*"
		})
		*changed = *changed || opened != text
		return opened
	}
	call := fields(value)
	if len(call) != 1 {
		return value
	}
	open := func(value any) any { return anyParameter(value, changed) }
	if join, _ := call["Fn::Join"].([]any); len(join) == 2 {
		join[1] = results(join[1], open)
		between := false // The separator stands between two parts.
		eachBranch(join[1], func(parts any) {
			list, listed := parts.([]any)
			between = between || !listed || len(list) > 1
		})
		if between {
			join[0] = open(join[0])
		}
	}
	switch text := call["Fn::Sub"].(type) {
	case string:
		call["Fn::Sub"] = open(text)
	case []any:
		if len(text) == 2 {
			text[0] = open(text[0])
			for name, value := range fields(text[1]) {
				fields(text[1])[name] = results(value, open)
			}
		}
	}
	return value
}

// nameIdentity replaces the canonical user of an origin access identity in the
// same template. AWS treats both forms as the same principal.
func (t *Template) nameIdentity(principal map[string]any) bool {
	id, attribute := attributeOf(principal["CanonicalUser"])
	if len(principal) != 1 || attribute != "S3CanonicalUserId" || fields(t.resources[id])["Type"] != originIdentity {
		return false
	}
	delete(principal, "CanonicalUser")
	principal["AWS"] = map[string]any{"Fn::Join": []any{"", []any{"arn:aws:iam::cloudfront:user/CloudFront Origin Access Identity ", map[string]any{"Ref": id}}}}
	return true
}

// attributeOf returns the two parts of a Fn::GetAtt call.
func attributeOf(value any) (id, attribute string) {
	call := fields(value)["Fn::GetAtt"]
	if text, ok := call.(string); ok {
		id, attribute, _ = strings.Cut(text, ".")
		return id, attribute
	}
	if parts, _ := call.([]any); len(parts) == 2 {
		id, _ = parts[0].(string)
		attribute, _ = parts[1].(string)
	}
	return id, attribute
}

// computed reports a call of a template function.
func computed(value map[string]any) bool {
	for name := range value {
		return len(value) == 1 && (name == "Ref" || strings.HasPrefix(name, "Fn::"))
	}
	return false
}

// Custom returns the resources that need work through Tenka's custom resource
// topic: pools that ask only for software tokens, scalable targets with tags,
// API Gateway methods, function URLs, web ACL logging, pipelines, notification
// rules, bucket deployments, distributions whose domain name the template reads and
// WAF resources whose ID it reads.
func (t *Template) Custom(selected []string) ([]string, error) {
	ids, err := t.softwareTokenPools(selected)
	if err != nil {
		return nil, err
	}
	methods := map[[3]string]bool{}
	err = t.each(selected, func(id, kind string, _, properties map[string]any) error {
		switch {
		case kind == methodType:
			method, err := t.method(properties)
			if err != nil {
				return err
			}
			target := [3]string{method.RestApiId, method.ResourceId, method.HttpMethod}
			if methods[target] {
				return errors.New("the template defines this method twice on the same resource")
			}
			methods[target] = true
			ids = append(ids, id)
		case kind == targetType && properties["Tags"] != nil:
			if err := t.free(id + TagsSuffix); err != nil {
				return err
			}
			ids = append(ids, id)
		case kind == distributionType && t.reads(id, domainName, ""):
			if err := t.free(id + DomainSuffix); err != nil {
				return err
			}
			ids = append(ids, id)
		case kind == urlType:
			for name := range properties {
				// A custom resource takes every property, so nobody else tells.
				if !slices.Contains(urlProperties, name) {
					return fmt.Errorf("the simulator does not know the property %s of a function URL", name)
				}
			}
			if properties["TargetFunctionArn"] == nil || properties["AuthType"] == nil {
				return errors.New("a function URL needs TargetFunctionArn and AuthType")
			}
			ids = append(ids, id)
		case kind == loggingType:
			if err := checkLogging(properties); err != nil {
				return err
			}
			ids = append(ids, id)
		case kind == pipelineType:
			if err := checkPipeline(properties); err != nil {
				return err
			}
			ids = append(ids, id)
		case kind == ruleType:
			if err := checkRule(properties); err != nil {
				return err
			}
			ids = append(ids, id)
		case kind == deploymentType:
			if t.deploymentFunction(properties) == "" {
				return errors.New("the function of a bucket deployment must be in the same stack")
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil || !slices.Contains(selected, webACLType) {
		return ids, err
	}
	err = t.each(wafTypes, func(id, _ string, _, _ map[string]any) error {
		if !t.reads(id, wafID, "") {
			return nil
		}
		ids = append(ids, id)
		return t.free(id + WAFIDSuffix)
	})
	return ids, err
}

var urlProperties = []string{"AuthType", "Cors", "InvokeMode", "Qualifier", "TargetFunctionArn"}

// noValue takes the place of a property that a template leaves out.
const noValue = "AWS::NoValue"

// absent reports a property that a template leaves out, whatever its conditions
// are.
func absent(value any) bool {
	left := true
	eachBranch(value, func(value any) { left = left && (value == nil || fields(value)["Ref"] == noValue) })
	return left
}

// omittable reports a property that a template can leave out or leave empty.
// Only the emulator evaluates a condition or a function, so noValue counts
// wherever the value has it.
func omittable(value any) bool {
	found := false
	eachBranch(value, func(value any) {
		switch value := value.(type) {
		case nil:
			found = true
		case string:
			found = found || value == ""
		case []any:
			found = found || len(value) == 0 || slices.ContainsFunc(value, omittable)
		default:
			found = found || strings.Contains(fmt.Sprint(value), noValue)
		}
	})
	return found
}

// decidesMFA reports a pool whose template states a whole MFA policy, or the end
// of it, whatever its conditions are. An update of any other pool can reset the
// policy.
func decidesMFA(properties map[string]any) bool {
	mode := properties["MfaConfiguration"]
	return mode == "OFF" || !omittable(mode) && !omittable(properties["EnabledMfas"])
}

// generates reports resources that only the emulator can name, such as those of
// Fn::ForEach.
func (t *Template) generates() bool {
	for id := range t.resources {
		if strings.HasPrefix(id, "Fn::") {
			return true
		}
	}
	return false
}

// retains reports a bucket deployment that leaves its files when it ends, which
// is the default. The function takes the text "True" for false.
func retains(properties map[string]any) bool {
	value := properties["RetainOnDelete"]
	return absent(value) || value == true || value == "true"
}

// Succeeds reports whether an update needs Succeed.
func (t *Template) Succeeds() bool {
	found := t.generates()
	_ = t.each([]string{poolType, deploymentType, webACLType, tableType, restAPIType}, func(_, kind string, _, properties map[string]any) error {
		found = found || kind != poolType || !decidesMFA(properties)
		return nil
	})
	return found
}

// Managed reports a prepared template with a resource whose work an update can
// undo.
func (t *Template) Managed() bool {
	found := false
	_ = t.each(append(slices.Collect(maps.Keys(helpers)), deploymentType), func(_, _ string, _, properties map[string]any) error {
		found = found || properties[sealProperty] != nil
		return nil
	})
	return found
}

// Succeed prepares a template to take the place of present, which the stack has
// now:
//   - A pool that states no MFA policy any more keeps the one of its helper. The
//     emulator resets a policy that an update leaves out, so a template that
//     only can leave it out is refused.
//   - A bucket deployment changes its owner only if both templates keep the files
//     of a deployment that ends. The end of the old one could otherwise delete
//     the files of the new one.
//   - A web ACL, a table or a REST API with a helper stays with Tenka. The
//     emulator does not know what the helper changed.
func (t *Template) Succeed(present []byte, selected []string) error {
	old, unread := Parse(present, t.region)
	if unread != nil {
		old = &Template{} // Render did not write it, so Tenka owns nothing in it.
	}
	if t.generates() {
		if err := old.each(append(slices.Collect(maps.Keys(helpers)), deploymentType), func(id, kind string, _, properties map[string]any) error {
			id = strings.TrimSuffix(id, helpers[kind])
			if properties[sealProperty] != nil && t.resources[id] == nil {
				return fmt.Errorf("the template generates resources with a function, and %s could be one of them, without what Tenka did for it. State it under its own name, or generate no resource in this update", id)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return t.each([]string{poolType, deploymentType, webACLType, tableType, restAPIType}, func(id, kind string, resource, properties map[string]any) error {
		owned := slices.Contains(selected, kind)
		before := fields(old.resources[id])
		switch {
		case unread != nil && kind == deploymentType && owned:
			return fmt.Errorf("cannot read the present template of the stack: %w", unread)
		case before["Type"] != kind:
			return nil
		case kind != poolType && kind != deploymentType:
			helper, noun, given := WebACLSettingsType, "web ACL", kind
			switch kind {
			case tableType:
				helper, noun = TableIndexesType, "table"
			case restAPIType:
				helper, noun, given = MethodResponsesType, "API", MethodResponsesType
			}
			if !slices.Contains(selected, given) && fields(old.resources[id+helpers[helper]])["Type"] == helper {
				return fmt.Errorf("tenka changed the settings of this %s, so the emulator does not know them. Give %s to tenka in the policy again, or remove the %[1]s", noun, given)
			}
			return nil
		case kind == deploymentType:
			before = fields(before["Properties"])
			if owned != (before[sealProperty] != nil) && !(retains(before) && retains(properties)) {
				return errors.New("this bucket deployment changes its owner, and its end could delete the new files. Update the stack with RetainOnDelete set to true under the earlier policy first")
			}
			return nil
		}
		helper := fields(old.resources[id+MFASuffix])
		if helper["Type"] != MFAType || decidesMFA(properties) || properties == nil && resource["Properties"] != nil {
			return nil
		}
		if mode := properties["MfaConfiguration"]; !absent(mode) || !absent(properties["EnabledMfas"]) {
			name := "EnabledMfas"
			if omittable(mode) {
				name = "MfaConfiguration"
			}
			return fmt.Errorf("the template leaves out %s of this user pool, at least under a condition, and the update could reset its MFA policy. State MfaConfiguration and EnabledMfas without AWS::NoValue, or the MfaConfiguration OFF to end the policy", name)
		}
		mode, constant := fields(helper["Properties"])["MfaConfiguration"].(string)
		if !owned || !constant {
			return errors.New("the template no longer states the MFA policy of this user pool, and the update would reset it. State MfaConfiguration and EnabledMfas, or the MfaConfiguration OFF to end the policy")
		}
		if properties == nil {
			properties = map[string]any{}
			resource["Properties"] = properties
		}
		properties["MfaConfiguration"], properties["EnabledMfas"] = mode, []any{softwareToken}
		return nil
	})
}

// free reports whether the template can hold one more resource with this name.
// Parameters and resources share their names.
func (t *Template) free(id string) error {
	_, resource := t.resources[id]
	_, parameter := fields(t.document["Parameters"])[id]
	switch {
	case resource || parameter:
		return fmt.Errorf("logical ID %s is reserved", id)
	case len(id) > maxLogicalID:
		return fmt.Errorf("logical ID %s has more than %d characters", id, maxLogicalID)
	}
	return nil
}

// deploymentFunction returns the logical ID of the function that a bucket
// deployment calls.
func (t *Template) deploymentFunction(properties map[string]any) string {
	id, attribute := attributeOf(properties["ServiceToken"])
	if attribute != "Arn" || fields(t.resources[id])["Type"] != functionType {
		return ""
	}
	return id
}

// softwareTokenPools returns the pools that ask only for software tokens.
// CreateUserPool reads MfaConfiguration as SMS and needs an SNS role for it.
func (t *Template) softwareTokenPools(selected []string) ([]string, error) {
	var pools []string
	if !slices.Contains(selected, poolType) {
		return nil, nil
	}
	err := t.each([]string{poolType}, func(id, _ string, _, properties map[string]any) error {
		factors := properties["EnabledMfas"]
		if absent(factors) {
			return nil
		}
		list, ok := factors.([]any)
		if !ok {
			return errors.New("EnabledMfas must be a list")
		}
		for _, factor := range list {
			name, ok := factor.(string)
			if !ok {
				return errors.New("EnabledMfas must contain constant names")
			}
			if name != softwareToken {
				return nil
			}
		}
		if len(list) == 0 {
			return nil
		}
		if omittable(properties["MfaConfiguration"]) {
			return errors.New("EnabledMfas requires MfaConfiguration under every condition")
		}
		if err := t.free(id + MFASuffix); err != nil {
			return err
		}
		pools = append(pools, id)
		return nil
	})
	return pools, err
}

// Render applies the replacements and sends the work of the custom resources
// to topic, for the stack with this name or ARN. The original text travels in the
// template's metadata, so a later process with the same key can return it.
func (t *Template) Render(selected []string, replacements Replacements, custom []string, topic, stack, key string) ([]byte, error) {
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		if source, ok := arnProperties[kind]; ok && properties[source.property] != nil {
			properties[source.property] = t.replace(properties[source.property], func(arn string) (string, bool) {
				local, ok := replacements[arn]
				return local, ok
			})
		}
		return nil
	})
	var deploying []string
	for _, id := range custom {
		resource := fields(t.resources[id])
		properties := fields(resource["Properties"])
		var added map[string]any
		suffix := ""
		switch resource["Type"] {
		case poolType:
			mode := properties["MfaConfiguration"]
			delete(properties, "MfaConfiguration")
			delete(properties, "EnabledMfas")
			suffix, added = MFASuffix, map[string]any{"Type": MFAType, "Properties": map[string]any{
				"ServiceToken": topic, "UserPoolId": map[string]any{"Ref": id}, "MfaConfiguration": mode,
				// An update of the pool resets its MFA policy. Repeat the pool's
				// properties so that any change to them also updates this resource.
				"Pool": properties,
			}}
		case targetType:
			tags := properties["Tags"]
			delete(properties, "Tags")
			suffix, added = TagsSuffix, map[string]any{"Type": TagsType, "Properties": map[string]any{
				"ServiceToken": topic, "Target": map[string]any{"Ref": id}, "Tags": tags,
			}}
		case distributionType:
			suffix, added = DomainSuffix, map[string]any{"Type": DomainType, "Properties": map[string]any{
				"ServiceToken": topic, "DistributionId": map[string]any{"Ref": id},
			}}
			// With other origins, the distribution can have another name.
			if origins := fields(properties["DistributionConfig"])["Origins"]; origins != nil {
				fields(added["Properties"])["Origins"] = origins
			}
			t.reads(id, domainName, id+suffix)
		case wafTypes[0], wafTypes[1], wafTypes[2]:
			suffix, added = WAFIDSuffix, map[string]any{"Type": WAFIDType, "Properties": map[string]any{
				"ServiceToken": topic, "Reference": map[string]any{"Ref": id},
			}}
			t.reads(id, wafID, id+suffix)
		case webACLType:
			if after := t.after(resource); len(after) != 0 {
				resource["DependsOn"] = after
			}
			resource["Properties"] = t.kept[id]
			suffix, added = WebACLSettingsSuffix, map[string]any{"Type": WebACLSettingsType, "Properties": map[string]any{
				"ServiceToken": topic, "WebACLArn": map[string]any{"Fn::GetAtt": []any{id, "Arn"}}, "Settings": settings(properties),
				// The rollback of the first change deletes this resource. The web ACL
				// then gets these settings again.
				"Before": settings(t.kept[id]),
			}}
		case tableType:
			suffix, added = TableIndexesSuffix, t.keepIndexes(id, topic, resource, properties)
		case restAPIType:
			suffix, added = MethodResponsesSuffix, t.keepResponses(id, topic)
		case methodType, urlType, loggingType, pipelineType, ruleType:
			kind := map[any]string{methodType: MethodType, urlType: FunctionURLType, loggingType: WebACLLoggingType, pipelineType: PipelineType, ruleType: NotificationRuleType}[resource["Type"]]
			resource["Type"], properties["ServiceToken"], properties[sealProperty] = kind, topic, RequestSeal(key, stack, kind, id)
			continue
		case deploymentType:
			// The function keeps its role, which limits what Tenka may do. The
			// reference also keeps both until the deployment is deleted.
			function := t.deploymentFunction(properties)
			properties["ServiceToken"], properties[sealProperty] = topic, RequestSeal(key, stack, deploymentType, id)
			deploying = append(deploying, function)
			properties["TenkaFunction"] = map[string]any{"LogicalId": function, "Name": map[string]any{"Ref": function}}
			continue
		}
		if condition := resource["Condition"]; condition != nil {
			added["Condition"] = condition
		}
		fields(added["Properties"])[sealProperty] = RequestSeal(key, stack, fmt.Sprint(added["Type"]), id+suffix)
		t.resources[id+suffix] = added
	}
	slices.Sort(deploying)
	t.lighten(slices.Compact(deploying))
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	_, err := writer.Write(t.source)
	if err = errors.Join(err, writer.Close()); err != nil {
		return nil, err
	}
	metadata := fields(t.document["Metadata"])
	if metadata == nil {
		metadata = map[string]any{}
	}
	record := map[string]any{"Source": base64.StdEncoding.EncodeToString(packed.Bytes())}
	metadata[metadataKey] = record
	t.document["Metadata"] = metadata
	unsealed, err := encode(t.document)
	if err != nil {
		return nil, err
	}
	record["Seal"] = seal(unsealed, key)
	output, err := encode(t.document)
	if err == nil && len(output) > maxSource {
		err = fmt.Errorf("the prepared template exceeds %d bytes", maxSource)
	}
	return output, err
}

// encode writes only ASCII, because GetTemplate has a question mark in the
// place of every other character.
func encode(document map[string]any) ([]byte, error) {
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(document)
	var output bytes.Buffer
	for _, char := range strings.TrimSpace(text.String()) {
		if char < utf8.RuneSelf {
			output.WriteRune(char)
			continue
		}
		for _, unit := range utf16.Encode([]rune{char}) {
			fmt.Fprintf(&output, `\u%04x`, unit)
		}
	}
	return output.Bytes(), err
}

// seal covers the whole prepared template. Whoever may write a template can
// read a sealed one, and must not be able to show its original for another.
func seal(unsealed []byte, key string) string {
	code := hmac.New(sha256.New, []byte(metadataKey+key))
	code.Write(unsealed)
	return base64.StdEncoding.EncodeToString(code.Sum(nil))
}

// sealProperty holds the RequestSeal of a custom resource.
const sealProperty = "TenkaSeal"

// RequestSeal marks the requests of a custom resource that Render wrote into
// the template of a stack. stack is its name or its ARN.
func RequestSeal(key, stack, kind, logical string) string {
	if _, resource, ok := strings.Cut(stack, ":stack/"); ok {
		stack, _, _ = strings.Cut(resource, "/")
	}
	return seal([]byte(strings.Join([]string{sealProperty, stack, kind, logical}, "\n")), key)
}

// AsksTenka reports whether a template can hold a resource that Render wrote. Such a
// text can come back in every spelling that another program or a person gives it, so
// only the name of the seal counts, wherever it is. A text that this package cannot
// read can hold the name behind an escape, too.
func AsksTenka(text []byte) bool {
	root, err := Document(text)
	if err != nil {
		return bytes.Contains(text, []byte(sealProperty)) || bytes.Contains(text, []byte(`\`))
	}
	return holds(root, sealProperty)
}

// holds reports whether a key or a value of the tree is this text.
func holds(node *yaml.Node, text string) bool {
	return node.Kind == yaml.ScalarNode && node.Value == text || slices.ContainsFunc(node.Content, func(child *yaml.Node) bool { return holds(child, text) })
}

// Sealed reports whether the properties of a request carry this seal.
func Sealed(properties json.RawMessage, seal string) bool {
	var stated struct{ TenkaSeal string }
	return json.Unmarshal(properties, &stated) == nil && hmac.Equal([]byte(stated.TenkaSeal), []byte(seal))
}

// Original returns the text that Render started from. ok is false for a
// template that Render did not write with this key.
func Original(rendered []byte, key string) (source []byte, ok bool) {
	document, err := decode(rendered)
	if err != nil {
		return nil, false
	}
	record := fields(fields(document["Metadata"])[metadataKey])
	content, _ := record["Source"].(string)
	stated, _ := record["Seal"].(string)
	delete(record, "Seal")
	unsealed, err := encode(document)
	if err != nil || !hmac.Equal([]byte(stated), []byte(seal(unsealed, key))) {
		return nil, false
	}
	packed, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		return nil, false
	}
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, false
	}
	source, err = io.ReadAll(io.LimitReader(reader, maxSource+1))
	return source, err == nil && len(source) <= maxSource
}
