package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestServiceCatalogEveryBoundNativeOperationHasAHandler(t *testing.T) {
	for _, op := range serviceCatalog.Ops {
		if op.Kind == Native && scHandlers[op.Name] == nil {
			t.Errorf("%s has no handler", op.Name)
		}
	}
	if got := (&StackFailure{Code: "AccessDenied", Message: "no"}).Error(); got != "AccessDenied: no" {
		t.Fatalf("StackFailure text %q", got)
	}
}

func TestServiceCatalogProductAndVersionEdges(t *testing.T) {
	h, fake := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	repeated := scProductInput("dup", "rt")
	repeated["Tags"] = []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}
	scWant(t, h.sc("CreateProduct", repeated), 400, "InvalidParametersException")
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{}), 400, "InvalidParametersException")
	scWant(t, h.sc("UpdateProduct", map[string]any{"Id": product, "SourceConnection": map[string]any{"ConnectionParameters": map[string]any{}}}), 400, "InvalidParametersException")
	scWant(t, h.sc("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Name": "v 2"}), 400, "InvalidParametersException")

	// Support fields and descriptions are returned as stored.
	h.scOK("UpdateProduct", map[string]any{"Id": product, "Description": "Web tier", "SupportEmail": "ops@example.com", "SupportUrl": "https://support.example.com", "Distributor": "IT", "SupportDescription": "Ask ops"})
	h.scOK("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Description": "First"})
	admin := h.scOK("DescribeProductAsAdmin", map[string]any{"Id": product})
	summary := scAt(t, admin, "ProductViewDetail", "ProductViewSummary")
	if scText(t, summary, "ShortDescription") != "Web tier" || scText(t, summary, "SupportUrl") != "https://support.example.com" || scText(t, summary, "Distributor") != "IT" ||
		scText(t, scAt(t, admin, "ProvisioningArtifactSummaries").([]any)[0], "Description") != "First" {
		t.Fatalf("admin view %v", admin)
	}
	end := h.scAs("us-east-1", "alice", "DescribeProduct", map[string]any{"Id": product})
	if scText(t, scAt(t, end.body, "ProvisioningArtifacts").([]any)[0], "Description") != "First" || scText(t, end.body, "ProductViewSummary", "SupportEmail") != "ops@example.com" {
		t.Fatalf("end-user view %s", end.raw)
	}

	// AddTags replaces the value of an existing key; the total stays at most 20.
	tags := []any{}
	for i := 0; i < 20; i++ {
		tags = append(tags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	h.scOK("UpdateProduct", map[string]any{"Id": product, "AddTags": tags})
	replaced := h.scOK("UpdateProduct", map[string]any{"Id": product, "AddTags": []any{map[string]any{"Key": "k0", "Value": "new"}}})
	if got := scAt(t, replaced, "Tags").([]any); len(got) != 20 || scText(t, got[0], "Value") != "new" {
		t.Fatalf("replace %v", got)
	}
	scWant(t, h.sc("UpdateProduct", map[string]any{"Id": product, "AddTags": []any{map[string]any{"Key": "extra", "Value": "v"}}}), 400, "InvalidParametersException")

	// Two versions with one name make a name lookup ambiguous.
	h.scOK("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "again", "Parameters": map[string]any{"Name": "v1", "Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}})
	scWant(t, h.sc("DescribeProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactName": "v1"}), 400, "InvalidParametersException")
	// An artifact token used for one product is refused for another.
	other := scText(t, h.scOK("CreateProduct", scProductInput("other", "o1")), "ProductViewDetail", "ProductViewSummary", "ProductId")
	scWant(t, h.sc("CreateProvisioningArtifact", map[string]any{"ProductId": other, "IdempotencyToken": "again", "Parameters": map[string]any{"Name": "v1", "Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}), 400, "InvalidParametersException")

	// The template error is reported, clipped to 2,000 bytes.
	fake.invalid = true
	h.engine.cfg.ServiceCatalogStacks.Validate = func(string) error { return errors.New(strings.Repeat("x", 5000)) }
	r := h.sc("CreateProduct", scProductInput("bad", "bad"))
	if r.status != 400 || len(scText(t, r.body, "message")) > 2100 {
		t.Fatalf("validation message %d %d", r.status, len(r.raw))
	}

	// Associations: unknown portfolio, repeated association, removal of a missing one.
	scWant(t, h.sc("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": "port-missing", "PrincipalARN": "arn:aws:iam::000000000000:role/x", "PrincipalType": "IAM"}), 400, "ResourceNotFoundException")
	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
	if n := h.scCount("aws_sc_portfolio_products"); n != 1 {
		t.Fatalf("a repeated association stored %d rows", n)
	}
	scWant(t, h.sc("DisassociateProductFromPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": other}), 400, "ResourceNotFoundException")
	// A pattern that does not match the caller grants nothing.
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/zz*", "PrincipalType": "IAM_PATTERN"})
	scWant(t, h.scProvisionAs("bob", product, artifact, "b"), 400, "ResourceNotFoundException")
	// Provisioning parameters need a Key and may not repeat one.
	base := map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": "p", "ProvisionToken": "p"}
	for _, params := range [][]any{{map[string]any{"Value": "x"}}, {map[string]any{"Key": "A", "Value": "1"}, map[string]any{"Key": "A", "Value": "2"}}} {
		in := map[string]any{"ProvisioningParameters": params}
		for k, v := range base {
			in[k] = v
		}
		scWant(t, h.scAs("us-east-1", "alice", "ProvisionProduct", in), 400, "InvalidParametersException")
	}
}

// A provider without the local S3 store or CloudFormation engine refuses
// the operations that need them, and stores nothing.
func TestServiceCatalogProviderWithoutLocalEngines(t *testing.T) {
	h, _ := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	h.scProvisionAs("alice", product, artifact, "web")
	h.engine.cfg.ServiceCatalogStacks.Validate = nil
	scWant(t, h.sc("CreateProduct", scProductInput("x", "x1")), 400, "InvalidParametersException")
	h.engine.cfg.DiscoveryImportObject = nil
	scWant(t, h.sc("CreateProduct", scProductInput("x", "x2")), 400, "InvalidParametersException")
	h.engine.cfg.ServiceCatalogStacks = nil
	scWant(t, h.scProvisionAs("alice", product, artifact, "web2"), 400, "InvalidParametersException")
	// TerminateProvisionedProduct models only ResourceNotFoundException; the engine answers its validation default.
	scWant(t, h.sc("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "t"}), 400, "ValidationException")
	if h.scCount("aws_sc_products") != 1 || h.scCount("aws_sc_records") != 1 {
		t.Fatal("a refused request stored rows")
	}
	// RetainPhysicalResources needs no engine: the stack stays in CloudFormation.
	if r := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "t", "RetainPhysicalResources": true}); scText(t, r, "RecordDetail", "Status") != "SUCCEEDED" {
		t.Fatalf("retain %v", r)
	}
}

func TestServiceCatalogDamagedRecordFailsWithoutChange(t *testing.T) {
	h, _ := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	r := h.scProvisionAs("alice", product, artifact, "web")
	inject(t, h.db, "UPDATE aws_sc_records SET errors='['")
	if got := h.sc("DescribeRecord", map[string]any{"Id": scText(t, r.body, "RecordDetail", "RecordId")}); got.status != 500 {
		t.Fatalf("damaged record %d", got.status)
	}
	inject(t, h.db, "UPDATE aws_sc_products SET tags='{'")
	if got := h.sc("DescribeProductAsAdmin", map[string]any{"Id": product}); got.status != 500 {
		t.Fatalf("damaged tags %d", got.status)
	}
}

// Every storage failure during a read or an association change surfaces as
// an error; none is answered as an empty or partial success.
func TestServiceCatalogReadsReportStorageFaults(t *testing.T) {
	prepare := func(h *harness, product, artifact, portfolio string) {
		h.scOK("UpdateProduct", map[string]any{"Id": product, "Description": "d"})
		h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/al*", "PrincipalType": "IAM_PATTERN"})
		if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
			h.t.Fatal(r.raw)
		}
	}
	cases := map[string][2]any{
		"DescribeProductAsAdmin":    {"simulator-admin", func(product, _, _ string) map[string]any { return map[string]any{"Name": "app"} }},
		"DescribeProduct":           {"alice", func(product, _, _ string) map[string]any { return map[string]any{"Id": product} }},
		"SearchProductsAsAdmin":     {"simulator-admin", func(_, _, portfolio string) map[string]any { return map[string]any{"PortfolioId": portfolio} }},
		"ListProvisioningArtifacts": {"simulator-admin", func(product, _, _ string) map[string]any { return map[string]any{"ProductId": product} }},
		"DescribeProvisioningArtifact": {"simulator-admin", func(_, _, _ string) map[string]any {
			return map[string]any{"ProductName": "app", "ProvisioningArtifactName": "v1"}
		}},
		"ListPrincipalsForPortfolio": {"simulator-admin", func(_, _, portfolio string) map[string]any { return map[string]any{"PortfolioId": portfolio} }},
		"ListPortfoliosForProduct":   {"simulator-admin", func(product, _, _ string) map[string]any { return map[string]any{"ProductId": product} }},
		"ListLaunchPaths":            {"alice", func(product, _, _ string) map[string]any { return map[string]any{"ProductId": product} }},
		"DescribeProvisionedProduct": {"simulator-admin", func(_, _, _ string) map[string]any { return map[string]any{"Name": "web"} }},
		"ScanProvisionedProducts":    {"alice", func(_, _, _ string) map[string]any { return map[string]any{} }},
		"DisassociatePrincipalFromPortfolio": {"simulator-admin", func(_, _, portfolio string) map[string]any {
			return map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/al*", "PrincipalType": "IAM_PATTERN"}
		}},
		"DisassociateProductFromPortfolio": {"simulator-admin", func(product, _, portfolio string) map[string]any {
			return map[string]any{"PortfolioId": portfolio, "ProductId": product}
		}},
	}
	for op, c := range cases {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, scSweep(op, c[0].(string), c[1].(func(string, string, string) map[string]any), prepare))
		})
	}
	t.Run("DescribeRecord", func(t *testing.T) {
		var record string
		sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
			return scSweep("DescribeRecord", "simulator-admin", func(_, _, _ string) map[string]any { return map[string]any{"Id": record} }, func(h *harness, product, artifact, _ string) {
				record = scText(t, h.scProvisionAs("alice", product, artifact, "web").body, "RecordDetail", "RecordId")
			})(t, db)
		})
	})
}

// scDump renders every Service Catalog table and the catalog rows.
func (h *harness) scDump() string {
	h.t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_catalog_resources", "aws_sc_products", "aws_sc_artifacts", "aws_sc_tokens", "aws_sc_principals", "aws_sc_portfolio_products", "aws_sc_provisioned", "aws_sc_records"} {
		rows, err := h.db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			h.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				h.t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %v\n", table, values)
		}
		rows.Close()
	}
	return out.String()
}

// An explicit deny of each operation's own action answers AccessDeniedException
// before any read is disclosed or any row changes; AcceptLanguage other than en
// is refused the same way for every native operation.
func TestServiceCatalogEveryNativeOperationAuthorizesBeforeActing(t *testing.T) {
	h, fake := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
		t.Fatal(r.raw)
	}
	record := scText(t, h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"}), "ProvisionedProductDetail", "LastRecordId")
	url := map[string]any{"Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}
	inputs := map[string]map[string]any{
		"CreateProduct":                      scProductInput("x", "deny"),
		"DescribeProductAsAdmin":             {"Id": product},
		"DescribeProduct":                    {"Id": product},
		"UpdateProduct":                      {"Id": product, "Owner": "x"},
		"DeleteProduct":                      {"Id": product},
		"SearchProductsAsAdmin":              {},
		"CreateProvisioningArtifact":         {"ProductId": product, "IdempotencyToken": "deny", "Parameters": url},
		"DescribeProvisioningArtifact":       {"ProductId": product, "ProvisioningArtifactId": artifact},
		"ListProvisioningArtifacts":          {"ProductId": product},
		"UpdateProvisioningArtifact":         {"ProductId": product, "ProvisioningArtifactId": artifact, "Active": false},
		"DeleteProvisioningArtifact":         {"ProductId": product, "ProvisioningArtifactId": artifact},
		"DeletePortfolio":                    {"Id": portfolio},
		"AssociatePrincipalWithPortfolio":    {"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/x", "PrincipalType": "IAM"},
		"DisassociatePrincipalFromPortfolio": {"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/alice"},
		"ListPrincipalsForPortfolio":         {"PortfolioId": portfolio},
		"AssociateProductWithPortfolio":      {"PortfolioId": portfolio, "ProductId": product},
		"DisassociateProductFromPortfolio":   {"PortfolioId": portfolio, "ProductId": product},
		"ListPortfoliosForProduct":           {"ProductId": product},
		"ListLaunchPaths":                    {"ProductId": product},
		"ProvisionProduct":                   {"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": "w2", "ProvisionToken": "w2"},
		"DescribeProvisionedProduct":         {"Name": "web"},
		"ScanProvisionedProducts":            {},
		"TerminateProvisionedProduct":        {"ProvisionedProductName": "web", "TerminateToken": "t"},
		"DescribeRecord":                     {"Id": record},
	}
	for _, op := range serviceCatalog.Ops {
		if op.Kind == Native && inputs[op.Name] == nil {
			t.Fatalf("no input for %s", op.Name)
		}
	}
	before, stacks := h.scDump(), len(fake.created)+len(fake.deleted)
	for op, input := range inputs {
		h.policy.deny["servicecatalog:"+op] = true
		r := h.scAs("us-east-1", "alice", op, input)
		delete(h.policy.deny, "servicecatalog:"+op)
		if r.status != 403 || r.code() != "AccessDeniedException" {
			t.Fatalf("%s: %d %s", op, r.status, r.raw)
		}
		japanese := map[string]any{"AcceptLanguage": "jp"}
		for k, v := range input {
			japanese[k] = v
		}
		if r := h.scAs("us-east-1", "alice", op, japanese); r.status != 400 {
			t.Fatalf("%s AcceptLanguage jp: %d %s", op, r.status, r.raw)
		}
	}
	if after := h.scDump(); after != before || len(fake.created)+len(fake.deleted) != stacks {
		t.Fatalf("a refused request changed state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	scWant(t, h.sc("DescribeProvisioningArtifact", map[string]any{"ProductId": product}), 400, "InvalidParametersException")
}

// Review findings: the delete guard counts principals as well as products,
// the template limit is exactly 51,200 bytes, IAM_PATTERN follows the
// documented wildcards, and control characters never enter stored text.
func TestServiceCatalogReviewedEdges(t *testing.T) {
	h, fake := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	h.scOK("DisassociateProductFromPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
	scWant(t, h.sc("DeletePortfolio", map[string]any{"Id": portfolio}), 400, "ResourceInUseException")

	// The documented limit is written out, so a change of the constant fails here.
	fake.objects["us-east-1/templates/limit.json"] = `{"Resources":{}}` + strings.Repeat(" ", 51200-len(`{"Resources":{}}`))
	fake.objects["us-east-1/templates/over.json"] = fake.objects["us-east-1/templates/limit.json"] + " "
	at := func(key, token string) map[string]any {
		return map[string]any{"ProductId": product, "IdempotencyToken": token, "Parameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://templates.s3.amazonaws.com/" + key}}}
	}
	h.scOK("CreateProvisioningArtifact", at("limit.json", "l1"))
	scWant(t, h.sc("CreateProvisioningArtifact", at("over.json", "l2")), 400, "InvalidParametersException")

	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
	grants := func(pattern, principal string) bool {
		h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::" + pattern, "PrincipalType": "IAM_PATTERN"})
		defer h.scOK("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::" + pattern, "PrincipalType": "IAM_PATTERN"})
		paths := scAt(t, h.scAs("us-east-1", principal, "ListLaunchPaths", map[string]any{"ProductId": product}).body, "LaunchPathSummaries").([]any)
		return len(paths) == 1
	}
	for _, c := range []struct {
		pattern, principal string
		want               bool
	}{
		{"user/carol?", "carol", true},    // ? matches zero characters
		{"user/carol?", "carolx", true},   // or one
		{"user/carol?", "carolxy", false}, // but not two
		{"role/ca*l", "carol", true},
		{"role/c*", "c", true},
		{"user/[c]arol", "carol", false}, // brackets are literal
		{"user/c.rol", "carol", false},   // so is a dot
		{"user/carol", "carolx", false},
	} {
		if got := grants(c.pattern, c.principal); got != c.want {
			t.Errorf("%s for %s: granted=%v", c.pattern, c.principal, got)
		}
	}

	for _, bad := range []map[string]any{{"Name": "a\x00b"}, {"Owner": "o\x1b"}, {"Description": "d\x7f"}} {
		in := scProductInput("ok", "cc")
		for k, v := range bad {
			in[k] = v
		}
		scWant(t, h.sc("CreateProduct", in), 400, "InvalidParametersException")
		update := map[string]any{"Id": product}
		for k, v := range bad {
			update[k] = v
		}
		scWant(t, h.sc("UpdateProduct", update), 400, "InvalidParametersException")
	}
	scWant(t, h.sc("UpdateProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Description": "x\x00"}), 400, "InvalidParametersException")
	scWant(t, h.sc("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "cc2", "Parameters": map[string]any{"Description": "x\x01", "Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}), 400, "InvalidParametersException")
	// Portfolio text follows the same rule.
	before := h.scDump()
	for _, bad := range []map[string]any{{"DisplayName": "p\x00"}, {"ProviderName": "o\x1b"}, {"Description": "d\x7f"}} {
		in := map[string]any{"DisplayName": "cc", "ProviderName": "o"}
		update := map[string]any{"Id": portfolio}
		for k, v := range bad {
			in[k], update[k] = v, v
		}
		scWant(t, h.sc("CreatePortfolio", in), 400, "InvalidParametersException")
		scWant(t, h.sc("UpdatePortfolio", update), 400, "InvalidParametersException")
	}
	if h.scDump() != before {
		t.Fatal("a refused portfolio text changed state")
	}
	// Tabs and line breaks stay allowed in descriptions.
	h.scOK("UpdateProduct", map[string]any{"Id": product, "Description": "line one\n\tline two"})
	h.scOK("UpdatePortfolio", map[string]any{"Id": portfolio, "Description": "line one\n\tline two"})
}
