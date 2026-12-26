package aws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	readerPool  = "arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_readers"
	journalLogs = "arn:aws:logs:us-east-1:000000000000:log-group:/library/journal"
)

// repeatStage is a stage whose role calls operations itself.
func repeatStage(t *testing.T, policy string, needs map[string][]neededPermission) *standInStage {
	t.Helper()
	s := newStandInStage(t)
	s.routes.external["cognito-idp"], s.routes.external["logs"] = true, true
	role := s.roles["reports"]
	role.inline = policy
	s.roles["reports"], s.needs = role, needs
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		switch operation {
		case "ListTagsForResource":
			fmt.Fprint(w, map[bool]string{true: `{"Tags":{"team":"books"}}`, false: `{}`}[strings.Contains(string(body), readerPool)])
		case "GetResources":
			var in struct{ ResourceARNList []string }
			if err := json.Unmarshal(body, &in); err != nil || r.Header.Get("X-Amz-Target") != "ResourceGroupsTaggingAPI_20170126.GetResources" {
				t.Error("GetResources", err, r.Header.Get("X-Amz-Target"))
			}
			if slices.Equal(in.ResourceARNList, []string{journalLogs}) {
				fmt.Fprintf(w, `{"ResourceTagMappingList":[{"ResourceARN":%q,"Tags":[{"Key":"team","Value":"books"}]}]}`, journalLogs)
			} else if len(in.ResourceARNList) == 1 && strings.HasSuffix(in.ResourceARNList[0], "/other") {
				fmt.Fprintf(w, `{"ResourceTagMappingList":[{"ResourceARN":%q,"Tags":[{"Key":"team","Value":"books"}]}]}`, journalLogs)
			} else {
				fmt.Fprint(w, `{"ResourceTagMappingList":[]}`)
			}
		default:
			return serve(w, r, operation, form, body)
		}
		return true
	}
	return s
}

func (s *standInStage) call(service, operation, body string) *httptest.ResponseRecorder {
	s.t.Helper()
	w := httptest.NewRecorder()
	if !s.routes.ForwardEmulatorRole(w, roleRequest(s.t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, service, operation, body, time.Now())) {
		s.t.Fatal("the role request was not delegated")
	}
	return w
}

func allowIf(actions, resource, condition string) string {
	return fmt.Sprintf(`{"Effect":"Allow","Action":%q,"Resource":%q,"Condition":%s}`, actions, resource, condition)
}

func onePolicy(statements ...string) string {
	return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
}

const onlyTeam = `{"ForAllValues:StringEquals":{"aws:TagKeys":["team"]}}`
const teamOfResource = `{"StringEquals":{"aws:ResourceTag/team":"books"}}`

func TestARefusedRequestRunsAgainIfAConditionHolds(t *testing.T) {
	read := neededPermission{"cognito-idp:DescribeUserPool", readerPool}
	s := repeatStage(t, onePolicy(allowIf("cognito-idp:Describe*", "arn:aws:cognito-idp:*:*:userpool/*", teamOfResource)), map[string][]neededPermission{"DescribeUserPool": {read}})
	const body = `{"UserPoolId":"us-east-1_readers"}`
	if w := s.call("cognito-idp", "DescribeUserPool", body); w.Code != http.StatusOK || w.Body.String() != `{"done":true}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if !slices.Equal(s.bodies, []string{body, body}) || s.called("ASIACALLER01 DescribeUserPool") != 1 || s.called(standInKey+" DescribeUserPool") != 1 {
		t.Errorf("sent %q in %v", s.bodies, s.calls)
	}
	if want := map[neededPermission]bool{read: true}; !reflect.DeepEqual(s.allowed, want) {
		t.Errorf("the other role may do %v", s.allowed)
	}
	name, form := s.role()
	if form.Get("Description") != "TenkaCloud Simulator uses this role for one request" || form.Get("PermissionsBoundary") != stageBoundary {
		t.Errorf("role %v", form)
	}
	s.settle()
	if !slices.Equal(s.gone, []string{name}) || s.called("DescribeStacks") != 0 {
		t.Errorf("deleted %v after %v", s.gone, s.calls)
	}
	if _, live := s.routes.roles.withKey(standInKey, time.Now()); live {
		t.Error("the session of the other role is still valid")
	}
}

func TestARequestThatNeedsTwoPermissionsRunsAfterBoth(t *testing.T) {
	first, second := neededPermission{"logs:CreateLogGroup", journalLogs}, neededPermission{"logs:TagResource", journalLogs}
	policy := onePolicy(allowIf("logs:*", "*", `{"StringEquals":{"aws:RequestTag/team":"books"}}`))
	s := repeatStage(t, policy, map[string][]neededPermission{"CreateLogGroup": {first, second}})
	if w := s.call("logs", "CreateLogGroup", `{"logGroupName":"/library/journal","tags":{"team":"books"}}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if want := map[neededPermission]bool{first: true, second: true}; !reflect.DeepEqual(s.allowed, want) || len(s.bodies) != 3 {
		t.Errorf("%v after %d requests", s.allowed, len(s.bodies))
	}
	if s.called("GetResources") != 0 {
		t.Error("read the tags of a resource that no condition names")
	}
	s.settle()

	many := []neededPermission{}
	for i := range 9 {
		many = append(many, neededPermission{fmt.Sprint("logs:Step", i), journalLogs})
	}
	s = repeatStage(t, policy, map[string][]neededPermission{"CreateLogGroup": many})
	if w := s.call("logs", "CreateLogGroup", `{"tags":{"team":"books"}}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "logs:Step4 on") || len(s.bodies) != 1+permissionsPerRequest {
		t.Errorf("%d requests: %d %s", len(s.bodies), w.Code, w.Body)
	}
	s.settle()
}

func TestOnlyAPermissionWhoseConditionHoldsIsGiven(t *testing.T) {
	const (
		create     = "logs:CreateLogGroup"
		remove     = "logs:UntagResource"
		team       = `{"StringEquals":{"aws:RequestTag/team":"books"}}`
		ownAccount = `{"StringEquals":{"aws:ResourceAccount":"000000000000"}}`
		ownTeam    = `{"StringEquals":{"aws:RequestTag/team":"${aws:PrincipalTag/team}"}}`
		bookLogs   = "arn:aws:logs:us-east-1:000000000000:log-group:/books/"
		locked     = `{"Effect":"Deny","Action":"logs:CreateLogGroup","Resource":"arn:aws:logs:*:*:log-group:/${aws:RequestTag/team}/locked"}`
		justTeam   = `{"ForAllValues:StringEquals":{"aws:TagKeys":["team"]},"Null":{"aws:TagKeys":"false"}}`
	)
	oldPolicy := func(statements ...string) string {
		return strings.Replace(onePolicy(statements...), "2012", "2008", 1)
	}
	group, ungroup := []neededPermission{{create, journalLogs}}, []neededPermission{{remove, journalLogs}}
	const allStreams = `{"Effect":"Allow","Action":"logs:*","Resource":"` + journalLogs + `:*"}`
	search := []neededPermission{{"logs:FilterLogEvents", journalLogs}}
	for name, tc := range map[string]struct {
		policy, service, operation, body string
		needs                            []neededPermission
		runs                             bool
	}{
		"a tag of the request in a map":              {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, true},
		"another value of the tag":                   {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"films"}}`, group, false},
		"no tag":                                     {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"logGroupName":"x"}`, group, false},
		"the tag deeper in the request":              {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"},"more":[{"Tags":{"team":"films"}}]}`, group, false},
		"two members with tags":                      {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"},"Tags":{"team":"films"}}`, group, false},
		"the same member twice":                      {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"films"},"tags":{"team":"books"}}`, group, false},
		"the same tag twice in a map":                {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"films","team":"books"}}`, group, false},
		"a form of another operation":                {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"Tags":[{"Key":"team","Value":"films"},{"Key":"team","Value":"books"}]}`, group, false},
		"a tag in two spellings":                     {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books","Team":"films"}}`, group, false},
		"only permitted keys":                        {onePolicy(allowIf(create, "*", justTeam)), "logs", "CreateLogGroup", `{"tags":{"team":"films"}}`, group, true},
		"another key, too":                           {onePolicy(allowIf(create, "*", justTeam)), "logs", "CreateLogGroup", `{"tags":{"team":"films","year":"1"}}`, group, false},
		"removes a permitted key":                    {onePolicy(allowIf(remove, "*", justTeam)), "logs", "UntagResource", `{"tagKeys":["team"]}`, ungroup, true},
		"removes another key":                        {onePolicy(allowIf(remove, "*", justTeam)), "logs", "UntagResource", `{"tagKeys":["year"]}`, ungroup, false},
		"removes and adds tags":                      {onePolicy(allowIf(remove, "*", justTeam)), "logs", "UntagResource", `{"tagKeys":["team"],"tags":{"team":"books"}}`, ungroup, false},
		"an unknown member about tags":               {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tagSpecification":{"team":"books"}}`, group, false},
		"no JSON":                                    {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `tags`, group, false},
		"two documents":                              {onePolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}{}`, group, false},
		"the region":                                 {onePolicy(allowIf(create, "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)), "logs", "CreateLogGroup", `{}`, group, true},
		"another region":                             {onePolicy(allowIf(create, "*", `{"StringEquals":{"aws:RequestedRegion":"eu-west-1"}}`)), "logs", "CreateLogGroup", `{}`, group, false},
		"the service that sent the request":          {onePolicy(allowIf(create, "*", `{"StringEquals":{"aws:CalledViaFirst":"cloudformation.amazonaws.com"}}`)), "logs", "CreateLogGroup", `{}`, group, false},
		"a direct request":                           {onePolicy(allowIf(create, "*", `{"Bool":{"aws:ViaAWSService":"false"}}`)), "logs", "CreateLogGroup", `{}`, group, true},
		"a condition key that Tenka does not know":   {onePolicy(allowIf(create, "*", `{"StringEquals":{"logs:LogGeneratingResourceArns":"x"}}`)), "logs", "CreateLogGroup", `{}`, group, false},
		"another resource":                           {onePolicy(allowIf(create, "arn:aws:logs:*:*:log-group:/archive/*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"another action":                             {onePolicy(allowIf("logs:Delete*", "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"actions that a statement leaves out":        {onePolicy(`{"Effect":"Allow","NotAction":"iam:*","Resource":"*","Condition":` + team + `}`), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"a statement without a condition":            {onePolicy(`{"Effect":"Allow","Action":"cognito-idp:*","Resource":"*"}`), "cognito-idp", "DeleteUserPool", `{}`, []neededPermission{{"cognito-idp:DeleteUserPool", readerPool}}, false},
		"a group in the form of AWS":                 {onePolicy(allStreams), "logs", "FilterLogEvents", `{}`, search, true},
		"another group in that form":                 {onePolicy(allStreams), "logs", "FilterLogEvents", `{}`, []neededPermission{{"logs:FilterLogEvents", journalLogs + "s"}}, false},
		"one stream of the group":                    {onePolicy(strings.Replace(allStreams, ":*", ":log-stream:today", 1)), "logs", "FilterLogEvents", `{}`, search, false},
		"a denial of the group in that form":         {onePolicy(allStreams, strings.Replace(allStreams, "Allow", "Deny", 1)), "logs", "FilterLogEvents", `{}`, search, false},
		"a condition beside that form":               {onePolicy(allowIf("logs:*", journalLogs+":*", teamOfResource)), "logs", "FilterLogEvents", `{}`, search, true},
		"another value beside that form":             {onePolicy(allowIf("logs:*", journalLogs+":*", strings.Replace(teamOfResource, "books", "films", 1))), "logs", "FilterLogEvents", `{}`, search, false},
		"the tags of a group in that form":           {onePolicy(allStreams), "logs", "TagResource", `{}`, []neededPermission{{"logs:TagResource", journalLogs}}, false},
		"a denial that applies":                      {onePolicy(allowIf(create, "*", team), strings.Replace(allowIf("logs:*", "*", `{"Bool":{"aws:SecureTransport":"true"}}`), "Allow", "Deny", 1)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"a denial that does not apply":               {onePolicy(allowIf(create, "*", team), strings.Replace(allowIf("logs:*", "*", `{"Bool":{"aws:SecureTransport":"false"}}`), "Allow", "Deny", 1)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, true},
		"a denial that nobody can evaluate":          {onePolicy(allowIf(create, "*", team), strings.Replace(allowIf("logs:*", "*", `{"StringEquals":{"logs:LogGeneratingResourceArns":"x"}}`), "Allow", "Deny", 1)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"a denial of all actions but some":           {onePolicy(allowIf(create, "*", team), `{"Effect":"Deny","NotAction":"iam:*","Resource":"*","Condition":{"Bool":{"aws:SecureTransport":"true"}}}`), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"a denial of the actions of other services":  {onePolicy(allowIf(create, "*", team), `{"Effect":"Deny","NotAction":["Logs:*","iam:*"],"Resource":"*","Condition":{"Bool":{"aws:SecureTransport":"true"}}}`), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, true},
		"a denial for a name with a tag":             {onePolicy(allowIf(create, "*", team), locked), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{create, bookLogs + "locked"}}, false},
		"such a denial for another name":             {onePolicy(allowIf(create, "*", team), locked), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{create, bookLogs + "open"}}, true},
		"such a denial without the tag":              {onePolicy(allowIf(create, "*", team), strings.Replace(locked, "/team", "/office", 1)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{create, bookLogs + "open"}}, false},
		"such a denial for a tag with a wildcard":    {onePolicy(allowIf(create, "*", team), strings.Replace(locked, "/team", "/office", 1)), "logs", "CreateLogGroup", `{"tags":{"team":"books","office":"*"}}`, []neededPermission{{create, bookLogs + "open"}}, false},
		"a permission for a name with a tag":         {onePolicy(`{"Effect":"Allow","Action":"logs:*","Resource":"arn:aws:logs:*:*:log-group:/${aws:RequestTag/team}/*"}`), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{create, bookLogs + "open"}}, true},
		"a variable in a condition":                  {onePolicy(allowIf(create, "*", ownTeam)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, true},
		"its text in an old policy":                  {oldPolicy(allowIf(create, "*", ownTeam)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"an old policy":                              {oldPolicy(allowIf(create, "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, true},
		"a denial in an old policy":                  {oldPolicy(allowIf(create, "*", team), locked), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, group, false},
		"a tag of the resource":                      {onePolicy(allowIf("logs:*", "*", teamOfResource)), "logs", "DeleteLogGroup", `{}`, []neededPermission{{"logs:DeleteLogGroup", journalLogs}}, true},
		"a tag of the group of a stream":             {onePolicy(allowIf("logs:*", "*", teamOfResource)), "logs", "GetLogEvents", `{}`, []neededPermission{{"logs:GetLogEvents", journalLogs + ":log-stream:today"}}, true},
		"a tag of a group with its streams":          {onePolicy(allowIf("logs:*", "*", teamOfResource)), "logs", "TagResource", `{}`, []neededPermission{{"logs:TagResource", journalLogs + ":*"}}, true},
		"a resource that the emulator does not list": {onePolicy(allowIf("logs:*", "*", `{"Null":{"aws:ResourceTag/team":"true"}}`)), "logs", "DeleteLogGroup", `{}`, []neededPermission{{"logs:DeleteLogGroup", journalLogs + "s"}}, false},
		"the tags of another resource":               {onePolicy(allowIf("logs:*", "*", teamOfResource)), "logs", "DeleteLogGroup", `{}`, []neededPermission{{"logs:DeleteLogGroup", journalLogs + "/other"}}, false},
		"a resource of this account":                 {onePolicy(allowIf("logs:*", "*", ownAccount)), "logs", "DeleteLogGroup", `{}`, []neededPermission{{"logs:DeleteLogGroup", journalLogs}}, true},
		"a request without a resource":               {onePolicy(allowIf("logs:*", "*", ownAccount)), "logs", "DescribeLogGroups", `{}`, []neededPermission{{"logs:DescribeLogGroups", "*"}}, true},
		"a resource of another account":              {onePolicy(allowIf("logs:*", "*", ownAccount)), "logs", "DeleteLogGroup", `{}`, []neededPermission{{"logs:DeleteLogGroup", strings.Replace(journalLogs, "000000000000", "111111111111", 1)}}, false},
		"a resource that does not tell its account":  {onePolicy(allowIf("s3:*", "*", ownAccount)), "logs", "CreateExportTask", `{}`, []neededPermission{{"s3:GetBucketAcl", "arn:aws:s3:::shelf"}}, false},
		"tags of a request that the service sends":   {onePolicy(allowIf("kms:*", "*", team)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{"kms:DescribeKey", "arn:aws:kms:us-east-1:000000000000:key/films"}}, false},
		"the sender of such a request":               {onePolicy(allowIf("kms:*", "*", `{"Bool":{"aws:ViaAWSService":"false"}}`)), "logs", "CreateLogGroup", `{}`, []neededPermission{{"kms:DescribeKey", "arn:aws:kms:us-east-1:000000000000:key/films"}}, false},
		"such a request in this Region":              {onePolicy(allowIf("kms:*", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)), "logs", "CreateLogGroup", `{"tags":{"team":"books"}}`, []neededPermission{{"kms:DescribeKey", "arn:aws:kms:us-east-1:000000000000:key/films"}}, true},
		"such a request in another Region":           {onePolicy(allowIf("kms:*", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)), "logs", "CreateLogGroup", `{}`, []neededPermission{{"kms:DescribeKey", "arn:aws:kms:eu-west-1:000000000000:key/films"}}, false},
		"a role to pass in this Region":              {onePolicy(allowIf("*", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)), "logs", "CreateLogGroup", `{}`, []neededPermission{{"iam:PassRole", "arn:aws:iam::000000000000:role/tide"}}, true},
		"tags after a separator":                     {onePolicy(allowIf("logs:*", "*", onlyTeam)), "logs", "CreateLogGroup", `{"logGroupName":"100% R&D","tags":{"team":"books"}}`, []neededPermission{{"logs:CreateLogGroup", journalLogs}}, true},
		"tags in a form with errors":                 {onePolicy(allowIf("logs:*", "*", onlyTeam)), "logs", "CreateLogGroup", `{"logGroupName":"&Tags.member.1.Key=shelf%&x=%"}`, []neededPermission{{"logs:CreateLogGroup", journalLogs}}, false},
		"no tags beside a separator":                 {onePolicy(allowIf("logs:*", "*", onlyTeam)), "logs", "CreateLogGroup", `{"logGroupName":"tide & wave = 1"}`, []neededPermission{{"logs:CreateLogGroup", journalLogs}}, true},
		"tags that only a reader of forms finds":     {onePolicy(allowIf("logs:*", "*", onlyTeam)), "logs", "CreateLogGroup", `{"logGroupName":"&T%61gs.member.1.Key=shelf&x="}`, []neededPermission{{"logs:CreateLogGroup", journalLogs}}, false},
		"a user pool without tags":                   {onePolicy(allowIf("cognito-idp:*", "*", `{"Null":{"aws:ResourceTag/team":"true"}}`)), "cognito-idp", "DeleteUserPool", `{}`, []neededPermission{{"cognito-idp:DeleteUserPool", readerPool[:len(readerPool)-1]}}, true},
		"a user pool of another team":                {onePolicy(allowIf("cognito-idp:*", "*", teamOfResource)), "cognito-idp", "DeleteUserPool", `{}`, []neededPermission{{"cognito-idp:DeleteUserPool", readerPool[:len(readerPool)-1]}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, tc.policy, map[string][]neededPermission{tc.operation: tc.needs})
			w := s.call(tc.service, tc.operation, tc.body)
			if runs := w.Code == http.StatusOK; runs != tc.runs {
				t.Errorf("%d %s after %v", w.Code, w.Body, s.calls)
			}
			if !tc.runs && (!strings.Contains(w.Body.String(), "AccessDeniedException") || len(s.bodies) != 1 || s.called("CreateRole") != 0) {
				t.Errorf("%d requests, %s, %v", len(s.bodies), w.Body, s.calls)
			}
			s.settle()
		})
	}
}

func TestARoleCanReadStacksUnderACondition(t *testing.T) {
	const everyStack = "arn:aws:cloudformation:us-east-1:000000000000:*"
	list, read := []neededPermission{{"cloudformation:ListStacks", everyStack}}, []neededPermission{{"cloudformation:DescribeStackEvents", stageStack}}
	ownRegion := allowIf("cloudformation:ListStacks", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)
	tagged := allowIf("cloudformation:Describe*", "arn:aws:cloudformation:*:*:stack/s/*", `{"Null":{"aws:ResourceTag/team":"false"},"StringNotEquals":{"aws:ResourceTag/owner":"harbor"}}`)
	for name, tc := range map[string]struct {
		policy, body, tags string
		runs               bool
	}{
		"the stacks of the Region":      {ownRegion, "Action=ListStacks&Version=2010-05-15", "", true},
		"the stacks of another Region":  {strings.Replace(ownRegion, "us-east-1", "eu-west-1", 1), "Action=ListStacks&Version=2010-05-15", "", false},
		"all stacks but one":            {strings.Replace(ownRegion, `"Resource":"*"`, `"NotResource":"`+stageStack+`"`, 1), "Action=ListStacks&Version=2010-05-15", "", false},
		"a denial of all stacks":        {ownRegion + "," + strings.Replace(ownRegion, "Allow", "Deny", 1), "Action=ListStacks&Version=2010-05-15", "", false},
		"a denial of all but public":    {ownRegion + "," + strings.Replace(strings.Replace(ownRegion, "Allow", "Deny", 1), `"Resource":"*"`, `"NotResource":"arn:aws:cloudformation:*:*:stack/public/*"`, 1), "Action=ListStacks&Version=2010-05-15", "", false},
		"two operations":                {ownRegion, "Action=ListStacks&Action=DeleteStack", "", false},
		"a stack with the tag":          {tagged, "Action=DescribeStackEvents&StackName=s", "<member><Key>team</Key><Value>books</Value></member>", true},
		"a stack without the tag":       {tagged, "Action=DescribeStackEvents&StackName=s", "", false},
		"a stack with a tag that stops": {tagged, "Action=DescribeStackEvents&StackName=s", "<member><Key>team</Key><Value>books</Value></member><member><Key>owner</Key><Value>harbor</Value></member>", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, onePolicy(tc.policy), map[string][]neededPermission{"ListStacks": list, "DescribeStackEvents": read})
			s.found, s.tags = true, tc.tags
			w := s.call("cloudformation", "", tc.body)
			if runs := w.Code == http.StatusOK; runs != tc.runs || !tc.runs && s.called("CreateRole") != 0 {
				t.Errorf("%d %s after %v", w.Code, w.Body, s.calls)
			}
			s.settle()
		})
	}
	s := repeatStage(t, onePolicy(tagged), map[string][]neededPermission{"DescribeStackEvents": {{"cloudformation:DescribeStackEvents", stageStack + "2"}}})
	s.found, s.tags = true, "<member><Key>team</Key><Value>books</Value></member>"
	if w := s.call("cloudformation", "", "Action=DescribeStackEvents&StackName=s"); w.Code == http.StatusOK {
		t.Error("took the tags of another stack")
	}
	s.settle()
}

// The AWS Emulator does not name the log groups of these operations.
func TestARoleCanSearchSeveralLogGroups(t *testing.T) {
	const (
		unnamed = "arn:aws:logs:us-east-1:000000000000:log-group::log-stream:"
		door    = `{"Effect":"Allow","Action":"logs:StartQuery","Resource":"arn:aws:logs:us-east-1:000000000000:log-group:/library/door"}`
		both    = `"logGroupNames":["/library/journal","/library/door"]`
		search  = `"queryString":"fields @message | filter eventSource = 'desk'"`
	)
	journal := strings.ReplaceAll(door, "door", "journal:*")
	locked := strings.Replace(door, "Allow", "Deny", 1)
	region := allowIf("logs:*", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)
	for name, tc := range map[string]struct {
		policy, operation, body string
		runs                    bool
	}{
		"two permitted groups":            {onePolicy(door, journal), "StartQuery", "{" + both + "," + search + "}", true},
		"their ARNs":                      {onePolicy(door, journal), "StartQuery", `{"logGroupIdentifiers":["` + journalLogs + `","` + journalLogs + `:*"],` + search + "}", true},
		"one permitted group of two":      {onePolicy(journal), "StartQuery", "{" + both + "," + search + "}", false},
		"a denied group":                  {onePolicy(region, locked), "StartQuery", "{" + both + "," + search + "}", false},
		"a denial of another group":       {onePolicy(region, locked), "StartQuery", `{"logGroupName":"/library/journal",` + search + "}", true},
		"no group":                        {onePolicy(region), "StartQuery", "{" + search + "}", false},
		"a group of another account":      {onePolicy(door, journal), "StartQuery", `{"logGroupIdentifiers":["arn:aws:logs:us-east-1:111111111111:log-group:/library/journal"],` + search + "}", false},
		"a pattern":                       {onePolicy(door, journal), "StartQuery", `{"logGroupNames":["/library/*"],` + search + "}", false},
		"a group that is no text":         {onePolicy(region), "StartQuery", `{"logGroupNames":["/library/door",7],` + search + "}", false},
		"a member twice":                  {onePolicy(region), "StartQuery", "{" + both + "," + both + "," + search + "}", false},
		"an unknown member":               {onePolicy(region), "StartQuery", "{" + both + "," + search + `,"logGroupArns":["` + journalLogs + `"]}`, false},
		"a query with its own group":      {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"# all\n SOURCE logGroups(namePrefix: ['/'])"}`, false},
		"another language":                {onePolicy(region), "StartQuery", "{" + both + "," + search + `,"queryLanguage":"SQL"}`, false},
		"a form after the text":           {onePolicy(region), "StartQuery", "{" + both + "," + search + `,"x":"&logGroupName=a"}`, false},
		"fields of a group":               {onePolicy(allowIf("logs:Describe*", journalLogs+":*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)), "DescribeFieldIndexes", `{"logGroupIdentifiers":["/library/journal"]}`, true},
		"all saved queries":               {onePolicy(region), "DescribeQueries", `{}`, true},
		"a denial that can be about":      {onePolicy(region, strings.Replace(allowIf("logs:*", journalLogs+":*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`), "Allow", "Deny", 1)), "DescribeQueries", `{"logGroupName":"/library/journal"}`, false},
		"another denial of that sort":     {onePolicy(region, strings.ReplaceAll(locked, "StartQuery", "*")), "StartLiveTail", `{"logGroupIdentifiers":["` + strings.Replace(journalLogs, "journal", "door", 1) + `"]}`, false},
		"a denial of every group":         {onePolicy(region, `{"Effect":"Deny","Action":"logs:*","Resource":"*"}`), "DescribeQueries", `{}`, false},
		"a field with the same name":      {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"filter\tsource = 'desk'"}`, true},
		"a query after a vertical tab":    {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"\u000bSOURCE logGroups()"}`, false},
		"a query after another space":     {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"\u00a0SOURCE logGroups()"}`, false},
		"a query after a byte order mark": {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"\ufeffSOURCE logGroups()"}`, false},
		"a query after a carriage return": {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"# a\rSOURCE logGroups()"}`, false},
		"a query after a form feed":       {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"# a\u000cSOURCE logGroups()"}`, false},
		"a query after a line separator":  {onePolicy(region), "StartQuery", "{" + both + `,"queryString":"# a\u2028 SOURCE logGroups()"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, tc.policy, map[string][]neededPermission{tc.operation: {{"logs:" + tc.operation, unnamed}}})
			w := s.call("logs", tc.operation, tc.body)
			if runs := w.Code == http.StatusOK; runs != tc.runs || !tc.runs && s.called("CreateRole") != 0 {
				t.Errorf("%d %s after %v", w.Code, w.Body, s.calls)
			}
			s.settle()
		})
	}
}

func TestARoleCanUseModelsUnderACondition(t *testing.T) {
	const (
		profiles = "arn:aws:bedrock:us-east-1:000000000000:application-inference-profile/"
		mine     = "/inference-profiles/arn%3Aaws%3Abedrock%3Aus-east-1%3A000000000000%3Aapplication-inference-profile%2Fnovels"
		sent     = `{"inferenceProfileName":"novels","tags":[{"key":"team","value":"books"}]}`
	)
	create := allowIf("bedrock:CreateInferenceProfile", "*", `{"StringEquals":{"aws:RequestTag/team":"books"},"ForAllValues:StringEquals":{"aws:TagKeys":["team"]}}`)
	change := allowIf("bedrock:*", profiles+"*", teamOfResource)
	for name, tc := range map[string]struct {
		policy, method, target, body string
		need                         neededPermission
		runs                         bool
	}{
		"a new profile with the tag":       {create, "POST", "/inference-profiles", sent, neededPermission{"bedrock:CreateInferenceProfile", profiles + "*"}, true},
		"a new profile with another tag":   {create, "POST", "/inference-profiles", strings.Replace(sent, "books", "films", 1), neededPermission{"bedrock:CreateInferenceProfile", profiles + "*"}, false},
		"a new profile without a tag":      {create, "POST", "/inference-profiles", `{"inferenceProfileName":"novels"}`, neededPermission{"bedrock:CreateInferenceProfile", profiles + "*"}, false},
		"the tag in another operation":     {create, "PUT", "/inference-profiles", sent, neededPermission{"bedrock:CreateInferenceProfile", profiles + "*"}, false},
		"a permission for one new profile": {strings.Replace(create, `"Resource":"*"`, `"Resource":"`+profiles+`novels"`, 1), "POST", "/inference-profiles", sent, neededPermission{"bedrock:CreateInferenceProfile", profiles + "*"}, false},
		"a profile with the tag":           {change, "DELETE", mine, "", neededPermission{"bedrock:DeleteInferenceProfile", profiles + "novels"}, true},
		"a profile without the tag":        {change, "DELETE", mine, "", neededPermission{"bedrock:DeleteInferenceProfile", profiles + "poems"}, false},
		"a profile that nobody finds":      {change, "DELETE", mine, "", neededPermission{"bedrock:DeleteInferenceProfile", profiles + "none"}, false},
		"a query":                          {change, "GET", "/inference-profiles?type=APPLICATION&maxResults=100", "", neededPermission{"bedrock:GetInferenceProfile", profiles + "novels"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			target, err := url.ParseRequestURI(tc.target)
			if err != nil {
				t.Fatal(err)
			}
			operation := tc.method + " " + target.Path
			s := repeatStage(t, onePolicy(tc.policy), map[string][]neededPermission{operation: {tc.need}})
			s.routes.external["bedrock"] = true
			serve := s.more
			s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
				if operation != "POST /listTagsForResource" {
					return serve(w, r, operation, form, body)
				}
				switch string(body) {
				case `{"resourceARN":"` + profiles + `novels"}`:
					fmt.Fprint(w, `{"tags":[{"key":"team","value":"books"}]}`)
				case `{"resourceARN":"` + profiles + `poems"}`:
					fmt.Fprint(w, `{"tags":[]}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				return true
			}
			w := httptest.NewRecorder()
			if !s.routes.ForwardEmulatorRole(w, restRequest(t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "bedrock", tc.method, target, tc.body)) {
				t.Fatal("the role request was not delegated")
			}
			if runs := w.Code == http.StatusOK; runs != tc.runs || !tc.runs && s.called("CreateRole") != 0 {
				t.Errorf("%d %s after %v", w.Code, w.Body, s.calls)
			}
			s.settle()
		})
	}
}

func restRequest(ctx context.Context, as signer, service, method string, target *url.URL, body string) *http.Request {
	now := time.Now().UTC()
	s := sdkSignature{service: service, region: "us-east-1", date: now.Format("20060102"), headers: "host;x-amz-date;x-amz-security-token"}
	s.scope = s.date + "/us-east-1/" + service + "/aws4_request"
	r := httptest.NewRequest(method, "https://127.0.0.1:443/", strings.NewReader(body)).WithContext(ctx)
	r.URL, r.TLS = target, &tls.ConnectionState{}
	r.Header = http.Header{"X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Security-Token": {as.token}}
	signLikeSDK(r, as, s, []byte(body))
	return r
}

func TestAConditionCanNameTheNamespaceOfAMetric(t *testing.T) {
	const publish = "cloudwatch:PutMetricData"
	library := allowIf(publish, "*", `{"StringEquals":{"cloudwatch:namespace":"Library/Loans"}}`)
	for name, tc := range map[string]struct {
		policy, operation, body string
		runs                    bool
	}{
		"the namespace":                    {library, "PutMetricData", `{"Namespace":"Library/Loans","MetricData":[{"MetricName":"Late","Value":1}]}`, true},
		"another namespace":                {library, "PutMetricData", `{"Namespace":"Library/Films"}`, false},
		"no namespace":                     {library, "PutMetricData", `{"MetricData":[]}`, false},
		"a namespace that is no text":      {library, "PutMetricData", `{"Namespace":["Library/Loans"]}`, false},
		"the namespace twice":              {library, "PutMetricData", `{"Namespace":"Library/Films","Namespace":"Library/Loans"}`, false},
		"the namespace in two spellings":   {library, "PutMetricData", `{"Namespace":"Library/Loans","namespace":"Library/Films"}`, false},
		"the namespace deeper":             {library, "PutMetricData", `{"MetricData":[{"Namespace":"Library/Loans"}]}`, false},
		"another operation":                {library, "PutDashboard", `{"Namespace":"Library/Loans"}`, false},
		"a form":                           {library, "", "Action=PutMetricData&Version=2010-08-01&Namespace=Library%2FLoans&MetricData.member.1.MetricName=Late", true},
		"a form with another namespace":    {library, "", "Action=PutMetricData&Version=2010-08-01&Namespace=Library%2FFilms", false},
		"a form with two namespaces":       {library, "", "Action=PutMetricData&Version=2010-08-01&Namespace=Library%2FLoans&Namespace=Library%2FFilms", false},
		"a form with two operations":       {library, "", "Action=PutMetricData&Action=PutMetricData&Namespace=Library%2FLoans", false},
		"a denial of another namespace":    {allowIf(publish, "*", `{"StringEquals":{"cloudwatch:namespace":["Library/Loans","Library/Films"]}}`) + "," + strings.Replace(library, "Allow", "Deny", 1), "PutMetricData", `{"Namespace":"Library/Films"}`, true},
		"a denial of exactly this one":     {allowIf(publish, "*", `{"StringEquals":{"cloudwatch:namespace":["Library/Loans","Library/Films"]}}`) + "," + strings.Replace(library, "Allow", "Deny", 1), "PutMetricData", `{"Namespace":"Library/Loans"}`, false},
		"a denial for one resource":        {library + "," + strings.Replace(allowIf(publish, "arn:aws:cloudwatch:us-east-1:000000000000:alarm:late", `{"StringEquals":{"cloudwatch:namespace":"Library/Films"}}`), "Allow", "Deny", 1), "PutMetricData", `{"Namespace":"Library/Loans"}`, false},
		"a request that states no key yet": {allowIf(publish, "*", `{"StringEquals":{"cloudwatch:other":"x"}}`), "PutMetricData", `{"Namespace":"Library/Loans"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			need := []neededPermission{{publish, "*"}}
			s := repeatStage(t, onePolicy(tc.policy), map[string][]neededPermission{"PutMetricData": need, "PutDashboard": need})
			s.routes.external["monitoring"] = true
			w := s.call("monitoring", tc.operation, tc.body)
			if runs := w.Code == http.StatusOK; runs != tc.runs {
				t.Errorf("%d %s after %v", w.Code, w.Body, s.calls)
			}
			if !tc.runs && (len(s.bodies) != 1 || s.called("CreateRole") != 0) {
				t.Errorf("%d requests, %v", len(s.bodies), s.calls)
			}
			s.settle()
		})
	}
}

func TestSomeRefusalsStayAsTheyAre(t *testing.T) {
	policy := onePolicy(allowIf("*", "*", `{"Bool":{"aws:SecureTransport":"true"}}`))
	group := map[string][]neededPermission{"CreateLogGroup": {{"logs:CreateLogGroup", journalLogs}}, "GetAccessKeyInfo": {{"sts:GetAccessKeyInfo", "*"}}, "CancelUpdateStack": {{"cloudformation:CancelUpdateStack", stageStack}}, "ListBuckets": {{"s3:ListAllMyBuckets", "*"}}}
	for name, tc := range map[string]struct {
		service, operation, body string
		change                   func(*standInStage)
	}{
		"without the feature":                {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { s.routes.standIns = nil }},
		"a session with a policy of its own": {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { s.regrant(func(g *roleGrant) { g.limited = true }) }},
		"a session without its secret":       {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { s.regrant(func(g *roleGrant) { g.secret = "" }) }},
		"a large request":                    {"logs", "CreateLogGroup", `{"x":"` + strings.Repeat("x", repeatedBody) + `"}`, nil},
		"AWS STS":                            {"sts", "", "Action=GetAccessKeyInfo&Version=2011-06-15", nil},
		"a change by AWS CloudFormation":     {"cloudformation", "", "Action=CancelUpdateStack&StackName=s&Version=2010-05-15", nil},
		"Amazon S3":                          {"s3", "", "Action=ListBuckets", func(s *standInStage) { s.routes.external["s3"] = true }},
		"an emulator that evaluates nothing": {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { s.status["SimulateCustomPolicy"] = http.StatusBadRequest }},
		"an emulator that makes no role":     {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { s.status["CreateRole"] = http.StatusBadRequest }},
		"a role that nobody knows any more":  {"logs", "CreateLogGroup", `{}`, func(s *standInStage) { delete(s.roles, "reports") }},
		"a policy about the caller's name": {"logs", "CreateLogGroup", `{}`, func(s *standInStage) {
			role := s.roles["reports"]
			role.inline = onePolicy(allowIf("*", "*", `{"StringEquals":{"aws:PrincipalArn":"x"}}`))
			s.roles["reports"] = role
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, policy, group)
			if tc.change != nil {
				tc.change(s)
			}
			w := s.call(tc.service, tc.operation, tc.body)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "is not authorized to perform") || len(s.bodies) != 1 {
				t.Errorf("%d requests: %d %s", len(s.bodies), w.Code, w.Body)
			}
		})
	}
	stream := repeatStage(t, policy, group)
	r := roleRequest(t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "logs", "CreateLogGroup", `{}`, time.Now())
	r.ContentLength = -1
	w := httptest.NewRecorder()
	if !stream.routes.ForwardEmulatorRole(w, r) || w.Code != http.StatusBadRequest || len(stream.bodies) != 1 {
		t.Errorf("a request of unknown length: %d requests: %d %s", len(stream.bodies), w.Code, w.Body)
	}
	// The same request runs without any of these reasons.
	s := repeatStage(t, policy, group)
	var left time.Duration
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		time.Sleep(left)
		return serve(w, r, operation, form, body)
	}
	if w := s.call("logs", "CreateLogGroup", `{"x":"`+strings.Repeat("x", repeatedBody-8)+`"}`); w.Code != http.StatusOK {
		t.Errorf("%d %s %v", w.Code, w.Body, s.calls)
	}
	s.settle()
	// A request goes on when the session of its caller ends, and does not start again.
	s.regrant(func(g *roleGrant) { g.until = time.Now().Add(100 * time.Millisecond) })
	left = 150 * time.Millisecond
	if w := s.call("logs", "DescribeLogGroups", `{}`); w.Code == http.StatusBadGateway {
		t.Errorf("a request at the end of a session: %d %s", w.Code, w.Body)
	}
	s.regrant(func(g *roleGrant) { g.until = time.Now().Add(100 * time.Millisecond) })
	if w := s.call("logs", "CreateLogGroup", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("a refusal at the end of a session: %d %s", w.Code, w.Body)
	}
	// The session can also end while Tenka makes the other role.
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "CreateRole" {
			time.Sleep(700 * time.Millisecond)
		}
		return serve(w, r, operation, form, body)
	}
	made := s.called("CreateRole")
	s.regrant(func(g *roleGrant) { g.until = time.Now().Add(600 * time.Millisecond) })
	if w := s.call("logs", "CreateLogGroup", `{}`); w.Code != http.StatusBadRequest || s.called("CreateRole") != made+1 {
		t.Errorf("a role for a session that has ended: %d %s, %v", w.Code, w.Body, s.calls)
	}
	s.settle()
}

// regrant changes the session of the caller.
func (s *standInStage) regrant(change func(*roleGrant)) {
	s.routes.roles.mu.Lock()
	defer s.routes.roles.mu.Unlock()
	for id, grant := range s.routes.roles.grants {
		change(&grant)
		s.routes.roles.grants[id] = grant
	}
}

// flushedParts tells when a part of an answer has reached the client.
type flushedParts struct {
	*httptest.ResponseRecorder
	parts chan string
}

func (f flushedParts) FlushError() error {
	f.parts <- f.Body.String()
	return nil
}

func TestTheClientGetsEachPartOfAnAnswerAtOnce(t *testing.T) {
	s := repeatStage(t, onePolicy(allowIf("logs:*", "*", teamOfResource)), nil)
	parts := make(chan string, 9)
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation != "StartLiveTail" {
			return serve(w, r, operation, form, body)
		}
		fmt.Fprint(w, "one ")
		_ = http.NewResponseController(w).Flush()
		select {
		case got := <-parts:
			if got != "one " {
				t.Errorf("got %q first", got)
			}
		case <-time.After(5 * time.Second):
			t.Error("the first part waits for the rest")
		}
		fmt.Fprint(w, "two")
		return true
	}
	w := flushedParts{httptest.NewRecorder(), parts}
	if !s.routes.ForwardEmulatorRole(w, roleRequest(t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "logs", "StartLiveTail", "{}", time.Now())) {
		t.Fatal("the role request was not delegated")
	}
	if w.Code != http.StatusOK || w.Body.String() != "one two" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestTheSecondAnswerIsLost(t *testing.T) {
	s := repeatStage(t, onePolicy(allowIf("*", "*", `{"Bool":{"aws:SecureTransport":"true"}}`)), map[string][]neededPermission{"CreateLogGroup": {{"logs:CreateLogGroup", journalLogs}}})
	serve := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "CreateLogGroup" && strings.Contains(r.Header.Get("Authorization"), standInKey) {
			panic(http.ErrAbortHandler)
		}
		return serve(w, r, operation, form, body)
	}
	if w := s.call("logs", "CreateLogGroup", `{}`); w.Code != http.StatusBadGateway {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	s.settle()
}

func TestARefusalNamesOneActionOnOneResource(t *testing.T) {
	const (
		text = `{"__type":"AccessDeniedException","message":"User: x is not authorized to perform: logs:TagResource on resource: %s because no identity-based policy allows the logs:TagResource action"}`
		xml  = `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>User: x is not authorized to perform: logs:TagResource on resource: * because no identity-based policy allows the logs:TagResource action</Message></Error></ErrorResponse>`
	)
	for name, tc := range map[string]struct {
		status int
		body   string
		want   neededPermission
	}{
		"a code with a namespace":  {400, strings.Replace(fmt.Sprintf(text, "*"), "Access", "com.amazon.coral.service#Access", 1), neededPermission{"logs:TagResource", "*"}},
		"a code as another member": {403, strings.Replace(fmt.Sprintf(text, "*"), "__type", "code", 1), neededPermission{"logs:TagResource", "*"}},
		"a refusal in XML":         {403, xml, neededPermission{"logs:TagResource", "*"}},
		"another code in XML":      {403, strings.Replace(xml, "AccessDenied", "InvocationFailure", 1), neededPermission{}},
		"another code":             {400, strings.Replace(fmt.Sprintf(text, "*"), "AccessDenied", "UserLambdaValidation", 1), neededPermission{}},
		"no code":                  {400, strings.Replace(fmt.Sprintf(text, "*"), "__type", "kind", 1), neededPermission{}},
		"a text":                   {400, "AccessDenied: User: x is not authorized to perform: logs:TagResource on resource: * because no identity-based policy allows the logs:TagResource action", neededPermission{}},
		"a refusal":                {403, fmt.Sprintf(text, journalLogs), neededPermission{"logs:TagResource", journalLogs}},
		"a refusal with 400":       {400, fmt.Sprintf(text, "*"), neededPermission{"logs:TagResource", "*"}},
		"a group with its streams": {400, fmt.Sprintf(text, journalLogs+":*"), neededPermission{"logs:TagResource", journalLogs + ":*"}},
		"everything of a service":  {403, fmt.Sprintf(text, "arn:aws:cloudformation:us-east-1:000000000000:*"), neededPermission{"logs:TagResource", "arn:aws:cloudformation:us-east-1:000000000000:*"}},
		"an action without one":    {403, strings.ReplaceAll(strings.Replace(text, " on resource: %s", "", 1), "logs:TagResource", "cloudwatch:PutMetricData"), neededPermission{"cloudwatch:PutMetricData", ""}},
		"an unclear resource":      {403, fmt.Sprintf(text, ""), neededPermission{}},
		"another status":           {500, fmt.Sprintf(text, journalLogs), neededPermission{}},
		"a success":                {200, fmt.Sprintf(text, journalLogs), neededPermission{}},
		"many resources":           {403, fmt.Sprintf(text, "arn:aws:logs:*"), neededPermission{}},
		"a pattern":                {403, fmt.Sprintf(text, journalLogs+"?"), neededPermission{}},
		"a variable":               {403, fmt.Sprintf(text, journalLogs+"${aws:username}"), neededPermission{}},
		"another action":           {403, strings.Replace(fmt.Sprintf(text, journalLogs), "allows the logs:Tag", "allows the logs:Untag", 1), neededPermission{}},
		"an explicit deny":         {403, strings.Replace(fmt.Sprintf(text, journalLogs), "because no identity-based policy allows the logs:TagResource action", "with an explicit deny in an identity-based policy", 1), neededPermission{}},
		"a boundary":               {403, strings.Replace(fmt.Sprintf(text, journalLogs), "identity-based policy", "permissions boundary", 1), neededPermission{}},
		"a late refusal":           {403, strings.Repeat(" ", refusalBody) + fmt.Sprintf(text, journalLogs), neededPermission{}},
	} {
		resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}
		need, who, refused := missing(resp)
		if need != tc.want || refused != (tc.want != neededPermission{}) || refused != (who == "x") {
			t.Errorf("%s: %v %q %t", name, need, who, refused)
		}
		if left, err := io.ReadAll(resp.Body); err != nil || string(left) != tc.body {
			t.Errorf("%s: %d bytes of the answer are left: %v", name, len(left), err)
		}
	}
	resp := &http.Response{StatusCode: 403, Body: io.NopCloser(io.MultiReader(strings.NewReader("half"), iotest.ErrReader(io.ErrUnexpectedEOF)))}
	if _, _, refused := missing(resp); refused {
		t.Error("half of an answer is a refusal")
	}
	if left, err := io.ReadAll(resp.Body); err != io.ErrUnexpectedEOF || string(left) != "half" {
		t.Errorf("left %q: %v", left, err)
	}
	// The code of some services is only in a header, with a URL after it.
	resp = &http.Response{StatusCode: 403, Header: http.Header{"X-Amzn-Errortype": {"AccessDeniedException:http://internal.amazon.com/coral/"}}, Body: io.NopCloser(strings.NewReader(strings.Replace(fmt.Sprintf(text, "*"), "__type", "kind", 1)))}
	if _, _, refused := missing(resp); !refused {
		t.Error("the header does not count")
	}
}

// Something that a request starts can miss a permission, too. The request must
// not run a second time then.
func TestARefusalInsideOfAnAnswerIsNotRepeated(t *testing.T) {
	const foreign = "arn:aws:sts::000000000000:assumed-role/trigger/trigger"
	policy := onePolicy(allowIf("*", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`))
	for name, tc := range map[string]struct {
		code, first, second string // the sessions that the first and the second answer name
		runs                int
	}{
		"the caller misses a permission":       {"AccessDeniedException", callerSession, "", 2},
		"a function of the request misses it":  {"UserLambdaValidationException", foreign, "", 1},
		"another code about the caller":        {"UserLambdaValidationException", callerSession, "", 1},
		"another session":                      {"AccessDeniedException", foreign, "", 1},
		"another session of the caller's role": {"AccessDeniedException", callerSession + "2", "", 1},
		"another session after the second run": {"AccessDeniedException", callerSession, foreign, 2},
		"the caller after the second run":      {"AccessDeniedException", callerSession, callerSession, 2},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, policy, nil)
			serve, runs := s.more, 0
			s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
				if operation != "AdminConfirmSignUp" {
					return serve(w, r, operation, form, body)
				}
				runs++
				who := []string{tc.first, tc.second}[min(runs, 2)-1]
				if who == "" {
					fmt.Fprint(w, `{}`)
					return true
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"__type":%q,"message":"PostConfirmation failed with error User: %s is not authorized to perform: dynamodb:PutItem on resource: arn:aws:dynamodb:us-east-1:000000000000:table/members%d because no identity-based policy allows the dynamodb:PutItem action."}`, tc.code, who, runs)
				return true
			}
			s.call("cognito-idp", "AdminConfirmSignUp", `{"UserPoolId":"us-east-1_readers","Username":"u"}`)
			s.settle()
			if runs != tc.runs {
				t.Errorf("the request ran %d times", runs)
			}
		})
	}
}

func TestASimulatorRemovesTheRoleOfOneRequest(t *testing.T) {
	s := newStandInStage(t)
	s.set(func() {
		s.made["first"], s.given["first"] = url.Values{"Description": {standInOnce}}, map[string]string{"first": "{}"}
	})
	s.routes.standIns.resume()
	s.settle()
	if s.called("DescribeStacks") != 0 {
		t.Errorf("calls: %v", s.calls)
	}
}

func TestEachOperationStatesItsTagsInOnePlace(t *testing.T) {
	const map1, list1, list2, names = `{"team":"books"}`, `[{"Key":"team","Value":"books"}]`, `[{"TagKey":"team","TagValue":"books"}]`, `["team","year"]`
	small, left := strings.ToLower(list1), maps.Clone(tagForms)
	for operation, member := range map[string]string{
		"bedrock CreateGuardrail": `"tags":` + small, "bedrock CreateInferenceProfile": `"tags":` + small,
		"bedrock TagResource": `"tags":` + small, "bedrock UntagResource": `"tagKeys":` + names,
		"cognito-idp CreateUserPool": `"UserPoolTags":` + map1, "cognito-idp UpdateUserPool": `"UserPoolTags":` + map1,
		"cognito-idp TagResource": `"Tags":` + map1, "cognito-idp UntagResource": `"TagKeys":` + names,
		"dynamodb CreateTable": `"Tags":` + list1, "dynamodb TagResource": `"Tags":` + list1, "dynamodb UntagResource": `"TagKeys":` + names,
		"events PutRule": `"Tags":` + list1, "events TagResource": `"Tags":` + list1, "events UntagResource": `"TagKeys":` + names,
		"kms CreateKey": `"Tags":` + list2, "kms TagResource": `"Tags":` + list2, "kms UntagResource": `"TagKeys":` + names,
		"lambda CreateFunction": `"Tags":` + map1, "lambda TagResource": `"Tags":` + map1,
		"logs CreateLogGroup": `"tags":` + map1, "logs TagLogGroup": `"tags":` + map1, "logs TagResource": `"tags":` + map1,
		"logs UntagLogGroup": `"tags":` + names, "logs UntagResource": `"tagKeys":` + names,
		"secretsmanager CreateSecret": `"Tags":` + list1, "secretsmanager TagResource": `"Tags":` + list1, "secretsmanager UntagResource": `"TagKeys":` + names,
		"ssm PutParameter": `"Tags":` + list1, "ssm AddTagsToResource": `"Tags":` + list1, "ssm RemoveTagsFromResource": `"TagKeys":` + names,
		"states CreateActivity": `"tags":` + small, "states CreateStateMachine": `"tags":` + small, "states TagResource": `"tags":` + small, "states UntagResource": `"tagKeys":` + names,
	} {
		read := func(body string) sentTags {
			service, name, _ := strings.Cut(operation, " ")
			path := map[string]string{
				"bedrock CreateGuardrail": "/guardrails", "bedrock CreateInferenceProfile": "/inference-profiles", "bedrock TagResource": "/tagResource", "bedrock UntagResource": "/untagResource",
				"lambda CreateFunction": "/2015-03-31/functions", "lambda TagResource": "/2017-03-31/tags/arn",
			}[operation]
			r := httptest.NewRequest("POST", "https://127.0.0.1"+path, nil)
			if path == "" {
				r.Header.Set("X-Amz-Target", "Any_1."+name)
			}
			return requestTags(r, service, []byte(body))
		}
		got := read(`{"Name":"x",` + member + `}`)
		want := sentTags{set: provision.Tags{Complete: true, Values: map[string]string{"team": "books"}}}
		if strings.HasSuffix(member, names) {
			want = sentTags{set: provision.Tags{Complete: true, Values: map[string]string{}}, removed: []string{"team", "year"}}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", operation, got)
		}
		for _, other := range []string{`"Tags":` + map1, `"tags":` + map1, `"Tags":` + list1, `"Tags":` + list2, `"tags":` + small, `"TagKeys":` + names, `"tagKeys":` + names, `"tags":` + names, `"UserPoolTags":` + map1, `"TAGS":` + map1} {
			if got := read(`{` + other + `}`); other != member && (got.set.Complete || got.removed != nil) {
				t.Errorf("%s with %s: %+v", operation, other, got)
			}
		}
		if got := read(`{"Name":"x"}`); !got.set.Complete || len(got.set.Values)+len(got.removed) != 0 {
			t.Errorf("%s without tags: %+v", operation, got)
		}
		delete(left, operation)
	}
	if len(left) != 0 {
		t.Errorf("no test for %v", left)
	}
}

func TestUnclearTagsAreUnknown(t *testing.T) {
	ask := func(method, target, operation, body string) sentTags {
		r := httptest.NewRequest(method, target, nil)
		r.Header.Set("X-Amz-Target", "Logs_20140328."+operation)
		return requestTags(r, "logs", []byte(body))
	}
	for _, target := range []string{"/?tagKeys=team", "/?tagging=team", "/?Tags.member.1.Key=a", "/?t%61gKeys=team", "/?x=%zz"} {
		if got := ask("POST", target, "CreateLogGroup", `{}`); got.set.Complete {
			t.Errorf("%s: %+v", target, got)
		}
	}
	if got := ask("POST", "/", "PutLogEvents", `{"":{"team":"books"}}`); len(got.set.Values) != 0 {
		t.Errorf("a member without a name: %+v", got)
	}
	if got := ask("GET", "/?limit=5", "", ""); !got.set.Complete {
		t.Errorf("a request without tags: %+v", got)
	}
	for _, body := range []string{`{"tags":"team"}`, `{"tags":null}`, `{"tags":{"team":1}}`, `{"tags":{"team":null}}`, `{"tags":{"":"a"}}`, `{"tags":{"team":"\ud800"}}`, "{\"tags\":{\"team\":\"\xff\"}}", "{\"tags\":{\"team\xff\":\"a\"}}", "{\"t\xffags\":{}}", `[]`, `{"a":1`, `{"a":1} x`, `null`, `{"tags":{"team":"a"},"tags":{"team":"a"}}`, `{"x":{"y":[{"tagged":1}]}}`} {
		if got := ask("POST", "/", "CreateLogGroup", body); got.set.Complete {
			t.Errorf("%s: %+v", body, got)
		}
	}
	for _, body := range []string{`{"tagKeys":[]}`, `{"tagKeys":null}`, `{"tagKeys":["team",1]}`, `{"tagKeys":["team",null]}`, `{"tagKeys":"team"}`} {
		if got := ask("POST", "/", "UntagResource", body); got.set.Complete || got.removed != nil {
			t.Errorf("%s: %+v", body, got)
		}
	}
	form := tagForm{member: "Tags", key: "Key", value: "Value"}
	for _, list := range []string{`null`, `{}`, `["team"]`, `[{"Key":"team"}]`, `[{"Value":"a"}]`, `[{"Key":"team","Value":"a","Extra":1}]`, `[{"Key":1,"Value":"a"}]`, `[{"Key":"team","value":"a"}]`, `[{"Key":"team","Value":"a"},{"Key":"team","Value":"a"}]`, `[{"Key":"team","Key":"b","Value":"a"}]`, `[{"Key":"","Value":"a"}]`} {
		if got, err := form.values(json.RawMessage(list)); err == nil {
			t.Errorf("%s: %v", list, got)
		}
	}
	if got, err := form.values(json.RawMessage(`[]`)); err != nil || len(got) != 0 {
		t.Errorf("an empty list: %v, %v", got, err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header["X-Amz-Target"] = []string{"Logs_20140328.CreateLogGroup", "Logs_20140328.UntagLogGroup"}
	if got := requestTags(r, "logs", []byte(`{"tags":{"team":"books"}}`)); got.set.Complete {
		t.Errorf("two operations: %+v", got)
	}
	r = httptest.NewRequest("POST", "/", nil)
	if r.Header.Set("X-Amz-Tagging", "team=books"); requestTags(r, "iot", []byte(`{}`)).set.Complete {
		t.Error("tags in a header")
	}
	if got := requestTags(httptest.NewRequest("PUT", "/2015-03-31/functions", nil), "lambda", []byte(`{"Tags":{"team":"books"}}`)); got.set.Complete {
		t.Errorf("another method: %+v", got)
	}
}
