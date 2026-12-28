package aws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
)

// A stack with a custom resource is carried on by one driver per stack. Each
// step is a short transaction that settles the request in flight, chooses the
// next one and saves both. The function runs between two steps, so it can use
// the same database. A driver that starts again reads the saved step: it never
// calls a function twice for one Create request.

// stackDriver wakes the drivers and lets DeleteStack stop a running function.
type stackDriver struct {
	mu   *sync.Mutex
	wake chan struct{}
	live map[string]stackRunning // by the ID of a stack that has a driver
}

// stackRunning is the request whose function runs now, if there is one.
type stackRunning struct {
	request string
	stop    context.CancelFunc
}

func newStackDriver() stackDriver {
	return stackDriver{mu: &sync.Mutex{}, wake: make(chan struct{}, 1), live: map[string]stackRunning{}}
}

func (d *stackDriver) notify() {
	select {
	case d.wake <- struct{}{}:
	default: // A scan is already due.
	}
}

// begin claims a stack for one driver.
func (d *stackDriver) begin(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, claimed := d.live[id]; claimed {
		return false
	}
	d.live[id] = stackRunning{}
	return true
}

func (d *stackDriver) running(ref cfncallback.Ref, stop context.CancelFunc) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live[ref.StackID] = stackRunning{ref.RequestID, stop}
}

// stop ends the function of one request, not of the one that came after it.
func (d *stackDriver) stop(ref cfncallback.Ref) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if run := d.live[ref.StackID]; run.stop != nil && run.request == ref.RequestID {
		run.stop()
	}
}

func (d *stackDriver) end(id string) {
	d.mu.Lock()
	delete(d.live, id)
	d.mu.Unlock()
	d.notify() // The stack may have changed after its driver looked last.
}

// unfinished reports a stack that its driver has to carry on.
func unfinished(record StackRecord) bool {
	return hasStackCustom(record) && strings.HasSuffix(record.Status, "_IN_PROGRESS")
}

// RunCustomResources carries every unfinished stack on, first those that an
// earlier process left, until ctx ends. It returns when no function runs.
func (g *Gateway) RunCustomResources(ctx context.Context) {
	if g.Stacks == nil || g.Lambdas == nil {
		return
	}
	s := g.Stacks
	var drivers sync.WaitGroup
	defer drivers.Wait()
	for ctx.Err() == nil {
		stacks, err := unfinishedStacks(ctx, s.db)
		for _, id := range stacks {
			if s.driver.begin(id) {
				drivers.Go(func() {
					defer s.driver.end(id)
					g.driveStack(ctx, id)
				})
			}
		}
		var retry <-chan time.Time
		if err != nil {
			retry = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-s.driver.wake:
		case <-retry:
		}
	}
}

// unfinishedStacks reads one document at a time: all of them can be large.
func unfinishedStacks(ctx context.Context, db *sql.DB) (ids []string, err error) {
	rows, err := db.QueryContext(ctx, "SELECT document FROM aws_cfn_stacks ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var document string
		var record StackRecord
		if err = rows.Scan(&document); err != nil {
			return ids, err
		}
		// One corrupt stack must not hold the others.
		if json.Unmarshal([]byte(document), &record) == nil && unfinished(record) {
			ids = append(ids, record.ID)
		}
	}
	return ids, rows.Err()
}

func (g *Gateway) driveStack(ctx context.Context, id string) {
	last := stackRun{interrupted: true, reason: "The simulator stopped before the function answered."}
	for ctx.Err() == nil {
		call, err := g.Stacks.advance(ctx, id, last)
		if err != nil {
			// Nothing was saved. Try the same step again, but not in a busy loop.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		if call == nil {
			return
		}
		if call.instance != nil {
			last = g.Stacks.callStackInstance(ctx, *call.instance)
		} else {
			last = g.callStackFunction(ctx, *call)
		}
	}
}

// stackRun tells a step how the request in flight ended if it has no answer, or
// how the start or the stop of the instance ended.
type stackRun struct {
	reason      string
	started     bool   // the function got the request, or the instance is ready
	interrupted bool   // by a stop of the simulator: nobody knows whether it started
	instance    string // what the call made of the instance; "" after a function
}

// stackStartLimit bounds the wait of a request for the runtime and a sandbox.
const stackStartLimit = time.Hour

// stackWork is the work between two steps: one request to the function of a
// custom resource, or the start or the stop of the instance.
type stackWork struct {
	instance *stackInstanceCall
	function LambdaFunction
	limit    time.Duration // from the start of the function to its answer
	event    []byte
	sink     *cfncallback.Sink
	request  cfncallback.Request
}

// callStackFunction runs the function once under its own execution role. Its
// answer is already saved when it returns. The result says why there is none.
func (g *Gateway) callStackFunction(ctx context.Context, call stackWork) stackRun {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g.Stacks.driver.running(call.request.Ref, cancel)
	timer := time.AfterFunc(time.Until(call.request.Deadline), cancel)
	defer timer.Stop()
	end := stackRun{reason: "The simulator could not start the function."}
	runner, err := g.Lambdas.runner(ctx)
	if err != nil {
		return end
	}
	run := g.savedInvocation(call.function, call.event, time.Duration(call.function.Timeout)*time.Second)
	run.Exchange = call.sink.Exchange(g.stackFunctionExchange(call.function, call.request))
	run.Context["aws_request_id"] = call.request.InvocationID
	run.Background = true
	// ServiceTimeout starts here, so a queue costs the function no time. Start
	// refuses a request that DeleteStack cancelled in the meantime.
	run.Begin = func() error {
		err := g.Stacks.callbacks.Start(ctx, call.request.Ref, call.limit)
		if end.started = err == nil; end.started {
			timer.Reset(call.limit)
		}
		return err
	}
	result, err := g.runFunction(ctx, runner, call.function, run)
	switch {
	case !end.started:
	case errors.Is(err, context.DeadlineExceeded):
		end.reason = "The function ended at its time limit without an answer."
	case err != nil:
		end.reason = "The function stopped without an answer."
	case result.FunctionError:
		// The message can hold a value that the function meant to keep private.
		var failure struct{ ErrorType string }
		_ = json.Unmarshal(result.Payload, &failure)
		end.reason = "The function failed without an answer: " + failure.ErrorType + "."
	default:
		end.reason = "The function returned without an answer to its ResponseURL."
	}
	return end
}

// advance makes one step of a stack. It returns the request to run next, or nil
// when the stack has reached a state that only its owner can change.
func (s *StackStore) advance(ctx context.Context, id string, last stackRun) (*stackWork, error) {
	call, err := s.step(ctx, id, last, false)
	if errors.Is(err, errStackDocument) {
		// Nothing was saved, and the same step cannot succeed later.
		return s.step(ctx, id, last, true)
	}
	return call, err
}

// step makes the step once. abandon gives the creation up first.
func (s *StackStore) step(ctx context.Context, id string, last stackRun, abandon bool) (*stackWork, error) {
	before, err := stackByID(ctx, s.db, id)
	if err != nil || before == nil {
		return nil, err
	}
	// This cuts the connections of a live instance. No step removes the network
	// before the instance has stopped, so a step in between leaves them alone.
	live := before.instance().holdsNetwork() && last.instance != instanceStopped
	if !live && slices.ContainsFunc(before.Resources, func(r StackResource) bool { return stackNetworkKind(r.Type) }) {
		// As in DeleteStack: no transaction may wait for live packet callbacks.
		release := (&EC2NetworkStore{db: s.db}).BeginMutation(before.Region, id)
		defer release()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	record, err := stackByID(ctx, tx, id)
	if err != nil || record == nil || !unfinished(*record) {
		return nil, err
	}
	step := stackStep{s: s, ctx: ctx, tx: tx, record: record}
	for i := range record.Resources {
		if r := &record.Resources[i]; r.Custom != nil && r.Custom.Request != nil {
			if err = step.settle(r, last); err != nil {
				return nil, err
			}
		}
	}
	if err = step.settleInstance(last); err != nil {
		return nil, err
	}
	if abandon {
		if err = step.abandon(); err != nil {
			return nil, err
		}
	}
	call, err := step.next()
	if err != nil {
		return nil, err
	}
	if !step.removed {
		if err = step.save(); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err == nil && len(step.record.Resources) == 0 {
		s.instanceAttempts.Delete(id)
	}
	return call, err
}

type stackRowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func stackByID(ctx context.Context, query stackRowQuery, id string) (*StackRecord, error) {
	var document string
	err := query.QueryRowContext(ctx, "SELECT document FROM aws_cfn_stacks WHERE id=?", id).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record StackRecord
	if err = json.Unmarshal([]byte(document), &record); err != nil {
		return nil, err
	}
	return &record, nil
}

// stackStep is one transaction of a driver.
type stackStep struct {
	s       *StackStore
	ctx     context.Context
	tx      *sql.Tx
	record  *StackRecord
	removed bool // the row of the stack is gone
}

var errStackDocument = errors.New("The saved state of the stack exceeds 16 MiB.")

func (step *stackStep) save() error {
	document, err := json.Marshal(step.record)
	if err != nil {
		return err
	}
	if len(document) > stackDocumentBytes {
		return errStackDocument
	}
	if err = changedOneRow(step.tx.ExecContext(step.ctx, "UPDATE aws_cfn_stacks SET document=? WHERE id=?", string(document), step.record.ID)); err != nil {
		return err
	}
	_, err = step.tx.ExecContext(step.ctx, `DELETE FROM aws_cfn_events WHERE stack_id=? AND sequence<=(SELECT sequence FROM aws_cfn_events WHERE stack_id=? ORDER BY sequence DESC LIMIT 1 OFFSET ?)`, step.record.ID, step.record.ID, stackEventLimit)
	return err
}

func changedOneRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errors.New("stack state was not recorded"))
	}
	return nil
}

func (step *stackStep) event(r *StackResource, status, reason string) error {
	return appendStackEventReason(step.tx, *step.record, r, status, stackReason(reason))
}

// become changes the state of the stack and says why.
func (step *stackStep) become(status, reason string) error {
	step.record.Status, step.record.StatusReason = status, stackReason(reason)
	return step.event(nil, status, reason)
}

// abandon drops what a removal does not read and starts it. The limits of the
// values keep every document small enough, so this is only the way out of a state
// that they did not foresee: a stack that cannot be saved must not stay as it is.
func (step *stackStep) abandon() error {
	record := step.record
	record.Outputs, record.Deferred = map[string]string{}, nil
	for i := range record.Resources {
		if custom := record.Resources[i].Custom; custom != nil {
			custom.Declared, custom.Attributes = nil, nil
		}
	}
	if record.Status != "CREATE_IN_PROGRESS" {
		return nil
	}
	return step.become("ROLLBACK_IN_PROGRESS", errStackDocument.Error())
}

// settle consumes the answer of the request in flight, or ends the request.
func (step *stackStep) settle(r *StackResource, last stackRun) error {
	custom, ref := r.Custom, *r.Custom.Request
	saved, err := step.s.callbacks.Inspect(step.ctx, step.tx, ref)
	if err != nil {
		return err
	}
	if saved.State == cfncallback.Pending {
		if err = step.s.callbacks.Cancel(step.ctx, step.tx, ref); err != nil {
			return err
		}
	}
	if err = step.s.callbacks.Retire(step.ctx, step.tx, ref); err != nil {
		return err
	}
	custom.Request = nil
	answer, attributes := readCustomAnswer(saved.Response)
	reason := last.reason
	switch saved.State {
	case cfncallback.Failed:
		reason = "The function answered FAILED: " + answer.Reason
	case cfncallback.Cancelled:
		reason = "DeleteStack cancelled the request."
	case cfncallback.Expired:
		if last.started {
			reason = fmt.Sprintf("The function did not answer within %d seconds.", custom.Timeout)
		} else if !last.interrupted {
			reason = "The function did not start within one hour."
		}
	}
	if saved.Type == "Delete" {
		switch {
		case saved.State == cfncallback.Succeeded:
			if err := confirmStackS3Delete(step.tx, saved.Request); err != nil {
				return err
			}
			custom.State = customGone
			return step.event(r, "DELETE_COMPLETE", "")
		case last.interrupted && saved.Response == nil:
			return nil // Delete is sent again with a new request ID.
		}
		return step.removalFailed(r, reason)
	}
	r.PhysicalID = answer.PhysicalResourceId
	if saved.State == cfncallback.Succeeded {
		custom.State, custom.Attributes, custom.NoEcho = customComplete, attributes, answer.NoEcho
		return step.event(r, "CREATE_COMPLETE", "")
	}
	return step.createFailed(r, reason, last.started || last.interrupted)
}

// createFailed starts the rollback. A function that got the request may have
// done a part of its work, so it still gets a Delete request, for an ID chosen
// here if it gave none. One that never got it has nothing to delete.
func (step *stackStep) createFailed(r *StackResource, reason string, called bool) error {
	r.Custom.State = customGone
	if called {
		r.Custom.State = customFailed
		if r.PhysicalID == "" {
			sum := sha256.Sum256([]byte(step.record.ID + "\x00" + r.LogicalID))
			r.PhysicalID = step.record.Name + "-" + r.LogicalID + "-" + hex.EncodeToString(sum[:6])
		}
	}
	return step.creationFailed(r, reason)
}

func (step *stackStep) creationFailed(r *StackResource, reason string) error {
	if err := step.event(r, "CREATE_FAILED", reason); err != nil || step.record.Status != "CREATE_IN_PROGRESS" {
		return err
	}
	return step.become("ROLLBACK_IN_PROGRESS", "The following resource failed to create: "+r.LogicalID+".")
}

// removalFailed leaves the stack for its owner: DeleteStack tries again.
func (step *stackStep) removalFailed(r *StackResource, reason string) error {
	if r != nil {
		if err := step.event(r, "DELETE_FAILED", reason); err != nil {
			return err
		}
		reason = "The following resource failed to delete: " + r.LogicalID + "."
	}
	status := "DELETE_FAILED"
	if step.record.Status == "ROLLBACK_IN_PROGRESS" {
		status = "ROLLBACK_FAILED"
	}
	return step.become(status, reason)
}

// next chooses the next call, or finishes the stack: the custom resources in
// their order, then the instance, and the reverse for a removal.
func (step *stackStep) next() (*stackWork, error) {
	record := step.record
	for i := range record.Resources {
		r := &record.Resources[i]
		if record.Status != "CREATE_IN_PROGRESS" || r.Custom == nil || r.Custom.State != "" {
			continue
		}
		call, refused, err := step.request(r, "Create")
		if err != nil || refused == "" {
			return call, err
		}
		if err = step.createFailed(r, refused, false); err != nil {
			return nil, err
		}
	}
	instance := record.instance()
	if instance != nil && instance.Launch == "" && record.Status == "CREATE_IN_PROGRESS" {
		if call, err := step.startInstance(instance); call != nil || err != nil {
			return call, err
		}
	}
	if record.Status == "CREATE_IN_PROGRESS" {
		if err := record.finishOutputs(); err != nil {
			record.Outputs = map[string]string{}
			if err = step.become("ROLLBACK_IN_PROGRESS", err.Error()+"."); err != nil {
				return nil, err
			}
		} else {
			return nil, step.become("CREATE_COMPLETE", "")
		}
	}
	if instance.holdsNetwork() && unfinished(*record) {
		return &stackWork{instance: &stackInstanceCall{record: *record}}, nil
	}
	for i := len(record.Resources) - 1; i >= 0 && unfinished(*record); i-- {
		r := &record.Resources[i]
		if r.Custom == nil || r.Custom.State == "" || r.Custom.State == customGone {
			continue
		}
		if r.Retain {
			r.Custom.State = customGone
			if err := step.event(r, "DELETE_SKIPPED", ""); err != nil {
				return nil, err
			}
			continue
		}
		call, refused, err := step.request(r, "Delete")
		if err != nil || refused == "" {
			return call, err
		}
		if err = step.removalFailed(r, refused); err != nil {
			return nil, err
		}
	}
	if !unfinished(*record) {
		return nil, nil
	}
	return nil, step.remove()
}

// remove deletes the native resources once no function has to run any more. A
// refusal keeps all of them and stays visible in the state of the stack.
func (step *stackStep) remove() error {
	if _, err := step.tx.ExecContext(step.ctx, "SAVEPOINT stack_removal"); err != nil {
		return err
	}
	failure := step.removeNative()
	if failure != nil {
		if _, err := step.tx.ExecContext(step.ctx, "ROLLBACK TO stack_removal"); err != nil {
			return errors.Join(failure, err)
		}
	}
	if _, err := step.tx.ExecContext(step.ctx, "RELEASE stack_removal"); err != nil {
		return err
	}
	var refusal ssmFailure
	switch {
	case errors.As(failure, &refusal):
		return step.removalFailed(nil, refusal.message)
	case failure != nil && step.ctx.Err() == nil:
		return step.removalFailed(nil, "The simulator could not remove the native resources of the stack.")
	case failure != nil:
		return failure
	case step.record.Status == "DELETE_IN_PROGRESS":
		step.removed, step.record.Resources = true, nil
		return nil
	}
	reason := step.record.StatusReason
	step.record.Resources, step.record.Deferred = nil, nil
	return step.become("ROLLBACK_COMPLETE", reason)
}

func (step *stackStep) removeNative() error {
	if step.record.Status == "DELETE_IN_PROGRESS" {
		return step.s.removeStack(step.ctx, step.tx, *step.record)
	}
	retired, err := removeStackResources(step.ctx, step.tx, *step.record)
	if err != nil {
		return err
	}
	return checkStackRemoved(step.ctx, step.tx, *step.record, retired)
}

// request saves one request before its function runs. refused says why the
// function cannot run at all.
func (step *stackStep) request(r *StackResource, kind string) (call *stackWork, refused string, err error) {
	custom := r.Custom
	status := map[string]string{"Create": "CREATE_IN_PROGRESS", "Delete": "DELETE_IN_PROGRESS"}[kind]
	if err = step.event(r, status, ""); err != nil {
		return nil, "", err
	}
	function, err := lambdaSavedFunction(step.ctx, step.tx, step.record.Region, strings.TrimPrefix(custom.Function, lambdaARN(step.record.Region, "")))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "The function of ServiceToken does not exist.", nil
	}
	if errors.Is(err, errSavedFunction) { // Trying again cannot repair it.
		return nil, "The saved function of ServiceToken is corrupt.", nil
	}
	if err != nil {
		return nil, "", err
	}
	var refusal ssmFailure
	var corrupt *time.ParseError
	if err = iamExecutionRole(step.ctx, step.tx, function.Role); errors.As(err, &refusal) {
		return nil, "The function cannot use its execution role: " + refusal.message, nil
	} else if errors.As(err, &corrupt) {
		return nil, "The saved execution role of the function is corrupt.", nil
	} else if err != nil {
		return nil, "", err
	}
	if kind == "Create" {
		resolved, err := step.record.resolveDeferred(custom.Declared, false, stackCustomPropertyBytes)
		if errors.Is(err, errStackValues) {
			return nil, "The resolved properties exceed 192 KiB, or all values of the stack 4 MiB.", nil
		}
		if err != nil {
			return nil, "The properties cannot be resolved: " + err.Error() + ".", nil
		}
		r.Properties = object(resolved)
	}
	properties, err := json.Marshal(r.Properties)
	if err != nil {
		return nil, "", err
	}
	request := cfncallback.Request{
		Ref:  cfncallback.Ref{StackID: step.record.ID, RequestID: rand.Text(), InvocationID: rand.Text()},
		Type: kind, LogicalID: r.LogicalID, PhysicalID: r.PhysicalID,
		Deadline: time.Now().Add(stackStartLimit),
	}
	sink, err := step.s.callbacks.Issue(step.ctx, step.tx, request)
	if errors.Is(err, cfncallback.ErrInvalid) || errors.Is(err, cfncallback.ErrCannotIssue) {
		return nil, "The request cannot be saved: " + err.Error() + ".", nil
	}
	if err != nil {
		return nil, "", err
	}
	wire := map[string]any{"RequestType": kind, "ResponseURL": sink.ResponseURL(), "StackId": request.StackID, "RequestId": request.RequestID,
		"ResourceType": r.Type, "LogicalResourceId": r.LogicalID, "ResourceProperties": json.RawMessage(properties)}
	if r.PhysicalID != "" {
		wire["PhysicalResourceId"] = r.PhysicalID
	}
	event, err := json.Marshal(wire)
	if err != nil {
		return nil, "", err
	}
	custom.Request = &request.Ref
	return &stackWork{function: function, limit: time.Duration(custom.Timeout) * time.Second, event: event, sink: sink, request: request}, "", nil
}

// retainStackCustom marks the resources whose Delete request DeleteStack should
// skip: the way out when a function cannot answer any more. The simulator keeps
// no native resource without its stack, so it refuses to retain one here.
func retainStackCustom(record StackRecord, names []string) error {
	if len(names) > 0 && record.Status != "DELETE_FAILED" {
		return ssmFailure{"ValidationError", "RetainResources requires a stack in the DELETE_FAILED state."}
	}
	for _, name := range names {
		i := slices.IndexFunc(record.Resources, func(r StackResource) bool { return r.LogicalID == name && r.Custom != nil })
		if i < 0 {
			return ssmFailure{"ValidationError", "RetainResources names " + name + ", which is not a custom resource of the stack. The simulator can retain only custom resources."}
		}
		record.Resources[i].Retain = true
	}
	return nil
}

// beginStackDelete accepts DeleteStack for a stack with custom resources and
// commits. The driver sends the Delete requests, so the caller polls the stack.
func (s *StackStore) beginStackDelete(ctx context.Context, tx *sql.Tx, record StackRecord) error {
	if record.Status == "DELETE_IN_PROGRESS" {
		return tx.Commit() // Only the token of this request is new.
	}
	step := stackStep{s: s, ctx: ctx, tx: tx, record: &record}
	var creating *cfncallback.Ref
	for _, r := range record.Resources {
		if r.Custom == nil || r.Custom.Request == nil || r.Custom.State != "" {
			continue // A Delete request of a rollback goes on.
		}
		creating = r.Custom.Request
		// An answer that came first stays valid; a later one is refused.
		if err := s.callbacks.Cancel(ctx, tx, *r.Custom.Request); err != nil && !errors.Is(err, cfncallback.ErrNotPending) {
			return err
		}
	}
	if err := step.become("DELETE_IN_PROGRESS", ""); err != nil {
		return err
	}
	if err := step.save(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if creating != nil {
		s.driver.stop(*creating)
	}
	s.revokeStackInstance(record)
	s.driver.notify()
	return nil
}
