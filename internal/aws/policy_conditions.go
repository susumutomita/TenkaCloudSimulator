package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The AWS Emulator tells its policy engine nothing about most requests that
// CloudFormation makes for a role, so no statement with a condition applies to
// them. Tenka knows the template, the parameters and the tags. It evaluates the
// conditions with them, and states a statement that applies without its
// condition.
//
// One statement can apply to one resource of the stack and not to another. A
// statement without a condition would apply to both. So it is stated only if
// that changes no decision.

// roleStatement is a statement of a policy as far as this review needs it.
type roleStatement struct {
	allow     bool
	actions   []string // none if the statement names the actions that it leaves out
	except    []string // those actions
	field     string   // Resource or NotResource
	resources string   // the JSON text of that element
	condition json.RawMessage
	keys      []string // the condition keys, also those in variables, in lower case
	variables []string // the keys in the variables of resources
	// literal is true for a policy of an old version with the text of a variable,
	// which stands for itself there. The emulator would replace it.
	literal bool
}

// plain reports a statement that the emulator evaluates as AWS does. For any
// other one it lacks the values of the conditions and variables.
func (s roleStatement) plain() bool {
	return s.condition == nil && len(s.variables) == 0 && !s.literal
}

var policyVariable = regexp.MustCompile(`\$\{([^},]+)`)

// defaultValue recognizes a variable that has one, such as ${aws:userid, 'a'}.
var defaultValue = regexp.MustCompile(`\$\{[^}]*,`)

// roleStatements reads the statements of a document.
func roleStatements(document string) ([]roleStatement, error) {
	var policy struct {
		Version   string
		Statement json.RawMessage
	}
	if err := json.Unmarshal([]byte(unescaped(document)), &policy); err != nil {
		return nil, fmt.Errorf("cannot read a policy document: %w", err)
	}
	var list []json.RawMessage
	if json.Unmarshal(policy.Statement, &list) != nil {
		list = []json.RawMessage{policy.Statement} // One statement needs no list.
	}
	statements := make([]roleStatement, len(list))
	for i, raw := range list {
		var element struct {
			Effect                string
			Action, NotAction     core.StringList
			Resource, NotResource json.RawMessage
			Condition             map[string]map[string]json.RawMessage
		}
		if err := json.Unmarshal(raw, &element); err != nil {
			return nil, fmt.Errorf("cannot read a policy statement: %w", err)
		}
		s := roleStatement{allow: element.Effect == "Allow", actions: element.Action, except: element.NotAction, field: "Resource", resources: string(element.Resource)}
		if element.Resource == nil {
			s.field, s.resources = "NotResource", string(element.NotResource)
		}
		s.literal = policy.Version != "2012-10-17" && strings.Contains(string(raw), "${")
		keys := map[string]bool{}
		variables := func(text string) {
			for _, match := range policyVariable.FindAllStringSubmatch(text, -1) {
				if key := strings.ToLower(strings.TrimSpace(match[1])); !slices.Contains([]string{"*", "?", "$"}, key) {
					keys[key] = true
				}
			}
		}
		variables(s.resources)
		s.variables = slices.Sorted(maps.Keys(keys))
		if len(element.Condition) != 0 {
			for _, tests := range element.Condition {
				for key, value := range tests {
					keys[strings.ToLower(key)] = true
					variables(string(value))
				}
			}
			var err error
			if s.condition, err = json.Marshal(element.Condition); err != nil {
				return nil, err
			}
		}
		s.keys = slices.Sorted(maps.Keys(keys))
		statements[i] = s
	}
	return statements, nil
}

var escapedCharacter = regexp.MustCompile(`\\(?:u00[0-7][0-9A-Fa-f]|.)`)

// unescaped writes the printable characters of a JSON text as they are, so that
// \u0024{ is the start of a variable in it, too.
func unescaped(document string) string {
	return escapedCharacter.ReplaceAllStringFunc(document, func(escape string) string {
		if escape == `\/` {
			return "/"
		}
		code, err := strconv.ParseUint(strings.TrimPrefix(escape, `\u`), 16, 7)
		if len(escape) != 6 || err != nil || code < ' ' || code == 0x7f || code == '"' || code == '\\' {
			return escape
		}
		return string(rune(code))
	})
}

// requestView is what a policy can see of one request.
type requestView struct {
	entries map[string]contextEntry
	// unknown holds the keys that the request can have and Tenka cannot state. A
	// slash at the end stands for all keys that start like this.
	unknown []string
}

const (
	requestTag  = "aws:requesttag/"
	resourceTag = "aws:resourcetag/"
	tagKeys     = "aws:tagkeys"
	ownerKey    = "aws:resourceaccount"
)

// tells reports whether the view decides a condition with this key, by its
// value or because the request does not have it.
func (v requestView) tells(key, action string) bool {
	if slices.ContainsFunc(v.unknown, func(name string) bool {
		return name == key || strings.HasSuffix(name, "/") && strings.HasPrefix(key, name)
	}) {
		return false
	}
	if _, stated := v.entries[key]; stated {
		return true
	}
	return key == tagKeys || strings.HasPrefix(key, requestTag) || strings.HasPrefix(key, resourceTag) || absent(key, action)
}

// names reports whether the view has the one text that a variable stands for.
func (v requestView) names(key string) bool {
	values := v.entries[key].values
	return len(values) == 1 && !strings.ContainsAny(values[0], "*?$")
}

// withTags adds the tags that a request sets or that its resource has.
func (v requestView) withTags(prefix string, tags provision.Tags) requestView {
	v = requestView{maps.Clone(v.entries), slices.Clone(v.unknown)}
	if !tags.Complete {
		v.unknown = append(v.unknown, prefix)
		if prefix == requestTag {
			v.unknown = append(v.unknown, tagKeys)
		}
		return v
	}
	for name, value := range tags.Values {
		key := prefix + strings.ToLower(name)
		if _, twice := v.entries[key]; twice {
			v.unknown = append(v.unknown, key) // Two tags differ only in case.
		}
		v.entries[key] = oneValue("string", value)
	}
	for _, name := range tags.Open {
		v.unknown = append(v.unknown, prefix+strings.ToLower(name))
	}
	if names := slices.Sorted(maps.Keys(tags.Values)); prefix == requestTag && len(names)+len(tags.Open) != 0 {
		v.entries[tagKeys] = contextEntry{"stringList", append(names, tags.Open...)}
	}
	return v
}

// requestKind groups the operations whose requests show a policy the same.
type requestKind string

const (
	creates requestKind = "create" // with the tags of the new resource
	tags    requestKind = "tag"    // of a new resource, or of one that exists
	untags  requestKind = "untag"
	uses    requestKind = "use"    // of a resource that has its tags
	changes requestKind = "change" // the same, but not of a new resource
	updates requestKind = "update" // of such a resource, with its new tags
	reads   requestKind = "read"   // of a resource that can belong to anybody
	passes  requestKind = "pass"
	// tagless requests have no tags, and others are those that Tenka does not
	// know, for example because another service sends them for the role.
	tagless requestKind = "tagless"
	others  requestKind = "other"
)

// requestVerbs tells the kind of an operation from the start of its name.
var requestVerbs = map[string][]requestKind{
	"AddTags": {tags}, "Tag": {tags}, "RemoveTags": {untags}, "Untag": {untags}, "Put": {creates, uses, updates},
	"Update": {uses, updates}, "Describe": {uses, reads}, "Get": {uses, reads}, "List": {uses, reads},
}

func init() {
	for _, verb := range []string{"Allocate", "Create", "Import", "Register", "Request", "Run"} {
		requestVerbs[verb] = []requestKind{creates}
	}
	for _, verb := range []string{"Add", "Admin", "Associate", "Attach", "Cancel", "Change", "Delete", "Deregister", "Detach",
		"Disable", "Disassociate", "Enable", "Modify", "Remove", "Reset", "Set", "Start", "Stop", "Subscribe", "Unsubscribe"} {
		requestVerbs[verb] = []requestKind{uses}
	}
}

// operations is an action pattern with the kinds of the requests that it names.
type operations struct {
	pattern string
	kinds   []requestKind
}

// operationsOf divides a pattern for the operations of a service. It is
// incomplete if the pattern can name operations of any verb, such as *Pool.
func operationsOf(pattern string) (found []operations, complete bool) {
	fixed := pattern
	if end := strings.IndexAny(pattern, "*?"); end >= 0 {
		fixed = pattern[:end]
	}
	verb := ""
	for name := range requestVerbs {
		if startsWith(fixed, name) && len(name) > len(verb) {
			verb = name
		}
	}
	var longer []string // verbs that the wildcard can complete
	if fixed != pattern {
		for name := range requestVerbs {
			if len(name) > len(fixed) && startsWith(name, fixed) {
				longer = append(longer, name)
			}
		}
	}
	slices.Sort(longer)
	if verb != "" {
		kinds := map[requestKind]bool{}
		for _, name := range append(longer, verb) {
			for _, kind := range requestVerbs[name] {
				kinds[kind] = true
			}
		}
		return []operations{{pattern, slices.Sorted(maps.Keys(kinds))}}, true
	}
	if pattern != fixed && pattern != fixed+"*" {
		return nil, false
	}
	for _, name := range longer {
		one, _ := operationsOf(name + "*")
		found = append(found, one...)
	}
	return found, true // No statement of Tenka allows an operation with another verb.
}

// startsWith compares as IAM compares actions.
func startsWith(text, start string) bool {
	return len(text) >= len(start) && strings.EqualFold(text[:len(start)], start)
}

// namesAction reports whether one of the patterns covers an action.
func namesAction(patterns []string, action string) bool {
	return len(patterns) != 0 && applies("(?i)", patterns, nil, action)
}

// passRole is the one action of IAM that the emulator checks for
// CloudFormation without its context.
const passRole = "iam:PassRole"

// coversAll reports whether one of the patterns covers every text with a start.
// This is so if it covers the start alone and also with a long rest: only an
// asterisk can take the rest then.
func coversAll(flags string, patterns []string, start string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		return applies(flags, []string{pattern}, nil, start) && applies(flags, []string{pattern}, nil, start+strings.Repeat("\x01", len(start)+1))
	})
}

// leavesOut reports a statement that is about no action of a service.
func (s roleStatement) leavesOut(service string) bool {
	if service == passRole {
		return namesAction(s.except, passRole)
	}
	return coversAll("(?i)", s.except, service+":")
}

// of returns the operations of a service that a statement names, and whether
// these are all that matter.
func (s roleStatement) of(service string) (found []operations, complete bool) {
	if s.leavesOut(service) {
		return nil, true
	}
	if service == passRole {
		if namesAction(s.actions, passRole) {
			found = []operations{{passRole, []requestKind{passes}}}
		}
		return found, len(s.actions) != 0
	}
	complete = len(s.actions) != 0
	for _, action := range s.actions {
		prefix, name, _ := strings.Cut(action, ":")
		if action == "*" {
			name = "*"
		} else if strings.ContainsAny(prefix, "*?") {
			complete = false
			continue
		} else if !strings.EqualFold(prefix, service) {
			continue
		}
		some, all := operationsOf(name)
		complete = complete && all
		for _, one := range some {
			one.pattern = service + ":" + one.pattern
			found = append(found, one)
		}
	}
	return found, complete
}

// informedServices are those whose policy checks have the whole context.
var informedServices = []string{"cloudformation", "cloudfront", "iam", "lambda", "s3"}

// signingServices names the service of a namespace that is not its own name.
var signingServices = map[string]string{
	"CertificateManager": "acm", "Cognito": "cognito-idp", "ElasticLoadBalancingV2": "elasticloadbalancing", "StepFunctions": "states",
}

// globalServices answer in one Region, also for a stack in another one.
var globalServices = map[string]string{
	"budgets": "us-east-1", "ce": "us-east-1", "globalaccelerator": "us-west-2", "networkmanager": "us-west-2",
	"organizations": "us-east-1", "route53": "us-east-1", "shield": "us-east-1", "waf": "us-east-1",
}

func serviceOfType(kind string) string {
	parts := strings.Split(kind, "::")
	switch {
	case len(parts) != 3 || parts[0] != "AWS":
		return ""
	case strings.HasPrefix(parts[2], "IdentityPool"):
		return "cognito-identity"
	case signingServices[parts[1]] != "":
		return signingServices[parts[1]]
	}
	return strings.ToLower(parts[1])
}

// serviceViews holds the requests that CloudFormation can make to a service for
// a change of a stack.
type serviceViews struct {
	views []requestView
	kinds map[requestKind][]int // also "create UserPool" for the resources of one type
	known map[string]int
	// described are the actions whose requests are all in views.
	described map[string][]requestKind
	paths     []string // of the resources that a stack gets, as Subject has them
}

// describes reports whether views has each request for an action. A pattern can
// name further ones.
func (s *serviceViews) describes(one operations) bool {
	return slices.ContainsFunc(slices.Collect(maps.Keys(s.described)), func(action string) bool { return strings.EqualFold(action, one.pattern) })
}

// taggingPuts are the operations with this verb that create a resource with
// tags. Any other one needs a resource that exists and has no tags in its request.
var taggingPuts = []string{"PutCompositeAlarm", "PutMetricAlarm", "PutParameter"}

// describe adds the operations of a list.
func (s *serviceViews) describe(service, names string, kinds ...requestKind) {
	for _, name := range strings.Fields(names) {
		found := kinds
		switch {
		case len(kinds) != 0:
		case slices.Contains(taggingPuts, name):
			found = []requestKind{creates, updates, changes}
		case startsWith(name, "Put"):
			found = []requestKind{uses}
		default:
			verb, _ := operationsOf(name)
			found = verb[0].kinds
		}
		s.described[service+":"+name] = found
	}
}

// of returns the requests that an action pattern names.
func (s *serviceViews) of(one operations) []int {
	var views []int
	for action, kinds := range s.described {
		if strings.EqualFold(action, one.pattern) {
			one.kinds = kinds
		} else if kinds[0] == tagless && namesAction([]string{one.pattern}, action) {
			views = s.kinds[tagless]
		}
	}
	_, name, _ := strings.Cut(one.pattern, ":")
	if len(name) > len(creates) && startsWith(name, string(creates)) && slices.Contains(one.kinds, creates) {
		// CreateUserPool creates no client of a pool.
		for kind, views := range s.kinds {
			if strings.EqualFold(string(kind), string(creates)+" "+name[len(creates):]) {
				return views
			}
		}
	}
	for _, kind := range one.kinds {
		views = slices.Concat(views, s.kinds[kind])
	}
	return views
}

func (s *serviceViews) add(kind requestKind, view requestView) {
	name := fmt.Sprint(view)
	at, known := s.known[name]
	if !known {
		at = len(s.views)
		s.views, s.known[name] = append(s.views, view), at
	}
	if !slices.Contains(s.kinds[kind], at) {
		s.kinds[kind] = append(s.kinds[kind], at)
	}
}

// sameCreation names the type with the same operation to create a resource.
var sameCreation = map[string]string{"AWS::DynamoDB::GlobalTable": "Table", "AWS::ECR::RepositoryCreationTemplate": "Repository", "AWS::KMS::ReplicaKey": "Key"}

// severalRegions are types whose requests go to more than one Region even if no
// property names another one.
var severalRegions = []string{"AWS::DynamoDB::GlobalTable", "AWS::KMS::ReplicaKey"}

// stackViews lists the requests for a stack that has the resources of present
// and shall have those of next. caller holds what every request tells, apart
// from the time: the role stays until the stack is at rest.
func stackViews(caller map[string]contextEntry, present, next []provision.Subject) map[string]*serviceViews {
	services := map[string]*serviceViews{}
	caller = maps.Clone(caller)
	delete(caller, "aws:currenttime")
	delete(caller, "aws:epochtime")
	senders, distributed, asked := []string{cloudFormationService}, map[string]bool{}, map[string]bool{}
	abroad, foreignKey := false, false
	for _, subject := range slices.Concat(present, next) {
		name := serviceOfType(subject.Type)
		if sender := name + ".amazonaws.com"; name != "" && !slices.Contains(senders, sender) {
			senders = append(senders, sender)
		}
		several := subject.Elsewhere || slices.Contains(severalRegions, subject.Type)
		if several && name != "" && !slices.Contains(informedServices, name) {
			for _, service := range subject.Asks {
				distributed[service] = true
			}
			if globalServices[name] == "" { // Such a service itself has one Region.
				abroad, distributed[name] = true, true
			}
		}
		foreignKey = foreignKey || subject.Reads == "kms"
	}
	distributed["kms"] = distributed["kms"] || abroad && foreignKey // The key can be in the other Region.
	about := func(service string) requestView {
		view := requestView{entries: maps.Clone(caller)}
		if region := globalServices[service]; region != "" {
			view.entries["aws:requestedregion"] = oneValue("string", region)
		}
		if distributed[service] {
			delete(view.entries, "aws:requestedregion")
		}
		return view
	}
	// forwarded returns what a request tells that comes from CloudFormation or
	// from another service that CloudFormation has called.
	forwarded := func(service string, unknown ...string) []requestView {
		direct, last := about(service), about(service)
		direct.unknown = append(unknown, "aws:calledvialast")
		last.unknown = direct.unknown
		last.entries["aws:calledvia"] = contextEntry{"stringList", senders}
		return []requestView{direct, last}
	}
	service := func(name string) *serviceViews {
		if services[name] == nil {
			services[name] = &serviceViews{kinds: map[requestKind][]int{}, known: map[string]int{}, described: map[string][]requestKind{}}
		}
		return services[name]
	}
	find := func(subjects []provision.Subject, id string) (provision.Subject, bool) {
		i := slices.IndexFunc(subjects, func(s provision.Subject) bool { return s.ID == id })
		if i < 0 {
			return provision.Subject{}, false
		}
		return subjects[i], true
	}
	// owned returns view for each resource that decides about a subject: itself,
	// or those that it belongs to. Any other one can be in another account.
	owned := func(view requestView, subjects []provision.Subject, subject provision.Subject) []requestView {
		if subject.Tags.Complete {
			return []requestView{view.withTags(resourceTag, subject.Tags)}
		}
		if len(subject.Parents) == 0 {
			return []requestView{{view.entries, append(slices.Clone(view.unknown), resourceTag, ownerKey)}}
		}
		var views []requestView
		for _, id := range subject.Parents {
			parent, _ := find(subjects, id) // Without the parent, its tags are unknown.
			views = append(views, view.withTags(resourceTag, parent.Tags))
		}
		return views
	}
	for _, subject := range slices.Concat(present, next) {
		if subject.Reads != "" {
			for _, view := range forwarded(subject.Reads, resourceTag, ownerKey) {
				service(subject.Reads).add(reads, view)
			}
		}
		for _, name := range subject.Asks {
			service(name)
			asked[name] = true
		}
		if name := serviceOfType(subject.Type); name != "" && !slices.Contains(informedServices, name) {
			service(name).describe(name, describedOperations[subject.Type])
		}
	}
	for _, subject := range slices.Concat(present, next) {
		for _, operation := range subject.Further {
			name := serviceOfType(subject.Type)
			delete(service(name).described, name+":"+operation)
		}
	}
	for _, subject := range next {
		if subject.PassedTo != "" {
			view := requestView{maps.Clone(caller), []string{resourceTag}}
			if subject.PassedTo == provision.UnknownService {
				view.unknown = append(view.unknown, "iam:passedtoservice")
			} else {
				view.entries["iam:passedtoservice"] = oneValue("string", subject.PassedTo)
			}
			service(passRole).add(passes, view)
			service(passRole).describe("iam", "PassRole", passes)
		}
		name := serviceOfType(subject.Type)
		if name == "" || slices.Contains(informedServices, name) {
			continue
		}
		s, base := service(name), about(name)
		if before, _ := find(present, subject.ID); subject.Path != "" && before.Path != subject.Path {
			s.paths = append(s.paths, subject.Path)
		}
		request := base.withTags(requestTag, subject.Tags)
		kind := strings.Split(subject.Type, "::")[2]
		if other := sameCreation[subject.Type]; other != "" {
			kind = other
		}
		create := func(view requestView) {
			s.add(creates, view)
			s.add(creates+requestKind(" "+kind), view)
			s.add(tags, view)
		}
		switch {
		case !subject.Tags.Complete:
			for _, view := range owned(request, next, subject) {
				create(view)
			}
		default:
			create(request)
		}
		for _, view := range owned(base, next, subject) {
			s.add(uses, view)
		}
	}
	for _, subject := range present {
		name := serviceOfType(subject.Type)
		if name == "" || slices.Contains(informedServices, name) {
			continue
		}
		s, base := service(name), about(name)
		untag := func(view requestView) {
			s.add(untags, requestView{view.entries, append(slices.Clone(view.unknown), tagKeys)})
		}
		for _, view := range owned(base, present, subject) {
			s.add(uses, view)
			s.add(changes, view)
			untag(view)
		}
		later, stays := find(next, subject.ID)
		if !stays {
			continue
		}
		// The change states the new tags, and a rollback the old ones.
		change := owned(base.withTags(requestTag, later.Tags), present, subject)
		for _, view := range append(change, owned(base.withTags(requestTag, subject.Tags), next, later)...) {
			s.add(updates, view)
			if !later.Tags.Equal(subject.Tags) {
				s.add(tags, view)
			}
		}
		for _, view := range owned(base, next, later) {
			s.add(changes, view)
			if !later.Tags.Equal(subject.Tags) {
				untag(view)
			}
		}
	}
	for name, s := range services {
		if name == passRole {
			continue
		}
		s.describe(name, untaggedOperations[name], tagless)
		kinds := []requestKind{others}
		if asked[name] {
			kinds = append(slices.Collect(maps.Keys(s.kinds)), others, creates, tags, untags, uses, changes, updates, reads)
		}
		for _, view := range forwarded(name) {
			s.add(tagless, view)
		}
		for _, view := range forwarded(name, requestTag, tagKeys, resourceTag, ownerKey) {
			for _, kind := range kinds {
				s.add(kind, view)
			}
		}
	}
	return services
}

// conditionJudge evaluates conditions against one request.
type conditionJudge func(entries map[string]contextEntry, conditions []json.RawMessage) ([]bool, error)

// grant is a statement that the role gets without a condition.
type grant struct {
	allow            bool
	field, resources string
	pattern          string
}

// settleStackCall evaluates the outer call separately from the operations on
// resources. Only the verified request region is known here. Never turn a
// wildcard into a grant for another action, or change the resource scope.
func settleStackCall(action, region string, statements []roleStatement, judge conditionJudge, granted map[grant]bool) error {
	if !slices.Contains(evaluatedCalls, action) || region == "" {
		return nil
	}
	name := "cloudformation:" + action
	var keys []grant
	var conditions []json.RawMessage
	blocked := false
	for _, s := range statements {
		if !applies("(?i)", s.actions, s.except, name) {
			continue
		}
		if s.plain() {
			// The original policy already covers this call.
			if s.field == "Resource" && s.resources == `"*"` {
				blocked = true
			}
			continue
		}
		if s.literal || len(s.variables) != 0 || !slices.Equal(s.keys, []string{"aws:requestedregion"}) || s.condition == nil || len(s.actions) == 0 && s.allow {
			// If a Deny might apply, do not add any Allow for the call.
			blocked = blocked || !s.allow
			continue
		}
		keys = append(keys, grant{s.allow, s.field, s.resources, name})
		conditions = append(conditions, s.condition)
	}
	if len(keys) == 0 {
		return nil
	}
	holds, err := judge(map[string]contextEntry{"aws:requestedregion": oneValue("string", region)}, conditions)
	if err != nil {
		return err
	}
	if len(holds) != len(keys) {
		return fmt.Errorf("incomplete evaluation of %s", name)
	}
	for i, key := range keys {
		if holds[i] && !key.allow && key.field == "Resource" && key.resources == `"*"` {
			blocked = true
		}
	}
	for i, key := range keys {
		if holds[i] && (!key.allow || !blocked) {
			granted[key] = true
		}
	}
	return nil
}

// settledStatements returns the policy with what the conditional statements
// come down to for a change of a stack. It is empty if they come down to
// nothing that the emulator does not find itself.
func settledStatements(statements []roleStatement, services map[string]*serviceViews, action, region, account string, judge conditionJudge) (string, error) {
	granted := map[grant]bool{}
	if err := settleStackCall(action, region, statements, judge, granted); err != nil {
		return "", err
	}
	for name, service := range services {
		blocked, err := service.settle(name, statements, granted, judge)
		if err != nil {
			return "", err
		}
		if blocked {
			continue
		}
		for _, other := range service.otherNames(name, region, account) {
			other.repeat(statements, granted)
		}
	}
	return grantedPolicy(granted)
}

// settle adds the grants for one service. It is blocked if a statement that the
// emulator cannot evaluate can deny what another one allows. A pattern is
// granted only if that is right for each request that it names, also for those
// that Tenka does not know. If not, only the operations are granted whose
// requests are all known.
func (s *serviceViews) settle(service string, statements []roleStatement, granted map[grant]bool, judge conditionJudge) (blocked bool, err error) {
	action := service
	if service != passRole {
		action += ":"
	}
	// applies[i][j] tells whether statement i applies to view j, if that is known.
	applies := make([]map[int]bool, len(statements))
	for i := range applies {
		applies[i] = map[int]bool{}
	}
	for j, view := range s.views {
		var asked []int
		var conditions []json.RawMessage
		for i, statement := range statements {
			named, all := statement.of(service)
			if statement.condition != nil && !statement.literal && (len(named) != 0 || !all) && !slices.ContainsFunc(statement.keys, func(key string) bool { return !view.tells(key, action) }) {
				asked, conditions = append(asked, i), append(conditions, statement.condition)
			}
		}
		if len(asked) == 0 {
			continue
		}
		holds, err := judge(view.entries, conditions)
		if err != nil {
			return false, err
		}
		for k, i := range asked {
			// Nobody knows which resources a variable names. Without its value, the
			// emulator finds none, or those of its default value. So only an Allow
			// with Resource and without such a value gives less.
			if !holds[k] || len(statements[i].variables) == 0 || statements[i].allow && statements[i].field == "Resource" && !defaultValue.MatchString(statements[i].resources) {
				applies[i][j] = holds[k]
			}
		}
	}
	// every reports whether a statement is known to have this effect on all views.
	every := func(i int, views []int, effect bool) bool {
		return !slices.ContainsFunc(views, func(j int) bool { holds, known := applies[i][j]; return !known || holds != effect })
	}
	foreign := s.kinds[others]
	var familiar []int // the requests for the operations that Tenka knows
	for kind, views := range s.kinds {
		if kind != others {
			familiar = append(familiar, views...)
		}
	}
	refused := false // whether a Deny can hold for one of the other requests
	// Two statements with the same resources can share the requests.
	covered, needed := map[grant]map[int]bool{}, map[grant][]int{}
	for i, statement := range statements {
		if statement.plain() {
			continue
		}
		named, all := statement.of(service)
		if statement.allow {
			named = slices.DeleteFunc(named, s.describes)
			for action, kinds := range s.described {
				if namesAction(statement.actions, action) {
					named = append(named, operations{action, kinds})
				}
			}
		} else if !all { // Nobody knows which requests it is about.
			blocked = blocked || !every(i, familiar, false)
			refused = refused || !every(i, foreign, false)
		}
		for _, one := range named {
			views := s.of(one)
			if len(views) == 0 {
				continue // CloudFormation sends no such request for this change.
			}
			key := grant{statement.allow, statement.field, statement.resources, one.pattern}
			switch {
			case statement.allow:
				if !s.describes(one) {
					views = slices.Concat(views, foreign)
				}
				needed[key] = views
				if covered[key] == nil {
					covered[key] = map[int]bool{}
				}
				for _, j := range views {
					covered[key][j] = covered[key][j] || applies[i][j]
				}
			case every(i, views, true):
				granted[key] = true
			case !every(i, views, false):
				blocked = true
			default:
				refused = refused || !s.describes(one) && !every(i, foreign, false)
			}
		}
	}
	for key, views := range needed {
		if !blocked && (!refused || s.describes(operations{pattern: key.pattern})) && !slices.ContainsFunc(views, func(j int) bool { return !covered[key][j] }) {
			granted[key] = true
		}
	}
	return blocked, nil
}

// otherName is a name that the emulator gives to a resource while it creates it,
// because only the service knows the ARN in AWS.
type otherName struct {
	service string
	start   string // of the ARN in AWS
	named   string // the emulator's name, or its start
	pattern string // for all of these names
}

// webNames are the parts of the emulator's name for those of an ARN of WAF.
var webNames = map[string]string{"webacl": "web-acl", "ipset": "ip-set", "regexpatternset": "regex-pattern-set", "rulegroup": "rule-group"}

// otherNames returns the names of the resources of a service that the emulator asks
// for a permission on. The parts of a user pool are user-pool-client/<name>, where
// Amazon Cognito asks for a permission on the pool. The name of a part does not tell
// its pool, so a refusal for some pools then applies to the parts of all pools. A
// web ACL is web-acl/<name>, where the ARN has the scope and the ID, too.
func (s *serviceViews) otherNames(service, region, account string) (names []otherName) {
	end := ":" + region + ":" + account + ":"
	if service == "cognito-idp" {
		parts := "arn:aws:cognito" + end + "user-pool-"
		names = []otherName{{service, "arn:aws:cognito-idp" + end + "userpool/", parts, parts + "*"}}
	}
	for _, path := range s.paths {
		parts := strings.Split(path, "/")
		named := "arn:aws:" + service + end + webNames[parts[1]] + "/" + parts[2]
		names = append(names, otherName{service, "arn:aws:" + service + end + path, named, named})
	}
	return names
}

// repeat states for the other name what a role may do with every resource whose ARN
// has this start.
func (o otherName) repeat(statements []roleStatement, granted map[grant]bool) {
	name, _ := json.Marshal(o.pattern)
	var partial []grant // the refusals for some of the resources
	allowed := false
	add := func(key grant) {
		var resources core.StringList
		if json.Unmarshal([]byte(key.resources), &resources) != nil {
			return
		}
		every := coversAll("(?s)", resources, o.start)
		key.resources = string(name)
		switch {
		case key.field != "Resource":
			if !key.allow && !every {
				key.field = "Resource"
				partial = append(partial, key)
			}
		case coversAll("(?s)", resources, o.named): // The statement itself covers the name.
		case every:
			granted[key] = true
			allowed = allowed || key.allow
		case !key.allow && slices.ContainsFunc(resources, func(pattern string) bool { return overlap(anyVariable.ReplaceAllString(pattern, "*"), o.start+"*") }):
			partial = append(partial, key)
		}
	}
	for key := range maps.Clone(granted) {
		if strings.HasPrefix(key.pattern, o.service+":") {
			add(key)
		}
	}
	for _, statement := range statements {
		if statement.condition != nil || statement.allow && statement.literal {
			continue
		}
		if len(statement.actions) == 0 && !statement.allow && !statement.leavesOut(o.service) {
			add(grant{false, statement.field, statement.resources, o.service + ":*"})
		}
		for _, action := range statement.actions {
			if prefix, _, _ := strings.Cut(action, ":"); action == "*" || overlap(strings.ToLower(prefix), o.service) {
				add(grant{statement.allow, statement.field, statement.resources, action})
			}
		}
	}
	for _, key := range partial {
		if allowed {
			granted[key] = true
		}
	}
}

var anyVariable = regexp.MustCompile(`\$\{[^}]*\}`)

// overlap reports whether a text can match both patterns.
func overlap(a, b string) bool {
	// reached[j] tells whether the read part of a overlaps the first j characters of b.
	reached := make([]bool, len(b)+1)
	for i := range len(a) + 1 {
		before := false // reached[j-1] for one character of a less
		for j := range reached {
			last := reached[j]
			reached[j] = i+j == 0 ||
				i > 0 && a[i-1] == '*' && (last || j > 0 && reached[j-1]) ||
				j > 0 && b[j-1] == '*' && (reached[j-1] || i > 0 && last) ||
				i > 0 && j > 0 && before && (a[i-1] == b[j-1] || a[i-1] == '?' || b[j-1] == '?')
			before = last
		}
	}
	return reached[len(b)]
}

// grantedPolicy writes the grants with the same resources as one statement.
func grantedPolicy(granted map[grant]bool) (string, error) {
	if len(granted) == 0 {
		return "", nil
	}
	actions := map[grant][]string{}
	for key := range granted {
		pattern := key.pattern
		key.pattern = ""
		actions[key] = append(actions[key], pattern)
	}
	var statements []map[string]any
	for key, all := range actions {
		// One pattern can say the same as several others. Each one that goes needs
		// one that stays. A question mark also matches the asterisk of another
		// pattern, but not all that this stands for.
		slices.Sort(all)
		patterns := all
		for i := len(patterns) - 1; i >= 0; i-- {
			others := slices.Delete(slices.Clone(patterns), i, i+1)
			if slices.ContainsFunc(others, func(other string) bool {
				return !strings.Contains(other, "?") && namesAction([]string{other}, patterns[i])
			}) {
				patterns = others
			}
		}
		effect := "Deny"
		if key.allow {
			effect = "Allow"
		}
		statements = append(statements, map[string]any{"Effect": effect, "Action": patterns, key.field: json.RawMessage(key.resources)})
	}
	slices.SortFunc(statements, func(a, b map[string]any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	document, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	return string(document), err
}

// judge evaluates conditions with IAM's policy simulation. Each condition gets
// an action of its own.
func (e *localEmulator) judge(ctx context.Context, region string) conditionJudge {
	return func(entries map[string]contextEntry, conditions []json.RawMessage) ([]bool, error) {
		var holds []bool
		for batch := range slices.Chunk(conditions, simulatedResources) {
			form := iamForm("SimulateCustomPolicy")
			statements := make([]map[string]any, len(batch))
			for i, condition := range batch {
				action := "tenka:Condition" + strconv.Itoa(i)
				statements[i] = map[string]any{"Effect": "Allow", "Action": action, "Resource": "*", "Condition": condition}
				form.Set("ActionNames.member."+strconv.Itoa(i+1), action)
			}
			document, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
			if err != nil {
				return nil, err
			}
			form.Set("PolicyInputList.member.1", string(document))
			stateContext(form, entries)
			var answer struct {
				Results []struct {
					Action   string `xml:"EvalActionName"`
					Decision string `xml:"EvalDecision"`
				} `xml:"SimulateCustomPolicyResult>EvaluationResults>member"`
			}
			if err := e.iam(ctx, region, form, &answer); err != nil {
				return nil, err
			}
			decisions := map[string]string{}
			for _, result := range answer.Results {
				decisions[result.Action] = result.Decision
			}
			for i := range batch {
				decision, answered := decisions["tenka:Condition"+strconv.Itoa(i)]
				if !answered {
					return nil, fmt.Errorf("the AWS Emulator did not evaluate every condition")
				}
				holds = append(holds, decision == "allowed")
			}
		}
		return holds, nil
	}
}
