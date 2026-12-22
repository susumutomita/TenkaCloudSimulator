package aws

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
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
)

var webACLARN = regexp.MustCompile(`^arn:aws:wafv2:([a-z0-9-]+):[0-9]{12}:(?:global|regional)/webacl/[\w-]{1,128}/[0-9a-f-]{36}$`)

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
	if _, err := c.asks(ctx, region, request); err != nil {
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
		if owned, err = c.goesBack(ctx, region, request); err != nil {
			return "", nil, err
		}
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
	if err := c.callLogging(ctx, region, putsLogging, map[string]any{"LoggingConfiguration": wanted}, nil); err != nil {
		return "", nil, err
	}
	if !owned {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.logged[loggingOwner(request)] = madeLogging{arn, request.sent}
	}
	return arn, attributes, nil
}

// goesBack reports an update of the stack that is undone.
func (c *provisionChannel) goesBack(ctx context.Context, region string, request customRequest) (bool, error) {
	var stack struct {
		Status string `xml:"DescribeStacksResult>Stacks>member>StackStatus"`
	}
	if c.describe(ctx, region, "DescribeStacks", request.StackId, &stack) != nil || stack.Status == "" {
		return false, provision.NewFault(putsLogging, "StackId", provision.Word(errUnread))
	}
	return request.RequestType == "Update" && stack.Status == "UPDATE_ROLLBACK_IN_PROGRESS", nil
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
	switch err := c.callLogging(ctx, region, readsLogging, map[string]string{loggedACL: arn}, &answer); {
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

func (c *provisionChannel) callLogging(ctx context.Context, region, operation string, input, output any) error {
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
	if _, err := c.asks(ctx, region, request); err != nil {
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
	if err := c.callLogging(ctx, region, endsLogging, map[string]string{loggedACL: arn}, nil); err != nil && !unlogged(err) {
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
