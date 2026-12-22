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
	flowRole   = "arn:aws:iam::000000000000:role/team/flow"
	flowRoleID = "AROAFLOW0001"
	flowBuild  = "archive:11111111-2222-3333-4444-555555555555"
)

// taskEmulator holds the queue, the role and the task tokens of one test.
type taskEmulator struct {
	*fakeEmulator
	denied  map[string]bool // CodeBuild operations that the role lacks
	message map[string]any
	ended   bool // the execution no longer waits
	beats   int
	broken  int // answers that the emulator loses
	sent    []map[string]string
}

func newTaskEmulator(t *testing.T, sender, count string, task provision.BuildRequest) *taskEmulator {
	body, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	f := &taskEmulator{fakeEmulator: newFakeEmulator(t), denied: map[string]bool{}}
	f.message = map[string]any{"Body": string(body), "ReceiptHandle": "receipt", "Attributes": map[string]string{"SenderId": sender, "ApproximateReceiveCount": count}}
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		var input map[string]string
		_ = json.Unmarshal(body, &input)
		switch operation {
		case "ReceiveMessage":
			if f.message == nil {
				return false
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Messages": []any{f.message}})
			f.message = nil
		case "GetQueueAttributes":
			fmt.Fprint(w, `{"Attributes":{"QueueArn":"arn:aws:sqs:us-east-1:000000000000:tenka-builds"}}`)
		case "GetRole":
			if form.Get("RoleName") != "flow" {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			fmt.Fprintf(w, "<R><GetRoleResult><Role><RoleId>%s</RoleId><Arn>%s</Arn></Role></GetRoleResult></R>", flowRoleID, flowRole)
		case "SimulatePrincipalPolicy":
			action, decision := form.Get("ActionNames.member.1"), "allowed"
			if form.Get("PolicySourceArn") != flowRole || form.Get("ResourceArns.member.1") != "arn:aws:codebuild:us-east-1:000000000000:project/archive" || f.denied[action] {
				decision = "implicitDeny"
			}
			fmt.Fprintf(w, "<SimulatePrincipalPolicyResponse><SimulatePrincipalPolicyResult><EvaluationResults><member><EvalActionName>%s</EvalActionName><EvalDecision>%s</EvalDecision></member></EvaluationResults></SimulatePrincipalPolicyResult></SimulatePrincipalPolicyResponse>", action, decision)
		case "SendTaskHeartbeat":
			if f.beats++; f.ended {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"__type":"com.amazonaws.states#TaskTimedOut","message":"gone"}`)
			}
		case "SendTaskSuccess", "SendTaskFailure":
			if f.broken--; f.broken >= 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			input["operation"] = operation
			f.sent = append(f.sent, input)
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

// bridgeTo starts a bridge that serves the queue of f.
func bridgeTo(t *testing.T, f *taskEmulator, builds functionServer) *buildBridge {
	t.Helper()
	b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: f.server.Client().Transport.(*http.Transport).Clone()}, builds)
	b.poll, b.alive = 2*time.Millisecond, time.Hour
	t.Cleanup(b.close)
	queue, err := b.open(t.Context(), "us-east-1")
	if err != nil || queue != (provision.BuildQueue{URL: "queue", ARN: "arn:aws:sqs:us-east-1:000000000000:tenka-builds"}) {
		t.Fatal(queue, err)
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

func buildTask(wait bool, input string) provision.BuildRequest {
	return provision.BuildRequest{TaskToken: "token", Role: flowRole, Wait: wait, Input: json.RawMessage(input)}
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
		f := newTaskEmulator(t, flowRoleID+":session", "1", buildTask(tc.wait, tc.parameters))
		f.broken = 1 // the first answer is lost
		builds := &taskBuilds{looks: 1, status: tc.status}
		b := bridgeTo(t, f, builds)
		eventually(t, name, func() bool { return f.called("DeleteMessage") == 1 })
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
	other := buildTask(true, input)
	other.Role = "arn:aws:iam::000000000000:role/other"
	unnamed := buildTask(true, input)
	unnamed.Role = "flow"
	for name, tc := range map[string]struct {
		sender, count string
		task          provision.BuildRequest
		denied        string
		code, cause   string
	}{
		"no permission":        {flowRoleID + ":s", "1", buildTask(true, input), "codebuild:StartBuild", "CodeBuild.AccessDeniedException", "not authorized to perform: codebuild:StartBuild on resource: arn:aws:codebuild:us-east-1:000000000000:project/archive"},
		"another sender":       {"AROAOTHER0001:s", "1", buildTask(true, input), "", taskFailed, "does not come from the role"},
		"no sender":            {"", "1", buildTask(true, input), "", taskFailed, "does not come from the role"},
		"an unknown role":      {flowRoleID + ":s", "1", other, "", taskFailed, "cannot read the role"},
		"no role":              {flowRoleID + ":s", "1", unnamed, "", taskFailed, "names no role"},
		"a second delivery":    {flowRoleID + ":s", "2", buildTask(true, input), "", taskFailed, "the simulator stopped"},
		"no project":           {flowRoleID + ":s", "1", buildTask(true, `{}`), "", taskFailed, "needs the name"},
		"a project elsewhere":  {flowRoleID + ":s", "1", buildTask(true, `{"ProjectName":"arn:aws:codebuild:us-east-1:111111111111:project/archive"}`), "", taskFailed, "needs the name"},
		"another Region":       {flowRoleID + ":s", "1", buildTask(true, `{"ProjectName":"arn:aws:codebuild:eu-west-1:000000000000:project/archive"}`), "", taskFailed, "needs the name"},
		"a list of parameters": {flowRoleID + ":s", "1", buildTask(true, `[]`), "", taskFailed, "not an object"},
	} {
		f := newTaskEmulator(t, tc.sender, tc.count, tc.task)
		f.denied[tc.denied] = true
		builds := &taskBuilds{}
		b := bridgeTo(t, f, builds)
		eventually(t, name, func() bool { return f.called("DeleteMessage") == 1 })
		got := f.answered()
		if len(got) != 1 || got[0]["operation"] != "SendTaskFailure" || got[0]["error"] != tc.code || !strings.Contains(got[0]["cause"], tc.cause) || len(builds.called()) != 0 {
			t.Errorf("%s: %v %v", name, got, builds.called())
		}
		b.close()
	}
}

func TestAMessageWithoutATokenIsDropped(t *testing.T) {
	f := newTaskEmulator(t, flowRoleID+":s", "1", provision.BuildRequest{Role: flowRole, Input: json.RawMessage(`{"ProjectName":"archive"}`)})
	builds := &taskBuilds{}
	bridgeTo(t, f, builds)
	eventually(t, "the message leaves the queue", func() bool { return f.called("DeleteMessage") == 1 })
	if len(f.answered()) != 0 || len(builds.called()) != 0 {
		t.Error(f.answered(), builds.called())
	}
}

func TestATaskReceivesTheErrorOfCodeBuild(t *testing.T) {
	for refusal, code := range map[string]string{
		`{"__type":"com.amazonaws.codebuild#ResourceNotFoundException","message":"none"}`: "CodeBuild.ResourceNotFoundException",
		`{"__type":"AccountLimitExceededException","message":"none"}`:                     "CodeBuild.AccountLimitExceededException",
		`{"message":"none"}`: "CodeBuild.CodeBuildException",
	} {
		f := newTaskEmulator(t, flowRoleID+":s", "1", buildTask(true, `{"ProjectName":"archive"}`))
		b := bridgeTo(t, f, &taskBuilds{refusal: refusal})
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
		f := newTaskEmulator(t, flowRoleID+":s", "1", buildTask(true, `{"ProjectName":"archive"}`))
		f.denied[tc.denied] = true
		builds := &taskBuilds{looks: 1 << 30}
		b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "k", secret: "s", transport: f.server.Client().Transport.(*http.Transport).Clone()}, builds)
		b.poll, b.alive = time.Millisecond, 5*time.Millisecond
		if _, err := b.open(t.Context(), "us-east-1"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "heartbeats", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.beats > 2 })
		f.mu.Lock()
		if f.ended = true; slices.Contains(builds.called(), "StopBuild") || len(f.hidden) < 2 || f.hidden[0] != 120. {
			t.Errorf("%s: %v %v", name, builds.called(), f.hidden)
		}
		f.mu.Unlock()
		eventually(t, "the end", func() bool { return f.called("DeleteMessage") == 1 })
		if got := slices.Contains(builds.called(), "StopBuild"); got != tc.stops {
			t.Errorf("%s: stopped %v", name, got)
		}
		b.close()
	}
}

func TestAStoppedSimulatorLeavesTheTaskToTheNext(t *testing.T) {
	f := newTaskEmulator(t, flowRoleID+":s", "1", buildTask(true, `{"ProjectName":"archive"}`))
	builds := &taskBuilds{looks: 1 << 30}
	b := bridgeTo(t, f, builds)
	eventually(t, "the build runs", func() bool { return len(builds.called()) > 2 })
	b.close()
	if len(f.answered()) != 0 || f.called("DeleteMessage") != 0 {
		t.Error("a build that nobody watches got an answer", f.answered())
	}
}

func TestTheBridgeResumesWhereAQueueExists(t *testing.T) {
	f := newTaskEmulator(t, flowRoleID+":s", "1", buildTask(false, `{"ProjectName":"archive"}`))
	builds := &taskBuilds{}
	b := newBuildBridge(&localEmulator{host: f.server.Listener.Addr().String(), key: "k", secret: "s", transport: f.server.Client().Transport.(*http.Transport).Clone()}, builds)
	t.Cleanup(b.close)
	shared := f.more
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "ListQueues" && !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/") {
			fmt.Fprint(w, `{}`)
			return true
		}
		return shared(w, r, operation, form, body)
	}
	b.resume()
	eventually(t, "the task of an earlier stack", func() bool { return len(f.answered()) == 1 })
	if len(b.queues) != 1 || f.called("ListQueues") != len(Regions) {
		t.Error(b.queues, f.called("ListQueues"))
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
	const operator = "arn:aws:iam::000000000000:user/emulator"
	f := newTaskEmulator(t, "", "1", provision.BuildRequest{})
	f.message = nil
	shared := f.more
	f.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if operation == "GetCallerIdentity" {
			fmt.Fprintf(w, "<R><GetCallerIdentityResult><Account>000000000000</Account><Arn>%s</Arn></GetCallerIdentityResult></R>", operator)
			return true
		}
		if operation == "ListQueues" {
			fmt.Fprint(w, `{}`)
			return true
		}
		return shared(w, r, operation, form, body)
	}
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
	if len(statements) != 2 || object(object(statements[1])["Principal"])["AWS"] != operator || object(task["Parameters"])["QueueUrl"] != "queue" || role["Policies"] == nil {
		t.Error(role, task)
	}
	if f.called("CreateQueue") != 1 || f.called("GetCallerIdentity") != 1 {
		t.Error("the queue or the identity was not kept")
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
