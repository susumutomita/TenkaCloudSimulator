package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// pipelineCloud is a stack of the emulator beside Tenka's CodePipeline.
type pipelineCloud struct {
	*fakeEmulator
	engine  *catalog.Engine
	channel *provisionChannel
	calls   []string // that change a pipeline
	id      string   // of the next request
}

func newPipelineCloud(t *testing.T) *pipelineCloud {
	t.Helper()
	state, _ := s3TestState(t)
	if _, err := NewIAMRoleStore(state.Database()); err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(state)
	services := slices.DeleteFunc(slices.Clone(catalog.Services()), func(one *catalog.Service) bool { return one.Model != "codepipeline" })
	engine, err := catalog.New(state.Database(), catalog.Config{DefaultPrincipal: core.Administrator, Account: "000000000000", Regions: Regions, Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot, CodePipelineS3: LocalCodePipelineS3}, services)
	if err != nil {
		t.Fatal(err)
	}
	c := &pipelineCloud{fakeEmulator: newFakeEmulator(t), engine: engine, id: "r"}
	c.channel = deployChannel(t, c.fakeEmulator)
	c.channel.owned, c.channel.patience = c, time.Second
	return c
}

func (c *pipelineCloud) serve(ctx context.Context, region, _, service, target string, body []byte) (int, map[string]string, []byte) {
	r := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", cognitoMedia)
	r.Header.Set("X-Amz-Target", target)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMOPERATOR/20261222/"+region+"/"+service+"/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	c.engine.ServeHTTP(w, r)
	if _, operation, _ := strings.Cut(target, "."); !strings.HasPrefix(operation, "Get") && !strings.HasPrefix(operation, "List") {
		c.calls = append(c.calls, operation)
	}
	return w.Code, nil, w.Body.Bytes()
}

// read asks Tenka's CodePipeline as the operator does.
func (c *pipelineCloud) read(t *testing.T, operation, input string) map[string]any {
	t.Helper()
	_, _, body := c.serve(t.Context(), "us-east-1", "", "codepipeline", routeTargets["codepipeline"]+operation, []byte(input))
	var answer map[string]any
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

func (c *pipelineCloud) names(t *testing.T) (names []string) {
	t.Helper()
	list, _ := c.read(t, "ListPipelines", `{}`)["pipelines"].([]any)
	for _, one := range list {
		names = append(names, object(one)["name"].(string))
	}
	slices.Sort(names)
	return names
}

// ask sends a request for the resource Flow while the stack has this status.
func (c *pipelineCloud) ask(t *testing.T, kind, status, physical string, properties, old map[string]any) customResponse {
	t.Helper()
	return c.askFor(t, provision.PipelineType, "Flow", kind, status, physical, properties, old)
}

func (c *pipelineCloud) askFor(t *testing.T, resource provision.Word, id, kind, status, physical string, properties, old map[string]any) customResponse {
	t.Helper()
	c.state, c.calls, c.answers = status, nil, nil
	request := map[string]any{"RequestType": kind, "ResponseURL": "https://" + c.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": c.id, "LogicalResourceId": id, "ResourceType": string(resource), "PhysicalResourceId": physical, "ResourceProperties": properties}
	if properties == nil {
		request["ResourceProperties"] = map[string]any{}
	}
	if old != nil {
		request["OldResourceProperties"] = old
	}
	message, _ := json.Marshal(sealed(request))
	defer c.channel.forget(message)
	if err := c.channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(c.answers) != 1 {
		t.Fatalf("%v %v", err, c.answers)
	}
	return c.answers[0]
}

const flowConnection = "arn:aws:codestar-connections:us-east-1:000000000000:connection/00000000-0000-0000-0000-000000000001"

func flow(change ...any) map[string]any {
	action := func(name, category, provider string, configuration map[string]any, more map[string]any) map[string]any {
		result := map[string]any{"Name": name, "ActionTypeId": map[string]any{"Category": category, "Owner": "AWS", "Provider": provider, "Version": "1"}, "Configuration": configuration, "RunOrder": "1"}
		maps.Copy(result, more)
		return result
	}
	properties := map[string]any{"ServiceToken": testTopic, "RoleArn": "arn:aws:iam::000000000000:role/flow", "PipelineType": "V2",
		"ArtifactStore": map[string]any{"Type": "S3", "Location": "drafts"},
		"Stages": []any{
			map[string]any{"Name": "Source", "Actions": []any{action("Source", "Source", "CodeStarSourceConnection", map[string]any{"ConnectionArn": flowConnection, "FullRepositoryId": "tide/pool", "BranchName": "main", "DetectChanges": "false"},
				map[string]any{"OutputArtifacts": []any{map[string]any{"Name": "Code"}}})}, "OnFailure": map[string]any{"Result": "RETRY", "RetryConfiguration": map[string]any{"RetryMode": "ALL_ACTIONS"}}},
			map[string]any{"Name": "Review", "Actions": []any{action("Look", "Approval", "Manual", map[string]any{"CustomData": "Look"}, map[string]any{"TimeoutInMinutes": "60"})}},
		}}
	for i := 0; i < len(change); i += 2 {
		properties[change[i].(string)] = change[i+1]
	}
	return properties
}

func TestAPipelineFollowsItsStack(t *testing.T) {
	c := newPipelineCloud(t)
	step := func(name string, got customResponse, physical, version, calls string, names ...string) {
		t.Helper()
		if got.Status != "SUCCESS" || got.PhysicalResourceId != physical || version != "" && (got.Data["Version"] != version || got.Data["Arn"] != "arn:aws:codepipeline:us-east-1:000000000000:"+physical) || strings.Join(c.calls, " ") != calls {
			t.Errorf("%s: %+v, calls %v", name, got, c.calls)
		}
		if now := c.names(t); !slices.Equal(now, names) {
			t.Errorf("%s: pipelines %v", name, now)
		}
	}
	tags := func(list ...string) (tags []any) {
		for i := 0; i < len(list); i += 2 {
			tags = append(tags, map[string]string{"Key": list[i], "Value": list[i+1]})
		}
		return tags
	}
	first := flow("Name", "tide", "Tags", tags("team", "a", "old", "1"))
	step("create", c.ask(t, "Create", "CREATE_IN_PROGRESS", "", first, nil), "tide", "1", "CreatePipeline", "tide")
	stored := c.read(t, "GetPipeline", `{"name":"tide"}`)
	stages, _ := object(stored["pipeline"])["stages"].([]any)
	source, review := object(object(stages[0])["actions"].([]any)[0]), object(object(stages[1])["actions"].([]any)[0])
	if source["runOrder"] != 1.0 || review["timeoutInMinutes"] != 60.0 || object(source["configuration"])["FullRepositoryId"] != "tide/pool" || fmt.Sprint(object(stages[0])["onFailure"]) != "map[result:RETRY retryConfiguration:map[retryMode:ALL_ACTIONS]]" {
		t.Errorf("%v", stored)
	}
	listTags := func() string {
		return fmt.Sprint(c.read(t, "ListTagsForResource", `{"resourceArn":"arn:aws:codepipeline:us-east-1:000000000000:tide"}`)["tags"])
	}
	for _, want := range []string{"map[key:aws:cloudformation:logical-id value:Flow]", "map[key:aws:cloudformation:stack-id value:" + testStack + "]", "map[key:aws:cloudformation:stack-name value:s]", "map[key:team value:a]"} {
		if !strings.Contains(listTags(), want) {
			t.Errorf("no %s in %s", want, listTags())
		}
	}
	step("the same request again", c.ask(t, "Create", "CREATE_IN_PROGRESS", "", first, nil), "tide", "1", "", "tide")
	second := flow("Name", "tide", "ExecutionMode", "QUEUED", "RestartExecutionOnUpdate", "false", "Tags", tags("team", "b", "new", "1"))
	step("change", c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", second, first), "tide", "2", "UpdatePipeline TagResource UntagResource", "tide")
	if got := listTags(); !strings.Contains(got, "team value:b") || !strings.Contains(got, "key:new") || strings.Contains(got, "key:old") || !strings.Contains(got, "stack-id") {
		t.Error(got)
	}
	step("no change", c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", second, second), "tide", "2", "", "tide")

	// Another name is another pipeline. Going back leaves the first one alone.
	unnamed := flow()
	got := c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", unnamed, second)
	made := got.PhysicalResourceId
	if !strings.HasPrefix(made, "s-Flow-") || len(made) != len("s-Flow-")+12 {
		t.Fatalf("%+v", got)
	}
	step("replace", got, made, "1", "CreatePipeline", made, "tide")
	step("go back", c.ask(t, "Update", "UPDATE_ROLLBACK_IN_PROGRESS", made, second, unnamed), "tide", "2", "", made, "tide")
	step("undo the new one", c.ask(t, "Delete", "UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS", "s-Flow-1", unnamed, nil), "s-Flow-1", "", "DeletePipeline", "tide")

	step("replace again", c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", unnamed, second), made, "1", "CreatePipeline", made, "tide")
	step("go on without a name", c.ask(t, "Update", "UPDATE_IN_PROGRESS", made, flow("ExecutionMode", "QUEUED"), unnamed), made, "2", "UpdatePipeline", made, "tide")
	third := flow("Name", "wind")
	step("name it", c.ask(t, "Update", "UPDATE_IN_PROGRESS", made, third, unnamed), "wind", "1", "CreatePipeline", made, "tide", "wind")
	step("delete the replaced one", c.ask(t, "Delete", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "tide", second, nil), "tide", "", "DeletePipeline", made, "wind")
	step("delete it again", c.ask(t, "Delete", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "tide", second, nil), "tide", "", "", made, "wind")
	step("delete", c.ask(t, "Delete", "DELETE_IN_PROGRESS", "wind", third, nil), "wind", "", "DeletePipeline", made)
}

func TestAPipelineRestartsOnceForAnUpdate(t *testing.T) {
	c := newPipelineCloud(t)
	first := flow("Name", "tide")
	c.ask(t, "Create", "CREATE_IN_PROGRESS", "", first, nil)
	starts := func() int {
		list, _ := c.read(t, "ListPipelineExecutions", `{"pipelineName":"tide"}`)["pipelineExecutionSummaries"].([]any)
		return len(list)
	}
	before := starts()
	second := flow("Name", "tide", "ExecutionMode", "QUEUED", "RestartExecutionOnUpdate", "true")
	// The first delivery changed the declaration and then ended.
	c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", flow("Name", "tide", "ExecutionMode", "QUEUED"), first)
	for range 2 {
		if got := c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", second, first); got.Status != "SUCCESS" || strings.Join(c.calls, " ") != "StartPipelineExecution" || starts() != before+1 {
			t.Errorf("%+v, calls %v, %d starts", got, c.calls, starts()-before)
		}
	}
	if c.ask(t, "Update", "UPDATE_IN_PROGRESS", "tide", second, second); len(c.calls) != 0 {
		t.Errorf("no change: %v", c.calls)
	}
}

func TestAPipelineStaysWithinItsStack(t *testing.T) {
	c := newPipelineCloud(t)
	const theirs = `{"pipeline":{"name":"Flow","roleArn":"arn:aws:iam::000000000000:role/r","artifactStore":{"type":"S3","location":"drafts"},"stages":[{"name":"A","actions":[{"name":"a","actionTypeId":{"category":"Source","owner":"AWS","provider":"S3","version":"1"},"outputArtifacts":[{"name":"x"}]}]},{"name":"B","actions":[{"name":"b","actionTypeId":{"category":"Approval","owner":"AWS","provider":"Manual","version":"1"}}]}]}%s}`
	c.read(t, "CreatePipeline", fmt.Sprintf(theirs, ""))
	for name, test := range map[string]struct {
		kind, status, physical string
		properties             map[string]any
		want                   string // or nothing for a success without an effect
	}{
		"a name in use":              {"Create", "CREATE_IN_PROGRESS", "", flow("Name", "Flow"), "CreatePipeline failed: Name: a pipeline with this name already exists"},
		"a name in use by an update": {"Update", "UPDATE_IN_PROGRESS", "tide", flow("Name", "Flow"), "already exists"},
		"a stack at rest":            {"Create", "CREATE_COMPLETE", "", flow("Name", "tide"), "CreatePipeline failed: StackId: "},
		"a pipeline that is gone":    {"Update", "UPDATE_IN_PROGRESS", "tide", flow("Name", "tide"), "UpdatePipeline failed: Name: the pipeline does not exist"},
		"a wrong name":               {"Create", "CREATE_IN_PROGRESS", "", flow("Name", "a/b"), "invalid name"},
		"a wrong number":             {"Create", "CREATE_IN_PROGRESS", "", flow("Stages", []any{map[string]any{"RunOrder": "one"}}), "invalid properties"},
		"a wrong declaration":        {"Create", "CREATE_IN_PROGRESS", "", flow("Stages", []any{}), "CreatePipeline failed: InvalidStructureException"},
		"undo a refused creation":    {"Delete", "ROLLBACK_IN_PROGRESS", "Flow", nil, ""},
	} {
		got := c.ask(t, test.kind, test.status, test.physical, test.properties, nil)
		if test.want == "" && got.Status != "SUCCESS" || test.want != "" && (got.Status != "FAILED" || !strings.Contains(got.Reason, test.want)) {
			t.Errorf("%s: %+v", name, got)
		}
		if names := c.names(t); !slices.Equal(names, []string{"Flow"}) {
			t.Errorf("%s: pipelines %v", name, names)
		}
	}
	// Only CloudFormation sets its tags.
	if got := c.read(t, "CreatePipeline", fmt.Sprintf(strings.Replace(theirs, "Flow", "b", 1), `,"tags":[{"key":"aws:cloudformation:stack-id","value":"s"}]`)); got["__type"] != "InvalidTagsException" {
		t.Error(got)
	}
	if got := c.read(t, "UntagResource", `{"resourceArn":"arn:aws:codepipeline:us-east-1:000000000000:Flow","tagKeys":["aws:cloudformation:stack-id"]}`); got["__type"] != "InvalidTagsException" {
		t.Error(got)
	}
	c.channel.owned = nil
	if got := c.ask(t, "Create", "CREATE_IN_PROGRESS", "", flow("Name", "tide"), nil); got.Status != "FAILED" || !strings.Contains(got.Reason, "does not serve CodePipeline") {
		t.Errorf("%+v", got)
	}
}

func TestAPipelineNeedsThePermissionsOfItsStack(t *testing.T) {
	c := newPipelineCloud(t)
	c.serviceRole = stackRole
	const pipeline = "arn:aws:codepipeline:us-east-1:000000000000:tide"
	tagged := flow("Name", "tide", "Tags", []any{map[string]string{"Key": "a", "Value": "b"}})
	work := []struct {
		kind, status string
		properties   map[string]any
		needs        []string
	}{
		{"Create", "CREATE_IN_PROGRESS", tagged, []string{"codepipeline:CreatePipeline " + pipeline, "iam:PassRole arn:aws:iam::000000000000:role/flow codepipeline.amazonaws.com", "codestar-connections:PassConnection " + flowConnection + " codepipeline.amazonaws.com", "codepipeline:TagResource " + pipeline}},
		{"Update", "UPDATE_IN_PROGRESS", flow("Name", "tide", "ExecutionMode", "QUEUED"), []string{"codepipeline:UpdatePipeline " + pipeline, "iam:PassRole arn:aws:iam::000000000000:role/flow codepipeline.amazonaws.com", "codestar-connections:PassConnection " + flowConnection + " codepipeline.amazonaws.com", "codepipeline:UntagResource " + pipeline}},
		{"Delete", "DELETE_IN_PROGRESS", nil, []string{"codepipeline:DeletePipeline " + pipeline}},
	}
	for _, test := range work {
		for _, missing := range append(slices.Clone(test.needs), "") {
			asked := map[string]bool{}
			c.roles["stack"] = fakeRole{arn: stackRole, id: "AROASTACKROLE001", allowed: func(action, resource string, stated map[string]string) bool {
				need := action + " " + resource
				for key, value := range stated {
					if strings.HasSuffix(key, "passedtoservice") {
						need += " " + strings.TrimPrefix(value, "string ")
					}
				}
				asked[need] = true
				return need != missing
			}}
			physical := "tide"
			if test.kind == "Create" {
				physical = ""
			}
			got := c.ask(t, test.kind, test.status, physical, test.properties, nil)
			if missing != "" && (got.Status != "FAILED" || !asked[missing] || len(c.calls) != 0) || missing == "" && got.Status != "SUCCESS" {
				t.Errorf("%s without %q: %+v, asked %v, calls %v", test.kind, missing, got, asked, c.calls)
			}
		}
	}
}

func TestCodePipelineResources(t *testing.T) {
	const prefix = "arn:aws:codepipeline:us-east-1:000000000000:"
	for _, test := range []struct{ operation, body, want string }{
		{"ListPipelines", `{}`, "*"},
		{"StartPipelineExecution", `{"name":"a"}`, prefix + "a"},
		{"GetPipelineExecution", `{"pipelineName":"a.b@c-d_e","pipelineExecutionId":"1"}`, prefix + "a.b@c-d_e"},
		{"ListActionExecutions", `{"pipelineName":"a"}`, prefix + "a"},
		{"StopPipelineExecution", `{"pipelineName":"a"}`, prefix + "a"},
		{"PutApprovalResult", `{"pipelineName":"a","stageName":"b","actionName":"c"}`, prefix + "a/b/c"},
		{"ListTagsForResource", `{"resourceArn":"` + prefix + `a"}`, prefix + "a"},
		{"ListTagsForResource", `{"resourceArn":"arn:aws:codepipeline:us-west-2:000000000000:a"}`, ""},
		{"PutApprovalResult", `{"pipelineName":"a","stageName":"b/*"}`, ""},
		{"GetPipeline", `{"name":"*"}`, ""},
		{"GetPipeline", `{}`, ""},
		{"CreatePipeline", `{"pipeline":{"name":"a"}}`, ""},
	} {
		input, ok := roleInput([]byte(test.body))
		if got := strings.Join(codePipelineResources("us-east-1", "000000000000", test.operation, input), " "); !ok || got != test.want {
			t.Errorf("%s %s: %s", test.operation, test.body, got)
		}
	}
}
