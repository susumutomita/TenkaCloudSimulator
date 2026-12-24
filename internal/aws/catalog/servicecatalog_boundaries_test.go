package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func (h *harness) scProvisionAs(principal, product, artifact, name string) reply {
	h.t.Helper()
	return h.scAs("us-east-1", principal, "ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": name, "ProvisionToken": name})
}

func TestServiceCatalogStackFailuresAreRecordedAndTerminable(t *testing.T) {
	h, fake := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	fake.createErr = &StackFailure{Code: "ValidationError", Message: "Unsupported resource type."}
	r := h.scProvisionAs("alice", product, artifact, "broken")
	errs, _ := scAt(t, r.body, "RecordDetail", "RecordErrors").([]any)
	if r.status != 200 || scText(t, r.body, "RecordDetail", "Status") != "FAILED" || len(errs) != 1 || scText(t, errs[0], "Code") != "ValidationError" {
		t.Fatalf("failed provisioning %d %s", r.status, r.raw)
	}
	detail := h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "broken"})
	if scText(t, detail, "ProvisionedProductDetail", "Status") != "ERROR" || scText(t, detail, "ProvisionedProductDetail", "StatusMessage") != "Unsupported resource type." {
		t.Fatalf("detail %v", detail)
	}
	if _, has := scAt(t, detail, "ProvisionedProductDetail").(map[string]any)["LastSuccessfulProvisioningRecordId"]; has {
		t.Fatal("a failed provisioning has no successful record")
	}
	// An internal engine error is reported without its detail.
	fake.createErr = errors.New("disk I/O error at /private/path")
	r = h.scProvisionAs("alice", product, artifact, "internal")
	if strings.Contains(r.raw, "/private/path") || scText(t, scAt(t, r.body, "RecordDetail", "RecordErrors").([]any)[0], "Code") != "InternalFailure" {
		t.Fatalf("internal failure leaked or was mislabelled: %s", r.raw)
	}
	fake.createErr = nil
	// Terminating an ERROR product deletes the reserved stack name.
	end := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "broken", "TerminateToken": "x"})
	id := scText(t, end, "RecordDetail", "ProvisionedProductId")
	if scText(t, end, "RecordDetail", "Status") != "SUCCEEDED" || fake.deleted[0] != "SC-000000000000-"+id {
		t.Fatalf("terminate %v %v", end, fake.deleted)
	}
}

func TestServiceCatalogTerminationFailureRetainAndIgnore(t *testing.T) {
	h, fake := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	for _, name := range []string{"a", "b", "c"} {
		if r := h.scProvisionAs("alice", product, artifact, name); r.status != 200 {
			t.Fatal(r.raw)
		}
	}
	fake.deleteErr = &StackFailure{Code: "AccessDenied", Message: "Identity policy does not allow s3:DeleteBucket."}
	failed := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "a", "TerminateToken": "x"})
	if scText(t, failed, "RecordDetail", "Status") != "FAILED" || scText(t, h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "a"}), "ProvisionedProductDetail", "Status") != "ERROR" {
		t.Fatalf("failed termination %v", failed)
	}
	ignored := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "a", "TerminateToken": "x", "IgnoreErrors": true})
	if scText(t, ignored, "RecordDetail", "Status") != "SUCCEEDED" || len(scAt(t, ignored, "RecordDetail", "RecordErrors").([]any)) != 1 {
		t.Fatalf("IgnoreErrors %v", ignored)
	}
	scWant(t, h.sc("DescribeProvisionedProduct", map[string]any{"Name": "a"}), 400, "ResourceNotFoundException")
	fake.deleteErr = nil
	h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "b", "TerminateToken": "x", "RetainPhysicalResources": true})
	if len(fake.deleted) != 0 {
		t.Fatalf("RetainPhysicalResources deleted %v", fake.deleted)
	}
	// Records of every request stay, including the failed termination.
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sc_records WHERE record_type='TERMINATE_PROVISIONED_PRODUCT'").Scan(&n); err != nil || n != 3 {
		t.Fatalf("termination records %d %v", n, err)
	}
}

func TestServiceCatalogProvisionReplayAfterFailedTermination(t *testing.T) {
	for _, status := range []string{"SUCCEEDED", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			h, fake := newSCHarness(t)
			_, product, artifact := h.scSetup("alice")
			if status == "FAILED" {
				fake.createErr = &StackFailure{Code: "ValidationError", Message: "Unsupported resource type."}
			}
			first := h.scProvisionAs("alice", product, artifact, "web")
			if first.status != 200 || scText(t, first.body, "RecordDetail", "Status") != status {
				t.Fatal(first.raw)
			}
			id := scText(t, first.body, "RecordDetail", "RecordId")
			fake.createErr = nil
			fake.deleteErr = &StackFailure{Code: "AccessDenied", Message: "Stack deletion refused."}
			end := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "stop"})
			if scText(t, end, "RecordDetail", "Status") != "FAILED" {
				t.Fatalf("termination %v", end)
			}
			replay := func() {
				t.Helper()
				before := len(fake.created)
				got := h.scProvisionAs("alice", product, artifact, "web")
				if got.status != 200 || scText(t, got.body, "RecordDetail", "RecordId") != id ||
					scText(t, got.body, "RecordDetail", "RecordType") != "PROVISION_PRODUCT" ||
					scText(t, got.body, "RecordDetail", "Status") != status || len(fake.created) != before {
					t.Fatalf("replay of %s returned %s", id, got.raw)
				}
			}
			replay()
			// A failed creation has no last successful record to protect it.
			// Keep the original response even when a new record forces pruning.
			inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
				INSERT INTO aws_sc_records(region,id,record_type,status,pp_id,pp_name,product,artifact,path_id,errors,tags,created_ms,updated_ms)
				SELECT 'us-east-1','rec-gone'||i,'PROVISION_PRODUCT','SUCCEEDED','pp-gone','gone','p','a','l','[]','[]',0,0 FROM n`, scRecordsPerRegion-2))
			if r := h.scProvisionAs("alice", product, artifact, "other"); r.status != 200 {
				t.Fatal(r.raw)
			}
			replay()
			if h.scCount("aws_sc_records") != scRecordsPerRegion {
				t.Fatal("replay changed the record count or pruning exceeded the bound")
			}
		})
	}
}

func TestServiceCatalogInterruptedRequestIsReportedAsErrorOnRead(t *testing.T) {
	h, fake := newSCHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	_, product, artifact := h.scSetup("alice")
	r := h.scProvisionAs("alice", product, artifact, "web")
	record := scText(t, r.body, "RecordDetail", "RecordId")
	// The rows a process leaves when it stops between the reservation and the outcome.
	inject(t, h.db, "UPDATE aws_sc_provisioned SET status='UNDER_CHANGE',stack_id='',last_success_record=''")
	inject(t, h.db, "UPDATE aws_sc_records SET status='IN_PROGRESS'")
	detail := h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"})
	if scText(t, detail, "ProvisionedProductDetail", "Status") != "ERROR" || !strings.Contains(scText(t, detail, "ProvisionedProductDetail", "StatusMessage"), "interrupted") {
		t.Fatalf("interrupted detail %v", detail)
	}
	if got := h.scOK("DescribeRecord", map[string]any{"Id": record}); scText(t, got, "RecordDetail", "Status") != "FAILED" {
		t.Fatalf("interrupted record %v", got)
	}
	end := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "x"})
	if scText(t, end, "RecordDetail", "Status") != "SUCCEEDED" || len(fake.deleted) != 1 || !strings.HasPrefix(fake.deleted[0], "SC-000000000000-pp-") {
		t.Fatalf("terminate after interruption %v %v", end, fake.deleted)
	}
}

func TestServiceCatalogAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h, fake := newSCHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	portfolio, product, artifact := h.scSetup("alice")
	h.policy.deny["servicecatalog:CreateProduct"] = true
	scWant(t, h.sc("CreateProduct", scProductInput("x", "deny")), 403, "AccessDeniedException")
	if h.scCount("aws_sc_products") != 1 || h.scCount("aws_sc_tokens") != 1 {
		t.Fatal("a denied CreateProduct stored rows")
	}
	h.policy.deny["servicecatalog:DescribeProductAsAdmin"] = true
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{"Name": "app"}), 403, "AccessDeniedException")
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{"Name": "unknown"}), 403, "AccessDeniedException")
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{"Id": "prod-unknown"}), 403, "AccessDeniedException")
	h.policy.deny["servicecatalog:DeletePortfolio arn:aws:catalog:us-east-1:000000000000:portfolio/"+portfolio] = true
	scWant(t, h.sc("DeletePortfolio", map[string]any{"Id": portfolio}), 403, "AccessDeniedException")
	h.policy.deny["servicecatalog:AssociatePrincipalWithPortfolio"] = true
	scWant(t, h.sc("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/bob", "PrincipalType": "IAM"}), 403, "AccessDeniedException")
	if h.scCount("aws_sc_principals") != 1 {
		t.Fatal("a denied association was stored")
	}
	h.policy.deny["servicecatalog:ProvisionProduct arn:aws:catalog:us-east-1:000000000000:product/"+product] = true
	scWant(t, h.scProvisionAs("alice", product, artifact, "denied"), 403, "AccessDeniedException")
	if h.scCount("aws_sc_provisioned") != 0 || h.scCount("aws_sc_records") != 0 || len(fake.created) != 0 {
		t.Fatal("a denied ProvisionProduct changed state")
	}
	delete(h.policy.deny, "servicecatalog:ProvisionProduct arn:aws:catalog:us-east-1:000000000000:product/"+product)
	// The stack is requested with the caller's own policy, as an end user without a launch constraint.
	h.policy.deny["cloudformation:CreateStack"] = true
	r := h.scProvisionAs("alice", product, artifact, "nostack")
	if scText(t, r.body, "RecordDetail", "Status") != "FAILED" || len(fake.decisions) != 1 || fake.decisions[0] != "explicit-deny" {
		t.Fatalf("CloudFormation denial %s %v", r.raw, fake.decisions)
	}
	h.policy.deny["servicecatalog:TerminateProvisionedProduct"] = true
	scWant(t, h.sc("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "nostack", "TerminateToken": "x"}), 403, "AccessDeniedException")
	if scText(t, h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "nostack"}), "ProvisionedProductDetail", "Status") != "ERROR" {
		t.Fatal("a denied termination changed the provisioned product")
	}
	h.policy.deny["servicecatalog:DescribeRecord"] = true
	scWant(t, h.sc("DescribeRecord", map[string]any{"Id": "rec-unknown"}), 403, "AccessDeniedException")
}

func TestServiceCatalogUnboundOperationsAnswer501(t *testing.T) {
	h, _ := newSCHarness(t)
	for _, op := range []string{"CreateConstraint", "UpdateProvisionedProduct", "GetProvisionedProductOutputs", "SearchProducts", "CreatePortfolioShare", "DescribeProvisioningParameters"} {
		scWant(t, h.sc(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestServiceCatalogDeleteRulesAndUnsupportedMembers(t *testing.T) {
	h, _ := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("")
	scWant(t, h.sc("DeleteProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact}), 400, "InvalidParametersException")
	second := scText(t, h.scOK("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "v2", "Parameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}), "ProvisioningArtifactDetail", "Id")
	// The same token with the same input replays; with another product it is refused.
	replay := h.scOK("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "v2", "Parameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}})
	if scText(t, replay, "ProvisioningArtifactDetail", "Id") != second || h.scCount("aws_sc_artifacts") != 2 {
		t.Fatal("artifact replay created another version")
	}
	scWant(t, h.sc("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "v2", "Parameters": map[string]any{"Name": "x", "Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}), 400, "InvalidParametersException")
	h.scOK("DeleteProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact})
	scWant(t, h.sc("DescribeProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact}), 400, "ResourceNotFoundException")
	described := h.scOK("DescribeProvisioningArtifact", map[string]any{"ProductName": "app", "ProvisioningArtifactId": second, "Verbose": true})
	if scText(t, described, "Info", "TemplateUrl") != scTemplateURL {
		t.Fatalf("Verbose Info %v", described)
	}
	if _, has := h.scOK("DescribeProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": second})["Info"]; has {
		t.Fatal("Info is returned only with Verbose")
	}
	scWant(t, h.sc("DescribeProvisioningArtifact", map[string]any{"ProductId": product, "ProvisioningArtifactId": second, "IncludeProvisioningArtifactParameters": true}), 400, "InvalidParametersException")
	scWant(t, h.sc("DescribeProvisioningArtifact", map[string]any{"ProductId": product, "ProductName": "app", "ProvisioningArtifactId": second}), 400, "InvalidParametersException")
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{"Id": product, "SourcePortfolioId": portfolio}), 400, "InvalidParametersException")
	scWant(t, h.sc("AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product, "SourcePortfolioId": portfolio}), 400, "InvalidParametersException")
	scWant(t, h.sc("SearchProductsAsAdmin", map[string]any{"SortBy": "Title"}), 400, "InvalidParametersException")
	scWant(t, h.sc("ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactId": second, "ProvisionedProductName": "n", "ProvisionToken": "n", "NotificationArns": []any{"arn:aws:sns:us-east-1:000000000000:t"}}), 400, "InvalidParametersException")
	scWant(t, h.sc("ScanProvisionedProducts", map[string]any{"AccessLevelFilter": map[string]any{"Key": "Role", "Value": "self"}}), 400, "InvalidParametersException")
	// DescribeRecord models only ResourceNotFoundException; the engine answers its validation default.
	scWant(t, h.sc("DescribeRecord", map[string]any{"Id": "rec-x", "PageToken": "abc"}), 400, "ValidationException")
	scWant(t, h.sc("CreatePortfolio", map[string]any{"DisplayName": "x", "ProviderName": "y", "IdempotencyToken": "j", "AcceptLanguage": "jp"}), 400, "InvalidParametersException")
	// Duplicate product names make a name lookup ambiguous.
	h.scOK("CreateProduct", scProductInput("app", "dup"))
	scWant(t, h.sc("DescribeProductAsAdmin", map[string]any{"Name": "app"}), 400, "InvalidParametersException")
	// UpdateProduct changes fields and tags and keeps the rest.
	updated := h.scOK("UpdateProduct", map[string]any{"Id": product, "Owner": "New", "AddTags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	if scText(t, updated, "ProductViewDetail", "ProductViewSummary", "Owner") != "New" || scText(t, updated, "ProductViewDetail", "ProductViewSummary", "Name") != "app" || len(scAt(t, updated, "Tags").([]any)) != 1 {
		t.Fatalf("update %v", updated)
	}
	removed := h.scOK("UpdateProduct", map[string]any{"Id": product, "RemoveTags": []any{"k"}})
	if len(scAt(t, removed, "Tags").([]any)) != 0 {
		t.Fatalf("RemoveTags %v", removed)
	}
}

func TestServiceCatalogQuotas(t *testing.T) {
	h, _ := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	for i := 1; i < scVersionsPerProduct; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_artifacts(region,product,id,name,description,template_url,template,active,guidance,created_ms) VALUES('us-east-1','%s','pa-fill%d','','','u','{}',1,'DEFAULT',0)", product, i))
	}
	scWant(t, h.sc("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "over", "Parameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}}), 400, "LimitExceededException")
	for i := h.scCount("aws_sc_products"); i < scProductsPerRegion; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_products(region,id,view_id,name,document,tags,created_ms) VALUES('us-east-1','prod-fill%d','v','n','{\"Owner\":\"o\"}','[]',0)", i))
	}
	scWant(t, h.sc("CreateProduct", scProductInput("over", "over")), 400, "LimitExceededException")
	// Tokyo is a separate Region with its own count.
	if r := h.scAs("ap-northeast-1", "", "CreateProduct", map[string]any{"Name": "t", "Owner": "o", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": "t",
		"ProvisioningArtifactParameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://tokyo.s3.ap-northeast-1.amazonaws.com/app.json"}}}); r.status != 200 {
		t.Fatalf("Tokyo %d %s", r.status, r.raw)
	}
	portfolioARN := "arn:aws:catalog:us-east-1:000000000000:portfolio/" + portfolio
	for i := 1; i < scProductsPerPortfolio; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_portfolio_products(region,portfolio,product,path_id) VALUES('us-east-1','%s','prod-fill%d','lpv3-fill%d')", portfolioARN, i, i))
	}
	scWant(t, h.sc("AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": "prod-fill200"}), 400, "LimitExceededException")
	for i := 0; i < scPatternsPerPortfolio; i++ {
		h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": fmt.Sprintf("arn:aws:iam:::role/p%d*", i), "PrincipalType": "IAM_PATTERN"})
	}
	scWant(t, h.sc("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/q*", "PrincipalType": "IAM_PATTERN"}), 400, "LimitExceededException")
	for i := h.scCount("aws_sc_principals"); i < scPrincipalsPerPortfol; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_principals(portfolio,principal_arn,principal_type) VALUES('%s','arn:aws:iam::000000000000:role/r%d','IAM')", portfolioARN, i))
	}
	scWant(t, h.sc("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/last", "PrincipalType": "IAM"}), 400, "LimitExceededException")
	// An existing association is accepted again without counting twice.
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/alice", "PrincipalType": "IAM"})
	for i := 0; i < scProvisionedPerRegion; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_provisioned(region,id,name,owner,product,artifact,path_id,status,status_message,stack_id,token,fingerprint,tags,created_ms,last_record,last_provisioning_record,last_success_record) VALUES('us-east-1','pp-fill%d','fill%d','x','%s','%s','p','AVAILABLE','','','tok%d','f','[]',0,'r','r','r')", i, i, product, artifact, i))
	}
	scWant(t, h.scProvisionAs("alice", product, artifact, "over"), 400, "InvalidParametersException")
	if h.scCount("aws_sc_records") != 0 {
		t.Fatal("a refused provisioning stored a record")
	}
}

func TestServiceCatalogRecordRetentionBound(t *testing.T) {
	h, _ := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	for i := 0; i < scRecordsPerRegion; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_records(region,id,record_type,status,pp_id,pp_name,product,artifact,path_id,errors,tags,created_ms,updated_ms) VALUES('us-east-1','rec-old%04d','PROVISION_PRODUCT','SUCCEEDED','pp-gone','gone','p','a','l','[]','[]',0,0)", i))
	}
	if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
		t.Fatal(r.raw)
	}
	if n := h.scCount("aws_sc_records"); n != scRecordsPerRegion {
		t.Fatalf("records %d", n)
	}
	scWant(t, h.sc("DescribeRecord", map[string]any{"Id": "rec-old0000"}), 400, "ResourceNotFoundException")
	h.scOK("DescribeRecord", map[string]any{"Id": "rec-old0001"})
	// Older records of a live provisioned product are removed like any other;
	// the records it names as its last ones are kept.
	inject(t, h.db, "UPDATE aws_sc_records SET pp_id=(SELECT id FROM aws_sc_provisioned) WHERE id LIKE 'rec-old%'")
	last := scText(t, h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"}), "ProvisionedProductDetail", "LastRecordId")
	if r := h.scProvisionAs("alice", product, artifact, "web2"); r.status != 200 {
		t.Fatal(r.raw)
	}
	if n := h.scCount("aws_sc_records"); n != scRecordsPerRegion {
		t.Fatalf("records %d", n)
	}
	h.scOK("DescribeRecord", map[string]any{"Id": last})
}

// A provisioned product whose termination failed names that record as its
// last and last provisioning record, and the earlier provisioning as its last
// successful one: pruning keeps all three, so each of them can be described.
func TestServiceCatalogPruningKeepsTheLastSuccessfulRecord(t *testing.T) {
	h, fake := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
		t.Fatal(r.raw)
	}
	fake.deleteErr = &StackFailure{Code: "AccessDenied", Message: "Identity policy does not allow cloudformation:DeleteStack."}
	if r := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "t1"}); scText(t, r, "RecordDetail", "Status") != "FAILED" {
		t.Fatalf("termination %v", r)
	}
	fake.deleteErr = nil
	detail := h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"})
	success := scText(t, detail, "ProvisionedProductDetail", "LastSuccessfulProvisioningRecordId")
	last := scText(t, detail, "ProvisionedProductDetail", "LastRecordId")
	if success == "" || success == last || last != scText(t, detail, "ProvisionedProductDetail", "LastProvisioningRecordId") {
		t.Fatalf("records of the provisioned product %v", detail)
	}
	// Fill the Region to the bound with newer records of a terminated product;
	// the next record removes the oldest one that nothing names.
	for i := h.scCount("aws_sc_records"); i < scRecordsPerRegion; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_sc_records(region,id,record_type,status,pp_id,pp_name,product,artifact,path_id,errors,tags,created_ms,updated_ms) VALUES('us-east-1','rec-fill%04d','PROVISION_PRODUCT','SUCCEEDED','pp-gone','gone','p','a','l','[]','[]',0,0)", i))
	}
	if r := h.scProvisionAs("alice", product, artifact, "web2"); r.status != 200 {
		t.Fatal(r.raw)
	}
	if n := h.scCount("aws_sc_records"); n != scRecordsPerRegion {
		t.Fatalf("records %d", n)
	}
	scWant(t, h.sc("DescribeRecord", map[string]any{"Id": "rec-fill0002"}), 400, "ResourceNotFoundException")
	for _, id := range []string{success, last} {
		h.scOK("DescribeRecord", map[string]any{"Id": id})
	}
}

// Review finding: a caller allowed only servicecatalog:TerminateProvisionedProduct
// whose stack deletion is refused adds a FAILED record per attempt. Repeating
// that past the record bound must not lock the Region: the old attempts are
// removed, and everyone can still provision and terminate.
func TestServiceCatalogRepeatedFailedTerminationsCannotLockTheRegion(t *testing.T) {
	h, fake := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/bob", "PrincipalType": "IAM"})
	if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
		t.Fatal(r.raw)
	}
	fake.deleteErr = &StackFailure{Code: "AccessDenied", Message: "Identity policy does not allow cloudformation:DeleteStack."}
	for i := 0; i < scRecordsPerRegion+5; i++ {
		r := h.scAs("us-east-1", "mallory", "TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": fmt.Sprintf("t%d", i)})
		if r.status != 200 || scText(t, r.body, "RecordDetail", "Status") != "FAILED" {
			t.Fatalf("attempt %d: %d %s", i, r.status, r.raw)
		}
	}
	if n := h.scCount("aws_sc_records"); n != scRecordsPerRegion {
		t.Fatalf("records %d", n)
	}
	fake.deleteErr = nil
	// Another principal provisions; the administrator terminates both, and after a restart too.
	if r := h.scProvisionAs("bob", product, artifact, "other"); r.status != 200 || scText(t, r.body, "RecordDetail", "Status") != "SUCCEEDED" {
		t.Fatalf("provision after the bound: %d %s", r.status, r.raw)
	}
	engine, err := New(h.db, h.engine.cfg, []*Service{serviceCatalog})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	for _, name := range []string{"web", "other"} {
		if r := h.scOK("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": name, "TerminateToken": "end"}); scText(t, r, "RecordDetail", "Status") != "SUCCEEDED" {
			t.Fatalf("terminate %s after the bound: %v", name, r)
		}
	}
}

func TestServiceCatalogPagination(t *testing.T) {
	h, _ := newSCHarness(t)
	portfolio, product, artifact := h.scSetup("alice")
	for i := 0; i < 4; i++ {
		h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": fmt.Sprintf("arn:aws:iam::000000000000:user/u%d", i), "PrincipalType": "IAM"})
	}
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"PortfolioId": portfolio, "PageSize": 2}
		if token != "" {
			input["PageToken"] = token
		}
		page := h.scOK("ListPrincipalsForPortfolio", input)
		for _, p := range scAt(t, page, "Principals").([]any) {
			seen = append(seen, scText(t, p, "PrincipalARN"))
		}
		next, _ := page["NextPageToken"].(string)
		if next == "" {
			if pages != 2 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
		token = next
	}
	if len(seen) != 5 || seen[0] != "arn:aws:iam::000000000000:role/alice" {
		t.Fatalf("principals %v", seen)
	}
	other := scText(t, h.scOK("CreatePortfolio", map[string]any{"DisplayName": "B", "ProviderName": "IT", "IdempotencyToken": "b"}), "PortfolioDetail", "Id")
	first := h.scOK("ListPrincipalsForPortfolio", map[string]any{"PortfolioId": portfolio, "PageSize": 1})
	scWant(t, h.sc("ListPrincipalsForPortfolio", map[string]any{"PortfolioId": other, "PageToken": first["NextPageToken"]}), 400, "InvalidParametersException")
	scWant(t, h.sc("ListPrincipalsForPortfolio", map[string]any{"PortfolioId": portfolio, "PageToken": "garbage"}), 400, "InvalidParametersException")

	for i := 0; i < 3; i++ {
		id := scText(t, h.scOK("CreateProduct", scProductInput(fmt.Sprintf("p%d", i), fmt.Sprintf("q%d", i))), "ProductViewDetail", "ProductViewSummary", "ProductId")
		if i < 2 {
			h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": other, "ProductId": id})
		}
	}
	all := h.scOK("SearchProductsAsAdmin", map[string]any{"PageSize": 3})
	rest := h.scOK("SearchProductsAsAdmin", map[string]any{"PageSize": 3, "PageToken": all["NextPageToken"]})
	inOther := h.scOK("SearchProductsAsAdmin", map[string]any{"PortfolioId": other})
	if len(scAt(t, all, "ProductViewDetails").([]any)) != 3 || len(scAt(t, rest, "ProductViewDetails").([]any)) != 1 || rest["NextPageToken"] != nil || len(scAt(t, inOther, "ProductViewDetails").([]any)) != 2 {
		t.Fatalf("search pages %v %v %v", all, rest, inOther)
	}
	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": other, "ProductId": product})
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": other, "PrincipalARN": "arn:aws:iam::000000000000:role/alice", "PrincipalType": "IAM"})
	pf := h.scOK("ListPortfoliosForProduct", map[string]any{"ProductId": product, "PageSize": 1})
	pf2 := h.scOK("ListPortfoliosForProduct", map[string]any{"ProductId": product, "PageSize": 1, "PageToken": pf["NextPageToken"]})
	if scText(t, scAt(t, pf, "PortfolioDetails").([]any)[0], "Id") != portfolio || scText(t, scAt(t, pf2, "PortfolioDetails").([]any)[0], "DisplayName") != "B" || pf2["NextPageToken"] != nil {
		t.Fatalf("portfolios for product %v %v", pf, pf2)
	}
	lp := h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product, "PageSize": 1})
	lp2 := h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product, "PageSize": 1, "PageToken": lp.body["NextPageToken"]})
	if len(scAt(t, lp2.body, "LaunchPathSummaries").([]any)) != 1 || lp2.body["NextPageToken"] != nil || scText(t, scAt(t, lp2.body, "LaunchPathSummaries").([]any)[0], "Name") != "B" {
		t.Fatalf("launch path pages %s %s", lp.raw, lp2.raw)
	}
	// A token of one operation does not continue another.
	scWant(t, h.sc("ListPortfoliosForProduct", map[string]any{"ProductId": product, "PageToken": lp.body["NextPageToken"]}), 400, "InvalidParametersException")
	scWant(t, h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product, "PageToken": pf["NextPageToken"]}), 400, "InvalidParametersException")
	path := scText(t, scAt(t, lp.body, "LaunchPathSummaries").([]any)[0], "Id")
	for i := 0; i < 3; i++ {
		h.scAs("us-east-1", "alice", "ProvisionProduct", map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "PathId": path, "ProvisionedProductName": fmt.Sprintf("w%d", i), "ProvisionToken": fmt.Sprintf("w%d", i)})
	}
	scan := h.scAs("us-east-1", "alice", "ScanProvisionedProducts", map[string]any{"PageSize": 2})
	scan2 := h.scAs("us-east-1", "alice", "ScanProvisionedProducts", map[string]any{"PageSize": 2, "PageToken": scan.body["NextPageToken"]})
	if len(scAt(t, scan.body, "ProvisionedProducts").([]any)) != 2 || len(scAt(t, scan2.body, "ProvisionedProducts").([]any)) != 1 || scan2.body["NextPageToken"] != nil {
		t.Fatalf("scan pages %s %s", scan.raw, scan2.raw)
	}
	// A User-level token does not continue an Account-level scan.
	scWant(t, h.scAs("us-east-1", "alice", "ScanProvisionedProducts", map[string]any{"PageToken": scan.body["NextPageToken"], "AccessLevelFilter": map[string]any{"Key": "Account", "Value": "self"}}), 400, "InvalidParametersException")
}

func TestServiceCatalogRegionsAreIsolated(t *testing.T) {
	h, _ := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	h.scProvisionAs("alice", product, artifact, "web")
	tokyo := func(op string, input map[string]any) reply { return h.scAs("ap-northeast-1", "alice", op, input) }
	scWant(t, tokyo("DescribeProductAsAdmin", map[string]any{"Id": product}), 400, "ResourceNotFoundException")
	scWant(t, tokyo("DescribeProvisionedProduct", map[string]any{"Name": "web"}), 400, "ResourceNotFoundException")
	if n := len(scAt(t, tokyo("SearchProductsAsAdmin", map[string]any{}).body, "ProductViewDetails").([]any)); n != 0 {
		t.Fatalf("Tokyo lists %d products", n)
	}
	// A template URL may not name another Region.
	r := tokyo("CreateProduct", map[string]any{"Name": "t", "Owner": "o", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": "t1",
		"ProvisioningArtifactParameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://templates.s3.us-east-1.amazonaws.com/app.json"}}})
	scWant(t, r, 400, "InvalidParametersException")
	// The provisioned product name is unique for the account, across Regions.
	tokyoProduct := scText(t, tokyo("CreateProduct", map[string]any{"Name": "t", "Owner": "o", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": "t2",
		"ProvisioningArtifactParameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://tokyo.s3.amazonaws.com/app.json"}}}).body, "ProductViewDetail", "ProductViewSummary", "ProductId")
	tokyoArtifact := scText(t, scAt(t, tokyo("ListProvisioningArtifacts", map[string]any{"ProductId": tokyoProduct}).body, "ProvisioningArtifactDetails").([]any)[0], "Id")
	scWant(t, h.scAs("ap-northeast-1", "", "ProvisionProduct", map[string]any{"ProductId": tokyoProduct, "ProvisioningArtifactId": tokyoArtifact, "ProvisionedProductName": "web", "ProvisionToken": "tk"}), 400, "ResourceNotFoundException")
}

func TestServiceCatalogStateSurvivesRestartAndLoadsPreviousPortfolioRows(t *testing.T) {
	h, _ := newSCHarness(t)
	// A portfolio row exactly as the previous release (generic portfolio
	// operations only, no aws_sc_* tables in use) wrote it.
	old := "port-qx80o9zf40pyd"
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('servicecatalog','us-east-1','portfolio','','port-qx80o9zf40pyd','Legacy',
		'arn:aws:catalog:us-east-1:000000000000:portfolio/port-qx80o9zf40pyd',
		'{"ARN":"arn:aws:catalog:us-east-1:000000000000:portfolio/port-qx80o9zf40pyd","CreatedTime":"2026-11-06T12:00:00Z","DisplayName":"Legacy","Id":"port-qx80o9zf40pyd","ProviderName":"IT"}',
		'{"k":"v"}',1,1)`)
	restart := func() {
		engine, err := New(h.db, h.engine.cfg, []*Service{serviceCatalog})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		h.scInstall()
	}
	restart()
	described := h.scOK("DescribePortfolio", map[string]any{"Id": old})
	if scText(t, described, "PortfolioDetail", "DisplayName") != "Legacy" || len(scAt(t, described, "Tags").([]any)) != 1 {
		t.Fatalf("legacy portfolio %v", described)
	}
	created := h.scOK("CreateProduct", scProductInput("app", "t1"))
	product := scText(t, created, "ProductViewDetail", "ProductViewSummary", "ProductId")
	artifact := scText(t, created, "ProvisioningArtifactDetail", "Id")
	h.scOK("AssociateProductWithPortfolio", map[string]any{"PortfolioId": old, "ProductId": product})
	h.scOK("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": old, "PrincipalARN": "arn:aws:iam::000000000000:role/alice", "PrincipalType": "IAM"})
	if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
		t.Fatal(r.raw)
	}
	restart()
	if scText(t, h.scOK("DescribeProvisionedProduct", map[string]any{"Name": "web"}), "ProvisionedProductDetail", "Status") != "AVAILABLE" {
		t.Fatal("provisioned product lost on restart")
	}
	if n := len(scAt(t, h.scAs("us-east-1", "alice", "ListLaunchPaths", map[string]any{"ProductId": product}).body, "LaunchPathSummaries").([]any)); n != 1 {
		t.Fatalf("launch paths after restart %d", n)
	}
	scWant(t, h.sc("DeletePortfolio", map[string]any{"Id": old}), 400, "ResourceInUseException")
}

func TestServiceCatalogDamagedRowsFailWithoutChange(t *testing.T) {
	h, _ := newSCHarness(t)
	_, product, artifact := h.scSetup("alice")
	h.scProvisionAs("alice", product, artifact, "web")
	inject(t, h.db, "UPDATE aws_sc_provisioned SET status='BROKEN'")
	if r := h.sc("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "x"}); r.status != 500 {
		t.Fatalf("damaged provisioned product %d %s", r.status, r.raw)
	}
	inject(t, h.db, "UPDATE aws_sc_artifacts SET guidance='OTHER'")
	if r := h.sc("ListProvisioningArtifacts", map[string]any{"ProductId": product}); r.status != 500 {
		t.Fatalf("damaged artifact %d", r.status)
	}
	inject(t, h.db, "UPDATE aws_sc_products SET document='['")
	if r := h.sc("DescribeProductAsAdmin", map[string]any{"Id": product}); r.status != 500 {
		t.Fatalf("damaged product %d", r.status)
	}
	var status string
	if err := h.db.QueryRow("SELECT status FROM aws_sc_provisioned").Scan(&status); err != nil || status != "BROKEN" {
		t.Fatalf("damaged row was changed: %s %v", status, err)
	}
}

func TestServiceCatalogConcurrentRequestsDoNotFail(t *testing.T) {
	h, fake := newSCHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	portfolio, product, artifact := h.scSetup("alice")
	var wg sync.WaitGroup
	results := make(chan reply, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			results <- h.scProvisionAs("alice", product, artifact, fmt.Sprintf("c%d", i%10))
		}(i)
		go func(i int) {
			defer wg.Done()
			results <- h.sc("AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": fmt.Sprintf("arn:aws:iam::000000000000:role/r%d", i%5), "PrincipalType": "IAM"})
		}(i)
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.status >= 500 {
			t.Fatalf("concurrent request failed: %d %s", r.status, r.raw)
		}
	}
	if h.scCount("aws_sc_provisioned") != 10 || len(fake.created) != 10 || h.scCount("aws_sc_principals") != 6 {
		t.Fatalf("provisioned %d stacks %d principals %d", h.scCount("aws_sc_provisioned"), len(fake.created), h.scCount("aws_sc_principals"))
	}
	var wg2 sync.WaitGroup
	terminated := make(chan reply, 10)
	for i := 0; i < 10; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			terminated <- h.sc("TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "c0", "TerminateToken": "x"})
		}()
	}
	wg2.Wait()
	close(terminated)
	succeeded := 0
	for r := range terminated {
		if r.status >= 500 {
			t.Fatalf("concurrent termination %d %s", r.status, r.raw)
		}
		if r.status == 200 && scText(t, r.body, "RecordDetail", "Status") == "SUCCEEDED" {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d terminations succeeded", succeeded)
	}
}

func TestServiceCatalogHandWrittenPatterns(t *testing.T) {
	q := &request{region: "us-east-1"}
	for raw, ok := range map[string]bool{
		"https://templates.s3.amazonaws.com/app.json":               true,
		"https://templates.s3.us-east-1.amazonaws.com/dir/app.yaml": true,
		"https://templates.s3-us-east-1.amazonaws.com/app.json":     true,
		"https://s3.amazonaws.com/templates/app.json":               true,
		"https://s3.us-east-1.amazonaws.com/templates/app.json":     true,
		"https://templates.s3.us-west-2.amazonaws.com/app.json":     false,
		"https://templates.s3.amazonaws.com:443/app.json":           false,
		"https://user@templates.s3.amazonaws.com/app.json":          false,
		"https://templates.s3.amazonaws.com/app.json#x":             false,
		"https://templates.s3.amazonaws.com/":                       false,
		"https://templates.example.com/app.json":                    false,
		"https://templates.s3.amazonaws.com.evil.example/app.json":  false,
		"https://s3.amazonaws.com/ab/app.json":                      false,
		"https://s3.amazonaws.com/-bucket/app.json":                 false,
		"ftp://templates.s3.amazonaws.com/app.json":                 false,
		"https://templates.s3.us-east-1x.amazonaws.com/app.json":    false,
		"https://templates.s3.amazonaws.com/app.json?versionId=1":   false,
		"https://templates.s3.amazonaws.com/app.json?":              false,
	} {
		if _, _, err := q.scTemplateLocation(raw); (err == nil) != ok {
			t.Errorf("%s: accepted=%v", raw, err == nil)
		}
	}
	for arn, ok := range map[string]bool{
		"arn:aws:iam::000000000000:role/a":      true,
		"arn:aws:iam::000000000000:user/path/a": true,
		"arn:aws:iam::000000000000:group/g":     true,
		"arn:aws:iam::00000000000:role/a":       false,
		"arn:aws:iam::000000000000:policy/a":    false,
		"arn:aws-cn:iam::000000000000:role/a":   false,
		"arn:aws:iam::000000000000:role/":       false,
		"arn:aws:iam::000000000000:role/a b":    false,
		"arn:aws:iam:::role/a":                  false,
		"xarn:aws:iam::000000000000:role/a":     false,
	} {
		if (scPrincipalARN(arn, "IAM") == nil) != ok {
			t.Errorf("IAM %s accepted=%v", arn, !ok)
		}
	}
	for arn, ok := range map[string]bool{
		"arn:aws:iam:::role/a*":             true,
		"arn:aws:iam:::user/*":              true,
		"arn:aws:iam::000000000000:role/a*": false,
		"arn:aws:iam:::instance-profile/a":  false,
	} {
		if (scPrincipalARN(arn, "IAM_PATTERN") == nil) != ok {
			t.Errorf("IAM_PATTERN %s accepted=%v", arn, !ok)
		}
	}
	h, _ := newSCHarness(t)
	in := scProductInput("app", "sp")
	in["ProvisioningArtifactParameters"].(map[string]any)["Name"] = "v\t1"
	scWant(t, h.sc("CreateProduct", in), 400, "InvalidParametersException")
}

// scSweep builds a fresh engine on db with one product in one portfolio that
// grants alice, and returns the request under test.
func scSweep(op, principal string, input func(product, artifact, portfolio string) map[string]any, prepare func(h *harness, product, artifact, portfolio string)) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
		engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{serviceCatalog})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		h.scInstall()
		portfolio, product, artifact := h.scSetup("alice")
		if prepare != nil {
			prepare(h, product, artifact, portfolio)
		}
		body, _ := json.Marshal(input(product, artifact, portfolio))
		return func(ctx context.Context) error {
			req := httptest.NewRequest("POST", "/", bytes.NewReader(body)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "AWS242ServiceCatalogService."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			req.Header.Set("X-Simulator-Principal", principal)
			sign(req, "servicecatalog", "us-east-1")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			if recorder.Code != 200 || strings.Contains(recorder.Body.String(), `"FAILED"`) {
				return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
			}
			return nil
		}
	}
}

func TestServiceCatalogWritesAreAtomicUnderStorageFaults(t *testing.T) {
	url := map[string]any{"Info": map[string]any{"LoadTemplateFromURL": scTemplateURL}}
	addVersion := func(h *harness, product, _, _ string) {
		h.scOK("CreateProvisioningArtifact", map[string]any{"ProductId": product, "IdempotencyToken": "v2", "Parameters": url})
	}
	detach := func(h *harness, product, _, portfolio string) {
		h.scOK("DisassociateProductFromPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
		h.scOK("DisassociatePrincipalFromPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/alice"})
	}
	cases := map[string]func(t *testing.T, db *sql.DB) func(context.Context) error{
		"CreateProduct": scSweep("CreateProduct", "simulator-admin", func(_, _, _ string) map[string]any { return scProductInput("second", "t2") }, nil),
		"CreateProvisioningArtifact": scSweep("CreateProvisioningArtifact", "simulator-admin", func(product, _, _ string) map[string]any {
			return map[string]any{"ProductId": product, "IdempotencyToken": "v3", "Parameters": url}
		}, nil),
		"UpdateProduct": scSweep("UpdateProduct", "simulator-admin", func(product, _, _ string) map[string]any {
			return map[string]any{"Id": product, "Owner": "x", "AddTags": []any{map[string]any{"Key": "k", "Value": "v"}}}
		}, nil),
		"UpdateProvisioningArtifact": scSweep("UpdateProvisioningArtifact", "simulator-admin", func(product, artifact, _ string) map[string]any {
			return map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "Name": "v9", "Description": "d", "Active": false}
		}, nil),
		"DeleteProvisioningArtifact": scSweep("DeleteProvisioningArtifact", "simulator-admin", func(product, artifact, _ string) map[string]any {
			return map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact}
		}, addVersion),
		"AssociatePrincipalWithPortfolio": scSweep("AssociatePrincipalWithPortfolio", "simulator-admin", func(_, _, portfolio string) map[string]any {
			return map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam:::role/b*", "PrincipalType": "IAM_PATTERN"}
		}, nil),
		"AssociateProductWithPortfolio": scSweep("AssociateProductWithPortfolio", "simulator-admin", func(product, _, portfolio string) map[string]any {
			return map[string]any{"PortfolioId": portfolio, "ProductId": product}
		}, func(h *harness, product, _, portfolio string) {
			h.scOK("DisassociateProductFromPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": product})
		}),
		"DeleteProduct":   scSweep("DeleteProduct", "simulator-admin", func(product, _, _ string) map[string]any { return map[string]any{"Id": product} }, detach),
		"DeletePortfolio": scSweep("DeletePortfolio", "simulator-admin", func(_, _, portfolio string) map[string]any { return map[string]any{"Id": portfolio} }, detach),
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

// A provisioning request spans two transactions around the stack request.
// A storage failure is reported, and the provisioned product is never left
// AVAILABLE without a SUCCEEDED record.
func TestServiceCatalogProvisioningReportsStorageFaults(t *testing.T) {
	for _, op := range []string{"ProvisionProduct", "TerminateProvisionedProduct"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, scSweep(op, "alice", func(product, artifact, _ string) map[string]any {
				if op == "ProvisionProduct" {
					return map[string]any{"ProductId": product, "ProvisioningArtifactId": artifact, "ProvisionedProductName": "web2", "ProvisionToken": "web2"}
				}
				return map[string]any{"ProvisionedProductName": "web", "TerminateToken": "x"}
			}, func(h *harness, product, artifact, _ string) {
				if r := h.scProvisionAs("alice", product, artifact, "web"); r.status != 200 {
					h.t.Fatal(r.raw)
				}
			}))
		})
	}
}
