package aws

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	stackMethod     = "AWS::ApiGateway::Method"
	changesResponse = "UpdateMethodResponse"
)

// keepResponses returns the REST APIs whose methods get other responses in the update. A
// policy that gives whole methods to Tenka leaves none of them to the emulator.
func (s *stackProvisioner) keepResponses(ctx context.Context, region, stack string, template *provision.Template, present []byte, input stackInput) ([]string, error) {
	if !s.provisions(provision.MethodResponsesType) || s.provisions(stackMethod) || !template.Has(stackMethod) {
		return nil, nil
	}
	now, was, err := s.values(ctx, region, stack, template, present, input)
	if was == nil {
		return nil, err
	}
	return template.KeepResponses(*now, *was)
}

// methodResponses gives the methods of a REST API the responses that a stack states now,
// and then each stage a deployment that has them. It uses the API of the emulator. The
// API, its methods and its stages belong to the emulator's CloudFormation.
func (c *provisionChannel) methodResponses(ctx context.Context, region string, request customRequest) error {
	invalid := provision.NewFault(changesResponse, "ResourceProperties", "invalid or unsupported responses of local API methods")
	stated, err := provision.ParseMethodResponses(request.ResourceProperties)
	if err != nil {
		return invalid
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return about(changesResponse, "StackId", err)
	}
	undone, deleting := strings.Contains(status, "ROLLBACK"), request.RequestType == "Delete"
	if deleting && !undone {
		return nil // The API ends too.
	}
	next := map[string]provision.MethodResponses{}
	add := func(methods []provision.MethodResponses, back bool) {
		for _, one := range methods {
			if back {
				one.Wanted = one.Before
			}
			next[gatewayPath(one.Method)] = one
		}
	}
	if undone && request.RequestType == "Update" {
		// The failed update can have brought more methods here.
		failed, err := provision.ParseMethodResponses(request.OldResourceProperties)
		if err != nil {
			return invalid
		}
		if failed.RestApiID == stated.RestApiID {
			add(failed.Methods, true)
		}
	}
	add(stated.Methods, deleting)
	if err := c.ownsGateway(ctx, region, request.StackId, stated.RestApiID, ""); err != nil {
		return about(changesResponse, "RestApiId", err)
	}
	paths := slices.Sorted(maps.Keys(next))
	if len(paths) != 0 {
		var reads []stackAction
		for _, path := range paths {
			reads = append(reads, stackAction{name: "apigateway:GET", resource: gatewayARN(region, next[path].Method)})
		}
		if err := c.allowAll(ctx, region, request, "HttpMethod", reads...); err != nil {
			return err
		}
	}
	var changes []gatewayChange
	for _, path := range paths {
		target := gatewayTarget{c.emulator, region, next[path].Method, responsePlan}
		live, err := target.read(ctx)
		switch {
		case err != nil:
			return err
		case live != nil:
			changes = append(changes, target.change(live, live.withResponses(next[path].Wanted)))
		case !undone:
			return about(changesResponse, "HttpMethod", errMissing)
		}
	}
	if err := c.changeGateways(ctx, region, request, changes...); err != nil {
		return err
	}
	return c.redeploy(ctx, region, request, stated.RestApiID, stated.Stages, deleting)
}

// responsePlan changes only responses. One of an integration refers to one of the
// method, so it goes first and comes last.
func responsePlan(before, after *gatewayState) []gatewayCall {
	dropped, put := responseWrites(before.MethodResponses, after.MethodResponses)
	first, last := integrationResponseWrites(before.MethodIntegration.IntegrationResponses, after.MethodIntegration.IntegrationResponses)
	return slices.Concat(first, dropped, put, last)
}

// withResponses returns the state of a method after a change of its responses.
func (s gatewayState) withResponses(lists provision.ResponseLists) *gatewayState {
	s.MethodResponses = map[string]provision.MethodResponse{}
	s.MethodIntegration.IntegrationResponses = map[string]provision.IntegrationResponse{}
	for _, one := range lists.Method {
		s.MethodResponses[one.StatusCode] = one
	}
	for _, one := range lists.Integration {
		s.MethodIntegration.IntegrationResponses[one.StatusCode] = one
	}
	return &s
}

// gatewayDeployment is a snapshot of the methods of a REST API.
type gatewayDeployment struct{ ID, Description string }

// redeploys ends the description of a deployment that Tenka made in the place of the one
// with this ID.
func redeploys(id string) string {
	return " (" + provision.MethodResponsesType + " for " + id + ")"
}

var redeployment = regexp.MustCompile(` \(` + provision.MethodResponsesType + ` for ([^)]+)\)$`)

// redeploy gives each stage of a REST API its deployment. CloudFormation makes the one
// that the template states before the methods have their responses, so Tenka makes
// another one in its place. At the end of the helper, each stage gets its first one again.
func (c *provisionChannel) redeploy(ctx context.Context, region string, request customRequest, api string, stages []provision.StageDeployment, ends bool) error {
	path := "/restapis/" + api
	arn := "arn:aws:apigateway:" + region + "::" + path
	call := func(operation provision.Word, verb, suffix string, query url.Values, input, output any) error {
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		data, status, err := c.emulator.rest(ctx, region, "apigateway", verb, path+suffix, query, body)
		if err != nil {
			return publicly(unanswered(operation, "RestApiId", 0), err)
		}
		if status/100 != 2 || output != nil && json.Unmarshal(data, output) != nil {
			return unanswered(operation, "RestApiId", status)
		}
		return nil
	}
	described, made := map[string]string{}, map[string]string{} // by ID, and by the ID of the first one
	for position := ""; ; {
		var page struct {
			Item     []gatewayDeployment
			Position string
		}
		query := url.Values{"limit": {"500"}}
		if position != "" {
			query.Set("position", position)
		}
		if err := call("GetDeployments", http.MethodGet, "/deployments", query, nil, &page); err != nil {
			return err
		}
		for _, one := range page.Item {
			described[one.ID] = one.Description
			if match := redeployment.FindStringSubmatch(one.Description); match != nil {
				made[match[1]] = one.ID
			}
		}
		if position = page.Position; position == "" {
			break
		}
	}
	var live struct {
		Item []struct{ StageName, DeploymentID string }
	}
	if err := call("GetStages", http.MethodGet, "/stages", nil, nil, &live); err != nil {
		return err
	}
	serving := map[string]string{}
	for _, stage := range live.Item {
		serving[stage.StageName] = stage.DeploymentID
	}
	for _, stage := range stages {
		present, exists := serving[stage.StageName]
		if !exists {
			continue // A rollback has already deleted it.
		}
		wanted := stage.First
		if stage.Deployment != "" && !ends {
			wanted = made[stage.Deployment]
		}
		if wanted == present {
			continue
		}
		grants := []stackAction{{name: "apigateway:PATCH", resource: arn + "/stages/" + stage.StageName}}
		if wanted == "" {
			grants = append(grants, stackAction{name: "apigateway:POST", resource: arn + "/deployments"})
		}
		if err := c.allowAll(ctx, region, request, "RestApiId", grants...); err != nil {
			return err
		}
		if wanted == "" {
			var one gatewayDeployment
			if err := call("CreateDeployment", http.MethodPost, "/deployments", nil, map[string]string{"description": described[stage.Deployment] + redeploys(stage.Deployment)}, &one); err != nil {
				return err
			}
			wanted, made[stage.Deployment] = one.ID, one.ID
		}
		if err := call("UpdateStage", http.MethodPatch, "/stages/"+stage.StageName, nil, map[string]any{"patchOperations": []any{map[string]string{"op": "replace", "path": "/deploymentId", "value": wanted}}}, nil); err != nil {
			return err
		}
		serving[stage.StageName] = wanted
	}
	// A rollback can still need what took the place of a deployment that exists.
	for _, first := range slices.Sorted(maps.Keys(made)) {
		_, exists := described[first]
		if exists && !ends || slices.Contains(slices.Collect(maps.Values(serving)), made[first]) {
			continue
		}
		if err := call("DeleteDeployment", http.MethodDelete, "/deployments/"+made[first], nil, nil, nil); err != nil {
			return err
		}
	}
	return nil
}
