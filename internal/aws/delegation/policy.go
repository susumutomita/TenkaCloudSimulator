// Package delegation decides which local emulator owns an AWS API request or
// a CloudFormation resource. The decision comes from one operator-supplied
// Cedar policy document. The package holds no network or storage code.
package delegation

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"
)

// Owner is the emulator that handles a request or creates a resource.
type Owner string

const (
	AWS   Owner = "aws"
	Tenka Owner = "tenka"
)

const (
	Serve     = "serve"     // answer a signed API request
	Provision = "provision" // create a CloudFormation resource
	Expose    = "expose"    // open an optional route
)

// MaxPolicyBytes bounds one policy document.
const MaxPolicyBytes = 64 << 10

var owners = []Owner{AWS, Tenka}

// A CloudFormation namespace also belongs to the service that signs its API
// calls, so one statement about Service::"ec2" covers both actions.
var signingNames = map[string]string{
	"AWS::ApplicationAutoScaling": "application-autoscaling",
	"AWS::CloudFormation":         "cloudformation",
	"AWS::CodeBuild":              "codebuild",
	"AWS::CodePipeline":           "codepipeline",
	"AWS::Cognito":                "cognito-idp",
	"AWS::DynamoDB":               "dynamodb",
	"AWS::EC2":                    "ec2",
	"AWS::ECR":                    "ecr",
	"AWS::Events":                 "events",
	"AWS::IAM":                    "iam",
	"AWS::Lambda":                 "lambda",
	"AWS::Logs":                   "logs",
	"AWS::S3":                     "s3",
	"AWS::SecretsManager":         "secretsmanager",
	"AWS::SQS":                    "sqs",
	"AWS::SSM":                    "ssm",
	"AWS::WAFv2":                  "wafv2",
}

var resourceType = regexp.MustCompile(`^(?:AWS::[A-Za-z0-9]{1,64}::[A-Za-z0-9]{1,64}|Custom::[A-Za-z0-9_@-]{1,60})$`)
var namespaceName = regexp.MustCompile(`^AWS::[A-Za-z0-9]{1,64}$`)

// Universe lists what this simulator can route. The policy cannot extend it.
type Universe struct {
	Services   []string            // signing names a request can carry
	Operations map[string][]string // operations that may leave their service's owner
	Features   map[string]Owner    // optional routes and the only owner that implements each
}

// Policy is a parsed document whose every decision in the universe has
// already been checked. It is immutable and safe for concurrent use.
type Policy struct {
	set      *cedar.PolicySet
	universe Universe
	types    []string // resource types the document names
	spaces   []string // namespaces the document names
}

// Row is one line of the resolved ownership table.
type Row struct {
	Action, Resource string
	Owner            Owner
}

// Parse rejects a document that leaves any known decision open.
func Parse(name string, document []byte, universe Universe) (*Policy, error) {
	if len(document) > MaxPolicyBytes {
		return nil, fmt.Errorf("delegation policy %s exceeds %d bytes", name, MaxPolicyBytes)
	}
	set, err := cedar.NewPolicySetFromBytes(name, document)
	if err != nil {
		return nil, fmt.Errorf("invalid delegation policy %s: %w", name, err)
	}
	if len(set.Map()) == 0 {
		return nil, fmt.Errorf("delegation policy %s has no statements", name)
	}
	p := &Policy{set: set, universe: universe}
	if err := p.checkNames(); err != nil {
		return nil, err
	}
	if _, err := p.Table(); err != nil {
		return nil, err
	}
	return p, nil
}

func entity(kind, id string) cedar.EntityUID {
	return cedar.NewEntityUID(cedar.EntityType(kind), cedar.String(id))
}

// Serve returns the owner of every operation in a service that no
// Operation statement moves elsewhere.
func (p *Policy) Serve(service string) (Owner, error) {
	if !slices.Contains(p.universe.Services, service) {
		return "", fmt.Errorf("unknown service %q", service)
	}
	return p.owner(Serve, entity("Service", service), nil)
}

// ServeOperation returns the owner of one separately routable operation.
func (p *Policy) ServeOperation(service, operation string) (Owner, error) {
	if !slices.Contains(p.universe.Operations[service], operation) {
		return "", fmt.Errorf("operation %s:%s cannot be routed separately", service, operation)
	}
	return p.owner(Serve, entity("Operation", service+":"+operation), []cedar.EntityUID{entity("Service", service)})
}

// Provision returns whose resource handler creates a CloudFormation type.
func (p *Policy) Provision(kind string) (Owner, error) {
	if !resourceType.MatchString(kind) {
		return "", fmt.Errorf("unsupported resource type %q", kind)
	}
	namespace := kind[:strings.LastIndex(kind, "::")]
	return p.owner(Provision, entity("ResourceType", kind), namespaceParents(namespace))
}

// Default returns whose handlers create the types of a namespace that no
// ResourceType statement names.
func (p *Policy) Default(namespace string) (Owner, error) {
	if !namespaceName.MatchString(namespace) {
		return "", fmt.Errorf("unsupported namespace %q", namespace)
	}
	// "*" cannot appear in a document, so no statement can target this ID.
	return p.owner(Provision, entity("ResourceType", namespace+"::*"), namespaceParents(namespace))
}

func namespaceParents(namespace string) []cedar.EntityUID {
	parents := []cedar.EntityUID{entity("Service", namespace)}
	if service := signingNames[namespace]; service != "" {
		parents = append(parents, entity("Service", service))
	}
	return parents
}

// Exposed reports whether an optional route is switched on. It is off unless
// the policy permits the owner that implements it to expose it.
func (p *Policy) Exposed(feature string) (bool, error) {
	implementer, ok := p.universe.Features[feature]
	if !ok {
		return false, fmt.Errorf("unknown feature %q", feature)
	}
	permitted, err := p.permitted(Expose, entity("Feature", feature), nil)
	if err != nil {
		return false, err
	}
	for _, owner := range permitted {
		if owner != implementer {
			return false, fmt.Errorf("feature %q has no %s implementation", feature, owner)
		}
	}
	return len(permitted) == 1, nil
}

func (p *Policy) owner(action string, resource cedar.EntityUID, parents []cedar.EntityUID) (Owner, error) {
	permitted, err := p.permitted(action, resource, parents)
	if err != nil {
		return "", err
	}
	switch len(permitted) {
	case 0:
		return "", fmt.Errorf("no emulator may %s %s", action, resource)
	case 1:
		return permitted[0], nil
	}
	return "", fmt.Errorf("more than one emulator may %s %s", action, resource)
}

func (p *Policy) permitted(action string, resource cedar.EntityUID, parents []cedar.EntityUID) ([]Owner, error) {
	entities := cedar.EntityMap{resource: cedar.Entity{UID: resource, Parents: cedar.NewEntityUIDSet(parents...)}}
	var result []Owner
	for _, owner := range owners {
		decision, diagnostic := cedar.Authorize(p.set, entities, cedar.Request{
			Principal: entity("Emulator", string(owner)), Action: entity("Action", action), Resource: resource,
		})
		// Cedar skips a statement it cannot evaluate. A skipped forbid would
		// silently change the owner, so treat it as a broken document.
		if len(diagnostic.Errors) != 0 {
			return nil, fmt.Errorf("cannot evaluate delegation policy for %s: %s", resource, diagnostic.Errors[0])
		}
		if decision == cedar.Allow {
			result = append(result, owner)
		}
	}
	return result, nil
}

// Table resolves every decision the simulator can be asked for in advance:
// all services, separately routable operations and enabled features, plus the
// default of each namespace and any type or namespace the document names.
func (p *Policy) Table() ([]Row, error) {
	var rows []Row
	var problems []error
	add := func(action, resource string, owner Owner, err error) {
		if err != nil {
			problems = append(problems, err)
			return
		}
		rows = append(rows, Row{action, resource, owner})
	}
	for _, service := range sorted(p.universe.Services) {
		owner, err := p.Serve(service)
		add(Serve, service, owner, err)
		for _, operation := range sorted(p.universe.Operations[service]) {
			owner, err := p.ServeOperation(service, operation)
			add(Serve, service+":"+operation, owner, err)
		}
	}
	for _, namespace := range sorted(append(slices.Collect(maps.Keys(signingNames)), p.spaces...)) {
		owner, err := p.Default(namespace)
		add(Provision, namespace+"::*", owner, err)
	}
	for _, kind := range sorted(p.types) {
		owner, err := p.Provision(kind)
		add(Provision, kind, owner, err)
	}
	for _, feature := range sorted(slices.Collect(maps.Keys(p.universe.Features))) {
		on, err := p.Exposed(feature)
		if on || err != nil {
			add(Expose, feature, p.universe.Features[feature], err)
		}
	}
	return rows, errors.Join(problems...)
}

func sorted(values []string) []string {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}

var entityKinds = []string{"Emulator", "Action", "Service", "Operation", "Feature", "ResourceType"}

// A misspelled name matches nothing, which Cedar accepts. Compare every
// entity literal with the universe so that a typo cannot be ignored.
func (p *Policy) checkNames() error {
	data, err := p.set.MarshalJSON()
	if err != nil {
		return fmt.Errorf("invalid delegation policy: %w", err)
	}
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("invalid delegation policy: %w", err)
	}
	var problems []error
	walkEntities(document, func(kind, id string) {
		switch {
		case !p.known(kind, id):
			problems = append(problems, fmt.Errorf("unknown name %s::%q in delegation policy", kind, id))
		case kind == "ResourceType":
			p.types = append(p.types, id)
		case kind == "Service" && namespaceName.MatchString(id):
			p.spaces = append(p.spaces, id)
		}
	}, func(kind string) {
		if !slices.Contains(entityKinds, kind) {
			problems = append(problems, fmt.Errorf("unknown entity type %s in delegation policy", kind))
		}
	})
	return errors.Join(problems...)
}

func (p *Policy) known(kind, id string) bool {
	switch kind {
	case "Emulator":
		return slices.Contains(owners, Owner(id))
	case "Action":
		return id == Serve || id == Provision || id == Expose
	case "Service":
		return slices.Contains(p.universe.Services, id) || namespaceName.MatchString(id)
	case "Operation":
		service, operation, _ := strings.Cut(id, ":")
		return slices.Contains(p.universe.Operations[service], operation)
	case "Feature":
		return p.universe.Features[id] != ""
	case "ResourceType":
		return resourceType.MatchString(id)
	}
	return false
}

// Scopes hold {"type","id"} objects and conditions wrap them in "__entity".
// "resource is Service" holds only an "entity_type".
func walkEntities(node any, name func(kind, id string), kind func(string)) {
	switch value := node.(type) {
	case []any:
		for _, child := range value {
			walkEntities(child, name, kind)
		}
	case map[string]any:
		entityKind, okKind := value["type"].(string)
		id, okID := value["id"].(string)
		if okKind && okID && len(value) == 2 {
			name(entityKind, id)
			return
		}
		if only, ok := value["entity_type"].(string); ok {
			kind(only)
		}
		for _, key := range slices.Sorted(maps.Keys(value)) {
			walkEntities(value[key], name, kind)
		}
	}
}
