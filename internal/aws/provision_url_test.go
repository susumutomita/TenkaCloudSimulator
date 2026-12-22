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

const urlFunction = "arn:aws:lambda:us-east-1:000000000000:function:"

// urlCloud has the functions tide and wind in the test stack, and moon in
// another one.
type urlCloud struct {
	*fakeEmulator
	urls map[string]string // ARN to the last settings
	list []stackResource   // DescribeStackResources, without URLs of its own
	// current is the physical ID that the stack lists, if it is not the one of
	// the request.
	current string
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
		_ = json.NewEncoder(w).Encode(map[string]string{"FunctionUrl": "https://" + strings.ReplaceAll(strings.TrimPrefix(arn, urlFunction), ":", "-") + ".example/", "FunctionArn": arn})
	default:
		return false
	}
	return true
}

// ask sends a request for the resource Url as CloudFormation does.
func (c *urlCloud) ask(t *testing.T, channel *provisionChannel, kind, status, physical string, properties map[string]any) customResponse {
	t.Helper()
	listed := physical
	if c.current != "" {
		listed = c.current
	}
	c.resources = map[string]string{"Url": fmt.Sprintf("<PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus>", listed, provision.FunctionURLType, status)}
	if properties == nil {
		properties = map[string]any{}
	}
	message, _ := json.Marshal(sealed(map[string]any{"RequestType": kind, "ResponseURL": "https://" + c.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": "Url",
		"ResourceType": provision.FunctionURLType, "PhysicalResourceId": physical, "ResourceProperties": properties}))
	defer channel.forget(message)
	c.answers = nil
	if err := channel.answer(t.Context(), "us-east-1", testTopic, message); err != nil || len(c.answers) != 1 {
		t.Fatalf("%v %v", err, c.answers)
	}
	return c.answers[0]
}

func urlChannel(t *testing.T, c *urlCloud) *provisionChannel {
	channel := provisioningRoutes(t, c.fakeEmulator).provisioner.channel
	channel.patience = 0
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
	step("create", "Create", "CREATE_IN_PROGRESS", "", map[string]any{"TargetFunctionArn": tide, "AuthType": "AWS_IAM", "InvokeMode": "RESPONSE_STREAM", "ServiceToken": testTopic},
		tide, `POST {"AuthType":"AWS_IAM","InvokeMode":"RESPONSE_STREAM","Cors":{}}`)
	cors := map[string]any{"AllowCredentials": "true", "AllowHeaders": []string{"x"}, "AllowMethods": []string{"GET"}, "AllowOrigins": []string{"*"}, "ExposeHeaders": []string{"y"}, "MaxAge": "300"}
	step("change the settings", "Update", "UPDATE_IN_PROGRESS", tide, map[string]any{"TargetFunctionArn": "tide", "AuthType": "NONE", "Cors": cors},
		tide, `PUT {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":true,"AllowHeaders":["x"],"AllowMethods":["GET"],"AllowOrigins":["*"],"ExposeHeaders":["y"],"MaxAge":300}}`)
	step("change the function", "Update", "UPDATE_IN_PROGRESS", tide, map[string]any{"TargetFunctionArn": wind, "AuthType": "NONE", "Cors": map[string]any{"MaxAge": 5, "AllowCredentials": false}},
		wind, `POST {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{"AllowCredentials":false,"MaxAge":5}}`)
	step("go back", "Update", "UPDATE_IN_PROGRESS", wind, map[string]any{"TargetFunctionArn": tide, "AuthType": "NONE"},
		tide, `PUT {"AuthType":"NONE","InvokeMode":"BUFFERED","Cors":{}}`)
	// The resource has another URL now, so no event names the old one.
	c.current, c.state = tide, "UPDATE_COMPLETE"
	if got := c.ask(t, channel, "Delete", "UPDATE_COMPLETE", wind, nil); got.Status != "FAILED" || c.urls[wind] == "" {
		t.Errorf("a stack at rest deleted a URL: %+v, %v", got, c.urls)
	}
	c.state = "UPDATE_IN_PROGRESS"
	step("delete the replaced one", "Delete", "UPDATE_COMPLETE", wind, nil, wind, "")
	// The emulator undoes a creation under a name of its own, and does not list
	// the resource then. Its events tell whether there is a URL.
	c.current, c.rollback = "", true
	c.urls[wind] = "kept"
	step("undo a creation that failed", "Delete", "DELETE_IN_PROGRESS", "s-Url-1", nil, "s-Url-1", "")
	if c.urls[wind] != "kept" {
		t.Error("the URL of another resource was deleted")
	}
	c.earlier = "<member><LogicalResourceId>Url</LogicalResourceId><PhysicalResourceId>" + wind + "</PhysicalResourceId><ResourceType>" + provision.FunctionURLType + "</ResourceType><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member>"
	if got := c.ask(t, channel, "Delete", "DELETE_IN_PROGRESS", "s-Url-1", nil); got.Status != "SUCCESS" || c.urls[wind] != "" {
		t.Errorf("undo a creation: %+v, %v", got, c.urls)
	}
	c.earlier, c.rollback = "", false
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
		"an idle stack":              {"Create", "CREATE_COMPLETE", "", good(), nil, "does not belong to a stack that is changing it"},
		"another change":             {"Update", "CREATE_IN_PROGRESS", tide, good(), nil, "does not belong to a stack that is changing it"},
		"another account":            {"Delete", "DELETE_IN_PROGRESS", strings.Replace(tide, "000000000000", "111111111111", 1), nil, nil, "is not the ARN of a function of the stack"},
		"an idle stack deletes":      {"Delete", "UPDATE_COMPLETE", tide, nil, nil, "belongs to a stack that keeps it"},
		"a function elsewhere":       {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "moon"), nil, "the function moon does not belong to the stack"},
		"delete elsewhere":           {"Delete", "DELETE_IN_PROGRESS", urlFunction + "moon", nil, nil, "the function moon does not belong to the stack"},
		"no function":                {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "gone"), nil, "the function gone does not exist"},
		"another Region":             {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", strings.Replace(tide, "us-east-1", "eu-west-1", 1)), nil, "invalid TargetFunctionArn"},
		"a path":                     {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", "tide/../moon"), nil, "invalid TargetFunctionArn"},
		"two aliases":                {"Create", "CREATE_IN_PROGRESS", "", good("TargetFunctionArn", tide+":live", "Qualifier", "next"), nil, "invalid TargetFunctionArn"},
		"a physical ID of a path":    {"Delete", "DELETE_IN_PROGRESS", "arn:aws:lambda:us-east-1:000000000000:function:tide/url", nil, nil, "invalid TargetFunctionArn"},
		"an age that is no number":   {"Create", "CREATE_IN_PROGRESS", "", good("Cors", map[string]any{"MaxAge": "long"}), nil, "invalid properties"},
		"an update to a used URL":    {"Update", "UPDATE_IN_PROGRESS", urlFunction + "wind", good(), []stackResource{{Logical: "Other", Physical: tide, Type: provision.FunctionURLType}}, "belongs to the resource Other"},
		"a deletion of a used URL":   {"Delete", "DELETE_IN_PROGRESS", tide, nil, []stackResource{{Logical: "Other", Physical: tide, Type: provision.FunctionURLType}}, "belongs to the resource Other"},
		"a second URL of a function": {"Create", "CREATE_IN_PROGRESS", "", good(), nil, "no: 409"},
	} {
		c := newURLCloud(t)
		c.list = test.list
		c.urls[tide], c.urls[urlFunction+"moon"] = "kept", "kept"
		got := c.ask(t, urlChannel(t, c), test.kind, test.status, test.physical, test.properties)
		if got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || c.urls[tide] != "kept" || c.urls[urlFunction+"moon"] != "kept" || len(c.urls) != 2 {
			t.Errorf("%s: %+v, %v", name, got, c.urls)
		}
		// The rollback deletes what this answer names.
		if test.kind == "Create" && got.PhysicalResourceId != "Url" {
			t.Errorf("%s: a failed creation names %s", name, got.PhysicalResourceId)
		}
	}
	for _, path := range []string{"GET /2015-03-31/functions/tide", "DescribeStackResources", "PUT /2021-10-31/functions/tide/url", "GET /2021-10-31/functions/tide/url", "DELETE /2021-10-31/functions/tide/url"} {
		kind, status := "Update", "UPDATE_IN_PROGRESS"
		if strings.HasPrefix(path, "DELETE") {
			kind, status = "Delete", "DELETE_IN_PROGRESS"
		}
		c := newURLCloud(t)
		c.urls[tide] = "kept"
		c.status[path] = http.StatusForbidden
		if got := c.ask(t, urlChannel(t, c), kind, status, tide, good()); got.Status != "FAILED" || got.PhysicalResourceId != tide || got.Reason == "" {
			t.Errorf("%s fails: %+v", path, got)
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
