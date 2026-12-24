package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Tenka does some work in the name of a role of the AWS Emulator, which never
// sees the request. IAM's policy simulation then decides whether the role may
// do it. The simulation knows nothing about the request but what the caller
// states. It takes any other condition key for one that the request does not
// have, so most statements with that key do not apply, even if they deny the
// action. That is right only for a key that the request really does not have.

// rolePrincipal is a role and, if they are known, the ID that the role had and
// the name of the session.
type rolePrincipal struct {
	arn, id, session string
	forwarded        bool // an AWS service asks in the name of the role
	// stated holds text condition keys that only this request has, in lower case.
	stated map[string]string
}

var emulatorRoleARN = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$`)

// simulatedResources is a batch that keeps one answer of the emulator small.
const simulatedResources = 50

// contextEntry is a condition key with its values in IAM's types.
type contextEntry struct {
	kind   string
	values []string
}

func oneValue(kind, value string) contextEntry { return contextEntry{kind, []string{value}} }

// roleRefusal says why nobody can decide for this role. The role's caller may
// read it, unlike other errors.
type roleRefusal struct {
	reason string
	cause  error
}

func (r roleRefusal) Error() string { return r.reason }

func (r roleRefusal) Unwrap() error { return r.cause }

// errUndetermined is the cause if a policy needs a condition key which Tenka
// cannot state.
var errUndetermined = errors.New("TenkaCloud Simulator cannot determine")

// permit refuses what a role may not do. Everybody who may read the events of a
// stack can read the reason. role describes the role in it, and field names the
// property that the resources come from.
func (e *localEmulator) permit(ctx context.Context, region string, principal rolePrincipal, role, action, field provision.Word, resources ...string) error {
	refused, err := e.refusal(ctx, region, principal, string(action), resources...)
	switch {
	case errors.Is(err, errUndetermined):
		return provision.NewFault(action, field, role+" has a policy with a condition that TenkaCloud Simulator cannot determine")
	case err != nil:
		return provision.NewFault(action, field, "the permissions of "+role+" cannot be read")
	case refused != "":
		return provision.NewFault(action, field, role+" is not allowed to do this")
	}
	return nil
}

// refusal names the first resource on which the role may not perform action.
// It is an error if the role changed or if its policies ask for something that
// Tenka cannot state.
func (e *localEmulator) refusal(ctx context.Context, region string, principal rolePrincipal, action string, resources ...string) (string, error) {
	if len(resources) == 0 {
		return "", nil // Without a request, no condition matters.
	}
	entries, err := e.requestContext(ctx, region, principal, action, resources)
	if err != nil {
		return "", err
	}
	for batch := range slices.Chunk(resources, simulatedResources) {
		form := iamForm("SimulatePrincipalPolicy", "PolicySourceArn", principal.arn, "ActionNames.member.1", action)
		for i, resource := range batch {
			form.Set("ResourceArns.member."+strconv.Itoa(i+1), resource)
		}
		stateContext(form, entries)
		var answer struct {
			Results *list[struct {
				Action    string `xml:"EvalActionName" asks:"ActionNames.member.1"`
				Resources *list[struct {
					Name     string `xml:"EvalResourceName"`
					Decision string `xml:"EvalResourceDecision"`
				}] `xml:"ResourceSpecificResults"`
			}] `xml:"SimulatePrincipalPolicyResult>EvaluationResults"`
		}
		if err := e.ask(ctx, region, form, &answer); err != nil {
			return "", fmt.Errorf("cannot check the permissions of %s: %w", principal.arn, err)
		}
		decisions := map[string]string{}
		for _, result := range answer.Results.Members {
			for _, resource := range result.Resources.Members {
				decisions[resource.Name] = resource.Decision
			}
		}
		for _, resource := range batch {
			switch decisions[resource] {
			case "allowed":
			case "":
				return "", fmt.Errorf("the AWS Emulator did not decide whether %s may use %s", principal.arn, resource)
			default:
				return resource, nil
			}
		}
	}
	// The simulation finds a role by its name, so it can have used a new one.
	_, err = e.readRole(ctx, region, principal)
	return "", err
}

// stateContext adds the condition keys of a request to a simulation.
func stateContext(form url.Values, entries map[string]contextEntry) {
	i := 0
	for key, entry := range entries {
		i++
		member := "ContextEntries.member." + strconv.Itoa(i)
		form.Set(member+".ContextKeyName", key)
		form.Set(member+".ContextKeyType", entry.kind)
		for j, value := range entry.values {
			form.Set(member+".ContextKeyValues.member."+strconv.Itoa(j+1), value)
		}
	}
}

// requestContext returns the condition keys of a direct HTTPS request, in lower
// case because IAM ignores their case.
func (e *localEmulator) requestContext(ctx context.Context, region string, principal rolePrincipal, action string, resources []string) (map[string]contextEntry, error) {
	role, err := e.readRole(ctx, region, principal)
	if err != nil {
		return nil, err
	}
	keys, err := e.policyKeys(ctx, region, role.name(), role.boundaries(), action, resources)
	if err != nil {
		return nil, fmt.Errorf("cannot read the condition keys of %s: %w", principal.arn, err)
	}
	entries := callerContext(region, principal, role)
	if strings.HasPrefix(action, "s3:") {
		entries["s3:resourceaccount"] = entries["aws:resourceaccount"]
	}
	for _, key := range keys {
		// A policy variable can state a default after its key.
		known, _, _ := strings.Cut(strings.ToLower(key), ",")
		if _, stated := entries[known]; !stated && !absent(known, action) {
			return nil, roleRefusal{"the policies of " + principal.arn + " depend on " + key + ", which " + errUndetermined.Error(), errUndetermined}
		}
	}
	return entries, nil
}

// emulatorRole is a role of the AWS Emulator.
type emulatorRole struct {
	ARN        string `xml:"GetRoleResult>Role>Arn"`
	ID         string `xml:"GetRoleResult>Role>RoleId"`
	Boundaries []struct {
		ARN string `xml:"PermissionsBoundaryArn"`
	} `xml:"GetRoleResult>Role>PermissionsBoundary"`
	Tags *list[roleTag] `xml:"GetRoleResult>Role>Tags"`
}

type roleTag struct {
	Key   string
	Value *string
}

func (r emulatorRole) name() string { return path.Base(r.ARN) }

// boundaries returns the ARN of the permissions boundary, if the role has one.
func (r emulatorRole) boundaries() (arns []string) {
	for _, boundary := range r.Boundaries {
		arns = append(arns, boundary.ARN)
	}
	return arns
}

// readRole reads the role of a principal.
func (e *localEmulator) readRole(ctx context.Context, region string, principal rolePrincipal) (role emulatorRole, err error) {
	if !emulatorRoleARN.MatchString(principal.arn) {
		return role, fmt.Errorf("%q is not a role", principal.arn)
	}
	if err := e.ask(ctx, region, iamForm("GetRole", "RoleName", path.Base(principal.arn)), &role); err != nil {
		return role, fmt.Errorf("cannot read the role %s: %w", principal.arn, err)
	}
	// A new role can have the name of a deleted one.
	if role.ARN != principal.arn || principal.id != "" && role.ID != principal.id {
		return role, roleRefusal{reason: "the role " + principal.arn + " is not the role of this session"}
	}
	return role, nil
}

// assume begins a session of the role that has this ARN now.
func (e *localEmulator) assume(ctx context.Context, region, arn, session string) (rolePrincipal, error) {
	role, err := e.readRole(ctx, region, rolePrincipal{arn: arn})
	return rolePrincipal{arn: arn, id: role.ID, session: session}, err
}

// callerContext states what any request of a principal tells about it.
func callerContext(region string, principal rolePrincipal, role emulatorRole) map[string]contextEntry {
	now, account := time.Now().UTC(), strings.Split(principal.arn, ":")[4]
	entries := map[string]contextEntry{
		"aws:currenttime":           oneValue("date", now.Format(time.RFC3339)),
		"aws:epochtime":             oneValue("numeric", strconv.FormatInt(now.Unix(), 10)),
		"aws:principalaccount":      oneValue("string", account),
		"aws:principalarn":          oneValue("string", principal.arn),
		"aws:principalisawsservice": oneValue("boolean", "false"),
		"aws:principaltype":         oneValue("string", "AssumedRole"),
		"aws:requestedregion":       oneValue("string", region),
		"aws:resourceaccount":       oneValue("string", account),
		"aws:securetransport":       oneValue("boolean", "true"),
		"aws:viaawsservice":         oneValue("boolean", strconv.FormatBool(principal.forwarded)),
	}
	if principal.forwarded { // CloudFormation is the only service that does this here.
		entries["aws:calledvia"] = contextEntry{"stringList", []string{cloudFormationService}}
		entries["aws:calledviafirst"] = oneValue("string", cloudFormationService)
		entries["aws:calledvialast"] = oneValue("string", cloudFormationService)
	}
	if principal.session != "" {
		entries["aws:userid"] = oneValue("string", role.ID+":"+principal.session)
	}
	for key, value := range principal.stated {
		entries[key] = oneValue("string", value)
	}
	for _, tag := range role.Tags.Members {
		entries[principalTag+strings.ToLower(tag.Key)] = oneValue("string", *tag.Value)
	}
	return entries
}

const (
	principalTag          = "aws:principaltag/"
	cloudFormationService = "cloudformation.amazonaws.com"
)

// absent reports whether a request for action never has a condition key. A role
// has no user name. A key of another service belongs to requests to that
// service, unless it describes where a session comes from.
func absent(key, action string) bool {
	service, name, _ := strings.Cut(key, ":")
	switch own, _, _ := strings.Cut(action, ":"); {
	case service == "aws":
		return key == "aws:username" || strings.HasPrefix(key, principalTag)
	case service == own, strings.HasPrefix(name, "source"), strings.Contains(service, "."):
		return false
	}
	return !slices.Contains([]string{"glue", "identitystore", "saml", "sts"}, service)
}

// policyKeys returns the condition keys of the statements that can apply to
// action on one of the resources. The conditions of all others have no part in
// the decision.
func (e *localEmulator) policyKeys(ctx context.Context, region, role string, boundaries []string, action string, resources []string) ([]string, error) {
	documents, err := e.policyDocuments(ctx, region, role, boundaries)
	if err != nil {
		return nil, err
	}
	form := iamForm("GetContextKeysForCustomPolicy")
	asked := 0
	for _, document := range documents {
		statements, err := applicableStatements(document, action, resources)
		if err != nil {
			return nil, err
		}
		if statements != "" {
			asked++
			form.Set("PolicyInputList.member."+strconv.Itoa(asked), statements)
		}
	}
	if asked == 0 {
		return nil, nil
	}
	var used struct {
		Keys *list[string] `xml:"GetContextKeysForCustomPolicyResult>ContextKeyNames"`
	}
	if err := e.ask(ctx, region, form, &used); err != nil {
		return nil, err
	}
	return used.Keys.Members, nil
}

// rolePolicy is a policy that decides what a role may do. Its name is an ARN
// unless the policy is part of the role.
type rolePolicy struct {
	name, document string
	inline, limits bool // limits is true for the permissions boundary
}

// policyDocuments reads the text of every policy that decides what a role may do.
func (e *localEmulator) policyDocuments(ctx context.Context, region, role string, boundaries []string) ([]string, error) {
	policies, err := e.policies(ctx, region, role, boundaries)
	documents := make([]string, len(policies))
	for i, policy := range policies {
		documents[i] = policy.document
	}
	return documents, err
}

func (e *localEmulator) policies(ctx context.Context, region, role string, boundaries []string) ([]rolePolicy, error) {
	const most = "1000"
	var inline struct {
		Names *list[string] `xml:"ListRolePoliciesResult>PolicyNames"`
		More  string        `xml:"ListRolePoliciesResult>IsTruncated"`
	}
	if err := e.ask(ctx, region, iamForm("ListRolePolicies", "RoleName", role, "MaxItems", most), &inline); err != nil {
		return nil, err
	}
	var attached struct {
		Policies *list[struct {
			ARN string `xml:"PolicyArn"`
		}] `xml:"ListAttachedRolePoliciesResult>AttachedPolicies"`
		More string `xml:"ListAttachedRolePoliciesResult>IsTruncated"`
	}
	if err := e.ask(ctx, region, iamForm("ListAttachedRolePolicies", "RoleName", role, "MaxItems", most), &attached); err != nil {
		return nil, err
	}
	if inline.More != "false" || attached.More != "false" {
		return nil, fmt.Errorf("the role has more than %s policies", most)
	}
	var policies []rolePolicy
	for _, name := range inline.Names.Members {
		var policy struct {
			Role     string `xml:"GetRolePolicyResult>RoleName" asks:"RoleName"`
			Name     string `xml:"GetRolePolicyResult>PolicyName" asks:"PolicyName"`
			Document string `xml:"GetRolePolicyResult>PolicyDocument"`
		}
		if err := e.ask(ctx, region, iamForm("GetRolePolicy", "RoleName", role, "PolicyName", name), &policy); err != nil {
			return nil, err
		}
		document, err := decoded(name, policy.Document)
		if err != nil {
			return nil, err
		}
		policies = append(policies, rolePolicy{name: name, document: document, inline: true})
	}
	var managed []string
	for _, policy := range attached.Policies.Members {
		managed = append(managed, policy.ARN)
	}
	for i, arn := range append(managed, boundaries...) {
		document, err := e.policyDocument(ctx, region, arn)
		if err != nil {
			return nil, err
		}
		policies = append(policies, rolePolicy{name: arn, document: document, limits: i >= len(managed)})
	}
	return policies, nil
}

// policyDocument returns the version of a managed policy that is in effect.
func (e *localEmulator) policyDocument(ctx context.Context, region, arn string) (string, error) {
	var policy struct {
		ARN     string `xml:"GetPolicyResult>Policy>Arn" asks:"PolicyArn"`
		Version string `xml:"GetPolicyResult>Policy>DefaultVersionId"`
	}
	if err := e.ask(ctx, region, iamForm("GetPolicy", "PolicyArn", arn), &policy); err != nil {
		return "", err
	}
	var version struct {
		ID       string `xml:"GetPolicyVersionResult>PolicyVersion>VersionId" asks:"VersionId"`
		Document string `xml:"GetPolicyVersionResult>PolicyVersion>Document"`
	}
	if err := e.ask(ctx, region, iamForm("GetPolicyVersion", "PolicyArn", arn, "VersionId", policy.Version), &version); err != nil {
		return "", err
	}
	return decoded(arn, version.Document)
}

// decoded returns the text of a policy, which IAM encodes for a URL.
func decoded(name, document string) (string, error) {
	text, err := url.PathUnescape(document)
	if err != nil {
		return "", fmt.Errorf("the policy %s has no readable document", name)
	}
	return text, nil
}

// applicableStatements returns a policy document with the statements that can
// apply to action on one of the resources, or nothing if there are none.
func applicableStatements(document, action string, resources []string) (string, error) {
	var policy struct {
		Version   string `json:",omitempty"`
		Statement json.RawMessage
	}
	if err := json.Unmarshal([]byte(document), &policy); err != nil {
		return "", fmt.Errorf("cannot read a policy document: %w", err)
	}
	var statements, kept []json.RawMessage
	if json.Unmarshal(policy.Statement, &statements) != nil {
		statements = []json.RawMessage{policy.Statement} // One statement needs no list.
	}
	for _, statement := range statements {
		var names struct{ Action, NotAction, Resource, NotResource core.StringList }
		if err := json.Unmarshal(statement, &names); err != nil {
			return "", fmt.Errorf("cannot read a policy statement: %w", err)
		}
		// Only IAM knows what a policy variable stands for.
		variable := slices.ContainsFunc(slices.Concat(names.Resource, names.NotResource), func(pattern string) bool { return strings.Contains(pattern, "${") })
		if !applies("(?i)", names.Action, names.NotAction, action) || !variable && !applies("(?s)", names.Resource, names.NotResource, resources...) {
			continue
		}
		kept = append(kept, statement)
	}
	if len(kept) == 0 {
		return "", nil
	}
	var err error
	if policy.Statement, err = json.Marshal(kept); err != nil {
		return "", err
	}
	result, err := json.Marshal(policy)
	return string(result), err
}

// applies reports whether a statement for only some names, or for all except
// some, covers one of names. It compares as IAM does, with * and ?. Flags are
// those of a regular expression: IAM ignores the case of an action, but not of
// a resource, whose name can have line breaks.
func applies(flags string, only, except []string, names ...string) bool {
	covers := func(patterns []string, name string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			expression := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))
			return regexp.MustCompile(flags + "^" + expression + "$").MatchString(name)
		})
	}
	return slices.ContainsFunc(names, func(name string) bool {
		return (len(only) == 0 || covers(only, name)) && !covers(except, name)
	})
}

// list is a list in an answer. The emulator also sends one without members.
type list[T any] struct {
	Members []T         `xml:"member"`
	Others  []noElement `xml:",any"`
}

// noElement refuses whatever a list has besides its members.
type noElement struct{}

func (noElement) UnmarshalXML(_ *xml.Decoder, start xml.StartElement) error {
	return fmt.Errorf("a list has the element %s", start.Name.Local)
}

// ask reads an answer that is complete and about what form asks for. A part
// that is missing could be a policy, so nothing is taken for an empty list or a
// default.
func (e *localEmulator) ask(ctx context.Context, region string, form url.Values, answer any) error {
	err := e.iam(ctx, region, form, answer)
	if err == nil && !complete(reflect.ValueOf(answer).Elem(), form) {
		err = fmt.Errorf("the AWS Emulator did not answer %s completely", form.Get("Action"))
	}
	return err
}

// complete reports whether an answer has all fields of its struct. A string
// needs text, and what a pointer names can be empty but must be there. A slice
// holds any number of complete items. The tag asks names the parameter whose
// value the answer has to repeat.
func complete(value reflect.Value, form url.Values) bool {
	switch value.Kind() {
	case reflect.String:
		return value.String() != ""
	case reflect.Pointer:
		return !value.IsNil() && (value.Elem().Kind() == reflect.String || complete(value.Elem(), form))
	case reflect.Slice:
		for i := range value.Len() {
			if !complete(value.Index(i), form) {
				return false
			}
		}
	case reflect.Struct:
		for i := range value.NumField() {
			parameter := value.Type().Field(i).Tag.Get("asks")
			if !complete(value.Field(i), form) || parameter != "" && value.Field(i).String() != form.Get(parameter) {
				return false
			}
		}
	}
	return true
}

// iam reads one answer. The answer must be the one to the operation and must
// have its result, because an empty list of policies or keys means that there
// are none.
func (e *localEmulator) iam(ctx context.Context, region string, form url.Values, answer any) error {
	data, status, err := e.query(ctx, region, "iam", form)
	if err != nil {
		return err
	}
	var root struct {
		XMLName xml.Name
		Parts   []struct{ XMLName xml.Name } `xml:",any"`
	}
	complete := status == http.StatusOK && xml.Unmarshal(data, &root) == nil && root.XMLName.Local == form.Get("Action")+"Response" &&
		len(root.Parts) != 0 && root.Parts[0].XMLName.Local == form.Get("Action")+"Result"
	if !complete || xml.Unmarshal(data, answer) != nil {
		return fmt.Errorf("the AWS Emulator did not answer %s (HTTP %d)", form.Get("Action"), status)
	}
	return nil
}
