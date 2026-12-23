package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

// The lifecycle a user runs: train on S3 data, host the artifact, predict,
// with one refusal, one denial and one endpoint whose artifact is unusable.
func TestSageMakerTrainsHostsAndInvokesLinearLearner(t *testing.T) {
	h, s3 := newHarness(t, sageMaker, sageMakerRuntime), newComprehendS3()
	h.engine.cfg.SageMakerS3 = s3.hook
	call := func(status int, code, op string, input map[string]any) reply {
		t.Helper()
		r := h.json1("sagemaker", op, input)
		expect(t, r, status, code)
		return r
	}
	// work runs both loops of RunSageMaker once.
	work := func() {
		for _, kind := range []string{"trainingJob", "endpoint"} {
			(&sageMakerWorker{e: h.engine, kind: kind, unreadable: map[string]bool{}}).work(t.Context())
		}
	}
	invoke := func(endpoint, contentType, body string) reply {
		req := httptest.NewRequest("POST", "/endpoints/"+endpoint+"/invocations", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		sign(req, "sagemaker", "us-east-1")
		return h.do(req)
	}
	var numbers, classes strings.Builder
	for i := range 200 { // y = 3a - 2b + 7, and the class 1 where a > b.
		a, b := float64(i%20), float64(i*7%13)
		fmt.Fprintf(&numbers, "%g,%g,%g\n", 3*a-2*b+7, a, b)
		label := 0
		if a > b {
			label = 1
		}
		fmt.Fprintf(&classes, "%d,%g,%g\r\n", label, a, b)
	}
	s3.put("lake/numbers/train.csv", numbers.String())
	s3.put("lake/classes/train.csv", classes.String())
	s3.put("lake/header/train.csv", "y,a,b\n1,2,3\n")
	const role, image = "arn:aws:iam::000000000000:role/sagemaker", "382416733822.dkr.ecr.us-east-1.amazonaws.com/linear-learner:1"
	job := func(name, predictor string) map[string]any {
		return map[string]any{"TrainingJobName": name, "RoleArn": role,
			"HyperParameters":        map[string]any{"predictor_type": predictor, "epochs": "100", "mini_batch_size": "20"},
			"AlgorithmSpecification": map[string]any{"TrainingImage": image, "TrainingInputMode": "File"},
			"InputDataConfig":        []any{map[string]any{"ChannelName": "train", "ContentType": "text/csv", "DataSource": map[string]any{"S3DataSource": map[string]any{"S3DataType": "S3Prefix", "S3Uri": "s3://lake/" + name + "/"}}}},
			"OutputDataConfig":       map[string]any{"S3OutputPath": "s3://lake/out/"},
			"ResourceConfig":         map[string]any{"InstanceType": "ml.m5.large", "InstanceCount": 1, "VolumeSizeInGB": 1}}
	}
	other := job("other", "regressor")
	other["AlgorithmSpecification"] = map[string]any{"TrainingImage": strings.Replace(image, "linear-learner", "xgboost", 1), "TrainingInputMode": "File"}
	call(400, "ValidationException", "CreateTrainingJob", other)
	h.policy.deny["iam:PassRole"] = true
	call(403, "AccessDeniedException", "CreateTrainingJob", job("numbers", "regressor"))
	delete(h.policy.deny, "iam:PassRole")
	for name, predictor := range map[string]string{"numbers": "regressor", "classes": "binary_classifier", "header": "regressor", "halted": "regressor"} {
		call(200, "", "CreateTrainingJob", job(name, predictor))
	}
	call(400, "ResourceInUse", "CreateTrainingJob", job("numbers", "regressor"))
	call(400, "ResourceInUse", "DeleteTrainingJob", map[string]any{"TrainingJobName": "numbers"})
	call(200, "", "StopTrainingJob", map[string]any{"TrainingJobName": "halted"})
	work()
	for name, want := range map[string]string{"numbers": "Completed", "classes": "Completed", "header": "Failed", "halted": "Stopped"} {
		r := call(200, "", "DescribeTrainingJob", map[string]any{"TrainingJobName": name})
		_, stored := s3.get("lake/out/" + name + "/output/model.tar.gz")
		if r.body["TrainingJobStatus"] != want || stored != (want == "Completed") || (r.body["FailureReason"] != nil) != (want == "Failed") {
			t.Fatalf("%s is not %s: %s", name, want, r.raw)
		}
	}
	s3.put("lake/out/foreign", "not an archive")
	for name, artifact := range map[string]string{"numbers": "numbers/output/model.tar.gz", "classes": "classes/output/model.tar.gz", "foreign": "foreign"} {
		call(200, "", "CreateModel", map[string]any{"ModelName": name, "ExecutionRoleArn": role, "PrimaryContainer": map[string]any{"Image": image, "ModelDataUrl": "s3://lake/out/" + artifact}})
		call(200, "", "CreateEndpointConfig", map[string]any{"EndpointConfigName": name, "ProductionVariants": []any{map[string]any{"VariantName": "all", "ModelName": name, "InstanceType": "ml.m5.large", "InitialInstanceCount": 1}}})
		call(200, "", "CreateEndpoint", map[string]any{"EndpointName": name, "EndpointConfigName": name})
	}
	expect(t, invoke("numbers", "text/csv", "1,2"), 400, "ValidationError") // Creating is not serving.
	work()
	if r := call(200, "", "DescribeEndpoint", map[string]any{"EndpointName": "foreign"}); r.body["EndpointStatus"] != "Failed" || r.body["FailureReason"] == nil {
		t.Fatalf("an unusable artifact was served: %s", r.raw)
	}
	score := func(r reply) (value float64, label any) {
		t.Helper()
		expect(t, r, 200, "")
		first := r.body["predictions"].([]any)[0].(map[string]any)
		value, _ = first["score"].(json.Number).Float64()
		return value, first["predicted_label"]
	}
	if got, label := score(invoke("numbers", "text/csv", "10,5\n1,1\n")); math.Abs(got-27) > 0.01 || label != nil {
		t.Fatalf("3*10-2*5+7 predicted as %v", got)
	}
	if got, label := score(invoke("classes", "application/json", `{"instances":[{"features":[18,1]}]}`)); got < 0.9 || label != json.Number("1") {
		t.Fatalf("18 > 1 predicted as %v %v", got, label)
	}
	expect(t, invoke("numbers", "text/csv", "1,2,3"), 424, "ModelError")
	call(200, "", "UpdateEndpoint", map[string]any{"EndpointName": "numbers", "EndpointConfigName": "classes"})
	if _, label := score(invoke("numbers", "text/csv", "10,5")); label != nil {
		t.Fatal("an endpoint that is Updating must serve its earlier model")
	}
	work()
	if _, label := score(invoke("numbers", "text/csv", "10,5")); label == nil {
		t.Fatal("the update was not served")
	}
	if r := call(200, "", "ListModels", map[string]any{"NameContains": "e", "MaxResults": 1}); len(r.body["Models"].([]any)) != 1 || r.body["NextToken"] == nil {
		t.Fatalf("page: %s", r.raw)
	}
	call(200, "", "DeleteEndpoint", map[string]any{"EndpointName": "numbers"})
	expect(t, invoke("numbers", "text/csv", "1,2"), 400, "ValidationError")
}
