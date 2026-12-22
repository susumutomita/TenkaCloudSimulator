package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	repeatedBody = 1 << 20  // the largest request that can be sent again
	refusalBody  = 64 << 10 // the part of an answer that can tell a refusal

	// permissionsPerRequest limits how often one request is sent again. Each
	// time, the emulator can ask for one more permission.
	permissionsPerRequest = 4
)

// neededPermission is what the AWS Emulator misses in the policies of a role.
type neededPermission struct{ action, resource string }

var missingPermission = regexp.MustCompile(`is not authorized to perform: ([a-z0-9-]{1,64}:[A-Za-z0-9]{1,128}) on resource: (\*|arn:aws:[a-z0-9-]+:[a-z0-9-]*:[0-9]*:[^\s"<>&*?$\\]+(?::\*)?) because no identity-based policy allows the ([a-z0-9-]{1,64}:[A-Za-z0-9]{1,128}) action`)

// missing reads the permission from an answer and leaves the answer as it was.
func missing(resp *http.Response) (neededPermission, bool) {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
		return neededPermission{}, false
	}
	start, err := io.ReadAll(io.LimitReader(resp.Body, refusalBody))
	rest := io.Reader(resp.Body)
	if err != nil {
		rest = brokenBody{err}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), rest), resp.Body}
	match := missingPermission.FindSubmatch(start)
	if match == nil || !bytes.Equal(match[1], match[3]) {
		return neededPermission{}, false
	}
	return neededPermission{string(match[1]), string(match[2])}, true
}

type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }

// neverRepeated services need the caller's own role or do not need another one:
// AWS CloudFormation goes on with the role after its answer, AWS STS names it in
// the session that it issues, and the AWS Emulator evaluates the conditions of
// Amazon S3 itself.
var neverRepeated = []string{"cloudformation", "s3", "sts"}

// repeatable reports whether Tenka may keep the body of a role's request, to
// send it again if the AWS Emulator refuses it.
func (s *standIns) repeatable(r *http.Request, sig sdkSignature, grant roleGrant) bool {
	return s != nil && !grant.limited && grant.secret != "" && !slices.Contains(neverRepeated, strings.ToLower(sig.service)) && r.ContentLength >= 0 && r.ContentLength <= repeatedBody
}

// repeat looks at the answer to a role's own request. If the AWS Emulator
// refused it only because it cannot evaluate a condition, another role sends the
// request again. That role has the policies of the caller's role and exactly the
// permission that was missing.
func (s *standIns) repeat(ctx context.Context, r *http.Request, sig sdkSignature, session roleGrant, body []byte, answer *http.Response) (*http.Response, error) {
	var found []neededPermission
	for range permissionsPerRequest {
		need, refused := missing(answer)
		if !refused || slices.Contains(found, need) {
			return answer, nil
		}
		role, err := s.forRequest(ctx, r, sig, session, body, append(found, need))
		if err != nil {
			log.Printf("cannot evaluate the conditions of a role for %s: %v", need.action, err)
		}
		if role == nil {
			return answer, nil
		}
		found = append(found, need)
		next, err := s.emulator.relay(ctx, r, sig, &role.signer, payloadHash(body), bytes.NewReader(body), int64(len(body)))
		role.leave()
		_ = answer.Body.Close()
		if err != nil {
			return nil, err
		}
		answer = next
	}
	return answer, nil
}

// forRequest returns a role with the last of these permissions if the
// conditions of the caller's role allow it. The others have been checked before.
func (s *standIns) forRequest(ctx context.Context, r *http.Request, sig sdkSignature, session roleGrant, body []byte, needs []neededPermission) (*standInRole, error) {
	caller, err := s.callerPolicies(ctx, sig.region, session, false)
	if caller == nil {
		return nil, err
	}
	need := needs[len(needs)-1]
	var asked []roleStatement
	tagged := false // whether the tags of the resource matter
	for _, statement := range caller.statements {
		if statement.condition == nil {
			continue
		}
		if len(statement.actions) == 0 && statement.allow || len(statement.actions) != 0 && !namesAction(statement.actions, need.action) {
			continue
		}
		asked = append(asked, statement)
		tagged = tagged || slices.ContainsFunc(statement.keys, func(key string) bool { return strings.HasPrefix(key, resourceTag) })
	}
	if !slices.ContainsFunc(asked, func(s roleStatement) bool { return s.allow }) {
		return nil, nil
	}
	view := requestTags(r, body).in(requestView{entries: callerContext(sig.region, caller.principal, caller.role)})
	var resource provision.Tags
	if tagged {
		resource = s.emulator.resourceTags(ctx, sig.region, need.resource)
	}
	view = view.withTags(resourceTag, resource)
	allowed := false
	for _, statement := range asked {
		if slices.ContainsFunc(statement.keys, func(key string) bool { return !view.tells(key, need.action) }) {
			if !statement.allow {
				return nil, nil // It can deny the request.
			}
			continue
		}
		applies, err := s.emulator.applies(ctx, sig.region, view.entries, statement, need)
		if err != nil {
			return nil, err
		}
		if applies && !statement.allow {
			return nil, nil
		}
		allowed = allowed || applies
	}
	if !allowed {
		return nil, nil
	}
	granted := map[grant]bool{}
	for _, one := range needs {
		resources, err := json.Marshal(one.resource)
		if err != nil {
			return nil, err
		}
		granted[grant{allow: true, field: "Resource", resources: string(resources), pattern: one.action}] = true
	}
	settled, err := grantedPolicy(granted)
	if err != nil {
		return nil, err
	}
	return s.create(ctx, sig.region, "", session, caller, settled)
}

// applies asks the AWS Emulator whether a statement is about this request.
func (e *localEmulator) applies(ctx context.Context, region string, entries map[string]contextEntry, statement roleStatement, need neededPermission) (bool, error) {
	document, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []map[string]any{{
		"Effect": "Allow", "Action": need.action, statement.field: json.RawMessage(statement.resources), "Condition": statement.condition}}})
	if err != nil {
		return false, err
	}
	form := iamForm("SimulateCustomPolicy", "PolicyInputList.member.1", string(document), "ActionNames.member.1", need.action, "ResourceArns.member.1", need.resource)
	stateContext(form, entries)
	var answer struct {
		Results []struct {
			Action   string `xml:"EvalActionName"`
			Decision string `xml:"EvalDecision"`
		} `xml:"SimulateCustomPolicyResult>EvaluationResults>member"`
	}
	if err := e.iam(ctx, region, form, &answer); err != nil {
		return false, err
	}
	if len(answer.Results) != 1 || answer.Results[0].Action != need.action {
		return false, errors.New("the AWS Emulator did not evaluate the statement")
	}
	return answer.Results[0].Decision == "allowed", nil
}

// resourceTags reads the tags of a resource. They are unknown if the AWS
// Emulator does not list it, because that says nothing about its tags.
func (e *localEmulator) resourceTags(ctx context.Context, region, arn string) provision.Tags {
	if strings.HasPrefix(arn, "arn:aws:cognito-idp:") {
		var answer struct{ Tags map[string]string }
		if e.jsonCall(ctx, region, "cognito-idp", cognitoMedia, "ListTagsForResource", map[string]any{"ResourceArn": arn}, &answer) != nil {
			return provision.Tags{}
		}
		return provision.Tags{Complete: true, Values: answer.Tags}
	}
	if strings.HasPrefix(arn, "arn:aws:logs:") { // A request can name the streams of a group.
		arn, _, _ = strings.Cut(strings.TrimSuffix(arn, ":*"), ":log-stream:")
	}
	var answer struct {
		ResourceTagMappingList []struct {
			ResourceARN string
			Tags        []struct{ Key, Value string }
		}
	}
	err := e.jsonCall(ctx, region, "tagging", cognitoMedia, "ResourceGroupsTaggingAPI_20170126.GetResources", map[string]any{"ResourceARNList": []string{arn}}, &answer)
	if err != nil || len(answer.ResourceTagMappingList) != 1 || answer.ResourceTagMappingList[0].ResourceARN != arn {
		return provision.Tags{}
	}
	values := map[string]string{}
	for _, tag := range answer.ResourceTagMappingList[0].Tags {
		values[tag.Key] = tag.Value
	}
	return provision.Tags{Complete: true, Values: values}
}

// sentTags are the tags that a request states.
type sentTags struct {
	set     provision.Tags
	removed []string // the keys of tags that the request removes
}

func (t sentTags) in(view requestView) requestView {
	view = view.withTags(requestTag, t.set)
	if len(t.removed) != 0 {
		view.entries[tagKeys] = contextEntry{"stringList", t.removed}
	}
	return view
}

// requestTags reads the tags of a request. They are unknown if the request says
// something about tags in a form that is not one of these: a map or a list at the
// top of a JSON body, and a list of the keys to remove.
func requestTags(r *http.Request, body []byte) sentTags {
	unknown, sent := sentTags{}, sentTags{set: provision.Tags{Complete: true, Values: map[string]string{}}}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return unknown
	}
	for name, values := range query {
		if name == "tagKeys" {
			sent.removed = append(sent.removed, values...)
		} else if aboutTags(name) {
			return unknown
		}
	}
	if len(body) == 0 {
		return sent
	}
	members, err := onlyMembers(body)
	if err != nil {
		return unknown
	}
	stated := false
	for name, value := range members {
		if !aboutTags(name) {
			if mentionsTags(value) {
				return unknown
			}
			continue
		}
		if stated { // Two members could state the same tag.
			return unknown
		}
		stated = true
		switch strings.ToLower(name) {
		case "tagkeys":
			if json.Unmarshal(value, &sent.removed) != nil {
				return unknown
			}
		case "tags", "userpooltags", "identitypooltags":
			if sent.set.Values, err = tagValues(value); err != nil {
				return unknown
			}
		default:
			return unknown
		}
	}
	if len(sent.removed) != 0 && len(sent.set.Values) != 0 {
		return unknown
	}
	return sent
}

func aboutTags(name string) bool { return strings.Contains(strings.ToLower(name), "tag") }

// mentionsTags reports whether a member at any depth is about tags.
func mentionsTags(value json.RawMessage) bool {
	var inner any
	if json.Unmarshal(value, &inner) != nil {
		return true
	}
	var look func(any) bool
	look = func(value any) bool {
		switch value := value.(type) {
		case []any:
			return slices.ContainsFunc(value, look)
		case map[string]any:
			for name, one := range value {
				if aboutTags(name) || look(one) {
					return true
				}
			}
		}
		return false
	}
	return look(inner)
}

var errUnclearTags = errors.New("the tags of the request are unclear")

// tagValues reads the forms of tags that AWS services have.
func tagValues(value json.RawMessage) (map[string]string, error) {
	values := map[string]string{}
	add := func(key, value json.RawMessage) error {
		var name, text string
		if json.Unmarshal(key, &name) != nil || value != nil && json.Unmarshal(value, &text) != nil || name == "" {
			return errUnclearTags
		}
		if _, twice := values[name]; twice {
			return errUnclearTags
		}
		values[name] = text
		return nil
	}
	var list []json.RawMessage
	if json.Unmarshal(value, &list) != nil {
		members, err := onlyMembers(value)
		if err != nil {
			return nil, err
		}
		for name, text := range members {
			key, _ := json.Marshal(name)
			if err := add(key, text); err != nil {
				return nil, err
			}
		}
		return values, nil
	}
	for _, item := range list {
		tag, err := onlyMembers(item)
		if err != nil {
			return nil, err
		}
		known := false
		for _, names := range [][2]string{{"Key", "Value"}, {"key", "value"}, {"TagKey", "TagValue"}} {
			text, valued := tag[names[1]]
			if key, stated := tag[names[0]]; stated && len(tag) == 1+map[bool]int{true: 1}[valued] {
				known = true
				if err := add(key, text); err != nil {
					return nil, err
				}
			}
		}
		if !known {
			return nil, errUnclearTags
		}
	}
	return values, nil
}

// onlyMembers returns the members of a JSON object. Two members with the same
// name are an error, because two readers could choose different ones.
func onlyMembers(text []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	members := map[string]json.RawMessage{}
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if _, twice := members[name.(string)]; twice {
			return nil, errors.New("the member " + strconv.Quote(name.(string)) + " appears twice")
		}
		members[name.(string)] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON object")
	}
	return members, nil
}
