package aws

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tenka does some work in the name of a role of the AWS Emulator, which never
// sees the request. IAM's policy simulation then decides whether the role may
// do it. The simulation knows nothing about the request but what the caller
// states. It takes any other condition key for one that the request does not
// have, so most statements with that key do not apply, even if they deny the
// action. That is right only for a key that the request really does not have.

// rolePrincipal is a role and, if they are known, the ID that the role had and
// the name of the session.
type rolePrincipal struct{ arn, id, session string }

var emulatorRoleARN = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$`)

// simulatedResources is a batch that keeps one answer of the emulator small.
const simulatedResources = 50

type contextEntry struct{ kind, value string }

// roleRefusal says why nobody can decide for this role. The role's caller may
// read it, unlike other errors.
type roleRefusal string

func (r roleRefusal) Error() string { return string(r) }

// refusal names the first resource on which the role may not perform action.
// It is an error if the role changed or if its policies ask for something that
// Tenka cannot state.
func (e *localEmulator) refusal(ctx context.Context, region string, principal rolePrincipal, action string, resources ...string) (string, error) {
	entries, err := e.requestContext(ctx, region, principal, action)
	if err != nil {
		return "", err
	}
	for batch := range slices.Chunk(resources, simulatedResources) {
		form := iamForm("SimulatePrincipalPolicy", "PolicySourceArn", principal.arn, "ActionNames.member.1", action)
		for i, resource := range batch {
			form.Set("ResourceArns.member."+strconv.Itoa(i+1), resource)
		}
		i := 0
		for key, entry := range entries {
			i++
			member := "ContextEntries.member." + strconv.Itoa(i)
			form.Set(member+".ContextKeyName", key)
			form.Set(member+".ContextKeyType", entry.kind)
			form.Set(member+".ContextKeyValues.member.1", entry.value)
		}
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

// requestContext returns the condition keys of a direct HTTPS request, in lower
// case because IAM ignores their case.
func (e *localEmulator) requestContext(ctx context.Context, region string, principal rolePrincipal, action string) (map[string]contextEntry, error) {
	if !emulatorRoleARN.MatchString(principal.arn) {
		return nil, fmt.Errorf("%q is not a role", principal.arn)
	}
	var role struct {
		ARN      string                        `xml:"GetRoleResult>Role>Arn"`
		ID       string                        `xml:"GetRoleResult>Role>RoleId"`
		Boundary string                        `xml:"GetRoleResult>Role>PermissionsBoundary>PermissionsBoundaryArn"`
		Tags     []struct{ Key, Value string } `xml:"GetRoleResult>Role>Tags>member"`
	}
	if err := e.iam(ctx, region, iamForm("GetRole", "RoleName", principal.arn[strings.LastIndex(principal.arn, "/")+1:]), &role); err != nil {
		return nil, fmt.Errorf("cannot read the role %s: %w", principal.arn, err)
	}
	// A new role can have the name of a deleted one.
	if role.ARN != principal.arn || role.ID == "" || principal.id != "" && role.ID != principal.id {
		return nil, roleRefusal("the role " + principal.arn + " is not the role of this session")
	}
	var used struct {
		Keys []string `xml:"GetContextKeysForPrincipalPolicyResult>ContextKeyNames>member"`
	}
	if err := e.iam(ctx, region, iamForm("GetContextKeysForPrincipalPolicy", "PolicySourceArn", principal.arn), &used); err != nil {
		return nil, fmt.Errorf("cannot read the condition keys of %s: %w", principal.arn, err)
	}
	if role.Boundary != "" {
		keys, err := e.policyKeys(ctx, region, role.Boundary)
		if err != nil {
			return nil, fmt.Errorf("cannot read the permissions boundary of %s: %w", principal.arn, err)
		}
		used.Keys = append(used.Keys, keys...)
	}
	now, account := time.Now().UTC(), strings.Split(principal.arn, ":")[4]
	entries := map[string]contextEntry{
		"aws:currenttime":           {"date", now.Format(time.RFC3339)},
		"aws:epochtime":             {"numeric", strconv.FormatInt(now.Unix(), 10)},
		"aws:principalaccount":      {"string", account},
		"aws:principalarn":          {"string", principal.arn},
		"aws:principalisawsservice": {"boolean", "false"},
		"aws:principaltype":         {"string", "AssumedRole"},
		"aws:requestedregion":       {"string", region},
		"aws:resourceaccount":       {"string", account},
		"aws:securetransport":       {"boolean", "true"},
		"aws:viaawsservice":         {"boolean", "false"},
		"s3:resourceaccount":        {"string", account},
	}
	if principal.session != "" {
		entries["aws:userid"] = contextEntry{"string", role.ID + ":" + principal.session}
	}
	for _, tag := range role.Tags {
		entries[principalTag+strings.ToLower(tag.Key)] = contextEntry{"string", tag.Value}
	}
	for _, key := range used.Keys {
		name := strings.ToLower(key)
		if _, stated := entries[name]; !stated && !absent(name, action) {
			return nil, roleRefusal("the policies of " + principal.arn + " depend on " + key + ", which TenkaCloud Simulator cannot determine")
		}
	}
	return entries, nil
}

const principalTag = "aws:principaltag/"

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

// policyKeys returns the condition keys of a managed policy.
func (e *localEmulator) policyKeys(ctx context.Context, region, arn string) ([]string, error) {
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
	document, err := url.PathUnescape(version.Document)
	if err != nil || document == "" {
		return nil, fmt.Errorf("the policy %s has no readable document", arn)
	}
	var used struct {
		Keys []string `xml:"GetContextKeysForCustomPolicyResult>ContextKeyNames>member"`
	}
	err = e.iam(ctx, region, iamForm("GetContextKeysForCustomPolicy", "PolicyInputList.member.1", document), &used)
	return used.Keys, err
}

// iam reads one answer. The answer must be the one to the operation, because a
// missing list of keys means that there are none.
func (e *localEmulator) iam(ctx context.Context, region string, form url.Values, answer any) error {
	data, status, err := e.query(ctx, region, "iam", form)
	if err != nil {
		return err
	}
	var root struct{ XMLName xml.Name }
	if status != http.StatusOK || xml.Unmarshal(data, &root) != nil || root.XMLName.Local != form.Get("Action")+"Response" || xml.Unmarshal(data, answer) != nil {
		return fmt.Errorf("the AWS Emulator did not answer %s (HTTP %d)", form.Get("Action"), status)
	}
	return nil
}
