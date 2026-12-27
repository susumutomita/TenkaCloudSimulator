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

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const tableUpdate, tableRollback = "UPDATE_IN_PROGRESS", "UPDATE_ROLLBACK_IN_PROGRESS"

// tableCloud has one table, and changes it as AWS does.
type tableCloud struct {
	*aclCloud
	indexes []any
	busy    int    // how often the table is still changing
	refuses string // an operation
}

func newTableCloud(t *testing.T) *tableCloud {
	c := &tableCloud{aclCloud: newACLCloud(t)}
	c.resources["Boats"] = listed(stackTable, "UPDATE_COMPLETE", "harbor-boats")
	next := c.more
	c.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if c.refuses != "" && operation == c.refuses {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ValidationException","message":"secret"}`)
			return true
		}
		var input struct {
			TableName                   string
			AttributeDefinitions        []any
			GlobalSecondaryIndexUpdates []map[string]map[string]any
		}
		_ = json.Unmarshal(body, &input)
		switch {
		case operation == "DescribeTable" && input.TableName == "harbor-boats":
			status := "ACTIVE"
			if c.busy > 0 {
				c.busy, status = c.busy-1, "UPDATING"
			}
			_, _ = io.WriteString(w, jsonText(map[string]any{"Table": map[string]any{"TableStatus": status, "GlobalSecondaryIndexes": c.indexes}}))
		case operation == "UpdateTable" && c.busy == 0:
			for kind, one := range input.GlobalSecondaryIndexUpdates[0] {
				name := one["IndexName"].(string)
				at := slices.IndexFunc(c.indexes, func(index any) bool { return object(index)["IndexName"] == name })
				c.asked = append(c.asked, fmt.Sprintf("%s %s with %d attributes", kind, name, len(input.AttributeDefinitions)))
				switch kind {
				case "Create":
					one["IndexStatus"] = "ACTIVE"
					c.indexes = append(c.indexes, one)
				case "Delete":
					c.indexes = slices.Delete(c.indexes, at, at+1)
				case "Update":
					object(c.indexes[at])["ProvisionedThroughput"] = one["ProvisionedThroughput"]
				}
			}
			c.busy = 1
			_, _ = io.WriteString(w, "{}")
		default:
			return next(w, r, operation, form, body)
		}
		return true
	}
	return c
}

// send sends a request for the helper. other is what the stack stated before.
func (c *tableCloud) send(t *testing.T, channel *provisionChannel, kind, status, wanted, other string) customResponse {
	t.Helper()
	properties := map[string]any{"TableName": "harbor-boats", "Wanted": jsonValue(t, wanted), "Before": jsonValue(t, other)}
	request := map[string]any{"RequestType": kind, "ResourceProperties": properties, "PhysicalResourceId": "present"}
	if kind == "Create" {
		delete(request, "PhysicalResourceId")
	}
	if kind == "Update" {
		properties["Before"] = jsonValue(t, "{}")
		request["OldResourceProperties"] = map[string]any{"Wanted": jsonValue(t, other)}
	}
	return c.sendAs(t, channel, status, provision.TableIndexesType, "Boats"+provision.TableIndexesSuffix, request)
}

func tableWith(indexes ...string) string {
	return `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"dock","AttributeType":"S"}],"GlobalSecondaryIndexes":[` + strings.Join(indexes, ",") + `]}`
}

func tableIndexNamed(name, key, units string) string {
	return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + key + `","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},"ProvisionedThroughput":{"ReadCapacityUnits":"` + units + `","WriteCapacityUnits":"1"}}`
}

func TestTheIndexesOfATableFollowItsStack(t *testing.T) {
	dock, wide, berth := tableIndexNamed("by-dock", "dock", "1"), tableIndexNamed("by-dock", "dock", "5"), tableIndexNamed("by-berth", "dock", "1")
	c := newTableCloud(t)
	channel := wafChannel(t, c.wafCloud)
	channel.pause = 0
	for _, step := range []struct {
		name, kind, status, wanted, other string
		asked                             []string
	}{
		{"a first index", "Create", tableUpdate, tableWith(dock), tableWith(), []string{"Create by-dock with 2 attributes"}},
		{"the same request again", "Create", tableUpdate, tableWith(dock), tableWith(), nil},
		{"another capacity and a new index", "Update", tableUpdate, tableWith(wide, berth), tableWith(dock), []string{"Update by-dock with 0 attributes", "Create by-berth with 2 attributes"}},
		{"its rollback", "Update", tableRollback, tableWith(dock), tableWith(wide, berth), []string{"Update by-dock with 0 attributes", "Delete by-berth with 0 attributes"}},
		{"the end of the table", "Delete", "DELETE_IN_PROGRESS", tableWith(dock), tableWith(), nil},
		{"the rollback of the first index", "Delete", tableRollback, tableWith(dock), tableWith(), []string{"Delete by-dock with 0 attributes"}},
	} {
		if got := c.send(t, channel, step.kind, step.status, step.wanted, step.other); got.Status != "SUCCESS" || !slices.Equal(c.asked, step.asked) {
			t.Errorf("%s: %+v after %q", step.name, got, c.asked)
		}
	}
}

func TestAChangeOfIndexesIsRefused(t *testing.T) {
	dock, berth := tableIndexNamed("by-dock", "dock", "1"), tableIndexNamed("by-berth", "dock", "1")
	for name, test := range map[string]struct {
		status, wanted, refuses, want string
	}{
		"an idle stack":            {"UPDATE_COMPLETE", tableWith(dock), "", "UpdateTable failed: StackId: it does not belong to a stack that is changing it"},
		"an index that is refused": {tableUpdate, tableWith(dock), "UpdateTable", "UpdateTable failed: ValidationException"},
		"two new indexes":          {tableUpdate, tableWith(dock, berth), "", "Cannot perform more than one GSI creation or deletion in a single update"},
		"another key of an index":  {tableUpdate, tableWith(tableIndexNamed("old", "dock", "1")), "", "Cannot update GSI's properties other than Provisioned Throughput"},
		"a policy of an index":     {tableUpdate, tableWith(strings.Replace(dock, "{", `{"ResourcePolicy":{},`, 1)), "", "the simulator cannot change ContributorInsightsSpecification and ResourcePolicy"},
		"indexes that are text":    {tableUpdate, `{"GlobalSecondaryIndexes":"text"}`, "", "UpdateTable failed: GlobalSecondaryIndexes: invalid indexes of a table"},
	} {
		c := newTableCloud(t)
		c.refuses = test.refuses
		c.indexes = []any{jsonValue(t, strings.ReplaceAll(strings.Replace(tableIndexNamed("old", "id", "1"), "{", `{"IndexStatus":"ACTIVE",`, 1), `"1"`, `1`))}
		if got := c.send(t, wafChannel(t, c.wafCloud), "Create", test.status, test.wanted, tableWith()); got.Status != "FAILED" || !strings.Contains(got.Reason, test.want) || strings.Contains(got.Reason, "secret") || len(c.asked) != 0 {
			t.Errorf("%s: %+v after %q", name, got, c.asked)
		}
	}
}

func TestAStackNeedsThePermissionToChangeIndexes(t *testing.T) {
	c := newTableCloud(t)
	var asked []string
	c.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
		asked = append(asked, action+" "+resource)
		return false
	}}}
	channel := deployChannel(t, c.fakeEmulator)
	c.trail = startedBy(deployKey)
	got := c.send(t, channel, "Create", tableUpdate, tableWith(tableIndexNamed("by-dock", "dock", "1")), tableWith())
	if got.Status != "FAILED" || !slices.Equal(asked, []string{"dynamodb:UpdateTable arn:aws:dynamodb:us-east-1:000000000000:table/harbor-boats"}) || len(c.asked) != 0 {
		t.Errorf("%+v, asked %q, then %q", got, asked, c.asked)
	}
}

// The prepared template of a stack names the table that the stack had. Another name
// gives a new table, which needs every index that the caller's own template states.
func TestThePreviousTemplateGivesANewTableItsIndexes(t *testing.T) {
	c := newTableCloud(t)
	c.rows = aclRow("Boats", stackTable, "harbor-boats")
	c.parameters = "<member><ParameterKey>Name</ParameterKey><ParameterValue>harbor-boats</ParameterValue></member>"
	routes := provisioningRoutes(t, c.fakeEmulator)
	template := func(indexes string) string {
		return `{"Parameters":{"Name":{"Type":"String"}},"Resources":{"Boats":{"Type":"AWS::DynamoDB::Table","Properties":{"TableName":{"Ref":"Name"},` + strings.TrimPrefix(indexes, "{") + `}}}`
	}
	c.template = template(`{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}]}`)
	send := func(form url.Values, name string) map[string]any {
		t.Helper()
		form.Set("Parameters.member.1.ParameterKey", "Name")
		form.Set("Parameters.member.1.ParameterValue", name)
		if w := operatorCall(t, routes, form); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		c.template = c.stack.Get("TemplateBody")
		return object(jsonValue(t, c.template))["Resources"].(map[string]any)
	}
	changed := send(updateStack(template(tableWith(tableIndexNamed("by-dock", "dock", "1")))), "harbor-boats")
	if changed["Boats"+provision.TableIndexesSuffix] == nil || object(object(changed["Boats"])["Properties"])["GlobalSecondaryIndexes"] != nil {
		t.Fatalf("the helper does not change the index: %v", changed)
	}
	again := updateStack("")
	again.Del("TemplateBody")
	again.Set("UsePreviousTemplate", "true")
	if replaced := send(again, "harbor-ships"); len(replaced) != 1 || object(object(replaced["Boats"])["Properties"])["GlobalSecondaryIndexes"] == nil {
		t.Errorf("the new table lacks its index: %v", replaced)
	}
}
