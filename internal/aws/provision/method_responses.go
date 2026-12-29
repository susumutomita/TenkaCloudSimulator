package provision

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

const (
	gatewayDeploymentType = "AWS::ApiGateway::Deployment"
	gatewayStageType      = "AWS::ApiGateway::Stage"

	// MethodResponsesType changes the responses of the methods that a REST API of the
	// stack already has. The emulator only adds them to a method that has none.
	MethodResponsesType = "Custom::TenkaMethodResponses"
	// MethodResponsesSuffix ends its logical ID, after the one of the API.
	MethodResponsesSuffix = "TenkaResponses"

	ownResponses         = "MethodResponses"
	integrationResponses = "IntegrationResponses"
	// responsesSize bounds what CloudFormation sends for the methods of one API. A
	// message of SNS has at most this size.
	responsesSize = 256 << 10
)

// responseProperties are what the helper of an API changes in a method, outside the
// integration and inside it.
func responseProperties(properties map[string]any) map[string]any {
	found := map[string]any{}
	if list := properties[ownResponses]; list != nil {
		found[ownResponses] = list
	}
	if list := fields(properties["Integration"])[integrationResponses]; list != nil {
		found[integrationResponses] = list
	}
	return found
}

// parentAPI is the logical ID of the REST API that a resource names with a reference.
func parentAPI(properties map[string]any) string { return referred(properties["RestApiId"]) }

func referred(value any) string {
	name, _ := fields(value)["Ref"].(string)
	return name
}

// refusesResponses reports a change that the emulator refuses: another list of the
// responses of a method that has some, or an integration that loses a response.
func refusesResponses(kept, wanted map[string]any) bool {
	listed := func(value any) (codes []any) {
		eachItem(value, func(item any) { codes = append(codes, fields(item)["StatusCode"]) })
		return codes
	}
	if len(listed(kept[ownResponses])) != 0 && !reflect.DeepEqual(kept[ownResponses], wanted[ownResponses]) {
		return true
	}
	left := listed(wanted[integrationResponses])
	return slices.ContainsFunc(listed(kept[integrationResponses]), func(code any) bool {
		return !slices.ContainsFunc(left, func(other any) bool { return reflect.DeepEqual(code, other) })
	})
}

// keptStages are what the emulator still sees of the stages of an API with a helper.
type keptStages struct {
	stages      map[string]map[string]any // what the helper gets for each of them, by logical ID
	deployments map[string]any            // the resources that only the emulator still needs
	snapshots   map[string]any            // the deployments in the caller's template
	generation  string                    // last generation issued, even if its deployments are gone
}

// KeepResponses returns the REST APIs whose helper changes the responses of methods, for
// the update that leads from the template of was to t, the one of now. Render leaves
// such a method the responses that it has for the emulator, and the helper gets the new
// ones. The helper stays until the API ends.
func (t *Template) KeepResponses(now, was Values) (changed []string, err error) {
	old := was.template.resources
	helped := func(api string) map[string]any {
		helper := fields(old[api+MethodResponsesSuffix])
		if helper["Type"] != MethodResponsesType || fields(old[api])["Type"] != restAPIType {
			return nil
		}
		return fields(helper["Properties"])
	}
	_ = t.each([]string{restAPIType}, func(id, _ string, _, _ map[string]any) error {
		if helped(id) != nil {
			changed = append(changed, id)
		}
		return nil
	})
	err = t.each([]string{methodType}, func(id, kind string, _, properties map[string]any) error {
		before, api := fields(old[id]), parentAPI(properties)
		if !belongsToAPI(before, kind, api) || fields(t.resources[api])["Type"] != restAPIType {
			return nil // The emulator creates it, or Tenka cannot tell whose API it is.
		}
		present, _ := was.fixed(before["Properties"]).(map[string]any)
		wanted, _ := now.fixed(properties).(map[string]any)
		kept := responseProperties(present)
		managed := fields(helped(api)["Methods"])[id] != nil
		if !managed && !refusesResponses(kept, responseProperties(wanted)) {
			return nil
		}
		// Only an in-place update needs the method's original responses.
		// A condition can create or remove the method under the same ID.
		for _, values := range []Values{now, was} {
			if method, err := values.gatewayResource(id); err != nil || method == nil {
				return err
			}
		}
		if computed(fields(present["Integration"])) || computed(fields(wanted["Integration"])) {
			return errors.New("tenka cannot determine Integration for a method whose responses it manages")
		}
		if err := t.checkKept(was, kept, "first responses of "+id); err != nil {
			return err
		}
		// Select only the outer branch. Leave references inside it for CloudFormation.
		for {
			branch, ok := now.branch(fields(properties["Integration"]))
			if !ok {
				break
			}
			properties["Integration"] = branch
		}
		if referred(properties["Integration"]) == noValue {
			delete(properties, "Integration")
		}
		t.kept[id] = map[string]any{"Before": kept}
		// PutIntegration resets all integration responses, even on rollback
		// before this helper runs. Keep the native mapping unchanged and
		// patch it with the responses when the rest of the integration stays.
		if managed && changedMapping(present, wanted) {
			if err := t.checkKept(was, present["Integration"], "integration of "+id); err != nil {
				return err
			}
			t.kept[id]["Integration"] = present["Integration"]
		}
		if !slices.Contains(changed, api) {
			changed = append(changed, api)
		}
		return nil
	})
	for _, api := range changed {
		err = errors.Join(err, t.free(api+MethodResponsesSuffix), t.keepStages(api, now, was, helped(api)))
	}
	return changed, err
}

// Only defer settings that UpdateIntegration can patch on this same method.
func changedMapping(present, wanted map[string]any) bool {
	if !reflect.DeepEqual(present["ResourceId"], wanted["ResourceId"]) || !reflect.DeepEqual(present["HttpMethod"], wanted["HttpMethod"]) {
		return false
	}
	before, after := maps.Clone(fields(present["Integration"])), maps.Clone(fields(wanted["Integration"]))
	if before["Type"] == nil || after["Type"] == nil {
		return false
	}
	delete(before, integrationResponses)
	delete(after, integrationResponses)
	if reflect.DeepEqual(before, after) {
		return false
	}
	for _, key := range []string{"RequestTemplates", "PassthroughBehavior"} {
		delete(before, key)
		delete(after, key)
	}
	return reflect.DeepEqual(before, after)
}

// checkKept checks references left after evaluating the previous stack's values.
func (t *Template) checkKept(was Values, value any, what string) error {
	for _, name := range references(value) {
		for section, kind := range map[string]string{"Resources": "resource", "Parameters": "parameter"} {
			if fields(was.template.document[section])[name] != nil && fields(t.document[section])[name] == nil {
				return fmt.Errorf("the emulator still reads the %s %s for the %s. Keep %[2]s in the template", kind, name, what)
			}
		}
	}
	var check func(any) error
	check = func(value any) error {
		switch v := value.(type) {
		case map[string]any:
			if branches := conditional(v); branches != nil {
				name, _ := branches[0].(string)
				if fields(t.document["Conditions"])[name] == nil {
					return fmt.Errorf("cannot resolve condition %s for the %s", name, what)
				}
			}
			for _, item := range v {
				if err := check(item); err != nil {
					return err
				}
			}
		case []any:
			for _, item := range v {
				if err := check(item); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return check(value)
}

func belongsToAPI(resource map[string]any, kind, api string) bool {
	return resource["Type"] == kind && parentAPI(fields(resource["Properties"])) == api
}

// gatewayResource returns a method, stage or deployment only if its
// condition allows CloudFormation to create it.
func (v Values) gatewayResource(id string) (map[string]any, error) {
	resource := fields(v.template.resources[id])
	if name, ok := resource["Condition"].(string); ok {
		holds, known := v.condition(name)
		if !known {
			return nil, fmt.Errorf("cannot resolve condition %s for %s", name, id)
		}
		if !holds {
			return nil, nil
		}
	}
	return resource, nil
}

func (v Values) stageDeployment(api string, properties map[string]any) (string, error) {
	target := v.fixed(properties["DeploymentId"])
	if target == nil || referred(target) == noValue {
		return "", nil
	}
	id := referred(target)
	if name, attr := attributeOf(target); attr == "DeploymentId" {
		id = name
	}
	resource, err := v.gatewayResource(id)
	if err != nil {
		return "", err
	}
	if !belongsToAPI(resource, gatewayDeploymentType, api) {
		return "", errors.New("tenka cannot resolve DeploymentId to a deployment of this REST API. Use Ref or Fn::GetAtt with DeploymentId")
	}
	return id, nil
}

// keepStages pins each stage to its first deployment for CloudFormation. The helper
// runs last: making a deployment depend on it lets the emulator delete the old
// deployment and its stage before it finishes the update.
func (t *Template) keepStages(api string, now, was Values, helped map[string]any) error {
	last, _ := helped["Generation"].(string)
	kept := keptStages{stages: map[string]map[string]any{}, deployments: map[string]any{}, snapshots: map[string]any{}, generation: last}
	old := was.template.resources
	previous := fields(helped["Deployments"])
	// Earlier helpers described copies only on stages. Keep serving those
	// copies when an existing stack receives its first update with this format.
	legacy := map[string]bool{}
	if previous == nil {
		for _, stage := range fields(was.fixed(helped["Stages"])) {
			if name := referred(fields(stage)["Deployment"]); name != "" {
				legacy[name] = true
			}
		}
	}
	// Advance only when adding a deployment. Hashing the set of current
	// deployments alone would repeat a key after removing and adding A twice.
	generation := sha256.Sum256([]byte(last))
	err := t.each([]string{gatewayDeploymentType, gatewayStageType}, func(id, kind string, _, properties map[string]any) error {
		if parentAPI(properties) != api {
			return nil
		}
		if current, err := now.gatewayResource(id); err != nil || current == nil {
			return err
		}
		before, err := was.gatewayResource(id)
		if err != nil {
			return err
		}
		existed := belongsToAPI(before, kind, api)
		if kind == gatewayDeploymentType {
			if properties["StageName"] != nil {
				return errors.New("tenka cannot change the responses of methods for a stage that a deployment creates. Give the stage a resource of its own")
			}
			// Count only deployments in the caller's template. A pinned deployment
			// can disappear and return with the same physical ID many times.
			entry := map[string]any{"Id": map[string]any{"Ref": id}}
			prior := fields(was.fixed(previous[id]))
			switch {
			case !existed || previous != nil && prior["Id"] == nil:
				kept.generation = fmt.Sprintf("%x", generation[:12])
				entry["Snapshot"] = kept.generation
			case prior["Snapshot"] != nil:
				entry["Snapshot"] = prior["Snapshot"]
			case legacy[id]:
				entry["Snapshot"] = "legacy"
			}
			kept.snapshots[id] = entry
			return nil
		}
		canary := fields(now.fixed(properties["CanarySetting"]))
		if canary["DeploymentId"] != nil || computed(canary) && referred(canary) != noValue {
			return errors.New("tenka cannot change method responses for a stage with a CanarySetting deployment")
		}
		next, err := now.stageDeployment(api, properties)
		if err != nil || next == "" {
			return err
		}
		first := next
		if existed {
			name, err := was.stageDeployment(api, fields(before["Properties"]))
			if err != nil {
				return err
			}
			if name != "" {
				first = name
			}
		}
		own := map[string]any{"StageName": map[string]any{"Ref": id}, "First": map[string]any{"Ref": first}}
		kept.stages[id] = own
		if first == next {
			return nil
		}
		own["Deployment"] = map[string]any{"Ref": next}
		// A condition can remove the first deployment without freeing its name.
		declared := fields(t.resources[first])
		if fields(t.document["Parameters"])[first] != nil || declared != nil && !belongsToAPI(declared, gatewayDeploymentType, api) {
			return fmt.Errorf("the emulator still needs logical ID %s for the first deployment of %s", first, id)
		}
		if current, err := now.gatewayResource(first); err != nil || current != nil {
			return err
		}
		deployment := fields(was.fixed(old[first]))
		delete(deployment, "DependsOn")
		delete(deployment, "Condition") // was.stageDeployment established that it held.
		if err := t.checkKept(was, deployment, "first deployment "+first); err != nil {
			return err
		}
		kept.deployments[first] = deployment
		return nil
	})
	t.gateways[api] = kept
	return err
}

// keepResponses moves the responses of the methods of an API to its helper, which works
// after everything that CloudFormation changes in the API.
func (t *Template) keepResponses(api, topic string) map[string]any {
	methods, stages, deployments, after := map[string]any{}, map[string]any{}, map[string]any{}, []any{}
	_ = t.each([]string{methodType, gatewayDeploymentType, gatewayStageType}, func(id, kind string, resource, properties map[string]any) error {
		if parentAPI(properties) != api {
			return nil
		}
		after = append(after, id)
		place, own := methods, map[string]any(nil)
		if kind == methodType && t.kept[id] != nil {
			own = t.keepMethod(id, properties)
		} else if kind == gatewayDeploymentType {
			place, own = deployments, fields(t.gateways[api].snapshots[id])
		} else if own = t.gateways[api].stages[id]; own != nil {
			place, properties["DeploymentId"] = stages, own["First"]
		}
		if own == nil {
			return nil
		}
		place[id] = own
		if condition := resource["Condition"]; condition != nil {
			place[id] = map[string]any{"Fn::If": []any{condition, own, map[string]any{"Ref": "AWS::NoValue"}}}
		}
		return nil
	})
	for id, deployment := range t.gateways[api].deployments {
		t.resources[id] = deployment
	}
	return map[string]any{"Type": MethodResponsesType, "DependsOn": after, "Properties": map[string]any{
		"ServiceToken": topic, "RestApiId": map[string]any{"Ref": api}, "Methods": methods, "Stages": stages,
		"Deployments": deployments, "Generation": t.gateways[api].generation,
	}}
}

// keepMethod gives a method the responses that it has for the emulator, and returns what
// the helper gets for it.
func (t *Template) keepMethod(id string, properties map[string]any) map[string]any {
	before := fields(t.kept[id]["Before"])
	own := map[string]any{
		"ResourceId": properties["ResourceId"], "HttpMethod": properties["HttpMethod"], "Wanted": responseProperties(properties),
		// The rollback of the first change takes the method out of the helper. It then
		// gets these responses again.
		"Before": before,
	}
	delete(properties, ownResponses)
	if list := before[ownResponses]; list != nil {
		properties[ownResponses] = list
	}
	if integration := maps.Clone(fields(properties["Integration"])); integration != nil {
		delete(integration, integrationResponses)
		// A change of the integration takes its responses back to the first ones, so it
		// must also update the helper.
		own["Integration"] = maps.Clone(integration)
		if native := fields(t.kept[id]["Integration"]); native != nil {
			integration = native
		} else if list := before[integrationResponses]; list != nil {
			integration[integrationResponses] = list
		}
		properties["Integration"] = integration
	}
	return own
}

// GatewayResponses are the resolved properties of a helper.
type GatewayResponses struct {
	RestApiID string
	Methods   []MethodResponses
	Stages    []StageDeployment
	Snapshots map[string]string // physical deployment ID to generation, for copies only
}

// MethodResponses are the responses of one method.
type MethodResponses struct {
	Method         Method // the address and request mapping
	Wanted, Before ResponseLists
}

// ResponseLists are the two lists of responses that a method has.
type ResponseLists struct {
	Method      []MethodResponse
	Integration []IntegrationResponse
}

// StageDeployment says which deployment a stage serves. First is the one that it has for
// CloudFormation, and Deployment the later one of the template, if there is one.
type StageDeployment struct{ StageName, First, Deployment string }

// ParseMethodResponses checks the resolved properties of a helper. Methods and stages
// have a fixed order.
func ParseMethodResponses(data []byte) (result GatewayResponses, err error) {
	if len(data) > responsesSize || !json.Valid(data) {
		return result, errors.New("invalid or oversized responses of API methods")
	}
	properties, err := decode(data)
	if err != nil {
		return result, err
	}
	invalid := errors.New("invalid address in a REST API")
	if result.RestApiID, _ = properties["RestApiId"].(string); !methodID.MatchString(result.RestApiID) {
		return result, invalid
	}
	stated := fields(properties["Methods"])
	for _, id := range slices.Sorted(maps.Keys(stated)) {
		own, one := fields(stated[id]), MethodResponses{Method: Method{RestApiId: result.RestApiID}}
		one.Method.ResourceId, _ = own["ResourceId"].(string)
		one.Method.HttpMethod, _ = own["HttpMethod"].(string)
		if !methodID.MatchString(one.Method.ResourceId) || !slices.Contains(methodVerbs, one.Method.HttpMethod) {
			return result, invalid
		}
		if in := fields(own["Integration"]); in != nil {
			if one.Method.Integration, err = requestMapping(in); err != nil {
				return result, err
			}
		}
		for name, lists := range map[string]*ResponseLists{"Wanted": &one.Wanted, "Before": &one.Before} {
			part := fields(own[name])
			if lists.Method, lists.Integration, err = readResponses(part[ownResponses], part[integrationResponses], true, "ContentHandling"); err != nil {
				return result, err
			}
		}
		result.Methods = append(result.Methods, one)
	}
	result.Snapshots = map[string]string{}
	deployments := fields(properties["Deployments"])
	for _, entry := range deployments {
		own := fields(entry)
		id, _ := own["Id"].(string)
		if !methodID.MatchString(id) {
			return result, invalid
		}
		if raw, exists := own["Snapshot"]; exists {
			generation, ok := raw.(string)
			if !ok || !methodID.MatchString(generation) {
				return result, invalid
			}
			result.Snapshots[id] = generation
		}
	}
	stated = fields(properties["Stages"])
	for _, id := range slices.Sorted(maps.Keys(stated)) {
		var one StageDeployment
		own := fields(stated[id])
		for name, value := range map[string]*string{"StageName": &one.StageName, "First": &one.First, "Deployment": &one.Deployment} {
			*value, _ = own[name].(string)
			if !methodID.MatchString(*value) && (name != "Deployment" || own[name] != nil) {
				return result, invalid
			}
		}
		if deployments == nil && one.Deployment != "" {
			result.Snapshots[one.Deployment] = "legacy"
		}
		result.Stages = append(result.Stages, one)
	}
	return result, nil
}
