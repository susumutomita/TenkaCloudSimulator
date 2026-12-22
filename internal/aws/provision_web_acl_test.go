package aws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	gateACL = "arn:aws:wafv2:us-east-1:000000000000:global/webacl/gate/00000000-0000-4000-8000-000000000001"
	yardACL = "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/yard/00000000-0000-4000-8000-000000000002"
	aclLogs = "arn:aws:logs:us-east-1:000000000000:log-group:aws-waf-logs-gate"
)

// wafCloud has web ACLs with or without a logging configuration.
type wafCloud struct {
	*fakeEmulator
	logging map[string]string // ARN to the last settings
	list    []stackResource   // DescribeStackResources
	asked   []string          // changes and lists of versions
}

func newWAFCloud(t *testing.T) *wafCloud {
	c := &wafCloud{fakeEmulator: newFakeEmulator(t), logging: map[string]string{}}
	c.more = c.serve
	return c
}

func (c *wafCloud) serve(w http.ResponseWriter, _ *http.Request, operation string, _ url.Values, body []byte) bool {
	var input struct {
		ResourceArn, VendorName, Name, Scope string
		LoggingConfiguration                 json.RawMessage
	}
	_ = json.Unmarshal(body, &input)
	switch operation {
	case "DescribeStackResources":
		_, _ = io.WriteString(w, "<R><DescribeStackResourcesResult><StackResources>")
		for _, one := range c.list {
			_, _ = fmt.Fprintf(w, "<member><LogicalResourceId>%s</LogicalResourceId><PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType></member>", one.Logical, one.Physical, one.Type)
		}
		_, _ = io.WriteString(w, "</StackResources></DescribeStackResourcesResult></R>")
	case "PutLoggingConfiguration":
		var target struct{ ResourceArn string }
		_ = json.Unmarshal(input.LoggingConfiguration, &target)
		c.asked = append(c.asked, "put "+target.ResourceArn)
		c.logging[target.ResourceArn] = string(input.LoggingConfiguration)
		_, _ = w.Write(body)
	case "GetLoggingConfiguration", "DeleteLoggingConfiguration":
		settings, exists := c.logging[input.ResourceArn]
		if !exists {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"WAFNonexistentItemException","Message":"no"}`)
			return true
		}
		if operation == "DeleteLoggingConfiguration" {
			c.asked = append(c.asked, "delete "+input.ResourceArn)
			delete(c.logging, input.ResourceArn)
			_, _ = io.WriteString(w, "{}")
			return true
		}
		// WAF adds fields of its own.
		_, _ = fmt.Fprintf(w, `{"LoggingConfiguration":%s,"LogType":"WAF_LOGS","ManagedByFirewallManager":false}}`, strings.TrimSuffix(settings, "}"))
	case "ListAvailableManagedRuleGroupVersions":
		c.asked = append(c.asked, strings.Join([]string{"list", input.VendorName, input.Name, input.Scope}, " "))
		_, _ = io.WriteString(w, `{"CurrentDefaultVersion":"Version_1.22","Versions":[{"Name":"Version_1.22"},{"Name":"Version_1.21"}]}`)
	default:
		return false
	}
	return true
}

// ask sends a request for the resource Logging as CloudFormation does.
func (c *wafCloud) ask(t *testing.T, channel *provisionChannel, kind, status, physical string, properties map[string]any) customResponse {
	t.Helper()
	c.resources = map[string]string{"Logging": fmt.Sprintf("<PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus>", physical, provision.WebACLLoggingType, status)}
	if strings.HasSuffix(status, "_COMPLETE") {
		c.state = status
	}
	if properties == nil {
		properties = map[string]any{}
	}
	message, _ := json.Marshal(sealed(map[string]any{"RequestType": kind, "ResponseURL": "https://" + c.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": "Logging",
		"ResourceType": provision.WebACLLoggingType, "PhysicalResourceId": physical, "ResourceProperties": properties}))
	defer channel.forget(message)
	c.answers, c.asked = nil, nil
	if err := channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(c.answers) != 1 {
		t.Fatalf("%v %v", err, c.answers)
	}
	return c.answers[0]
}

func wafChannel(t *testing.T, c *wafCloud) *provisionChannel {
	channel := provisioningRoutes(t, c.fakeEmulator).provisioner.channel
	channel.patience = time.Second
	return channel
}

// logged are the properties of a logging configuration as a template has them.
func logged(arn string, more ...any) map[string]any {
	properties := map[string]any{"ResourceArn": arn, "LogDestinationConfigs": []any{aclLogs}}
	for i := 0; i < len(more); i += 2 {
		properties[more[i].(string)] = more[i+1]
	}
	return properties
}

func settings(arn, more string) string {
	return `{"ResourceArn":"` + arn + `","LogDestinationConfigs":["` + aclLogs + `"]` + more + `}`
}

func TestTheLoggingOfAWebACLFollowsItsStack(t *testing.T) {
	c := newWAFCloud(t)
	channel := wafChannel(t, c)
	step := func(name, kind, physical string, properties map[string]any, arn, want string, asked ...string) {
		t.Helper()
		got := c.ask(t, channel, kind, kind[:6]+"_IN_PROGRESS", physical, properties)
		if got.Status != "SUCCESS" || got.PhysicalResourceId != arn || c.logging[arn] != want || !slices.Equal(c.asked, asked) {
			t.Errorf("%s: %+v, %v after %v", name, got, c.logging, c.asked)
		}
		if kind != "Delete" && got.Data["ManagedByFirewallManager"] != "false" {
			t.Errorf("%s: %v", name, got.Data)
		}
	}
	c.list = []stackResource{{Logical: "Logging", Physical: gateACL, Type: provision.WebACLLoggingType}, {Logical: "Acl", Physical: gateACL, Type: "AWS::WAFv2::WebACL"}}
	redacted := []any{map[string]any{"SingleHeader": map[string]any{"Name": "cookie"}}, map[string]any{"QueryString": map[string]any{}}}
	filter := map[string]any{"DefaultBehavior": "DROP", "Filters": []any{map[string]any{"Behavior": "KEEP", "Requirement": "MEETS_ANY", "Conditions": []any{map[string]any{"ActionCondition": map[string]any{"Action": "BLOCK"}}}}}}
	first := settings(gateACL, `,"RedactedFields":[{"SingleHeader":{"Name":"cookie"}},{"QueryString":{}}],"LoggingFilter":{"DefaultBehavior":"DROP","Filters":[{"Behavior":"KEEP","Conditions":[{"ActionCondition":{"Action":"BLOCK"}}],"Requirement":"MEETS_ANY"}]}`)
	step("create", "Create", "", logged(gateACL, "RedactedFields", redacted, "LoggingFilter", filter), gateACL, first, "put "+gateACL)
	step("repeat the same settings", "Update", gateACL, logged(gateACL, "RedactedFields", redacted, "LoggingFilter", filter), gateACL, first)
	step("change the settings", "Update", gateACL, logged(gateACL), gateACL, settings(gateACL, ""), "put "+gateACL)
	step("change the web ACL", "Update", gateACL, logged(yardACL), yardACL, settings(yardACL, ""), "put "+yardACL)
	step("go back", "Update", yardACL, logged(gateACL), gateACL, settings(gateACL, ""))
	step("delete the replaced one", "Delete", yardACL, logged(yardACL), yardACL, "", "delete "+yardACL)
	step("delete", "Delete", gateACL, logged(gateACL), gateACL, "", "delete "+gateACL)
	step("delete again", "Delete", gateACL, logged(gateACL), gateACL, "")
}

func TestTheLoggingOfAWebACLHasOneOwner(t *testing.T) {
	other := []stackResource{{Logical: "Other", Physical: gateACL, Type: provision.WebACLLoggingType}}
	abroad := strings.Replace(gateACL, "us-east-1", "eu-west-1", 1)
	for name, test := range map[string]struct {
		kind, status, physical string
		properties             map[string]any
		list                   []stackResource
		want                   string
	}{
		"an idle stack":                {"Create", "CREATE_COMPLETE", "", logged(yardACL), nil, "PutLoggingConfiguration failed: StackId: "},
		"an idle stack deletes":        {"Delete", "UPDATE_COMPLETE", gateACL, nil, nil, "DeleteLoggingConfiguration failed: StackId: "},
		"settings that exist":          {"Create", "CREATE_IN_PROGRESS", "", logged(gateACL), nil, "the web ACL already has a logging configuration"},
		"an update to settings":        {"Update", "UPDATE_IN_PROGRESS", yardACL, logged(gateACL, "RedactedFields", []any{map[string]any{"Method": map[string]any{}}}), nil, "the web ACL already has a logging configuration"},
		"an update to an owned one":    {"Update", "UPDATE_IN_PROGRESS", yardACL, logged(gateACL), other, "belongs to another resource of the stack"},
		"a deletion of an owned one":   {"Delete", "DELETE_IN_PROGRESS", gateACL, nil, other, "belongs to another resource of the stack"},
		"another Region":               {"Create", "CREATE_IN_PROGRESS", "", logged(abroad), nil, "it is not the ARN of a web ACL in this Region"},
		"another service":              {"Create", "CREATE_IN_PROGRESS", "", logged(aclLogs), nil, "it is not the ARN of a web ACL in this Region"},
		"a deletion in another Region": {"Delete", "DELETE_IN_PROGRESS", abroad, nil, nil, "it is not the ARN of a web ACL in this Region"},
		"a deletion of another thing":  {"Delete", "DELETE_IN_PROGRESS", aclLogs, nil, nil, "it is not the ARN of a web ACL in this Region"},
		"no list of destinations":      {"Create", "CREATE_IN_PROGRESS", "", logged(yardACL, "LogDestinationConfigs", aclLogs), nil, "invalid properties of a logging configuration"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newWAFCloud(t)
			c.list, c.logging[gateACL] = test.list, settings(gateACL, "")
			got := c.ask(t, wafChannel(t, c), test.kind, test.status, test.physical, test.properties)
			if got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || len(c.asked) != 0 {
				t.Errorf("%+v after %v", got, c.asked)
			}
			// The rollback deletes what this answer names.
			if test.kind == "Create" && got.PhysicalResourceId != "Logging" {
				t.Errorf("a failed creation names %s", got.PhysicalResourceId)
			}
		})
	}
}

func TestAnswersAboutTheLoggingOfAWebACL(t *testing.T) {
	refused := `{"__type":"WAFInvalidParameterException","Message":"the log group does not exist"}`
	for name, test := range map[string]struct {
		kind, operation string
		status          int
		answer, want    string
	}{
		"a refused destination":   {"Create", "PutLoggingConfiguration", http.StatusBadRequest, refused, "PutLoggingConfiguration failed: WAFInvalidParameterException"},
		"a web ACL that is gone":  {"Create", "PutLoggingConfiguration", http.StatusBadRequest, `{"__type":"WAFNonexistentItemException"}`, "PutLoggingConfiguration failed: WAFNonexistentItemException"},
		"a refused read":          {"Update", "GetLoggingConfiguration", http.StatusBadRequest, refused, "GetLoggingConfiguration failed: WAFInvalidParameterException"},
		"another web ACL":         {"Update", "GetLoggingConfiguration", http.StatusOK, `{"LoggingConfiguration":` + settings(yardACL, "") + `}`, "GetLoggingConfiguration failed: ResourceArn: "},
		"deleted in the meantime": {"Delete", "DeleteLoggingConfiguration", http.StatusBadRequest, `{"__type":"WAFNonexistentItemException"}`, ""},
		"not deleted":             {"Delete", "DeleteLoggingConfiguration", http.StatusBadRequest, refused, "DeleteLoggingConfiguration failed: WAFInvalidParameterException"},
	} {
		c := newWAFCloud(t)
		physical := ""
		if test.kind != "Create" {
			physical, c.logging[gateACL] = gateACL, settings(gateACL, "")
		}
		c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if operation != test.operation {
				return c.serve(w, r, operation, form, body)
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.answer)
			return true
		}
		got := c.ask(t, wafChannel(t, c), test.kind, "", physical, logged(gateACL, "RedactedFields", []any{map[string]any{"Method": map[string]any{}}}))
		if (got.Status == "SUCCESS") != (test.want == "") || !strings.Contains(got.Reason, test.want) || strings.Contains(got.Reason, "log group") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// CloudFormation undoes a creation under a name of its own.
func TestARollbackEndsTheLoggingOfItsChange(t *testing.T) {
	event := func(logical, kind, physical, status, operation, operationKind string) string {
		return "<member><LogicalResourceId>" + logical + "</LogicalResourceId><ResourceType>" + kind + "</ResourceType><PhysicalResourceId>" + physical + "</PhysicalResourceId><ResourceStatus>" + status + "</ResourceStatus><OperationId>" + operation + "</OperationId><OperationType>" + operationKind + "</OperationType><StartTime>2026-12-22T10:00:00Z</StartTime></member>"
	}
	undo := event("Logging", provision.WebACLLoggingType, "s-Logging-1", "DELETE_IN_PROGRESS", "undo", "ROLLBACK")
	begun := event("s", "AWS::CloudFormation::Stack", testStack, "CREATE_IN_PROGRESS", "change", "CREATE_STACK")
	made := event("Logging", provision.WebACLLoggingType, gateACL, "CREATE_COMPLETE", "change", "CREATE_STACK")
	for name, test := range map[string]struct {
		events     string
		properties map[string]any
		stays      bool
	}{
		"settings that were made":            {undo + made + begun, nil, false},
		"settings that were never made":      {undo + begun, logged(gateACL), true},
		"lost events and the same settings":  {undo, logged(gateACL), false},
		"lost events and other settings":     {undo, logged(gateACL, "LogDestinationConfigs", []any{aclLogs + "2"}), true},
		"lost events and no settings at all": {undo, logged(yardACL), true},
		"lost events and no web ACL":         {undo, logged(aclLogs), true},
	} {
		c := newWAFCloud(t)
		c.logging[gateACL], c.rollback, c.state = settings(gateACL, ""), true, "ROLLBACK_IN_PROGRESS"
		c.operations = []fakeOperation{{"undo", "ROLLBACK", trailStart.Add(2 * time.Second), time.Time{}}, {"change", "CREATE_STACK", trailStart.Add(time.Second), trailStart.Add(2 * time.Second)}}
		c.trail = []trailEvent{{1, trailCall("CreateStack", "EmulatorOperator", `"responseElements":{"operationId":"change"}`)}}
		c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if operation != "DescribeEvents" || form.Get("OperationId") != "" {
				return c.serve(w, r, operation, form, body)
			}
			_, _ = io.WriteString(w, "<R><DescribeEventsResult><OperationEvents>"+test.events+"</OperationEvents></DescribeEventsResult></R>")
			return true
		}
		got := c.ask(t, wafChannel(t, c), "Delete", "DELETE_IN_PROGRESS", "s-Logging-1", test.properties)
		if got.Status != "SUCCESS" || got.PhysicalResourceId != "s-Logging-1" || (c.logging[gateACL] != "") != test.stays {
			t.Errorf("%s: %+v, %v", name, got, c.logging)
		}
	}
}

func TestAStackNeedsThePermissionForTheLoggingOfAWebACL(t *testing.T) {
	for name, test := range map[string]struct{ kind, status, action, present string }{
		"create":                {"Create", "CREATE_IN_PROGRESS", "wafv2:PutLoggingConfiguration", ""},
		"change":                {"Update", "UPDATE_IN_PROGRESS", "wafv2:PutLoggingConfiguration", settings(gateACL, `,"LoggingFilter":{}`)},
		"delete":                {"Delete", "DELETE_IN_PROGRESS", "wafv2:DeleteLoggingConfiguration", settings(gateACL, "")},
		"undo a refused change": {"Update", "UPDATE_IN_PROGRESS", "", settings(gateACL, "")},
		"delete what is gone":   {"Delete", "DELETE_IN_PROGRESS", "", ""},
	} {
		for _, allowed := range []bool{true, false} {
			c := newWAFCloud(t)
			if test.present != "" {
				c.logging[gateACL] = test.present
			}
			asked := ""
			c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
				asked += action + " " + resource
				return allowed
			}}}
			channel := deployChannel(t, c.fakeEmulator)
			c.trail = startedBy(deployKey)
			physical := gateACL
			if test.kind == "Create" {
				physical = ""
			}
			got := c.ask(t, channel, test.kind, test.status, physical, logged(gateACL))
			want := ""
			if test.action != "" {
				want = test.action + " " + gateACL
			}
			succeeds := allowed || test.action == ""
			if asked != want || (got.Status == "SUCCESS") != succeeds || (len(c.asked) != 0) != (succeeds && test.action != "") {
				t.Errorf("%s, allowed %v: %+v, asked %q, %v", name, allowed, got, asked, c.asked)
			}
			if !succeeds && !strings.Contains(got.Reason, "the role that changes the stack is not allowed to do this") {
				t.Errorf("%s: %s", name, got.Reason)
			}
		}
	}
}

func TestATemplateWithAWebACL(t *testing.T) {
	group := func(name, version string) string {
		return `{"ManagedRuleGroupStatement":{"Name":"` + name + `","VendorName":"AWS"` + version + `}}`
	}
	template := func(statement string) string {
		return `{"Resources":{"Acl":{"Properties":{"Rules":[{"Name":"r","Statement":` + statement + `}],"Scope":"CLOUDFRONT"},"Type":"AWS::WAFv2::WebACL"}}}`
	}
	const known, common = "AWSManagedRulesKnownBadInputsRuleSet", "AWSManagedRulesCommonRuleSet"
	for name, test := range map[string]struct {
		statement, want string
		asked           []string
	}{
		"a version that only AWS has":      {group(known, `,"Version":"Version_1.26"`), group(known, ""), []string{"list AWS " + known + " CLOUDFRONT"}},
		"a version that the emulator has":  {group(common, `,"Version":"Version_1.22"`), "", []string{"list AWS " + common + " CLOUDFRONT"}},
		"a version that nobody has":        {group(known, `,"Version":"Version_0.1"`), "", nil},
		"a group that nobody has":          {group("Unknown", `,"Version":"Version_1.26"`), "", nil},
		"another vendor":                   {strings.Replace(group(known, `,"Version":"Version_1.26"`), `"VendorName":"AWS"`, `"VendorName":"Other"`, 1), "", nil},
		"an empty version":                 {group(known, `,"Version":""`), "", nil},
		"a version from a parameter":       {group(known, `,"Version":{"Ref":"V"}`), "", nil},
		"no version":                       {group(known, ""), "", nil},
		"a rule of its own":                {`{"RateBasedStatement":{"Limit":100}}`, "", nil},
		"a version in one of two branches": {`{"Fn::If":["C",` + group(known, `,"Version":"Version_1.26"`) + `,` + group(known, "") + `]}`, `{"Fn::If":["C",` + group(known, "") + `,` + group(known, "") + `]}`, []string{"list AWS " + known + " CLOUDFRONT"}},
	} {
		c := newWAFCloud(t)
		if w := operatorCall(t, provisioningRoutes(t, c.fakeEmulator), createStack(template(test.statement))); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if test.want == "" {
			test.want = test.statement
		}
		var want map[string]any
		_ = json.Unmarshal([]byte(template(test.want)), &want)
		sent, _ := json.Marshal(c.sent())
		wanted, _ := json.Marshal(want["Resources"])
		if string(sent) != string(wanted) || !slices.Equal(c.asked, test.asked) {
			t.Errorf("%s: %s after %v", name, sent, c.asked)
		}
	}
	c := newWAFCloud(t)
	c.status["ListAvailableManagedRuleGroupVersions"] = http.StatusForbidden
	if w := operatorCall(t, provisioningRoutes(t, c.fakeEmulator), createStack(template(group(known, `,"Version":"Version_1.26"`)))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ListAvailableManagedRuleGroupVersions failed") {
		t.Errorf("unreadable versions: %d %s", w.Code, w.Body)
	}
}

func TestATemplateWithTheLoggingOfAWebACL(t *testing.T) {
	c := newWAFCloud(t)
	routes := provisioningRoutes(t, c.fakeEmulator)
	template := `{"Resources":{"Logging":{"Type":"AWS::WAFv2::LoggingConfiguration","DependsOn":"Logs","Properties":{"ResourceArn":{"Fn::GetAtt":["Acl","Arn"]},"LogDestinationConfigs":["` + aclLogs + `"]}}}}`
	if w := operatorCall(t, routes, createStack(template)); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	sent, _ := json.Marshal(c.sent())
	if want := `{"Logging":{"DependsOn":"Logs","Properties":{"LogDestinationConfigs":["` + aclLogs + `"],"ResourceArn":{"Fn::GetAtt":["Acl","Arn"]},"ServiceToken":"` + testTopic + `","TenkaSeal":"` + provision.RequestSeal("operator-secret", testStack, provision.WebACLLoggingType, "Logging") + `"},"Type":"Custom::TenkaWebAclLogging"}}`; string(sent) != want {
		t.Errorf("%s", sent)
	}
	for change, want := range map[string]string{`"ResourceArn"|"Tags":[],"ResourceArn"`: "does not know the property Tags", `"ResourceArn"|"RedactedFields"`: "needs ResourceArn and LogDestinationConfigs", `"LogDestinationConfigs"|"LoggingFilter"`: "needs ResourceArn and LogDestinationConfigs"} {
		old, new, _ := strings.Cut(change, "|")
		if w := operatorCall(t, routes, createStack(strings.Replace(template, old, new, 1))); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", change, w.Code, w.Body)
		}
	}
}
