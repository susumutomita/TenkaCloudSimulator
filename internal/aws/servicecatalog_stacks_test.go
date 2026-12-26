package aws

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const scBucketTemplate = `{"Parameters":{"Name":{"Type":"String"}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket","Properties":{"BucketName":{"Ref":"Name"}}}}}`

type scBridgeTeam struct {
	t      *testing.T
	store  *core.Store
	engine *catalog.Engine
}

func (team scBridgeTeam) call(principal, op string, input map[string]any) (int, map[string]any) {
	team.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "AWS242ServiceCatalogService."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261201/us-east-1/servicecatalog/aws4_request, SignedHeaders=host, Signature=0")
	req.Header.Set("X-Simulator-Principal", principal)
	w := httptest.NewRecorder()
	team.engine.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (team scBridgeTeam) ok(principal, op string, input map[string]any) map[string]any {
	team.t.Helper()
	status, out := team.call(principal, op, input)
	if status != 200 {
		team.t.Fatalf("%s as %s: %d %v", op, principal, status, out)
	}
	return out
}

func scField(value any, path ...string) any {
	for _, key := range path {
		object, _ := value.(map[string]any)
		value = object[key]
	}
	return value
}

func allow(actions ...string) core.Statement {
	return core.Statement{Effect: "Allow", Action: actions, Resource: core.StringList{"*"}}
}

// The bridge creates and deletes real local stacks and their resources with
// the provisioning caller's identity policy.
func TestServiceCatalogProvisionsAndTerminatesLocalStacksWithCallerPolicy(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "team.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := NewS3Store(store.Database()); err != nil {
		t.Fatal(err)
	}
	stacks, err := NewStackStore(store.Database())
	if err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(store)
	policies := map[string]core.Policy{
		"alice": {Version: "2012-10-17", Statement: core.Statements{allow("servicecatalog:*", "cloudformation:*", "s3:*", "ssm:GetParameters")}},
		"bob":   {Version: "2012-10-17", Statement: core.Statements{allow("servicecatalog:*")}},
		"carol": {Version: "2012-10-17", Statement: core.Statements{allow("*"), {Effect: "Deny", Action: core.StringList{"s3:CreateBucket"}, Resource: core.StringList{"*"}}}},
		"dave":  {Version: "2012-10-17", Statement: core.Statements{allow("servicecatalog:*", "cloudformation:*", "s3:CreateBucket")}},
		"erin":  {Version: "2012-10-17", Statement: core.Statements{allow("servicecatalog:*", "s3:*")}},
	}
	for name, policy := range policies {
		if err := identities.Set(name, policy); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create("templates", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string]string{"bucket.json": scBucketTemplate, "broken.json": `{"Resources":`,
		"instance.json": `{"Resources":{"Vm":{"Type":"AWS::EC2::Instance","Properties":{"ImageId":"ami-pinned","InstanceType":"t3.micro","SubnetId":"subnet-local","IamInstanceProfile":"local-profile","SecurityGroupIds":["sg-local"]}}}}`} {
		if _, err := store.Put("templates", key, "application/json", []byte(body), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := catalog.New(store.Database(), catalog.Config{DiscoveryImportObject: core.ReadObjectSnapshot, Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot, ServiceCatalogStacks: ServiceCatalogStacks(stacks)}, catalog.Services())
	if err != nil {
		t.Fatal(err)
	}
	team := scBridgeTeam{t: t, store: store, engine: engine}
	admin := core.Administrator
	product := func(key, token string) (string, string) {
		out := team.ok(admin, "CreateProduct", map[string]any{"Name": key, "Owner": "IT", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": token,
			"ProvisioningArtifactParameters": map[string]any{"Name": "v1", "DisableTemplateValidation": key == "instance.json" || key == "broken.json",
				"Info": map[string]any{"LoadTemplateFromURL": "https://templates.s3.amazonaws.com/" + key}}})
		return scField(out, "ProductViewDetail", "ProductViewSummary", "ProductId").(string), scField(out, "ProvisioningArtifactDetail", "Id").(string)
	}
	// An AWS::EC2::Instance template is refused when the version is created.
	if status, out := team.call(admin, "CreateProduct", map[string]any{"Name": "vm", "Owner": "IT", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": "vm",
		"ProvisioningArtifactParameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://templates.s3.amazonaws.com/instance.json"}}}); status != 400 || !strings.Contains(out["message"].(string), "AWS::EC2::Instance") {
		t.Fatalf("instance template at creation %d %v", status, out)
	}
	// The local CloudFormation validator refuses a malformed template at creation.
	if status, out := team.call(admin, "CreateProduct", map[string]any{"Name": "b", "Owner": "IT", "ProductType": "CLOUD_FORMATION_TEMPLATE", "IdempotencyToken": "b",
		"ProvisioningArtifactParameters": map[string]any{"Info": map[string]any{"LoadTemplateFromURL": "https://templates.s3.amazonaws.com/broken.json"}}}); status != 400 || out["__type"] != "InvalidParametersException" {
		t.Fatalf("broken template %d %v", status, out)
	}
	bucketProduct, bucketVersion := product("bucket.json", "t1")
	vmProduct, vmVersion := product("instance.json", "t2")
	portfolio := scField(team.ok(admin, "CreatePortfolio", map[string]any{"DisplayName": "Apps", "ProviderName": "IT", "IdempotencyToken": "p"}), "PortfolioDetail", "Id").(string)
	for _, p := range []string{bucketProduct, vmProduct} {
		team.ok(admin, "AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": p})
	}
	for name := range policies {
		team.ok(admin, "AssociatePrincipalWithPortfolio", map[string]any{"PortfolioId": portfolio, "PrincipalARN": "arn:aws:iam::000000000000:role/" + name, "PrincipalType": "IAM"})
	}
	provision := func(principal, name, bucket string) map[string]any {
		return team.ok(principal, "ProvisionProduct", map[string]any{"ProductId": bucketProduct, "ProvisioningArtifactId": bucketVersion, "ProvisionedProductName": name, "ProvisionToken": name,
			"ProvisioningParameters": []any{map[string]any{"Key": "Name", "Value": bucket}}})["RecordDetail"].(map[string]any)
	}
	record := provision("alice", "web", "sc-alice-bucket")
	if record["Status"] != "SUCCEEDED" {
		t.Fatalf("alice %v", record)
	}
	if _, err := store.Bucket("sc-alice-bucket"); err != nil {
		t.Fatalf("the provisioned stack created no bucket: %v", err)
	}
	ppID := record["ProvisionedProductId"].(string)
	if found, err := stackRecords(store.Database(), "us-east-1", "SC-000000000000-"+ppID); err != nil || len(found) != 1 || found[0].Template != scBucketTemplate {
		t.Fatalf("stack %v %v", found, err)
	}
	// erin may create the bucket but not the stack: nothing is created.
	if r := provision("erin", "erin", "sc-erin-bucket"); r["Status"] != "FAILED" || !strings.Contains(scField(r["RecordErrors"].([]any)[0], "Description").(string), "cloudformation:CreateStack") {
		t.Fatalf("erin %v", r)
	}
	if _, err := store.Bucket("sc-erin-bucket"); err == nil {
		t.Fatal("a bucket was created without cloudformation:CreateStack")
	}
	// A version stored without validation fails at provisioning with the compiler's error.
	brokenProduct, brokenVersion := product("broken.json", "t5")
	team.ok(admin, "AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": brokenProduct})
	if r := team.ok("alice", "ProvisionProduct", map[string]any{"ProductId": brokenProduct, "ProvisioningArtifactId": brokenVersion, "ProvisionedProductName": "broken", "ProvisionToken": "broken"})["RecordDetail"].(map[string]any); r["Status"] != "FAILED" || scField(r["RecordErrors"].([]any)[0], "Code") != "ValidationError" {
		t.Fatalf("unvalidated broken template %v", r)
	}
	// bob lacks cloudformation:CreateStack (implicit deny); carol has an explicit deny on s3:CreateBucket.
	for principal, bucket := range map[string]string{"bob": "sc-bob-bucket", "carol": "sc-carol-bucket"} {
		failed := provision(principal, principal, bucket)
		errs, _ := failed["RecordErrors"].([]any)
		if failed["Status"] != "FAILED" || len(errs) != 1 || scField(errs[0], "Code") != "AccessDenied" {
			t.Fatalf("%s %v", principal, failed)
		}
		if _, err := store.Bucket(bucket); err == nil {
			t.Fatalf("%s created a bucket without permission", principal)
		}
		if found, _ := stackRecords(store.Database(), "us-east-1", "SC-000000000000-"+failed["ProvisionedProductId"].(string)); len(found) != 0 {
			t.Fatalf("%s left a stack", principal)
		}
		detail := team.ok(admin, "DescribeProvisionedProduct", map[string]any{"Name": principal})
		if scField(detail, "ProvisionedProductDetail", "Status") != "ERROR" {
			t.Fatalf("%s detail %v", principal, detail)
		}
	}
	vm := team.ok("alice", "ProvisionProduct", map[string]any{"ProductId": vmProduct, "ProvisioningArtifactId": vmVersion, "ProvisionedProductName": "vm", "ProvisionToken": "vm"})["RecordDetail"].(map[string]any)
	if vm["Status"] != "FAILED" || !strings.Contains(scField(vm["RecordErrors"].([]any)[0], "Description").(string), "AWS::EC2::Instance") {
		t.Fatalf("instance template %v", vm)
	}
	// dave may create but not delete the bucket: the termination fails and keeps the product.
	if r := provision("dave", "dave", "sc-dave-bucket"); r["Status"] != "SUCCEEDED" {
		t.Fatalf("dave %v", r)
	}
	ended := team.ok("dave", "TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "dave", "TerminateToken": "x"})["RecordDetail"].(map[string]any)
	if ended["Status"] != "FAILED" {
		t.Fatalf("dave terminate %v", ended)
	}
	if _, err := store.Bucket("sc-dave-bucket"); err != nil {
		t.Fatal("a refused termination deleted the bucket")
	}
	ended = team.ok("alice", "TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "web", "TerminateToken": "x"})["RecordDetail"].(map[string]any)
	if ended["Status"] != "SUCCEEDED" {
		t.Fatalf("terminate %v", ended)
	}
	if _, err := store.Bucket("sc-alice-bucket"); err == nil {
		t.Fatal("termination kept the bucket")
	}
	if found, _ := stackRecords(store.Database(), "us-east-1", "SC-000000000000-"+ppID); len(found) != 0 {
		t.Fatal("termination kept the stack")
	}
	// The caller's own policy also governs deletion: bob may not delete dave's stack.
	if r := team.ok("bob", "TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "dave", "TerminateToken": "y"})["RecordDetail"].(map[string]any); r["Status"] != "FAILED" ||
		scField(r["RecordErrors"].([]any)[0], "Code") != "AccessDenied" {
		t.Fatalf("bob terminate %v", r)
	}
	// A template the compiler refuses (a missing parameter) fails the request.
	missing := team.ok("alice", "ProvisionProduct", map[string]any{"ProductId": bucketProduct, "ProvisioningArtifactId": bucketVersion, "ProvisionedProductName": "noparam", "ProvisionToken": "noparam"})["RecordDetail"].(map[string]any)
	if missing["Status"] != "FAILED" || scField(missing["RecordErrors"].([]any)[0], "Code") != "ValidationError" {
		t.Fatalf("missing parameter %v", missing)
	}
	// An SSM parameter type resolves through local Parameter Store with the caller's policy.
	if _, err := NewParameterStore(store.Database()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Database().Exec("INSERT INTO aws_ssm_parameters VALUES('us-east-1','/sc/bucket','String','sc-ssm-bucket','',1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("templates", "ssm.json", "application/json", []byte(`{"Parameters":{"Name":{"Type":"AWS::SSM::Parameter::Value<String>"}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket","Properties":{"BucketName":{"Ref":"Name"}}}}}`), "", ""); err != nil {
		t.Fatal(err)
	}
	ssmProduct, ssmVersion := product("ssm.json", "t3")
	team.ok(admin, "AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": ssmProduct})
	ssmInput := map[string]any{"ProductId": ssmProduct, "ProvisioningArtifactId": ssmVersion, "ProvisionedProductName": "ssm-dave", "ProvisionToken": "ssm-dave",
		"ProvisioningParameters": []any{map[string]any{"Key": "Name", "Value": "/sc/bucket"}}}
	if r := team.ok("dave", "ProvisionProduct", ssmInput)["RecordDetail"].(map[string]any); r["Status"] != "FAILED" || !strings.Contains(scField(r["RecordErrors"].([]any)[0], "Description").(string), "ssm:GetParameters") {
		t.Fatalf("dave without ssm:GetParameters %v", r)
	}
	ssmInput["ProvisionedProductName"], ssmInput["ProvisionToken"] = "ssm-bob", "ssm-bob"
	if r := team.ok("bob", "ProvisionProduct", ssmInput)["RecordDetail"].(map[string]any); r["Status"] != "FAILED" || !strings.Contains(scField(r["RecordErrors"].([]any)[0], "Description").(string), "cloudformation:CreateStack") {
		t.Fatalf("bob reads no parameter before the stack is authorized %v", r)
	}
	viaSSM := team.ok("alice", "ProvisionProduct", map[string]any{"ProductId": ssmProduct, "ProvisioningArtifactId": ssmVersion, "ProvisionedProductName": "ssm", "ProvisionToken": "ssm",
		"ProvisioningParameters": []any{map[string]any{"Key": "Name", "Value": "/sc/bucket"}}})["RecordDetail"].(map[string]any)
	if _, err := store.Bucket("sc-ssm-bucket"); viaSSM["Status"] != "SUCCEEDED" || err != nil {
		t.Fatalf("SSM parameter %v %v", viaSSM, err)
	}
	// An ECS task definition takes its revision from the native ECS catalog with the caller's policy.
	ecsTemplate := "Resources:\n  Task:\n    Type: AWS::ECS::TaskDefinition\n    Properties:\n      Family: sc-demo\n      Cpu: '256'\n      Memory: '512'\n      NetworkMode: awsvpc\n      RequiresCompatibilities: [FARGATE]\n      ContainerDefinitions:\n        - {Name: app, Essential: true, Image: 'example/app:v1'}\n"
	if _, err := store.Put("templates", "ecs.yaml", "text/yaml", []byte(ecsTemplate), "", ""); err != nil {
		t.Fatal(err)
	}
	ecsProduct, ecsVersion := product("ecs.yaml", "t4")
	team.ok(admin, "AssociateProductWithPortfolio", map[string]any{"PortfolioId": portfolio, "ProductId": ecsProduct})
	ecsInput := func(name string) map[string]any {
		return map[string]any{"ProductId": ecsProduct, "ProvisioningArtifactId": ecsVersion, "ProvisionedProductName": name, "ProvisionToken": name}
	}
	if r := team.ok("bob", "ProvisionProduct", ecsInput("ecs-bob"))["RecordDetail"].(map[string]any); r["Status"] != "FAILED" || !strings.Contains(scField(r["RecordErrors"].([]any)[0], "Description").(string), "cloudformation:CreateStack") {
		t.Fatalf("bob ECS %v", r)
	}
	if r := team.ok("carol", "ProvisionProduct", ecsInput("ecs-carol"))["RecordDetail"].(map[string]any); r["Status"] != "SUCCEEDED" {
		t.Fatalf("carol ECS %v", r)
	}
	// A product whose stack creation failed terminates without a stack.
	if r := team.ok("alice", "TerminateProvisionedProduct", map[string]any{"ProvisionedProductName": "bob", "TerminateToken": "x"})["RecordDetail"].(map[string]any); r["Status"] != "SUCCEEDED" {
		t.Fatalf("terminate failed product %v", r)
	}
}
