package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	driver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestFirehosePublishesProducerBytesWithDestinationRole(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"firehose.amazonaws.com"}}]}`
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetBucketLocation","Resource":"arn:aws:s3:::versions-test"},{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/logs/*"}]}`
	role, err := iam.Create(t.Context(), "firehose-reader", trust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if err = iam.PutPolicy(t.Context(), role.RoleName, "write", policy); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	var denied string
	var observations atomic.Int64
	decision := func(action, resource string) string {
		if action+" "+resource == denied {
			return "explicit-deny"
		}
		return "allowed"
	}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "producer",
		Now: func() time.Time { observations.Add(1); return now }, Authorize: func(_ context.Context, _ string, action, arn string) (string, error) {
			return decision(action, arn), nil
		},
		AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) { return decision, nil }}
	var deliveryCtx context.Context
	var cancelDelivery context.CancelFunc
	cfg.FirehoseS3 = func(ctx context.Context, tx *sql.Tx, dest catalog.FirehoseDestination, key string, output *catalog.FirehoseOutput) (catalog.FirehoseDestination, error) {
		got, err := LocalFirehoseS3(ctx, tx, dest, key, output)
		if output != nil && err == nil && cancelDelivery != nil {
			cancelDelivery()
		}
		return got, err
	}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "firehose" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(state.Database(), cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	call := func(op string, input any, status int) map[string]any {
		t.Helper()
		return callFirehose(t, engine, deliveryCtx, op, input, status)
	}
	input := map[string]any{"DeliveryStreamName": "local", "ExtendedS3DestinationConfiguration": map[string]any{"RoleARN": role.Arn, "BucketARN": "arn:aws:s3:::versions-test", "Prefix": "logs/", "BufferingHints": map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 0}}}
	denied = "iam:PassRole " + role.Arn
	call("CreateDeliveryStream", input, 403)
	denied = ""
	call("CreateDeliveryStream", input, 200)
	desc := call("DescribeDeliveryStream", map[string]string{"DeliveryStreamName": "local"}, 200)["DeliveryStreamDescription"].(map[string]any)
	if desc["DeliveryStreamStatus"] != "ACTIVE" {
		t.Fatal(desc)
	}
	wires := []string{base64.StdEncoding.EncodeToString([]byte{0, 255, 10}), base64.StdEncoding.EncodeToString([]byte("next"))}
	records := []any{map[string]string{"Data": wires[0]}, map[string]string{"Data": wires[1]}}
	args := map[string]any{"DeliveryStreamName": "local", "Records": records}
	ret := call("PutRecordBatch", args, 200)
	resp := ret["RequestResponses"].([]any)
	if ret["FailedPutCount"] != float64(0) || len(resp) != 2 || resp[0].(map[string]any)["RecordId"] == resp[1].(map[string]any)["RecordId"] {
		t.Fatal(ret)
	}
	items, err := s3.Versions("versions-test")
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	if !strings.HasPrefix(items[0].Key, "logs/2026/03/15/12/local-1-2026-03-15-12-00-00-") {
		t.Fatal(items)
	}
	obj, err := s3.Get("versions-test", items[0].Key, "")
	if err != nil || !bytes.Equal(obj.Data, []byte{0, 255, 10, 'n', 'e', 'x', 't'}) {
		t.Fatal(obj.Size, err)
	}
	call("PutRecordBatch", args, 200)
	denied = "firehose:PutRecordBatch arn:aws:firehose:us-east-1:000000000000:deliverystream/local"
	call("PutRecordBatch", args, 403)
	denied = ""
	one := map[string]any{"DeliveryStreamName": "local", "Record": records[0]}
	call("PutRecord", one, 200)
	// Cancel the authenticated native request after S3 staged bytes but before its queue acknowledgement.
	deliveryCtx, cancelDelivery = context.WithCancel(t.Context())
	call("PutRecord", one, 500)
	if deliveryCtx.Err() != context.Canceled {
		t.Fatal("delivery did not reach the real S3 write")
	}
	cancelDelivery()
	deliveryCtx, cancelDelivery = nil, nil
	var pending int
	if err = state.Database().QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("cancelled records %d: %v", pending, err)
	}
	items, err = s3.Versions("versions-test")
	if err != nil || len(items) != 3 {
		t.Fatal(len(items), err)
	}
	t.Run("shutdown at final queue acknowledgment", func(t *testing.T) {
		testFirehoseCanceledAcknowledgment(t, engine, state.Database(), s3, role.Arn, now)
	})
	call("StartDeliveryStreamEncryption", map[string]any{"DeliveryStreamName": "local"}, 400)
	input["DeliveryStreamName"] = "local-pending"
	input["ExtendedS3DestinationConfiguration"].(map[string]any)["BufferingHints"] = map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 900}
	call("CreateDeliveryStream", input, 200)
	denied = "firehose:ListDeliveryStreams *"
	call("ListDeliveryStreams", map[string]any{}, 403)
	denied = ""
	page := call("ListDeliveryStreams", map[string]any{"Limit": 1}, 200)
	if fmt.Sprint(page["DeliveryStreamNames"]) != "[local]" || page["HasMoreDeliveryStreams"] != true {
		t.Fatal(page)
	}
	page = call("ListDeliveryStreams", map[string]any{"ExclusiveStartDeliveryStreamName": "local", "DeliveryStreamType": "DirectPut"}, 200)
	if fmt.Sprint(page["DeliveryStreamNames"]) != "[local-pending]" || page["HasMoreDeliveryStreams"] != false {
		t.Fatal(page)
	}
	page = call("ListDeliveryStreams", map[string]any{"DeliveryStreamType": "MSKAsSource"}, 200)
	if fmt.Sprint(page["DeliveryStreamNames"]) != "[]" {
		t.Fatal(page)
	}
	cursor := desc["Destinations"].([]any)[0].(map[string]any)["DestinationId"]
	detail := call("DescribeDeliveryStream", map[string]any{"DeliveryStreamName": "local", "Limit": 1, "ExclusiveStartDestinationId": cursor}, 200)["DeliveryStreamDescription"].(map[string]any)
	if data, ok := detail["Destinations"].([]any); !ok || len(data) != 0 || detail["HasMoreDestinations"] != false {
		t.Fatal(detail)
	}
	call("DescribeDeliveryStream", map[string]string{"DeliveryStreamName": "local", "ExclusiveStartDestinationId": "unknown"}, 400)
	var ids []string
	for _, entry := range records {
		reply := call("PutRecord", map[string]any{"DeliveryStreamName": "local-pending", "Record": entry}, 200)
		ids = append(ids, reply["RecordId"].(string))
	}
	for i, age := range []time.Duration{25 * time.Hour, time.Hour} {
		if _, err := state.Database().ExecContext(t.Context(), "UPDATE aws_firehose_records SET admitted=? WHERE record_id=?", now.Add(-age).UnixMilli(), ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err = iam.DeletePolicy(t.Context(), role.RoleName, "write"); err != nil {
		t.Fatal(err)
	}
	call("PutRecord", one, 500)
	execStorage := func(statement string) {
		t.Helper()
		if _, err := state.Database().ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	execStorage("PRAGMA query_only=ON")
	worker, stopWorker := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		engine.RunFirehoseDelivery(worker)
	}()
	defer func() { stopWorker(); <-finished }()
	waitForRecord := func(id string, want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var count int
			if err := state.Database().QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records WHERE record_id=?", id).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("buffered record count %d, want %d", count, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Two clock observations guarantee that this single worker completed its
	// preceding tick before the test recovers each storage dependency.
	waitForPoll := func() {
		t.Helper()
		previous := observations.Load()
		deadline := time.Now().Add(5 * time.Second)
		for observations.Load() < previous+2 {
			if time.Now().After(deadline) {
				t.Fatal("worker stopped during storage failure")
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	waitForPoll()
	waitForRecord(ids[0], 1)
	waitForRecord(ids[1], 1)
	execStorage("PRAGMA query_only=OFF")
	execStorage("ALTER TABLE aws_firehose_destinations RENAME TO offline_destinations")
	waitForPoll()
	waitForRecord(ids[0], 0)
	waitForRecord(ids[1], 1)
	execStorage("ALTER TABLE offline_destinations RENAME TO aws_firehose_destinations")
	execStorage("ALTER TABLE aws_firehose_records RENAME TO offline_records")
	waitForPoll()
	execStorage("ALTER TABLE offline_records RENAME TO aws_firehose_records")
	waitForRecord(ids[1], 1)
	items, err = s3.Versions("versions-test")
	if err != nil || len(items) != 3 {
		t.Fatal(len(items), err)
	}
	if err = iam.PutPolicy(t.Context(), role.RoleName, "write", policy); err != nil {
		t.Fatal(err)
	}
	waitForRecord(ids[1], 0)
	items, err = s3.Versions("versions-test")
	if err != nil || len(items) != 4 {
		t.Fatal(len(items), err)
	}
	found := false
	for _, version := range items {
		if strings.Contains(version.Key, "/local-pending-") {
			saved, err := s3.Get("versions-test", version.Key, "")
			if err != nil || !bytes.Equal(saved.Data, []byte("next")) {
				t.Fatal(err, "wrong retained payload")
			}
			found = true
		}
	}
	if !found {
		t.Fatal("missing retained record")
	}
	call("DeleteDeliveryStream", map[string]any{"DeliveryStreamName": "local-pending"}, 200)
	if err = iam.DeletePolicy(t.Context(), role.RoleName, "write"); err != nil {
		t.Fatal(err)
	}
	if err = iam.Delete(t.Context(), role.RoleName); err != nil {
		t.Fatal(err)
	}
	next, err := iam.Create(t.Context(), role.RoleName, trust, "", 3600)
	if err != nil || next.RoleID == role.RoleID {
		t.Fatal(next.RoleID, err)
	}
	if err = iam.PutPolicy(t.Context(), next.RoleName, "write", policy); err != nil {
		t.Fatal(err)
	}
	call("PutRecord", one, 500)
	items, err = s3.Versions("versions-test")
	if err != nil || len(items) != 4 {
		t.Fatal(len(items), err)
	}
	call("DeleteDeliveryStream", map[string]any{"DeliveryStreamName": "local"}, 200)
	if fmt.Sprint(call("ListDeliveryStreams", map[string]any{}, 200)["DeliveryStreamNames"]) != "[]" {
		t.Fatal("retired stream listed")
	}
}

func callFirehose(t *testing.T, engine *catalog.Engine, ctx context.Context, op string, input any, status int) map[string]any {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Firehose_20150804."+op)
	req.Header.Set("X-Simulator-Region", "us-east-1")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
	}
	var response map[string]any
	if w.Body.Len() > 0 {
		if err = json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
	}
	return response
}

func TestFirehoseRejectsUnavailableDestinationsAndFullQueues(t *testing.T) {
	state, s3 := s3TestState(t)
	db := state.Database()
	roles, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"firehose.amazonaws.com"}}]}`
	role, err := roles.Create(t.Context(), "test-firehose", trust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetBucketLocation","s3:PutObject"],"Resource":["arn:aws:s3:::versions-test","arn:aws:s3:::versions-test/*"]}]}`
	if err := roles.PutPolicy(t.Context(), role.RoleName, "s3", policy); err != nil {
		t.Fatal(err)
	}
	const region = "us-east-1"
	cfg := catalog.Config{Regions: []string{region}, Account: "000000000000", DefaultPrincipal: "sender",
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
		AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) {
			return func(string, string) string { return "allowed" }, nil
		}}
	var service *catalog.Service
	for _, candidate := range catalog.Services() {
		if candidate.Model == "firehose" {
			service = candidate
			break
		}
	}
	newEngine := func(cfg catalog.Config) *catalog.Engine {
		t.Helper()
		engine, err := catalog.New(db, cfg, []*catalog.Service{service})
		if err != nil {
			t.Fatal(err)
		}
		return engine
	}
	t.Run("read-only startup leaves the previous store usable", func(t *testing.T) {
		var historical *catalog.Service
		for _, svc := range catalog.Services() {
			if svc.Model == "glacier" {
				historical = svc
				break
			}
		}
		if _, err := catalog.New(db, cfg, []*catalog.Service{historical}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "PRAGMA query_only=ON"); err != nil {
			t.Fatal(err)
		}
		if _, err := catalog.New(db, cfg, []*catalog.Service{service}); err == nil {
			t.Fatal("accepted a newly configured queue on read-only storage")
		}
		var present int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='aws_firehose_records'").Scan(&present); err != nil || present != 0 {
			t.Fatal("partial schema", present, err)
		}
		if _, err := db.ExecContext(t.Context(), "PRAGMA query_only=OFF"); err != nil {
			t.Fatal(err)
		}
	})
	legacy := newEngine(cfg)
	cfg.FirehoseS3 = LocalFirehoseS3
	native := newEngine(cfg)
	create := func(name, roleARN, bucket string, extra map[string]any) map[string]any {
		destination := map[string]any{"RoleARN": roleARN, "BucketARN": "arn:aws:s3:::" + bucket, "BufferingHints": map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 900}}
		for k, v := range extra {
			destination[k] = v
		}
		return map[string]any{"DeliveryStreamName": name, "ExtendedS3DestinationConfiguration": destination}
	}
	one := func(name string, data []byte) map[string]any {
		return map[string]any{"DeliveryStreamName": name, "Record": map[string]any{"Data": data}}
	}
	t.Run("verify binding writes and refuse legacy generations", func(t *testing.T) {
		exec := func(query string) {
			t.Helper()
			if _, err := db.ExecContext(t.Context(), query); err != nil {
				t.Fatal(err)
			}
		}
		bind := create("binding-check", role.Arn, "versions-test", nil)
		lookup := map[string]string{"DeliveryStreamName": "binding-check"}
		for _, ddl := range []string{
			"CREATE TRIGGER block_fh_binding BEFORE INSERT ON aws_s3_bucket_generations BEGIN SELECT RAISE(IGNORE); END",
			"CREATE TRIGGER block_fh_binding BEFORE INSERT ON aws_firehose_destinations BEGIN SELECT RAISE(IGNORE); END",
			"CREATE TRIGGER block_fh_binding BEFORE INSERT ON aws_firehose_bucket_bindings BEGIN SELECT RAISE(IGNORE); END",
			"CREATE TRIGGER block_fh_binding AFTER INSERT ON aws_firehose_destinations BEGIN DELETE FROM aws_firehose_destinations WHERE stream=NEW.stream; END",
			"CREATE TRIGGER block_fh_binding AFTER INSERT ON aws_firehose_destinations BEGIN UPDATE aws_firehose_destinations SET prefix='different/' WHERE stream=NEW.stream; END",
		} {
			exec(ddl)
			callFirehose(t, native, nil, "CreateDeliveryStream", bind, 500)
			callFirehose(t, native, nil, "DescribeDeliveryStream", lookup, 400)
			var count int
			if err := db.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM aws_firehose_destinations)+(SELECT count(*) FROM aws_firehose_bucket_bindings)+(SELECT count(*) FROM aws_s3_bucket_generations)").Scan(&count); err != nil || count != 0 {
				t.Fatal("binding transaction leaked durable state", count, err)
			}
			exec("DROP TRIGGER block_fh_binding")
		}
		callFirehose(t, native, nil, "CreateDeliveryStream", bind, 200)
		callFirehose(t, native, nil, "PutRecord", one("binding-check", []byte{1}), 200)
		// This is the schema of a persisted destination from before bucket
		// generations. Reopening creates an empty pin table, never a new pin.
		exec("DROP TABLE aws_firehose_bucket_bindings")
		reopened := newEngine(cfg)
		callFirehose(t, reopened, nil, "PutRecord", one("binding-check", []byte{2}), 500)
		var pending int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records").Scan(&pending); err != nil || pending != 1 {
			t.Fatal("unbound legacy records changed", pending, err)
		}
		callFirehose(t, reopened, nil, "DeleteDeliveryStream", lookup, 200)
		callFirehose(t, reopened, nil, "CreateDeliveryStream", bind, 200)
		var originalGeneration, originalCreated string
		if err := db.QueryRowContext(t.Context(), "SELECT generation,created FROM aws_s3_bucket_generations g JOIN buckets b ON b.name=g.bucket WHERE b.name='versions-test'").Scan(&originalGeneration, &originalCreated); err != nil {
			t.Fatal(err)
		}
		if err := s3.DeleteBucket("versions-test"); err != nil {
			t.Fatal(err)
		}
		if err := s3.Create("versions-test", region); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "UPDATE buckets SET created=? WHERE name='versions-test'", originalCreated); err != nil {
			t.Fatal(err)
		}
		callFirehose(t, reopened, nil, "PutRecord", one("binding-check", []byte{3}), 500)
		if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
			t.Fatal("previous stream wrote to the replacement bucket", saved, err)
		}
		callFirehose(t, reopened, nil, "DeleteDeliveryStream", lookup, 200)
		callFirehose(t, reopened, nil, "CreateDeliveryStream", bind, 200)
		callFirehose(t, reopened, nil, "PutRecord", one("binding-check", []byte{4}), 200)
		var newGeneration string
		if err := db.QueryRowContext(t.Context(), "SELECT generation FROM aws_s3_bucket_generations WHERE bucket='versions-test'").Scan(&newGeneration); err != nil || newGeneration == originalGeneration {
			t.Fatal("replacement reused the previous bucket generation", newGeneration, err)
		}
		callFirehose(t, reopened, nil, "DeleteDeliveryStream", lookup, 200)
	})
	t.Run("missing or changed creator authority", func(t *testing.T) {
		type snapshot = func(context.Context, string) (func(string, string) string, error)
		for _, tc := range []struct {
			name   string
			fn     snapshot
			status int
		}{
			{"no snapshot", nil, 500},
			{"closed authorization store", func(context.Context, string) (func(string, string) string, error) { return nil, sql.ErrConnDone }, 500},
			{"missing decision", func(context.Context, string) (func(string, string) string, error) { return nil, nil }, 500},
			{"revoked creator", func(context.Context, string) (func(string, string) string, error) {
				return func(action, arn string) string {
					if action == "firehose:CreateDeliveryStream" {
						return "explicit-deny"
					}
					return "allowed"
				}, nil
			}, 403},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := cfg
				c.AuthorizeSnapshot = tc.fn
				callFirehose(t, newEngine(c), nil, "CreateDeliveryStream", create("unadmitted", role.Arn, "versions-test", nil), tc.status)
				callFirehose(t, native, nil, "DescribeDeliveryStream", map[string]string{"DeliveryStreamName": "unadmitted"}, 400)
			})
		}
	})
	callFirehose(t, legacy, nil, "CreateDeliveryStream", create("old", role.Arn, "versions-test", nil), 200)
	callFirehose(t, legacy, nil, "PutRecord", one("old", []byte("old")), 500)
	callFirehose(t, native, nil, "PutRecord", one("old", []byte("old")), 400)
	callFirehose(t, native, nil, "PutRecord", one("missing", []byte("absent")), 400)
	callFirehose(t, native, nil, "DescribeDeliveryStream", map[string]string{"DeliveryStreamName": "missing"}, 400)
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", role.Arn, "missing-delivery", nil), 400)
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", "arn:aws:iam::999999999999:role/foreign", "versions-test", nil), 400)
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", role.Arn, "versions-test", map[string]any{"CompressionFormat": "GZIP"}), 400)
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", role.Arn, "versions-test", map[string]any{"ErrorOutputPrefix": "discard/"}), 400)
	encrypted := create("new", role.Arn, "versions-test", nil)
	encrypted["DeliveryStreamEncryptionConfigurationInput"] = map[string]string{"KeyType": "AWS_OWNED_CMK"}
	callFirehose(t, native, nil, "CreateDeliveryStream", encrypted, 400)
	if err := roles.UpdateTrust(t.Context(), role.RoleName, strings.ReplaceAll(trust, "firehose.amazonaws.com", "lambda.amazonaws.com")); err != nil {
		t.Fatal(err)
	}
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", role.Arn, "versions-test", nil), 400)
	if err := roles.UpdateTrust(t.Context(), role.RoleName, trust); err != nil {
		t.Fatal(err)
	}
	callFirehose(t, native, nil, "CreateDeliveryStream", create("new", role.Arn, "versions-test", nil), 200)
	small := map[string]any{"Data": []byte{1}}
	batch := func(items []any) map[string]any { return map[string]any{"DeliveryStreamName": "new", "Records": items} }
	items := make([]any, 32)
	for i := range items {
		items[i] = small
	}
	callFirehose(t, native, nil, "PutRecordBatch", batch(append(items, small)), 400)
	large := map[string]any{"Data": make([]byte, 64<<10)}
	callFirehose(t, native, nil, "PutRecord", one("new", make([]byte, (64<<10)+1)), 400)
	callFirehose(t, native, nil, "PutRecordBatch", batch([]any{large, large, small}), 400)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	callFirehose(t, native, cancelled, "PutRecord", one("new", []byte("interrupted")), 500)
	callFirehose(t, native, cancelled, "ListDeliveryStreams", map[string]any{}, 500)

	// A rejected second batch record cannot expose its first record. Immediate
	// publication must also survive failures at the S3, ACK and commit stages.
	for _, ddl := range []string{
		"CREATE TRIGGER firehose_injected_fault BEFORE INSERT ON aws_firehose_records WHEN NEW.payload=x'02' BEGIN SELECT RAISE(ABORT,'record storage unavailable'); END",
		"CREATE TRIGGER firehose_injected_fault BEFORE INSERT ON aws_firehose_records WHEN NEW.payload=x'02' BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER firehose_injected_fault AFTER INSERT ON aws_firehose_records WHEN NEW.payload=x'02' BEGIN UPDATE aws_firehose_records SET payload=x'77' WHERE record_id=NEW.record_id; END",
		"CREATE TRIGGER firehose_injected_fault BEFORE DELETE ON aws_firehose_records WHEN OLD.payload=x'02' BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER firehose_injected_fault BEFORE INSERT ON aws_s3_versions BEGIN SELECT RAISE(ABORT,'S3 storage unavailable'); END",
		"CREATE TRIGGER firehose_injected_fault BEFORE DELETE ON aws_firehose_records BEGIN SELECT RAISE(ABORT,'acknowledgement unavailable'); END",
		"CREATE TRIGGER firehose_injected_fault AFTER INSERT ON aws_s3_versions BEGIN INSERT INTO firehose_commit_check VALUES(-1); END",
	} {
		if _, err := db.ExecContext(t.Context(), "CREATE TABLE IF NOT EXISTS firehose_commit_check(obj INTEGER REFERENCES aws_firehose_destinations(stream) DEFERRABLE INITIALLY DEFERRED)"); err != nil {
			t.Fatal(err)
		}
		faultInput := create("fault", role.Arn, "versions-test", map[string]any{"BufferingHints": map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 0}})
		callFirehose(t, native, nil, "CreateDeliveryStream", faultInput, 200)
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
		callFirehose(t, native, nil, "PutRecordBatch", map[string]any{"DeliveryStreamName": "fault", "Records": []any{map[string]any{"Data": []byte{1}}, map[string]any{"Data": []byte{2}}}}, 500)
		if _, err := db.ExecContext(t.Context(), "DROP TRIGGER firehose_injected_fault"); err != nil {
			t.Fatal(err)
		}
		var buffered int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records").Scan(&buffered); err != nil || buffered != 0 {
			t.Fatalf("failure retained %d records: %v", buffered, err)
		}
		if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
			t.Fatal("uncommitted version survived", len(saved), err)
		}
		callFirehose(t, native, nil, "DeleteDeliveryStream", map[string]string{"DeliveryStreamName": "fault"}, 200)
	}
	t.Run("unavailable and interrupted persistent state", func(t *testing.T) {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
				t.Fatal(err)
			}
		}
		var streamDoc string
		if err := db.QueryRowContext(t.Context(), "SELECT document FROM aws_catalog_resources WHERE name='new'").Scan(&streamDoc); err != nil {
			t.Fatal(err)
		}
		exec("UPDATE aws_catalog_resources SET document='{' WHERE name='new'")
		callFirehose(t, native, nil, "PutRecord", one("new", []byte("unreadable")), 500)
		callFirehose(t, native, nil, "ListDeliveryStreams", map[string]string{"DeliveryStreamType": "DirectPut"}, 500)
		exec("UPDATE aws_catalog_resources SET document=? WHERE name='new'", streamDoc)
		exec("ALTER TABLE aws_firehose_destinations RENAME TO temporarily_unavailable_firehose_store")
		callFirehose(t, native, nil, "PutRecord", one("new", []byte("no destination")), 500)
		exec("ALTER TABLE temporarily_unavailable_firehose_store RENAME TO aws_firehose_destinations")
		exec("PRAGMA query_only=ON")
		callFirehose(t, native, nil, "PutRecord", one("new", []byte("read only")), 500)
		exec("PRAGMA query_only=OFF")
		var document string
		if err := db.QueryRowContext(t.Context(), "SELECT document FROM identity_policies WHERE name=?", role.RoleName).Scan(&document); err != nil {
			t.Fatal(err)
		}
		exec("UPDATE identity_policies SET document='{' WHERE name=?", role.RoleName)
		callFirehose(t, native, nil, "PutRecord", one("new", []byte("unreadable authority")), 500)
		exec("UPDATE identity_policies SET document=? WHERE name=?", document, role.RoleName)
		exec("ALTER TABLE identity_policies RENAME TO temporarily_unavailable_firehose_authority")
		callFirehose(t, native, nil, "PutRecord", one("new", []byte("lost authority")), 500)
		exec("ALTER TABLE temporarily_unavailable_firehose_authority RENAME TO identity_policies")
		if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
			t.Fatal("unavailable state leaked data", len(saved), err)
		}
		if got := callFirehose(t, native, nil, "ListDeliveryStreams", map[string]string{"DeliveryStreamType": "DirectPut"}, 200); fmt.Sprint(got["DeliveryStreamNames"]) != "[new old]" {
			t.Fatal(got)
		}
	})
	t.Run("expired input cannot be republished when pruning is ignored", func(t *testing.T) {
		callFirehose(t, native, nil, "PutRecord", one("new", []byte{0xaa}), 200)
		if _, err := db.ExecContext(t.Context(), "UPDATE aws_firehose_records SET admitted=0"); err != nil {
			t.Fatal(err)
		}
		// Pruning runs before admission, but final S3 acknowledgement runs after it.
		if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER hold_expired BEFORE DELETE ON aws_firehose_records
 WHEN OLD.payload=x'aa' AND NOT EXISTS(SELECT 1 FROM aws_firehose_records WHERE payload=x'bb') BEGIN SELECT RAISE(IGNORE); END`); err != nil {
			t.Fatal(err)
		}
		callFirehose(t, native, nil, "PutRecord", one("new", []byte{0xbb}), 500)
		if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
			t.Fatal("retired bytes became visible in S3", saved, err)
		}
		var retained []byte
		if err := db.QueryRowContext(t.Context(), "SELECT payload FROM aws_firehose_records").Scan(&retained); err != nil || !bytes.Equal(retained, []byte{0xaa}) {
			t.Fatal(retained, err)
		}
		if _, err := db.ExecContext(t.Context(), "DROP TRIGGER hold_expired"); err != nil {
			t.Fatal(err)
		}
		callFirehose(t, native, nil, "PutRecord", one("new", []byte{0xbb}), 200)
		if _, err := db.ExecContext(t.Context(), "DELETE FROM aws_firehose_records WHERE payload=x'bb'"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("sink refuses a mismatched publication key", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		dest := catalog.FirehoseDestination{Stream: "new", Region: region, RoleARN: role.Arn, Bucket: "versions-test"}
		bound, err := LocalFirehoseS3(t.Context(), tx, dest, "original", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LocalFirehoseS3(t.Context(), tx, bound, "original", &catalog.FirehoseOutput{Key: "unverified", Data: []byte("retained")}); err == nil {
			t.Fatal("published a different S3 key")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
			t.Fatal("published an unverified key", len(saved), err)
		}
	})
	for range 8192 / 32 {
		callFirehose(t, native, nil, "PutRecordBatch", batch(items), 200)
	}
	callFirehose(t, native, nil, "PutRecord", one("new", []byte("over")), 500)
	var count, size int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*),sum(length(payload)) FROM aws_firehose_records").Scan(&count, &size); err != nil || count != 8192 || size != 8192 {
		t.Fatalf("accepted buffer %d records/%d bytes: %v", count, size, err)
	}
	if saved, err := s3.Versions("versions-test"); err != nil || len(saved) != 0 {
		t.Fatal("buffer became visible", len(saved), err)
	}
	callFirehose(t, native, nil, "DeleteDeliveryStream", map[string]string{"DeliveryStreamName": "new"}, 200)
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records").Scan(&count); err != nil || count != 0 {
		t.Fatal("unreleased queue", count, err)
	}
	t.Run("32 MiB across streams", func(t *testing.T) {
		var names []string
		for i := 0; i < 8; i++ {
			name := fmt.Sprintf("byte-cap-%d", i)
			names = append(names, name)
			callFirehose(t, native, nil, "CreateDeliveryStream", create(name, role.Arn, "versions-test", map[string]any{"BufferingHints": map[string]int{"SizeInMBs": 5, "IntervalInSeconds": 900}}), 200)
			input := map[string]any{"DeliveryStreamName": name, "Records": []any{large, large}}
			for range 32 {
				callFirehose(t, native, nil, "PutRecordBatch", input, 200)
			}
		}
		callFirehose(t, native, nil, "PutRecord", one(names[0], []byte{1}), 500)
		if err := db.QueryRowContext(t.Context(), "SELECT count(*),sum(length(payload)) FROM aws_firehose_records").Scan(&count, &size); err != nil || size != 32<<20 || count != 512 {
			t.Fatal(size, count, err)
		}
		for _, name := range names {
			callFirehose(t, native, nil, "DeleteDeliveryStream", map[string]string{"DeliveryStreamName": name}, 200)
		}
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM aws_firehose_records").Scan(&count); err != nil || count != 0 {
			t.Fatal("byte quota cleanup", count, err)
		}
	})
	t.Run("empty official record", func(t *testing.T) {
		callFirehose(t, native, nil, "CreateDeliveryStream", create("empty", role.Arn, "versions-test", map[string]any{"BufferingHints": map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 0}}), 200)
		reply := callFirehose(t, native, nil, "PutRecord", one("empty", []byte{}), 200)
		if reply["RecordId"] == "" {
			t.Fatal(reply)
		}
		versions, err := s3.Versions("versions-test")
		if err != nil || len(versions) != 1 {
			t.Fatal(len(versions), err)
		}
		object, err := s3.Get("versions-test", versions[0].Key, "")
		if err != nil || len(object.Data) != 0 {
			t.Fatal("empty payload changed", err)
		}
	})
}

// Interrupt the worker after it has staged the S3 object and acknowledged its
// source rows, then start a fresh worker against the same queue.
func testFirehoseCanceledAcknowledgment(t *testing.T, engine *catalog.Engine, db *sql.DB, s3 *S3Store, role string, now time.Time) {
	t.Helper()
	const stream = "worker-commit-window"
	base := map[string]string{"DeliveryStreamName": stream}
	create := map[string]any{"DeliveryStreamName": stream, "ExtendedS3DestinationConfiguration": map[string]any{
		"RoleARN": role, "BucketARN": "arn:aws:s3:::versions-test", "Prefix": "logs/",
		"BufferingHints": map[string]int{"SizeInMBs": 1, "IntervalInSeconds": 900},
	}}
	callFirehose(t, engine, t.Context(), "CreateDeliveryStream", create, 200)
	defer callFirehose(t, engine, t.Context(), "DeleteDeliveryStream", base, 200)
	payload := []byte{0, 255, 4}
	request := map[string]any{"DeliveryStreamName": stream, "Record": map[string]any{"Data": payload}}
	ack := callFirehose(t, engine, t.Context(), "PutRecord", request, 200)
	id := ack["RecordId"].(string)
	if _, err := db.Exec("UPDATE aws_firehose_records SET admitted=? WHERE record_id=?", now.Add(-time.Hour).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	before, err := s3.Versions("versions-test")
	if err != nil {
		t.Fatal(err)
	}
	caller, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	ctx := billingCommitContext{Context: context.Background(), request: caller, gate: release}
	db.SetMaxOpenConns(1)
	connection, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	observed := false
	err = connection.Raw(func(raw any) error {
		return raw.(driver.Conn).Raw().Trace(sqlite3.TRACE_PROFILE, func(_ sqlite3.TraceEvent, statement, _ any) error {
			if !observed && statement.(*sqlite3.Stmt).SQL() == "DELETE FROM aws_firehose_records WHERE stream=?" {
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
	engine.RunFirehoseDelivery(ctx)
	if !observed || caller.Err() != context.Canceled {
		t.Fatal("worker did not reach its final acknowledgment", caller.Err())
	}
	var kept []byte
	if err := db.QueryRow("SELECT payload FROM aws_firehose_records WHERE record_id=?", id).Scan(&kept); err != nil || !bytes.Equal(kept, payload) {
		t.Fatal("buffer after shutdown", kept, err)
	}
	unchanged, err := s3.Versions("versions-test")
	if err != nil || len(unchanged) != len(before) {
		t.Fatal("canceled worker published an object", len(unchanged), err)
	}
	retry, stop := context.WithTimeout(t.Context(), 5*time.Second)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		engine.RunFirehoseDelivery(retry)
	}()
	defer func() { stop(); <-finished }()
	for {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM aws_firehose_records WHERE record_id=?", id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		select {
		case <-retry.Done():
			t.Fatal("replacement worker did not acknowledge the original record", retry.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	stop()
	<-finished
	versions, err := s3.Versions("versions-test")
	if err != nil || len(versions) != len(before)+1 {
		t.Fatal("versions after retry", len(versions), err)
	}
	for _, v := range versions {
		if strings.Contains(v.Key, id) {
			obj, err := s3.Get("versions-test", v.Key, v.ID)
			if err != nil || !bytes.Equal(obj.Data, payload) {
				t.Fatal("delivered bytes", obj.Data, err)
			}
			if _, err := s3.Delete("versions-test", v.Key, v.ID); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("replacement worker did not publish the original record ID")
}
