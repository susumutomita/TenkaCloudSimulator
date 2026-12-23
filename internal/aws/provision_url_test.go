package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const urlFunction = "arn:aws:lambda:us-east-1:000000000000:function:"

// urlCloud has the functions tide and wind in the test stack, and moon in
// another one.
type urlCloud struct {
	*fakeEmulator
	urls    map[string]string // ARN to the last settings
	list    []stackResource   // DescribeStackResources, without URLs of its own
	created string            // when the emulator created the URLs
}

func newURLCloud(t *testing.T) *urlCloud {
	c := &urlCloud{fakeEmulator: newFakeEmulator(t), urls: map[string]string{}}
	c.more = c.serve
	return c
}

func (c *urlCloud) serve(w http.ResponseWriter, r *http.Request, operation string, _ url.Values, body []byte) bool {
	parts := strings.Split(r.URL.Path, "/")
	switch {
	case operation == "DescribeStackResources":
		_, _ = io.WriteString(w, "<R><DescribeStackResourcesResult><StackResources>")
		for _, one := range c.list {
			_, _ = fmt.Fprintf(w, "<member><LogicalResourceId>%s</LogicalResourceId><PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType></member>", one.Logical, one.Physical, one.Type)
		}
		_, _ = io.WriteString(w, "</StackResources></DescribeStackResourcesResult></R>")
	case strings.HasPrefix(r.URL.Path, "/2015-03-31/functions/"):
		stack := map[string]string{"tide": testStack, "wind": testStack, "moon": strings.Replace(testStack, "/s/", "/other/", 1)}[parts[3]]
		if stack == "" {
			w.WriteHeader(http.StatusNotFound)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Configuration": map[string]string{"FunctionArn": urlFunction + parts[3]}, "Tags": map[string]string{"aws:cloudformation:stack-id": stack}})
	case strings.HasPrefix(r.URL.Path, "/2021-10-31/functions/"):
		arn := urlFunction + parts[3]
		if alias := r.URL.Query().Get("Qualifier"); alias != "" {
			arn += ":" + alias
		}
		_, exists := c.urls[arn]
		code := http.StatusOK
		switch {
		case r.Method == http.MethodPost && exists:
			code = http.StatusConflict
		case r.Method != http.MethodPost && !exists:
			code = http.StatusNotFound
		case r.Method == http.MethodDelete:
			delete(c.urls, arn)
			w.WriteHeader(http.StatusNoContent)
			return true
		case r.Method != http.MethodGet:
			c.urls[arn] = r.Method + " " + string(body)
		}
		w.WriteHeader(code)
		if code != http.StatusOK {
			_, _ = fmt.Fprintf(w, `{"Message":"no: %d"}`, code)
			return true
		}
		answer := map[string]any{}
		_, settings, _ := strings.Cut(c.urls[arn], " ")
		_ = json.Unmarshal([]byte(settings), &answer)
		answer["FunctionUrl"], answer["FunctionArn"] = "https://"+strings.ReplaceAll(strings.TrimPrefix(arn, urlFunction), ":", "-")+".example/", arn
		answer["CreationTime"] = c.created
		_ = json.NewEncoder(w).Encode(answer)
	default:
		return false
	}
	return true
}

// ask sends a request for the resource Url as CloudFormation does.
func (c *urlCloud) ask(t *testing.T, channel *provisionChannel, kind, status, physical string, properties map[string]any) customResponse {
	t.Helper()
	c.resources = map[string]string{"Url": fmt.Sprintf("<PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus>", physical, provision.FunctionURLType, status)}
	if strings.HasSuffix(status, "_COMPLETE") {
		c.state = status
	}
	if properties == nil {
		properties = map[string]any{}
	}
	message, _ := json.Marshal(sealed(map[string]any{"RequestType": kind, "ResponseURL": "https://" + c.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": "Url",
		"ResourceType": provision.FunctionURLType, "PhysicalResourceId": physical, "ResourceProperties": properties}))
	defer channel.forget(message)
	c.answers = nil
	if err := channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(c.answers) != 1 {
		t.Fatalf("%v %v", err, c.answers)
	}
	return c.answers[0]
}

func urlChannel(t *testing.T, c *urlCloud) *provisionChannel {
	channel := provisioningRoutes(t, c.fakeEmulator).provisioner.channel
	channel.patience = time.Second
	return channel
}

func TestAFunctionURLFollowsItsStack(t *testing.T) {
	c := newURLCloud(t)
	channel := urlChannel(t, c)
	step := func(name, kind, status, physical string, properties map[string]any, arn, settings string) {
		t.Helper()
		got := c.ask(t, channel, kind, status, physical, properties)
		if got.Status != "SUCCESS" || got.PhysicalResourceId != arn || c.urls[arn] != settings {
			t.Errorf("%s: %+v, %v", name, got, c.urls)
		}
		if kind != "Delete" && (got.Data["FunctionArn"] != arn || got.Data["FunctionUrl"] != "https://"+strings.ReplaceAll(strings.TrimPrefix(arn, urlFunction), ":", "-")+".example/") {
			t.Errorf("%s: %v", name, got.Data)
		}
	}
	tide, wind := urlFunction+"tide", urlFunction+"wind"
	// The stack lists the resource itself and the URL of another function.
	c.list = []stackResource{{Logical: "Url", Physical: tide, Type: provision.FunctionURLType}, {Logical: "Other", Physical: urlFunction + "moon", Type: provision.FunctionURLType}}
	step("create", "Create", "CREATE_IN_PROGRESS", "", map[string]any{"TargetFunctionArn": tide, "AuthType": "AWS_IAM", "InvokeMode": "RESPONSE_STREAM", "ServiceToken": testTopic},
		tide, `POST {"AuthType":"AWS_IAM","InvokeMode":"RESPONSE_STREAM","Cors":{}}`)
	cors := map[string]any{"AllowCredentials": "true", "AllowHeaders": []string{"x"}, "AllowMethods": []string{"GET"}, "AllowOrigins": []string{"*"}, "ExposeHeaders": []string{"y"}, "MaxAge": "300"}
	step("change the settings", "Update", "UPDATE_IN_PROGRESS", tide, map[string]any{"TargetFunctionArn": "tide", "AuthType": "NONE", "Cors": cors},
		tide, `PUT {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":true,"AllowHeaders":["x"],"AllowMethods":["GET"],"AllowOrigins":["*"],"ExposeHeaders":["y"],"MaxAge":300}}`)
	c.created = "2026-12-22T10:00:05.9Z" // when the update began
	step("change the function", "Update", "UPDATE_IN_PROGRESS", tide, map[string]any{"TargetFunctionArn": wind, "AuthType": "NONE", "Cors": map[string]any{"MaxAge": 5, "AllowCredentials": false}},
		wind, `POST {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":false,"MaxAge":5}}`)
	// A second delivery of the request finds the URL that the first one made. The
	// answer of the first one can be lost.
	step("ask again", "Update", "UPDATE_IN_PROGRESS", tide, map[string]any{"TargetFunctionArn": wind, "AuthType": "NONE", "Cors": map[string]any{"MaxAge": 5, "AllowCredentials": false}},
		wind, `POST {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":false,"MaxAge":5}}`)
	// A later update does not take a URL that is there. Only a rollback does.
	other, same := map[string]any{"TargetFunctionArn": tide, "AuthType": "AWS_IAM"}, map[string]any{"TargetFunctionArn": tide, "AuthType": "NONE", "Cors": cors}
	for _, test := range []struct {
		created    string
		properties map[string]any
	}{
		{"2026-12-22T10:00:05.8Z", other}, {"2026-12-22T10:00:05.8Z", same},
		{"2026-12-22T10:00:05.9Z", other}, // Another new resource made it in this update.
	} {
		before, properties := c.urls[tide], test.properties
		c.created = test.created
		if got := c.ask(t, channel, "Update", "UPDATE_IN_PROGRESS", wind, properties); got.Status != "FAILED" || got.PhysicalResourceId != wind || !strings.Contains(got.Reason, "the function already has a function URL") || c.urls[tide] != before {
			t.Errorf("an update took a URL that exists: %+v, %v", got, c.urls)
		}
	}
	c.state = "UPDATE_ROLLBACK_IN_PROGRESS"
	step("go back", "Update", "UPDATE_IN_PROGRESS", wind, map[string]any{"TargetFunctionArn": tide, "AuthType": "NONE"},
		tide, `PUT {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{}}`)
	if got := c.ask(t, channel, "Delete", "UPDATE_COMPLETE", wind, nil); got.Status != "FAILED" || c.urls[wind] == "" {
		t.Errorf("a stack at rest deleted a URL: %+v, %v", got, c.urls)
	}
	c.state = "UPDATE_IN_PROGRESS"
	step("delete the replaced one", "Delete", "DELETE_IN_PROGRESS", wind, nil, wind, "")
	// The emulator undoes a creation under a name of its own, and does not list
	// the resource then. Its events tell whether there is a URL.
	c.rollback = true
	c.urls[wind] = "kept"
	step("undo a creation that failed", "Delete", "DELETE_IN_PROGRESS", "s-Url-1", nil, "s-Url-1", "")
	if c.urls[wind] != "kept" {
		t.Error("the URL of another resource was deleted")
	}
	c.rollback = false
	delete(c.urls, wind)
	step("add an alias", "Create", "CREATE_IN_PROGRESS", "", map[string]any{"TargetFunctionArn": "000000000000:function:tide", "Qualifier": "live", "AuthType": "NONE"},
		tide+":live", `POST {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{}}`)
	step("name the alias in the ARN", "Update", "UPDATE_IN_PROGRESS", tide+":live", map[string]any{"TargetFunctionArn": tide + ":live", "Qualifier": "live", "AuthType": "AWS_IAM"},
		tide+":live", `PUT {"AuthType":"AWS_IAM","InvokeMode":"BUFFERED","Cors":{}}`)
	step("delete the alias", "Delete", "DELETE_IN_PROGRESS", tide+":live", nil, tide+":live", "")
	if len(c.urls) != 1 {
		t.Errorf("%v", c.urls)
	}
	step("delete", "Delete", "DELETE_IN_PROGRESS", tide, nil, tide, "")
	step("delete again", "Delete", "DELETE_IN_PROGRESS", tide, nil, tide, "")
	step("delete what was never created", "Delete", "DELETE_IN_PROGRESS", "Url", nil, "Url", "")
	step("delete after the function", "Delete", "DELETE_IN_PROGRESS", urlFunction+"gone", nil, urlFunction+"gone", "")
}

func TestAFunctionURLStaysWithinItsStack(t *testing.T) {
	good := func(change ...any) map[string]any {
		properties := map[string]any{"TargetFunctionArn": urlFunction + "tide", "AuthType": "NONE"}
		for i := 0; i < len(change); i += 2 {
			properties[change[i].(string)] = change[i+1]
		}
		return properties
	}
	tide := urlFunction + "tide"
	for name, test := range map[string]struct {
		kind, status, physical string
		properties             map[string]any
		list                   []stackResource
		want                   string
	}{
		"an idle stack":              {"Create", "CREATE_COMPLETE", "", good(), nil, "CreateFunctionUrlConfig failed: StackId: "},
		"another account":            {"Delete", "DELETE_IN_PROGRESS", strings.Replace(tide, "000000000000", "111111111111", 1), nil, nil, "it is not the ARN of a function of the stack"},
		"an idle stack deletes":      {"Delete", "UPDATE_COMPLETE", tide, nil, nil, "DeleteFunctionUrlConfig failed: StackId: "},
		"a function elsewhere":       {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "moon"), nil, "GetFunction failed: TargetFunctionArn: "},
		"delete elsewhere":           {"Delete", "DELETE_IN_PROGRESS", urlFunction + "moon", nil, nil, "GetFunction failed: TargetFunctionArn: "},
		"no function":                {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "gone"), nil, "the function does not exist"},
		"another Region":             {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", strings.Replace(tide, "us-east-1", "eu-west-1", 1)), nil, "invalid TargetFunctionArn"},
		"another account's function": {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", strings.Replace(tide, "000000000000", "111111111111", 1)), nil, "the function belongs to another account"},
		"a part with an account":     {"Update", "UPDATE_IN_PROGRESS", tide, good("TargetFunctionArn", "111111111111:function:tide"), nil, "the function belongs to another account"},
		"a path":                     {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "tide/../moon"), nil, "invalid TargetFunctionArn"},
		"two aliases":                {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", tide+":live", "Qualifier", "next"), nil, "invalid TargetFunctionArn"},
		"a physical ID of a path":    {"Delete", "DELETE_IN_PROGRESS", "arn:aws:lambda:us-east-1:000000000000:function:tide/url", nil, nil, "invalid TargetFunctionArn"},
		"an age that is no number":   {"Create", "CREATE_IN_PROGRESS", "", good("Cors", map[string]any{"MaxAge": "long"}), nil, "invalid properties"},
		"an update to a used URL":    {"Update", "UPDATE_IN_PROGRESS", urlFunction + "wind", good(), []stackResource{{Logical: "Other", Physical: tide, Type: provision.FunctionURLType}}, "belongs to another resource of the stack"},
		"a deletion of a used URL":   {"Delete", "DELETE_IN_PROGRESS", tide, nil, []stackResource{{Logical: "Other", Physical: tide, Type: provision.FunctionURLType}}, "belongs to another resource of the stack"},
		"a second URL of a function": {"Create", "CREATE_IN_PROGRESS", "", good(), nil, "the function already has a function URL"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newURLCloud(t)
			c.list = test.list
			c.urls[tide], c.urls[urlFunction+"moon"] = "kept", "kept"
			got := c.ask(t, urlChannel(t, c), test.kind, test.status, test.physical, test.properties)
			if got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || c.urls[tide] != "kept" || c.urls[urlFunction+"moon"] != "kept" || len(c.urls) != 2 {
				t.Errorf("%+v, %v", got, c.urls)
			}
			// The rollback deletes what this answer names.
			if test.kind == "Create" && got.PhysicalResourceId != "Url" {
				t.Errorf("a failed creation names %s", got.PhysicalResourceId)
			}
		})
	}
	for _, path := range []string{"GET /2015-03-31/functions/tide", "DescribeStackResources", "PUT /2021-10-31/functions/tide/url", "GET /2021-10-31/functions/tide/url", "DELETE /2021-10-31/functions/tide/url"} {
		kind, status := "Update", "UPDATE_IN_PROGRESS"
		if strings.HasPrefix(path, "DELETE") {
			kind, status = "Delete", "DELETE_IN_PROGRESS"
		}
		c := newURLCloud(t)
		c.urls[tide] = "kept"
		c.status[path] = http.StatusForbidden
		if got := c.ask(t, urlChannel(t, c), kind, status, tide, good()); got.Status != "FAILED" || got.PhysicalResourceId != tide || strings.Contains(got.Reason, "unexpected error") || !strings.Contains(got.Reason, " failed: ") {
			t.Errorf("%s fails: %+v", path, got)
		}
	}
}

// The Lambda API can answer something else than the function URL of the stack.
func TestAnswersAboutAFunctionURL(t *testing.T) {
	tide := urlFunction + "tide"
	for name, test := range map[string]struct {
		kind, method string
		status       int
		answer, want string
	}{
		"no address":                 {"Create", http.MethodPost, http.StatusCreated, `{"FunctionArn":"` + tide + `"}`, "CreateFunctionUrlConfig failed: TargetFunctionArn: "},
		"another function":           {"Create", http.MethodPost, http.StatusCreated, `{"FunctionArn":"` + urlFunction + `moon","FunctionUrl":"https://moon.example/"}`, "CreateFunctionUrlConfig failed: TargetFunctionArn: "},
		"no JSON":                    {"Create", http.MethodPost, http.StatusCreated, `<html>`, "CreateFunctionUrlConfig failed: TargetFunctionArn: "},
		"a URL without its function": {"Update", http.MethodGet, http.StatusOK, `{"FunctionUrl":"https://tide.example/"}`, "GetFunctionUrlConfig failed: TargetFunctionArn: "},
		"deleted in the meantime":    {"Delete", http.MethodDelete, http.StatusNotFound, `{"Message":"no"}`, ""},
		"not deleted":                {"Delete", http.MethodDelete, http.StatusConflict, `{"Message":"busy"}`, "DeleteFunctionUrlConfig failed: PhysicalResourceId: "},
	} {
		c := newURLCloud(t)
		physical := ""
		if test.kind != "Create" {
			physical, c.urls[tide] = tide, "kept"
		}
		c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if r.Method != test.method || !strings.HasSuffix(r.URL.Path, "/url") {
				return c.serve(w, r, operation, form, body)
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.answer)
			return true
		}
		got := c.ask(t, urlChannel(t, c), test.kind, "", physical, map[string]any{"TargetFunctionArn": tide, "AuthType": "NONE"})
		if (got.Status == "SUCCESS") != (test.want == "") || !strings.Contains(got.Reason, test.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A rollback is an operation of its own. The URL that it undoes is in the
// events of the change before it. In a large stack, the emulator has dropped
// them. Then the time of the URL and that of the change decide.
func TestARollbackDeletesTheFunctionURLOfItsChange(t *testing.T) {
	event := func(logical, kind, physical, status, operation, operationKind string) string {
		return "<member><LogicalResourceId>" + logical + "</LogicalResourceId><ResourceType>" + kind + "</ResourceType><PhysicalResourceId>" + physical + "</PhysicalResourceId><ResourceStatus>" + status + "</ResourceStatus><OperationId>" + operation + "</OperationId><OperationType>" + operationKind + "</OperationType><StartTime>2026-12-22T10:00:00Z</StartTime></member>"
	}
	const stack, during, before = "AWS::CloudFormation::Stack", "2026-12-22T10:00:01.5Z", "2026-12-22T10:00:00.5Z"
	tide, wind := urlFunction+"tide", urlFunction+"wind"
	undo := event("Url", provision.FunctionURLType, "s-Url-1", "DELETE_IN_PROGRESS", "undo", "ROLLBACK") + event("s", stack, testStack, "UPDATE_ROLLBACK_IN_PROGRESS", "undo", "ROLLBACK")
	begun := event("s", stack, testStack, "UPDATE_IN_PROGRESS", "change", "UPDATE_STACK")
	older := event("Url", provision.FunctionURLType, tide, "CREATE_COMPLETE", "older", "CREATE_STACK") + event("s", stack, testStack, "CREATE_IN_PROGRESS", "older", "CREATE_STACK")
	older = strings.ReplaceAll(older, "T10:", "T09:")
	made := event("Url", provision.FunctionURLType, wind, "CREATE_COMPLETE", "change", "UPDATE_STACK")
	other := event("Other", provision.FunctionURLType, tide, "CREATE_COMPLETE", "change", "UPDATE_STACK")
	target := map[string]any{"TargetFunctionArn": wind}
	for name, test := range map[string]struct {
		events     string
		created    string // when the emulator created the URLs
		properties map[string]any
		want       string // a part of the reason, or nothing
		stays      bool
	}{
		"a URL that was created":               {undo + made + begun + older, before, target, "", false},
		"a URL that was never created":         {undo + event("Url", provision.FunctionURLType, "s-Url-1", "CREATE_FAILED", "change", "UPDATE_STACK") + begun + older, during, target, "", true},
		"a URL of another resource":            {undo + other + begun + older, during, target, "", true},
		"a URL of a new stack":                 {undo + strings.ReplaceAll(made, "UPDATE_STACK", "CREATE_STACK") + event("s", stack, testStack, "CREATE_IN_PROGRESS", "change", "CREATE_STACK"), before, target, "", false},
		"no URL of a new stack":                {undo + event("s", stack, testStack, "CREATE_IN_PROGRESS", "change", "CREATE_STACK"), during, target, "", true},
		"a change set between":                 {undo + event("s", stack, testStack, "REVIEW_IN_PROGRESS", "set", "CREATE_CHANGESET") + made + begun + older, before, target, "", false},
		"a continued rollback":                 {strings.ReplaceAll(strings.ReplaceAll(undo, ">undo<", ">again<"), ">ROLLBACK<", ">CONTINUE_ROLLBACK<") + undo + made + begun + older, before, target, "", false},
		"without the start of the change":      {undo + made + other, before, target, "", false},
		"without the creation":                 {undo + other, during, target, "", false},
		"without any event of the change":      {undo, during, target, "", false},
		"without the creation of an older one": {undo + other, before, target, "", true},
		"without the creation or a target":     {undo, during, nil, "", true},
		"with properties of another type":      {undo, during, map[string]any{"TargetFunctionArn": 1}, "", true},
		"without the creation or its time":     {undo, "", target, "CreationTime", true},
		"a function of another account":        {undo, during, map[string]any{"TargetFunctionArn": strings.Replace(wind, "000000000000", "111111111111", 1)}, "", true},
		"the function is gone":                 {undo, during, map[string]any{"TargetFunctionArn": urlFunction + "gone"}, "", true},
	} {
		c := newURLCloud(t)
		c.urls[tide], c.urls[wind], c.rollback, c.created = "kept", "kept", true, test.created
		c.state = "UPDATE_ROLLBACK_IN_PROGRESS"
		c.operations = []fakeOperation{{"undo", "ROLLBACK", trailStart.Add(2 * time.Second), time.Time{}}, {"change", "UPDATE_STACK", trailStart.Add(time.Second), trailStart.Add(2 * time.Second)}, {"older", "CREATE_STACK", trailStart.Add(-time.Hour), trailStart.Add(-time.Hour)}}
		c.trail = []trailEvent{{1, trailCall("UpdateStack", "EmulatorOperator", `"responseElements":{"operationId":"change"}`)}, {0, trailCall("ContinueUpdateRollback", "EmulatorOperator", `"requestParameters":{"stackName":"s"}`)}}
		c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if operation != "DescribeEvents" || form.Get("OperationId") != "" {
				return c.serve(w, r, operation, form, body)
			}
			_, _ = io.WriteString(w, "<R><DescribeEventsResult><OperationEvents>"+test.events+"</OperationEvents></DescribeEventsResult></R>")
			return true
		}
		got := c.ask(t, urlChannel(t, c), "Delete", "DELETE_IN_PROGRESS", "s-Url-1", test.properties)
		if (got.Status == "SUCCESS") != (test.want == "") || !strings.Contains(got.Reason, test.want) || got.PhysicalResourceId != "s-Url-1" || (c.urls[wind] != "") != test.stays || c.urls[tide] == "" {
			t.Errorf("%s: %+v, %v", name, got, c.urls)
		}
	}
}

// A role can be limited to one kind of authorization.
func TestAStackNeedsThePermissionForItsFunctionURL(t *testing.T) {
	tide := urlFunction + "tide"
	for name, test := range map[string]struct{ kind, status, action, present, wanted, asked string }{
		"create":                {"Create", "CREATE_IN_PROGRESS", "lambda:CreateFunctionUrlConfig", "", "AWS_IAM", "AWS_IAM"},
		"change":                {"Update", "UPDATE_IN_PROGRESS", "lambda:UpdateFunctionUrlConfig", "AWS_IAM", "NONE", "NONE"},
		"move":                  {"Update", "UPDATE_IN_PROGRESS", "lambda:CreateFunctionUrlConfig", "", "NONE", "NONE"},
		"delete":                {"Delete", "DELETE_IN_PROGRESS", "lambda:DeleteFunctionUrlConfig", "NONE", "AWS_IAM", "NONE"},
		"undo a refused change": {"Update", "UPDATE_IN_PROGRESS", "", "NONE", "NONE", ""},
		"delete what is gone":   {"Delete", "DELETE_IN_PROGRESS", "", "", "NONE", ""},
	} {
		for _, allowed := range []bool{true, false} {
			c := newURLCloud(t)
			before := ""
			if test.present != "" {
				before = `PUT {"AuthType":"` + test.present + `","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":false,"MaxAge":0}}`
				c.urls[tide] = before
			}
			asked := ""
			c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", keys: []string{"lambda:FunctionUrlAuthType"}, allowed: func(action, resource string, stated map[string]string) bool {
				asked += action + " " + resource + " " + stated["lambda:functionurlauthtype"]
				return allowed
			}}}
			channel := deployChannel(t, c.fakeEmulator)
			c.trail = startedBy(deployKey)
			physical := tide
			if test.kind == "Create" {
				physical = ""
			}
			got := c.ask(t, channel, test.kind, test.status, physical, map[string]any{"TargetFunctionArn": tide, "AuthType": test.wanted})
			want := ""
			if test.action != "" {
				want = test.action + " " + tide + " string " + test.asked
			}
			succeeds := allowed || test.action == ""
			if asked != want || (got.Status == "SUCCESS") != succeeds || (c.urls[tide] != before) != (succeeds && test.action != "") {
				t.Errorf("%s, allowed %v: %+v, asked %q, %v", name, allowed, got, asked, c.urls)
			}
			if !succeeds && !strings.Contains(got.Reason, "the role that changes the stack is not allowed to do this") {
				t.Errorf("%s: %s", name, got.Reason)
			}
		}
	}
}

func TestATemplateWithAFunctionURL(t *testing.T) {
	c := newURLCloud(t)
	routes := provisioningRoutes(t, c.fakeEmulator)
	template := `{"Resources":{"Url":{"Type":"AWS::Lambda::Url","Condition":"C","DependsOn":"Fn","Properties":{"TargetFunctionArn":{"Ref":"Fn"},"AuthType":"NONE"}}},"Outputs":{"U":{"Value":{"Fn::GetAtt":["Url","FunctionUrl"]}}}}`
	if w := operatorCall(t, routes, createStack(template)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	sent, _ := json.Marshal(c.sent())
	if want := `{"Url":{"Condition":"C","DependsOn":"Fn","Properties":{"AuthType":"NONE","ServiceToken":"` + testTopic + `","TargetFunctionArn":{"Ref":"Fn"},"TenkaSeal":"` + provision.RequestSeal("operator-secret", testStack, provision.FunctionURLType, "Url") + `"},"Type":"Custom::TenkaFunctionUrl"}}`; string(sent) != want {
		t.Errorf("%s", sent)
	}
	for change, want := range map[string]string{`"AuthType":"NONE"|"AuthType":"NONE","Tags":[]`: "does not know the property Tags", `"AuthType":"NONE"|"InvokeMode":"BUFFERED"`: "needs TargetFunctionArn and AuthType", `"TargetFunctionArn"|"Qualifier"`: "needs TargetFunctionArn and AuthType"} {
		old, new, _ := strings.Cut(change, "|")
		if w := operatorCall(t, routes, createStack(strings.Replace(template, old, new, 1))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", change, w.Code, w.Body)
		}
	}
}
