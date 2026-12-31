package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const customStackTemplate = `
Parameters:
  Mode: {Type: String}
  Timeout: {Type: String, Default: '60'}
Resources:
  Data:
    Type: AWS::S3::Bucket
    Properties: {BucketName: custom-data, VersioningConfiguration: {Status: Enabled}}
  Role:
    Type: AWS::IAM::Role
    Properties:
      Policies:
        - PolicyName: objects
          PolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Action: 's3:*', Resource: '*'}]}
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.12
      Handler: index.handler
      Timeout: 20
      Role: !GetAtt Role.Arn
      Code:
        ZipFile: |
          import json, time
          import boto3, cfnresponse
          def handler(event, context):
              props, kind = event['ResourceProperties'], event['RequestType']
              s3 = boto3.client('s3')
              s3.put_object(Bucket='versions-test', Key=event['LogicalResourceId'] + '-' + kind, Body=json.dumps(event))
              mode = props['Mode'] + '-' + kind
              if mode == 'fail-Create':
                  return cfnresponse.send(event, context, cfnresponse.FAILED, {}, reason='no \x07seed')
              if mode == 'silent-Create':
                  return
              if mode == 'raise-Create':
                  raise ValueError('broken handler')
              if mode in ('slow-Create', 'refuse-Delete'):
                  if kind == 'Create':
                      time.sleep(15)
                  return cfnresponse.send(event, context, cfnresponse.FAILED, {}, reason='kept')
              s3.put_object(Bucket=props['Bucket'], Key='seed', Body='one')
              if kind == 'Delete':
                  s3.delete_object(Bucket=props['Bucket'], Key='seed')
              answer = {'Word': 'plain', 'Count': 3, 'Flag': True}
              cfnresponse.send(event, context, cfnresponse.SUCCESS, answer, physicalResourceId='seed-' + kind, noEcho=kind + mode == 'Createsecret-Create')
              try:
                  cfnresponse.send(event, context, cfnresponse.FAILED, {}, reason='second')
              except RuntimeError:
                  return
              raise ValueError('second answer accepted')
  Seed:
    Type: Custom::Seed
    Properties: {ServiceToken: !GetAtt Function.Arn, ServiceTimeout: !Ref Timeout, Bucket: !Ref Data, Mode: !Ref Mode, On: true, Sizes: [1.50, 2]}
  After:
    Type: AWS::CloudFormation::CustomResource
    Properties:
      ServiceToken: !GetAtt Function.Arn
      ServiceTimeout: 120
      Bucket: !Ref Data
      Mode: chained
      From: !Sub '${Seed}/${Seed.Word}/${Seed.Count}/${Seed.Flag}/${Data}'
Outputs:
  Word: {Value: !Sub '${Seed} ${Seed.Word}'}
  Name: {Value: !Ref Data}
`

type customStacks struct {
	*testing.T
	g    *Gateway
	stop context.CancelFunc
	done chan struct{}
}

func newCustomStacks(t *testing.T, path string) *customStacks {
	t.Helper()
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := &customStacks{T: t, g: &Gateway{Store: db, Identities: core.NewIdentities(db)}}
	c.check(func() (err error) { c.g.S3, err = NewS3Store(db.Database()); return }())
	c.check(func() (err error) { c.g.Parameters, err = NewParameterStore(db.Database()); return }())
	c.check(func() (err error) { c.g.Lambdas, err = NewLambdaStore(db.Database()); return }())
	c.check(func() (err error) { c.g.Stacks, err = NewStackStore(db.Database()); return }())
	t.Cleanup(func() { _ = c.g.Lambdas.Close() })
	return c
}

func (c *customStacks) check(err error) {
	c.Helper()
	if err != nil {
		c.Fatal(err)
	}
}

func (c *customStacks) run() {
	ctx, cancel := context.WithCancel(context.Background())
	c.stop, c.done = cancel, make(chan struct{})
	go func() { defer close(c.done); c.g.RunCustomResources(ctx) }()
	c.Cleanup(c.halt)
}

func (c *customStacks) halt() { c.stop(); <-c.done }

func (c *customStacks) create(name, mode, timeout string) StackRecord {
	c.Helper()
	return c.createFrom(customStackTemplate, name, mode, timeout)
}

func (c *customStacks) createFrom(template, name, mode, timeout string) StackRecord {
	c.Helper()
	record, err := compileStack("us-east-1", name, template, map[string]string{"Mode": mode, "Timeout": timeout}, "CAPABILITY_IAM")
	c.check(err)
	c.check(c.g.Stacks.Create(record))
	return record
}

// settled waits until the driver leaves the stack to its owner.
func (c *customStacks) settled(id string) StackRecord {
	c.Helper()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		record, err := stackByID(c.Context(), c.g.Store.Database(), id)
		c.check(err)
		if record == nil {
			return StackRecord{}
		}
		if !unfinished(*record) {
			return *record
		}
	}
	c.Fatal("stack did not settle")
	return StackRecord{}
}

func (c *customStacks) event(key string) map[string]any {
	c.Helper()
	object, err := c.g.S3.Get("versions-test", key, "")
	c.check(err)
	var event map[string]any
	c.check(json.Unmarshal(object.Data, &event))
	return event
}

// A marker from outside the invocation keeps removal observable even when
// the functions have correctly marked all their own versions for removal.
func (c *customStacks) foreignMarker() string {
	c.Helper()
	v, err := c.g.S3.Delete("custom-data", "outside", "")
	c.check(err)
	return v.ID
}

func (c *customStacks) empty(bucket string) {
	c.Helper()
	db := c.g.Store.Database()
	_, err := db.Exec("DELETE FROM aws_s3_versions WHERE bucket=?", bucket)
	c.check(err)
	_, err = db.Exec("DELETE FROM objects WHERE bucket=?", bucket)
	c.check(err)
}

func (c *customStacks) statuses(id, logical string) (list []string) {
	c.Helper()
	events, _, err := c.g.Stacks.Events("us-east-1", id, "", nil)
	c.check(err)
	for _, e := range events {
		if e.LogicalResourceID == logical {
			list = append([]string{strings.TrimSpace(e.ResourceStatus + " " + e.Reason)}, list...)
		}
	}
	return list
}

// One simulator, one function: an answer completes the stack, and everything
// else rolls it back, tells why and leaves no native resource.
func TestCustomResourceStackLifecycle(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	c.check(c.g.S3.Create("versions-test", "us-east-1"))
	c.run()

	good := c.create("good", "secret", "60")
	saved := c.settled(good.ID)
	if saved.Status != "CREATE_COMPLETE" || saved.Outputs["Word"] != "seed-Create *****" || saved.Outputs["Name"] != "custom-data" {
		t.Fatal(saved.Status, saved.StatusReason, saved.Outputs)
	}
	event := c.event("Seed-Create")
	properties := event["ResourceProperties"].(map[string]any)
	if event["ResourceType"] != "Custom::Seed" || event["StackId"] != good.ID || event["PhysicalResourceId"] != nil || properties["On"] != "true" || fmt.Sprint(properties["Sizes"]) != "[1.50 2]" || properties["Bucket"] != "custom-data" || properties["ServiceToken"] == nil {
		t.Fatal(event)
	}
	if from := c.event("After-Create")["ResourceProperties"].(map[string]any)["From"]; from != "seed-Create/plain/3/true/custom-data" {
		t.Fatal("chained value", from)
	}
	foreign := c.foreignMarker()
	c.check(c.g.Stacks.Delete("us-east-1", "good"))
	if saved = c.settled(good.ID); saved.Status != "DELETE_FAILED" || !strings.Contains(saved.StatusReason, "delete markers") {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	if id := c.event("Seed-Delete")["PhysicalResourceId"]; id != "seed-Create" {
		t.Fatal("Delete must name the created ID", id)
	}
	versions, err := c.g.S3.Versions("custom-data")
	c.check(err)
	if len(versions) != 7 { // two Create puts, two Delete puts and three markers
		t.Fatal("lost history after failed removal", len(versions))
	}
	_, err = c.g.S3.Delete("custom-data", "outside", foreign)
	c.check(err)
	c.check(c.g.Stacks.Delete("us-east-1", "good"))
	if saved = c.settled(good.ID); saved.ID != "" {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	if got := strings.Join(c.statuses(good.ID, "Seed"), ","); got != "CREATE_IN_PROGRESS,CREATE_COMPLETE,DELETE_IN_PROGRESS,DELETE_COMPLETE" {
		t.Fatal("a retry must not call a function that has already answered:", got)
	}

	for mode, reason := range map[string]string{"fail": "answered FAILED: no  seed", "silent": "returned without an answer", "raise": "without an answer: ValueError.", "slow": "within 1 seconds"} {
		timeout := "60"
		if mode == "slow" {
			timeout = "1"
		}
		c.halt()
		bad := c.create("bad-"+mode, mode, timeout)
		c.foreignMarker()
		c.run()
		if saved = c.settled(bad.ID); saved.Status != "ROLLBACK_FAILED" { // Foreign history blocks rollback.
			t.Fatal(mode, saved.Status, saved.StatusReason)
		}
		c.empty("custom-data")
		c.check(c.g.Stacks.Delete("us-east-1", bad.ID))
		if saved = c.settled(bad.ID); saved.ID != "" && mode == "slow" { // One second may be too short for Delete as well.
			c.empty("custom-data")
			c.check(c.g.Stacks.deleteCheckedContext(t.Context(), "us-east-1", bad.ID, nil, "Seed"))
			saved = c.settled(bad.ID)
		}
		got := strings.Join(c.statuses(bad.ID, "Seed"), ",")
		if saved.ID != "" || !strings.Contains(got, "CREATE_FAILED") || !strings.Contains(got, reason) || !strings.Contains(got, "DELETE_IN_PROGRESS") || len(c.statuses(bad.ID, "After")) != 0 {
			t.Fatal(mode, saved.Status, got)
		}
	}

	refused := c.create("refused", "refuse", "60")
	c.settled(refused.ID)
	c.check(c.g.Stacks.Delete("us-east-1", "refused"))
	saved = c.settled(refused.ID)
	if got := c.statuses(refused.ID, "Seed"); saved.Status != "DELETE_FAILED" || got[len(got)-1] != "DELETE_FAILED The function answered FAILED: kept" {
		t.Fatal(saved.Status, got)
	}
	if _, err := c.g.Lambdas.get("us-east-1", saved.Resources[2].PhysicalID); err != nil {
		t.Fatal("a failed Delete must keep the function for the retry", err)
	}
	drop := func(name string) error {
		return c.g.Stacks.deleteCheckedContext(t.Context(), "us-east-1", "refused", nil, name)
	}
	if err := drop("Data"); iamCode(err) != "ValidationError" {
		t.Fatal("retained a native resource", err)
	}
	c.empty("custom-data")
	c.check(drop("Seed"))
	saved = c.settled(refused.ID)
	if got := c.statuses(refused.ID, "Seed"); saved.ID != "" || got[len(got)-1] != "DELETE_SKIPPED" {
		t.Fatal("retained custom resource", saved.Status, got)
	}
}

// A request that no function got has nothing to delete: the rollback ends, and a
// function that never ran for a resource is not asked to delete it.
func TestCustomResourceStackRefusedCreate(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	c.check(c.g.S3.Create("versions-test", "us-east-1"))
	c.run()
	plain := strings.Replace(customStackTemplate, ", VersioningConfiguration: {Status: Enabled}", "", 1)
	for name, change := range map[string][4]string{
		"missing": {"{ServiceToken: !GetAtt Function.Arn, S", "{ServiceToken: 'arn:aws:lambda:us-east-1:000000000000:function:missing', S", "Seed", "does not exist"},
		"typo":    {"/${Seed.Word}/", "/${Seed.Kye}/", "After", "cannot be resolved"},
	} {
		record := c.createFrom(strings.Replace(plain, change[0], change[1], 1), name, "none", "60")
		saved, got := c.settled(record.ID), c.statuses(record.ID, change[2])
		if saved.Status != "ROLLBACK_COMPLETE" || len(saved.Resources) != 0 || len(got) != 2 || !strings.HasPrefix(got[1], "CREATE_FAILED") || !strings.Contains(got[1], change[3]) {
			t.Error(name, saved.Status, saved.StatusReason, got)
		}
	}
	if _, err := c.g.S3.Get("versions-test", "After-Delete", ""); err == nil {
		t.Error("Delete without Create")
	}
	if _, err := c.g.S3.Get("versions-test", "Seed-Delete", ""); err != nil {
		t.Error("the created resource was not deleted", err)
	}
}

// A function's answer can be repeated in properties and outputs. What does not
// fit fails its creation, and the saved stack stays small enough to be removed.
func TestCustomResourceStackOversizedValues(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	c.check(c.g.S3.Create("versions-test", "us-east-1"))
	plain := strings.Replace(customStackTemplate, ", VersioningConfiguration: {Status: Enabled}", "", 1)
	grown, err := stackByID(t.Context(), c.g.Store.Database(), c.createFrom(plain, "grown", "none", "60").ID)
	c.check(err)
	grown.Deferred.Known["Grown"] = strings.Repeat("x", stackDocumentBytes)
	document, err := json.Marshal(grown)
	c.check(err)
	_, err = c.g.Store.Database().Exec("UPDATE aws_cfn_stacks SET document=? WHERE id=?", string(document), grown.ID)
	c.check(err)
	c.run()
	if saved := c.settled(grown.ID); saved.Status != "ROLLBACK_COMPLETE" || !strings.Contains(saved.StatusReason, "16 MiB") || len(c.statuses(grown.ID, "Seed")) != 0 {
		t.Error("a document that cannot be saved", saved.Status, saved.StatusReason, c.statuses(grown.ID, "Seed"))
	}
	var outputs strings.Builder
	for i := range stackOutputLimit - 2 {
		fmt.Fprintf(&outputs, "  O%d: {Value: !Sub '${Seed}${Mode}'}\n", i)
	}
	for name, change := range map[string][3]string{
		"properties": {"      From: !Sub '${Seed}/${Seed.Word}/${Seed.Count}/${Seed.Flag}/${Data}'\n", "      From: [!Ref Seed" + strings.Repeat(", !Ref Mode", 50) + "]\n", "failed to create: After."},
		"outputs":    {"Outputs:\n", "Outputs:\n" + outputs.String(), "exceed 4 MiB"},
	} {
		record := c.createFrom(strings.Replace(plain, change[0], change[1], 1), name, strings.Repeat("<", 4000), "60")
		saved, after := c.settled(record.ID), strings.Join(c.statuses(record.ID, "After"), ",")
		if saved.Status != "ROLLBACK_COMPLETE" || !strings.Contains(saved.StatusReason, change[2]) || len(saved.Outputs) != 0 || (name == "properties") != strings.Contains(after, "192 KiB") {
			t.Error(name, saved.Status, saved.StatusReason, after)
		}
	}
}

// An output is counted once: when the stack is accepted, or when the function that
// it waits for has answered.
func TestStackValuesOfDeferredOutputs(t *testing.T) {
	body := customStackTemplate
	for i := range 100 {
		body += fmt.Sprintf("  O%d: {Value: !Sub '${Seed.Word}${Mode}'}\n", i)
	}
	for i := range 45 {
		body += fmt.Sprintf("  P%d: {Value: !Sub '${Mode}-'}\n", i)
	}
	record, err := compileStack("us-east-1", "sizes", body, map[string]string{"Mode": strings.Repeat("<", 4000)}, "CAPABILITY_IAM")
	if err != nil {
		t.Fatal(err)
	}
	for i := range record.Resources {
		if custom := record.Resources[i].Custom; custom != nil {
			custom.State, custom.Attributes = customComplete, map[string]string{"Word": "plain"}
		}
	}
	left := record.Deferred.Left
	if err = record.finishOutputs(); err != nil {
		t.Fatal(err)
	}
	waited := 0
	for key, value := range record.Outputs {
		if key == "Word" || key[0] == 'O' {
			waited += len(encodeStackValue(t, value)) + 1
		}
	}
	if spent := int(left - record.Deferred.Left); spent != waited || len(record.Outputs) != 147 || record.Outputs["P1"] != strings.Repeat("<", 4000)+"-" {
		t.Fatalf("%d outputs, of which %d bytes waited, spent %d", len(record.Outputs), waited, spent)
	}
}

// A part of a NoEcho value stays hidden, and does not fail the stack.
func TestStackOutputTakesAPartOfAnAnswer(t *testing.T) {
	body := customStackTemplate + "  Part: {Value: !Select [1, !Split [a, !GetAtt Seed.Word]]}\n"
	for noEcho, want := range map[bool]string{false: "in", true: "*****"} {
		record, err := compileStack("us-east-1", "part", body, map[string]string{"Mode": "x"}, "CAPABILITY_IAM")
		if err != nil {
			t.Fatal(err)
		}
		for i := range record.Resources {
			if custom := record.Resources[i].Custom; custom != nil {
				custom.State, custom.NoEcho, custom.Attributes = customComplete, noEcho, map[string]string{"Word": "plain"}
			}
		}
		if err = record.finishOutputs(); err != nil || record.Outputs["Part"] != want {
			t.Error(noEcho, record.Outputs["Part"], err)
		}
	}
}

// A refusal must come before the instance of the stack stops.
func TestRetainResourcesRefusedBeforeInstanceStops(t *testing.T) {
	_, _, stack, record, attempt := inventoryCFNSeed(t)
	if err := stack.deleteCheckedContext(t.Context(), record.Region, record.ID, nil, "Node"); iamCode(err) != "ValidationError" || attempt.seals != 0 {
		t.Fatal(err, attempt.seals)
	}
}

func TestStackDriverStopsOnlyTheNamedRequest(t *testing.T) {
	d, stopped := newStackDriver(), 0
	first, second := cfncallback.Ref{StackID: "stack", RequestID: "create"}, cfncallback.Ref{StackID: "stack", RequestID: "delete"}
	d.begin("stack")
	d.stop(first)
	d.running(second, func() { stopped++ })
	if d.stop(first); stopped != 0 {
		t.Fatal("stopped the request that came after")
	}
	if d.stop(second); stopped != 1 {
		t.Fatal("did not stop")
	}
}

// A stop between the saved request and its answer neither runs Create again nor
// loses an answer, and a Delete request is sent again.
func TestCustomResourceStackRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite")
	c := newCustomStacks(t, path)
	c.check(c.g.S3.Create("versions-test", "us-east-1"))
	none := stackRun{}

	queued := c.create("queued", "none", "60")
	waiting, err := c.g.Stacks.advance(t.Context(), queued.ID, none)
	c.check(err)
	c.check(c.g.Stacks.Delete("us-east-1", "queued"))
	end := c.g.callStackFunction(t.Context(), *waiting)
	if next, err := c.g.Stacks.advance(t.Context(), queued.ID, end); end.started || next != nil || err != nil || c.settled(queued.ID).ID != "" {
		t.Fatal("cancelled before its function started", end, next, err)
	}

	stopped := c.create("stopped", "none", "60")
	call, err := c.g.Stacks.advance(t.Context(), stopped.ID, none)
	if err != nil || call == nil {
		t.Fatal(call, err)
	}
	c.foreignMarker()
	c.run()
	if saved := c.settled(stopped.ID); saved.Status != "ROLLBACK_FAILED" || !strings.Contains(strings.Join(c.statuses(stopped.ID, "Seed"), ","), "CREATE_FAILED The simulator stopped") {
		t.Fatal(saved.Status, saved.StatusReason, c.statuses(stopped.ID, "Seed"))
	}
	if _, err = c.g.S3.Get("versions-test", "Seed-Create", ""); err == nil {
		t.Fatal("the interrupted Create ran again")
	}
	if reply, err := call.sink.Exchange(nil)(t.Context(), json.RawMessage(`{"service":"cfnresponse","operation":"Send","responseURL":"`+call.sink.ResponseURL()+`","response":{"Status":"SUCCESS","StackId":"`+stopped.ID+`","RequestId":"`+call.request.RequestID+`","LogicalResourceId":"Seed","PhysicalResourceId":"late"}}`)); err != nil || !strings.Contains(string(reply), "CallbackClosed") {
		t.Fatal("late answer", string(reply), err)
	}
	c.empty("custom-data")
	c.check(c.g.Stacks.Delete("us-east-1", "stopped"))
	c.settled(stopped.ID)

	answered := c.create("answered", "none", "60")
	c.settled(answered.ID)
	c.halt()
	c.check(c.g.Stacks.Delete("us-east-1", "answered"))
	first, err := c.g.Stacks.advance(t.Context(), answered.ID, none)
	if err != nil || first.request.LogicalID != "After" {
		t.Fatal(first, err)
	}
	deadline := func() (at time.Time) {
		tx, err := c.g.Store.Database().Begin()
		c.check(err)
		defer tx.Rollback()
		saved, err := c.g.Stacks.callbacks.Inspect(t.Context(), tx, first.request.Ref)
		c.check(err)
		return saved.Deadline
	}
	queue := time.Until(deadline())
	if end = c.g.callStackFunction(t.Context(), *first); !end.started || end.reason == "" {
		t.Fatal(end)
	}
	if limit := time.Until(deadline()); queue < 50*time.Minute || limit > 2*time.Minute {
		t.Fatal("ServiceTimeout must count from the start of the function", queue, limit)
	}
	second, err := c.g.Stacks.advance(t.Context(), answered.ID, stackRun{interrupted: true})
	if err != nil || second.request.LogicalID != "Seed" {
		t.Fatal("a saved answer must survive a stop", second, err)
	}
	again, err := c.g.Stacks.advance(t.Context(), answered.ID, stackRun{interrupted: true})
	if err != nil || again.request.LogicalID != "Seed" || again.request.RequestID == second.request.RequestID {
		t.Fatal("an interrupted Delete must be sent again", again, err)
	}
	_, err = c.g.Store.Database().Exec("UPDATE aws_lambda_functions SET document='{'")
	c.check(err)
	call, err = c.g.Stacks.advance(t.Context(), answered.ID, stackRun{interrupted: true})
	if saved, _ := stackByID(t.Context(), c.g.Store.Database(), answered.ID); call != nil || err != nil || saved.Status != "DELETE_FAILED" {
		t.Fatal("a corrupt function must not be tried forever", call, err, saved.Status)
	}
}

func TestCustomResourceStackAdmission(t *testing.T) {
	replace := func(old, new string) string {
		if !strings.Contains(customStackTemplate, old) {
			t.Fatal("stale fixture", old)
		}
		return strings.Replace(customStackTemplate, old, new, 1)
	}
	token := "Bucket: !Ref Data, Mode: !Ref Mode, On: true"
	for name, body := range map[string]string{
		"requires ServiceToken":       replace("{ServiceToken: !GetAtt Function.Arn, ServiceTimeout", "{ServiceTimeout"),
		"Amazon SNS topic":            replace("{ServiceToken: !GetAtt Function.Arn, S", "{ServiceToken: 'arn:aws:sns:us-east-1:000000000000:topic', S"),
		"from 1 to 3600":              replace("!Ref Timeout, "+token, "'3601', "+token),
		"depends on the custom":       replace("Resources:\n", "Resources:\n  Note:\n    Type: AWS::SSM::Parameter\n    Properties: {Name: note, Type: String, Value: !GetAtt Seed.Word}\n"),
		"cannot come from another":    replace("ServiceToken: !GetAtt Function.Arn\n", "ServiceToken: !GetAtt Seed.Arn\n"),
		"Unsupported resource type":   replace("Custom::Seed", "Custom::Se.ed"),
		"only Retain or Delete":       replace("Type: Custom::Seed", "Type: Custom::Seed\n    DeletionPolicy: Snapshot"),
		"must resolve to strings":     replace("!Sub '${Seed} ${Seed.Word}'", "!Split [a, !GetAtt Seed.Word]"),
		"cyclic resource dependency:": replace("Mode: !Ref Mode, On", "Mode: !Ref After, On"),
	} {
		if _, err := compileStack("us-east-1", "refused", body, map[string]string{"Mode": "x"}, "CAPABILITY_IAM"); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	record, err := compileStack("us-east-1", "denied", customStackTemplate, map[string]string{"Mode": "x"}, "CAPABILITY_IAM")
	if err != nil {
		t.Fatal(err)
	}
	for _, deleting := range []bool{false, true} {
		err = stackResourcePermissions(record, deleting, func(action, resource string) error {
			if action == "lambda:InvokeFunction" && strings.HasPrefix(resource, "arn:aws:lambda:us-east-1:000000000000:function:denied-Function-") {
				return ssmFailure{"AccessDenied", "invoke"}
			}
			return nil
		})
		if err == nil || err.Error() != "invoke" {
			t.Fatal("the caller needs lambda:InvokeFunction", deleting, err)
		}
	}
}

// A background deletion keeps every token that asked for it, over a failure and
// its retry, and none of them reaches the next stack of the same name.
func TestDeleteStackTokensOfABackgroundDeletion(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	c.check(c.g.S3.Create("versions-test", "us-east-1"))
	first := c.create("again", "good", "60")
	remove := func(token string, retain ...string) {
		t.Helper()
		c.check(c.g.Stacks.deleteRequest(t.Context(), "us-east-1", "again", token, nil, retain...))
	}
	// The driver does not run yet, so each request meets DELETE_IN_PROGRESS.
	remove("token-1")
	remove("token-2")
	remove("token-1", "Seed")
	c.run()
	if saved := c.settled(first.ID); saved.Status == "DELETE_FAILED" {
		t.Fatal(saved.StatusReason)
	}

	second := c.create("again", "good", "60")
	if saved := c.settled(second.ID); saved.Status != "CREATE_COMPLETE" {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	remove("token-1")
	remove("token-2")
	if saved := c.settled(second.ID); saved.Status != "CREATE_COMPLETE" {
		t.Fatal("an old token deleted the next stack")
	}
	c.foreignMarker()
	remove("token-3")
	if saved := c.settled(second.ID); saved.Status != "DELETE_FAILED" {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	c.empty("custom-data")
	remove("token-3")
	if saved := c.settled(second.ID); saved.ID != "" {
		t.Fatal("the same token did not retry the failed deletion", saved.StatusReason)
	}
}
