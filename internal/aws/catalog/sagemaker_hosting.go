package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"mime"
	"time"
)

// Amazon SageMaker AI models, endpoint configurations and endpoints, and the
// InvokeEndpoint operation of Amazon SageMaker Runtime. The worker loads the
// artifact of every variant with the execution role of its model; an endpoint
// is InService only with all of them loaded, and it answers from those copies
// until an update has loaded others.

const (
	sageMakerRuntimeModel = "sagemaker-runtime"
	sageMakerMaxInstances = 5000 // rows of one InvokeEndpoint request
)

var sageMakerRuntime = &Service{
	Model: sageMakerRuntimeModel, Title: "Amazon SageMaker Runtime", IAMPrefix: "sagemaker", Issues: []int{182},
	Ops: []Op{{Name: "InvokeEndpoint", Kind: Native, Handle: sageMakerInvoke}},
	Bounds: []string{
		"InvokeEndpoint answers from the models that an endpoint of Amazon SageMaker AI loaded: Linear Learner models that the simulator's own trainer wrote, never the AWS algorithm. The body is text/csv (rows of features without a label and without a header) or application/json ({\"instances\": [{\"features\": [..]}]}), at most 256 KiB and 5000 rows, which are simulator limits below the 6291456 bytes of the model. The answer is application/json in the documented Linear Learner format: a score for a regressor, a score and a predicted_label for a binary classifier, whose threshold is always 0.5. TargetVariant selects a variant; otherwise the weights of the variants decide at random. Every other request header of the operation is refused with ValidationError.",
		"A body the model cannot read is ModelError (HTTP 424) with OriginalStatusCode 400, another ContentType is 415 and another Accept is 406. An endpoint that does not exist or has no loaded model is ValidationError. An endpoint whose update runs or failed answers from the models it had before. sagemaker:InvokeEndpoint is authorized on the endpoint before any lookup. InvokeEndpointAsync and InvokeEndpointWithResponseStream return UnknownOperationException with HTTP 501.",
	},
}

func sageMakerCreateModel(input map[string]any) error {
	if _, err := sageMakerOnly(input, "", "ModelName", "PrimaryContainer", "ExecutionRoleArn", "Tags"); err != nil {
		return err
	}
	container, err := sageMakerOnly(input["PrimaryContainer"], "PrimaryContainer.", "Image", "ModelDataUrl", "Mode")
	if err != nil {
		return err
	}
	if container == nil || input["ExecutionRoleArn"] == nil {
		return Failure("ValidationException", "PrimaryContainer and ExecutionRoleArn are required: the simulator loads ModelDataUrl with that role.")
	}
	if err := sageMakerFixed(container, "PrimaryContainer.", "Mode", "SingleModel"); err != nil {
		return err
	}
	if _, key, err := sageMakerS3URI("PrimaryContainer.ModelDataUrl", container["ModelDataUrl"]); err != nil {
		return err
	} else if key == "" {
		return Failure("ValidationException", "PrimaryContainer.ModelDataUrl must name the model.tar.gz object.")
	}
	return nil
}

func sageMakerCreateEndpointConfig(input map[string]any) error {
	if _, err := sageMakerOnly(input, "", "EndpointConfigName", "ProductionVariants", "Tags"); err != nil {
		return err
	}
	variants, _ := input["ProductionVariants"].([]any)
	names := map[string]bool{}
	for _, item := range variants {
		variant, err := sageMakerOnly(item, "ProductionVariants.", "VariantName", "ModelName", "InstanceType", "InitialInstanceCount", "InitialVariantWeight")
		if err != nil {
			return err
		}
		if variant["ModelName"] == nil || variant["InstanceType"] == nil || variant["InitialInstanceCount"] == nil {
			return Failure("ValidationException", "Every production variant needs ModelName, InstanceType and InitialInstanceCount.")
		}
		name := dataText(variant["VariantName"])
		if names[name] {
			return Failure("ValidationException", "The variant name "+name+" is used twice.")
		}
		names[name] = true
		if variant["InitialVariantWeight"] == nil {
			variant["InitialVariantWeight"] = float64(1) // The documented default.
		}
	}
	return nil
}

func sageMakerChangeEndpoint(input map[string]any) error {
	_, err := sageMakerOnly(input, "", "EndpointName", "EndpointConfigName", "Tags")
	return err
}

// sageMakerEndpointTargets are the two resources the service authorization
// reference lists for CreateEndpoint and UpdateEndpoint.
func sageMakerEndpointTargets(q *request) []string {
	config, endpoint := dataText(q.input["EndpointConfigName"]), dataText(q.input["EndpointName"])
	return []string{q.formatARN(q.resource(), endpoint, endpoint, nil), q.formatARN(q.b.spec.resource("endpointConfig"), config, config, nil)}
}

func sageMakerUpdatable(_ querier, previous, _ row) error {
	if status := previous.Document["EndpointStatus"]; status != "InService" {
		return Failure("ValidationException", fmt.Sprintf("The endpoint %s is %v. Only an endpoint that is InService can be updated.", previous.Name, status))
	}
	return nil
}

// sageMakerVariant is one variant of an endpoint being loaded.
type sageMakerVariant struct {
	name     string
	weight   float64
	artifact []byte
	model    []byte
}

// load performs one CreateEndpoint or UpdateEndpoint: it reads the artifacts in
// a transaction, unpacks them outside it, and stores the models with the status.
func (w *sageMakerWorker) load(ctx context.Context, endpoint row) error {
	var variants []sageMakerVariant
	var failure error
	err := w.transact(ctx, func(tx *sql.Tx) error {
		named := func(kind string, name any) (row, error) {
			r, err := findBy(tx, sageMakerModel, endpoint.Region, kind, "", dataText(name), "name")
			if errors.Is(err, sql.ErrNoRows) {
				err = &ComprehendS3Error{Message: fmt.Sprintf("The %s %s does not exist.", kind, dataText(name))}
			}
			return r, err
		}
		config, err := named("endpointConfig", endpoint.Document["EndpointConfigName"])
		configured, _ := config.Document["ProductionVariants"].([]any)
		for i := 0; err == nil && i < len(configured); i++ {
			item, _ := configured[i].(map[string]any)
			v := sageMakerVariant{name: dataText(item["VariantName"])}
			v.weight, _ = Number(item["InitialVariantWeight"])
			var model row
			if model, err = named("model", item["ModelName"]); err != nil {
				break
			}
			var objects []ComprehendS3Object
			if objects, err = w.read(ctx, tx, endpoint.Region, model.Document["ExecutionRoleArn"], lookupPath(model.Document, "PrimaryContainer.ModelDataUrl"), true, linearMaxArtifact); err == nil {
				v.artifact = objects[0].Data
				variants = append(variants, v)
			}
		}
		if refused := (*ComprehendS3Error)(nil); errors.As(err, &refused) {
			failure, err = refused, nil
		}
		return err
	})
	if err != nil {
		return err
	}
	for i := 0; failure == nil && i < len(variants); i++ {
		model, err := linearLoad(variants[i].artifact)
		if err == nil {
			variants[i].model, err = json.Marshal(model)
		}
		if err != nil {
			failure = fmt.Errorf("variant %s: %w", variants[i].name, err)
		}
	}
	return w.finish(ctx, endpoint, func(tx *sql.Tx, document map[string]any) error {
		if failure != nil {
			sageMakerFailed(document, w.e.cfg.Now(), w.kind, failure)
			return nil
		}
		// The endpoint served with its earlier models until here.
		if _, err := tx.Exec("DELETE FROM aws_sagemaker_loaded WHERE endpoint=?", endpoint.ARN); err != nil {
			return err
		}
		summaries := []any{}
		for _, v := range variants {
			if _, err := tx.Exec("INSERT INTO aws_sagemaker_loaded(endpoint, variant, weight, model) VALUES(?,?,?,?)", endpoint.ARN, v.name, v.weight, string(v.model)); err != nil {
				return err
			}
			summaries = append(summaries, map[string]any{"VariantName": v.name, "CurrentWeight": v.weight, "DesiredWeight": v.weight})
		}
		document["EndpointStatus"], document["ProductionVariants"] = "InService", summaries
		document["LastModifiedTime"] = w.e.cfg.Now().UTC().Format(time.RFC3339Nano)
		return nil
	})
}

func sageMakerRuntimeInvalid(format string, args ...any) error {
	return Failure("ValidationError", fmt.Sprintf(format, args...))
}

// sageMakerModelError is the documented answer to an error of the model itself.
func sageMakerModelError(status int, message string) error {
	return &fault{kind: "validation", code: "ModelError", message: fmt.Sprintf("Received client error (%d) from the model with message %q.", status, message),
		fields: map[string]any{"OriginalStatusCode": status, "OriginalMessage": message}}
}

func sageMakerInvoke(q *request) (map[string]any, error) {
	name := dataText(q.input["EndpointName"])
	arn := "arn:aws:sagemaker:" + q.region + ":" + q.e.cfg.Account + ":endpoint/" + name
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, err := sageMakerOnly(q.input, "", "EndpointName", "Body", "ContentType", "Accept", "TargetVariant"); err != nil {
		return nil, sageMakerRuntimeInvalid("%s", err.Error())
	}
	variant, model, err := q.sageMakerServing(name, arn, dataText(q.input["TargetVariant"]))
	if err != nil {
		return nil, err
	}
	if accept := dataText(q.input["Accept"]); accept != "" && accept != "*/*" && accept != "application/json" {
		return nil, sageMakerModelError(406, "The simulator's Linear Learner answers only application/json.")
	}
	body, _ := q.input["Body"].([]byte)
	data, err := sageMakerInstances(dataText(q.input["ContentType"]), body, len(model.Weights))
	if err != nil {
		return nil, err
	}
	predictions := make([]map[string]any, data.rows())
	for i := range predictions {
		score := model.output(data.row(i))
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, sageMakerModelError(400, "The score of a row is not a finite number.")
		}
		predictions[i] = map[string]any{"score": score}
		if model.Predictor == "binary_classifier" {
			predictions[i]["predicted_label"] = 0
			if score >= 0.5 {
				predictions[i]["predicted_label"] = 1
			}
		}
	}
	answer, err := json.Marshal(map[string]any{"predictions": predictions})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Body": answer, "ContentType": "application/json", "InvokedProductionVariant": variant}, nil
}

// sageMakerServing chooses the variant that answers: the target, or one at
// random in proportion to the weights.
func (q *request) sageMakerServing(name, arn, target string) (string, *linearModel, error) {
	rows, err := q.readStore().Query("SELECT variant, weight, model FROM aws_sagemaker_loaded WHERE endpoint=? ORDER BY variant", arn)
	if err != nil {
		return "", nil, err
	}
	var loaded []sageMakerVariant
	total := 0.0
	for rows.Next() {
		var v sageMakerVariant
		if err := rows.Scan(&v.name, &v.weight, &v.model); err != nil {
			rows.Close()
			return "", nil, err
		}
		total += v.weight
		loaded = append(loaded, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", nil, err
	}
	if len(loaded) == 0 {
		r, err := findARN(q.readStore(), sageMakerModel, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, sageMakerRuntimeInvalid("Endpoint %s of account %s not found.", name, q.e.cfg.Account)
		}
		if err != nil {
			return "", nil, err
		}
		return "", nil, sageMakerRuntimeInvalid("Endpoint %s is %v and serves no model.", name, r.Document["EndpointStatus"])
	}
	chosen, at := -1, rand.Float64()*total
	for i, v := range loaded {
		if target != "" && v.name == target || target == "" && v.weight > 0 && at >= 0 {
			chosen = i
		}
		at -= v.weight
	}
	if chosen >= 0 {
		model, err := linearDecode(loaded[chosen].model)
		return loaded[chosen].name, model, err
	}
	if target != "" {
		return "", nil, sageMakerRuntimeInvalid("Endpoint %s has no variant %s.", name, target)
	}
	return "", nil, sageMakerRuntimeInvalid("Every variant of endpoint %s has the weight 0. Name one in TargetVariant.", name)
}

// sageMakerInstances reads the feature rows of a request body.
func sageMakerInstances(contentType string, body []byte, width int) (*linearData, error) {
	media, parameters, err := mime.ParseMediaType(contentType)
	if label, ok := parameters["label_size"]; err != nil || ok && label != "0" || media != "text/csv" && media != "application/json" {
		return nil, sageMakerModelError(415, "The simulator's Linear Learner reads text/csv without a label and application/json.")
	}
	data := &linearData{width: width}
	if media == "text/csv" {
		if err := data.add(body, false, sageMakerMaxInstances); err != nil {
			return nil, sageMakerModelError(400, err.Error())
		}
	} else {
		var request struct {
			Instances []struct {
				Features []*float64 `json:"features"` // nil for null, which is no number
			} `json:"instances"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF || len(request.Instances) > sageMakerMaxInstances {
			return nil, sageMakerModelError(400, fmt.Sprintf(`The body must be {"instances": [{"features": [..]}]} with at most %d instances.`, sageMakerMaxInstances))
		}
		for i, instance := range request.Instances {
			if len(instance.Features) != width {
				return nil, sageMakerModelError(400, fmt.Sprintf("instance %d has %d features, not %d", i+1, len(instance.Features), width))
			}
			for _, value := range instance.Features {
				if value == nil {
					return nil, sageMakerModelError(400, fmt.Sprintf("instance %d has a feature that is null", i+1))
				}
				data.values = append(data.values, *value)
			}
		}
	}
	if data.rows() == 0 {
		return nil, sageMakerModelError(400, "The body holds no rows.")
	}
	return data, nil
}
