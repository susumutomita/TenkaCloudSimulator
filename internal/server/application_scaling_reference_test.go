package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Exercise the shipping embedded Scalar reference and the normal inventory
// endpoint. Keep the supported targets and official required inputs independent
// from the generator so removing an operation cannot silently thin the test.
func TestApplicationScalingServedReference(t *testing.T) {
	s := instance(t)
	var index []struct {
		Model, Protocol      string
		Operations, Official int
	}
	if e := json.Unmarshal(status(t, s, "GET", "/_simulator/docs/catalog/index.json", "", 200, nil), &index); e != nil {
		t.Fatal(e)
	}
	var found int
	for _, v := range index {
		if v.Model == "application-autoscaling" {
			found++
			if v.Protocol != "json" || v.Operations != 10 || v.Official != 14 {
				t.Fatal(v)
			}
		}
	}
	if found != 1 {
		t.Fatalf("found %d App Scaling inventory records", found)
	}
	type example struct {
		Summary string
		Value   map[string]json.RawMessage
	}
	type media struct{ Examples map[string]example }
	type route struct {
		Parameters []struct {
			Name, In string
			Required bool
			Schema   struct{ Enum []string }
		}
		RequestBody struct{ Content map[string]media }
		Responses   map[string]json.RawMessage
	}
	var doc struct {
		Paths      map[string]map[string]route
		Components struct {
			Schemas map[string]struct {
				Required   []string
				Properties map[string]json.RawMessage
			}
		}
	}
	if e := json.Unmarshal(status(t, s, "GET", "/_simulator/docs/catalog/application-autoscaling.json", "", 200, nil), &doc); e != nil {
		t.Fatal(e)
	}
	post, ok := doc.Paths["/"]["post"]
	if !ok || len(doc.Paths) != 1 {
		t.Fatal("missing native JSON 1.1 POST route")
	}
	if len(post.Parameters) != 1 || post.Parameters[0].Name != "X-Amz-Target" || post.Parameters[0].In != "header" || !post.Parameters[0].Required {
		t.Fatal(post.Parameters)
	}
	examples := post.RequestBody.Content["application/x-amz-json-1.1"].Examples
	common := []string{"ServiceNamespace", "ResourceId", "ScalableDimension"}
	expected := map[string][]string{
		"RegisterScalableTarget":    append(slices.Clone(common), "MinCapacity", "MaxCapacity"),
		"DeregisterScalableTarget":  common,
		"DescribeScalableTargets":   {"ServiceNamespace"},
		"PutScalingPolicy":          append(slices.Clone(common), "PolicyName", "PolicyType", "TargetTrackingScalingPolicyConfiguration"),
		"DescribeScalingPolicies":   common,
		"DeleteScalingPolicy":       append(slices.Clone(common), "PolicyName"),
		"PutScheduledAction":        append(slices.Clone(common), "ScheduledActionName", "Schedule", "ScalableTargetAction"),
		"DescribeScheduledActions":  common,
		"DeleteScheduledAction":     append(slices.Clone(common), "ScheduledActionName"),
		"DescribeScalingActivities": common,
	}
	if len(post.Parameters[0].Schema.Enum) != len(expected) || len(examples) != len(expected) {
		t.Fatalf("%d targets, %d examples", len(post.Parameters[0].Schema.Enum), len(examples))
	}
	for name, members := range expected {
		t.Run(name, func(t *testing.T) {
			target := "AnyScaleFrontendService." + name
			ex := examples[name]
			if !slices.Contains(post.Parameters[0].Schema.Enum, target) || ex.Summary != "X-Amz-Target: "+target {
				t.Fatal(ex.Summary, target)
			}
			in, ok := doc.Components.Schemas[name+"Request"]
			if !ok {
				t.Fatal("missing request", name)
			}
			if _, ok := doc.Components.Schemas[name+"Response"]; !ok {
				t.Fatal("missing response", name)
			}
			for _, field := range append(slices.Clone(members), in.Required...) {
				if in.Properties[field] == nil || ex.Value[field] == nil {
					t.Fatal("invalid or missing example member", field)
				}
			}
			for k := range ex.Value {
				if in.Properties[k] == nil {
					t.Fatal("unknown example member", k)
				}
			}
			if name == "DescribeScalableTargets" && len(ex.Value) != 1 {
				t.Fatal("DescribeScalableTargets must work before selecting a table")
			}
			if string(ex.Value["ServiceNamespace"]) != `"dynamodb"` || name != "DescribeScalableTargets" && !strings.Contains(string(ex.Value["ScalableDimension"]), "dynamodb:table:") {
				t.Fatal("invalid table dimension example")
			}
		})
	}
	for _, code := range []string{"200", "400", "403", "500", "501"} {
		if post.Responses[code] == nil {
			t.Fatal("missing response status", code)
		}
	}
}
