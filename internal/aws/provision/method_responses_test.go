package provision

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestNewResponsesOfAMethodMoveToAHelperOfItsAPI(t *testing.T) {
	const (
		// CODES are the responses of the method, INNER the ones of its integration.
		api    = `"Api":{"Type":"AWS::ApiGateway::RestApi"}`
		method = `,"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[CODES],"Integration":{"Type":"MOCK","IntegrationResponses":[INNER]}}}`
		ok     = `{"StatusCode":"200"}`
		bad    = `{"StatusCode":"400"}`
		native = `{"Properties":{"HttpMethod":"GET","Integration":{"IntegrationResponses":[{"StatusCode":"200"}],"Type":"MOCK"},"MethodResponses":[{"StatusCode":"200"}],"ResourceId":"path","RestApiId":{"Ref":"Api"}},"Type":"AWS::ApiGateway::Method"}`
		one    = `{"Read":{"Before":{"IntegrationResponses":[{"StatusCode":"200"}],"MethodResponses":[{"StatusCode":"200"}]},"HttpMethod":"GET","Integration":{"Type":"MOCK"},"ResourceId":"path","Wanted":WANTED}}`
		// The helper of an earlier change.
		helper = `,"ApiTenkaResponses":{"Type":"Custom::TenkaMethodResponses","Properties":{"Methods":{"Read":{}}}}`
	)
	with := func(codes, inner string) string {
		return api + strings.NewReplacer("CODES", codes, "INNER", inner).Replace(method)
	}
	foreign := func(text string) string {
		return strings.Replace(text, `"Properties":{"RestApiId":{"Ref":"Api"}`, `"Properties":{"RestApiId":"id"`, 1)
	}
	both := ok + "," + bad
	withModel := with(`{"StatusCode":"200","ResponseModels":{"a":{"Ref":"Boat"}}}`, ok)
	off := func(source string) string {
		return strings.Replace(source, `"Read":{`, `"Read":{"Condition":"Closed",`, 1)
	}
	for name, test := range map[string]struct {
		present, next string
		wanted        string // the responses that the helper gets
		refusal       string
	}{
		"another response":                    {with(ok, ok), with(both, both), `{"IntegrationResponses":[{"StatusCode":"200"},{"StatusCode":"400"}],"MethodResponses":[{"StatusCode":"200"},{"StatusCode":"400"}]}`, ""},
		"another setting of a response":       {with(ok, ok), with(`{"StatusCode":"200","ResponseModels":{"a":"Empty"}}`, ok), `{"IntegrationResponses":[{"StatusCode":"200"}],"MethodResponses":[{"ResponseModels":{"a":"Empty"},"StatusCode":"200"}]}`, ""},
		"no response of the integration":      {with(ok, ok), with(ok, ""), `{"IntegrationResponses":[],"MethodResponses":[{"StatusCode":"200"}]}`, ""},
		"the first responses again":           {with(ok, ok) + helper, with(ok, ok), `{"IntegrationResponses":[{"StatusCode":"200"}],"MethodResponses":[{"StatusCode":"200"}]}`, ""},
		"the same responses":                  {with(ok, ok), with(`{"StatusCode":{"Ref":"Code"}}`, ok), "", ""},
		"another response of the integration": {with(both, ok), with(both, both), "", ""},
		"the first responses":                 {with("", ""), with(ok, ok), "", ""},
		"a new method":                        {api, with(both, ok), "", ""},
		"an API of another stack":             {foreign(with(ok, ok)), foreign(with(both, both)), "", ""},
		"a newly enabled method":              {off(withModel) + `,"Boat":{"Type":"AWS::ApiGateway::Model","Condition":"Closed"}`, with(ok, ok), "", ""},
		"a newly disabled method":             {withModel + `,"Boat":{"Type":"AWS::ApiGateway::Model"}`, off(with(ok, ok)), "", ""},
		"a name that is gone":                 {withModel + `,"Boat":{"Type":"AWS::ApiGateway::Model"}`, with(ok, ok), "", "Read: the emulator still reads the resource Boat for the first responses of Read. Keep Boat in"},
		"a reserved logical ID":               {with(ok, ok), with(both, both) + `,"ApiTenkaResponses":{"Type":"AWS::SNS::Topic"}`, "", "logical ID ApiTenkaResponses is reserved"},
		"a stage of a deployment":             {with(ok, ok), with(both, both) + `,"Out":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"},"StageName":"prod"}}`, "", "Out: tenka cannot change the responses of methods for a stage that a deployment creates"},
	} {
		resources, err := withResponsesOf(t, test.present, test.next)
		if test.refusal != "" || err != nil {
			if err == nil || test.refusal == "" || !strings.HasPrefix(err.Error(), test.refusal) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		helper := fields(fields(resources["Api"+MethodResponsesSuffix])["Properties"])
		if (helper != nil) != (test.wanted != "") || helper != nil && helper[sealProperty] == nil {
			t.Errorf("%s: %v", name, helper)
		}
		if test.wanted == "" {
			continue
		}
		for want, value := range map[string]any{native: resources["Read"], strings.Replace(one, "WANTED", test.wanted, 1): helper["Methods"]} {
			if got, _ := json.Marshal(value); string(got) != want {
				t.Errorf("%s:\n%s, not\n%s", name, got, want)
			}
		}
	}
}

// withResponsesOf returns the resources of a stack after an update. present is what its
// prepared template has.
func withResponsesOf(t *testing.T, present, next string) (map[string]any, error) {
	t.Helper()
	const start = `{"Parameters":{"Code":{"Type":"String","Default":"200"}},"Conditions":{"Open":{"Fn::Equals":["a","a"]},"Closed":{"Fn::Equals":["a","b"]}},"Resources":{`
	return renderResponseUpdate(t, start+present+"}}", start+next+"}}")
}

func renderResponseUpdate(t *testing.T, present, next string) (map[string]any, error) {
	t.Helper()
	template, old := parse(t, next), parse(t, present)
	changed, err := template.KeepResponses(template.Values(nil, nil), old.Values(nil, nil))
	if err != nil {
		return nil, err
	}
	rendered, err := template.Render(Types, nil, changed, "topic", "s", "key")
	if err != nil {
		t.Fatal(err)
	}
	return fields(decoded(t, rendered)["Resources"]), nil
}

func TestAStageKeepsItsFirstDeploymentForTheEmulator(t *testing.T) {
	const (
		api        = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"CODE"}]}}`
		deployment = `,"NAME":{"Type":"AWS::ApiGateway::Deployment","DependsOn":["Read"],"Properties":{"RestApiId":{"Ref":"Api"}}}`
		stage      = `,"Prod":{"Type":"AWS::ApiGateway::Stage"MORE,"Properties":{"RestApiId":{"Ref":"Api"},"StageName":"prod","DeploymentId":{"Ref":"NAME"}}}`
		later      = `,"ApiTenkaResponses":{"Type":"Custom::TenkaMethodResponses","Properties":{"Methods":{"Read":{}},"Stages":{"Prod":STAGES}}}`
	)
	with := func(code string, more ...string) string {
		return strings.Replace(api, "CODE", code, 1) + strings.Join(more, "")
	}
	out := func(name string) string { return strings.Replace(deployment, "NAME", name, 1) }
	on := func(name, more string) string { return strings.NewReplacer("NAME", name, "MORE", more).Replace(stage) }
	helped := func(stages string) string { return strings.Replace(later, "STAGES", stages, 1) }
	open := `,"Condition":"Open"`
	for name, test := range map[string]struct {
		present, next string
		stages        string // for the helper
		first, after  string // the deployment for the emulator, and whom the helper waits for
		left          string // the first deployment, if the template does not have it any more
	}{
		"a new deployment": {with("200", out("A"), on("A", "")), with("400", out("B"), on("B", "")),
			`{"Prod":{"Deployment":{"Ref":"B"},"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["B","Prod","Read"]`, "A"},
		"the same deployment": {with("200", out("A"), on("A", "")), with("400", out("A"), on("A", "")),
			`{"Prod":{"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["A","Prod","Read"]`, ""},
		"a later deployment": {with("200", out("A"), out("B"), on("A", ""), helped(`{"Deployment":{"Ref":"B"}}`)), with("400", out("C"), on("C", "")),
			`{"Prod":{"Deployment":{"Ref":"C"},"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["C","Prod","Read"]`, "A"},
		"the same later deployment": {with("200", out("A"), out("B"), on("A", ""), helped(`{"Deployment":{"Ref":"B"}}`)), with("400", out("B"), on("B", "")),
			`{"Prod":{"Deployment":{"Ref":"B"},"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["B","Prod","Read"]`, "A"},
		"the first deployment after others": {with("200", out("A"), out("B"), on("A", ""), helped(`{"Deployment":{"Ref":"B"}}`)), with("400", out("A"), on("A", "")),
			`{"Prod":{"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["A","Prod","Read"]`, ""},
		"no more change of a response": {with("200", out("A"), on("A", ""), helped(`{}`)), with("200", out("B"), on("B", "")),
			`{"Prod":{"Deployment":{"Ref":"B"},"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["B","Prod","Read"]`, "A"},
		"a new stage": {with("200", out("A")), with("400", out("A"), on("A", "")),
			`{"Prod":{"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}}}`, "A", `["A","Prod","Read"]`, ""},
		"a stage with a condition": {with("200", out("A"), out("B"), on("A", open), helped(`{"Fn::If":["Open",{"Deployment":{"Ref":"B"}},{"Ref":"AWS::NoValue"}]}`)), with("400", out("B"), on("B", open)),
			`{"Prod":{"Fn::If":["Open",{"Deployment":{"Ref":"B"},"First":{"Ref":"A"},"StageName":{"Ref":"Prod"}},{"Ref":"AWS::NoValue"}]}}`, "A", `["B","Prod","Read"]`, "A"},
	} {
		resources, err := withResponsesOf(t, test.present, test.next)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		helper := fields(resources["Api"+MethodResponsesSuffix])
		for want, value := range map[string]any{
			test.stages:                    fields(helper["Properties"])["Stages"],
			test.after:                     helper["DependsOn"],
			`{"Ref":"` + test.first + `"}`: fields(fields(resources["Prod"])["Properties"])["DeploymentId"],
		} {
			if got, _ := json.Marshal(value); string(got) != want {
				t.Errorf("%s:\n%s, not\n%s", name, got, want)
			}
		}
		if test.left != "" && (fields(resources[test.left])["Type"] != gatewayDeploymentType || fields(resources[test.left])["DependsOn"] != nil) {
			t.Errorf("%s: %v", name, resources[test.left])
		}
	}
}

func TestAHelperSkipsAMethodWithoutItsCondition(t *testing.T) {
	const text = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Condition":"Open","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"CODE"}]}}`
	resources, err := withResponsesOf(t, strings.Replace(text, "CODE", "200", 1), strings.Replace(text, "CODE", "400", 1))
	if err != nil {
		t.Fatal(err)
	}
	own, _ := json.Marshal(fields(fields(resources["Api"+MethodResponsesSuffix])["Properties"])["Methods"])
	if !strings.HasPrefix(string(own), `{"Read":{"Fn::If":["Open",{"Before":`) || !strings.HasSuffix(string(own), `,{"Ref":"AWS::NoValue"}]}}`) {
		t.Errorf("%s", own)
	}
}

func TestParseMethodResponsesRefuses(t *testing.T) {
	const valid = `{"RestApiId":"api","Methods":{"Read":{"ResourceId":"path","HttpMethod":"GET","Wanted":{"MethodResponses":[{"StatusCode":"200","ResponseParameters":{"method.response.header.A":"true"}}],"IntegrationResponses":[{"StatusCode":"200","ContentHandling":"CONVERT_TO_TEXT"}]},"Before":{}}},"Stages":{"Prod":{"StageName":"prod","First":"first","Deployment":"second"}}}`
	got, err := ParseMethodResponses([]byte(valid))
	if err != nil || got.RestApiID != "api" || len(got.Methods) != 1 || !got.Methods[0].Wanted.Method[0].ResponseParameters["method.response.header.A"] || got.Methods[0].Wanted.Integration[0].ContentHandling != "CONVERT_TO_TEXT" || got.Stages[0] != (StageDeployment{"prod", "first", "second"}) {
		t.Fatalf("%v %+v", err, got)
	}
	for name, change := range map[string][2]string{
		"no document":            {valid, "{"},
		"another API":            {`"api"`, `"a/b"`},
		"another path":           {`"path"`, `"../x"`},
		"another verb":           {`"GET"`, `"get"`},
		"another code":           {`[{"StatusCode":"200","ResponseP`, `[{"StatusCode":"0","ResponseP`},
		"an unknown setting":     {`"ContentHandling"`, `"Else"`},
		"a response of no code":  {`"IntegrationResponses":[{"StatusCode":"200"`, `"IntegrationResponses":[{"StatusCode":"400"`},
		"more than one message":  {`"Methods"`, `"More":"` + strings.Repeat("a", responsesSize) + `","Methods"`},
		"content that is a list": {`"CONVERT_TO_TEXT"`, `[]`},
		"a stage without a name": {`"prod"`, `""`},
		"another deployment":     {`"second"`, `"a/b"`},
	} {
		if _, err := ParseMethodResponses([]byte(strings.Replace(valid, change[0], change[1], 1))); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

// Without the helper, a stage would lose the responses that the template states.
func TestAnAPIWithAHelperStaysWithTenka(t *testing.T) {
	const api, helper = `{"Resources":{"Api":{"Type":"AWS::ApiGateway::RestApi"}`, `,"ApiTenkaResponses":{"Type":"Custom::TenkaMethodResponses","Properties":{"TenkaSeal":"s"}}`
	for name, test := range map[string]struct {
		present  string
		selected []string
		refusal  string
	}{
		"the owner stays":   {api + helper, []string{MethodResponsesType}, ""},
		"the owner changes": {api + helper, []string{methodType}, "Api: tenka changed the settings of this API, so the emulator does not know them. Give Custom::TenkaMethodResponses to tenka"},
		"no helper":         {api, nil, ""},
	} {
		next := parse(t, api+"}}")
		err := next.Succeed([]byte(test.present+"}}"), test.selected)
		if !next.Succeeds() || (err == nil) != (test.refusal == "") || err != nil && !strings.HasPrefix(err.Error(), test.refusal) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConditionalGatewayUpdate(t *testing.T) {
	const api = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"CODE"}],"Integration":{"Fn::If":["Open",{"Type":"MOCK","IntegrationResponses":[{"StatusCode":"CODE"}]},{"Ref":"AWS::NoValue"}]}}}`
	const stage = `,"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":TARGET}}`
	const deployment = `,"B":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}`
	old := strings.ReplaceAll(api, "CODE", "200") + strings.Replace(deployment, `"B"`, `"A"`, 1) + strings.Replace(stage, "TARGET", `{"Fn::GetAtt":"A.DeploymentId"}`, 1) + `,"ApiTenkaResponses":{"Type":"Custom::TenkaMethodResponses","Properties":{"Methods":{"Read":{}}}}`
	next := strings.ReplaceAll(api, "CODE", "400") + deployment + strings.Replace(stage, "TARGET", `{"Fn::If":["Open",{"Fn::GetAtt":["B","DeploymentId"]},{"Ref":"A"}]}`, 1)
	resources, err := withResponsesOf(t, old, next)
	if err != nil {
		t.Fatal(err)
	}
	helper := fields(fields(resources["ApiTenkaResponses"])["Properties"])
	prod := fields(fields(helper["Stages"])["Prod"])
	if referred(prod["First"]) != "A" || referred(prod["Deployment"]) != "B" {
		t.Errorf("stage: %v", prod)
	}
	wanted := fields(fields(fields(helper["Methods"])["Read"])["Wanted"])
	if got, _ := json.Marshal(wanted[integrationResponses]); string(got) != `[{"StatusCode":"400"}]` {
		t.Errorf("responses: %s", got)
	}
	for why, bad := range map[string]string{
		"Integration":   strings.Replace(next, "Open", "Unknown", 1),
		"DeploymentId":  strings.ReplaceAll(next, `["Open",{"Fn::GetAtt"`, `["Unknown",{"Fn::GetAtt"`),
		"CanarySetting": strings.Replace(next, `"DeploymentId":`, `"CanarySetting":{"DeploymentId":{"Ref":"B"}},"DeploymentId":`, 1),
	} {
		if _, err := withResponsesOf(t, old, bad); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", why, err)
		}
	}
}

func TestRetainedDeploymentUsesPreviousValues(t *testing.T) {
	const before = `{"Parameters":{"Name":{"Type":"String","Default":"original"}},"Conditions":{"Live":{"Fn::Equals":["a","a"]}},"Resources":{`
	const api = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"ApiTenkaResponses":{"Type":"Custom::TenkaMethodResponses","Properties":{}},"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":{"Ref":"A"}}},"A":{"Type":"AWS::ApiGateway::Deployment","Condition":"Live","Properties":{"RestApiId":{"Ref":"Api"},"Description":{"Ref":"Name"}}}}}`
	const next = `{"Resources":{"Api":{"Type":"AWS::ApiGateway::RestApi"},"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":{"Ref":"B"}}},"B":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}}}`
	for _, hidden := range [][]string{nil, {"Name"}} {
		old := parse(t, before+api)
		template := parse(t, next)
		changed, err := template.KeepResponses(template.Values(nil, nil), old.Values(nil, hidden))
		if hidden != nil {
			if err == nil || !strings.Contains(err.Error(), "Name") {
				t.Errorf("missing parameter: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := template.Render(Types, nil, changed, "topic", "s", "key")
		if err != nil {
			t.Fatal(err)
		}
		first := fields(fields(decoded(t, body)["Resources"])["A"])
		if first["Condition"] != nil || fields(first["Properties"])["Description"] != "original" {
			t.Errorf("retained %v", first)
		}
	}
}

func TestStageStartsWithItsFirstLiveDeployment(t *testing.T) {
	const api = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"200"}]}}`
	const stage = `,"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":{"Ref":"A"}}}`
	const deployment = `,"A":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}`
	const start = `{"Conditions":{"Off":{"Fn::Equals":["yes","no"]}},"Resources":{`
	off := func(resources string) string {
		return strings.ReplaceAll(resources, `"Properties"`, `"Condition":"Off","Properties"`)
	}
	b := strings.Replace(deployment, `"A"`, `"B"`, 1)
	old := start + api + off(stage+deployment+b) + `}}`
	// A change to the method alone must not advance the generation for absent deployments.
	disabled, err := renderResponseUpdate(t, old, strings.Replace(old, "200", "400", 1))
	if err != nil {
		t.Fatal(err)
	}
	if got := fields(fields(disabled["ApiTenkaResponses"])["Properties"])["Generation"]; got != "" {
		t.Errorf("generation for disabled deployments: %v", got)
	}
	// B is enabled for the first time. A and the condition disappear.
	next := `{"Resources":{` + strings.Replace(api, "200", "400", 1) + strings.Replace(stage, `"A"`, `"B"`, 1) + b + `}}`
	resources, err := renderResponseUpdate(t, old, next)
	if err != nil {
		t.Fatal(err)
	}
	helper := fields(fields(resources["ApiTenkaResponses"])["Properties"])
	if resources["A"] != nil || referred(fields(fields(helper["Stages"])["Prod"])["First"]) != "B" || fields(fields(helper["Deployments"])["B"])["Snapshot"] == nil {
		t.Errorf("unexpected deployment for newly enabled stage: %v", resources)
	}
	// A live stage must keep its first deployment even when a condition
	// removes that deployment instead of removing its logical ID.
	back := start + api + stage + deployment + off(b) + `}}`
	resources, err = renderResponseUpdate(t, next, back)
	if err != nil || resources["B"] == nil || fields(resources["B"])["Condition"] != nil {
		t.Errorf("disabled pinned deployment: %v %v", resources["B"], err)
	}
	reused := strings.Replace(back, off(b), `,"B":{"Type":"AWS::SNS::Topic","Condition":"Off"}`, 1)
	if _, err := renderResponseUpdate(t, next, reused); err == nil || !strings.Contains(err.Error(), "B") {
		t.Errorf("overwrote another resource with the first deployment: %v", err)
	}
}

func TestDeploymentReintroducedWithSamePhysicalID(t *testing.T) {
	const resources = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"ResourceId":"path","HttpMethod":"GET","MethodResponses":[{"StatusCode":"CODE"}]}},"TARGET":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}},"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":{"Ref":"TARGET"}}}`
	with := func(id, code string) string {
		return strings.NewReplacer("TARGET", id, "CODE", code).Replace(resources)
	}
	previous := with("A", "200")
	seen := map[string]bool{}
	c := ""
	for _, id := range []string{"C", "A", "C", "A"} {
		next := with(id, "400")
		// C stays in the template when A returns. Its original snapshot
		// cannot distinguish the first return to A from the second.
		if id == "A" {
			next += `,"C":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}`
		}
		current, err := withResponsesOf(t, previous, next)
		if err != nil {
			t.Fatal(err)
		}
		helper := fields(fields(current["ApiTenkaResponses"])["Properties"])
		targets := fields(helper["Deployments"])
		key, _ := fields(targets[id])["Snapshot"].(string)
		if id == "C" && c != "" {
			if key != c || targets["A"] != nil {
				t.Fatalf("changed C or retained A: %v", targets)
			}
		} else if key == "" || id == "A" && seen[key] {
			t.Fatalf("stale snapshot for %s: %v", id, targets)
		}
		if id == "C" {
			c = key
		}
		seen[key] = true
		body, _ := json.Marshal(current)
		previous = string(body[1 : len(body)-1])
	}
}

// If a sibling fails before the helper runs, CloudFormation rolls back only
// the native resources. Replacing the integration there would lose the 400.
func TestEarlyRollbackKeepsManagedIntegration(t *testing.T) {
	const api = `"Api":{"Type":"AWS::ApiGateway::RestApi"},"Write":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"HttpMethod":"POST","ResourceId":"path","AuthorizationType":"NONE"}}`
	const method = `,"Read":{"Type":"AWS::ApiGateway::Method","Properties":{"RestApiId":{"Ref":"Api"},"HttpMethod":"GET","ResourceId":"path","MethodResponses":[CODES],"Integration":{"Type":"MOCK","RequestTemplates":{"application/json":"old"},"IntegrationResponses":[CODES]}}}`
	const stage = `,"Prod":{"Type":"AWS::ApiGateway::Stage","Properties":{"RestApiId":{"Ref":"Api"},"DeploymentId":{"Ref":"A"},"Description":"old stage"}}`
	const deployment = `,"A":{"Type":"AWS::ApiGateway::Deployment","Properties":{"RestApiId":{"Ref":"Api"}}}`
	const codes = `{"StatusCode":"200"}`
	initial := api + strings.ReplaceAll(method, "CODES", codes) + deployment + stage
	changed := api + strings.ReplaceAll(method, "CODES", codes+`,{"StatusCode":"400"}`) + strings.ReplaceAll(deployment+stage, `"A"`, `"B"`)
	first, err := withResponsesOf(t, initial, changed)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(first)
	update := func(next string) map[string]any {
		t.Helper()
		got, err := withResponsesOf(t, string(data[1:len(data)-1]), next)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	helper := func(r map[string]any) map[string]any { return fields(fields(r["ApiTenkaResponses"])["Properties"]) }
	failing := strings.NewReplacer(`"old"`, `"new","text/plain":"extra"`, `"NONE"`, `"invalid"`).Replace(changed)
	attempt := update(failing)
	read := fields(fields(helper(attempt)["Methods"])["Read"])
	if !reflect.DeepEqual(first["Read"], attempt["Read"]) || fields(fields(read["Integration"])["RequestTemplates"])["application/json"] != "new" {
		t.Errorf("native method changed before the helper: %v, helper: %v", attempt["Read"], read)
	}
	// Updating only the description must leave both the native deployment
	// and the helper's snapshot alone.
	described := update(strings.Replace(changed, "old stage", "new stage", 1))
	prod := fields(fields(described["Prod"])["Properties"])
	if prod["Description"] != "new stage" || referred(prod["DeploymentId"]) != "A" || !reflect.DeepEqual(helper(first), helper(described)) {
		t.Fatalf("stage-only update: %v", described)
	}
}
