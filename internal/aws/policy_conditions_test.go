package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// judgeConditions evaluates the operators that these tests use as IAM does.
func judgeConditions(entries map[string]contextEntry, conditions []json.RawMessage) ([]bool, error) {
	holds := make([]bool, len(conditions))
	for i, raw := range conditions {
		var condition map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &condition); err != nil {
			return nil, err
		}
		holds[i] = true
		for operator, tests := range condition {
			for key, value := range tests {
				var wanted []string
				if json.Unmarshal(value, &wanted) != nil {
					wanted = []string{""}
					if err := json.Unmarshal(value, &wanted[0]); err != nil {
						return nil, err
					}
				}
				entry, stated := entries[strings.ToLower(key)]
				is := func(value string) bool { return slices.Contains(wanted, value) }
				switch operator {
				case "Null":
					holds[i] = holds[i] && is(fmt.Sprint(!stated))
				case "StringEquals", "Bool":
					holds[i] = holds[i] && stated && is(entry.values[0])
				case "StringNotEquals":
					holds[i] = holds[i] && !(stated && is(entry.values[0]))
				case "ForAllValues:StringEquals":
					holds[i] = holds[i] && !slices.ContainsFunc(entry.values, func(value string) bool { return !is(value) })
				case "ForAnyValue:StringEquals":
					holds[i] = holds[i] && slices.ContainsFunc(entry.values, is)
				default:
					return nil, errors.New(operator)
				}
			}
		}
	}
	return holds, nil
}

// The stack of a library: readers sign in at a pool, and a function writes a log.
const libraryTemplate = `
Parameters: {Team: {Type: String, Default: books}}
Resources:
  Readers: {Type: AWS::Cognito::UserPool, Properties: {UserPoolTags: {team: !Ref Team}}}
  Desk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !Ref Readers}}
  Journal: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: team, Value: !Ref Team}]}}
  Worker: {Type: AWS::Lambda::Function, Properties: {Role: r}}
`

func TestAStackChangeSettlesTheConditionsOfItsPolicies(t *testing.T) {
	const (
		tagged   = `"Condition":{"Null":{"aws:RequestTag/team":"false"}}`
		foreign  = `"Condition":{"StringNotEquals":{"aws:ResourceTag/team":"console"}}`
		existing = `"Condition":{"Null":{"aws:ResourceTag/team":"false"}}`
		fresh    = `"Condition":{"Null":{"aws:RequestTag/team":"false","aws:ResourceTag/team":"true"}}`
		called   = `"Condition":{"ForAnyValue:StringEquals":{"aws:CalledVia":["cloudformation.amazonaws.com"]},"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}`
		address  = `"Condition":{"StringEquals":{"aws:SourceIp":"127.0.0.1"}}`
		logs     = `"Resource":"arn:aws:logs:us-east-1:000000000000:log-group:*"`
	)
	untagged := strings.ReplaceAll(libraryTemplate, "{team: !Ref Team}", "{}")
	untagged = strings.ReplaceAll(untagged, "{Key: team, Value: !Ref Team}", "")
	other := strings.ReplaceAll(libraryTemplate, "Default: books", "Default: films")
	more := libraryTemplate + "  Diary: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: other, Value: x}]}}\n"
	const journal = "Resources: {Journal: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: team, Value: x}]}}}"
	statement := func(effect, actions, rest string) string {
		return `{"Effect":"` + effect + `","Action":` + actions + `,` + rest + `}`
	}
	for name, test := range map[string]struct {
		present, next string
		statements    []string
		want          []string // "Effect resources: actions"
	}{
		"creation with the tags of the new resource": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:CreateUserPool"`, `"Resource":"*",`+tagged)},
			[]string{`Allow Resource "*": cognito-idp:CreateUserPool`}},
		"creation without the tag": {"", untagged, []string{
			statement("Allow", `"cognito-idp:CreateUserPool"`, `"Resource":"*",`+tagged)}, nil},
		"one of two new resources without the tag": {"", more, []string{
			statement("Allow", `["logs:CreateLogGroup","logs:TagResource"]`, logs+`,`+tagged)}, nil},
		"use of the resources": {"", libraryTemplate, []string{
			statement("Allow", `["logs:DeleteLogGroup","LOGS:describeLogGroups"]`, logs+`,`+foreign)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:DeleteLogGroup logs:describeLogGroups`}},
		"use of a resource that the condition leaves out": {"", strings.ReplaceAll(libraryTemplate, "books", "console"), []string{
			statement("Allow", `"logs:DeleteLogGroup"`, logs+`,`+foreign)}, nil},
		"tags of a new resource": {"", libraryTemplate, []string{
			statement("Allow", `"logs:TagResource"`, logs+`,`+fresh), statement("Allow", `"logs:TagResource"`, logs+`,`+existing)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:TagResource`}},
		"new tags of an existing resource need both statements": {libraryTemplate, other, []string{
			statement("Allow", `"logs:TagResource"`, logs+`,`+fresh)}, nil},
		"two statements for the same resources": {libraryTemplate, other, []string{
			statement("Allow", `"logs:TagResource"`, logs+`,`+fresh), statement("Allow", `"logs:TagResource"`, logs+`,`+existing)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:TagResource`}},
		"two statements for different resources": {libraryTemplate, other, []string{
			statement("Allow", `"logs:TagResource"`, logs+`,`+fresh), statement("Allow", `"logs:TagResource"`, `"Resource":"*",`+existing)}, nil},
		"tags that stay": {libraryTemplate, more, []string{
			statement("Allow", `"logs:UntagResource"`, logs+`,"Condition":{"ForAllValues:StringEquals":{"aws:TagKeys":["team"]}}`),
			statement("Allow", `"logs:UntagLogGroup"`, logs+`,`+existing)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:UntagLogGroup`}},
		"an update that changes the tags": {libraryTemplate, untagged, []string{
			statement("Allow", `"logs:DeleteLogGroup"`, logs+`,`+existing)}, nil},
		"deletion": {libraryTemplate, "", []string{
			statement("Allow", `["logs:DeleteLogGroup","logs:CreateLogGroup"]`, logs+`,`+foreign)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:DeleteLogGroup`}},
		"the tags of the pool decide about its client": {"", libraryTemplate, []string{
			statement("Allow", `["cognito-idp:CreateUserPoolClient","cognito-idp:Describe*"]`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*",`+existing)},
			[]string{`Allow Resource "arn:aws:cognito-idp:us-east-1:000000000000:userpool/*": cognito-idp:CreateUserPoolClient cognito-idp:Describe*`,
				`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:CreateUserPoolClient cognito-idp:Describe*`}},
		"creation of any type": {"", libraryTemplate, []string{
			statement("Allow", `["cognito-idp:CreateUserPool*","cognito-idp:CreateGroup"]`, `"Resource":"*",`+tagged)}, nil},
		"a pool outside of the stack": {"", "Resources: {Desk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: us-east-1_x}}}", []string{
			statement("Allow", `"cognito-idp:CreateUserPoolClient"`, `"Resource":"*",`+existing)}, nil},
		"a client alone": {libraryTemplate, libraryTemplate, []string{
			statement("Allow", `"cognito-idp:UpdateUserPoolClient"`, `"Resource":["arn:aws:cognito-idp:*:*:userpool/*"],`+existing)},
			[]string{`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:UpdateUserPoolClient`,
				`Allow Resource ["arn:aws:cognito-idp:*:*:userpool/*"]: cognito-idp:UpdateUserPoolClient`}},
		"all actions of a service": {"", libraryTemplate, []string{
			statement("Allow", `"logs:*"`, logs+`,`+fresh)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:AddTags* logs:Allocate* logs:Create* logs:Import* logs:Register* logs:Request* logs:Run* logs:Tag*`}},
		"part of a verb": {"", libraryTemplate, []string{
			statement("Allow", `["logs:De*","logs:Crea*","logs:Add*","logs:*Group","logs:Filter*","logs:Put*"]`, logs+`,`+existing)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:Delete* logs:Deregister* logs:Describe* logs:Detach*`}},
		"every action": {"", journal, []string{
			statement("Allow", `"*"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"},"Null":{"aws:RequestTag/team":"false","aws:ResourceTag/team":"true","cognito-idp:Key":"true"}}`)},
			[]string{`Allow Resource "*": logs:AddTags* logs:Allocate* logs:Create* logs:Import* logs:Register* logs:Request* logs:Run* logs:Tag*`}},
		"every action with a key that the service can state": {"", journal, []string{
			statement("Allow", `"*"`, `"Resource":"*","Condition":{"Null":{"logs:Key":"true"}}`)}, nil},
		"a role for a function": {"", libraryTemplate, []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"arn:aws:iam::000000000000:role/worker",`+called), statement("Allow", `"iam:CreateRole"`, `"Resource":"*",`+called)},
			[]string{`Allow Resource "arn:aws:iam::000000000000:role/worker": iam:PassRole`}},
		"a role for another service": {"", libraryTemplate + "  Clock: {Type: AWS::Events::Rule, Properties: {RoleArn: r}}\n", []string{
			statement("Allow", `"iam:Pass*"`, `"Resource":"*",`+called)}, nil},
		"a role for an unknown service": {"", libraryTemplate + "  Oven: {Type: AWS::Glue::Job, Properties: {Role: r}}\n", []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+called)}, nil},
		"the tags of a role": {"", libraryTemplate, []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+foreign)}, nil},
		"a key that nobody can state": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:CreateUserPool"`, `"Resource":"*",`+address)}, nil},
		"services that see the whole request": {"", libraryTemplate, []string{
			statement("Allow", `["lambda:CreateFunction","s3:GetObject","sqs:CreateQueue"]`, `"Resource":"*",`+called)}, nil},
		"a refusal for every resource": {"", libraryTemplate, []string{
			statement("Deny", `"logs:DeleteLogGroup"`, `"NotResource":"a",`+existing), statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DescribeLogGroups`, `Deny NotResource "a": logs:DeleteLogGroup`}},
		"a refusal that never applies": {"", libraryTemplate, []string{
			statement("Deny", `"logs:*"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/team":"console"}}`), statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DescribeLogGroups`}},
		"a refusal for some resources": {"", more, []string{
			statement("Deny", `"logs:DeleteLogGroup"`, `"Resource":"*",`+existing), statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`),
			statement("Allow", `"cognito-idp:DescribeUserPool"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": cognito-idp:DescribeUserPool`}},
		"a refusal that nobody can decide": {"", libraryTemplate, []string{
			statement("Deny", `"logs:DeleteLogGroup"`, `"Resource":"*",`+address), statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)}, nil},
		"a refusal for any verb": {"", libraryTemplate, []string{
			statement("Deny", `"logs:*Group"`, `"Resource":"*",`+existing), statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+fresh)}, nil},
		"a refusal for any verb that never applies": {"", libraryTemplate, []string{
			statement("Deny", `["logs:*Group","l*:Create*"]`, `"Resource":"*","Condition":{"Null":{"aws:PrincipalArn":"true"}}`), statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+fresh)},
			[]string{`Allow Resource "*": logs:CreateLogGroup`}},
		"a refusal for any service": {"", libraryTemplate, []string{
			statement("Deny", `"l*:Create*"`, `"Resource":"*",`+existing), statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+fresh)}, nil},
		"a refusal of roles for other actions": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"iam:CreateRole","Resource":"*",` + address + `}`, statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+called)}, nil},
		"a refusal for an operation that nobody can allow": {"", libraryTemplate, []string{
			statement("Deny", `["logs:BatchGet","s3:*Object"]`, `"Resource":"*",`+address), statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+fresh)},
			[]string{`Allow Resource "*": logs:CreateLogGroup`}},
		"a refusal for requests that do not happen": {"", libraryTemplate, []string{
			statement("Deny", `"logs:UntagResource"`, `"Resource":"*",`+address), statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+fresh)},
			[]string{`Allow Resource "*": logs:CreateLogGroup`}},
		"a refusal for all other actions": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"logs:DescribeLogGroups","Resource":"*",` + existing + `}`, statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)}, nil},
		"such a refusal that never applies": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"logs:DescribeLogGroups","Resource":"*","Condition":{"Null":{"aws:PrincipalArn":"true"}}}`, statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DescribeLogGroups`}},
		"such a refusal that nobody can decide": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"logs:DescribeLogGroups","Resource":"*",` + address + `}`, statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)}, nil},
		"a permission for all other actions": {"", libraryTemplate, []string{
			`{"Effect":"Allow","NotAction":"iam:*","Resource":"*",` + address + `}`, statement("Allow", `"logs:DescribeLogGroups"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DescribeLogGroups`}},
		"an unconditional permission in every pool": {"", libraryTemplate, []string{
			statement("Allow", `["cognito-idp:*","logs:*"]`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`), statement("Deny", `"*"`, `"Resource":["a","arn:aws:cognito-idp:us-east-1:*"]`)},
			[]string{`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:*`, `Deny Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": *`}},
		"an unconditional permission for one pool": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a"`), statement("Allow", `"cognito-idp:*"`, `"NotResource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`),
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:eu-west-1:000000000000:userpool/*"`), statement("Allow", `"cognito-idp:*"`, `"Resource":"*"`)}, nil},
		"a stack without pools": {"", journal, []string{
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`)}, nil},
	} {
		subjects := func(template string) []provision.Subject {
			if template == "" {
				return nil
			}
			found, err := subjectsOf([]byte(template), "us-east-1", "library", nil, nil, nil)
			if err != nil {
				t.Fatal(name, err)
			}
			return found
		}
		statements, err := roleStatements(`{"Version":"2012-10-17","Statement":[` + strings.Join(test.statements, ",") + `]}`)
		if err != nil {
			t.Fatal(name, err)
		}
		caller := callerContext("us-east-1", rolePrincipal{arn: reportsRole, forwarded: true}, emulatorRole{Tags: &list[roleTag]{}})
		document, err := settledStatements(statements, stackViews(caller, subjects(test.present), subjects(test.next)), "us-east-1", "000000000000", judgeConditions)
		if err != nil {
			t.Fatal(name, err)
		}
		var got []string
		if document != "" {
			var policy struct {
				Version   string
				Statement []struct {
					Effect                string
					Action                []string
					Resource, NotResource json.RawMessage
				}
			}
			if err := json.Unmarshal([]byte(document), &policy); err != nil || policy.Version != "2012-10-17" || len(policy.Statement) == 0 {
				t.Fatal(name, document, err)
			}
			for _, s := range policy.Statement {
				resources := "Resource " + string(s.Resource)
				if s.Resource == nil {
					resources = "NotResource " + string(s.NotResource)
				}
				got = append(got, s.Effect+" "+resources+": "+strings.Join(s.Action, " "))
			}
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\ngot  %s\nwant %s", name, strings.Join(got, "\n     "), strings.Join(test.want, "\n     "))
		}
	}
}

func TestStatementsNameTheirConditionKeys(t *testing.T) {
	statements, err := roleStatements(`{"Statement":{"Effect":"Allow","Action":"a:B","Resource":"arn:${aws:PrincipalTag/Team, 'x'}:${*}","Condition":{"StringLike":{"aws:RequestTag/Name":["${aws:username}*","${$}"]},"Null":{"s3:Prefix":"true"}}}}`)
	if err != nil || len(statements) != 1 {
		t.Fatal(statements, err)
	}
	if want := []string{"aws:principaltag/team", "aws:requesttag/name", "aws:username", "s3:prefix"}; !reflect.DeepEqual(statements[0].keys, want) {
		t.Error(statements[0].keys)
	}
	for name, document := range map[string]string{"no JSON": "{", "a statement of another form": `{"Statement":[1]}`} {
		if _, err := roleStatements(document); err == nil {
			t.Error(name)
		}
	}
}

func TestAConditionThatCannotBeEvaluatedStopsTheChange(t *testing.T) {
	subjects, err := subjectsOf([]byte(libraryTemplate), "us-east-1", "library", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	statements, err := roleStatements(`{"Statement":[{"Effect":"Allow","Action":"logs:*","Resource":"*","Condition":{"Null":{"aws:TagKeys":"false"}}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	broken := errors.New("no answer")
	_, err = settledStatements(statements, stackViews(map[string]contextEntry{}, nil, subjects), "us-east-1", "000000000000", func(map[string]contextEntry, []json.RawMessage) ([]bool, error) { return nil, broken })
	if !errors.Is(err, broken) {
		t.Error(err)
	}
}
