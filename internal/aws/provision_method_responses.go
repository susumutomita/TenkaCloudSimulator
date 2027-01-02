package aws

import (
	"cmp"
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

// keepResponses also retains a helper after the last method goes away. Stages
// can still serve snapshots of that API until the API itself is removed.
func (s *stackProvisioner) keepResponses(ctx context.Context, region, stack string, template *provision.Template, present []byte, input stackInput) ([]string, error) {
	if !s.provisions(provision.MethodResponsesType) || s.provisions(stackMethod) || !template.Has("AWS::ApiGateway::RestApi") {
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
		if request.RequestType == "Delete" {
			return nil // A rejected create wrote nothing.
		}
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
	prior := map[string]provision.MethodIntegration{}
	add := func(methods []provision.MethodResponses, back bool) {
		for _, one := range methods {
			if back {
				one.Wanted = one.Before
				one.Method.Integration = provision.MethodIntegration{}
			}
			next[gatewayPath(one.Method)] = one
		}
	}
	var previous map[string]string
	if request.RequestType == "Update" {
		old, err := provision.ParseMethodResponses(request.OldResourceProperties)
		if err != nil {
			if undone {
				return nil // Parsing failed before the update could write anything.
			}
			return invalid
		}
		if old.RestApiID == stated.RestApiID {
			for _, method := range old.Methods {
				prior[gatewayPath(method.Method)] = method.Method.Integration
			}
			if undone {
				// The failed update can have brought more methods here.
				add(old.Methods, true)
			}
			previous = old.Snapshots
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
			wanted := live.withResponses(next[path].Wanted)
			// CloudFormation supplies the mapping for a new integration. Only
			// patch an existing one, in either direction of an update.
			mapping, old := target.method.Integration, prior[path]
			if mapping.Type != "" && mapping.Type == old.Type &&
				(mapping.PassthroughBehavior != old.PassthroughBehavior || !maps.Equal(mapping.RequestTemplates, old.RequestTemplates)) {
				if live.MethodIntegration.Type != mapping.Type {
					return about(changesResponse, "Integration", errForeign)
				}
				wanted.MethodIntegration.RequestTemplates = mapping.RequestTemplates
				wanted.MethodIntegration.PassthroughBehavior = mapping.PassthroughBehavior
			}
			changes = append(changes, target.change(live, wanted))
		case !undone:
			return about(changesResponse, "HttpMethod", errMissing)
		}
	}
	if err := c.authorizeGatewayChanges(ctx, region, request, changes); err != nil {
		return err
	}
	return c.redeploy(ctx, region, request, stated, previous, undone, changes)
}

// UpdateIntegration preserves the responses. Its map keys are JSON Pointer tokens.
func mappingPatch(before, after *gatewayState) []gatewayCall {
	a, b := before.MethodIntegration, after.MethodIntegration
	var ops []map[string]string
	if a.PassthroughBehavior != b.PassthroughBehavior {
		ops = append(ops, map[string]string{"op": "replace", "path": "/passthroughBehavior", "value": b.PassthroughBehavior})
	}
	if maps.Equal(a.RequestTemplates, b.RequestTemplates) && len(ops) == 0 {
		return nil
	}
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	for _, key := range slices.Sorted(maps.Keys(a.RequestTemplates)) {
		if _, ok := b.RequestTemplates[key]; !ok {
			ops = append(ops, map[string]string{"op": "remove", "path": "/requestTemplates/" + escape.Replace(key)})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(b.RequestTemplates)) {
		value := b.RequestTemplates[key]
		op := "add"
		if prior, exists := a.RequestTemplates[key]; exists {
			if prior == value {
				continue
			}
			op = "replace"
		}
		ops = append(ops, map[string]string{"op": op, "path": "/requestTemplates/" + escape.Replace(key), "value": value})
	}
	return []gatewayCall{{"UpdateIntegration", http.MethodPatch, "/integration", map[string]any{"patchOperations": ops}}}
}

// An integration response needs its method response. Remove it first and add it last.
func responsePlan(before, after *gatewayState) []gatewayCall {
	dropped, put := responseWrites(before.MethodResponses, after.MethodResponses)
	first, last := integrationResponseWrites(before.MethodIntegration.IntegrationResponses, after.MethodIntegration.IntegrationResponses)
	return slices.Concat(mappingPatch(before, after), first, dropped, put, last)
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

// The emulator can retain the physical ID of a deployment that the caller
// removed and reintroduced. Only the same generation can reuse its copy.
func snapshotKey(id, generation string) string {
	if generation == "legacy" {
		return id
	}
	return id + ":" + generation
}

var gatewayDeploymentID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var redeployment = regexp.MustCompile(` \(` + provision.MethodResponsesType + ` for ([A-Za-z0-9_-]+(?::[A-Za-z0-9_-]+)?)\)$`)

// redeploy makes each new deployment once after the method writes. Stages
// added later share that same snapshot, even after more response changes.
func (c *provisionChannel) redeploy(ctx context.Context, region string, request customRequest, stated provision.GatewayResponses, previous map[string]string, rollback bool, changes []gatewayChange) error {
	ends := request.RequestType == "Delete"
	api := stated.RestApiID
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
	if err := c.allowAll(ctx, region, request, "RestApiId",
		stackAction{name: "apigateway:GET", resource: arn + "/deployments"},
		stackAction{name: "apigateway:GET", resource: arn + "/stages"}); err != nil {
		return err
	}
	described, made := map[string]string{}, map[string]string{} // by ID and by snapshot key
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
		Item []struct {
			StageName, DeploymentID string
			CanarySettings          struct{ DeploymentID string }
		}
	}
	if err := call("GetStages", http.MethodGet, "/stages", nil, nil, &live); err != nil {
		return err
	}
	serving := map[string]string{}
	active := map[string]bool{}
	for _, stage := range live.Item {
		serving[stage.StageName] = stage.DeploymentID
		active[stage.CanarySettings.DeploymentID] = true
	}
	// On an Update rollback, only copies from the failed request are
	// candidates for removal. An older denied deletion must not recur.
	keep := map[string]bool{}
	if rollback && !ends {
		for key := range made {
			keep[key] = true
		}
	}
	for id, generation := range previous {
		keep[snapshotKey(id, generation)] = !rollback
	}
	if ends {
		stated.Snapshots = nil
	}
	target := func(stage provision.StageDeployment) string {
		if ends {
			return stage.First
		}
		id := cmp.Or(stage.Deployment, stage.First)
		if generation, ok := stated.Snapshots[id]; ok {
			return made[snapshotKey(id, generation)]
		}
		return id
	}
	// Check permissions for the switches before creating any copies.
	var grants []stackAction
	for _, stage := range stated.Stages {
		present, exists := serving[stage.StageName]
		if !exists && !rollback {
			return about(changesResponse, "StageName", errMissing)
		}
		if wanted := target(stage); exists && (wanted == "" || present != wanted) {
			grants = append(grants, stackAction{name: "apigateway:PATCH", resource: arn + "/stages/" + stage.StageName})
		}
	}
	var create []string
	for _, id := range slices.Sorted(maps.Keys(stated.Snapshots)) {
		key := snapshotKey(id, stated.Snapshots[id])
		keep[key] = true
		if made[key] == "" {
			create = append(create, id)
		}
	}
	if len(create) > 0 {
		grants = append(grants, stackAction{name: "apigateway:POST", resource: arn + "/deployments"})
	}
	// Preflight cleanup against the stage assignments after the switches.
	planned := maps.Clone(serving)
	for _, stage := range stated.Stages {
		if _, exists := planned[stage.StageName]; exists {
			planned[stage.StageName] = target(stage)
		}
	}
	for _, id := range planned {
		active[id] = true
	}
	var remove []string
	for _, key := range slices.Sorted(maps.Keys(made)) {
		id := made[key]
		if !keep[key] && !active[id] {
			if !rollback {
				grants = append(grants, stackAction{name: "apigateway:DELETE", resource: arn + "/deployments/" + id})
			}
			remove = append(remove, id)
		}
	}
	if len(grants) > 0 {
		if err := c.allowAll(ctx, region, request, "RestApiId", grants...); err != nil {
			return err
		}
	}
	if err := applyGatewayChanges(ctx, changes); err != nil {
		return err
	}
	for _, id := range create {
		key := snapshotKey(id, stated.Snapshots[id])
		description := described[id] + " (" + provision.MethodResponsesType + " for " + key + ")"
		var one gatewayDeployment
		if err := call("CreateDeployment", http.MethodPost, "/deployments", nil, map[string]string{"description": description}, &one); err != nil {
			return err
		}
		if !gatewayDeploymentID.MatchString(one.ID) {
			return about("CreateDeployment", "DeploymentId", errMissing)
		}
		made[key] = one.ID
	}
	for _, stage := range stated.Stages {
		wanted := target(stage)
		if present, exists := serving[stage.StageName]; !exists || present == wanted {
			continue
		}
		if err := call("UpdateStage", http.MethodPatch, "/stages/"+stage.StageName, nil, map[string]any{"patchOperations": []any{map[string]string{"op": "replace", "path": "/deploymentId", "value": wanted}}}, nil); err != nil {
			return err
		}
		serving[stage.StageName] = wanted
	}
	for _, id := range remove {
		// A cleanup denial during rollback must not prevent restoration.
		if rollback {
			if err := c.allow(ctx, region, request, "apigateway:DELETE", "RestApiId", arn+"/deployments/"+id, nil); err != nil {
				return err
			}
		}
		if err := call("DeleteDeployment", http.MethodDelete, "/deployments/"+id, nil, nil, nil); err != nil {
			return err
		}
	}
	return nil
}
