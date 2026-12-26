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

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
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
	pages   []string // the history of the execution, newest first; WORKER is the last worker
	worker  string
	regions []string // with an activity
	ended   bool     // the execution no longer waits
	gone    string   // the error of a task that has ended
	repeat  int      // times that the task comes again
	beats   int
	broken  int // answers that the emulator loses
	sent    []map[string]string
}

// started is the history of an execution whose task a worker has received.
func started(worker string) string {
	return `{"events":[{"id":4,"previousEventId":3,"type":"ActivityStarted","activityStartedEventDetails":{"workerName":"` + worker + `"}},{"id":3,"previousEventId":2,"type":"ActivityScheduled"},{"id":2,"type":"TaskStateEntered"}]}`
}

func newTaskEmulator(t *testing.T, task string) *taskEmulator {
	f := &taskEmulator{fakeEmulator: newFakeEmulator(t), denied: map[string]bool{}, task: task, role: flowRole, gone: "TaskTimedOut", pages: []string{started("WORKER")}}
	f.roles["flow"] = fakeRole{arn: flowRole, id: "AROAFLOW00000001", allowed: func(action, resource string, _ map[string]string) bool {
		return resource == "arn:aws:codebuild:us-east-1:000000000000:project/archive" && !f.denied[action]
	}}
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
			if f.task == "" || input["activityArn"] != flowActivity {
				fmt.Fprint(w, `{"taskToken":null,"input":null}`)
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"taskToken": "token", "input": f.task})
			if f.worker = input["workerName"].(string); f.repeat == 0 {
				f.task = ""
			}
			f.repeat--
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
			fmt.Fprint(w, strings.ReplaceAll(f.pages[page], "WORKER", f.worker))
		case "SendTaskHeartbeat":
			if f.beats++; f.ended {
				refuse(f.gone)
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
				refuse(f.gone)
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
	until   time.Time // when the last call must have ended
}

func (b *taskBuilds) serve(ctx context.Context, region, role, service, target string, body []byte) (int, map[string]string, []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	operation := strings.TrimPrefix(target, "CodeBuild_20161006.")
	b.calls, b.inputs = append(b.calls, operation), append(b.inputs, string(body))
	b.until, _ = ctx.Deadline()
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

func TestATaskWaitsForTheLongestBuild(t *testing.T) {
	f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
	builds := &taskBuilds{status: "SUCCEEDED"}
	bridgeTo(t, f, builds, time.Hour)
	eventually(t, "the answer", func() bool { return len(f.answered()) == 1 })
	// A project can set timeoutInMinutes to 2160.
	builds.mu.Lock()
	defer builds.mu.Unlock()
	if left := time.Until(builds.until); left <= 36*time.Hour {
		t.Errorf("the task waits %v for its build", left)
	}
}

func TestATaskWithoutTheRightToBuildFails(t *testing.T) {
	const input = `{"ProjectName":"archive"}`
	task := buildTask(true, input)
	for name, tc := range map[string]struct {
		task, denied, role string
		keys, pages        []string
		code, cause        string
	}{
		"a condition":          {task: task, keys: []string{"aws:SourceIp"}, code: "CodeBuild.AccessDeniedException", cause: "TenkaCloud Simulator refuses this request: the policies of " + flowRole + " depend on aws:SourceIp, which TenkaCloud Simulator cannot determine"},
		"no permission":        {task: task, denied: "codebuild:StartBuild", code: "CodeBuild.AccessDeniedException", cause: "The role " + flowRole + " is not authorized to perform: codebuild:StartBuild on resource: arn:aws:codebuild:us-east-1:000000000000:project/archive"},
		"another execution":    {task: strings.Replace(task, ":one", ":two", 1), cause: "cannot read the role"},
		"no role":              {task: task, role: "flow", cause: "cannot read the role"},
		"a task of another":    {task: task, pages: []string{started("tenka-builds-another")}, cause: "does not belong to the execution"},
		"a task nobody took":   {task: task, pages: []string{`{"events":[{"id":3,"type":"ActivityScheduled"}]}`}, cause: "does not belong to the execution"},
		"no history":           {task: task, pages: []string{`{"nextToken":"xxxx","events":[]}`}, cause: "cannot read the history"},
		"no project":           {task: buildTask(true, `{}`), cause: "needs the name"},
		"a project elsewhere":  {task: buildTask(true, `{"ProjectName":"arn:aws:codebuild:us-east-1:111111111111:project/archive"}`), cause: "needs the name"},
		"another Region":       {task: buildTask(true, `{"ProjectName":"arn:aws:codebuild:eu-west-1:000000000000:project/archive"}`), cause: "needs the name"},
		"a list of parameters": {task: buildTask(true, `[]`), cause: "not an object"},
		"no parameters":        {task: `{"Execution":"` + flowExecution + `"}`, cause: "has no parameters"},
		"text":                 {task: `text`, cause: "has no parameters"},
	} {
		f := newTaskEmulator(t, tc.task)
		f.denied[tc.denied] = true
		role := f.roles["flow"]
		role.keys = tc.keys
		f.roles["flow"] = role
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

func TestEachPollHasItsOwnWorkerName(t *testing.T) {
	f := newTaskEmulator(t, "")
	names := map[string]int{}
	shared := f.more
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "GetActivityTask" {
			var input struct{ WorkerName string }
			_ = json.Unmarshal(body, &input)
			names[input.WorkerName]++
		}
		return shared(w, r, operation, form, body)
	}
	bridgeTo(t, f, &taskBuilds{}, time.Hour)
	eventually(t, "some polls", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(names) > 5 })
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, count := range names {
		if count != 1 || !strings.HasPrefix(name, "tenka-builds-") || len(name) < 30 || len(name) > 80 {
			t.Error(name, count)
		}
	}
}

func TestATaskIsFoundInALongHistory(t *testing.T) {
	f := newTaskEmulator(t, buildTask(false, `{"ProjectName":"archive"}`))
	f.pages = []string{`{"nextToken":"x","events":[{"id":9,"type":"ActivityStarted","activityStartedEventDetails":{"workerName":"tenka-builds-another"}}]}`, f.pages[0]}
	bridgeTo(t, f, &taskBuilds{}, time.Hour)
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
		denied, gone string
		stops        bool
	}{
		"the role may stop it": {"", "TaskTimedOut", true}, "the role may not": {"codebuild:StopBuild", "TaskTimedOut", false},
		"no such task": {"", "TaskDoesNotExist", true}, "a token of an earlier emulator": {"", "InvalidToken", true},
	} {
		f := newTaskEmulator(t, buildTask(true, `{"ProjectName":"archive"}`))
		f.denied[tc.denied], f.gone = true, tc.gone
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

func TestAnEndedTaskMakesRoomForAnother(t *testing.T) {
	f := newTaskEmulator(t, buildTask(true, `{}`))
	f.repeat = buildTasks
	bridgeTo(t, f, &taskBuilds{}, time.Hour)
	eventually(t, "more tasks than can run at a time", func() bool { return len(f.answered()) == buildTasks+1 })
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
	routes.ServeOwned(http.NotFoundHandler(), "secret")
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
		routes.ServeOwned(http.NotFoundHandler(), "secret")
		if got := routes.provisioner != nil && routes.provisioner.builds != nil; got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
		routes.Close()
	}
	(*ServiceRoutes)(nil).ServeOwned(nil, "")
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
	status, headers, body := localServer{handler, secret}.serve(catalog.WithRoleSession(t.Context(), "nightly"), "eu-west-1", "ignored", "codebuild", "CodeBuild_20161006.ListProjects", []byte(`{}`))
	if status != http.StatusOK || headers["Content-Type"] != cognitoMedia || len(body) != 1<<20 || !signedBuildOperator(seen.Context(), "eu-west-1") || seen.Header.Get("X-Amz-Target") != "CodeBuild_20161006.ListProjects" {
		t.Error(status, headers, len(body))
	}
	if got := catalog.RoleSession(seen.Context()); got != "nightly" {
		t.Errorf("the request lost its role session: %q", got)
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
