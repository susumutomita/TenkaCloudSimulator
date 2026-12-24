package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// pathTemplate has the API path /p1/p2/p3/p4/<last>.
func pathTemplate(last string, more ...string) string {
	resources := []string{`"Api":{"Type":"AWS::ApiGateway::RestApi","Properties":{"Name":"desk"}}`}
	for i, text := range []string{"p1", "p2", "p3", "p4", last} {
		parent := fmt.Sprintf(`{"Ref":"P%d"}`, i)
		if i == 0 {
			parent = `{"Fn::GetAtt":["Api","RootResourceId"]}`
		}
		resources = append(resources, fmt.Sprintf(`"P%d":{"Type":"AWS::ApiGateway::Resource","Properties":{"RestApiId":{"Ref":"Api"},"PathPart":"%s","ParentId":%s}}`, i+1, text, parent))
	}
	return testTemplate(append(resources, more...)...)
}

// pathRow is one resource in a list of a stack.
func pathRow(id, kind, status string) string {
	return "<member><LogicalResourceId>" + id + "</LogicalResourceId><PhysicalResourceId>id-" + id + "</PhysicalResourceId><ResourceType>" + kind + "</ResourceType><ResourceStatus>" + status + "</ResourceStatus></member>"
}

const pathList = `<R><ListStackResourcesResult><StackResourceSummaries>%s</StackResourceSummaries>%s</ListStackResourcesResult></R>`

// answerPaths lists the parts P1 to P5 of the stack on two pages.
func answerPaths(w http.ResponseWriter, form url.Values) {
	const part = provision.PathType
	if form.Get("NextToken") == "more" {
		_, _ = fmt.Fprintf(w, pathList, pathRow("P3", part, "CREATE_COMPLETE")+pathRow("P4", part, "CREATE_COMPLETE")+pathRow("P5", part, "CREATE_COMPLETE"), "")
		return
	}
	_, _ = fmt.Fprintf(w, pathList, pathRow("P1", part, "CREATE_COMPLETE")+pathRow("P2", part, "UPDATE_COMPLETE"), "<NextToken>more</NextToken>")
}

// The AWS Emulator cannot plan an update of a stack with a path of more than
// three parts, unless a deep part names its parent by the physical ID.
func TestAnUpdateOfAStackWithDeepPathsNamesTheirParents(t *testing.T) {
	const topic = `"Topic":{"Type":"AWS::SNS::Topic"}`
	source := pathTemplate("p5")
	change := func(template string, fields ...string) url.Values {
		form := url.Values{"Action": {"CreateChangeSet"}, "Version": {"2010-05-15"}, "StackName": {"s"}, "ChangeSetName": {"c"}, "TemplateBody": {template}}
		for i := 0; i < len(fields); i += 2 {
			form.Set(fields[i], fields[i+1])
		}
		return form
	}
	const key, value = "Parameters.member.1.ParameterKey", "Parameters.member.1.ParameterValue"
	for name, test := range map[string]struct {
		form   url.Values
		types  []string
		stack  string // the present template; empty without a stack
		named  bool   // the parents are named
		listed int    // reads of the resources of the stack
	}{
		"another resource":                  {updateStack(pathTemplate("p5", topic)), provision.Types, source, true, 2},
		"another resource in a change set":  {change(pathTemplate("p5", topic)), provision.Types, source, true, 2},
		"only this type":                    {updateStack(pathTemplate("p5", topic)), []string{provision.PathType}, source, true, 2},
		"nothing":                           {updateStack(source), provision.Types, source, false, 0},
		"nothing, with the kept parameters": {change(source, key, "Text", "Parameters.member.1.UsePreviousValue", "true"), provision.Types, source, false, 0},
		"a parameter":                       {change(source, key, "Text", value, "a"), provision.Types, source, true, 2},
		"a change in a prepared stack":      {updateStack(pathTemplate("p5", testPool, topic)), provision.Types, pathTemplate("p5", testPool), true, 2},
		"a stack from before the policy":    {updateStack(pathTemplate("p5", testPool)), provision.Types, pathTemplate("p5", testPool), true, 2},
		"a new stack":                       {createStack(source), provision.Types, "", false, 0},
		"a new stack in a change set":       {change(source, "ChangeSetType", "CREATE"), provision.Types, "", false, 0},
		"a policy without the type":         {updateStack(pathTemplate("p5", topic)), []string{"AWS::IAM::Role"}, source, false, 0},
		"a short path":                      {updateStack(testTemplate(topic)), provision.Types, source, false, 0},
	} {
		f := newFakeEmulator(t)
		routes := typedRoutes(t, f, test.types)
		listed, read := 0, false
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
			switch operation {
			case "ListStackResources":
				listed++
				answerPaths(w, form)
			case "GetTemplate":
				read = true
			}
			return operation == "ListStackResources"
		}
		f.template = test.stack
		original := test.form.Get("TemplateBody")
		w := operatorCall(t, routes, test.form)
		if w.Code != http.StatusOK || listed != test.listed {
			t.Errorf("%s: %d %s, %d reads", name, w.Code, w.Body, listed)
			continue
		}
		if test.stack == "" && read {
			t.Errorf("%s: read a template that is not there", name)
		}
		parents, _ := json.Marshal([]any{parentOf(f, "P1"), parentOf(f, "P3"), parentOf(f, "P4"), parentOf(f, "P5")})
		want := `[{"Fn::GetAtt":["Api","RootResourceId"]},{"Ref":"P2"},{"Ref":"P3"},{"Ref":"P4"}]`
		if test.named {
			want = `[{"Fn::GetAtt":["Api","RootResourceId"]},{"Ref":"P2"},"id-P3","id-P4"]`
		}
		if name == "a short path" {
			want = "[null,null,null,null]"
		}
		if string(parents) != want {
			t.Errorf("%s: parents %s", name, parents)
		}
		if shown, ok := provision.Original([]byte(f.stack.Get("TemplateBody")), "operator-secret"); test.named && (!ok || string(shown) != original) {
			t.Errorf("%s: the original is %s", name, shown)
		}
		if test.named != (f.sent()["PoolTenkaMfa"] != nil) && strings.Contains(original, testPool) {
			t.Errorf("%s: the work for the pool is missing", name)
		}
	}
}

func parentOf(f *fakeEmulator, id string) any {
	return object(object(f.sent()[id])["Properties"])["ParentId"]
}

// The same template once more is no change for CloudFormation, before and after
// an update that named the parents.
func TestARepeatedTemplateWithDeepPathsSendsTheSameText(t *testing.T) {
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
		if operation == "ListStackResources" {
			answerPaths(w, form)
		}
		return operation == "ListStackResources"
	}
	changed := pathTemplate("p5", testPool, `"Topic":{"Type":"AWS::SNS::Topic"}`)
	var sent []string
	for _, form := range []url.Values{createStack(pathTemplate("p5", testPool)), updateStack(pathTemplate("p5", testPool)), updateStack(changed), updateStack(changed), updateStack(changed)} {
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		f.template = f.stack.Get("TemplateBody")
		sent = append(sent, f.template)
	}
	if sent[0] != sent[1] || sent[1] == sent[2] || sent[2] != sent[3] || sent[3] != sent[4] || !strings.Contains(sent[2], `"id-P4"`) {
		t.Errorf("sent %s", strings.Join(sent, "\n"))
	}
}

func TestAnUpdateWithDeepPathsNeedsTheWholeListOfTheStack(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		text   string
	}{
		"a refusal":            {http.StatusBadRequest, "<R/>"},
		"no list":              {http.StatusOK, "<R/>"},
		"a cut answer":         {http.StatusOK, "<R><ListStackResourcesResult>"},
		"the same token":       {http.StatusOK, fmt.Sprintf(pathList, "", "<NextToken>a</NextToken>")},
		"a list with an error": {http.StatusBadGateway, fmt.Sprintf(pathList, "", "")},
	} {
		f := newFakeEmulator(t)
		routes := provisioningRoutes(t, f)
		f.template = pathTemplate("p5")
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "ListStackResources" {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.text)
			}
			return operation == "ListStackResources"
		}
		w := operatorCall(t, routes, updateStack(pathTemplate("other")))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot read the resources of the stack s") || f.stack != nil {
			t.Errorf("%s: %d %s, sent %v", name, w.Code, w.Body, f.stack)
		}
	}
}

func TestAnUpdateNamesOnlyParentsThatTheStackHasNow(t *testing.T) {
	for name, row := range map[string]string{
		"a removed part":            pathRow("P4", provision.PathType, "DELETE_COMPLETE"),
		"a part that failed":        pathRow("P4", provision.PathType, "UPDATE_FAILED"),
		"a part that is on its way": pathRow("P4", provision.PathType, "CREATE_IN_PROGRESS"),
		"another type":              pathRow("P4", "AWS::SNS::Topic", "CREATE_COMPLETE"),
		"no part":                   "",
	} {
		f := newFakeEmulator(t)
		routes := provisioningRoutes(t, f)
		f.template = pathTemplate("p5")
		f.more = func(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "ListStackResources" {
				rows := row
				for _, id := range []string{"P1", "P2", "P3"} {
					rows += pathRow(id, provision.PathType, "CREATE_COMPLETE")
				}
				_, _ = fmt.Fprintf(w, pathList, rows, "")
			}
			return operation == "ListStackResources"
		}
		w := operatorCall(t, routes, updateStack(pathTemplate("other")))
		parents, _ := json.Marshal([]any{parentOf(f, "P4"), parentOf(f, "P5")})
		if w.Code != http.StatusOK || string(parents) != `["id-P3",{"Ref":"P4"}]` {
			t.Errorf("%s: %d %s, parents %s", name, w.Code, w.Body, parents)
		}
	}
}
