package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	buildActivity  = "tenka-builds"
	buildTaskTime  = 9 * time.Hour // a build has at most 8 hours
	buildTaskAlive = provision.BuildHeartbeat / 3 * time.Second
	buildTasks     = 64
	taskCauseLimit = 32768 // characters that Step Functions accepts as a cause
	stepFunctions  = "AWSStepFunctions."
	taskFailed     = "States.TaskFailed"
)

// buildBridge runs the builds that state machines in the AWS Emulator start.
// provision.AdaptStateMachines turned their tasks into an activity. The bridge
// is its worker: it takes one task after another, starts a build for each and
// answers the token of the task.
type buildBridge struct {
	emulator *localEmulator
	builds   functionServer
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	tasks    chan struct{} // one place for each build that a task waits for
	poll     time.Duration // between two looks at a running build
	alive    time.Duration // between two heartbeats of a waiting task

	mu         sync.Mutex
	activities map[string]string // region to an activity with a worker
	accepted   map[string]bool   // execution and event ID of each task with a build
	builder    string
}

func newBuildBridge(emulator *localEmulator, builds functionServer) *buildBridge {
	ctx, stop := context.WithCancel(context.Background())
	return &buildBridge{emulator: emulator, builds: builds, ctx: ctx, stop: stop, tasks: make(chan struct{}, buildTasks), poll: time.Second, alive: buildTaskAlive, activities: map[string]string{}, accepted: map[string]bool{}}
}

func (b *buildBridge) close() {
	if b == nil {
		return
	}
	b.stop()
	b.workers.Wait()
}

func (b *buildBridge) states(ctx context.Context, region, operation string, input, output any) error {
	return b.emulator.jsonCall(ctx, region, "states", sqsMedia, stepFunctions+operation, input, output)
}

// identity returns the ARN that the AWS Emulator gives to this simulator.
func (b *buildBridge) identity(ctx context.Context, region string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.builder != "" {
		return b.builder, nil
	}
	data, status, err := b.emulator.query(ctx, region, "sts", url.Values{"Action": {"GetCallerIdentity"}, "Version": {routeVersions["sts"]}})
	var identity struct {
		ARN string `xml:"GetCallerIdentityResult>Arn"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &identity) != nil || !strings.HasPrefix(identity.ARN, "arn:aws:iam::") {
		return "", errors.New("cannot read the identity of this simulator in the AWS Emulator")
	}
	b.builder = identity.ARN
	return b.builder, nil
}

// open creates or finds the activity of a region and starts its worker.
func (b *buildBridge) open(ctx context.Context, region string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if activity := b.activities[region]; activity != "" {
		return activity, nil
	}
	var created struct{ ActivityArn string }
	if err := b.states(ctx, region, "CreateActivity", map[string]string{"name": buildActivity}, &created); err != nil || !strings.HasSuffix(created.ActivityArn, ":activity:"+buildActivity) {
		return "", errors.New("cannot prepare the activity for builds in the AWS Emulator")
	}
	b.activities[region] = created.ActivityArn
	b.workers.Go(func() { b.serve(region, created.ActivityArn) })
	return created.ActivityArn, nil
}

// resume serves the state machines of earlier stacks. Their regions have an
// activity. The AWS Emulator can start after this simulator.
func (b *buildBridge) resume() {
	for _, region := range Regions {
		for {
			found, err := b.used(region)
			if found {
				_, err = b.open(b.ctx, region)
			}
			if err == nil {
				break
			}
			if !b.pause(2 * time.Second) {
				return
			}
		}
	}
}

// used reports that a region has an activity for builds.
func (b *buildBridge) used(region string) (bool, error) {
	identity, err := b.identity(b.ctx, region)
	if err != nil {
		return false, err
	}
	activity := "arn:aws:states:" + region + ":" + strings.Split(identity, ":")[4] + ":activity:" + buildActivity
	err = b.states(b.ctx, region, "DescribeActivity", map[string]string{"activityArn": activity}, nil)
	if failure := (emulatorFailure{}); errors.As(err, &failure) && failure.code == "ActivityDoesNotExist" {
		return false, nil
	}
	return err == nil, err
}

// pause returns false when the simulator stops.
func (b *buildBridge) pause(d time.Duration) bool {
	select {
	case <-b.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// activityTask is one task that a worker received.
type activityTask struct{ TaskToken, Input string }

func (b *buildBridge) serve(region, activity string) {
	for {
		select {
		case <-b.ctx.Done():
			return
		case b.tasks <- struct{}{}:
		}
		var task activityTask
		// Step Functions holds the call for up to a minute until there is a task.
		call, cancel := context.WithTimeout(b.ctx, 90*time.Second)
		err := b.states(call, region, "GetActivityTask", map[string]string{"activityArn": activity, "workerName": "tenkacloud-simulator"}, &task)
		cancel()
		if err != nil || task.TaskToken == "" {
			<-b.tasks
			if err != nil {
				b.pause(time.Second)
			}
			continue
		}
		b.workers.Go(func() {
			defer func() { <-b.tasks }()
			ctx, cancel := context.WithTimeout(b.ctx, buildTaskTime)
			defer cancel()
			b.run(ctx, region, activity, task)
		})
	}
}

// taskResult is what a task's token receives.
type taskResult struct{ output, code, cause string }

// run answers one task. When the simulator stops, the task gets no answer and
// no heartbeat, so it fails and the state machine decides with Retry and Catch
// whether to build again.
func (b *buildBridge) run(ctx context.Context, region, activity string, task activityTask) {
	result, err := b.build(ctx, region, activity, task)
	if b.ctx.Err() != nil {
		return
	}
	if err != nil {
		result = taskResult{code: taskFailed, cause: "TenkaCloud Simulator: " + err.Error()}
	}
	b.answer(region, task.TaskToken, result)
}

// answer repeats the call, because a task without an answer would wait until the
// execution times out.
func (b *buildBridge) answer(region, token string, result taskResult) {
	operation, input := "SendTaskSuccess", map[string]string{"taskToken": token, "output": result.output}
	if result.code != "" {
		operation, input = "SendTaskFailure", map[string]string{"taskToken": token, "error": result.code, "cause": result.cause}
	}
	for range 60 {
		ctx, cancel := context.WithTimeout(b.ctx, 20*time.Second)
		err := b.states(ctx, region, operation, input, nil)
		cancel()
		if err == nil || taskEnded(err) || !b.pause(time.Second) {
			return
		}
	}
}

// taskEnded reports that the execution stopped, or that its task timed out.
func taskEnded(err error) bool {
	failure := emulatorFailure{}
	return errors.As(err, &failure) && slices.Contains([]string{"TaskTimedOut", "TaskDoesNotExist", "InvalidToken"}, failure.code)
}

// build starts the build of one task and waits for it if the task does.
func (b *buildBridge) build(ctx context.Context, region, activity string, task activityTask) (taskResult, error) {
	var request provision.BuildRequest
	var input any
	if json.Unmarshal([]byte(task.Input), &request) != nil || json.Unmarshal(request.Input, &input) != nil {
		return taskResult{}, errors.New("the task has no parameters")
	}
	parameters, ok := renamed(input, unicode.ToLower).(map[string]any)
	if !ok {
		return taskResult{}, errors.New("the task's parameters are not an object")
	}
	role, err := b.role(ctx, region, activity, request.Execution, task.Input)
	if err != nil {
		return taskResult{}, err
	}
	name, _ := parameters["projectName"].(string)
	project, err := buildProject(region, role, name)
	if err != nil {
		return taskResult{}, err
	}
	permitted := func(operation string) (bool, error) {
		return b.emulator.allowed(ctx, role, "codebuild:"+operation, project)
	}
	allowed, err := permitted("StartBuild")
	if err != nil {
		return taskResult{}, err
	}
	if !allowed {
		return taskResult{code: "CodeBuild.AccessDeniedException", cause: "The role " + role + " is not authorized to perform: codebuild:StartBuild on resource: " + project}, nil
	}
	parameters["projectName"] = name[strings.LastIndexByte(name, '/')+1:]
	started, refused := b.call(ctx, region, role, "StartBuild", parameters)
	if refused != nil {
		return *refused, nil
	}
	if !request.Wait {
		return taskResult{output: buildOutput(started)}, nil
	}
	id, _ := started["id"].(string)
	return b.await(ctx, region, role, task.TaskToken, id, permitted)
}

// await returns the result of a build that has ended. Until then it keeps the
// task alive, and stops the build when the execution no longer needs it.
func (b *buildBridge) await(ctx context.Context, region, role, token, id string, permitted func(string) (bool, error)) (taskResult, error) {
	beat := time.Now()
	for b.pause(b.poll) {
		build, refused := b.call(ctx, region, role, "BatchGetBuilds", map[string]any{"ids": []string{id}})
		if refused != nil {
			return *refused, nil
		}
		if done, _ := build["buildComplete"].(bool); done {
			if build["buildStatus"] == "SUCCEEDED" {
				return taskResult{output: buildOutput(build)}, nil
			}
			return taskResult{code: taskFailed, cause: buildCause(build)}, nil
		}
		if time.Since(beat) < b.alive {
			continue
		}
		beat = time.Now()
		if taskEnded(b.states(ctx, region, "SendTaskHeartbeat", map[string]string{"taskToken": token}, nil)) {
			if allowed, _ := permitted("StopBuild"); allowed {
				b.call(ctx, region, role, "StopBuild", map[string]any{"id": id})
			}
			return taskResult{}, errors.New("the execution no longer waits for the build")
		}
	}
	return taskResult{}, ctx.Err()
}

var (
	buildProjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{1,149}$`)
	buildProjectARN  = regexp.MustCompile(`^arn:aws:codebuild:([a-z0-9-]+):([0-9]{12}):project/([A-Za-z0-9][A-Za-z0-9_-]{1,149})$`)
)

// buildProject returns the ARN of a project that the task may name.
func buildProject(region, role, name string) (string, error) {
	account := strings.Split(role, ":")[4]
	if match := buildProjectARN.FindStringSubmatch(name); match != nil && match[1] == region && match[2] == account {
		return name, nil
	}
	if !buildProjectName.MatchString(name) {
		return "", errors.New("the task needs the name of a CodeBuild project in this account and Region")
	}
	return "arn:aws:codebuild:" + region + ":" + account + ":project/" + name, nil
}

// role returns the role of the execution that a task names. Any state machine
// can use the activity and write any input, so the history of the execution
// must show that it waits for a task with this input. Each task in a history
// counts once, so a copy of its input cannot repeat the build.
func (b *buildBridge) role(ctx context.Context, region, activity, execution, input string) (string, error) {
	var machine struct{ RoleArn string }
	if err := b.states(ctx, region, "DescribeStateMachineForExecution", map[string]string{"executionArn": execution}, &machine); err != nil || !emulatorRoleARN.MatchString(machine.RoleArn) {
		return "", errors.New("cannot read the role of the state machine")
	}
	ended, next := map[int64]bool{}, ""
	for {
		query := map[string]any{"executionArn": execution, "reverseOrder": true, "maxResults": 1000, "includeExecutionData": true}
		if next != "" {
			query["nextToken"] = next
		}
		var history struct {
			NextToken string
			Events    []struct {
				ID, PreviousEventID           int64
				Type                          string
				ActivityScheduledEventDetails struct{ Resource, Input string }
			}
		}
		if err := b.states(ctx, region, "GetExecutionHistory", query, &history); err != nil {
			return "", errors.New("cannot read the history of the execution")
		}
		for _, event := range history.Events {
			details := event.ActivityScheduledEventDetails
			switch event.Type {
			case "ExecutionSucceeded", "ExecutionFailed", "ExecutionTimedOut", "ExecutionAborted":
				return "", errors.New("the execution has ended")
			case "ActivitySucceeded", "ActivityFailed", "ActivityTimedOut", "TaskStateAborted":
				ended[event.PreviousEventID] = true
			case "ActivityStarted":
				ended[event.PreviousEventID] = ended[event.ID]
			case "ActivityScheduled":
				if details.Resource == activity && details.Input == input && !ended[event.ID] && b.accept(execution, event.ID) {
					return machine.RoleArn, nil
				}
			}
		}
		if next = history.NextToken; next == "" {
			return "", errors.New("the execution does not wait for this task")
		}
	}
}

// accept reports the first use of a task in the history of an execution.
func (b *buildBridge) accept(execution string, event int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := execution + "#" + strconv.FormatInt(event, 10)
	if b.accepted[key] {
		return false
	}
	b.accepted[key] = true
	return true
}

// call returns the build in the answer of one CodeBuild operation, or how the
// task fails.
func (b *buildBridge) call(ctx context.Context, region, role, operation string, input map[string]any) (map[string]any, *taskResult) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, &taskResult{code: taskFailed, cause: err.Error()}
	}
	status, _, data := b.builds.serve(ctx, region, role, "codebuild", routeTargets["codebuild"]+operation, body)
	if status != http.StatusOK {
		var failure struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &failure)
		kind := failure.Type[strings.LastIndexByte(failure.Type, '#')+1:]
		if kind == "" {
			kind = "CodeBuildException"
		}
		return nil, &taskResult{code: "CodeBuild." + kind, cause: failure.Message}
	}
	var answer struct {
		Build  map[string]any
		Builds []map[string]any
	}
	if json.Unmarshal(data, &answer) == nil && len(answer.Builds) == 1 {
		answer.Build = answer.Builds[0]
	}
	if answer.Build == nil {
		return nil, &taskResult{code: taskFailed, cause: "TenkaCloud Simulator: the build is unknown"}
	}
	return answer.Build, nil
}

// renamed changes the first letter of every field name. CodeBuild writes them
// in camel case and Step Functions in Pascal case.
func renamed(value any, change func(rune) rune) any {
	switch node := value.(type) {
	case []any:
		for i := range node {
			node[i] = renamed(node[i], change)
		}
	case map[string]any:
		result := make(map[string]any, len(node))
		for name, child := range node {
			first, size := utf8.DecodeRuneInString(name)
			result[string(change(first))+name[size:]] = renamed(child, change)
		}
		return result
	}
	return value
}

// buildOutput is a build as Step Functions returns it: {"Build":{…}}, with
// times in milliseconds.
func buildOutput(build map[string]any) string {
	var times func(value any)
	times = func(value any) {
		switch node := value.(type) {
		case []any:
			for _, item := range node {
				times(item)
			}
		case map[string]any:
			for name, child := range node {
				if seconds, ok := child.(float64); ok && (name == "startTime" || name == "endTime") {
					node[name] = int64(math.Round(seconds * 1000))
				}
				times(child)
			}
		}
	}
	times(build)
	data, _ := json.Marshal(map[string]any{"Build": renamed(build, unicode.ToUpper)})
	return string(data)
}

// buildCause is the output of a build that did not succeed. A long one keeps
// only what identifies the build and its end.
func buildCause(build map[string]any) string {
	cause := buildOutput(build)
	if utf8.RuneCountInString(cause) > taskCauseLimit {
		cause = buildOutput(map[string]any{"id": build["id"], "arn": build["arn"], "projectName": build["projectName"], "buildStatus": build["buildStatus"], "buildComplete": true})
	}
	return cause
}
