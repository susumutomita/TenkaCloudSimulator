package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// roleCalls serves principals of the AWS Emulator that use a service of Tenka.
// Requests come from Lambda functions and from clients that sign with a role's
// temporary credentials. The AWS Emulator owns the roles, so it decides what
// each one may do. Tenka then answers as it answers its operator.
type roleCalls struct {
	emulator *localEmulator
	owners   map[string]functionServer // service to its owner

	mu    sync.Mutex
	roles map[string]roleCaller // role ID to its account and ARN
}

func newRoleCalls(emulator *localEmulator, owners map[string]functionServer) *roleCalls {
	return &roleCalls{emulator: emulator, owners: owners, roles: map[string]roleCaller{}}
}

// serves reports whether roles can use a service of Tenka.
func (c *roleCalls) serves(service string) bool {
	return c != nil && c.owners[service] != nil
}

// roleCaller is one session of a role.
type roleCaller struct{ account, role, id, session string }

func (c roleCaller) arn() string {
	return "arn:aws:sts::" + c.account + ":assumed-role/" + c.role[strings.LastIndexByte(c.role, '/')+1:] + "/" + c.session
}

// roleSessionID is the user ID of a session: the ID of its role and its name.
var roleSessionID = regexp.MustCompile(`^(AROA[A-Z0-9]{8,64}):([\w+=,.@-]{1,64})$`)

// ownedResources returns the resources that IAM checks for an operation of a
// service, or nothing for an operation that roles cannot use.
var ownedResources = map[string]func(region, account, operation string, input map[string]any) []string{"codebuild": codeBuildResources, "codepipeline": codePipelineResources}

// codeBuildResources follows the Service Authorization Reference: builds
// belong to the resource of their project.
func codeBuildResources(region, account, operation string, input map[string]any) []string {
	texts := func(value any) []string {
		values, _ := value.([]any)
		result := make([]string, 0, len(values))
		for _, value := range values {
			text, _ := value.(string) // "" names no project
			result = append(result, text)
		}
		return result
	}
	project := func(build string) string {
		name, _, _ := strings.Cut(strings.TrimPrefix(build, "arn:aws:codebuild:"+region+":"+account+":build/"), ":")
		return name
	}
	var projects []string
	switch operation {
	case "ListProjects", "ListBuilds":
		return []string{"*"}
	case "StartBuild", "ListBuildsForProject":
		projects = texts([]any{input["projectName"]})
	case "BatchGetProjects":
		projects = texts(input["names"])
	case "StopBuild", "RetryBuild":
		projects = texts([]any{input["id"]})
		projects[0] = project(projects[0])
	case "BatchGetBuilds":
		projects = texts(input["ids"])
		for i, build := range projects {
			projects[i] = project(build)
		}
	}
	prefix := "arn:aws:codebuild:" + region + ":" + account + ":project/"
	resources := make([]string, 0, len(projects))
	for _, project := range projects {
		project = strings.TrimPrefix(project, prefix)
		if !codeBuildProjectName.MatchString(project) {
			return nil
		}
		resources = append(resources, prefix+project)
	}
	return resources
}

var codeBuildProjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{1,149}$`)

// codePipelineResources follows the Service Authorization Reference: an approval
// belongs to its action, and every other operation to its pipeline.
func codePipelineResources(region, account, operation string, input map[string]any) []string {
	prefix := "arn:aws:codepipeline:" + region + ":" + account + ":"
	var names []any
	switch operation {
	case "ListPipelines":
		return []string{"*"}
	case "GetPipeline", "GetPipelineState", "DeletePipeline", "StartPipelineExecution":
		names = []any{input["name"]}
	case "GetPipelineExecution", "ListPipelineExecutions", "ListActionExecutions", "StopPipelineExecution":
		names = []any{input["pipelineName"]}
	case "PutApprovalResult":
		names = []any{input["pipelineName"], input["stageName"], input["actionName"]}
	case "ListTagsForResource", "UntagResource":
		arn, _ := input["resourceArn"].(string)
		name, ok := strings.CutPrefix(arn, prefix)
		if !ok {
			return nil
		}
		names = []any{name}
	default:
		// CreatePipeline, UpdatePipeline and TagResource also depend on the roles,
		// connections and tags that they state.
		return nil
	}
	parts := make([]string, len(names))
	for i, name := range names {
		text, _ := name.(string)
		if !codePipelineName.MatchString(text) {
			return nil
		}
		parts[i] = text
	}
	return []string{prefix + strings.Join(parts, "/")}
}

var codePipelineName = regexp.MustCompile(`^[A-Za-z0-9.@_-]{1,100}$`)

// roleInput reads the members of a JSON request. The owner may match a member
// without regard to case, or take the first of two equal ones. Such a request
// could name one resource here and another one there, so it has no meaning.
func roleInput(body []byte) (map[string]any, bool) {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	input, seen := map[string]any{}, map[string]bool{}
	for decoder.More() {
		name, err := decoder.Token()
		key, ok := name.(string)
		var value any
		if err != nil || !ok || decoder.Decode(&value) != nil || !memberName.MatchString(key) || seen[strings.ToLower(key)] {
			return nil, false
		}
		input[key], seen[strings.ToLower(key)] = value, true
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	_, err := decoder.Token()
	return input, errors.Is(err, io.EOF)
}

var memberName = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)

func callFailure(status int, code, message string) (int, map[string]string, []byte) {
	content, _ := json.Marshal(map[string]string{"__type": code, "message": message})
	return status, map[string]string{"Content-Type": cognitoMedia}, content
}

// call serves one request of a role for a service that Tenka owns.
func (c *roleCalls) call(ctx context.Context, region, service string, caller roleCaller, method, target string, body []byte) (int, map[string]string, []byte) {
	operation, ok := strings.CutPrefix(target, routeTargets[service])
	input, valid := roleInput(body)
	var resources []string
	if ok && valid && method == http.MethodPost {
		resources = ownedResources[service](region, caller.account, operation, input)
	}
	if len(resources) == 0 {
		return callFailure(http.StatusBadRequest, "UnknownOperationException", "TenkaCloud Simulator does not offer "+cmp.Or(operation, "this operation")+" with this input to roles of the AWS Emulator.")
	}
	slices.Sort(resources)
	refused, err := c.emulator.refusal(ctx, region, rolePrincipal{arn: caller.role, id: caller.id, session: caller.session}, service+":"+operation, slices.Compact(resources)...)
	if undecided := (roleRefusal{}); errors.As(err, &undecided) {
		return callFailure(http.StatusBadRequest, "AccessDeniedException", "TenkaCloud Simulator refuses this request: "+undecided.reason+".")
	}
	if err != nil {
		return callFailure(http.StatusInternalServerError, "InternalFailure", "TenkaCloud Simulator cannot check the policies of the role.")
	}
	if refused != "" {
		return callFailure(http.StatusBadRequest, "AccessDeniedException", "User: "+caller.arn()+" is not authorized to perform: "+service+":"+operation+" on resource: "+refused)
	}
	return c.owners[service].serve(catalog.WithRoleSession(ctx, caller.session), region, caller.role, service, target, body)
}

// caller finds the role of a session. IAM never uses an ID again, and call
// checks that the role still has this one.
func (c *roleCalls) caller(ctx context.Context, region, session string) (roleCaller, error) {
	parts := roleSessionID.FindStringSubmatch(session)
	if parts == nil {
		return roleCaller{}, errors.New("not a session of a role")
	}
	c.mu.Lock()
	known, ok := c.roles[parts[1]]
	c.mu.Unlock()
	if ok {
		known.session = parts[2]
		return known, nil
	}
	arn, err := c.emulator.roleWithID(ctx, region, parts[1])
	if err != nil {
		return roleCaller{}, err
	}
	found := roleCaller{account: strings.Split(arn, ":")[4], role: arn, id: parts[1]}
	c.mu.Lock()
	c.roles[parts[1]] = found
	c.mu.Unlock()
	found.session = parts[2]
	return found, nil
}

// roleWithID returns the ARN of the role that has this ID now.
func (e *localEmulator) roleWithID(ctx context.Context, region, id string) (string, error) {
	for marker := ""; ; {
		form := iamForm("ListRoles")
		if marker != "" {
			form.Set("Marker", marker)
		}
		data, status, err := e.query(ctx, region, "iam", form)
		var page struct {
			XMLName xml.Name `xml:"ListRolesResponse"`
			Roles   []struct {
				ID  string `xml:"RoleId"`
				ARN string `xml:"Arn"`
			} `xml:"ListRolesResult>Roles>member"`
			Marker string `xml:"ListRolesResult>Marker"`
		}
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &page) != nil {
			return "", errors.New("cannot list the roles of the AWS Emulator")
		}
		for _, role := range page.Roles {
			if role.ID == id && emulatorRoleARN.MatchString(role.ARN) {
				return role.ARN, nil
			}
		}
		if page.Marker == "" || page.Marker == marker {
			return "", errors.New("unknown role")
		}
		marker = page.Marker
	}
}

// answer serves a request that a client signed with the credentials of a role.
// ForwardEmulatorRole has checked its headers and that the session is live.
func (c *roleCalls) answer(w http.ResponseWriter, r *http.Request, s sdkSignature, grant roleGrant) {
	status, headers, content := c.authenticated(r, s, grant)
	w.Header().Set("X-Simulator-AWS-Backend", "tenka")
	w.Header().Set("Content-Type", cognitoMedia) // unless the service names another
	for name, value := range headers {
		w.Header().Set(name, value)
	}
	w.WriteHeader(status)
	_, _ = w.Write(content)
}

func (c *roleCalls) authenticated(r *http.Request, s sdkSignature, grant roleGrant) (int, map[string]string, []byte) {
	deny := func(code, message string) (int, map[string]string, []byte) {
		return callFailure(http.StatusForbidden, code, message)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, routedLimit(s.service)+1))
	if err != nil || int64(len(body)) > routedLimit(s.service) {
		return callFailure(http.StatusRequestEntityTooLarge, "RequestEntityTooLargeException", "The request has more than 1 MiB.")
	}
	if r.URL.Path != "/" || r.URL.RawQuery != "" || !strings.Contains(";"+s.headers+";", ";x-amz-target;") || !grant.verify(r, s, body, time.Now()) {
		return deny("InvalidSignatureException", "TenkaCloud Simulator cannot verify the signature of this request.")
	}
	if grant.limited {
		return deny("AccessDeniedException", "TenkaCloud Simulator cannot evaluate the policies, tags or MFA of this session. Assume the role without them.")
	}
	caller, err := c.caller(r.Context(), s.region, grant.session)
	if err != nil {
		return deny("AccessDeniedException", "TenkaCloud Simulator cannot find the role of this session.")
	}
	return c.call(r.Context(), s.region, s.service, caller, r.Method, r.Header.Get("X-Amz-Target"), body)
}
