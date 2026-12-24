package aws

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	watchedARN   = "arn:aws:cloudformation:us-east-1:000000000000:stack/library/1f0c"
	watchedSince = "2030-04-05T06:00:00Z"
)

type safeOutput struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *safeOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(data)
}

func (o *safeOutput) lines() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Split(strings.TrimSuffix(o.text.String(), "\n"), "\n")
}

// watchedRoutes reports to the output that it returns, without the pauses.
func watchedRoutes(t *testing.T, emulator *localEmulator) (*ServiceRoutes, *safeOutput) {
	output := &safeOutput{}
	routes := &ServiceRoutes{emulator: emulator}
	routes.ReportProgress(output)
	routes.progress.tick, routes.progress.pause = 2*time.Millisecond, 0
	t.Cleanup(routes.progress.close)
	return routes, output
}

func stackXML(status string) string {
	return "<R><DescribeStacksResult><Stacks><member><StackId>" + watchedARN + "</StackId><StackName>library</StackName><StackStatus>" + status +
		"</StackStatus><LastUpdatedTime>" + watchedSince + "</LastUpdatedTime></member></Stacks></DescribeStacksResult></R>"
}

// resourcesXML has "<logical ID> <type> <status> <hour of the last change>".
func resourcesXML(next string, resources ...string) string {
	var text strings.Builder
	for _, resource := range resources {
		field := strings.Fields(resource)
		fmt.Fprintf(&text, "<member><LogicalResourceId>%s</LogicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus><LastUpdatedTimestamp>2030-04-05T%s:30:00Z</LastUpdatedTimestamp></member>", field[0], field[1], field[2], field[3])
	}
	return "<R><ListStackResourcesResult><StackResourceSummaries>" + text.String() + "</StackResourceSummaries>" + next + "</ListStackResourcesResult></R>"
}

// eventsXML has "<logical ID> <physical ID> <status> <reason>", the newest first.
func eventsXML(next string, events ...string) string {
	var text strings.Builder
	for _, event := range events {
		field := strings.SplitN(event, " ", 4)
		fmt.Fprintf(&text, "<member><LogicalResourceId>%s</LogicalResourceId><PhysicalResourceId>%s</PhysicalResourceId><ResourceType>AWS::Books::Shelf</ResourceType><ResourceStatus>%s</ResourceStatus><ResourceStatusReason>%s</ResourceStatusReason></member>", field[0], field[1], field[2], field[3])
	}
	return "<R><DescribeStackEventsResult><StackEvents>" + text.String() + "</StackEvents>" + next + "</DescribeStackEventsResult></R>"
}

// The operator sees each step of a stack, and its end.
func TestTheOperatorSeesHowFarAStackIs(t *testing.T) {
	created := "Shelf AWS::Books::Shelf CREATE_COMPLETE 07"
	for name, tc := range map[string]struct {
		form   url.Values
		states []string // of the stack, one for each look
		list   map[string]string
		want   []string
	}{
		"creation": {url.Values{"Action": {"CreateStack"}, "StackName": {"library"}}, []string{"CREATE_IN_PROGRESS", "CREATE_COMPLETE"},
			map[string]string{"": resourcesXML("<NextToken>2</NextToken>", created, "Pool AWS::Cognito::UserPool CREATE_IN_PROGRESS 07"), "2": resourcesXML("", "Fn AWS::Lambda::Function CREATE_IN_PROGRESS 07")},
			[]string{"CREATE_IN_PROGRESS, 1 of 4 resources, waits for Pool (AWS::Cognito::UserPool) and 1 more", "CREATE_COMPLETE"}},
		"change set": {url.Values{"Action": {"ExecuteChangeSet"}, "ChangeSetName": {"arn:aws:cloudformation:us-east-1:000000000000:changeSet/next/1"}}, []string{"UPDATE_IN_PROGRESS", "UPDATE_COMPLETE"},
			map[string]string{"": resourcesXML("", "Old AWS::Books::Shelf UPDATE_COMPLETE 05", created)},
			[]string{"UPDATE_IN_PROGRESS, 1 resources changed", "UPDATE_COMPLETE"}},
		"deletion": {url.Values{"Action": {"DeleteStack"}, "StackName": {"library"}}, []string{"DELETE_IN_PROGRESS", "DELETE_COMPLETE"},
			map[string]string{"": resourcesXML("", created, "Pool AWS::Cognito::UserPool DELETE_COMPLETE 07")},
			[]string{"DELETE_IN_PROGRESS, 1 of 2 resources", "DELETE_COMPLETE"}},
		"failure": {url.Values{"Action": {"CreateStack"}, "StackName": {"library"}}, []string{"ROLLBACK_IN_PROGRESS", "ROLLBACK_COMPLETE"}, nil,
			[]string{"ROLLBACK_IN_PROGRESS, because Pool (AWS::Books::Shelf) failed: no room", "ROLLBACK_COMPLETE, because Pool (AWS::Books::Shelf) failed: no room"}},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			look := 0
			routes, output := watchedRoutes(t, queryEmulator(t, func(form url.Values) (int, string) {
				mu.Lock()
				defer mu.Unlock()
				if stack := form.Get("StackName"); look > 0 && stack != watchedARN {
					t.Errorf("%s asks for %q, which a deleted stack does not have", form.Get("Action"), stack)
				}
				switch form.Get("Action") {
				case "DescribeChangeSet":
					return 200, "<R><DescribeChangeSetResult><StackId>" + watchedARN + "</StackId></DescribeChangeSetResult></R>"
				case "DescribeStacks":
					look++
					return 200, stackXML(tc.states[min(look, len(tc.states))-1])
				case "ListStackResources":
					return 200, tc.list[form.Get("NextToken")]
				case "GetTemplate":
					return 200, "<R><GetTemplateResult><TemplateBody>Resources: {Shelf: {}, Pool: {Type: !Ref X}, Fn: {}, Late: {}}</TemplateBody></GetTemplateResult></R>"
				case "DescribeStackEvents":
					if form.Get("NextToken") == "" {
						return 200, eventsXML("<NextToken>2</NextToken>", "library "+watchedARN+" ROLLBACK_IN_PROGRESS -", "Shelf s-1 CREATE_FAILED Resource creation cancelled", "Pool p-1 CREATE_FAILED no room")
					}
					return 200, eventsXML("", "library "+watchedARN+" CREATE_IN_PROGRESS -", "Shelf s-0 UPDATE_FAILED of an earlier operation")
				}
				return 400, "<Error/>"
			}))
			routes.progress.called("us-east-1", tc.form)
			routes.progress.work.Wait()
			lines := output.lines()
			if len(lines) != len(tc.want) {
				t.Fatalf("%q", lines)
			}
			for i, want := range tc.want {
				if lines[i] != "[progress] Stack library (us-east-1), 0:00: "+want {
					t.Errorf("%q, not %q", lines[i], want)
				}
			}
		})
	}
}

// A deletion can end before the first look. Then the name leads to no stack.
func TestAShortDeletionIsReported(t *testing.T) {
	const remains = "INCOMPLETE, because a part of it remains in the simulator. Delete the stack again"
	for name, tc := range map[string]struct {
		plan *routedPlan
		want string
	}{
		"ordinary":           {nil, "does not exist now"},
		"composite":          {&routedPlan{region: "us-east-1", name: "library", id: watchedARN, failed: true}, remains},
		"another, composite": {&routedPlan{region: "us-east-1", name: "archive"}, "does not exist now"},
	} {
		routes, output := watchedRoutes(t, queryEmulator(t, func(form url.Values) (int, string) {
			return 400, "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id " + form.Get("StackName") + " does not exist</Message></Error></ErrorResponse>"
		}))
		if tc.plan != nil {
			routes.stacks = &routedStacks{plans: map[string]*routedPlan{"plan": tc.plan}}
		}
		routes.progress.called("us-east-1", url.Values{"Action": {"DeleteStack"}, "StackName": {"library"}})
		routes.progress.work.Wait()
		if lines := output.lines(); len(lines) != 1 || lines[0] != "[progress] Stack library (us-east-1), 0:00: "+tc.want {
			t.Errorf("%s: %q", name, lines)
		}
	}
}

// Two calls for one stack have one report. Without answers it ends by itself,
// and the end of the simulator does not wait for a stack.
func TestAStackHasOneReport(t *testing.T) {
	routes, output := watchedRoutes(t, queryEmulator(t, func(form url.Values) (int, string) {
		if form.Get("StackName") == "unknown" {
			return 400, "<Error/>"
		}
		if form.Get("Action") == "ListStackResources" {
			return 200, resourcesXML("", "Pool AWS::Cognito::UserPool UPDATE_IN_PROGRESS 07")
		}
		return 200, stackXML("UPDATE_IN_PROGRESS")
	}))
	routes.progress.silence = time.Hour
	for _, stack := range []string{"unknown", "library", watchedARN} {
		routes.progress.called("us-east-1", url.Values{"Action": {"UpdateStack"}, "StackName": {stack}})
	}
	routes.progress.called("us-east-1", url.Values{"Action": {"DescribeStacks"}, "StackName": {"other"}})
	time.Sleep(200 * time.Millisecond)
	routes.progress.close()
	routes.progress.called("us-east-1", url.Values{"Action": {"UpdateStack"}, "StackName": {"late"}})
	if lines := output.lines(); len(lines) != 1 || !strings.HasSuffix(lines[0], "UPDATE_IN_PROGRESS, 0 resources changed, waits for Pool (AWS::Cognito::UserPool)") {
		t.Errorf("%q", lines)
	}
	var nobody *progress
	nobody.called("us-east-1", url.Values{"Action": {"CreateStack"}})
	nobody.close()
}

// A report that got no answers does not take the next one's place.
func TestTheNextOperationOfALostStackIsReported(t *testing.T) {
	for _, stalls := range []bool{false, true} {
		var mu sync.Mutex
		away, end := false, make(chan struct{})
		routes, output := watchedRoutes(t, queryEmulator(t, func(form url.Values) (int, string) {
			mu.Lock()
			lost := away
			away = away || form.Get("Action") == "ListStackResources"
			mu.Unlock()
			if lost && stalls {
				<-end
			}
			switch {
			case lost:
				return 503, ""
			case form.Get("Action") == "ListStackResources":
				return 200, resourcesXML("")
			}
			return 200, stackXML("UPDATE_IN_PROGRESS")
		}))
		t.Cleanup(func() { close(end) })
		if stalls {
			routes.progress.answer = 50 * time.Millisecond
		}
		update := url.Values{"Action": {"UpdateStack"}, "StackName": {"library"}}
		for range 2 {
			routes.progress.called("us-east-1", update)
			routes.progress.work.Wait()
			mu.Lock()
			away = false
			mu.Unlock()
		}
		if lines := output.lines(); len(lines) != 2 || lines[0] != lines[1] || !strings.HasSuffix(lines[0], "UPDATE_IN_PROGRESS, 0 resources changed") {
			t.Errorf("stalls %v: %q", stalls, lines)
		}
	}
}

// The AWS Emulator reports a composite stack as complete before Tenka has made
// or removed its part.
func TestACompositeStackIsReportedUntilItIsWhole(t *testing.T) {
	const waits, remains = "INCOMPLETE, waits for the part that the simulator makes", "INCOMPLETE, because a part of it remains in the simulator. Delete the stack again"
	for name, tc := range map[string]struct {
		plan routedPlan
		want []string
	}{
		"running":       {routedPlan{id: watchedARN, running: true}, []string{waits, "CREATE_COMPLETE"}},
		"failed":        {routedPlan{id: watchedARN, failed: true}, []string{remains}},
		"another stack": {routedPlan{id: "other", failed: true}, []string{"CREATE_COMPLETE"}},
	} {
		t.Run(name, func(t *testing.T) {
			looks, plan := 0, &tc.plan
			plan.region, plan.name = "us-east-1", "library"
			routes, output := watchedRoutes(t, nil)
			routes.stacks = &routedStacks{plans: map[string]*routedPlan{plan.id: plan}}
			routes.emulator = queryEmulator(t, func(url.Values) (int, string) {
				if looks++; looks == 3 {
					release, err := routes.stacks.mu.write(t.Context())
					if err != nil {
						t.Error(err)
						return 500, ""
					}
					plan.created = "2030-04-05T06:00:00Z"
					release()
				}
				return 200, stackXML("CREATE_COMPLETE")
			})
			routes.progress.called("us-east-1", url.Values{"Action": {"CreateStack"}, "StackName": {"library"}})
			routes.progress.work.Wait()
			lines := output.lines()
			for i, line := range lines {
				if len(lines) != len(tc.want) || !strings.HasSuffix(line, ": "+tc.want[i]) {
					t.Fatalf("%q", lines)
				}
			}
		})
	}
}

// Only a call that the emulator accepted starts a report.
func TestAnAcceptedStackCallIsReported(t *testing.T) {
	for _, status := range []int{200, 400} {
		f := newFakeEmulator(t)
		f.status["CreateStack"] = status
		routes := typedRoutes(t, f, nil)
		output := &safeOutput{}
		routes.ReportProgress(output)
		routes.progress.tick = time.Millisecond
		operatorCall(t, routes, createStack(testTemplate(testRole)))
		t.Cleanup(routes.progress.close)
		for end := time.Now().Add(5 * time.Second); status == 200 && f.called("DescribeStacks") == 0 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		if looks := f.called("DescribeStacks"); (looks > 0) != (status == 200) {
			t.Errorf("status %d: %d looks", status, looks)
		}
	}
}

// Tenka answers the calls for a composite stack itself.
func TestAnAcceptedCallForACompositeStackIsReported(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		backend, emulator := slowEmulator(t)
		backend.set("CREATE_COMPLETE")
		if !accepted {
			backend.failing["CreateStack"] = 1
		}
		routes := &ServiceRoutes{emulator: emulator, external: map[string]bool{"cloudformation": true}, stacks: &routedStacks{poolMFA: true, plans: map[string]*routedPlan{}}}
		output := &safeOutput{}
		routes.ReportProgress(output)
		routes.progress.tick = time.Millisecond
		create := cfnFields("CreateStack", "Survey")
		create.Set("TemplateBody", totpPoolStack)
		w := operatorCall(t, routes, create)
		if !accepted {
			time.Sleep(20 * time.Millisecond)
			routes.progress.close()
		}
		routes.progress.work.Wait()
		if line := output.lines()[0]; (w.Code == 200) != accepted || strings.HasSuffix(line, "Stack Survey (us-east-1), 0:00: CREATE_COMPLETE") != accepted {
			t.Errorf("accepted %v: %d %s %q", accepted, w.Code, w.Body, line)
		}
	}
}

func TestProgressDoesNotControlTheTerminal(t *testing.T) {
	routes, output := watchedRoutes(t, nil)
	routes.ReportPage("https://127.0.0.1:40103/", "/private/sdk/open-browser")
	routes.progress.tell("%s", "red \x1b[31m\r\n\u202e[progress] text "+strings.Repeat("本", 700))
	lines := output.lines()
	if len(lines) != 2 || lines[0] != "[progress] https://127.0.0.1:40103/ is published. A browser that reaches it: /private/sdk/open-browser" ||
		!strings.HasPrefix(lines[1], "[progress] red [31m [progress] text 本") || len([]rune(lines[1])) > 620 {
		t.Errorf("%q", lines)
	}
	(&ServiceRoutes{}).ReportPage("https://127.0.0.1:1/", "")
}

// The operator sees the phases of a build and why it failed, but no secret.
func TestTheOperatorSeesHowFarABuildIs(t *testing.T) {
	h, _, _ := weatherBuild(t, "exec cat", time.Hour, nil)
	h.Reached("BUILD")
	h.Ended("SUCCEEDED", "") // Nobody reads it.
	routes, output := watchedRoutes(t, nil)
	h.builds.routes.progress = routes.progress
	h.log.hidden = []string{"synthetic-secret"}
	wait := func(lines int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); len(output.lines()) < lines || output.lines()[0] == ""; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%q", output.lines())
			}
		}
	}
	h.Reached("INSTALL")
	wait(1)
	h.Reached("BUILD")
	wait(2)
	h.Ended("FAILED", "exit status 1 of deploy --key synthetic-secret")
	routes.progress.work.Wait()
	want := []string{"phase INSTALL", "phase BUILD", "FAILED, because exit status 1 of deploy --key ***"}
	for i, line := range output.lines() {
		if len(output.lines()) != len(want) || line != "[progress] Build weather 1f0c, 0:00: "+want[i] {
			t.Errorf("%q", output.lines())
		}
	}
}

// A browser needs the pins of all sign-in pages next to the simulator.
func TestTheBrowserGetsThePinOfEachSignIn(t *testing.T) {
	parent := t.TempDir()
	pin := strings.Repeat("A", 43) + "="
	for name, text := range map[string]string{"one": pin + "\n", "two": strings.Repeat("B", 42) + "A=", "broken": "x,y", "short": "QQ=="} {
		if err := os.MkdirAll(filepath.Join(parent, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parent, name, BrowserPinFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	routes := &ServiceRoutes{entra: entraDirectory{parent, true}}
	if found := routes.EntraSignIn(); found.Pins != pin+","+strings.Repeat("B", 42)+"A=" || found.CA != "" {
		t.Errorf("%+v", found)
	}
	routes.entra = entraDirectory{path: parent}
	if found := routes.EntraSignIn(); found != (EntraSignIn{}) {
		t.Errorf("a directory that the operator named has no neighbours: %+v", found)
	}
}

func TestPages(t *testing.T) {
	b := BrowserEndpoints{origins: map[string]string{"127.0.0.1:43210": "EDGEX2", "127.0.0.1:43110": "EDGEX1"}}
	if pages := strings.Join(b.Pages(), " "); pages != "https://127.0.0.1:43110/ https://127.0.0.1:43210/" {
		t.Error(pages)
	}
}
