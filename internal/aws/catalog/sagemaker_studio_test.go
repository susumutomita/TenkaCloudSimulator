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
	// Studio users, apps, spaces, presigned URLs, processing and transform jobs and notebooks are not served.
	for _, op := range []string{"CreateUserProfile", "CreateApp", "CreateSpace", "CreatePresignedDomainUrl", "CreateProcessingJob", "CreateNotebookInstance", "CreateTransformJob"} {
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

// A project is looked up by its name and a domain by its ID only: another
// resource whose name equals this one's ID must never be reached.
func TestSageMakerStudioLookupsUseOnlyTheOfficialIdentifier(t *testing.T) {
	h := newHarness(t, sageMaker)
	alpha := h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "Alpha"})
	expect(t, alpha, 200, "")
	shadow := str(alpha.body["ProjectId"])
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": shadow}), 200, "")
	// The ID of Alpha is not a project name, so Alpha cannot be reached through it.
	got := h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": shadow})
	expect(t, got, 200, "")
	if got.body["ProjectName"] != shadow || got.body["ProjectArn"] == alpha.body["ProjectArn"] {
		t.Fatalf("name lookup returned another project: %v", got.body)
	}
	expect(t, h.json1("sagemaker", "UpdateProject", map[string]any{"ProjectName": shadow, "ProjectDescription": "shadow"}), 200, "")
	expect(t, h.json1("sagemaker", "DeleteProject", map[string]any{"ProjectName": shadow}), 200, "")
	if r := h.json1("sagemaker", "DescribeProject", map[string]any{"ProjectName": "Alpha"}); r.status != 200 || r.body["ProjectDescription"] != nil {
		t.Fatalf("deleting by a colliding name touched Alpha: %s", r.raw)
	}
	expect(t, h.json1("sagemaker", "DeleteProject", map[string]any{"ProjectName": shadow}), 400, "ResourceNotFoundException")
	// A project named like a domain ID does not make the domain reachable by name.
	made := h.json1("sagemaker", "CreateDomain", domainInput(map[string]any{"DomainName": "d-shadow"}))
	expect(t, made, 200, "")
	for _, op := range []string{"DescribeDomain", "DeleteDomain"} {
		expect(t, h.json1("sagemaker", op, map[string]any{"DomainId": "d-shadow"}), 400, "ResourceNotFound")
	}
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": "d-shadow", "SubnetIds": []any{"subnet-9"}}), 400, "ResourceNotFound")
	expect(t, h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": made.body["DomainId"]}), 200, "")
}

func TestSageMakerDomainVPCRules(t *testing.T) {
	h := newHarness(t, sageMaker)
	bare := map[string]any{"DomainName": "bare", "AuthMode": "IAM", "DefaultUserSettings": map[string]any{}}
	vpcOnly := map[string]any{"DomainName": "vpc", "AuthMode": "IAM", "AppNetworkAccessType": "VpcOnly", "DefaultUserSettings": map[string]any{}}
	before := sageMakerRows(t, h)
	expect(t, h.json1("sagemaker", "CreateDomain", vpcOnly), 400, "ValidationException")
	vpcOnly["VpcId"] = "vpc-1"
	expect(t, h.json1("sagemaker", "CreateDomain", vpcOnly), 400, "ValidationException")
	if sageMakerRows(t, h) != before {
		t.Fatal("a refused VpcOnly domain was stored")
	}
	// PublicInternetOnly (the default) may omit the VPC settings: the simulator's
	// choice, since the pinned model states it only for Unified Studio domains.
	made := h.json1("sagemaker", "CreateDomain", bare)
	expect(t, made, 200, "")
	id := made.body["DomainId"]
	got := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id})
	if got.body["AppNetworkAccessType"] != "PublicInternetOnly" || got.body["TagPropagation"] != "DISABLED" {
		t.Fatalf("documented defaults missing: %v", got.body)
	}
	// VpcOnly needs a VPC after the update, and a VpcId can be added once.
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "AppNetworkAccessType": "VpcOnly"}), 400, "ValidationException")
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "VpcId": "vpc-1", "SubnetIds": []any{"subnet-1"}, "AppNetworkAccessType": "VpcOnly"}), 200, "")
	got = h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id})
	if got.body["VpcId"] != "vpc-1" || got.body["AppNetworkAccessType"] != "VpcOnly" {
		t.Fatalf("update on a domain created without VPC: %v", got.body)
	}
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "VpcId": "vpc-2"}), 400, "ValidationException")
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "VpcId": "vpc-1"}), 200, "")
	// DefaultUserSettings is replaced as sent, not merged: the stored
	// SecurityGroups are dropped when the update omits them. TagPropagation
	// DISABLED is accepted.
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "DefaultUserSettings": map[string]any{"ExecutionRole": "arn:aws:iam::000000000000:role/a", "SecurityGroups": []any{"sg-1"}}}), 200, "")
	if s := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id}).body["DefaultUserSettings"].(map[string]any); len(s) != 2 || s["SecurityGroups"] == nil {
		t.Fatalf("seeded settings %v", s)
	}
	expect(t, h.json1("sagemaker", "UpdateDomain", map[string]any{"DomainId": id, "TagPropagation": "DISABLED", "DefaultUserSettings": map[string]any{"ExecutionRole": "arn:aws:iam::000000000000:role/b"}}), 200, "")
	if s := h.json1("sagemaker", "DescribeDomain", map[string]any{"DomainId": id}).body["DefaultUserSettings"].(map[string]any); len(s) != 1 || s["ExecutionRole"] != "arn:aws:iam::000000000000:role/b" {
		t.Fatalf("settings must be replaced as sent: %v", s)
	}
}

func TestSageMakerStudioDefaultPageSizeAndLimits(t *testing.T) {
	h := newHarness(t, sageMaker)
	for i := 0; i < 10; i++ {
		expect(t, h.json1("sagemaker", "CreateDomain", domainInput(map[string]any{"DomainName": fmt.Sprintf("d%d", i)})), 200, "")
	}
	// The eleventh domain exceeds the documented limit of ten per Region and changes nothing.
	before := sageMakerRows(t, h)
	expect(t, h.json1("sagemaker", "CreateDomain", domainInput(map[string]any{"DomainName": "eleven"})), 400, "ResourceLimitExceeded")
	expect(t, sageMakerIn(h, "ap-northeast-1", "CreateDomain", domainInput(nil)), 200, "")
	if sageMakerRows(t, h) == before {
		t.Fatal("the other Region has its own limit")
	}
	first := h.json1("sagemaker", "ListDomains", map[string]any{})
	if len(first.body["Domains"].([]any)) != 10 || str(first.body["NextToken"]) != "" {
		t.Fatalf("ten domains fit one page: %s", first.raw)
	}
	// Projects document no default page size, so a list without MaxResults
	// holds up to the simulator's 100.
	for i := 0; i < 12; i++ {
		expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": fmt.Sprintf("p%d", i)}), 200, "")
	}
	if got := h.json1("sagemaker", "ListProjects", map[string]any{}).body["ProjectSummaryList"].([]any); len(got) != 12 {
		t.Fatalf("projects have no documented default page size below the simulator's: %d", len(got))
	}
	if got := h.json1("sagemaker", "ListDomains", map[string]any{"MaxResults": 100}).body["Domains"].([]any); len(got) != 10 {
		t.Fatalf("MaxResults above the default %d", len(got))
	}
	if r := h.json1("sagemaker", "ListDomains", map[string]any{"MaxResults": 101}); r.status != 400 {
		t.Fatalf("MaxResults above the model maximum: %s", r.raw)
	}
}

// ListDomains pages hold 10 domains when MaxResults is absent, the default the
// pinned model documents. The Region's domain limit is also 10, so more rows
// than one page are seeded directly in the store.
func TestSageMakerListDomainsDefaultPageSizeIsTen(t *testing.T) {
	h := newHarness(t, sageMaker)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("d-%012d", i)
		document := fmt.Sprintf(`{"DomainId":%q,"DomainName":"seed%d","DomainArn":"arn:aws:sagemaker:us-east-1:000000000000:domain/%s","Status":"InService"}`, id, i, id)
		if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('sagemaker','us-east-1','domain','',?,?,?,?,'{}',?,1)`,
			id, fmt.Sprintf("seed%d", i), "arn:aws:sagemaker:us-east-1:000000000000:domain/"+id, document, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	first := h.json1("sagemaker", "ListDomains", map[string]any{})
	expect(t, first, 200, "")
	if got := first.body["Domains"].([]any); len(got) != 10 || str(first.body["NextToken"]) == "" {
		t.Fatalf("the default page holds 10 domains and continues: %s", first.raw)
	}
	rest := h.json1("sagemaker", "ListDomains", map[string]any{"NextToken": first.body["NextToken"]})
	expect(t, rest, 200, "")
	if got := rest.body["Domains"].([]any); len(got) != 2 || str(rest.body["NextToken"]) != "" || got[1].(map[string]any)["DomainId"] != "d-000000000011" {
		t.Fatalf("the second page holds the rest: %s", rest.raw)
	}
	if got := h.json1("sagemaker", "ListDomains", map[string]any{"MaxResults": 100}).body["Domains"].([]any); len(got) != 12 {
		t.Fatalf("MaxResults above the default: %d", len(got))
	}
}

func TestSageMakerProjectsLimitAndSortDefaults(t *testing.T) {
	h := newHarness(t, sageMaker)
	expect(t, h.json1("sagemaker", "ListProjects", map[string]any{"SortBy": "CreationTime", "SortOrder": "Ascending"}), 200, "")
	expect(t, h.json1("sagemaker", "ListProjects", map[string]any{"SortBy": "Name"}), 400, "ValidationException")
	expect(t, h.json1("sagemaker", "ListProjects", map[string]any{"SortOrder": "Descending"}), 400, "ValidationException")
	for i := 0; i < 500; i++ {
		if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('sagemaker','us-east-1','project','',?,?,?,'{}','{}',?,1)`,
			fmt.Sprintf("p-%012d", i), fmt.Sprintf("seed%d", i), fmt.Sprintf("arn:aws:sagemaker:us-east-1:000000000000:project/seed%d", i), 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.json1("sagemaker", "CreateProject", map[string]any{"ProjectName": "over"}), 400, "ResourceLimitExceeded")
	expect(t, sageMakerIn(h, "ap-northeast-1", "CreateProject", map[string]any{"ProjectName": "over"}), 200, "")
}

// The published edit forms offer neither the members an update always refuses
// nor members of other resources.
func TestSageMakerUpdateFormsHideRefusedMembers(t *testing.T) {
	h := newHarness(t, sageMaker)
	b := h.binding("sagemaker")
	for _, c := range []struct {
		op, kind string
		hidden   []string
		shown    []string
	}{
		{"UpdateProject", "project", []string{"Tags", "ServiceCatalogProvisioningUpdateDetails", "TemplateProvidersToUpdate"}, []string{"ProjectDescription"}},
		{"UpdateDomain", "domain", []string{"DomainSettingsForUpdate", "DefaultSpaceSettings"}, []string{"SubnetIds", "VpcId", "DefaultUserSettings"}},
	} {
		var op *Op
		for i := range b.spec.Ops {
			if b.spec.Ops[i].Name == c.op {
				op = &b.spec.Ops[i]
			}
		}
		got := strings.Join(b.editable(op, b.spec.resource(c.kind)), ",")
		for _, name := range c.hidden {
			if strings.Contains(got, name) {
				t.Fatalf("%s offers refused member %s: %s", c.op, name, got)
			}
		}
		for _, name := range c.shown {
			if !strings.Contains(got, name) {
				t.Fatalf("%s lost editable member %s: %s", c.op, name, got)
			}
		}
	}
}
