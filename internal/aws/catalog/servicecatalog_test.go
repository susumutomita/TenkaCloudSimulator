package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const scTemplate = `{"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`

// scFake stands in for the local CloudFormation engine and for local S3.
type scFake struct {
	mu        sync.Mutex
	objects   map[string]string // region/bucket/key -> body
	created   []string          // stack names
	params    []map[string]string
	deleted   []string
	createErr error
	deleteErr error
	invalid   bool
	stacks    map[string]string // stack ID -> name
	decisions []string
}

func newSCHarness(t *testing.T) (*harness, *scFake) {
	t.Helper()
	h := newHarness(t, serviceCatalog)
	return h, h.scInstall()
}

func (h *harness) scInstall() *scFake {
	fake := &scFake{objects: map[string]string{"us-east-1/templates/app.json": scTemplate, "ap-northeast-1/tokyo/app.json": scTemplate}, stacks: map[string]string{}}
	h.engine.cfg.DiscoveryImportObject = func(_ context.Context, _ *sql.Tx, region, bucket, key string, max int) ([]byte, error) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		body, ok := fake.objects[region+"/"+bucket+"/"+key]
		if !ok || len(body) > max {
			return nil, sql.ErrNoRows
		}
		return []byte(body), nil
	}
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			decision, _ := h.policy.authorize(ctx, principal, action, resource)
			return decision
		}, nil
	}
	h.engine.cfg.ServiceCatalogStacks = &ServiceCatalogStacks{
		Validate: func(body string) error {
			if fake.invalid || !json.Valid([]byte(body)) {
				return fmt.Errorf("Template format error: JSON not well-formed.")
			}
			return nil
		},
		Create: func(_ context.Context, region, name, _ string, parameters, _ map[string]string, decide func(string, string) string) (string, error) {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			id := "arn:aws:cloudformation:" + region + ":000000000000:stack/" + name + "/1"
			if d := decide("cloudformation:CreateStack", id); d != "allowed" {
				fake.decisions = append(fake.decisions, d)
				return "", &StackFailure{Code: "AccessDenied", Message: "Identity policy does not allow cloudformation:CreateStack."}
			}
			if fake.createErr != nil {
				return "", fake.createErr
			}
			fake.created = append(fake.created, name)
			fake.params = append(fake.params, parameters)
			fake.stacks[id] = name
			return id, nil
		},
		Delete: func(_ context.Context, _, stack string, decide func(string, string) string) error {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.deleteErr != nil {
				return fake.deleteErr
			}
			fake.deleted = append(fake.deleted, stack)
			return nil
		},
	}
	return fake
}

func (h *harness) scAs(region, principal, op string, input any) reply {
	h.t.Helper()
	b := h.binding("servicecatalog")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	if principal != "" {
		req.Header.Set("X-Simulator-Principal", principal)
	}
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) sc(op string, input any) reply {
	h.t.Helper()
	return h.scAs("us-east-1", "", op, input)
}

func (h *harness) scOK(op string, input any) map[string]any {
	h.t.Helper()
	r := h.sc(op, input)
	if r.status != 200 {
		h.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r.body
}

func scWant(t *testing.T, r reply, status int, code string) {
	t.Helper()
	if r.status != status || r.code() != code {
		t.Fatalf("want %d %s, got %d %s %s", status, code, r.status, r.code(), r.raw)
	}
}

func scAt(t *testing.T, value any, path ...string) any {
	t.Helper()
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("no object at %s in %v", key, value)
		}
		value = object[key]
	}
	return value
}

func scText(t *testing.T, value any, path ...string) string {
	t.Helper()
	text, _ := scAt(t, value, path...).(string)
	return text
}

const scTemplateURL = "https://templates.s3.amazonaws.com/app.json"

func scProductInput(name, token string) map[string]any {
	return map[string]any{"Name": name, "Owner": "Platform", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": token,
		"ProvisioningArtifactParameters": map[string]any{"Name": "v1", "Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}
}

// scSetup creates a portfolio, a product, associates them and grants the
// role named principal access. It returns the portfolio, product and artifact IDs.
func (h *harness) scSetup(principal string) (string, string, string) {
	h.t.Helper()
	portfolio := scText(h.t, h.scOK("CreatePortfolio", map[string]any{"DisplayName": "Apps", "ProviderName": "IT", "IdempotencyToken": "p1"}), "PortfolioDetail", "Id")
	created := h.scOK("CreateProduct", scProductInput("app", "t1"))
	product := scText(h.t, created, "ProductViewDetail", "ProductViewSummary", "ProductId")
	artifact := scText(h.t, created, "ProvisioningArtifactDetail", "Id")
	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
	if principal != "" {
		h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/" + principal, "PrincipalType": "IAM"})
	}
	return portfolio, product, artifact
}

func (h *harness) scCount(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestServiceCatalogProvisionLifecycleOverTheWire(t *testing.T) {
	h, fake := newSCHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.now = time.Date(2026, 12, 1, 8, 0, 0, 123_000_000, time.UTC)
	portfolio, product, artifact := h.scSetup("alice")

	admin := h.scOK("DescribeProductAsAdmin", map[string]any{"Id": product})
	if created, ok := scAt(t, admin, "ProductViewDetail", "CreatedTime").(json.Number); !ok || created.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("CreatedTime must be epoch seconds with milliseconds: %#v", scAt(t, admin, "ProductViewDetail", "CreatedTime"))
	}
	if got := scText(t, admin, "ProductViewDetail", "ProductARN"); got != "arn:aws:catalog:us-east-1:000000000000:product/"+product {
		t.Fatalf("ProductARN %s", got)
	}
	v2 := h.scOK("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "v2", "Parameters": map[string]any{"Name": "v2", "Info": map[string]any{"LoadTemplateFromURL": "https://s3.us-east-1.amazonaws.com/templates/app.json"}}})
	if scText(t, v2, "Info", "TemplateUrl") != "https://s3.us-east-1.amazonaws.com/templates/app.json" || scText(t, v2, "Status") != "AVAILABLE" {
		t.Fatalf("artifact output %v", v2)
	}
	listed := h.scOK("ListProvisioningArtifacts", map[string]any{"ProductId": product})
	if n := len(scAt(t, listed, "ProvisioningArtifactDetails").([]any)); n != 2 {
		t.Fatalf("want two versions, got %d", n)
	}

	paths := h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product})
	summaries := scAt(t, paths.body, "LaunchPathSummaries").([]any)
	if paths.status != 200 || len(summaries) != 1 || scText(t, summaries[0], "Name") != "Apps" {
		t.Fatalf("launch paths %d %s", paths.status, paths.raw)
	}
	view := h.scAs("us-east-1", "alice", "DescribeProduct", map[string]any{"Name": "app"})
	if view.status != 200 || scAt(t, view.body, "ProductViewSummary", "HasDefaultPath") != true || len(scAt(t, view.body, "ProvisioningArtifacts").([]any)) != 2 {
		t.Fatalf("describe product %d %s", view.status, view.raw)
	}

	provision := map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": "web", "ProvisionToken": "pt1",
		"ProvisioningParameters": []any{map[string]any{"Key": "Env", "Value": "dev"}}, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
	out := h.scAs("us-east-1", "alice", "ProvisionProduct", provision)
	if out.status != 200 || scText(t, out.body, "RecordDetail", "Status") != "SUCCEEDED" || scText(t, out.body, "RecordDetail", "RecordType") != "PROVISION_PRODUCT" {
		t.Fatalf("provision %d %s", out.status, out.raw)
	}
	ppID := scText(t, out.body, "RecordDetail", "ProvisionedProductId")
	if len(fake.created) != 1 || fake.created[0] != "SC-000000000000-"+ppID || fake.params[0]["Env"] != "dev" {
		t.Fatalf("stack request %v %v", fake.created, fake.params)
	}
	if _, ok := scAt(t, out.body, "RecordDetail", "UpdatedTime").(json.Number); !ok {
		t.Fatalf("UpdatedTime must be a number: %s", out.raw)
	}
	// The same token and input replay the record without a second stack.
	again := h.scAs("us-east-1", "alice", "ProvisionProduct", provision)
	if again.status != 200 || scText(t, again.body, "RecordDetail", "RecordId") != scText(t, out.body, "RecordDetail", "RecordId") || len(fake.created) != 1 {
		t.Fatalf("replay %d %s", again.status, again.raw)
	}
	changed := map[string]any{}
	for k, v := range provision {
		changed[k] = v
	}
	changed["ProvisionedProductName"] = "other"
	scWant(t, h.scAs("us-east-1", "alice", "ProvisionProduct", changed), 400, "InvalidParametersException")

	detail := h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"})
	if scText(t, detail, "ProvisionedProductDetail", "Status") != "AVAILABLE" || scText(t, detail, "ProvisionedProductDetail", "Arn") != "arn:aws:servicecatalog:us-east-1:000000000000:stack/web/"+ppID ||
		scText(t, detail, "ProvisionedProductDetail", "LastSuccessfulProvisioningRecordId") != scText(t, out.body, "RecordDetail", "RecordId") {
		t.Fatalf("detail %v", detail)
	}
	if n := len(scAt(t, h.scAs("us-east-1", "alice", "ScanProvisionedProducts", map[string]any{}).body, "ProvisionedProducts").([]any)); n != 1 {
		t.Fatalf("alice sees %d", n)
	}
	if n := len(scAt(t, h.scAs("us-east-1", "bob", "ScanProvisionedProducts", map[string]any{}).body, "ProvisionedProducts").([]any)); n != 0 {
		t.Fatalf("bob sees %d of alice's products at User level", n)
	}
	if n := len(scAt(t, h.scAs("us-east-1", "bob", "ScanProvisionedProducts", map[string]any{"AccessLevelFilter": map[string]any{"Key": "Account", "Value": "self"}}).body, "ProvisionedProducts").([]any)); n != 1 {
		t.Fatalf("Account level shows %d", n)
	}
	scWant(t, h.sc("DeletePortfolio", map[string]any{"Id": portfolio}), 400, "ResourceInUseException")
	scWant(t, h.sc("DeleteProduct", map[string]any{"Id": product}), 400, "ResourceInUseException")

	end := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "arn:aws:servicecatalog:us-east-1:000000000000:stack/web/" + ppID, "TerminateToken": "tt1"})
	if scText(t, end, "RecordDetail", "Status") != "SUCCEEDED" || len(fake.deleted) != 1 || fake.deleted[0] != "arn:aws:cloudformation:us-east-1:000000000000:stack/SC-000000000000-"+ppID+"/1" {
		t.Fatalf("terminate %v %v", end, fake.deleted)
	}
	scWant(t, h.sc("DescribeProvisionedProduct", map[string]any{"Id": ppID}), 400, "ResourceNotFoundException")
	scWant(t, h.sc("TerminateProvisionedProduct", map[string]any{"ProvisionedProductId": ppID, "TerminateToken": "tt1"}), 400, "ResourceNotFoundException")
	// Records survive termination (the operation does not delete them).
	if r := h.scOK("DescribeRecord", map[string]any{"Id": scText(t, out.body, "RecordDetail", "RecordId")}); scText(t, r, "RecordDetail", "Status") != "SUCCEEDED" {
		t.Fatalf("record %v", r)
	}

	h.scOK("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/alice"})
	h.scOK("DisassociateProductFromPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
	h.scOK("DeleteProduct", map[string]any{"Id": product})
	h.scOK("DeletePortfolio", map[string]any{"Id": portfolio})
	for _, table := range []string{"aws_sc_products", "aws_sc_artifacts", "aws_sc_tokens", "aws_sc_principals", "aws_sc_portfolio_products", "aws_sc_provisioned"} {
		if n := h.scCount(table); n != 0 {
			t.Fatalf("%s keeps %d rows", table, n)
		}
	}
}

func TestServiceCatalogLaunchAccessFollowsPrincipalAssociations(t *testing.T) {
	h, fake := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	provision := func(principal, name string) reply {
		return h.scAs("us-east-1", principal, "ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": name, "ProvisionToken": name})
	}
	if n := len(scAt(t, h.scAs("us-east-1", "bob", "ListLaunchPaths", map[string]any{"ProductId": product}).body, "LaunchPathSummaries").([]any)); n != 0 {
		t.Fatalf("bob has %d paths", n)
	}
	scWant(t, h.scAs("us-east-1", "bob", "DescribeProduct", map[string]any{"Id": product}), 400, "ResourceNotFoundException")
	scWant(t, provision("bob", "b1"), 400, "ResourceNotFoundException")
	if h.scCount("aws_sc_provisioned") != 0 || h.scCount("aws_sc_records") != 0 || len(fake.created) != 0 {
		t.Fatal("a refused provisioning left state or a stack")
	}
	// A user ARN of another account, and a group, grant nothing.
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::111111111111:role/bob", "PrincipalType": "IAM"})
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:group/bob", "PrincipalType": "IAM"})
	scWant(t, provision("bob", "b2"), 400, "ResourceNotFoundException")
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/b*", "PrincipalType": "IAM_PATTERN"})
	if r := provision("bob", "b3"); r.status != 200 {
		t.Fatalf("IAM_PATTERN grant %d %s", r.status, r.raw)
	}
	// Disassociation must name the stored type.
	scWant(t, h.sc("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/b*", "PrincipalType": "IAM"}), 400, "InvalidParametersException")
	scWant(t, h.sc("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/nobody"}), 400, "ResourceNotFoundException")
	h.scOK("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/b*", "PrincipalType": "IAM_PATTERN"})
	scWant(t, provision("bob", "b4"), 400, "ResourceNotFoundException")
	// A deactivated or deprecated version cannot be launched.
	if r := provision("alice", "a1"); r.status != 200 {
		t.Fatalf("alice %d %s", r.status, r.raw)
	}
	h.scOK("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Guidance": "DEPRECATED"})
	scWant(t, provision("alice", "a2"), 400, "InvalidParametersException")
	h.scOK("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Guidance": "DEFAULT", "Active": false})
	scWant(t, provision("alice", "a3"), 400, "InvalidParametersException")
	if v := h.scAs("us-east-1", "alice", "DescribeProduct", map[string]any{"Id": product}); len(scAt(t, v.body, "ProvisioningArtifacts").([]any)) != 0 {
		t.Fatalf("inactive versions are invisible to end users: %s", v.raw)
	}
	// Two paths require PathId.
	second := scText(t, h.scOK("CreatePortfolio", map[string]any{"DisplayName": "More", "ProviderName": "IT", "IdempotencyToken": "p2"}), "PortfolioDetail", "Id")
	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": second, "ProductId": product})
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": second, "PrincipalARN": "arn:aws:iam::000000000000:user/alice", "PrincipalType": "IAM"})
	h.scOK("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Active": true})
	scWant(t, provision("alice", "a4"), 400, "InvalidParametersException")
	paths := scAt(t, h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product}).body, "LaunchPathSummaries").([]any)
	r := h.scAs("us-east-1", "alice", "ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactName": "v1", "PathName": "More", "ProvisionedProductName": "a5", "ProvisionToken": "a5"})
	if r.status != 200 || len(paths) != 2 || scText(t, r.body, "RecordDetail", "PathId") != scText(t, paths[1], "Id") {
		t.Fatalf("PathName %d %s", r.status, r.raw)
	}
	scWant(t, h.scAs("us-east-1", "alice", "ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "PathId": scText(t, paths[0], "Id"), "ProvisionedProductName": "a5", "ProvisionToken": "a6"}), 400, "DuplicateResourceException")
}

func TestServiceCatalogRefusalsStoreNothing(t *testing.T) {
	h, fake := newSCHarness(t)
	base := func(mutate func(map[string]any)) map[string]any {
		input := scProductInput("app", "t")
		mutate(input)
		return input
	}
	info := func(info map[string]any) func(map[string]any) {
		return func(in map[string]any) { in["ProvisioningArtifactParameters"].(map[string]any)["Info"] = info }
	}
	cases := map[string]map[string]any{
		"marketplace": base(func(in map[string]any) { in["ProductType"] = "MARKETPLACE" }),
		"no artifact": base(func(in map[string]any) { delete(in, "ProvisioningArtifactParameters") }),
		"terraform": base(func(in map[string]any) {
			in["ProvisioningArtifactParameters"].(map[string]any)["Type"] = "TERRAFORM_OPEN_SOURCE"
		}),
		"spaced name":    base(func(in map[string]any) { in["ProvisioningArtifactParameters"].(map[string]any)["Name"] = "v 1" }),
		"import":         base(info(map[string]any{"ImportFromPhysicalId": "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1"})),
		"two keys":       base(info(map[string]any{"LoadTemplateFromURL": scTemplateURL, "Other": "x"})),
		"github":         base(info(map[string]any{"LoadTemplateFromURL": "https://raw.githubusercontent.com/o/r/main/t.json"})),
		"http":           base(info(map[string]any{"LoadTemplateFromURL": "http://templates.s3.amazonaws.com/app.json"})),
		"query":          base(info(map[string]any{"LoadTemplateFromURL": scTemplateURL + "?versionId=1"})),
		"other region":   base(info(map[string]any{"LoadTemplateFromURL": "https://templates.s3.eu-west-1.amazonaws.com/app.json"})),
		"bucket only":    base(info(map[string]any{"LoadTemplateFromURL": "https://s3.amazonaws.com/templates"})),
		"missing object": base(info(map[string]any{"LoadTemplateFromURL": "https://templates.s3.amazonaws.com/none.json"})),
		"tokyo object":   base(info(map[string]any{"LoadTemplateFromURL": "https://tokyo.s3.amazonaws.com/app.json"})),
		"source conn": base(func(in map[string]any) {
			in["SourceConnection"] = map[string]any{"ConnectionParameters": map[string]any{}}
		}),
		"reserved tag": base(func(in map[string]any) { in["Tags"] = []any{map[string]any{"Key": "aws:x", "Value": "y"}} }),
	}
	for name, input := range cases {
		if r := h.sc("CreateProduct", input); r.status != 400 || r.code() != "InvalidParametersException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	fake.invalid = true
	scWant(t, h.sc("CreateProduct", scProductInput("app", "t")), 400, "InvalidParametersException")
	// DisableTemplateValidation skips the template check, as documented.
	skip := scProductInput("app", "t2")
	skip["ProvisioningArtifactParameters"].(map[string]any)["DisableTemplateValidation"] = true
	if h.sc("CreateProduct", skip).status != 200 {
		t.Fatal("DisableTemplateValidation must skip validation")
	}
	listed := scAt(t, h.scOK("SearchProductsAsAdmin", map[string]any{}), "ProductViewDetails").([]any)
	if len(listed) != 1 || h.scCount("aws_sc_artifacts") != 1 || h.scCount("aws_sc_tokens") != 1 {
		t.Fatalf("refused requests stored rows: %d products", len(listed))
	}
}
