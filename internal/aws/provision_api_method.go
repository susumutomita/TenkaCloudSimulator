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

func sameIntegrationResponse(a, b provision.IntegrationResponse) bool {
	return a.StatusCode == b.StatusCode && a.SelectionPattern == b.SelectionPattern && a.ContentHandling == b.ContentHandling &&
		maps.Equal(a.ResponseTemplates, b.ResponseTemplates) && maps.Equal(a.ResponseParameters, b.ResponseParameters)
}

func (s *gatewayState) sameIntegration(other *gatewayState) bool {
	a, b := s.MethodIntegration, other.MethodIntegration
	return a.Type == b.Type && a.PassthroughBehavior == b.PassthroughBehavior && maps.Equal(a.RequestTemplates, b.RequestTemplates) &&
		maps.EqualFunc(a.IntegrationResponses, b.IntegrationResponses, sameIntegrationResponse)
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
	dropped, put := responseWrites(before.MethodResponses, after.MethodResponses)
	calls = slices.Concat(calls, dropped, put)
	if before.sameIntegration(after) {
		return calls
	}
	integration := after.MethodIntegration
	input := map[string]any{"type": integration.Type, "passthroughBehavior": integration.PassthroughBehavior}
	if len(integration.RequestTemplates) > 0 {
		input["requestTemplates"] = integration.RequestTemplates
	}
	calls = append(calls, gatewayCall{"PutIntegration", http.MethodPut, "/integration", input})
	_, put = integrationResponseWrites(nil, integration.IntegrationResponses)
	return append(calls, put...)
}

// responseWrites takes the responses of a method from before to after. A response
// that changes is deleted first, because nothing overwrites one.
func responseWrites(before, after map[string]provision.MethodResponse) (dropped, put []gatewayCall) {
	for _, code := range slices.Sorted(maps.Keys(before)) {
		if !sameGatewayResponse(before[code], after[code]) {
			dropped = append(dropped, gatewayCall{"DeleteMethodResponse", http.MethodDelete, "/responses/" + code, nil})
		}
	}
	for _, code := range slices.Sorted(maps.Keys(after)) {
		r := after[code]
		if sameGatewayResponse(before[code], r) {
			continue
		}
		input := map[string]any{}
		if len(r.ResponseModels) > 0 {
			input["responseModels"] = r.ResponseModels
		}
		if len(r.ResponseParameters) > 0 {
			input["responseParameters"] = r.ResponseParameters
		}
		put = append(put, gatewayCall{"PutMethodResponse", http.MethodPut, "/responses/" + code, input})
	}
	return dropped, put
}

// integrationResponseWrites does the same for the responses of an integration.
func integrationResponseWrites(before, after map[string]provision.IntegrationResponse) (dropped, put []gatewayCall) {
	for _, code := range slices.Sorted(maps.Keys(before)) {
		if !sameIntegrationResponse(before[code], after[code]) {
			dropped = append(dropped, gatewayCall{"DeleteIntegrationResponse", http.MethodDelete, "/integration/responses/" + code, nil})
		}
	}
	for _, code := range slices.Sorted(maps.Keys(after)) {
		r := after[code]
		if sameIntegrationResponse(before[code], r) {
			continue
		}
		input := map[string]any{}
		if r.SelectionPattern != "" {
			input["selectionPattern"] = r.SelectionPattern
		}
		if r.ContentHandling != "" {
			input["contentHandling"] = r.ContentHandling
		}
		if len(r.ResponseParameters) > 0 {
			input["responseParameters"] = r.ResponseParameters
		}
		if len(r.ResponseTemplates) > 0 {
			input["responseTemplates"] = r.ResponseTemplates
		}
		put = append(put, gatewayCall{"PutIntegrationResponse", http.MethodPut, "/integration/responses/" + code, input})
	}
	return dropped, put
}

type gatewayTarget struct {
	emulator *localEmulator
	region   string
	method   provision.Method
	// plan returns the writes that lead from one state to another.
	plan func(before, after *gatewayState) []gatewayCall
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
	if json.Unmarshal(data, &state) != nil || state.HTTPMethod != g.method.HttpMethod || len(state.MethodResponses) > provision.MethodResponseLimit || len(state.MethodIntegration.IntegrationResponses) > provision.MethodResponseLimit {
		return nil, bad
	}
	for key, response := range state.MethodResponses {
		if key != response.StatusCode || !provision.IsMethodStatus(key) {
			return nil, bad
		}
	}
	for key, response := range state.MethodIntegration.IntegrationResponses {
		if key != response.StatusCode || !provision.IsMethodStatus(key) {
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

// ownsGateway checks that a stack has the API of a method, and its path unless the
// caller leaves that out.
func (c *provisionChannel) ownsGateway(ctx context.Context, region, stack, wantedAPI, wantedPath string) error {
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
		api, path := false, wantedPath == ""
		for _, id := range ids {
			api = api || id == "AWS::ApiGateway::RestApi/"+wantedAPI
			path = path || id == provision.PathType+"/"+wantedPath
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
	if err == nil {
		return nil
	}
	restore := func() error {
		live, e := g.read(ctx)
		if e != nil {
			return e
		}
		if live.matches(before) {
			return nil
		}
		// A failed first write may have taken effect, but we cannot
		// distinguish that from a competing writer. Never adopt or
		// delete an unconfirmed creation, or recreate a deleted method.
		if written == 0 || after == nil || live == nil {
			return errMissing
		}
		recovery := g.plan(live, before)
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
	target := gatewayTarget{c.emulator, region, m, gatewayWrites}
	live, err := target.read(ctx)
	if err != nil {
		return "", nil, err
	}
	if live != nil && (live.AuthorizationType != "NONE" || live.MethodIntegration.Type != "" && live.MethodIntegration.Type != "MOCK") {
		return "", nil, provision.NewFault("GetMethod", "HttpMethod", "the method does not match the supported configuration")
	}
	if deleting && live == nil {
		return arn, nil, nil
	}
	if err := c.ownsGateway(ctx, region, request.StackId, m.RestApiId, m.ResourceId); err != nil {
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
	if err := c.changeGateways(ctx, region, request, target.change(live, wanted)); err != nil {
		return "", nil, err
	}
	return arn, nil, nil
}

// gatewayChange brings a method from the state that it has to the wanted one, or back.
type gatewayChange struct {
	target       gatewayTarget
	live, wanted *gatewayState
	calls, undo  []gatewayCall
}

func (g gatewayTarget) change(live, wanted *gatewayState) gatewayChange {
	change := gatewayChange{target: g, live: live, wanted: wanted, calls: g.plan(live, wanted)}
	if wanted != nil {
		change.undo = g.plan(wanted, live)
	}
	return change
}

// changeGateways makes the changes if the stack may do every step and its opposite.
func (c *provisionChannel) changeGateways(ctx context.Context, region string, request customRequest, changes ...gatewayChange) error {
	if err := c.authorizeGatewayChanges(ctx, region, request, changes); err != nil {
		return err
	}
	return applyGatewayChanges(ctx, changes)
}

func (c *provisionChannel) authorizeGatewayChanges(ctx context.Context, region string, request customRequest, changes []gatewayChange) error {
	var grants []stackAction
	for _, change := range changes {
		for _, call := range slices.Concat(change.calls, change.undo) {
			grants = append(grants, gatewayAction(gatewayARN(region, change.target.method), call))
		}
	}
	if len(grants) == 0 {
		return nil
	}
	return c.allowAll(ctx, region, request, "HttpMethod", grants...)
}

func applyGatewayChanges(ctx context.Context, changes []gatewayChange) error {
	for _, change := range changes {
		if len(change.calls) == 0 {
			continue
		}
		if err := change.target.apply(ctx, change.live, change.wanted, change.calls, change.undo); err != nil {
			return err
		}
	}
	return nil
}
