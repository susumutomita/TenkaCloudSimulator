package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const arImage = "public.ecr.aws/docker/library/python:3.12"

func arSource() map[string]any {
	return map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": arImage, "ImageRepositoryType": "ECR_PUBLIC", "ImageConfiguration": map[string]any{"StartCommand": "python3 -c 'serve()'"}}}
}

// arServer stands for the interpreter: visit is what the server program does.
type arServer struct {
	visit func(context.Context, pythonruntime.Invocation) (pythonruntime.Served, error)
}

func (s *arServer) Run(ctx context.Context, in pythonruntime.Invocation) (pythonruntime.Result, error) {
	if err := in.Begin(); err != nil {
		return pythonruntime.Result{}, err
	}
	served, err := s.visit(ctx, in)
	payload, _ := json.Marshal(served)
	return pythonruntime.Result{Payload: payload, Logs: "printed\n"}, err
}

type arHarness struct {
	*harness
	server *arServer
}

// newAppRunnerHarness has services that are healthy.
func newAppRunnerHarness(t *testing.T) arHarness {
	h := arHarness{newHarness(t, appRunner), &arServer{func(context.Context, pythonruntime.Invocation) (pythonruntime.Served, error) {
		return pythonruntime.Served{Healthy: true}, nil
	}}}
	h.engine.cfg.ContainerPython = func(context.Context) (ContainerRunner, error) { return h.server, nil }
	return h
}

func (h arHarness) call(op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return h.json1("apprunner", op, input)
}

func (h arHarness) create(name string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"ServiceName": name, "SourceConfiguration": arSource()}
	for k, v := range extra {
		input[k] = v
	}
	return h.call("CreateService", input)
}

func (h arHarness) must(r reply) map[string]any {
	h.t.Helper()
	expect(h.t, r, 200, "")
	return r.body
}

func (h arHarness) service(name string) (string, string) {
	h.t.Helper()
	body := h.must(h.create(name, nil))
	return str(body["Service"].(map[string]any)["ServiceArn"]), str(body["OperationId"])
}

func (h arHarness) status(arn string) string {
	h.t.Helper()
	return str(h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)["Status"])
}

// settle ends all operations: the worker the deployments, the clock the others.
func (h arHarness) settle() {
	h.t.Helper()
	h.now = h.now.Add(appRunnerWindow + time.Second)
	for worked := true; worked; {
		var err error
		if worked, err = h.engine.deployAppRunner(h.t.Context()); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h arHarness) rows() string {
	h.t.Helper()
	var n, ops int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources WHERE service='apprunner' AND kind='service'), (SELECT count(*) FROM aws_apprunner_operations)").Scan(&n, &ops); err != nil {
		h.t.Fatal(err)
	}
	var tags, document string
	_ = h.db.QueryRow("SELECT COALESCE(group_concat(document||tags),'') FROM aws_catalog_resources WHERE service='apprunner' AND kind='service'").Scan(&document)
	_ = tags
	return fmt.Sprint(n, ops, document)
}

func TestAppRunnerServiceLifecycleOverTheWire(t *testing.T) {
	h := newAppRunnerHarness(t)
	created := h.must(h.create("web-service", map[string]any{
		"InstanceConfiguration": map[string]any{"Cpu": "2 vCPU", "Memory": "4 GB"},
		"Tags":                  []any{map[string]any{"Key": "team", "Value": "a"}},
	}))
	service := created["Service"].(map[string]any)
	arn := str(service["ServiceArn"])
	if !strings.HasPrefix(arn, "arn:aws:apprunner:us-east-1:000000000000:service/web-service/") || len(str(service["ServiceId"])) != 32 {
		t.Fatalf("service identity: %v", service)
	}
	operation := str(created["OperationId"])
	if len(operation) != 36 || service["Status"] != "OPERATION_IN_PROGRESS" || service["ServiceName"] != "web-service" || !strings.HasSuffix(str(service["ServiceUrl"]), ".us-east-1.awsapprunner.com") {
		t.Fatalf("created service: %v", created)
	}
	if _, ok := service["DeletedAt"]; ok {
		t.Fatalf("a live service has no DeletedAt: %v", service)
	}
	// Defaults documented by the official model and pages are filled in.
	source := service["SourceConfiguration"].(map[string]any)
	health := service["HealthCheckConfiguration"].(map[string]any)
	network := service["NetworkConfiguration"].(map[string]any)
	if source["AutoDeploymentsEnabled"] != false || health["Protocol"] != "TCP" || health["Path"] != "/" || fmt.Sprint(health["Interval"], health["Timeout"], health["HealthyThreshold"], health["UnhealthyThreshold"]) != "5215" ||
		network["IpAddressType"] != "IPV4" || network["IngressConfiguration"].(map[string]any)["IsPubliclyAccessible"] != true || network["EgressConfiguration"].(map[string]any)["EgressType"] != "DEFAULT" {
		t.Fatalf("defaults: %v", service)
	}
	scaling := service["AutoScalingConfigurationSummary"].(map[string]any)
	if scaling["AutoScalingConfigurationName"] != "DefaultConfiguration" || scaling["IsDefault"] != true || scaling["HasAssociatedService"] != true || scaling["Status"] != "ACTIVE" {
		t.Fatalf("default scaling configuration: %v", scaling)
	}
	if h.status(arn) != "OPERATION_IN_PROGRESS" {
		t.Fatal("the service must be in progress inside the window")
	}
	expect(t, h.call("PauseService", map[string]any{"ServiceArn": arn}), 400, "InvalidStateException")
	expect(t, h.call("DeleteService", map[string]any{"ServiceArn": arn}), 400, "InvalidStateException")
	listed := h.must(h.call("ListOperations", map[string]any{"ServiceArn": arn}))["OperationSummaryList"].([]any)
	first := listed[0].(map[string]any)
	if len(listed) != 1 || first["Id"] != operation || first["Type"] != "CREATE_SERVICE" || first["Status"] != "IN_PROGRESS" || first["TargetArn"] != arn {
		t.Fatalf("operations: %v", listed)
	}
	if _, ended := first["EndedAt"]; ended {
		t.Fatal("an operation in progress has no EndedAt")
	}

	h.settle()
	if h.status(arn) != "RUNNING" {
		t.Fatal("the service must run after its health check")
	}
	described := h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)
	if described["UpdatedAt"] == described["CreatedAt"] {
		t.Fatalf("UpdatedAt must move to the end of the operation: %v", described)
	}
	listed = h.must(h.call("ListOperations", map[string]any{"ServiceArn": arn}))["OperationSummaryList"].([]any)
	if listed[0].(map[string]any)["Status"] != "SUCCEEDED" || listed[0].(map[string]any)["EndedAt"] == nil {
		t.Fatalf("finished operation: %v", listed)
	}
	if tags := h.must(h.call("ListTagsForResource", map[string]any{"ResourceArn": arn}))["Tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}

	// Resume is refused while running; pause takes the documented path.
	expect(t, h.call("ResumeService", map[string]any{"ServiceArn": arn}), 400, "InvalidStateException")
	paused := h.must(h.call("PauseService", map[string]any{"ServiceArn": arn}))
	if paused["Service"].(map[string]any)["Status"] != "OPERATION_IN_PROGRESS" || len(str(paused["OperationId"])) != 36 {
		t.Fatalf("pause: %v", paused)
	}
	h.settle()
	if h.status(arn) != "PAUSED" {
		t.Fatal("expected PAUSED")
	}
	// A paused service refuses runtime changes and still accepts tags and deletion.
	expect(t, h.call("UpdateService", map[string]any{"ServiceArn": arn, "InstanceConfiguration": map[string]any{"Cpu": "1 vCPU", "Memory": "2 GB"}}), 400, "InvalidStateException")
	// StartDeployment models no InvalidStateException, so a wrong state is an invalid request.
	expect(t, h.call("StartDeployment", map[string]any{"ServiceArn": arn}), 400, "InvalidRequestException")
	expect(t, h.call("PauseService", map[string]any{"ServiceArn": arn}), 400, "InvalidStateException")
	h.must(h.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "paused", "Value": "yes"}}}))
	h.must(h.call("ResumeService", map[string]any{"ServiceArn": arn}))
	h.settle()

	// Update replaces the supplied configuration members and records its operation.
	updated := h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn,
		"InstanceConfiguration":    map[string]any{"Cpu": "1024", "Memory": "3072"},
		"HealthCheckConfiguration": map[string]any{"Protocol": "HTTP", "Path": "/health", "Interval": 10},
		"SourceConfiguration":      map[string]any{"AutoDeploymentsEnabled": true, "ImageRepository": map[string]any{"ImageIdentifier": arImage, "ImageRepositoryType": "ECR_PUBLIC", "ImageConfiguration": map[string]any{"Port": "3000", "StartCommand": "python3 -c 'serve()'"}}},
	}))["Service"].(map[string]any)
	if updated["InstanceConfiguration"].(map[string]any)["Memory"] != "3072" || updated["HealthCheckConfiguration"].(map[string]any)["Path"] != "/health" ||
		updated["SourceConfiguration"].(map[string]any)["ImageRepository"].(map[string]any)["ImageConfiguration"].(map[string]any)["Port"] != "3000" || updated["Status"] != "OPERATION_IN_PROGRESS" {
		t.Fatalf("updated service: %v", updated)
	}
	if updated["ServiceName"] != "web-service" || updated["CreatedAt"] != service["CreatedAt"] {
		t.Fatalf("identity must survive an update: %v", updated)
	}
	h.settle()
	deployment := h.must(h.call("StartDeployment", map[string]any{"ServiceArn": arn}))
	if len(str(deployment["OperationId"])) != 36 || len(deployment) != 1 {
		t.Fatalf("StartDeployment output: %v", deployment)
	}
	h.settle()

	// Operations are listed newest first and pages continue exactly.
	var types []string
	token := ""
	for {
		input := map[string]any{"ServiceArn": arn, "MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.must(h.call("ListOperations", input))
		items := page["OperationSummaryList"].([]any)
		if len(items) > 2 {
			t.Fatalf("page too large: %v", items)
		}
		for _, item := range items {
			types = append(types, str(item.(map[string]any)["Type"]))
		}
		if token = str(page["NextToken"]); token == "" {
			break
		}
	}
	if strings.Join(types, ",") != "START_DEPLOYMENT,UPDATE_SERVICE,RESUME_SERVICE,PAUSE_SERVICE,CREATE_SERVICE" {
		t.Fatalf("operation history: %v", types)
	}

	deleted := h.must(h.call("DeleteService", map[string]any{"ServiceArn": arn}))
	if deleted["Service"].(map[string]any)["Status"] != "OPERATION_IN_PROGRESS" || deleted["Service"].(map[string]any)["DeletedAt"] != nil {
		t.Fatalf("delete: %v", deleted)
	}
	if got := h.must(h.call("ListServices", nil))["ServiceSummaryList"].([]any); len(got) != 1 {
		t.Fatal("a service being deleted is still listed")
	}
	h.settle()
	final := h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)
	if final["Status"] != "DELETED" || final["DeletedAt"] == nil || final["AutoScalingConfigurationSummary"].(map[string]any)["HasAssociatedService"] != false {
		t.Fatalf("deleted service: %v", final)
	}
	if got := h.must(h.call("ListServices", nil))["ServiceSummaryList"].([]any); len(got) != 0 {
		t.Fatalf("a deleted service must not be listed: %v", got)
	}
	for _, op := range []string{"PauseService", "ResumeService", "DeleteService"} {
		expect(t, h.call(op, map[string]any{"ServiceArn": arn}), 400, "InvalidStateException")
	}
	expect(t, h.call("StartDeployment", map[string]any{"ServiceArn": arn}), 400, "InvalidRequestException")
	expect(t, h.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 400, "ResourceNotFoundException")
	if len(h.must(h.call("ListOperations", map[string]any{"ServiceArn": arn}))["OperationSummaryList"].([]any)) != 6 {
		t.Fatal("the operation history survives deletion")
	}
	// The name is free again once the deletion has finished.
	h.must(h.create("web-service", nil))
}

func TestAppRunnerServicesListInCreationOrderAndPage(t *testing.T) {
	h := newAppRunnerHarness(t)
	var arns []string
	for i := 0; i < 5; i++ {
		arn, _ := h.service(fmt.Sprintf("svc-%d", i))
		arns = append(arns, arn)
	}
	all := h.must(h.call("ListServices", nil))
	if len(all["ServiceSummaryList"].([]any)) != 5 || all["NextToken"] != nil {
		t.Fatalf("without MaxResults every service is returned in one response: %v", all)
	}
	var got []string
	token := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.must(h.call("ListServices", input))
		for _, item := range page["ServiceSummaryList"].([]any) {
			summary := item.(map[string]any)
			if summary["ServiceArn"] == nil || summary["Status"] == nil || summary["SourceConfiguration"] != nil {
				t.Fatalf("summary shape: %v", summary)
			}
			got = append(got, str(summary["ServiceArn"]))
		}
		if token = str(page["NextToken"]); token == "" {
			break
		}
		if pages > 5 {
			t.Fatal("pagination does not end")
		}
	}
	if strings.Join(got, ",") != strings.Join(arns, ",") {
		t.Fatalf("paged order %v, want %v", got, arns)
	}
	// Tokens are bound to the operation, Region and service they came from.
	token = str(h.must(h.call("ListServices", map[string]any{"MaxResults": 1}))["NextToken"])
	expect(t, h.call("ListServices", map[string]any{"NextToken": "bad"}), 400, "InvalidRequestException")
	expect(t, h.call("ListServices", map[string]any{"NextToken": strings.ToUpper(token)}), 400, "InvalidRequestException")
	expect(t, h.call("ListOperations", map[string]any{"ServiceArn": arns[0], "NextToken": token}), 400, "InvalidRequestException")
	expect(t, h.call("ListServices", map[string]any{"MaxResults": 0}), 400, "")
	expect(t, h.call("ListServices", map[string]any{"MaxResults": 21}), 400, "")
}

func TestAppRunnerRefusesInvalidRequestsWithoutSideEffects(t *testing.T) {
	h := newAppRunnerHarness(t)
	h.must(h.create("existing", nil))
	before := h.rows()
	ecr := "123456789012.dkr.ecr.us-east-1.amazonaws.com/web:1"
	cases := map[string]map[string]any{
		"code repository": {"SourceConfiguration": map[string]any{"CodeRepository": map[string]any{"RepositoryUrl": "https://github.com/o/r", "SourceCodeVersion": map[string]any{"Type": "BRANCH", "Value": "main"}}}},
		"both repositories": {"SourceConfiguration": map[string]any{"CodeRepository": map[string]any{"RepositoryUrl": "https://github.com/o/r", "SourceCodeVersion": map[string]any{"Type": "BRANCH", "Value": "main"}},
			"ImageRepository": arSource()["ImageRepository"]}},
		"neither repository":       {"SourceConfiguration": map[string]any{}},
		"type does not match":      {"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": ecr, "ImageRepositoryType": "ECR_PUBLIC"}}},
		"public type for ecr":      {"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": arImage, "ImageRepositoryType": "ECR"}}},
		"ecr without access role":  {"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": ecr, "ImageRepositoryType": "ECR"}}},
		"connection for image":     {"SourceConfiguration": map[string]any{"ImageRepository": arSource()["ImageRepository"], "AuthenticationConfiguration": map[string]any{"ConnectionArn": "arn:aws:apprunner:us-east-1:000000000000:connection/c/" + strings.Repeat("a", 32)}}},
		"port is not numeric":      {"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": arImage, "ImageRepositoryType": "ECR_PUBLIC", "ImageConfiguration": map[string]any{"Port": "web"}}}},
		"port out of range":        {"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": arImage, "ImageRepositoryType": "ECR_PUBLIC", "ImageConfiguration": map[string]any{"Port": "70000"}}}},
		"unsupported size":         {"InstanceConfiguration": map[string]any{"Cpu": "256", "Memory": "4096"}},
		"cpu without memory":       {"InstanceConfiguration": map[string]any{"Cpu": "2 vCPU"}},
		"vpc without connector":    {"NetworkConfiguration": map[string]any{"EgressConfiguration": map[string]any{"EgressType": "VPC"}}},
		"connector without vpc":    {"NetworkConfiguration": map[string]any{"EgressConfiguration": map[string]any{"EgressType": "DEFAULT", "VpcConnectorArn": "arn:aws:apprunner:us-east-1:000000000000:vpcconnector/v/1/" + strings.Repeat("a", 32)}}},
		"observability mismatch":   {"ObservabilityConfiguration": map[string]any{"ObservabilityEnabled": true}},
		"observability arn only":   {"ObservabilityConfiguration": map[string]any{"ObservabilityEnabled": false, "ObservabilityConfigurationArn": "arn:aws:apprunner:us-east-1:000000000000:observabilityconfiguration/o"}},
		"empty tag key":            {"Tags": []any{map[string]any{"Value": "v"}}},
		"missing scaling":          {"AutoScalingConfigurationArn": "arn:aws:apprunner:us-east-1:000000000000:autoscalingconfiguration/nope"},
		"scaling in other region":  {"AutoScalingConfigurationArn": "arn:aws:apprunner:ap-northeast-1:000000000000:autoscalingconfiguration/nope"},
		"scaling of other account": {"AutoScalingConfigurationArn": "arn:aws:apprunner:us-east-1:111111111111:autoscalingconfiguration/nope"},
		"scaling arn of a vpc":     {"AutoScalingConfigurationArn": "arn:aws:apprunner:us-east-1:000000000000:vpcconnector/v/1/" + strings.Repeat("a", 32)},
		"missing vpc connector":    {"NetworkConfiguration": map[string]any{"EgressConfiguration": map[string]any{"EgressType": "VPC", "VpcConnectorArn": "arn:aws:apprunner:us-east-1:000000000000:vpcconnector/v/1/" + strings.Repeat("a", 32)}}},
		"reserved tag":             {"Tags": []any{map[string]any{"Key": "aws:x", "Value": "v"}}},
		"duplicate tag":            {"Tags": []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}},
		"too many tags": {"Tags": func() []any {
			var t []any
			for i := 0; i <= 50; i++ {
				t = append(t, map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"})
			}
			return t
		}()},
	}
	for name, extra := range cases {
		input := map[string]any{"ServiceName": "new-service", "SourceConfiguration": arSource()}
		for k, v := range extra {
			input[k] = v
		}
		r := h.call("CreateService", input)
		if r.status != 400 || r.code() == "" {
			t.Errorf("%s: want a refusal, got %d %s", name, r.status, r.raw)
		}
		if after := h.rows(); after != before {
			t.Errorf("%s: a refused call changed state", name)
		}
	}
	// Model constraints are enforced before the handler runs.
	for name, input := range map[string]map[string]any{
		"short name":   {"ServiceName": "abc", "SourceConfiguration": arSource()},
		"bad name":     {"ServiceName": "-bad-name", "SourceConfiguration": arSource()},
		"no source":    {"ServiceName": "new-service"},
		"unknown":      {"ServiceName": "new-service", "SourceConfiguration": arSource(), "Unknown": "x"},
		"bad identity": {"ServiceName": "new-service", "SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": "nginx", "ImageRepositoryType": "ECR_PUBLIC"}}},
	} {
		if r := h.call("CreateService", input); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.create("existing", nil), 400, "InvalidRequestException")
	if h.rows() != before {
		t.Fatal("refusals changed state")
	}
	// The ECR default of automatic deployments follows the documented account rule.
	own := h.must(h.create("ecr-own", map[string]any{"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": "000000000000.dkr.ecr.us-east-1.amazonaws.com/web:1", "ImageRepositoryType": "ECR"},
		"AuthenticationConfiguration": map[string]any{"AccessRoleArn": "arn:aws:iam::000000000000:role/access"}}}))
	other := h.must(h.create("ecr-other", map[string]any{"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": ecr, "ImageRepositoryType": "ECR"},
		"AuthenticationConfiguration": map[string]any{"AccessRoleArn": "arn:aws:iam::000000000000:role/access"}}}))
	if own["Service"].(map[string]any)["SourceConfiguration"].(map[string]any)["AutoDeploymentsEnabled"] != true || other["Service"].(map[string]any)["SourceConfiguration"].(map[string]any)["AutoDeploymentsEnabled"] != false {
		t.Fatalf("automatic deployment defaults: %v %v", own, other)
	}
}

func TestAppRunnerUpdateRefusals(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("updated")
	h.settle()
	before := h.rows()
	for name, input := range map[string]map[string]any{
		"nothing to change":    {"ServiceArn": arn},
		"code repository":      {"ServiceArn": arn, "SourceConfiguration": map[string]any{"CodeRepository": map[string]any{"RepositoryUrl": "https://github.com/o/r", "SourceCodeVersion": map[string]any{"Type": "BRANCH", "Value": "main"}}}},
		"bad size":             {"ServiceArn": arn, "InstanceConfiguration": map[string]any{"Cpu": "4096", "Memory": "2048"}},
		"missing scaling":      {"ServiceArn": arn, "AutoScalingConfigurationArn": "arn:aws:apprunner:us-east-1:000000000000:autoscalingconfiguration/nope"},
		"name is immutable":    {"ServiceArn": arn, "ServiceName": "renamed"},
		"tags use TagResource": {"ServiceArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"encryption":           {"ServiceArn": arn, "EncryptionConfiguration": map[string]any{"KmsKey": "arn:aws:kms:us-east-1:000000000000:key/00000000-0000-0000-0000-000000000000"}},
	} {
		if r := h.call("UpdateService", input); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.call("UpdateService", map[string]any{"ServiceArn": "arn:aws:apprunner:us-east-1:000000000000:service/missing/" + strings.Repeat("a", 32), "InstanceConfiguration": map[string]any{}}), 400, "ResourceNotFoundException")
	if h.rows() != before || h.status(arn) != "RUNNING" {
		t.Fatal("refused updates changed state")
	}
	ops := h.must(h.call("ListOperations", map[string]any{"ServiceArn": arn}))["OperationSummaryList"].([]any)
	if len(ops) != 1 {
		t.Fatalf("refused updates recorded operations: %v", ops)
	}
}

func TestAppRunnerServiceQuotaAndNames(t *testing.T) {
	h := newAppRunnerHarness(t)
	for i := 0; i < appRunnerServiceQuota; i++ {
		h.service(fmt.Sprintf("service-%02d", i))
	}
	before := h.rows()
	expect(t, h.create("one-more", nil), 400, "ServiceQuotaExceededException")
	expect(t, h.create("service-00", nil), 400, "InvalidRequestException")
	if h.rows() != before {
		t.Fatal("refusals changed state")
	}
	// The quota is per Region, and so are names.
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"ServiceName":"service-00","SourceConfiguration":{"ImageRepository":{"ImageIdentifier":"`+arImage+`","ImageRepositoryType":"ECR_PUBLIC"}}}`))
	req.Header.Set("X-Amz-Target", "AppRunner.CreateService")
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "apprunner", "ap-northeast-1")
	tokyo := h.do(req)
	expect(t, tokyo, 200, "")
	tokyoARN := str(tokyo.body["Service"].(map[string]any)["ServiceArn"])
	expect(t, h.call("DescribeService", map[string]any{"ServiceArn": tokyoARN}), 400, "ResourceNotFoundException")
	if got := h.must(h.call("ListServices", nil))["ServiceSummaryList"].([]any); len(got) != appRunnerServiceQuota {
		t.Fatalf("Region isolation: %d services listed", len(got))
	}
	// A deleted service stops counting once its deletion has finished.
	arn := str(h.must(h.call("ListServices", nil))["ServiceSummaryList"].([]any)[0].(map[string]any)["ServiceArn"])
	h.settle()
	h.must(h.call("DeleteService", map[string]any{"ServiceArn": arn}))
	expect(t, h.create("one-more", nil), 400, "ServiceQuotaExceededException")
	h.settle()
	h.must(h.create("one-more", nil))
}

func TestAppRunnerAuthorization(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("guarded")
	h.settle()
	scaling := h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "scale-a"}))["AutoScalingConfiguration"].(map[string]any)
	scalingARN := str(scaling["AutoScalingConfigurationArn"])
	before := h.rows()
	missing := "arn:aws:apprunner:us-east-1:000000000000:service/missing/" + strings.Repeat("b", 32)
	for _, op := range []string{"DescribeService", "PauseService", "ResumeService", "DeleteService", "StartDeployment", "ListOperations"} {
		h.policy.deny["apprunner:"+op] = true
		// Denial wins over both an existing and a missing service: nothing is disclosed.
		for _, target := range []string{arn, missing} {
			expect(t, h.call(op, map[string]any{"ServiceArn": target}), 403, "AccessDeniedException")
		}
		delete(h.policy.deny, "apprunner:"+op)
	}
	h.policy.deny["apprunner:UpdateService "+arn] = true
	expect(t, h.call("UpdateService", map[string]any{"ServiceArn": arn, "InstanceConfiguration": map[string]any{}}), 403, "AccessDeniedException")
	delete(h.policy.deny, "apprunner:UpdateService "+arn)
	// Every configuration the update names is authorized as well.
	h.policy.deny["apprunner:UpdateService "+scalingARN] = true
	expect(t, h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": scalingARN}), 403, "AccessDeniedException")
	delete(h.policy.deny, "apprunner:UpdateService "+scalingARN)
	h.policy.deny["apprunner:ListServices"] = true
	expect(t, h.call("ListServices", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "apprunner:ListServices")
	h.policy.deny["apprunner:CreateService"] = true
	expect(t, h.create("new-one", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "apprunner:CreateService")
	h.policy.deny["apprunner:CreateService "+scalingARN] = true
	expect(t, h.create("new-one", map[string]any{"AutoScalingConfigurationArn": scalingARN}), 403, "AccessDeniedException")
	delete(h.policy.deny, "apprunner:CreateService "+scalingARN)
	h.policy.deny["apprunner:CreateService"] = true
	h.policy.deny["apprunner:CreateService arn:aws:apprunner:us-east-1:000000000000:service/new-one/*"] = false
	delete(h.policy.deny, "apprunner:CreateService")
	if h.rows() != before {
		t.Fatal("denied calls changed state")
	}
	// A policy engine failure is an internal error, never an allow.
	h.policy.err = context.DeadlineExceeded
	expect(t, h.call("PauseService", map[string]any{"ServiceArn": arn}), 500, "")
	h.policy.err = nil
	if h.rows() != before || h.status(arn) != "RUNNING" {
		t.Fatal("a failed policy evaluation changed state")
	}
	// Create is evaluated on the service ARN with the requested name.
	h.policy.calls = nil
	h.must(h.create("checked", nil))
	if len(h.policy.calls) != 1 || !strings.HasSuffix(h.policy.calls[0], "apprunner:CreateService arn:aws:apprunner:us-east-1:000000000000:service/checked/*") {
		t.Fatalf("authorization calls: %v", h.policy.calls)
	}
}

func TestAppRunnerConfigurationsAreReferencedAndProtected(t *testing.T) {
	h := newAppRunnerHarness(t)
	scaling := h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "scale-a", "MaxSize": 3}))["AutoScalingConfiguration"].(map[string]any)
	scalingARN := str(scaling["AutoScalingConfigurationArn"])
	observability := str(h.must(h.call("CreateObservabilityConfiguration", map[string]any{"ObservabilityConfigurationName": "trace-a"}))["ObservabilityConfiguration"].(map[string]any)["ObservabilityConfigurationArn"])
	connector := str(h.must(h.call("CreateVpcConnector", map[string]any{"VpcConnectorName": "vpc-a", "Subnets": []any{"subnet-1"}}))["VpcConnector"].(map[string]any)["VpcConnectorArn"])
	describeScaling := func() map[string]any {
		return h.must(h.call("DescribeAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": scalingARN}))["AutoScalingConfiguration"].(map[string]any)
	}
	if describeScaling()["HasAssociatedService"] != false {
		t.Fatal("unused configuration reports an associated service")
	}
	// A name alone names the latest revision; a name and revision name that revision.
	byName := strings.Join(strings.Split(scalingARN, "/")[:2], "/")
	created := h.must(h.create("referencing", map[string]any{
		"AutoScalingConfigurationArn": byName,
		"NetworkConfiguration":        map[string]any{"EgressConfiguration": map[string]any{"EgressType": "VPC", "VpcConnectorArn": connector}},
		"ObservabilityConfiguration":  map[string]any{"ObservabilityEnabled": true, "ObservabilityConfigurationArn": strings.Join(strings.Split(observability, "/")[:3], "/")},
	}))["Service"].(map[string]any)
	arn := str(created["ServiceArn"])
	summary := created["AutoScalingConfigurationSummary"].(map[string]any)
	if summary["AutoScalingConfigurationArn"] != scalingARN || summary["AutoScalingConfigurationRevision"] != float64(1) && fmt.Sprint(summary["AutoScalingConfigurationRevision"]) != "1" || summary["IsDefault"] != false || summary["HasAssociatedService"] != true {
		t.Fatalf("scaling summary: %v", summary)
	}
	if created["NetworkConfiguration"].(map[string]any)["EgressConfiguration"].(map[string]any)["VpcConnectorArn"] != connector || created["ObservabilityConfiguration"].(map[string]any)["ObservabilityConfigurationArn"] != observability {
		t.Fatalf("resolved references: %v", created)
	}
	if describeScaling()["HasAssociatedService"] != true {
		t.Fatal("the configuration must report its service")
	}
	if h.must(h.call("ListAutoScalingConfigurations", nil))["AutoScalingConfigurationSummaryList"].([]any)[0].(map[string]any)["HasAssociatedService"] != true {
		t.Fatal("the list must report the associated service")
	}
	// The official delete operations refuse a configuration a live service uses.
	for op, input := range map[string]map[string]any{
		"DeleteAutoScalingConfiguration":   {"AutoScalingConfigurationArn": scalingARN},
		"DeleteObservabilityConfiguration": {"ObservabilityConfigurationArn": observability},
		"DeleteVpcConnector":               {"VpcConnectorArn": connector},
	} {
		expect(t, h.call(op, input), 400, "InvalidRequestException")
	}
	expect(t, h.call("ListVpcConnectors", nil), 200, "")
	h.settle()
	// An update moves the association: the old configuration becomes free.
	other := str(h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "scale-b"}))["AutoScalingConfiguration"].(map[string]any)["AutoScalingConfigurationArn"])
	h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": other}))
	// Until the update has succeeded, the live version uses the old one.
	expect(t, h.call("DeleteAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": scalingARN}), 400, "InvalidRequestException")
	h.settle()
	h.must(h.call("DeleteAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": scalingARN}))
	// Deleting the service frees the others only after its deletion finished.
	h.must(h.call("DeleteService", map[string]any{"ServiceArn": arn}))
	expect(t, h.call("DeleteVpcConnector", map[string]any{"VpcConnectorArn": connector}), 400, "InvalidRequestException")
	h.settle()
	h.must(h.call("DeleteVpcConnector", map[string]any{"VpcConnectorArn": connector}))
	h.must(h.call("DeleteObservabilityConfiguration", map[string]any{"ObservabilityConfigurationArn": observability}))
	// The deleted service still describes its configuration; the removed one is INACTIVE.
	final := h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)
	if final["Status"] != "DELETED" || final["AutoScalingConfigurationSummary"].(map[string]any)["AutoScalingConfigurationArn"] != other {
		t.Fatalf("deleted service: %v", final)
	}
	h.must(h.call("DeleteAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": other}))
	final = h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)
	if final["AutoScalingConfigurationSummary"].(map[string]any)["Status"] != "INACTIVE" {
		t.Fatalf("a removed configuration is INACTIVE: %v", final)
	}
}

func TestAppRunnerSurvivesRestartAndKeepsRowsOfThePreviousVersion(t *testing.T) {
	h := newAppRunnerHarness(t)
	// Rows the previous version wrote (configuration resources, no operation table) stay usable.
	scaling := str(h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "scale-a"}))["AutoScalingConfiguration"].(map[string]any)["AutoScalingConfigurationArn"])
	if _, err := h.db.Exec("DROP TABLE aws_apprunner_operations"); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		engine, err := New(h.db, h.engine.cfg, []*Service{appRunner})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	reopen()
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='service'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("start-up must not store services: %d %v", count, err)
	}
	arn, _ := h.service("persistent")
	h.settle()
	updated := h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": scaling}))["Service"].(map[string]any)
	if updated["AutoScalingConfigurationSummary"].(map[string]any)["AutoScalingConfigurationArn"] != scaling {
		t.Fatalf("a row of the previous version must be referenced: %v", updated)
	}
}

func TestAppRunnerStatePersistsAcrossRestart(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("persistent")
	reopen := func() {
		engine, err := New(h.db, h.engine.cfg, []*Service{appRunner})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	reopen()
	// However long the simulator is down, only a health check ends a deployment.
	h.now = h.now.Add(time.Hour)
	reopen()
	if h.status(arn) != "OPERATION_IN_PROGRESS" {
		t.Fatal("a service without a health check does not run")
	}
	h.settle()
	reopen()
	if h.status(arn) != "RUNNING" {
		t.Fatal("expected RUNNING after the health check")
	}
	h.must(h.call("PauseService", map[string]any{"ServiceArn": arn}))
	h.now = h.now.Add(24 * time.Hour * 400)
	reopen()
	if h.status(arn) != "PAUSED" {
		t.Fatal("a paused service stays paused however long the clock runs")
	}
	h.must(h.call("ResumeService", map[string]any{"ServiceArn": arn}))
	h.settle()
	if h.status(arn) != "RUNNING" {
		t.Fatal("a second period behaves like the first")
	}
}

func TestAppRunnerConcurrentChangesNeverFail(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("racing")
	h.settle()
	var wg sync.WaitGroup
	results := make(chan int, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			op := []string{"PauseService", "StartDeployment", "DeleteService", "UpdateService"}[i%4]
			input := map[string]any{"ServiceArn": arn}
			if op == "UpdateService" {
				input["InstanceConfiguration"] = map[string]any{"Cpu": "1 vCPU", "Memory": fmt.Sprintf("%d GB", 2+i%3)}
			}
			results <- h.call(op, input).status
		}(i)
	}
	wg.Wait()
	close(results)
	succeeded := 0
	for status := range results {
		if status == 200 {
			succeeded++
		} else if status != 400 {
			t.Fatalf("concurrent change answered %d", status)
		}
	}
	if succeeded != 1 {
		t.Fatalf("exactly one change may start while the service is RUNNING, %d did", succeeded)
	}
	var ops int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_apprunner_operations WHERE service_arn=?", arn).Scan(&ops); err != nil || ops != 2 {
		t.Fatalf("operations: %d %v", ops, err)
	}
}

func TestAppRunnerKeepsTheLatestOperationRecords(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("busy")
	for i := 0; i < appRunnerOperationsKept+5; i++ {
		h.settle()
		h.must(h.call("StartDeployment", map[string]any{"ServiceArn": arn}))
	}
	h.settle()
	var token string
	total := 0
	for {
		input := map[string]any{"ServiceArn": arn, "MaxResults": 20}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.must(h.call("ListOperations", input))
		total += len(page["OperationSummaryList"].([]any))
		if token = str(page["NextToken"]); token == "" {
			break
		}
	}
	if total != appRunnerOperationsKept || h.status(arn) != "RUNNING" {
		t.Fatalf("retained %d operations", total)
	}
}

func TestAppRunnerUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newAppRunnerHarness(t)
	for _, op := range []string{"AssociateCustomDomain", "DisassociateCustomDomain", "DescribeCustomDomains", "CreateVpcIngressConnection", "DeleteVpcIngressConnection", "DescribeVpcIngressConnection",
		"ListVpcIngressConnections", "UpdateVpcIngressConnection", "ListServicesForAutoScalingConfiguration", "UpdateDefaultAutoScalingConfiguration"} {
		expect(t, h.call(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestAppRunnerDamagedRowsAreReportedNotRepaired(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("damaged")
	h.settle()
	if _, err := h.db.Exec("DELETE FROM aws_apprunner_operations"); err != nil {
		t.Fatal(err)
	}
	before := h.rows()
	for _, op := range []string{"DescribeService", "PauseService", "DeleteService", "ListServices"} {
		input := map[string]any{"ServiceArn": arn}
		if op == "ListServices" {
			input = nil
		}
		expect(t, h.call(op, input), 500, "")
	}
	if h.rows() != before {
		t.Fatal("a damaged row was changed")
	}
}

func TestAppRunnerCreationIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{appRunner})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{"ServiceName":"atomic-one","SourceConfiguration":{"ImageRepository":{"ImageIdentifier":"`+arImage+`","ImageRepositoryType":"ECR_PUBLIC"}}}`)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "AppRunner.CreateService")
			req.Header.Set("Content-Type", "application/x-amz-json-1.0")
			sign(req, "apprunner", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
			}
			return nil
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestAppRunnerHealthCheckRoundTripsAndDefaultsAreReferenceable(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("roundtrip")
	h.settle()
	described := h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)
	health := described["HealthCheckConfiguration"].(map[string]any)
	if health["Protocol"] != "TCP" || health["Path"] != "/" {
		t.Fatalf("defaults: %v", health)
	}
	// What DescribeService returns is accepted back, on update and on create.
	h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "HealthCheckConfiguration": health}))
	h.settle()
	h.must(h.create("roundtrip-two", map[string]any{"HealthCheckConfiguration": map[string]any{"Protocol": "TCP", "Path": "/"}}))
	// The built-in default configuration that DescribeService reports can be named again.
	scaling := described["AutoScalingConfigurationSummary"].(map[string]any)["AutoScalingConfigurationArn"]
	for _, ref := range []any{scaling, strings.Join(strings.Split(str(scaling), "/")[:2], "/"), strings.Join(strings.Split(str(scaling), "/")[:3], "/")} {
		created := h.must(h.create(fmt.Sprint("default-", len(str(ref))), map[string]any{"AutoScalingConfigurationArn": ref}))["Service"].(map[string]any)
		if got := created["AutoScalingConfigurationSummary"].(map[string]any); got["IsDefault"] != true || got["AutoScalingConfigurationArn"] != scaling {
			t.Fatalf("default scaling: %v", got)
		}
	}
	h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": scaling}))
}

func TestAppRunnerTagKeysFollowTheModel(t *testing.T) {
	h := newAppRunnerHarness(t)
	arn, _ := h.service("tagged")
	before := h.rows()
	for _, tags := range [][]any{{map[string]any{"Key": "aws:x", "Value": "v"}}, {map[string]any{"Key": "", "Value": "v"}}, {map[string]any{"Value": "v"}}} {
		r := h.call("TagResource", map[string]any{"ResourceArn": arn, "Tags": tags})
		if r.status != 400 {
			t.Fatalf("tags %v: %d %s", tags, r.status, r.raw)
		}
	}
	if h.rows() != before {
		t.Fatal("refused tags changed the service")
	}
}

func TestAppRunnerReferencesStayInTheirRegionAndTheWindowEndsExactly(t *testing.T) {
	h := newAppRunnerHarness(t)
	scaling := str(h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "same-name"}))["AutoScalingConfiguration"].(map[string]any)["AutoScalingConfigurationArn"])
	other := strings.Replace(strings.Join(strings.Split(scaling, "/")[:2], "/"), "us-east-1", "ap-northeast-1", 1)
	before := h.rows()
	expect(t, h.create("cross-region", map[string]any{"AutoScalingConfigurationArn": other}), 400, "InvalidRequestException")
	if h.rows() != before {
		t.Fatal("a refused reference changed state")
	}
	arn, _ := h.service("window")
	h.settle()
	h.must(h.call("PauseService", map[string]any{"ServiceArn": arn}))
	h.now = h.now.Add(appRunnerWindow - time.Millisecond)
	if h.status(arn) != "OPERATION_IN_PROGRESS" {
		t.Fatal("one millisecond before the end the operation is still running")
	}
	h.now = h.now.Add(time.Millisecond)
	if h.status(arn) != "PAUSED" {
		t.Fatal("at exactly the end of the window the operation has succeeded")
	}
}

// The pinned model no longer reserves DefaultConfiguration: a stored
// configuration of that name is managed like any other, and a name (or name and
// revision) reference binds the stored configuration, not the built-in default.
func TestAppRunnerStoredDefaultConfigurationIsNotHiddenByTheBuiltIn(t *testing.T) {
	h := newAppRunnerHarness(t)
	stored := h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "DefaultConfiguration", "MaxSize": 4}))["AutoScalingConfiguration"].(map[string]any)
	storedARN := str(stored["AutoScalingConfigurationArn"])
	byName := strings.Join(strings.Split(storedARN, "/")[:2], "/")
	for i, ref := range []string{byName, byName + "/1"} {
		created := h.must(h.create(fmt.Sprint("stored-default-", i), map[string]any{"AutoScalingConfigurationArn": ref}))["Service"].(map[string]any)
		summary := created["AutoScalingConfigurationSummary"].(map[string]any)
		if summary["AutoScalingConfigurationArn"] != storedARN || summary["IsDefault"] != false || summary["HasAssociatedService"] != true {
			t.Fatalf("reference %s bound %v, want the stored configuration %s", ref, summary, storedARN)
		}
	}
	if h.must(h.call("DescribeAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": storedARN}))["AutoScalingConfiguration"].(map[string]any)["HasAssociatedService"] != true {
		t.Fatal("the stored DefaultConfiguration must report its services")
	}
	expect(t, h.call("DeleteAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": storedARN}), 400, "InvalidRequestException")
	// The full ARN of the built-in default still names the built-in default.
	builtIn := h.must(h.create("built-in", nil))["Service"].(map[string]any)["AutoScalingConfigurationSummary"].(map[string]any)
	if builtIn["IsDefault"] != true || builtIn["AutoScalingConfigurationArn"] == storedARN {
		t.Fatalf("a service without a reference uses the built-in default: %v", builtIn)
	}
	full := h.must(h.create("built-in-full", map[string]any{"AutoScalingConfigurationArn": builtIn["AutoScalingConfigurationArn"]}))["Service"].(map[string]any)["AutoScalingConfigurationSummary"].(map[string]any)
	if full["IsDefault"] != true || full["AutoScalingConfigurationArn"] != builtIn["AutoScalingConfigurationArn"] {
		t.Fatalf("the built-in full ARN: %v", full)
	}
}

// Switching a service from a stored configuration back to the built-in default
// drops the stored reference, so the configuration is free again.
func TestAppRunnerUpdateBackToTheBuiltInDefaultReleasesTheConfiguration(t *testing.T) {
	h := newAppRunnerHarness(t)
	scalingARN := str(h.must(h.call("CreateAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationName": "scale-a", "MaxSize": 3}))["AutoScalingConfiguration"].(map[string]any)["AutoScalingConfigurationArn"])
	arn, _ := h.service("switch-back")
	h.settle()
	builtIn := str(h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)["AutoScalingConfigurationSummary"].(map[string]any)["AutoScalingConfigurationArn"])
	h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": scalingARN}))
	h.settle()
	h.must(h.call("UpdateService", map[string]any{"ServiceArn": arn, "AutoScalingConfigurationArn": builtIn}))
	h.settle()
	summary := h.must(h.call("DescribeService", map[string]any{"ServiceArn": arn}))["Service"].(map[string]any)["AutoScalingConfigurationSummary"].(map[string]any)
	if summary["IsDefault"] != true || summary["AutoScalingConfigurationArn"] != builtIn {
		t.Fatalf("after switching back: %v", summary)
	}
	if h.must(h.call("DescribeAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": scalingARN}))["AutoScalingConfiguration"].(map[string]any)["HasAssociatedService"] != false {
		t.Fatal("the released configuration still reports an associated service")
	}
	h.must(h.call("DeleteAutoScalingConfiguration", map[string]any{"AutoScalingConfigurationArn": scalingARN}))
}

// Configuration creates apply the model's tag key rule, as CreateService and
// TagResource do, instead of storing a missing key as "" or a reserved key.
func TestAppRunnerConfigurationCreatesRefuseInvalidTagKeys(t *testing.T) {
	h := newAppRunnerHarness(t)
	creates := map[string]map[string]any{
		"CreateAutoScalingConfiguration":   {"AutoScalingConfigurationName": "scale"},
		"CreateObservabilityConfiguration": {"ObservabilityConfigurationName": "trace"},
		"CreateVpcConnector":               {"VpcConnectorName": "vpc-a", "Subnets": []any{"subnet-1"}},
		"CreateConnection":                 {"ConnectionName": "repo", "ProviderType": "GITHUB"},
	}
	for op, input := range creates {
		for _, tags := range [][]any{{map[string]any{"Value": "v"}}, {map[string]any{"Key": "", "Value": "v"}}, {map[string]any{"Key": "aws:x", "Value": "v"}},
			{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}} {
			request := map[string]any{"Tags": tags}
			for k, v := range input {
				request[k] = v
			}
			expect(t, h.call(op, request), 400, "InvalidRequestException")
		}
		var stored int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='apprunner'").Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("%s: refused creates stored %d rows (%v)", op, stored, err)
		}
		request := map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
		for k, v := range input {
			request[k] = v
		}
		h.must(h.call(op, request))
		if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE service='apprunner'"); err != nil {
			t.Fatal(err)
		}
	}
}
