package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	entries, err := e.requestContext(ctx, region, principal, action)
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
			Results []struct {
				Action    string `xml:"EvalActionName"`
				Resources []struct {
					Name     string `xml:"EvalResourceName"`
					Decision string `xml:"EvalResourceDecision"`
				} `xml:"ResourceSpecificResults>member"`
			} `xml:"SimulatePrincipalPolicyResult>EvaluationResults>member"`
		}
		if err := e.iam(ctx, region, form, &answer); err != nil {
			return "", fmt.Errorf("cannot check the permissions of %s: %w", principal.arn, err)
		}
		granted := map[string]bool{}
		for _, result := range answer.Results {
			for _, resource := range result.Resources {
				granted[resource.Name] = result.Action == action && resource.Decision == "allowed"
			}
		}
		for _, resource := range batch {
			if !granted[resource] {
				return resource, nil
			}
		}
	}
	return "", nil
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
func (e *localEmulator) requestContext(ctx context.Context, region string, principal rolePrincipal, action string) (map[string]contextEntry, error) {
	role, err := e.role(ctx, region, principal)
	if err != nil {
		return nil, err
	}
	keys, err := e.policyKeys(ctx, region, role.name(), role.Boundary, action)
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
	ARN      string                        `xml:"GetRoleResult>Role>Arn"`
	ID       string                        `xml:"GetRoleResult>Role>RoleId"`
	Boundary string                        `xml:"GetRoleResult>Role>PermissionsBoundary>PermissionsBoundaryArn"`
	Tags     []struct{ Key, Value string } `xml:"GetRoleResult>Role>Tags>member"`
}

func (r emulatorRole) name() string { return r.ARN[strings.LastIndex(r.ARN, "/")+1:] }

// role reads the role of a principal.
func (e *localEmulator) role(ctx context.Context, region string, principal rolePrincipal) (role emulatorRole, err error) {
	if !emulatorRoleARN.MatchString(principal.arn) {
		return role, fmt.Errorf("%q is not a role", principal.arn)
	}
	name := principal.arn[strings.LastIndex(principal.arn, "/")+1:]
	if err := e.iam(ctx, region, iamForm("GetRole", "RoleName", name), &role); err != nil {
		return role, fmt.Errorf("cannot read the role %s: %w", principal.arn, err)
	}
	// A new role can have the name of a deleted one.
	if role.ARN != principal.arn || role.ID == "" || principal.id != "" && role.ID != principal.id {
		return role, roleRefusal{reason: "the role " + principal.arn + " is not the role of this session"}
	}
	return role, nil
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
	for _, tag := range role.Tags {
		entries[principalTag+strings.ToLower(tag.Key)] = oneValue("string", tag.Value)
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
// action. The conditions of all others have no part in its decision.
func (e *localEmulator) policyKeys(ctx context.Context, region, role, boundary, action string) ([]string, error) {
	documents, err := e.policyDocuments(ctx, region, role, boundary)
	if err != nil {
		return nil, err
	}
	form := iamForm("GetContextKeysForCustomPolicy")
	asked := 0
	for _, document := range documents {
		statements, err := applicableStatements(document, action)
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
		Keys []string `xml:"GetContextKeysForCustomPolicyResult>ContextKeyNames>member"`
	}
	err = e.iam(ctx, region, form, &used)
	return used.Keys, err
}

// rolePolicy is a policy that decides what a role may do. Its name is an ARN
// unless the policy is part of the role.
type rolePolicy struct {
	name, document string
	inline, limits bool // limits is true for the permissions boundary
}

// policyDocuments reads the text of every policy that decides what a role may do.
func (e *localEmulator) policyDocuments(ctx context.Context, region, role, boundary string) ([]string, error) {
	policies, err := e.policies(ctx, region, role, boundary)
	documents := make([]string, len(policies))
	for i, policy := range policies {
		documents[i] = policy.document
	}
	return documents, err
}

func (e *localEmulator) policies(ctx context.Context, region, role, boundary string) ([]rolePolicy, error) {
	const most = "1000"
	var inline struct {
		Names []string `xml:"ListRolePoliciesResult>PolicyNames>member"`
		More  bool     `xml:"ListRolePoliciesResult>IsTruncated"`
	}
	if err := e.iam(ctx, region, iamForm("ListRolePolicies", "RoleName", role, "MaxItems", most), &inline); err != nil {
		return nil, err
	}
	var attached struct {
		ARNs []string `xml:"ListAttachedRolePoliciesResult>AttachedPolicies>member>PolicyArn"`
		More bool     `xml:"ListAttachedRolePoliciesResult>IsTruncated"`
	}
	if err := e.iam(ctx, region, iamForm("ListAttachedRolePolicies", "RoleName", role, "MaxItems", most), &attached); err != nil {
		return nil, err
	}
	if inline.More || attached.More {
		return nil, fmt.Errorf("the role has more than %s policies", most)
	}
	var policies []rolePolicy
	add := func(name, encoded string, inline, limits bool) error {
		document, err := url.PathUnescape(encoded)
		if err != nil {
			return fmt.Errorf("the policy %s has no readable document", name)
		}
		policies = append(policies, rolePolicy{name, document, inline, limits})
		return nil
	}
	for _, name := range inline.Names {
		var policy struct {
			Document string `xml:"GetRolePolicyResult>PolicyDocument"`
		}
		if err := e.iam(ctx, region, iamForm("GetRolePolicy", "RoleName", role, "PolicyName", name), &policy); err != nil {
			return nil, err
		}
		if err := add(name, policy.Document, true, false); err != nil {
			return nil, err
		}
	}
	managed := attached.ARNs
	if boundary != "" {
		managed = append(managed, boundary)
	}
	for i, arn := range managed {
		var policy struct {
			Version string `xml:"GetPolicyResult>Policy>DefaultVersionId"`
		}
		if err := e.iam(ctx, region, iamForm("GetPolicy", "PolicyArn", arn), &policy); err != nil {
			return nil, err
		}
		var version struct {
			Document string `xml:"GetPolicyVersionResult>PolicyVersion>Document"`
		}
		if err := e.iam(ctx, region, iamForm("GetPolicyVersion", "PolicyArn", arn, "VersionId", policy.Version), &version); err != nil {
			return nil, err
		}
		if err := add(arn, version.Document, false, i == len(attached.ARNs)); err != nil {
			return nil, err
		}
	}
	return policies, nil
}

// applicableStatements returns a policy document with the statements that can
// apply to action, or nothing if there are none.
func applicableStatements(document, action string) (string, error) {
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
		var names struct{ Action, NotAction core.StringList }
		if err := json.Unmarshal(statement, &names); err != nil {
			return "", fmt.Errorf("cannot read a policy statement: %w", err)
		}
		if len(names.Action) > 0 && !namesAction(names.Action, action) || namesAction(names.NotAction, action) {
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

// namesAction compares as IAM does: without regard to case, and with * and ?.
func namesAction(patterns []string, action string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		expression := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))
		return regexp.MustCompile("(?i)^" + expression + "$").MatchString(action)
	})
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
