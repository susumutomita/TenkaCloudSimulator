package provision

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Subject is what the conditions of a policy can ask about a resource of a
// template before the resource exists.
type Subject struct {
	ID, Type string
	// Tags are the tags that the resource gets, with those of its stack.
	Tags Tags
	// Parents are the resources whose tags count for this one because it has
	// none itself, such as the user pool of a client. There are none if the
	// template does not show all of them.
	Parents []string
	// PassedTo is the service that gets a role from this resource. It is
	// UnknownService if Tenka does not know the service, and empty without a role.
	PassedTo string
	// Reads is a service that gets requests to read a resource that can belong to
	// anybody, such as the value of a secret or a key for encryption. Only a
	// subject that is no resource of the template has it.
	Reads string `json:",omitempty"`
	// Asks are the services that get requests from the service of this resource, in
	// the name of the role, about resources that the template does not show.
	Asks []string `json:",omitempty"`
	// Elsewhere is true if the service can send requests to another Region.
	Elsewhere bool `json:",omitempty"`
	// Further are the operations whose requests are also about a resource that the
	// template does not show.
	Further []string `json:",omitempty"`
	// Path is where the ARN of a WAF resource starts to differ from that of another
	// one, up to the ID that only WAF knows, for example global/webacl/gate/. It is
	// empty for any other resource, and if the template does not show the name.
	Path string `json:",omitempty"`
}

// UnknownService stands for a service that Tenka cannot name.
const UnknownService = "unknown"

// Tags can have a value that only CloudFormation knows.
type Tags struct {
	Complete bool // Values and Open name every tag
	Values   map[string]string
	Open     []string // the keys of the other tags, in order
}

// Equal reports the same tags. Nobody knows that for a value that is open.
func (t Tags) Equal(other Tags) bool {
	return t.Complete && other.Complete && maps.Equal(t.Values, other.Values) && slices.Equal(t.Open, other.Open)
}

// tagProperties names the property with the tags of a type if it is not Tags.
var tagProperties = map[string]string{
	"AWS::Cognito::IdentityPool": "IdentityPoolTags",
	"AWS::Cognito::UserPool":     "UserPoolTags",
	"AWS::Route53::HostedZone":   "HostedZoneTags",
	"AWS::S3Files::FileSystem":   "FileSystemTags",
}

// taggedTypes have the property Tags and get the tags of their stack. For any
// other type, nobody knows whether it can have some, even if it states them.
var taggedTypes = []string{
	"AWS::CloudWatch::Alarm", "AWS::CloudWatch::CompositeAlarm", "AWS::DynamoDB::Table", "AWS::ECR::Repository", "AWS::Events::EventBus",
	"AWS::KMS::Key", "AWS::Logs::LogGroup", "AWS::S3Files::AccessPoint", "AWS::SNS::Topic", "AWS::SQS::Queue",
	"AWS::SSM::Parameter", "AWS::SecretsManager::Secret", "AWS::Shield::Protection", "AWS::StepFunctions::Activity",
	"AWS::StepFunctions::StateMachine",
}

// owners tells for types without tags which property names the resources that
// they belong to, and the type of those. Any other reference does not count: a
// client in a foreign user pool can name an identity provider of the stack.
var owners = map[string]struct{ property, kind string }{
	"AWS::Cognito::UserPoolClient":                {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolDomain":                {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolGroup":                 {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolIdentityProvider":      {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolResourceServer":        {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolUser":                  {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Cognito::UserPoolUserToGroupAttachment": {"UserPoolId", "AWS::Cognito::UserPool"},
	"AWS::Logs::LogStream":                        {"LogGroupName", "AWS::Logs::LogGroup"},
	"AWS::Logs::MetricFilter":                     {"LogGroupName", "AWS::Logs::LogGroup"},
	"AWS::Logs::SubscriptionFilter":               {"LogGroupName", "AWS::Logs::LogGroup"},
	"AWS::SNS::Subscription":                      {"TopicArn", "AWS::SNS::Topic"},
	"AWS::SNS::TopicInlinePolicy":                 {"TopicArn", "AWS::SNS::Topic"},
	"AWS::SNS::TopicPolicy":                       {"Topics", "AWS::SNS::Topic"},
	"AWS::SQS::QueueInlinePolicy":                 {"Queue", "AWS::SQS::Queue"},
	"AWS::SQS::QueuePolicy":                       {"Queues", "AWS::SQS::Queue"},
	"AWS::SecretsManager::ResourcePolicy":         {"SecretId", "AWS::SecretsManager::Secret"},
}

// webResources are the types of AWS WAF with their part of an ARN, and webScopes
// the scopes with theirs.
var (
	webResources = map[string]string{webACLType: "webacl", wafTypes[0]: "ipset", wafTypes[1]: "regexpatternset", wafTypes[2]: "rulegroup"}
	webScopes    = map[string]string{"CLOUDFRONT": "global", "REGIONAL": "regional"}
)

// roleTakers are the services that a type passes a role to.
var roleTakers = map[string]string{
	"AWS::ApiGateway::Account":         "apigateway.amazonaws.com",
	"AWS::CodeBuild::Project":          "codebuild.amazonaws.com",
	"AWS::Cognito::UserPool":           "cognito-idp.amazonaws.com",
	"AWS::EC2::Instance":               "ec2.amazonaws.com",
	"AWS::ECS::TaskDefinition":         "ecs-tasks.amazonaws.com",
	"AWS::Events::Rule":                "events.amazonaws.com",
	"AWS::Lambda::Function":            "lambda.amazonaws.com",
	"AWS::Pipes::Pipe":                 "pipes.amazonaws.com",
	"AWS::Scheduler::Schedule":         "scheduler.amazonaws.com",
	"AWS::StepFunctions::StateMachine": "states.amazonaws.com",
}

// roleProperty recognizes a property with a role that a service can take. Amazon
// EC2 takes one in an instance profile, and API Gateway as credentials.
var roleProperty = regexp.MustCompile(`(?i)(role(arn|name)?s?|snscallerarn|instanceprofile(arn|name)?|credentials(arn)?)$`)

// ErrOpaque reports a template that does not show every resource of its stack.
var ErrOpaque = errors.New("the template has a nested stack or a macro")

// Subjects describes the resources that a stack has with this template. values
// are those of the request, and tags those of the stack.
func (t *Template) Subjects(values Values, stack string, tags map[string]string) ([]Subject, error) {
	if t.Nested() || t.document["Transform"] != nil || calls(t.document, "Fn::Transform") {
		return nil, ErrOpaque
	}
	var subjects []Subject
	for _, id := range slices.Sorted(maps.Keys(t.resources)) {
		resource := fields(t.resources[id])
		if name, conditional := resource["Condition"].(string); conditional {
			if holds, known := values.condition(name); known && !holds {
				continue
			}
		}
		kind, _ := resource["Type"].(string)
		properties := fields(resource["Properties"])
		subject := Subject{ID: id, Type: kind, PassedTo: passedTo(kind, properties), Asks: asks(kind, properties), Elsewhere: values.elsewhere(properties, false)}
		if kind == "AWS::Logs::SubscriptionFilter" && values.logDestination(properties["DestinationArn"]) {
			subject.Further = []string{"PutSubscriptionFilter"}
		}
		if set := webResources[kind]; set != "" {
			name, named := values.text(properties["Name"])
			scope, _ := values.text(properties["Scope"])
			if place := webScopes[scope]; named && place != "" {
				subject.Path = place + "/" + set + "/" + name + "/"
			}
		}
		if name := tagProperties[kind]; name != "" {
			subject.Tags = values.tags(properties[name])
		} else if slices.Contains(taggedTypes, kind) {
			subject.Tags = values.tags(properties["Tags"])
		}
		if subject.Tags.Complete {
			subject.Tags.inherit(stack, id, tags)
		}
		subject.Parents = values.parents(kind, properties)
		subjects = append(subjects, subject)
	}
	for _, service := range values.reads(tags) {
		subjects = append(subjects, Subject{Reads: service})
	}
	return subjects, nil
}

func (v Values) parents(kind string, properties map[string]any) []string {
	owner, belongs := owners[kind]
	if !belongs {
		return nil
	}
	return v.resources(properties[owner.property], owner.kind)
}

// regionProperty recognizes a property that names a Region. A colon is in the
// condition key of a policy. A regional certificate or domain is no Region.
var regionProperty = regexp.MustCompile(`^(?i:[^:]*region)([^:a]|a[^:l]|$)[^:]*$`)

var regionName = regexp.MustCompile(`^[a-z]+(-[a-z]+)+-[0-9]+$`)

// elsewhere reports a property with another Region than that of the stack, or
// with one that nobody can read. named is true for the value of such a property.
func (v Values) elsewhere(value any, named bool) bool {
	settled, stated, known := v.settle(value)
	if known {
		value = settled
	}
	switch value := value.(type) {
	case []any:
		return slices.ContainsFunc(value, func(item any) bool { return v.elsewhere(item, named) })
	case map[string]any:
		if !named || !computed(value) {
			for name, item := range value {
				if v.elsewhere(item, regionProperty.MatchString(name)) {
					return true
				}
			}
			return false
		}
	}
	text, readable := v.text(value)
	return named && (!known || stated) && (!readable || dynamic(text) || regionName.MatchString(text) && text != v.template.region)
}

// logDestination reports a value that can be a destination of CloudWatch Logs.
// Such a one can be in another account, and has tags of its own.
func (v Values) logDestination(value any) bool {
	for _, kind := range []string{"AWS::Kinesis::Stream", "AWS::KinesisFirehose::DeliveryStream", "AWS::Lambda::Alias", "AWS::Lambda::Function", "AWS::Lambda::Version"} {
		if v.resources(value, kind) != nil {
			return false
		}
	}
	text, readable := v.text(value)
	return !readable || dynamic(text) || strings.Contains(text, ":logs:")
}

// reference finds each dynamic reference with its service, if the text states
// it. The start of one at the end of a text counts, too, because a function can
// add the rest. Amazon EC2 knows a form without braces for the ID of an image.
var reference = regexp.MustCompile(`\{(?:resolve:(?:(ssm)(?:-secure)?:|(secretsmanager):)?|r?e?s?o?l?v?e?(?:\$\{|$))|resolve:(?:(ssm):|\$\{|$)`)

// readFunctions return a text that the template states, or none of a reference.
// Any other function, such as Fn::ImportValue, can return one from elsewhere.
var readFunctions = strings.Fields(`Fn::And Fn::Base64 Fn::Cidr Fn::Contains Fn::EachMemberEquals Fn::EachMemberIn Fn::Equals
	Fn::FindInMap Fn::GetAZs Fn::GetAtt Fn::If Fn::Join Fn::Not Fn::Or Fn::RefAll Fn::Select Fn::Split Fn::Sub Fn::ValueOf Fn::ValueOfAll`)

// foreignText reports a type whose Ref or attributes can return any text from
// outside of the template: that of a function, an extension or another stack.
func foreignText(kind string) bool {
	return !strings.HasPrefix(kind, "AWS::") || slices.Contains([]string{"AWS::CloudFormation::CustomResource",
		"AWS::CloudFormation::WaitCondition", "AWS::ServiceCatalog::CloudFormationProvisionedProduct"}, kind)
}

// cuts returns the characters where a function can divide a text of the
// template, and whether these are all.
func (v Values) cuts() (first string, known bool) {
	known = true
	for _, declaration := range fields(v.template.document["Parameters"]) {
		if kind, _ := fields(declaration)["Type"].(string); strings.Contains(kind, "List<") || kind == "CommaDelimitedList" {
			first += ","
		}
	}
	var look func(value any)
	look = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				look(item)
			}
		case map[string]any:
			if arguments, _ := value["Fn::Split"].([]any); len(arguments) != 0 {
				separator, _ := arguments[0].(string)
				start, _ := utf8.DecodeRuneInString(separator)
				first, known = first+string(start), known && separator != ""
			}
			for _, item := range value {
				look(item)
			}
		}
	}
	look(v.template.document)
	return first, known
}

// keyProperty recognizes a property with a key of AWS KMS.
var keyProperty = regexp.MustCompile(`(?i)^([^:]*(kms|cmk|encryption\w*key|managedkey|keymanagement)[^:]*|key(arn|id))$`)

// foreignKey reports a property with a key of AWS KMS that is none of the stack,
// as far as the template tells. Its service then asks AWS KMS about that key.
func (v Values) foreignKey(value any) bool {
	switch value := value.(type) {
	case []any:
		return slices.ContainsFunc(value, v.foreignKey)
	case map[string]any:
		for name, item := range value {
			settled, stated, known := v.settle(item)
			_, text := settled.(string)
			if key := keyProperty.MatchString(name) && (!known || stated && (text || computed(fields(settled)))); key && v.resources(item, "AWS::KMS::Key") == nil || !key && v.foreignKey(item) {
				return true
			}
		}
	}
	return false
}

// reads returns the services that CloudFormation asks for the values of dynamic
// references and of parameters in AWS Systems Manager, and AWS KMS if a resource
// uses a foreign key. A text that nobody can read here can be a reference to
// both of the first.
func (v Values) reads(tags map[string]string) []string {
	services := map[string]bool{}
	unread := func() { services["ssm"], services["secretsmanager"] = true, true }
	first, known := v.cuts()
	if !known {
		unread()
	}
	for _, name := range references(v.template.document) {
		if kind, stated := fields(v.template.resources[name])["Type"].(string); stated && foreignText(kind) {
			unread()
		}
	}
	var look func(value any)
	look = func(value any) {
		switch value := value.(type) {
		case string:
			// A part of a divided text can be the start of a reference.
			parts := strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(first, r) })
			for _, part := range append(parts, value) {
				for _, match := range reference.FindAllStringSubmatch(part, -1) {
					name := match[1] + match[2] + match[3]
					services["ssm"] = services["ssm"] || name != "secretsmanager"
					services["secretsmanager"] = services["secretsmanager"] || name != "ssm"
				}
			}
		case []any:
			for _, item := range value {
				look(item)
			}
		case map[string]any:
			if text, readable := v.text(value); readable {
				look(text) // A function can join the parts of a reference.
			}
			for name, item := range value {
				if strings.HasPrefix(name, "Fn::") && !slices.Contains(readFunctions, name) {
					unread()
				}
				look(name)
				look(item)
			}
		}
	}
	look(v.template.document)
	for name, declaration := range fields(v.template.document["Parameters"]) {
		look(v.given[name])
		kind, _ := fields(declaration)["Type"].(string)
		if slices.Contains(v.kept, name) || strings.HasPrefix(kind, "AWS::SSM::Parameter::Value<") {
			unread()
		}
		services["ssm"] = services["ssm"] || strings.HasPrefix(kind, "AWS::SSM::Parameter::")
	}
	for name, value := range tags {
		look(name)
		look(value)
	}
	services["kms"] = slices.ContainsFunc(slices.Collect(maps.Values(v.template.resources)), func(resource any) bool {
		kind, _ := fields(resource)["Type"].(string)
		properties := fields(fields(resource)["Properties"])
		// The key for a usage plan is one of Amazon API Gateway.
		return kind != "AWS::ApiGateway::UsagePlanKey" && v.foreignKey(properties) || listed(hiddenKeys, kind, properties) && v.parents(kind, properties) == nil
	})
	maps.DeleteFunc(services, func(_ string, asked bool) bool { return !asked })
	return slices.Sorted(maps.Keys(services))
}

// calls reports whether a value uses a template function.
func calls(value any, function string) bool {
	switch v := value.(type) {
	case []any:
		return slices.ContainsFunc(v, func(item any) bool { return calls(item, function) })
	case map[string]any:
		for name, item := range v {
			if name == function || calls(item, function) {
				return true
			}
		}
	}
	return false
}

var onlyResource = regexp.MustCompile(`^\$\{([A-Za-z0-9]+)(\.[A-Za-z0-9.]+)?\}$`)

// resources returns the resources of a type that a property names, or none if
// it can name anything else.
func (v Values) resources(value any, kind string) []string {
	value, _, known := v.settle(value)
	if !known {
		return nil
	}
	list, several := value.([]any)
	if !several {
		list = []any{value}
	}
	var found []string
	for _, item := range list {
		item, _, _ := v.settle(item)
		call := fields(item)
		name, _ := call["Ref"].(string)
		if name == "" {
			name, _ = attributeOf(call)
		}
		if text, _ := call["Fn::Sub"].(string); name == "" {
			if match := onlyResource.FindStringSubmatch(text); match != nil {
				name = match[1]
			}
		}
		if len(call) != 1 || fields(v.template.resources[name])["Type"] != kind {
			return nil
		}
		if !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	return found
}

// passedTo returns the service that gets a role from a resource. IAM itself
// takes a role only for an instance profile, and a custom resource none.
func passedTo(kind string, properties map[string]any) string {
	if strings.HasPrefix(kind, "AWS::IAM::") && kind != "AWS::IAM::InstanceProfile" || !strings.HasPrefix(kind, "AWS::") || kind == "AWS::CloudFormation::CustomResource" {
		return ""
	}
	if listed(hiddenRoles, kind, properties) {
		return UnknownService
	}
	if !namesRole(properties) {
		return ""
	}
	if service := roleTakers[kind]; service != "" {
		return service
	}
	return UnknownService
}

func namesRole(value any) bool {
	switch v := value.(type) {
	case []any:
		return slices.ContainsFunc(v, namesRole)
	case map[string]any:
		for name, item := range v {
			if roleProperty.MatchString(name) || namesRole(item) {
				return true
			}
		}
	}
	return false
}

// tags reads tags in either form that CloudFormation has: a list of keys and
// values, or an object. They are incomplete if a key is unknown.
func (v Values) tags(value any) Tags {
	tags := Tags{Complete: true, Values: map[string]string{}}
	add := func(key, value any) bool {
		name, ok := v.text(key)
		if !ok || dynamic(name) {
			return false
		}
		if _, twice := tags.Values[name]; twice || slices.Contains(tags.Open, name) {
			return false // Nobody knows which one applies.
		}
		text, known := v.text(value)
		tags.state(name, text, known)
		return true
	}
	value, stated, known := v.settle(value)
	if !known {
		return Tags{}
	}
	if !stated {
		return tags
	}
	switch list := value.(type) {
	case []any:
		for _, item := range list {
			item, stated, known := v.settle(item)
			if !known || stated && !add(fields(item)["Key"], fields(item)["Value"]) {
				return Tags{}
			}
		}
	case map[string]any:
		if computed(list) {
			return Tags{}
		}
		for _, name := range slices.Sorted(maps.Keys(list)) {
			if !add(name, list[name]) {
				return Tags{}
			}
		}
	default:
		return Tags{}
	}
	return tags
}

// dynamic reports a text that CloudFormation replaces with a value of another
// service, such as a parameter or a secret.
func dynamic(text string) bool { return strings.Contains(text, "{{resolve:") }

func (t *Tags) state(name, value string, known bool) {
	if known && !dynamic(value) {
		t.Values[name] = value
	} else {
		t.Open = append(t.Open, name)
	}
}

// settle follows the conditions of a template to the value that applies. The
// value is not stated if the template removes it.
func (v Values) settle(value any) (settled any, stated, known bool) {
	for {
		call := fields(value)
		if _, conditional := call["Fn::If"]; !conditional || len(call) != 1 {
			return value, value != nil && call["Ref"] != "AWS::NoValue", true
		}
		branch, known := v.branch(call)
		if !known {
			return nil, false, false
		}
		value = branch
	}
}

// inherit adds the tags of the stack and those that CloudFormation sets itself.
// The ones of the resource come first.
func (t *Tags) inherit(stack, id string, tags map[string]string) {
	inherited := maps.Clone(tags)
	if inherited == nil {
		inherited = map[string]string{}
	}
	inherited["aws:cloudformation:stack-name"], inherited["aws:cloudformation:logical-id"] = stack, id
	for name, value := range inherited {
		if _, stated := t.Values[name]; !stated && !slices.Contains(t.Open, name) {
			t.state(name, value, true)
		}
	}
	if id := "aws:cloudformation:stack-id"; !slices.Contains(t.Open, id) {
		t.Open = append(t.Open, id)
	}
	slices.Sort(t.Open)
}
