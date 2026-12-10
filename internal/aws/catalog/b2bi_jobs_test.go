package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The AWS inbound tutorial documents this input and its output
// (docs.aws.amazon.com/b2bi/latest/userguide/inbound-tutorial-step3-transformer.html).
const b2biSampleInput = "ISA*00*          *00*          *ZZ*SENDER         *ZZ*RECEIVER       *230101*1200*U*00401*000000001*0*P*>~\n" +
	"GS*PO*SENDER*RECEIVER*20230101*1200*1*X*004010~\nST*850*0001~\nBEG*00*SA*PO123456**20230101~\nN1*ST*ACME CORPORATION~\n" +
	"N3*123 MAIN STREET~\nN4*ANYTOWN*NY*12345*US~\nPO1*1*10*EA*25.00**BP*WIDGET001*VN*WIDGET-A~\nPID*F****PREMIUM WIDGET~\n" +
	"SE*8*0001~\nGE*1*1~\nIEA*1*000000001~\n"

const b2biSampleOutput = `{
  "purchaseOrder": {
    "poNumber": "PO123456",
    "orderDate": "2023-01-01",
    "shipTo": {
      "name": "ACME CORPORATION",
      "address": "123 MAIN STREET",
      "city": "ANYTOWN",
      "state": "NY",
      "postalCode": "12345",
      "country": "US"
    },
    "lineItems": [
      {
        "lineNumber": "1",
        "quantity": "10",
        "unitOfMeasure": "EA",
        "unitPrice": "25.00",
        "productId": "WIDGET001",
        "description": "PREMIUM WIDGET"
      }
    ]
  }
}
`

type b2biLab struct {
	*harness
	transformer string
}

func newB2BILab(t *testing.T) *b2biLab {
	t.Helper()
	h := businessHarness(t, b2bi)
	bucketHome := func(ctx context.Context, tx *sql.Tx, region, bucket string) error {
		var home string
		if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home); err != nil || home != region {
			return &ObjectRefusal{Message: "The output bucket must exist in this Region."}
		}
		return nil
	}
	h.engine.cfg.B2BI = B2BIObjects{Read: core.ReadObjectSnapshot, Bucket: bucketHome, Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
		var home string
		if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&home); err != nil || home != region {
			return &ObjectRefusal{Message: "The output bucket must exist in this Region."}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?)
			ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data`, bucket, key, "application/json", "e", "2026-11-06T12:00:00Z", data)
		return err
	}}
	for _, b := range [][2]string{{"inbox", "us-east-1"}, {"outbox", "us-east-1"}, {"remote", "ap-northeast-1"}} {
		if _, err := h.db.Exec("INSERT INTO buckets(name,region,created) VALUES(?,?,?)", b[0], b[1], "2026-11-06T12:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	lab := &b2biLab{harness: h}
	lab.transformer = lab.newTransformer("us-east-1", "X12_850", "VERSION_4010", "JSON")
	return lab
}

func (l *b2biLab) in(region, op string, input any) reply {
	l.t.Helper()
	b := l.binding("b2bi")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return l.do(req)
}

func (l *b2biLab) newTransformer(region, set, version, format string) string {
	r := l.in(region, "CreateTransformer", map[string]any{"name": "po", "fileFormat": format,
		"ediType": map[string]any{"x12Details": map[string]any{"transactionSet": set, "version": version}},
		"mapping": map[string]any{"templateLanguage": "JSONATA", "template": "{}"}})
	expect(l.t, r, 200, "")
	return str(r.body["transformerId"])
}

func (l *b2biLab) object(bucket, key, text string) {
	l.t.Helper()
	if _, err := l.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?)
		ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data`, bucket, key, "text/plain", "e", "2026-11-06T12:00:00Z", []byte(text)); err != nil {
		l.t.Fatal(err)
	}
}

func (l *b2biLab) start(key, prefix string) reply {
	return l.in("us-east-1", "StartTransformerJob", map[string]any{"transformerId": l.transformer,
		"inputFile": map[string]any{"bucketName": "inbox", "key": key}, "outputLocation": map[string]any{"bucketName": "outbox", "key": prefix}})
}

func (l *b2biLab) get(region, transformer, job string) reply {
	return l.in(region, "GetTransformerJob", map[string]any{"transformerId": transformer, "transformerJobId": job})
}

func (l *b2biLab) count(table string) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func (l *b2biLab) outputText(key string) string {
	var data []byte
	if err := l.db.QueryRow("SELECT data FROM objects WHERE bucket='outbox' AND key=?", key).Scan(&data); err != nil {
		l.t.Fatalf("output %s: %v", key, err)
	}
	return string(data)
}

func TestB2BITransformsTheDocumentedPurchaseOrder(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/sample-850.edi", b2biSampleInput)
	started := l.start("in/sample-850.edi", "out/")
	expect(t, started, 200, "")
	job := str(started.body["transformerJobId"])
	if len(job) != 25 || !strings.HasPrefix(job, "tj-") {
		t.Fatalf("job id %q", job)
	}
	got := l.get("us-east-1", l.transformer, job)
	expect(t, got, 200, "")
	key := "out/sample-850.edi.2026-11-06T12:00:00.000Z.json"
	files := got.body["outputFiles"].([]any)
	if got.body["status"] != "succeeded" || len(files) != 1 || files[0].(map[string]any)["bucketName"] != "outbox" || files[0].(map[string]any)["key"] != key {
		t.Fatalf("job %v", got.body)
	}
	if !strings.Contains(str(got.body["message"]), "not evaluated") {
		t.Fatalf("the message must state that the template is not evaluated: %v", got.body["message"])
	}
	if text := l.outputText(key); text != b2biSampleOutput {
		t.Fatalf("output differs from the documented sample:\n%s", text)
	}
}

func TestB2BIMapsEveryOrdersOwnData(t *testing.T) {
	l := newB2BILab(t)
	// Three orders that differ in every mapped field, including a second line
	// without a description and a missing ship-to.
	orders := []struct{ po, date, qty1, sku string }{{"A1", "20240229", "3", "SKU-A"}, {"B22", "20251231", "7000", "SKU-B"}, {"C333", "20260101", "1", "SKU-C"}}
	for i, o := range orders {
		edi := strings.NewReplacer("PO123456", o.po, "20230101~\nN1", o.date+"~\nN1", "*10*EA", "*"+o.qty1+"*EA", "WIDGET001", o.sku).Replace(b2biSampleInput)
		if i == 2 { // no ship-to loop, two lines
			edi = strings.NewReplacer("N1*ST*ACME CORPORATION~\nN3*123 MAIN STREET~\nN4*ANYTOWN*NY*12345*US~\n", "", "SE*8*", "SE*5*").Replace(edi)
			edi = strings.Replace(edi, "PID*F****PREMIUM WIDGET~\n", "PO1*2*5*CA*1.50**BP*SKU-D~\n", 1)
			edi = strings.Replace(edi, "SE*6*", "SE*6*", 1)
		}
		l.object("inbox", fmt.Sprintf("in/%d.edi", i), edi)
		r := l.start(fmt.Sprintf("in/%d.edi", i), "")
		expect(t, r, 200, "")
		job := l.get("us-east-1", l.transformer, str(r.body["transformerJobId"]))
		if job.body["status"] != "succeeded" {
			t.Fatalf("order %d: %v", i, job.body)
		}
		key := job.body["outputFiles"].([]any)[0].(map[string]any)["key"].(string)
		var doc struct {
			PurchaseOrder struct {
				PONumber, OrderDate string
				ShipTo              *struct{ Name string }
				LineItems           []map[string]string
			}
		}
		if err := json.Unmarshal([]byte(l.outputText(key)), &doc); err != nil {
			t.Fatal(err)
		}
		po := doc.PurchaseOrder
		wantDate := o.date[:4] + "-" + o.date[4:6] + "-" + o.date[6:]
		if po.PONumber != o.po || po.OrderDate != wantDate || po.LineItems[0]["quantity"] != o.qty1 || po.LineItems[0]["productId"] != o.sku {
			t.Errorf("order %d mapped wrongly: %+v", i, po)
		}
		if i == 2 && (po.ShipTo != nil || len(po.LineItems) != 2 || po.LineItems[1]["unitOfMeasure"] != "CA" || po.LineItems[1]["description"] != "") {
			t.Errorf("order 2: %+v", po)
		}
	}
}

func TestB2BIInvalidEDICreatesAFailedJobWithoutOutput(t *testing.T) {
	l := newB2BILab(t)
	cases := map[string]string{
		"wrong SE count":   strings.Replace(b2biSampleInput, "SE*8*", "SE*9*", 1),
		"wrong version":    strings.Replace(b2biSampleInput, "004010~", "005010~", 1),
		"not an 850":       strings.Replace(b2biSampleInput, "ST*850", "ST*810", 1),
		"no line item":     strings.Replace(strings.Replace(b2biSampleInput, "PO1*1*10*EA*25.00**BP*WIDGET001*VN*WIDGET-A~\nPID*F****PREMIUM WIDGET~\n", "", 1), "SE*8*", "SE*6*", 1),
		"bad date":         strings.Replace(b2biSampleInput, "**20230101~", "**2023-01-01~", 1),
		"two groups":       strings.Replace(b2biSampleInput, "IEA*1*", "IEA*2*", 1),
		"not EDI":          "hello",
		"mismatched GE":    strings.Replace(b2biSampleInput, "GE*1*1~", "GE*1*9~", 1),
		"bad control":      strings.Replace(b2biSampleInput, "SE*8*0001", "SE*8*0002", 1),
		"too many lines":   strings.Replace(b2biSampleInput, "PO1*", strings.Repeat("PO1*1*1*EA~\n", 200)+"PO1*", 1),
		"missing quantity": strings.Replace(b2biSampleInput, "PO1*1*10*", "PO1*1**", 1),
	}
	for name, edi := range cases {
		l.object("inbox", "in/bad.edi", edi)
		r := l.start("in/bad.edi", "out/")
		expect(t, r, 200, "")
		job := l.get("us-east-1", l.transformer, str(r.body["transformerJobId"]))
		if job.body["status"] != "failed" || str(job.body["message"]) == "" || job.body["outputFiles"] != nil {
			t.Errorf("%s: %v", name, job.body)
		}
	}
	if n := l.count("objects WHERE bucket='outbox'"); n != 0 {
		t.Fatalf("%d output objects were written for failed jobs", n)
	}
	// An oversized file fails instead of being read in full.
	l.object("inbox", "in/big.edi", b2biSampleInput+strings.Repeat(" ", b2biMaxInput))
	r := l.start("in/big.edi", "")
	expect(t, r, 400, "ValidationException")
}

func TestB2BIRefusalsChangeNothing(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/a.edi", b2biSampleInput)
	other := l.newTransformer("us-east-1", "X12_810", "VERSION_4010", "JSON")
	xml := l.newTransformer("us-east-1", "X12_850", "VERSION_4010", "XML")
	old := l.newTransformer("us-east-1", "X12_850", "VERSION_5010", "JSON")
	bare := l.in("us-east-1", "CreateTransformer", map[string]any{"name": "bare"})
	expect(t, bare, 200, "")
	start := func(transformer, inBucket, inKey, outBucket, outKey string) reply {
		return l.in("us-east-1", "StartTransformerJob", map[string]any{"transformerId": transformer,
			"inputFile": map[string]any{"bucketName": inBucket, "key": inKey}, "outputLocation": map[string]any{"bucketName": outBucket, "key": outKey}})
	}
	for name, r := range map[string]reply{
		"810 transformer":        start(other, "inbox", "in/a.edi", "outbox", "o/"),
		"XML transformer":        start(xml, "inbox", "in/a.edi", "outbox", "o/"),
		"version 5010":           start(old, "inbox", "in/a.edi", "outbox", "o/"),
		"transformer w/o type":   start(str(bare.body["transformerId"]), "inbox", "in/a.edi", "outbox", "o/"),
		"missing input":          start(l.transformer, "inbox", "in/none.edi", "outbox", "o/"),
		"input in other Region":  start(l.transformer, "remote", "in/a.edi", "outbox", "o/"),
		"missing output bucket":  start(l.transformer, "inbox", "in/a.edi", "nobucket", "o/"),
		"output in other Region": start(l.transformer, "inbox", "in/a.edi", "remote", "o/"),
		"output without slash":   start(l.transformer, "inbox", "in/a.edi", "outbox", "o/file.json"),
		"directory input":        start(l.transformer, "inbox", "in/", "outbox", "o/"),
		"long output key":        start(l.transformer, "inbox", "in/a.edi", "outbox", strings.Repeat("k", 1010)+"/"),
	} {
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	if r := start("tr-missing", "inbox", "in/a.edi", "outbox", "o/"); r.status != 400 || r.code() != "ResourceNotFoundException" {
		t.Errorf("missing transformer: %d %s", r.status, r.raw)
	}
	if r := l.in("us-east-1", "StartTransformerJob", map[string]any{"transformerId": l.transformer}); r.status != 400 {
		t.Errorf("missing members: %d", r.status)
	}
	if l.count("aws_b2bi_jobs") != 0 || l.count("objects WHERE bucket='outbox'") != 0 {
		t.Fatal("a refused call stored a job or an object")
	}
	// A failing output write rolls the job back.
	l.engine.cfg.B2BI.Write = func(context.Context, *sql.Tx, string, string, string, []byte) error { return fmt.Errorf("disk full") }
	if r := l.start("in/a.edi", ""); r.status != 500 {
		t.Fatalf("write failure: %d", r.status)
	}
	if l.count("aws_b2bi_jobs") != 0 {
		t.Fatal("a failed output write left a job row")
	}
	l.engine.cfg.B2BI = B2BIObjects{}
	if r := l.start("in/a.edi", ""); r.status != 400 {
		t.Fatalf("no S3 source: %d", r.status)
	}
}

func TestB2BIAuthorizationPrecedesDisclosureAndEffects(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/a.edi", b2biSampleInput)
	arn := "arn:aws:b2bi:us-east-1:000000000000:transformers/" + l.transformer
	for _, deny := range []string{"b2bi:StartTransformerJob", "s3:GetObject", "s3:PutObject", "b2bi:StartTransformerJob " + arn} {
		l.policy.deny = map[string]bool{deny: true}
		if r := l.start("in/a.edi", "o/"); r.status != 403 {
			t.Errorf("deny %s: %d %s", deny, r.status, r.raw)
		}
		if l.count("aws_b2bi_jobs") != 0 || l.count("objects WHERE bucket='outbox'") != 0 {
			t.Fatalf("deny %s: a refused call changed state", deny)
		}
	}
	// Denial does not reveal whether the transformer exists.
	l.policy.deny = map[string]bool{"b2bi:StartTransformerJob": true, "b2bi:GetTransformerJob": true}
	r := l.in("us-east-1", "StartTransformerJob", map[string]any{"transformerId": "tr-missing",
		"inputFile": map[string]any{"bucketName": "nobucket", "key": "k"}, "outputLocation": map[string]any{"bucketName": "xyz", "key": ""}})
	if r.status != 403 {
		t.Errorf("unauthorized start of a missing transformer: %d", r.status)
	}
	if r := l.get("us-east-1", "tr-missing", strings.Repeat("a", 25)); r.status != 403 {
		t.Errorf("unauthorized get of a missing job: %d", r.status)
	}
	l.policy.deny = map[string]bool{}
	start := l.start("in/a.edi", "o/")
	expect(t, start, 200, "")
	l.policy.deny = map[string]bool{"b2bi:GetTransformerJob " + arn: true}
	if r := l.get("us-east-1", l.transformer, str(start.body["transformerJobId"])); r.status != 403 {
		t.Errorf("explicit deny on get: %d", r.status)
	}
	// The engine consulted exactly the documented b2bi action on the transformer.
	l.policy.deny = map[string]bool{}
	l.policy.calls = nil
	l.get("us-east-1", l.transformer, str(start.body["transformerJobId"]))
	if len(l.policy.calls) != 1 || !strings.HasSuffix(l.policy.calls[0], "b2bi:GetTransformerJob "+arn) {
		t.Errorf("calls %v", l.policy.calls)
	}
}

func TestB2BIJobsAreScopedByTransformerRegionRetentionAndRestart(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/a.edi", b2biSampleInput)
	start := l.start("in/a.edi", "")
	expect(t, start, 200, "")
	job := str(start.body["transformerJobId"])
	for name, r := range map[string]reply{
		"other transformer": l.get("us-east-1", l.newTransformer("us-east-1", "X12_850", "VERSION_4010", "JSON"), job),
		"unknown job":       l.get("us-east-1", l.transformer, "tj-"+strings.Repeat("z", 22)),
		"other Region":      l.get("ap-northeast-1", l.transformer, job),
	} {
		if r.status != 400 || r.code() != "ResourceNotFoundException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if r := l.get("us-east-1", l.transformer, "short"); r.status != 400 || r.code() != "ValidationException" {
		t.Errorf("malformed job id: %d %s", r.status, r.raw)
	}
	// Restart: a new engine over the same database serves the same job.
	engine, err := New(l.db, l.engine.cfg, []*Service{b2bi})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	if r := l.get("us-east-1", l.transformer, job); r.status != 200 || r.body["status"] != "succeeded" {
		t.Fatalf("after restart: %d %s", r.status, r.raw)
	}
	// The job is readable until 30 days have passed, and for a second period no more.
	l.now = l.now.Add(30*24*time.Hour - time.Millisecond)
	expect(t, l.get("us-east-1", l.transformer, job), 200, "")
	l.now = l.now.Add(time.Millisecond)
	expect(t, l.get("us-east-1", l.transformer, job), 400, "ResourceNotFoundException")
	l.now = l.now.Add(90 * 24 * time.Hour)
	expect(t, l.get("us-east-1", l.transformer, job), 400, "ResourceNotFoundException")
	if l.count("aws_b2bi_jobs") != 1 {
		t.Fatal("reading must not delete rows")
	}
	expect(t, l.start("in/a.edi", ""), 200, "")
	if l.count("aws_b2bi_jobs") != 1 {
		t.Fatalf("the next start must delete the expired job, got %d rows", l.count("aws_b2bi_jobs"))
	}
	// Deleting the transformer ends access to its jobs.
	expect(t, l.in("us-east-1", "DeleteTransformer", map[string]any{"transformerId": l.transformer}), 200, "")
	expect(t, l.get("us-east-1", l.transformer, job), 400, "ResourceNotFoundException")
}

func TestB2BIJobsSurviveUpgradeFromTheStoredRecordsOnlyRelease(t *testing.T) {
	l := newB2BILab(t)
	// The previous release had no jobs table; its transformer rows are the ones
	// this release must still run.
	if _, err := l.db.Exec("DROP TABLE aws_b2bi_jobs"); err != nil {
		t.Fatal(err)
	}
	engine, err := New(l.db, l.engine.cfg, []*Service{b2bi})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	l.object("inbox", "in/a.edi", b2biSampleInput)
	expect(t, l.start("in/a.edi", ""), 200, "")
	if l.count("aws_catalog_resources") != 1 {
		t.Fatal("start-up or a job must not add catalog rows")
	}
}

func TestB2BIJobLimitAndConcurrency(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/a.edi", b2biSampleInput)
	var wg sync.WaitGroup
	statuses := make([]int, 16)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = l.start("in/a.edi", "").status
		}()
	}
	wg.Wait()
	for _, s := range statuses {
		if s != 200 {
			t.Fatalf("concurrent starts: %v", statuses)
		}
	}
	if l.count("aws_b2bi_jobs") != 16 {
		t.Fatalf("jobs %d", l.count("aws_b2bi_jobs"))
	}
	for i := 16; i < b2biMaxJobs; i++ {
		if _, err := l.db.Exec(`INSERT INTO aws_b2bi_jobs(region,job_id,transformer_id,status,message,created_ms) VALUES('us-east-1',?,?,'failed','x',?)`,
			fmt.Sprintf("tj-%022d", i), l.transformer, l.now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, l.start("in/a.edi", ""), 400, "ValidationException")
	// Another Region keeps its own capacity.
	l.object("remote", "in/a.edi", b2biSampleInput)
	other := l.newTransformer("ap-northeast-1", "X12_850", "VERSION_4010", "JSON")
	r := l.in("ap-northeast-1", "StartTransformerJob", map[string]any{"transformerId": other,
		"inputFile": map[string]any{"bucketName": "remote", "key": "in/a.edi"}, "outputLocation": map[string]any{"bucketName": "remote", "key": ""}})
	expect(t, r, 200, "")
}

func TestB2BIUnsupportedOperationsAreNotImplemented(t *testing.T) {
	l := newB2BILab(t)
	for _, op := range []string{"TestMapping", "TestParsing", "TestConversion", "GenerateMapping", "CreateStarterMappingTemplate"} {
		if r := l.in("us-east-1", op, map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s: %d %s", op, r.status, r.raw)
		}
	}
}

func TestB2BIOutputBucketIsCheckedBeforeParsing(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/bad.edi", "not edi")
	l.object("inbox", "in/ok.edi", b2biSampleInput)
	for _, bucket := range []string{"nosuchbucket", "remote"} {
		for _, key := range []string{"in/bad.edi", "in/ok.edi"} {
			r := l.in("us-east-1", "StartTransformerJob", map[string]any{"transformerId": l.transformer,
				"inputFile": map[string]any{"bucketName": "inbox", "key": key}, "outputLocation": map[string]any{"bucketName": bucket, "key": ""}})
			expect(t, r, 400, "ValidationException")
		}
	}
	if l.count("aws_b2bi_jobs") != 0 {
		t.Fatal("a refused start stored a job")
	}
}

func TestB2BIAcceptsNewlineTerminatorsAndRefusesASecondShipTo(t *testing.T) {
	l := newB2BILab(t)
	// ISA16 is followed by a newline as the segment terminator.
	newline := strings.ReplaceAll(strings.ReplaceAll(b2biSampleInput, ">~", ">\n"), "~", "\n")
	l.object("inbox", "in/nl.edi", newline)
	r := l.start("in/nl.edi", "")
	expect(t, r, 200, "")
	if got := l.get("us-east-1", l.transformer, str(r.body["transformerJobId"])); got.body["status"] != "succeeded" {
		t.Fatalf("newline terminator: %v", got.body)
	}
	two := strings.Replace(strings.Replace(b2biSampleInput, "N3*123", "N1*ST*SECOND~\nN3*123", 1), "SE*8*", "SE*9*", 1)
	l.object("inbox", "in/two.edi", two)
	r = l.start("in/two.edi", "")
	expect(t, r, 200, "")
	got := l.get("us-east-1", l.transformer, str(r.body["transformerJobId"]))
	if got.body["status"] != "failed" || !strings.Contains(str(got.body["message"]), "more than one") {
		t.Fatalf("second ship-to: %v", got.body)
	}
}

func TestB2BIPruneBoundaryIsThirtyDays(t *testing.T) {
	l := newB2BILab(t)
	l.object("inbox", "in/a.edi", b2biSampleInput)
	expect(t, l.start("in/a.edi", ""), 200, "")
	start := l.now
	for _, step := range []struct {
		after time.Duration
		rows  int
	}{{30*24*time.Hour - time.Second, 2}, {30 * 24 * time.Hour, 1}, {30*24*time.Hour + time.Second, 1}} {
		l.now = start.Add(step.after)
		if _, err := l.db.Exec("DELETE FROM aws_b2bi_jobs WHERE job_id<>(SELECT min(job_id) FROM aws_b2bi_jobs)"); err != nil {
			t.Fatal(err)
		}
		// One surviving job of age "after"; the new start prunes it only from 30 days.
		expect(t, l.start("in/a.edi", ""), 200, "")
		if got := l.count("aws_b2bi_jobs"); got != step.rows {
			t.Fatalf("after %s: %d rows, want %d", step.after, got, step.rows)
		}
		l.now = start
		if _, err := l.db.Exec("DELETE FROM aws_b2bi_jobs"); err != nil {
			t.Fatal(err)
		}
		expect(t, l.start("in/a.edi", ""), 200, "")
	}
}
