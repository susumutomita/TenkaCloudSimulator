package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// Amazon SageMaker AI training jobs and the worker that also loads endpoints
// (sagemaker_hosting.go). A request that starts work stores its resource and a
// row of aws_sagemaker_work in one transaction, and the worker removes that row
// in the transaction that stores the outcome. Work that a stop of the simulator
// interrupts therefore starts again from the beginning. Work that ends in any
// other way is not repeated: without an outcome of its own it ends as Failed.

// aws_sagemaker_loaded holds the models an endpoint serves with. Its rows exist
// exactly while the endpoint can answer.
const sageMakerSchema = `CREATE TABLE IF NOT EXISTS aws_sagemaker_work(
 accepted INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL,
 resource TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED);
CREATE TABLE IF NOT EXISTS aws_sagemaker_loaded(
 endpoint TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 variant TEXT NOT NULL, weight REAL NOT NULL, model TEXT NOT NULL, PRIMARY KEY(endpoint, variant));`

const sageMakerModel = "sagemaker"

// linearRegistries are the accounts that publish the Linear Learner image, as
// the SageMaker Python SDK lists them (image_uri_config/linear-learner.json).
var linearRegistries = map[string]string{
	"us-east-1": "382416733822", "us-west-2": "174872318107", "ap-northeast-1": "351501993468", "eu-west-1": "438346466558",
}

// sageMakerImage refuses every image but Linear Learner of the Region: no
// container runs, so no other image could do what its name says.
func sageMakerImage(region string, image any) error {
	want := linearRegistries[region] + ".dkr.ecr." + region + ".amazonaws.com/linear-learner:1"
	if linearRegistries[region] == "" || image != want {
		return Failure("ValidationException", "The simulator runs no containers. The only image it can use in this Region is the built-in Linear Learner algorithm, "+want+".")
	}
	return nil
}

// sageMakerOnly returns the structure at where and refuses every member outside
// supported that asks for something, so nothing is ignored silently. false and
// an empty map or list ask for nothing.
func sageMakerOnly(value any, where string, supported ...string) (map[string]any, error) {
	object, _ := value.(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if slices.Contains(supported, name) {
			continue
		}
		switch given := object[name].(type) {
		case bool:
			if !given {
				continue
			}
		case map[string]any:
			if len(given) == 0 {
				continue
			}
		case []any:
			if len(given) == 0 {
				continue
			}
		}
		return nil, Failure("ValidationException", where+name+" is not supported by the simulator.")
	}
	return object, nil
}

// sageMakerFixed refuses a member that has another value than the only one the
// simulator performs.
func sageMakerFixed(object map[string]any, where, name string, only any) error {
	if value, ok := object[name]; ok && value != only {
		return Failure("ValidationException", fmt.Sprintf("%s%s must be %v in the simulator.", where, name, only))
	}
	return nil
}

func sageMakerS3URI(member string, value any) (bucket, key string, err error) {
	bucket, key, err = comprehendS3URI(member, dataText(value))
	if err != nil {
		err = Failure("ValidationException", err.Error())
	}
	return bucket, key, err
}

func sageMakerTrainingJob(input map[string]any) error {
	if _, err := sageMakerOnly(input, "", "TrainingJobName", "RoleArn", "HyperParameters", "AlgorithmSpecification", "InputDataConfig", "OutputDataConfig", "ResourceConfig", "StoppingCondition", "ProfilerConfig", "Tags"); err != nil {
		return err
	}
	algorithm, err := sageMakerOnly(input["AlgorithmSpecification"], "AlgorithmSpecification.", "TrainingImage", "TrainingInputMode")
	if err != nil {
		return err
	}
	resources, err := sageMakerOnly(input["ResourceConfig"], "ResourceConfig.", "InstanceType", "InstanceCount", "VolumeSizeInGB")
	if err != nil {
		return err
	}
	if resources["InstanceType"] == nil || resources["InstanceCount"] == nil || resources["VolumeSizeInGB"] == nil {
		return Failure("ValidationException", "ResourceConfig needs InstanceType, InstanceCount and VolumeSizeInGB.")
	}
	output, err := sageMakerOnly(input["OutputDataConfig"], "OutputDataConfig.", "S3OutputPath", "CompressionType")
	if err != nil {
		return err
	}
	stopping, err := sageMakerOnly(input["StoppingCondition"], "StoppingCondition.", "MaxRuntimeInSeconds")
	if err != nil {
		return err
	}
	if stopping["MaxRuntimeInSeconds"] == nil {
		input["StoppingCondition"] = map[string]any{"MaxRuntimeInSeconds": int64(86400)} // The documented default.
	}
	profiler, err := sageMakerOnly(input["ProfilerConfig"], "ProfilerConfig.", "DisableProfiler")
	if err != nil {
		return err
	}
	for _, err := range []error{
		sageMakerFixed(algorithm, "AlgorithmSpecification.", "TrainingInputMode", "File"),
		sageMakerFixed(resources, "ResourceConfig.", "InstanceCount", int64(1)),
		sageMakerFixed(output, "OutputDataConfig.", "CompressionType", "GZIP"),
		sageMakerFixed(profiler, "ProfilerConfig.", "DisableProfiler", true),
	} {
		if err != nil {
			return err
		}
	}
	if _, _, err := sageMakerS3URI("OutputDataConfig.S3OutputPath", output["S3OutputPath"]); err != nil {
		return err
	}
	if _, err := linearHyperparameters(input["HyperParameters"]); err != nil {
		return err
	}
	channels, _ := input["InputDataConfig"].([]any)
	seen := map[string]bool{}
	for _, item := range channels {
		channel, err := sageMakerOnly(item, "InputDataConfig.", "ChannelName", "DataSource", "ContentType", "CompressionType", "RecordWrapperType", "InputMode")
		if err != nil {
			return err
		}
		name := dataText(channel["ChannelName"])
		if seen[name] || name != "train" && name != "validation" && name != "test" {
			return Failure("ValidationException", "Linear Learner takes the channels train, validation and test, each at most once.")
		}
		seen[name] = true
		source, err := sageMakerOnly(channel["DataSource"], "InputDataConfig.DataSource.", "S3DataSource")
		if err != nil {
			return err
		}
		objects, err := sageMakerOnly(source["S3DataSource"], "S3DataSource.", "S3DataType", "S3Uri", "S3DataDistributionType")
		if err != nil {
			return err
		}
		if channel["ContentType"] != "text/csv" {
			return Failure("ValidationException", "The ContentType of every channel must be text/csv; the simulator does not read the default, application/x-recordio-protobuf.")
		}
		for _, err := range []error{
			sageMakerFixed(channel, "InputDataConfig.", "CompressionType", "None"),
			sageMakerFixed(channel, "InputDataConfig.", "RecordWrapperType", "None"),
			sageMakerFixed(channel, "InputDataConfig.", "InputMode", "File"),
			sageMakerFixed(objects, "S3DataSource.", "S3DataType", "S3Prefix"),
			sageMakerFixed(objects, "S3DataSource.", "S3DataDistributionType", "FullyReplicated"),
		} {
			if err != nil {
				return err
			}
		}
		if _, _, err := sageMakerS3URI("S3DataSource.S3Uri", objects["S3Uri"]); err != nil {
			return err
		}
	}
	if !seen["train"] {
		return Failure("ValidationException", "Linear Learner requires the channel train.")
	}
	return nil
}

// sageMakerNew checks a new resource in the transaction that inserts it: its
// name must be free, and the image it names must be the one of the Region.
func sageMakerNew(code, image string) func(querier, row) error {
	return func(tx querier, r row) error {
		if _, err := findARN(tx, r.Service, r.ARN); err == nil {
			return Failure(code, fmt.Sprintf("The name %s is already used in this Region.", r.Name))
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if image == "" {
			return nil
		}
		return sageMakerImage(r.Region, lookupPath(r.Document, image))
	}
}

// sageMakerPhase enters a status of a training job: it ends the running
// transition and starts the next, which a terminal status also ends.
func sageMakerPhase(document map[string]any, now time.Time, status, message string) {
	at := now.UTC().Format(time.RFC3339Nano)
	phases, _ := document["SecondaryStatusTransitions"].([]any)
	if len(phases) > 0 {
		if last, _ := phases[len(phases)-1].(map[string]any); last != nil && last["EndTime"] == nil {
			last["EndTime"] = at
		}
	}
	phase := map[string]any{"Status": status, "StartTime": at, "StatusMessage": message}
	terminal := map[string]string{"Completed": "Completed", "Failed": "Failed", "Stopped": "Stopped", "MaxRuntimeExceeded": "Stopped", "Stopping": "Stopping"}[status]
	if terminal != "" {
		document["TrainingJobStatus"] = terminal
	}
	if terminal != "" && terminal != "Stopping" {
		phase["EndTime"], document["TrainingEndTime"] = at, at
	}
	document["SecondaryStatusTransitions"] = append(phases, phase)
	document["SecondaryStatus"], document["LastModifiedTime"] = status, at
}

// sageMakerOutcomeBytes is the room that accepted work keeps in the document of
// its resource. The longest outcome, with a FailureReason of 1024 characters
// that JSON escapes, needs less, so every outcome can be stored.
const sageMakerOutcomeBytes = 16 << 10

// sageMakerAccept queues the work that a create or update starts.
func sageMakerAccept(q *request, tx *sql.Tx, r *row) error {
	if q.e.cfg.SageMakerS3 == nil {
		return Failure("ValidationException", "This simulator has no local S3 store bound for Amazon SageMaker AI.")
	}
	if r.Kind == "trainingJob" {
		sageMakerPhase(r.Document, q.now(), "Starting", "The job waits for the simulator's trainer. No instance is launched.")
	}
	document, err := json.Marshal(r.Document)
	if err != nil {
		return err
	}
	if most := maxDocumentBytes - sageMakerOutcomeBytes; len(document) > most {
		return Failure("ValidationException", fmt.Sprintf("The description of the resource is longer than %d bytes, the simulator's limit.", most))
	}
	_, err = tx.Exec("INSERT INTO aws_sagemaker_work(kind, resource) VALUES(?,?)", r.Kind, r.ARN)
	return err
}

func sageMakerStoppable(_ querier, previous, _ row) error {
	if status := previous.Document["TrainingJobStatus"]; status != "InProgress" {
		return Failure("ValidationException", fmt.Sprintf("The training job %s is %v. Only a job that is InProgress can be stopped.", previous.Name, status))
	}
	return nil
}

func sageMakerStop(q *request, _ *sql.Tx, r *row) error {
	sageMakerPhase(r.Document, q.now(), "Stopping", "StopTrainingJob was called. The trainer stops before its next epoch.")
	return nil
}

func sageMakerJobDeletable(_ querier, r row) error {
	if status := r.Document["TrainingJobStatus"]; status == "InProgress" || status == "Stopping" {
		return Failure("ResourceInUse", fmt.Sprintf("The training job %s is %v. Only a job in a terminal state can be deleted.", r.Name, status))
	}
	return nil
}

// sageMakerListFilters are the members that sageMakerListed reads. The decoder
// refuses those that a list does not have.
var sageMakerListFilters = []string{"NameContains", "CreationTimeAfter", "CreationTimeBefore", "LastModifiedTimeAfter", "LastModifiedTimeBefore"}

// sageMakerListed serves the name and time filters of the lists. The references
// say whether CreationTimeAfter includes the given time.
func sageMakerListed(name string, inclusive bool) func(input, document map[string]any) bool {
	return func(input, document map[string]any) bool {
		if part, ok := input["NameContains"].(string); ok && !strings.Contains(dataText(document[name]), part) {
			return false
		}
		for _, stamp := range []string{"CreationTime", "LastModifiedTime"} {
			at, err := time.Parse(time.RFC3339Nano, dataText(document[stamp]))
			after, lower := input[stamp+"After"].(time.Time)
			before, upper := input[stamp+"Before"].(time.Time)
			if (lower || upper) && err != nil || upper && !at.Before(before) || lower && !at.After(after) && !(inclusive && stamp == "CreationTime" && at.Equal(after)) {
				return false
			}
		}
		return true
	}
}

// RunSageMaker trains jobs and loads endpoints until ctx ends. A long training
// delays the other jobs, but no endpoint.
func (e *Engine) RunSageMaker(ctx context.Context) {
	if e.cfg.SageMakerS3 == nil {
		return
	}
	var running sync.WaitGroup
	for _, kind := range []string{"trainingJob", "endpoint"} {
		worker := newSageMakerWorker(e, kind)
		running.Go(func() { everyTick(ctx, time.Second, func() { worker.work(ctx) }) })
	}
	running.Wait()
}

// sageMakerWorker performs the accepted work of one kind of resource, in order.
type sageMakerWorker struct {
	e          *Engine
	kind       string
	unreadable map[string]bool
	lost       map[int64]bool // Seq of the resources whose work ended without a stored outcome
}

func newSageMakerWorker(e *Engine, kind string) *sageMakerWorker {
	return &sageMakerWorker{e: e, kind: kind, unreadable: map[string]bool{}, lost: map[int64]bool{}}
}

func (w *sageMakerWorker) work(ctx context.Context) {
	rows, err := w.e.store.db.QueryContext(ctx, "SELECT resource FROM aws_sagemaker_work WHERE kind=? ORDER BY accepted", w.kind)
	if err != nil {
		return
	}
	var accepted []string
	for rows.Next() {
		var arn string
		if rows.Scan(&arn) == nil && !w.unreadable[arn] {
			accepted = append(accepted, arn)
		}
	}
	rows.Close()
	perform := w.train
	if w.kind == "endpoint" {
		perform = w.load
	}
	for _, arn := range accepted {
		if ctx.Err() != nil {
			return
		}
		r, err := findARN(w.e.store.db, sageMakerModel, arn)
		if errors.Is(err, sql.ErrNoRows) {
			continue // Deleted since it was selected.
		}
		if err != nil {
			log.Printf("sagemaker: leaving the unreadable stored resource %q in place: %v", arn, err)
			w.unreadable[arn] = true
			continue
		}
		if !w.lost[r.Seq] {
			if err = perform(ctx, r); err == nil || ctx.Err() != nil {
				continue // Done, or interrupted by a stop of the simulator.
			}
			log.Printf("sagemaker: the work on %s ended without an outcome and is not repeated: %v", arn, err)
			w.lost[r.Seq] = true
		}
		// While even this outcome cannot be stored, only storing it is repeated.
		if w.finish(ctx, r, func(_ *sql.Tx, document map[string]any) error {
			sageMakerFailed(document, w.e.cfg.Now(), w.kind, errSageMakerLost)
			return nil
		}) == nil {
			delete(w.lost, r.Seq)
		}
	}
}

func (w *sageMakerWorker) transact(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// finish stores the outcome of the work on accepted, unless that resource was
// deleted in the meantime. settle changes the document as it is now.
func (w *sageMakerWorker) finish(ctx context.Context, accepted row, settle func(tx *sql.Tx, document map[string]any) error) error {
	return w.transact(ctx, func(tx *sql.Tx) error {
		r, err := findARN(tx, sageMakerModel, accepted.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && r.Seq != accepted.Seq {
			return nil
		}
		if err != nil {
			return err
		}
		if err := settle(tx, r.Document); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_sagemaker_work WHERE resource=?", r.ARN); err != nil {
			return err
		}
		return updateUnchecked(tx, r)
	})
}

// read returns objects with an execution role, or the refusal.
func (w *sageMakerWorker) read(ctx context.Context, tx *sql.Tx, region string, role any, uri any, exact bool, maxBytes int) ([]ComprehendS3Object, error) {
	bucket, key, err := sageMakerS3URI("The S3 location", uri)
	if err != nil {
		return nil, &ComprehendS3Error{Message: err.Error()}
	}
	return w.e.cfg.SageMakerS3(ctx, tx, ComprehendS3Request{Region: region, Role: dataText(role), Bucket: bucket, Key: key, Exact: exact, MaxObjects: linearMaxObjects, MaxBytes: maxBytes})
}

var (
	errSageMakerStopped = errors.New("the job was stopped")
	errSageMakerRuntime = errors.New("the job reached MaxRuntimeInSeconds")
	errSageMakerLost    = errors.New("the simulator could not store the result of this work; its log says why")
)

// train performs one training job: it reads the channels in a transaction that
// also stores the progress, trains outside any transaction, and stores the
// artifact and the outcome together.
func (w *sageMakerWorker) train(ctx context.Context, job row) error {
	channels := map[string][]ComprehendS3Object{}
	var failure error
	err := w.transact(ctx, func(tx *sql.Tx) error {
		r, err := findARN(tx, sageMakerModel, job.ARN)
		if err != nil {
			return err
		}
		if r.Seq != job.Seq {
			return errNotOneRow
		}
		if job = r; r.Document["TrainingJobStatus"] != "InProgress" {
			failure = errSageMakerStopped
			return nil
		}
		left := linearMaxBytes
		configured, _ := r.Document["InputDataConfig"].([]any)
		for _, item := range configured {
			channel, _ := item.(map[string]any)
			name := dataText(channel["ChannelName"])
			objects, err := w.read(ctx, tx, r.Region, r.Document["RoleArn"], lookupPath(channel, "DataSource.S3DataSource.S3Uri"), false, left)
			if refused := (*ComprehendS3Error)(nil); errors.As(err, &refused) {
				failure = fmt.Errorf("channel %s: %w", name, refused)
				return nil
			}
			if err != nil {
				return err
			}
			for _, object := range objects {
				left -= len(object.Data)
			}
			channels[name] = objects
		}
		now := w.e.cfg.Now()
		// A job that the simulator starts again forgets the interrupted attempt.
		phases, _ := r.Document["SecondaryStatusTransitions"].([]any)
		r.Document["SecondaryStatusTransitions"] = phases[:min(1, len(phases))]
		sageMakerPhase(r.Document, now, "Downloading", "The channels were read from Amazon S3 with the execution role.")
		sageMakerPhase(r.Document, now, "Training", "The simulator's own Linear Learner trainer is running.")
		r.Document["TrainingStartTime"] = now.UTC().Format(time.RFC3339Nano)
		return updateUnchecked(tx, r)
	})
	if err != nil {
		return err
	}
	var artifact []byte
	var metrics []any
	if failure == nil {
		artifact, metrics, failure = w.fit(ctx, job, channels)
	}
	if ctx.Err() != nil {
		return ctx.Err() // The simulator stops; the job starts again with it.
	}
	return w.finish(ctx, job, func(tx *sql.Tx, document map[string]any) error {
		now := w.e.cfg.Now()
		if started, err := time.Parse(time.RFC3339Nano, dataText(document["TrainingStartTime"])); err == nil {
			document["TrainingTimeInSeconds"] = max(int64(now.Sub(started)/time.Second), 0)
		}
		if document["TrainingJobStatus"] != "InProgress" || errors.Is(failure, errSageMakerStopped) {
			sageMakerPhase(document, now, "Stopped", "The job was stopped. No model artifact was written.")
			return nil
		}
		if errors.Is(failure, errSageMakerRuntime) {
			sageMakerPhase(document, now, "MaxRuntimeExceeded", "The job reached MaxRuntimeInSeconds. No model artifact was written.")
			return nil
		}
		if failure == nil {
			bucket, prefix, err := sageMakerS3URI("OutputDataConfig.S3OutputPath", lookupPath(document, "OutputDataConfig.S3OutputPath"))
			if err != nil {
				return err
			}
			key := strings.TrimPrefix(strings.TrimSuffix(prefix, "/")+"/"+job.Name+"/output/model.tar.gz", "/")
			refused, err := storeRoleObject(ctx, tx, w.e.cfg.SageMakerS3, ComprehendS3Request{Region: job.Region, Role: dataText(document["RoleArn"]), Bucket: bucket, Key: key, Data: artifact})
			if err != nil {
				return err
			}
			if refused == "" {
				sageMakerPhase(document, now, "Uploading", "The model artifact was written with the execution role.")
				sageMakerPhase(document, now, "Completed", "The training job completed.")
				document["ModelArtifacts"] = map[string]any{"S3ModelArtifacts": "s3://" + bucket + "/" + key}
				document["FinalMetricDataList"] = metrics
				return nil
			}
			failure = fmt.Errorf("the model artifact could not be written: %s", refused)
		}
		sageMakerFailed(document, now, w.kind, failure)
		return nil
	})
}

// sageMakerFailed is the outcome of work that failed. It leaves an endpoint
// whose update failed with the variants that it serves.
func sageMakerFailed(document map[string]any, now time.Time, kind string, failure error) {
	document["FailureReason"] = sageMakerReason(failure)
	if kind == "endpoint" {
		document["EndpointStatus"], document["LastModifiedTime"] = "Failed", now.UTC().Format(time.RFC3339Nano)
		return
	}
	sageMakerPhase(document, now, "Failed", "The training job failed. FailureReason says why.")
}

// sageMakerReason bounds a failure to the 1024 characters of FailureReason.
func sageMakerReason(failure error) string {
	text := []rune(failure.Error())
	return string(text[:min(len(text), 1024)])
}

// fit trains on the channels of a job and returns the artifact and its metrics.
func (w *sageMakerWorker) fit(ctx context.Context, job row, channels map[string][]ComprehendS3Object) ([]byte, []any, error) {
	settings, err := linearHyperparameters(job.Document["HyperParameters"])
	if err != nil {
		return nil, nil, err
	}
	data, width := map[string]*linearData{"validation": {}}, settings.features
	for _, name := range []string{"train", "validation", "test"} {
		if objects, ok := channels[name]; ok {
			if data[name], err = linearChannel(objects, settings.predictor, width); err != nil {
				return nil, nil, fmt.Errorf("channel %s: %w", name, err)
			}
			width = data[name].width
		}
		delete(channels, name)
	}
	allowed, _ := dlmInt(lookupPath(job.Document, "StoppingCondition.MaxRuntimeInSeconds"))
	started, asked := time.Now(), time.Now()
	model, err := linearTrain(settings, data["train"], data["validation"], func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if spent := time.Since(started); spent >= time.Duration(allowed)*time.Second {
			return errSageMakerRuntime
		} else if spent >= linearMaxTime {
			return fmt.Errorf("training took longer than %s, the simulator's limit. Lower epochs or the size of the data", linearMaxTime)
		}
		if time.Since(asked) < time.Second {
			return nil
		}
		asked = time.Now()
		if r, err := findARN(w.e.store.db, sageMakerModel, job.ARN); err == nil && r.Document["TrainingJobStatus"] != "InProgress" {
			return errSageMakerStopped
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	var metrics []any
	at := w.e.cfg.Now().UTC()
	for _, name := range []string{"train", "validation", "test"} {
		if d := data[name]; d != nil && d.rows() > 0 {
			loss, accuracy := model.measure(d)
			named := map[string]float64{"objective_loss": loss, "mse": loss}
			if model.Predictor == "binary_classifier" {
				named = map[string]float64{"objective_loss": loss, "binary_classification_accuracy": accuracy}
			}
			for _, metric := range slices.Sorted(maps.Keys(named)) {
				if !(named[metric] <= math.MaxFloat32) { // Also not a number. Value of MetricData is a 32-bit float.
					return nil, nil, fmt.Errorf("channel %s: the metric %s is not a finite 32-bit number. Scale the data", name, metric)
				}
				metrics = append(metrics, map[string]any{"MetricName": name + ":" + metric, "Value": named[metric], "Timestamp": at.Format(time.RFC3339Nano)})
			}
		}
	}
	artifact, err := linearArtifact(model, at)
	return artifact, metrics, err
}
