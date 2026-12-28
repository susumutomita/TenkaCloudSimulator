package provision

import (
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
		if before["Type"] != kind || fields(t.resources[api])["Type"] != restAPIType || computed(fields(properties["Integration"])) {
			return nil // The emulator creates it, or Tenka cannot tell whose API it is.
		}
		present, _ := was.fixed(before["Properties"]).(map[string]any)
		wanted, _ := now.fixed(properties).(map[string]any)
		kept := responseProperties(present)
		if fields(helped(api)["Methods"])[id] == nil && !refusesResponses(kept, responseProperties(wanted)) {
			return nil
		}
		for _, name := range references(kept) {
			if old[name] != nil && t.resources[name] == nil {
				return fmt.Errorf("the emulator still reads the resource %s for the first responses of %s. Keep %[1]s in the template, or give %[2]s another logical ID", name, id)
			}
		}
		t.kept[id] = kept
		if !slices.Contains(changed, api) {
			changed = append(changed, api)
		}
		return nil
	})
	for _, api := range changed {
		err = errors.Join(err, t.free(api+MethodResponsesSuffix), t.keepStages(api, old, fields(helped(api)["Stages"])))
	}
	return changed, err
}

// keepStages finds the deployment that each stage of an API has for the emulator. It
// stays the first one, and the helper gives the stage every later one.
//
// CloudFormation takes a deployment before the methods have their responses, so no stage
// may use it. The helper cannot come before the deployment either: The emulator deletes
// what an update removes before it goes on with the resources that wait for a custom
// resource. A stage among them would end with its old deployment.
func (t *Template) keepStages(api string, old, helped map[string]any) error {
	kept := keptStages{map[string]map[string]any{}, map[string]any{}}
	t.gateways[api] = kept
	return t.each([]string{gatewayDeploymentType, gatewayStageType}, func(id, kind string, _, properties map[string]any) error {
		next := referred(properties["DeploymentId"])
		switch {
		case parentAPI(properties) != api:
			return nil
		case kind == gatewayDeploymentType && properties["StageName"] != nil:
			return errors.New("tenka cannot change the responses of methods for a stage that a deployment creates. Give the stage a resource of its own")
		case kind == gatewayDeploymentType || fields(t.resources[next])["Type"] != gatewayDeploymentType:
			return nil // The template does not say what the stage serves.
		}
		first, last := next, "" // for a new stage
		before := fields(fields(old[id])["Properties"])
		if name := referred(before["DeploymentId"]); fields(old[id])["Type"] == kind && fields(old[name])["Type"] == gatewayDeploymentType {
			first, last = name, name
		}
		own := map[string]any{"StageName": map[string]any{"Ref": id}, "First": map[string]any{"Ref": first}}
		earlier := fields(helped[id])
		if branches, _ := earlier["Fn::If"].([]any); len(branches) == 3 {
			earlier = fields(branches[1])
		}
		given := earlier["Deployment"]
		if name := referred(given); name != "" {
			last = name
		}
		switch {
		case next != last:
			own["Deployment"] = map[string]any{"Ref": next}
		case given != nil:
			own["Deployment"] = given
		}
		kept.stages[id] = own
		if t.resources[first] == nil {
			kept.deployments[first] = old[first]
		}
		return nil
	})
}

// keepResponses moves the responses of the methods of an API to its helper, which works
// after everything that CloudFormation changes in the API.
func (t *Template) keepResponses(api, topic string) map[string]any {
	methods, stages, after := map[string]any{}, map[string]any{}, []any{}
	_ = t.each([]string{methodType, gatewayDeploymentType, gatewayStageType}, func(id, kind string, resource, properties map[string]any) error {
		if parentAPI(properties) != api {
			return nil
		}
		after = append(after, id)
		place, own := methods, map[string]any(nil)
		if kind == methodType && t.kept[id] != nil {
			own = t.keepMethod(id, properties)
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
		// Its other references are gone, and it needs nobody any more.
		own := maps.Clone(fields(deployment))
		delete(own, "DependsOn")
		t.resources[id] = own
	}
	return map[string]any{"Type": MethodResponsesType, "DependsOn": after, "Properties": map[string]any{
		"ServiceToken": topic, "RestApiId": map[string]any{"Ref": api}, "Methods": methods, "Stages": stages,
	}}
}

// keepMethod gives a method the responses that it has for the emulator, and returns what
// the helper gets for it.
func (t *Template) keepMethod(id string, properties map[string]any) map[string]any {
	own := map[string]any{
		"ResourceId": properties["ResourceId"], "HttpMethod": properties["HttpMethod"], "Wanted": responseProperties(properties),
		// The rollback of the first change takes the method out of the helper. It then
		// gets these responses again.
		"Before": t.kept[id],
	}
	delete(properties, ownResponses)
	if list := t.kept[id][ownResponses]; list != nil {
		properties[ownResponses] = list
	}
	if integration := maps.Clone(fields(properties["Integration"])); integration != nil {
		delete(integration, integrationResponses)
		// A change of the integration takes its responses back to the first ones, so it
		// must also update the helper.
		own["Integration"] = maps.Clone(integration)
		if list := t.kept[id][integrationResponses]; list != nil {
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
}

// MethodResponses are the responses of one method.
type MethodResponses struct {
	Method         Method // only the address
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
		for name, lists := range map[string]*ResponseLists{"Wanted": &one.Wanted, "Before": &one.Before} {
			part := fields(own[name])
			if lists.Method, lists.Integration, err = readResponses(part[ownResponses], part[integrationResponses], true, "ContentHandling"); err != nil {
				return result, err
			}
		}
		result.Methods = append(result.Methods, one)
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
		result.Stages = append(result.Stages, one)
	}
	return result, nil
}
