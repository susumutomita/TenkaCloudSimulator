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
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	buildQueueName  = "tenka-builds"
	buildTaskTime   = 9 * time.Hour // a build has at most 8 hours
	buildTaskHidden = 2 * time.Minute
	buildTaskAlive  = 20 * time.Second
	buildTasks      = 64
	taskCauseLimit  = 32768 // characters that Step Functions accepts as a cause
	stepFunctions   = "AWSStepFunctions."
	taskFailed      = "States.TaskFailed"
)

// buildBridge runs the builds that state machines in the AWS Emulator start.
// provision.AdaptStateMachines turned their tasks into messages that wait for a
// token. The bridge starts one build for each message and answers the token.
type buildBridge struct {
	emulator *localEmulator
	builds   functionServer
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	tasks    chan struct{} // one place for each build that a task waits for
	poll     time.Duration // between two looks at a running build
	alive    time.Duration // between two heartbeats of a waiting task

	mu      sync.Mutex
	queues  map[string]provision.BuildQueue // region to a queue with a worker
	builder string
}

func newBuildBridge(emulator *localEmulator, builds functionServer) *buildBridge {
	ctx, stop := context.WithCancel(context.Background())
	return &buildBridge{emulator: emulator, builds: builds, ctx: ctx, stop: stop, tasks: make(chan struct{}, buildTasks), poll: time.Second, alive: buildTaskAlive, queues: map[string]provision.BuildQueue{}}
}

func (b *buildBridge) close() {
	if b == nil {
		return
	}
	b.stop()
	b.workers.Wait()
}

func (b *buildBridge) sqs(ctx context.Context, region, operation string, input, output any) error {
	return b.emulator.jsonCall(ctx, region, "sqs", sqsMedia, operation, input, output)
}

func (b *buildBridge) states(ctx context.Context, region, operation string, input map[string]string) error {
	return b.emulator.jsonCall(ctx, region, "states", sqsMedia, stepFunctions+operation, input, nil)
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

// open creates or finds the queue of a region and starts its worker.
func (b *buildBridge) open(ctx context.Context, region string) (provision.BuildQueue, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if queue, ok := b.queues[region]; ok {
		return queue, nil
	}
	failed := errors.New("cannot prepare the queue for builds in the AWS Emulator")
	var created struct{ QueueUrl string }
	if err := b.sqs(ctx, region, "CreateQueue", map[string]string{"QueueName": buildQueueName}, &created); err != nil || created.QueueUrl == "" {
		return provision.BuildQueue{}, failed
	}
	var answer struct{ Attributes struct{ QueueArn string } }
	if err := b.sqs(ctx, region, "GetQueueAttributes", map[string]any{"QueueUrl": created.QueueUrl, "AttributeNames": []string{"QueueArn"}}, &answer); err != nil || !strings.HasSuffix(answer.Attributes.QueueArn, ":"+buildQueueName) {
		return provision.BuildQueue{}, failed
	}
	queue := provision.BuildQueue{URL: created.QueueUrl, ARN: answer.Attributes.QueueArn}
	b.queues[region] = queue
	b.workers.Go(func() { b.serve(region, queue.URL) })
	return queue, nil
}

// resume serves the state machines of earlier stacks. Their regions have a
// queue. The AWS Emulator can start after this simulator.
func (b *buildBridge) resume() {
	for _, region := range Regions {
		for {
			var found struct{ QueueUrls []string }
			err := b.sqs(b.ctx, region, "ListQueues", map[string]string{"QueueNamePrefix": buildQueueName}, &found)
			if err == nil && len(found.QueueUrls) != 0 {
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

// pause returns false when the simulator stops.
func (b *buildBridge) pause(d time.Duration) bool {
	select {
	case <-b.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

type buildMessage struct {
	Body, ReceiptHandle string
	Attributes          struct{ SenderId, ApproximateReceiveCount string }
}

func (b *buildBridge) serve(region, queue string) {
	for {
		select {
		case <-b.ctx.Done():
			return
		case b.tasks <- struct{}{}:
		}
		var batch struct{ Messages []buildMessage }
		call, cancel := context.WithTimeout(b.ctx, 20*time.Second)
		err := b.sqs(call, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 1, "WaitTimeSeconds": 5,
			"VisibilityTimeout": int(buildTaskHidden / time.Second), "MessageSystemAttributeNames": []string{"SenderId", "ApproximateReceiveCount"}}, &batch)
		cancel()
		if err != nil || len(batch.Messages) == 0 {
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
			b.run(ctx, region, queue, batch.Messages[0])
		})
	}
}

// taskResult is what a task's token receives.
type taskResult struct{ output, code, cause string }

// run answers one task. While the simulator stops, the message stays in the
// queue and the next process answers it.
func (b *buildBridge) run(ctx context.Context, region, queue string, message buildMessage) {
	var task provision.BuildRequest
	if json.Unmarshal([]byte(message.Body), &task) != nil || task.TaskToken == "" {
		b.discard(region, queue, message)
		return
	}
	result, err := b.build(ctx, region, queue, message, task)
	if b.ctx.Err() != nil {
		return
	}
	if err != nil {
		result = taskResult{code: taskFailed, cause: "TenkaCloud Simulator: " + err.Error()}
	}
	b.answer(region, task.TaskToken, result)
	b.discard(region, queue, message)
}

func (b *buildBridge) discard(region, queue string, message buildMessage) {
	ctx, cancel := context.WithTimeout(b.ctx, 20*time.Second)
	defer cancel()
	_ = b.sqs(ctx, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil)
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
		err := b.states(ctx, region, operation, input)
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
func (b *buildBridge) build(ctx context.Context, region, queue string, message buildMessage, task provision.BuildRequest) (taskResult, error) {
	if message.Attributes.ApproximateReceiveCount != "1" {
		// The build ended with the process that started it. A second build could
		// repeat its effects, so the state machine decides with Retry and Catch.
		return taskResult{}, errors.New("the simulator stopped while the task's build ran")
	}
	var input any
	if json.Unmarshal(task.Input, &input) != nil {
		return taskResult{}, errors.New("the task has no parameters")
	}
	parameters, ok := renamed(input, unicode.ToLower).(map[string]any)
	if !ok {
		return taskResult{}, errors.New("the task's parameters are not an object")
	}
	name, _ := parameters["projectName"].(string)
	project, err := b.project(ctx, region, message.Attributes.SenderId, task.Role, name)
	if err != nil {
		return taskResult{}, err
	}
	permitted := func(operation string) (bool, error) {
		return b.emulator.allowed(ctx, task.Role, "codebuild:"+operation, project)
	}
	allowed, err := permitted("StartBuild")
	if err != nil {
		return taskResult{}, err
	}
	if !allowed {
		return taskResult{code: "CodeBuild.AccessDeniedException", cause: "The role " + task.Role + " is not authorized to perform: codebuild:StartBuild on resource: " + project}, nil
	}
	parameters["projectName"] = name[strings.LastIndexByte(name, '/')+1:]
	started, refused := b.call(ctx, region, task.Role, "StartBuild", parameters)
	if refused != nil {
		return *refused, nil
	}
	if !task.Wait {
		return taskResult{output: buildOutput(started)}, nil
	}
	id, _ := started["id"].(string)
	return b.await(ctx, region, queue, message, task, id, permitted)
}

// await returns the result of a build that has ended. Until then it keeps the
// message hidden, and stops the build when the execution no longer needs it.
func (b *buildBridge) await(ctx context.Context, region, queue string, message buildMessage, task provision.BuildRequest, id string, permitted func(string) (bool, error)) (taskResult, error) {
	beat := time.Now()
	for b.pause(b.poll) {
		build, refused := b.call(ctx, region, task.Role, "BatchGetBuilds", map[string]any{"ids": []string{id}})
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
		_ = b.sqs(ctx, region, "ChangeMessageVisibility", map[string]any{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle, "VisibilityTimeout": int(buildTaskHidden / time.Second)}, nil)
		if taskEnded(b.states(ctx, region, "SendTaskHeartbeat", map[string]string{"taskToken": task.TaskToken})) {
			if allowed, _ := permitted("StopBuild"); allowed {
				b.call(ctx, region, task.Role, "StopBuild", map[string]any{"id": id})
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

// project returns the ARN of the task's project after it checks who sent the
// message. SQS records the ID of the sender's role, and IAM never uses an ID
// again, so a message cannot claim another role.
func (b *buildBridge) project(ctx context.Context, region, sender, role, name string) (string, error) {
	if !emulatorRoleARN.MatchString(role) {
		return "", errors.New("the message names no role")
	}
	data, status, err := b.emulator.query(ctx, region, "iam", iamForm("GetRole", "RoleName", role[strings.LastIndexByte(role, '/')+1:]))
	var answer struct {
		ID  string `xml:"GetRoleResult>Role>RoleId"`
		ARN string `xml:"GetRoleResult>Role>Arn"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &answer) != nil {
		return "", errors.New("cannot read the role of the state machine")
	}
	if id, _, _ := strings.Cut(sender, ":"); answer.ARN != role || answer.ID == "" || answer.ID != id {
		return "", errors.New("the message does not come from the role that it names")
	}
	account := strings.Split(role, ":")[4]
	if match := buildProjectARN.FindStringSubmatch(name); match != nil && match[1] == region && match[2] == account {
		return name, nil
	}
	if !buildProjectName.MatchString(name) {
		return "", errors.New("the task needs the name of a CodeBuild project in this account and Region")
	}
	return "arn:aws:codebuild:" + region + ":" + account + ":project/" + name, nil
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
