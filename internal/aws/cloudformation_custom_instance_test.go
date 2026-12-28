package aws

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// customInstanceTemplate adds a network and an instance that waits for a custom
// resource, and a target group that uses the instance.
var customInstanceTemplate = strings.NewReplacer(", VersioningConfiguration: {Status: Enabled}", "", "Resources:\n", `Resources:
  Vpc:
    Type: AWS::EC2::VPC
    Properties: {CidrBlock: 10.99.0.0/16}
  Subnet:
    Type: AWS::EC2::Subnet
    Properties: {VpcId: !Ref Vpc, CidrBlock: 10.99.1.0/24}
  Sg:
    Type: AWS::EC2::SecurityGroup
    Properties: {VpcId: !Ref Vpc, GroupDescription: web}
  NodeRole:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Principal: {Service: ec2.amazonaws.com}, Action: 'sts:AssumeRole'}]}
  Profile:
    Type: AWS::IAM::InstanceProfile
    Properties: {Roles: [!Ref NodeRole]}
  Node:
    Type: AWS::EC2::Instance
    DependsOn: After
    Properties:
      ImageId: ami-local
      InstanceType: t3.micro
      IamInstanceProfile: !Ref Profile
      SubnetId: !Ref Subnet
      SecurityGroupIds: [!Ref Sg]
      UserData: {Fn::Base64: 'true'}
  Group:
    Type: AWS::ElasticLoadBalancingV2::TargetGroup
    Properties: {Name: node, Port: 80, Protocol: HTTP, VpcId: !Ref Vpc, TargetType: instance, Targets: [{Id: !Ref Node}]}
`).Replace(customStackTemplate)

// customInstance stands for the machine. It holds a lease on the network, as the
// real one does, and tells when that is cut.
type customInstance struct {
	*customStacks
	id       string
	launch   func(context.Context) error
	cleanup  error
	network  *EC2NetworkLease
	cut      bool // the network of the machine
	launches int
	atSeal   []string // events of the custom resource After when the machine stopped
}

func (i *customInstance) PrepareStackInstance(context.Context, StackRecord, StackResource) (StackInstanceAttempt, error) {
	return i, nil
}

func (i *customInstance) Launch(ctx context.Context) error {
	i.launches++
	record, err := stackByID(ctx, i.g.Store.Database(), i.id)
	i.check(err)
	network, err := NewEC2NetworkStore(i.g.Store.Database())
	i.check(err)
	i.network, err = network.LeaseFixedPolicy(ctx, record.Region, i.id, networkID(*record, "Subnet"), []string{networkID(*record, "Sg")}, func() { i.cut = true })
	i.check(err)
	if i.launch == nil {
		return nil
	}
	return i.launch(ctx)
}

func (i *customInstance) Seal(context.Context) error {
	if i.atSeal == nil {
		i.atSeal = i.statuses(i.id, "After")
	}
	return i.cleanup
}

func (i *customInstance) WaitCleanup(context.Context) error {
	if i.network != nil && i.cleanup == nil {
		i.network.Close()
	}
	return i.cleanup
}

// drive carries the stack on as its driver does, with functions that answer
// status at once.
func (i *customInstance) drive(last stackRun, status string) StackRecord {
	i.Helper()
	for {
		call, err := i.g.Stacks.advance(i.Context(), i.id, last)
		i.check(err)
		if call == nil {
			return i.settled(i.id)
		}
		last = i.answer(call, status)
	}
}

func (i *customInstance) answer(call *stackWork, status string) stackRun {
	i.Helper()
	if call.instance != nil {
		return i.g.Stacks.callStackInstance(i.Context(), *call.instance)
	}
	r := call.request
	body, err := json.Marshal(map[string]any{"service": "cfnresponse", "operation": "Send", "responseURL": call.sink.ResponseURL(), "response": map[string]any{
		"Status": status, "Reason": "kept", "StackId": r.StackID, "RequestId": r.RequestID, "LogicalResourceId": r.LogicalID, "PhysicalResourceId": "id", "Data": map[string]string{"Word": "plain", "Count": "3", "Flag": "true"}}})
	i.check(err)
	_, err = call.sink.Exchange(nil)(i.Context(), body)
	i.check(err)
	return stackRun{started: true}
}

func (i *customInstance) instances() (ids []string) {
	i.Helper()
	tx, err := i.g.Store.Database().Begin()
	i.check(err)
	defer tx.Rollback()
	seen, err := ec2ReadIn(i.Context(), tx, "us-east-1", "DescribeInstances")
	i.check(err)
	for _, r := range seen.Reservations {
		ids = append(ids, r.Instances[0].ID)
	}
	return ids
}

func newCustomInstance(t *testing.T) *customInstance {
	t.Helper()
	i := &customInstance{customStacks: newCustomStacks(t, ":memory:")}
	i.check(i.g.Stacks.ConfigureInstanceRuntime(i))
	i.id = i.createFrom(customInstanceTemplate, "both", "none", "60").ID
	return i
}

// The instance starts after the last custom resource, keeps its network when the
// stack completes, and stops before the first Delete request.
func TestCustomResourceStackWithInstance(t *testing.T) {
	i := newCustomInstance(t)
	if len(i.instances()) != 0 || len(i.statuses(i.id, "Node")) != 0 {
		t.Fatal("the instance is visible before it starts", i.instances(), i.statuses(i.id, "Node"))
	}
	i.launch = func(context.Context) error {
		if after := i.statuses(i.id, "After"); !slices.Contains(after, "CREATE_COMPLETE") {
			t.Error("the instance did not wait", after)
		}
		return nil
	}
	saved := i.drive(stackRun{}, "SUCCESS")
	if saved.Status != "CREATE_COMPLETE" || i.launches != 1 || i.cut || saved.Outputs["Word"] != "id plain" || len(i.instances()) != 1 {
		t.Fatal(saved.Status, saved.StatusReason, i.launches, i.cut, saved.Outputs, i.instances())
	}
	// A machine that does not stop keeps everything, and DeleteStack tries again.
	i.cleanup = errors.New("still running")
	i.check(i.g.Stacks.Delete("us-east-1", "both"))
	if saved = i.drive(stackRun{interrupted: true}, "SUCCESS"); saved.Status != "DELETE_FAILED" || saved.StatusReason != "The following resource failed to delete: Node." || len(i.statuses(i.id, "After")) != 2 {
		t.Fatal(saved.Status, saved.StatusReason, i.statuses(i.id, "After"))
	}
	i.cleanup = nil
	i.check(i.g.Stacks.Delete("us-east-1", "both"))
	if saved = i.drive(stackRun{interrupted: true}, "SUCCESS"); saved.ID != "" || slices.Contains(i.atSeal, "DELETE_IN_PROGRESS") {
		t.Fatal(saved.Status, saved.StatusReason, i.atSeal)
	}
	if got := strings.Join(i.statuses(i.id, "Node"), ","); got != "CREATE_IN_PROGRESS,CREATE_COMPLETE,DELETE_FAILED The simulator cannot tell whether the instance has stopped. Its log says why.,DELETE_IN_PROGRESS,DELETE_COMPLETE" {
		t.Fatal(got)
	}
	if _, kept := i.g.Stacks.instanceAttempts.Load(i.id); kept {
		t.Fatal("kept the attempt of a deleted stack")
	}
}

// Whatever fails, the stack rolls back, and a machine that may run comes first.
func TestCustomResourceStackInstanceFailures(t *testing.T) {
	restart := func(i *customInstance) { i.g.Stacks.instanceAttempts.Delete(i.id) }
	for name, tc := range map[string]struct {
		answer, status, reason string
		launches               int
		node                   string
		prepare                func(*customInstance) stackRun
	}{
		"launch": {"SUCCESS", "ROLLBACK_COMPLETE", "failed to create: Node.", 1, "CREATE_IN_PROGRESS,CREATE_FAILED The local virtual machine did not become ready. The log of the simulator says why.,DELETE_IN_PROGRESS,DELETE_COMPLETE", func(i *customInstance) stackRun {
			i.launch = func(context.Context) error { return errors.New("no kernel") }
			return stackRun{}
		}},
		"custom resource": {"FAILED", "ROLLBACK_FAILED", "failed to delete: Seed.", 0, "", func(*customInstance) stackRun { return stackRun{} }},
		"restart before": {"SUCCESS", "ROLLBACK_COMPLETE", "failed to create: Node.", 0, "CREATE_IN_PROGRESS,CREATE_FAILED The simulator was restarted before the instance started.", func(i *customInstance) stackRun {
			restart(i)
			return stackRun{}
		}},
		"restart during": {"SUCCESS", "ROLLBACK_FAILED", "failed to delete: Node.", 1, "CREATE_IN_PROGRESS,CREATE_FAILED The simulator stopped before the instance was ready.,DELETE_FAILED The simulator was restarted, so it cannot tell whether the instance has stopped.", func(i *customInstance) stackRun {
			stopped := errors.New("stop here")
			i.launch = func(context.Context) error { panic(stopped) }
			func() {
				defer func() { _ = recover() }()
				i.drive(stackRun{}, "SUCCESS")
			}()
			restart(i)
			return stackRun{interrupted: true, reason: "function"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			i := newCustomInstance(t)
			saved := i.drive(tc.prepare(i), tc.answer)
			if node := strings.Join(i.statuses(i.id, "Node"), ","); saved.Status != tc.status || !strings.Contains(saved.StatusReason, tc.reason) || i.launches != tc.launches || node != tc.node {
				t.Error(saved.Status, saved.StatusReason, i.launches, node)
			}
			if rolledBack := saved.Status == "ROLLBACK_COMPLETE"; rolledBack != (len(saved.Resources) == 0) {
				t.Error("resources", len(saved.Resources))
			}
		})
	}
}

// DeleteStack does not wait for a machine that is still starting.
func TestDeleteStackEndsTheLaunchOfItsInstance(t *testing.T) {
	i := newCustomInstance(t)
	i.launch = func(ctx context.Context) error {
		i.check(i.g.Stacks.Delete("us-east-1", "both"))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return nil
		}
	}
	if saved := i.drive(stackRun{}, "SUCCESS"); saved.ID != "" || slices.Contains(i.statuses(i.id, "Node"), "CREATE_COMPLETE") {
		t.Fatal(saved.Status, saved.StatusReason, i.statuses(i.id, "Node"))
	}
	// The request can also come between the saved start and the launch.
	i = newCustomInstance(t)
	var call *stackWork
	for last := (stackRun{}); call == nil || call.instance == nil; {
		if call != nil {
			last = i.answer(call, "SUCCESS")
		}
		var err error
		call, err = i.g.Stacks.advance(t.Context(), i.id, last)
		i.check(err)
	}
	i.check(i.g.Stacks.Delete("us-east-1", "both"))
	if saved := i.drive(i.answer(call, ""), "SUCCESS"); saved.ID != "" || i.launches != 0 {
		t.Fatal(saved.Status, saved.StatusReason, i.launches)
	}
}

func TestCustomResourceStackInstanceAdmission(t *testing.T) {
	for want, change := range map[string][2]string{
		"The custom resource After needs the instance": {"Mode: chained", "Mode: !Ref Group"},
		"Node uses a value of a custom resource":       {"{Fn::Base64: 'true'}", "{Fn::Base64: !Ref Seed}"},
		"Group depends on the custom resource Seed":    {"TargetGroup\n", "TargetGroup\n    DependsOn: Seed\n"},
	} {
		body := strings.Replace(strings.Replace(customInstanceTemplate, "DependsOn: After", "DependsOn: Sg", 1), change[0], change[1], 1)
		if _, err := compileStack("us-east-1", "refused", body, map[string]string{"Mode": "x"}, "CAPABILITY_IAM"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// What the instance reported to Systems Manager goes with it.
func TestCustomResourceStackRetiresInventory(t *testing.T) {
	f, peer, stack, record, _ := inventoryCFNSeed(t)
	before, others := cleanupACKFrame(t, peer.api.db), inventoryCFNRows(t, f.api.db, record.Region, f.lease.Owner.Instance, false)
	record.instance().Launch = instanceLive
	record.Resources = append(record.Resources, StackResource{LogicalID: "Seed", Type: "Custom::Seed", Custom: &stackCustom{State: customGone}})
	if _, err := f.api.db.Exec("UPDATE aws_cfn_stacks SET document=? WHERE id=?", ssmEncode(record), record.ID); err != nil {
		t.Fatal(err)
	}
	if err := stack.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}
	if call, err := stack.advance(t.Context(), record.ID, stackRun{instance: instanceStopped}); call != nil || err != nil {
		t.Fatal(call, err)
	}
	if saved, err := stackByID(t.Context(), f.api.db, record.ID); saved != nil || err != nil {
		t.Fatal(saved, err)
	}
	inventoryCFNAssertRetired(t, f, peer, before, others)
}
