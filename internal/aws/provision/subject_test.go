package provision

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestATemplateTellsWhatAPolicyCanAskAboutItsResources(t *testing.T) {
	const template = `
Parameters: {Team: {Type: String}, Secret: {Type: String, NoEcho: true}, Stage: {Type: String, Default: test}, Shelf: {Type: String}}
Conditions: {Live: !Equals [!Ref Stage, live], Quiet: !Not [!Condition Live], Hidden: !Equals [!Ref Secret, a]}
Resources:
  Readers:
    Type: AWS::Cognito::UserPool
    Properties:
      UserPoolTags: {team: !Ref Team, secret: !Ref Secret, stage: !Sub '${Stage}-1'}
      SmsConfiguration: {SnsCallerArn: arn}
  Directory: {Type: AWS::Cognito::UserPoolIdentityProvider, Properties: {UserPoolId: !Ref Readers}}
  Desk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !If [Quiet, !Ref Readers, x]}}
  Guest: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: us-east-1_other, SupportedIdentityProviders: [!Ref Directory]}}
  Perplexed: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !If [Hidden, !Ref Readers, x]}}
  Mixed: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !Sub 'a${Readers}'}}
  Twisted: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !GetAtt Directory.Pool, Tags: {team: a}}}
  Door: {Type: AWS::Cognito::UserPoolDomain, Properties: {UserPoolId: !Sub '${Readers}'}}
  Rules: {Type: AWS::SNS::TopicPolicy, Properties: {Topics: [!Ref Shout, !Ref Whisper, !GetAtt Shout.TopicArn]}}
  Loose: {Type: AWS::SNS::TopicPolicy, Properties: {Topics: [!Ref Shout, arn]}}
  Vault: {Type: AWS::SSM::Parameter, Properties: {Tags: {team: '{{resolve:ssm:team}}', stage: !Sub '{{resolve:ssm:${Stage}}}'}}}
  Safe: {Type: AWS::SSM::Parameter, Properties: {Tags: {'{{resolve:ssm:team}}': a}}}
  Drawer: {Type: AWS::SSM::Parameter, Properties: {Tags: [{Key: '{{resolve:ssm:team}}', Value: a}]}}
  Timer: {Type: AWS::Events::Rule, Properties: {Tags: [{Key: team, Value: a}]}}
  Stranger: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: us-east-1_other}}
  Journal: {Type: AWS::Logs::LogGroup}
  Shout: {Type: AWS::SNS::Topic, Properties: {Tags: !If [Live, [{Key: team, Value: x}], !Ref AWS::NoValue]}}
  Whisper: {Type: AWS::SNS::Topic, Properties: {Tags: [!If [Quiet, {Key: team, Value: quiet}, !Ref AWS::NoValue], !If [Live, {Key: live, Value: x}, !Ref AWS::NoValue]]}}
  Riddle: {Type: AWS::SNS::Topic, Properties: {Tags: !If [Hidden, [], []]}}
  Puzzle: {Type: AWS::SNS::Topic, Properties: {Tags: [{Key: !Ref Secret, Value: x}]}}
  Twins: {Type: AWS::SNS::Topic, Properties: {Tags: [{Key: team, Value: a}, {Key: team, Value: b}]}}
  Double: {Type: AWS::SNS::Topic, Properties: {Tags: [{Key: team, Value: !Ref Secret}, {Key: team, Value: b}]}}
  Parcel: {Type: AWS::SSM::Parameter, Properties: {Tags: {team: a, aws:cloudformation:stack-name: own}}}
  Import: {Type: AWS::SSM::Parameter, Properties: {Tags: !Ref Shelf}}
  Copy: {Type: AWS::SSM::Parameter, Properties: {Tags: {'Fn::GetAtt': [Parcel, Tags]}}}
  Plain: {Type: AWS::ECR::Repository, Properties: {RepositoryName: a}}
  Never: {Type: AWS::SQS::Queue, Condition: Live}
  Perhaps: {Type: AWS::SQS::Queue, Condition: Hidden}
  Notice: {Type: AWS::SNS::Subscription, Properties: {TopicArn: !GetAtt Shout.TopicArn, Endpoint: !GetAtt Perhaps.Arn}}
  Worker: {Type: AWS::Lambda::Function, Properties: {Role: r}}
  Oven: {Type: AWS::Glue::Job, Properties: {Command: {RoleArn: r}}}
  Hand: {Type: AWS::IAM::ManagedPolicy, Properties: {Roles: [r]}}
  Profile: {Type: AWS::IAM::InstanceProfile, Properties: {Roles: [r]}}
  Visitor: {Type: AWS::EC2::Instance, Properties: {IamInstanceProfile: p}}
  Guests: {Type: AWS::EC2::LaunchTemplate, Properties: {LaunchTemplateData: {IamInstanceProfile: {Arn: p}}}}
  Gate: {Type: AWS::ApiGateway::Method, Properties: {Integration: {Credentials: r}}}
  Own: {Type: 'Custom::Thing', Properties: {Role: r}}
  Other: {Type: AWS::CloudFormation::CustomResource, Properties: {Role: r}}
`
	parsed, err := Parse([]byte(template), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	subjects, err := parsed.Subjects(parsed.Values(map[string]string{"Team": "library"}, []string{"Secret", "Shelf"}), "s", map[string]string{"team": "stack", "owner": "o", "lease": "{{resolve:ssm:lease}}"})
	if err != nil {
		t.Fatal(err)
	}
	const stackTags = `"aws:cloudformation:stack-name":"s","owner":"o"`
	const open = `"Open":["aws:cloudformation:stack-id","lease"]`
	tags := func(id, own string) string {
		return `{"Complete":true,"Values":{"aws:cloudformation:logical-id":"` + id + `",` + stackTags + `,` + own + `},` + open + `}`
	}
	const none = `{"Complete":false,"Values":null,"Open":null}`
	want := map[string]string{
		"Readers":   `"AWS::Cognito::UserPool","Tags":{"Complete":true,"Values":{"aws:cloudformation:logical-id":"Readers",` + stackTags + `,"stage":"test-1","team":"library"},"Open":["aws:cloudformation:stack-id","lease","secret"]},"Parents":null,"PassedTo":"cognito-idp.amazonaws.com"`,
		"Directory": `"AWS::Cognito::UserPoolIdentityProvider","Tags":` + none + `,"Parents":["Readers"],"PassedTo":""`,
		"Desk":      `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":["Readers"],"PassedTo":""`,
		"Door":      `"AWS::Cognito::UserPoolDomain","Tags":` + none + `,"Parents":["Readers"],"PassedTo":""`,
		"Guest":     `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Perplexed": `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Mixed":     `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Twisted":   `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Rules":     `"AWS::SNS::TopicPolicy","Tags":` + none + `,"Parents":["Shout","Whisper"],"PassedTo":""`,
		"Loose":     `"AWS::SNS::TopicPolicy","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Vault":     `"AWS::SSM::Parameter","Tags":{"Complete":true,"Values":{"aws:cloudformation:logical-id":"Vault",` + stackTags + `},"Open":["aws:cloudformation:stack-id","lease","stage","team"]},"Parents":null,"PassedTo":""`,
		"Safe":      `"AWS::SSM::Parameter","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Drawer":    `"AWS::SSM::Parameter","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Timer":     `"AWS::Events::Rule","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Stranger":  `"AWS::Cognito::UserPoolClient","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Journal":   `"AWS::Logs::LogGroup","Tags":` + tags("Journal", `"team":"stack"`) + `,"Parents":null,"PassedTo":""`,
		"Shout":     `"AWS::SNS::Topic","Tags":` + tags("Shout", `"team":"stack"`) + `,"Parents":null,"PassedTo":""`,
		"Whisper":   `"AWS::SNS::Topic","Tags":` + tags("Whisper", `"team":"quiet"`) + `,"Parents":null,"PassedTo":""`,
		"Riddle":    `"AWS::SNS::Topic","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Puzzle":    `"AWS::SNS::Topic","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Twins":     `"AWS::SNS::Topic","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Double":    `"AWS::SNS::Topic","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Parcel":    `"AWS::SSM::Parameter","Tags":{"Complete":true,"Values":{"aws:cloudformation:logical-id":"Parcel","aws:cloudformation:stack-name":"own","owner":"o","team":"a"},` + open + `},"Parents":null,"PassedTo":""`,
		"Import":    `"AWS::SSM::Parameter","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Copy":      `"AWS::SSM::Parameter","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Plain":     `"AWS::ECR::Repository","Tags":` + tags("Plain", `"team":"stack"`) + `,"Parents":null,"PassedTo":""`,
		"Perhaps":   `"AWS::SQS::Queue","Tags":` + tags("Perhaps", `"team":"stack"`) + `,"Parents":null,"PassedTo":""`,
		"Notice":    `"AWS::SNS::Subscription","Tags":` + none + `,"Parents":["Shout"],"PassedTo":""`,
		"Worker":    `"AWS::Lambda::Function","Tags":` + none + `,"Parents":null,"PassedTo":"lambda.amazonaws.com"`,
		"Oven":      `"AWS::Glue::Job","Tags":` + none + `,"Parents":null,"PassedTo":"unknown"`,
		"Hand":      `"AWS::IAM::ManagedPolicy","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Profile":   `"AWS::IAM::InstanceProfile","Tags":` + none + `,"Parents":null,"PassedTo":"unknown"`,
		"Visitor":   `"AWS::EC2::Instance","Tags":` + none + `,"Parents":null,"PassedTo":"ec2.amazonaws.com"`,
		"Guests":    `"AWS::EC2::LaunchTemplate","Tags":` + none + `,"Parents":null,"PassedTo":"unknown"`,
		"Gate":      `"AWS::ApiGateway::Method","Tags":` + none + `,"Parents":null,"PassedTo":"unknown"`,
		"Own":       `"Custom::Thing","Tags":` + none + `,"Parents":null,"PassedTo":""`,
		"Other":     `"AWS::CloudFormation::CustomResource","Tags":` + none + `,"Parents":null,"PassedTo":""`,
	}
	for _, subject := range subjects {
		if subject.Reads != "" {
			continue
		}
		got, _ := json.Marshal(subject)
		if wanted := `{"ID":"` + subject.ID + `","Type":` + want[subject.ID] + `}`; string(got) != wanted {
			t.Errorf("got  %s\nwant %s", got, wanted)
		}
		delete(want, subject.ID)
	}
	for id := range want {
		t.Errorf("%s is missing", id)
	}
}

func TestATemplateTellsWhichServicesItAsksForValues(t *testing.T) {
	const both = "secretsmanager ssm"
	template := func(value, parameter string) string {
		return `{"Parameters":{"Key":{"Type":"String"` + parameter + `}},"Resources":{"A":{"Type":"AWS::Logs::LogGroup","Properties":{"LogGroupName":` + value + `}}}}`
	}
	beside := func(kind, value string) string {
		return strings.Replace(template(value, ``), `"Resources":{`, `"Resources":{"B":{"Type":"`+kind+`"},`, 1)
	}
	keyed := func(key string) string { return `{"Rules":[{"KmsSettings":{"KMSMasterKeyID":` + key + `}}]}` }
	for name, test := range map[string]struct {
		template, value string
		tags            map[string]string
		want            string
	}{
		"no reference":                       {template(`"{resolve me}"`, ``), `{"a":{"b":"c"}}`, map[string]string{"team": "books"}, ""},
		"a secret":                           {template(`"{{resolve:secretsmanager:films/db:SecretString:password}}"`, ``), "", nil, "secretsmanager"},
		"a parameter":                        {template(`"{{resolve:ssm:/films/key}}"`, ``), "", nil, "ssm"},
		"a parameter that is a secret":       {template(`["x-{{resolve:ssm-secure:/films/key:1}}"]`, ``), "", nil, "ssm"},
		"a secret and a parameter":           {template(`"{{resolve:ssm:a}}{{resolve:secretsmanager:b}}"`, ``), "", nil, both},
		"another service":                    {template(`"{{resolve:other:a}}"`, ``), "", nil, both},
		"a service that a function names":    {template(`{"Fn::Sub":"{{resolve:${Key}:a}}"}`, ``), "", nil, both},
		"a reference in parts":               {template(`{"Fn::Join":["",["{","{resolve:ssm:a}}"]]}`, ``), "", nil, both},
		"a reference that is cut":            {template(`{"Fn::Join":["",["{{reso","lve:ssm:a}}"]]}`, ``), "", nil, both},
		"a reference that a function cuts":   {template(`{"Fn::Sub":"{${Key}"}`, ``), "{resolve", nil, both},
		"a name with a reference":            {template(`{"{{resolve:ssm:a}}":1}`, ``), "", nil, "ssm"},
		"a value in the request":             {template(`{"Ref":"Key"}`, ``), "{{resolve:secretsmanager:films/db}}", nil, "secretsmanager"},
		"a default value":                    {template(`{"Ref":"Key"}`, `,"Default":"{{resolve:ssm:a}}"`), "", nil, "ssm"},
		"a value that nobody knows":          {template(`{"Ref":"Key"}`, ``), "****", nil, both},
		"a tag of the stack":                 {template(`"a"`, ``), "", map[string]string{"team": "{{resolve:ssm:a}}"}, "ssm"},
		"the type of a value in a parameter": {template(`"a"`, `,"Type":"AWS::SSM::Parameter::Value<String>"`), "/films/key", nil, both},
		"the name of a parameter":            {template(`"a"`, `,"Type":"AWS::SSM::Parameter::Name"`), "/films/key", nil, "ssm"},
		"a text that is no reference":        {template(`{"Fn::Select":[0,{"Fn::Split":["/","{a}/{re-/resolve"]}]}`, ``), "{,", nil, ""},
		"a reference that a list cuts":       {template(`{"Fn::Join":["",{"Fn::Split":["|","{{re|solve:ssm:a}}"]}]}`, ``), "", nil, both},
		"a service that a list cuts":         {template(`{"Fn::Join":["",{"Fn::Split":["|","{{resolve:|ssm:a}}"]}]}`, ``), "", nil, both},
		"a separator that a function joins":  {template(`{"Fn::Join":["",{"Fn::Split":["ab",{"Fn::Join":["",["{{resa","bolve:ssm:a}}"]]}]}]}`, ``), "", nil, both},
		"a value that a list cuts":           {template(`{"Fn::Join":["",{"Fn::Split":["|",{"Ref":"Key"}]}]}`, ``), "{{re|solve:ssm:a}}", nil, both},
		"a list of values":                   {template(`{"Fn::Join":["",{"Ref":"Key"}]}`, `,"Type":"CommaDelimitedList"`), "{{re,solve:ssm:a}}", nil, both},
		"a separator that nobody knows":      {template(`{"Fn::Split":[{"Ref":"Key"},"a"]}`, ``), "", nil, both},
		"a value of another stack":           {template(`{"Fn::ImportValue":"films"}`, ``), "", nil, both},
		"a new function":                     {template(`{"Fn::Fetch":"films"}`, ``), "", nil, both},
		"the answer of a function":           {beside("Custom::Text", `{"Fn::GetAtt":["B","Text"]}`), "", nil, both},
		"such an answer in a text":           {beside("Custom::Text", `{"Fn::Sub":"${B.Text}"}`), "", nil, both},
		"the ID of an extension":             {beside("Films::Text::Line", `{"Ref":"B"}`), "", nil, both},
		"the output of a product":            {beside("AWS::ServiceCatalog::CloudFormationProvisionedProduct", `{"Fn::GetAtt":"B.Outputs.Text"}`), "", nil, both},
		"an answer that nobody reads":        {beside("Custom::Text", `"a"`), "", nil, ""},
		"an attribute of a resource":         {beside("AWS::SQS::Queue", `{"Fn::GetAtt":["B","Arn"]}`), "", nil, ""},
		"a foreign key":                      {beside("AWS::KMS::Key", keyed(`"alias/films"`)), "", nil, "kms"},
		"a key of the stack":                 {beside("AWS::KMS::Key", keyed(`{"Fn::GetAtt":["B","Arn"]}`)), "", nil, ""},
		"no key":                             {beside("AWS::KMS::Key", keyed(`{"Ref":"AWS::NoValue"}`)), "", nil, ""},
		"a key in the request":               {template(keyed(`{"Ref":"Key"}`), ``), "films", nil, "kms"},
		"one of two keys":                    {beside("AWS::KMS::Key", keyed(`{"Fn::If":["Own",{"Ref":"B"},"films"]}`)), "", nil, "kms"},
		"a policy about a key":               {template(`{"Condition":{"StringEquals":{"kms:ViaService":"films"}},"KmsEnabled":true,"KmsSettings":{"a":["b"]}}`, ``), "", nil, ""},
		"the name of a resource":             {beside("AWS::SQS::Queue", `{"Fn::Sub":["${B}-${AWS::StackName}-${x}",{"x":{"Fn::Select":[0,{"Fn::GetAZs":""}]}}]}`), "", nil, ""},
	} {
		parsed, err := Parse([]byte(strings.Replace(test.template, `"Type":"String","Type"`, `"Type"`, 1)), "us-east-1")
		if err != nil {
			t.Fatal(name, err)
		}
		given, kept := map[string]string{"Key": test.value}, []string(nil)
		if test.value == "****" {
			given, kept = nil, []string{"Key"}
		}
		subjects, err := parsed.Subjects(parsed.Values(given, kept), "s", test.tags)
		if err != nil {
			t.Fatal(name, err)
		}
		var got []string
		for _, subject := range subjects {
			if subject.Reads != "" {
				got = append(got, subject.Reads)
			}
		}
		if strings.Join(got, " ") != test.want {
			t.Errorf("%s: got %q, want %q", name, got, test.want)
		}
	}
}

func TestATemplateWithResourcesElsewhereIsOpaque(t *testing.T) {
	for name, template := range map[string]string{
		"nested stack": `{"Resources":{"A":{"Type":"AWS::CloudFormation::Stack"}}}`,
		"transform":    `{"Transform":"AWS::Serverless-2016-10-31","Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`,
		"macro":        `{"Resources":{"A":{"Type":"AWS::SNS::Topic","Properties":{"Tags":[{"Fn::Transform":{"Name":"M"}}]}}}}`,
	} {
		parsed, err := Parse([]byte(template), "us-east-1")
		if err != nil {
			t.Fatal(name, err)
		}
		if _, err := parsed.Subjects(parsed.Values(nil, nil), "s", nil); !errors.Is(err, ErrOpaque) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTagsAreEqualOnlyIfAllAreKnown(t *testing.T) {
	complete := func(value string, open ...string) Tags { return Tags{true, map[string]string{"a": value}, open} }
	for name, test := range map[string]struct {
		left, right Tags
		want        bool
	}{
		"same":               {complete("1", "x"), complete("1", "x"), true},
		"another value":      {complete("1"), complete("2"), false},
		"another open tag":   {complete("1", "x"), complete("1", "y"), false},
		"both incomplete":    {Tags{}, Tags{}, false},
		"one incomplete":     {complete("1"), Tags{Values: map[string]string{"a": "1"}}, false},
		"the other one also": {Tags{Values: map[string]string{"a": "1"}}, complete("1"), false},
	} {
		if test.left.Equal(test.right) != test.want {
			t.Error(name)
		}
	}
}
