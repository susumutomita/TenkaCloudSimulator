package aws

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// bridgeRole creates a role that the service can assume, with an identity policy.
func bridgeRole(t *testing.T, state *core.Store, name, service, statement string) {
	t.Helper()
	roles, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roles.Create(t.Context(), name, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"`+service+`"}}]}`, "", 3600); err != nil {
		t.Fatal(err)
	}
	if err := roles.PutPolicy(t.Context(), name, "work", `{"Version":"2012-10-17","Statement":[`+statement+`]}`); err != nil {
		t.Fatal(err)
	}
}

func bridgeTx(t *testing.T, state *core.Store, do func(tx *sql.Tx) error) error {
	t.Helper()
	tx, err := state.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// EventBridge Scheduler reaches the native queue, topic and function as its
// execution role, and reports a refusal of theirs as the error of the target.
func TestSchedulerTargetsReachTheNativeServices(t *testing.T) {
	state, functions, identities := lambdaState(t)
	queues, err := NewSQSStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	topics, err := NewSNSStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: state, Identities: identities, Lambdas: functions}
	targets := SchedulerTargets(func() *Gateway { return gateway })
	const queue, function = "arn:aws:sqs:us-east-1:000000000000:orders", "arn:aws:lambda:us-east-1:000000000000:function:"
	bridgeRole(t, state, "clock", "scheduler.amazonaws.com", `{"Effect":"Allow","Action":"sqs:SendMessage","Resource":"`+queue+`"}`)
	if _, err := queues.CreateQueue("us-east-1", SQSQueue{Name: "orders", VisibilityTimeout: 30, RetentionSeconds: 345600}); err != nil {
		t.Fatal(err)
	}
	topic, _, err := topics.CreateTopic("us-east-1", "news", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := topics.Subscribe(topic, "sqs", queue); err != nil {
		t.Fatal(err)
	}
	refused := func(name, code string, do func(tx *sql.Tx) error) {
		t.Helper()
		var refusal *catalog.SchedulerRefusal
		if err := bridgeTx(t, state, do); !errors.As(err, &refusal) || refusal.Code != code {
			t.Errorf("%s: %v, want %s", name, err, code)
		}
	}
	var allowed func(action, resource string) bool
	if err := bridgeTx(t, state, func(tx *sql.Tx) (err error) {
		if allowed, err = targets.Role(t.Context(), tx, "arn:aws:iam::000000000000:role/clock"); err != nil {
			return err
		}
		if _, err = targets.Send(t.Context(), tx, "us-east-1", "orders", "sent", map[string]string{"kind": "test"}); err != nil {
			return err
		}
		_, err = targets.Publish(t.Context(), tx, topic.ARN, "published", allowed)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !allowed("sqs:SendMessage", queue) || allowed("sqs:SendMessage", queue+"2") {
		t.Fatal("the role allows something else than its policy")
	}
	messages, err := queues.Receive("us-east-1", SQSQueue{Name: "orders"}, 10, 30)
	if err != nil || len(messages) != 2 || !slices.ContainsFunc(messages, func(m SQSMessage) bool {
		return m.Body == "sent" && *m.Attributes["kind"].StringValue == "test"
	}) || !slices.ContainsFunc(messages, func(m SQSMessage) bool { return strings.Contains(m.Body, `"published"`) }) {
		t.Fatalf("the queue holds %+v %v", messages, err)
	}
	refused("a role of another service", "AccessDeniedException", func(tx *sql.Tx) error {
		_, err := targets.Role(t.Context(), tx, "arn:aws:iam::000000000000:role/executor")
		return err
	})
	refused("no queue", "AWS.SimpleQueueService.NonExistentQueue", func(tx *sql.Tx) error {
		_, err := targets.Send(t.Context(), tx, "us-east-1", "gone", "sent", nil)
		return err
	})
	refused("no topic", "NotFoundException", func(tx *sql.Tx) error {
		_, err := targets.Publish(t.Context(), tx, topic.ARN+"2", "published", allowed)
		return err
	})
	refused("a queue that the role cannot reach", "AuthorizationErrorException", func(tx *sql.Tx) error {
		_, err := targets.Publish(t.Context(), tx, topic.ARN, "published", func(string, string) bool { return false })
		return err
	})

	for name, code := range map[string]string{"count": "    return len(event['items'])\n", "fail": "    raise ValueError(event)\n", "stop": "    import os; os._exit(3)\n"} {
		saved := LambdaFunction{Name: name, Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Handler: "app.handler", Timeout: 10, Code: elbZIP(t, "def handler(event, context):\n"+code)}
		if err := functions.save(&saved, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, missing := range []string{"none", "bad name"} {
		refused("function "+missing, "ResourceNotFoundException", func(tx *sql.Tx) error { return targets.Function(t.Context(), tx, function+missing) })
	}
	if err := bridgeTx(t, state, func(tx *sql.Tx) error { return targets.Function(t.Context(), tx, function+"count") }); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"count": "", "fail": "it raised an error", "stop": "its execution stopped", "none": "Function not found"} {
		if err := targets.Run(t.Context(), function+name, []byte(`{"items":[1]}`)); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("the function %s: %v, want %q", name, err, want)
		}
	}
}

// An agent runs from its code package in Amazon S3 as its execution role, and
// what stops it is told apart from what it answers.
func TestAgentCoreRunsTheCodePackageOfItsRole(t *testing.T) {
	state, functions, identities := lambdaState(t)
	objects, err := NewS3Store(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: state, Identities: identities, Lambdas: functions}
	runner := AgentCoreRunner(func() *Gateway { return gateway })
	const role = "arn:aws:iam::000000000000:role/agent"
	bridgeRole(t, state, "agent", "bedrock-agentcore.amazonaws.com", `{"Effect":"Allow","Action":["s3:GetObject","s3:GetObjectVersion"],"Resource":"arn:aws:s3:::code/*"}`)
	if _, err := state.Database().Exec("INSERT INTO buckets(name,region,created) VALUES('code','us-east-1',''),('other','us-east-1','')"); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	files := zip.NewWriter(&archive)
	file, err := files.Create("main.py")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.Write([]byte(`from bedrock_agentcore.runtime import BedrockAgentCoreApp
import os
app = BedrockAgentCoreApp()
@app.entrypoint
def answer(payload):
    if payload.get("stop"):
        os._exit(1)
    if payload.get("raise"):
        raise ValueError("no")
    return {"hello": payload["name"]}
app.run()
`))
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	stored, err := objects.Put("code", "agent.zip", "application/zip", archive.Bytes(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	read := func(from catalog.CodePackage) (code []byte, err error) {
		err = bridgeTx(t, state, func(tx *sql.Tx) (err error) { code, err = runner.Code(t.Context(), tx, from); return err })
		return code, err
	}
	refused := func(name string, err error) {
		t.Helper()
		var refusal *catalog.AgentCoreRefusal
		if !errors.As(err, &refusal) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, from := range map[string]catalog.CodePackage{
		"a role of another service": {Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Bucket: "code", Key: "agent.zip"},
		"a bucket out of the role":  {Region: "us-east-1", Role: role, Bucket: "other", Key: "agent.zip"},
		"another Region":            {Region: "ap-northeast-1", Role: role, Bucket: "code", Key: "agent.zip"},
		"no object":                 {Region: "us-east-1", Role: role, Bucket: "code", Key: "gone.zip"},
	} {
		_, err := read(from)
		refused(name, err)
	}
	code, err := read(catalog.CodePackage{Region: "us-east-1", Role: role, Bucket: "code", Key: "agent.zip", Version: stored.ID})
	if err != nil || !bytes.Equal(code, archive.Bytes()) {
		t.Fatal("the code package", len(code), err)
	}
	if err := bridgeTx(t, state, func(tx *sql.Tx) error { return runner.Role(t.Context(), tx, role) }); err != nil || runner.Ready(t.Context()) != nil {
		t.Fatal("not ready", err)
	}
	_, err = runner.Bundle(code, "gone.py")
	refused("no entry point", err)
	_, err = runner.Bundle([]byte("text"), "main.py")
	refused("no ZIP", err)
	bundle, err := runner.Bundle(code, "main.py")
	if err != nil {
		t.Fatal(err)
	}
	run := func(payload string) (catalog.AgentCoreAnswer, error) {
		return runner.Run(t.Context(), catalog.AgentCoreRun{Region: "us-east-1", Role: role, Entry: "main.py", Session: "s", Request: "r", Bundle: bundle, Payload: []byte(payload), Timeout: 10 * time.Second})
	}
	if answer, err := run(`{"name":"Ann"}`); err != nil || answer.Body == nil || *answer.Body != `{"hello": "Ann"}` {
		t.Fatalf("answer %+v %v", answer, err)
	}
	if answer, err := run(`{"raise":true}`); err != nil || answer.Raised == "" {
		t.Fatalf("raised %+v %v", answer, err)
	}
	_, err = run(`{"stop":true}`)
	refused("the interpreter ended", err)
}
