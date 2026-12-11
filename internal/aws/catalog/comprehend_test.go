package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// comprehendS3 is an in-memory stand-in for the local S3 store behind the
// Comprehend hook. It lists by prefix like the real bridge.
type comprehendS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // bucket/key
	calls   []string
	deny    map[string]bool // bucket refused for reads and writes
	fail    error
}

func newComprehendS3() *comprehendS3 {
	return &comprehendS3{objects: map[string][]byte{}, deny: map[string]bool{}}
}

func (f *comprehendS3) hook(_ context.Context, tx *sql.Tx, r ComprehendS3Request) ([]ComprehendS3Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("%s %v %s %s/%s", r.Region, r.Write, r.Role, r.Bucket, r.Key))
	if f.fail != nil {
		return nil, f.fail
	}
	if f.deny[r.Bucket] {
		return nil, &ComprehendS3Error{"Access denied to " + r.Bucket}
	}
	if r.Write && r.Bucket == "probe-out" {
		// Writes through the request's transaction, then refuses, as a real
		// store refusal after a partial write would.
		if _, err := tx.Exec("INSERT INTO comprehend_probe(key) VALUES(?)", r.Key); err != nil {
			return nil, err
		}
		return nil, &ComprehendS3Error{"probe refusal after a partial write"}
	}
	if r.Write {
		f.objects[r.Bucket+"/"+r.Key] = append([]byte(nil), r.Data...)
		return nil, nil
	}
	var keys []string
	for path := range f.objects {
		if strings.HasPrefix(path, r.Bucket+"/"+r.Key) {
			keys = append(keys, path)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return nil, &ComprehendS3Error{"No object starts with " + r.Key}
	}
	if len(keys) > r.MaxObjects {
		return nil, &ComprehendS3Error{"too many objects"}
	}
	var out []ComprehendS3Object
	total := 0
	for _, path := range keys {
		total += len(f.objects[path])
		out = append(out, ComprehendS3Object{Key: strings.TrimPrefix(path, r.Bucket+"/"), Data: f.objects[path]})
	}
	if total > r.MaxBytes {
		return nil, &ComprehendS3Error{"too many bytes"}
	}
	return out, nil
}

func (f *comprehendS3) put(path string, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[path] = []byte(data)
}

func (f *comprehendS3) get(path string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[path]
	return data, ok
}

func (f *comprehendS3) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type comprehendHarness struct {
	*harness
	s3 *comprehendS3
}

func newComprehendHarness(t *testing.T) *comprehendHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c := &comprehendHarness{s3: newComprehendS3()}
	c.harness = &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	c.open()
	return c
}

// open builds a new engine on the same database, as a restart does.
func (c *comprehendHarness) open() {
	c.t.Helper()
	engine, err := New(c.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: c.policy.authorize, Now: func() time.Time { return c.now }, ComprehendS3: c.s3.hook}, []*Service{comprehend})
	if err != nil {
		c.t.Fatal(err)
	}
	c.engine = engine
}

const comprehendRole = "arn:aws:iam::000000000000:role/comprehend-data"

// comprehendTraining writes per labels n documents with distinctive words.
func comprehendTraining(n int, labels ...string) string {
	words := map[string]string{"billing": "invoice charge refund payment", "support": "crash error login broken", "sales": "quote discount demo pricing"}
	var b strings.Builder
	for i := 0; i < n; i++ {
		for _, label := range labels {
			fmt.Fprintf(&b, "%s,\"%s number %d, please\"\n", label, words[label], i)
		}
	}
	return b.String()
}

func comprehendClassifierInput(name string, extra map[string]any) map[string]any {
	input := map[string]any{"DocumentClassifierName": name, "DataAccessRoleArn": comprehendRole, "LanguageCode": "en",
		"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/"}}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func comprehendJobInput(classifier string, extra map[string]any) map[string]any {
	input := map[string]any{"DocumentClassifierArn": classifier, "DataAccessRoleArn": comprehendRole,
		"InputDataConfig":  map[string]any{"S3Uri": "s3://job-in/docs/", "InputFormat": "ONE_DOC_PER_LINE"},
		"OutputDataConfig": map[string]any{"S3Uri": "s3://job-out/results"}}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func (c *comprehendHarness) trained(name string) string {
	c.t.Helper()
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support", "sales"))
	r := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput(name, nil))
	expect(c.t, r, 200, "")
	arn := str(r.body["DocumentClassifierArn"])
	props := c.describe(arn)
	if props["Status"] != "TRAINED" {
		c.t.Fatalf("classifier %v", props)
	}
	return arn
}

func (c *comprehendHarness) describe(arn string) map[string]any {
	c.t.Helper()
	r := c.json1("comprehend", "DescribeDocumentClassifier", map[string]any{"DocumentClassifierArn": arn})
	expect(c.t, r, 200, "")
	return r.body["DocumentClassifierProperties"].(map[string]any)
}

func (c *comprehendHarness) job(id string) map[string]any {
	c.t.Helper()
	r := c.json1("comprehend", "DescribeDocumentClassificationJob", map[string]any{"JobId": id})
	expect(c.t, r, 200, "")
	return r.body["DocumentClassificationJobProperties"].(map[string]any)
}

func (c *comprehendHarness) rows(kind string) int {
	c.t.Helper()
	var n int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='comprehend' AND kind=?", kind).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

func comprehendPredictions(t *testing.T, archive []byte) []map[string]any {
	t.Helper()
	zipped, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(zipped)
	header, err := reader.Next()
	if err != nil || header.Name != "predictions.jsonl" {
		t.Fatalf("archive member %v %v", header, err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Fatalf("archive has more than one member: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var entry map[string]any
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.UseNumber()
		if err := decoder.Decode(&entry); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func TestComprehendClassifierTrainsAndClassificationJobWritesPredictions(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	if arn != "arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets" {
		t.Fatalf("arn %s", arn)
	}
	props := c.describe(arn)
	meta := props["ClassifierMetadata"].(map[string]any)
	if meta["NumberOfLabels"] != json.Number("3") || meta["NumberOfTrainedDocuments"] != json.Number("150") || meta["NumberOfTestDocuments"] != nil || meta["EvaluationMetrics"] != nil {
		t.Fatalf("metadata %v", meta)
	}
	for _, member := range []string{"SubmitTime", "EndTime", "TrainingStartTime", "TrainingEndTime"} {
		if _, ok := props[member].(json.Number); !ok {
			t.Fatalf("%s is not epoch seconds: %#v", member, props[member])
		}
	}
	if props["SubmitTime"] != json.Number("1793966400.123") {
		t.Fatalf("submit time %v", props["SubmitTime"])
	}
	if props["Mode"] != "MULTI_CLASS" || props["LanguageCode"] != "en" || props["DataAccessRoleArn"] != comprehendRole ||
		props["InputDataConfig"].(map[string]any)["DataFormat"] != "COMPREHEND_CSV" || props["Message"] != nil {
		t.Fatalf("properties %v", props)
	}

	c.s3.put("job-in/docs/one.txt", "my invoice shows a wrong charge\nthe app shows a crash at login\r\n")
	c.s3.put("job-in/docs/two.txt", "can I get a discount quote\n")
	started := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"JobName": "nightly"}))
	expect(t, started, 200, "")
	id := str(started.body["JobId"])
	if len(id) != 32 || started.body["JobStatus"] != "COMPLETED" || started.body["DocumentClassifierArn"] != arn ||
		started.body["JobArn"] != "arn:aws:comprehend:us-east-1:000000000000:document-classification-job/"+id {
		t.Fatalf("start %v", started.body)
	}
	job := c.job(id)
	key := "results/000000000000-CLN-" + id + "/output/output.tar.gz"
	if job["JobStatus"] != "COMPLETED" || job["JobName"] != "nightly" || job["OutputDataConfig"].(map[string]any)["S3Uri"] != "s3://job-out/"+key {
		t.Fatalf("job %v", job)
	}
	if _, ok := job["SubmitTime"].(json.Number); !ok {
		t.Fatalf("job submit time %#v", job["SubmitTime"])
	}
	archive, ok := c.s3.get("job-out/" + key)
	if !ok {
		t.Fatal("no output object")
	}
	lines := comprehendPredictions(t, archive)
	want := []struct{ file, line, label string }{{"one.txt", "0", "billing"}, {"one.txt", "1", "support"}, {"two.txt", "0", "sales"}}
	if len(lines) != len(want) {
		t.Fatalf("lines %v", lines)
	}
	for i, w := range want {
		classes := lines[i]["Classes"].([]any)
		top := classes[0].(map[string]any)
		if lines[i]["File"] != w.file || lines[i]["Line"] != w.line || top["Name"] != w.label || len(classes) != 3 {
			t.Fatalf("line %d: %v", i, lines[i])
		}
		var sum float64
		previous := 2.0
		for _, item := range classes {
			score, _ := item.(map[string]any)["Score"].(json.Number).Float64()
			if score > previous {
				t.Fatalf("scores not descending: %v", classes)
			}
			previous, sum = score, sum+score
		}
		if sum < 0.999 || sum > 1.001 {
			t.Fatalf("three of three posteriors must sum to 1: %v", classes)
		}
	}

	// One document per file, prefix without a trailing slash.
	c.s3.put("job-in/whole/a.txt", "refund for my payment please")
	perFile := comprehendJobInput(arn, map[string]any{"InputDataConfig": map[string]any{"S3Uri": "s3://job-in/whole"}, "OutputDataConfig": map[string]any{"S3Uri": "s3://job-out/"}})
	started = c.json1("comprehend", "StartDocumentClassificationJob", perFile)
	expect(t, started, 200, "")
	archive, ok = c.s3.get("job-out/000000000000-CLN-" + str(started.body["JobId"]) + "/output/output.tar.gz")
	if !ok {
		t.Fatal("no output object for the per-file job")
	}
	lines = comprehendPredictions(t, archive)
	if len(lines) != 1 || lines[0]["File"] != "a.txt" || lines[0]["Line"] != nil || lines[0]["Classes"].([]any)[0].(map[string]any)["Name"] != "billing" {
		t.Fatalf("per-file lines %v", lines)
	}
}

func TestComprehendClassifyRanksTwoLabelsAndIgnoresUnknownTokens(t *testing.T) {
	model := &comprehendModelData{Labels: []string{"a", "b"}, Documents: []int64{1, 3}, Tokens: []int64{2, 2},
		Vocabulary: map[string][][2]int64{"x": {{0, 2}}, "y": {{1, 2}}}}
	// Unknown tokens leave the priors 1/4 and 3/4.
	scores := model.classify("zzz")
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-12 }
	if len(scores) != 2 || scores[0].Name != "b" || !near(scores[0].Score, 0.75) || !near(scores[1].Score, 0.25) {
		t.Fatalf("priors %v", scores)
	}
	// P(x|a) = 3/4, P(x|b) = 1/4: 1/4*3/4 against 3/4*1/4 is a tie, ordered by label.
	scores = model.classify("X")
	if scores[0].Name != "a" || !near(scores[0].Score, 0.5) || !near(scores[1].Score, 0.5) {
		t.Fatalf("tie %v", scores)
	}
}

// The sparse scoring must equal the dense add-one formula for every label,
// and the top three must be the three highest of all labels.
func TestComprehendSparseScoresMatchTheDenseFormula(t *testing.T) {
	model := &comprehendModelData{Labels: []string{"a", "b", "c", "d", "e"}, Documents: []int64{50, 60, 70, 55, 65}, Tokens: []int64{120, 90, 80, 150, 40},
		Vocabulary: map[string][][2]int64{"x": {{0, 9}, {3, 1}}, "y": {{1, 7}, {2, 3}, {4, 2}}, "z": {{4, 30}}, "w": {{0, 1}, {1, 1}, {2, 1}, {3, 1}, {4, 1}}}}
	if !model.valid() {
		t.Fatal("a well-formed model is invalid")
	}
	for _, text := range []string{"x y z w", "z z z", "y w unknown", "", "x"} {
		var total float64
		for _, n := range model.Documents {
			total += float64(n)
		}
		dense := make([]float64, len(model.Labels))
		for i := range model.Labels {
			dense[i] = math.Log(float64(model.Documents[i]) / total)
			for _, token := range comprehendTokens(text) {
				pairs, ok := model.Vocabulary[token]
				if !ok {
					continue
				}
				count := 0.0
				for _, pair := range pairs {
					if pair[0] == int64(i) {
						count = float64(pair[1])
					}
				}
				dense[i] += math.Log((count + 1) / (float64(model.Tokens[i]) + float64(len(model.Vocabulary))))
			}
		}
		highest, sum := math.Inf(-1), 0.0
		for _, v := range dense {
			highest = math.Max(highest, v)
		}
		for i := range dense {
			dense[i] = math.Exp(dense[i] - highest)
			sum += dense[i]
		}
		order := []int{0, 1, 2, 3, 4}
		sort.SliceStable(order, func(a, b int) bool { return dense[order[a]] > dense[order[b]] })
		scores := model.classify(text)
		if len(scores) != 3 {
			t.Fatalf("%q: %v", text, scores)
		}
		for n, score := range scores {
			want := order[n]
			if score.Name != model.Labels[want] || math.Abs(score.Score-dense[want]/sum) > 1e-12 {
				t.Fatalf("%q: rank %d got %v, want %s %v", text, n, score, model.Labels[want], dense[want]/sum)
			}
		}
	}
	for name, broken := range map[string]func(*comprehendModelData){
		"one label": func(m *comprehendModelData) {
			m.Labels, m.Documents, m.Tokens = m.Labels[:1], m.Documents[:1], m.Tokens[:1]
		},
		"counts missing":       func(m *comprehendModelData) { m.Tokens = m.Tokens[:4] },
		"no documents":         func(m *comprehendModelData) { m.Documents[2] = 0 },
		"negative tokens":      func(m *comprehendModelData) { m.Tokens[2] = -1 },
		"label out of range":   func(m *comprehendModelData) { m.Vocabulary["q"] = [][2]int64{{5, 1}} },
		"label repeated":       func(m *comprehendModelData) { m.Vocabulary["q"] = [][2]int64{{1, 1}, {1, 2}} },
		"labels out of order":  func(m *comprehendModelData) { m.Vocabulary["q"] = [][2]int64{{2, 1}, {1, 2}} },
		"zero count":           func(m *comprehendModelData) { m.Vocabulary["q"] = [][2]int64{{1, 0}} },
		"negative label index": func(m *comprehendModelData) { m.Vocabulary["q"] = [][2]int64{{-1, 1}} },
	} {
		data, _ := json.Marshal(model)
		copy := &comprehendModelData{}
		_ = json.Unmarshal(data, copy)
		broken(copy)
		if copy.valid() {
			t.Fatalf("%s: a damaged model is valid", name)
		}
	}
}

func TestComprehendTrainingDataProblemsLeaveTheClassifierInError(t *testing.T) {
	long := strings.Repeat("l", 5001)
	cases := map[string]string{
		"one label":           comprehendTraining(60, "billing"),
		"too few per label":   comprehendTraining(50, "billing") + comprehendTraining(49, "support"),
		"invalid utf-8":       "billing,\xff\n",
		"byte order mark":     "\uFEFF" + comprehendTraining(50, "billing", "support"),
		"three columns":       "billing,a,b\n",
		"empty label":         ",text\n",
		"label too long":      long + ",text\n",
		"bare quote in field": "billing,a\"b\n",
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			c := newComprehendHarness(t)
			c.s3.put("train-data/set/a.csv", data)
			r := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("bad", nil))
			expect(t, r, 200, "")
			props := c.describe(str(r.body["DocumentClassifierArn"]))
			if props["Status"] != "IN_ERROR" || str(props["Message"]) == "" || props["ClassifierMetadata"] != nil || props["TrainingStartTime"] != nil {
				t.Fatalf("properties %v", props)
			}
			var models int
			if err := c.db.QueryRow("SELECT count(*) FROM comprehend_classifier_models").Scan(&models); err != nil || models != 0 {
				t.Fatalf("models %d %v", models, err)
			}
			job := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(str(r.body["DocumentClassifierArn"]), nil))
			expect(t, job, 400, "ResourceUnavailableException")
			if c.rows(comprehendJobKind) != 0 {
				t.Fatal("a refused job was stored")
			}
		})
	}
	// Exactly 50 per label and a 5000-character label train.
	c := newComprehendHarness(t)
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing")+strings.Repeat(long[:5000]+",text\n", 50))
	r := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("edge", nil))
	expect(t, r, 200, "")
	if props := c.describe(str(r.body["DocumentClassifierArn"])); props["Status"] != "TRAINED" {
		t.Fatalf("edge %v", props)
	}
	// Access failures are reported the same way.
	c.s3.deny["train-data"] = true
	r = c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("denied", nil))
	expect(t, r, 200, "")
	if props := c.describe(str(r.body["DocumentClassifierArn"])); props["Status"] != "IN_ERROR" || props["Message"] != "Access denied to train-data" {
		t.Fatalf("denied %v", props)
	}
}

func TestComprehendRefusesUnsupportedInputBeforeStoring(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("base")
	calls := c.s3.count()
	classifier := []map[string]any{
		{"Mode": "MULTI_LABEL"},
		{"OutputDataConfig": map[string]any{"S3Uri": "s3://out/x"}},
		{"VolumeKmsKeyId": "k"}, {"ModelKmsKeyId": "k"}, {"ModelPolicy": "{}"},
		{"VpcConfig": map[string]any{"SecurityGroupIds": []any{"sg-1"}, "Subnets": []any{"subnet-1"}}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/", "TestS3Uri": "s3://train-data/test"}},
		{"InputDataConfig": map[string]any{"DataFormat": "AUGMENTED_MANIFEST", "AugmentedManifests": []any{map[string]any{"S3Uri": "s3://m/x", "AttributeNames": []any{"a"}}}}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/", "DataFormat": "AUGMENTED_MANIFEST"}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/", "DocumentType": "SEMI_STRUCTURED_DOCUMENT"}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/", "Documents": map[string]any{"S3Uri": "s3://d/x"}}},
		{"InputDataConfig": map[string]any{}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://Bad_Bucket/x"}},
		{"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/a\x00b"}},
		{"DataAccessRoleArn": "arn:aws:iam::000000000000:role/a\x01b"},
		{"Tags": []any{map[string]any{"Key": "k\x00", "Value": "v"}}},
	}
	for i, extra := range classifier {
		expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput(fmt.Sprintf("refused%d", i), extra)), 400, "InvalidRequestException")
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("ja", map[string]any{"LanguageCode": "ja"})), 400, "UnsupportedLanguageException")
	tags := []any{}
	for i := 0; i < 51; i++ {
		tags = append(tags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tags", map[string]any{"Tags": tags})), 400, "TooManyTagsException")
	jobs := []map[string]any{
		{"FlywheelArn": "arn:aws:comprehend:us-east-1:000000000000:flywheel/f"},
		{"VolumeKmsKeyId": "k"},
		{"VpcConfig": map[string]any{"SecurityGroupIds": []any{"sg-1"}, "Subnets": []any{"subnet-1"}}},
		{"OutputDataConfig": map[string]any{"S3Uri": "s3://job-out/x", "KmsKeyId": "k"}},
		{"OutputDataConfig": map[string]any{"S3Uri": "s3://x/y"}, "InputDataConfig": map[string]any{"S3Uri": "https://job-in/docs/"}},
		{"DocumentClassifierArn": nil},
	}
	for _, extra := range jobs {
		input := comprehendJobInput(arn, extra)
		if _, drop := extra["DocumentClassifierArn"]; drop {
			delete(input, "DocumentClassifierArn")
		}
		expect(t, c.json1("comprehend", "StartDocumentClassificationJob", input), 400, "InvalidRequestException")
	}
	if c.rows(comprehendClassifierKind) != 1 || c.rows(comprehendJobKind) != 0 || c.s3.count() != calls {
		t.Fatalf("a refused request stored rows or reached S3: %d %d %d", c.rows(comprehendClassifierKind), c.rows(comprehendJobKind), c.s3.count()-calls)
	}
	// LabelDelimiter and DocumentReaderConfig are stored and echoed.
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support"))
	reader := map[string]any{"DocumentReadAction": "TEXTRACT_DETECT_DOCUMENT_TEXT"}
	r := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("echo", map[string]any{"Mode": "MULTI_CLASS",
		"InputDataConfig": map[string]any{"S3Uri": "s3://train-data/set/", "LabelDelimiter": ";", "DocumentType": "PLAIN_TEXT_DOCUMENT", "DocumentReaderConfig": reader}}))
	expect(t, r, 200, "")
	config := c.describe(str(r.body["DocumentClassifierArn"]))["InputDataConfig"].(map[string]any)
	if config["LabelDelimiter"] != ";" || config["DocumentType"] != "PLAIN_TEXT_DOCUMENT" || config["DocumentReaderConfig"].(map[string]any)["DocumentReadAction"] != "TEXTRACT_DETECT_DOCUMENT_TEXT" {
		t.Fatalf("echo %v", config)
	}
}

func TestComprehendAuthorizesTheReferencedActionsBeforeAnyLookup(t *testing.T) {
	c := newComprehendHarness(t)
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support"))
	arn := "arn:aws:comprehend:us-east-1:000000000000:document-classifier/guarded"
	tagged := comprehendClassifierInput("guarded", map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	for _, denied := range []string{"comprehend:CreateDocumentClassifier", "iam:PassRole " + comprehendRole, "comprehend:TagResource " + arn} {
		c.policy.deny = map[string]bool{denied: true}
		expect(t, c.json1("comprehend", "CreateDocumentClassifier", tagged), 403, "AccessDeniedException")
		if c.rows(comprehendClassifierKind) != 0 || c.s3.count() != 0 {
			t.Fatalf("%s: a denied create changed state", denied)
		}
	}
	// TagResource is checked only when tags are sent, exactly the documented actions otherwise.
	c.policy.calls = nil
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("guarded", nil)), 200, "")
	want := []string{"simulator-admin comprehend:CreateDocumentClassifier " + arn, "simulator-admin iam:PassRole " + comprehendRole}
	if fmt.Sprint(c.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", c.policy.calls)
	}
	c.policy.deny = map[string]bool{}
	c.policy.calls = nil
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("guarded2", map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})), 200, "")
	if len(c.policy.calls) != 3 || !strings.HasSuffix(c.policy.calls[2], "comprehend:TagResource arn:aws:comprehend:us-east-1:000000000000:document-classifier/guarded2") {
		t.Fatalf("calls %v", c.policy.calls)
	}

	// A deny on the classifier hides whether it exists.
	for _, op := range []string{"DescribeDocumentClassifier", "DeleteDocumentClassifier"} {
		for _, target := range []string{arn, arn + "-missing"} {
			c.policy.deny = map[string]bool{"comprehend:" + op + " " + target: true}
			expect(t, c.json1("comprehend", op, map[string]any{"DocumentClassifierArn": target}), 403, "AccessDeniedException")
		}
	}
	c.policy.deny = map[string]bool{}
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	for _, denied := range []string{"iam:PassRole", "comprehend:StartDocumentClassificationJob " + arn, "comprehend:StartDocumentClassificationJob", "comprehend:TagResource"} {
		c.policy.deny = map[string]bool{denied: true}
		expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})), 403, "AccessDeniedException")
		if c.rows(comprehendJobKind) != 0 {
			t.Fatalf("%s: a denied job was stored", denied)
		}
	}
	c.policy.deny = map[string]bool{}
	c.policy.calls = nil
	started := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, started, 200, "")
	jobARN := str(started.body["JobArn"])
	want = []string{"simulator-admin iam:PassRole " + comprehendRole, "simulator-admin comprehend:StartDocumentClassificationJob " + jobARN, "simulator-admin comprehend:StartDocumentClassificationJob " + arn}
	if fmt.Sprint(c.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", c.policy.calls)
	}
	c.policy.deny = map[string]bool{"comprehend:DescribeDocumentClassificationJob " + jobARN: true}
	expect(t, c.json1("comprehend", "DescribeDocumentClassificationJob", map[string]any{"JobId": started.body["JobId"]}), 403, "AccessDeniedException")
	for _, op := range []string{"ListDocumentClassifiers", "ListDocumentClassifierSummaries", "ListDocumentClassificationJobs"} {
		c.policy.deny = map[string]bool{"comprehend:" + op + " *": true}
		expect(t, c.json1("comprehend", op, map[string]any{}), 403, "AccessDeniedException")
	}
	c.policy.deny = map[string]bool{"comprehend:DeleteDocumentClassifier": true}
	expect(t, c.json1("comprehend", "DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 403, "AccessDeniedException")
	if c.rows(comprehendClassifierKind) != 2 {
		t.Fatal("a denied delete removed the classifier")
	}
}

func TestComprehendRealPolicyAllowImplicitAndExplicitDeny(t *testing.T) {
	c := newComprehendHarness(t)
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support"))
	use := func(document string) {
		parsed, err := core.ParsePolicy([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		c.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
			return core.Evaluate(parsed, action, resource), nil
		}
	}
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"comprehend:CreateDocumentClassifier","Resource":"*"}]}`)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("p", nil)), 403, "AccessDeniedException")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["comprehend:CreateDocumentClassifier","iam:PassRole"],"Resource":"*"},{"Effect":"Deny","Action":"iam:PassRole","Resource":"` + comprehendRole + `"}]}`)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("p", nil)), 403, "AccessDeniedException")
	if c.rows(comprehendClassifierKind) != 0 {
		t.Fatal("denied create stored a classifier")
	}
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["comprehend:CreateDocumentClassifier","iam:PassRole"],"Resource":"*"}]}`)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("p", nil)), 200, "")
}

func TestComprehendNamesVersionsLimitsAndSummaries(t *testing.T) {
	c := newComprehendHarness(t)
	c.trained("tickets")
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tickets", nil)), 400, "ResourceInUseException")
	v1 := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tickets", map[string]any{"VersionName": "v1"}))
	expect(t, v1, 200, "")
	if v1.body["DocumentClassifierArn"] != "arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets/version/v1" {
		t.Fatalf("version arn %v", v1.body)
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tickets", map[string]any{"VersionName": "v1"})), 400, "ResourceInUseException")
	c.now = c.now.Add(time.Minute)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("Tickets", nil)), 200, "")
	c.s3.deny["train-data"] = true
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tickets", map[string]any{"VersionName": "v2"})), 200, "")
	r := c.json1("comprehend", "ListDocumentClassifierSummaries", map[string]any{})
	expect(t, r, 200, "")
	list := r.body["DocumentClassifierSummariesList"].([]any)
	if len(list) != 2 {
		t.Fatalf("summaries %v", list)
	}
	first := list[0].(map[string]any)
	if first["DocumentClassifierName"] != "tickets" || first["NumberOfVersions"] != json.Number("3") || first["LatestVersionName"] != "v2" || first["LatestVersionStatus"] != "IN_ERROR" {
		t.Fatalf("summary %v", first)
	}
	if _, ok := first["LatestVersionCreatedAt"].(json.Number); !ok {
		t.Fatalf("created at %#v", first["LatestVersionCreatedAt"])
	}
	page := c.json1("comprehend", "ListDocumentClassifierSummaries", map[string]any{"MaxResults": 1})
	expect(t, page, 200, "")
	next := c.json1("comprehend", "ListDocumentClassifierSummaries", map[string]any{"MaxResults": 1, "NextToken": page.body["NextToken"]})
	expect(t, next, 200, "")
	if rows := next.body["DocumentClassifierSummariesList"].([]any); len(rows) != 1 || rows[0].(map[string]any)["DocumentClassifierName"] != "Tickets" || next.body["NextToken"] != nil {
		t.Fatalf("second summary page %v", next.body)
	}

	// The per-Region classifier limit counts inside the transaction.
	c.s3.deny = map[string]bool{}
	for i := c.rows(comprehendClassifierKind); i < comprehendMaxClassifiers; i++ {
		inject(t, c.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('comprehend','us-east-1','documentClassifier','','x%d','x%d','arn:aws:comprehend:us-east-1:000000000000:document-classifier/x%d','{}','{}',%d,1)`, i, i, i, 1000+i))
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("over", nil)), 400, "ResourceLimitExceededException")
	if _, err := c.db.Exec("UPDATE aws_catalog_resources SET region='ap-northeast-1' WHERE name='x99'"); err != nil {
		t.Fatal(err)
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("over", nil)), 200, "")
}

func TestComprehendListsFilterPageAndOrderByOneFilter(t *testing.T) {
	c := newComprehendHarness(t)
	var arns []string
	for i := 0; i < 3; i++ {
		c.now = c.now.Add(time.Minute)
		arns = append(arns, c.trained(fmt.Sprintf("c%d", i)))
	}
	c.s3.deny["train-data"] = true
	c.now = c.now.Add(time.Minute)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("broken", nil)), 200, "")
	names := func(r reply) []string {
		var out []string
		for _, item := range r.body["DocumentClassifierPropertiesList"].([]any) {
			out = append(out, strings.TrimPrefix(str(item.(map[string]any)["DocumentClassifierArn"]), "arn:aws:comprehend:us-east-1:000000000000:document-classifier/"))
		}
		return out
	}
	all := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{})
	expect(t, all, 200, "")
	if fmt.Sprint(names(all)) != "[c0 c1 c2 broken]" {
		t.Fatalf("all %v", names(all))
	}
	first := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 2, "Filter": map[string]any{"Status": "TRAINED"}})
	expect(t, first, 200, "")
	second := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 2, "NextToken": first.body["NextToken"], "Filter": map[string]any{"Status": "TRAINED"}})
	expect(t, second, 200, "")
	if fmt.Sprint(names(first), names(second)) != "[c0 c1] [c2]" || second.body["NextToken"] != nil {
		t.Fatalf("pages %v %v", names(first), names(second))
	}
	// A token is bound to its filter.
	expect(t, c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 2, "NextToken": first.body["NextToken"]}), 400, "InvalidRequestException")
	expect(t, c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"NextToken": first.body["NextToken"]}), 400, "InvalidRequestException")
	expect(t, c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 501}), 400, "")
	byName := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"Filter": map[string]any{"DocumentClassifierName": "c1"}})
	if fmt.Sprint(names(byName)) != "[c1]" {
		t.Fatalf("by name %v", names(byName))
	}
	inError := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"Filter": map[string]any{"Status": "IN_ERROR"}})
	if fmt.Sprint(names(inError)) != "[broken]" {
		t.Fatalf("in error %v", names(inError))
	}
	c1 := c.describe(arns[1])["SubmitTime"].(json.Number)
	after := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 1, "Filter": map[string]any{"SubmitTimeAfter": c1}})
	expect(t, after, 200, "")
	afterNext := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"MaxResults": 1, "NextToken": after.body["NextToken"], "Filter": map[string]any{"SubmitTimeAfter": c1}})
	if fmt.Sprint(names(after), names(afterNext)) != "[broken] [c2]" || afterNext.body["NextToken"] != nil {
		t.Fatalf("newest first %v %v %v", names(after), names(afterNext), afterNext.body)
	}
	before := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"Filter": map[string]any{"SubmitTimeBefore": c1}})
	if fmt.Sprint(names(before)) != "[c0]" {
		t.Fatalf("before %v", names(before))
	}
	expect(t, c.json1("comprehend", "ListDocumentClassifiers", map[string]any{"Filter": map[string]any{"Status": "TRAINED", "DocumentClassifierName": "c1"}}), 400, "InvalidFilterException")

	// Jobs: name and status filters, paging twice.
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	for i := 0; i < 3; i++ {
		c.now = c.now.Add(time.Second)
		expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arns[0], map[string]any{"JobName": fmt.Sprintf("j%d", i%2)})), 200, "")
	}
	c.s3.deny["job-in"] = true
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arns[0], map[string]any{"JobName": "failing"})), 200, "")
	jobNames := func(r reply) []string {
		var out []string
		for _, item := range r.body["DocumentClassificationJobPropertiesList"].([]any) {
			out = append(out, str(item.(map[string]any)["JobName"]))
		}
		return out
	}
	p1 := c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"MaxResults": 1})
	p2 := c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"MaxResults": 1, "NextToken": p1.body["NextToken"]})
	p3 := c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"MaxResults": 1, "NextToken": p2.body["NextToken"]})
	if fmt.Sprint(jobNames(p1), jobNames(p2), jobNames(p3)) != "[j0] [j1] [j0]" {
		t.Fatalf("job pages %v %v %v", jobNames(p1), jobNames(p2), jobNames(p3))
	}
	if fmt.Sprint(jobNames(c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"Filter": map[string]any{"JobName": "j1"}}))) != "[j1]" {
		t.Fatal("job name filter")
	}
	failed := c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{"Filter": map[string]any{"JobStatus": "FAILED"}})
	list := failed.body["DocumentClassificationJobPropertiesList"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["JobName"] != "failing" || str(list[0].(map[string]any)["Message"]) == "" {
		t.Fatalf("failed jobs %v", list)
	}
	if out := list[0].(map[string]any)["OutputDataConfig"].(map[string]any)["S3Uri"]; out != "s3://job-out/results" {
		t.Fatalf("a failed job reports its output prefix unchanged, got %v", out)
	}
}

func TestComprehendJobsExpireAfterRetentionAndRespectTheRegionCap(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	first := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, first, 200, "")
	id := str(first.body["JobId"])
	c.now = c.now.Add(comprehendJobRetention)
	c.job(id) // exactly 90 days old is still kept
	c.now = c.now.Add(time.Millisecond)
	expect(t, c.json1("comprehend", "DescribeDocumentClassificationJob", map[string]any{"JobId": id}), 400, "JobNotFoundException")
	if list := c.json1("comprehend", "ListDocumentClassificationJobs", map[string]any{}).body["DocumentClassificationJobPropertiesList"].([]any); len(list) != 0 {
		t.Fatalf("expired job listed %v", list)
	}
	if c.rows(comprehendJobKind) != 1 {
		t.Fatal("reading purged the job")
	}
	second := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, second, 200, "")
	if c.rows(comprehendJobKind) != 1 {
		t.Fatal("the next start did not purge the expired job")
	}
	// A second period expires the second job as well.
	c.now = c.now.Add(2*comprehendJobRetention + time.Hour)
	expect(t, c.json1("comprehend", "DescribeDocumentClassificationJob", map[string]any{"JobId": second.body["JobId"]}), 400, "JobNotFoundException")

	// The live cap counts visible jobs of the Region inside the transaction.
	submitted := c.now.Format(time.RFC3339Nano)
	for i := 0; i < comprehendMaxJobs; i++ {
		inject(t, c.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('comprehend','us-east-1','documentClassificationJob','','j%d','','arn:aws:comprehend:us-east-1:000000000000:document-classification-job/j%d','{"SubmitTime":"%s"}','{}',%d,1)`, i, i, submitted, 5000+i))
	}
	calls := c.s3.count()
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 400, "InvalidRequestException")
	if c.s3.count() != calls {
		t.Fatal("a refused job reached S3")
	}
	expect(t, c.jsonIn("ap-northeast-1", "comprehend", "StartDocumentClassificationJob", comprehendJobInput("arn:aws:comprehend:ap-northeast-1:000000000000:document-classifier/none", nil)), 400, "ResourceNotFoundException")
}

func TestComprehendStateSurvivesRestartAndStaysInItsRegion(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	c.open()
	if c.describe(arn)["Status"] != "TRAINED" {
		t.Fatal("restart lost the classifier")
	}
	c.s3.put("job-in/docs/one.txt", "refund my payment\n")
	started := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, started, 200, "")
	c.open()
	if c.job(str(started.body["JobId"]))["JobStatus"] != "COMPLETED" {
		t.Fatal("restart lost the job")
	}
	other := func(op string, input map[string]any) reply {
		return c.jsonIn("ap-northeast-1", "comprehend", op, input)
	}
	expect(t, other("DescribeDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 400, "ResourceNotFoundException")
	expect(t, other("DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 400, "ResourceNotFoundException")
	expect(t, other("DescribeDocumentClassificationJob", map[string]any{"JobId": started.body["JobId"]}), 400, "JobNotFoundException")
	expect(t, other("StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 400, "ResourceNotFoundException")
	expect(t, other("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 400, "ResourceNotFoundException")
	expect(t, other("ListTagsForResource", map[string]any{"ResourceArn": started.body["JobArn"]}), 400, "ResourceNotFoundException")
	for _, op := range []string{"ListDocumentClassifiers", "ListDocumentClassificationJobs", "ListDocumentClassifierSummaries"} {
		r := other(op, map[string]any{})
		expect(t, r, 200, "")
		for key, value := range r.body {
			if list, ok := value.([]any); ok && len(list) != 0 {
				t.Fatalf("%s %s leaked %v", op, key, list)
			}
		}
	}
	// Same name in another Region is a separate classifier.
	expect(t, other("CreateDocumentClassifier", comprehendClassifierInput("tickets", nil)), 200, "")
	// Tags on both resource types through the generic tag operations.
	for _, target := range []string{arn, str(started.body["JobArn"])} {
		expect(t, c.json1("comprehend", "TagResource", map[string]any{"ResourceArn": target, "Tags": []any{map[string]any{"Key": "env", "Value": "test"}}}), 200, "")
		tags := c.json1("comprehend", "ListTagsForResource", map[string]any{"ResourceArn": target}).body["Tags"].([]any)
		if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "env" {
			t.Fatalf("tags %v", tags)
		}
	}
}

func TestComprehendClientTokenReplaysWithoutTrainingAgain(t *testing.T) {
	c := newComprehendHarness(t)
	c.s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support"))
	input := comprehendClassifierInput("tickets", map[string]any{"ClientRequestToken": "token-1"})
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", input), 200, "")
	calls := c.s3.count()
	again := c.json1("comprehend", "CreateDocumentClassifier", input)
	expect(t, again, 200, "")
	if again.body["DocumentClassifierArn"] != "arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets" || c.s3.count() != calls {
		t.Fatalf("replay %v %d", again.body, c.s3.count()-calls)
	}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("other", map[string]any{"ClientRequestToken": "token-1"})), 400, "InvalidRequestException")
	arn := str(again.body["DocumentClassifierArn"])
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	job := comprehendJobInput(arn, map[string]any{"ClientRequestToken": "job-token"})
	first := c.json1("comprehend", "StartDocumentClassificationJob", job)
	expect(t, first, 200, "")
	replay := c.json1("comprehend", "StartDocumentClassificationJob", job)
	expect(t, replay, 200, "")
	if replay.body["JobId"] != first.body["JobId"] || c.rows(comprehendJobKind) != 1 {
		t.Fatalf("job replay %v %v", first.body, replay.body)
	}
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"ClientRequestToken": "job-token", "JobName": "x"})), 400, "InvalidRequestException")
	// After the classifier is deleted, its token cannot replay a missing resource.
	expect(t, c.json1("comprehend", "DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 200, "")
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", input), 400, "InvalidRequestException")
	// A token older than a day is forgotten.
	c.now = c.now.Add(25 * time.Hour)
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", input), 200, "")
}

func TestComprehendDeleteRemovesTheModelAndUnboundOperationsAre501(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	expect(t, c.json1("comprehend", "DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 200, "")
	var models int
	if err := c.db.QueryRow("SELECT count(*) FROM comprehend_classifier_models").Scan(&models); err != nil || models != 0 {
		t.Fatalf("models %d %v", models, err)
	}
	expect(t, c.json1("comprehend", "DescribeDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 400, "ResourceNotFoundException")
	expect(t, c.json1("comprehend", "DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": arn}), 400, "ResourceNotFoundException")
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 400, "ResourceNotFoundException")
	for op, input := range map[string]map[string]any{
		"StopTrainingDocumentClassifier": {"DocumentClassifierArn": arn},
		"ClassifyDocument":               {"Text": "x", "EndpointArn": "arn:aws:comprehend:us-east-1:000000000000:document-classifier-endpoint/e"},
		"DetectSentiment":                {"Text": "x", "LanguageCode": "en"},
		"StartSentimentDetectionJob":     {"InputDataConfig": map[string]any{"S3Uri": "s3://a/b"}, "OutputDataConfig": map[string]any{"S3Uri": "s3://a/c"}, "DataAccessRoleArn": comprehendRole, "LanguageCode": "en"},
	} {
		expect(t, c.json1("comprehend", op, input), 501, "UnknownOperationException")
	}
}

func TestComprehendFlywheelRowsOfThePreviousReleaseStillLoad(t *testing.T) {
	c := newComprehendHarness(t)
	flywheel := "arn:aws:comprehend:us-east-1:000000000000:flywheel/old"
	// Exactly the members the generic flywheel create of the previous release stored.
	inject(t, c.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('comprehend','us-east-1','flywheel','','old','old','`+flywheel+`','{"FlywheelArn":"`+flywheel+`","FlywheelName":"old","DataAccessRoleArn":"`+comprehendRole+`","DataLakeS3Uri":"s3://lake/old","ModelType":"DOCUMENT_CLASSIFIER","TaskConfig":{"LanguageCode":"en","DocumentClassificationConfig":{"Mode":"MULTI_CLASS","Labels":["a","b"]}},"Status":"ACTIVE","CreationTime":"2026-11-01T00:00:00Z","LastModifiedTime":"2026-11-01T00:00:00Z"}','{"team":"a"}',7,1)`)
	c.open()
	r := c.json1("comprehend", "DescribeFlywheel", map[string]any{"FlywheelArn": flywheel})
	expect(t, r, 200, "")
	if r.body["FlywheelProperties"].(map[string]any)["Status"] != "ACTIVE" {
		t.Fatalf("flywheel %v", r.body)
	}
	if list := c.json1("comprehend", "ListDocumentClassifiers", map[string]any{}).body["DocumentClassifierPropertiesList"].([]any); len(list) != 0 {
		t.Fatalf("a flywheel was listed as a classifier: %v", list)
	}
	expect(t, c.json1("comprehend", "DeleteFlywheel", map[string]any{"FlywheelArn": flywheel}), 200, "")
}

func TestComprehendOutputWriteFailureFailsTheJobAndStorageErrorsStoreNothing(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	c.s3.deny["job-out"] = true
	r := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, r, 200, "")
	if r.body["JobStatus"] != "FAILED" {
		t.Fatalf("job %v", r.body)
	}
	job := c.job(str(r.body["JobId"]))
	if job["Message"] != "Access denied to job-out" {
		t.Fatalf("job %v", job)
	}
	for path := range c.s3.objects {
		if strings.HasPrefix(path, "job-out/") {
			t.Fatalf("a failed job wrote %s", path)
		}
	}
	c.s3.deny = map[string]bool{}
	c.s3.put("job-in/bad/x.txt", "\xff")
	bad := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"InputDataConfig": map[string]any{"S3Uri": "s3://job-in/bad/"}}))
	if bad.body["JobStatus"] != "FAILED" {
		t.Fatalf("invalid UTF-8 job %v", bad.body)
	}
	var many strings.Builder
	for i := 0; i <= comprehendMaxJobDocs; i++ {
		many.WriteString("x\n")
	}
	c.s3.put("job-in/many/x.txt", many.String())
	tooMany := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"InputDataConfig": map[string]any{"S3Uri": "s3://job-in/many/", "InputFormat": "ONE_DOC_PER_LINE"}}))
	if tooMany.body["JobStatus"] != "FAILED" || !strings.Contains(str(c.job(str(tooMany.body["JobId"]))["Message"]), "10000") {
		t.Fatalf("document cap %v", tooMany.body)
	}
	jobs, classifiers := c.rows(comprehendJobKind), c.rows(comprehendClassifierKind)
	c.s3.fail = errors.New("disk failure")
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 500, "")
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("other", nil)), 500, "")
	if c.rows(comprehendJobKind) != jobs || c.rows(comprehendClassifierKind) != classifiers {
		t.Fatal("an internal storage error stored a row")
	}
	// Without a bound S3 store the operations are refused before anything is stored.
	c.engine.cfg.ComprehendS3 = nil
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("unbound", nil)), 400, "InvalidRequestException")
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 400, "InvalidRequestException")
	// A damaged model row is an internal error, not a silent result.
	c.engine.cfg.ComprehendS3 = c.s3.hook
	c.s3.fail = nil
	inject(t, c.db, "UPDATE comprehend_classifier_models SET model='{\"labels\":[\"a\"]}'")
	expect(t, c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil)), 500, "")
	if c.rows(comprehendJobKind) != jobs {
		t.Fatal("a job with a damaged model was stored")
	}
}

func TestComprehendConcurrentCreatesAndJobsNeverAnswer500(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("base")
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	var wg sync.WaitGroup
	statuses := make([]int, 24)
	codes := make([]string, 24)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			if i%2 == 0 {
				r = c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("same", nil))
			} else {
				r = c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
			}
			statuses[i], codes[i] = r.status, r.code()
		}(i)
	}
	wg.Wait()
	created := 0
	for i, status := range statuses {
		switch {
		case status == 200 && i%2 == 0:
			created++
		case status == 200:
		case status == 400 && codes[i] == "ResourceInUseException" && i%2 == 0:
		default:
			t.Fatalf("request %d answered %d %s", i, status, codes[i])
		}
	}
	if created != 1 || c.rows(comprehendJobKind) != 12 {
		t.Fatalf("created %d classifiers and %d jobs", created, c.rows(comprehendJobKind))
	}
}

func TestComprehendFailedOutputWriteIsRolledBackToTheSavepoint(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	if _, err := c.db.Exec("CREATE TABLE comprehend_probe(key TEXT)"); err != nil {
		t.Fatal(err)
	}
	c.s3.put("job-in/docs/one.txt", "invoice\n")
	r := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, map[string]any{"OutputDataConfig": map[string]any{"S3Uri": "s3://probe-out/x/"}}))
	expect(t, r, 200, "")
	if r.body["JobStatus"] != "FAILED" {
		t.Fatalf("job %v", r.body)
	}
	var written int
	if err := c.db.QueryRow("SELECT count(*) FROM comprehend_probe").Scan(&written); err != nil || written != 0 {
		t.Fatalf("the refused write left %d rows behind: %v", written, err)
	}
	if c.job(str(r.body["JobId"]))["Message"] != "probe refusal after a partial write" {
		t.Fatal("the failure was not recorded")
	}
}

func TestComprehendRefusesInvalidJobLocationsAndRole(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	calls := c.s3.count()
	for name, extra := range map[string]map[string]any{
		"input uri":   {"InputDataConfig": map[string]any{"S3Uri": "s3://Job_In/docs/"}},
		"input key":   {"InputDataConfig": map[string]any{"S3Uri": "s3://job-in/a\x01b"}},
		"output uri":  {"OutputDataConfig": map[string]any{"S3Uri": "s3://x/"}},
		"output key":  {"OutputDataConfig": map[string]any{"S3Uri": "s3://job-out/a\x00b"}},
		"role":        {"DataAccessRoleArn": "arn:aws:iam::000000000000:role/a\x01b"},
		"reserved":    {"Tags": []any{map[string]any{"Key": "aws:team", "Value": "a"}}},
		"reserved uc": {"Tags": []any{map[string]any{"Key": "AWS:team", "Value": "a"}}},
	} {
		if r := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, extra)); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if c.rows(comprehendJobKind) != 0 || c.s3.count() != calls {
		t.Fatal("a refused job was stored or reached S3")
	}
}

func TestComprehendReservesTheAwsTagPrefixButKeepsStoredKeysRemovable(t *testing.T) {
	c := newComprehendHarness(t)
	arn := c.trained("tickets")
	reserved := []any{map[string]any{"Key": "aws:team", "Value": "a"}}
	expect(t, c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("tagged", map[string]any{"Tags": reserved})), 400, "InvalidRequestException")
	expect(t, c.json1("comprehend", "TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "Aws:x", "Value": "v"}}}), 400, "InvalidRequestException")
	expect(t, c.json1("comprehend", "CreateFlywheel", map[string]any{"FlywheelName": "f", "DataAccessRoleArn": comprehendRole, "DataLakeS3Uri": "s3://lake/f",
		"ModelType": "DOCUMENT_CLASSIFIER", "TaskConfig": map[string]any{"LanguageCode": "en", "DocumentClassificationConfig": map[string]any{"Mode": "MULTI_CLASS", "Labels": []any{"a", "b"}}}, "Tags": reserved}), 400, "InvalidRequestException")
	if c.rows(comprehendClassifierKind) != 1 || c.rows("flywheel") != 0 {
		t.Fatal("a refused create stored a resource")
	}
	// A key stored by an earlier release that accepted it can still be removed.
	inject(t, c.db, `UPDATE aws_catalog_resources SET tags='{"aws:legacy":"v","keep":"k"}' WHERE arn='`+arn+`'`)
	expect(t, c.json1("comprehend", "UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"aws:legacy"}}), 200, "")
	tags := c.json1("comprehend", "ListTagsForResource", map[string]any{"ResourceArn": arn}).body["Tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "keep" {
		t.Fatalf("tags %v", tags)
	}
}

// The worst accepted training input: the documented 1000 labels with 50
// one-token documents each, every token distinct, inside the 1 MiB limit.
// The stored model holds one pair per distinct label and token, so it stays
// near the input size instead of vocabulary x labels.
func TestComprehendWorstAcceptedTrainingKeepsTheModelSparse(t *testing.T) {
	c := newComprehendHarness(t)
	var b strings.Builder
	for i := 0; i < comprehendMaxClasses*comprehendMinPerClass; i++ {
		fmt.Fprintf(&b, "l%d,t%d\n", i%comprehendMaxClasses, i)
	}
	if b.Len() > comprehendMaxInputBytes {
		t.Fatalf("the input is %d bytes", b.Len())
	}
	c.s3.put("train-data/set/a.csv", b.String())
	started := time.Now()
	r := c.json1("comprehend", "CreateDocumentClassifier", comprehendClassifierInput("wide", nil))
	expect(t, r, 200, "")
	arn := str(r.body["DocumentClassifierArn"])
	if props := c.describe(arn); props["Status"] != "TRAINED" || props["ClassifierMetadata"].(map[string]any)["NumberOfLabels"] != json.Number("1000") {
		t.Fatalf("classifier %v", props)
	}
	var size int
	if err := c.db.QueryRow("SELECT length(model) FROM comprehend_classifier_models").Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size > 2*b.Len() {
		t.Fatalf("the model takes %d bytes for %d bytes of training data", size, b.Len())
	}
	var lines strings.Builder
	for i := 0; i < comprehendMaxJobDocs; i++ {
		fmt.Fprintf(&lines, "t%d t%d\n", i, i+7)
	}
	c.s3.put("job-in/docs/one.txt", lines.String())
	job := c.json1("comprehend", "StartDocumentClassificationJob", comprehendJobInput(arn, nil))
	expect(t, job, 200, "")
	if job.body["JobStatus"] != "COMPLETED" {
		t.Fatalf("job %v", job.body)
	}
	t.Logf("training %d bytes and classifying %d documents took %s; model %d bytes", b.Len(), comprehendMaxJobDocs, time.Since(started), size)
}

// comprehendFaultEngine binds Comprehend with an in-memory S3 on a fault
// database; prepare runs fault-free before the counted operation.
func comprehendFaultEngine(t *testing.T, db *sql.DB, prepare func(call func(op string, input any) (int, string))) func(op string, input any) (int, string) {
	t.Helper()
	s3 := newComprehendS3()
	s3.put("train-data/set/a.csv", comprehendTraining(50, "billing", "support"))
	s3.put("job-in/docs/one.txt", "invoice\nlogin crash\n")
	now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }, ComprehendS3: s3.hook}, []*Service{comprehend})
	if err != nil {
		t.Fatal(err)
	}
	call := func(op string, input any) (int, string) {
		data, _ := json.Marshal(input)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("X-Amz-Target", "Comprehend_20171127."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "comprehend", "us-east-1")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, req)
		return recorder.Code, recorder.Body.String()
	}
	if prepare != nil {
		prepare(call)
	}
	// The classifier and the first job are 100 days old when the counted operation runs.
	now = now.Add(100 * 24 * time.Hour)
	return call
}

func comprehendFaultOp(call func(string, any) (int, string), op string, input any) func(context.Context) error {
	return func(context.Context) error {
		if status, body := call(op, input); status != 200 {
			return fmt.Errorf("%s: %d %s", op, status, body)
		}
		return nil
	}
}

func TestComprehendWritesAreAtomicUnderStorageFaults(t *testing.T) {
	const classifier = "arn:aws:comprehend:us-east-1:000000000000:document-classifier/base"
	prepare := func(call func(string, any) (int, string)) {
		for op, input := range map[string]any{"CreateDocumentClassifier": comprehendClassifierInput("base", nil)} {
			if status, body := call(op, input); status != 200 {
				t.Fatalf("prepare %s: %s", op, body)
			}
		}
		if status, body := call("StartDocumentClassificationJob", comprehendJobInput(classifier, nil)); status != 200 {
			t.Fatalf("prepare job: %s", body)
		}
	}
	tagged := []any{map[string]any{"Key": "team", "Value": "a"}}
	for name, op := range map[string]struct {
		op    string
		input any
	}{
		"create": {"CreateDocumentClassifier", comprehendClassifierInput("atomic", map[string]any{"ClientRequestToken": "t-1", "Tags": tagged})},
		"start":  {"StartDocumentClassificationJob", comprehendJobInput(classifier, map[string]any{"ClientRequestToken": "j-1", "Tags": tagged, "JobName": "n"})},
		"delete": {"DeleteDocumentClassifier", map[string]any{"DocumentClassifierArn": classifier}},
	} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			return comprehendFaultOp(comprehendFaultEngine(t, db, prepare), op.op, op.input)
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(name+" retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
	for name, op := range map[string]struct {
		op    string
		input any
	}{
		"describe classifier": {"DescribeDocumentClassifier", map[string]any{"DocumentClassifierArn": classifier}},
		"list classifiers":    {"ListDocumentClassifiers", map[string]any{"Filter": map[string]any{"SubmitTimeAfter": 0}}},
		"summaries":           {"ListDocumentClassifierSummaries", map[string]any{}},
		"list jobs":           {"ListDocumentClassificationJobs", map[string]any{}},
	} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			return comprehendFaultOp(comprehendFaultEngine(t, db, prepare), op.op, op.input)
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultReported, setup) })
	}
}
