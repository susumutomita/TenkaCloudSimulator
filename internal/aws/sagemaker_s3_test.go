package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Training with the real IAM and S3 stores: a role that may not be used and an
// output that may not be written fail their jobs, and a job that a stop of the
// simulator interrupts is trained again after the restart and completes.
func TestSageMakerTrainingUsesTheExecutionRoleAndSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	var (
		s3     *S3Store
		iam    *IAMRoleStore
		engine *catalog.Engine
	)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// start opens the database and runs the workers; its result stops both.
	start := func(prepare func()) (stop func()) {
		state, err := core.New(path)
		must(err)
		s3, err = NewS3Store(state.Database())
		must(err)
		iam, err = NewIAMRoleStore(state.Database())
		must(err)
		var services []*catalog.Service
		for _, service := range catalog.Services() {
			if service.Model == "sagemaker" {
				services = append(services, service)
			}
		}
		engine, err = catalog.New(state.Database(), catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "operator", Now: time.Now, SageMakerS3: LocalSageMakerS3,
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, services)
		must(err)
		prepare()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); engine.RunSageMaker(ctx) }()
		return func() { cancel(); <-done; must(state.Close()) }
	}
	call := func(op string, input map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(input)
		r := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", "SageMaker."+op)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body)
		}
		return body
	}
	await := func(name, member, value string) map[string]any {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if job := call("DescribeTrainingJob", map[string]any{"TrainingJobName": name}); job[member] == value {
				return job
			} else if job["TrainingEndTime"] != nil || time.Now().After(deadline) {
				t.Fatalf("%s has not %s %s: %v", name, member, value, job)
			}
		}
	}
	stop := start(func() {
		must(s3.Create("lake", "us-east-1"))
		put := func(key, data string) {
			_, err := s3.Put("lake", key, "text/csv", []byte(data), "", "")
			must(err)
		}
		put("small/a.csv", "5,1\n6,2\n")
		put("long/a.csv", strings.Repeat("5,1\n", 100000))
		role := func(name, service, actions string) {
			_, err := iam.Create(t.Context(), name, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"`+service+`"}}]}`, "", 3600)
			must(err)
			if actions != "" {
				must(iam.PutPolicy(t.Context(), name, "data", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":[`+actions+`],"Resource":["arn:aws:s3:::lake","arn:aws:s3:::lake/*"]}]}`))
			}
		}
		const read = `"s3:ListBucket","s3:GetObject"`
		role("trainer", "sagemaker.amazonaws.com", read+`,"s3:PutObject"`)
		role("reader", "sagemaker.amazonaws.com", read)
		role("glue", "glue.amazonaws.com", read+`,"s3:PutObject"`)
		role("deleted", "sagemaker.amazonaws.com", "")
		for _, job := range []struct{ name, role, prefix, output string }{
			{"untrusted", "glue", "small", "out"}, {"deleted", "deleted", "small", "out"}, {"denied", "reader", "small", "out"},
			{"deep", "trainer", "small", strings.Repeat("k", 1000)}, {"long", "trainer", "long", "out"},
		} {
			call("CreateTrainingJob", map[string]any{"TrainingJobName": job.name, "RoleArn": "arn:aws:iam::000000000000:role/" + job.role,
				"HyperParameters":        map[string]any{"predictor_type": "regressor", "epochs": "1000", "early_stopping_patience": "1000"},
				"AlgorithmSpecification": map[string]any{"TrainingImage": "382416733822.dkr.ecr.us-east-1.amazonaws.com/linear-learner:1", "TrainingInputMode": "File"},
				"InputDataConfig":        []any{map[string]any{"ChannelName": "train", "ContentType": "text/csv", "DataSource": map[string]any{"S3DataSource": map[string]any{"S3DataType": "S3Prefix", "S3Uri": "s3://lake/" + job.prefix + "/"}}}},
				"OutputDataConfig":       map[string]any{"S3OutputPath": "s3://lake/" + job.output},
				"ResourceConfig":         map[string]any{"InstanceType": "ml.m5.large", "InstanceCount": 1, "VolumeSizeInGB": 1}})
		}
		must(iam.Delete(t.Context(), "deleted"))
	})
	await("long", "SecondaryStatus", "Training")
	for name, reason := range map[string]string{"untrusted": "does not trust sagemaker.amazonaws.com", "deleted": "does not exist", "denied": "may not write", "deep": "not a valid S3 key"} {
		if job := await(name, "TrainingJobStatus", "Failed"); !strings.Contains(job["FailureReason"].(string), reason) || job["ModelArtifacts"] != nil {
			t.Fatalf("%s: %v", name, job)
		}
	}
	stop()
	stop = start(func() {
		await("long", "SecondaryStatus", "Training") // Interrupted, not ended.
		_, err := s3.Put("lake", "long/a.csv", "text/csv", []byte("5,1\n6,2\n"), "", "")
		must(err)
	})
	defer func() { stop() }()
	job := await("long", "TrainingJobStatus", "Completed")
	if phases := job["SecondaryStatusTransitions"].([]any); len(phases) != 5 { // Starting, Downloading, Training, Uploading, Completed.
		t.Fatalf("the interrupted attempt is still recorded: %v", phases)
	}
	if _, err := s3.Get("lake", "out/long/output/model.tar.gz", ""); err != nil {
		t.Fatal(err)
	}
}
