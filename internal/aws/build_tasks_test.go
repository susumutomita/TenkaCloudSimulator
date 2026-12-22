package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	flowRole      = "arn:aws:iam::000000000000:role/team/flow"
	flowExecution = "arn:aws:states:us-east-1:000000000000:execution:flow:one"
	flowActivity  = "arn:aws:states:us-east-1:000000000000:activity:tenka-builds"
	flowBuild     = "archive:11111111-2222-3333-4444-555555555555"
	operatorARN   = "arn:aws:iam::000000000000:user/emulator"
)

// taskEmulator holds the task and the execution of one test.
type taskEmulator struct {
	*fakeEmulator
	denied  map[string]bool // CodeBuild operations that the role lacks
	task    string          // the input of the waiting task
	role    string
	pages   []string // the history of the execution, newest first
	regions []string // with an activity
	ended   bool     // the execution no longer waits
	beats   int
	broken  int // answers that the emulator loses
	sent    []map[string]string
}

// scheduled is the history of an execution that waits for a task.
func scheduled(activity, input string) string {
	return fmt.Sprintf(`{"events":[{"id":4,"previousEventId":3,"type":"ActivityStarted"},{"id":3,"previousEventId":2,"type":"ActivityScheduled","activityScheduledEventDetails":{"resource":%q,"input":%s}},{"id":2,"type":"TaskStateEntered"}]}`, activity, quotedJSON(input))
}

func quotedJSON(text string) string {
	data, _ := json.Marshal(text)
	return string(data)
}

func newTaskEmulator(t *testing.T, task string) *taskEmulator {
	f := &taskEmulator{fakeEmulator: newFakeEmulator(t), denied: map[string]bool{}, task: task, role: flowRole, pages: []string{scheduled(flowActivity, task)}}
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		var input map[string]any
		_ = json.Unmarshal(body, &input)
		refuse := func(code string) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"__type":"com.amazonaws.states#%s","message":"refused"}`, code)
		}
		switch operation {
		case "GetCallerIdentity":
			fmt.Fprintf(w, "<R><GetCallerIdentityResult><Account>000000000000</Account><Arn>%s</Arn></GetCallerIdentityResult></R>", operatorARN)
		case "CreateActivity":
			_ = json.NewEncoder(w).Encode(map[string]any{"activityArn": strings.Replace(flowActivity, "tenka-builds", input["name"].(string), 1)})
		case "DescribeActivity":
			region := strings.Split(r.Header.Get("Authorization"), "/")[2]
			if input["activityArn"] != strings.Replace(flowActivity, "us-east-1", region, 1) || !slices.Contains(f.regions, region) {
				refuse("ActivityDoesNotExist")
				return true
			}
			fmt.Fprint(w, `{}`)
		case "GetActivityTask":
			if f.task == "" || input["activityArn"] != flowActivity || input["workerName"] == nil {
				fmt.Fprint(w, `{"taskToken":null,"input":null}`)
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"taskToken": "token", "input": f.task})
			f.task = ""
		case "DescribeStateMachineForExecution":
			if input["executionArn"] != flowExecution {
				refuse("ExecutionDoesNotExist")
				return true
			}
			fmt.Fprintf(w, `{"roleArn":%q}`, f.role)
		case "GetExecutionHistory":
			page := 0
			if token, _ := input["nextToken"].(string); token != "" {
				page = len(token)
			}
			if input["executionArn"] != flowExecution || input["reverseOrder"] != true || page >= len(f.pages) {
				refuse("InvalidToken")
				return true
			}
			fmt.Fprint(w, f.pages[page])
		case "SimulatePrincipalPolicy":
			action, decision := form.Get("ActionNames.member.1"), "allowed"
			if form.Get("PolicySourceArn") != flowRole || form.Get("ResourceArns.member.1") != "arn:aws:codebuild:us-east-1:000000000000:project/archive" || f.denied[action] {
				decision = "implicitDeny"
			}
			fmt.Fprintf(w, "<SimulatePrincipalPolicyResponse><SimulatePrincipalPolicyResult><EvaluationResults><member><EvalActionName>%s</EvalActionName><EvalDecision>%s</EvalDecision></member></EvaluationResults></SimulatePrincipalPolicyResult></SimulatePrincipalPolicyResponse>", action, decision)
		case "SendTaskHeartbeat":
			if f.beats++; f.ended {
				refuse("TaskTimedOut")
			}
		case "SendTaskSuccess", "SendTaskFailure":
			if f.broken--; f.broken >= 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			answer := map[string]string{"operation": operation}
			for name, value := range input {
				answer[name], _ = value.(string)
			}
			f.sent = append(f.sent, answer)
			if f.ended {
				refuse("TaskTimedOut")
			}
		default:
			return false
		}
		return true
	}
	return f
}

func (f *taskEmulator) answered() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// taskBuilds is a CodeBuild that finishes a build after some looks at it.
type taskBuilds struct {
	mu      sync.Mutex
	looks   int
	status  string
	refusal string
	calls   []string
	inputs  []string
}

func (b *taskBuilds) serve(_ context.Context, region, role, service, target string, body []byte) (int, map[string]string, []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	operation := strings.TrimPrefix(target, "CodeBuild_20161006.")
	b.calls, b.inputs = append(b.calls, operation), append(b.inputs, string(body))
	if b.refusal != "" || region != "us-east-1" || role != flowRole || service != "codebuild" {
		return http.StatusBadRequest, nil, []byte(b.refusal)
	}
	build := `{"id":"` + flowBuild + `","arn":"arn","startTime":1700000000.25,"buildComplete":false,"buildStatus":"IN_PROGRESS"}`
	if operation == "StartBuild" {
		return http.StatusOK, nil, []byte(`{"build":` + build + `}`)
	}
	if b.looks--; b.looks < 0 {
		build = `{"id":"` + flowBuild + `","arn":"arn","projectName":"archive","startTime":1700000000.25,"endTime":1700000009,"buildComplete":true,"buildStatus":"` + b.status +
			`","phases":[{"phaseType":"BUILD","startTime":1700000001.5}],"exportedEnvironmentVariables":[{"name":"startTime","value":"early"}]}`
	}
	return http.StatusOK, nil, []byte(`{"builds":[` + build + `]}`)
}

func (b *taskBuilds) called() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

const finishedBuild = `{"Build":{"Arn":"arn","BuildComplete":true,"BuildStatus":"%s","EndTime":1700000009000,"ExportedEnvironmentVariables":[{"Name":"startTime","Value":"early"}],` +
	`"Id":"` + flowBuild + `","Phases":[{"PhaseType":"BUILD","StartTime":1700000001500}],"ProjectName":"archive","StartTime":1700000000250}}`

// bridgeTo starts a bridge that works for the activity of f.
func bridgeTo(t *testing.T, f *taskEmulator, builds functionServer, alive time.Duration) *buildBridge {
	t.Helper()
	b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: f.server.Client().Transport.(*http.Transport).Clone()}, builds)
	b.poll, b.alive = 2*time.Millisecond, alive
	t.Cleanup(b.close)
	for range 2 {
		if activity, err := b.open(t.Context(), "us-east-1"); err != nil || activity != flowActivity {
			t.Fatal(activity, err)
		}
	}
	if f.called("CreateActivity") != 1 {
		t.Error("the bridge does not keep its activity")
	}
	return b
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never happened:", what)
		}
	}
}

func buildTask(wait bool, input string) string {
	data, _ := json.Marshal(provision.BuildRequest{Execution: flowExecution, Wait: wait, Input: json.RawMessage(input)})
	return string(data)
}

func TestATaskReceivesTheEndOfItsBuild(t *testing.T) {
	const parameters = `{"ProjectName":"archive","EnvironmentVariablesOverride":[{"Name":"NOTE","Type":"PLAINTEXT","Value":"Keep This"}]}`
	const input = `{"environmentVariablesOverride":[{"name":"NOTE","type":"PLAINTEXT","value":"Keep This"}],"projectName":"archive"}`
	for name, tc := range map[string]struct {
		wait          bool
		parameters    string
		status        string
		calls         []string
		output, cause string
	}{
		"a success":           {true, parameters, "SUCCEEDED", []string{"StartBuild", "BatchGetBuilds", "BatchGetBuilds"}, fmt.Sprintf(finishedBuild, "SUCCEEDED"), ""},
		"a failure":           {true, parameters, "FAILED", []string{"StartBuild", "BatchGetBuilds", "BatchGetBuilds"}, "", fmt.Sprintf(finishedBuild, "FAILED")},
		"a stopped build":     {true, parameters, "STOPPED", []string{"StartBuild", "BatchGetBuilds", "BatchGetBuilds"}, "", fmt.Sprintf(finishedBuild, "STOPPED")},
		"a task that goes on": {false, strings.Replace(parameters, `"archive"`, `"arn:aws:codebuild:us-east-1:000000000000:project/archive"`, 1), "", []string{"StartBuild"}, `{"Build":{"Arn":"arn","BuildComplete":false,"BuildStatus":"IN_PROGRESS","Id":"` + flowBuild + `","StartTime":1700000000250}}`, ""},
	} {
		f := newTaskEmulator(t, buildTask(tc.wait, tc.parameters))
		f.broken = 1 // the first answer is lost
		builds := &taskBuilds{looks: 1, status: tc.status}
		b := bridgeTo(t, f, builds, time.Hour)
		eventually(t, name, func() bool { return len(f.answered()) == 1 })
		want := map[string]string{"operation": "SendTaskSuccess", "taskToken": "token", "output": tc.output}
		if tc.cause != "" {
			want = map[string]string{"operation": "SendTaskFailure", "taskToken": "token", "error": "States.TaskFailed", "cause": tc.cause}
		}
		if got := f.answered(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: %v", name, got)
		}
		if got := builds.called(); !reflect.DeepEqual(got, tc.calls) || builds.inputs[0] != input {
			t.Errorf("%s: %v %v", name, got, builds.inputs)
		}
		if tc.wait && builds.inputs[1] != `{"ids":["`+flowBuild+`"]}` {
			t.Errorf("%s: %v", name, builds.inputs)
		}
		b.close()
	}
}

func TestATaskWithoutTheRightToBuildFails(t *testing.T) {
	const input = `{"ProjectName":"archive"}`
	task := buildTask(true, input)
	event := func(kind string) string {
		return strings.Replace(scheduled(flowActivity, task), `{"events":[`, `{"events":[{"id":5,"previousEventId":4,"type":"`+kind+`"},`, 1)
	}
	for name, tc := range map[string]struct {
		task, denied, role string
		pages              []string
		code, cause        string
	}{
		"no permission":         {task: task, denied: "codebuild:StartBuild", code: "CodeBuild.AccessDeniedException", cause: "The role " + flowRole + " is not authorized to perform: codebuild:StartBuild on resource: arn:aws:codebuild:us-east-1:000000000000:project/archive"},
		"another execution":     {task: strings.Replace(task, ":one", ":two", 1), cause: "cannot read the role"},
		"no role":               {task: task, role: "flow", cause: "cannot read the role"},
		"an input of its own":   {task: task, pages: []string{scheduled(flowActivity, buildTask(true, `{"ProjectName":"other"}`))}, cause: "does not wait for this task"},
		"another activity":      {task: task, pages: []string{scheduled(flowActivity+"2", task)}, cause: "does not wait for this task"},
		"a task that succeeded": {task: task, pages: []string{event("ActivitySucceeded")}, cause: "does not wait for this task"},
		"a task that failed":    {task: task, pages: []string{event("ActivityFailed")}, cause: "does not wait for this task"},
		"a task that timed out": {task: task, pages: []string{event("ActivityTimedOut")}, cause: "does not wait for this task"},
		"an aborted branch":     {task: task, pages: []string{event("TaskStateAborted")}, cause: "does not wait for this task"},
		"a finished execution":  {task: task, pages: []string{event("ExecutionSucceeded")}, cause: "has ended"},
		"a failed execution":    {task: task, pages: []string{event("ExecutionFailed")}, cause: "has ended"},
		"a late execution":      {task: task, pages: []string{event("ExecutionTimedOut")}, cause: "has ended"},
		"a stopped execution":   {task: task, pages: []string{event("ExecutionAborted")}, cause: "has ended"},
		"no history":            {task: task, pages: []string{`{"nextToken":"xxxx","events":[]}`}, cause: "cannot read the history"},
		"no project":            {task: buildTask(true, `{}`), cause: "needs the name"},
		"a project elsewhere":   {task: buildTask(true, `{"ProjectName":"arn:aws:codebuild:us-east-1:111111111111:project/archive"}`), cause: "needs the name"},
		"another Region":        {task: buildTask(true, `{"ProjectName":"arn:aws:codebuild:eu-west-1:000000000000:project/archive"}`), cause: "needs the name"},
		"a list of parameters":  {task: buildTask(true, `[]`), cause: "not an object"},
		"no parameters":         {task: `{"Execution":"` + flowExecution + `"}`, cause: "has no parameters"},
		"text":                  {task: `text`, cause: "has no parameters"},
	} {
		f := newTaskEmulator(t, tc.task)
		f.denied[tc.denied] = true
		if tc.pages != nil {
			f.pages = tc.pages
		}
		if tc.role != "" {
			f.role = tc.role
		}
		if tc.code == "" {
			tc.code = taskFailed
		}
		builds := &taskBuilds{}
		b := bridgeTo(t, f, builds, time.Hour)
		eventually(t, name, func() bool { return len(f.answered()) == 1 })
		got := f.answered()
		if got[0]["operation"] != "SendTaskFailure" || got[0]["error"] != tc.code || !strings.Contains(got[0]["cause"], tc.cause) || len(builds.called()) != 0 {
			t.Errorf("%s: %v %v", name, got, builds.called())
		}
		b.close()
	}
}

func TestACopiedTaskStartsNoSecondBuild(t *testing.T) {
	task := buildTask(true, `{"ProjectName":"archive"}`)
	f := newTaskEmulator(t, task)
	builds := &taskBuilds{looks: 1 << 30}
	b := bridgeTo(t, f, builds, time.Hour)
	started := func() (count int) {
		for _, call := range builds.called() {
			if call == "StartBuild" {
				count++
			}
		}
		return count
	}
	eventually(t, "the first build", func() bool { return started() == 1 })
	f.mu.Lock()
	f.task = task // from another state machine
	f.mu.Unlock()
	eventually(t, "the answer to the copy", func() bool { return len(f.answered()) == 1 })
	if got := f.answered()[0]; !strings.Contains(got["cause"], "does not wait for this task") || started() != 1 {
		t.Error(got, started())
	}
	// Another iteration of a Map state with the same input is a task of its own.
	f.mu.Lock()
	f.pages[0] = strings.Replace(f.pages[0], `{"events":[`, `{"events":[{"id":9,"previousEventId":2,"type":"ActivityScheduled","activityScheduledEventDetails":{"resource":"`+flowActivity+`","input":`+quotedJSON(task)+`}},`, 1)
	f.task = task
	f.mu.Unlock()
	eventually(t, "the second build", func() bool { return started() == 2 })
	b.close()
}

func TestATaskIsFoundInALongHistory(t *testing.T) {
	f := newTaskEmulator(t, buildTask(false, `{"ProjectName":"archive"}`))
	// A Map state ran the same task before. That one has ended.
	f.pages = []string{`{"nextToken":"x","events":[{"id":9,"previousEventId":8,"type":"ActivitySucceeded"},{"id":7,"previousEventId":6,"type":"ActivityStarted"}]}`,
		`{"events":[{"id":8,"previousEventId":3,"type":"ActivityStarted"},` + strings.TrimPrefix(strings.ReplaceAll(f.pages[0], `"id":3`, `"id":6`), `{"events":[{"id":4,"previousEventId":3,"type":"ActivityStarted"},`)}
	builds := &taskBuilds{}
	bridgeTo(t, f, builds, time.Hour)
	eventually(t, "the answer", func() bool { return len(f.answered()) == 1 })
	if got := f.answered()[0]; got["operation"] != "SendTaskSuccess" {
		t.Error(got)
	}
}

func TestATaskReceivesTheErrorOfCodeBuild(t *testing.T) {
	for refusal, code := range map[string]string{
		`{"__type":"com.amazonaws.codebuild#ResourceNotFoundException","message":"none"}`: "CodeBuild.ResourceNotFoundException",
		`{"__type":"AccountLimitExceededException","message":"none"}`:                     "CodeBuild.AccountLimitExceededException",
		`{"message":"none"}`: "CodeBuild.CodeBuildException",
	} {
		f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
		b := bridgeTo(t, f, &taskBuilds{refusal: refusal}, time.Hour)
		eventually(t, code, func() bool { return len(f.answered()) == 1 })
		if got := f.answered()[0]; got["error"] != code || got["cause"] != "none" {
			t.Errorf("%s: %v", refusal, got)
		}
		b.close()
	}
}

func TestABuildEndsWithItsExecution(t *testing.T) {
	for name, tc := range map[string]struct {
		denied string
		stops  bool
	}{"the role may stop it": {"", true}, "the role may not": {"codebuild:StopBuild", false}} {
		f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
		f.denied[tc.denied] = true
		builds := &taskBuilds{looks: 1 << 30}
		b := bridgeTo(t, f, builds, 5*time.Millisecond)
		eventually(t, "heartbeats", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.beats > 2 })
		f.mu.Lock()
		if f.ended = true; slices.Contains(builds.called(), "StopBuild") {
			t.Errorf("%s: %v", name, builds.called())
		}
		f.mu.Unlock()
		eventually(t, "the end", func() bool { return len(f.answered()) == 1 && len(b.tasks) == 1 })
		if got := slices.Contains(builds.called(), "StopBuild"); got != tc.stops {
			t.Errorf("%s: stopped %v", name, got)
		}
		if len(f.answered()) != 1 {
			t.Errorf("%s: an execution that ended gets %d answers", name, len(f.answered()))
		}
		b.close()
	}
}

func TestAWaitingTaskIsNotAskedForTooOften(t *testing.T) {
	f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
	builds := &taskBuilds{looks: 1 << 30}
	b := bridgeTo(t, f, builds, 100*time.Millisecond)
	eventually(t, "looks at the build", func() bool { return len(builds.called()) > 60 })
	b.close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beats == 0 || f.beats > len(builds.called())/10 {
		t.Error(f.beats, len(builds.called()))
	}
}

func TestAStoppedSimulatorLeavesTheTaskToItsHeartbeat(t *testing.T) {
	f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
	builds := &taskBuilds{looks: 1 << 30}
	b := bridgeTo(t, f, builds, time.Hour)
	eventually(t, "the build runs", func() bool { return len(builds.called()) > 2 })
	b.close()
	if len(f.answered()) != 0 {
		t.Error("a build that nobody watches got an answer", f.answered())
	}
}

func TestTheBridgeResumesWhereAnActivityExists(t *testing.T) {
	f := newTaskEmulator(t, buildTask(false, `{"ProjectName":"archive"}`))
	f.regions = []string{"us-east-1"}
	b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "k", secret: "s", transport: f.server.Client().Transport.(*http.Transport).Clone()}, &taskBuilds{})
	t.Cleanup(b.close)
	b.resume()
	eventually(t, "the task of an earlier stack", func() bool { return len(f.answered()) == 1 })
	if len(b.activities) != 1 || f.called("DescribeActivity") != len(Regions) || f.called("GetCallerIdentity") != 1 {
		t.Error(b.activities, f.called("DescribeActivity"), f.called("GetCallerIdentity"))
	}
}

func TestTheBridgeWaitsForTheEmulator(t *testing.T) {
	f := newTaskEmulator(t, "")
	f.regions = []string{"us-east-1"}
	shared, down := f.more, 2
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "DescribeActivity" {
			if down--; down >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
		}
		return shared(w, r, operation, form, body)
	}
	b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "k", secret: "s", transport: f.server.Client().Transport.(*http.Transport).Clone()}, &taskBuilds{})
	t.Cleanup(b.close)
	b.resume()
	if len(b.activities) != 1 || f.called("DescribeActivity") != len(Regions)+2 {
		t.Error(b.activities, f.called("DescribeActivity"))
	}
}

func TestALongCauseKeepsTheEndOfTheBuild(t *testing.T) {
	build := map[string]any{"id": "i", "arn": "a", "projectName": "p", "buildStatus": "FAILED", "buildComplete": true, "logs": strings.Repeat("x", taskCauseLimit)}
	if got := buildCause(build); got != `{"Build":{"Arn":"a","BuildComplete":true,"BuildStatus":"FAILED","Id":"i","ProjectName":"p"}}` {
		t.Error(got)
	}
	delete(build, "logs")
	build["note"] = "kept"
	if got := buildCause(build); !strings.Contains(got, "kept") {
		t.Error(got)
	}
}

func TestStacksConnectTheirBuildsToTenka(t *testing.T) {
	const template = `{"Resources":{
		"Role":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}]}}},
		"Flow":{"Type":"AWS::StepFunctions::StateMachine","Properties":{"RoleArn":{"Fn::GetAtt":["Role","Arn"]},"Definition":{"StartAt":"B","States":{"B":{"Type":"Task","End":true,"Resource":"arn:aws:states:::codebuild:startBuild.sync","Parameters":{"ProjectName":"archive"}}}}}}}}`
	f := newTaskEmulator(t, "")
	routes := provisioningRoutes(t, f.fakeEmulator)
	if w := operatorCall(t, routes, createStack(template)); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "tenka serves codebuild") {
		t.Error("a build task without a builder:", w.Code, w.Body)
	}
	routes.external["codebuild"] = false
	routes.ServeBuilds(http.NotFoundHandler(), "secret")
	for range 2 {
		if w := operatorCall(t, routes, createStack(template)); w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body)
		}
	}
	role, flow := object(object(f.sentTemplate()["Role"])["Properties"]), object(object(f.sentTemplate()["Flow"])["Properties"])
	statements, _ := object(role["AssumeRolePolicyDocument"])["Statement"].([]any)
	task := object(object(object(flow["Definition"])["States"])["B"])
	if len(statements) != 2 || object(object(statements[1])["Principal"])["AWS"] != operatorARN || task["Resource"] != flowActivity {
		t.Error(role, task)
	}
	if f.called("CreateActivity") != 1 || f.called("GetCallerIdentity") != 1 {
		t.Error("the activity or the identity was not kept")
	}
}

func (f *taskEmulator) sentTemplate() map[string]any { return f.fakeEmulator.sent() }

func TestOnlyTenkasCodeBuildServesStateMachines(t *testing.T) {
	for name, tc := range map[string]struct {
		external map[string]bool
		types    []string
		want     bool
	}{
		"tenka":           {map[string]bool{"cloudformation": true, "codebuild": false}, []string{"AWS::IAM::Role"}, true},
		"the emulator":    {map[string]bool{"cloudformation": true, "codebuild": true}, []string{"AWS::IAM::Role"}, false},
		"no assignment":   {map[string]bool{"cloudformation": true}, []string{"AWS::IAM::Role"}, false},
		"no provisioning": {map[string]bool{"cloudformation": true, "codebuild": false}, nil, false},
	} {
		routes := &ServiceRoutes{external: tc.external, emulator: &localEmulator{transport: &http.Transport{}}}
		if err := routes.ConfigureProvisioning(tc.types, nil); err != nil {
			t.Fatal(err)
		}
		routes.ServeBuilds(http.NotFoundHandler(), "secret")
		if got := routes.provisioner != nil && routes.provisioner.builds != nil; got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
		routes.Close()
	}
	(*ServiceRoutes)(nil).ServeBuilds(nil, "")
}

func TestTheLocalServerSignsAsTheOperator(t *testing.T) {
	const secret = "0123456789012345678901234567890123456789"
	authority := NewSTSAuthority(secret)
	routes := &ServiceRoutes{external: map[string]bool{"codebuild": false}}
	var seen *http.Request
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, _, err := authority.AuthenticateRouted(r, routes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		seen = request
		w.Header().Set("Content-Type", cognitoMedia)
		_, _ = w.Write([]byte(strings.Repeat("x", 1<<20)))
	})
	status, headers, body := localServer{handler, secret}.serve(t.Context(), "eu-west-1", "ignored", "codebuild", "CodeBuild_20161006.ListProjects", []byte(`{}`))
	if status != http.StatusOK || headers["Content-Type"] != cognitoMedia || len(body) != 1<<20 || !signedBuildOperator(seen.Context(), "eu-west-1") || seen.Header.Get("X-Amz-Target") != "CodeBuild_20161006.ListProjects" {
		t.Error(status, headers, len(body))
	}
	if status, _, body := (localServer{handler, "another"}).serve(t.Context(), "eu-west-1", "", "codebuild", "CodeBuild_20161006.ListProjects", nil); status != http.StatusForbidden {
		t.Errorf("%d %.80s", status, body)
	}
	for name, handler := range map[string]http.HandlerFunc{
		"no answer":      func(http.ResponseWriter, *http.Request) {},
		"a large answer": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, relayedBody+1)) },
	} {
		if status, _, body := (localServer{handler, secret}).serve(t.Context(), "eu-west-1", "", "codebuild", "x", nil); status != http.StatusInternalServerError || !json.Valid(body) {
			t.Errorf("%s: %d", name, status)
		}
	}
}
