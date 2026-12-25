package catalog

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// consoleEdit builds the update request of the console: every offered member as
// the read returned it, under the name that the update gives it.
func consoleEdit(t *testing.T, h *harness, model, kind string, current map[string]any) (OpDescriptor, map[string]any) {
	t.Helper()
	services := h.engine.Describe()
	service := services[slices.IndexFunc(services, func(s Descriptor) bool { return s.Model == model })]
	op := service.Resources[slices.IndexFunc(service.Resources, func(r ResourceDescriptor) bool { return r.Kind == kind })].Ops["update"]
	names := map[string]string{}
	for name, read := range op.Reads {
		names[read] = name
	}
	var renamed func(value any) any
	renamed = func(value any) any {
		object, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := map[string]any{}
		for key, item := range object {
			if name, ok := names[key]; ok {
				key = name
			}
			out[key] = renamed(item)
		}
		return out
	}
	edit := renamed(current).(map[string]any)
	if op.From != "" {
		shape := op.Members[slices.IndexFunc(op.Members, func(m MemberDescriptor) bool { return m.Name == op.From })].Shape
		maps.DeleteFunc(edit, func(key string, _ any) bool {
			return !slices.ContainsFunc(service.InputShapes[shape].Members, func(m InputMember) bool { return m.Name == key })
		})
		return op, map[string]any{op.From: edit}
	}
	maps.DeleteFunc(edit, func(key string, _ any) bool { return !slices.Contains(op.Editable, key) })
	return op, edit
}

// An edit of one field in the console keeps every other value of a resource
// that its update replaces. A request without the optional members resets them.
func TestReplacingUpdates(t *testing.T) {
	role := "arn:aws:iam::000000000000:role/clock"
	schedules, sources, er, costs, guardrails, lex := newSchedulerFixture(t), newHarness(t, appSync), newER(t), newHarness(t, costExplorer), newHarness(t, bedrock), newLexHarness(t)
	exports, images, mail := newHarness(t, bcmDataExports), newHarness(t, imageBuilder), newHarness(t, sesV2)
	inference, feeds := eiHarness(t)
	rules := newHarness(t, iotCore)

	expect(t, schedules.schedule("POST", "s", "rate(5 minutes)", map[string]any{"Description": "first", "State": "DISABLED", "ScheduleExpressionTimezone": "Asia/Tokyo",
		"ActionAfterCompletion": "DELETE", "StartDate": "2026-12-01T00:00:00.5Z", "EndDate": "2027-12-01T00:00:00Z"}), 200, "")

	api := sources.rest("appsync", "POST", "/v1/apis", map[string]any{"name": "a", "authenticationType": "API_KEY"}).body["graphqlApi"].(map[string]any)
	source := "/v1/apis/" + str(api["apiId"]) + "/datasources"
	expect(t, sources.rest("appsync", "POST", source, map[string]any{"name": "d", "type": "AWS_LAMBDA", "description": "first", "serviceRoleArn": role, "metricsConfig": "ENABLED",
		"lambdaConfig": map[string]any{"lambdaFunctionArn": "arn:aws:lambda:us-east-1:000000000000:function:f"}}), 200, "")

	er.schema("customers")
	workflow := erWorkflowInput("w", erTableA)
	workflow["description"], workflow["incrementalRunConfig"] = "first", map[string]any{"incrementalRunType": "IMMEDIATE"}
	expect(t, er.rest("POST", "/matchingworkflows", workflow), 200, "")

	rule := map[string]any{"Type": "REGULAR", "Value": "a", "Rule": map[string]any{"Dimensions": map[string]any{"Key": "LINKED_ACCOUNT", "Values": []any{"000000000000"}}}}
	category := costs.json1("ce", "CreateCostCategoryDefinition", map[string]any{"Name": "teams", "RuleVersion": "CostCategoryExpression.v1", "Rules": []any{rule}, "DefaultValue": "first",
		"EffectiveStart": "2026-06-01T00:00:00Z", "SplitChargeRules": []any{map[string]any{"Source": "a", "Targets": []any{"b"}, "Method": "EVEN"}}}).body["CostCategoryArn"]

	guardrail := guardrails.rest("bedrock", "POST", "/guardrails", guardrailInput(map[string]any{"description": "first", "kmsKeyId": "arn:aws:kms:us-east-1:000000000000:key/00000000-0000-0000-0000-000000000000",
		"topicPolicyConfig":               map[string]any{"topicsConfig": []any{map[string]any{"name": "Investing", "definition": "Advice.", "type": "DENY"}}, "tierConfig": map[string]any{"tierName": "CLASSIC"}},
		"contentPolicyConfig":             map[string]any{"filtersConfig": []any{map[string]any{"type": "HATE", "inputStrength": "HIGH", "outputStrength": "HIGH"}}},
		"wordPolicyConfig":                map[string]any{"wordsConfig": []any{map[string]any{"text": "x"}}, "managedWordListsConfig": []any{map[string]any{"type": "PROFANITY"}}},
		"contextualGroundingPolicyConfig": map[string]any{"filtersConfig": []any{map[string]any{"type": "GROUNDING", "threshold": 0.5}}},
		"sensitiveInformationPolicyConfig": map[string]any{"piiEntitiesConfig": []any{map[string]any{"type": "EMAIL", "action": "BLOCK"}},
			"regexesConfig": []any{map[string]any{"name": "r", "pattern": "a+", "action": "BLOCK"}}}}))
	expect(t, guardrails.rest("bedrock", "PUT", "/guardrails/"+str(guardrail.body["guardrailId"]), guardrailInput(map[string]any{"description": "x", "crossRegionConfig": map[string]any{"guardrailProfileIdentifier": "us.guardrail.v1:0"}})), 400, "ValidationException")

	b := lex.lexFlowerBot()
	bot, alias := "/bots/"+b.bot+"/", "/bots/"+b.bot+"/botaliases/"+b.alias+"/"
	lexMust(t, lex.lex("PUT", bot, map[string]any{"botName": "Flowers", "roleArn": role, "dataPrivacy": map[string]any{"childDirected": false}, "idleSessionTTLInSeconds": 300,
		"description": "first", "errorLogSettings": map[string]any{"enabled": true}}), 202)
	lexMust(t, lex.lex("PUT", alias, map[string]any{"botAliasName": "live", "description": "first", "botVersion": "1", "sentimentAnalysisSettings": map[string]any{"detectSentiment": false},
		"botAliasLocaleSettings": map[string]any{"en_US": map[string]any{"enabled": true}}}), 202)

	export := exports.json1("bcm-data-exports", "CreateExport", map[string]any{"Export": map[string]any{"Name": "costs", "Description": "first", "RefreshCadence": map[string]any{"Frequency": "SYNCHRONOUS"},
		"DataQuery": map[string]any{"QueryStatement": "SELECT 1"}, "DestinationConfigurations": map[string]any{"S3Destination": map[string]any{"S3Bucket": "bucket", "S3Prefix": "p", "S3Region": "us-east-1",
			"S3OutputConfigurations": map[string]any{"Compression": "GZIP", "Format": "TEXT_OR_CSV", "OutputType": "CUSTOM", "Overwrite": "OVERWRITE_REPORT"}}}}}).body["ExportArn"]
	named := func(call func(op string, input map[string]any) reply, read, update, member string, id any) func(map[string]any) reply {
		return func(input map[string]any) reply {
			if input == nil {
				return call(read, map[string]any{member: id})
			}
			input = maps.Clone(input)
			input[member] = id
			return call(update, input)
		}
	}

	feed := eiFeed(eiCrop("a"))
	feed["name"] = "first"
	feedID := feeds.made(t, "feed", feed)

	distribution := images.ib("CreateDistributionConfiguration", map[string]any{"name": "dist", "description": "first", "distributions": []any{map[string]any{"region": "us-east-1"}}, "clientToken": "d"}).body["distributionConfigurationArn"]
	policy := images.ib("CreateLifecyclePolicy", map[string]any{"name": "retain", "description": "first", "status": "DISABLED", "executionRole": role, "resourceType": "AMI_IMAGE", "clientToken": "p",
		"policyDetails":     []any{map[string]any{"action": map[string]any{"type": "DEPRECATE"}, "filter": map[string]any{"type": "COUNT", "value": 3}}},
		"resourceSelection": map[string]any{"tagMap": map[string]any{"stage": "test"}}}).body["lifecyclePolicyArn"]
	built := func(op string, input map[string]any) reply {
		if input["clientToken"] = "u"; strings.HasPrefix(op, "Get") {
			delete(input, "clientToken")
		}
		return images.ib(op, input)
	}

	expect(t, mail.rest("sesv2", "POST", "/v2/email/contact-lists", map[string]any{"ContactListName": "c", "Description": "first",
		"Topics": []any{map[string]any{"TopicName": "weekly", "DisplayName": "Weekly", "DefaultSubscriptionStatus": "OPT_OUT"}}}), 200, "")

	expect(t, rules.iotRule("POST", "r", "SELECT * FROM 'a'", []any{iotTestSQS("q")}, map[string]any{"description": "first", "ruleDisabled": true, "awsIotSqlVersion": iotSQL2016, "errorAction": iotTestSQS("e")}), 200, "")
	replaced := func(input map[string]any) reply {
		if input == nil {
			return rules.rest("iot", "GET", "/rules/r", nil)
		}
		return rules.rest("iot", "PATCH", "/rules/r", input["topicRulePayload"])
	}

	path := func(h *harness, scope, write, path string) func(map[string]any) reply {
		return func(input map[string]any) reply {
			if input == nil {
				return h.rest(scope, "GET", path, nil)
			}
			return h.rest(scope, write, path, input)
		}
	}
	for _, c := range []struct {
		h                    *harness
		model, kind, changes string
		call                 func(input map[string]any) reply // reads without input
		wrapper              string
		offered              int
		bare                 map[string]any // what a request without the optional members sets
	}{
		{schedules.harness, "scheduler", "schedule", "Description", path(schedules.harness, "scheduler", "PUT", "/schedules/s"), "", 9,
			map[string]any{"State": "ENABLED", "ScheduleExpressionTimezone": "UTC", "ActionAfterCompletion": "NONE"}},
		{sources, "appsync", "dataSource", "description", path(sources, "appsync", "POST", source+"/d"), "dataSource", 5, map[string]any{"type": "NONE"}},
		{er.harness, "entityresolution", "matchingWorkflow", "description", path(er.harness, "entityresolution", "PUT", "/matchingworkflows/w"), "", 6, nil},
		{costs, "ce", "costCategory", "DefaultValue", named(func(op string, input map[string]any) reply { return costs.json1("ce", op, input) },
			"DescribeCostCategoryDefinition", "UpdateCostCategoryDefinition", "CostCategoryArn", category), "CostCategory", 5, map[string]any{"EffectiveStart": time.Now().UTC().Format("2006-01") + "-01T00:00:00Z"}},
		{guardrails, "bedrock", "guardrail", "description", path(guardrails, "bedrock", "PUT", "/guardrails/"+str(guardrail.body["guardrailId"])), "", 10, nil},
		{lex, "lexv2-models", "bot", "description", path(lex, "lexv2-models", "PUT", bot), "", 7, map[string]any{"botType": "Bot"}},
		{lex, "lexv2-models", "botAlias", "description", path(lex, "lexv2-models", "PUT", alias), "", 5, nil},
		{exports, "bcm-data-exports", "export", "Description", named(func(op string, input map[string]any) reply { return exports.json1("bcm-data-exports", op, input) },
			"GetExport", "UpdateExport", "ExportArn", export), "Export", 6, nil},
		{inference, eiModel, "feed", "name", path(inference, eiModel, "PUT", "/v1/feed/"+feedID), "", 3, nil},
		{images, "imagebuilder", "distributionConfiguration", "description", named(built, "GetDistributionConfiguration", "UpdateDistributionConfiguration", "distributionConfigurationArn", distribution),
			"distributionConfiguration", 2, nil},
		{images, "imagebuilder", "lifecyclePolicy", "description", named(built, "GetLifecyclePolicy", "UpdateLifecyclePolicy", "lifecyclePolicyArn", policy), "lifecyclePolicy", 6, map[string]any{"status": "ENABLED"}},
		{mail, "sesv2", "contactList", "Description", path(mail, "sesv2", "PUT", "/v2/email/contact-lists/c"), "", 2, nil},
		{rules, "iot", "topicRule", "description", replaced, "rule", 6, nil},
	} {
		read := func() map[string]any {
			got := c.call(nil)
			expect(t, got, 200, "")
			if c.wrapper != "" {
				got.body = got.body[c.wrapper].(map[string]any)
			}
			maps.DeleteFunc(got.body, func(key string, _ any) bool {
				return strings.HasPrefix(strings.ToLower(key), "last") || key == "updatedAt" || key == "dateUpdated" || strings.HasPrefix(key, "botAliasHistory")
			})
			return got.body
		}
		before := read()
		op, edit := consoleEdit(t, c.h, c.model, c.kind, before)
		fields := edit
		if op.From != "" {
			fields = edit[op.From].(map[string]any)
		}
		if !op.Replaces || len(fields) != c.offered || fields[c.changes] != "first" {
			t.Fatalf("%s: the form of %+v starts with %v", c.kind, op, edit)
		}
		fields[c.changes], before[c.changes] = "second", "second"
		if r := c.call(edit); r.status/100 != 2 {
			t.Fatalf("%s: %d %s", c.kind, r.status, r.raw)
		}
		if after := read(); !reflect.DeepEqual(before, after) {
			t.Errorf("%s: an edit of %s made\n%v of\n%v", c.kind, c.changes, after, before)
		}
		for _, member := range op.Members {
			if _, set := edit[member.Name]; set && !member.Required {
				delete(edit, member.Name)
				delete(before, member.Name)
				delete(before, op.Reads[member.Name])
			}
		}
		if op.From != "" {
			delete(fields, c.changes) // One optional value shows that the update removes it.
			delete(before, c.changes)
		}
		maps.Copy(before, c.bare)
		if _, typed := edit["type"]; typed {
			edit["type"] = c.bare["type"] // Without a configuration only NONE is valid.
		}
		if r := c.call(edit); r.status/100 != 2 {
			t.Fatalf("%s: %d %s", c.kind, r.status, r.raw)
		}
		if after := read(); !reflect.DeepEqual(before, after) {
			t.Errorf("%s: a request without the optional members made\n%v, not\n%v", c.kind, after, before)
		}
	}
}

// The console would lose a member that it cannot read back, at any depth. A
// member that holds the whole resource can have one too, such as credentials.
func TestReplacingUpdateNeedsReadableMembers(t *testing.T) {
	spec := *bedrock
	spec.Ops = slices.Clone(spec.Ops)
	op := &spec.Ops[slices.IndexFunc(spec.Ops, func(op Op) bool { return op.Name == "UpdateGuardrail" })]
	op.Reads = maps.Clone(op.Reads)
	delete(op.Reads, "tierConfig")
	if _, err := bind(&spec); err == nil || !strings.Contains(err.Error(), "contentPolicyConfig.tierConfig") {
		t.Fatal(err)
	}
	profiles := *appFlow
	profiles.Ops = slices.Clone(profiles.Ops)
	profiles.Ops[slices.IndexFunc(profiles.Ops, func(op Op) bool { return op.Name == "UpdateConnectorProfile" })].Replaces = true
	if _, err := bind(&profiles); err == nil || !strings.Contains(err.Error(), "connectorProfileConfig.connectorProfileCredentials") {
		t.Fatal(err)
	}
	// A merging update loses nothing, but Reads must name a member.
	op.Replaces, op.Reads = false, map[string]string{"name": "nope"}
	if _, err := bind(&spec); err == nil || !strings.Contains(err.Error(), "edits name,") {
		t.Fatal(err)
	}
}

// Edit sends the update that takes values, wherever it stands among the
// operations, and never an action such as StopPipe.
func TestConsoleEditIsNoAction(t *testing.T) {
	want := map[string]string{
		"appfabric appAuthorization": "UpdateAppAuthorization", "appfabric ingestion": "", "appstream fleet": "", "batch jobDefinition": "DeregisterJobDefinition", "budgets budget": "UpdateBudget",
		"cloudhsmv2 cluster": "ModifyCluster", "connect queue": "UpdateQueueStatus", "controltower enabledBaseline": "UpdateEnabledBaseline",
		"ec2 transitGatewayAttachment": "", "ec2 transitGatewayRouteTable": "", "ec2 vpnGateway": "", "events rule": "", "firehose deliveryStream": "",
		"kinesis stream": "UpdateStreamMode", "kinesisvideo stream": "UpdateDataRetention", "mgn application": "UpdateApplication", "mgn wave": "UpdateWave",
		"pipes pipe": "UpdatePipe", "rds dbInstance": "ModifyDBInstance", "security-ir membership": "UpdateMembership",
	}
	for _, spec := range Services() {
		b, err := bind(spec)
		if err != nil {
			t.Error(err) // An ambiguous edit is refused here.
			continue
		}
		for _, res := range b.describe().Resources {
			kind := spec.Model + " " + res.Kind
			if name, listed := want[kind]; listed && res.Ops["update"].Name != name {
				t.Errorf("%s edits with %q, not %q", kind, res.Ops["update"].Name, name)
			}
			delete(want, kind)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing %v", want)
	}
	ambiguous := *kinesis
	ambiguous.Ops = slices.Clone(ambiguous.Ops)
	for i := range ambiguous.Ops {
		ambiguous.Ops[i].Edit = false
	}
	if _, err := bind(&ambiguous); err == nil || !strings.Contains(err.Error(), "UpdateStreamMode") {
		t.Fatal(err)
	}
}
