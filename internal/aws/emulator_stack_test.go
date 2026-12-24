package aws

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const (
	deskStack   = "arn:aws:cloudformation:us-east-1:000000000000:stack/desk/1"
	deskOutputs = `<R><DescribeStacksResult><Stacks><member><StackId>` + deskStack + `</StackId><Outputs><member><OutputKey>Site</OutputKey><OutputValue>https://desk.example.com</OutputValue><Description>The page</Description><ExportName>desk-site</ExportName></member></Outputs></member></Stacks></DescribeStacksResult></R>`
)

func askStack(action, token string) string {
	form := url.Values{"Action": {action}, "Version": {"2010-05-15"}, "StackName": {deskStack}}
	if token != "" {
		form.Set("NextToken", token)
	}
	return "cloudformation@us-east-1 " + form.Encode()
}

func stackPath(list, stack string) string {
	return EmulatorResourcesPath + list + "?" + url.Values{"region": {"us-east-1"}, "stack": {stack}}.Encode()
}

// stackRowsXML has "<event ID> <logical ID> <physical ID> <type> <status> <second> <reason>".
func stackRowsXML(action, next string, rows ...string) string {
	list := map[string]string{"DescribeStackEvents": "StackEvents", "ListStackResources": "StackResourceSummaries"}[action]
	stamp := map[string]string{"DescribeStackEvents": "Timestamp", "ListStackResources": "LastUpdatedTimestamp"}[action]
	var text strings.Builder
	for _, row := range rows {
		f := strings.SplitN(row, " ", 7)
		if f[0] != "-" {
			fmt.Fprintf(&text, "<member><EventId>%s</EventId>", f[0])
		} else {
			text.WriteString("<member>")
		}
		fmt.Fprintf(&text, "<LogicalResourceId>%s</LogicalResourceId><PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus><%s>2030-04-05T06:00:%sZ</%[5]s><ResourceStatusReason>%[7]s</ResourceStatusReason><ResourceProperties>{\"hidden\":\"detail\"}</ResourceProperties></member>", f[1], f[2], f[3], f[4], stamp, f[5], f[6])
	}
	if next != "" {
		next = "<NextToken>" + next + "</NextToken>"
	}
	return "<R><" + action + "Result><" + list + ">" + text.String() + "</" + list + ">" + next + "</" + action + "Result></R>"
}

// The operator sees the events of a stack as in CloudFormation: why a resource
// failed, and nothing that only the simulator put into the template.
func TestTheOperatorReadsAStack(t *testing.T) {
	const own = deskStack + " AWS::CloudFormation::Stack"
	brief := func(answer map[string]any) (rows []string) {
		items, _ := answer["Items"].([]any)
		for _, item := range items {
			row := item.(map[string]any)
			if _, leaked := row["ResourceProperties"]; leaked {
				t.Errorf("%v", row)
			}
			at, _ := row["time"].(string)
			rows = append(rows, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", row["logical"], row["status"], strings.TrimSuffix(strings.TrimPrefix(at, "2030-04-05T06:00:"), "Z"), row["reason"])))
		}
		return rows
	}
	web := []routedStackLeaf{{LogicalID: "Acl", Type: "AWS::WAFv2::WebACL"}}
	const created = "2030-04-05T06:00:07Z"
	for name, tc := range map[string]struct {
		plan    *routedPlan
		held    bool
		list    string
		pages   map[string]string
		rows    []string
		partial bool
	}{
		"events": {list: "stack-events", pages: map[string]string{
			askStack("DescribeStackEvents", ""):  stackRowsXML("DescribeStackEvents", "n", "e5 desk "+own+" ROLLBACK_IN_PROGRESS 05 The following resource(s) failed", "e4 PoolTenkaMfa m Custom::TenkaUserPoolMfa CREATE_FAILED 04 no room", "e3 Pool p AWS::Cognito::UserPool CREATE_COMPLETE 03 "),
			askStack("DescribeStackEvents", "n"): stackRowsXML("DescribeStackEvents", "", "e3 Pool p AWS::Cognito::UserPool CREATE_COMPLETE 03 ", "e2 PoolTenkaMfa m Custom::TenkaUserPoolMfa CREATE_IN_PROGRESS 02 ", "e1 desk "+own+" CREATE_IN_PROGRESS 01 User Initiated"),
		}, rows: []string{"desk ROLLBACK_IN_PROGRESS 05 The following resource(s) failed", "PoolTenkaMfa CREATE_FAILED 04 no room", "Pool CREATE_COMPLETE 03", "desk CREATE_IN_PROGRESS 01 User Initiated"}},
		"events of a shared stack": {plan: &routedPlan{created: created, aclSpecs: web}, list: "stack-events", pages: map[string]string{
			askStack("DescribeStackEvents", ""): stackRowsXML("DescribeStackEvents", "", "e9 desk "+own+" UPDATE_IN_PROGRESS 09 ", "e6 desk "+own+" CREATE_COMPLETE 06 "),
		}, rows: []string{"desk UPDATE_IN_PROGRESS 09", "Acl CREATE_COMPLETE 07", "desk CREATE_COMPLETE 06"}},
		"events of an unfinished stack": {plan: &routedPlan{running: true, aclSpecs: web}, list: "stack-events", pages: map[string]string{
			askStack("DescribeStackEvents", ""): stackRowsXML("DescribeStackEvents", "", "e6 desk "+own+" CREATE_COMPLETE 06 ", "e5 Pool p AWS::Cognito::UserPool CREATE_COMPLETE 05 "),
		}, rows: []string{"Pool CREATE_COMPLETE 05"}, partial: true},
		"events during another change": {plan: &routedPlan{created: created, aclSpecs: web}, held: true, list: "stack-events", pages: map[string]string{
			askStack("DescribeStackEvents", ""): stackRowsXML("DescribeStackEvents", "", "e5 Pool p AWS::Cognito::UserPool CREATE_COMPLETE 05 "),
		}, rows: []string{"Pool CREATE_COMPLETE 05"}, partial: true},
		"resources": {plan: &routedPlan{created: created, leaves: web}, list: "stack-resources", pages: map[string]string{
			askStack("ListStackResources", ""): stackRowsXML("ListStackResources", "", "- Pool p AWS::Cognito::UserPool CREATE_COMPLETE 03 ", "- PoolTenkaMfa m Custom::TenkaUserPoolMfa CREATE_COMPLETE 04 "),
		}, rows: []string{"Pool CREATE_COMPLETE 03", "Acl CREATE_COMPLETE 07"}},
		"no resource yet": {list: "stack-resources", pages: map[string]string{askStack("ListStackResources", ""): stackRowsXML("ListStackResources", "")}},
	} {
		t.Run(name, func(t *testing.T) {
			routes := delegatedToEmulator(resourceEmulator(t, tc.pages))
			if tc.plan != nil {
				tc.plan.region, tc.plan.name, tc.plan.id, tc.plan.physical = "us-east-1", "desk", deskStack, map[string]string{"Acl": "acl-1"}
				routes.stacks = &routedStacks{plans: map[string]*routedPlan{deskStack: tc.plan}}
			}
			if tc.held {
				release, err := routes.stacks.mu.write(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			status, answer := askResources(routes, http.MethodGet, stackPath(tc.list, deskStack))
			if status != 200 || answer["Service"] != tc.list || answer["Region"] != "us-east-1" || answer["Truncated"] != false || answer["Partial"] != tc.partial || answer["Items"] == nil {
				t.Fatalf("%d %v", status, answer)
			}
			if rows := brief(answer); !reflect.DeepEqual(rows, tc.rows) {
				t.Errorf("%q", rows)
			}
		})
	}
}

func TestTheOperatorReadsTheOutputsOfAStack(t *testing.T) {
	routes := delegatedToEmulator(resourceEmulator(t, map[string]string{askStack("DescribeStacks", ""): deskOutputs}))
	routes.stacks = &routedStacks{plans: map[string]*routedPlan{deskStack: {region: "us-east-1", name: "desk", id: deskStack, created: "now", outputs: map[string]string{"Log": "l", "Acl": "a"}}}}
	status, answer := askResources(routes, http.MethodGet, stackPath("stack-outputs", deskStack))
	output := func(key, value, text, export string) map[string]any {
		return map[string]any{"key": key, "value": value, "description": text, "export": export}
	}
	if want := []any{output("Site", "https://desk.example.com", "The page", "desk-site"), output("Acl", "a", "", ""), output("Log", "l", "", "")}; status != 200 || !reflect.DeepEqual(answer["Items"], want) {
		t.Errorf("%d %v", status, answer)
	}
}

func TestAStackIsReadByItsIDAndCompletely(t *testing.T) {
	const events = "DescribeStackEvents"
	refusal := func(code string) string {
		return "400|<ErrorResponse><Error><Code>" + code + "</Code><Message>secret detail</Message></Error></ErrorResponse>"
	}
	for name, tc := range map[string]struct {
		path   string
		pages  map[string]string
		status int
		text   string
	}{
		"a name":         {stackPath("stack-events", "desk"), nil, 400, "by its ID"},
		"another Region": {stackPath("stack-events", strings.Replace(deskStack, "us-east-1", "us-west-2", 1)), nil, 400, "by its ID"},
		"a change set":   {stackPath("stack-events", strings.Replace(deskStack, "stack/", "changeSet/", 1)), nil, 400, "by its ID"},
		"two stacks":     {stackPath("stack-events", deskStack) + "&stream=x&stack=" + deskStack, nil, 400, "by its ID"},
		"no stack":       {EmulatorResourcesPath + "stack-outputs?region=us-east-1", nil, 400, "by its ID"},
		"unknown":        {stackPath("stack-events", deskStack), map[string]string{askStack(events, ""): refusal("ValidationError")}, 404, "no such stack"},
		"refused":        {stackPath("stack-events", deskStack), map[string]string{askStack(events, ""): refusal("AccessDenied")}, 502, "refused DescribeStackEvents: AccessDenied."},
		"no list":        {stackPath("stack-events", deskStack), map[string]string{askStack(events, ""): "<R/>"}, 502, "invalid answer"},
		"no status":      {stackPath("stack-events", deskStack), map[string]string{askStack(events, ""): stackRowsXML(events, "", "e1 desk d T  01 ")}, 502, "invalid answer"},
		"a repeated page": {stackPath("stack-events", deskStack), map[string]string{askStack(events, ""): stackRowsXML(events, "n"),
			askStack(events, "n"): stackRowsXML(events, "n")}, 502, "invalid answer"},
		"another stack": {stackPath("stack-outputs", deskStack), map[string]string{askStack("DescribeStacks", ""): strings.Replace(deskOutputs, "desk/1", "desk/2", 1)}, 502, "invalid answer"},
	} {
		status, answer := askResources(delegatedToEmulator(resourceEmulator(t, tc.pages)), http.MethodGet, tc.path)
		if text, _ := answer["error"].(string); status != tc.status || !strings.Contains(text, tc.text) || strings.Contains(text, "secret") {
			t.Errorf("%s: %d %v", name, status, answer)
		}
	}
	rows := make([]string, 600)
	page := func(from int, next string) string {
		for i := range rows {
			rows[i] = fmt.Sprintf("e%d Desk d T CREATE_COMPLETE 01 ", from+i)
		}
		return stackRowsXML(events, next, rows...)
	}
	routes := delegatedToEmulator(resourceEmulator(t, map[string]string{askStack(events, ""): page(0, "n"), askStack(events, "n"): page(600, "")}))
	if _, answer := askResources(routes, http.MethodGet, stackPath("stack-events", deskStack)); len(answer["Items"].([]any)) != stackRowLimit || answer["Truncated"] != true {
		t.Errorf("%d events, truncated %v", len(answer["Items"].([]any)), answer["Truncated"])
	}
	native := delegatedToEmulator(&localEmulator{})
	native.external["cloudformation"] = false
	if status, _ := askResources(native, http.MethodGet, stackPath("stack-events", deskStack)); status != http.StatusConflict {
		t.Errorf("Tenka's stacks: %d", status)
	}
}
