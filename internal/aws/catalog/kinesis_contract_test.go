package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"maps"
	"net/http/httptest"
	"testing"
	"time"
)

func TestKinesisStreamShardSelectorsAndLimits(t *testing.T) {
	h := newHarness(t, kinesis)
	call := func(op string, m map[string]any) reply { return h.json1("kinesis", op, m) }
	const name = "positions"
	expect(t, call("CreateStream", map[string]any{"StreamName": name, "ShardCount": 3}), 200, "")
	list := func(extra map[string]any) reply {
		in := map[string]any{"StreamName": name}
		maps.Copy(in, extra)
		return call("ListShards", in)
	}
	for _, mode := range []string{"AT_TRIM_HORIZON", "FROM_TRIM_HORIZON", "AT_LATEST"} {
		r := list(map[string]any{"ShardFilter": map[string]any{"Type": mode}})
		expect(t, r, 200, "")
		if len(r.body["Shards"].([]any)) != 3 {
			t.Fatal(r.body)
		}
	}
	for _, extra := range []map[string]any{{"ExclusiveStartShardId": kinesisShardID(0)}, {"ShardFilter": map[string]any{"Type": "AFTER_SHARD_ID", "ShardId": kinesisShardID(0)}}} {
		r := list(extra)
		expect(t, r, 200, "")
		if r.body["Shards"].([]any)[0].(map[string]any)["ShardId"] != kinesisShardID(1) {
			t.Fatal(r.body)
		}
	}
	for _, extra := range []map[string]any{{"ExclusiveStartShardId": kinesisShardID(3)}, {"ShardFilter": map[string]any{"Type": "AFTER_SHARD_ID"}}, {"ShardFilter": map[string]any{"Type": "AT_LATEST", "ShardId": kinesisShardID(0)}}, {"ShardFilter": map[string]any{"Type": "AT_TIMESTAMP", "Timestamp": float64(h.now.Unix())}}, {"ExclusiveStartShardId": kinesisShardID(0), "ShardFilter": map[string]any{"Type": "AT_LATEST"}}} {
		expect(t, list(extra), 400, "InvalidArgumentException")
	}
	expect(t, list(map[string]any{"StreamCreationTimestamp": float64(h.now.Unix())}), 200, "")
	expect(t, list(map[string]any{"StreamCreationTimestamp": float64(h.now.Unix() - 1)}), 400, "ResourceNotFoundException")
	p := list(map[string]any{"MaxResults": 1}).body["NextToken"]
	expect(t, list(map[string]any{"NextToken": p}), 400, "InvalidArgumentException")
	expect(t, call("ListShards", map[string]any{}), 400, "InvalidArgumentException")
	expect(t, call("GetRecords", map[string]any{"ShardIterator": p}), 400, "InvalidArgumentException")
	it := func(id, kind string, extras map[string]any) reply {
		in := map[string]any{"StreamName": name, "ShardId": id, "ShardIteratorType": kind}
		maps.Copy(in, extras)
		return call("GetShardIterator", in)
	}
	for _, c := range []struct {
		shard, kind string
		extras      map[string]any
	}{{kinesisShardID(3), "LATEST", nil}, {kinesisShardID(0), "AT_SEQUENCE_NUMBER", nil}, {kinesisShardID(0), "TRIM_HORIZON", map[string]any{"Timestamp": float64(h.now.Unix())}}, {kinesisShardID(0), "AT_SEQUENCE_NUMBER", map[string]any{"StartingSequenceNumber": "9223372036854775808"}}, {kinesisShardID(0), "AT_SEQUENCE_NUMBER", map[string]any{"StartingSequenceNumber": "77"}}} {
		expect(t, it(c.shard, c.kind, c.extras), 400, "InvalidArgumentException")
	}
	put := func(key string, extras map[string]any) reply {
		in := map[string]any{"StreamName": name, "PartitionKey": key, "ExplicitHashKey": "0", "Data": []byte{1}}
		maps.Copy(in, extras)
		return call("PutRecord", in)
	}
	v := put("key", nil)
	expect(t, v, 200, "")
	seq := v.body["SequenceNumber"]
	for _, tc := range []struct {
		key   string
		extra map[string]any
	}{{"key", map[string]any{"ExplicitHashKey": "340282366920938463463374607431768211456"}}, {"key", map[string]any{"SequenceNumberForOrdering": "9223372036854775808"}}, {"key", map[string]any{"SequenceNumberForOrdering": "77"}}, {"other", map[string]any{"SequenceNumberForOrdering": seq}}} {
		expect(t, put(tc.key, tc.extra), 400, "InvalidArgumentException")
	}
	expect(t, call("StartStreamEncryption", map[string]any{"StreamName": name, "EncryptionType": "KMS", "KeyId": "alias/aws/kinesis"}), 200, "")
	expect(t, put("key", nil), 400, "InvalidArgumentException")
	expect(t, call("StopStreamEncryption", map[string]any{"StreamName": name, "EncryptionType": "KMS", "KeyId": "alias/aws/kinesis"}), 200, "")
	body := bytes.Repeat([]byte{7}, kinesisRecordBytes-len("key"))
	for i := 0; i < 5; i++ {
		expect(t, put("key", map[string]any{"Data": body}), 200, "")
	}
	pos := it(kinesisShardID(0), "AFTER_SEQUENCE_NUMBER", map[string]any{"StartingSequenceNumber": seq}).body["ShardIterator"]
	r := call("GetRecords", map[string]any{"ShardIterator": pos})
	expect(t, r, 200, "")
	tail := call("GetRecords", map[string]any{"ShardIterator": r.body["NextShardIterator"]})
	expect(t, tail, 200, "")
	if len(r.body["Records"].([]any)) != 4 || len(tail.body["Records"].([]any)) != 1 {
		t.Fatal("byte-bounded continuation skipped a record")
	}
}

func TestKinesisStreamStorageFailureAtomicity(t *testing.T) {
	for _, op := range []string{"open", "PutRecords", "GetRecords", "GetShardIterator", "IncreaseStreamRetentionPeriod"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 1, 1, 2, 3, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now }, Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{kinesis})
				if err != nil {
					t.Fatal(err)
				}
				if op == "open" {
					return func(context.Context) error { return e.openKinesisRecords() }
				}
				makeRequest := func(ctx context.Context, operation string, input map[string]any) *request {
					b := e.byTarget["Kinesis_20131202"]
					return &request{e: e, b: b, op: b.ops[operation], official: b.model.Operations[operation], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
				}
				const stream = "db-fault"
				if _, err = makeRequest(t.Context(), "CreateStream", map[string]any{"StreamName": stream, "ShardCount": int64(1)}).execute(); err != nil {
					t.Fatal(err)
				}
				entry := map[string]any{"StreamName": stream, "PartitionKey": "key", "Data": []byte("durable")}
				shift := func(operation string, in map[string]any) map[string]any {
					t.Helper()
					out, err := makeRequest(t.Context(), operation, in).execute()
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				shift("PutRecord", entry)
				position := shift("GetShardIterator", map[string]any{"StreamName": stream, "ShardId": kinesisShardID(0), "ShardIteratorType": "TRIM_HORIZON"})["ShardIterator"]
				inputs := map[string]map[string]any{"PutRecords": {"StreamName": stream, "Records": []any{entry, entry}}, "GetRecords": {"ShardIterator": position}, "GetShardIterator": {"StreamName": stream, "ShardId": kinesisShardID(0), "ShardIteratorType": "AT_TIMESTAMP", "Timestamp": now}, "IncreaseStreamRetentionPeriod": {"StreamName": stream, "RetentionPeriodHours": int64(48)}}
				return func(ctx context.Context) error {
					r := makeRequest(ctx, op, maps.Clone(inputs[op]))
					_, err := r.execute()
					return err
				}
			})
		})
	}
}

func TestKinesisStreamRejectsCorruptStoredShape(t *testing.T) {
	h := newHarness(t, kinesis)
	const name = "damaged"
	base := map[string]any{"StreamName": name}
	expect(t, h.json1("kinesis", "CreateStream", map[string]any{"StreamName": name, "ShardCount": 1}), 200, "")
	modify := func(field, value string) {
		t.Helper()
		_, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,?,?) WHERE service='kinesis' AND name=?`, "$."+field, value, name)
		if err != nil {
			t.Fatal(err)
		}
	}
	modify("StreamCreationTimestamp", "wrong")
	r := h.json1("kinesis", "ListShards", map[string]any{"StreamName": name, "StreamCreationTimestamp": float64(h.now.Unix())})
	if r.status != 500 {
		t.Fatal(r)
	}
	modify("RetentionPeriodHours", "wrong")
	r = h.json1("kinesis", "PutRecord", map[string]any{"StreamName": name, "PartitionKey": "key", "Data": []byte("abc")})
	if r.status != 500 {
		t.Fatal(r)
	}
	r = h.json1("kinesis", "IncreaseStreamRetentionPeriod", map[string]any{"StreamName": name, "RetentionPeriodHours": 48})
	if r.status != 500 {
		t.Fatal(r)
	}
	modify("OpenShardCount", "wrong")
	for _, v := range []struct {
		op string
		in map[string]any
	}{{"DescribeStream", base}, {"GetShardIterator", map[string]any{"StreamName": name, "ShardId": kinesisShardID(0), "ShardIteratorType": "LATEST"}}, {"PutRecord", map[string]any{"StreamName": name, "PartitionKey": "key", "Data": []byte("abc")}}} {
		r = h.json1("kinesis", v.op, v.in)
		if r.status != 500 {
			t.Fatal(r)
		}
	}
}

func TestKinesisStreamRejectsUnrecordedWrites(t *testing.T) {
	h := newHarness(t, kinesis)
	const name = "verified-records"
	call := func(operation string, input map[string]any) reply {
		return h.json1("kinesis", operation, input)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := h.db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, call("CreateStream", map[string]any{"StreamName": name, "ShardCount": 1}), 200, "")
	key := map[string]any{"StreamName": name, "PartitionKey": "original", "Data": []byte{7}}
	expect(t, call("PutRecord", key), 200, "")
	exec(`CREATE TRIGGER change_record AFTER INSERT ON aws_kinesis_records WHEN NEW.partition_key='changed'
 BEGIN UPDATE aws_kinesis_records SET data=x'ff' WHERE sequence=NEW.sequence; END`)
	result := call("PutRecords", map[string]any{"StreamName": name, "Records": []any{
		map[string]any{"PartitionKey": "staged", "Data": []byte{1}}, map[string]any{"PartitionKey": "changed", "Data": []byte{2}},
	}})
	if result.status != 500 || result.body["Records"] != nil {
		t.Fatal("returned a receipt for altered record bytes", result)
	}
	exec("DROP TRIGGER change_record")
	exec("CREATE TRIGGER hold_expiry BEFORE UPDATE OF expires ON aws_kinesis_records BEGIN SELECT RAISE(IGNORE); END")
	result = call("IncreaseStreamRetentionPeriod", map[string]any{"StreamName": name, "RetentionPeriodHours": 48})
	if result.status != 500 {
		t.Fatal("accepted a retention period that was not stored", result)
	}
	detail := call("DescribeStreamSummary", map[string]any{"StreamName": name})
	expect(t, detail, 200, "")
	if asText(detail.body["StreamDescriptionSummary"].(map[string]any)["RetentionPeriodHours"]) != "24" {
		t.Fatal(detail.body)
	}
	var count int
	var data []byte
	var lifetime int64
	if err := h.db.QueryRowContext(t.Context(), "SELECT count(*),data,expires-arrived FROM aws_kinesis_records").Scan(&count, &data, &lifetime); err != nil || count != 1 || !bytes.Equal(data, []byte{7}) || lifetime != (24*time.Hour).Milliseconds() {
		t.Fatal(count, data, lifetime, err)
	}
}
