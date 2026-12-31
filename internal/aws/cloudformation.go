package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"go.yaml.in/yaml/v3"
)

var stackCreateName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]{0,127}$`)

type StackStore struct {
	delegatedIAM         bool
	db                   *sql.DB
	instanceRuntime      StackInstanceRuntime
	instanceAttempts     sync.Map
	internetGatewayPages ec2InternetGatewayPager
	routeTablePages      ec2RouteTablePager
	callbacks            *cfncallback.Store
	driver               stackDriver
}
type StackResource struct {
	LogicalID, Type, PhysicalID string
	Properties                  map[string]any
	Retain                      bool              `json:",omitempty"`
	NativeIAM                   *stackNativeIAM   `json:",omitempty"`
	StateHash                   string            `json:",omitempty"`
	StateParts                  map[string]string `json:",omitempty"`
	Custom                      *stackCustom      `json:",omitempty"`
	// Launch is the progress of the instance in a stack with custom resources.
	Launch string `json:",omitempty"`
}
type StackRecord struct {
	Status                    string `json:",omitempty"`
	ClientToken               string
	RequestHash               string
	Tags                      map[string]string
	Name, ID, Region, Created string
	Outputs                   map[string]string
	Resources                 []StackResource
	Parameters                map[string]string
	ResolvedParameters        map[string]string `json:",omitempty"`
	// Template is empty for a stack that an older version saved.
	Template     string         `json:",omitempty"`
	StatusReason string         `json:",omitempty"`
	Deferred     *stackDeferred `json:",omitempty"`
}

func NewStackStore(db *sql.DB) (*StackStore, error) {
	return NewStackStoreWithRoutes(db, nil)
}

// NewStackStoreWithRoutes snapshots IAM ownership at server startup. A
// delegated provider cannot participate in the native SQLite transaction.
func NewStackStoreWithRoutes(db *sql.DB, routes *ServiceRoutes) (*StackStore, error) {
	if _, err := NewELBStore(db); err != nil {
		return nil, err
	}
	if _, err := NewCloudFrontStore(db); err != nil {
		return nil, err
	}
	if _, err := NewEC2NetworkStore(db); err != nil {
		return nil, err
	}
	if err := initEC2NativeSecurityGroups(db); err != nil {
		return nil, err
	}
	if err := initEC2NetworkACLReplay(db); err != nil {
		return nil, err
	}
	if err := initEC2NativeNetworkACLAssociations(db); err != nil {
		return nil, err
	}
	if err := initEC2NativeRouteTableReplay(db); err != nil {
		return nil, err
	}
	if err := catalog.InitEBSStorage(db); err != nil {
		return nil, err
	}
	if _, err := NewAPIGatewayStore(db); err != nil {
		return nil, err
	}
	if _, err := NewLambdaPermissionStore(db); err != nil {
		return nil, err
	}
	if err := catalog.InitECSTaskStorage(db); err != nil {
		return nil, err
	}
	if err := catalog.InitECRStorage(db); err != nil {
		return nil, err
	}
	if _, err := NewIAMRoleStore(db); err != nil {
		return nil, err
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_cfn_stacks(region TEXT NOT NULL,name TEXT NOT NULL,id TEXT NOT NULL UNIQUE,document TEXT NOT NULL,PRIMARY KEY(region,name)); CREATE TABLE IF NOT EXISTS aws_cfn_ownership(namespace TEXT NOT NULL,kind TEXT NOT NULL,physical_id TEXT NOT NULL,stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id) ON DELETE RESTRICT,PRIMARY KEY(namespace,kind,physical_id));`)
	if err == nil {
		err = initStackS3History(db)
	}
	if err == nil {
		err = initStackWAF(db)
	}
	if err == nil {
		err = initStackEvents(db)
	}
	var callbacks *cfncallback.Store
	if err == nil {
		callbacks, err = cfncallback.New(db)
	}
	return &StackStore{db: db, callbacks: callbacks, driver: newStackDriver(), delegatedIAM: routes != nil && routes.external["iam"]}, err
}
func taggedYAML(n *yaml.Node) (any, error) {
	nodes := 0
	return stackTaggedYAMLNode(n, 0, &nodes)
}
func stackTaggedYAMLNode(n *yaml.Node, depth int, nodes *int) (any, error) {
	if n == nil || depth > stackConditionalDepth || *nodes >= stackConditionalNodes {
		return nil, fmt.Errorf("template exceeds local depth/node bound")
	}
	*nodes++
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) != 1 {
			return nil, fmt.Errorf("invalid template document")
		}
		return stackTaggedYAMLNode(n.Content[0], depth+1, nodes)
	}
	if n.Tag == "!Equals" || n.Tag == "!Not" || n.Tag == "!And" || n.Tag == "!If" || n.Tag == "!Select" || n.Tag == "!Join" || n.Tag == "!Split" {
		if n.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("intrinsic shorthand requires a sequence")
		}
		values := []any{}
		for _, child := range n.Content {
			value, err := stackTaggedYAMLNode(child, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return map[string]any{"Fn::" + strings.TrimPrefix(n.Tag, "!"): values}, nil
	}
	if n.Tag == "!Base64" || n.Tag == "!GetAZs" {
		if n.Kind == yaml.ScalarNode && n.Value == "" && n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) == 0 {
			return nil, fmt.Errorf("Base64/GetAZs requires an explicit operand")
		}
		if n.Kind != yaml.ScalarNode && n.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("Base64/GetAZs shorthand requires a scalar or mapping")
		}
		copy := *n
		copy.Tag = "!!str"
		if n.Kind == yaml.MappingNode {
			copy.Tag = "!!map"
		}
		value, err := stackTaggedYAMLNode(&copy, depth+1, nodes)
		if err != nil {
			return nil, err
		}
		return map[string]any{"Fn::" + n.Tag[1:]: value}, nil
	}
	if strings.HasPrefix(n.Tag, "!") && !strings.HasPrefix(n.Tag, "!!") && n.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("intrinsic shorthand must be scalar at line %d, column %d", n.Line, n.Column)
	}
	if n.Tag == "!Condition" {
		return map[string]any{"Condition": n.Value}, nil
	}
	if n.Tag == "!Ref" {
		return map[string]any{"Ref": n.Value}, nil
	}
	if n.Tag == "!Sub" {
		return map[string]any{"Fn::Sub": n.Value}, nil
	}
	if n.Tag == "!GetAtt" {
		return map[string]any{"Fn::GetAtt": n.Value}, nil
	}
	if strings.HasPrefix(n.Tag, "!") && !strings.HasPrefix(n.Tag, "!!") {
		return nil, fmt.Errorf("unsupported intrinsic tag %s", n.Tag)
	}
	switch n.Kind {
	case yaml.MappingNode:
		m := map[string]any{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i].Value
			if _, ok := m[k]; ok {
				return nil, fmt.Errorf("duplicate template key %s", k)
			}
			v, e := stackTaggedYAMLNode(n.Content[i+1], depth+1, nodes)
			if e != nil {
				return nil, e
			}
			m[k] = v
		}
		return m, nil
	case yaml.SequenceNode:
		a := []any{}
		for _, c := range n.Content {
			v, e := stackTaggedYAMLNode(c, depth+1, nodes)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		return a, nil
	case yaml.ScalarNode:
		if n.Tag == "!!bool" {
			return strings.EqualFold(n.Value, "true"), nil
		}
		if n.Tag == "!!null" {
			return nil, nil
		}
		return n.Value, nil
	}
	return nil, fmt.Errorf("unsupported YAML node")
}
func object(v any) map[string]any { m, _ := v.(map[string]any); return m }
func stringValue(v any) string    { s, _ := v.(string); return s }

func (v stackValues) resolve(value any) (any, error) {
	nodes := 0
	return v.resolveNode(value, 1, &nodes)
}

func (v stackValues) resolveNode(value any, depth int, nodes *int) (result any, err error) {
	*nodes++
	if depth > stackConditionalDepth || *nodes > stackConditionalNodes {
		return nil, fmt.Errorf("resolved value exceeds local depth/node bound")
	}
	defer func() {
		text, ok := result.(string)
		if ok && len(text) > stackIntrinsicStringBytes {
			result, err = nil, fmt.Errorf("resolved string exceeds local byte bound")
		}
		if err == nil && ok {
			err = v.budget.text(text)
		} else if err == nil {
			err = v.budget.take(len("false,")) // Also the brackets of a list or an object.
		}
	}()
	next := func(value any) (any, error) {
		return v.resolveNode(value, depth+1, nodes)
	}
	switch x := value.(type) {
	case string:
		return x, nil
	case bool:
		return x, nil
	case nil:
		return nil, nil
	case []any:
		r := []any{}
		for _, c := range x {
			item, e := next(c)
			if e != nil {
				return nil, e
			}
			r = append(r, item)
		}
		return r, nil
	case map[string]any:
		if raw, ok := x["Ref"]; ok {
			key := stringValue(raw)
			known, found := v.refs[key]
			if !found || len(x) != 1 {
				return nil, fmt.Errorf("unknown Ref %s", key)
			}
			return known, nil
		}
		if raw, ok := x["Fn::GetAtt"]; ok {
			key := stringValue(raw)
			if a, ok := raw.([]any); ok && len(a) == 2 {
				key = stringValue(a[0]) + "." + stringValue(a[1])
			}
			known, found := v.attrs[key]
			if !found || len(x) != 1 {
				return nil, fmt.Errorf("unknown GetAtt %s", key)
			}
			return known, nil
		}
		if raw, ok := x["Fn::Sub"]; ok {
			source, valid := raw.(string)
			if !valid || len(x) != 1 {
				return nil, fmt.Errorf("only scalar Fn::Sub is supported")
			}
			return v.sub(source)
		}
		for _, key := range []string{"Fn::Select", "Fn::GetAZs", "Fn::Base64", "Fn::Join", "Fn::Split"} {
			raw, ok := x[key]
			if !ok {
				continue
			}
			if len(x) != 1 {
				return nil, fmt.Errorf("intrinsic must have exactly one key")
			}
			if err := stackValueIntrinsicShape(key, raw); err != nil {
				return nil, err
			}
			switch key {
			case "Fn::Base64":
				value, err := next(raw)
				if err != nil {
					return nil, err
				}
				text, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("Base64 input must resolve to a string")
				}
				if base64.StdEncoding.EncodedLen(len(text)) > stackIntrinsicStringBytes {
					return nil, fmt.Errorf("Base64 result exceeds local byte bound")
				}
				return base64.StdEncoding.EncodeToString([]byte(text)), nil
			case "Fn::Join", "Fn::Split":
				args := raw.([]any)
				value, err := next(args[1])
				if err != nil {
					return nil, err
				}
				if key == "Fn::Join" {
					return stackJoin(args[0].(string), value)
				}
				parts, err := stackSplit(args[0].(string), value)
				for _, part := range parts {
					if err == nil {
						err = v.budget.text(part.(string))
					}
				}
				return parts, err
			case "Fn::GetAZs":
				value, err := next(raw)
				if err != nil {
					return nil, err
				}
				region, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("GetAZs region must resolve to a string")
				}
				if region == "" {
					region = v.refs["AWS::Region"]
				}
				zones, err := localAvailabilityZones(region)
				for _, zone := range zones {
					if err == nil {
						err = v.budget.text(zone.(string))
					}
				}
				return zones, err
			case "Fn::Select":
				args := raw.([]any)
				// Validate the index before resolving the list, preserving the
				// lossless numeric carrier without accepting arbitrary numbers
				// as ordinary template values.
				indexValue := args[0]
				if _, isRef := indexValue.(map[string]any); isRef {
					var err error
					indexValue, err = next(indexValue)
					if err != nil {
						return nil, err
					}
				}
				index, err := stackSelectIndex(indexValue)
				if err != nil {
					return nil, err
				}
				value, err := next(args[1])
				if err != nil {
					return nil, err
				}
				list, ok := value.([]any)
				if !ok || index >= len(list) {
					return nil, fmt.Errorf("Select requires a list with an in-range index")
				}
				for _, item := range list {
					if item == nil {
						return nil, fmt.Errorf("Select list cannot contain null")
					}
				}
				return list[index], nil
			}
		}
		r := map[string]any{}
		for k, c := range x {
			if strings.HasPrefix(k, "Fn::") {
				return nil, fmt.Errorf("unsupported intrinsic %s", k)
			}
			value, e := next(c)
			if e == nil {
				e = v.budget.text(k)
			}
			if e != nil {
				return nil, e
			}
			r[k] = value
		}
		return r, nil
	}
	return nil, fmt.Errorf("unsupported template value")
}

// walkStackReferences reports every name that Ref, Fn::GetAtt and Fn::Sub use in
// a template value: a logical ID, a parameter, or "LogicalID.Attribute".
func walkStackReferences(value any, add func(string)) {
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for field, item := range v {
				switch field {
				case "Ref":
					add(stringValue(item))
				case "Fn::GetAtt":
					if array, ok := item.([]any); ok && len(array) == 2 {
						add(stringValue(array[0]) + "." + stringValue(array[1]))
					} else {
						add(stringValue(item))
					}
				case "Fn::Sub":
					// The compiler has already validated substitution syntax.
					parts, _ := stackSubParts(stringValue(item))
					for _, part := range parts {
						if part.name != "" && !part.escaped {
							add(part.name)
						}
					}
				default:
					walk(item)
				}
			}
		}
	}
	walk(value)
}

// stackDependencies returns the resources that one declaration waits for.
func stackDependencies(raw, resources map[string]any) (map[string]bool, error) {
	dependencies := map[string]bool{}
	add := func(reference string) {
		name, _, _ := strings.Cut(reference, ".")
		if _, found := resources[name]; found {
			dependencies[name] = true
		}
	}
	if explicit, exists := raw["DependsOn"]; exists {
		var names []any
		switch v := explicit.(type) {
		case string:
			names = []any{v}
		case []any:
			names = v
		default:
			return nil, fmt.Errorf("DependsOn must be a logical ID or array of logical IDs")
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("DependsOn must not be empty")
		}
		for _, value := range names {
			name, valid := value.(string)
			if _, found := resources[name]; !valid || !found {
				return nil, fmt.Errorf("unknown DependsOn logical ID")
			}
			dependencies[name] = true
		}
	}
	walkStackReferences(raw["Properties"], add)
	return dependencies, nil
}

// resourceOrder rejects cycles and resolves forward Ref/GetAtt/Sub dependencies
// before evaluating properties. Logical-ID spelling must not change behavior.
func resourceOrder(resources map[string]any) ([]string, error) {
	keys := []string{}
	for key := range resources {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	state := map[string]int{}
	ordered := []string{}
	var visit func(string) error
	visit = func(key string) error {
		if state[key] == 2 {
			return nil
		}
		if state[key] == 1 {
			return fmt.Errorf("cyclic resource dependency: %s", key)
		}
		state[key] = 1
		dependencies, err := stackDependencies(object(resources[key]), resources)
		if err != nil {
			return err
		}
		names := []string{}
		for dependency := range dependencies {
			names = append(names, dependency)
		}
		sort.Strings(names)
		for _, dependency := range names {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		state[key] = 2
		ordered = append(ordered, key)
		return nil
	}
	for _, key := range keys {
		if err := visit(key); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

func compileStack(region, name, body string, parameters map[string]string, capabilities string) (StackRecord, error) {
	return compileStackWithParameters(region, name, body, parameters, capabilities, nil)
}

func compileStackWithParameters(region, name, body string, parameters map[string]string, capabilities string, resolveParameters stackParameterResolver) (StackRecord, error) {
	return compileStackWithResolvers(region, name, body, parameters, capabilities, resolveParameters, nil)
}

func compileStackWithResolvers(region, name, body string, parameters map[string]string, capabilities string, resolveParameters stackParameterResolver, nextTaskRevision func(stackID, family string) (int, error)) (StackRecord, error) {
	fail := func(message string) (StackRecord, error) {
		return StackRecord{}, ssmFailure{"ValidationError", message}
	}
	if !stackCreateName.MatchString(name) {
		return fail("Use a valid stack name.")
	}
	template, err := parseStackTemplate(body)
	if err != nil {
		return fail(err.Error())
	}
	resources := object(template["Resources"])
	// A UUID, because a template can take its first part for a short name.
	id := "arn:aws:cloudformation:" + region + ":000000000000:stack/" + name + "/" + wafNewID()
	record := StackRecord{Name: name, ID: id, Region: region, Created: time.Now().UTC().Format(time.RFC3339), Outputs: map[string]string{}, Parameters: map[string]string{}, Template: body}
	refs := map[string]string{"AWS::Region": region, "AWS::AccountId": "000000000000", "AWS::StackName": name, "AWS::StackId": id, "AWS::Partition": "aws", "AWS::URLSuffix": "amazonaws.com"}
	attrs := map[string]string{}
	resolver := newStackValues(refs, attrs)
	definitions := object(template["Parameters"])
	if _, exists := template["Parameters"]; exists && definitions == nil {
		return fail("Parameters must be an object.")
	}
	values, e := stackParameterValues(definitions, parameters)
	if e != nil {
		return fail(e.Error())
	}
	if err := checkStackRules(object(template["Rules"]), definitions, values, true); err != nil {
		return fail(err.Error())
	}
	for key, value := range values {
		if e = resolver.budget.text(key, value); e != nil {
			return fail(e.Error())
		}
		refs[key] = value
		record.Parameters[key] = value
	}
	requested := stackSSMRequests(definitions, values)
	if len(requested) != 0 {
		if resolveParameters == nil {
			return fail("SSM value parameters require local Parameter Store resolution.")
		}
		record.ResolvedParameters, e = resolveParameters(id, requested)
		if e != nil {
			return StackRecord{}, e
		}
		for key := range requested {
			value, ok := record.ResolvedParameters[key]
			if !ok {
				return fail("Missing resolved SSM parameter.")
			}
			if e = resolver.budget.text(key, value); e != nil {
				return fail(e.Error())
			}
			refs[key] = value
		}
	}
	conditionDefinitions := object(template["Conditions"])
	if _, exists := template["Conditions"]; exists && conditionDefinitions == nil {
		return fail("Conditions must be an object.")
	}
	conditions, e := stackConditionValues(conditionDefinitions, refs)
	if e != nil {
		return fail(e.Error())
	}
	enabled := map[string]bool{}
	for key, raw := range resources {
		if !stackConditionalName.MatchString(key) {
			return fail("Invalid resource logical ID.")
		}
		if _, exists := refs[key]; exists {
			return fail("Resource logical ID conflicts with parameter.")
		}
		selected, err := stackConditionalEnabled(object(raw), conditions)
		if err != nil {
			return fail(err.Error())
		}
		enabled[key] = selected
	}
	// Compile every declaration purely before filtering the native record. This
	// prevents conditions from hiding unsupported resource types/properties.
	prepared := map[string]any{}
	for key, raw := range resources {
		r := object(raw)
		selected, omit, err := stackSelectConditional(r["Properties"], conditions)
		if err != nil || omit {
			return fail("Invalid conditional resource properties.")
		}
		if err = stackConditionalLinks(r["Properties"], resources, refs, enabled, false); err != nil {
			return fail(err.Error())
		}
		if err = stackConditionalLinks(selected, resources, refs, enabled, enabled[key]); err != nil {
			return fail(err.Error())
		}
		if err = stackConditionalDependency(r["DependsOn"], resources, enabled, enabled[key]); err != nil {
			return fail(err.Error())
		}
		copy := map[string]any{}
		for field, value := range r {
			if field != "Condition" {
				copy[field] = value
			}
		}
		copy["Properties"] = selected
		prepared[key] = copy
	}
	resources = prepared
	keys, err := resourceOrder(resources)
	if err != nil {
		return fail(err.Error())
	}
	if err = checkStackCustomUse(resources); err != nil {
		return fail(err.Error())
	}
	var declaredRoles []StackResource
	nextRevision := map[string]int{}
	for _, key := range keys {
		raw := object(resources[key])
		kind := stringValue(raw["Type"])
		if stackCustomKind(kind) {
			custom, e := compileStackCustom(region, object(raw["Properties"]), resolver)
			if e != nil {
				return fail(key + ": " + e.Error())
			}
			if enabled[key] {
				if e = record.know(raw["Properties"], resolver); e != nil {
					return fail(e.Error())
				}
				record.Resources = append(record.Resources, StackResource{LogicalID: key, Type: kind, Custom: custom, Retain: raw["DeletionPolicy"] == "Retain"})
			}
			continue
		}

		resolved, e := resolver.resolve(raw["Properties"])
		if e != nil {
			return fail(e.Error())
		}
		properties := object(resolved)
		if resolved != nil && properties == nil {
			return fail("Resource Properties must be an object.")
		}
		physical := ""
		var wafRef string
		var nativeIAM *stackNativeIAM
		if kind == "AWS::EC2::Instance" {
			if e = stackInstanceInterface(properties); e == nil {
				physical, e = compileStackInstance(id, key, properties, attrs)
			}
			if e != nil {
				return fail(e.Error())
			}
		} else if stackNetworkKind(kind) {
			physical, e = compileStackNetwork(region, id, key, kind, properties, attrs)
			if e != nil {
				return fail(e.Error())
			}
		} else if kind == stackWebACL || kind == stackWebACLAssociation {
			physical, wafRef, e = compileStackWAF(region, id, key, kind, properties, attrs)
			if e != nil {
				return fail(e.Error())
			}
		} else if stackELBKind(kind) {
			physical, e = compileStackELB(region, name, id, key, kind, properties, attrs)
			if e != nil {
				return fail(e.Error())
			}
		} else if stackRDSKind(kind) {
			physical, e = compileStackRDS(region, name, id, key, kind, properties, attrs)
			if e != nil {
				return fail(key + ": " + e.Error())
			}
		} else if kind == stackRepository {
			physical, e = compileStackRepository(region, name, id, key, properties, attrs)
			if e != nil {
				return fail(key + ": " + e.Error())
			}
		} else if stackAPIKind(kind) {
			physical, e = compileStackAPI(region, id, key, kind, properties, attrs)
			if e != nil {
				return fail(e.Error())
			}
		} else if kind == stackVpcOrigin {
			if _, _, e := stackVpcOriginConfig(properties); e != nil {
				return fail(e.Error())
			}
			sum := sha256.Sum256([]byte(id + "\x00" + key))
			physical = "vo_" + hex.EncodeToString(sum[:8])
			attrs[key+".Id"] = physical
			attrs[key+".Arn"] = cloudFrontARNPrefix + physical
		} else if kind == "AWS::SSM::Parameter" {
			for k := range properties {
				switch k {
				case "Name", "Value", "Type", "Description", "Tier":
				default:
					return fail("Unsupported parameter property: " + k)
				}
			}
			physical = stringValue(properties["Name"])
			if _, named := properties["Name"]; !named {
				sum := sha256.Sum256([]byte(id + "\x00" + key))
				physical = "CFN-" + key + "-" + hex.EncodeToString(sum[:6])
			}
			parameterType := stringValue(properties["Type"])
			value := stringValue(properties["Value"])
			if !validParameterName(physical) || parameterType != "String" && parameterType != "StringList" || len(value) == 0 || len(value) > 4096 {
				return fail("Invalid or unsupported SSM parameter properties.")
			}
			if tier := stringValue(properties["Tier"]); tier != "" && tier != "Standard" {
				return fail("Only Standard parameters are supported.")
			}
			if parameterType == "StringList" {
				for _, item := range strings.Split(value, ",") {
					if strings.TrimSpace(item) == "" {
						return fail("StringList elements cannot be empty.")
					}
				}
			}
			if len(stringValue(properties["Description"])) > 1024 {
				return fail("Parameter description exceeds 1024 bytes.")
			}
			attrs[key+".Value"] = value
		} else if kind == stackTaskDefinition {
			family := stringValue(properties["Family"])
			revision := nextRevision[family]
			if revision == 0 {
				revision = 1
				if nextTaskRevision != nil && enabled[key] {
					revision, e = nextTaskRevision(id, family)
					if e != nil {
						return StackRecord{}, e
					}
				}
			}
			definition, err := prepareStackECSTask(region, properties, revision)
			if err != nil {
				return fail(err.Error())
			}
			if enabled[key] {
				nextRevision[family] = revision + 1
			}
			physical = definition.ARN()
			attrs[key+".TaskDefinitionArn"] = physical
		} else if kind == "AWS::Lambda::Function" {
			f, e := compileStackFunction(region, name, id, key, properties)
			if e != nil {
				return StackRecord{}, e
			}
			physical = f.Name
			attrs[key+".Arn"] = lambdaARN(region, physical)
		} else if kind == "AWS::S3::Bucket" {
			physical, e = compileS3Bucket(name, id, key, properties)
			if e != nil {
				return StackRecord{}, e
			}
			attrs[key+".Arn"] = "arn:aws:s3:::" + physical
		} else if kind == stackLogGroup {
			physical, e = compileStackLogGroup(name, id, key, properties)
			if e != nil {
				return fail(key + ": " + e.Error())
			}
			attrs[key+".Arn"] = logsGroupARN(region, physical) + ":*"
		} else if kind == "AWS::IAM::InstanceProfile" {
			physical, nativeIAM, e = compileStackNativeIAM(name, id, key, kind, capabilities, properties)
			if e != nil {
				return fail(e.Error())
			}
			attrs[key+".Arn"] = iamInstanceProfileARN + physical
		} else if kind == stackManagedPolicy {
			physical, nativeIAM, e = compileStackManagedPolicy(name, id, key, capabilities, properties)
			if e != nil {
				return fail(e.Error())
			}
			attrs[key+".PolicyArn"] = physical
		} else {
			physical = stackIAMRolePhysicalName(name, id, key, properties)
			attrs[key+".Arn"] = "arn:aws:iam::000000000000:role/" + physical
		}

		refs[key] = physical
		if wafRef != "" {
			refs[key] = wafRef
		}
		if kind == "AWS::ApiGateway::Stage" {
			refs[key] = stringValue(properties["StageName"])
		}
		compiled := StackResource{LogicalID: key, Type: kind, PhysicalID: physical, Properties: properties, NativeIAM: nativeIAM, Retain: raw["DeletionPolicy"] == "Retain"}
		if kind == "AWS::IAM::Role" {
			declaredRoles = append(declaredRoles, compiled)
		}
		if enabled[key] {
			record.Resources = append(record.Resources, compiled)
		}
	}
	if e := compileStackIAMRoles(&record, declaredRoles, capabilities); e != nil {
		return fail(e.Error())
	}
	if e := checkStackDatabase(record); e != nil {
		return fail(e.Error())
	}
	outputs := object(template["Outputs"])
	if _, exists := template["Outputs"]; exists && outputs == nil {
		return fail("Outputs must be an object.")
	}
	for key, raw := range outputs {
		output, ok := raw.(map[string]any)
		if !ok {
			return fail("Output must be an object.")
		}
		if _, exists := output["Value"]; !exists {
			return fail("Output requires Value.")
		}
		if raw, exists := output["Description"]; exists {
			if _, ok := raw.(string); !ok {
				return fail("Output Description must be a string.")
			}
		}
		for field := range output {
			if field != "Value" && field != "Description" && field != "Condition" {
				return fail("Unsupported output attribute: " + field)
			}
		}
		selected, e := stackConditionalEnabled(output, conditions)
		if e != nil {
			return fail(e.Error())
		}
		projected, omit, e := stackSelectConditional(output["Value"], conditions)
		if e != nil || omit {
			return fail("Invalid conditional output value.")
		}
		if e = stackConditionalLinks(output["Value"], resources, refs, enabled, false); e != nil {
			return fail(e.Error())
		}
		if !selected {
			continue
		}
		if e = stackConditionalLinks(projected, resources, refs, enabled, true); e != nil {
			return fail(e.Error())
		}
		if usesStackCustom(projected, resources) {
			if stackGivesList(projected) {
				return fail("Outputs must resolve to strings.") // Before a function runs.
			}
			if e = record.know(projected, resolver); e != nil {
				return fail(e.Error())
			}
			if record.Deferred.Outputs[key], e = stackCustomScalars(projected); e != nil {
				return fail(e.Error())
			}
			continue
		}
		v, e := resolver.resolve(projected)
		if e != nil {
			return fail(e.Error())
		}
		s, ok := v.(string)
		if !ok {
			return fail("Outputs must resolve to strings.")
		}
		if record.Deferred != nil {
			record.Deferred.Outputs[key] = s // Shown once every function has answered.
			continue
		}
		record.Outputs[key] = s
	}
	if record.Deferred != nil {
		record.Deferred.Left = *resolver.budget
	}
	return record, nil
}
func (s *StackStore) Create(record StackRecord) error {
	return s.createChecked(record, nil)
}
func (s *StackStore) createChecked(record StackRecord, authorize func(string, string) error) error {
	return s.createCheckedContext(context.Background(), record, authorize)
}

// stackConflict is the refusal of a name that is taken or of a value that the
// store of the resource doesn't accept. Any other error stays a failure.
func stackConflict(err error, message string) error {
	var refused ssmFailure
	if errors.As(err, &refused) || errors.Is(err, sqlite3.CONSTRAINT) {
		return ssmFailure{"AlreadyExistsException", message}
	}
	return err
}
func (s *StackStore) createCheckedContext(ctx context.Context, record StackRecord, authorize func(string, string) error) error {
	if err := s.checkPolicyOwner(record); err != nil {
		return err
	}
	entry, prepareErr := s.prepareStackInstance(ctx, record)
	if prepareErr != nil {
		return prepareErr
	}
	custom := hasStackCustom(record)
	if entry != nil || custom {
		record.Status = "CREATE_IN_PROGRESS"
	}
	// Admission/generation snapshots belong to this attempt. A rolled-back
	// creation must not mutate a caller's reusable compiled record.
	record.Resources = append([]StackResource(nil), record.Resources...)
	for i := range record.Resources {
		if state := record.Resources[i].NativeIAM; state != nil {
			copy := *state
			record.Resources[i].NativeIAM = &copy
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = admitStackIAM(tx, &record); err != nil {
		return err
	}
	if authorize != nil {
		if err = stackResourcePermissions(record, false, authorize); err != nil {
			return err
		}
	}
	var count int
	if err = tx.QueryRow("SELECT count(*) FROM aws_cfn_stacks").Scan(&count); err != nil {
		return err
	}
	if count >= 100 {
		return ssmFailure{"LimitExceededException", "Simulator stack limit reached."}
	}
	document, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(document) > stackDocumentBytes/2 {
		return ssmFailure{"ValidationError", "The template, parameters and tags of the stack exceed 8 MiB as they are saved."}
	}
	if _, err = tx.Exec("INSERT INTO aws_cfn_stacks VALUES(?,?,?,?)", record.Region, record.Name, record.ID, string(document)); err != nil {
		return stackConflict(err, "Stack already exists.")
	}
	if err = beginStackEvents(tx, record); err != nil {
		return err
	}
	if err = appendStackEvent(tx, record, nil, "CREATE_IN_PROGRESS"); err != nil {
		return err
	}
	for index := range record.Resources {
		r := record.Resources[index]
		if r.Custom != nil {
			continue // Its function runs once the native resources are committed.
		}
		if !instanceWaits(record, r) {
			if err = appendStackEvent(tx, record, &r, "CREATE_IN_PROGRESS"); err != nil {
				return err
			}
		}
		if r.Type == "AWS::EC2::Instance" {
			if entry == nil {
				return fmt.Errorf("missing local instance attempt")
			}
			if _, err = tx.Exec("INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)", stackResourceNamespace(record.Region, r.Type), r.Type, r.PhysicalID, record.ID); err != nil {
				return err
			}
			continue // Remains IN_PROGRESS until actual readiness outside SQL.
		}
		if r.Type == stackDBInstance {
			if err = createStackRDS(ctx, tx, record, r); err != nil {
				return err
			}
			continue // Remains IN_PROGRESS until the instance has started its engine.
		}
		if r.Type == stackTaskDefinition {
			if err = createStackECSTask(tx, record, r); err != nil {
				return err
			}
			if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
				return err
			}
			continue
		}
		if r.NativeIAM != nil {
			if err = createStackIAM(tx, record, &r); err != nil {
				return err
			}
			record.Resources[index] = r
			if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
				return err
			}
			continue
		}
		if stackNetworkKind(r.Type) {
			if err = createStackNetwork(context.Background(), tx, record, r); err != nil {
				return err
			}
			if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
				return err
			}
			continue
		}
		if stackAPIKind(r.Type) {
			if err = claimStackAPI(tx, record, r); err != nil {
				return err
			}
			if err = createStackAPI(context.Background(), tx, record, r); err != nil {
				return err
			}
			if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
				return err
			}
			continue
		}
		if r.Type == stackWebACL || r.Type == stackWebACLAssociation || r.Type == stackVpcOrigin || r.Type == stackDBSubnetGroup || r.Type == stackRepository || stackELBKind(r.Type) {
			if r.Type == stackRepository {
				err = createStackRepository(ctx, tx, record, &r)
			} else if stackELBKind(r.Type) {
				err = createStackELB(ctx, tx, record, r)
			} else if r.Type == stackDBSubnetGroup {
				err = createStackRDS(ctx, tx, record, r)
			} else if r.Type == stackVpcOrigin {
				err = createStackVpcOrigin(ctx, tx, record, &r)
			} else {
				err = createStackWAF(ctx, tx, record, &r)
			}
			if err != nil {
				return err
			}
			record.Resources[index] = r
			if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
				return err
			}
			continue
		}
		table, limit := "aws_ssm_parameters", 1000
		if r.Type == "AWS::S3::Bucket" {
			table, limit = "buckets", core.MaxBuckets
		}
		if r.Type == "AWS::Lambda::Function" {
			table, limit = "aws_lambda_functions", 100
		}
		if r.Type == stackLogGroup {
			table, limit = "aws_logs_groups", 100
		}
		if r.Type == "AWS::IAM::Role" {
			table, limit = "identity_policies", 1000
			var reserved int
			if err = tx.QueryRow("SELECT (SELECT count(*) FROM aws_iam_roles WHERE name=?)+(SELECT count(*) FROM identity_policies WHERE lower(name)=lower(?))", r.PhysicalID, r.PhysicalID).Scan(&reserved); err != nil {
				return err
			}
			if reserved != 0 {
				return ssmFailure{"AlreadyExistsException", "Role name belongs to a native or existing local identity."}
			}
		}
		if err = tx.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return ssmFailure{"LimitExceededException", "Simulator resource limit reached."}
		}
		namespace := stackResourceNamespace(record.Region, r.Type)
		if _, err = tx.Exec("INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)", namespace, r.Type, r.PhysicalID, record.ID); err != nil {
			return stackConflict(err, "Resource belongs to an existing stack, including drifted resources.")
		}
		if r.Type == "AWS::SSM::Parameter" {
			_, err = tx.Exec("INSERT INTO aws_ssm_parameters VALUES(?,?,?,?,?,?,?)", record.Region, r.PhysicalID, stringValue(r.Properties["Type"]), stringValue(r.Properties["Value"]), stringValue(r.Properties["Description"]), 1, float64(time.Now().UnixMilli())/1000)
		} else if r.Type == "AWS::Lambda::Function" {
			var f LambdaFunction
			f, err = compileStackFunction(record.Region, record.Name, record.ID, r.LogicalID, r.Properties)
			if err == nil {
				// Persisted physical IDs remain authoritative across code upgrades.
				f.Name = r.PhysicalID
				err = saveLambdaFunction(tx, &f, true, "")
			}
		} else if r.Type == "AWS::S3::Bucket" {
			err = createStackBucket(tx, record.Region, r)
			if err == nil && custom {
				err = bindStackBucket(ctx, tx, record, r.PhysicalID)
			}
		} else if r.Type == stackLogGroup {
			err = createStackLogGroup(ctx, tx, record.Region, r)
		} else if r.Type == "AWS::IAM::Role" {
			_, err = tx.Exec("INSERT INTO identity_policies VALUES(?,?)", r.PhysicalID, stringValue(r.Properties["SimulatorPolicy"]))
		} else {
			return ssmFailure{"ValidationError", "Unsupported stored stack resource type."}
		}
		if err != nil {
			return stackConflict(err, "A resource already exists or its creation was rejected.")
		}
		if err = appendStackEvent(tx, record, &r, "CREATE_COMPLETE"); err != nil {
			return err
		}
	}
	if err = saveStackAPIFingerprints(tx, &record); err != nil {
		return err
	}
	if entry == nil && !custom {
		if err = finishStackEvents(tx, record, false); err != nil {
			return err
		}
	}
	if err = checkStackIAM(tx, record, "created"); err != nil {
		return err
	}
	if err = checkStackWAF(ctx, tx, record, false); err != nil {
		return err
	}
	if err = checkStackOwnershipDocument(tx, record); err != nil {
		return err
	}
	if entry == nil {
		if err = tx.Commit(); err == nil && custom {
			s.driver.notify()
		}
		return err
	}
	// All declarations and claims now exist in this transaction. Refuse bad
	// placement before publishing pending state; Launch only runs after commit.
	if err = validateStackInstancePlacement(ctx, tx, record, entry.resource); err != nil {
		return err
	}
	if _, loaded := s.instanceAttempts.LoadOrStore(record.ID, entry); loaded {
		return fmt.Errorf("instance attempt already retained")
	}
	if err = tx.Commit(); err != nil {
		s.instanceAttempts.Delete(record.ID)
		return err
	}
	if custom {
		s.driver.notify() // The driver starts it after the custom resources.
		return nil
	}
	return s.launchStackInstance(ctx, record, entry)
}

// stackCapabilities are the values that CreateStack accepts. Templates with a
// macro are refused, so CAPABILITY_AUTO_EXPAND changes nothing.
var stackCapabilities = []string{"CAPABILITY_IAM", "CAPABILITY_NAMED_IAM", "CAPABILITY_AUTO_EXPAND"}

// stackIAMCapability returns the wider of the two that concern IAM.
func stackIAMCapability(acknowledged []string) string {
	for _, name := range []string{"CAPABILITY_NAMED_IAM", "CAPABILITY_IAM"} {
		if slices.Contains(acknowledged, name) {
			return name
		}
	}
	return ""
}

type stackQuery interface {
	Query(string, ...any) (*sql.Rows, error)
}

func (s *StackStore) Records(region, name string) ([]StackRecord, error) {
	return stackRecords(s.db, region, name)
}
func stackRecords(query stackQuery, region, name string) ([]StackRecord, error) {
	rows, err := query.Query("SELECT document FROM aws_cfn_stacks WHERE region=? AND (?='' OR name=? OR id=?) ORDER BY name", region, name, name, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []StackRecord{}
	for rows.Next() {
		var data string
		var record StackRecord
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if name != "" && len(records) == 0 {
		return nil, ssmFailure{"ValidationError", "Stack does not exist."}
	}
	return records, nil
}
func (s *StackStore) Delete(region, name string) error {
	return s.deleteChecked(region, name, nil)
}
func (s *StackStore) deleteChecked(region, name string, authorize func(StackRecord) error) error {
	return s.deleteCheckedContext(context.Background(), region, name, authorize)
}
func (s *StackStore) deleteCheckedContext(ctx context.Context, region, name string, authorize func(StackRecord) error, retain ...string) error {
	return s.deleteRequest(ctx, region, name, "", authorize, retain...)
}

// deleteRequest deletes one stack. A repeated token answers for the deletion
// that it already made, and never deletes a newer stack of the same name.
func (s *StackStore) deleteRequest(ctx context.Context, region, name, token string, authorize func(StackRecord) error, retain ...string) error {
	// Capture and authorize an incarnation before invalidating live network NICs.
	// No SQL transaction is held while seal/join waits for packet callbacks.
	captured, err := stackRecords(s.db, region, name)
	// Read the token after the capture: a captured replacement exists only once
	// the deletion that freed its name, and saved the token, has committed.
	if deleted, e := s.deletedByToken(region, name, token); e != nil {
		return e
	} else if deleted != nil {
		if authorize != nil {
			return authorize(*deleted)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(captured) != 1 {
		return ssmFailure{"ValidationError", "Specify exactly one stack."}
	}
	if authorize != nil {
		if err = authorize(captured[0]); err != nil {
			return err
		}
	}
	// Refuse before the instance stops. The transaction below checks again.
	if err = retainStackCustom(captured[0], retain); err != nil {
		return err
	}
	if err = s.checkPolicyOwner(captured[0]); err != nil {
		return err
	}
	if err = checkStackFree(ctx, s.db, captured[0]); err != nil {
		return err
	}
	// With custom resources this request removes nothing: the driver stops the
	// instance before it does.
	custom, hasNetwork := hasStackCustom(captured[0]), false
	if !custom {
		if captured[0].instance() != nil {
			if err = checkStackRepositories(s.db, captured[0]); err != nil {
				return err
			}
		}
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 15*time.Second)
		cleanupErr := s.sealStackInstance(cleanupCtx, captured[0])
		cancelCleanup()
		if cleanupErr != nil {
			var failure ssmFailure
			if errors.As(cleanupErr, &failure) {
				return failure
			}
			instance := captured[0].instance()
			reason := "Stop the instance on the original host and retry DeleteStack."
			if errors.Is(cleanupErr, errInstanceNotRetained) {
				reason = "The VM launch records are missing or inconsistent. Check the original Simulator database and QEMU process before retrying DeleteStack."
			}
			return errors.Join(ssmFailure{"ValidationError", fmt.Sprintf("Cannot confirm that instance %s stopped. The stack was kept. %s", instance.PhysicalID, reason)}, cleanupErr)
		}
	}
	for _, resource := range captured[0].Resources {
		if stackNetworkKind(resource.Type) {
			hasNetwork = true
		}
	}
	if hasNetwork && !custom {
		release := (&EC2NetworkStore{db: s.db}).BeginMutation(region, captured[0].ID)
		defer release()
	}

	// Acquire the immediate write transaction before reading the stack. A stale
	// delete must never remove a replacement stack that reclaimed physical names.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	records, err := stackRecords(tx, region, name)
	if err != nil {
		return err
	}
	if len(records) != 1 {
		return ssmFailure{"ValidationError", "Specify exactly one stack."}
	}
	if records[0].ID != captured[0].ID {
		return ssmFailure{"ValidationError", "Stack incarnation changed before cleanup."}
	}

	// Resolve and authorize the exact ID while holding the same write lock;
	// authorizing a name before this transaction would permit replacement races.
	if authorize != nil {
		if err = authorize(records[0]); err != nil {
			return err
		}
	}
	if err = retainStackCustom(records[0], retain); err != nil {
		return err
	}
	if err = beginStackEvents(tx, records[0]); err != nil {
		return err
	}
	if err = saveStackDeleteToken(tx, records[0], token); err != nil {
		return err
	}
	if hasStackCustom(records[0]) {
		return s.beginStackDelete(ctx, tx, records[0])
	}
	if err = appendStackEvent(tx, records[0], nil, "DELETE_IN_PROGRESS"); err != nil {
		return err
	}
	if err = s.removeStack(ctx, tx, records[0]); err != nil {
		if instance := records[0].instance(); instance != nil && errors.Is(err, errGuestLease) {
			return errors.Join(ssmFailure{"ValidationError", fmt.Sprintf("Cannot safely remove the VM records for %s. The stack was kept. Check the original Simulator database before retrying DeleteStack.", instance.PhysicalID)}, err)
		}
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.forgetStackInstance(records[0].ID)
	return nil
}

// removeStack removes the native resources, claims and row of one stack.
func (s *StackStore) removeStack(ctx context.Context, tx *sql.Tx, record StackRecord) error {
	inventoryRetirements, err := removeStackResources(ctx, tx, record)
	if err != nil {
		return err
	}
	result, err := tx.Exec("DELETE FROM aws_cfn_stacks WHERE id=?", record.ID)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if removed != 1 {
		return errors.New("stack cleanup did not remove exactly the selected stack")
	}
	// Event completion and retention can trigger further writes. Finish them
	// before the final acknowledgement checks; only commit may follow those.
	if err = finishStackEvents(tx, record, true); err != nil {
		return err
	}
	var remainingStack, remainingClaims int
	if err = tx.QueryRow("SELECT (SELECT count(*) FROM aws_cfn_stacks WHERE id=?),(SELECT count(*) FROM aws_cfn_ownership WHERE stack_id=?)", record.ID, record.ID).Scan(&remainingStack, &remainingClaims); err != nil {
		return err
	}
	if remainingStack != 0 || remainingClaims != 0 {
		return errors.New("stack cleanup postcondition failed")
	}
	return checkStackRemoved(ctx, tx, record, inventoryRetirements)
}

// removeStackResources removes the native resources in reverse order and drops
// their claims. The caller decides what becomes of the stack itself.
func removeStackResources(ctx context.Context, tx *sql.Tx, record StackRecord) ([]stackInventoryRetirement, error) {
	err := checkStackIAM(tx, record, "before-delete")
	if err != nil {
		return nil, err
	}
	if err = checkStackAPIFingerprints(tx, record); err != nil {
		return nil, err
	}
	var inventoryRetirements []stackInventoryRetirement
	for i := len(record.Resources) - 1; i >= 0; i-- {
		r := record.Resources[i]
		if r.Custom != nil {
			continue // Its function has already answered the Delete request.
		}
		waits := instanceWaits(record, r) // A resource that never started has no events.
		if !waits {
			if err = appendStackEvent(tx, record, &r, "DELETE_IN_PROGRESS"); err != nil {
				return nil, err
			}
		}
		namespace := stackResourceNamespace(record.Region, r.Type)
		var owned int
		if err = tx.QueryRow("SELECT count(*) FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?", namespace, r.Type, r.PhysicalID, record.ID).Scan(&owned); err != nil {
			return nil, err
		}
		if owned != 1 {
			return nil, ssmFailure{"ValidationError", "Stack resource ownership changed; deletion refused."}
		}
		if r.Type == stackTaskDefinition {
			if r.Retain {
				if err = appendStackEvent(tx, record, &r, "DELETE_SKIPPED"); err != nil {
					return nil, err
				}
				continue
			}
			err = catalog.DeregisterStackTaskDefinition(tx, record.Region, r.PhysicalID)
		} else if r.NativeIAM != nil {
			err = deleteStackIAM(tx, r)
		} else if r.Type == "AWS::EC2::Instance" {
			// Physical cleanup completed outside this transaction.
			// Failed final ownership/SQL checks must preserve its inventory.
			var proof stackInventoryRetirement
			proof, err = retireStackInventory(context.Background(), tx, record, r)
			if err == nil {
				err = retireStackVM(ctx, tx, record, r, &proof)
			}
			if err == nil {
				inventoryRetirements = append(inventoryRetirements, proof)
			}
		} else if stackNetworkKind(r.Type) {
			err = deleteStackNetwork(context.Background(), tx, record, r)
		} else if stackAPIKind(r.Type) {
			err = deleteStackAPI(context.Background(), tx, record.Region, r)
		} else if stackELBKind(r.Type) {
			err = deleteStackELB(ctx, tx, record, r)
		} else if r.Type == stackRepository {
			err = deleteStackRepository(tx, record, r)
		} else if stackRDSKind(r.Type) {
			err = deleteStackRDS(ctx, tx, record, r)
		} else if r.Type == stackWebACL || r.Type == stackWebACLAssociation {
			err = deleteStackWAF(ctx, tx, record, r)
		} else if r.Type == stackVpcOrigin {
			err = deleteStackVpcOrigin(context.Background(), tx, r)
		} else if r.Type == "AWS::SSM::Parameter" {
			_, err = tx.Exec("DELETE FROM aws_ssm_parameters WHERE region=? AND name=?", record.Region, r.PhysicalID)
		} else if r.Type == "AWS::Lambda::Function" {
			_, err = tx.Exec("DELETE FROM aws_lambda_functions WHERE region=? AND name=?", record.Region, r.PhysicalID)
		} else if r.Type == stackLogGroup {
			_, err = tx.Exec("DELETE FROM aws_logs_groups WHERE region=? AND name=?", record.Region, r.PhysicalID)
		} else if r.Type == "AWS::S3::Bucket" {
			err = removeStackBucket(tx, record.ID, r.PhysicalID)
			if core.Code(err) == "NoSuchBucket" {
				err = nil
			} else if core.Code(err) == "BucketNotEmpty" {
				return nil, ssmFailure{"ValidationError", "S3 bucket retains objects, versions, delete markers or multipart uploads; empty it explicitly before DeleteStack."}
			}
		} else if r.Type == "AWS::IAM::Role" {
			var native int
			if err = tx.QueryRow("SELECT count(*) FROM aws_iam_roles WHERE name=?", r.PhysicalID).Scan(&native); err != nil {
				return nil, err
			}
			if native != 0 {
				return nil, ssmFailure{"ValidationError", "Legacy stack cleanup cannot adopt native IAM ownership."}
			}
			_, err = tx.Exec("DELETE FROM identity_policies WHERE name=?", r.PhysicalID)
		} else {
			return nil, ssmFailure{"ValidationError", "Unsupported stored stack resource type."}
		}
		if err != nil {
			return nil, err
		}
		if waits {
			continue
		}
		if err = appendStackEvent(tx, record, &r, "DELETE_COMPLETE"); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("DELETE FROM aws_cfn_ownership WHERE stack_id=?", record.ID); err != nil {
		return nil, err
	}
	return inventoryRetirements, nil
}

// checkStackRemoved verifies every removal after the last write.
func checkStackRemoved(ctx context.Context, tx *sql.Tx, record StackRecord, inventoryRetirements []stackInventoryRetirement) error {
	err := checkStackWAF(ctx, tx, record, true)
	if err != nil {
		return err
	}
	if err = checkStackIAM(tx, record, "deleted"); err != nil {
		return err
	}
	// Verify physical effects after every cleanup write. A trigger on a later
	// resource/claim/stack/event/history write must not resurrect a resource.
	for _, resource := range record.Resources {
		var remaining int
		if stackNetworkKind(resource.Type) {
			if err = tx.QueryRow("SELECT count(*) FROM aws_ec2_network_resources WHERE region=? AND id=?", record.Region, resource.PhysicalID).Scan(&remaining); err != nil {
				return err
			}
			if remaining != 0 {
				return errors.New("network cleanup postcondition failed")
			}
			continue
		}
		switch resource.Type {
		case stackDBSubnetGroup, stackDBInstance:
			remaining, err = catalog.CountStackRDS(tx, record.Region, stackRDSRecord(resource.Type), resource.PhysicalID, record.ID)
		case stackRepository:
			err = tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='ecr' AND region=? AND kind='repository' AND name=?", record.Region, resource.PhysicalID).Scan(&remaining)
		case stackLoadBalancer, stackTargetGroup, stackListener:
			err = tx.QueryRow("SELECT count(*) FROM "+stackELBTable(resource.Type)+" WHERE arn=?", resource.PhysicalID).Scan(&remaining)
		case stackVpcOrigin:
			err = tx.QueryRow("SELECT count(*) FROM aws_cloudfront_vpc_origins WHERE id=?", resource.PhysicalID).Scan(&remaining)
		case "AWS::SSM::Parameter":
			err = tx.QueryRow("SELECT count(*) FROM aws_ssm_parameters WHERE region=? AND name=?", record.Region, resource.PhysicalID).Scan(&remaining)
		case stackLogGroup:
			err = tx.QueryRow("SELECT count(*) FROM aws_logs_groups WHERE region=? AND name=?", record.Region, resource.PhysicalID).Scan(&remaining)
		case "AWS::S3::Bucket":
			err = tx.QueryRow("SELECT count(*) FROM buckets WHERE name=?", resource.PhysicalID).Scan(&remaining)
		default:
			continue
		}
		if err != nil {
			return err
		}
		if remaining != 0 {
			return errors.New("stack physical resource cleanup postcondition failed")
		}
	}
	for _, proof := range inventoryRetirements {
		if err = checkStackInventoryRetired(context.Background(), tx, proof); err != nil {
			return err
		}
	}
	return nil
}
func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
func cfnResponse(w http.ResponseWriter, action, result string) {
	w.Header().Set("Content-Type", "text/xml")
	_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><%sResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><%sResult>%s</%sResult><ResponseMetadata><RequestId>local-simulator</RequestId></ResponseMetadata></%sResponse>`, action, action, result, action, action)
}
func cfnError(w http.ResponseWriter, err error) {
	code, message, status := "InternalFailure", "Simulator stack operation failed.", 500
	var e ssmFailure
	if errors.As(err, &e) {
		code, message, status = e.code, e.message, 400
		if code == "AccessDenied" {
			status = 403
		}
		if code == "NotImplemented" {
			status = 501
		}
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<ErrorResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>local-simulator</RequestId></ErrorResponse>`, xmlText(code), xmlText(message))
}
func (g *Gateway) serveCFN(w http.ResponseWriter, r *http.Request) {
	fail := func(message string) { cfnError(w, ssmFailure{"ValidationError", message}) }
	if r.URL.Path != "/" || r.URL.RawQuery != "" {
		fail("Use the root CloudFormation Query endpoint.")
		return
	}
	region := "us-east-1"
	if v := r.Header.Get("X-Simulator-Region"); v != "" {
		region = v
	}
	if a := r.Header.Get("Authorization"); a != "" {
		_, scope, ok := strings.Cut(a, "Credential=")
		parts := strings.Split(scope, "/")
		if !ok || !strings.HasPrefix(parts[0], "TCSIM") {
			cfnError(w, ssmFailure{"AccessDenied", "Use unsigned requests or dummy TCSIM credentials."})
			return
		}
		if len(parts) > 3 {
			if v := r.Header.Get("X-Simulator-Region"); v != "" && v != parts[2] {
				fail("Region scope mismatch.")
				return
			}
			region = parts[2]
		}
	}
	valid := false
	for _, v := range Regions {
		if region == v {
			valid = true
		}
	}
	if !valid || r.Header.Get("X-Amz-Security-Token") != "" {
		fail("Unsupported region or session token.")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		fail("Query request exceeds 1 MiB.")
		return
	}
	form, err := url.ParseQuery(string(data))
	if err != nil {
		fail("Invalid Query request.")
		return
	}
	action := form.Get("Action")
	if action != "CreateStack" && action != "DescribeStacks" && action != "DeleteStack" && action != "DescribeStackEvents" && action != "GetTemplate" && action != "ValidateTemplate" {
		cfnError(w, ssmFailure{"NotImplemented", "Only CreateStack, DescribeStacks, DescribeStackEvents, GetTemplate, DeleteStack and ValidateTemplate are supported."})
		return
	}
	if form.Get("Version") != "2010-05-15" {
		fail("Use CloudFormation API version 2010-05-15.")
		return
	}
	extendStackMutationWriteDeadline(w, action)
	for key, values := range form {
		if len(values) != 1 {
			fail("Repeated Query fields are unsupported.")
			return
		}
		if action == "ValidateTemplate" {
			if key != "Action" && key != "Version" && key != "TemplateBody" && key != "TemplateURL" {
				fail("ValidateTemplate supports only an inline TemplateBody or a TemplateURL.")
				return
			}
			continue
		}
		if strings.Contains(key, ".member.") {
			parts := strings.Split(key, ".")
			index, e := strconv.Atoi(parts[2])
			maximum := 100
			if parts[0] == "Parameters" {
				maximum = stackParameterLimit
			}
			if parts[0] == "Tags" {
				maximum = 50
			}
			if parts[0] == "Capabilities" {
				maximum = len(stackCapabilities)
			}
			if e != nil || index < 1 || index > maximum || strconv.Itoa(index) != parts[2] {
				fail("Unsupported member index.")
				return
			}
			if parts[0] == "Parameters" && (form.Get("Parameters.member."+parts[2]+".ParameterKey") == "" || !form.Has("Parameters.member."+parts[2]+".ParameterValue")) {
				fail("Parameter members require both key and value.")
				return
			}
			if parts[0] == "Tags" && (form.Get("Tags.member."+parts[2]+".Key") == "" || !form.Has("Tags.member."+parts[2]+".Value")) {
				fail("Tag members require both key and value.")
				return
			}
		}
		switch key {
		case "TemplateBody", "TemplateURL":
			if action != "CreateStack" {
				fail("CreateStack-only field.")
				return
			}
		case "ClientRequestToken":
			if action != "CreateStack" && action != "DeleteStack" {
				fail("ClientRequestToken is supported only by CreateStack and DeleteStack.")
				return
			}
			if action == "DeleteStack" && !stackRequestToken.MatchString(values[0]) {
				fail("Invalid ClientRequestToken.")
				return
			}
		case "NextToken":
			if action != "DescribeStackEvents" {
				fail("NextToken is supported only by DescribeStackEvents.")
				return
			}
		case "TemplateStage":
			if action != "GetTemplate" {
				fail("TemplateStage is supported only by GetTemplate.")
				return
			}
		case "Action", "Version", "StackName":
		case "Parameters", "Tags", "Capabilities": // the form of an empty list
			if action != "CreateStack" || values[0] != "" {
				fail("Unsupported Query field: " + key)
				return
			}
		default:
			if action == "DeleteStack" && strings.HasPrefix(key, "RetainResources.member.") && strings.Count(key, ".") == 2 {
				continue
			}
			if action != "CreateStack" || !regexp.MustCompile(`^Parameters\.member\.[0-9]+\.(ParameterKey|ParameterValue)$|^Capabilities\.member\.[0-9]+$|^Tags\.member\.[0-9]+\.(Key|Value)$`).MatchString(key) {
				fail("Unsupported Query field: " + key)
				return
			}
		}
	}
	if form.Has("TemplateBody") && form.Has("TemplateURL") {
		fail("Send an inline TemplateBody or a TemplateURL, not both.")
		return
	}
	// Exercise IAM permission is not permission to read host-private answers.
	_, nativeSDK := SDKIdentityFromContext(r.Context())
	if (action == "DescribeStacks" || action == "DescribeStackEvents" || action == "GetTemplate") && r.Header.Get("X-Simulator-Access-Role") == "participant" && !nativeSDK {
		cfnError(w, ssmFailure{"AccessDenied", "Stack outputs are reserved for the host."})
		return
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = core.Administrator
	}
	// Snapshot the caller's exercise policy once, like other provider requests.
	// Authorization against resource IDs is deferred until the target is known.
	var policy core.Policy
	if principal != core.Administrator {
		var found bool
		policy, found = SDKPolicyFromContext(r.Context())
		if !found {
			policy, found, err = g.Identities.Policy(principal)
		}
		if err != nil {
			cfnError(w, err)
			return
		}
		if !found {
			cfnError(w, ssmFailure{"AccessDenied", "Unknown exercise identity."})
			return
		}
	}
	authorizeAction := func(action, resource string) error {
		if principal == core.Administrator {
			return nil
		}
		if core.Evaluate(policy, action, resource) != "allowed" {
			return ssmFailure{"AccessDenied", "Identity policy does not allow " + action + " on " + resource + "."}
		}
		return nil
	}
	authorize := func(resource string) error { return authorizeAction("cloudformation:"+action, resource) }

	name := form.Get("StackName")
	switch action {
	case "ValidateTemplate":
		if err = authorize("*"); err != nil {
			cfnError(w, err)
			return
		}
		body, err := g.Stacks.stackTemplateSource(r.Context(), form)
		if err != nil {
			cfnError(w, err)
			return
		}
		result, err := validateStackTemplate(body)
		if err != nil {
			fail(err.Error())
			return
		}
		cfnResponse(w, action, result)
	case "CreateStack":
		if !stackCreateName.MatchString(name) {
			fail("Use a valid stack name.")
			return
		}
		parameters := map[string]string{}
		for i := 1; i <= stackParameterLimit; i++ {
			key := form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))
			if key != "" {
				if _, ok := parameters[key]; ok {
					fail("Duplicate parameter name.")
					return
				}
				parameters[key] = form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
			}
		}
		tags := map[string]string{}
		for i := 1; i <= 50; i++ {
			key := form.Get(fmt.Sprintf("Tags.member.%d.Key", i))
			if key != "" {
				if _, exists := tags[key]; exists {
					fail("Duplicate tag key.")
					return
				}
				tags[key] = form.Get(fmt.Sprintf("Tags.member.%d.Value", i))
			}
		}
		acknowledged := []string{}
		for i := range stackCapabilities {
			key := fmt.Sprintf("Capabilities.member.%d", i+1)
			if !form.Has(key) {
				continue
			}
			if !slices.Contains(stackCapabilities, form.Get(key)) {
				fail("Capabilities are CAPABILITY_IAM, CAPABILITY_NAMED_IAM and CAPABILITY_AUTO_EXPAND.")
				return
			}
			acknowledged = append(acknowledged, form.Get(key))
		}
		request := []any{form.Get("TemplateBody"), parameters, tags, strings.Join(acknowledged, " ")}
		if form.Has("TemplateURL") {
			// The link, not what it resolves to: a replay outlives the template.
			request = append(request, form.Get("TemplateURL"))
		}
		input, _ := json.Marshal(request)
		digest := sha256.Sum256(input)
		requestHash := hex.EncodeToString(digest[:])
		clientToken := form.Get("ClientRequestToken")
		// Replay the saved request before consulting mutable Parameter Store.
		// Stack authorization is still required; no saved values are returned here.
		if clientToken != "" {
			existing, e := g.Stacks.Records(region, name)
			if e == nil && len(existing) == 1 && existing[0].ClientToken == clientToken {
				if err = authorize(existing[0].ID); err != nil {
					cfnError(w, err)
					return
				}
				if err = g.Stacks.checkPolicyOwner(existing[0]); err != nil {
					cfnError(w, err)
					return
				}
				if existing[0].RequestHash != requestHash {
					fail("ClientRequestToken was reused with a different request.")
					return
				}
				cfnResponse(w, action, "<StackId>"+xmlText(existing[0].ID)+"</StackId>")
				return
			}
		}
		body, err := g.Stacks.stackTemplateSource(r.Context(), form)
		if err != nil {
			cfnError(w, err)
			return
		}
		record, err := compileStackWithResolvers(region, name, body, parameters, stackIAMCapability(acknowledged),
			func(stackID string, keys map[string]string) (map[string]string, error) {
				// Authorize the actual generated ARN before reading source values.
				if e := authorize(stackID); e != nil {
					return nil, e
				}
				return g.Stacks.resolveSSMParameters(r.Context(), region, keys, authorizeAction)
			}, func(id, family string) (int, error) {
				if err := authorize(id); err != nil {
					return 0, err
				}
				return catalog.NextECSTaskRevision(g.Stacks.db, region, stackECSAccount, family)
			})
		if err == nil {
			record.Tags, record.ClientToken, record.RequestHash = tags, clientToken, requestHash
			if err = authorize(record.ID); err == nil {
				err = g.Stacks.createCheckedContext(r.Context(), record, authorizeAction)
			}
		}
		if err != nil {
			cfnError(w, err)
			return
		}
		cfnResponse(w, action, "<StackId>"+xmlText(record.ID)+"</StackId>")
	case "DescribeStackEvents":
		events, token, e := g.Stacks.Events(region, name, form.Get("NextToken"), authorize)
		if e != nil {
			cfnError(w, e)
			return
		}
		result, e := stackEventsXML(events, token)
		if e != nil {
			cfnError(w, e)
			return
		}
		cfnResponse(w, action, result)
	case "GetTemplate":
		result, e := g.Stacks.templateXML(region, name, form.Get("TemplateStage"), authorize)
		if e != nil {
			cfnError(w, e)
			return
		}
		cfnResponse(w, action, result)
	case "DescribeStacks":
		if name == "" {
			if err = authorize("*"); err != nil {
				cfnError(w, err)
				return
			}
		}
		records, err := g.Stacks.Records(region, name)
		if err != nil {
			cfnError(w, err)
			return
		}
		var out strings.Builder
		out.WriteString("<Stacks>")
		for _, record := range records {
			if err = authorize(record.ID); err != nil {
				cfnError(w, err)
				return
			}
			out.WriteString("<member><StackId>" + xmlText(record.ID) + "</StackId><StackName>" + xmlText(record.Name) + "</StackName><CreationTime>" + record.Created + "</CreationTime><StackStatus>" + xmlText(stackStatus(record)) + "</StackStatus>" + stackReasonXML(record) + "<Outputs>")
			keys := []string{}
			for k := range record.Outputs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				out.WriteString("<member><OutputKey>" + xmlText(k) + "</OutputKey><OutputValue>" + xmlText(record.Outputs[k]) + "</OutputValue></member>")
			}
			out.WriteString("</Outputs><Tags>")
			for k, v := range record.Tags {
				out.WriteString("<member><Key>" + xmlText(k) + "</Key><Value>" + xmlText(v) + "</Value></member>")
			}
			out.WriteString("</Tags>" + stackSSMParametersXML(record) + "</member>")
		}
		out.WriteString("</Stacks>")
		cfnResponse(w, action, out.String())
	case "DeleteStack":
		if name == "" {
			fail("Specify a stack name or ID.")
			return
		}
		var retained []string
		for key, values := range form {
			if strings.HasPrefix(key, "RetainResources.") {
				retained = append(retained, values[0])
			}
		}
		if err = g.Stacks.deleteRequest(r.Context(), region, name, form.Get("ClientRequestToken"), func(record StackRecord) error {
			if e := authorize(record.ID); e != nil {
				return e
			}
			return stackResourcePermissions(record, true, authorizeAction)
		}, retained...); err != nil {
			cfnError(w, err)
			return
		}
		cfnResponse(w, action, "")
	}
}

// cfnMutationWriteBudget bounds how long a synchronous stack mutation may hold
// its response. CreateStack/DeleteStack can boot or stop guest VMs (about 40s
// under TCG), which exceeds the server-wide 30s write timeout and made clients
// see a closed connection although the stack completed.
const cfnMutationWriteBudget = 5 * time.Minute

// extendStackMutationWriteDeadline is best effort: writers that do not support
// per-request deadlines keep the server default.
func extendStackMutationWriteDeadline(w http.ResponseWriter, action string) {
	if action == "CreateStack" || action == "DeleteStack" {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(cfnMutationWriteBudget))
	}
}
