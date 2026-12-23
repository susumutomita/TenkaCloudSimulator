package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"
)

// The Linear Learner built-in algorithm of Amazon SageMaker AI, for a binary
// classifier or a regressor on text/csv. AWS documents the hyperparameters, the
// data formats and the responses, but not the numerics of its trainer. The
// numbers of a model come from the trainer in this file: mini-batch gradient
// descent on the documented losses, in the order of the rows.

// Bounds of one training job. They are limits of the simulator.
const (
	linearMaxBytes    = 8 << 20 // all channels of a job
	linearMaxObjects  = 100     // of one channel
	linearMaxRows     = 100000  // of one channel
	linearMaxFeatures = 1000
	linearMaxEpochs   = 1000
	linearMaxTime     = time.Minute
	linearMaxArtifact = 1 << 20

	// linearFormat names the content of an artifact. It is not the serialized
	// MXNet object that the AWS container writes.
	linearFormat = "tenkacloud-simulator/linear-learner/1"
	linearEntry  = "linear-learner.json"
)

// linearModel is a trained model, in the units of the training data.
type linearModel struct {
	Format    string    `json:"format"`
	Predictor string    `json:"predictor_type"`
	Weights   []float64 `json:"weights"`
	Bias      float64   `json:"bias"`
}

// linearSettings are the hyperparameters the trainer honours.
type linearSettings struct {
	predictor, optimizer                 string
	features, epochs, batch, patience    int
	rate, l1, wd, beta1, beta2, progress float64
	normalizeData, normalizeLabel, bias  bool
}

func linearDefaults() linearSettings {
	return linearSettings{optimizer: "adam", epochs: 15, batch: 1000, patience: 3, progress: 0.001,
		rate: 0.1, beta1: 0.9, beta2: 0.999, normalizeData: true, normalizeLabel: true, bias: true}
}

// linearParameters reads one hyperparameter each and reports whether its value
// is supported. "auto" keeps the default where AWS documents it as a value.
var linearParameters = map[string]func(s *linearSettings, value string) bool{
	"predictor_type": func(s *linearSettings, v string) bool {
		s.predictor = v
		return v == "binary_classifier" || v == "regressor"
	},
	"feature_dim": func(s *linearSettings, v string) bool {
		return v == "auto" || linearWhole(&s.features, v, linearMaxFeatures)
	},
	"epochs":                   func(s *linearSettings, v string) bool { return linearWhole(&s.epochs, v, linearMaxEpochs) },
	"mini_batch_size":          func(s *linearSettings, v string) bool { return linearWhole(&s.batch, v, math.MaxInt32) },
	"early_stopping_patience":  func(s *linearSettings, v string) bool { return linearWhole(&s.patience, v, math.MaxInt32) },
	"early_stopping_tolerance": func(s *linearSettings, v string) bool { return linearNumber(&s.progress, v) && s.progress > 0 },
	"learning_rate":            func(s *linearSettings, v string) bool { return v == "auto" || linearNumber(&s.rate, v) && s.rate > 0 },
	"l1":                       func(s *linearSettings, v string) bool { return v == "auto" || linearNumber(&s.l1, v) },
	"wd":                       func(s *linearSettings, v string) bool { return v == "auto" || linearNumber(&s.wd, v) },
	"beta_1":                   func(s *linearSettings, v string) bool { return v == "auto" || linearNumber(&s.beta1, v) && s.beta1 < 1 },
	"beta_2":                   func(s *linearSettings, v string) bool { return v == "auto" || linearNumber(&s.beta2, v) && s.beta2 < 1 },
	"normalize_data":           func(s *linearSettings, v string) bool { return v == "auto" || linearFlag(&s.normalizeData, v) },
	"normalize_label":          func(s *linearSettings, v string) bool { return v == "auto" || linearFlag(&s.normalizeLabel, v) },
	"use_bias":                 func(s *linearSettings, v string) bool { return linearFlag(&s.bias, v) },
	"num_models":               func(_ *linearSettings, v string) bool { return v == "auto" || v == "1" },
	"optimizer": func(s *linearSettings, v string) bool {
		if v != "auto" {
			s.optimizer = v
		}
		return s.optimizer == "adam" || s.optimizer == "sgd"
	},
	"loss": func(s *linearSettings, v string) bool {
		return v == "auto" || v == map[string]string{"binary_classifier": "logistic", "regressor": "squared_loss"}[s.predictor]
	},
}

func linearWhole(target *int, value string, most int) bool {
	n, err := strconv.Atoi(value)
	*target = n
	return err == nil && n >= 1 && n <= most
}

func linearNumber(target *float64, value string) bool {
	n, err := strconv.ParseFloat(value, 64)
	*target = n
	return err == nil && n >= 0 && !math.IsInf(n, 0)
}

func linearFlag(target *bool, value string) bool {
	*target = value == "true"
	return value == "true" || value == "false"
}

// linearHyperparameters reads the HyperParameters of a request or of a stored
// job. Every key the trainer does not honour is refused.
func linearHyperparameters(raw any) (linearSettings, error) {
	s := linearDefaults()
	given, _ := raw.(map[string]any)
	if _, ok := given["predictor_type"].(string); !ok {
		return s, Failure("ValidationException", "HyperParameters must hold predictor_type, which Linear Learner requires.")
	}
	names := slices.Sorted(maps.Keys(given))
	slices.SortStableFunc(names, func(a, b string) int { // predictor_type decides which loss is valid.
		if a == "predictor_type" {
			return -1
		} else if b == "predictor_type" {
			return 1
		}
		return 0
	})
	for _, name := range names {
		value, _ := given[name].(string)
		if set := linearParameters[name]; set == nil {
			return s, Failure("ValidationException", fmt.Sprintf("The simulator's Linear Learner does not support the hyperparameter %s.", name))
		} else if !set(&s, value) {
			return s, Failure("ValidationException", fmt.Sprintf("The simulator's Linear Learner does not support this value of the hyperparameter %s. See the documented bounds of the simulator.", name))
		}
	}
	return s, nil
}

// linearData is a matrix of rows, with the label of each row in training data.
type linearData struct {
	width  int
	values []float64
	labels []float64
}

func (d *linearData) rows() int { return len(d.values) / max(d.width, 1) }

func (d *linearData) row(i int) []float64 { return d.values[i*d.width : (i+1)*d.width] }

// add appends the rows of one text/csv document, which has no header. With
// labelled, the first column of a row is its label. The error says what is
// wrong in words that a job or a response can carry.
func (d *linearData) add(document []byte, labelled bool, maxRows int) error {
	extra := 0
	if labelled {
		extra = 1
	}
	number := 0
	for line := range bytes.Lines(document) {
		number++
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		width := bytes.Count(line, []byte(",")) + 1 - extra
		if d.width == 0 {
			if width < 1 || width > linearMaxFeatures {
				return fmt.Errorf("line %d has %d features; the simulator takes 1 to %d", number, width, linearMaxFeatures)
			}
			d.width = width
		}
		if width != d.width {
			return fmt.Errorf("line %d has %d features, not %d", number, width, d.width)
		}
		if d.rows() >= maxRows {
			return fmt.Errorf("there are more than %d rows, the simulator's limit", maxRows)
		}
		column := 0
		for cell := range bytes.SplitSeq(line, []byte(",")) {
			column++
			value, err := strconv.ParseFloat(string(bytes.TrimSpace(cell)), 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("line %d column %d is not a finite number (text/csv has no header)", number, column)
			}
			if labelled && column == 1 {
				d.labels = append(d.labels, value)
			} else {
				d.values = append(d.values, value)
			}
		}
	}
	return nil
}

// linearChannel reads the labelled rows of one channel. width is the number of
// features that the job or its train channel fixed, or 0.
func linearChannel(objects []ComprehendS3Object, predictor string, width int) (*linearData, error) {
	d := &linearData{width: width}
	for _, object := range objects {
		if err := d.add(object.Data, true, linearMaxRows); err != nil {
			return nil, fmt.Errorf("object %q: %w", object.Key, err)
		}
	}
	if d.rows() == 0 {
		return nil, errors.New("its objects hold no rows")
	}
	if predictor == "binary_classifier" && slices.ContainsFunc(d.labels, func(label float64) bool { return label != 0 && label != 1 }) {
		return nil, errors.New("the labels of a binary classifier must be 0 or 1")
	}
	return d, nil
}

// output is the linear function of one row, as a probability for a classifier.
func (m *linearModel) output(features []float64) float64 {
	sum := m.Bias
	for i, w := range m.Weights {
		sum += w * features[i]
	}
	if m.Predictor == "binary_classifier" {
		return 1 / (1 + math.Exp(-sum))
	}
	return sum
}

// measure returns the mean loss of the model on labelled rows, without the
// regularization: logistic loss or squared error in the units of the label. For
// a classifier it also returns the accuracy at the threshold 0.5.
func (m *linearModel) measure(d *linearData) (loss, accuracy float64) {
	right := 0
	for i, label := range d.labels {
		y := m.output(d.row(i))
		if m.Predictor == "binary_classifier" {
			if (y >= 0.5) == (label == 1) {
				right++
			}
			likelihood := y
			if label == 0 {
				likelihood = 1 - y
			}
			loss -= math.Log(max(likelihood, 1e-15))
		} else {
			loss += (y - label) * (y - label)
		}
	}
	n := float64(len(d.labels))
	return loss / n, float64(right) / n
}

// errLinearDiverged reports training that left the finite numbers.
var errLinearDiverged = errors.New("training diverged: the loss is not finite. Lower learning_rate or scale the data")

// linearTrain fits a model to train. After every epoch it measures the model on
// the validation rows, or on the training rows without them, and it keeps the
// best epoch. proceed runs before each epoch and ends the training with its error.
func linearTrain(s linearSettings, train, validation *linearData, proceed func() error) (*linearModel, error) {
	width, rows := train.width, train.rows()
	mean, scale := make([]float64, width+1), make([]float64, width+1) // The last place is the label.
	for i := range scale {
		scale[i] = 1
	}
	if s.normalizeData {
		for c := range width {
			mean[c], scale[c] = linearSpread(rows, func(i int) float64 { return train.values[i*width+c] })
		}
	}
	classifier := s.predictor == "binary_classifier"
	if s.normalizeLabel && !classifier {
		mean[width], scale[width] = linearSpread(rows, func(i int) float64 { return train.labels[i] })
	}
	if !s.bias {
		clear(mean) // A shift would come back as a bias.
	}
	measured := validation
	if measured.rows() == 0 {
		measured = train
	}
	// weights, gradient and the two moments hold the bias in their last place.
	weights, gradient := make([]float64, width+1), make([]float64, width+1)
	first, second := make([]float64, width+1), make([]float64, width+1)
	scaled := make([]float64, width)
	var best *linearModel
	bestLoss, reference, stale, steps := math.Inf(1), math.Inf(1), 0, 0
	for range s.epochs {
		if err := proceed(); err != nil {
			return nil, err
		}
		for start := 0; start < rows; start += s.batch {
			end := min(start+s.batch, rows)
			clear(gradient)
			for i := start; i < end; i++ {
				y := weights[width]
				for c, value := range train.row(i) {
					scaled[c] = (value - mean[c]) / scale[c]
					y += weights[c] * scaled[c]
				}
				if classifier {
					y = 1 / (1 + math.Exp(-y))
				}
				miss := y - (train.labels[i]-mean[width])/scale[width]
				for c, value := range scaled {
					gradient[c] += miss * value
				}
				gradient[width] += miss
			}
			steps++
			warm1, warm2 := 1-math.Pow(s.beta1, float64(steps)), 1-math.Pow(s.beta2, float64(steps))
			for c := range gradient {
				g := gradient[c] / float64(end-start)
				if c == width {
					if !s.bias {
						continue
					}
				} else if g += s.wd * weights[c]; weights[c] != 0 {
					g += math.Copysign(s.l1, weights[c])
				}
				if s.optimizer == "adam" {
					first[c] = s.beta1*first[c] + (1-s.beta1)*g
					second[c] = s.beta2*second[c] + (1-s.beta2)*g*g
					g = first[c] / warm1 / (math.Sqrt(second[c]/warm2) + 1e-8)
				}
				weights[c] -= s.rate * g
			}
		}
		model := &linearModel{Format: linearFormat, Predictor: s.predictor, Weights: make([]float64, width), Bias: weights[width]*scale[width] + mean[width]}
		for c := range width {
			model.Weights[c] = weights[c] * scale[width] / scale[c]
			model.Bias -= model.Weights[c] * mean[c]
		}
		loss, _ := model.measure(measured)
		if !model.finite() || math.IsNaN(loss) || math.IsInf(loss, 0) {
			return nil, errLinearDiverged
		}
		if loss < bestLoss {
			best, bestLoss = model, loss
		}
		if stale++; loss < reference*(1-s.progress) || math.IsInf(reference, 1) {
			reference, stale = loss, 0
		}
		if stale >= s.patience {
			break
		}
	}
	return best, nil
}

// linearSpread returns the mean and the standard deviation, or 1 for a constant.
func linearSpread(rows int, at func(int) float64) (mean, deviation float64) {
	for i := range rows {
		mean += at(i) / float64(rows)
	}
	for i := range rows {
		deviation += (at(i) - mean) * (at(i) - mean) / float64(rows)
	}
	if deviation = math.Sqrt(deviation); deviation == 0 {
		deviation = 1
	}
	return mean, deviation
}

func (m *linearModel) finite() bool {
	sum := m.Bias
	for _, w := range m.Weights {
		sum += math.Abs(w)
	}
	return !math.IsNaN(sum) && !math.IsInf(sum, 0)
}

// linearArtifact packs a model as model.tar.gz.
func linearArtifact(m *linearModel, at time.Time) ([]byte, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return tarGzip(linearEntry, data, at)
}

// linearLoad reads a model from the first file of a model.tar.gz that has the
// simulator's format. The archive may come from anyone who can write the object.
func linearLoad(artifact []byte) (*linearModel, error) {
	foreign := errors.New("the artifact is not a model.tar.gz that the simulator's Linear Learner wrote")
	zipped, err := gzip.NewReader(bytes.NewReader(artifact))
	if err != nil {
		return nil, foreign
	}
	archive := tar.NewReader(io.LimitReader(zipped, linearMaxArtifact))
	header, err := archive.Next()
	if err != nil || header.Name != linearEntry {
		return nil, foreign
	}
	data, err := io.ReadAll(archive)
	if err != nil {
		return nil, foreign
	}
	return linearDecode(data)
}

func linearDecode(data []byte) (*linearModel, error) {
	var m linearModel
	if err := json.Unmarshal(data, &m); err != nil || m.Format != linearFormat || m.Predictor != "binary_classifier" && m.Predictor != "regressor" || len(m.Weights) < 1 || len(m.Weights) > linearMaxFeatures || !m.finite() {
		return nil, errors.New("the artifact does not hold a usable Linear Learner model of the simulator")
	}
	return &m, nil
}
