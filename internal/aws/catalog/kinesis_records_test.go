package catalog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	driver "github.com/ncruces/go-sqlite3/driver"
)

func TestKinesisStreamOrderedIteratorLifecycle(t *testing.T) {
	h := newHarness(t, kinesis)
	call := func(op string, m map[string]any) map[string]any {
		t.Helper()
		r := h.json1("kinesis", op, m)
		expect(t, r, 200, "")
		return r.body
	}
	arn := "arn:aws:kinesis:us-east-1:000000000000:stream/ordered"
	const shard = "shardId-000000000001"
	call("CreateStream", map[string]any{"StreamName": "ordered", "ShardCount": 3})
	d := call("DescribeStream", map[string]any{"StreamARN": arn})["StreamDescription"].(map[string]any)
	list := d["Shards"].([]any)
	if len(list) != 3 || d["HasMoreShards"] != false {
		t.Fatal(d)
	}
	var prev = big.NewInt(-1)
	for i, v := range list {
		item := v.(map[string]any)
		bounds := item["HashKeyRange"].(map[string]any)
		low, _ := new(big.Int).SetString(str(bounds["StartingHashKey"]), 10)
		high, _ := new(big.Int).SetString(str(bounds["EndingHashKey"]), 10)
		prev.Add(prev, big.NewInt(1))
		if low.Cmp(prev) != 0 || str(item["ShardId"]) != kinesisShardID(int64(i)) {
			t.Fatal(item)
		}
		for _, x := range []*big.Int{low, high} {
			got, err := kinesisShardFor("abc", x.String(), 3)
			if err != nil || got != int64(i) {
				t.Fatal(got, err)
			}
		}
		prev = high
	}
	if prev.BitLen() != 128 {
		t.Fatal(prev)
	}
	page := call("ListShards", map[string]any{"StreamName": "ordered", "MaxResults": 1})
	rest := call("ListShards", map[string]any{"NextToken": page["NextToken"], "MaxResults": 2})
	if len(rest["Shards"].([]any)) != 2 {
		t.Fatal(rest)
	}
	iterator := func(kind string, extra map[string]any) string {
		m := map[string]any{"StreamName": "ordered", "ShardId": shard, "ShardIteratorType": kind}
		for k, v := range extra {
			m[k] = v
		}
		return str(call("GetShardIterator", m)["ShardIterator"])
	}
	read := func(token string, limit int) map[string]any {
		return call("GetRecords", map[string]any{"ShardIterator": token, "Limit": limit, "StreamARN": arn})
	}
	tail := iterator("LATEST", nil)
	firstTime := h.now
	put := func(data []byte, order string) string {
		m := map[string]any{"StreamName": "ordered", "PartitionKey": "same", "ExplicitHashKey": kinesisHashBoundary(1, 3).String(), "Data": data}
		if order != "" {
			m["SequenceNumberForOrdering"] = order
		}
		v := call("PutRecord", m)
		if v["ShardId"] != shard {
			t.Fatal(v)
		}
		return str(v["SequenceNumber"])
	}
	original := []byte{0, 0xff, 0xfe, 20}
	first := put(original, "")
	h.now = h.now.Add(time.Second)
	second := put([]byte("b"), first)
	at := iterator("AT_TIMESTAMP", map[string]any{"Timestamp": float64(h.now.UnixMilli()) / 1000})
	h.now = h.now.Add(time.Second)
	third := put([]byte{}, second)
	for _, tc := range []struct{ token, seq string }{{tail, first}, {iterator("TRIM_HORIZON", nil), first}, {iterator("AT_SEQUENCE_NUMBER", map[string]any{"StartingSequenceNumber": second}), second}, {iterator("AFTER_SEQUENCE_NUMBER", map[string]any{"StartingSequenceNumber": second}), third}, {at, second}, {iterator("AT_TIMESTAMP", map[string]any{"Timestamp": float64(firstTime.Add(-time.Hour).UnixMilli()) / 1000}), first}} {
		v := read(tc.token, 1)
		item := v["Records"].([]any)[0].(map[string]any)
		if item["SequenceNumber"] != tc.seq || item["PartitionKey"] != "same" {
			t.Fatal(item)
		}
		if tc.seq == first && (item["Data"] != base64.StdEncoding.EncodeToString(original) || asText(v["MillisBehindLatest"]) != "2000") {
			t.Fatal(v)
		}
	}
	all := read(tail, 100)
	if len(all["Records"].([]any)) != 3 || len(read(str(all["NextShardIterator"]), 1)["Records"].([]any)) != 0 {
		t.Fatal(all)
	}
	h.now = firstTime.Add(5 * time.Minute)
	expect(t, h.json1("kinesis", "GetRecords", map[string]any{"ShardIterator": tail}), 400, "ExpiredIteratorException")
	expect(t, h.json1("kinesis", "ListShards", map[string]any{"NextToken": page["NextToken"]}), 400, "ExpiredNextTokenException")
	latest := iterator("TRIM_HORIZON", nil)
	call("DeleteStream", map[string]any{"StreamName": "ordered"})
	call("CreateStream", map[string]any{"StreamName": "ordered", "ShardCount": 3})
	expect(t, h.json1("kinesis", "GetRecords", map[string]any{"ShardIterator": latest}), 400, "InvalidArgumentException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_kinesis_records").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestKinesisStreamRetentionAndPartialCapacity(t *testing.T) {
	h := newHarness(t, kinesis)
	call := func(op string, in map[string]any) reply { return h.json1("kinesis", op, in) }
	input := map[string]any{"StreamName": "bounded"}
	expect(t, call("CreateStream", map[string]any{"StreamName": "bounded", "ShardCount": 1}), 200, "")
	setHours := func(op string, hours int, status int) {
		t.Helper()
		r := call(op, map[string]any{"StreamName": "bounded", "RetentionPeriodHours": hours})
		code := ""
		if status != 200 {
			code = "InvalidArgumentException"
		}
		expect(t, r, status, code)
	}
	setHours("IncreaseStreamRetentionPeriod", 48, 200)
	write := map[string]any{"StreamName": "bounded", "Data": []byte{1, 2}, "PartitionKey": "key"}
	expect(t, call("PutRecord", write), 200, "")
	h.now = h.now.Add(24 * time.Hour)
	setHours("DecreaseStreamRetentionPeriod", 24, 200)
	setHours("IncreaseStreamRetentionPeriod", 72, 200)
	setHours("IncreaseStreamRetentionPeriod", 48, 400)
	setHours("DecreaseStreamRetentionPeriod", 100, 400)
	count := func() int {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_kinesis_records").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 0 {
		t.Fatal("a previously expired record reappeared")
	}
	exact := bytes.Repeat([]byte{0xff}, kinesisRecordBytes-len("key"))
	write["Data"] = exact
	expect(t, call("PutRecord", write), 200, "")
	write["Data"] = append(exact, 0)
	expect(t, call("PutRecord", write), 400, "InvalidArgumentException")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1022) INSERT INTO aws_kinesis_records(stream,shard,partition_key,data,arrived,expires) SELECT r.seq,0,'k',X'01',?,? FROM n,aws_catalog_resources r WHERE r.service='kinesis'`, h.now.UnixMilli(), h.now.Add(72*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	e := map[string]any{"PartitionKey": "key", "Data": []byte{9}}
	r := call("PutRecords", map[string]any{"StreamName": "bounded", "Records": []any{e, e}})
	expect(t, r, 200, "")
	results := r.body["Records"].([]any)
	if asText(r.body["FailedRecordCount"]) != "1" || results[0].(map[string]any)["SequenceNumber"] == nil || results[1].(map[string]any)["ErrorCode"] != "ProvisionedThroughputExceededException" || count() != kinesisStreamRecords {
		t.Fatal(r.body)
	}
	write["Data"] = []byte{9}
	expect(t, call("PutRecord", write), 400, "ProvisionedThroughputExceededException")
	h.now = h.now.Add(72 * time.Hour)
	expect(t, call("PutRecord", write), 200, "")
	if count() != 1 {
		t.Fatal(count())
	}
	if _, err := h.db.Exec(`CREATE TRIGGER kinesis_stop BEFORE INSERT ON aws_kinesis_records WHEN NEW.partition_key='fail' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	r = call("PutRecords", map[string]any{"StreamName": "bounded", "Records": []any{e, map[string]any{"PartitionKey": "fail", "Data": []byte{99}}}})
	if r.status != 500 || count() != 1 {
		t.Fatal(r.status, count())
	}
	expect(t, call("DeleteStream", input), 200, "")
}

func TestKinesisStreamConcurrentSequence(t *testing.T) {
	h := newHarness(t, kinesis)
	expect(t, h.json1("kinesis", "CreateStream", map[string]any{"StreamName": "fan", "ShardCount": 1}), 200, "")
	var wait sync.WaitGroup
	ids := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			r := h.json1("kinesis", "PutRecord", map[string]any{"StreamName": "fan", "PartitionKey": "key", "Data": []byte(fmt.Sprint(i))})
			if r.status != 200 {
				t.Errorf("put %s", r.raw)
				return
			}
			v, err := strconv.Atoi(str(r.body["SequenceNumber"]))
			if err != nil {
				t.Error(err)
				return
			}
			ids <- v
		}(i)
	}
	wait.Wait()
	close(ids)
	var actual []int
	for n := range ids {
		actual = append(actual, n)
	}
	slices.Sort(actual)
	if len(slices.Compact(actual)) != 8 {
		t.Fatal(actual)
	}
	it := h.json1("kinesis", "GetShardIterator", map[string]any{"StreamName": "fan", "ShardId": kinesisShardID(0), "ShardIteratorType": "TRIM_HORIZON"})
	expect(t, it, 200, "")
	r := h.json1("kinesis", "GetRecords", map[string]any{"ShardIterator": it.body["ShardIterator"]})
	expect(t, r, 200, "")
	for i, item := range r.body["Records"].([]any) {
		if item.(map[string]any)["SequenceNumber"] != strconv.Itoa(actual[i]) {
			t.Fatal(item)
		}
	}
}

func TestKinesisStreamScopedActionsAndRecovery(t *testing.T) {
	h := newHarness(t, kinesis)
	const name = "policy"
	const arn = "arn:aws:kinesis:us-east-1:000000000000:stream/policy"
	call := func(op string, in map[string]any) reply { return h.json1("kinesis", op, in) }
	expect(t, call("CreateStream", map[string]any{"StreamName": name, "ShardCount": 2}), 200, "")
	base := map[string]any{"StreamName": name}
	put := map[string]any{"StreamName": name, "PartitionKey": "p", "Data": []byte{1}, "ExplicitHashKey": "0"}
	batch := map[string]any{"StreamName": name, "Records": []any{map[string]any{"PartitionKey": "p", "Data": []byte{1}}}}
	get := map[string]any{"StreamARN": arn, "ShardId": kinesisShardID(0), "ShardIteratorType": "LATEST"}
	it := call("GetShardIterator", get)
	expect(t, it, 200, "")
	read := map[string]any{"ShardIterator": it.body["ShardIterator"]}
	for _, tc := range []struct {
		op string
		in map[string]any
	}{{"DescribeStream", base}, {"ListShards", base}, {"PutRecord", put}, {"PutRecords", batch}, {"GetShardIterator", get}, {"GetRecords", read}} {
		h.policy.deny["kinesis:"+tc.op+" "+arn] = true
		got := call(tc.op, tc.in)
		expect(t, got, 400, "AccessDeniedException")
		delete(h.policy.deny, "kinesis:"+tc.op+" "+arn)
	}
	peer := newHarness(t, kinesis)
	expect(t, peer.json1("kinesis", "CreateStream", map[string]any{"StreamName": name, "ShardCount": 2}), 200, "")
	expect(t, peer.json1("kinesis", "GetRecords", read), 400, "InvalidArgumentException")
	expect(t, call("GetRecords", map[string]any{"ShardIterator": read["ShardIterator"], "StreamARN": "arn:aws:kinesis:us-east-1:000000000000:stream/other"}), 400, "InvalidArgumentException")
	expect(t, call("PutRecord", put), 200, "")
	h.now = h.now.Add(24 * time.Hour)
	if _, err := h.db.Exec(`CREATE TRIGGER kinesis_skip_gc BEFORE DELETE ON aws_kinesis_records BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	next := map[string]any{"StreamName": name, "RetentionPeriodHours": 48}
	r := call("IncreaseStreamRetentionPeriod", next)
	if r.status != 500 {
		t.Fatal(r.raw)
	}
	summary := call("DescribeStreamSummary", base)
	if asText(summary.body["StreamDescriptionSummary"].(map[string]any)["RetentionPeriodHours"]) != "24" {
		t.Fatal(summary.body)
	}
	if _, err := h.db.Exec("DROP TRIGGER kinesis_skip_gc"); err != nil {
		t.Fatal(err)
	}
	expect(t, call("IncreaseStreamRetentionPeriod", next), 200, "")
	var cnt int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_kinesis_records").Scan(&cnt); err != nil || cnt != 0 {
		t.Fatal(cnt, err)
	}
	// The driver observes a canceled request before committing even if an IAM
	// decision already allowed the call. A later retry uses the same physical DB.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := h.binding("kinesis")
	q := &request{ctx: ctx, w: httptest.NewRecorder(), e: h.engine, b: b, op: b.ops["PutRecord"], region: "us-east-1", principal: "simulator-admin", input: put}
	if _, err := q.kinesisData(); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled data-plane mutation: %v", err)
	}
	expect(t, call("PutRecord", put), 200, "")
}

func TestKinesisCanceledAppendKeepsPreviousRecord(t *testing.T) {
	h := newHarness(t, kinesis)
	h.db.SetMaxOpenConns(1)
	const name = "commit-window"
	expect(t, h.json1("kinesis", "CreateStream", map[string]any{"StreamName": name, "ShardCount": 1}), 200, "")
	input := map[string]string{"StreamName": name, "PartitionKey": "same", "Data": "YQ=="}
	expect(t, h.json1("kinesis", "PutRecord", input), 200, "")
	cursor := h.json1("kinesis", "GetShardIterator", map[string]string{"StreamName": name, "ShardId": kinesisShardID(0), "ShardIteratorType": "TRIM_HORIZON"})
	expect(t, cursor, 200, "")
	read := func() []string {
		t.Helper()
		result := h.json1("kinesis", "GetRecords", map[string]any{"ShardIterator": cursor.body["ShardIterator"]})
		expect(t, result, 200, "")
		var data []string
		for _, record := range result.body["Records"].([]any) {
			data = append(data, record.(map[string]any)["Data"].(string))
		}
		return data
	}
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	ctx := mskDeferredDelivery{Context: context.Background(), request: caller, gate: release}
	connection, err := h.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var observed bool
	err = connection.Raw(func(raw any) error {
		return raw.(driver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, statement, _ any) error {
			if strings.HasPrefix(statement.(*sqlite3.Stmt).SQL(), "SELECT EXISTS(SELECT 1 FROM aws_kinesis_records WHERE sequence=") && !observed {
				observed = true
				cancel()
			}
			return nil
		})
	})
	closeErr := connection.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	input["Data"] = "Yg=="
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(body))
	req.Header.Set("X-Amz-Target", "Kinesis_20131202.PutRecord")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "kinesis", "us-east-1")
	result := h.do(req)
	if !observed || caller.Err() != context.Canceled || result.status != 500 || result.body["SequenceNumber"] != nil {
		t.Fatal("canceled append", observed, caller.Err(), result)
	}
	if got := read(); !slices.Equal(got, []string{"YQ=="}) {
		t.Fatal("after cancellation", got)
	}
	expect(t, h.json1("kinesis", "PutRecord", input), 200, "")
	if got := read(); !slices.Equal(got, []string{"YQ==", "Yg=="}) {
		t.Fatal("after retry", got)
	}
}
