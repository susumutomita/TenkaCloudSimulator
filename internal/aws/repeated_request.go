package aws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
// The resource is empty if the refusal names none.
type neededPermission struct{ action, resource string }

var missingPermission = regexp.MustCompile(`User: (\S+) is not authorized to perform: ([a-z0-9-]{1,64}:[A-Za-z0-9]{1,128})(?: on resource: (\*|arn:aws:[a-z0-9-]+:[a-z0-9-]*:[0-9]*:(?:[^\s"<>&*?$\\]+(?:[:/]\*)?|\*)))? because no identity-based policy allows the ([a-z0-9-]{1,64}:[A-Za-z0-9]{1,128}) action`)

// missing reads the permission and who does not have it from an answer, and
// leaves the answer as it was.
func missing(resp *http.Response) (need neededPermission, who string, refused bool) {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
		return need, "", false
	}
	// After an error, the body gives the same error to the next reader.
	start, _ := io.ReadAll(io.LimitReader(resp.Body, refusalBody))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), resp.Body), resp.Body}
	// An error with another code can quote the refusal of a later request.
	code := errorCode(resp.Header, start)
	match := missingPermission.FindSubmatch(start)
	if match == nil || !bytes.Equal(match[2], match[4]) || code != "AccessDenied" && code != "AccessDeniedException" {
		return need, "", false
	}
	return neededPermission{string(match[2]), string(match[3])}, string(match[1]), true
}

// errorCode reads the code of an error as an SDK does: from the header, a JSON
// object or an XML document.
func errorCode(header http.Header, body []byte) string {
	var failure struct {
		Type string `json:"__type" xml:"-"`
		Code string `json:"code" xml:"Error>Code"`
	}
	if json.Unmarshal(body, &failure) != nil {
		_ = xml.Unmarshal(body, &failure)
	}
	// Some have a namespace before the code or a URL after it.
	code, _, _ := strings.Cut(cmp.Or(header.Get("X-Amzn-ErrorType"), failure.Type, failure.Code), ":")
	return code[strings.LastIndexByte(code, '#')+1:]
}

// neverRepeated services need the caller's own role or do not need another one:
// AWS STS names it in the session that it issues, and the AWS Emulator evaluates
// the conditions of Amazon S3 itself.
var neverRepeated = []string{"s3", "sts"}

// readsStacks reports whether a request to AWS CloudFormation only reads. For
// any other one, CloudFormation goes on with the role after its answer.
func readsStacks(r *http.Request, body []byte) bool {
	form, err := url.ParseQuery(string(body))
	return err == nil && r.URL.RawQuery == "" && len(form["Action"]) == 1 && stackReads.MatchString(form.Get("Action"))
}

var stackReads = regexp.MustCompile(`^(?:Describe|Get|List)[A-Z]`)

// repeatable reports whether Tenka may keep the body of a role's request, to
// send it again if the AWS Emulator refuses it.
func (s *standIns) repeatable(r *http.Request, sig sdkSignature, grant roleGrant) bool {
	return s != nil && !grant.limited && !slices.Contains(neverRepeated, sig.service) && r.ContentLength >= 0 && r.ContentLength <= repeatedBody
}

// repeat looks at the answer to a role's own request. If the AWS Emulator
// refused it only because it cannot evaluate a condition, another role sends the
// request again. That role has the policies of the caller's role and exactly the
// permission that was missing.
func (s *standIns) repeat(ctx context.Context, r *http.Request, sig sdkSignature, session roleGrant, body []byte, answer *http.Response) (*http.Response, error) {
	if sig.service == "cloudformation" && !readsStacks(r, body) {
		return answer, nil
	}
	var found []neededPermission
	sender := "" // the other role, if it sent the request
	for range permissionsPerRequest {
		need, who, refused := missing(answer)
		if !refused || slices.Contains(found, need) {
			return answer, nil
		}
		role, err := s.forRequest(ctx, r, sig, session, body, append(found, need), who, sender)
		if err != nil {
			log.Printf("cannot evaluate the conditions of a role for %s: %v", need.action, err)
		}
		if role == nil {
			return answer, nil
		}
		if !session.until.IsZero() && !time.Now().Before(session.until) { // while Tenka made the role
			role.leave()
			return answer, nil
		}
		found, sender = append(found, need), role.name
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
// who misses the permission, and sender is the role that sent the request, if it
// was not the caller's. Another session can be refused for something that the
// request has started. Then it must not run again.
func (s *standIns) forRequest(ctx context.Context, r *http.Request, sig sdkSignature, session roleGrant, body []byte, needs []neededPermission, who, sender string) (*standInRole, error) {
	caller, err := s.callerPolicies(ctx, sig.region, session, false)
	if caller == nil || who != caller.sessionOf(cmp.Or(sender, caller.role.name())) {
		return nil, err
	}
	need := needs[len(needs)-1]
	targets := []string{need.resource}
	if unnamedLogGroup.MatchString(need.resource) && slices.Contains(severalLogGroups, need.action) {
		// The request itself tells them.
		targets, session.told = logGroups(r, sig.region, strings.Split(who, ":")[4], body), false
		if len(targets) == 0 {
			return nil, nil
		}
	}
	for _, target := range targets {
		if allowed, err := s.allows(ctx, r, sig, session, caller, body, neededPermission{need.action, target}); err != nil || !allowed {
			return nil, err
		}
	}
	granted := map[grant]bool{}
	for _, one := range needs {
		resources, err := json.Marshal(cmp.Or(one.resource, "*"))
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

// allows evaluates the statements that the AWS Emulator cannot.
func (s *standIns) allows(ctx context.Context, r *http.Request, sig sdkSignature, session roleGrant, caller *callerPolicies, body []byte, need neededPermission) (bool, error) {
	// A function can also name everything of one kind, such as all functions.
	nameless := withoutName.MatchString(need.resource)
	unnamed := need.resource == "" || session.told && strings.HasSuffix(need.resource, "*") || nameless
	need.resource = cmp.Or(need.resource, "*")
	names := []string{need.resource}
	group := isLogGroup(need)
	if group {
		names = append(names, need.resource+":*")
	} else if strings.HasSuffix(need.resource, "*") {
		// An operation such as ListStacks has no resource. A policy allows it only for
		// "*", but the AWS Emulator names all resources of the service or of one kind.
		names = append(names, "*")
	}
	var asked []roleStatement
	tagged := false // whether the tags of the resource matter
	for _, statement := range caller.statements {
		if statement.plain() && !group && (statement.allow || !nameless) {
			continue // The AWS Emulator has evaluated it.
		}
		if len(statement.actions) == 0 && statement.allow || !applies("(?i)", statement.actions, statement.except, need.action) {
			continue
		}
		asked = append(asked, statement)
		tagged = tagged || slices.ContainsFunc(statement.keys, func(key string) bool { return strings.HasPrefix(key, resourceTag) })
	}
	entries := callerContext(sig.region, caller.principal, caller.role)
	if parts := strings.SplitN(need.resource, ":", 6); len(parts) == 6 {
		delete(entries, ownerKey) // Not every ARN tells the account.
		if parts[4] != "" {
			entries[ownerKey] = oneValue("string", parts[4])
		}
	} else if session.told {
		delete(entries, ownerKey)
	}
	sent := requestTags(r, sig.service, body)
	if service, _, _ := strings.Cut(need.action, ":"); service != sig.service {
		// The service has sent another request for the caller, with tags of its own.
		// It can have sent it to another Region. Whether the caller may pass a role
		// is a question of the first request.
		sent = sentTags{}
		delete(entries, "aws:viaawsservice")
		if parts := strings.SplitN(need.resource, ":", 6); need.action != "iam:PassRole" && (len(parts) != 6 || parts[3] != sig.region) {
			delete(entries, "aws:requestedregion")
		}
	}
	view := sent.in(requestView{entries: entries})
	var resource provision.Tags
	if tagged {
		resource = s.emulator.resourceTags(ctx, sig.region, need.resource)
	}
	view = view.withTags(resourceTag, resource).withMember(r, sig.service, body)
	allowed := false
	for _, statement := range asked {
		unknown := slices.ContainsFunc(statement.keys, func(key string) bool { return !view.tells(key, need.action) }) ||
			slices.ContainsFunc(statement.variables, func(key string) bool { return !view.names(key) })
		if unknown || statement.literal {
			if !statement.allow {
				return false, nil // It can deny the request.
			}
			continue
		}
		if !statement.allow && unnamed && (statement.field != "Resource" || statement.resources != `"*"`) {
			return false, nil // The refusal does not show that this denial is about another resource.
		}
		if session.told && unnamed && (statement.field != "Resource" || strings.Contains(statement.resources, "?")) {
			continue // Nor does it show that this permission is about the resource of the request.
		}
		applies := false
		for i, name := range names {
			if i > 0 && name == "*" && statement.allow && statement.field != "Resource" {
				continue // It is about all resources but some.
			}
			about, err := s.emulator.applies(ctx, sig.region, view.entries, statement, neededPermission{need.action, name})
			if err != nil {
				return false, err
			}
			applies = applies || about
		}
		if applies && !statement.allow {
			return false, nil
		}
		allowed = allowed || applies
	}
	return allowed, nil
}

// isLogGroup reports whether a policy names the resource with ":*" at its end.
// The AWS Emulator leaves that out for a log group, so it misses a permission
// that has it. In AWS, only three operations go without it:
// https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/iam-access-control-overview-cwl.html
func isLogGroup(need neededPermission) bool {
	return logGroupName.MatchString(need.resource) && strings.HasPrefix(need.action, "logs:") &&
		!slices.Contains([]string{"logs:ListTagsForResource", "logs:TagResource", "logs:UntagResource"}, need.action)
}

var (
	logGroupName  = regexp.MustCompile(`^arn:aws:logs:[a-z0-9-]+:[0-9]+:log-group:[^:*]+$`)
	logGroupLabel = regexp.MustCompile(`^[\w./#-]{1,512}$`)
	// unnamedLogGroup is what the AWS Emulator names for an operation without a
	// log group and for one that can be about several, such as StartQuery.
	unnamedLogGroup = regexp.MustCompile(`^arn:aws:logs:[a-z0-9-]+:[0-9]+:log-group::log-stream:$`)
	// withoutName is an ARN whose name the AWS Emulator leaves out.
	withoutName = regexp.MustCompile(`^(?:[^:]*:){5}(?:.*::.*|.*[:/])?$`)
	// severalLogGroups are the operations that AWS allows for each log group.
	severalLogGroups = []string{"logs:StartQuery", "logs:DescribeFieldIndexes", "logs:DescribeIndexPolicies"}
	// ownSource is a query that names its log groups itself. Its command follows
	// any kind of space, also one that ends a line only for some.
	ownSource = regexp.MustCompile(`(?im)(^|[|(\x{b}-\x{1f}\x{7f}-\x{9f}\p{Zl}\p{Zp}])[\s\p{Z}\p{C}]*source\b`)
)

// logGroups returns the ARNs of the log groups that a request names, or none if
// it can be about others.
func logGroups(r *http.Request, region, account string, body []byte) (groups []string) {
	about := func(name string) bool {
		name = strings.ToLower(name)
		return strings.Contains(name, "loggroup") || strings.Contains(name, "query")
	}
	members, err := onlyMembers(body)
	if err != nil || r.URL.RawQuery != "" || hidesForm(body, about) {
		return nil
	}
	for name, value := range members {
		var texts []string
		if text, err := tagText(value); err == nil {
			texts = []string{text}
		} else if texts, err = tagNames(value); err != nil && about(name) {
			return nil
		}
		switch {
		case name == "queryString" && len(texts) == 1 && !ownSource.MatchString(texts[0]),
			name == "queryLanguage" && slices.Equal(texts, []string{"CWLI"}):
		case name == "logGroupName" || name == "logGroupNames" || name == "logGroupIdentifiers":
			for _, text := range texts {
				if arn := strings.TrimSuffix(text, ":*"); name == "logGroupIdentifiers" && logGroupName.MatchString(arn) {
					groups = append(groups, arn)
				} else if logGroupLabel.MatchString(text) {
					groups = append(groups, "arn:aws:logs:"+region+":"+account+":log-group:"+text)
				} else {
					return nil
				}
			}
		case about(name):
			return nil
		}
	}
	return groups
}

// applies asks the AWS Emulator whether a statement is about this request.
func (e *localEmulator) applies(ctx context.Context, region string, entries map[string]contextEntry, statement roleStatement, need neededPermission) (bool, error) {
	asked := map[string]any{"Effect": "Allow", "Action": need.action, statement.field: json.RawMessage(statement.resources)}
	if statement.condition != nil {
		asked["Condition"] = statement.condition
	}
	document, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{asked}})
	if err != nil {
		return false, err
	}
	form := iamForm("SimulateCustomPolicy", "PolicyInputList.member.1", string(document), "ActionNames.member.1", need.action, "ResourceArns.member.1", need.resource)
	stateContext(form, entries)
	var answer struct {
		Decisions []string `xml:"SimulateCustomPolicyResult>EvaluationResults>member>EvalDecision"`
	}
	if err := e.iam(ctx, region, form, &answer); err != nil {
		return false, err
	}
	if len(answer.Decisions) != 1 {
		return false, errors.New("the AWS Emulator did not evaluate the statement")
	}
	return answer.Decisions[0] == "allowed", nil
}

// resourceTags reads the tags of a resource. They are unknown if the AWS
// Emulator does not list it, because that says nothing about its tags.
func (e *localEmulator) resourceTags(ctx context.Context, region, arn string) provision.Tags {
	if strings.HasPrefix(arn, "arn:aws:logs:") { // A request can name the streams of a group.
		arn, _, _ = strings.Cut(strings.TrimSuffix(arn, ":*"), ":log-stream:")
	}
	if strings.HasSuffix(arn, "*") {
		return provision.Tags{} // It names several resources.
	}
	if strings.HasPrefix(arn, "arn:aws:cognito-idp:") {
		var answer struct{ Tags map[string]string }
		if e.jsonCall(ctx, region, "cognito-idp", cognitoMedia, "ListTagsForResource", map[string]any{"ResourceArn": arn}, &answer) != nil {
			return provision.Tags{}
		}
		return provision.Tags{Complete: true, Values: answer.Tags}
	}
	if strings.HasPrefix(arn, "arn:aws:cloudformation:") {
		return e.stackTags(ctx, region, arn)
	}
	if strings.HasPrefix(arn, "arn:aws:bedrock:") {
		return e.modelTags(ctx, region, arn)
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

// stackTags reads the tags of a stack, which only AWS CloudFormation tells.
func (e *localEmulator) stackTags(ctx context.Context, region, id string) provision.Tags {
	var answer struct {
		Stacks []struct {
			ID   string                        `xml:"StackId"`
			Tags []struct{ Key, Value string } `xml:"Tags>member"`
		} `xml:"DescribeStacksResult>Stacks>member"`
	}
	data, status, err := e.query(ctx, region, "cloudformation", url.Values{"Action": {"DescribeStacks"}, "Version": {"2010-05-15"}, "StackName": {id}})
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || len(answer.Stacks) != 1 || answer.Stacks[0].ID != id {
		return provision.Tags{}
	}
	values := map[string]string{}
	for _, tag := range answer.Stacks[0].Tags {
		values[tag.Key] = tag.Value
	}
	return provision.Tags{Complete: true, Values: values}
}

// modelTags reads the tags of a resource of Amazon Bedrock, such as an inference
// profile. The list of all tagged resources has none of them.
func (e *localEmulator) modelTags(ctx context.Context, region, arn string) provision.Tags {
	body, err := json.Marshal(map[string]string{"resourceARN": arn})
	if err != nil {
		return provision.Tags{}
	}
	var answer struct{ Tags []struct{ Key, Value string } }
	data, status, err := e.rest(ctx, region, "bedrock", http.MethodPost, "/listTagsForResource", nil, body)
	if err != nil || status != http.StatusOK || json.Unmarshal(data, &answer) != nil {
		return provision.Tags{}
	}
	values := map[string]string{}
	for _, tag := range answer.Tags {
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

// tagForm is the member of a request that states tags. A list has objects with
// the members key and value. A map and a list of keys have neither.
type tagForm struct {
	member     string
	key, value string
	removes    bool
}

// tagForms are the requests whose tags Tenka reads, by the service and the
// operation. The forms are those of the API models of AWS.
var tagForms = map[string]tagForm{
	"bedrock CreateGuardrail":        {member: "tags", key: "key", value: "value"},
	"bedrock CreateInferenceProfile": {member: "tags", key: "key", value: "value"},
	"bedrock TagResource":            {member: "tags", key: "key", value: "value"},
	"bedrock UntagResource":          {member: "tagKeys", removes: true},
	"cognito-idp CreateUserPool":     {member: "UserPoolTags"},
	"cognito-idp TagResource":        {member: "Tags"},
	"cognito-idp UntagResource":      {member: "TagKeys", removes: true},
	"cognito-idp UpdateUserPool":     {member: "UserPoolTags"},
	"dynamodb CreateTable":           {member: "Tags", key: "Key", value: "Value"},
	"dynamodb TagResource":           {member: "Tags", key: "Key", value: "Value"},
	"dynamodb UntagResource":         {member: "TagKeys", removes: true},
	"events PutRule":                 {member: "Tags", key: "Key", value: "Value"},
	"events TagResource":             {member: "Tags", key: "Key", value: "Value"},
	"events UntagResource":           {member: "TagKeys", removes: true},
	"kms CreateKey":                  {member: "Tags", key: "TagKey", value: "TagValue"},
	"kms TagResource":                {member: "Tags", key: "TagKey", value: "TagValue"},
	"kms UntagResource":              {member: "TagKeys", removes: true},
	"lambda CreateFunction":          {member: "Tags"},
	"lambda TagResource":             {member: "Tags"},
	"logs CreateLogGroup":            {member: "tags"},
	"logs TagLogGroup":               {member: "tags"},
	"logs TagResource":               {member: "tags"},
	"logs UntagLogGroup":             {member: "tags", removes: true},
	"logs UntagResource":             {member: "tagKeys", removes: true},
	"secretsmanager CreateSecret":    {member: "Tags", key: "Key", value: "Value"},
	"secretsmanager TagResource":     {member: "Tags", key: "Key", value: "Value"},
	"secretsmanager UntagResource":   {member: "TagKeys", removes: true},
	"ssm AddTagsToResource":          {member: "Tags", key: "Key", value: "Value"},
	"ssm PutParameter":               {member: "Tags", key: "Key", value: "Value"},
	"ssm RemoveTagsFromResource":     {member: "TagKeys", removes: true},
	"states CreateActivity":          {member: "tags", key: "key", value: "value"},
	"states CreateStateMachine":      {member: "tags", key: "key", value: "value"},
	"states TagResource":             {member: "tags", key: "key", value: "value"},
	"states UntagResource":           {member: "tagKeys", removes: true},
}

// memberKeys are the condition keys whose value a request states in one member,
// by the service and the operation.
var memberKeys = map[string]struct{ key, member string }{
	"monitoring PutMetricData": {key: "cloudwatch:namespace", member: "Namespace"},
}

// withMember adds the condition key that a request states in a member. The key
// stays unknown if two readers of the request could find different values.
func (v requestView) withMember(r *http.Request, service string, body []byte) requestView {
	operation, members := requestOperation(r, service), map[string]string{}
	if operation == "" { // AWS Query names the operation in the form.
		form, err := url.ParseQuery(string(body))
		if err != nil || len(form["Action"]) != 1 || !onlyForm(body) {
			return v
		}
		operation = service + " " + form.Get("Action")
		for name, values := range form {
			members[name] = values[0]
			if len(values) != 1 {
				members[name] = ""
			}
		}
	} else if fields, err := onlyMembers(body); err == nil && !hidesForm(body, func(name string) bool {
		return name == "Action" || strings.EqualFold(name, memberKeys[operation].member)
	}) {
		for name, value := range fields {
			members[name], _ = tagText(value)
		}
	}
	stated, known := memberKeys[operation]
	if !known || members[stated.member] == "" || r.URL.RawQuery != "" {
		return v
	}
	for name := range members {
		if name != stated.member && strings.EqualFold(name, stated.member) {
			return v
		}
	}
	v = requestView{maps.Clone(v.entries), v.unknown}
	v.entries[stated.key] = oneValue("string", members[stated.member])
	return v
}

// onlyForm reports whether a body has no character of JSON or CBOR that a client
// encodes in a form.
func onlyForm(body []byte) bool {
	return !strings.ContainsFunc(string(body), func(c rune) bool { return c <= ' ' || c > '~' || c == '"' || c == '{' })
}

// hidesForm reports whether a service that reads forms could find such a
// parameter in the text of JSON. Then nobody knows which one of the two counts.
// Before the first separator, there is only the start of the JSON. A reader can
// also take what is no correct form.
func hidesForm(body []byte, such func(name string) bool) bool {
	_, rest, _ := strings.Cut(strings.ReplaceAll(string(body), ";", "&"), "&")
	return slices.ContainsFunc(strings.Split(rest, "&"), func(pair string) bool {
		name, err := url.QueryUnescape(formName.FindString(pair))
		return err != nil || such(name)
	})
}

// formName is the start of a pair that can be the name of a parameter.
var formName = regexp.MustCompile(`^(?:[\w.-]|%[0-9a-fA-F]{2})*`)

// restOperations are the operations of tagForms that a path names. The last
// part of a path that ends with a slash is the resource.
var restOperations = map[string]string{
	"bedrock /guardrails":          "CreateGuardrail",
	"bedrock /inference-profiles":  "CreateInferenceProfile",
	"bedrock /tagResource":         "TagResource",
	"bedrock /untagResource":       "UntagResource",
	"lambda /2015-03-31/functions": "CreateFunction",
	"lambda /2017-03-31/tags/":     "TagResource",
}

// requestOperation names a request as tagForms does.
func requestOperation(r *http.Request, service string) string {
	if service != "bedrock" && service != "lambda" {
		target := r.Header.Values("X-Amz-Target")
		if len(target) != 1 {
			return ""
		}
		return service + " " + target[0][strings.LastIndexByte(target[0], '.')+1:]
	}
	path := service + " " + r.URL.EscapedPath()
	name := restOperations[path]
	if name == "" && !strings.HasSuffix(path, "/") {
		name = restOperations[path[:strings.LastIndexByte(path, '/')+1]]
	}
	if r.Method != http.MethodPost || name == "" {
		return ""
	}
	return service + " " + name
}

// requestTags reads the tags of a request. Each operation states them in one
// place. They are unknown if anything else in the request is about tags.
func requestTags(r *http.Request, service string, body []byte) sentTags {
	unknown, sent := sentTags{}, sentTags{set: provision.Tags{Complete: true, Values: map[string]string{}}}
	if aboutTags(r.URL.RawQuery) || strings.Contains(r.URL.RawQuery, "%") || slices.ContainsFunc(slices.Collect(maps.Keys(r.Header)), aboutTags) {
		return unknown
	}
	if len(body) == 0 {
		return sent
	}
	members, err := onlyMembers(body)
	if err != nil || hidesForm(body, aboutTags) {
		return unknown
	}
	form, known := tagForms[requestOperation(r, service)]
	for name, value := range members {
		switch {
		case !known || name != form.member:
			if aboutTags(name) || mentionsTags(value) {
				return unknown
			}
		case form.removes:
			if sent.removed, err = tagNames(value); err != nil {
				return unknown
			}
		default:
			if sent.set.Values, err = form.values(value); err != nil {
				return unknown
			}
		}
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

// tagText reads a string that every reader takes for the same characters.
func tagText(value json.RawMessage) (string, error) {
	var text *string
	if json.Unmarshal(value, &text) != nil || text == nil || strings.ContainsRune(*text, utf8.RuneError) {
		return "", errUnclearTags
	}
	return *text, nil
}

func tagNames(value json.RawMessage) ([]string, error) {
	var list []json.RawMessage
	if json.Unmarshal(value, &list) != nil || len(list) == 0 {
		return nil, errUnclearTags
	}
	names := make([]string, len(list))
	for i, one := range list {
		var err error
		if names[i], err = tagText(one); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (f tagForm) values(value json.RawMessage) (map[string]string, error) {
	members := map[string]json.RawMessage{}
	if f.key == "" {
		var err error
		if members, err = onlyMembers(value); err != nil {
			return nil, err
		}
	} else {
		var list []json.RawMessage
		if json.Unmarshal(value, &list) != nil || list == nil {
			return nil, errUnclearTags
		}
		for _, item := range list {
			tag, err := onlyMembers(item)
			if err != nil || len(tag) != 2 || tag[f.key] == nil || tag[f.value] == nil {
				return nil, errUnclearTags
			}
			name, err := tagText(tag[f.key])
			if _, twice := members[name]; err != nil || twice {
				return nil, errUnclearTags
			}
			members[name] = tag[f.value]
		}
	}
	values := map[string]string{}
	for name, text := range members {
		var err error
		if values[name], err = tagText(text); err != nil || name == "" {
			return nil, errUnclearTags
		}
	}
	return values, nil
}

// onlyMembers returns the members of a JSON object. Two members with the same
// name are an error, because two readers could choose different ones. So are
// characters that a reader replaces.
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
		if _, twice := members[name.(string)]; twice || strings.ContainsRune(name.(string), utf8.RuneError) {
			return nil, errors.New("the member " + strconv.Quote(name.(string)) + " is unclear")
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
