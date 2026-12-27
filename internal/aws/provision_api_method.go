package aws

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// CloudFormation identifies a method by the API, resource and HTTP verb.
// Keeping the address in the physical ID lets CloudFormation retire the old
// method on replacement without deleting the one at the new path.
func gatewayPath(m provision.Method) string {
	return "/restapis/" + m.RestApiId + "/resources/" + m.ResourceId + "/methods/" + m.HttpMethod
}

func gatewayARN(region string, m provision.Method) string {
	return "arn:aws:apigateway:" + region + "::" + gatewayPath(m)
}

// GetMethod returns maps keyed by status, whereas the template has lists.
// Only the settings the callback owns are used to plan an in-place update.
type gatewayState struct {
	HTTPMethod        string
	AuthorizationType string
	APIKeyRequired    bool
	MethodResponses   map[string]provision.MethodResponse
	MethodIntegration struct {
		Type, PassthroughBehavior string
		RequestTemplates          map[string]string
		IntegrationResponses      map[string]provision.IntegrationResponse
	}
}

func desiredGateway(m provision.Method) *gatewayState {
	s := &gatewayState{HTTPMethod: m.HttpMethod, AuthorizationType: m.AuthorizationType, APIKeyRequired: m.ApiKeyRequired}
	i := &s.MethodIntegration
	i.Type, i.PassthroughBehavior, i.RequestTemplates = m.Integration.Type, m.Integration.PassthroughBehavior, m.Integration.RequestTemplates
	s.MethodResponses = map[string]provision.MethodResponse{}
	i.IntegrationResponses = map[string]provision.IntegrationResponse{}
	for _, r := range m.MethodResponses {
		s.MethodResponses[r.StatusCode] = r
	}
	for _, r := range m.Integration.IntegrationResponses {
		i.IntegrationResponses[r.StatusCode] = r
	}
	return s
}

func sameGatewayResponse(a, b provision.MethodResponse) bool {
	return a.StatusCode == b.StatusCode && maps.Equal(a.ResponseModels, b.ResponseModels) && maps.Equal(a.ResponseParameters, b.ResponseParameters)
}

func (s *gatewayState) sameIntegration(other *gatewayState) bool {
	a, b := s.MethodIntegration, other.MethodIntegration
	return a.Type == b.Type && a.PassthroughBehavior == b.PassthroughBehavior && maps.Equal(a.RequestTemplates, b.RequestTemplates) &&
		maps.EqualFunc(a.IntegrationResponses, b.IntegrationResponses, func(x, y provision.IntegrationResponse) bool {
			return x.StatusCode == y.StatusCode && x.SelectionPattern == y.SelectionPattern && maps.Equal(x.ResponseTemplates, y.ResponseTemplates) && maps.Equal(x.ResponseParameters, y.ResponseParameters)
		})
}

func (s *gatewayState) matches(other *gatewayState) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.HTTPMethod == other.HTTPMethod && s.AuthorizationType == other.AuthorizationType && s.APIKeyRequired == other.APIKeyRequired &&
		maps.EqualFunc(s.MethodResponses, other.MethodResponses, sameGatewayResponse) && s.sameIntegration(other)
}

type gatewayCall struct {
	operation    provision.Word
	verb, suffix string
	input        any
}

// gatewayWrites describes one change, including the writes needed to restore
// integration responses. The provider refuses a duplicate PutMethodResponse,
// and PutIntegration resets all of its integration responses.
func gatewayWrites(before, after *gatewayState) []gatewayCall {
	if after == nil {
		if before == nil {
			return nil
		}
		return []gatewayCall{{"DeleteMethod", http.MethodDelete, "", nil}}
	}
	var calls []gatewayCall
	if before == nil {
		calls = append(calls, gatewayCall{"PutMethod", http.MethodPut, "", map[string]any{"authorizationType": after.AuthorizationType, "apiKeyRequired": after.APIKeyRequired}})
		before = &gatewayState{}
	} else if before.APIKeyRequired != after.APIKeyRequired {
		calls = append(calls, gatewayCall{"UpdateMethod", http.MethodPatch, "", map[string]any{"patchOperations": []any{map[string]string{"op": "replace", "path": "/apiKeyRequired", "value": strconv.FormatBool(after.APIKeyRequired)}}}})
	}
	for _, code := range slices.Sorted(maps.Keys(before.MethodResponses)) {
		if !sameGatewayResponse(before.MethodResponses[code], after.MethodResponses[code]) {
			calls = append(calls, gatewayCall{"DeleteMethodResponse", http.MethodDelete, "/responses/" + code, nil})
		}
	}
	for _, code := range slices.Sorted(maps.Keys(after.MethodResponses)) {
		r := after.MethodResponses[code]
		if sameGatewayResponse(before.MethodResponses[code], r) {
			continue
		}
		input := map[string]any{}
		if len(r.ResponseModels) > 0 {
			input["responseModels"] = r.ResponseModels
		}
		if len(r.ResponseParameters) > 0 {
			input["responseParameters"] = r.ResponseParameters
		}
		calls = append(calls, gatewayCall{"PutMethodResponse", http.MethodPut, "/responses/" + code, input})
	}
	if before.sameIntegration(after) {
		return calls
	}
	integration := after.MethodIntegration
	input := map[string]any{"type": integration.Type, "passthroughBehavior": integration.PassthroughBehavior}
	if len(integration.RequestTemplates) > 0 {
		input["requestTemplates"] = integration.RequestTemplates
	}
	calls = append(calls, gatewayCall{"PutIntegration", http.MethodPut, "/integration", input})
	for _, code := range slices.Sorted(maps.Keys(integration.IntegrationResponses)) {
		r := integration.IntegrationResponses[code]
		input := map[string]any{}
		if r.SelectionPattern != "" {
			input["selectionPattern"] = r.SelectionPattern
		}
		if len(r.ResponseParameters) > 0 {
			input["responseParameters"] = r.ResponseParameters
		}
		if len(r.ResponseTemplates) > 0 {
			input["responseTemplates"] = r.ResponseTemplates
		}
		calls = append(calls, gatewayCall{"PutIntegrationResponse", http.MethodPut, "/integration/responses/" + code, input})
	}
	return calls
}

// A response code in the provider's description can become a path segment
// during recovery. Reject malformed maps before deriving any writes.
func validGatewayCode(key, value string) bool {
	return len(key) == 3 && key == value && key[0] >= '1' && key[0] <= '5' && key[1] >= '0' && key[1] <= '9' && key[2] >= '0' && key[2] <= '9'
}

type gatewayTarget struct {
	emulator *localEmulator
	region   string
	method   provision.Method
}

func (g gatewayTarget) read(ctx context.Context) (*gatewayState, error) {
	data, status, err := g.emulator.rest(ctx, g.region, "apigateway", http.MethodGet, gatewayPath(g.method), nil, nil)
	if err != nil {
		return nil, publicly(unanswered("GetMethod", "ResourceId", 0), err)
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, unanswered("GetMethod", "ResourceId", status)
	}
	var state gatewayState
	bad := provision.NewFault("GetMethod", "HttpMethod", "the method or its responses do not match the supported configuration")
	if json.Unmarshal(data, &state) != nil || state.HTTPMethod != g.method.HttpMethod || state.AuthorizationType != "NONE" ||
		state.MethodIntegration.Type != "" && state.MethodIntegration.Type != "MOCK" || len(state.MethodResponses) > 16 || len(state.MethodIntegration.IntegrationResponses) > 16 {
		return nil, bad
	}
	for key, response := range state.MethodResponses {
		if !validGatewayCode(key, response.StatusCode) {
			return nil, bad
		}
	}
	for key, response := range state.MethodIntegration.IntegrationResponses {
		if !validGatewayCode(key, response.StatusCode) {
			return nil, bad
		}
	}
	return &state, nil
}

func (g gatewayTarget) write(ctx context.Context, call gatewayCall) error {
	var data []byte
	if call.input != nil {
		var err error
		data, err = json.Marshal(call.input)
		if err != nil {
			return err
		}
	}
	_, status, err := g.emulator.rest(ctx, g.region, "apigateway", call.verb, gatewayPath(g.method)+call.suffix, nil, data)
	if err != nil {
		return publicly(unanswered(call.operation, "HttpMethod", 0), err)
	}
	if status/100 != 2 {
		return unanswered(call.operation, "HttpMethod", status)
	}
	return nil
}

func (c *provisionChannel) ownsGatewayPath(ctx context.Context, region, stack string, m provision.Method) error {
	return c.poll(ctx, func(ctx context.Context) error {
		ids, err := c.emulator.stackIDs(ctx, region, stack, func(resource stackResource) string {
			switch resource.Type {
			case "AWS::ApiGateway::RestApi", provision.PathType:
				return resource.Type + "/" + resource.Physical
			}
			return ""
		})
		if err != nil {
			return errUnread
		}
		var api, path bool
		for _, id := range ids {
			api = api || id == "AWS::ApiGateway::RestApi/"+m.RestApiId
			path = path || id == provision.PathType+"/"+m.ResourceId
		}
		if !api || !path {
			return errForeign
		}
		return nil
	})
}

func gatewayAction(arn string, call gatewayCall) stackAction {
	return stackAction{name: provision.Word("apigateway:" + call.verb), resource: arn + call.suffix}
}

// A successful write must be visible in GetMethod. On failure compensate
// only the steps in the authorized plan, while the caller's context is live.
// If the provider is unavailable, report that cleanup could not be verified.
func (g gatewayTarget) apply(ctx context.Context, before, after *gatewayState, calls, undo []gatewayCall) error {
	run := func(steps []gatewayCall, want *gatewayState) (int, error) {
		for i, call := range steps {
			if err := g.write(ctx, call); err != nil {
				return i, err
			}
		}
		got, err := g.read(ctx)
		if err == nil && !got.matches(want) {
			err = provision.NewFault("GetMethod", "HttpMethod", "the change was not confirmed")
		}
		return len(steps), err
	}
	written, err := run(calls, after)
	if err == nil || written == 0 || after == nil {
		return err
	}
	restore := func() error {
		live, e := g.read(ctx)
		if e != nil {
			return e
		}
		if live.matches(before) {
			return nil
		}
		if live == nil {
			return errMissing
		}
		recovery := gatewayWrites(live, before)
		for _, step := range recovery {
			if !slices.ContainsFunc(undo, func(w gatewayCall) bool { return w.verb == step.verb && w.suffix == step.suffix }) {
				return errForeign
			}
		}
		_, e = run(recovery, before)
		return e
	}
	if e := restore(); e != nil {
		return provision.NewFault("GetMethod", "HttpMethod", "the change failed and the previous method could not be confirmed")
	}
	return err
}

func (c *provisionChannel) gatewayMethod(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	m, err := provision.ParseMethod(request.ResourceProperties)
	if err != nil {
		return "", nil, provision.NewFault("PutMethod", "ResourceProperties", "invalid properties for a local API method")
	}
	arn := gatewayARN(region, m)
	deleting := request.RequestType == "Delete"
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about("GetMethod", "StackId", err)
	}
	if deleting && request.PhysicalResourceId != arn {
		if strings.HasPrefix(request.PhysicalResourceId, "arn:") {
			return "", nil, about("DeleteMethod", "PhysicalResourceId", errForeign)
		}
		// A rollback can send the emulator's placeholder for a failed create.
		created, complete, e := c.createdARN(ctx, region, request)
		if e != nil {
			return "", nil, about("DeleteMethod", "StackId", e)
		}
		if complete && created == "" {
			return "", nil, nil
		}
		if created != arn {
			return "", nil, about("DeleteMethod", "PhysicalResourceId", errForeign)
		}
	}
	if err := c.allow(ctx, region, request, "apigateway:GET", "HttpMethod", arn, nil); err != nil {
		return "", nil, err
	}
	target := gatewayTarget{c.emulator, region, m}
	live, err := target.read(ctx)
	if err != nil {
		return "", nil, err
	}
	if deleting && live == nil {
		return arn, nil, nil
	}
	if err := c.ownsGatewayPath(ctx, region, request.StackId, m); err != nil {
		return "", nil, about("GetMethod", "ResourceId", err)
	}
	if err := c.unused(ctx, region, request, arn, provision.NewFault("PutMethod", "HttpMethod", "another method resource has this address")); err != nil {
		return "", nil, err
	}
	wanted := desiredGateway(m)
	conflict := provision.NewFault("GetMethod", "HttpMethod", "the method already exists or has changed outside the stack")
	switch {
	case deleting:
		if !live.matches(wanted) {
			return "", nil, conflict
		}
		wanted = nil
	case request.RequestType == "Create":
		if live != nil {
			return "", nil, conflict
		}
	case request.RequestType == "Update":
		old, e := provision.ParseMethod(request.OldResourceProperties)
		if e != nil || gatewayARN(region, old) != request.PhysicalResourceId {
			return "", nil, about("UpdateMethod", "PhysicalResourceId", errForeign)
		}
		if request.PhysicalResourceId == arn {
			if live.matches(wanted) {
				return arn, nil, nil
			}
			if !live.matches(desiredGateway(old)) {
				return "", nil, conflict
			}
		} else if live != nil {
			// During rollback the old path can still have its previous method.
			if status == "UPDATE_ROLLBACK_IN_PROGRESS" && live.matches(wanted) {
				return arn, nil, nil
			}
			return "", nil, conflict
		}
	default:
		return "", nil, provision.NewFault("PutMethod", "RequestType", "unsupported operation")
	}
	calls := gatewayWrites(live, wanted)
	var undo []gatewayCall
	if !deleting {
		undo = gatewayWrites(wanted, live)
	}
	var grants []stackAction
	for _, steps := range [][]gatewayCall{calls, undo} {
		for _, call := range steps {
			grants = append(grants, gatewayAction(arn, call))
		}
	}
	if len(grants) == 0 {
		return arn, nil, nil
	}
	if err := c.allowAll(ctx, region, request, "HttpMethod", grants...); err != nil {
		return "", nil, err
	}
	if err := target.apply(ctx, live, wanted, calls, undo); err != nil {
		return "", nil, err
	}
	return arn, nil, nil
}
