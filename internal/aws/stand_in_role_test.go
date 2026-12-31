package aws

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const standInKey = "ASIASTANDIN1"

// standInStage is an emulator with the role of a deployment. Its policy lets it
// create and change log groups of its own team only.
type standInStage struct {
	*fakeEmulator
	routes   *ServiceRoutes
	template map[string]string // of the stack ("") and of its change sets
	made     map[string]url.Values
	given    map[string]map[string]string // role to its policies
	gone     []string
	found    bool // whether the stack exists
	tags     string
	values   string                        // the parameters of the stack
	sent     url.Values                    // the last change of the stack
	settled  []string                      // the actions that the last role got without a condition
	created  func()                        // runs when a role is made, so after Tenka has read the stack
	changed  string                        // when the stack changed last
	owner    string                        // the stack of the change set, if it is another one
	needs    map[string][]neededPermission // what an operation needs, apart from what the policies of the stage allow
	allowed  map[neededPermission]bool     // what the last role got without a condition
	bodies   []string                      // of the operations in needs
}

const stageStack = "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1"

const (
	stageTemplate  = `{"Parameters":{"Team":{"Type":"String"}},"Resources":{"Journal":{"Type":"AWS::Logs::LogGroup","Properties":{"Tags":[{"Key":"team","Value":{"Ref":"Team"}}]}}}}`
	stagePolicy    = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"logs:*","Resource":"arn:aws:logs:*","Condition":{"StringEquals":{"aws:RequestTag/team":"${aws:PrincipalTag/team}"}}},{"Effect":"Allow","Action":"logs:Delete*","Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/team":"books"}}}]}`
	stageManaged   = "arn:aws:iam::000000000000:policy/deploy"
	stageBoundary  = "arn:aws:iam::000000000000:policy/limits"
	stageSession   = "AROAREPORTS00001:nightly"
	callerSession  = "arn:aws:sts::000000000000:assumed-role/reports/nightly"
	stageParameter = "<Parameters><member><ParameterKey>Team</ParameterKey><ParameterValue>books</ParameterValue></member></Parameters>"
)

func newStandInStage(t *testing.T) *standInStage {
	t.Helper()
	return stageWithConditions(t, true)
}

func stageWithConditions(t *testing.T, enabled bool) *standInStage {
	t.Helper()
	s := &standInStage{fakeEmulator: newFakeEmulator(t), template: map[string]string{}, made: map[string]url.Values{}, given: map[string]map[string]string{}, values: stageParameter}
	s.state = "CREATE_COMPLETE"
	s.secrets["ASIACALLER01"], s.secrets[standInKey] = rolesSecret, "stand-in-secret"
	s.policies[stageManaged], s.policies[stageBoundary] = `{"Statement":[]}`, `{"Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`
	s.roles["reports"] = fakeRole{arn: reportsRole, id: "AROAREPORTS00001", inline: stagePolicy, attached: []string{stageManaged}, boundary: stageBoundary, tags: map[string]string{"team": "books"}}
	s.more = s.serve
	s.routes = &ServiceRoutes{external: map[string]bool{"cloudformation": true, "sts": true}, browser: true, roles: &emulatorRoleGrants{}, conditions: enabled,
		emulator: &localEmulator{host: s.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: s.server.Client().Transport.(*http.Transport).Clone()}}
	if err := s.routes.ConfigureProvisioning(nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.routes.Close)
	if enabled {
		s.routes.standIns.pause, s.routes.standIns.grace = time.Millisecond, 20*time.Millisecond
	}
	if !s.routes.roles.remember(nil, issuedSession("ASIACALLER01", stageSession, time.Now().Add(time.Hour)), false, time.Now()) {
		t.Fatal("grant refused")
	}
	return s
}

// serve answers what the emulator does with roles and stacks.
func (s *standInStage) serve(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
	name := form.Get("RoleName")
	switch operation {
	case "CreateRole":
		s.made[name], s.given[name] = form, map[string]string{}
		if s.created != nil {
			s.created()
		}
	case "PutRolePolicy":
		s.given[name][form.Get("PolicyName")] = form.Get("PolicyDocument")
		if form.Get("PolicyName") == name {
			var policy struct {
				Statement []struct {
					Action   []string
					Resource json.RawMessage
				}
			}
			if err := json.Unmarshal([]byte(form.Get("PolicyDocument")), &policy); err != nil {
				s.t.Error(err)
			}
			s.settled, s.allowed = nil, map[neededPermission]bool{}
			for _, statement := range policy.Statement {
				s.settled = append(s.settled, statement.Action...)
				var resource string
				_ = json.Unmarshal(statement.Resource, &resource)
				for _, action := range statement.Action {
					s.allowed[neededPermission{action, resource}] = true
				}
			}
		}
	case "AttachRolePolicy":
		s.given[name][form.Get("PolicyArn")] = ""
	case "DeleteRolePolicy", "DetachRolePolicy":
		delete(s.given[name], form.Get("PolicyName")+form.Get("PolicyArn"))
	case "DeleteRole":
		if len(s.given[name]) != 0 {
			s.t.Errorf("deleted the role with %v", s.given[name])
		}
		delete(s.given, name)
		s.gone = append(s.gone, name)
	case "ListRolePolicies", "ListAttachedRolePolicies":
		if name == "reports" {
			return false
		}
		if s.given[name] == nil {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<ErrorResponse><Error><Code>NoSuchEntity</Code></Error></ErrorResponse>")
			return true
		}
		names := ""
		for policy := range s.given[name] {
			if strings.HasPrefix(policy, "arn:") == (operation == "ListRolePolicies") {
				continue
			} else if operation == "ListRolePolicies" {
				names += "<member>" + policy + "</member>"
			} else {
				names += "<member><PolicyArn>" + policy + "</PolicyArn></member>"
			}
		}
		fmt.Fprintf(w, "<%sResponse><%[1]sResult><PolicyNames>%[2]s</PolicyNames><AttachedPolicies>%[2]s</AttachedPolicies><IsTruncated>false</IsTruncated></%[1]sResult></%[1]sResponse>", operation, names)
	case "GetRolePolicy":
		if name == "reports" {
			return false
		}
		fmt.Fprintf(w, "<GetRolePolicyResponse><GetRolePolicyResult><RoleName>%s</RoleName><PolicyName>%s</PolicyName><PolicyDocument>%s</PolicyDocument></GetRolePolicyResult></GetRolePolicyResponse>",
			name, form.Get("PolicyName"), url.PathEscape(s.given[name][form.Get("PolicyName")]))
	case "ListRoles":
		if form.Get("PathPrefix") != standInPath {
			return false
		}
		fmt.Fprint(w, "<ListRolesResponse><ListRolesResult><Roles>")
		for name, role := range s.made {
			if s.given[name] != nil && (name == "first") == (form.Get("Marker") == "") {
				fmt.Fprintf(w, "<member><RoleName>%s</RoleName><Description>%s</Description></member>", name, role.Get("Description"))
			}
		}
		fmt.Fprint(w, "</Roles>")
		if s.given["first"] != nil && form.Get("Marker") == "" {
			fmt.Fprint(w, "<Marker>2</Marker>")
		}
		fmt.Fprint(w, "</ListRolesResult></ListRolesResponse>")
	case "AssumeRole":
		fmt.Fprintf(w, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>stand-in-secret</SecretAccessKey><SessionToken>stand-in-token</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
			standInKey, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		s.made["session"] = form
	case "SimulateCustomPolicy":
		s.simulate(w, form)
	case "DescribeStacks":
		if !s.found {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id %s does not exist</Message></Error></ErrorResponse>", form.Get("StackName"))
			return true
		}
		fmt.Fprintf(w, "<R><DescribeStacksResult><Stacks><member><StackId>%s</StackId><StackStatus>%s</StackStatus><LastUpdatedTime>%s</LastUpdatedTime><RoleARN>%s</RoleARN>%s<Tags>%s</Tags></member></Stacks></DescribeStacksResult></R>", stageStack, s.state, s.changed, s.serviceRole, s.values, s.tags)
	case "DescribeChangeSet":
		if change := form.Get("ChangeSetName"); change == "gone" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ChangeSetNotFound</Code><Message>ChangeSet [%s] does not exist</Message></Error></ErrorResponse>", change)
			return true
		}
		fmt.Fprintf(w, "<R><DescribeChangeSetResult><ChangeSetId>c-id</ChangeSetId><StackId>%s%s</StackId>%s<Tags>%s</Tags></DescribeChangeSetResult></R>", stageStack, s.owner, s.values, s.tags)
	case "GetTemplate":
		change := form.Get("ChangeSetName")
		if change == "c" {
			change = "c-id"
		}
		if s.template[change] == "" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id %s does not exist</Message></Error></ErrorResponse>", form.Get("StackName"))
			return true
		}
		fmt.Fprintf(w, "<R><GetTemplateResult><TemplateBody>%s</TemplateBody></GetTemplateResult></R>", xmlText(s.template[change]))
	case "CreateStack", "UpdateStack", "DeleteStack", "ExecuteChangeSet", "RollbackStack", "ContinueUpdateRollback":
		if key := r.Header.Get("X-Amz-Security-Token"); strings.Contains(r.Header.Get("Authorization"), standInKey) != (key == "stand-in-token") {
			s.t.Errorf("the token %q does not belong to the signature", key)
		}
		fmt.Fprint(w, "<R/>")
		s.sent = form
	default:
		needs, asked := s.needs[operation]
		if !asked {
			return false
		}
		s.bodies = append(s.bodies, string(body))
		sender := callerSession
		if strings.Contains(r.Header.Get("Authorization"), standInKey) {
			sender = strings.Replace(strings.Replace(s.made["session"].Get("RoleArn"), ":iam:", ":sts:", 1), ":role"+standInPath, ":assumed-role/", 1) + "/nightly"
		}
		for _, need := range needs {
			if !strings.Contains(r.Header.Get("Authorization"), standInKey) || !s.allowed[need] {
				w.WriteHeader(http.StatusBadRequest)
				place := " on resource: " + need.resource
				if need.action == "cloudwatch:PutMetricData" {
					place = "" // The AWS Emulator names no resource for an action that has none.
				}
				fmt.Fprintf(w, `{"__type":"com.amazonaws.any#AccessDeniedException","message":"User: `+sender+` is not authorized to perform: %s%s because no identity-based policy allows the %[1]s action"}`, need.action, place)
				return true
			}
		}
		fmt.Fprint(w, `{"done":true}`)
	}
	if operation == "CreateRole" || strings.HasSuffix(operation, "Policy") && !strings.HasPrefix(operation, "Get") && !strings.HasPrefix(operation, "Simulate") {
		fmt.Fprint(w, "<R/>")
	}
	return true
}

func (s *standInStage) simulate(w http.ResponseWriter, form url.Values) {
	entries := map[string]contextEntry{}
	for i := 1; form.Has(fmt.Sprintf("ContextEntries.member.%d.ContextKeyName", i)); i++ {
		entry := fmt.Sprintf("ContextEntries.member.%d.", i)
		one := contextEntry{kind: form.Get(entry + "ContextKeyType")}
		for j := 1; form.Has(entry + "ContextKeyValues.member." + strconv.Itoa(j)); j++ {
			one.values = append(one.values, form.Get(entry+"ContextKeyValues.member."+strconv.Itoa(j)))
		}
		entries[form.Get(entry+"ContextKeyName")] = one
	}
	document := form.Get("PolicyInputList.member.1")
	for key, entry := range entries {
		document = regexp.MustCompile(`(?i)\$\{`+regexp.QuoteMeta(key)+`\}`).ReplaceAllLiteralString(document, entry.values[0])
	}
	var policy struct {
		Statement []struct {
			Action                string
			Resource, NotResource core.StringList
			Condition             json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(document), &policy); err != nil {
		s.t.Error(err)
	}
	fmt.Fprint(w, "<SimulateCustomPolicyResponse><SimulateCustomPolicyResult><EvaluationResults>")
	for i, statement := range policy.Statement {
		if statement.Condition == nil {
			statement.Condition = json.RawMessage(`{}`)
		}
		holds, err := judgeConditions(entries, []json.RawMessage{statement.Condition})
		if err != nil || form.Get("ActionNames.member."+strconv.Itoa(i+1)) != statement.Action {
			s.t.Error(statement, err)
			continue
		}
		if resource := form.Get("ResourceArns.member.1"); resource != "" {
			holds[0] = holds[0] && (resource == "*" || !strings.HasSuffix(statement.Action, ":ListStacks")) && (namesAction(statement.Resource, resource) || statement.NotResource != nil && !namesAction(statement.NotResource, resource))
		}
		fmt.Fprintf(w, "<member><EvalActionName>%s</EvalActionName><EvalDecision>%s</EvalDecision></member>", statement.Action, map[bool]string{true: "allowed", false: "implicitDeny"}[holds[0]])
	}
	fmt.Fprint(w, "</EvaluationResults></SimulateCustomPolicyResult></SimulateCustomPolicyResponse>")
}

// send sends a request as the role.
func (s *standInStage) send(form url.Values) *httptest.ResponseRecorder {
	s.t.Helper()
	w := httptest.NewRecorder()
	if !s.routes.ForwardEmulatorRole(w, roleRequest(s.t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "cloudformation", "", form.Encode(), time.Now())) {
		s.t.Fatal("the role request was not delegated")
	}
	return w
}

// role returns the only role that was made, with its request.
func (s *standInStage) role() (string, url.Values) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, form := range s.made {
		if name != "session" {
			return name, form
		}
	}
	s.t.Fatal("no role was made")
	return "", nil
}

func (s *standInStage) settle() {
	s.t.Helper()
	for range 2000 {
		s.mu.Lock()
		left := len(s.given)
		s.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	s.t.Fatal("the role stays")
}

func stageRequest(action string, more ...string) url.Values {
	form := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {"s"}}
	for i := 0; i < len(more); i += 2 {
		form.Set(more[i], more[i+1])
	}
	return form
}

var teamParameter = []string{"TemplateBody", stageTemplate, "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.ParameterValue", "books"}

func TestARoleWithConditionsCreatesAStackThroughAnotherRole(t *testing.T) {
	s := newStandInStage(t)
	if w := s.send(stageRequest("CreateStack", teamParameter...)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if s.called(standInKey+" CreateStack") != 1 || s.called("CreateStack") != 1 {
		t.Errorf("calls: %v", s.calls)
	}
	name, form := s.role()
	for field, want := range map[string]string{
		"Path": "/tenka/stand-in/", "MaxSessionDuration": "43200", "PermissionsBoundary": stageBoundary, "Tags.member.1.Key": "team", "Tags.member.1.Value": "books",
		"Description":              "TenkaCloud Simulator uses this role until this stack is at rest: us-east-1 s",
		"AssumeRolePolicyDocument": `{"Statement":{"Action":"sts:AssumeRole","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:user/emulator"}},"Version":"2012-10-17"}`,
	} {
		if form.Get(field) != want {
			t.Errorf("%s: %q", field, form.Get(field))
		}
	}
	if session := s.made["session"]; session.Get("RoleArn") != "arn:aws:iam::000000000000:role/tenka/stand-in/"+name || session.Get("RoleSessionName") != "nightly" || session.Get("DurationSeconds") != "43200" {
		t.Errorf("session %v", session)
	}
	s.settle()
	if !slices.Equal(s.gone, []string{name}) {
		t.Errorf("deleted %v", s.gone)
	}
}

func TestTheOtherRoleHasThePoliciesOfTheCaller(t *testing.T) {
	s := newStandInStage(t)
	var given map[string]string
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "CreateStack" {
			for _, policies := range s.given {
				given = map[string]string{}
				for name, document := range policies {
					given[name] = document
				}
			}
		}
		return serve(w, r, operation, form, body)
	}
	s.send(stageRequest("CreateStack", teamParameter...))
	name, _ := s.role()
	const settled = `{"Statement":[{"Action":["logs:CreateLogGroup","logs:TagLogGroup","logs:TagResource"],"Effect":"Allow","Resource":"arn:aws:logs:*"},{"Action":["logs:DeleteDataProtectionPolicy","logs:DeleteLogGroup","logs:DeleteRetentionPolicy"],"Effect":"Allow","Resource":"*"}],"Version":"2012-10-17"}`
	if len(given) != 3 || given["keys"] != stagePolicy || given[name] != settled {
		t.Errorf("policies: %v", given)
	}
	if _, attached := given[stageManaged]; !attached {
		t.Error("the managed policy is missing")
	}
}

func TestTheOtherRoleStaysWhileItsStackChanges(t *testing.T) {
	s := newStandInStage(t)
	s.routes.standIns.grace = 0
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "CreateStack" {
			s.found, s.state = true, "CREATE_IN_PROGRESS"
		}
		return serve(w, r, operation, form, body)
	}
	s.send(stageRequest("CreateStack", teamParameter...))
	looks := s.called("DescribeStacks")
	for s.called("DescribeStacks") < looks+5 {
		time.Sleep(time.Millisecond)
	}
	if len(s.changes()) == 0 || s.called("DeleteRole") != 0 {
		t.Fatal("the role is gone while the stack changes")
	}
	if key, _ := s.routes.roles.withKey(standInKey, time.Now()); key.session != stageSession {
		t.Errorf("the session of the other role stands for %q", key.session)
	}
	s.set(func() { s.state = "CREATE_COMPLETE" })
	s.settle()
	if key, _ := s.routes.roles.withKey(standInKey, time.Now()); key.session != "" {
		t.Error("the session outlives its role")
	}
}

func TestEachStackChangeKnowsItsResources(t *testing.T) {
	const pool = `{"Resources":{"Readers":{"Type":"AWS::Cognito::UserPool"}}}`
	const refused = "refused before the first request"
	const (
		removal = "logs:DeleteDataProtectionPolicy logs:DeleteLogGroup logs:DeleteRetentionPolicy"
		both    = "logs:CreateLogGroup logs:TagLogGroup logs:TagResource " + removal
	)
	for name, test := range map[string]struct {
		request        url.Values
		present, state string
		change         func(*standInStage)
		want           string // the settled actions; without any, the caller's own role signs
	}{
		"creation":                          {stageRequest("CreateStack", teamParameter...), "", "", nil, both},
		"creation for another team":         {stageRequest("CreateStack", append(slices.Clone(teamParameter), "Parameters.member.1.ParameterValue", "films")...), "", "", nil, ""},
		"creation from an object":           {stageRequest("CreateStack", "TemplateURL", "https://s3.us-east-1.amazonaws.com/templates/t.json", "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.ParameterValue", "books"), "", "", func(s *standInStage) { s.objects["/templates/t.json"] = stageTemplate }, both},
		"tags of the stack":                 {stageRequest("CreateStack", "TemplateBody", `{"Resources":{"Journal":{"Type":"AWS::Logs::LogGroup"}}}`, "Tags.member.1.Key", "team", "Tags.member.1.Value", "books"), "", "", nil, both},
		"update with a kept parameter":      {stageRequest("UpdateStack", "TemplateBody", stageTemplate, "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.UsePreviousValue", "true"), pool, "CREATE_COMPLETE", nil, both},
		"update with the same template":     {stageRequest("UpdateStack", "UsePreviousTemplate", "true", "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.UsePreviousValue", "true"), stageTemplate, "CREATE_COMPLETE", nil, both},
		"update that keeps the tags":        {stageRequest("UpdateStack", "TemplateBody", `{"Resources":{"Journal":{"Type":"AWS::Logs::LogGroup"}}}`), pool, "CREATE_COMPLETE", func(s *standInStage) { s.tags = "<member><Key>team</Key><Value>books</Value></member>" }, both},
		"deletion":                          {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", nil, removal},
		"deletion of a stack without one":   {stageRequest("DeleteStack"), "", "", nil, ""},
		"a change set":                      {stageRequest("ExecuteChangeSet", "ChangeSetName", "c"), "", "REVIEW_IN_PROGRESS", nil, both},
		"a change set by its ID":            {url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {"c"}}, "", "REVIEW_IN_PROGRESS", nil, both},
		"a stack with a service role":       {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) { s.serviceRole = "arn:aws:iam::000000000000:role/r" }, ""},
		"a request with a service role":     {stageRequest("DeleteStack", "RoleARN", "arn:aws:iam::000000000000:role/r"), stageTemplate, "CREATE_COMPLETE", nil, ""},
		"a hidden parameter":                {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) { s.values = strings.ReplaceAll(s.values, "books", "****") }, ""},
		"a creation of a stack that exists": {stageRequest("CreateStack", teamParameter...), stageTemplate, "CREATE_COMPLETE", nil, ""},
		"another operation":                 {stageRequest("DescribeStackEvents"), stageTemplate, "CREATE_COMPLETE", nil, ""},
		"a template that is none":           {stageRequest("CreateStack", "TemplateBody", "["), "", "", nil, ""},
		"a policy about its own role": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageManaged] = `{"Statement":{"Effect":"Allow","Action":"s3:*","Resource":"*","Condition":{"StringLike":{"aws:PrincipalArn":"x"}}}}`
		}, ""},
		"a policy about the age of a session": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageManaged] = `{"Statement":{"Effect":"Deny","Action":"cloudformation:*","Resource":"*","Condition":{"DateLessThan":{"aws:TokenIssueTime":"2026-12-23T00:00:00Z"}}}}`
		}, ""},
		"a policy about the place of the template": {stageRequest("CreateStack", "TemplateURL", "https://s3.us-east-1.amazonaws.com/drafts/t.json", "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.ParameterValue", "books"), "", "", func(s *standInStage) {
			s.objects["/drafts/t.json"] = stageTemplate
			s.policies[stageManaged] = `{"Statement":{"Effect":"Deny","Action":"cloudformation:CreateStack","Resource":"*","Condition":{"StringLike":{"cloudformation:TemplateUrl":"https://s3.us-east-1.amazonaws.com/drafts/*"}}}}`
		}, ""},
		"a policy about the name of the change set": {stageRequest("ExecuteChangeSet", "ChangeSetName", "c"), "", "REVIEW_IN_PROGRESS", func(s *standInStage) {
			s.policies[stageManaged] = `{"Statement":{"Effect":"Deny","Action":"cloudformation:ExecuteChangeSet","Resource":"*","Condition":{"StringEquals":{"cloudformation:ChangeSetName":"c"}}}}`
		}, ""},
		"a policy about a tag of the role that only AWS sets": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageManaged] = `{"Statement":{"Effect":"Deny","Action":"s3:*","Resource":"*","Condition":{"StringEquals":{"aws:PrincipalTag/aws:cloudformation:stack-name":"roles"}}}}`
		}, ""},
		"a change set that does not exist":           {stageRequest("ExecuteChangeSet", "ChangeSetName", "gone"), stageTemplate, "CREATE_COMPLETE", nil, ""},
		"the ID of a change set that does not exist": {url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {"gone"}}, stageTemplate, "CREATE_COMPLETE", nil, ""},
		"a stack after a rollback":                   {stageRequest("DeleteStack"), stageTemplate, "UPDATE_ROLLBACK_COMPLETE", nil, removal},
		"a stack after a failed rollback":            {stageRequest("DeleteStack"), stageTemplate, "UPDATE_ROLLBACK_FAILED", nil, ""},
		"a stack that still changes":                 {stageRequest("DeleteStack"), stageTemplate, "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", nil, ""},
		"a rollback":                                 {stageRequest("RollbackStack"), stageTemplate, "CREATE_COMPLETE", nil, ""},
		"the end of a rollback":                      {stageRequest("ContinueUpdateRollback"), stageTemplate, "UPDATE_ROLLBACK_FAILED", nil, ""},
		"a boundary about its own role": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageBoundary] = `{"Statement":{"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::${aws:userid}"}}`
		}, ""},
		"a boundary that refuses": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageBoundary] = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},{"Effect":"Deny","Action":"logs:DeleteLogStream","Resource":"*","Condition":{"Null":{"aws:ResourceTag/team":"false"}}}]}`
		}, removal + " logs:DeleteLogStream"},
		"a boundary that can refuse": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			s.policies[stageBoundary] = `{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},{"Effect":"Deny","Action":"logs:DeleteLogStream","Resource":"*","Condition":{"Null":{"aws:SourceIp":"false"}}}]}`
		}, ""},
		"two values of a field": {url.Values{"Action": {"DeleteStack"}, "StackName": {"s", "other"}}, stageTemplate, "CREATE_COMPLETE", nil, refused},
		"two templates":         {stageRequest("CreateStack", append(slices.Clone(teamParameter), "TemplateURL", "https://s3.us-east-1.amazonaws.com/templates/t.json")...), "", "", func(s *standInStage) { s.objects["/templates/t.json"] = stageTemplate }, refused},
		"a large template from an object": {stageRequest("CreateStack", "TemplateURL", "https://s3.us-east-1.amazonaws.com/templates/t.json", "Parameters.member.1.ParameterKey", "Team", "Parameters.member.1.ParameterValue", "books"), "", "", func(s *standInStage) {
			s.objects["/templates/t.json"] = strings.Repeat(" ", 51_201-len(stageTemplate)) + stageTemplate
		}, ""},
		"a boundary with the condition": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			role := s.roles["reports"]
			role.inline, s.policies[stageBoundary] = `{"Statement":[]}`, stagePolicy
			s.roles["reports"] = role
		}, ""},
		"a policy without conditions": {stageRequest("DeleteStack"), stageTemplate, "CREATE_COMPLETE", func(s *standInStage) {
			role := s.roles["reports"]
			role.inline = `{"Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`
			s.roles["reports"] = role
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandInStage(t)
			s.template[""], s.template["c-id"], s.found, s.state = test.present, stageTemplate, test.state != "", test.state
			if test.change != nil {
				test.change(s)
			}
			s.send(test.request)
			s.set(func() {
				if got := strings.Join(s.settled, " "); got != strings.TrimPrefix(test.want, refused) {
					t.Errorf("got %q, want %q", got, test.want)
				}
			})
			key := standInKey
			switch test.want {
			case "":
				key = "ASIACALLER01"
				if s.sent != nil && s.sent.Encode() != test.request.Encode() {
					t.Errorf("the emulator got %v", s.sent)
				}
			case refused:
				if len(s.calls) != 0 {
					t.Errorf("a refused request reached the emulator: %v", s.calls)
				}
				return
			}
			if s.called(key+" "+test.request.Get("Action")) != 1 {
				t.Errorf("%s did not sign: %v", key, s.calls)
			}
			s.settle()
		})
	}
}

func TestAChangeWithoutItsRoleDoesNotStart(t *testing.T) {
	for operation, left := range map[string]int{"ListRoles": 0, "GetRole": 0, "ListRolePolicies": 0, "SimulateCustomPolicy": 0, "GetCallerIdentity": 0, "CreateRole": 0, "PutRolePolicy": 1, "AttachRolePolicy": 1, "AssumeRole": 1} {
		t.Run(operation, func(t *testing.T) {
			s := newStandInStage(t)
			s.failing[operation] = 1
			w := s.send(stageRequest("CreateStack", teamParameter...))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "InternalFailure") || s.called("CreateStack") != 0 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			s.settle()
			if s.called("DeleteRole") < left {
				t.Error("the role stays")
			}
		})
	}
}

func TestARefusedChangeNeedsNoRole(t *testing.T) {
	s := newStandInStage(t)
	s.routes.standIns.grace = time.Hour
	s.status["CreateStack"] = http.StatusBadRequest
	if w := s.send(stageRequest("CreateStack", teamParameter...)); w.Code != http.StatusBadRequest {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s.settle()
	if key, _ := s.routes.roles.withKey(standInKey, time.Now()); key.session != "" {
		t.Error("the session outlives its role")
	}
}

func TestARoleIsRemovedAfterAFailure(t *testing.T) {
	s := newStandInStage(t)
	s.routes.standIns.grace = 0
	s.failing["DeleteRole"], s.failing["DetachRolePolicy"] = 2, 1
	s.send(stageRequest("CreateStack", teamParameter...))
	s.settle()
}

func TestASimulatorRemovesTheRolesOfAnEarlierOne(t *testing.T) {
	s := newStandInStage(t)
	s.set(func() {
		s.failing["ListRoles"] = 2
		for name, description := range map[string]string{"first": standInPurpose + "us-east-1 s", "second": standInPurpose + "eu-west-1 other", "foreign": "Someone else's"} {
			s.made[name], s.given[name] = url.Values{"Description": {description}}, map[string]string{"p": "{}"}
		}
	})
	s.routes.standIns.work(s.routes.standIns.resume)
	for s.called("DeleteRole") < 2 {
		time.Sleep(time.Millisecond)
	}
	s.routes.Close()
	slices.Sort(s.gone)
	if !slices.Equal(s.gone, []string{"first", "second"}) {
		t.Errorf("deleted %v", s.gone)
	}
}

// The search for old roles can start long after the first request.
func TestASimulatorKeepsTheRolesOfItsOwnRequests(t *testing.T) {
	s := newStandInStage(t)
	s.routes.standIns.grace = time.Hour
	s.send(stageRequest("CreateStack", teamParameter...))
	own, _ := s.role()
	once := s.routes.standIns.prefix + "once"
	s.set(func() {
		for _, name := range []string{"first", once} {
			s.made[name], s.given[name] = url.Values{"Description": {standInOnce}}, map[string]string{"p": "{}"}
		}
	})
	s.routes.standIns.resume()
	for s.called("DeleteRole") == 0 {
		time.Sleep(time.Millisecond)
	}
	s.routes.Close()
	if !slices.Equal(s.gone, []string{"first"}) || s.given[own] == nil || s.given[once] == nil {
		t.Errorf("deleted %v and kept %v", s.gone, slices.Collect(maps.Keys(s.given)))
	}
	if other := newStandIns(s.routes.emulator, s.routes.roles); strings.HasPrefix(own, other.prefix) || len(own) > 64 {
		t.Errorf("another simulator takes %s for its own", own)
	}
}

func TestASimulatorWithoutTheFeatureRemovesOldRoles(t *testing.T) {
	s := newStandInStage(t)
	s.set(func() {
		s.made["first"], s.given["first"] = url.Values{"Description": {standInOnce}}, map[string]string{"p": "{}"}
	})
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true, "sts": true}, roles: &emulatorRoleGrants{}, emulator: s.routes.emulator}
	if err := routes.ConfigureProvisioning(nil, nil); err != nil {
		t.Fatal(err)
	}
	routes.ServeOwned(http.NotFoundHandler(), "secret")
	s.settle()
	routes.Close()
	if !slices.Equal(s.gone, []string{"first"}) || routes.standIns != nil {
		t.Errorf("deleted %v", s.gone)
	}
	routes.oldStandIns.work(func() { t.Error("a stopped simulator started to work") })

	without := &ServiceRoutes{external: map[string]bool{"sts": true}, emulator: s.routes.emulator}
	without.ServeOwned(http.NotFoundHandler(), "secret")
	without.Close()
	if without.oldStandIns != nil {
		t.Error("looked for roles without the stacks of the AWS Emulator")
	}
}

func TestAStoppedSimulatorLeavesTheRoleOfARunningChange(t *testing.T) {
	s := newStandInStage(t)
	s.found, s.template[""] = true, stageTemplate
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "DeleteStack" {
			s.state = "DELETE_IN_PROGRESS"
		}
		return serve(w, r, operation, form, body)
	}
	s.send(stageRequest("DeleteStack"))
	s.routes.Close()
	if s.called("CreateRole") != 1 || s.called("DeleteRole") != 0 {
		t.Errorf("the stack lost its role: %v", s.calls)
	}
	s.routes.standIns.work(func() { t.Error("a stopped simulator started to work") })
}

func TestConditionsNeedTheIssuerAndTheStacksOfOneEmulator(t *testing.T) {
	const feature = "iam.policy-conditions=tenka"
	base := []string{"sts=aws-emulator", "iam=aws-emulator", "sts.assumed-roles=aws-emulator", "cloudformation=aws-emulator"}
	for name, test := range map[string]struct {
		flags  []string
		reason string
	}{
		"another owner":           {append(slices.Clone(base), "iam.policy-conditions=aws-emulator"), "expected one iam.policy-conditions=tenka route"},
		"two routes":              {append(slices.Clone(base), feature, feature), "expected one iam.policy-conditions=tenka route"},
		"no assumed roles":        {[]string{"sts=aws-emulator", "iam=aws-emulator", "cloudformation=aws-emulator", feature}, "requires sts.assumed-roles and CloudFormation"},
		"stacks of the simulator": {append(slices.Clone(base[:3]), feature), "requires sts.assumed-roles and CloudFormation"},
	} {
		if _, err := NewServiceRoutes(test.flags, ""); err == nil || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, evaluated := range []bool{true, false} {
		routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, roles: &emulatorRoleGrants{}, conditions: evaluated, emulator: &localEmulator{transport: &http.Transport{}}}
		if err := routes.ConfigureProvisioning(nil, nil); err != nil || (routes.standIns != nil) != evaluated {
			t.Error(evaluated, err)
		}
		routes.Close()
	}
}

// What Tenka has read must be what the emulator uses.
func TestAStackChangesOnlyAsItWasEvaluated(t *testing.T) {
	s := newStandInStage(t)
	const location = "https://s3.us-east-1.amazonaws.com/templates/t.json"
	source := strings.Repeat(" ", 51_200-len(stageTemplate)) + stageTemplate
	s.objects["/templates/t.json"], s.template["c-id"] = source, stageTemplate
	request := stageRequest("CreateStack", append(slices.Clone(teamParameter), "TemplateURL", location)...)
	request.Del("TemplateBody")
	s.send(request)
	if s.sent.Get("TemplateBody") != source || s.sent.Has("TemplateURL") || s.sent.Get("Parameters.member.1.ParameterValue") != "books" || s.called(standInKey+" CreateStack") != 1 {
		t.Errorf("sent %v", s.sent)
	}
	// The simulator still asks for the stack of the request before.
	s.set(func() { s.found, s.state, s.template[""] = true, "REVIEW_IN_PROGRESS", stageTemplate })
	s.send(stageRequest("ExecuteChangeSet", "ChangeSetName", "c"))
	if s.sent.Get("ChangeSetName") != "c-id" || s.sent.Get("StackName") != stageStack {
		t.Errorf("sent %v", s.sent)
	}
	s.set(func() { s.state = "CREATE_COMPLETE" })
	s.send(stageRequest("DeleteStack"))
	if s.sent.Get("StackName") != stageStack || s.called(standInKey+" DeleteStack") != 1 {
		t.Errorf("sent %v", s.sent)
	}
	s.settle()
}

func TestAStackThatChangesDuringTheEvaluationNeedsANewRequest(t *testing.T) {
	for name, change := range map[string]func(*standInStage){
		"an update":            func(s *standInStage) { s.changed = "2026-12-22T20:14:33Z" },
		"a change that starts": func(s *standInStage) { s.state = "UPDATE_IN_PROGRESS" },
		"a deletion":           func(s *standInStage) { s.found = false },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandInStage(t)
			s.found, s.template[""] = true, stageTemplate
			s.created = func() { change(s) }
			if w := s.send(stageRequest("DeleteStack")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "InternalFailure") || s.called("DeleteStack") != 0 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			s.settle()
			if len(s.gone) != 1 {
				t.Errorf("deleted %v", s.gone)
			}
		})
	}
}

func TestAChangeSetOfAnotherStackIsNotExecuted(t *testing.T) {
	s := newStandInStage(t)
	s.found, s.state, s.template["c-id"], s.owner = true, "REVIEW_IN_PROGRESS", stageTemplate, "2"
	if w := s.send(stageRequest("ExecuteChangeSet", "ChangeSetName", "c")); w.Code != http.StatusBadRequest || s.called("ExecuteChangeSet") != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestOnlyRequestsThatEveryReaderUnderstandsTheSameAreEvaluated(t *testing.T) {
	const first, second = "Parameters.member.1.", "Tags.member.1."
	for name, test := range map[string]struct {
		clear bool
		more  []string
	}{
		"a parameter and a tag":              {true, []string{first + "ParameterKey", "Team", first + "ParameterValue", "books", second + "Key", "Team", second + "Value", "books"}},
		"no parameters and no tags":          {true, []string{"Parameters", "", "Tags", ""}},
		"parameters that differ in case":     {true, []string{first + "ParameterKey", "Team", first + "ParameterValue", "a", "Parameters.member.2.ParameterKey", "team", "Parameters.member.2.ParameterValue", "b"}},
		"a kept parameter":                   {true, []string{first + "ParameterKey", "Team", first + "UsePreviousValue", "true"}},
		"a parameter that is not kept":       {true, []string{first + "ParameterKey", "Team", first + "UsePreviousValue", "false", first + "ParameterValue", "books"}},
		"a template that is not the old one": {true, []string{"TemplateBody", "{}", "UsePreviousTemplate", "false"}},
		"the old template":                   {true, []string{"UsePreviousTemplate", "true"}},
		"a parameter that is given twice":    {false, []string{first + "ParameterKey", "Team", first + "ParameterValue", "a", "Parameters.member.2.ParameterKey", "Team", "Parameters.member.2.ParameterValue", "b"}},
		"a tag that is given twice":          {false, []string{second + "Key", "Team", second + "Value", "a", "Tags.member.2.Key", "Team", "Tags.member.2.Value", "b"}},
		"tags that differ in case":           {false, []string{second + "Key", "Team", second + "Value", "a", "Tags.member.2.Key", "team", "Tags.member.2.Value", "b"}},
		"a kept parameter with a value":      {false, []string{first + "ParameterKey", "Team", first + "UsePreviousValue", "true", first + "ParameterValue", "books"}},
		"another word for true":              {false, []string{first + "ParameterKey", "Team", first + "UsePreviousValue", "True", first + "ParameterValue", "a"}},
		"another number":                     {false, []string{"Tags.member.01.Key", "Team", "Tags.member.01.Value", "a"}},
		"another list":                       {false, []string{"Tags.1.Key", "Team", "Tags.1.Value", "a"}},
		"a list in small letters":            {false, []string{"tags.member.1.Key", "Team", "tags.member.1.Value", "a"}},
		"a field in small letters":           {false, []string{"templatebody", "{}"}},
		"a list that starts later":           {false, []string{"Tags.member.2.Key", "Team", "Tags.member.2.Value", "a"}},
		"a list with a gap":                  {false, []string{second + "Key", "Team", second + "Value", "a", "Tags.member.3.Key", "Kind", "Tags.member.3.Value", "b"}},
		"a tag without a value":              {false, []string{second + "Key", "Team"}},
		"a value without a tag":              {false, []string{second + "Value", "books"}},
		"a value without a parameter":        {false, []string{first + "ParameterValue", "books"}},
		"a parameter without a value":        {false, []string{first + "ParameterKey", "Team"}},
		"a list that is empty and not":       {false, []string{"Tags", "", second + "Key", "Team", second + "Value", "a"}},
		"characters that a reader replaces":  {false, []string{second + "Key", "Team\xff", second + "Value", "a"}},
		"another field of a parameter":       {false, []string{first + "ResolvedValue", "books"}},
		"tags without a list":                {false, []string{"Tags", "Team"}},
		"a body and the old template":        {false, []string{"TemplateBody", "{}", "UsePreviousTemplate", "true"}},
		"a URL and the old template":         {false, []string{"TemplateURL", "https://s3.us-east-1.amazonaws.com/a/b", "UsePreviousTemplate", "true"}},
		"a body and a URL":                   {false, []string{"TemplateBody", "{}", "TemplateURL", "https://s3.us-east-1.amazonaws.com/a/b"}},
		"another word for the old template":  {false, []string{"UsePreviousTemplate", "TRUE"}},
	} {
		if got := readsOneWay(stageRequest("UpdateStack", test.more...)); got != test.clear {
			t.Errorf("%s: %v", name, got)
		}
	}
	if readsOneWay(url.Values{"StackName": {"s", "other"}}) {
		t.Error("two values of a field are clear")
	}
	s := newStandInStage(t)
	request := stageRequest("CreateStack", append(slices.Clone(teamParameter), "Tags.member.1.Key", "team", "Tags.member.1.Value", "books", "Tags.member.2.Key", "team", "Tags.member.2.Value", "films")...)
	s.send(request)
	if s.called("ASIACALLER01 CreateStack") != 1 || s.called("CreateRole") != 0 || s.sent.Encode() != request.Encode() {
		t.Errorf("calls: %v", s.calls)
	}
}

func TestStackActionRequestedRegion(t *testing.T) {
	const same = `{"Effect":"Allow","Action":"*","Resource":"*","Condition":{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}}`
	const stacks = `{"Effect":"Allow","Action":"cloudformation:*","Resource":"*"}`
	other := strings.Replace(same, "us-east-1", "eu-west-1", 1)
	for _, action := range evaluatedCalls {
		for _, test := range []struct {
			name, policy string
			project      bool
		}{
			{"plain", `{"Effect":"Allow","Action":"*","Resource":"*"}`, false},
			{"same", same, true}, {"other", other, false},
			{"plain stacks same", stacks + "," + same, false}, {"plain stacks other", stacks + "," + other, false},
			{"unknown", strings.Replace(same, "aws:RequestedRegion", "aws:SourceIp", 1), false},
			{"unknown deny", same + "," + strings.NewReplacer("Allow", "Deny", "aws:RequestedRegion", "aws:SourceIp").Replace(same), false},
			{"disabled", same, false},
		} {
			t.Run(action+"/"+test.name, func(t *testing.T) {
				s := stageWithConditions(t, test.name != "disabled")
				role := s.roles["reports"]
				role.inline = `{"Version":"2012-10-17","Statement":[` + test.policy + `]}`
				s.roles["reports"] = role
				request := stageRequest(action, teamParameter...)
				switch action {
				case "DeleteStack", "UpdateStack":
					s.found, s.template[""] = true, stageTemplate
					if action == "DeleteStack" {
						request = stageRequest(action)
					}
				case "ExecuteChangeSet":
					s.found, s.state, s.template["c-id"] = true, "REVIEW_IN_PROGRESS", stageTemplate
					request = stageRequest(action, "ChangeSetName", "c")
				}
				if w := s.send(request); w.Code != http.StatusOK {
					t.Fatalf("forward: %d", w.Code)
				}
				s.set(func() {
					if s.allowed[neededPermission{"cloudformation:" + action, "*"}] != test.project {
						t.Errorf("unexpected stack policy for %s", test.name)
					}
					for _, got := range s.settled {
						if strings.HasPrefix(got, "cloudformation:") && got != "cloudformation:"+action {
							t.Errorf("unrelated action %s", got)
						}
					}
				})
			})
		}
	}
}
