package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// functionTarget reads the name and the alias in what CloudFormation accepts as
// TargetFunctionArn: a name, an ARN or a part of an ARN.
var functionTarget = regexp.MustCompile(`^(?:(?:arn:aws:lambda:([a-z0-9-]+):)?(?:[0-9]{12}:)?function:)?([a-zA-Z0-9_-]{1,64})(?::([a-zA-Z0-9_-]{1,128}))?$`)

// functionURLAddress names one function URL.
type functionURLAddress struct{ name, qualifier string }

func parseFunctionTarget(region, target, qualifier string) (functionURLAddress, error) {
	parts := functionTarget.FindStringSubmatch(target)
	if parts == nil || parts[1] != "" && parts[1] != region || parts[3] != "" && qualifier != "" && parts[3] != qualifier {
		return functionURLAddress{}, errors.New("invalid TargetFunctionArn or Qualifier of a function URL")
	}
	return functionURLAddress{parts[2], parts[3] + strings.TrimPrefix(qualifier, parts[3])}, nil
}

// functionURLConfig is the body of the Lambda API. CloudFormation gives a
// custom resource every number and boolean as text.
type functionURLConfig struct {
	AuthType   string
	InvokeMode string
	Cors       functionURLCors
}

type functionURLCors struct {
	AllowCredentials *looseValue `json:",omitempty"`
	AllowHeaders     []string    `json:",omitempty"`
	AllowMethods     []string    `json:",omitempty"`
	AllowOrigins     []string    `json:",omitempty"`
	ExposeHeaders    []string    `json:",omitempty"`
	MaxAge           *looseValue `json:",omitempty"`
}

// looseValue is a number or a boolean that can be in quotes.
type looseValue string

func (v *looseValue) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	var number int
	if text != "true" && text != "false" && json.Unmarshal([]byte(text), &number) != nil {
		return errors.New("neither a number nor a boolean")
	}
	*v = looseValue(text)
	return nil
}

func (v looseValue) MarshalJSON() ([]byte, error) { return []byte(v), nil }

// functionURL creates, changes and deletes the function URL of a stack through
// the Lambda API of the emulator. Anyone who may publish to the topic can send
// such a request, so it only reaches functions of the stack that it names.
func (c *provisionChannel) functionURL(ctx context.Context, region string, request customRequest, status string) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return "", nil, c.deleteFunctionURL(ctx, region, request)
	}
	if !c.asks(ctx, region, request, status) {
		return "", nil, errors.New("the function URL does not belong to a stack that is changing it")
	}
	var wanted struct {
		TargetFunctionArn, Qualifier string
		functionURLConfig
	}
	if err := json.Unmarshal(request.ResourceProperties, &wanted); err != nil {
		return "", nil, errors.New("invalid properties of a function URL")
	}
	if wanted.InvokeMode == "" {
		wanted.InvokeMode = "BUFFERED" // An update must also undo another mode.
	}
	address, err := parseFunctionTarget(region, wanted.TargetFunctionArn, wanted.Qualifier)
	if err != nil {
		return "", nil, err
	}
	function, err := c.stackFunction(ctx, region, request.StackId, address.name)
	if err != nil {
		return "", nil, err
	}
	arn := function.url(address)
	if arn == "" {
		return "", nil, fmt.Errorf("the function %s does not exist", address.name)
	}
	method := http.MethodPost
	if request.RequestType == "Update" {
		// The URL exists if only its settings change, or if CloudFormation goes
		// back to the function that it had before.
		if err := c.unusedURL(ctx, region, request, arn); err != nil {
			return "", nil, err
		}
		_, code, err := c.callFunctionURL(ctx, region, http.MethodGet, address, nil)
		if err != nil {
			return "", nil, err
		}
		if code == http.StatusOK {
			method = http.MethodPut
		}
	}
	data, code, err := c.callFunctionURL(ctx, region, method, address, wanted.functionURLConfig)
	if err != nil {
		return "", nil, err
	}
	var created struct{ FunctionUrl, FunctionArn string }
	if code/100 != 2 || json.Unmarshal(data, &created) != nil || created.FunctionUrl == "" || created.FunctionArn != arn {
		return "", nil, fmt.Errorf("the AWS Emulator refused the function URL: %s", lambdaReason(data, code))
	}
	return arn, map[string]any{"FunctionUrl": created.FunctionUrl, "FunctionArn": arn}, nil
}

func (c *provisionChannel) deleteFunctionURL(ctx context.Context, region string, request customRequest) error {
	physical := request.PhysicalResourceId
	if !strings.HasPrefix(physical, "arn:") {
		// The creation failed, or an update is undone: then the emulator sends a
		// name of its own, and only its events have the ARN.
		created := slices.IndexFunc(c.operation(ctx, region, request), func(event stackResource) bool {
			physical = event.Physical
			return event.Status == "CREATE_COMPLETE" && strings.HasPrefix(physical, "arn:")
		})
		if created < 0 {
			return nil
		}
	}
	address, err := parseFunctionTarget(region, physical, "")
	if err != nil {
		return err
	}
	// The stack keeps no URL that it has replaced.
	current, ok := c.listed(ctx, region, request.StackId, request.LogicalResourceId)
	replaced := ok && current.Type == provision.FunctionURLType && current.Physical != physical
	if !replaced && !c.asks(ctx, region, request, "DELETE_IN_PROGRESS") {
		return errors.New("the function URL belongs to a stack that keeps it")
	}
	function, err := c.stackFunction(ctx, region, request.StackId, address.name)
	if err != nil {
		return err
	}
	arn := function.url(address)
	if arn == "" {
		return nil // The URL ended with its function.
	}
	if err := c.unusedURL(ctx, region, request, arn); err != nil {
		return err
	}
	data, code, err := c.callFunctionURL(ctx, region, http.MethodDelete, address, nil)
	if err != nil {
		return err
	}
	if code/100 != 2 && code != http.StatusNotFound {
		return fmt.Errorf("the AWS Emulator refused to delete the function URL: %s", lambdaReason(data, code))
	}
	return nil
}

type stackFunction struct{ FunctionArn, Role string }

// url is the physical ID of a URL of this function, or "" if the function does
// not exist.
func (f stackFunction) url(address functionURLAddress) string {
	if f.FunctionArn == "" || address.qualifier == "" {
		return f.FunctionArn
	}
	return f.FunctionArn + ":" + address.qualifier
}

// stackFunction reads a function of a stack. It returns none if the function
// does not exist. The emulator writes the tag, and no caller can.
func (c *provisionChannel) stackFunction(ctx context.Context, region, stack, name string) (stackFunction, error) {
	var none stackFunction
	data, code, err := c.emulator.rest(ctx, region, "lambda", http.MethodGet, "/2015-03-31/functions/"+name, nil, nil)
	if err != nil || code == http.StatusNotFound {
		return none, err
	}
	var function struct {
		Configuration stackFunction
		Tags          map[string]string
	}
	if code != http.StatusOK || json.Unmarshal(data, &function) != nil {
		return none, fmt.Errorf("cannot read the function %s: %s", name, lambdaReason(data, code))
	}
	if function.Tags["aws:cloudformation:stack-id"] != stack {
		return none, fmt.Errorf("the function %s does not belong to the stack", name)
	}
	return function.Configuration, nil
}

// unusedURL refuses a function URL that another resource of the stack has.
func (c *provisionChannel) unusedURL(ctx context.Context, region string, request customRequest, arn string) error {
	var stack struct {
		Resources []stackResource `xml:"DescribeStackResourcesResult>StackResources>member"`
	}
	if !c.describe(ctx, region, "DescribeStackResources", request.StackId, &stack) {
		return errors.New("cannot read the stack of a function URL")
	}
	for _, resource := range stack.Resources {
		if resource.Type == provision.FunctionURLType && resource.Physical == arn && resource.Logical != request.LogicalResourceId {
			return fmt.Errorf("the function URL belongs to the resource %s", resource.Logical)
		}
	}
	return nil
}

func (c *provisionChannel) callFunctionURL(ctx context.Context, region, method string, address functionURLAddress, config any) ([]byte, int, error) {
	query := url.Values{}
	if address.qualifier != "" {
		query.Set("Qualifier", address.qualifier)
	}
	var body []byte
	if config != nil {
		var err error
		if body, err = json.Marshal(config); err != nil {
			return nil, 0, err
		}
	}
	return c.emulator.rest(ctx, region, "lambda", method, "/2021-10-31/functions/"+address.name+"/url", query, body)
}

// lambdaReason is the message of a Lambda error.
func lambdaReason(data []byte, code int) string {
	var failure struct{ Message string }
	if json.Unmarshal(data, &failure) == nil && failure.Message != "" {
		return failure.Message
	}
	return fmt.Sprintf("HTTP %d", code)
}
