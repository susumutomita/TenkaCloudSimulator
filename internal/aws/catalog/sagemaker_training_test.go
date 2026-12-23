package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

const sageMakerTestImage = "382416733822.dkr.ecr.us-east-1.amazonaws.com/linear-learner:1"

type sageMakerLab struct {
	*harness
	s3      *comprehendS3
	workers []*sageMakerWorker
}

func newSageMakerLab(t *testing.T) *sageMakerLab {
	lab := &sageMakerLab{harness: newHarness(t, sageMaker, sageMakerRuntime), s3: newComprehendS3()}
	lab.engine.cfg.SageMakerS3 = lab.s3.hook
	lab.workers = []*sageMakerWorker{newSageMakerWorker(lab.engine, "trainingJob"), newSageMakerWorker(lab.engine, "endpoint")}
	return lab
}

func (lab *sageMakerLab) call(status int, code, op string, input map[string]any) reply {
	lab.t.Helper()
	r := lab.json1("sagemaker", op, input)
	expect(lab.t, r, status, code)
	return r
}

// work is one tick of both loops of RunSageMaker.
func (lab *sageMakerLab) work() {
	for _, w := range lab.workers {
		w.work(lab.t.Context())
	}
}

// sageMakerTestJob trains on s3://lake/<channel>/ for each channel.
func sageMakerTestJob(name, predictor string, channels map[string]string) map[string]any {
	inputs := []any{}
	for channel, prefix := range channels {
		inputs = append(inputs, map[string]any{"ChannelName": channel, "ContentType": "text/csv", "DataSource": map[string]any{"S3DataSource": map[string]any{"S3DataType": "S3Prefix", "S3Uri": "s3://lake/" + prefix + "/"}}})
	}
	return map[string]any{"TrainingJobName": name, "RoleArn": "arn:aws:iam::000000000000:role/sagemaker", "InputDataConfig": inputs,
		"HyperParameters":        map[string]any{"predictor_type": predictor, "epochs": "100", "mini_batch_size": "20"},
		"AlgorithmSpecification": map[string]any{"TrainingImage": sageMakerTestImage, "TrainingInputMode": "File"},
		"OutputDataConfig":       map[string]any{"S3OutputPath": "s3://lake/out/"},
		"ResourceConfig":         map[string]any{"InstanceType": "ml.m5.large", "InstanceCount": 1, "VolumeSizeInGB": 1}}
}

// The lifecycle a user runs: train on S3 data, host the artifact, predict,
// with one refusal, one denial and one endpoint whose artifact is unusable.
func TestSageMakerTrainsHostsAndInvokesLinearLearner(t *testing.T) {
	h := newSageMakerLab(t)
	s3, call, work := h.s3, h.call, h.work
	job := func(name, predictor string) map[string]any {
		return sageMakerTestJob(name, predictor, map[string]string{"train": name})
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
	other := job("other", "regressor")
	other["AlgorithmSpecification"] = map[string]any{"TrainingImage": strings.Replace(sageMakerTestImage, "linear-learner", "xgboost", 1), "TrainingInputMode": "File"}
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
		call(200, "", "CreateModel", map[string]any{"ModelName": name, "ExecutionRoleArn": "arn:aws:iam::000000000000:role/sagemaker", "PrimaryContainer": map[string]any{"Image": sageMakerTestImage, "ModelDataUrl": "s3://lake/out/" + artifact}})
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
	for body, contentType := range map[string]string{"1,2,3": "text/csv", "1,": "text/csv", `{"instances":[{"features":[null,5]}]}`: "application/json"} {
		expect(t, invoke("numbers", contentType, body), 424, "ModelError")
	}
	call(200, "", "UpdateEndpoint", map[string]any{"EndpointName": "numbers", "EndpointConfigName": "classes"})
	if _, label := score(invoke("numbers", "text/csv", "10,5")); label != nil {
		t.Fatal("an endpoint that is Updating must serve its earlier model")
	}
	work()
	if _, label := score(invoke("numbers", "text/csv", "10,5")); label == nil {
		t.Fatal("the update was not served")
	}
	call(200, "", "UpdateEndpoint", map[string]any{"EndpointName": "numbers", "EndpointConfigName": "foreign"})
	work()
	if r := call(200, "", "DescribeEndpoint", map[string]any{"EndpointName": "numbers"}); r.body["EndpointStatus"] != "Failed" || r.body["FailureReason"] == nil || len(r.body["ProductionVariants"].([]any)) != 1 {
		t.Fatalf("a failed update: %s", r.raw)
	}
	if _, label := score(invoke("numbers", "text/csv", "10,5")); label == nil {
		t.Fatal("a failed update must leave the earlier variants serving")
	}
	call(400, "ValidationException", "UpdateEndpoint", map[string]any{"EndpointName": "numbers", "EndpointConfigName": "classes"})
	if r := call(200, "", "ListModels", map[string]any{"NameContains": "e", "MaxResults": 1}); len(r.body["Models"].([]any)) != 1 || r.body["NextToken"] == nil {
		t.Fatalf("page: %s", r.raw)
	}
	call(200, "", "DeleteEndpoint", map[string]any{"EndpointName": "numbers"})
	expect(t, invoke("numbers", "text/csv", "1,2"), 400, "ValidationError")
}

// Work ends once: a metric without a finite value and an outcome that cannot be
// stored both fail the job, and neither trains it again.
func TestSageMakerWorkThatCannotEndIsNotRepeated(t *testing.T) {
	h := newSageMakerLab(t)
	h.s3.put("lake/small/a.csv", "5,1,2\n6,2,1\n")
	h.s3.put("lake/large/a.csv", "1e200,1,2\n")
	describe := func(name, status, reason string) {
		t.Helper()
		r := h.call(200, "", "DescribeTrainingJob", map[string]any{"TrainingJobName": name})
		if text, _ := r.body["FailureReason"].(string); r.body["TrainingJobStatus"] != status || !strings.Contains(text, reason) {
			t.Fatalf("%s is not %s with %q: %s", name, status, reason, r.raw)
		}
	}
	h.call(200, "", "CreateTrainingJob", sageMakerTestJob("infinite", "regressor", map[string]string{"train": "small", "test": "large"}))
	h.work()
	describe("infinite", "Failed", "channel test: the metric mse is not a finite")
	small := map[string]string{"train": "small"}
	h.engine.cfg.SageMakerS3 = func(ctx context.Context, tx *sql.Tx, r ComprehendS3Request) ([]ComprehendS3Object, error) {
		if r.Write {
			return nil, errors.New("disk failure")
		}
		return h.s3.hook(ctx, tx, r)
	}
	h.call(200, "", "CreateTrainingJob", sageMakerTestJob("unwritten", "regressor", small))
	h.work()
	describe("unwritten", "Failed", errSageMakerLost.Error())
	// No outcome at all can be stored for a while.
	if _, err := h.db.Exec("CREATE TRIGGER disk_full BEFORE DELETE ON aws_sagemaker_work BEGIN SELECT RAISE(ABORT, 'disk full'); END"); err != nil {
		t.Fatal(err)
	}
	h.call(200, "", "CreateTrainingJob", sageMakerTestJob("unstored", "regressor", small))
	h.work()
	reads := h.s3.count()
	h.work()
	if describe("unstored", "InProgress", ""); h.s3.count() != reads {
		t.Fatal("the job was trained again")
	}
	if _, err := h.db.Exec("DROP TRIGGER disk_full"); err != nil {
		t.Fatal(err)
	}
	h.work()
	describe("unstored", "Failed", errSageMakerLost.Error())
	if h.work(); h.s3.count() != reads {
		t.Fatal("the ended job was trained again")
	}
}
