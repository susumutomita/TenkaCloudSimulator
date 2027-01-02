package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// settledFor returns the statements that a role gets for a change of a stack, as
// "Effect resources: actions".
func settledFor(t *testing.T, region, version, present, next string, statements []string) []string {
	t.Helper()
	subjects := func(template string) []provision.Subject {
		if template == "" {
			return nil
		}
		found, err := subjectsOf([]byte(template), region, "library", nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	read, err := roleStatements(`{"Version":"` + version + `","Statement":[` + strings.Join(statements, ",") + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	caller := callerContext(region, rolePrincipal{arn: reportsRole, forwarded: true}, emulatorRole{Tags: &list[roleTag]{}})
	document, err := settledStatements(read, stackViews(caller, subjects(present), subjects(next)), "", region, "000000000000", judgeConditions)
	if err != nil {
		t.Fatal(err)
	}
	if document == "" {
		return nil
	}
	var policy struct {
		Version   string
		Statement []struct {
			Effect                string
			Action                []string
			Resource, NotResource json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(document), &policy); err != nil || policy.Version != "2012-10-17" || len(policy.Statement) == 0 {
		t.Fatal(document, err)
	}
	var got []string
	for _, s := range policy.Statement {
		resources := "Resource " + string(s.Resource)
		if s.Resource == nil {
			resources = "NotResource " + string(s.NotResource)
		}
		got = append(got, s.Effect+" "+resources+": "+strings.Join(s.Action, " "))
	}
	slices.Sort(got)
	return got
}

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
	const (
		everyPool = `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`
		onePool   = `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a"`
		parts     = `Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*"`
	)
	const (
		here    = `"Condition":{"StringEquals":{"aws:ResourceAccount":"000000000000"}}`
		prod    = `"Condition":{"StringEquals":{"aws:RequestTag/env":"prod"}}`
		vault   = "Resources:\n  Own: {Type: AWS::SecretsManager::Secret, Properties: {Tags: [{Key: team, Value: books}]}}\n"
		copied  = "  Copy: {Type: AWS::SSM::Parameter, Properties: {Type: String, Value: '{{resolve:secretsmanager:films/db}}'}}\n"
		books   = "Resources:\n  Late: {Type: AWS::CloudWatch::Alarm, Properties: {Tags: [{Key: team, Value: books}]}}\n"
		key     = "Resources:\n  Key: {Type: AWS::KMS::Key, Properties: {Tags: [{Key: team, Value: books}]}}\n"
		shelves = "  Books: {Type: AWS::DynamoDB::Table, Properties: {Tags: [{Key: team, Value: books}]}}\n" +
			"  Journal: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: team, Value: books}]}}\n  Bus: {Type: AWS::Events::EventBus, Properties: {Tags: [{Key: team, Value: books}]}}\n"
		home      = `"Condition":{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`
		forwarded = `"Condition":{"Bool":{"aws:ViaAWSService":"true"}}`
		variable  = `"Resource":"arn:aws:logs:*:*:log-group:/${aws:PrincipalTag/team}/audit*"`
		twoPools  = `
Resources:
  Dev: {Type: AWS::Cognito::UserPool, Properties: {UserPoolTags: {env: dev}}}
  Prod: {Type: AWS::Cognito::UserPool, Properties: {UserPoolTags: {env: prod}}}
  DevDesk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !Ref Dev}}
  ProdDesk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !Ref Prod}}
`
	)
	const (
		gate    = "Resources:\n  Gate: {Type: AWS::WAFv2::WebACL, Properties: {Name: gate, Scope: CLOUDFRONT}}\n"
		ownGate = `"Resource":["arn:aws:wafv2:us-east-1:000000000000:global/webacl/gate/*"]`
		named   = `Resource "arn:aws:wafv2:us-east-1:000000000000:web-acl/gate"`
	)
	untagged := strings.ReplaceAll(libraryTemplate, "{team: !Ref Team}", "{}")
	untagged = strings.ReplaceAll(untagged, "{Key: team, Value: !Ref Team}", "")
	other := strings.ReplaceAll(libraryTemplate, "Default: books", "Default: films")
	more := libraryTemplate + "  Diary: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: other, Value: x}]}}\n"
	const journal = "Resources: {Journal: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: team, Value: x}]}}}"
	pool := func(tags string) string {
		return "Resources: {Readers: {Type: AWS::Cognito::UserPool, Properties: {UserPoolTags: {" + tags + "}}}}"
	}
	alarm := func(env string) string {
		return "Resources: {Late: {Type: AWS::CloudWatch::Alarm, Properties: {Tags: [{Key: env, Value: " + env + "}]}}}"
	}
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
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:DeleteLogGroup logs:DescribeLogGroups`}},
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
			[]string{`Allow Resource "arn:aws:cognito-idp:us-east-1:000000000000:userpool/*": cognito-idp:CreateUserPoolClient cognito-idp:DescribeUserPool cognito-idp:DescribeUserPoolClient`,
				`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:CreateUserPoolClient cognito-idp:DescribeUserPool cognito-idp:DescribeUserPoolClient`}},
		"creation of any type": {"", libraryTemplate, []string{
			statement("Allow", `["cognito-idp:CreateUserPool*","cognito-idp:CreateGroup"]`, `"Resource":"*",`+tagged)},
			[]string{`Allow Resource "*": cognito-idp:CreateUserPool`}},
		"a pool outside of the stack": {"", "Resources: {Desk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: us-east-1_x}}}", []string{
			statement("Allow", `"cognito-idp:CreateUserPoolClient"`, `"Resource":"*",`+existing)}, nil},
		"a client alone": {libraryTemplate, libraryTemplate, []string{
			statement("Allow", `"cognito-idp:UpdateUserPoolClient"`, `"Resource":["arn:aws:cognito-idp:*:*:userpool/*"],`+existing)},
			[]string{`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:UpdateUserPoolClient`,
				`Allow Resource ["arn:aws:cognito-idp:*:*:userpool/*"]: cognito-idp:UpdateUserPoolClient`}},
		"a new web ACL has another name in the emulator": {"", gate + "  Hosts: {Type: AWS::WAFv2::IPSet, Properties: {Name: hosts, Scope: REGIONAL}}\n", []string{
			statement("Allow", `"wafv2:CreateWebACL"`, ownGate), statement("Allow", `"wafv2:CreateIPSet"`, `"Resource":"arn:aws:wafv2:us-east-1:*:regional/ipset/*"`),
			statement("Deny", `"wafv2:TagResource"`, `"Resource":"arn:aws:wafv2:us-east-1:000000000000:global/webacl/gate/0*"`)},
			[]string{"Allow " + named + ": wafv2:CreateWebACL", `Allow Resource "arn:aws:wafv2:us-east-1:000000000000:ip-set/hosts": wafv2:CreateIPSet`, "Deny " + named + ": wafv2:TagResource"}},
		"a new web ACL that the role may not create": {"", gate, []string{
			statement("Allow", `"wafv2:CreateWebACL"`, `"Resource":["arn:aws:wafv2:us-east-1:000000000000:global/webacl/door/*","arn:aws:wafv2:us-east-1:000000000000:regional/webacl/gate/*"]`)}, nil},
		"a web ACL that exists has its ARN": {gate, gate, []string{statement("Allow", `"wafv2:UpdateWebACL"`, ownGate)}, nil},
		"a web ACL that loses its name":     {gate, strings.Replace(gate, "Name: gate, ", "", 1), []string{statement("Allow", `"wafv2:UpdateWebACL"`, ownGate)}, nil},
		"all actions of a service": {"", libraryTemplate, []string{
			statement("Allow", `"logs:*"`, logs+`,`+fresh)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:CreateLogGroup logs:TagLogGroup logs:TagResource`}},
		"part of a verb": {"", libraryTemplate, []string{
			statement("Allow", `["logs:De*","logs:Crea*","logs:Add*","logs:*Group","logs:Filter*","logs:Put*"]`, logs+`,`+existing)},
			[]string{`Allow Resource "arn:aws:logs:us-east-1:000000000000:log-group:*": logs:DeleteDataProtectionPolicy logs:DeleteLogGroup logs:DeleteRetentionPolicy logs:ListTagsLogGroup logs:PutBearerTokenAuthentication logs:PutDataProtectionPolicy logs:PutLogGroupDeletionProtection logs:PutRetentionPolicy`}},
		"every action": {"", journal, []string{
			statement("Allow", `"*"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"},"Null":{"aws:RequestTag/team":"false","aws:ResourceTag/team":"true","cognito-idp:Key":"true"}}`)},
			[]string{`Allow Resource "*": logs:CreateLogGroup logs:TagLogGroup logs:TagResource`}},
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
			statement("Deny", `"logs:DeleteLogGroup"`, `"NotResource":"a",`+existing), statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:ListTagsForResource`, `Deny NotResource "a": logs:DeleteLogGroup`}},
		"a refusal that never applies": {"", libraryTemplate, []string{
			statement("Deny", `"logs:*"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/team":"console"}}`), statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:ListTagsForResource`}},
		"refusals that cover each other": {"", libraryTemplate, []string{
			statement("Deny", `["logs:Delete*","logs:Delete?*","logs:delete**","logs:Put*p","logs:Put??","logs:PutLogGroup"]`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`), statement("Allow", `["logs:Delete*","logs:Put*"]`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`)},
			[]string{`Allow Resource "*": logs:Delete* logs:Put*`, `Deny Resource "*": logs:Delete* logs:Put*p logs:Put??`}},
		"a refusal for some resources": {"", more, []string{
			statement("Deny", `"logs:DeleteLogGroup"`, `"Resource":"*",`+existing), statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`),
			statement("Allow", `"cognito-idp:DescribeUserPool"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": cognito-idp:DescribeUserPool`}},
		"a refusal that nobody can decide": {"", libraryTemplate, []string{
			statement("Deny", `"logs:DeleteLogGroup"`, `"Resource":"*",`+address), statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)}, nil},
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
			`{"Effect":"Deny","NotAction":"logs:ListTagsForResource","Resource":"*",` + existing + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)}, nil},
		"such a refusal that never applies": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"logs:ListTagsForResource","Resource":"*","Condition":{"Null":{"aws:PrincipalArn":"true"}}}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:ListTagsForResource`}},
		"such a refusal that nobody can decide": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":"logs:ListTagsForResource","Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)}, nil},
		"a permission for all other actions": {"", libraryTemplate, []string{
			`{"Effect":"Allow","NotAction":"iam:*","Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:ListTagsForResource`}},
		"an unconditional permission in every pool": {"", libraryTemplate, []string{
			statement("Allow", `["cognito-idp:*","logs:*"]`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`), statement("Deny", `"*"`, `"Resource":["a","arn:aws:cognito-idp:us-east-1:*"]`)},
			[]string{`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:*`, `Deny Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": *`}},
		"an unconditional permission for one pool": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a"`), statement("Allow", `"cognito-idp:*"`, `"NotResource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`),
			statement("Allow", `"cognito-idp:*"`, `"Resource":["arn:aws:cognito-idp:us-east-1:000000000000:userpool/?","arn:aws:cognito-idp:us-east-1:000000000000:userpool/","arn:aws:cognito-idp:us-east-1:000000000000:USERPOOL/*","arn:aws:cognito-idp:us-east-1:*0???????????"]`),
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:eu-west-1:000000000000:userpool/*"`), statement("Allow", `"cognito-idp:*"`, `"Resource":"*"`)}, nil},
		"a refusal for one pool stops its action for the parts of every pool": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `["cognito-idp:CreateUserPoolClient","cog*:DeleteGroup","logs:*"]`, onePool)},
			[]string{`Allow ` + parts + `: cognito-idp:*`, `Deny ` + parts + `: cog*:DeleteGroup cognito-idp:CreateUserPoolClient`}},
		"refusals for one pool that cover each other": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `["cognito-idp:Delete*","cognito-idp:Delete?*"]`, onePool)},
			[]string{`Allow ` + parts + `: cognito-idp:*`, `Deny ` + parts + `: cognito-idp:Delete*`}},
		"a refusal for every pool but one": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:DeleteGroup"`, strings.Replace(onePool, "Resource", "NotResource", 1)),
			statement("Deny", `"cognito-idp:CreateGroup"`, strings.Replace(everyPool, "Resource", "NotResource", 1))},
			[]string{`Allow ` + parts + `: cognito-idp:*`, `Deny ` + parts + `: cognito-idp:DeleteGroup`}},
		"refusals that cover some pools and parts": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:DeleteGroup"`, strings.Replace(strings.Replace(everyPool, "Resource", "NotResource", 1), "*", "?", 1)),
			statement("Deny", `"cognito-idp:CreateGroup"`, `"Resource":["arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a","arn:aws:cognito:us-east-1:000000000000:user-pool-?","arn:aws:cognito:us-east-1:000000000000:USER-POOL-*"]`)},
			[]string{`Allow ` + parts + `: cognito-idp:*`, `Deny ` + parts + `: cognito-idp:CreateGroup cognito-idp:DeleteGroup`}},
		"a refusal for one pool that covers all parts": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:CreateGroup"`, `"Resource":["arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a","arn:aws:cognito:us-*:user-pool-*"]`)},
			[]string{`Allow ` + parts + `: cognito-idp:*`}},
		"a refusal of all but some actions for one pool": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:CreateGroup"`, everyPool), `{"Effect":"Deny","NotAction":"cognito-idp:Describe*",` + onePool + `}`},
			[]string{`Allow ` + parts + `: cognito-idp:CreateGroup`, `Deny ` + parts + `: cognito-idp:*`}},
		"a refusal for a pool that a variable names": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:CreateGroup"`, `"Resource":"arn:aws:cognito-idp:${aws:RequestedRegion}:*:userpool/x"`)}, nil},
		"such a refusal for requests that do not happen": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:UntagResource"`, `"Resource":"arn:aws:cognito-idp:${aws:RequestedRegion}:*:userpool/x"`)},
			[]string{`Allow ` + parts + `: cognito-idp:*`, `Deny ` + parts + `: cognito-idp:UntagResource`}},
		"a refusal for the clients of some pools": {"", twoPools, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:CreateUserPoolClient"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/env":"prod"}}`)}, nil},
		"a refusal of everything that nobody can decide": {"", twoPools, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"*"`, `"Resource":"*","Condition":{"DateLessThan":{"aws:TokenIssueTime":"2026-12-23T00:00:00Z"}}`)}, nil},
		"a refusal for resources that a variable names": {libraryTemplate, "", []string{
			statement("Allow", `"logs:*"`, `"Resource":"*",`+existing), statement("Deny", `"logs:DeleteLogGroup"`, variable)}, nil},
		"a refusal for all resources but those that a variable names": {libraryTemplate, "", []string{
			statement("Allow", `"logs:*"`, `"Resource":"*",`+existing), statement("Deny", `"logs:DeleteLogGroup"`, strings.Replace(variable, "Resource", "NotResource", 1))}, nil},
		"a refusal with a condition for resources that a variable names": {libraryTemplate, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"Resource":"*",`+existing), statement("Deny", `"logs:DeleteLogGroup"`, variable+`,`+existing)}, nil},
		"such a refusal whose condition does not hold": {libraryTemplate, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"Resource":"*",`+existing), statement("Deny", `"logs:DeleteLogGroup"`, variable+`,"Condition":{"Null":{"aws:RequestedRegion":"true"}}`)},
			[]string{`Allow Resource "*": logs:DeleteLogGroup`}},
		"a refusal for a resource with an asterisk in its name": {libraryTemplate, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"Resource":"*",`+existing), statement("Deny", `"logs:DeleteLogGroup"`, `"Resource":"arn:aws:logs:*:*:log-group:${*}"`)},
			[]string{`Allow Resource "*": logs:DeleteLogGroup`}},
		"a refusal of roles that a variable names": {"", libraryTemplate, []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+called), statement("Deny", `"iam:PassRole"`, `"Resource":"arn:aws:iam::*:role/${aws:PrincipalTag/team}"`)}, nil},
		"a refusal that leaves out names of one letter": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":["logs:?","logs:","logs:??*","l*s:?"],"Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)}, nil},
		"a refusal that leaves out long names": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":["logs:","logs:` + strings.Repeat("?", 99) + `"],"Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)}, nil},
		"a refusal that leaves out every name": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":["iam:*","l?g*"],"Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:ListTagsForResource`}},
		"a refusal for other services": {"", libraryTemplate, []string{
			`{"Effect":"Deny","NotAction":["iam:*","LOGS:*"],"Resource":"*",` + address + `}`, statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*",`+existing),
			statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+called), statement("Allow", `"cognito-idp:DescribeUserPool"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": iam:PassRole logs:ListTagsForResource`}},
		"a refusal for one pool that is about other services": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), `{"Effect":"Deny","NotAction":"cognito-idp:*",` + onePool + `}`},
			[]string{`Allow ` + parts + `: cognito-idp:*`}},
		"refusals that are about no pool of the Region": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"*"`, `"Resource":["arn:aws:s3:::shelf/*","arn:aws:cognito-idp:eu-west-1:000000000000:userpool/*"]`),
			statement("Deny", `"cognito-idp:DeleteGroup"`, `"Resource":"*"`)},
			[]string{`Allow ` + parts + `: cognito-idp:*`}},
		"a refusal for one pool without a permission to repeat": {"", libraryTemplate, []string{
			statement("Allow", `"*"`, `"Resource":"*"`), statement("Deny", `"cognito-idp:CreateGroup"`, onePool)}, nil},
		"a conditional permission in every pool with a refusal for one": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:CreateUserPoolClient"`, everyPool+`,`+existing), statement("Deny", `"cognito-idp:CreateUserPoolClient"`, onePool)},
			[]string{`Allow Resource "arn:aws:cognito-idp:us-east-1:000000000000:userpool/*": cognito-idp:CreateUserPoolClient`,
				`Allow ` + parts + `: cognito-idp:CreateUserPoolClient`, `Deny ` + parts + `: cognito-idp:CreateUserPoolClient`}},
		"an unconditional permission next to a refusal that nobody can decide": {"", libraryTemplate, []string{
			statement("Allow", `"cognito-idp:*"`, everyPool), statement("Deny", `"cognito-idp:CreateUserPoolClient"`, `"Resource":"*",`+address)}, nil},
		"the value of a foreign secret": {"", vault + copied, []string{
			statement("Allow", `["secretsmanager:GetSecretValue","secretsmanager:DeleteSecret"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": secretsmanager:DeleteSecret`}},
		"the value of a foreign secret in the present template": {vault + copied, "", []string{
			statement("Allow", `["secretsmanager:GetSecretValue","secretsmanager:DeleteSecret"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": secretsmanager:DeleteSecret`}},
		"a secret of the stack alone": {"", vault, []string{
			statement("Allow", `["secretsmanager:GetSecretValue","secretsmanager:DeleteSecret"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": secretsmanager:DeleteSecret secretsmanager:GetSecretValue`}},
		"a refusal to read some secrets": {"", vault + copied, []string{
			statement("Allow", `"secretsmanager:DeleteSecret"`, `"Resource":"*",`+existing), statement("Deny", `"secretsmanager:Get*"`, `"Resource":"*",`+foreign)}, nil},
		"a value from any place in this account": {"", vault + copied, []string{
			statement("Allow", `"secretsmanager:GetSecretValue"`, `"Resource":"*",`+here)}, nil},
		"a value with a condition on the caller": {"", journal + "\nParameters: {Key: {Type: 'AWS::SSM::Parameter::Value<String>', Default: /films/key}}", []string{
			statement("Allow", `["ssm:GetParameters","sqs:GetQueueUrl"]`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`)},
			[]string{`Allow Resource "*": ssm:GetParameters`}},
		"a secret that the value of a parameter can name": {"", vault + "Parameters: {Key: {Type: 'AWS::SSM::Parameter::Value<String>', Default: /films/key}}", []string{
			statement("Allow", `["secretsmanager:GetSecretValue","secretsmanager:DeleteSecret"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": secretsmanager:DeleteSecret`}},
		"a pool that gets a tag which is refused": {pool("team: books"), pool("team: books, env: prod"), []string{
			statement("Allow", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+existing), statement("Deny", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+prod)}, nil},
		"a pool that has such a tag": {pool("team: books, env: prod"), pool("team: books, env: prod"), []string{
			statement("Allow", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+existing), statement("Deny", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+prod)}, nil},
		"a pool that gets another tag": {pool("team: books"), pool("team: books, env: dev"), []string{
			statement("Allow", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+existing), statement("Deny", `"cognito-idp:UpdateUserPool"`, `"Resource":"*",`+prod)},
			[]string{`Allow Resource "*": cognito-idp:UpdateUserPool`}},
		"an alarm that loses a tag": {alarm("prod"), alarm("dev"), []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`),
			statement("Deny", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/env":"prod","aws:RequestTag/env":"dev"}}`)}, nil},
		"tags that a rollback sets again": {other, libraryTemplate, []string{
			statement("Allow", `"logs:TagResource"`, `"Resource":"*","Condition":{"StringEquals":{"aws:RequestTag/team":"books"}}`)}, nil},
		"tags that a rollback removes": {libraryTemplate, other, []string{
			statement("Allow", `"logs:UntagResource"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/team":"books"}}`)}, nil},
		"a role for a server": {"", libraryTemplate + "  Guest: {Type: AWS::EC2::Instance, Properties: {IamInstanceProfile: admin}}\n", []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*",`+called)}, nil},
		"an operation that creates two types": {"", `
Resources:
  Books: {Type: AWS::DynamoDB::Table, Properties: {Tags: [{Key: team, Value: books}]}}
  Films: {Type: AWS::DynamoDB::GlobalTable, Properties: {TableName: films}}
`, []string{statement("Allow", `"dynamodb:CreateTable"`, `"Resource":"*",`+tagged)}, nil},
		"a time": {"", libraryTemplate, []string{
			statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*","Condition":{"Null":{"aws:CurrentTime":"false"}}`),
			statement("Allow", `"logs:ListTagsForResource"`, `"Resource":"*","Condition":{"Null":{"aws:EpochTime":"false"}}`)}, nil},
		"a topic of the stack": {"", "Resources: {News: {Type: AWS::SNS::Topic}, Reader: {Type: AWS::SNS::Subscription, Properties: {TopicArn: !Ref News}}}", []string{
			statement("Allow", `"sns:Subscribe"`, `"Resource":"*",`+here)},
			[]string{`Allow Resource "*": sns:Subscribe`}},
		"a topic that can be in another account": {"", "Resources: {News: {Type: AWS::SNS::Topic}, Reader: {Type: AWS::SNS::Subscription, Properties: {TopicArn: 'arn:aws:sns:us-east-1:111111111111:news'}}}", []string{
			statement("Allow", `"sns:Subscribe"`, `"Resource":"*",`+here)}, nil},
		"a pattern with an operation that has no tags in its request": {"", key, []string{
			statement("Allow", `["kms:Create*","kms:TagResource"]`, `"Resource":"*",`+tagged)},
			[]string{`Allow Resource "*": kms:CreateKey kms:TagResource`}},
		"such an operation": {"", key + shelves, []string{
			statement("Allow", `["kms:CreateGrant","logs:CreateLogDelivery","dynamodb:CreateBackup","dynamodb:CreateTableReplica","events:CreateConnection"]`, `"Resource":"*",`+tagged)}, nil},
		"operations on the whole service": {"Resources:\n" + shelves, "", []string{
			statement("Allow", `["logs:De*","events:Remove*","dynamodb:ListTables"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DeleteDataProtectionPolicy logs:DeleteLogGroup logs:DeleteRetentionPolicy`}},
		"operations on the whole service without a tag": {"Resources:\n" + shelves, "", []string{
			statement("Allow", `["logs:DescribeL*","events:Remove*","dynamodb:ListTables"]`, `"Resource":"*",`+foreign)},
			[]string{`Allow Resource "*": dynamodb:ListTables events:RemovePermission logs:DescribeLogGroups`}},
		"a zone whose tags no request tells": {"", "Resources: {Zone: {Type: AWS::Route53::HostedZone, Properties: {HostedZoneTags: [{Key: team, Value: books}]}}}", []string{
			statement("Allow", `"route53:*"`, `"Resource":"*",`+tagged)}, nil},
		"a pattern whose condition does not depend on the operation": {"", key, []string{
			statement("Allow", `["kms:Create*","kms:DescribeKey","kms:Generate*"]`, `"Resource":"*","Condition":{"ForAnyValue:StringEquals":{"aws:CalledVia":"cloudformation.amazonaws.com"},"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)},
			[]string{`Allow Resource "*": kms:Create* kms:DescribeKey`}},
		"a pattern for requests from CloudFormation alone": {"", key + shelves, []string{
			statement("Allow", `"kms:Create*"`, `"Resource":"*","Condition":{"ForAllValues:StringEquals":{"aws:CalledVia":["cloudformation.amazonaws.com"]}}`),
			statement("Allow", `"logs:Create*"`, `"Resource":"*","Condition":{"StringEquals":{"aws:CalledViaLast":"cloudformation.amazonaws.com"}}`)},
			[]string{`Allow Resource "*": kms:CreateKey logs:CreateLogGroup`}},
		"a refusal that can hold for another operation": {"", key, []string{
			statement("Allow", `"kms:Create*"`, `"Resource":"*",`+forwarded), statement("Deny", `"kms:Create*"`, `"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/env":"prod"}}`)},
			[]string{`Allow Resource "*": kms:CreateKey`}},
		"a refusal for all other actions that can hold for another operation": {"", key, []string{
			statement("Allow", `"kms:Create*"`, `"Resource":"*",`+forwarded), `{"Effect":"Deny","NotAction":"kms:List*","Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/env":"prod"}}}`},
			[]string{`Allow Resource "*": kms:CreateKey`}},
		"a refusal for the whole service that can hold": {"", key, []string{
			statement("Allow", `"kms:ListKeys"`, `"Resource":"*",`+forwarded), statement("Deny", `"kms:List*"`, `"Resource":"*",`+strings.Replace(foreign, "console", "books", 1))}, nil},
		"a refusal for one operation of the stack alone": {"", key, []string{
			statement("Allow", `"kms:Create*"`, `"Resource":"*",`+forwarded), statement("Deny", `"kms:CreateKey"`, `"Resource":"*","Condition":{"StringEquals":{"aws:RequestTag/env":"prod"}}`)},
			[]string{`Allow Resource "*": kms:Create*`}},
		"an alarm that another service can create": {"", books + "  Reads: {Type: AWS::ApplicationAutoScaling::ScalableTarget}\n", []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*","Condition":{"Bool":{"aws:ViaAWSService":"true"}}`), statement("Allow", `["cloudwatch:DeleteAlarms","cloudwatch:DescribeAlarms"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": cloudwatch:PutMetricAlarm`}},
		"a refusal for all other actions that can hold for such an alarm": {"", books + "  Reads: {Type: AWS::ApplicationAutoScaling::ScalableTarget}\n", []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+forwarded), `{"Effect":"Deny","NotAction":"cloudwatch:List*","Resource":"*","Condition":{"StringEquals":{"aws:RequestTag/env":"prod"}}}`}, nil},
		"the same refusal without such an alarm": {"", books, []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+forwarded), `{"Effect":"Deny","NotAction":"cloudwatch:List*","Resource":"*","Condition":{"StringEquals":{"aws:RequestTag/env":"prod"}}}`},
			[]string{`Allow Resource "*": cloudwatch:PutMetricAlarm`}},
		"an alarm of the stack alone": {"", books, []string{
			statement("Allow", `["cloudwatch:DeleteAlarms","cloudwatch:DescribeAlarms"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": cloudwatch:DeleteAlarms cloudwatch:DescribeAlarms`}},
		"a secret for a database": {"", vault + "  Shelf: {Type: AWS::RDS::DBInstance, Properties: {ManageMasterUserPassword: true}}\n", []string{
			statement("Allow", `["secretsmanager:CreateSecret","secretsmanager:TagResource"]`, `"Resource":"*",`+tagged), statement("Allow", `"secretsmanager:DescribeSecret"`, `"Resource":"*",`+forwarded)},
			[]string{`Allow Resource "*": secretsmanager:DescribeSecret`}},
		"a database without a secret": {"", vault + "  Shelf: {Type: AWS::RDS::DBInstance}\n", []string{
			statement("Allow", `["secretsmanager:CreateSecret","secretsmanager:TagResource"]`, `"Resource":"*",`+tagged)},
			[]string{`Allow Resource "*": secretsmanager:CreateSecret secretsmanager:TagResource`}},
		"a foreign key next to one of the stack": {"", key + "  News: {Type: AWS::SNS::Topic, Properties: {KmsMasterKeyId: alias/films}}\n", []string{
			statement("Allow", `["kms:DescribeKey","kms:EnableKeyRotation"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": kms:EnableKeyRotation`}},
		"a key of the stack alone": {"", key + "  News: {Type: AWS::SNS::Topic, Properties: {KmsMasterKeyId: !Ref Key}}\n", []string{
			statement("Allow", `["kms:DescribeKey","kms:EnableKeyRotation"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": kms:DescribeKey kms:EnableKeyRotation`}},
		"a copy of a key": {"", key + "  Copy: {Type: AWS::KMS::ReplicaKey}\n", []string{
			statement("Allow", `"kms:CreateKey"`, `"Resource":"*",`+tagged)}, nil},
		"a table in several Regions": {"", "Resources: {Films: {Type: AWS::DynamoDB::GlobalTable}, Journal: {Type: AWS::Logs::LogGroup}}", []string{
			statement("Allow", `["dynamodb:CreateTable","logs:CreateLogGroup"]`, `"Resource":"*","Condition":{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`)},
			[]string{`Allow Resource "*": logs:CreateLogGroup`}},
		"a permission for all resources but those that a variable names": {"Resources:\n" + shelves, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"NotResource":"arn:aws:logs:*:*:log-group:/${aws:ResourceTag/team}/*",`+existing)}, nil},
		"a permission for the resources that a variable names": {"Resources:\n" + shelves, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"Resource":"arn:aws:logs:*:*:log-group:/${aws:ResourceTag/team}/*",`+existing)},
			[]string{`Allow Resource "arn:aws:logs:*:*:log-group:/${aws:ResourceTag/team}/*": logs:DeleteLogGroup`}},
		"a variable with a default value": {"Resources:\n" + shelves, "", []string{
			statement("Allow", `"logs:DeleteLogGroup"`, `"Resource":"arn:aws:logs:*:*:log-group:/${aws:ResourceTag/team, 'public'}/*",`+existing)}, nil},
		"a subscription in another Region": {"", "Resources: {Reader: {Type: AWS::SNS::Subscription, Properties: {Region: eu-west-1}}, Journal: {Type: AWS::Logs::LogGroup}}", []string{
			statement("Allow", `["sns:Subscribe","logs:CreateLogGroup"]`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": logs:CreateLogGroup`}},
		"a subscription in this Region": {"", "Resources: {Reader: {Type: AWS::SNS::Subscription, Properties: {Region: !Ref AWS::Region}}}", []string{
			statement("Allow", `"sns:Subscribe"`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": sns:Subscribe`}},
		"a peer in another Region": {"", "Resources: {Bridge: {Type: AWS::EC2::VPCPeeringConnection, Properties: {PeerRegion: eu-west-1}}}", []string{
			statement("Allow", `"ec2:*"`, `"Resource":"*",`+home)}, nil},
		"backups and their secret in another Region": {"", vault + "  Shelf: {Type: AWS::RDS::DBInstance, Properties: {ManageMasterUserPassword: true, AutomaticBackupReplicationRegion: eu-west-1}}\n", []string{
			statement("Allow", `["rds:*","secretsmanager:CreateSecret"]`, `"Resource":"*",`+home)}, nil},
		"a key in another Region": {"", key + "  Safe: {Type: AWS::SecretsManager::Secret, Properties: {ReplicaRegions: [{Region: eu-west-1, KmsKeyId: alias/films}]}}\n", []string{
			statement("Allow", `"kms:DescribeKey"`, `"Resource":"*",`+home)}, nil},
		"a copy without a key in another Region": {"", key + "  Safe: {Type: AWS::SecretsManager::Secret, Properties: {ReplicaRegions: [{Region: eu-west-1}]}}\n", []string{
			statement("Allow", `["kms:DescribeKey","secretsmanager:CreateSecret"]`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": kms:DescribeKey`}},
		"a function that names another Region": {"", key + "  News: {Type: AWS::SNS::Topic, Properties: {KmsMasterKeyId: alias/films}}\n  Print: {Type: AWS::Lambda::Function, Properties: {Environment: {Variables: {REGION: eu-west-1}}}}\n  Own: {Type: 'Custom::Text', Properties: {Region: eu-west-1}}\n", []string{
			statement("Allow", `"kms:DescribeKey"`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": kms:DescribeKey`}},
		"a record for viewers in another Region": {"", "Resources: {Sign: {Type: AWS::Route53::RecordSet, Properties: {Region: eu-west-1}}}", []string{
			statement("Allow", `"route53:ChangeResourceRecordSets"`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": route53:ChangeResourceRecordSets`}},
		"a health check of an alarm in another Region": {"", books + "  Pulse: {Type: AWS::Route53::HealthCheck, Properties: {HealthCheckConfig: {AlarmIdentifier: {Name: films, Region: eu-west-1}}}}\n", []string{
			statement("Allow", `["cloudwatch:DescribeAlarms","route53:CreateHealthCheck"]`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": route53:CreateHealthCheck`}},
		"a health check from other Regions": {"", books + "  Pulse: {Type: AWS::Route53::HealthCheck, Properties: {HealthCheckConfig: {Regions: [us-east-1, us-west-1, eu-west-1]}}}\n", []string{
			statement("Allow", `"cloudwatch:DescribeAlarms"`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": cloudwatch:DescribeAlarms`}},
		"a regional domain with a certificate that nobody can read": {"", "Resources: {Door: {Type: AWS::ApiGateway::DomainName, Properties: {RegionalCertificateArn: !ImportValue films}}}", []string{
			statement("Allow", `"apigateway:Create*"`, `"Resource":"*",`+home)},
			[]string{`Allow Resource "*": apigateway:Create*`}},
		"an access point of a foreign file system": {"", "Resources: {Door: {Type: AWS::S3Files::AccessPoint, Properties: {FileSystemId: films, Tags: [{Key: team, Value: books}]}}}", []string{
			statement("Allow", `["s3files:CreateAccessPoint","s3files:DeleteAccessPoint"]`, `"Resource":"*","Condition":{"Null":{"aws:ResourceTag/locked":"true"}}`)},
			[]string{`Allow Resource "*": s3files:DeleteAccessPoint`}},
		"log events for a foreign destination": {"", "Resources:\n" + shelves + "  Copy: {Type: AWS::Logs::SubscriptionFilter, Properties: {LogGroupName: !Ref Journal, DestinationArn: 'arn:aws:logs:us-east-1:111111111111:destination:films'}}\n", []string{
			statement("Allow", `["logs:PutSubscriptionFilter","logs:DeleteSubscriptionFilter"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:DeleteSubscriptionFilter`}},
		"such a destination in the present template": {"Resources:\n" + shelves + "  Copy: {Type: AWS::Logs::SubscriptionFilter, Properties: {LogGroupName: !Ref Journal, DestinationArn: 'arn:aws:logs:us-east-1:111111111111:destination:films'}}\n",
			"Resources:\n" + shelves + "  Copy: {Type: AWS::Logs::SubscriptionFilter, Properties: {LogGroupName: !Ref Journal, DestinationArn: 'arn:aws:lambda:us-east-1:000000000000:function:films'}}\n", []string{
				statement("Allow", `"logs:PutSubscriptionFilter"`, `"Resource":"*",`+existing)}, nil},
		"log events for a function": {"", "Resources:\n" + shelves + "  Print: {Type: AWS::Lambda::Function}\n  Copy: {Type: AWS::Logs::SubscriptionFilter, Properties: {LogGroupName: !Ref Journal, DestinationArn: !GetAtt Print.Arn}}\n", []string{
			statement("Allow", `"logs:PutSubscriptionFilter"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:PutSubscriptionFilter`}},
		"settings of a new log group": {"", "Resources:\n" + shelves, []string{
			statement("Allow", `"logs:CreateLogGroup"`, `"Resource":"*",`+tagged), statement("Allow", `["logs:PutRetentionPolicy","kms:PutKeyPolicy"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": logs:CreateLogGroup logs:PutRetentionPolicy`}},
		"settings by the tags of the request": {"", "Resources:\n" + shelves, []string{
			statement("Allow", `"logs:PutRetentionPolicy"`, `"Resource":"*",`+tagged)}, nil},
		"a new alarm with a tag": {"", books, []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+tagged)},
			[]string{`Allow Resource "*": cloudwatch:PutMetricAlarm`}},
		"a change of an alarm with a tag": {books, books, []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+tagged)}, nil},
		"a change of an alarm that can replace it": {books, books, []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+existing)}, nil},
		"a change of an alarm by both tags": {books, books, []string{
			statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+tagged), statement("Allow", `"cloudwatch:PutMetricAlarm"`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": cloudwatch:PutMetricAlarm`}},
		"a key of a foreign cluster": {"", key + "  Room: {Type: AWS::EKS::Cluster, Properties: {EncryptionConfig: [{Provider: {KeyArn: alias/films}}]}}\n", []string{
			statement("Allow", `["kms:DescribeKey","kms:EnableKeyRotation"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": kms:EnableKeyRotation`}},
		"an image that a parameter names": {"", "Resources: {Safe: {Type: AWS::SSM::Parameter, Properties: {Tags: {team: books}}}, Desk: {Type: AWS::EC2::Instance, Properties: {ImageId: 'resolve:ssm:/films/image'}}}", []string{
			statement("Allow", `["ssm:GetParameters","ssm:DeleteParameter"]`, `"Resource":"*",`+existing)},
			[]string{`Allow Resource "*": ssm:DeleteParameter`}},
		"a parameter that another service reads": {"", "Resources: {Safe: {Type: AWS::SSM::Parameter, Properties: {Tags: {team: books}}}, Press: {Type: AWS::ImageBuilder::DistributionConfiguration}}", []string{
			statement("Allow", `"ssm:GetParameter"`, `"Resource":"*",`+existing)}, nil},
		"a role in a list of options": {"", "Resources: {Print: {Type: AWS::Lambda::Function, Properties: {Role: r}}, Room: {Type: AWS::ElasticBeanstalk::Environment, Properties: {OptionSettings: [{OptionName: IamInstanceProfile, Value: films}]}}}", []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}`)}, nil},
		"a role in the text of another template": {"", "Resources: {Print: {Type: AWS::Lambda::Function, Properties: {Role: r}}, Rules: {Type: AWS::Config::ConformancePack, Properties: {TemplateBody: 'AutomationAssumeRole: films'}}}", []string{
			statement("Allow", `"iam:PassRole"`, `"Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}`)}, nil},
		"a stack without pools": {"", journal, []string{
			statement("Allow", `"cognito-idp:*"`, `"Resource":"arn:aws:cognito-idp:us-east-1:000000000000:userpool/*"`)}, nil},
	} {
		got := settledFor(t, "us-east-1", "2012-10-17", test.present, test.next, test.statements)
		slices.Sort(test.want)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\ngot  %s\nwant %s", name, strings.Join(got, "\n     "), strings.Join(test.want, "\n     "))
		}
	}
}

func TestAStackInAnotherRegionUsesGlobalServicesInTheirOwn(t *testing.T) {
	const template = "Resources: {Zone: {Type: AWS::Route53::HostedZone, Properties: {Name: example.com}}, Journal: {Type: AWS::Logs::LogGroup}}"
	for region, want := range map[string]string{"ap-northeast-1": "logs:CreateLogGroup", "us-east-1": "route53:CreateHostedZone"} {
		got := settledFor(t, "ap-northeast-1", "2012-10-17", "", template, []string{
			`{"Effect":"Allow","Action":["logs:CreateLogGroup","route53:CreateHostedZone"],"Resource":"*","Condition":{"StringEquals":{"aws:RequestedRegion":"` + region + `"}}}`})
		if !slices.Equal(got, []string{`Allow Resource "*": ` + want}) {
			t.Errorf("%s: %q", region, got)
		}
	}
}

// Only version 2012-10-17 has variables. In any other one their text stands for
// itself, so the emulator would not evaluate what the policy says.
func TestAnOldPolicyHasNoVariables(t *testing.T) {
	const (
		variable = `{"Effect":"Allow","Action":"logs:CreateLogGroup","Resource":"*","Condition":{"StringNotEquals":{"aws:RequestTag/team":"${aws:RequestedRegion}"}}}`
		plain    = `{"Effect":"Allow","Action":"logs:CreateLogGroup","Resource":"*","Condition":{"Null":{"aws:RequestTag/team":"false"}}}`
		pools    = `{"Effect":"Allow","Action":"cognito-idp:*","Resource":["arn:aws:cognito-idp:*:*:userpool/*","${aws:RequestedRegion}"]}`
		refusal  = `{"Effect":"Deny","Action":"logs:DeleteLogGroup","Resource":"*","Condition":{"StringEquals":{"aws:RequestTag/team":"${aws:RequestedRegion}"}}}`
		literal  = `{"Effect":"Deny","Action":"logs:DeleteLogGroup","Resource":"${*}"}`
	)
	create, parts := []string{`Allow Resource "*": logs:CreateLogGroup`}, []string{`Allow Resource "arn:aws:cognito:us-east-1:000000000000:user-pool-*": cognito-idp:*`}
	escape := func(statement string) string {
		return strings.NewReplacer("$", `\u0024`, "{aws", `\u007Baws`, "aws:", `aws\u003a`, "/team", `\/team`).Replace(statement)
	}
	for name, test := range map[string]struct {
		statements   []string
		current, old []string
	}{
		"a condition with an escaped variable":  {[]string{escape(variable)}, create, nil},
		"resources with an escaped variable":    {[]string{escape(pools)}, parts, nil},
		"a refusal with an escaped variable":    {[]string{plain, escape(refusal)}, create, nil},
		"an escaped variable that nobody knows": {[]string{escape(strings.Replace(variable, "aws:RequestedRegion", "aws:SourceIp", 1))}, nil, nil},
		"an escaped refusal for some resources": {[]string{plain, escape(strings.Replace(literal, "${*}", "${aws:PrincipalTag/team}", 1))}, nil, nil},
		"an escaped backslash":                  {[]string{plain, strings.Replace(literal, "$", `\\u0024`, 1)}, create, create},
		"no variable":                           {[]string{plain}, create, create},
		"a condition with a variable":           {[]string{variable}, create, nil},
		"resources with a variable":             {[]string{pools}, parts, nil},
		"a refusal with a variable":             {[]string{plain, refusal}, create, nil},
		"a refusal with the text of a variable": {[]string{plain, literal}, create, nil},
	} {
		for version, want := range map[string][]string{"2012-10-17": test.current, "2008-10-17": test.old, "": test.old} {
			if got := settledFor(t, "us-east-1", version, "", libraryTemplate, test.statements); !slices.Equal(got, want) {
				t.Errorf("%s in version %q: got %q, want %q", name, version, got, want)
			}
		}
	}
}

// An operation without a kind of requests would never be granted.
func TestEachDescribedOperationHasRequests(t *testing.T) {
	for kind, names := range describedOperations {
		for _, name := range strings.Fields(names) {
			if found, complete := operationsOf(name); len(found) != 1 || !complete {
				t.Errorf("%s: %s", kind, name)
			}
		}
	}
	for service := range untaggedOperations {
		if !slices.ContainsFunc(slices.Collect(maps.Keys(describedOperations)), func(kind string) bool { return serviceOfType(kind) == service }) && service != "route53" {
			t.Errorf("%s has no type", service)
		}
	}
}

func TestTwoPatternsOverlapIfOneTextMatchesBoth(t *testing.T) {
	for pair, want := range map[[2]string]bool{
		{"", ""}: true, {"", "a"}: false, {"", "*"}: true, {"", "?"}: false, {"a", "a"}: true, {"a", "b"}: false, {"a", "ab"}: false,
		{"a*", "*b"}: true, {"a*c", "ab*"}: true, {"a*c", "*d"}: false, {"a?c", "abc"}: true, {"a?c", "ac"}: false, {"?", "?"}: true, {"?*", ""}: false,
		{"**", "x"}: true, {"a*b*c", "a?c"}: true, {"a*b*c", "a?"}: false, {"a*b*c", "a??c"}: true, {"*a*", "*b*"}: true, {"pool/x", "pool/*"}: true, {"group/*", "pool/*"}: false,
		{strings.Repeat("a*", 60), strings.Repeat("*a", 60) + "b"}: true, {strings.Repeat("a*", 60) + "c", strings.Repeat("*a", 60) + "b"}: false,
	} {
		if overlap(pair[0], pair[1]) != want || overlap(pair[1], pair[0]) != want {
			t.Errorf("%q: want %v", pair, want)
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
	_, err = settledStatements(statements, stackViews(map[string]contextEntry{}, nil, subjects), "", "us-east-1", "000000000000", func(map[string]contextEntry, []json.RawMessage) ([]bool, error) { return nil, broken })
	if !errors.Is(err, broken) {
		t.Error(err)
	}
}

func TestStackCallKeepsDeniesAndResourceScope(t *testing.T) {
	const scope = `"arn:aws:cloudformation:us-east-1:000000000000:stack/books/*"`
	const action = "cloudformation:CreateStack"
	const conditional = `{"Effect":"Allow","Action":"cloudformation:*","Resource":` + scope + `,"Condition":{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}}`
	deny := strings.Replace(strings.Replace(conditional, "Allow", "Deny", 1), scope, `"*"`, 1)
	for _, test := range []struct {
		deny string
		want grant
	}{
		{deny, grant{false, "Resource", `"*"`, action}},
		{strings.Replace(deny, "us-east-1", "eu-west-1", 1), grant{true, "Resource", scope, action}},
	} {
		statements, err := roleStatements(`{"Statement":[` + conditional + "," + test.deny + `]}`)
		if err != nil {
			t.Fatal(err)
		}
		grants := map[grant]bool{}
		if err := settleStackCall("CreateStack", "us-east-1", statements, judgeConditions, grants); err != nil || len(grants) != 1 || !grants[test.want] {
			t.Errorf("stack decision %v, %v", grants, err)
		}
	}
}
