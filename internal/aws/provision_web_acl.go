package aws

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// The operations of the WAF API, and the property that names the web ACL.
const (
	readsLogging = "GetLoggingConfiguration"
	putsLogging  = "PutLoggingConfiguration"
	endsLogging  = "DeleteLoggingConfiguration"
	loggedACL    = "ResourceArn"
	readsWebACL  = "GetWebACL"
	changesACL   = "UpdateWebACL"
	changedACL   = "WebACLArn"
)

var webACLARN = regexp.MustCompile(`^arn:aws:wafv2:([a-z0-9-]+):[0-9]{12}:(global|regional)/webacl/([\w-]{1,128})/([0-9a-f-]{36})$`)

// wafKinds are the resources that the settings of a web ACL can name, and the
// web ACL itself, with their part of an ARN.
var wafKinds = map[string]string{stackWebACL: "webacl", "AWS::WAFv2::IPSet": "ipset", "AWS::WAFv2::RegexPatternSet": "regexpatternset", "AWS::WAFv2::RuleGroup": "rulegroup"}

// wafScopes are the scopes of the WAF API, by their part of an ARN.
var wafScopes = map[string]string{"global": "CLOUDFRONT", "regional": "REGIONAL"}

var wafReference = regexp.MustCompile(`^[\w-]{1,128}\|([0-9a-f-]{36})\|(?:CLOUDFRONT|REGIONAL)$`)

// wafID reads the ID of a WAF resource from its reference.
func wafID(request customRequest) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return request.PhysicalResourceId, nil, nil
	}
	var wanted struct{ Reference string }
	_ = json.Unmarshal(request.ResourceProperties, &wanted)
	parts := wafReference.FindStringSubmatch(wanted.Reference)
	if parts == nil {
		return "", nil, provision.NewFault(answers, "Reference", "invalid reference to a WAF resource")
	}
	return parts[1], map[string]any{"Id": parts[1]}, nil
}

// parameters returns the values that the parameters of a stack have now, and the
// names of those with NoEcho, whose value nobody can read.
func (s *stackProvisioner) parameters(ctx context.Context, region, stack string) (values map[string]string, hidden []string, err error) {
	var answer struct {
		Parameters []struct {
			Name  string `xml:"ParameterKey"`
			Value string `xml:"ParameterValue"`
		} `xml:"DescribeStacksResult>Stacks>member>Parameters>member"`
	}
	if s.channel.describe(ctx, region, "DescribeStacks", stack, &answer) != nil {
		return nil, nil, fmt.Errorf("cannot read the parameters of the stack %s", stack)
	}
	values = map[string]string{}
	for _, parameter := range answer.Parameters {
		if parameter.Value == "****" {
			hidden = append(hidden, parameter.Name)
		} else {
			values[parameter.Name] = parameter.Value
		}
	}
	return values, hidden, nil
}

// values returns what an update changes the values of a stack to, and those that it has
// now. The emulator takes the value that a parameter has now, if the request does not
// state another one. There are none if Tenka cannot read the present template: Render
// did not write it, and the emulator owns the error.
func (s *stackProvisioner) values(ctx context.Context, region, stack string, template *provision.Template, present []byte, input stackInput) (now, was *provision.Values, err error) {
	old, err := provision.Parse(present, region)
	if err != nil {
		return nil, nil, nil
	}
	values, hidden, err := s.parameters(ctx, region, stack)
	if err != nil {
		return nil, nil, err
	}
	before := old.Values(values, hidden)
	maps.Copy(values, input.given)
	after := template.Values(values, hidden)
	return &after, &before, nil
}

// keepWebACLs returns the web ACLs whose settings the update changes.
func (s *stackProvisioner) keepWebACLs(ctx context.Context, region, stack string, template *provision.Template, present []byte, input stackInput) ([]string, error) {
	now, was, err := s.values(ctx, region, stack, template, present, input)
	if was == nil {
		return nil, err
	}
	return template.KeepWebACLs(*now, *was, func() (map[string]string, error) {
		account, err := s.emulator.account(ctx, region)
		if err != nil {
			return nil, err
		}
		return s.emulator.stackIDs(ctx, region, stack, func(resource stackResource) string {
			kind, id := wafKinds[resource.Type], strings.Split(resource.Physical, "|")
			for place, scope := range wafScopes {
				if kind != "" && len(id) == 3 && id[2] == scope {
					return "arn:aws:wafv2:" + region + ":" + account + ":" + place + "/" + kind + "/" + id[0] + "/" + id[1]
				}
			}
			return ""
		})
	})
}

// The members of the WAF API that are numbers and booleans. CloudFormation sends
// both to a custom resource as text.
var (
	wafNumbers = []string{"AsnList", "EvaluationWindowSec", "FailureCodes", "ImmunityTime", "Limit", "Priority", "ResponseCode", "Size", "SuccessCodes"}
	wafFlags   = []string{"CloudWatchMetricsEnabled", "EnableMachineLearning", "EnableRegexInPath", "ExcludeRateBasedDetails", "ExcludeRuleMatchDetails", "SampledRequestsEnabled"}
)

// wafInput returns the property name of a template as the WAF API takes it. A
// text that is no number stays, and WAF refuses it.
func wafInput(name string, value any) any {
	switch value := value.(type) {
	case string:
		number, err := strconv.ParseInt(value, 10, 64)
		on := strings.EqualFold(value, "true")
		switch {
		case err == nil && slices.Contains(wafNumbers, name):
			return float64(number)
		case (on || strings.EqualFold(value, "false")) && slices.Contains(wafFlags, name):
			return on
		}
	case []any:
		for i := range value {
			value[i] = wafInput(name, value[i])
		}
	case map[string]any:
		result := make(map[string]any, len(value))
		for name, item := range value {
			item = wafInput(name, item)
			// A custom response body can have any name, but it is no text.
			if text, ok := item.(string); ok {
				switch {
				case name == "Arn":
					name = "ARN"
				case name == "SearchString":
					item = base64.StdEncoding.EncodeToString([]byte(text))
				case name == "SearchStringBase64" && value["SearchString"] == nil:
					name = "SearchString"
				}
			}
			result[name] = item
		}
		return result
	}
	return value
}

// webACLInput returns the settings of a web ACL in the order that WAF keeps.
func webACLInput(properties map[string]any) map[string]any {
	input := object(wafInput("", properties))
	if rules, ok := input["Rules"].([]any); ok {
		priority := func(rule any) float64 { number, _ := object(rule)["Priority"].(float64); return number }
		slices.SortStableFunc(rules, func(a, b any) int { return cmp.Compare(priority(a), priority(b)) })
	}
	return input
}

// differs returns the name of a setting that is not as wanted, or nothing. WAF
// adds its defaults to the settings that it gets. So a setting that wanted
// leaves out only differs if it is still the one of other.
func differs(name string, present, wanted, other any) string {
	switch wanted := wanted.(type) {
	case map[string]any:
		has, ok := present.(map[string]any)
		if !ok {
			return name
		}
		others := object(other)
		for _, name := range slices.Sorted(maps.Keys(wanted)) {
			if found := differs(name, has[name], wanted[name], others[name]); found != "" {
				return found
			}
		}
		for name, value := range others {
			if _, stated := wanted[name]; !stated && differs(name, has[name], value, nil) == "" {
				return name
			}
		}
		return ""
	case []any:
		has, _ := present.([]any)
		if len(has) != len(wanted) {
			return name
		}
		others, _ := other.([]any)
		others = append(slices.Clip(others), make([]any, len(wanted))...)
		for i := range wanted {
			if found := differs(name, has[i], wanted[i], others[i]); found != "" {
				return found
			}
		}
		return ""
	}
	if present != wanted {
		return name
	}
	return ""
}

// usedByRules returns the ARNs of the IP sets, pattern sets and rule groups that
// the rules of a web ACL name, also inside of other statements. AWS asks for the
// permission to change the web ACL on each of them, too.
func usedByRules(rules any) (arns []string) {
	switch rules := rules.(type) {
	case []any:
		for _, item := range rules {
			arns = append(arns, usedByRules(item)...)
		}
	case map[string]any:
		for name, item := range rules {
			if arn, ok := item.(string); ok && name == "ARN" {
				arns = append(arns, arn)
			}
			arns = append(arns, usedByRules(item)...)
		}
	}
	slices.Sort(arns)
	return slices.Compact(arns)
}

// webACLSettings changes the settings of a web ACL through the WAF API of the
// emulator. The web ACL itself belongs to the emulator's CloudFormation.
func (c *provisionChannel) webACLSettings(ctx context.Context, region string, request customRequest) error {
	var stated, earlier struct {
		WebACLArn        string
		Settings, Before map[string]any
	}
	if json.Unmarshal(request.ResourceProperties, &stated) != nil || len(request.OldResourceProperties) != 0 && json.Unmarshal(request.OldResourceProperties, &earlier) != nil {
		return provision.NewFault(changesACL, "ResourceProperties", "invalid settings of a web ACL")
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return about(changesACL, "StackId", err)
	}
	wanted, other := stated.Settings, stated.Before
	switch {
	case request.RequestType == "Update":
		other = earlier.Settings
	case request.RequestType == "Delete" && strings.Contains(status, "ROLLBACK"):
		wanted, other = other, wanted
	case request.RequestType == "Delete":
		return nil // The web ACL ends too.
	}
	wanted, other = webACLInput(wanted), webACLInput(other)
	arn := webACLARN.FindStringSubmatch(stated.WebACLArn)
	if arn == nil || arn[1] != region {
		return provision.NewFault(changesACL, changedACL, "it is not the ARN of a web ACL in this Region")
	}
	scope, name, id := wafScopes[arn[2]], arn[3], arn[4]
	if err := c.owns(ctx, region, request, strings.TrimSuffix(request.LogicalResourceId, provision.WebACLSettingsSuffix), stackWebACL, name+"|"+id+"|"+scope); err != nil {
		return about(changesACL, changedACL, err)
	}
	read := func() (settings map[string]any, token string, err error) {
		var answer struct {
			WebACL    map[string]any
			LockToken string
		}
		err = c.callWAF(ctx, region, readsWebACL, map[string]string{"Name": name, "Id": id, "Scope": scope}, &answer)
		if err == nil && (answer.WebACL == nil || answer.LockToken == "") {
			err = provision.NewFault(readsWebACL, "", incomplete)
		}
		return answer.WebACL, answer.LockToken, err
	}
	present, token, err := read()
	if err != nil {
		return err
	}
	if differs("", present, wanted, other) == "" {
		return nil // The rollback of a refused change needs no permission.
	}
	if err := c.allow(ctx, region, request, "wafv2:"+changesACL, changedACL, stated.WebACLArn, nil); err != nil {
		return err
	}
	if used := usedByRules(wanted["Rules"]); len(used) != 0 {
		actions := make([]stackAction, len(used))
		for i, arn := range used {
			actions[i] = stackAction{"wafv2:" + changesACL, arn, nil}
		}
		if err := c.allowAll(ctx, region, request, "Settings", actions...); err != nil {
			return err
		}
	}
	input := maps.Clone(wanted)
	maps.Copy(input, map[string]any{"Name": name, "Id": id, "Scope": scope, "LockToken": token})
	if err := c.callWAF(ctx, region, changesACL, input, nil); err != nil {
		return err
	}
	if request.RequestType == "Delete" {
		return nil
	}
	// The emulator accepts names that it does not know, and drops them. It also
	// does so when it creates a web ACL.
	if present, _, err = read(); err != nil {
		return err
	}
	if lost := differs("", present, wanted, nil); lost != "" {
		return provision.NewFault(changesACL, "Settings", "the AWS Emulator does not keep "+provision.Word(lost))
	}
	return nil
}

// lacksRuleVersion reports a version of a managed rule group that AWS has and
// the emulator does not. The emulator judges every other version itself.
func (s *stackProvisioner) lacksRuleVersion(ctx context.Context, region string, version provision.RuleVersion) (bool, error) {
	if _, real := edgeManagedCatalog[version.Name].rules[version.Version]; !real || version.Version == "" || version.Vendor != "AWS" {
		return false, nil
	}
	var known struct{ Versions []struct{ Name string } }
	err := s.emulator.jsonCall(ctx, region, "wafv2", cognitoMedia, "ListAvailableManagedRuleGroupVersions",
		map[string]string{"VendorName": version.Vendor, "Name": version.Name, "Scope": version.Scope}, &known)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(known.Versions, func(one struct{ Name string }) bool { return one.Name == version.Version }), nil
}

// loggingConfig is the body of the WAF API without the fields that WAF sets.
type loggingConfig struct {
	ResourceArn           string
	LogDestinationConfigs []string
	RedactedFields        []any `json:",omitempty"`
	LoggingFilter         any   `json:",omitempty"`
}

// text is the same for two equal configurations.
func (c loggingConfig) text() string {
	data, _ := json.Marshal(c)
	return string(data)
}

// webACLLogging sets, changes and ends the logging of a web ACL through the WAF
// API of the emulator. A web ACL has one logging configuration at most, and its
// ARN is the physical ID.
func (c *provisionChannel) webACLLogging(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return "", nil, c.endLogging(ctx, region, request)
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about(putsLogging, "StackId", err)
	}
	wanted, err := parseLogging(region, request)
	if err != nil {
		return "", nil, err
	}
	arn := wanted.ResourceArn
	if err := c.unusedLogging(ctx, region, request, arn); err != nil {
		return "", nil, err
	}
	present, err := c.presentLogging(ctx, region, arn)
	if err != nil {
		return "", nil, err
	}
	attributes := map[string]any{"ManagedByFirewallManager": "false"}
	owned := request.RequestType == "Update" && request.PhysicalResourceId == arn
	if present.ResourceArn != "" && !owned {
		// CloudFormation goes back to the web ACL that the resource had before the
		// update. Its logging ends only with a completed update.
		owned = request.RequestType == "Update" && status == "UPDATE_ROLLBACK_IN_PROGRESS"
	}
	switch {
	case present.ResourceArn != "" && !owned:
		return "", nil, provision.NewFault(putsLogging, loggedACL, "the web ACL already has a logging configuration")
	case present.text() == wanted.text():
		return arn, attributes, nil // The rollback of a refused change needs no permission.
	}
	delivery, err := loggingActions(wanted)
	if err != nil {
		return "", nil, err
	}
	if err := c.allowAll(ctx, region, request, loggedACL, append([]stackAction{{"wafv2:" + putsLogging, arn, nil}}, delivery...)...); err != nil {
		return "", nil, err
	}
	if err := c.callWAF(ctx, region, putsLogging, map[string]any{"LoggingConfiguration": wanted}, nil); err != nil {
		return "", nil, err
	}
	if !owned {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.logged[loggingOwner(request)] = madeLogging{arn, request.sent}
	}
	return arn, attributes, nil
}

// loggingActions returns what AWS asks the caller for, besides the WAF action,
// because the delivery of the logs changes the destination. The AWS Emulator
// does not ask for it.
func loggingActions(config loggingConfig) (actions []stackAction, err error) {
	for _, destination := range config.LogDestinationConfigs {
		parts := strings.SplitN(destination, ":", 6)
		if len(parts) != 6 || parts[0] != "arn" {
			parts = make([]string, 6)
		}
		switch parts[2] {
		case "logs":
			for _, name := range []provision.Word{"logs:CreateLogDelivery", "logs:PutResourcePolicy", "logs:DescribeResourcePolicies", "logs:DescribeLogGroups"} {
				actions = append(actions, stackAction{name, "*", nil})
			}
		case "s3":
			bucket, _, _ := strings.Cut(destination, "/")
			actions = append(actions, stackAction{"logs:CreateLogDelivery", "*", nil}, stackAction{"s3:PutBucketPolicy", bucket, nil}, stackAction{"s3:GetBucketPolicy", bucket, nil})
		case "firehose":
			account := strings.Split(config.ResourceArn, ":")[4]
			actions = append(actions, stackAction{"firehose:ListDeliveryStreams", "*", nil},
				stackAction{"iam:CreateServiceLinkedRole", "arn:aws:iam::" + account + ":role/aws-service-role/wafv2.amazonaws.com/AWSServiceRoleForWAFV2Logging", map[string]string{"iam:awsservicename": "wafv2.amazonaws.com"}})
		default:
			return nil, provision.NewFault(putsLogging, "LogDestinationConfigs", "a destination must be a log group, a bucket or a delivery stream")
		}
	}
	return actions, nil
}

// madeLogging is the web ACL that got its logging for a resource last, and when
// the stack asked for it. The AWS Emulator drops events of a large stack.
type madeLogging struct {
	arn  string
	sent time.Time
}

func loggingOwner(request customRequest) string {
	return request.StackId + "\n" + request.LogicalResourceId
}

func parseLogging(region string, request customRequest) (wanted loggingConfig, err error) {
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil {
		return loggingConfig{}, provision.NewFault(putsLogging, "ResourceProperties", "invalid properties of a logging configuration")
	}
	if parts := webACLARN.FindStringSubmatch(wanted.ResourceArn); parts == nil || parts[1] != region {
		return loggingConfig{}, provision.NewFault(putsLogging, loggedACL, "it is not the ARN of a web ACL in this Region")
	}
	return wanted, nil
}

func (c *provisionChannel) unusedLogging(ctx context.Context, region string, request customRequest, arn string) error {
	return c.unused(ctx, region, request, arn, provision.NewFault(putsLogging, loggedACL, "the logging configuration belongs to another resource of the stack"))
}

// presentLogging returns nothing if the web ACL has no logging configuration or
// does not exist.
func (c *provisionChannel) presentLogging(ctx context.Context, region, arn string) (loggingConfig, error) {
	var answer struct{ LoggingConfiguration loggingConfig }
	switch err := c.callWAF(ctx, region, readsLogging, map[string]string{loggedACL: arn}, &answer); {
	case unlogged(err):
		return loggingConfig{}, nil
	case err != nil:
		return loggingConfig{}, err
	case answer.LoggingConfiguration.ResourceArn != arn:
		return loggingConfig{}, provision.NewFault(readsLogging, loggedACL, incomplete)
	}
	return answer.LoggingConfiguration, nil
}

// unlogged reports the error of WAF for a web ACL that does not exist or has no
// logging configuration.
func unlogged(err error) bool {
	var failure emulatorFailure
	return errors.As(err, &failure) && failure.code == "WAFNonexistentItemException"
}

func (c *provisionChannel) callWAF(ctx context.Context, region, operation string, input, output any) error {
	return c.emulator.jsonCall(ctx, region, "wafv2", cognitoMedia, operation, input, output)
}

func (c *provisionChannel) endLogging(ctx context.Context, region string, request customRequest) error {
	arn := request.PhysicalResourceId
	if !strings.HasPrefix(arn, "arn:") {
		// The creation failed, or an update is undone: then the emulator sends a
		// name of its own.
		created, err := c.createdLogging(ctx, region, request)
		if err != nil || created == "" {
			return about(endsLogging, "PhysicalResourceId", err)
		}
		arn = created
	}
	if parts := webACLARN.FindStringSubmatch(arn); parts == nil || parts[1] != region {
		return provision.NewFault(endsLogging, "PhysicalResourceId", "it is not the ARN of a web ACL in this Region")
	}
	if _, _, err := c.asks(ctx, region, request); err != nil {
		return about(endsLogging, "StackId", err)
	}
	if err := c.unusedLogging(ctx, region, request, arn); err != nil {
		return err
	}
	present, err := c.presentLogging(ctx, region, arn)
	if err != nil || present.ResourceArn == "" {
		return err
	}
	actions := []stackAction{{"wafv2:" + endsLogging, arn, nil}}
	if slices.ContainsFunc(present.LogDestinationConfigs, func(destination string) bool { return !strings.HasPrefix(destination, "arn:aws:firehose:") }) {
		actions = append(actions, stackAction{"logs:DeleteLogDelivery", "*", nil})
	}
	if err := c.allowAll(ctx, region, request, "PhysicalResourceId", actions...); err != nil {
		return err
	}
	if err := c.callWAF(ctx, region, endsLogging, map[string]string{loggedACL: arn}, nil); err != nil && !unlogged(err) {
		return err
	}
	return nil
}

// createdLogging returns the web ACL whose logging a stack configured for a
// resource since its caller's last change began, or nothing. If the emulator
// has dropped events of the change, only this process can know. Equal settings
// prove nothing.
func (c *provisionChannel) createdLogging(ctx context.Context, region string, request customRequest) (string, error) {
	arn, complete, err := c.createdARN(ctx, region, request)
	if err != nil || complete || arn != "" {
		return arn, err
	}
	wanted, err := parseLogging(region, request)
	if err != nil {
		return "", nil // The creation was refused.
	}
	c.mu.Lock()
	made, known := c.logged[loggingOwner(request)]
	c.mu.Unlock()
	if known {
		last, err := c.lastChange(ctx, region, request.StackId)
		if err != nil || made.arn != wanted.ResourceArn || !last.start().Before(made.sent.Add(time.Millisecond)) {
			return "", err // An earlier change made it, and the resource keeps it.
		}
		return made.arn, nil
	}
	present, err := c.presentLogging(ctx, region, wanted.ResourceArn)
	if err == nil && present.text() == wanted.text() {
		err = provision.NewFault(endsLogging, loggedACL, "it is unknown whether the stack made this logging configuration. Delete it if it did, or retain the resource")
	}
	return "", err
}
