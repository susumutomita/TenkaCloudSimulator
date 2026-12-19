package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const ibDoc = "name: demo\nschemaVersion: 1.0\nphases:\n  - name: build\n    steps:\n      - name: hello\n        action: ExecuteBash\n        inputs:\n          commands:\n            - echo hello\n"

// ib sends one Image Builder operation. GET and DELETE operations carry their
// members in the query string; the others carry a JSON body.
func (h *harness) ib(op string, input map[string]any) reply {
	h.t.Helper()
	return h.ibIn("us-east-1", op, input)
}

func (h *harness) ibIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	method := map[string]string{"Get": "GET", "Del": "DELETE", "Lis": "POST", "Tag": "POST", "Unt": "DELETE", "Upd": "PUT", "Imp": "PUT", "Ret": "PUT", "Put": "PUT", "Dis": "PUT"}[op[:3]]
	switch {
	case strings.HasPrefix(op, "ListTags"), op == "GetImagePolicy":
		method = "GET"
	case op == "ListImageScanFindings":
		method = "POST"
	case strings.HasPrefix(op, "Create"), strings.HasPrefix(op, "Start"), strings.HasPrefix(op, "Cancel"):
		method = "PUT"
	case strings.HasPrefix(op, "Tag"):
		method = "POST"
	}
	path := "/" + op
	var body []byte
	if method == "GET" || method == "DELETE" {
		query := url.Values{}
		for k, v := range input {
			query.Set(k, v.(string))
		}
		path += "?" + query.Encode()
	} else {
		body, _ = json.Marshal(input)
	}
	switch op {
	case "TagResource", "ListTagsForResource", "UntagResource":
		path = "/tags/" + url.PathEscape(input["resourceArn"].(string))
		if op == "TagResource" {
			body, _ = json.Marshal(map[string]any{"tags": input["tags"]})
		} else if op == "UntagResource" {
			path += "?tagKeys=" + strings.Join(input["tagKeys"].([]string), "&tagKeys=")
		}
		method = map[string]string{"TagResource": "POST", "ListTagsForResource": "GET", "UntagResource": "DELETE"}[op]
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "imagebuilder", region)
	return h.do(req)
}

// ibFixture creates a component, recipe and infrastructure configuration and
// returns their ARNs.
func ibFixture(t *testing.T, h *harness) (component, recipe, infra string) {
	t.Helper()
	c := h.ib("CreateComponent", map[string]any{"name": "web", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "c1"})
	expect(t, c, 200, "")
	component = str(c.body["componentBuildVersionArn"])
	r := h.ib("CreateImageRecipe", map[string]any{"name": "base", "semanticVersion": "2.1.0", "parentImage": "ami-0123456789abcdef0",
		"components": []any{map[string]any{"componentArn": component}}, "clientToken": "r1", "tags": map[string]any{"team": "a"}})
	expect(t, r, 200, "")
	recipe = str(r.body["imageRecipeArn"])
	i := h.ib("CreateInfrastructureConfiguration", map[string]any{"name": "infra", "instanceProfileName": "profile", "clientToken": "i1"})
	expect(t, i, 200, "")
	infra = str(i.body["infrastructureConfigurationArn"])
	return
}

func ibStatus(t *testing.T, h *harness, arn string) string {
	t.Helper()
	g := h.ib("GetImage", map[string]any{"imageBuildVersionArn": arn})
	expect(t, g, 200, "")
	return str(g.body["image"].(map[string]any)["state"].(map[string]any)["status"])
}

func TestImageBuilderWireShapes(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	if component != "arn:aws:imagebuilder:us-east-1:000000000000:component/web/1.0.0/1" || recipe != "arn:aws:imagebuilder:us-east-1:000000000000:image-recipe/base/2.1.0" {
		t.Fatal(component, recipe)
	}
	g := h.ib("GetComponent", map[string]any{"componentBuildVersionArn": component})
	expect(t, g, 200, "")
	comp := g.body["component"].(map[string]any)
	if comp["type"] != "BUILD" || comp["platform"] != "Linux" || comp["version"] != "1.0.0" || comp["owner"] != "000000000000" || comp["data"] != ibDoc {
		t.Fatalf("component: %v", comp)
	}
	// A version ARN names its newest build.
	expect(t, h.ib("GetComponent", map[string]any{"componentBuildVersionArn": strings.TrimSuffix(component, "/1")}), 200, "")
	rg := h.ib("GetImageRecipe", map[string]any{"imageRecipeArn": recipe})
	expect(t, rg, 200, "")
	rec := rg.body["imageRecipe"].(map[string]any)
	if rec["platform"] != "Linux" || rec["version"] != "2.1.0" || rec["type"] != "AMI" || rec["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("recipe: %v", rec)
	}
	lc := h.ib("ListComponents", map[string]any{})
	expect(t, lc, 200, "")
	versions := lc.body["componentVersionList"].([]any)
	if len(versions) != 1 || versions[0].(map[string]any)["arn"] != strings.TrimSuffix(component, "/1") {
		t.Fatalf("components: %s", lc.raw)
	}
	lb := h.ib("ListComponentBuildVersions", map[string]any{"componentVersionArn": strings.TrimSuffix(component, "/1")})
	expect(t, lb, 200, "")
	if len(lb.body["componentSummaryList"].([]any)) != 1 {
		t.Fatal(lb.raw)
	}
	if lr := h.ib("ListImageRecipes", map[string]any{}); lr.status != 200 || len(lr.body["imageRecipeSummaryList"].([]any)) != 1 {
		t.Fatal(lr.raw)
	}
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "nightly", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p1",
		"description": "d", "imageTestsConfiguration": map[string]any{"imageTestsEnabled": false}})
	expect(t, pl, 200, "")
	pg := h.ib("GetImagePipeline", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"])})
	expect(t, pg, 200, "")
	p := pg.body["imagePipeline"].(map[string]any)
	if p["platform"] != "Linux" || p["status"] != "ENABLED" || p["imageRecipeArn"] != recipe || p["name"] != "nightly" {
		t.Fatalf("pipeline: %v", p)
	}
	if lp := h.ib("ListImagePipelines", map[string]any{}); len(lp.body["imagePipelineList"].([]any)) != 1 {
		t.Fatal(lp.raw)
	}
	if li := h.ib("ListInfrastructureConfigurations", map[string]any{}); len(li.body["infrastructureConfigurationSummaryList"].([]any)) != 1 {
		t.Fatal(li.raw)
	}
	start := h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"]), "clientToken": "s1"})
	expect(t, start, 200, "")
	image := str(start.body["imageBuildVersionArn"])
	if image != "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/1" {
		t.Fatal(image)
	}
	ig := h.ib("GetImage", map[string]any{"imageBuildVersionArn": image})
	img := ig.body["image"].(map[string]any)
	if img["sourcePipelineName"] != "nightly" || img["imageRecipe"].(map[string]any)["name"] != "base" || img["infrastructureConfiguration"].(map[string]any)["name"] != "infra" || img["buildType"] != "USER_INITIATED" {
		t.Fatalf("image: %v", img)
	}
	if _, built := img["outputResources"]; built {
		t.Fatal("an image without a build must report no output resources")
	}
	pi := h.ib("ListImagePipelineImages", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"])})
	expect(t, pi, 200, "")
	if len(pi.body["imageSummaryList"].([]any)) != 1 {
		t.Fatal(pi.raw)
	}
	// Tags work through the generic tag operations on every new kind.
	expect(t, h.ib("TagResource", map[string]any{"resourceArn": component, "tags": map[string]any{"k": "v"}}), 200, "")
	lt := h.ib("ListTagsForResource", map[string]any{"resourceArn": component})
	if lt.body["tags"].(map[string]any)["k"] != "v" {
		t.Fatal(lt.raw)
	}
}

func TestImageBuilderLifecycleIsEvaluatedOnRead(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	create := func(token string, extra map[string]any) string {
		in := map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": token}
		for k, v := range extra {
			in[k] = v
		}
		r := h.ib("CreateImage", in)
		expect(t, r, 200, "")
		return str(r.body["imageBuildVersionArn"])
	}
	image := create("a", nil)
	want := []string{"PENDING", "CREATING", "BUILDING", "TESTING", "DISTRIBUTING", "INTEGRATING", "AVAILABLE", "AVAILABLE"}
	for i, status := range want {
		if got := ibStatus(t, h, image); got != status {
			t.Fatalf("after %d stages: %s, want %s", i, got, status)
		}
		h.now = h.now.Add(ibStage)
	}
	// A second build of the same recipe is build 2, and the clock moving back is harmless.
	second := create("b", map[string]any{"imageTestsConfiguration": map[string]any{"imageTestsEnabled": false}})
	if !strings.HasSuffix(second, "/2.1.0/2") {
		t.Fatal(second)
	}
	h.now = h.now.Add(-time.Hour)
	if got := ibStatus(t, h, second); got != "PENDING" {
		t.Fatal(got)
	}
	h.now = h.now.Add(time.Hour + 3*ibStage)
	if got := ibStatus(t, h, second); got != "DISTRIBUTING" {
		t.Fatalf("tests disabled must skip TESTING: %s", got)
	}
	// The state survives a restart because nothing advances in the background.
	reopened, err := New(h.db, h.engine.cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if got := ibStatus(t, h, second); got != "DISTRIBUTING" {
		t.Fatal(got)
	}
	h.now = h.now.Add(24 * time.Hour)
	g := h.ib("GetImage", map[string]any{"imageBuildVersionArn": second})
	if st := g.body["image"].(map[string]any)["state"].(map[string]any); st["status"] != "AVAILABLE" || !strings.Contains(str(st["reason"]), "no image was built") {
		t.Fatal(g.raw)
	}
	// An AVAILABLE image still reports no AMI or container: nothing was built.
	if _, built := g.body["image"].(map[string]any)["outputResources"]; built {
		t.Fatalf("an AVAILABLE image must report no output resources: %s", g.raw)
	}
	lv := h.ib("ListImages", map[string]any{})
	expect(t, lv, 200, "")
	if v := lv.body["imageVersionList"].([]any); len(v) != 1 || v[0].(map[string]any)["arn"] != strings.TrimSuffix(second, "/2") {
		t.Fatal(lv.raw)
	}
	lb := h.ib("ListImageBuildVersions", map[string]any{"imageVersionArn": strings.TrimSuffix(second, "/2")})
	if len(lb.body["imageSummaryList"].([]any)) != 2 {
		t.Fatal(lb.raw)
	}
}

func TestImageBuilderCancelAndDelete(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	r := h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "a"})
	image := str(r.body["imageBuildVersionArn"])
	expect(t, h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": image}), 400, "ResourceDependencyException")
	cancel := map[string]any{"imageBuildVersionArn": image, "clientToken": "x"}
	expect(t, h.ib("CancelImageCreation", cancel), 200, "")
	if got := ibStatus(t, h, image); got != "CANCELLED" {
		t.Fatal(got)
	}
	// The same token replays; a new token on a terminal image is refused.
	expect(t, h.ib("CancelImageCreation", cancel), 200, "")
	expect(t, h.ib("CancelImageCreation", map[string]any{"imageBuildVersionArn": image, "clientToken": "y"}), 400, "InvalidRequestException")
	h.now = h.now.Add(time.Hour)
	if got := ibStatus(t, h, image); got != "CANCELLED" {
		t.Fatal("cancellation must outlast the lifecycle clock:", got)
	}
	expect(t, h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": image}), 200, "")
	expect(t, h.ib("GetImage", map[string]any{"imageBuildVersionArn": image}), 400, "InvalidRequestException")
	// A finished image can be deleted without a cancel.
	r = h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "b"})
	h.now = h.now.Add(time.Hour)
	expect(t, h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": str(r.body["imageBuildVersionArn"])}), 200, "")
}

func TestImageBuilderRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	count := func() string {
		var n int
		var seq int64
		if err := h.db.QueryRow("SELECT count(*), (SELECT next FROM aws_catalog_sequence) FROM aws_catalog_resources").Scan(&n, &seq); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(n, seq)
	}
	before := count()
	comp := func(over map[string]any) map[string]any {
		in := map[string]any{"name": "other", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "z"}
		for k, v := range over {
			in[k] = v
		}
		return in
	}
	bad := func(doc string) map[string]any { return comp(map[string]any{"data": doc}) }
	cases := []struct {
		name string
		op   string
		in   map[string]any
		code string
	}{
		{"duplicate component version", "CreateComponent", comp(map[string]any{"name": "web", "clientToken": "dup"}), "ResourceInUseException"},
		{"uri", "CreateComponent", comp(map[string]any{"uri": "s3://b/k"}), "InvalidRequestException"},
		{"kms", "CreateComponent", comp(map[string]any{"kmsKeyId": "alias/x"}), "InvalidRequestException"},
		{"dry run", "CreateComponent", comp(map[string]any{"dryRun": true}), "InvalidRequestException"},
		{"no data", "CreateComponent", map[string]any{"name": "other", "semanticVersion": "1.0.0", "platform": "Linux", "clientToken": "z"}, "InvalidParameterCombinationException"},
		{"uppercase name", "CreateComponent", comp(map[string]any{"name": "Other"}), "InvalidRequestException"},
		{"version node too large", "CreateComponent", comp(map[string]any{"semanticVersion": "1073741824.0.0"}), "InvalidVersionNumberException"},
		{"leading zero", "CreateComponent", comp(map[string]any{"semanticVersion": "01.0.0"}), "InvalidVersionNumberException"},
		{"not yaml mapping", "CreateComponent", bad("- a\n- b\n"), "InvalidRequestException"},
		{"bad schema", "CreateComponent", bad(strings.Replace(ibDoc, "1.0", "2.0", 1)), "InvalidRequestException"},
		{"no phases", "CreateComponent", bad("schemaVersion: 1.0\nphases: []\n"), "InvalidRequestException"},
		{"unknown phase name only", "CreateComponent", bad(strings.Replace(ibDoc, "name: build", "name: setup", 1)), "InvalidRequestException"},
		{"parameters unsupported", "CreateComponent", bad("schemaVersion: 1.0\nparameters:\n  - a: {type: string}\nphases:\n  - name: build\n    steps:\n      - {name: one, action: Reboot, inputs: {}}\n"), "InvalidRequestException"},
		{"step without inputs", "CreateComponent", bad(strings.Replace(ibDoc, "        inputs:\n          commands:\n            - echo hello\n", "", 1)), "InvalidRequestException"},
		{"bad onFailure", "CreateComponent", bad(strings.Replace(ibDoc, "action: ExecuteBash", "action: ExecuteBash\n        onFailure: Stop", 1)), "InvalidRequestException"},
		{"bad timeout", "CreateComponent", bad(strings.Replace(ibDoc, "action: ExecuteBash", "action: ExecuteBash\n        timeoutSeconds: 0", 1)), "InvalidRequestException"},
		{"bad attempts", "CreateComponent", bad(strings.Replace(ibDoc, "action: ExecuteBash", "action: ExecuteBash\n        maxAttempts: 0", 1)), "InvalidRequestException"},
		{"unknown step field", "CreateComponent", bad(strings.Replace(ibDoc, "action: ExecuteBash", "action: ExecuteBash\n        loop: {}", 1)), "InvalidRequestException"},
		{"duplicate step", "CreateComponent", bad(ibDoc + "      - name: hello\n        action: Reboot\n        inputs: {}\n"), "InvalidRequestException"},
		{"short step name", "CreateComponent", bad(strings.Replace(ibDoc, "name: hello", "name: hi", 1)), "InvalidRequestException"},
		{"recipe duplicate", "CreateImageRecipe", map[string]any{"name": "base", "semanticVersion": "2.1.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": component}}, "clientToken": "q"}, "ResourceAlreadyExistsException"},
		{"recipe wildcard version", "CreateImageRecipe", map[string]any{"name": "wild", "semanticVersion": "1.x.x", "parentImage": "p", "components": []any{map[string]any{"componentArn": component}}, "clientToken": "q"}, "InvalidVersionNumberException"},
		{"recipe missing component", "CreateImageRecipe", map[string]any{"name": "nc", "semanticVersion": "1.0.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": strings.Replace(component, "web", "nope", 1)}}, "clientToken": "q"}, "InvalidRequestException"},
		{"recipe component parameters", "CreateImageRecipe", map[string]any{"name": "np", "semanticVersion": "1.0.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": component, "parameters": []any{map[string]any{"name": "a", "value": []any{"b"}}}}}, "clientToken": "q"}, "InvalidRequestException"},
		{"recipe wildcard component", "CreateImageRecipe", map[string]any{"name": "wc", "semanticVersion": "1.0.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": strings.TrimSuffix(component, "/1.0.0/1") + "/1.x.x"}}, "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline schedule", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "q", "schedule": map[string]any{"scheduleExpression": "cron(0 0 * * ? *)"}}, "InvalidRequestException"},
		{"pipeline workflows", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "q", "executionRole": "role"}, "InvalidRequestException"},
		{"pipeline scanning", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "q", "imageScanningConfiguration": map[string]any{"imageScanningEnabled": true}}, "InvalidRequestException"},
		{"pipeline logging", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "q", "loggingConfiguration": map[string]any{"imageLogGroupName": "g"}}, "InvalidRequestException"},
		{"pipeline container recipe", "CreateImagePipeline", map[string]any{"name": "sch", "containerRecipeArn": "arn:aws:imagebuilder:us-east-1:000000000000:container-recipe/c/1.0.0", "infrastructureConfigurationArn": infra, "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline without recipe", "CreateImagePipeline", map[string]any{"name": "sch", "infrastructureConfigurationArn": infra, "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline missing recipe", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe + "9", "infrastructureConfigurationArn": infra, "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline missing infrastructure", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra + "9", "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline missing distribution", "CreateImagePipeline", map[string]any{"name": "sch", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "distributionConfigurationArn": "arn:aws:imagebuilder:us-east-1:000000000000:distribution-configuration/none", "clientToken": "q"}, "InvalidRequestException"},
		{"image missing recipe", "CreateImage", map[string]any{"imageRecipeArn": "arn:aws:imagebuilder:us-east-1:000000000000:image-recipe/none/1.0.0", "infrastructureConfigurationArn": infra, "clientToken": "q"}, "InvalidRequestException"},
		{"image foreign recipe", "CreateImage", map[string]any{"imageRecipeArn": "arn:aws:imagebuilder:eu-west-1:000000000000:image-recipe/base/2.1.0", "infrastructureConfigurationArn": infra, "clientToken": "q"}, "InvalidRequestException"},
		{"image scanning", "CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "q", "workflows": []any{map[string]any{"workflowArn": "arn:aws:imagebuilder:us-east-1:000000000000:workflow/build/w/1.0.0/1"}}}, "InvalidRequestException"},
		{"list owner", "ListComponents", map[string]any{"owner": "Amazon"}, "InvalidRequestException"},
		{"list filters", "ListImages", map[string]any{"filters": []any{map[string]any{"name": "name", "values": []any{"a"}}}}, "InvalidRequestException"},
		{"list byName", "ListImageRecipes", map[string]any{"byName": true}, "InvalidRequestException"},
		{"get wildcard", "GetComponent", map[string]any{"componentBuildVersionArn": strings.TrimSuffix(component, "/1.0.0/1") + "/x.x.x"}, "InvalidRequestException"},
		{"get missing", "GetComponent", map[string]any{"componentBuildVersionArn": strings.Replace(component, "web", "nope", 1)}, "InvalidRequestException"},
		{"get image missing", "GetImage", map[string]any{"imageBuildVersionArn": "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/9"}, "InvalidRequestException"},
		{"cancel missing", "CancelImageCreation", map[string]any{"imageBuildVersionArn": "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/9", "clientToken": "q"}, "InvalidRequestException"},
		{"pipeline images missing", "ListImagePipelineImages", map[string]any{"imagePipelineArn": "arn:aws:imagebuilder:us-east-1:000000000000:image-pipeline/none"}, "ResourceNotFoundException"},
		{"start missing", "StartImagePipelineExecution", map[string]any{"imagePipelineArn": "arn:aws:imagebuilder:us-east-1:000000000000:image-pipeline/none", "clientToken": "q"}, "ResourceNotFoundException"},
		{"component in use", "DeleteComponent", map[string]any{"componentBuildVersionArn": component}, "ResourceDependencyException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := h.ib(c.op, c.in)
			if r.status < 400 || r.code() != c.code {
				t.Fatalf("want %s, got %d %s: %s", c.code, r.status, r.code(), r.raw)
			}
			if after := count(); after != before {
				t.Fatalf("a refused call changed state: %s -> %s", before, after)
			}
		})
	}
	// A pipeline blocks deleting what it uses; deleting the pipeline releases them.
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "pipe", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "pp"})
	expect(t, pl, 200, "")
	expect(t, h.ib("DeleteImageRecipe", map[string]any{"imageRecipeArn": recipe}), 400, "ResourceDependencyException")
	expect(t, h.ib("DeleteInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra}), 400, "ResourceDependencyException")
	expect(t, h.ib("DeleteImagePipeline", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"])}), 200, "")
	expect(t, h.ib("DeleteImageRecipe", map[string]any{"imageRecipeArn": recipe}), 200, "")
	expect(t, h.ib("DeleteComponent", map[string]any{"componentBuildVersionArn": component}), 200, "")
	expect(t, h.ib("DeleteInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra}), 200, "")
}

func TestImageBuilderRecipeComponentsAreUniqueOfOnePlatform(t *testing.T) {
	h := newHarness(t, imageBuilder)
	testOnly := strings.Replace(ibDoc, "name: build", "name: test", 1)
	test := h.ib("CreateComponent", map[string]any{"name": "check", "semanticVersion": "1.0.0", "platform": "Linux", "data": testOnly, "clientToken": "a"})
	expect(t, test, 200, "")
	if g := h.ib("GetComponent", map[string]any{"componentBuildVersionArn": str(test.body["componentBuildVersionArn"])}); g.body["component"].(map[string]any)["type"] != "TEST" {
		t.Fatal(g.raw)
	}
	win := h.ib("CreateComponent", map[string]any{"name": "win", "semanticVersion": "1.0.0", "platform": "Windows", "data": ibDoc, "clientToken": "b"})
	lin := h.ib("CreateComponent", map[string]any{"name": "lin", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "c"})
	recipe := func(name string, arns ...any) reply {
		var list []any
		for _, a := range arns {
			list = append(list, map[string]any{"componentArn": a})
		}
		return h.ib("CreateImageRecipe", map[string]any{"name": name, "semanticVersion": "1.0.0", "parentImage": "p", "components": list, "clientToken": name})
	}
	expect(t, recipe("only-test", test.body["componentBuildVersionArn"]), 200, "")
	expect(t, recipe("twice", lin.body["componentBuildVersionArn"], lin.body["componentBuildVersionArn"]), 400, "InvalidRequestException")
	expect(t, recipe("by-both", lin.body["componentBuildVersionArn"], strings.TrimSuffix(str(lin.body["componentBuildVersionArn"]), "/1")), 400, "InvalidRequestException")
	expect(t, recipe("mixed", win.body["componentBuildVersionArn"], lin.body["componentBuildVersionArn"]), 400, "InvalidRequestException")
	expect(t, recipe("both", lin.body["componentBuildVersionArn"], test.body["componentBuildVersionArn"]), 200, "")
	// Deleting a component that a recipe lists by version ARN is refused too.
	byVersion := h.ib("CreateImageRecipe", map[string]any{"name": "by-version", "semanticVersion": "1.0.0", "parentImage": "p", "clientToken": "v",
		"components": []any{map[string]any{"componentArn": strings.TrimSuffix(str(win.body["componentBuildVersionArn"]), "/1")}}})
	expect(t, byVersion, 200, "")
	expect(t, h.ib("DeleteComponent", map[string]any{"componentBuildVersionArn": str(win.body["componentBuildVersionArn"])}), 400, "ResourceDependencyException")
	// The API reference makes components optional: a recipe without any is
	// accepted and, having no component, has no platform.
	none := h.ib("CreateImageRecipe", map[string]any{"name": "none", "semanticVersion": "1.0.0", "parentImage": "p", "clientToken": "none"})
	expect(t, none, 200, "")
	got := h.ib("GetImageRecipe", map[string]any{"imageRecipeArn": str(none.body["imageRecipeArn"])})
	expect(t, got, 200, "")
	if r := got.body["imageRecipe"].(map[string]any); r["platform"] != nil || r["components"] != nil || r["name"] != "none" {
		t.Fatalf("recipe without components: %s", got.raw)
	}
	var many []any
	for i := 0; i < ibMaxComponents+1; i++ {
		many = append(many, lin.body["componentBuildVersionArn"])
	}
	expect(t, recipe("many", many...), 400, "InvalidRequestException")
}

func TestImageBuilderClientTokens(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	in := map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "same"}
	first := h.ib("CreateImage", in)
	expect(t, first, 200, "")
	again := h.ib("CreateImage", in)
	if again.raw != first.raw {
		t.Fatalf("replay differs: %s vs %s", again.raw, first.raw)
	}
	in["tags"] = map[string]any{"x": "y"}
	expect(t, h.ib("CreateImage", in), 400, "IdempotentParameterMismatchException")
	if l := h.ib("ListImageBuildVersions", map[string]any{"imageVersionArn": "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0"}); len(l.body["imageSummaryList"].([]any)) != 1 {
		t.Fatal("a replay must not create a second image:", l.raw)
	}
	// Tokens are per operation and Region.
	expect(t, h.ib("CreateComponent", map[string]any{"name": "cmp2", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "same"}), 200, "")
}

func TestImageBuilderRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	west := "ap-northeast-1"
	expect(t, h.ibIn(west, "GetComponent", map[string]any{"componentBuildVersionArn": component}), 400, "InvalidRequestException")
	expect(t, h.ibIn(west, "GetComponent", map[string]any{"componentBuildVersionArn": strings.Replace(component, "us-east-1", west, 1)}), 400, "InvalidRequestException")
	expect(t, h.ibIn(west, "CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "w"}), 400, "InvalidRequestException")
	if l := h.ibIn(west, "ListComponents", map[string]any{}); len(l.body["componentVersionList"].([]any)) != 0 {
		t.Fatal(l.raw)
	}
	// The same name and version can exist in both Regions.
	expect(t, h.ibIn(west, "CreateComponent", map[string]any{"name": "web", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "c1"}), 200, "")
	expect(t, h.ibIn(west, "TagResource", map[string]any{"resourceArn": component, "tags": map[string]any{"a": "b"}}), 404, "")
}

func TestImageBuilderAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "pipe", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "pp"})
	pipeline := str(pl.body["imagePipelineArn"])
	img := h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "i"})
	image := str(img.body["imageBuildVersionArn"])
	missing := "arn:aws:imagebuilder:us-east-1:000000000000:component/ghost/1.0.0/1"
	base := "arn:aws:imagebuilder:us-east-1:000000000000:"
	denied := []struct {
		action, resource, op string
		in                   map[string]any
		unchanged            string
	}{
		{"imagebuilder:GetComponent", component, "GetComponent", map[string]any{"componentBuildVersionArn": component}, ""},
		{"imagebuilder:GetComponent", missing, "GetComponent", map[string]any{"componentBuildVersionArn": missing}, ""},
		{"imagebuilder:CreateComponent", base + "component/nam/1.0.0/1", "CreateComponent", map[string]any{"name": "nam", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "d"}, "component"},
		{"imagebuilder:ListComponents", "*", "ListComponents", map[string]any{}, ""},
		{"imagebuilder:ListComponentBuildVersions", strings.TrimSuffix(component, "1") + "*", "ListComponentBuildVersions", map[string]any{"componentVersionArn": strings.TrimSuffix(component, "/1")}, ""},
		{"imagebuilder:DeleteComponent", component, "DeleteComponent", map[string]any{"componentBuildVersionArn": component}, "component"},
		{"imagebuilder:CreateImageRecipe", base + "image-recipe/rec/1.0.0", "CreateImageRecipe", map[string]any{"name": "rec", "semanticVersion": "1.0.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": component}}, "clientToken": "d"}, "imageRecipe"},
		{"imagebuilder:CreateImagePipeline", base + "image-pipeline/pipe2", "CreateImagePipeline", map[string]any{"name": "pipe2", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "d"}, "imagePipeline"},
		{"imagebuilder:GetImagePipeline", pipeline, "GetImagePipeline", map[string]any{"imagePipelineArn": pipeline}, ""},
		{"imagebuilder:StartImagePipelineExecution", pipeline, "StartImagePipelineExecution", map[string]any{"imagePipelineArn": pipeline, "clientToken": "d"}, "image"},
		{"imagebuilder:UpdateImagePipeline", pipeline, "UpdateImagePipeline", map[string]any{"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "d", "status": "DISABLED"}, "imagePipeline"},
		{"imagebuilder:UpdateImagePipeline", base + "image-pipeline/ghost", "UpdateImagePipeline", map[string]any{"imagePipelineArn": base + "image-pipeline/ghost", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "d"}, ""},
		{"imagebuilder:UpdateInfrastructureConfiguration", infra, "UpdateInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra, "instanceProfileName": "other", "clientToken": "d"}, "infrastructureConfiguration"},
		{"imagebuilder:ListImagePipelineImages", pipeline, "ListImagePipelineImages", map[string]any{"imagePipelineArn": pipeline}, ""},
		{"imagebuilder:CreateImage", base + "image/base/2.1.0/2", "CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "d"}, "image"},
		{"imagebuilder:GetImage", image, "GetImage", map[string]any{"imageBuildVersionArn": image}, ""},
		{"imagebuilder:CancelImageCreation", image, "CancelImageCreation", map[string]any{"imageBuildVersionArn": image, "clientToken": "d"}, "image"},
		{"imagebuilder:DeleteImage", image, "DeleteImage", map[string]any{"imageBuildVersionArn": image}, "image"},
		{"imagebuilder:ListImageBuildVersions", strings.TrimSuffix(image, "1") + "*", "ListImageBuildVersions", map[string]any{"imageVersionArn": strings.TrimSuffix(image, "/1")}, ""},
		{"imagebuilder:ListImages", "*", "ListImages", map[string]any{}, ""},
	}
	rows := func() string {
		var out strings.Builder
		r, err := h.db.Query("SELECT kind,id,generation FROM aws_catalog_resources ORDER BY seq")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		for r.Next() {
			var k, id string
			var g int
			_ = r.Scan(&k, &id, &g)
			fmt.Fprintln(&out, k, id, g)
		}
		return out.String()
	}
	before := rows()
	for _, c := range denied {
		t.Run(c.op+" "+c.resource, func(t *testing.T) {
			key := c.action + " " + c.resource
			h.policy.deny[key] = true
			defer delete(h.policy.deny, key)
			r := h.ib(c.op, c.in)
			if r.status != 403 && r.status != 400 || !strings.Contains(r.raw, "IAM evaluation") {
				t.Fatalf("want an IAM denial, got %d %s", r.status, r.raw)
			}
			if rows() != before {
				t.Fatal("a denied call changed state")
			}
			// The denial names the checked resource exactly once for the operation.
			last := h.policy.calls[len(h.policy.calls)-1]
			if !strings.HasSuffix(last, " "+c.action+" "+c.resource) {
				t.Fatalf("authorized %q, want %s %s", last, c.action, c.resource)
			}
		})
	}
}

func TestImageBuilderImplicitDenyAndExactActions(t *testing.T) {
	h := newHarness(t, imageBuilder)
	var calls []string
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		calls = append(calls, action+" "+resource)
		if strings.HasPrefix(action, "imagebuilder:Tag") {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	component, recipe, infra := ibFixture(t, h)
	// Creating with tags checks only the create action: no extra TagResource check.
	calls = nil
	expect(t, h.ib("CreateComponent", map[string]any{"name": "tagged", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "t", "tags": map[string]any{"a": "b"}}), 200, "")
	if len(calls) != 1 || calls[0] != "imagebuilder:CreateComponent arn:aws:imagebuilder:us-east-1:000000000000:component/tagged/1.0.0/1" {
		t.Fatal(calls)
	}
	calls = nil
	expect(t, h.ib("CreateImagePipeline", map[string]any{"name": "pipe", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "pp"}), 200, "")
	pipeline := "arn:aws:imagebuilder:us-east-1:000000000000:image-pipeline/pipe"
	calls = nil
	expect(t, h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": pipeline, "clientToken": "s"}), 200, "")
	if len(calls) != 1 || calls[0] != "imagebuilder:StartImagePipelineExecution "+pipeline {
		t.Fatalf("StartImagePipelineExecution must check only its own action: %v", calls)
	}
	expect(t, h.ib("TagResource", map[string]any{"resourceArn": component, "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
}

func TestImageBuilderPagination(t *testing.T) {
	h := newHarness(t, imageBuilder)
	for i := 0; i < 3; i++ {
		expect(t, h.ib("CreateComponent", map[string]any{"name": "cmp", "semanticVersion": fmt.Sprintf("1.0.%d", i), "platform": "Linux", "data": ibDoc, "clientToken": fmt.Sprint("t", i)}), 200, "")
	}
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		in := map[string]any{"maxResults": 1}
		if token != "" {
			in["nextToken"] = token
		}
		r := h.ib("ListComponents", in)
		expect(t, r, 200, "")
		items := r.body["componentVersionList"].([]any)
		if len(items) != 1 {
			t.Fatal(r.raw)
		}
		seen = append(seen, str(items[0].(map[string]any)["version"]))
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
		if pages > 5 {
			t.Fatal("unbounded paging")
		}
	}
	if strings.Join(seen, ",") != "1.0.0,1.0.1,1.0.2" {
		t.Fatal(seen)
	}
	r := h.ib("ListComponents", map[string]any{"maxResults": 1})
	tok := str(r.body["nextToken"])
	expect(t, h.ib("ListComponents", map[string]any{"nextToken": "bogus"}), 400, "InvalidPaginationTokenException")
	// A token of another operation or request scope is refused.
	expect(t, h.ib("ListImages", map[string]any{"nextToken": tok}), 400, "InvalidPaginationTokenException")
	expect(t, h.ibIn("ap-northeast-1", "ListComponents", map[string]any{"nextToken": tok}), 400, "InvalidPaginationTokenException")
	expect(t, h.ib("ListComponents", map[string]any{"maxResults": 26}), 400, "")
	// Without maxResults the page holds up to ibPage items and never truncates silently.
	if r := h.ib("ListComponents", map[string]any{}); r.body["nextToken"] != nil || len(r.body["componentVersionList"].([]any)) != 3 {
		t.Fatal(r.raw)
	}
}

func TestImageBuilderLimits(t *testing.T) {
	h := newHarness(t, imageBuilder)
	for i := 0; i < 100; i++ {
		r := h.ib("CreateComponent", map[string]any{"name": "cmp", "semanticVersion": fmt.Sprintf("1.0.%d", i), "platform": "Linux", "data": ibDoc, "clientToken": fmt.Sprint("t", i)})
		expect(t, r, 200, "")
	}
	expect(t, h.ib("CreateComponent", map[string]any{"name": "cmp", "semanticVersion": "2.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "over"}), 402, "ServiceQuotaExceededException")
	// The limit is per Region.
	expect(t, h.ibIn("ap-northeast-1", "CreateComponent", map[string]any{"name": "cmp", "semanticVersion": "2.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "over"}), 200, "")
	big := strings.Repeat("# padding\n", 1700) + ibDoc
	expect(t, h.ib("CreateComponent", map[string]any{"name": "big", "semanticVersion": "1.0.0", "platform": "Linux", "data": big, "clientToken": "big"}), 400, "")
}

func TestImageBuilderImageLimit(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	for i := 0; i < 200; i++ {
		expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": fmt.Sprint("t", i)}), 200, "")
	}
	expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "over"}), 402, "ServiceQuotaExceededException")
}

func TestImageBuilderUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, imageBuilder)
	for _, op := range []string{"CreateWorkflow", "CreateContainerRecipe", "ImportComponent", "RetryImage", "GetImagePolicy", "PutComponentPolicy", "ListImageScanFindings", "DistributeImage"} {
		if r := h.ib(op, map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s: %d %s", op, r.status, r.raw)
		}
	}
}

// Rows written by the release before Image Builder builds kept only
// distribution configurations and lifecycle policies. They must still load and
// stay usable now that pipelines and images can refer to them.
func TestImageBuilderRowsFromThePreviousRelease(t *testing.T) {
	h := newHarness(t, imageBuilder)
	legacy := map[string]any{"name": "old", "distributions": []any{map[string]any{"region": "us-east-1"}}, "clientToken": "d"}
	d := h.ib("CreateDistributionConfiguration", legacy)
	expect(t, d, 200, "")
	arn := str(d.body["distributionConfigurationArn"])
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		VALUES('imagebuilder','us-east-1','lifecyclePolicy','','older','older','arn:aws:imagebuilder:us-east-1:000000000000:lifecycle-policy/older','{"name":"older","status":"ENABLED","dateCreated":"2026-01-01T00:00:00Z","lifecyclePolicyArn":"arn:aws:imagebuilder:us-east-1:000000000000:lifecycle-policy/older"}','{}',900,1)`); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	expect(t, h.ib("GetDistributionConfiguration", map[string]any{"distributionConfigurationArn": arn}), 200, "")
	expect(t, h.ib("GetLifecyclePolicy", map[string]any{"lifecyclePolicyArn": "arn:aws:imagebuilder:us-east-1:000000000000:lifecycle-policy/older"}), 200, "")
	_, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "pipe", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "distributionConfigurationArn": arn, "clientToken": "pp"})
	expect(t, pl, 200, "")
	expect(t, h.ib("DeleteDistributionConfiguration", map[string]any{"distributionConfigurationArn": arn}), 400, "ResourceDependencyException")
	st := h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"]), "clientToken": "s"})
	expect(t, st, 200, "")
	g := h.ib("GetImage", map[string]any{"imageBuildVersionArn": str(st.body["imageBuildVersionArn"])})
	if g.body["image"].(map[string]any)["distributionConfiguration"].(map[string]any)["name"] != "old" {
		t.Fatal(g.raw)
	}
	expect(t, h.ib("DeleteImagePipeline", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"])}), 200, "")
	expect(t, h.ib("DeleteDistributionConfiguration", map[string]any{"distributionConfigurationArn": arn}), 200, "")
	// An image keeps its embedded snapshot after the configuration is gone.
	if g := h.ib("GetImage", map[string]any{"imageBuildVersionArn": str(st.body["imageBuildVersionArn"])}); g.status != 200 {
		t.Fatal(g.raw)
	}
}

func TestImageBuilderDamagedRowsAreReportedNotServed(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, _, _ := ibFixture(t, h)
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document='{\"dateCreated\": 5}' WHERE kind='component'"); err != nil {
		t.Fatal(err)
	}
	r := h.ib("GetComponent", map[string]any{"componentBuildVersionArn": component})
	if r.status == 500 {
		t.Fatal(r.raw)
	}
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document='not json' WHERE kind='component'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.ib("GetComponent", map[string]any{"componentBuildVersionArn": component}), 500, "")
	// A stored creation time that cannot be read marks the image FAILED instead of failing the request.
	_, recipe, infra := ibFixture2(t, h)
	img := h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "i"})
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_set(document,'$.dateCreated','yesterday') WHERE kind='image'"); err != nil {
		t.Fatal(err)
	}
	if got := ibStatus(t, h, str(img.body["imageBuildVersionArn"])); got != "FAILED" {
		t.Fatal(got)
	}
}

// ibFixture2 builds a second fixture after the first component was damaged.
func ibFixture2(t *testing.T, h *harness) (component, recipe, infra string) {
	t.Helper()
	if _, err := h.db.Exec("DELETE FROM aws_catalog_idempotency"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE kind='component'"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE kind IN ('imageRecipe','infrastructureConfiguration')"); err != nil {
		t.Fatal(err)
	}
	return ibFixture(t, h)
}

func TestImageBuilderWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for name, call := range map[string]func(h *harness) reply{
		"component": func(h *harness) reply {
			return h.ib("CreateComponent", map[string]any{"name": "nam", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "f"})
		},
		"image": func(h *harness) reply {
			return h.ib("CreateImage", map[string]any{"imageRecipeArn": "arn:aws:imagebuilder:us-east-1:000000000000:image-recipe/base/2.1.0", "infrastructureConfigurationArn": "arn:aws:imagebuilder:us-east-1:000000000000:infrastructure-configuration/infra", "clientToken": "f"})
		},
		"cancel": func(h *harness) reply {
			return h.ib("CancelImageCreation", map[string]any{"imageBuildVersionArn": "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/1", "clientToken": "f"})
		},
		"delete": func(h *harness) reply {
			h.now = h.now.Add(time.Hour)
			return h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{imageBuilder})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				_, recipe, infra := ibFixture(t, h)
				expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "first"}), 200, "")
				return func(context.Context) error {
					r := call(h)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s", r.raw)
				}
			})
		})
	}
}

func TestImageBuilderDisabledPipelineAndSchemaVersionForms(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "off", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p", "status": "DISABLED"})
	expect(t, pl, 200, "")
	expect(t, h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"]), "clientToken": "s"}), 200, "")
	for i, form := range []string{`"1.0"`, `"1"`, "1", "1.0"} {
		doc := strings.Replace(ibDoc, "schemaVersion: 1.0", "schemaVersion: "+form, 1)
		expect(t, h.ib("CreateComponent", map[string]any{"name": fmt.Sprint("form", i), "semanticVersion": "1.0.0", "platform": "Linux", "data": doc, "clientToken": fmt.Sprint("f", i)}), 200, "")
	}
	for i, form := range []string{"2", "1.5", "[1]"} {
		doc := strings.Replace(ibDoc, "schemaVersion: 1.0", "schemaVersion: "+form, 1)
		expect(t, h.ib("CreateComponent", map[string]any{"name": fmt.Sprint("bad", i), "semanticVersion": "1.0.0", "platform": "Linux", "data": doc, "clientToken": fmt.Sprint("b", i)}), 400, "InvalidRequestException")
	}
}

func TestImageBuilderListsWithoutAnArnCoverTheAccount(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "i"}), 200, "")
	c := h.ib("ListComponentBuildVersions", map[string]any{})
	expect(t, c, 200, "")
	if l := c.body["componentSummaryList"].([]any); len(l) != 1 || l[0].(map[string]any)["arn"] != component {
		t.Fatal(c.raw)
	}
	i := h.ib("ListImageBuildVersions", map[string]any{})
	expect(t, i, 200, "")
	if len(i.body["imageSummaryList"].([]any)) != 1 {
		t.Fatal(i.raw)
	}
	if l := h.ibIn("ap-northeast-1", "ListImageBuildVersions", map[string]any{}); len(l.body["imageSummaryList"].([]any)) != 0 {
		t.Fatal(l.raw)
	}
	// A token from the scoped list does not continue the list without an ARN, nor the reverse.
	expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "j"}), 200, "")
	version := strings.Replace(recipe, ":image-recipe/", ":image/", 1)
	scoped := h.ib("ListImageBuildVersions", map[string]any{"imageVersionArn": version, "maxResults": 1})
	expect(t, scoped, 200, "")
	unscoped := h.ib("ListImageBuildVersions", map[string]any{"maxResults": 1})
	expect(t, unscoped, 200, "")
	if str(scoped.body["nextToken"]) == "" || str(unscoped.body["nextToken"]) == "" {
		t.Fatalf("two builds on pages of one: %s %s", scoped.raw, unscoped.raw)
	}
	expect(t, h.ib("ListImageBuildVersions", map[string]any{"nextToken": scoped.body["nextToken"]}), 400, "InvalidPaginationTokenException")
	expect(t, h.ib("ListImageBuildVersions", map[string]any{"imageVersionArn": version, "nextToken": unscoped.body["nextToken"]}), 400, "InvalidPaginationTokenException")
	expect(t, h.ib("ListImageBuildVersions", map[string]any{"imageVersionArn": version, "nextToken": scoped.body["nextToken"]}), 200, "")
	// The omitted ARN is authorized on every build of the account.
	base := "arn:aws:imagebuilder:us-east-1:000000000000:"
	h.policy.deny["imagebuilder:ListComponentBuildVersions "+base+"component/*/*/*"] = true
	expect(t, h.ib("ListComponentBuildVersions", map[string]any{}), 403, "")
	h.policy.deny["imagebuilder:ListImageBuildVersions "+base+"image/*/*/*"] = true
	expect(t, h.ib("ListImageBuildVersions", map[string]any{}), 403, "")
}

func TestImageBuilderUnscopedListsAreAuthorizedOnWildcard(t *testing.T) {
	h := newHarness(t, imageBuilder)
	for _, op := range []string{"ListImageRecipes", "ListInfrastructureConfigurations", "ListImagePipelines", "ListComponents", "ListImages"} {
		h.policy.calls = nil
		expect(t, h.ib(op, map[string]any{}), 200, "")
		if len(h.policy.calls) != 1 || !strings.HasSuffix(h.policy.calls[0], " imagebuilder:"+op+" *") {
			t.Fatalf("%s authorized %v, want the * resource", op, h.policy.calls)
		}
	}
}

// TestImageBuilderListsWithoutAResourceTypeNeedTheWildcardResource pins that
// ListDistributionConfigurations and ListLifecyclePolicies, for which the
// service authorization reference names no resource type, are authorized on
// "*": a policy that allows the action only on the resource type's ARNs is
// refused, and one that allows it on "*" succeeds.
func TestImageBuilderListsWithoutAResourceTypeNeedTheWildcardResource(t *testing.T) {
	h := newHarness(t, imageBuilder)
	for op, kind := range map[string]string{"ListDistributionConfigurations": "distribution-configuration", "ListLifecyclePolicies": "lifecycle-policy"} {
		for _, resource := range []string{"arn:aws:imagebuilder:us-east-1:000000000000:" + kind + "/*", "arn:aws:imagebuilder:*:*:" + kind + "/*", "*"} {
			document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "imagebuilder:" + op, "Resource": resource}}})
			policy, err := core.ParsePolicy(document)
			if err != nil {
				t.Fatal(err)
			}
			h.engine.cfg.Authorize = func(_ context.Context, _, action, target string) (string, error) {
				return core.Evaluate(policy, action, target), nil
			}
			if resource == "*" {
				expect(t, h.ib(op, map[string]any{}), 200, "")
			} else {
				expect(t, h.ib(op, map[string]any{}), 403, "AccessDeniedException")
			}
		}
	}
}

func TestImageBuilderTokenRetriesReturnTheFirstAnswer(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	cases := map[string]map[string]any{
		"CreateComponent":                   {"name": "again", "semanticVersion": "1.0.0", "platform": "Linux", "data": ibDoc, "clientToken": "same"},
		"CreateImageRecipe":                 {"name": "again", "semanticVersion": "1.0.0", "parentImage": "p", "components": []any{map[string]any{"componentArn": component}}, "clientToken": "same"},
		"CreateImagePipeline":               {"name": "again", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "same"},
		"UpdateInfrastructureConfiguration": {"infrastructureConfigurationArn": infra, "instanceProfileName": "profile", "clientToken": "same"},
	}
	for op, in := range cases {
		first := h.ib(op, in)
		expect(t, first, 200, "")
		if again := h.ib(op, in); again.raw != first.raw {
			t.Fatalf("%s: a retry with the same token must return the first answer: %s vs %s", op, again.raw, first.raw)
		}
		changed := map[string]any{}
		for k, v := range in {
			changed[k] = v
		}
		changed["description"] = "other"
		expect(t, h.ib(op, changed), 400, "IdempotentParameterMismatchException")
	}
	if l := h.ib("ListImageRecipes", map[string]any{}); len(l.body["imageRecipeSummaryList"].([]any)) != 2 {
		t.Fatal(l.raw)
	}
}

func TestImageBuilderStartRefusesAPipelineReplacedDuringTheRequest(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "swap", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p"})
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "imagebuilder:StartImagePipelineExecution" {
			// Another request changes the pipeline after it was read and authorized.
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET generation=generation+1 WHERE kind='imagePipeline'"); err != nil {
				return "", err
			}
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"]), "clientToken": "s"}), 400, "ResourceInUseException")
	if l := h.ib("ListImages", map[string]any{}); len(l.body["imageVersionList"].([]any)) != 0 {
		t.Fatal("the stale start created an image:", l.raw)
	}
}

// A pipeline deleted and re-created under the same name between the read and
// the build transaction is a new row (new Seq, generation 1 again): the start
// is refused instead of building the old recipe under the new pipeline.
func TestImageBuilderStartRefusesAPipelineDeletedAndRecreatedDuringTheRequest(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	other := h.ib("CreateImageRecipe", map[string]any{"name": "other", "semanticVersion": "1.0.0", "parentImage": "p",
		"components": []any{map[string]any{"componentArn": component}}, "clientToken": "o"})
	expect(t, other, 200, "")
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "again", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p"})
	expect(t, pl, 200, "")
	var generation int64
	if err := h.db.QueryRow("SELECT generation FROM aws_catalog_resources WHERE kind='imagePipeline'").Scan(&generation); err != nil || generation != 1 {
		t.Fatalf("a new pipeline has generation 1: %d %v", generation, err)
	}
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "imagebuilder:StartImagePipelineExecution" {
			// Another request deletes the pipeline and creates one of the same
			// name for another recipe after this one was read and authorized.
			if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET seq=(SELECT MAX(seq)+1 FROM aws_catalog_resources),
 document=json_set(document,'$.imageRecipeArn',?) WHERE kind='imagePipeline'`, str(other.body["imageRecipeArn"])); err != nil {
				return "", err
			}
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": str(pl.body["imagePipelineArn"]), "clientToken": "s"}), 400, "ResourceInUseException")
	if l := h.ib("ListImages", map[string]any{}); len(l.body["imageVersionList"].([]any)) != 0 {
		t.Fatal("the start built from the replaced pipeline:", l.raw)
	}
}

// Build numbers are never reused: deleting the newest image of a recipe
// version does not give its number, and so its ARN, to the next build.
func TestImageBuilderDeletedBuildNumbersAreNotReused(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	base := "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/"
	create := func(token string) string {
		t.Helper()
		r := h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": token})
		expect(t, r, 200, "")
		return str(r.body["imageBuildVersionArn"])
	}
	if got := create("a"); got != base+"1" {
		t.Fatal(got)
	}
	h.now = h.now.Add(time.Hour)
	expect(t, h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": base + "1"}), 200, "")
	if got := create("b"); got != base+"2" {
		t.Fatalf("after deleting build 1 the next build is %s, want %s2", got, base)
	}
	// The mark is stored, so it survives a restart.
	engine, err := New(h.db, h.engine.cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.now = h.now.Add(time.Hour)
	expect(t, h.ib("DeleteImage", map[string]any{"imageBuildVersionArn": base + "2"}), 200, "")
	if got := create("c"); got != base+"3" {
		t.Fatalf("after a restart the next build is %s, want %s3", got, base)
	}
}

// A retry with a client token that already answered is authorized on the
// image the first request created, the one it returns, not on the next build.
func TestImageBuilderCreateImageRetryIsAuthorizedOnTheFirstImage(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	first := "arn:aws:imagebuilder:us-east-1:000000000000:image/base/2.1.0/1"
	document, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "imagebuilder:CreateImage", "Resource": first}}})
	policy, err := core.ParsePolicy(document)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, target string) (string, error) {
		return core.Evaluate(policy, action, target), nil
	}
	in := map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "once"}
	r := h.ib("CreateImage", in)
	expect(t, r, 200, "")
	if str(r.body["imageBuildVersionArn"]) != first {
		t.Fatal(r.raw)
	}
	again := h.ib("CreateImage", in)
	expect(t, again, 200, "")
	if again.raw != r.raw {
		t.Fatalf("the retry answered %s, want %s", again.raw, r.raw)
	}
	in["clientToken"] = "other"
	expect(t, h.ib("CreateImage", in), 403, "AccessDeniedException")
	var images int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='imagebuilder' AND kind='image'").Scan(&images); err != nil || images != 1 {
		t.Fatalf("%d images %v", images, err)
	}
}

// If the client token answers another image in the write transaction than the
// one authorized before it, the request is refused and writes nothing.
func TestImageBuilderCreateImageRefusesATokenStoredDuringAuthorization(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	in := map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "race"}
	authorize := h.engine.cfg.Authorize
	var during func()
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, target string) (string, error) {
		if hook := during; action == "imagebuilder:CreateImage" && hook != nil {
			during = nil
			hook()
		}
		return authorize(ctx, principal, action, target)
	}
	// While build 1 is authorized, other requests take build 1 and then store
	// this token with build 2.
	during = func() {
		expect(t, h.ib("CreateImage", map[string]any{"imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "other"}), 200, "")
		expect(t, h.ib("CreateImage", in), 200, "")
	}
	expect(t, h.ib("CreateImage", in), 400, "ResourceInUseException")
	var images int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='imagebuilder' AND kind='image'").Scan(&images); err != nil || images != 2 {
		t.Fatalf("%d images %v", images, err)
	}
	// The retry is authorized on build 2 and returns it.
	r := h.ib("CreateImage", in)
	expect(t, r, 200, "")
	if !strings.HasSuffix(str(r.body["imageBuildVersionArn"]), "/2.1.0/2") {
		t.Fatal(r.raw)
	}
}

// The Update operations replace the stored configuration, keep what names the
// resource, check the resources they refer to, refuse what Create refuses and
// change nothing when they fail.
func TestImageBuilderUpdatesReplaceTheConfiguration(t *testing.T) {
	h := newHarness(t, imageBuilder)
	component, recipe, infra := ibFixture(t, h)
	r2 := h.ib("CreateImageRecipe", map[string]any{"name": "base", "semanticVersion": "3.0.0", "parentImage": "p",
		"components": []any{map[string]any{"componentArn": component}}, "clientToken": "r2"})
	expect(t, r2, 200, "")
	recipe2 := str(r2.body["imageRecipeArn"])
	i2 := h.ib("CreateInfrastructureConfiguration", map[string]any{"name": "infra2", "instanceProfileName": "profile", "clientToken": "i2"})
	expect(t, i2, 200, "")
	infra2 := str(i2.body["infrastructureConfigurationArn"])
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "pipe", "description": "first", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra,
		"clientToken": "p", "tags": map[string]any{"team": "red"}})
	expect(t, pl, 200, "")
	pipeline := str(pl.body["imagePipelineArn"])
	started := h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": pipeline, "clientToken": "s1"})
	expect(t, started, 200, "")
	getPipeline := func() map[string]any {
		g := h.ib("GetImagePipeline", map[string]any{"imagePipelineArn": pipeline})
		expect(t, g, 200, "")
		return g.body["imagePipeline"].(map[string]any)
	}
	before := getPipeline()

	update := map[string]any{"imagePipelineArn": pipeline, "imageRecipeArn": recipe2, "infrastructureConfigurationArn": infra2, "status": "DISABLED", "clientToken": "u1"}
	first := h.ib("UpdateImagePipeline", update)
	expect(t, first, 200, "")
	if str(first.body["imagePipelineArn"]) != pipeline || str(first.body["clientToken"]) != "u1" {
		t.Fatal(first.raw)
	}
	after := getPipeline()
	if after["imageRecipeArn"] != recipe2 || after["infrastructureConfigurationArn"] != infra2 || after["status"] != "DISABLED" {
		t.Fatalf("the update was not stored: %v", after)
	}
	if _, ok := after["description"]; ok {
		t.Fatalf("a description left out of the update must be removed: %v", after)
	}
	if after["name"] != before["name"] || after["arn"] != before["arn"] || after["dateCreated"] != before["dateCreated"] || after["dateUpdated"] == nil {
		t.Fatalf("name, ARN and creation time must stay and dateUpdated be set: %v -> %v", before, after)
	}
	if tags := after["tags"].(map[string]any); tags["team"] != "red" {
		t.Fatalf("tags must stay: %v", after)
	}
	// A retry returns the pre-update image; a fresh manual start uses the
	// updated configuration even when automatic executions are disabled.
	replay := h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": pipeline, "clientToken": "s1"})
	expect(t, replay, 200, "")
	if replay.body["imageBuildVersionArn"] != started.body["imageBuildVersionArn"] {
		t.Fatalf("start retry must return the original image: %s vs %s", replay.raw, started.raw)
	}
	next := h.ib("StartImagePipelineExecution", map[string]any{"imagePipelineArn": pipeline, "clientToken": "s2"})
	expect(t, next, 200, "")
	if next.body["imageBuildVersionArn"] == started.body["imageBuildVersionArn"] {
		t.Fatalf("a new manual start must allocate a different build: %s", next.raw)
	}
	newImage := h.ib("GetImage", map[string]any{"imageBuildVersionArn": str(next.body["imageBuildVersionArn"])})
	expect(t, newImage, 200, "")
	if got := newImage.body["image"].(map[string]any)["imageRecipe"].(map[string]any)["arn"]; got != recipe2 {
		t.Fatalf("manual start after update must use the replacement recipe, got %v", got)
	}
	img := h.ib("GetImage", map[string]any{"imageBuildVersionArn": str(started.body["imageBuildVersionArn"])})
	expect(t, img, 200, "")
	if got := img.body["image"].(map[string]any)["imageRecipe"].(map[string]any)["arn"]; got != recipe {
		t.Fatalf("an image built before the update must keep its recipe, got %v", got)
	}

	// A retry with the same token answers the first result and writes nothing;
	// different parameters with that token are refused.
	// Move beyond the original timestamp so a repeated write is observable.
	h.now = h.now.Add(time.Second)
	if again := h.ib("UpdateImagePipeline", update); again.raw != first.raw {
		t.Fatalf("retry: %s vs %s", again.raw, first.raw)
	}
	if again := getPipeline(); again["dateUpdated"] != after["dateUpdated"] {
		t.Fatal("a retry wrote the pipeline again")
	}
	changed := map[string]any{}
	for k, v := range update {
		changed[k] = v
	}
	changed["status"] = "ENABLED"
	expect(t, h.ib("UpdateImagePipeline", changed), 400, "IdempotentParameterMismatchException")

	// Refusals and missing references change nothing.
	base := "arn:aws:imagebuilder:us-east-1:000000000000:"
	for name, in := range map[string]map[string]any{
		"missing pipeline":       {"imagePipelineArn": base + "image-pipeline/ghost", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "x1"},
		"missing recipe":         {"imagePipelineArn": pipeline, "imageRecipeArn": recipe + "9", "infrastructureConfigurationArn": infra, "clientToken": "x2"},
		"missing infrastructure": {"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra + "9", "clientToken": "x3"},
		"missing distribution":   {"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "distributionConfigurationArn": base + "distribution-configuration/none", "clientToken": "x4"},
		"schedule":               {"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "x5", "schedule": map[string]any{"scheduleExpression": "cron(0 0 * * ? *)"}},
		"workflows":              {"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "x6", "executionRole": "role"},
		"container recipe":       {"imagePipelineArn": pipeline, "containerRecipeArn": base + "container-recipe/c/1.0.0", "infrastructureConfigurationArn": infra, "clientToken": "x7"},
		"no recipe":              {"imagePipelineArn": pipeline, "infrastructureConfigurationArn": infra, "clientToken": "x8"},
	} {
		r := h.ib("UpdateImagePipeline", in)
		if r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: want 400 InvalidRequestException, got %d %s", name, r.status, r.raw)
		}
		if now := getPipeline(); now["dateUpdated"] != after["dateUpdated"] || now["imageRecipeArn"] != recipe2 {
			t.Fatalf("%s changed the pipeline: %v", name, now)
		}
	}

	// The pipeline no longer refers to the first configuration, only to the second.
	expect(t, h.ib("DeleteInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra2}), 400, "ResourceDependencyException")
	getInfra := func(arn string) map[string]any {
		g := h.ib("GetInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": arn})
		expect(t, g, 200, "")
		return g.body["infrastructureConfiguration"].(map[string]any)
	}
	expect(t, h.ib("UpdateInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra, "instanceProfileName": "builder",
		"description": "d", "instanceTypes": []any{"m5.large"}, "clientToken": "c1"}), 200, "")
	got := getInfra(infra)
	if got["instanceProfileName"] != "builder" || got["description"] != "d" || got["name"] != "infra" || got["dateUpdated"] == nil {
		t.Fatalf("infrastructure update not stored: %v", got)
	}
	expect(t, h.ib("UpdateInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra, "instanceProfileName": "builder", "clientToken": "c2"}), 200, "")
	if got := getInfra(infra); got["description"] != nil || got["instanceTypes"] != nil {
		t.Fatalf("members left out of the update must be removed: %v", got)
	}
	r := h.ib("UpdateInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": base + "infrastructure-configuration/ghost", "instanceProfileName": "p", "clientToken": "c3"})
	if r.status != 400 || r.code() != "InvalidRequestException" {
		t.Fatalf("missing configuration: %d %s", r.status, r.raw)
	}
	expect(t, h.ib("DeleteInfrastructureConfiguration", map[string]any{"infrastructureConfigurationArn": infra}), 200, "")
}

// An update whose pipeline another request changes between the read and the
// write is refused and stores nothing.
func TestImageBuilderUpdateRefusesAPipelineChangedDuringTheRequest(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "swap", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p"})
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "imagebuilder:UpdateImagePipeline" {
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET generation=generation+1 WHERE kind='imagePipeline'"); err != nil {
				return "", err
			}
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{imageBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	arn := str(pl.body["imagePipelineArn"])
	expect(t, h.ib("UpdateImagePipeline", map[string]any{"imagePipelineArn": arn, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "status": "DISABLED", "clientToken": "u"}), 400, "ResourceInUseException")
	g := h.ib("GetImagePipeline", map[string]any{"imagePipelineArn": arn})
	if p := g.body["imagePipeline"].(map[string]any); p["status"] != "ENABLED" || p["dateUpdated"] != nil {
		t.Fatal("the stale update was stored:", g.raw)
	}
}

// A configuration update requires permission on the exact resources it
// references, even when the write would otherwise be a replay.
func TestImageBuilderUpdateRequiresReferencePermissions(t *testing.T) {
	h := newHarness(t, imageBuilder)
	_, recipe, infra := ibFixture(t, h)
	pl := h.ib("CreateImagePipeline", map[string]any{"name": "checked", "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "clientToken": "p"})
	expect(t, pl, 200, "")
	d := h.ib("CreateDistributionConfiguration", map[string]any{"name": "distcfg", "distributions": []any{map[string]any{"region": "us-east-1"}}, "clientToken": "d"})
	expect(t, d, 200, "")
	pipeline, distribution := str(pl.body["imagePipelineArn"]), str(d.body["distributionConfigurationArn"])
	update := map[string]any{"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "distributionConfigurationArn": distribution, "status": "DISABLED", "clientToken": "u"}
	read := func() string {
		res := h.ib("GetImagePipeline", map[string]any{"imagePipelineArn": pipeline})
		expect(t, res, 200, "")
		return res.raw
	}
	deny := func(key string, in map[string]any) {
		t.Helper()
		h.policy.deny[key] = true
		defer delete(h.policy.deny, key)
		res := h.ib("UpdateImagePipeline", in)
		if !strings.Contains(res.raw, "IAM evaluation") || (res.status != 400 && res.status != 403) {
			t.Fatalf("%s: want IAM denial, got %d %s", key, res.status, res.raw)
		}
	}
	before := read()
	for _, key := range []string{
		"imagebuilder:GetImageRecipe " + recipe,
		"imagebuilder:GetInfrastructureConfiguration " + infra,
		"imagebuilder:GetDistributionConfiguration " + distribution,
	} {
		deny(key, update)
		if got := read(); got != before {
			t.Fatal("denied update changed the pipeline:", got)
		}
	}
	missing := "arn:aws:imagebuilder:us-east-1:000000000000:distribution-configuration/missing"
	noAccess := map[string]any{"imagePipelineArn": pipeline, "imageRecipeArn": recipe, "infrastructureConfigurationArn": infra, "distributionConfigurationArn": missing, "clientToken": "u"}
	deny("imagebuilder:GetDistributionConfiguration "+missing, noAccess)
	expect(t, h.ib("UpdateImagePipeline", update), 200, "")
	after := read()
	if after == before || !strings.Contains(after, distribution) {
		t.Fatal("allowed update not stored:", after)
	}
	h.now = h.now.Add(time.Second)
	deny("imagebuilder:GetImageRecipe "+recipe, update)
	if got := read(); got != after {
		t.Fatal("denied retry changed the pipeline:", got)
	}
}
