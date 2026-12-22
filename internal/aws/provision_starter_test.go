package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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
	channel.patience = 2 * time.Second
	return channel
}

// The records of the emulator tell who started an operation. A call without
// the ID of its operation must name the stack at the same time.
func TestTheStarterOfAnOperation(t *testing.T) {
	const running, other = `"responseElements":{"operationId":"running"}`, "arn:aws:cloudformation:us-east-1:000000000000:stack/other/1"
	named := func(name string) string { return `"requestParameters":{"stackName":"` + name + `"}` }
	changeSet := func(name string) string {
		return `"responseElements":null,"requestParameters":{"changeSetName":"` + name + `"}`
	}
	who := func(f *fakeEmulator, want string) (string, error) {
		channel := deployChannel(t, f)
		if want == "" {
			channel.patience = 150 * time.Millisecond
		}
		keys, err := channel.starters(t.Context(), "us-east-1", testStack)
		return strings.Join(keys, " "), err
	}
	for name, test := range map[string]struct {
		trail []trailEvent
		want  string
	}{
		"its own ID":                      {[]trailEvent{{6, trailCall("DescribeStacks", "x", named("s"))}, {5, trailCall("UpdateStack", "a", running)}, {4, trailCall("UpdateStack", "x", `"responseElements":{"operationId":"older"}`)}}, "a"},
		"a refused call of somebody else": {[]trailEvent{{6, trailCall("DeleteStack", "x", `"errorCode":"ValidationException",`+named("s"))}, {5, trailCall("CreateStack", "a", running)}}, "a"},
		"a call by name":                  {[]trailEvent{{5, trailCall("ContinueUpdateRollback", "a", named("s"))}, {5, trailCall("ContinueUpdateRollback", "x", named("other"))}}, "a"},
		"a call by ARN":                   {[]trailEvent{{4, trailCall("ContinueUpdateRollback", "a", named(testStack))}, {4, trailCall("ContinueUpdateRollback", "x", named(other))}}, "a"},
		"the ARN of a change set":         {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", changeSet("arn:mine"))}, {5, trailCall("ExecuteChangeSet", "x", changeSet("arn:other"))}}, "a"},
		"the name of a change set":        {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", changeSet(`c","stackName":"s`))}, {5, trailCall("ExecuteChangeSet", "x", changeSet(`c","stackName":"other`))}}, "a"},
		"one caller twice":                {[]trailEvent{{6, trailCall("ExecuteChangeSet", "a", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a a"},
		"two callers":                     {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "x a"},
		"an unknown change set":           {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", changeSet("arn:gone"))}, {5, trailCall("UpdateStack", "a", running)}}, ""},
		"a call long before":              {[]trailEvent{{1, trailCall("ExecuteChangeSet", "x", named("s"))}}, ""},
		"a call of another kind":          {[]trailEvent{{5, trailCall("CreateChangeSet", "x", named("s"))}}, ""},
		"no record":                       {nil, ""},
		"no valid record":                 {[]trailEvent{{5, "{"}}, ""},
	} {
		f := newFakeEmulator(t)
		f.trail, f.changeSets = test.trail, map[string]string{"arn:mine": testStack, "arn:other": other}
		if got, err := who(f, test.want); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	for _, operation := range []string{"LookupEvents", "DescribeStackEvents"} {
		f := newFakeEmulator(t)
		f.trail, f.status[operation] = startedBy("a"), http.StatusBadRequest
		if got, err := who(f, ""); err == nil {
			t.Errorf("%s failed, and the starter is %q", operation, got)
		}
	}
	// A caller can start a rollback only after the operation before it ended.
	stack := func(operation, status string, second int) string {
		return fmt.Sprintf("<member><PhysicalResourceId>%s</PhysicalResourceId><ResourceStatus>%s</ResourceStatus><OperationId>%s</OperationId><Timestamp>2026-12-22T10:00:%02dZ</Timestamp></member>", testStack, status, operation, second)
	}
	resource := strings.Replace(stack("back", "UPDATE_FAILED", 8), testStack, "a-resource", 1)
	set := trailCall("ExecuteChangeSet", "a", named("s"))
	own := func(key, id string) trailEvent {
		return trailEvent{5, trailCall("UpdateStack", key, `"responseElements":{"operationId":"`+id+`"}`)}
	}
	for name, test := range map[string]struct {
		events string
		trail  []trailEvent
		want   string
	}{
		"an automatic rollback":           {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, "a"},
		"mixed events":                    {stack("back", "UPDATE_ROLLBACK_COMPLETE", 9) + strings.Replace(resource, "back", "up", 1) + stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 7) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, "a"},
		"a rollback after a failure":      {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_FAILED", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{9, trailCall("RollbackStack", "b", `"responseElements":{"operationId":"back"}`)}, own("a", "up")}, "b"},
		"its caller is not recorded":      {stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 9) + stack("up", "UPDATE_FAILED", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, ""},
		"a deletion during an update":     {stack("gone", "DELETE_IN_PROGRESS", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, own("a", "up")}, "b"},
		"a deletion after a change set":   {stack("gone", "DELETE_IN_PROGRESS", 6) + stack("up", "UPDATE_COMPLETE", 5) + stack("up", "UPDATE_IN_PROGRESS", 4), []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, {4, set}}, "b"},
		"a deletion after another":        {stack("two", "DELETE_IN_PROGRESS", 7) + stack("one", "DELETE_FAILED", 6) + stack("one", "DELETE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("DeleteStack", "a", named("s"))}}, ""},
		"a deletion without its record":   {stack("gone", "DELETE_IN_PROGRESS", 6) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}, ""},
		"a change set, not a deletion":    {stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"a change set after another":      {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}, ""},
		"a change set long after another": {stack("two", "UPDATE_IN_PROGRESS", 50) + stack("one", "UPDATE_COMPLETE", 40) + stack("one", "UPDATE_IN_PROGRESS", 17), []trailEvent{{50, set}}, "a"},
		"events that change nothing":      {stack("two", "UPDATE_IN_PROGRESS", 50) + stack("one", "UPDATE_IN_PROGRESS", 10) + stack("", "CREATE_COMPLETE", 1), []trailEvent{{50, set}}, "a"},
		"a record that can be of either":  {stack("two", "UPDATE_IN_PROGRESS", 50) + stack("one", "UPDATE_COMPLETE", 40) + stack("one", "UPDATE_IN_PROGRESS", 18), []trailEvent{{50, set}}, ""},
		"two change sets":                 {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{7, set}, {5, set}}, "a a"},
		"two change sets of two callers":  {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{7, set}, {5, trailCall("ExecuteChangeSet", "b", named("s"))}}, "a b"},
		"a row without its first record":  {stack("three", "UPDATE_IN_PROGRESS", 50) + stack("two", "UPDATE_IN_PROGRESS", 25) + stack("one", "UPDATE_IN_PROGRESS", 3), []trailEvent{{50, set}, {25, set}}, ""},
		"a row":                           {stack("three", "UPDATE_IN_PROGRESS", 50) + stack("two", "UPDATE_IN_PROGRESS", 25) + stack("one", "UPDATE_IN_PROGRESS", 3), []trailEvent{{50, set}, {25, set}, {3, set}}, "a a a"},
		"an ID, then a change set":        {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{7, set}, own("b", "one")}, "a"},
		"an ID of another stack":          {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{7, set}, own("b", "elsewhere")}, ""},
		"an automatic rollback between":   {stack("two", "UPDATE_IN_PROGRESS", 9) + stack("back", "UPDATE_ROLLBACK_COMPLETE", 8) + stack("back", "UPDATE_ROLLBACK_IN_PROGRESS", 7) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{{9, set}, {5, set}}, "a a"},
		"a review between":                {stack("two", "UPDATE_IN_PROGRESS", 9) + stack("one", "REVIEW_IN_PROGRESS", 7), []trailEvent{{9, set}}, "a"},
		"a refused change set":            {stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("ExecuteChangeSet", "b", `"errorCode":"InvalidChangeSetStatus",`+named("s"))}, {5, set}}, "a"},
		"an ID with the name":             {stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{6, trailCall("UpdateStack", "b", `"responseElements":{"operationId":"later"},`+named("s"))}, {5, set}}, "a"},
		"one without a status between":    {stack("two", "UPDATE_IN_PROGRESS", 9) + strings.Replace(stack("one", "UPDATE_IN_PROGRESS", 7), testStack, "a-resource", 1), []trailEvent{{9, set}}, ""},
		"one without a status at the end": {strings.Replace(stack("new", "UPDATE_IN_PROGRESS", 50), testStack, "a-resource", 1) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{{50, trailCall("UpdateStack", "a", `"responseElements":{"operationId":"new"}`)}}, ""},
		"an operation without a status":   {strings.Replace(stack("new", "UPDATE_IN_PROGRESS", 6), testStack, "a-resource", 1) + stack("up", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "up")}, ""},
		"the first change set":            {stack("two", "CREATE_IN_PROGRESS", 7) + stack("one", "REVIEW_IN_PROGRESS", 6), []trailEvent{{7, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a"},
		"an ID after another operation":   {stack("two", "UPDATE_IN_PROGRESS", 7) + stack("one", "UPDATE_COMPLETE", 6) + stack("one", "UPDATE_IN_PROGRESS", 5), []trailEvent{own("a", "two")}, "a"},
		"a call of a busy emulator":       {stack("up", "UPDATE_IN_PROGRESS", 1), []trailEvent{own("a", "up")}, "a"},
		"no operation ID":                 {stack("", "UPDATE_IN_PROGRESS", 5), []trailEvent{{5, trailCall("UpdateStack", "a", named("s"))}}, ""},
		"no events":                       {"", []trailEvent{own("a", "up")}, ""},
	} {
		f := newFakeEmulator(t)
		f.trail = test.trail
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "DescribeStackEvents" {
				fmt.Fprintf(w, "<R><DescribeStackEventsResult><StackEvents>%s</StackEvents></DescribeStackEventsResult></R>", test.events)
			}
			return operation == "DescribeStackEvents"
		}
		if got, err := who(f, test.want); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
		if test.events == "" && f.called("LookupEvents") != 0 {
			t.Errorf("%s: looks for the caller of no operation", name)
		}
	}
	// Two callers change the stack one after the other, and the record of the
	// second one is late or missing.
	for _, late := range []bool{false, true} {
		f, asked := newFakeEmulator(t), 0
		channel := deployChannel(t, f)
		channel.patience = time.Second
		f.trail = []trailEvent{{5, trailCall("ExecuteChangeSet", "a", named("s"))}}
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			switch operation {
			case "LookupEvents":
				if asked++; late && asked == 4 {
					f.trail = append(f.trail, trailEvent{7, trailCall("ExecuteChangeSet", "b", named("s"))})
				}
			case "DescribeStackEvents":
				fmt.Fprintf(w, "<R><DescribeStackEventsResult><StackEvents>%s</StackEvents></DescribeStackEventsResult></R>", stack("two", "UPDATE_IN_PROGRESS", 7)+stack("one", "UPDATE_COMPLETE", 6)+stack("one", "UPDATE_IN_PROGRESS", 5))
				return true
			}
			return false
		}
		if got, err := channel.starters(t.Context(), "us-east-1", testStack); late != slices.Equal(got, []string{"a", "b"}) || late != (err == nil) || !late && got != nil {
			t.Errorf("late %v: %q %v", late, got, err)
		}
	}
	// Pages without an end can hide a caller.
	endless := newFakeEmulator(t)
	endless.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
		if operation == "LookupEvents" {
			_ = json.NewEncoder(w).Encode(map[string]any{"NextToken": "again", "Events": []any{map[string]string{"CloudTrailEvent": trailCall("ExecuteChangeSet", "a", named("s"))}}})
		}
		return operation == "LookupEvents"
	}
	if got, err := who(endless, ""); err == nil {
		t.Errorf("endless pages: %q", got)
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
	if got, err := channel.starters(t.Context(), "us-east-1", testStack); !slices.Equal(got, []string{"a"}) {
		t.Errorf("a late record: %q %v", got, err)
	}
}
