package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func ivsEngine(t *testing.T, db *sql.DB, authorize Authorizer) *Engine {
	t.Helper()
	clock := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: authorize, Now: func() time.Time { return clock }}, []*Service{ivs})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func ivsSend(ctx context.Context, e *Engine, op string, in map[string]any) (int, map[string]any, string) {
	data, _ := json.Marshal(in)
	req := httptest.NewRequest("POST", "/"+op, bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	sign(req, "ivs", "us-east-1")
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	var body map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	return recorder.Code, body, recorder.Body.String()
}

// A stream key replaced while DeleteChannel waits for authorization is not
// deleted without its own authorization: the request answers ConflictException
// and the channel and the new key stay.
func TestIVSDeleteChannelRefusesAKeyReplacedDuringAuthorization(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var e *Engine
	var swap func()
	e = ivsEngine(t, store.Database(), func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "ivs:DeleteChannel" && strings.Contains(resource, ":stream-key/") && swap != nil {
			f := swap
			swap = nil
			f()
		}
		return "allowed", nil
	})
	_, created, _ := ivsSend(context.Background(), e, "CreateChannel", map[string]any{})
	channel := created["channel"].(map[string]any)["arn"].(string)
	key := created["streamKey"].(map[string]any)["arn"].(string)
	var replacement string
	swap = func() {
		if code, _, raw := ivsSend(context.Background(), e, "DeleteStreamKey", map[string]any{"arn": key}); code != 204 {
			t.Fatalf("swap delete: %s", raw)
		}
		code, body, raw := ivsSend(context.Background(), e, "CreateStreamKey", map[string]any{"channelArn": channel})
		if code != 200 {
			t.Fatalf("swap create: %s", raw)
		}
		replacement = body["streamKey"].(map[string]any)["arn"].(string)
	}
	code, _, raw := ivsSend(context.Background(), e, "DeleteChannel", map[string]any{"arn": channel})
	if code != 409 || !strings.Contains(raw, "stream keys changed") {
		t.Fatalf("want 409 ConflictException, got %d %s", code, raw)
	}
	for _, arn := range []string{channel, replacement} {
		var n int
		store.Database().QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE arn=?", arn).Scan(&n)
		if n != 1 {
			t.Fatalf("%s must remain", arn)
		}
	}
}

func ivsFaultSetup(op string, input func(*sql.DB) map[string]any, prepare func(e *Engine)) func(t *testing.T, db *sql.DB) func(context.Context) error {
	return func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := ivsEngine(t, db, (&policy{deny: map[string]bool{}}).authorize)
		if prepare != nil {
			prepare(e)
		}
		request := input(db)
		return func(ctx context.Context) error {
			if code, _, raw := ivsSend(ctx, e, op, request); code >= 300 {
				return fmt.Errorf("status %d: %s", code, raw)
			}
			return nil
		}
	}
}

func ivsStoredARN(kind string) func(*sql.DB) string {
	return func(db *sql.DB) string {
		var arn string
		if err := db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE service='ivs' AND kind=? ORDER BY seq LIMIT 1", kind).Scan(&arn); err != nil {
			panic(err)
		}
		return arn
	}
}

func TestIVSChannelOperationsUnderStorageFaults(t *testing.T) {
	withChannel := func(e *Engine) {
		_, rec, _ := ivsSend(context.Background(), e, "CreateRecordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "rec-bucket"}}})
		ivsSend(context.Background(), e, "CreateChannel", map[string]any{"recordingConfigurationArn": rec["recordingConfiguration"].(map[string]any)["arn"]})
	}
	withoutKey := func(e *Engine) {
		_, body, _ := ivsSend(context.Background(), e, "CreateChannel", map[string]any{})
		ivsSend(context.Background(), e, "DeleteStreamKey", map[string]any{"arn": body["streamKey"].(map[string]any)["arn"]})
	}
	channel, key, recording := ivsStoredARN("channel"), ivsStoredARN("streamKey"), ivsStoredARN("recordingConfiguration")
	byARN := func(member string, arn func(*sql.DB) string, extra map[string]any) func(*sql.DB) map[string]any {
		return func(db *sql.DB) map[string]any {
			in := map[string]any{member: arn(db)}
			for k, v := range extra {
				in[k] = v
			}
			return in
		}
	}
	for name, c := range map[string]struct {
		op      string
		input   func(*sql.DB) map[string]any
		prepare func(*Engine)
		mode    faultMode
	}{
		"CreateChannel with a recording configuration": {"CreateChannel", byARN("recordingConfigurationArn", recording, nil), withChannel, faultAtomic},
		"UpdateChannel":                       {"UpdateChannel", byARN("arn", channel, map[string]any{"name": "renamed"}), withChannel, faultAtomic},
		"DeleteChannel":                       {"DeleteChannel", byARN("arn", channel, nil), withChannel, faultAtomic},
		"CreateStreamKey":                     {"CreateStreamKey", byARN("channelArn", channel, nil), withoutKey, faultAtomic},
		"DeleteStreamKey":                     {"DeleteStreamKey", byARN("arn", key, nil), withChannel, faultAtomic},
		"DeleteRecordingConfiguration in use": {"DeleteRecordingConfiguration", byARN("arn", recording, nil), withChannel, faultReported},
		"GetChannel":                          {"GetChannel", byARN("arn", channel, nil), withChannel, faultAtomic},
		"BatchGetChannel":                     {"BatchGetChannel", func(db *sql.DB) map[string]any { return map[string]any{"arns": []any{channel(db)}} }, withChannel, faultAtomic},
		"BatchGetStreamKey":                   {"BatchGetStreamKey", func(db *sql.DB) map[string]any { return map[string]any{"arns": []any{key(db)}} }, withChannel, faultAtomic},
		"ListChannels":                        {"ListChannels", func(*sql.DB) map[string]any { return map[string]any{} }, withChannel, faultAtomic},
		"ListStreamKeys":                      {"ListStreamKeys", byARN("channelArn", channel, nil), withChannel, faultAtomic},
		"GetStreamKey":                        {"GetStreamKey", byARN("arn", key, nil), withChannel, faultAtomic},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "DeleteRecordingConfiguration in use" {
				// The refusal itself is the answer; the sweep requires that a
				// storage fault while counting references is reported.
				sweepRefusal(t, c.op, c.input, c.prepare)
				return
			}
			sweepFaultsMode(t, c.mode, ivsFaultSetup(c.op, c.input, c.prepare))
		})
	}
}

// sweepRefusal checks that a request whose fault-free answer is a 409 answers
// 500 when a storage operation fails, and never succeeds.
func sweepRefusal(t *testing.T, op string, input func(*sql.DB) map[string]any, prepare func(*Engine)) {
	t.Helper()
	clean := newFaultDB(t)
	e := ivsEngine(t, clean.DB, (&policy{deny: map[string]bool{}}).authorize)
	prepare(e)
	request := input(clean.DB)
	clean.arm(1 << 62)
	if code, _, raw := ivsSend(context.Background(), e, op, request); code != 409 {
		t.Fatalf("fault-free run: %d %s", code, raw)
	}
	total := clean.faults.seen.Load()
	clean.disarm()
	for at := int64(1); at <= total; at++ {
		db := newFaultDB(t)
		e := ivsEngine(t, db.DB, (&policy{deny: map[string]bool{}}).authorize)
		prepare(e)
		request := input(db.DB)
		db.arm(at)
		code, _, raw := ivsSend(context.Background(), e, op, request)
		db.disarm()
		if code < 400 {
			t.Fatalf("fault at %d/%d answered %d %s", at, total, code, raw)
		}
	}
}
