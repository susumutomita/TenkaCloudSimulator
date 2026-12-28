package aws

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	gateID       = "gate|00000000-0000-4000-8000-000000000001|CLOUDFRONT"
	gateHelper   = "Acl" + provision.WebACLSettingsSuffix
	gateSettings = `{"DefaultAction":{"Allow":{}},"VisibilityConfig":{"SampledRequestsEnabled":"true","CloudWatchMetricsEnabled":"false","MetricName":"gate"},"Rules":[` +
		`{"Name":"rate","Priority":"2","Action":{"Block":{}},"Statement":{"RateBasedStatement":{"Limit":"5000","AggregateKeyType":"IP"}}},` +
		`{"Name":"paths","Priority":"1","Action":{"Count":{}},"Statement":{"ByteMatchStatement":{"SearchString":"/admin","PositionalConstraint":"STARTS_WITH"}}}]}`
)

// aclCloud has the web ACL gate and changes it as the AWS Emulator does.
type aclCloud struct {
	*wafCloud
	acl              map[string]any
	version          int    // of the web ACL, for its lock token
	unknown          string // a setting that this emulator drops
	parameters, rows string // of the stack
}

func newACLCloud(t *testing.T) *aclCloud {
	c := &aclCloud{wafCloud: newWAFCloud(t), acl: map[string]any{}, unknown: "Unknown"}
	c.more = c.answer
	c.resources = map[string]string{"Acl": listed(stackWebACL, "UPDATE_COMPLETE", gateID)}
	c.keep(object(jsonValue(t, `{"DefaultAction":{"Allow":{}},"VisibilityConfig":{"SampledRequestsEnabled":true,"CloudWatchMetricsEnabled":false,"MetricName":"gate"},"Rules":[`+
		`{"Name":"rate","Priority":2,"Action":{"Block":{}},"Statement":{"RateBasedStatement":{"Limit":5000,"AggregateKeyType":"IP"}}},`+
		`{"Name":"paths","Priority":1,"Action":{"Count":{}},"Statement":{"ByteMatchStatement":{"SearchString":"L2FkbWlu","PositionalConstraint":"STARTS_WITH"}}}]}`)))
	return c
}

func jsonValue(t *testing.T, text string) (value any) {
	t.Helper()
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return value
}

func jsonText(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// keep stores the settings with the defaults of WAF and the rules in the order of
// their priority.
func (c *aclCloud) keep(settings map[string]any) {
	var complete func(value any)
	complete = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				complete(item)
			}
		case map[string]any:
			delete(value, c.unknown)
			if rate := object(value["RateBasedStatement"]); rate != nil && rate["EvaluationWindowSec"] == nil {
				rate["EvaluationWindowSec"] = 300.0
			}
			for _, item := range value {
				complete(item)
			}
		}
	}
	complete(settings)
	if settings["Description"] == nil {
		settings["Description"] = ""
	}
	rules, _ := settings["Rules"].([]any)
	slices.SortFunc(rules, func(a, b any) int {
		return cmp.Compare(object(a)["Priority"].(float64), object(b)["Priority"].(float64))
	})
	c.acl = settings
	c.version++
}

func (c *aclCloud) answer(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
	refuse := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"`+code+`","message":"no"}`)
	}
	switch operation {
	case "GetWebACL", "UpdateWebACL":
		var input map[string]any
		_ = json.Unmarshal(body, &input)
		token := fmt.Sprint("lock ", c.version)
		if fmt.Sprintf("%v|%v|%v", input["Name"], input["Id"], input["Scope"]) != gateID {
			refuse("WAFNonexistentItemException")
		} else if operation == "GetWebACL" {
			_, _ = io.WriteString(w, jsonText(map[string]any{"WebACL": c.acl, "LockToken": token}))
		} else if input["LockToken"] != token {
			refuse("WAFOptimisticLockException")
		} else {
			c.asked = append(c.asked, "update")
			for _, name := range []string{"Name", "Id", "Scope", "LockToken"} {
				delete(input, name)
			}
			c.keep(input)
			_, _ = io.WriteString(w, `{"NextLockToken":"next"}`)
		}
	case "DescribeStacks":
		var stack bytes.Buffer
		c.answerStack(&stack)
		_, _ = io.WriteString(w, strings.Replace(stack.String(), "<StackStatus>", "<Parameters>"+c.parameters+"</Parameters><StackStatus>", 1))
	case "ListStackResources":
		_, _ = fmt.Fprintf(w, pathList, c.rows, "")
	default:
		return c.serve(w, r, operation, form, body)
	}
	return true
}

// instead answers one operation of WAF in another way.
func (c *aclCloud) instead(operation string, status int, body string) {
	next := c.more
	c.more = func(w http.ResponseWriter, r *http.Request, asked string, form url.Values, input []byte) bool {
		if asked != operation {
			return next(w, r, asked, form, input)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return true
	}
}

// change sends a request for the helper of the web ACL as CloudFormation does.
// other are the settings before an update, or those of the web ACL alone.
func (c *aclCloud) change(t *testing.T, channel *provisionChannel, kind, status, settings, other string) customResponse {
	t.Helper()
	properties := map[string]any{"WebACLArn": gateACL, "Settings": jsonValue(t, settings), "Before": jsonValue(t, other)}
	request := map[string]any{"RequestType": kind, "ResourceProperties": properties}
	if kind != "Create" {
		request["PhysicalResourceId"] = "present"
	}
	if kind == "Update" {
		properties["Before"] = jsonValue(t, gateSettings)
		request["OldResourceProperties"] = map[string]any{"Settings": jsonValue(t, other)}
	}
	return c.send(t, channel, status, request)
}

func (c *aclCloud) send(t *testing.T, channel *provisionChannel, status string, request map[string]any) customResponse {
	t.Helper()
	return c.sendAs(t, channel, status, provision.WebACLSettingsType, gateHelper, request)
}

func (c *aclCloud) sendAs(t *testing.T, channel *provisionChannel, status, kind, logical string, request map[string]any) customResponse {
	t.Helper()
	for name, value := range map[string]string{"ResponseURL": "https://" + c.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r", "LogicalResourceId": logical, "ResourceType": kind} {
		request[name] = value
	}
	message, _ := json.Marshal(sealed(request))
	defer channel.forget(message)
	c.state, c.answers, c.asked = status, nil, nil
	if err := channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(c.answers) != 1 {
		t.Fatalf("%v %v", err, c.answers)
	}
	return c.answers[0]
}

func TestTheSettingsOfAWebACLFollowItsStack(t *testing.T) {
	c := newACLCloud(t)
	channel := wafChannel(t, c.wafCloud)
	first := jsonText(c.acl)
	slower := strings.Replace(strings.Replace(gateSettings, "5000", "4000", 1), "{", `{"Description":"slower",`, 1)
	slowest := strings.Replace(gateSettings, "5000", "3000", 1)
	plain := strings.Replace(gateSettings, "5000", "4000", 1)
	step := func(name, kind, status, settings, other, limit, description string, asked ...string) {
		t.Helper()
		got := c.change(t, channel, kind, status, settings, other)
		physical := "present"
		if kind == "Create" {
			physical = gateHelper
		}
		if got.Status != "SUCCESS" || got.PhysicalResourceId != physical || !slices.Equal(c.asked, asked) {
			t.Errorf("%s: %+v after %v", name, got, c.asked)
		}
		if text := jsonText(c.acl); !strings.Contains(text, `"Limit":`+limit) || c.acl["Description"] != description {
			t.Errorf("%s: %s", name, text)
		}
	}
	const update, rollback = "UPDATE_IN_PROGRESS", "UPDATE_ROLLBACK_IN_PROGRESS"
	step("a first change", "Create", update, slower, gateSettings, "4000", "slower", "update")
	step("the same settings", "Update", update, slower, slower, "4000", "slower")
	step("a second change", "Update", update, slowest, slower, "3000", "", "update")
	step("the rollback of the second change", "Update", rollback, slower, slowest, "4000", "slower", "update")
	step("the end of a setting", "Update", update, plain, slower, "4000", "", "update")
	step("the rollback of its end", "Update", rollback, slower, plain, "4000", "slower", "update")
	// The web ACL ends with the helper, so nothing changes it any more.
	step("the end of the web ACL", "Delete", "DELETE_IN_PROGRESS", slowest, gateSettings, "4000", "slower")
	step("the replacement of the web ACL", "Delete", update, slowest, gateSettings, "4000", "slower")
	step("the rollback of the first change", "Delete", rollback, slower, gateSettings, "5000", "", "update")
	if got := jsonText(c.acl); got != first {
		t.Errorf("the web ACL has %s in place of %s", got, first)
	}
	step("the rollback once more", "Delete", rollback, slower, gateSettings, "5000", "")
}

func TestTheSettingsOfATemplateTakeTheFormOfTheWAFAPI(t *testing.T) {
	for name, test := range map[string]struct{ settings, want string }{
		"numbers as text":               {`{"Rules":[{"Priority":"2","Statement":{"AsnMatchStatement":{"AsnList":["64496","64497"]}}}]}`, `{"Rules":[{"Priority":2,"Statement":{"AsnMatchStatement":{"AsnList":[64496,64497]}}}]}`},
		"numbers":                       {`{"Rules":[{"Priority":2}]}`, `{"Rules":[{"Priority":2}]}`},
		"every number":                  {`{"EvaluationWindowSec":"1","FailureCodes":["2"],"ImmunityTime":"3","Limit":"4","ResponseCode":"5","Size":"0","SuccessCodes":["-6"]}`, `{"EvaluationWindowSec":1,"FailureCodes":[2],"ImmunityTime":3,"Limit":4,"ResponseCode":5,"Size":0,"SuccessCodes":[-6]}`},
		"a text that is no number":      {`{"Limit":"4000.5","Size":"","Priority":"a"}`, `{"Limit":"4000.5","Priority":"a","Size":""}`},
		"a number where WAF takes text": {`{"Value":"1","Name":"2","Content":"true"}`, `{"Content":"true","Name":"2","Value":"1"}`},
		"every boolean":                 {`{"CloudWatchMetricsEnabled":"true","EnableMachineLearning":"True","EnableRegexInPath":"false","ExcludeRateBasedDetails":"FALSE","ExcludeRuleMatchDetails":true,"SampledRequestsEnabled":"true"}`, `{"CloudWatchMetricsEnabled":true,"EnableMachineLearning":true,"EnableRegexInPath":false,"ExcludeRateBasedDetails":false,"ExcludeRuleMatchDetails":true,"SampledRequestsEnabled":true}`},
		"another boolean as text":       {`{"ExcludeRuleMatchDetails":"true"}`, `{"ExcludeRuleMatchDetails":true}`},
		"a text that is no boolean":     {`{"SampledRequestsEnabled":"yes"}`, `{"SampledRequestsEnabled":"yes"}`},
		"a search text":                 {`{"SearchString":"héllo>>>???"}`, `{"SearchString":"aMOpbGxvPj4+Pz8/"}`},
		"a search text in base64":       {`{"SearchStringBase64":"aGVsbG8="}`, `{"SearchString":"aGVsbG8="}`},
		"both search texts":             {`{"SearchString":"a","SearchStringBase64":"Yg=="}`, `{"SearchString":"YQ==","SearchStringBase64":"Yg=="}`},
		"the ARN of a set":              {`{"IPSetReferenceStatement":{"Arn":"arn:aws:wafv2:a"}}`, `{"IPSetReferenceStatement":{"ARN":"arn:aws:wafv2:a"}}`},
		"bodies with any name":          {`{"CustomResponseBodies":{"Arn":{"Content":"1"},"Limit":{"Content":"2"},"SearchString":{"Content":"3"}}}`, `{"CustomResponseBodies":{"Arn":{"Content":"1"},"Limit":{"Content":"2"},"SearchString":{"Content":"3"}}}`},
		"empty settings":                {`{"DefaultAction":{"Allow":{}},"Rules":[]}`, `{"DefaultAction":{"Allow":{}},"Rules":[]}`},
		"rules in another order":        {`{"Rules":[{"Priority":"10"},{"Priority":"9"},{"Priority":"1"}]}`, `{"Rules":[{"Priority":1},{"Priority":9},{"Priority":10}]}`},
	} {
		if got := jsonText(webACLInput(object(jsonValue(t, test.settings)))); got != test.want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// WAF returns its defaults next to the settings that it got.
func TestSettingsDifferOnlyIfAChangeIsMissing(t *testing.T) {
	const window = `{"Limit":1,"EvaluationWindowSec":300}`
	for name, test := range map[string]struct{ present, wanted, other, want string }{
		"a default":                             {window, `{"Limit":1}`, `{"Limit":2}`, ""},
		"another value":                         {window, `{"Limit":2}`, `{"Limit":1}`, "Limit"},
		"a value of another kind":               {`{"Limit":"1"}`, `{"Limit":1}`, `null`, "Limit"},
		"a missing setting":                     {window, `{"Limit":1,"Size":3}`, `null`, "Size"},
		"a setting that was to go":              {`{"Limit":1,"Description":"a"}`, `{"Limit":1}`, `{"Limit":1,"Description":"a"}`, "Description"},
		"a setting that has gone":               {`{"Limit":1,"Description":""}`, `{"Limit":1}`, `{"Limit":1,"Description":"a"}`, ""},
		"a text in place of settings":           {`{"Allow":"a"}`, `{"Allow":{}}`, `null`, "Allow"},
		"settings in place of a text":           {`{"Name":{}}`, `{"Name":"a"}`, `null`, "Name"},
		"equal lists":                           {`{"Rules":[{"A":1,"B":0},{"A":2}]}`, `{"Rules":[{"A":1},{"A":2}]}`, `{"Rules":[{"A":3}]}`, ""},
		"another item":                          {`{"Rules":[{"A":1},{"A":2}]}`, `{"Rules":[{"A":1},{"A":3}]}`, `null`, "A"},
		"a shorter list":                        {`{"Rules":[{"A":1},{"A":2}]}`, `{"Rules":[{"A":1}]}`, `null`, "Rules"},
		"a longer list":                         {`{"Rules":[]}`, `{"Rules":[{"A":1}]}`, `null`, "Rules"},
		"a setting that was to go from an item": {`{"Rules":[{"A":1,"B":2}]}`, `{"Rules":[{"A":1}]}`, `{"Rules":[{"A":1,"B":2}]}`, "B"},
	} {
		if got := differs("", jsonValue(t, test.present), jsonValue(t, test.wanted), jsonValue(t, test.other)); got != test.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestTheSettingsOfAWebACLAreRefused(t *testing.T) {
	const update = "UPDATE_IN_PROGRESS"
	changed := strings.Replace(gateSettings, "5000", "4000", 1)
	other := strings.Replace(gateID, "gate", "yard", 1)
	for name, test := range map[string]struct {
		status, arn, settings string
		prepare               func(*aclCloud)
		want                  string
		applied               bool // The rollback has something to undo.
	}{
		"an idle stack":            {"UPDATE_COMPLETE", gateACL, changed, nil, "UpdateWebACL failed: StackId: it does not belong to a stack that is changing it", false},
		"another Region":           {update, strings.Replace(gateACL, "us-east-1", "eu-west-1", 1), changed, nil, "UpdateWebACL failed: WebACLArn: it is not the ARN of a web ACL in this Region", false},
		"another service":          {update, aclLogs, changed, nil, "UpdateWebACL failed: WebACLArn: it is not the ARN of a web ACL in this Region", false},
		"a web ACL of nobody":      {update, gateACL, changed, func(c *aclCloud) { c.resources["Acl"] = listed(stackWebACL, "UPDATE_COMPLETE", other) }, "UpdateWebACL failed: WebACLArn: it does not belong to a stack that is changing it", false},
		"another kind of resource": {update, gateACL, changed, func(c *aclCloud) { c.resources["Acl"] = listed("AWS::SNS::Topic", "UPDATE_COMPLETE", gateID) }, "UpdateWebACL failed: WebACLArn: it does not belong to a stack that is changing it", false},
		"settings that are none":   {update, gateACL, `"text"`, nil, "UpdateWebACL failed: ResourceProperties: invalid settings of a web ACL", false},
		"an unknown name in a rule": {update, gateACL, strings.Replace(changed, `"Limit"`, `"Unknown":"1","Limit"`, 1), nil,
			"UpdateWebACL failed: Settings: the AWS Emulator does not keep Unknown", true},
		"an unknown name":             {update, gateACL, strings.Replace(changed, "{", `{"Unknown":"1",`, 1), nil, "UpdateWebACL failed: Settings: the AWS Emulator does not keep Unknown", true},
		"an answer without a lock":    {update, gateACL, changed, func(c *aclCloud) { c.instead("GetWebACL", http.StatusOK, `{"WebACL":{}}`) }, "GetWebACL failed: ", false},
		"an answer without a web ACL": {update, gateACL, changed, func(c *aclCloud) { c.instead("GetWebACL", http.StatusOK, `{"LockToken":"lock 1"}`) }, "GetWebACL failed: ", false},
		"a web ACL that is gone": {update, gateACL, changed, func(c *aclCloud) {
			c.instead("GetWebACL", http.StatusBadRequest, `{"__type":"WAFNonexistentItemException"}`)
		}, "GetWebACL failed: WAFNonexistentItemException", false},
		"a change at the same time": {update, gateACL, changed, func(c *aclCloud) { c.instead("GetWebACL", http.StatusOK, `{"WebACL":{},"LockToken":"lock 0"}`) }, "UpdateWebACL failed: WAFOptimisticLockException", false},
		"a setting that WAF refuses": {update, gateACL, changed, func(c *aclCloud) {
			c.instead("UpdateWebACL", http.StatusBadRequest, `{"__type":"WAFInvalidParameterException","message":"secret"}`)
		}, "UpdateWebACL failed: WAFInvalidParameterException", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newACLCloud(t)
			if test.prepare != nil {
				test.prepare(c)
			}
			channel := wafChannel(t, c.wafCloud)
			got := c.send(t, channel, test.status, map[string]any{"RequestType": "Create", "ResourceProperties": map[string]any{"WebACLArn": test.arn, "Settings": jsonValue(t, test.settings), "Before": jsonValue(t, gateSettings)}})
			if got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || strings.Contains(got.Reason, "secret") || (len(c.asked) != 0) != test.applied {
				t.Errorf("%+v after %v", got, c.asked)
			}
			if !test.applied {
				return
			}
			if got := c.change(t, channel, "Delete", "UPDATE_ROLLBACK_IN_PROGRESS", test.settings, gateSettings); got.Status != "SUCCESS" || !strings.Contains(jsonText(c.acl), `"Limit":5000`) {
				t.Errorf("the rollback: %+v, %v", got, c.acl)
			}
		})
	}
}

// The emulator created the web ACL without the names that it does not know. So
// the rollback of a first change does not miss them.
func TestARollbackAcceptsWhatTheCreationDropped(t *testing.T) {
	c := newACLCloud(t)
	before := strings.Replace(gateSettings, `"Limit"`, `"Unknown":"1","Limit"`, 1)
	got := c.change(t, wafChannel(t, c.wafCloud), "Delete", "UPDATE_ROLLBACK_IN_PROGRESS", strings.Replace(gateSettings, "5000", "4000", 1), before)
	if got.Status != "SUCCESS" || !strings.Contains(jsonText(c.acl), `"Limit":5000`) {
		t.Errorf("%+v, %v", got, c.acl)
	}
}

// The rollback of a change that the role may not make needs no permission: the
// web ACL still has its settings.
func TestAStackNeedsThePermissionToChangeAWebACL(t *testing.T) {
	described := strings.Replace(gateSettings, "{", `{"Description":"gate",`, 1)
	for name, test := range map[string]struct{ settings, before string }{
		"another limit":          {strings.Replace(gateSettings, "5000", "4000", 1), gateSettings},
		"a setting that is new":  {described, gateSettings},
		"a setting that is gone": {gateSettings, described},
	} {
		for _, allowed := range []bool{true, false} {
			c := newACLCloud(t)
			if test.before == described {
				c.acl["Description"] = "gate"
			}
			present := jsonText(c.acl)
			var asked []string
			c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
				asked = append(asked, action+" "+resource)
				return allowed
			}}}
			channel := deployChannel(t, c.fakeEmulator)
			c.trail = startedBy(deployKey)
			got := c.change(t, channel, "Create", "UPDATE_IN_PROGRESS", test.settings, test.before)
			if !slices.Equal(asked, []string{"wafv2:UpdateWebACL " + gateACL}) || (got.Status == "SUCCESS") != allowed || (jsonText(c.acl) == present) == allowed {
				t.Errorf("%s, allowed %t: %+v, asked %q", name, allowed, got, asked)
			}
			if allowed {
				continue
			}
			if want := "wafv2:UpdateWebACL failed: WebACLArn: the role that changes the stack is not allowed to do this"; !strings.Contains(got.Reason, want) {
				t.Errorf("%s: %s", name, got.Reason)
			}
			asked = nil
			for kind, settings := range map[string][2]string{"Delete": {test.settings, test.before}, "Update": {test.before, test.settings}} {
				if got := c.change(t, channel, kind, "UPDATE_ROLLBACK_IN_PROGRESS", settings[0], settings[1]); got.Status != "SUCCESS" || len(asked) != 0 {
					t.Errorf("%s, the rollback by %s: %+v, asked %q", name, kind, got, asked)
				}
			}
		}
	}
}

// AWS asks for the permission on everything that the new rules name, and not on
// the web ACL alone.
func TestAWebACLNeedsThePermissionForWhatItsRulesUse(t *testing.T) {
	part := func(kind, name string) string {
		return "arn:aws:wafv2:us-east-1:000000000000:global/" + kind + "/" + name + "/00000000-0000-4000-8000-000000000002"
	}
	group, nested, patterns, scoped := part("rulegroup", "shared"), part("ipset", "nested"), part("regexpatternset", "paths"), part("ipset", "scoped")
	settings := strings.Replace(gateSettings, `"Rules":[`, `"Rules":[`+
		`{"Name":"group","Priority":"3","OverrideAction":{"None":{}},"Statement":{"RuleGroupReferenceStatement":{"Arn":"`+group+`"}}},`+
		`{"Name":"both","Priority":"4","Action":{"Block":{}},"Statement":{"AndStatement":{"Statements":[{"IPSetReferenceStatement":{"Arn":"`+nested+`"}},`+
		`{"NotStatement":{"Statement":{"RegexPatternSetReferenceStatement":{"Arn":"`+patterns+`"}}}}]}}},`+
		`{"Name":"scoped","Priority":"5","Action":{"Block":{}},"Statement":{"RateBasedStatement":{"Limit":"100","AggregateKeyType":"IP","ScopeDownStatement":{"IPSetReferenceStatement":{"Arn":"`+scoped+`"}}}}},`, 1)
	for _, denied := range []string{"", group, nested, patterns, scoped} {
		c := newACLCloud(t)
		present := jsonText(c.acl)
		c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
			return action == "wafv2:UpdateWebACL" && resource != denied
		}}}
		c.trail = startedBy(deployKey)
		got := c.change(t, deployChannel(t, c.fakeEmulator), "Create", "UPDATE_IN_PROGRESS", settings, gateSettings)
		if denied == "" {
			if got.Status != "SUCCESS" || jsonText(c.acl) == present {
				t.Errorf("allowed: %+v, the web ACL is %s", got, jsonText(c.acl))
			}
			continue
		}
		if got.Status == "SUCCESS" || !strings.Contains(got.Reason, "Settings: the role that changes the stack is not allowed to do this") || jsonText(c.acl) != present {
			t.Errorf("without %s: %+v, the web ACL is %s", denied, got, jsonText(c.acl))
		}
	}
}

// aclRow is one resource in the list of a stack.
func aclRow(id, kind, physical string) string {
	return "<member><LogicalResourceId>" + id + "</LogicalResourceId><PhysicalResourceId>" + physical + "</PhysicalResourceId><ResourceType>" + kind + "</ResourceType><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member>"
}

func TestAnUpdateOfAWebACLGoesToItsHelper(t *testing.T) {
	c := newACLCloud(t)
	routes := provisioningRoutes(t, c.fakeEmulator)
	c.rows = aclRow("Acl", stackWebACL, gateID) + aclRow("Ips", "AWS::WAFv2::IPSet", "ips|1|CLOUDFRONT") + aclRow("Paths", "AWS::WAFv2::RegexPatternSet", "paths|2|REGIONAL") + aclRow("Group", "AWS::WAFv2::RuleGroup", "group|3|REGIONAL") + aclRow("Topic", "AWS::SNS::Topic", "topic")
	const blocked = `,{"Name":"blocked","Priority":3,"Statement":{"IPSetReferenceStatement":{"Arn":{"Fn::GetAtt":["Ips","Arn"]}}}},{"Name":"paths","Priority":4,"Statement":{"RegexPatternSetReferenceStatement":{"Arn":{"Fn::GetAtt":["Paths","Arn"]}}}},{"Name":"group","Priority":5,"Statement":{"RuleGroupReferenceStatement":{"Arn":{"Fn::GetAtt":["Group","Arn"]}}}}`
	const sets = `,"Ips":{"Type":"AWS::WAFv2::IPSet"},"Paths":{"Type":"AWS::WAFv2::RegexPatternSet"},"Group":{"Type":"AWS::WAFv2::RuleGroup"}`
	template := func(limit, rules, more, resources string) string {
		return `{"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"CLOUDFRONT"` + more + `,"Rules":[{"Name":"rate","Priority":1,"Statement":{"RateBasedStatement":{"Limit":` + limit + `}}},` +
			`{"Name":"known","Priority":2,"Statement":{"ManagedRuleGroupStatement":{"VendorName":"AWS","Name":"AWSManagedRulesKnownBadInputsRuleSet","Version":"Version_1.26"}}}` + rules + `]}}` + resources + `}}`
	}
	send := func(routes *ServiceRoutes, form url.Values) (map[string]any, string) {
		t.Helper()
		c.set(func() { c.stack = nil })
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK {
			if c.stack != nil {
				t.Errorf("a refused update was sent: %s", w.Body)
			}
			return nil, w.Body.String()
		}
		return c.sent(), ""
	}
	created, _ := send(routes, createStack(template("5000", blocked, "", sets)))
	if created == nil || created[gateHelper] != nil || c.called("GetTemplate") != 0 {
		t.Fatalf("the creation has a helper: %v", created)
	}
	c.template = c.stack.Get("TemplateBody")
	if again, _ := send(routes, updateStack(template("5000", blocked, "", sets))); !reflect.DeepEqual(again, created) || c.called("ListStackResources") != 0 {
		t.Errorf("an update without a change sends %v", again)
	}
	if other, _ := send(typedRoutes(t, c.fakeEmulator, []string{"AWS::IAM::Role"}), updateStack(template("4000", blocked, "", sets))); other == nil || other[gateHelper] != nil || !strings.Contains(jsonText(other), `"Limit":4000`) || c.called("ListStackResources") != 0 {
		t.Errorf("a policy without the type sends %v", other)
	}
	// The sets end in the same update as the rules that use them.
	native := strings.NewReplacer(`{"Fn::GetAtt":["Ips","Arn"]}`, `"arn:aws:wafv2:us-east-1:000000000000:global/ipset/ips/1"`, `{"Fn::GetAtt":["Paths","Arn"]}`, `"arn:aws:wafv2:us-east-1:000000000000:regional/regexpatternset/paths/2"`, `{"Fn::GetAtt":["Group","Arn"]}`, `"arn:aws:wafv2:us-east-1:000000000000:regional/rulegroup/group/3"`).Replace(jsonText(object(created["Acl"])["Properties"]))
	settings := func(limit string) string {
		return `{"Rules":[{"Name":"rate","Priority":1,"Statement":{"RateBasedStatement":{"Limit":` + limit + `}}},{"Name":"known","Priority":2,"Statement":{"ManagedRuleGroupStatement":{"Name":"AWSManagedRulesKnownBadInputsRuleSet","RuleActionOverrides":[{"ActionToUse":{"Count":{}},"Name":"Host_localhost_HEADER"}],"VendorName":"AWS"}}}]}`
	}
	for _, limit := range []string{"4000", "4000", "3000", "5000"} {
		before := c.template
		sent, refusal := send(routes, updateStack(template(limit, "", "", "")))
		helper := object(sent[gateHelper])
		properties := object(helper["Properties"])
		if refusal != "" || helper["Type"] != provision.WebACLSettingsType || jsonText(properties["Settings"]) != settings(limit) || jsonText(object(sent["Acl"])["Properties"]) != native {
			t.Fatalf("%s: %s, sent %s", limit, refusal, jsonText(sent))
		}
		if properties["ServiceToken"] != testTopic || properties["TenkaSeal"] != provision.RequestSeal("operator-secret", testStack, provision.WebACLSettingsType, gateHelper) || c.called("CreateTopic") == 0 {
			t.Errorf("%s: %v", limit, properties)
		}
		c.template = c.stack.Get("TemplateBody")
		if repeated := strings.Contains(before, settings(limit)); repeated != (before == c.template) {
			t.Errorf("%s: only a repeated update is no change", limit)
		}
	}
	if original, ok := provision.Original([]byte(c.template), "operator-secret"); !ok || string(original) != template("5000", "", "", "") {
		t.Errorf("GetTemplate would return %s", original)
	}
	// A web ACL with another name gets its settings from the emulator.
	if sent, _ := send(routes, updateStack(template("1000", "", `,"Name":"other"`, ""))); sent == nil || sent[gateHelper] != nil || !strings.Contains(jsonText(sent), `"Limit":1000`) {
		t.Errorf("a replacement sends %v", sent)
	}
	if _, refusal := send(routes, updateStack(template("4000", "", `,"Tags":[{"Key":"a","Value":"b"}]`, ""))); !strings.Contains(refusal, "cannot change the Tags of a web ACL that exists") {
		t.Errorf("other tags: %s", refusal)
	}
	for name, types := range map[string][]string{"another type": {"AWS::IAM::Role"}, "no type": nil} {
		if _, refusal := send(typedRoutes(t, c.fakeEmulator, types), updateStack(template("4000", "", "", ""))); !strings.Contains(refusal, "Acl: tenka changed the settings of this web ACL") {
			t.Errorf("%s: %s", name, refusal)
		}
	}
	for operation, want := range map[string]string{"DescribeStacks": "cannot read the parameters of the stack s", "ListStackResources": "cannot read the resources of the stack s", "GetCallerIdentity": "cannot read the AWS Emulator account"} {
		c.set(func() { c.status[operation] = http.StatusServiceUnavailable })
		if _, refusal := send(routes, updateStack(template("4000", "", "", ""))); !strings.Contains(refusal, want) {
			t.Errorf("%s: %s", operation, refusal)
		}
		c.set(func() { delete(c.status, operation) })
	}
}

// A present template that Tenka cannot read is not one of its own.
func TestAnUpdateOfAWebACLWithAnUnreadableTemplateStaysAsItIs(t *testing.T) {
	const next = `{"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"REGIONAL","Description":"next"}}}}`
	c := newACLCloud(t)
	c.template = `{"Resources":{},"Resources":{}}`
	if w := operatorCall(t, provisioningRoutes(t, c.fakeEmulator), updateStack(next)); w.Code != http.StatusOK || c.stack.Get("TemplateBody") != next {
		t.Errorf("%d %s, sent %v", w.Code, w.Body, c.stack)
	}
}

// The emulator keeps the value of a parameter that a request leaves out.
func TestAnUpdateComparesTheParametersOfAWebACL(t *testing.T) {
	const template = `{"Parameters":{"Text":{"Type":"String","Default":"default"}},"Resources":{"Acl":{"Type":"AWS::WAFv2::WebACL","Properties":{"Scope":"CLOUDFRONT","Description":{"Ref":"Text"}}}}}`
	const key, value, previous = "Parameters.member.1.ParameterKey", "Parameters.member.1.ParameterValue", "Parameters.member.1.UsePreviousValue"
	for name, test := range map[string]struct {
		present string
		form    []string
		native  string // the description that the web ACL keeps, or nothing without a helper
	}{
		"left out":                  {"first", nil, ""},
		"the same value":            {"first", []string{key, "Text", value, "first"}, ""},
		"the previous value":        {"first", []string{key, "Text", previous, "true"}, ""},
		"another value":             {"first", []string{key, "Text", value, "second"}, "first"},
		"the default value":         {"first", []string{key, "Text", value, "default"}, "first"},
		"another value for default": {"default", []string{key, "Text", value, "second"}, "default"},
		"a secret with any value":   {"****", []string{key, "Text", value, "second"}, ""},
		"a secret that is left out": {"****", nil, ""},
	} {
		c := newACLCloud(t)
		c.template, c.rows = template, aclRow("Acl", stackWebACL, gateID)
		c.parameters = "<member><ParameterKey>Text</ParameterKey><ParameterValue>" + test.present + "</ParameterValue></member>"
		form := updateStack(template)
		for i := 0; i < len(test.form); i += 2 {
			form.Set(test.form[i], test.form[i+1])
		}
		if w := operatorCall(t, provisioningRoutes(t, c.fakeEmulator), form); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		sent := c.sent()
		if test.native == "" {
			if sent[gateHelper] != nil {
				t.Errorf("%s: sent %s", name, jsonText(sent))
			}
			continue
		}
		if got := object(object(sent["Acl"])["Properties"])["Description"]; got != test.native || jsonText(object(object(sent[gateHelper])["Properties"])["Settings"]) != `{"Description":{"Ref":"Text"}}` {
			t.Errorf("%s: sent %s", name, jsonText(sent))
		}
	}
}
