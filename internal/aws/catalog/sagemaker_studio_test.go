package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// sageMakerIn sends one SageMaker JSON operation in the given Region.
func sageMakerIn(h *harness, region, op string, input any) reply {
	h.t.Helper()
	b := h.binding("sagemaker")
	data, err := json.Marshal(input)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return h.do(req)
}

func sageMakerRows(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT kind,name,document FROM aws_catalog_resources WHERE service='sagemaker' AND kind IN ('project','domain') ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var kind, name, doc string
		if err := rows.Scan(&kind, &name, &doc); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s|%s|%s\n", kind, name, doc)
	}
	return out.String()
}

func domainInput(extra map[string]any) map[string]any {
	in := map[string]any{"DomainName": "studio", "AuthMode": "IAM", "VpcId": "vpc-0a1b2c", "SubnetIds": []any{"subnet-0a1b2c"},
		"DefaultUserSettings": map[string]any{"ExecutionRole": "arn:aws:iam::000000000000:role/studio", "SecurityGroups": []any{"sg-0a1b2c"}}}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

func TestSageMakerProjectWireShapesAndLifecycle(t *testing.T) {
	h := newHarness(t, sageMaker)
	created := h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "Alpha", "ProjectDescription": "first",
		"Tags": []any{map[string]any{"Key": "team", "Value": "ml"}}})
	expect(t, created, 200, "")
	arn := "arn:aws:sagemaker:us-east-1:000000000000:project/Alpha"
	if created.body["ProjectArn"] != arn || !regexp.MustCompile(`^p-[a-z0-9]{12}$`).MatchString(str(created.body["ProjectId"])) || len(created.body) != 2 {
		t.Fatalf("create output %v", created.body)
	}
	got := h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "Alpha"})
	expect(t, got, 200, "")
	if got.body["ProjectStatus"] != "CreateCompleted" || got.body["ProjectId"] != created.body["ProjectId"] || got.body["ProjectDescription"] != "first" || got.body["CreationTime"] == nil {
		t.Fatalf("describe %v", got.body)
	}
	for _, absent := range []string{"ServiceCatalogProvisioningDetails", "ServiceCatalogProvisionedProductDetails", "TemplateProviderDetails", "CreatedBy"} {
		if _, ok := got.body[absent]; ok {
			t.Fatalf("describe invented %s", absent)
		}
	}
	h.now = h.now.Add(time.Hour)
	expect(t, h.json1("sagemaker", "UpdateProject", map[string]any{"ProjectName": "Alpha", "ProjectDescription": "second"}), 200, "")
	updated := h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "Alpha"})
	if updated.body["ProjectDescription"] != "second" || updated.body["CreationTime"] != got.body["CreationTime"] || updated.body["LastModifiedTime"] == got.body["LastModifiedTime"] {
		t.Fatalf("update %v", updated.body)
	}
	tags := h.json1("sagemaker", "ListTags", map[string]any{"ResourceArn": arn})
	if len(tags.body["Tags"].([]any)) != 1 {
		t.Fatalf("tags %v", tags.body)
	}
	expect(t, h.json1("sagemaker", "AddTags", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "stage", "Value": "dev"}}}), 200, "")
	if tags = h.json1("sagemaker", "ListTags", map[string]any{"ResourceArn": arn}); len(tags.body["Tags"].([]any)) != 2 {
		t.Fatalf("tags after AddTags %v", tags.body)
	}
	expect(t, h.json1("sagemaker", "DeleteProject", map[string]any{"ProjectName": "Alpha"}), 200, "")
	expect(t, h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "Alpha"}), 400, "ResourceNotFoundException")
	expect(t, h.json1("sagemaker", "DeleteProject", map[string]any{"ProjectName": "Alpha"}), 400, "ResourceNotFoundException")
	if listed := h.json1("sagemaker", "ListProjects", map[string]any{}).body["ProjectSummaryList"].([]any); len(listed) != 0 {
		t.Fatalf("deleted project listed: %v", listed)
	}
}

func TestSageMakerProjectRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, sageMaker)
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "kept"}), 200, "")
	before := sageMakerRows(t, h)
	provisioning := map[string]any{"ProductId": "prod-1"}
	cases := []struct {
		op    string
		input map[string]any
		want  int
		code  string
	}{
		{"CreateProject", map[string]any{"ProjectName": "p1", "ServiceCatalogProvisioningDetails": provisioning}, 400, "ValidationException"},
		{"CreateProject", map[string]any{"ProjectName": "p1", "TemplateProviders": []any{map[string]any{"CfnTemplateProvider": map[string]any{"TemplateURL": "https://example.com/t", "RoleARN": "arn:aws:iam::000000000000:role/r"}}}}, 400, "ValidationException"},
		{"CreateProject", map[string]any{"ProjectName": "bad_name"}, 400, "ValidationException"},
		{"CreateProject", map[string]any{"ProjectName": strings.Repeat("a", 33)}, 400, "ValidationException"},
		{"CreateProject", map[string]any{}, 400, "ValidationException"},
		{"CreateProject", map[string]any{"ProjectName": "kept"}, 400, "ConflictException"},
		{"UpdateProject", map[string]any{"ProjectName": "kept", "ServiceCatalogProvisioningUpdateDetails": provisioning}, 400, "ValidationException"},
		{"UpdateProject", map[string]any{"ProjectName": "kept", "TemplateProvidersToUpdate": []any{}}, 400, "ValidationException"},
		{"UpdateProject", map[string]any{"ProjectName": "kept", "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}, 400, "ValidationException"},
		{"UpdateProject", map[string]any{"ProjectName": "missing", "ProjectDescription": "x"}, 400, "ResourceNotFoundException"},
		{"ListProjects", map[string]any{"NameContains": "k"}, 400, "ValidationException"},
		{"ListProjects", map[string]any{"SortBy": "Name"}, 400, "ValidationException"},
		{"ListProjects", map[string]any{"MaxResults": 0}, 400, "ValidationException"},
		{"ListProjects", map[string]any{"NextToken": "forged"}, 400, ""},
	}
	for _, c := range cases {
		r := h.json1("sagemaker", c.op, c.input)
		if r.status != c.want || c.code != "" && r.code() != c.code {
			t.Fatalf("%s %v: got %d %s %s", c.op, c.input, r.status, r.code(), r.raw)
		}
		if after := sageMakerRows(t, h); after != before {
			t.Fatalf("%s %v changed state:\n%s\n%s", c.op, c.input, before, after)
		}
	}
}

func TestSageMakerDomainWireShapesAndLifecycle(t *testing.T) {
	h := newHarness(t, sageMaker)
	created := h.json1("sagemaker", "CreateDomain", domainInput(map[string]any{"AppNetworkAccessType": "VpcOnly", "AppSecurityGroupManagement": "Customer", "TagPropagation": "DISABLED",
		"Tags": []any{map[string]any{"Key": "team", "Value": "ml"}}}))
	expect(t, created, 200, "")
	id := str(created.body["DomainId"])
	if !regexp.MustCompile(`^d-[a-z0-9]{12}$`).MatchString(id) || created.body["DomainArn"] != "arn:aws:sagemaker:us-east-1:000000000000:domain/"+id {
		t.Fatalf("create output %v", created.body)
	}
	if _, url := created.body["Url"]; url {
		t.Fatal("no Studio is served, so no Url may be returned")
	}
	got := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id})
	expect(t, got, 200, "")
	for member, want := range map[string]string{"DomainName": "studio", "AuthMode": "IAM", "VpcId": "vpc-0a1b2c", "Status": "InService", "AppNetworkAccessType": "VpcOnly", "AppSecurityGroupManagement": "Customer"} {
		if got.body[member] != want {
			t.Fatalf("%s = %v", member, got.body[member])
		}
	}
	for _, absent := range []string{"Url", "HomeEfsFileSystemId", "SingleSignOnApplicationArn", "SecurityGroupIdForDomainBoundary", "FailureReason"} {
		if _, ok := got.body[absent]; ok {
			t.Fatalf("describe invented %s", absent)
		}
	}
	h.now = h.now.Add(time.Hour)
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "SubnetIds": []any{"subnet-0d4e5f"},
		"DefaultUserSettings": map[string]any{"ExecutionRole": "arn:aws:iam::000000000000:role/next"}}), 200, "")
	updated := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id})
	if s := updated.body["SubnetIds"].([]any); len(s) != 1 || s[0] != "subnet-0d4e5f" || updated.body["LastModifiedTime"] == got.body["LastModifiedTime"] || updated.body["VpcId"] != "vpc-0a1b2c" {
		t.Fatalf("update %v", updated.body)
	}
	if listed := h.json1("sagemaker", "ListDomains", map[string]any{}).body["Domains"].([]any); len(listed) != 1 || listed[0].(map[string]any)["DomainId"] != id {
		t.Fatalf("list %v", listed)
	}
	if tags := h.json1("sagemaker", "ListTags", map[string]any{"ResourceArn": str(created.body["DomainArn"])}); len(tags.body["Tags"].([]any)) != 1 {
		t.Fatalf("tags %v", tags.body)
	}
	expect(t, h.json1("sagemaker", "DeleteDomain", map[string]any{"DomainId": id, "RetentionPolicy": map[string]any{"HomeEfsFileSystem": "Delete"}}), 200, "")
	expect(t, h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id}), 400, "ResourceNotFound")
	expect(t, h.json1("sagemaker", "DeleteDomain", map[string]any{"DomainId": id}), 400, "ResourceNotFound")
}

func TestSageMakerDomainRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, sageMaker)
	made := h.json1("sagemaker", "CreateDomain", domainInput(nil))
	expect(t, made, 200, "")
	id := str(made.body["DomainId"])
	before := sageMakerRows(t, h)
	unsupportedSettings := func(member string) map[string]any {
		return map[string]any{"DefaultUserSettings": map[string]any{member: map[string]any{}}}
	}
	cases := []struct {
		op    string
		input map[string]any
		code  string
	}{
		{"CreateDomain", domainInput(map[string]any{"AuthMode": "SSO"}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"AuthMode": "OTHER"}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"DomainSettings": map[string]any{}}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"DefaultSpaceSettings": map[string]any{}}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"KmsKeyId": "key-1"}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"HomeEfsFileSystemKmsKeyId": "key-1"}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"TagPropagation": "ENABLED"}), "ValidationException"},
		{"CreateDomain", domainInput(unsupportedSettings("JupyterLabAppSettings")), "ValidationException"},
		{"CreateDomain", domainInput(unsupportedSettings("CanvasAppSettings")), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"SubnetIds": []any{}}), "ValidationException"},
		{"CreateDomain", domainInput(map[string]any{"DomainName": "bad_name"}), "ValidationException"},
		{"CreateDomain", map[string]any{"DomainName": "x"}, "ValidationException"},
		{"UpdateDomain", map[string]any{"DomainId": id, "DomainSettingsForUpdate": map[string]any{}}, "ValidationException"},
		{"UpdateDomain", map[string]any{"DomainId": id, "DefaultSpaceSettings": map[string]any{}}, "ValidationException"},
		{"UpdateDomain", map[string]any{"DomainId": id, "TagPropagation": "ENABLED"}, "ValidationException"},
		{"UpdateDomain", map[string]any{"DomainId": id, "DefaultUserSettings": map[string]any{"CodeEditorAppSettings": map[string]any{}}}, "ValidationException"},
		{"UpdateDomain", map[string]any{"DomainId": "d-missing", "VpcId": "vpc-1"}, "ResourceNotFound"},
		{"DeleteDomain", map[string]any{"DomainId": "d-missing"}, "ResourceNotFound"},
		{"DescribeDomain", map[string]any{"DomainId": "bad id"}, "ValidationException"},
	}
	for _, c := range cases {
		if r := h.json1("sagemaker", c.op, c.input); r.status != 400 || r.code() != c.code {
			t.Fatalf("%s %v: got %d %s %s", c.op, c.input, r.status, r.code(), r.raw)
		}
		if after := sageMakerRows(t, h); after != before {
			t.Fatalf("%s %v changed state", c.op, c.input)
		}
	}
}

func TestSageMakerStudioPaginationAndRegions(t *testing.T) {
	h := newHarness(t, sageMaker)
	for _, name := range []string{"a1", "a2", "a3"} {
		expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": name}), 200, "")
		expect(t, h.json1("sagemaker", "CreateDomain", domainInput(map[string]any{"DomainName": name})), 200, "")
	}
	names := func(op, key, member string, input map[string]any) []string {
		var seen []string
		for token := ""; ; {
			in := map[string]any{"MaxResults": 2}
			for k, v := range input {
				in[k] = v
			}
			if token != "" {
				in["NextToken"] = token
			}
			r := h.json1("sagemaker", op, in)
			expect(t, r, 200, "")
			page := r.body[key].([]any)
			if len(page) > 2 {
				t.Fatalf("%s page size %d", op, len(page))
			}
			for _, item := range page {
				seen = append(seen, str(item.(map[string]any)[member]))
			}
			if token = str(r.body["NextToken"]); token == "" {
				return seen
			}
		}
	}
	if got := names("ListProjects", "ProjectSummaryList", "ProjectName", nil); strings.Join(got, ",") != "a1,a2,a3" {
		t.Fatalf("projects %v", got)
	}
	if got := names("ListDomains", "Domains", "DomainName", nil); strings.Join(got, ",") != "a1,a2,a3" {
		t.Fatalf("domains %v", got)
	}
	first := h.json1("sagemaker", "ListProjects", map[string]any{"MaxResults": 1})
	token := str(first.body["NextToken"])
	expect(t, h.json1("sagemaker", "ListDomains", map[string]any{"NextToken": token}), 400, "")
	expect(t, sageMakerIn(h, "ap-northeast-1", "ListProjects", map[string]any{"NextToken": token}), 400, "")
	// Regions are isolated for lists, reads, deletes, names and tags.
	if r := sageMakerIn(h, "ap-northeast-1", "ListProjects", map[string]any{}); len(r.body["ProjectSummaryList"].([]any)) != 0 {
		t.Fatalf("Tokyo lists us-east-1 projects: %s", r.raw)
	}
	expect(t, sageMakerIn(h, "ap-northeast-1", "DescribeProject", map[string]any{"ProjectName": "a1"}), 400, "ResourceNotFoundException")
	expect(t, sageMakerIn(h, "ap-northeast-1", "DeleteProject", map[string]any{"ProjectName": "a1"}), 400, "ResourceNotFoundException")
	expect(t, sageMakerIn(h, "ap-northeast-1", "CreateProject", map[string]any{"ProjectName": "a1"}), 200, "")
	foreign := h.json1("sagemaker", "ListDomains", map[string]any{}).body["Domains"].([]any)[0].(map[string]any)
	expect(t, sageMakerIn(h, "ap-northeast-1", "DescribeDomain", map[string]any{"DomainId": foreign["DomainId"]}), 400, "ResourceNotFound")
	expect(t, sageMakerIn(h, "ap-northeast-1", "ListTags", map[string]any{"ResourceArn": foreign["DomainArn"]}), 400, "")
}

func TestSageMakerStudioAuthorizationAndUnsupportedOperations(t *testing.T) {
	h := newHarness(t, sageMaker)
	h.policy.deny["sagemaker:CreateProject"] = true
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "denied"}), 403, "AccessDeniedException")
	// Refusing an unsupported member reads only the request, so it discloses nothing about stored state.
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "denied", "TemplateProviders": []any{}}), 400, "ValidationException")
	delete(h.policy.deny, "sagemaker:CreateProject")
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "kept"}), 200, "")
	arn := "arn:aws:sagemaker:us-east-1:000000000000:project/kept"
	h.policy.deny["sagemaker:DeleteProject "+arn] = true
	expect(t, h.json1("sagemaker", "DeleteProject", map[string]any{"ProjectName": "kept"}), 403, "AccessDeniedException")
	h.policy.deny["sagemaker:DescribeProject arn:aws:sagemaker:us-east-1:000000000000:project/ghost"] = true
	expect(t, h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "ghost"}), 403, "AccessDeniedException")
	// The authorization reference lists no resource type for the list actions, so they are checked against "*".
	h.policy.calls = nil
	expect(t, h.json1("sagemaker", "ListProjects", map[string]any{}), 200, "")
	expect(t, h.json1("sagemaker", "ListDomains", map[string]any{}), 200, "")
	if got := strings.Join(h.policy.calls, ";"); got != "simulator-admin sagemaker:ListProjects *;simulator-admin sagemaker:ListDomains *" {
		t.Fatalf("list authorization %s", got)
	}
	h.policy.deny["sagemaker:ListProjects"] = true
	expect(t, h.json1("sagemaker", "ListProjects", map[string]any{}), 403, "AccessDeniedException")
	h.policy.deny["sagemaker:CreateDomain"] = true
	expect(t, h.json1("sagemaker", "CreateDomain", domainInput(nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "sagemaker:CreateDomain")
	made := h.json1("sagemaker", "CreateDomain", domainInput(nil))
	expect(t, made, 200, "")
	h.policy.deny["sagemaker:UpdateDomain"] = true
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": made.body["DomainId"], "VpcId": "vpc-9"}), 403, "AccessDeniedException")
	h.policy.deny["sagemaker:ListDomains"] = true
	expect(t, h.json1("sagemaker", "ListDomains", map[string]any{}), 403, "AccessDeniedException")
	if got := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": made.body["DomainId"]}); got.body["VpcId"] != "vpc-0a1b2c" {
		t.Fatalf("denied update changed the domain: %v", got.body)
	}
	// Studio users, apps, spaces, presigned URLs and compute are not served.
	for _, op := range []string{"CreateUserProfile", "CreateApp", "CreateSpace", "CreatePresignedDomainUrl", "CreateTrainingJob", "CreateNotebookInstance", "CreateEndpoint"} {
		expect(t, h.json1("sagemaker", op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestSageMakerStudioStateSurvivesRestartAndIgnoresOlderRows(t *testing.T) {
	h := newHarness(t, sageMaker)
	// Rows written by the previous release hold other resource kinds only.
	expect(t, h.json1("sagemaker", "CreateExperiment", map[string]any{"ExperimentName": "old"}), 200, "")
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "durable"}), 200, "")
	made := h.json1("sagemaker", "CreateDomain", domainInput(nil))
	expect(t, made, 200, "")
	reopened, err := New(h.db, h.engine.cfg, []*Service{sageMaker})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if r := h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "durable"}); r.status != 200 || r.body["ProjectStatus"] != "CreateCompleted" {
		t.Fatalf("project after restart: %s", r.raw)
	}
	if r := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": made.body["DomainId"]}); r.status != 200 || r.body["Status"] != "InService" {
		t.Fatalf("domain after restart: %s", r.raw)
	}
	if got := h.json1("sagemaker", "ListProjects", map[string]any{}).body["ProjectSummaryList"].([]any); len(got) != 1 {
		t.Fatalf("older rows leaked into projects: %v", got)
	}
	if got := h.json1("sagemaker", "ListExperiments", map[string]any{}).body["ExperimentSummaries"].([]any); len(got) != 1 {
		t.Fatalf("experiments %v", got)
	}
}

func TestSageMakerStudioConcurrentWritersNeverFail(t *testing.T) {
	h := newHarness(t, sageMaker)
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "shared"}), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan reply, 24)
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			statuses <- h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "shared"})
		}()
		go func(i int) {
			defer wg.Done()
			statuses <- h.json1("sagemaker", "UpdateProject", map[string]any{"ProjectName": "shared", "ProjectDescription": fmt.Sprint(i)})
		}(i)
		go func() {
			defer wg.Done()
			statuses <- h.json1("sagemaker", "ListProjects", map[string]any{})
		}()
	}
	wg.Wait()
	close(statuses)
	for r := range statuses {
		if r.status >= 500 {
			t.Fatalf("concurrent request failed: %s", r.raw)
		}
	}
}
