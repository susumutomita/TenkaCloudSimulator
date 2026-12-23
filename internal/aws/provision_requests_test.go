package aws

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const requestPool = "us-east-1_Abc123"

// message returns a request of the prepared template as the queue holds it.
func (f *fakeEmulator) message(t *testing.T, request map[string]any) string {
	t.Helper()
	request["ResponseURL"], request["StackId"] = "https://"+f.server.Listener.Addr().String()+"/answer", testStack
	data, err := json.Marshal(sealed(request))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f *fakeEmulator) updateMFA(t *testing.T, id, mode string) string {
	t.Helper()
	return f.message(t, map[string]any{"RequestType": "Update", "RequestId": id, "LogicalResourceId": "PoolTenkaMfa", "PhysicalResourceId": requestPool + "|mfa", "ResourceType": provision.MFAType,
		"ResourceProperties": map[string]any{"UserPoolId": requestPool, "MfaConfiguration": mode}, "OldResourceProperties": map[string]any{"UserPoolId": requestPool, "MfaConfiguration": "OFF"}})
}

func (f *fakeEmulator) deployment(t *testing.T, id string, properties map[string]any) string {
	t.Helper()
	return f.message(t, map[string]any{"RequestType": "Create", "RequestId": id, "LogicalResourceId": "Deploy", "ResourceType": provision.DeploymentType, "ResourceProperties": properties})
}

func (f *fakeEmulator) holdsPool(status string) {
	f.resources["Pool"] = listed("AWS::Cognito::UserPool", "UPDATE_COMPLETE", requestPool)
	f.resources["PoolTenkaMfa"] = listed(provision.MFAType, status, requestPool+"|mfa")
}

// until waits for a state of the fake emulator.
func (f *fakeEmulator) until(t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); ; time.Sleep(2 * time.Millisecond) {
		f.mu.Lock()
		reached, answers := done(), fmt.Sprintf("%+v", f.answers)
		f.mu.Unlock()
		if reached {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no result in %v, answers %s", what, limit, answers)
		}
	}
}

// open starts the worker of the region with messages in its queue.
func (s *deploymentStage) open(t *testing.T, messages ...string) {
	t.Helper()
	s.mu.Lock()
	s.messages = messages
	s.mu.Unlock()
	if err := s.channel.open(t.Context(), "us-east-1"); err != nil {
		t.Fatal(err)
	}
}

func TestAnAnswerArrivesBeforeTheStackGivesUp(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.pending = 1 << 30 // The invalidation never ends.
	s.failing["PUT /answer"] = 2
	begun := time.Now()
	s.open(t, s.deployment(t, "slow", deploymentProperties("ServiceTimeout", "3")))
	s.until(t, 3*time.Second-100*time.Millisecond, "a slow deployment", func() bool { return len(s.removed) == 1 })
	if got := s.answers[0]; got.Status != "FAILED" || !strings.Contains(got.Reason, "did not finish in time") || s.called("PUT /answer") != 3 {
		t.Errorf("after %v: %+v, calls %v", time.Since(begun), got, s.calls)
	}
}

func TestARequestThatComesTooLateDoesNoWork(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	body, err := s.channel.result(t.Context(), "us-east-1", customRequest{RequestType: "Create", StackId: testStack, RequestId: "r", LogicalResourceId: "Deploy", ResourceType: provision.DeploymentType,
		ResourceProperties: sealedProperties(t, provision.DeploymentType, "Deploy", map[string]any{"ServiceTimeout": "60"}), sent: time.Now().Add(-time.Minute)}, []byte("late"))
	if err != nil || !strings.Contains(string(body), "ServiceTimeout: too little time") || len(s.calls) != 0 {
		t.Errorf("%s %v, calls %v", body, err, s.calls)
	}
}

// The shortest ServiceTimeout is one second. The pause that the emulator needs
// is half of it.
func TestAnAnswerMeetsAShortTimeout(t *testing.T) {
	hang := func(s *deploymentStage) {
		first := true
		s.instead("PUT /answer", func(_ http.ResponseWriter, r *http.Request) bool {
			if !first {
				return false
			}
			first = false
			s.mu.Unlock()
			left(t, r)
			s.mu.Lock()
			return true
		})
	}
	for name, test := range map[string]struct {
		seconds int
		prepare func(*deploymentStage)
		status  string
		puts    int // at least
	}{
		"no work":                      {1, nil, "SUCCESS", 1},
		"a pause longer than the time": {2, func(s *deploymentStage) { s.channel.pause = 5 * time.Second }, "SUCCESS", 1},
		"a failed attempt":             {1, func(s *deploymentStage) { s.failing["PUT /answer"] = 1 }, "SUCCESS", 2},
		"an attempt that hangs":        {2, hang, "SUCCESS", 2},
		"a newer slow request": {1, func(s *deploymentStage) {
			slow := &channelWork{sent: time.Now().Add(time.Minute), stop: func() { t.Error("an earlier request ended a later one") }, done: make(chan struct{})}
			s.channel.active[testStack+" PoolTenkaMfa"] = []*channelWork{slow}
		}, "FAILED", 1},
		"a newer slow request and an attempt that hangs": {2, func(s *deploymentStage) {
			s.channel.active[testStack+" PoolTenkaMfa"] = []*channelWork{{sent: time.Now().Add(time.Minute), done: make(chan struct{})}}
			hang(s)
		}, "FAILED", 2},
	} {
		s := newDeploymentStage(t)
		s.channel.pause = answerPause
		if test.prepare != nil {
			test.prepare(s)
		}
		message := []byte(s.message(t, map[string]any{"RequestType": "Delete", "RequestId": "r", "LogicalResourceId": "PoolTenkaMfa", "PhysicalResourceId": "p", "ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"ServiceTimeout": test.seconds}}))
		sent := time.Now()
		err := s.channel.answer(t.Context(), "us-east-1", sent, message)
		took := time.Since(sent)
		if err != nil || len(s.answers) == 0 || s.answers[0].Status != test.status || s.called("PUT /answer") < test.puts || took >= time.Duration(test.seconds)*time.Second || took < answerPause-20*time.Millisecond {
			t.Errorf("%s: %v %+v after %v and %d attempts", name, err, s.answers, took, s.called("PUT /answer"))
		}
	}
}

// The first copy gives the only answer. Another copy does not outlast the stack.
func TestACopyWaitsOnlyAsLongAsTheStack(t *testing.T) {
	s := newDeploymentStage(t)
	message := []byte(s.message(t, map[string]any{"RequestType": "Delete", "RequestId": "r", "LogicalResourceId": "PoolTenkaMfa", "PhysicalResourceId": "p", "ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"ServiceTimeout": "1"}}))
	s.channel.requests[sha256.Sum256(message)] = &channelWork{done: make(chan struct{})}
	begun := time.Now()
	if err := s.channel.answer(t.Context(), "us-east-1", begun, message); err != nil || len(s.answers) != 0 || time.Since(begun) < 900*time.Millisecond || time.Since(begun) > 3*time.Second {
		t.Errorf("%v %+v after %v", err, s.answers, time.Since(begun))
	}
}

func TestASlowRequestKeepsNoOtherOneWaiting(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.holdsPool("UPDATE_IN_PROGRESS")
	s.pending, s.channel.hidden = 1<<30, 30*time.Millisecond
	s.open(t, s.deployment(t, "slow", deploymentProperties()), s.updateMFA(t, "quick", "ON"))
	s.until(t, 5*time.Second, "a quick request", func() bool { return len(s.removed) == 1 })
	if got := s.answers[0]; got.RequestId != "quick" || got.Status != "SUCCESS" || s.mfa != "ON" {
		t.Errorf("%+v", got)
	}
	// The queue shows the message of the slow request to no other reader.
	s.until(t, 5*time.Second, "a renewed message", func() bool { return len(s.hidden) >= 2 })
	s.channel.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hidden[0] != channelHidden.Seconds() {
		t.Errorf("hidden for %v", s.hidden)
	}
	if len(s.answers) != 1 || len(s.removed) != 1 || len(s.channel.requests) != 1 {
		t.Errorf("a stop ended the slow request: %+v, deleted %v, kept %d", s.answers, s.removed, len(s.channel.requests))
	}
}

// The queue can deliver a message twice, also after the first copy is gone.
func TestCopiesOfARequestShareItsWork(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.pending = 1 << 30
	message := s.deployment(t, "one", deploymentProperties())
	s.open(t, message, message)
	s.until(t, 5*time.Second, "the work", func() bool { return len(s.started) != 0 && s.receipts == 2 })
	s.mu.Lock()
	s.pending = 0
	s.mu.Unlock()
	s.until(t, 5*time.Second, "both copies", func() bool { return len(s.removed) == 2 })
	s.mu.Lock()
	s.messages = []string{message}
	s.mu.Unlock()
	s.until(t, 5*time.Second, "a third copy", func() bool { return len(s.removed) == 3 })
	if len(s.started) != 1 || len(s.paths) != 2 || !reflect.DeepEqual(s.answers[0], s.answers[1]) || !reflect.DeepEqual(s.answers[0], s.answers[2]) || s.answers[0].Status != "SUCCESS" {
		t.Errorf("invalidations %q, writes %q, answers %+v", s.started, s.paths, s.answers)
	}
	s.mu.Lock()
	s.messages = []string{s.deployment(t, "two", deploymentProperties())}
	s.mu.Unlock()
	s.until(t, 5*time.Second, "a new request", func() bool { return len(s.removed) == 4 })
	if len(s.started) != 2 || s.answers[3].RequestId != "two" {
		t.Errorf("a new request got an old answer: %q %+v", s.started, s.answers[3])
	}
}

// A copy must not take the end of the simulator for an answer.
func TestACopyOfAStoppedRequestHasNoAnswer(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.pending = 1 << 30
	message := []byte(s.deployment(t, "one", deploymentProperties()))
	first, stop := context.WithCancel(t.Context())
	results := make(chan error, 1)
	go func() { results <- s.channel.answer(first, "us-east-1", time.Now(), message) }()
	s.until(t, 5*time.Second, "the work", func() bool { return len(s.started) == 1 })
	s.channel.mu.Lock()
	work := s.channel.requests[sha256.Sum256(message)]
	s.channel.mu.Unlock()
	stop()
	if err := soon(t, "the stopped request", results); err == nil || work == nil || work.body != nil || len(s.answers) != 0 || len(s.channel.requests) != 0 {
		t.Fatalf("%v, work %+v, answers %+v", err, work, s.answers)
	}
	// The copy found this work before it stopped.
	s.channel.requests[sha256.Sum256(message)] = work
	go func() { results <- s.channel.answer(t.Context(), "us-east-1", time.Now(), message) }()
	if err := soon(t, "the copy", results); err == nil || len(s.answers) != 0 {
		t.Errorf("%v, answers %+v", err, s.answers)
	}
}

func TestAnswersAreKeptForALimitedTime(t *testing.T) {
	channel := newProvisionChannel(nil)
	now := time.Now()
	id := func(i int) [sha256.Size]byte { return sha256.Sum256(fmt.Append(nil, i)) }
	keep := func(i int, work channelWork) bool { return channel.keep(id(i), &work) }
	if !keep(0, channelWork{expiry: now.Add(-time.Second), body: []byte("ended")}) || !keep(1, channelWork{expiry: now.Add(-time.Second)}) || // The second one still works.
		!keep(2, channelWork{expiry: now.Add(time.Minute), body: []byte("in the queue")}) || !keep(3, channelWork{expiry: now.Add(2 * time.Minute), body: []byte("deleted"), deleted: true}) {
		t.Fatal("no room for the first answers")
	}
	if len(channel.requests) != 3 || channel.requests[id(0)] != nil {
		t.Fatalf("kept %v", channel.requests)
	}
	for i := 4; i <= channelRequests; i++ {
		if !keep(i, channelWork{expiry: now.Add(time.Hour), body: []byte("later"), deleted: i == 4}) {
			t.Fatalf("no room for the answer %d", i)
		}
	}
	for i := channelRequests + 1; i < channelRequests+3; i++ {
		if !keep(i, channelWork{expiry: now.Add(time.Second), body: []byte("in the queue")}) || len(channel.requests) != channelRequests || channel.requests[id(3)] != nil || (channel.requests[id(4)] == nil) != (i == channelRequests+2) {
			t.Errorf("the request %d: %d are kept", i, len(channel.requests))
		}
	}
	// The queue can deliver every other message again.
	if keep(channelRequests+3, channelWork{}) || len(channel.requests) != channelRequests || channel.requests[id(1)] == nil || channel.requests[id(2)] == nil {
		t.Errorf("an answer was lost, %d are kept", len(channel.requests))
	}
}

// The loss of a deletion must not repeat the work, however many other requests
// arrive before the queue delivers the message again.
func TestAnAnswerIsKeptWhileTheQueueHoldsItsMessage(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.failing["DeleteMessage"] = 1
	first, second := s.deployment(t, "first", deploymentProperties("ServiceTimeout", "120")), s.deployment(t, "second", deploymentProperties())
	s.open(t, first)
	s.until(t, 5*time.Second, "a lost deletion", func() bool { return s.failing["DeleteMessage"] == 0 })
	s.channel.mu.Lock()
	for i := range channelRequests - 1 {
		s.channel.requests[sha256.Sum256(fmt.Append(nil, i))] = &channelWork{expiry: time.Now().Add(time.Hour), body: []byte("other")}
	}
	s.channel.mu.Unlock()
	if err := s.channel.answer(t.Context(), "us-east-1", time.Now(), []byte(second)); err == nil || len(s.answers) != 1 || len(s.started) != 1 || s.channel.count() != 0 {
		t.Fatalf("a request without room: %v, answers %+v, invalidations %q", err, s.answers, s.started)
	}
	deliver := func(message string, receipts int) {
		t.Helper()
		s.mu.Lock()
		s.messages = []string{message}
		s.mu.Unlock()
		s.until(t, 5*time.Second, "another delivery", func() bool {
			s.channel.mu.Lock()
			defer s.channel.mu.Unlock()
			work := s.channel.requests[sha256.Sum256([]byte(message))]
			return len(s.removed) == receipts && work != nil && work.deleted
		})
	}
	deliver(first, 1)
	if len(s.started) != 1 || len(s.paths) != 2 || !reflect.DeepEqual(s.answers[0], s.answers[1]) || s.answers[0].Status != "SUCCESS" {
		t.Errorf("invalidations %q, writes %q, answers %+v", s.started, s.paths, s.answers)
	}
	deliver(second, 2)
	if len(s.started) != 2 || s.answers[2].RequestId != "second" || s.answers[2].Status != "SUCCESS" {
		t.Errorf("invalidations %q, answers %+v", s.started, s.answers)
	}
}

func TestALateRequestDoesNotUndoARollback(t *testing.T) {
	s := newDeploymentStage(t)
	s.resources = map[string]string{}
	s.holdsPool("UPDATE_COMPLETE")
	s.state = "UPDATE_ROLLBACK_IN_PROGRESS"
	forward := time.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	back := forward.Add(time.Second + 300*time.Microsecond)
	s.trail = []trailEvent{{int(forward.Sub(trailStart) / time.Second), trailCall("UpdateStack", "EmulatorOperator", `"responseElements":{"operationId":"update"}`)}}
	s.operations = []fakeOperation{{"rollback", "ROLLBACK", back, time.Time{}}, {"update", "UPDATE_STACK", forward, back}, {"older", "CREATE_STACK", forward.Add(-time.Hour), forward.Add(-time.Minute)}}
	answer := func(message string, sent time.Time) customResponse {
		t.Helper()
		s.answers = nil
		if err := s.channel.answer(t.Context(), "us-east-1", sent, []byte(message)); err != nil || len(s.answers) != 1 {
			t.Fatal(err, s.answers)
		}
		return s.answers[0]
	}
	// The queue counts whole milliseconds, so this time is before the start.
	if got := answer(s.updateMFA(t, "back", "OPTIONAL"), back.Truncate(time.Millisecond)); got.Status != "SUCCESS" || s.mfa != "OPTIONAL" {
		t.Fatalf("the rollback: %+v", got)
	}
	if got := answer(s.updateMFA(t, "forward", "ON"), forward.Add(5*time.Millisecond)); got.Status != "FAILED" || !strings.Contains(got.Reason, "does not belong") || s.mfa != "OPTIONAL" {
		t.Errorf("the update before it: %+v, MFA %s", got, s.mfa)
	}
}

// A stack that rolls back sends a request while the one before still runs.
func TestANewRequestEndsTheOneBefore(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.pending = 1 << 30
	ended := make(chan error, 1)
	go func() {
		ended <- s.channel.answer(t.Context(), "us-east-1", time.Now().Add(-time.Second), []byte(s.deployment(t, "forward", deploymentProperties())))
	}()
	s.until(t, 5*time.Second, "the first request", func() bool { return len(s.started) == 1 })
	s.mu.Lock()
	s.started = nil
	s.mu.Unlock()
	// A message from before the running one has to wait for it.
	early, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	if err := s.channel.answer(early, "us-east-1", time.Now().Add(-time.Minute), []byte(s.deployment(t, "early", deploymentProperties()))); err == nil || len(ended) != 0 {
		t.Fatalf("an earlier request ended a later one: %v", err)
	}
	waiting := make(chan error, 1)
	go func() {
		waiting <- s.channel.answer(t.Context(), "us-east-1", time.Now().Add(-time.Minute), []byte(s.deployment(t, "waiting", deploymentProperties())))
	}()
	for deadline := time.Now().Add(5 * time.Second); s.channel.count() != 2; time.Sleep(time.Millisecond) {
		if len(waiting) != 0 || time.Now().After(deadline) {
			t.Fatalf("the earlier request does not wait: %d are active, %d ended", s.channel.count(), len(waiting))
		}
	}
	if err := s.channel.answer(t.Context(), "us-east-1", time.Now(), []byte(s.deployment(t, "back", deploymentProperties("DistributionId", nil)))); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(soon(t, "the first request", ended), soon(t, "the waiting request", waiting)); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(s.answers, func(a, b customResponse) int { return strings.Compare(a.RequestId, b.RequestId) })
	if len(s.answers) != 3 || s.answers[0].RequestId != "back" || s.answers[0].Status != "SUCCESS" || s.answers[1].Status != "FAILED" || s.answers[2].Status != "FAILED" || len(s.started) != 0 || len(s.channel.active) != 0 {
		t.Errorf("%+v, still running %d", s.answers, len(s.channel.active))
	}
}

func (c *provisionChannel) count() (active int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, works := range c.active {
		active += len(works)
	}
	return active
}

// A request that gets no work cannot be the next one of its resource. The work for
// an earlier request goes on.
func TestARequestThatIsRefusedEndsNoWork(t *testing.T) {
	seal := map[string]any{"TenkaSeal": "forged"}
	for name, change := range map[string]map[string]any{
		"a forged seal":        {"ResourceProperties": seal},
		"no seal":              {"ResourceProperties": []string{}},
		"another stack's seal": {"ResourceProperties": sealed(map[string]any{"StackId": strings.Replace(testStack, "/s/", "/t/", 1), "ResourceType": provision.MFAType, "LogicalResourceId": "PoolTenkaMfa", "ResourceProperties": map[string]any{}})["ResourceProperties"]},
		"an unknown request":   {"RequestType": "Replace"},
		"no physical ID":       {"RequestType": "Delete"},
		"an unknown type":      {"ResourceType": "Custom::Own"},
		"a physical ID beyond": {"PhysicalResourceId": strings.Repeat("p", physicalLimit+1)},
	} {
		s := newDeploymentStage(t)
		ended := make(chan struct{})
		working := &channelWork{sent: time.Now().Add(-time.Second), stop: sync.OnceFunc(func() { t.Errorf("%s ended earlier work", name); close(ended) }), done: ended}
		s.channel.active[testStack+" PoolTenkaMfa"] = []*channelWork{working}
		request := map[string]any{"RequestType": "Create", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r2", "LogicalResourceId": "PoolTenkaMfa",
			"ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"UserPoolId": requestPool, "MfaConfiguration": "ON"}}
		maps.Copy(request, change)
		if got := s.send(t, request); got.Status != "FAILED" || len(s.channel.active[testStack+" PoolTenkaMfa"]) != 1 || s.called("SetUserPoolMfaConfig") != 0 {
			t.Errorf("%s: %+v, calls %v", name, got, s.calls)
		}
	}
}

func TestAWaitEndsWithTheLastCompleteAnswer(t *testing.T) {
	channel := &provisionChannel{patience: 200 * time.Millisecond}
	attempts := 0
	err := channel.poll(t.Context(), func(ctx context.Context) error {
		if attempts++; attempts == 1 {
			return errForeign
		}
		soon(t, "the end of an attempt", ctx.Done())
		return errUnread
	})
	if err != errForeign || attempts != 2 {
		t.Errorf("%v after %d attempts", err, attempts)
	}
}

func TestTheReadsOfAStackHaveAnEnd(t *testing.T) {
	events := func(text string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool {
			fmt.Fprintf(w, "<R><DescribeEventsResult><OperationEvents>%s</OperationEvents></DescribeEventsResult></R>", text)
			return true
		}
	}
	text := func(text string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool { _, _ = io.WriteString(w, text); return true }
	}
	failure := func(status int, code, message string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool {
			w.WriteHeader(status)
			fmt.Fprintf(w, "<R><Error><Code>%s</Code><Message>%s</Message></Error></R>", code, message)
			return true
		}
	}
	const status, operations = "<StackStatus>UPDATE_IN_PROGRESS</StackStatus>", "<LastOperations><member><OperationId>two</OperationId></member></LastOperations>"
	stack := func(fields string) func(http.ResponseWriter) bool {
		return text("<R><DescribeStacksResult><Stacks><member>" + fields + "</member></Stacks></DescribeStacksResult></R>")
	}
	for name, test := range map[string]struct {
		operation string
		answer    func(http.ResponseWriter) bool
	}{
		"no answer":          {"DescribeEvents", func(http.ResponseWriter) bool { time.Sleep(600 * time.Millisecond); return false }},
		"an error":           {"DescribeEvents", func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusServiceUnavailable); return true }},
		"no event":           {"DescribeEvents", events("")},
		"another operation":  {"DescribeEvents", events("<member><OperationId>one</OperationId><StartTime>2026-01-01T00:00:01Z</StartTime></member>")},
		"no start":           {"DescribeEvents", events("<member><OperationId>two</OperationId></member>")},
		"not XML":            {"DescribeEvents", text("x")},
		"half of the events": {"DescribeEvents", text("<R><DescribeEventsResult><OperationEvents><member><OperationId>two</OperationId><StartTime>2026-01-01T00:00:01Z</StartTime></member>")},
		"no operation":       {"DescribeStacks", stack(status)},
		"no status":          {"DescribeStacks", stack(operations)},
		"half of the stack":  {"DescribeStacks", text("<R><DescribeStacksResult><Stacks><member>" + status + operations)},
		"no resource":        {"DescribeStackResource", text("<R></R>")},
		"a failing server":   {"DescribeStackResource", failure(http.StatusInternalServerError, "ValidationError", "Resource does not exist")},
		"another error":      {"DescribeStackResource", failure(http.StatusBadRequest, "AccessDenied", "Resource does not exist")},
		"another reason":     {"DescribeStackResource", failure(http.StatusBadRequest, "ValidationError", "the name is too long")},
	} {
		s := newDeploymentStage(t)
		s.resources = map[string]string{}
		s.holdsPool("UPDATE_IN_PROGRESS")
		s.channel.patience = 300 * time.Millisecond
		s.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			return operation == test.operation && test.answer(w)
		}
		begun := time.Now()
		body, err := s.channel.result(t.Context(), "us-east-1", customRequest{RequestType: "Update", StackId: testStack, RequestId: "r", LogicalResourceId: "PoolTenkaMfa", PhysicalResourceId: "p", ResourceType: provision.MFAType,
			ResourceProperties: sealedProperties(t, provision.MFAType, "PoolTenkaMfa", map[string]any{"UserPoolId": requestPool, "MfaConfiguration": "ON"}), sent: time.Now()}, []byte(name))
		if err != nil || !strings.Contains(string(body), "cannot be checked") || time.Since(begun) > 10*time.Second || s.mfa != "" {
			t.Errorf("%s: %s %v after %v", name, body, err, time.Since(begun))
		}
	}
}

func sealedProperties(t *testing.T, kind, logical string, properties map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(sealed(map[string]any{"StackId": testStack, "ResourceType": kind, "LogicalResourceId": logical, "ResourceProperties": properties})["ResourceProperties"])
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// CloudFormation deletes the resource that a failed creation names, and keeps
// the one that a failed update names.
func TestAFailedChangeNamesTheResourceThatStays(t *testing.T) {
	for kind, want := range map[string][2]string{"Create": {"", requestPool + "|mfa"}, "Update": {"us-east-1_Before|mfa", "us-east-1_Before|mfa"}} {
		s := newDeploymentStage(t)
		s.holdsPoolOnly("UPDATE_IN_PROGRESS")
		s.status["SetUserPoolMfaConfig"] = http.StatusBadRequest
		body, err := s.channel.result(t.Context(), "us-east-1", customRequest{RequestType: kind, StackId: testStack, RequestId: "r", LogicalResourceId: "PoolTenkaMfa", PhysicalResourceId: want[0], ResourceType: provision.MFAType,
			ResourceProperties: sealedProperties(t, provision.MFAType, "PoolTenkaMfa", map[string]any{"UserPoolId": requestPool, "MfaConfiguration": "ON"}), sent: time.Now()}, []byte(kind))
		var got customResponse
		if err != nil || json.Unmarshal(body, &got) != nil || got.Status != "FAILED" || got.PhysicalResourceId != want[1] || s.called("SetUserPoolMfaConfig") != 1 {
			t.Errorf("%s: %+v %v", kind, got, err)
		}
	}
}

func TestEveryAnswerFitsWithItsIDs(t *testing.T) {
	s := newDeploymentStage(t)
	s.holdsPoolOnly("UPDATE_IN_PROGRESS")
	result := func(physical, id, mode string) (customResponse, int, error) {
		t.Helper()
		body, err := s.channel.result(t.Context(), "us-east-1", customRequest{RequestType: "Update", StackId: testStack, RequestId: id, LogicalResourceId: "PoolTenkaMfa", PhysicalResourceId: physical, ResourceType: provision.MFAType,
			ResourceProperties: sealedProperties(t, provision.MFAType, "PoolTenkaMfa", map[string]any{"UserPoolId": requestPool, "MfaConfiguration": mode}), sent: time.Now()}, []byte(physical+id+mode))
		var got customResponse
		if err == nil {
			err = json.Unmarshal(body, &got)
		}
		return got, len(body), err
	}
	// The escapes for HTML would make this ID six times as long.
	if got, size, err := result(strings.Repeat("<", physicalLimit), "r", "MAYBE"); err != nil || got.Status != "FAILED" || got.PhysicalResourceId != strings.Repeat("<", physicalLimit) || size > answerLimit {
		t.Errorf("%d bytes, %v %+v", size, err, got)
	}
	calls := len(s.calls)
	for name, ids := range map[string][2]string{"a long physical ID": {strings.Repeat("a", physicalLimit+1), "r"}, "quotes": {strings.Repeat(`"`, physicalLimit), strings.Repeat(`"`, 600)}} {
		if got, size, err := result(ids[0], ids[1], "ON"); err != nil || got.Status != "FAILED" || !strings.Contains(got.Reason, "IDs of the request") || got.PhysicalResourceId != ids[0] || size > answerLimit || len(s.calls) != calls {
			t.Errorf("%s: %d bytes, %v %+v", name, size, err, got)
		}
	}
	if _, _, err := result("p", strings.Repeat("a", answerLimit), "ON"); err != errNoAnswer || len(s.calls) != calls {
		t.Errorf("no room for an answer: %v", err)
	}
	if err := s.channel.answer(t.Context(), "us-east-1", time.Now(), []byte(s.updateMFA(t, strings.Repeat("a", answerLimit), "ON"))); err != nil || len(s.answers) != 0 {
		t.Errorf("no room for an answer: %v %v", err, s.answers)
	}
	// The reason gets shorter where the IDs need the room.
	body, err := customResponse{PhysicalResourceId: strings.Repeat(`"`, physicalLimit), RequestId: strings.Repeat("a", 1500)}.refuse(provision.NewFault(answers, "", provision.Word(strings.Repeat("é", reasonLimit))))
	if err != nil || len(body) > answerLimit || !strings.Contains(string(body), "Simulator: CustomResource failed: éé") {
		t.Errorf("%d bytes, %v", len(body), err)
	}
	// A result that is too long leaves the resource with the ID it had.
	s.during("UPDATE_IN_PROGRESS")
	long := deploymentProperties("DestinationBucketArn", strings.Repeat("a", answerLimit), "RetainOnDelete", "true")
	if got := s.ask(t, "Update", long, long); got.Status != "FAILED" || got.PhysicalResourceId != createdAs(t, long) {
		t.Errorf("%+v", got)
	}
}

func (s *deploymentStage) holdsPoolOnly(status string) {
	s.resources = map[string]string{}
	s.holdsPool(status)
}

func TestATargetWithALongIDGetsNoTags(t *testing.T) {
	s := newDeploymentStage(t)
	for length, want := range map[int]string{physicalLimit - len("|tags"): "SUCCESS", physicalLimit - len("|tags") + 1: "FAILED"} {
		target := strings.Repeat("t", length-len("|d|n")) + "|d|n"
		s.resources = map[string]string{"Scale": listed(provision.TargetType, "CREATE_COMPLETE", target), "ScaleTenkaTags": listed(provision.TagsType, "CREATE_IN_PROGRESS", "")}
		s.scaling = nil
		got := s.send(t, map[string]any{"RequestType": "Create", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": fmt.Sprint(length), "LogicalResourceId": "ScaleTenkaTags", "ResourceType": provision.TagsType,
			"ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}}}})
		if got.Status != want || want == "SUCCESS" && got.PhysicalResourceId != target+"|tags" || want == "FAILED" && len(s.scaling) != 0 {
			t.Errorf("%d bytes: %s %s, calls %v", length, got.Status, got.Reason, s.scaling)
		}
	}
}

// Without an answer, nobody knows whether the tags have to go. No later update
// would remove them.
func TestTagsThatNobodyCanCheckFailTheDeletion(t *testing.T) {
	const target = "table/t|dynamodb:table:WriteCapacityUnits|dynamodb"
	scale := testTemplate(`"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"MaxCapacity":2}}`)
	for name, test := range map[string]struct {
		operation string
		failures  int
		template  string
		status    string
	}{
		"a resource read fails once": {"DescribeStackResource", 1, scale, "SUCCESS"}, "every resource read fails": {"DescribeStackResource", 1 << 20, scale, "FAILED"},
		"an event read fails once": {"DescribeEvents", 1, scale, "SUCCESS"}, "every event read fails": {"DescribeEvents", 1 << 20, scale, "FAILED"},
		"a template read fails once": {"GetTemplate", 1, scale, "SUCCESS"}, "every template read fails": {"GetTemplate", 1 << 20, scale, "FAILED"},
		"every stack read fails": {"DescribeStacks", 1 << 20, scale, "FAILED"}, "no template": {"", 0, "x", "FAILED"},
	} {
		s := newDeploymentStage(t)
		s.resources = map[string]string{"Scale": listed(provision.TargetType, "UPDATE_COMPLETE", target), "ScaleTenkaTags": listed(provision.TagsType, "DELETE_IN_PROGRESS", target+"|tags")}
		s.template, s.failing[test.operation], s.tagged = test.template, test.failures, map[string]string{"a": "1"}
		got := s.send(t, map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": target + "|tags",
			"ResourceType": provision.TagsType, "ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}}}})
		if untagged := slices.ContainsFunc(s.scaling, func(call string) bool { return strings.HasPrefix(call, "UntagResource") }); got.Status != test.status || untagged != (test.status == "SUCCESS") || got.PhysicalResourceId != target+"|tags" {
			t.Errorf("%s: %+v %q", name, got, s.scaling)
		}
	}
	// The emulator says that something is missing, but not what Tenka asked for.
	for operation, message := range map[string]string{
		"DescribeStackResource": "Resource Other does not exist for stack " + testStack, "DescribeStackResource of another stack": "Resource Scale does not exist for stack s", "GetTemplate": "Stack with id s does not exist",
	} {
		s := newDeploymentStage(t)
		s.resources = map[string]string{"ScaleTenkaTags": listed(provision.TagsType, "DELETE_IN_PROGRESS", target+"|tags")}
		s.template = scale
		next := s.more
		s.more = func(w http.ResponseWriter, r *http.Request, asked string, form url.Values, body []byte) bool {
			if asked != strings.Fields(operation)[0] || form.Get("LogicalResourceId") == "ScaleTenkaTags" {
				return next(w, r, asked, form, body)
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<ErrorResponse><Error><Code>ValidationError</Code><Message>%s</Message></Error></ErrorResponse>", message)
			return true
		}
		got := s.send(t, map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": target + "|tags",
			"ResourceType": provision.TagsType, "ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}}}})
		if got.Status != "FAILED" || slices.ContainsFunc(s.scaling, func(call string) bool { return strings.HasPrefix(call, "UntagResource") }) {
			t.Errorf("%s: %+v %q", operation, got, s.scaling)
		}
	}
}

// A stack whose requests cannot reach the queue would wait for its whole
// timeout. One with another reader would show its requests to somebody else.
func TestTheTopicServesTheQueueAndNobodyElse(t *testing.T) {
	member := func(protocol, endpoint, arn string) string {
		return "<member><Protocol>" + protocol + "</Protocol><Endpoint>" + endpoint + "</Endpoint><SubscriptionArn>" + arn + "</SubscriptionArn></member>"
	}
	page := func(members, next string) string {
		return "<R><ListSubscriptionsByTopicResult><Subscriptions>" + members + "</Subscriptions><NextToken>" + next + "</NextToken></ListSubscriptionsByTopicResult></R>"
	}
	attributes := func(key, value string) string {
		return "<R><GetSubscriptionAttributesResult><Attributes><entry><key>Protocol</key><value>true</value></entry><entry><key>" + key + "</key><value>" + value + "</value></entry></Attributes></GetSubscriptionAttributesResult></R>"
	}
	const queue, raw = "arn:aws:sqs:us-east-1:000000000000:tenka-provision", "RawMessageDelivery"
	filtered := func(policy string) string {
		return strings.Replace(attributes(raw, "true"), "<entry>", "<entry><key>FilterPolicy</key><value>"+policy+"</value></entry><entry>", 1)
	}
	own, none := member("sqs", queue, testTopic+":1"), page("", "")
	for name, test := range map[string]struct {
		pages      map[string]string // by token
		empty      int               // lists without a subscription before these pages
		attributes string
		reason     string
	}{
		"only the queue":        {map[string]string{"": page(own, "")}, 0, attributes(raw, "true"), ""},
		"on a later page":       {map[string]string{"": page("", "a"), "a": page(own, "")}, 0, attributes(raw, "true"), ""},
		"listed late":           {map[string]string{"": page(own, "")}, 2, attributes(raw, "true"), ""},
		"another queue":         {map[string]string{"": page(own+member("sqs", queue+"x", testTopic+":2"), "")}, 0, attributes(raw, "true"), "has a subscription"},
		"another protocol":      {map[string]string{"": page(member("https", queue, testTopic+":2"), "")}, 0, attributes(raw, "true"), "has a subscription"},
		"another later":         {map[string]string{"": page(own, "a"), "a": page(member("email", "x", testTopic+":2"), "")}, 0, attributes(raw, "true"), "has a subscription"},
		"without an end":        {map[string]string{"": page(own, "a"), "a": page("", "b"), "b": page("", "a")}, 0, attributes(raw, "true"), "without an end"},
		"no list":               {nil, 0, attributes(raw, "true"), "cannot read the subscriptions"},
		"no subscription":       {map[string]string{"": none}, 0, attributes(raw, "true"), "lists no subscription"},
		"an empty document":     {map[string]string{"": "<R/>"}, 0, attributes(raw, "true"), "cannot read the subscriptions"},
		"half of the list":      {map[string]string{"": page(own, "a"), "a": "<R/>"}, 0, attributes(raw, "true"), "cannot read the subscriptions"},
		"not confirmed":         {map[string]string{"": page(member("sqs", queue, "PendingConfirmation"), "")}, 0, attributes(raw, "true"), "lists no subscription"},
		"with an envelope":      {map[string]string{"": page(own, "")}, 0, attributes(raw, "false"), "raw message delivery"},
		"without the attribute": {map[string]string{"": page(own, "")}, 0, attributes("Owner", "true"), "raw message delivery"},
		"no attributes":         {map[string]string{"": page(own, "")}, 0, "", "cannot read the subscription of"},
		"without a real filter": {map[string]string{"": page(own, "")}, 0, filtered("{}"), ""},
		"with a filter":         {map[string]string{"": page(own, "")}, 0, filtered(`{"kind":["x"]}`), "has a filter policy"},
		"with an empty filter":  {map[string]string{"": page(own, "")}, 0, filtered(""), "has a filter policy"},
	} {
		s := newDeploymentStage(t)
		s.channel.patience = 500 * time.Millisecond
		s.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
			answer := test.attributes
			switch operation {
			case "ListSubscriptionsByTopic":
				answer = test.pages[form.Get("NextToken")]
				if test.empty--; test.empty >= 0 {
					answer = none
				}
			case "GetSubscriptionAttributes":
			default:
				return false
			}
			if answer == "" || operation == "ListSubscriptionsByTopic" && form.Get("TopicArn") != testTopic || operation == "GetSubscriptionAttributes" && form.Get("SubscriptionArn") != testTopic+":1" {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_, _ = io.WriteString(w, answer)
			return true
		}
		err := s.channel.open(t.Context(), "us-east-1")
		if (err == nil) != (test.reason == "") || err != nil && !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %v", name, err)
		}
		s.channel.mu.Lock()
		if serving := s.channel.serving["us-east-1"]; serving != (err == nil) {
			t.Errorf("%s: serves the queue: %v", name, serving)
		}
		s.channel.mu.Unlock()
		// Another look would only find the foreign subscription again.
		if lists := s.called("ListSubscriptionsByTopic"); test.reason == "has a subscription" && lists > len(test.pages) {
			t.Errorf("%s: %d lists", name, lists)
		}
	}
}

func TestEachStackNeedsAQueueThatWorks(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	routes.channel.patience = 300 * time.Millisecond
	source := createStack(testTemplate(testPool))
	for range 2 {
		if w := operatorCall(t, routes, source); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	// Somebody deletes the subscription, and the emulator does not make a new one.
	f.set(func() {
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "ListSubscriptionsByTopic" {
				_, _ = io.WriteString(w, "<R><ListSubscriptionsByTopicResult><Subscriptions/></ListSubscriptionsByTopicResult></R>")
			}
			return operation == "ListSubscriptionsByTopic"
		}
	})
	if w := operatorCall(t, routes, source); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "lists no subscription") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if stacks, queues := f.called("CreateStack"), f.called("CreateQueue"); stacks != 2 || queues != 3 {
		t.Errorf("%d stacks began, and the queue was prepared %d times", stacks, queues)
	}
}

// The answer to the call that changes a stack can get lost. Its requests still
// arrive.
func TestALostAnswerStillServesTheQueue(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	const composite = "a composite stack"
	for name, test := range map[string]struct {
		role  bool
		types []string
		lose  func(w http.ResponseWriter, stop context.CancelFunc)
	}{
		composite:                      {false, nil, func(w http.ResponseWriter, _ context.CancelFunc) { breakConnection(w) }},
		"the operator's client leaves": {false, provision.Types, func(_ http.ResponseWriter, stop context.CancelFunc) { stop() }},
		"the connection breaks":        {false, nil, func(w http.ResponseWriter, _ context.CancelFunc) { breakConnection(w) }},
		"a role's client leaves":       {true, provision.Types, func(_ http.ResponseWriter, stop context.CancelFunc) { stop() }},
		"a role without types":         {true, nil, func(w http.ResponseWriter, _ context.CancelFunc) { breakConnection(w) }},
		"half an answer": {true, nil, func(w http.ResponseWriter, _ context.CancelFunc) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "<R>")
			breakConnection(w)
		}},
	} {
		f := newFakeEmulator(t)
		f.resources, f.template = map[string]string{}, testAsking
		f.holdsPool("UPDATE_IN_PROGRESS")
		routes := typedRoutes(t, f, test.types)
		if name == composite {
			routes = compositeRoutes(t, f, test.types)
			routes.stacks.plans[testStack] = &routedPlan{region: "us-east-1", name: "s", id: testStack, created: "2026-01-01T00:00:00Z"}
		}
		ctx, stop := context.WithCancel(t.Context())
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "DeleteStack" {
				f.messages = []string{f.updateMFA(t, "r", "ON")}
				test.lose(w, stop)
			}
			return operation == "DeleteStack"
		}
		form := url.Values{"Action": {"DeleteStack"}, "Version": {"2010-05-15"}, "StackName": {"s"}}
		func() {
			defer func() { _ = recover() }() // The relay ends the connection to the client, too.
			if test.role {
				f.secrets[key] = secret
				grantRole(t, routes, signer{key, secret, token}, time.Now().Add(time.Hour))
				routes.ForwardEmulatorRole(httptest.NewRecorder(), roleRequest(ctx, signer{key, secret, token}, "cloudformation", "", form.Encode(), time.Now()))
			} else {
				routes.Forward(httptest.NewRecorder(), operatorRequest(ctx, "cloudformation", "", form.Encode()))
			}
		}()
		f.until(t, 5*time.Second, name, func() bool { return len(f.answers) == 1 && f.answers[0].Status == "SUCCESS" && f.mfa == "ON" })
		stop()
	}
}

func breakConnection(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
	if connection, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = connection.Close()
	}
}
