package aws

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
)

// A stack with custom resources starts its instance last: the instance can wait
// for them, and they cannot wait for it. The driver starts and stops it between
// two steps, as it runs a function. StackResource.Launch says how far the
// instance got, so no step removes what a machine still uses. A stack without
// custom resources does not use this: CreateStack waits for its instance.
const (
	instanceStarting = "STARTING" // saved before the machine starts
	instanceLive     = "LIVE"     // it started, or nobody knows: stop it before anything is removed
	instanceStopped  = "STOPPED"  // the machine and its network connection are gone
)

func (record *StackRecord) instance() *StackResource {
	i := slices.IndexFunc(record.Resources, func(r StackResource) bool { return r.Type == "AWS::EC2::Instance" })
	if i < 0 {
		return nil
	}
	return &record.Resources[i]
}

// instanceWaits reports that the instance of a stack has not been asked to start.
func instanceWaits(record StackRecord, r StackResource) bool {
	return r.Type == "AWS::EC2::Instance" && r.Launch == "" && hasStackCustom(record)
}

// holdsNetwork reports that a machine may still use the network of the stack.
func (r *StackResource) holdsNetwork() bool {
	return r != nil && (r.Launch == instanceStarting || r.Launch == instanceLive)
}

// stackInstanceCall starts the instance of a stack, or stops it if entry is nil.
type stackInstanceCall struct {
	record StackRecord
	entry  *stackInstanceAttempt
}

func instanceRef(record StackRecord, r StackResource) cfncallback.Ref {
	return cfncallback.Ref{StackID: record.ID, RequestID: r.PhysicalID}
}

// callStackInstance waits until the machine is ready, or gone. Its error is for
// the log of the operator, as in a stack without custom resources.
func (s *StackStore) callStackInstance(ctx context.Context, call stackInstanceCall) stackRun {
	if call.entry == nil {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var failure ssmFailure
		switch err := s.sealStackInstance(ctx, call.record); {
		case errors.As(err, &failure):
			return stackRun{instance: instanceLive, reason: failure.message}
		case errors.Is(err, errInstanceNotRetained):
			return stackRun{instance: instanceLive, reason: "The simulator was restarted, so it cannot tell whether the instance has stopped."}
		case err != nil:
			slog.Error("The instance of a stack did not stop", "stack", call.record.ID, "error", err)
			return stackRun{instance: instanceLive, reason: "The simulator cannot tell whether the instance has stopped. Its log says why."}
		}
		return stackRun{instance: instanceStopped}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.driver.running(instanceRef(call.record, call.entry.resource), cancel)
	// DeleteStack revokes the attempt before it stops the call, so one of the two
	// reaches this launch.
	if call.entry.isRevoked() || call.entry.attempt.Launch(ctx) != nil {
		return stackRun{instance: instanceLive, reason: "The local virtual machine did not become ready. The log of the simulator says why."}
	}
	return stackRun{instance: instanceLive, started: true}
}

// revokeStackInstance ends a launch that DeleteStack no longer wants.
func (s *StackStore) revokeStackInstance(record StackRecord) {
	r := record.instance()
	if r == nil || r.Launch != instanceStarting {
		return
	}
	if value, ok := s.instanceAttempts.Load(record.ID); ok {
		value.(*stackInstanceAttempt).revoke()
	}
	s.driver.stop(instanceRef(record, *r))
}

// settleInstance saves how the start or the stop of the instance ended.
func (step *stackStep) settleInstance(last stackRun) error {
	r := step.record.instance()
	switch {
	case !r.holdsNetwork():
		return nil
	case r.Launch == instanceStarting:
		r.Launch = instanceLive
		if err := stackDatabaseEvent(step.tx, *step.record); err != nil {
			return err
		}
		if last.started {
			return step.event(r, "CREATE_COMPLETE", "")
		}
		if last.interrupted {
			last.reason = "The simulator stopped before the instance was ready."
		}
		return step.creationFailed(r, last.reason)
	case last.instance == instanceStopped:
		r.Launch = instanceStopped
	case last.instance == instanceLive:
		return step.removalFailed(r, last.reason)
	}
	return nil
}

// startInstance saves the start of the instance before it happens. Only the
// process that accepted the stack holds the attempt.
func (step *stackStep) startInstance(r *StackResource) (*stackWork, error) {
	if err := step.event(r, "CREATE_IN_PROGRESS", ""); err != nil {
		return nil, err
	}
	value, ok := step.s.instanceAttempts.Load(step.record.ID)
	if !ok {
		return nil, step.creationFailed(r, "The simulator was restarted before the instance started.")
	}
	r.Launch = instanceStarting
	return &stackWork{instance: &stackInstanceCall{record: *step.record, entry: value.(*stackInstanceAttempt)}}, nil
}
