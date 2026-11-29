package catalog

import (
	"net/url"
	"reflect"
	"testing"
)

func TestBedrockLocalFoundationCatalog(t *testing.T) {
	h := newHarness(t, bedrock)
	const action = "bedrock:ListFoundationModels"
	const path = "/foundation-models"
	const id = "local.clear:1"
	const arn = "arn:aws:bedrock:us-east-1::foundation-model/" + id
	list := func() reply { return h.rest("bedrock", "GET", path, nil) }
	get := func(label string) reply { return h.rest("bedrock", "GET", path+"/"+url.PathEscape(label), nil) }

	if r := list(); r.status != 200 || !reflect.DeepEqual(r.body["modelSummaries"], []any{}) {
		t.Fatalf("empty default catalog: %v", r)
	}
	expect(t, get(id), 404, "ResourceNotFoundException")
	reads := 0
	h.engine.cfg.BedrockModelIDs = func() []string {
		reads++
		return []string{"anthropic.claude", "global.example", "local.a", id, "us.anthropic.example"}
	}
	row := map[string]any{"modelId": id, "modelArn": arn}
	if r := list(); r.status != 200 || !reflect.DeepEqual(r.body, map[string]any{"modelSummaries": []any{row}}) {
		t.Fatalf("only the explicit mapping identity may be advertised: %v", r)
	}
	for _, label := range []string{id, arn} {
		if r := get(label); r.status != 200 || !reflect.DeepEqual(r.body, map[string]any{"modelDetails": row}) {
			t.Fatalf("detail for %s: %v", label, r)
		}
	}
	for _, label := range []string{"anthropic.claude", "us.anthropic.example", "global.example", "local.missing"} {
		expect(t, get(label), 404, "ResourceNotFoundException")
	}
	for _, query := range []string{"byProvider=Local", "byOutputModality=TEXT", "byCustomizationType=FINE_TUNING", "byInferenceType=ON_DEMAND", "unknown=1", "byProvider=%GG", "byProvider=x&byProvider=y", "nextToken=x"} {
		expect(t, h.rest("bedrock", "GET", path+"?"+query, nil), 400, "ValidationException")
	}
	expect(t, h.rest("bedrock", "GET", path, map[string]any{}), 400, "ValidationException")
	expect(t, get("arn:aws:bedrock:ap-northeast-1::foundation-model/"+id), 400, "ValidationException")
	expect(t, get("arn:aws:bedrock:us-east-1:000000000000:inference-profile/us.example"), 400, "ValidationException")
	before := reads
	h.policy.deny[action+" *"] = true
	expect(t, list(), 403, "AccessDeniedException")
	h.policy.deny["bedrock:GetFoundationModel "+arn] = true
	expect(t, get(id), 403, "AccessDeniedException")
	h.policy.deny["bedrock:GetFoundationModel arn:aws:bedrock:us-east-1::foundation-model/local.missing"] = true
	expect(t, get("local.missing"), 403, "AccessDeniedException")
	if reads != before {
		t.Fatal("denied reads accessed the model registry")
	}
}
