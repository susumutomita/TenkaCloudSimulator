package aws

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const deployKey, limitedKey = "ASIADEPLOYROLE01", "ASIALIMITED00001"

// trailCall is a CloudFormation call as CloudTrail keeps it.
func trailCall(name, key, rest string) string {
	return `{"eventName":"` + name + `","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::000000000000:user/emulator","accessKeyId":"` + key + `"},` + rest + `}`
}

// startedBy is the record of a call that started the running operation.
func startedBy(key string) []trailEvent {
	return []trailEvent{{5, trailCall("UpdateStack", key, `"responseElements":{"operationId":"running"}`)}}
}

// deployChannel knows a session of the deployment role, and a limited one.
func deployChannel(t *testing.T, f *fakeEmulator) *provisionChannel {
	t.Helper()
	routes := provisioningRoutes(t, f)
	for key, request := range map[string]string{deployKey: "Action=AssumeRole&RoleArn=r&RoleSessionName=release", limitedKey: "Action=AssumeRole&RoleArn=r&RoleSessionName=release&Policy=p"} {
		if !routes.roles.remember([]byte(request), issuedSession(key, deploySession, time.Now().Add(time.Hour)), false, time.Now()) {
			t.Fatal("no grant")
		}
	}
	channel := routes.provisioner.channel
	channel.patience = 0
	return channel
}

// The records of the emulator tell who started an operation. A call without
// the ID of its operation must name the stack at the same time.
func TestTheStarterOfAnOperation(t *testing.T) {
	const running, other = `"responseElements":{"operationId":"running"}`, "arn:aws:cloudformation:us-east-1:000000000000:stack/other/1"
	named := func(name string) string { return `"requestParameters":{"stackName":"` + name + `"}` }
	set := func(name string) string {
		return `"responseElements":null,"requestParameters":{"changeSetName":"` + name + `"}`
	}
	for name, test := range map[string]struct {
		trail []trailEvent
		want  string
	}{
		"its own ID":                      {[]trailEvent{{6, trailCall("DescribeStacks", "x", named("s"))}, {5, trailCall("UpdateStack", "a", running)}, {4, trailCall("UpdateStack", "x", `"responseElements":{"operationId":"older"}`)}}, "a"},
		"a refused call of somebody else": {[]trailEvent{{6, trailCall("DeleteStack", "x", `"errorCode":"ValidationException",`+named("s"))}, {5, trailCall("CreateStack", "a", running)}}, "a"},
		"a call by name":                  {[]trailEvent{{5, trailCall("ContinueUpdateRollback", "a", named("s"))}, {5, trailCall("ContinueUpdateRollback", "x", named("other"))}}, "a"},
		"a call by ARN":                   {[]trailEvent{{4, trailCall("ContinueUpdateRollback", "a", named(testStack))}, {4, trailCall("ContinueUpdateRollback", "x", named(other))}}, "a"},
		"the ARN of a change set":         {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", set("arn:mine"))}, {5, trailCall("ExecuteChangeSet", "x", set("arn:other"))}}, "a"},
		"the name of a change set":        {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", set(`c","stackName":"s`))}, {5, trailCall("ExecuteChangeSet", "x", set(`c","stackName":"other`))}}, "a"},
		"one caller twice":                {[]trailEvent{{6, trailCall("ExecuteChangeSet", "a", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"two callers":                     {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, ""},
		"an unknown change set":           {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", set("arn:gone"))}, {5, trailCall("UpdateStack", "a", running)}}, ""},
		"a call long before":              {[]trailEvent{{1, trailCall("ExecuteChangeSet", "x", named("s"))}}, ""},
		"a call of another kind":          {[]trailEvent{{5, trailCall("CreateChangeSet", "x", named("s"))}}, ""},
		"no record":                       {nil, ""},
		"no valid record":                 {[]trailEvent{{5, "{"}}, ""},
	} {
		f := newFakeEmulator(t)
		f.trail, f.changeSets = test.trail, map[string]string{"arn:mine": testStack, "arn:other": other}
		if got, err := deployChannel(t, f).starter(t.Context(), "us-east-1", testStack); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	for _, operation := range []string{"LookupEvents", "DescribeStackEvents"} {
		f := newFakeEmulator(t)
		f.trail, f.status[operation] = startedBy("a"), http.StatusBadRequest
		if got, err := deployChannel(t, f).starter(t.Context(), "us-east-1", testStack); err == nil {
			t.Errorf("%s failed, and the starter is %q", operation, got)
		}
	}
	// A caller can start a rollback only after the operation before it ended.
	stack := func(operation, status string, second int) string {
		return fmt.Sprintf("<member><PhysicalResourceId>%s</PhysicalResourceId><ResourceStatus>%s</ResourceStatus><OperationId>%s</OperationId><Timestamp>2026-12-22T10:00:%02dZ</Timestamp></member>", testStack, status, operation, second)
	}
	resource := strings.Replace(stack("back", "UPDATE_FAILED", 8), testStack, "a-resource", 1)
	own := func(key, id string) trailEvent {
		return trailEvent{5, trailCall("UpdateStack", key, `"responseElements":{"operationId":"`+id+`"}`)}
	}
	for name, test := range map[string]struct {
		events string
		trail  []trailEvent
		want   string
	}{
		"an automatic rollback":         {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, "a"},
		"mixed events":                  {stack("back", "UPDATE_ROLLBACK_COMPLETE", 9) + strings.Replace(resource, "back", "up", 1) + stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 7) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, "a"},
		"a rollback after a failure":    {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_FAILED", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{9, trailCall("RollbackStack", "b", `"responseElements":{"operationId":"back"}`)}, own("a", "up")}, "b"},
		"its caller is not recorded":    {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_FAILED", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, ""},
		"a deletion during an update":   {stack("gone", "DELETE_IN_PROGRESS", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, own("a", "up")}, "b"},
		"a deletion after another":      {stack("two", "DELETE_IN_PROGRESS", 7) + stack("one", "DELETE_FAILED", 6) + stack("one", "DELETE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("DeleteStack", "a", named("s"))}}, ""},
		"a deletion without its record": {stack("gone", "DELETE_IN_PROGRESS", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}, ""},
		"a change set, not a deletion":  {stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"a change set after another":    {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}, ""},
		"a change set some time later":  {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 3) + stack("one", "UPDATE_IN_PROGRESS", 2), []trailEvent{{7, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"the first change set":          {stack("two", "CREATE_IN_PROGRESS", 7) + stack("one", "REVIEW_IN_PROGRESS", 6), []trailEvent{{7, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"an ID after another operation": {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "two")}, "a"},
		"a call of a busy emulator":     {stack("up", "UPDATE_IN_PROGRESS", 1), []trailEvent{own("a", "up")}, "a"},
		"no operation ID":               {stack("", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("UpdateStack", "a", named("s"))}}, ""},
		"no events":                     {"", []trailEvent{own("a", "up")}, ""},
	} {
		f := newFakeEmulator(t)
		f.trail = test.trail
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "DescribeStackEvents" {
				fmt.Fprintf(w, "<R><DescribeStackEventsResult><StackEvents>%s</StackEvents></DescribeStackEventsResult></R>", test.events)
			}
			return operation == "DescribeStackEvents"
		}
		if got, err := deployChannel(t, f).starter(t.Context(), "us-east-1", testStack); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	// Two callers change the stack one after the other, and the record of the
	// second one is late.
	for late, want := range map[string]string{"b": "", "a": "a"} {
		f, asked := newFakeEmulator(t), 0
		channel := deployChannel(t, f)
		channel.patience, channel.settle = 5*time.Second, 200*time.Millisecond
		f.trail = []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			switch operation {
			case "LookupEvents":
				if asked++; asked == 2 {
					f.trail = append(f.trail, trailEvent{7, trailCall("ExecuteChangeSet", late, named("s"))})
				}
			case "DescribeStackEvents":
				fmt.Fprintf(w, "<R><DescribeStackEventsResult><StackEvents>%s</StackEvents></DescribeStackEventsResult></R>", stack("two", "UPDATE_IN_PROGRESS", 7)+stack("one", "UPDATE_COMPLETE", 6)+stack("one", "UPDATE_IN_PROGRESS", 5))
				return true
			}
			return false
		}
		if got, err := channel.starter(t.Context(), "us-east-1", testStack); got != want {
			t.Errorf("the second caller is %s: %q %v", late, got, err)
		}
	}
	// CloudTrail can record a call after the first request arrives.
	f := newFakeEmulator(t)
	channel, asked := deployChannel(t, f), 0
	channel.patience, f.trail = 5*time.Second, nil
	f.more = func(_ http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation == "LookupEvents" {
			if asked++; asked == 2 {
				f.trail = startedBy("a")
			}
		}
		return false
	}
	if got, err := channel.starter(t.Context(), "us-east-1", testStack); got != "a" {
		t.Errorf("a late record: %q %v", got, err)
	}
}
