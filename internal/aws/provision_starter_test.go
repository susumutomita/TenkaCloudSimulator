package aws

import (
	"encoding/json"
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
	const present, other = `"responseElements":{"operationId":"running"}`, "arn:aws:cloudformation:us-east-1:000000000000:stack/other/1"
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
		"its own ID":                      {[]trailEvent{{6, trailCall("DescribeStacks", "x", named("s"))}, {5, trailCall("UpdateStack", "a", present)}, {4, trailCall("UpdateStack", "x", `"responseElements":{"operationId":"older"}`)}}, "a"},
		"a refused call of somebody else": {[]trailEvent{{6, trailCall("DeleteStack", "x", `"errorCode":"ValidationException",`+named("s"))}, {5, trailCall("CreateStack", "a", present)}}, "a"},
		"a call by name":                  {[]trailEvent{{5, trailCall("ContinueUpdateRollback", "a", named("s"))}, {5, trailCall("ContinueUpdateRollback", "x", named("other"))}}, "a"},
		"a call by ARN":                   {[]trailEvent{{4, trailCall("ContinueUpdateRollback", "a", named(testStack))}, {4, trailCall("ContinueUpdateRollback", "x", named(other))}}, "a"},
		"the ARN of a change set":         {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", changeSet("arn:mine"))}, {5, trailCall("ExecuteChangeSet", "x", changeSet("arn:other"))}}, "a"},
		"the name of a change set":        {[]trailEvent{{5, trailCall("ExecuteChangeSet", "a", changeSet(`c","stackName":"s`))}, {5, trailCall("ExecuteChangeSet", "x", changeSet(`c","stackName":"other`))}}, "a"},
		"one caller twice":                {[]trailEvent{{6, trailCall("ExecuteChangeSet", "a", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "a a"},
		"two callers":                     {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", named("s"))}, {5, trailCall("ExecuteChangeSet", "a", named("s"))}}, "x a"},
		"an unknown change set":           {[]trailEvent{{6, trailCall("ExecuteChangeSet", "x", changeSet("arn:gone"))}, {5, trailCall("UpdateStack", "a", present)}}, ""},
		"a call long before":              {[]trailEvent{{1, trailCall("ExecuteChangeSet", "x", named("s"))}}, ""},
		"a call of another kind":          {[]trailEvent{{5, trailCall("CreateChangeSet", "x", named("s"))}}, ""},
		"no record":                       {nil, ""},
		"no valid record":                 {[]trailEvent{{5, "{"}}, ""},
		"an invalid record before":        {[]trailEvent{{6, "{"}, {5, trailCall("UpdateStack", "a", present)}}, ""},
	} {
		f := newFakeEmulator(t)
		f.trail, f.changeSets = test.trail, map[string]string{"arn:mine": testStack, "arn:other": other}
		if got, err := who(f, test.want); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	for _, operation := range []string{"LookupEvents", "DescribeEvents"} {
		f := newFakeEmulator(t)
		f.trail, f.status[operation] = startedBy("a"), http.StatusBadRequest
		if got, err := who(f, ""); err == nil {
			t.Errorf("%s failed, and the starter is %q", operation, got)
		}
	}
	at := func(second float64) time.Time {
		return trailStart.Add(time.Duration(second * float64(time.Second)))
	}
	running := func(id, kind string, start float64) fakeOperation {
		return fakeOperation{id, kind, at(start), time.Time{}}
	}
	ended := func(id, kind string, start, end float64) fakeOperation {
		return fakeOperation{id, kind, at(start), at(end)}
	}
	set := trailCall("ExecuteChangeSet", "a", named("s"))
	own := func(key, id string) trailEvent {
		return trailEvent{5, trailCall("UpdateStack", key, `"responseElements":{"operationId":"`+id+`"}`)}
	}
	back := func(key, id string) trailEvent {
		return trailEvent{9, trailCall("RollbackStack", key, `"responseElements":{"operationId":"`+id+`"}`)}
	}
	first, up := ended("first", "CREATE_STACK", -3600, -3500), running("up", "UPDATE_STACK", 5)
	one, two := ended("one", "UPDATE_STACK", 5, 6), running("two", "UPDATE_STACK", 7)
	for name, test := range map[string]struct {
		operations []fakeOperation
		dropped    int // operations without an event
		trail      []trailEvent
		want       string
	}{
		"an automatic rollback":           {[]fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 9), first}, 0, []trailEvent{own("a", "up")}, "a"},
		"a rollback of a running update":  {[]fakeOperation{running("back", "ROLLBACK", 9), up, first}, 0, []trailEvent{own("a", "up")}, "a"},
		"a rollback after a failure":      {[]fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 6), first}, 0, []trailEvent{back("b", "back"), own("a", "up")}, "b"},
		"its caller is not recorded":      {[]fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 6), first}, 0, []trailEvent{own("a", "up")}, ""},
		"a rollback of the creation":      {[]fakeOperation{running("back", "ROLLBACK", 9), ended("new", "CREATE_STACK", 5, 9)}, 0, []trailEvent{own("a", "new")}, "a"},
		"a continued rollback":            {[]fakeOperation{running("again", "CONTINUE_ROLLBACK", 9), ended("back", "ROLLBACK", 7, 8), ended("up", "UPDATE_STACK", 5, 7), first}, 0, []trailEvent{{9, trailCall("ContinueUpdateRollback", "b", named("s"))}, own("a", "up")}, "b"},
		"a deletion during an update":     {[]fakeOperation{running("gone", "DELETE_STACK", 6), ended("up", "UPDATE_STACK", 5, 6), first}, 0, []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, own("a", "up")}, "b"},
		"a deletion after a change set":   {[]fakeOperation{running("gone", "DELETE_STACK", 6), ended("up", "UPDATE_STACK", 4, 5), first}, 0, []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, {4, set}}, "b"},
		"a deletion after another":        {[]fakeOperation{running("two", "DELETE_STACK", 7), ended("one", "DELETE_STACK", 5, 6), first}, 0, []trailEvent{{5, trailCall("DeleteStack", "a", named("s"))}}, ""},
		"a deletion without its record":   {[]fakeOperation{running("gone", "DELETE_STACK", 6), ended("up", "UPDATE_STACK", 5, 6), first}, 0, []trailEvent{{5, set}}, ""},
		"a change set, not a deletion":    {[]fakeOperation{up, first}, 0, []trailEvent{{6, trailCall("DeleteStack", "b", named("s"))}, {5, set}}, "a"},
		"a change set after another":      {[]fakeOperation{two, one, first}, 0, []trailEvent{{5, set}}, ""},
		"a change set long after another": {[]fakeOperation{running("two", "UPDATE_STACK", 50), ended("one", "UPDATE_STACK", 17, 40), first}, 0, []trailEvent{{50, set}}, "a"},
		"a record that can be of either":  {[]fakeOperation{running("two", "UPDATE_STACK", 50), ended("one", "UPDATE_STACK", 18, 40), first}, 0, []trailEvent{{50, set}}, ""},
		"two change sets":                 {[]fakeOperation{two, one, first}, 0, []trailEvent{{7, set}, {5, set}}, "a a"},
		"two change sets of two callers":  {[]fakeOperation{two, one, first}, 0, []trailEvent{{7, set}, {5, trailCall("ExecuteChangeSet", "b", named("s"))}}, "a b"},
		"a row without its first record":  {[]fakeOperation{running("three", "UPDATE_STACK", 50), ended("two", "UPDATE_STACK", 25, 30), ended("one", "UPDATE_STACK", 3, 4), first}, 0, []trailEvent{{50, set}, {25, set}}, ""},
		"a row":                           {[]fakeOperation{running("three", "UPDATE_STACK", 50), ended("two", "UPDATE_STACK", 25, 30), ended("one", "UPDATE_STACK", 3, 4), first}, 0, []trailEvent{{50, set}, {25, set}, {3, set}}, "a a a"},
		"an ID, then a change set":        {[]fakeOperation{two, one, first}, 0, []trailEvent{{7, set}, own("b", "one")}, "a"},
		"an ID of another stack":          {[]fakeOperation{two, one, first}, 0, []trailEvent{{7, set}, own("b", "elsewhere")}, ""},
		"an automatic rollback between":   {[]fakeOperation{running("two", "UPDATE_STACK", 9), ended("back", "ROLLBACK", 7, 8), ended("one", "UPDATE_STACK", 5, 7), first}, 0, []trailEvent{{9, set}, {5, set}}, "a a"},
		"a new change set between":        {[]fakeOperation{running("two", "UPDATE_STACK", 9), ended("new", "CREATE_CHANGESET", 7, 8), first}, 0, []trailEvent{{9, set}}, "a"},
		"a refused change set":            {[]fakeOperation{up, first}, 0, []trailEvent{{6, trailCall("ExecuteChangeSet", "b", `"errorCode":"InvalidChangeSetStatus",`+named("s"))}, {5, set}}, "a"},
		"an ID with the name":             {[]fakeOperation{up, first}, 0, []trailEvent{{6, trailCall("UpdateStack", "b", `"responseElements":{"operationId":"later"},`+named("s"))}, {5, set}}, "a"},
		"the first change set":            {[]fakeOperation{running("two", "CREATE_STACK", 7), ended("one", "CREATE_CHANGESET", 6, 7)}, 0, []trailEvent{{7, set}}, "a"},
		"an ID after another operation":   {[]fakeOperation{two, one, first}, 0, []trailEvent{own("a", "two")}, "a"},
		"a call of a busy emulator":       {[]fakeOperation{running("up", "UPDATE_STACK", 1), first}, 0, []trailEvent{own("a", "up")}, "a"},
		"no operation ID":                 {[]fakeOperation{running("", "UPDATE_STACK", 5)}, 0, []trailEvent{{5, trailCall("UpdateStack", "a", named("s"))}}, ""},
		"no operation":                    {nil, 0, []trailEvent{own("a", "up")}, ""},
		"only change sets":                {[]fakeOperation{ended("new", "CREATE_CHANGESET", 7, 8)}, 0, []trailEvent{{7, set}}, ""},

		// The emulator has dropped older events.
		"an ID in a large stack":                 {[]fakeOperation{up, first}, 1, []trailEvent{own("a", "up")}, "a"},
		"a change set in a large stack":          {[]fakeOperation{two, one, first}, 2, []trailEvent{{7, set}, {5, trailCall("ExecuteChangeSet", "b", named("s"))}}, "a b"},
		"a deletion in a large stack":            {[]fakeOperation{running("gone", "DELETE_STACK", 6), first}, 1, []trailEvent{{6, trailCall("DeleteStack", "a", named("s"))}}, "a"},
		"no record in a large stack":             {[]fakeOperation{two, one, first}, 2, nil, ""},
		"an automatic rollback in a large stack": {[]fakeOperation{running("back", "ROLLBACK", 90), ended("up", "UPDATE_STACK", 5, 90), first}, 2, []trailEvent{own("a", "up")}, "a"},
		"a rollback of a large change set":       {[]fakeOperation{running("back", "ROLLBACK", 90), ended("up", "UPDATE_STACK", 5, 90), first}, 2, []trailEvent{{5, set}}, "a"},
		"a rollback of a large creation":         {[]fakeOperation{running("back", "ROLLBACK", 90), ended("new", "CREATE_STACK", 5, 90)}, 1, []trailEvent{own("a", "new")}, "a"},
		"a rollback that another caller wants":   {[]fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 6), first}, 2, []trailEvent{back("b", "back"), own("a", "up")}, "b a"},
		"a known rollback in a large stack":      {[]fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 6), first}, 1, []trailEvent{back("b", "back"), own("a", "up")}, "b"},
	} {
		f := newFakeEmulator(t)
		f.trail, f.operations, f.dropped = test.trail, test.operations, test.dropped
		if got, err := who(f, test.want); got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("%s: %q %v", name, got, err)
		}
		if test.operations == nil && f.called("LookupEvents") != 0 {
			t.Errorf("%s: looks for the caller of no operation", name)
		}
	}
	// In a large stack, a call can still get its record. The caller of another
	// one must not stand for it.
	for name, before := range map[string]fakeOperation{"a change set": ended("up", "UPDATE_STACK", 0, 1), "a rollback": ended("up", "ROLLBACK", 0, 1)} {
		f := newFakeEmulator(t)
		begun := time.Now().Add(1500*time.Millisecond - trailDelay)
		kind := map[string]string{"a change set": "UPDATE_STACK", "a rollback": "ROLLBACK"}[name]
		f.operations, f.dropped = []fakeOperation{{"new", kind, begun, time.Time{}}, {before.id, "UPDATE_STACK", begun.Add(-time.Second), begun}, {"first", "CREATE_STACK", begun.Add(-time.Hour), begun.Add(-time.Hour)}}, 2
		record := func(key, id string, after time.Duration) trailEvent {
			rest := named("s")
			if id != "" {
				rest = `"responseElements":{"operationId":"` + id + `"}`
			}
			return trailEvent{int(begun.Add(after).Sub(trailStart) / time.Second), trailCall(map[bool]string{true: "ExecuteChangeSet", false: "RollbackStack"}[id == ""], key, rest)}
		}
		early, late, want := record("a", "", 0), record("b", "", time.Second), []string{"b", "a"}
		if kind == "ROLLBACK" {
			early, late = record("a", "up", 0), record("b", "new", time.Second)
		}
		f.trail = []trailEvent{early}
		time.AfterFunc(700*time.Millisecond, func() { f.set(func() { f.trail = []trailEvent{late, early} }) })
		if got, err := deployChannel(t, f).starters(t.Context(), "us-east-1", testStack); err != nil || !slices.Equal(got, want) || time.Since(begun) < trailDelay {
			t.Errorf("%s with a late record: %q %v", name, got, err)
		}
	}
	// Without its events and its description, nobody knows what is rolled back.
	for name, change := range map[string]func(*fakeEmulator){
		"no description":    func(f *fakeEmulator) { f.status["DescribeStacks"] = http.StatusBadRequest },
		"only the rollback": func(f *fakeEmulator) { f.operations = f.operations[:1] },
		"another operation": func(f *fakeEmulator) { f.renamed = "newer" },
		"no creation time":  func(f *fakeEmulator) { f.operations = f.operations[:2] },
	} {
		f := newFakeEmulator(t)
		f.operations, f.dropped, f.trail = []fakeOperation{running("back", "ROLLBACK", 9), ended("up", "UPDATE_STACK", 5, 9), first}, 2, []trailEvent{own("a", "up")}
		change(f)
		f.dropped = len(f.operations) - 1
		if got, err := who(f, ""); err == nil {
			t.Errorf("%s: %q", name, got)
		}
	}
	// Two callers change the stack one after the other, and the record of the
	// second one is late or missing.
	for _, late := range []bool{false, true} {
		f, asked := newFakeEmulator(t), 0
		channel := deployChannel(t, f)
		channel.patience = time.Second
		f.trail, f.operations = []trailEvent{{5, set}}, []fakeOperation{two, one, first}
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "LookupEvents" {
				if asked++; late && asked == 4 {
					f.trail = append(f.trail, trailEvent{7, trailCall("ExecuteChangeSet", "b", named("s"))})
				}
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
