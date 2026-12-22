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
	"unicode/utf8"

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

// A resource type has its namespace as a parent, and one service for the whole
// namespace if this list has one. So "in Service::"ec2"" covers the calls and
// the types of EC2. The service is not looked up per type: identity pools
// belong to "cognito-idp" and AWS::ECR::PublicRepository to "ecr". A
// namespace itself has no parent.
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

var resourceType = regexp.MustCompile(`^AWS::[A-Za-z0-9]{1,64}::[A-Za-z0-9]{1,64}$`)
var namespaceName = regexp.MustCompile(`^AWS::[A-Za-z0-9]{1,64}$`)

// The library names a position in front of the text it quotes. Some errors
// have none, and the quoted text can look like one.
var parsePosition = regexp.MustCompile(`^parser error: (?:parse error at )?<input>:([1-9][0-9]*:[1-9][0-9]*)\b`)

// AnyOther stands for every resource type outside the namespaces in Table.
// "*" cannot appear in a document, so no statement can name it.
const AnyOther = "*"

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
	types    []string        // resource types the document names
	spaces   []string        // namespaces the document names
	entities cedar.EntityMap // every known resource with its parents
}

// Row is one line of the resolved ownership table.
type Row struct {
	Action, Resource string
	Owner            Owner
}

// Parse rejects a document that leaves any known decision open.
func Parse(name string, document []byte, universe Universe) (*Policy, error) {
	if len(document) > MaxPolicyBytes {
		return nil, fmt.Errorf("delegation policy %q exceeds %d bytes", name, MaxPolicyBytes)
	}
	if at := refused(document); at >= 0 {
		line, column := place(document, at)
		return nil, fmt.Errorf("invalid delegation policy %q at line:column %d:%d", name, line, column)
	}
	statements, err := cedar.NewPolicyListFromBytes("", document)
	if err != nil {
		// The library quotes the text it stopped at. A mistyped path can name
		// an unrelated private file, so report the position alone.
		if position := parsePosition.FindStringSubmatch(err.Error()); position != nil {
			return nil, fmt.Errorf("invalid delegation policy %q at line:column %s", name, position[1])
		}
		return nil, fmt.Errorf("invalid delegation policy %q: a literal is out of range or malformed", name)
	}
	if len(statements) == 0 {
		return nil, fmt.Errorf("delegation policy %q has no statements", name)
	}
	p := &Policy{set: cedar.NewPolicySet(), universe: universe.clone()}
	for i, statement := range statements {
		p.set.Add(cedar.PolicyID(fmt.Sprintf("statement %d", i+1)), statement)
	}
	if err := p.checkNames(statements); err != nil {
		return nil, err
	}
	p.entities = p.hierarchy()
	if err := p.checkScopes(statements); err != nil {
		return nil, err
	}
	if _, err := p.Table(); err != nil {
		return nil, err
	}
	return p, nil
}

// clone keeps later changes to the caller's collections out of a policy.
func (u Universe) clone() Universe {
	operations := make(map[string][]string, len(u.Operations))
	for service, names := range u.Operations {
		operations[service] = slices.Clone(names)
	}
	return Universe{Services: slices.Clone(u.Services), Operations: operations, Features: maps.Clone(u.Features)}
}

// listed joins the first problems, so that one mistake cannot flood the log.
func listed(problems []error) error {
	const most = 10
	if extra := len(problems) - most; extra > 0 {
		problems = append(slices.Clone(problems[:most]), fmt.Errorf("and %d more", extra))
	}
	return errors.Join(problems...)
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
	return p.owner(Serve, entity("Service", service))
}

// ServeOperation returns the owner of one separately routable operation.
func (p *Policy) ServeOperation(service, operation string) (Owner, error) {
	if !slices.Contains(p.universe.Operations[service], operation) {
		return "", fmt.Errorf("operation %s:%s cannot be routed separately", service, operation)
	}
	return p.owner(Serve, entity("Operation", service+":"+operation))
}

// Provision returns whose resource handler creates a CloudFormation type.
func (p *Policy) Provision(kind string) (Owner, error) {
	if !resourceType.MatchString(kind) {
		return "", fmt.Errorf("unsupported resource type %q", kind)
	}
	return p.owner(Provision, entity("ResourceType", kind))
}

// Default returns whose handlers create the types of a namespace that no
// ResourceType statement names.
func (p *Policy) Default(namespace string) (Owner, error) {
	if !namespaceName.MatchString(namespace) {
		return "", fmt.Errorf("unsupported namespace %q", namespace)
	}
	return p.owner(Provision, entity("ResourceType", namespace+"::"+AnyOther))
}

// member returns a resource with the services it belongs to.
func member(resource cedar.EntityUID) cedar.Entity {
	var parents []cedar.EntityUID
	id := string(resource.ID)
	switch resource.Type {
	case "Operation":
		service, _, _ := strings.Cut(id, ":")
		parents = append(parents, entity("Service", service))
	case "ResourceType":
		if at := strings.LastIndex(id, "::"); at > 0 {
			parents = append(parents, entity("Service", id[:at]))
			if service := signingNames[id[:at]]; service != "" {
				parents = append(parents, entity("Service", service))
			}
		}
	}
	return cedar.Entity{UID: resource, Parents: cedar.NewEntityUIDSet(parents...)}
}

// hierarchy holds every decision's resource. A condition can ask whether
// one of them belongs to another, whichever resource is being decided.
func (p *Policy) hierarchy() cedar.EntityMap {
	entities := cedar.EntityMap{}
	for _, decision := range p.decisions() {
		entities[decision.resource] = member(decision.resource)
	}
	return entities
}

// Exposed reports whether an optional route is switched on. It is off unless
// the policy permits the owner that implements it to expose it.
func (p *Policy) Exposed(feature string) (bool, error) {
	implementer, ok := p.universe.Features[feature]
	if !ok {
		return false, fmt.Errorf("unknown feature %q", feature)
	}
	permitted, err := p.permitted(Expose, entity("Feature", feature))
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

func (p *Policy) owner(action string, resource cedar.EntityUID) (Owner, error) {
	permitted, err := p.permitted(action, resource)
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

func request(owner Owner, action string, resource cedar.EntityUID) cedar.Request {
	return cedar.Request{Principal: entity("Emulator", string(owner)), Action: entity("Action", action), Resource: resource}
}

func (p *Policy) permitted(action string, resource cedar.EntityUID) ([]Owner, error) {
	entities := p.entities
	if _, ok := entities[resource]; !ok {
		entities = maps.Clone(entities)
		entities[resource] = member(resource)
	}
	var result []Owner
	for _, owner := range owners {
		decision, diagnostic := cedar.Authorize(p.set, entities, request(owner, action, resource))
		// Cedar skips a statement it cannot evaluate. A skipped forbid would
		// silently change the owner, so treat it as a broken document.
		if len(diagnostic.Errors) != 0 {
			// The evaluator's message can repeat text of any length from the file.
			return nil, fmt.Errorf("cannot evaluate the delegation policy statement at line %d for %s %s", diagnostic.Errors[0].Position.Line, action, resource)
		}
		if decision == cedar.Allow {
			result = append(result, owner)
		}
	}
	return result, nil
}

type decision struct {
	action   string
	resource cedar.EntityUID
	name     string // in the printed table
}

// decisions lists all that the simulator can be asked to decide: every
// service, separately routable operation and feature, each type or namespace
// that the document or a signing name singles out, and one stand-in for all
// other types. A type outside this list has the owner of its namespace or of
// the stand-in, because no statement can tell them apart.
func (p *Policy) decisions() []decision {
	var result []decision
	add := func(action, kind, name string) {
		result = append(result, decision{action, entity(kind, name), name})
	}
	for _, service := range sorted(p.universe.Services) {
		add(Serve, "Service", service)
		for _, operation := range sorted(p.universe.Operations[service]) {
			add(Serve, "Operation", service+":"+operation)
		}
	}
	add(Provision, "ResourceType", AnyOther)
	for _, namespace := range sorted(append(slices.Collect(maps.Keys(signingNames)), p.spaces...)) {
		add(Provision, "ResourceType", namespace+"::"+AnyOther)
	}
	for _, kind := range sorted(p.types) {
		add(Provision, "ResourceType", kind)
	}
	for _, feature := range sorted(slices.Collect(maps.Keys(p.universe.Features))) {
		add(Expose, "Feature", feature)
	}
	return result
}

// Table resolves every decision. A feature that is off has no row.
func (p *Policy) Table() ([]Row, error) {
	var rows []Row
	var problems []error
	for _, decision := range p.decisions() {
		var owner Owner
		var err error
		if decision.action == Expose {
			on, exposeErr := p.Exposed(decision.name)
			if !on && exposeErr == nil {
				continue
			}
			owner, err = p.universe.Features[decision.name], exposeErr
		} else {
			owner, err = p.owner(decision.action, decision.resource)
		}
		if err != nil {
			problems = append(problems, err)
			continue
		}
		rows = append(rows, Row{decision.action, decision.name, owner})
	}
	return rows, listed(problems)
}

func sorted(values []string) []string {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}

var entityKinds = []string{"Emulator", "Action", "Service", "Operation", "Feature", "ResourceType"}

// What each clause may name. In a list, one name of the right kind would
// otherwise hide the others from checkScopes. Conditions compare freely.
var scopeKinds = map[string][]string{
	"principal":  {"Emulator"},
	"action":     {"Action"},
	"resource":   {"Service", "Operation", "Feature", "ResourceType"},
	"conditions": entityKinds,
}

// short cuts a name from the document, so that no message repeats a whole
// file. Print the result with %q unless it is an identifier.
func short(name string) string {
	const most = 80
	if len(name) <= most {
		return name
	}
	end := most
	for !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end] + "…"
}

// A misspelled name matches nothing, which Cedar accepts. Compare every
// entity literal with the universe so that a typo cannot be ignored.
func (p *Policy) checkNames(statements cedar.PolicyList) error {
	var problems []error
	for _, statement := range statements {
		var clauses map[string]any
		data, err := statement.MarshalJSON()
		if err == nil {
			err = json.Unmarshal(data, &clauses)
		}
		if err != nil {
			return fmt.Errorf("cannot read the delegation policy statement at line %d", statement.Position().Line)
		}
		// An annotation names nothing. It has no effect on a decision.
		for _, clause := range []string{"principal", "action", "resource", "conditions"} {
			kinds := scopeKinds[clause]
			walkEntities(clauses[clause], func(kind, id string) {
				switch {
				case !p.known(kind, id):
					problems = append(problems, fmt.Errorf("unknown name %s::%q in delegation policy", short(kind), short(id)))
				case !slices.Contains(kinds, kind):
					problems = append(problems, fmt.Errorf("%s::%q cannot stand in the %s scope of the delegation policy", kind, id, clause))
				case kind == "ResourceType":
					p.types = append(p.types, id)
				case kind == "Service" && namespaceName.MatchString(id):
					p.spaces = append(p.spaces, id)
				}
			}, func(kind string) {
				switch {
				case !slices.Contains(entityKinds, kind):
					problems = append(problems, fmt.Errorf("unknown entity type %s in delegation policy", short(kind)))
				case !slices.Contains(kinds, kind):
					problems = append(problems, fmt.Errorf("entity type %s cannot stand in the %s scope of the delegation policy", kind, clause))
				}
			})
		}
	}
	return listed(problems)
}

// checkScopes refuses a statement whose principal, action and resource match
// no request together, such as a namespace that is compared with "==".
// Conditions are left out. They may be false for every request.
func (p *Policy) checkScopes(statements cedar.PolicyList) error {
	decisions := p.decisions()
	var problems []error
	for _, statement := range statements {
		head := *statement.AST()
		head.Conditions = nil
		alone := cedar.PolicyMap{"head": cedar.NewPolicyFromAST(&head)}
		if !slices.ContainsFunc(decisions, func(d decision) bool {
			return slices.ContainsFunc(owners, func(owner Owner) bool {
				_, diagnostic := cedar.Authorize(alone, p.entities, request(owner, d.action, d.resource))
				return len(diagnostic.Reasons) != 0
			})
		}) {
			problems = append(problems, fmt.Errorf("the delegation policy statement at line %d can never apply", statement.Position().Line))
		}
	}
	return listed(problems)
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
