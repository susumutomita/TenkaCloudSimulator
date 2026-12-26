package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// functionTarget reads the name and the alias in what CloudFormation accepts as
// TargetFunctionArn: a name, an ARN or a part of an ARN.
var functionTarget = regexp.MustCompile(`^(?:(?:arn:aws:lambda:([a-z0-9-]+):)?(?:([0-9]{12}):)?function:)?([a-zA-Z0-9_-]{1,64})(?::([a-zA-Z0-9_-]{1,128}))?$`)

// The operations of the Lambda API, and the property that names the function.
const (
	readsURL   = "GetFunctionUrlConfig"
	createsURL = "CreateFunctionUrlConfig"
	updatesURL = "UpdateFunctionUrlConfig"
	deletesURL = "DeleteFunctionUrlConfig"
	urlTarget  = "TargetFunctionArn"
)

// functionURLAddress names one function URL. The account is empty if the target
// does not name one.
type functionURLAddress struct{ account, name, qualifier string }

// elsewhere reports whether the target means a function of another account than
// the one that was found by its name.
func (a functionURLAddress) elsewhere(arn string) bool {
	return a.account != "" && !strings.Contains(arn, ":"+a.account+":function:")
}

func parseFunctionTarget(region, target, qualifier string) (functionURLAddress, error) {
	parts := functionTarget.FindStringSubmatch(target)
	if parts == nil || parts[1] != "" && parts[1] != region || parts[4] != "" && qualifier != "" && parts[4] != qualifier {
		return functionURLAddress{}, provision.NewFault(readsURL, urlTarget, "invalid TargetFunctionArn or Qualifier")
	}
	return functionURLAddress{parts[2], parts[3], parts[4] + strings.TrimPrefix(qualifier, parts[4])}, nil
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

// text is the configuration without the settings that change nothing, so two
// equal ones have the same text.
func (c functionURLConfig) text() string {
	if c.Cors.AllowCredentials != nil && *c.Cors.AllowCredentials == "false" {
		c.Cors.AllowCredentials = nil
	}
	if c.Cors.MaxAge != nil && *c.Cors.MaxAge == "0" {
		c.Cors.MaxAge = nil
	}
	data, _ := json.Marshal(c)
	return string(data)
}

// functionURL creates, changes and deletes the function URL of a stack through
// the Lambda API of the emulator. It only reaches functions of the stack.
func (c *provisionChannel) functionURL(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return "", nil, c.deleteFunctionURL(ctx, region, request)
	}
	status, start, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about(createsURL, "StackId", err)
	}
	var wanted struct {
		TargetFunctionArn, Qualifier string
		functionURLConfig
	}
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil {
		return "", nil, provision.NewFault(createsURL, "ResourceProperties", "invalid properties of a function URL")
	}
	if wanted.InvokeMode == "" {
		wanted.InvokeMode = "BUFFERED" // An update must also undo another mode.
	}
	address, arn, err := c.urlOfStack(ctx, region, request.StackId, wanted.TargetFunctionArn, wanted.Qualifier)
	if err != nil {
		return "", nil, err
	}
	switch {
	case arn == "":
		return "", nil, provision.NewFault(createsURL, urlTarget, "the function does not exist")
	case address.elsewhere(arn):
		return "", nil, provision.NewFault(createsURL, urlTarget, "the function belongs to another account")
	}
	method, operation := http.MethodPost, provision.Word(createsURL)
	if request.RequestType == "Update" {
		if err := c.unusedURL(ctx, region, request, arn); err != nil {
			return "", nil, err
		}
		// The URL exists if only its settings change, or if CloudFormation goes
		// back to the function that it had before.
		present, err := c.presentURL(ctx, region, address)
		if err != nil {
			return "", nil, err
		}
		if present.FunctionArn != "" && request.PhysicalResourceId != arn && status != "UPDATE_ROLLBACK_IN_PROGRESS" {
			// An earlier delivery of this request can have made it. So can another
			// new resource, but probably with other settings.
			if made, err := present.madeSince(start); err != nil || !made || present.text() != wanted.text() {
				return "", nil, cmp.Or(err, usedURL(createsURL))
			}
		}
		if present.FunctionArn == arn && present.text() == wanted.text() {
			return arn, present.attributes(), nil // The rollback of a refused change needs no permission.
		}
		if present.FunctionArn != "" {
			method, operation = http.MethodPut, updatesURL
		}
	}
	if err := c.allow(ctx, region, request, "lambda:"+operation, urlTarget, arn, urlKeys(wanted.AuthType)); err != nil {
		return "", nil, err
	}
	data, code, err := c.callFunctionURL(ctx, region, method, address, wanted.functionURLConfig)
	var created presentURL
	switch {
	case err != nil:
		return "", nil, publicly(unanswered(operation, urlTarget, 0), err)
	case code == http.StatusConflict:
		return "", nil, usedURL(operation)
	case code/100 != 2:
		return "", nil, unanswered(operation, urlTarget, code)
	case json.Unmarshal(data, &created) != nil || created.FunctionUrl == "" || created.FunctionArn != arn:
		return "", nil, provision.NewFault(operation, urlTarget, incomplete)
	}
	return arn, created.attributes(), nil
}

func usedURL(operation provision.Word) error {
	return provision.NewFault(operation, urlTarget, "the function already has a function URL")
}

func urlKeys(auth string) map[string]string {
	return map[string]string{"lambda:functionurlauthtype": auth}
}

// presentURL is a function URL that exists.
type presentURL struct {
	FunctionUrl, FunctionArn, CreationTime string
	functionURLConfig
}

func (u presentURL) attributes() map[string]any {
	return map[string]any{"FunctionUrl": u.FunctionUrl, "FunctionArn": u.FunctionArn}
}

// madeSince reports whether the URL is not older than a change of its stack.
func (u presentURL) madeSince(start time.Time) (bool, error) {
	created, err := time.Parse(time.RFC3339Nano, u.CreationTime)
	if err != nil {
		return false, provision.NewFault(readsURL, "CreationTime", incomplete)
	}
	return !created.Before(start), nil
}

// presentURL returns nothing if the function has no such URL.
func (c *provisionChannel) presentURL(ctx context.Context, region string, address functionURLAddress) (found presentURL, err error) {
	data, code, err := c.callFunctionURL(ctx, region, http.MethodGet, address, nil)
	switch {
	case err != nil:
		return found, publicly(unanswered(readsURL, urlTarget, 0), err)
	case code == http.StatusNotFound:
		return found, nil
	case code != http.StatusOK:
		return found, unanswered(readsURL, urlTarget, code)
	case json.Unmarshal(data, &found) != nil || found.FunctionUrl == "" || found.FunctionArn == "":
		return presentURL{}, provision.NewFault(readsURL, urlTarget, incomplete)
	}
	return found, nil
}

// urlOfStack finds a function of the stack. The ARN of the URL is its physical
// ID. It is empty if the function does not exist.
func (c *provisionChannel) urlOfStack(ctx context.Context, region, stack, target, qualifier string) (address functionURLAddress, arn string, err error) {
	if address, err = parseFunctionTarget(region, target, qualifier); err != nil {
		return address, "", err
	}
	function, err := c.stackFunction(ctx, region, stack, address.name)
	if err != nil {
		return address, "", publicly(provision.NewFault("GetFunction", urlTarget, "the function cannot be read or does not belong to the stack"), err)
	}
	if arn = function.FunctionArn; arn != "" && address.qualifier != "" {
		arn += ":" + address.qualifier
	}
	return address, arn, nil
}

func (c *provisionChannel) deleteFunctionURL(ctx context.Context, region string, request customRequest) error {
	const field = "PhysicalResourceId"
	physical := request.PhysicalResourceId
	if !strings.HasPrefix(physical, "arn:") {
		// The creation failed, or an update is undone: then the emulator sends a
		// name of its own, and only its events have the ARN.
		created, err := c.createdURL(ctx, region, request)
		if err != nil || created == "" {
			return about(deletesURL, field, err)
		}
		physical = created
	}
	address, arn, err := c.urlOfStack(ctx, region, request.StackId, physical, "")
	switch {
	case err != nil:
		return err
	case arn == "":
		return nil // The URL ended with its function.
	case arn != physical:
		return provision.NewFault(deletesURL, field, "it is not the ARN of a function of the stack")
	}
	if _, _, err := c.asks(ctx, region, request); err != nil {
		return about(deletesURL, "StackId", err)
	}
	if err := c.unusedURL(ctx, region, request, arn); err != nil {
		return err
	}
	present, err := c.presentURL(ctx, region, address)
	if err != nil || present.FunctionArn == "" {
		return err
	}
	if err := c.allow(ctx, region, request, "lambda:"+deletesURL, field, arn, urlKeys(present.AuthType)); err != nil {
		return err
	}
	_, code, err := c.callFunctionURL(ctx, region, http.MethodDelete, address, nil)
	if err != nil {
		return publicly(unanswered(deletesURL, field, 0), err)
	}
	if code/100 != 2 && code != http.StatusNotFound {
		return unanswered(deletesURL, field, code)
	}
	return nil
}

// createdURL returns the ARN of the URL that a stack created for a resource
// since its caller's last change began, or nothing.
func (c *provisionChannel) createdURL(ctx context.Context, region string, request customRequest) (string, error) {
	arn, complete, err := c.createdARN(ctx, region, request)
	if err != nil || complete || arn != "" {
		return arn, err
	}
	return c.recentURL(ctx, region, request)
}

// createdARN returns the physical ID that a stack got for a resource since its
// caller's last change began, or nothing. It is not complete if the emulator
// has dropped events of the change. A rollback is an operation of its own and
// follows that change.
func (c *provisionChannel) createdARN(ctx context.Context, region string, request customRequest) (arn string, complete bool, err error) {
	change := ""
	err = c.poll(ctx, func(ctx context.Context) error {
		return c.events(ctx, region, request.StackId, "", func(event stackEvent) bool {
			if strings.HasSuffix(event.Kind, "ROLLBACK") || event.Kind == "CREATE_CHANGESET" {
				return true
			}
			if change == "" {
				change = event.Operation
			}
			switch {
			case event.Operation != change || event.Physical == request.StackId && event.Status == "CREATE_IN_PROGRESS":
				complete = true
			case event.Logical == request.LogicalResourceId && event.Type == request.ResourceType && event.Status == "CREATE_COMPLETE" && strings.HasPrefix(event.Physical, "arn:"):
				arn = event.Physical
			}
			return !complete && arn == ""
		})
	})
	return arn, complete, err
}

// recentURL does the same if the emulator has dropped events of the change. A
// function has one URL for each qualifier, and nobody but the stack creates the
// URL of its resource while it changes.
func (c *provisionChannel) recentURL(ctx context.Context, region string, request customRequest) (string, error) {
	var wanted struct{ TargetFunctionArn, Qualifier string }
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil {
		return "", nil // The creation was refused.
	}
	if _, err := parseFunctionTarget(region, wanted.TargetFunctionArn, wanted.Qualifier); err != nil {
		return "", nil
	}
	address, arn, err := c.urlOfStack(ctx, region, request.StackId, wanted.TargetFunctionArn, wanted.Qualifier)
	if err != nil || arn == "" || address.elsewhere(arn) {
		return "", err
	}
	present, err := c.presentURL(ctx, region, address)
	if err != nil || present.FunctionArn == "" {
		return "", err
	}
	last, err := c.lastChange(ctx, region, request.StackId)
	if err != nil {
		return "", err
	}
	if made, err := present.madeSince(last.start()); err != nil || !made {
		return "", err
	}
	return arn, nil
}

// unusedURL refuses a function URL that another resource of the stack has.
func (c *provisionChannel) unusedURL(ctx context.Context, region string, request customRequest, arn string) error {
	return c.unused(ctx, region, request, arn, provision.NewFault(readsURL, urlTarget, "the function URL belongs to another resource of the stack"))
}

// unused returns taken if another resource of the stack with the type of this
// one has the physical ID arn.
func (c *provisionChannel) unused(ctx context.Context, region string, request customRequest, arn string, taken error) error {
	var stack struct {
		Resources []stackResource `xml:"DescribeStackResourcesResult>StackResources>member"`
	}
	if err := c.describe(ctx, region, "DescribeStackResources", request.StackId, &stack); err != nil {
		return provision.NewFault("DescribeStackResources", "StackId", "the resources of the stack cannot be read")
	}
	if slices.ContainsFunc(stack.Resources, func(resource stackResource) bool {
		return resource.Type == request.ResourceType && resource.Physical == arn && resource.Logical != request.LogicalResourceId
	}) {
		return taken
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
	answer, status, err := c.emulator.rest(ctx, region, "lambda", method, "/2021-10-31/functions/"+address.name+"/url", query, body)
	c.emulator.serveFunctionURLs(answer)
	return answer, status, err
}
