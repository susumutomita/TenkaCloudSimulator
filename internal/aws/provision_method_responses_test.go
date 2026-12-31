package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	harborAPI  = "/restapis/id-Api"
	harborRead = harborAPI + "/resources/id-Path/methods/GET"
	harborSend = harborAPI + "/resources/id-Path/methods/POST"
)

// gatewayCloud has one REST API, and refuses what API Gateway refuses.
type gatewayCloud struct {
	*aclCloud
	methods     map[string]*gatewayState
	stages      map[string]string // the deployment of each stage
	deployments map[string]gatewayDeployment
	snapshots   map[string]string // the codes of the methods of each deployment
}

func newGatewayCloud(t *testing.T) *gatewayCloud {
	c := &gatewayCloud{aclCloud: newACLCloud(t), methods: map[string]*gatewayState{}, stages: map[string]string{}, deployments: map[string]gatewayDeployment{}, snapshots: map[string]string{}}
	c.rows = aclRow("Api", "AWS::ApiGateway::RestApi", "id-Api")
	for path, verb := range map[string]string{harborRead: "GET", harborSend: "POST"} {
		c.methods[path] = &gatewayState{HTTPMethod: verb, AuthorizationType: "AWS_IAM"}
		c.methods[path].MethodIntegration.Type = "AWS_PROXY"
		c.methods[path] = c.methods[path].withResponses(responsesOf("200"))
	}
	next := c.more
	c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		verb, path, ok := strings.Cut(operation, " "+harborAPI)
		if !ok {
			return next(w, r, operation, form, body)
		}
		if verb != "GET" {
			c.asked = append(c.asked, verb+" "+path)
		}
		if answer := c.serve(verb, path, r.URL.RawQuery, body); answer == nil {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"secret"}`)
		} else {
			_, _ = io.WriteString(w, jsonText(answer))
		}
		return true
	}
	return c
}

// responsesOf are the responses with these codes, for the method and its integration.
func responsesOf(codes ...string) (lists provision.ResponseLists) {
	for _, code := range codes {
		lists.Method = append(lists.Method, provision.MethodResponse{StatusCode: code})
		lists.Integration = append(lists.Integration, provision.IntegrationResponse{StatusCode: code})
	}
	return lists
}

func (c *gatewayCloud) codes(path string) string {
	method := c.methods[path]
	return strings.Join(slices.Sorted(maps.Keys(method.MethodResponses)), ",") + "/" + strings.Join(slices.Sorted(maps.Keys(method.MethodIntegration.IntegrationResponses)), ",")
}

// deploy takes a snapshot of the methods, as CloudFormation does before the helper works.
func (c *gatewayCloud) deploy(id, description string) {
	c.deployments[id] = gatewayDeployment{id, description}
	c.snapshots[id] = c.codes(harborRead)
}

func (c *gatewayCloud) page(ids []string) (list []any) {
	for _, id := range ids {
		list = append(list, map[string]string{"id": id, "description": c.deployments[id].Description})
	}
	return list
}

func (c *gatewayCloud) serve(verb, path, query string, body []byte) any {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	last := parts[len(parts)-1]
	switch parts[0] {
	case "stages":
		if verb == "PATCH" {
			var input struct {
				PatchOperations []struct{ Op, Path, Value string }
			}
			_ = json.Unmarshal(body, &input)
			c.stages[last] = input.PatchOperations[0].Value
			return map[string]any{}
		}
		var list []any
		for _, name := range slices.Sorted(maps.Keys(c.stages)) {
			list = append(list, map[string]string{"stageName": name, "deploymentId": c.stages[name]})
		}
		return map[string]any{"item": list}
	case "deployments":
		var one gatewayDeployment
		switch {
		case verb == "POST":
			_ = json.Unmarshal(body, &one)
			id := fmt.Sprintf("tenka%d", len(c.snapshots))
			c.deploy(id, one.Description)
			return map[string]string{"id": id}
		case verb == "GET":
			// The second page has the last one.
			ids := slices.Sorted(maps.Keys(c.deployments))
			at := strings.Index(query, "position=")
			if at < 0 && len(ids) > 1 {
				return map[string]any{"item": c.page(ids[:len(ids)-1]), "position": "next"}
			}
			return map[string]any{"item": c.page(ids[max(0, len(ids)-1):])}
		case slices.Contains(slices.Collect(maps.Values(c.stages)), last):
			return nil // An active stage needs it.
		}
		delete(c.deployments, last)
		return map[string]any{}
	}
	method := c.methods[harborAPI+"/"+strings.Join(parts[:4], "/")]
	if verb == "GET" {
		return method
	}
	if verb == "PATCH" && last == "integration" {
		var input struct {
			PatchOperations []struct{ Op, Path, Value string }
		}
		if json.Unmarshal(body, &input) != nil {
			return nil
		}
		in := &method.MethodIntegration
		for _, patch := range input.PatchOperations {
			switch patch.Path {
			case "/passthroughBehavior":
				in.PassthroughBehavior = patch.Value
			case "/requestTemplates/application~1json", "/requestTemplates/text~1plain":
				key := strings.ReplaceAll(strings.TrimPrefix(patch.Path, "/requestTemplates/"), "~1", "/")
				_, exists := in.RequestTemplates[key]
				switch {
				case patch.Op == "remove" && exists:
					delete(in.RequestTemplates, key)
				case patch.Op == "replace" && exists, patch.Op == "add" && !exists:
					in.RequestTemplates[key] = patch.Value
				default:
					return nil
				}
			default:
				return nil
			}
		}
		return map[string]any{}
	}
	own, inner := method.MethodResponses, method.MethodIntegration.IntegrationResponses
	_, exists := own[last]
	switch {
	case strings.Contains(path, "/integration/") && verb == "DELETE":
		delete(inner, last)
	case strings.Contains(path, "/integration/") && exists:
		inner[last] = provision.IntegrationResponse{StatusCode: last}
	case strings.Contains(path, "/integration/"):
		return nil // It needs the response of the method.
	case verb == "DELETE":
		delete(own, last)
	case exists:
		return nil // Nothing overwrites it.
	default:
		own[last] = provision.MethodResponse{StatusCode: last}
	}
	return map[string]any{}
}

// harborMethods are the properties of the helper. Each method is an address with the
// wanted codes and the ones that it had first. deployment is the one of the template,
// after the first one.
func harborMethods(deployment string, methods map[string][2][]string) map[string]any {
	part := func(codes []string) map[string]any {
		var list []any
		for _, code := range codes {
			list = append(list, map[string]string{"StatusCode": code})
		}
		return map[string]any{"MethodResponses": list, "IntegrationResponses": list}
	}
	all := map[string]any{}
	for path, codes := range methods {
		verb := path[strings.LastIndexByte(path, '/')+1:]
		all["Method"+verb] = map[string]any{"ResourceId": "id-Path", "HttpMethod": verb, "Wanted": part(codes[0]), "Before": part(codes[1])}
	}
	stage := map[string]any{"StageName": "prod", "First": "first"}
	if deployment != "" {
		stage["Deployment"] = deployment
	}
	return map[string]any{"RestApiId": "id-Api", "Methods": all, "Stages": map[string]any{"Prod": stage}}
}

func (c *gatewayCloud) send(t *testing.T, channel *provisionChannel, kind, status string, next, last map[string]any) customResponse {
	t.Helper()
	request := map[string]any{"RequestType": kind, "ResourceProperties": next, "PhysicalResourceId": "present"}
	if last != nil {
		request["OldResourceProperties"] = last
	}
	if kind == "Create" {
		delete(request, "PhysicalResourceId")
	}
	return c.sendAs(t, channel, status, provision.MethodResponsesType, "Api"+provision.MethodResponsesSuffix, request)
}

func TestTheResponsesOfMethodsFollowTheirStack(t *testing.T) {
	c := newGatewayCloud(t)
	channel := wafChannel(t, c.wafCloud)
	c.deploy("first", "harbor")
	c.stages["prod"] = "first"
	had := []string{"200"}
	one := harborMethods("second", map[string][2][]string{harborRead: {{"200", "400"}, had}})
	same := harborMethods("second", map[string][2][]string{harborRead: {{"400"}, had}, harborSend: {{"200", "500"}, had}})
	two := harborMethods("third", map[string][2][]string{harborRead: {{"400"}, had}, harborSend: {{"200", "500"}, had}})
	three := harborMethods("fourth", map[string][2][]string{harborRead: {{"400"}, had}, harborSend: {{"200", "500"}, had}})
	const read, send = "/resources/id-Path/methods/GET", "/resources/id-Path/methods/POST"
	made := []string{"POST /deployments", "PATCH /stages/prod"}
	for _, step := range []struct {
		name, kind, status string
		next, last         map[string]any
		adds, removes      string // the deployments that CloudFormation changes before the helper works
		asked              []string
		read, send, served string // the codes of both methods, and of the first one in the stage
	}{
		{"a new response", "Create", tableUpdate, one, nil, "second", "",
			append([]string{"PUT " + read + "/responses/400", "PUT " + read + "/integration/responses/400"}, made...), "200,400/200,400", "200/200", "200,400/200,400"},
		{"the same request again", "Create", tableUpdate, one, nil, "", "", nil, "200,400/200,400", "200/200", "200,400/200,400"},
		{"no new deployment", "Update", tableUpdate, same, one, "", "",
			[]string{"DELETE " + read + "/integration/responses/200", "DELETE " + read + "/responses/200", "PUT " + send + "/responses/500", "PUT " + send + "/integration/responses/500"},
			"400/400", "200,500/200,500", "200,400/200,400"},
		{"a third deployment", "Update", tableUpdate, two, same, "third", "", made, "400/400", "200,500/200,500", "400/400"},
		{"its rollback", "Update", tableRollback, one, two, "", "",
			[]string{"PUT " + read + "/responses/200", "PUT " + read + "/integration/responses/200", "DELETE " + send + "/integration/responses/500", "DELETE " + send + "/responses/500", "PATCH /stages/prod", "DELETE /deployments/tenka4"},
			"200,400/200,400", "200/200", "200,400/200,400"},
		{"a fourth deployment", "Update", tableUpdate, three, one, "fourth", "second,third",
			append([]string{"DELETE " + read + "/integration/responses/200", "DELETE " + read + "/responses/200", "PUT " + send + "/responses/500", "PUT " + send + "/integration/responses/500"},
				made...),
			"400/400", "200,500/200,500", "400/400"},
		{"the end of the API", "Delete", "DELETE_IN_PROGRESS", three, nil, "", "", nil, "400/400", "200,500/200,500", "400/400"},
		{"the rollback of the first change", "Delete", tableRollback, three, nil, "", "",
			[]string{"DELETE " + read + "/integration/responses/400", "DELETE " + read + "/responses/400", "PUT " + read + "/responses/200", "PUT " + read + "/integration/responses/200",
				"DELETE " + send + "/integration/responses/500", "DELETE " + send + "/responses/500", "PATCH /stages/prod", "DELETE /deployments/tenka6", "DELETE /deployments/tenka2"},
			"200/200", "200/200", "200/200"},
	} {
		if step.adds != "" {
			c.deploy(step.adds, "harbor")
		}
		for id := range strings.SplitSeq(step.removes, ",") {
			delete(c.deployments, id)
		}
		got := c.send(t, channel, step.kind, step.status, step.next, step.last)
		if got.Status != "SUCCESS" || !slices.Equal(c.asked, step.asked) {
			t.Errorf("%s: %+v after\n%q", step.name, got, c.asked)
		}
		if served := c.snapshots[c.stages["prod"]]; c.codes(harborRead) != step.read || c.codes(harborSend) != step.send || served != step.served {
			t.Errorf("%s: %s and %s, but the stage has %s", step.name, c.codes(harborRead), c.codes(harborSend), served)
		}
	}
}

func TestAChangeOfResponsesIsRefused(t *testing.T) {
	wanted := harborMethods("second", map[string][2][]string{harborRead: {{"200", "400"}, {"200"}}})
	for name, test := range map[string]struct {
		status string
		change func(c *gatewayCloud, properties map[string]any)
		want   string
	}{
		"an idle stack":         {"UPDATE_COMPLETE", func(*gatewayCloud, map[string]any) {}, "UpdateMethodResponse failed: StackId: it does not belong to a stack that is changing it"},
		"an API of another":     {tableUpdate, func(c *gatewayCloud, _ map[string]any) { c.rows = "" }, "UpdateMethodResponse failed: RestApiId"},
		"a method that is gone": {tableUpdate, func(c *gatewayCloud, _ map[string]any) { c.failing["GET "+harborRead] = 99 }, "GetMethod failed"},
		"text in place of codes": {tableUpdate, func(_ *gatewayCloud, properties map[string]any) {
			object(object(properties["Methods"])["MethodGET"])["Wanted"] = map[string]any{"MethodResponses": "text"}
		}, "UpdateMethodResponse failed: ResourceProperties"},
	} {
		c := newGatewayCloud(t)
		channel := wafChannel(t, c.wafCloud)
		channel.patience = 200 * time.Millisecond
		properties := object(jsonValue(t, jsonText(wanted)))
		test.change(c, properties)
		if got := c.send(t, channel, "Create", test.status, properties, nil); got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || len(c.asked) != 0 {
			t.Errorf("%s: %+v after %q", name, got, c.asked)
		}
	}
}

func TestAStackNeedsThePermissionToChangeResponses(t *testing.T) {
	const arn = "arn:aws:apigateway:us-east-1::"
	c := newGatewayCloud(t)
	c.deploy("first", "harbor")
	c.stages["prod"] = "first"
	var asked []string
	refused := "apigateway:PUT " + arn + harborRead + "/responses/400"
	c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
		asked = append(asked, action+" "+resource)
		return action+" "+resource != refused
	}}}
	channel := deployChannel(t, c.fakeEmulator)
	c.trail = startedBy(deployKey)
	wanted := harborMethods("second", map[string][2][]string{harborRead: {{"200", "400"}, {"200"}}})
	if got := c.send(t, channel, "Create", tableUpdate, wanted, nil); got.Status != "FAILED" || len(c.asked) != 0 || !slices.Equal(asked, []string{"apigateway:GET " + arn + harborRead, refused}) {
		t.Errorf("%+v, asked %q, then %q", got, asked, c.asked)
	}
	for _, collection := range []string{"/deployments", "/stages"} {
		refused = "apigateway:GET " + arn + harborAPI + collection
		asked = nil
		if got := c.send(t, channel, "Create", tableUpdate, wanted, nil); got.Status != "FAILED" || !slices.Contains(asked, refused) || len(c.asked) != 0 {
			t.Errorf("denied inventory: %+v, asked %q, then %q", got, asked, c.asked)
		}
	}
	refused = "apigateway:PATCH " + arn + harborAPI + "/stages/prod"
	for _, current := range []string{"first", ""} {
		c.stages["prod"] = current
		asked = nil
		if got := c.send(t, channel, "Create", tableUpdate, wanted, nil); got.Status != "FAILED" || !slices.Contains(asked, refused) || len(c.asked) != 0 {
			t.Errorf("stage on %q: %+v after %q", current, got, c.asked)
		}
	}
}

func changeGatewayParameter(name, value string) url.Values {
	form := updateStack("")
	form.Del("TemplateBody")
	form.Set("UsePreviousTemplate", "true")
	form.Set("Parameters.member.1.ParameterKey", name)
	form.Set("Parameters.member.1.ParameterValue", value)
	return form
}

func TestPreviousTemplateChangesMethodResponses(t *testing.T) {
	c := newGatewayCloud(t)
	routes := typedRoutes(t, c.fakeEmulator, []string{provision.MethodResponsesType})
	c.parameters = "<member><ParameterKey>Code</ParameterKey><ParameterValue>200</ParameterValue></member>"
	const source = `{"Parameters":{"Code":{"Type":"String"}},"Conditions":{"Ok":{"Fn::Equals":[{"Ref":"Code"},"200"]}},"Resources":{"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":{"Fn::If":["Ok","200","400"]}}]}}}}`
	send := func(code string) {
		t.Helper()
		if w := operatorCall(t, routes, changeGatewayParameter("Code", code)); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	c.template = source
	send("400")
	if !strings.Contains(c.stack.Get("TemplateBody"), "ApiTenkaResponses") {
		t.Error("parameter change bypassed the helper")
	}
	c.template = strings.Replace(source, `"Resources"`, `"Metadata":{"Note":"`+strings.Repeat("a", inlineTemplateLimit)+`"},"Resources"`, 1)
	send("200")
	if c.stack.Get("UsePreviousTemplate") != "true" || c.stack.Has("TemplateBody") {
		t.Error("rewrote unchanged template")
	}
}

func TestRemovingLastMethodKeepsStageSnapshot(t *testing.T) {
	c := newGatewayCloud(t)
	routes := typedRoutes(t, c.fakeEmulator, []string{provision.MethodResponsesType})
	const api = `"Api":{"Type":"AWS::ApiGateway::RestApi"}`
	const read = `"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"200"}]}}`
	const deployment = `"%s":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}`
	const stage = `"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":%s}}`
	c.template = testTemplate(api, read, fmt.Sprintf(deployment, "A"), fmt.Sprintf(stage, `{"Ref":"A"}`))
	update := func(form url.Values) map[string]any {
		t.Helper()
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		c.template = c.stack.Get("TemplateBody")
		return c.sent()
	}
	props := func(resources map[string]any) map[string]any {
		return object(object(resources["ApiTenkaResponses"])["Properties"])
	}
	bc := fmt.Sprintf(deployment, "B") + "," + fmt.Sprintf(deployment, "C")
	changed := testTemplate(api, strings.Replace(read, "200", "400", 1), bc, fmt.Sprintf(stage, `{"Ref":"B"}`))
	before := props(update(updateStack(changed)))
	const switchable = `{"Parameters":{"Target":{"Type":"String","Default":"B"}},"Conditions":{"UseB":{"Fn::Equals":[{"Ref":"Target"},"B"]}},"Resources":{%s,%s,%s}}`
	target := fmt.Sprintf(stage, `{"Fn::If":["UseB",{"Ref":"B"},{"Ref":"C"}]}`)
	after := update(updateStack(fmt.Sprintf(switchable, api, bc, target)))
	helper := props(after)
	if after["Read"] != nil || len(object(helper["Methods"])) != 0 || after["A"] == nil || before == nil ||
		jsonText(helper["Stages"]) != jsonText(before["Stages"]) || jsonText(helper["Deployments"]) != jsonText(before["Deployments"]) {
		t.Fatalf("lost the pinned deployment or snapshot: %v", after)
	}
	// The helper still has to follow a parameter-only change of deployment.
	switched := props(update(changeGatewayParameter("Target", "C")))
	prod := object(object(switched["Stages"])["Prod"])
	if object(prod["First"])["Ref"] != "A" || object(prod["Deployment"])["Ref"] != "C" {
		t.Fatalf("stage after parameter update: %v", prod)
	}
}

func TestInvalidResponsesCanRollBack(t *testing.T) {
	c := newGatewayCloud(t)
	channel := wafChannel(t, c.wafCloud)
	good := harborMethods("", nil)
	bad := harborMethods("", map[string][2][]string{harborRead: {{"400"}, {"200"}}})
	object(object(object(bad["Methods"])["MethodGET"])["Wanted"])["MethodResponses"] = []any{}
	for _, step := range []struct {
		kind, status string
		next, old    map[string]any
		want         string
	}{
		{"Update", tableUpdate, bad, good, "FAILED"},
		{"Update", tableRollback, good, bad, "SUCCESS"},
		{"Delete", tableRollback, bad, nil, "SUCCESS"},
	} {
		if got := c.send(t, channel, step.kind, step.status, step.next, step.old); got.Status != step.want || len(c.asked) != 0 {
			t.Errorf("%s %s: %+v %v", step.kind, step.status, got, c.asked)
		}
	}
}

func TestDeploymentSnapshotsFollowCreation(t *testing.T) {
	c := newGatewayCloud(t)
	channel := wafChannel(t, c.wafCloud)
	c.deploy("first", "A")
	c.stages["prod"] = "first"
	var last map[string]any
	for i, step := range []struct{ id, snapshot, code, served string }{
		{"first", "", "400", "200"},
		{"c", "c1", "400", "400"},
		{"first", "a1", "401", "401"},
		{"c", "c2", "402", "402"},
		{"first", "a2", "403", "403"},
		{"first", "a2", "404", "403"},
	} {
		if step.id == "c" {
			c.deploy("c", "C")
		}
		next := harborMethods(step.id, map[string][2][]string{harborRead: {{step.code}, {"200"}}})
		target := map[string]any{"Id": step.id}
		if step.snapshot != "" {
			target["Snapshot"] = step.snapshot
		}
		next["Deployments"] = map[string]any{"Target": target}
		if i == 0 || step.code == "404" {
			// A stage added to an existing deployment gets its original
			// snapshot, even when the same update changes the live responses.
			c.stages["preview"] = step.id
			object(next["Stages"])["Preview"] = map[string]any{"StageName": "preview", "First": step.id}
		} else {
			delete(c.stages, "preview")
		}
		kind := "Update"
		if i == 0 {
			kind = "Create"
		}
		got := c.send(t, channel, kind, tableUpdate, next, last)
		if preview, ok := c.stages["preview"]; ok && preview != c.stages["prod"] {
			t.Errorf("step %d: preview %s, prod %s", i, preview, c.stages["prod"])
		}
		if got.Status != "SUCCESS" || c.snapshots[c.stages["prod"]] != step.served+"/"+step.served || len(c.deployments) > 4 {
			t.Errorf("step %d: %+v served %s, deployments %v", i, got, c.snapshots[c.stages["prod"]], c.deployments)
		}
		last = next
	}
}

func TestManagedMappingUpdateAndRollback(t *testing.T) {
	c := newGatewayCloud(t)
	channel := wafChannel(t, c.wafCloud)
	c.deploy("first", "harbor")
	c.stages["prod"] = "first"
	in := &c.methods[harborRead].MethodIntegration
	in.Type, in.PassthroughBehavior = "MOCK", "WHEN_NO_MATCH"
	in.RequestTemplates = map[string]string{"application/json": "old"}
	props := func(value string) map[string]any {
		p := harborMethods("", map[string][2][]string{harborRead: {{"200", "400"}, {"200"}}})
		templates := map[string]string{"application/json": value}
		settings := map[string]any{"Type": "MOCK", "RequestTemplates": templates}
		if value == "new" {
			settings["PassthroughBehavior"] = "NEVER"
			templates["text/plain"] = "extra"
		}
		object(object(p["Methods"])["MethodGET"])["Integration"] = settings
		return p
	}
	before, after := props("old"), props("new")
	if got := c.send(t, channel, "Create", tableUpdate, before, nil); got.Status != "SUCCESS" {
		t.Fatal(got)
	}
	for _, step := range []struct {
		status          string
		next, prior     map[string]any
		value, behavior string
		count           int
	}{
		{tableUpdate, after, before, "new", "NEVER", 2},
		{tableRollback, before, after, "old", "WHEN_NO_MATCH", 1},
	} {
		got := c.send(t, channel, "Update", step.status, step.next, step.prior)
		if got.Status != "SUCCESS" || !slices.Equal(c.asked, []string{"PATCH /resources/id-Path/methods/GET/integration"}) ||
			in.RequestTemplates["application/json"] != step.value || len(in.RequestTemplates) != step.count || in.PassthroughBehavior != step.behavior || c.codes(harborRead) != "200,400/200,400" {
			t.Fatalf("%s: %+v after %v, integration %+v", step.status, got, c.asked, in)
		}
	}
	c.trail = startedBy(deployKey)
	denied := false
	c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
		if action == "apigateway:PATCH" && resource == "arn:aws:apigateway:us-east-1::"+harborRead+"/integration" {
			denied = true
			return false
		}
		return true
	}}}
	if got := c.send(t, deployChannel(t, c.fakeEmulator), "Update", tableUpdate, after, before); got.Status != "FAILED" || !denied || len(c.asked) != 0 {
		t.Fatalf("denied mapping change: %+v after %v", got, c.asked)
	}
}

func TestDeploymentPreflightAndRollback(t *testing.T) {
	c := newGatewayCloud(t)
	c.trail = startedBy(deployKey)
	c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
		return action != "apigateway:DELETE"
	}}}
	channel := deployChannel(t, c.fakeEmulator)
	c.deploy("first", "initial")
	c.deploy("stale", "old ("+provision.MethodResponsesType+" for old)")
	c.deploy("current", "live ("+provision.MethodResponsesType+" for second)")
	c.stages["prod"] = "current"
	before, after := harborMethods("second", nil), harborMethods("third", nil)
	if got := c.send(t, channel, "Update", tableUpdate, after, before); got.Status != "FAILED" || len(c.asked) != 0 {
		t.Errorf("denied cleanup: %+v after %v", got, c.asked)
	}
	if got := c.send(t, channel, "Update", tableRollback, before, after); got.Status != "SUCCESS" || len(c.asked) != 0 || c.stages["prod"] != "current" {
		t.Errorf("rollback: %+v after %v", got, c.asked)
	}
	delete(c.stages, "prod")
	delete(c.deployments, "stale")
	if got := c.send(t, channel, "Update", tableUpdate, after, before); got.Status != "FAILED" || len(c.asked) != 0 || !strings.Contains(got.Reason, "StageName") {
		t.Errorf("missing stage: %+v after %v", got, c.asked)
	}
	c.stages["prod"] = "current"
	handler := c.more
	c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "POST "+harborAPI+"/deployments" {
			_, _ = io.WriteString(w, `{"id":""}`)
			return true
		}
		return handler(w, r, operation, form, body)
	}
	if got := c.send(t, channel, "Update", tableUpdate, after, before); got.Status != "FAILED" || !strings.Contains(got.Reason, "DeploymentId") || c.stages["prod"] != "current" {
		t.Errorf("invalid deployment: %+v after %v", got, c.asked)
	}
}
