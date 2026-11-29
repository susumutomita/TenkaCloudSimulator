package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

// The original HTTP request is already canceled, even when database/sql's
// derived transaction context has not received its asynchronously relayed signal.
type cloudMapLateNotification struct {
	context.Context
	request context.Context
	release <-chan struct{}
}

func (c cloudMapLateNotification) Done() <-chan struct{} { return c.request.Done() }
func (c cloudMapLateNotification) Err() error            { return c.request.Err() }
func (c cloudMapLateNotification) AfterFunc(fn func()) func() bool {
	return context.AfterFunc(c.request, func() { <-c.release; fn() })
}

func TestCloudMapCancellationAtLastSQLiteWrite(t *testing.T) {
	for _, op := range []string{"CreateHttpNamespace", "RegisterInstance", "DeregisterInstance", "TagResource", "UntagResource"} {
		t.Run(op, func(t *testing.T) {
			c := newCloudMapFixture(t)
			c.db.SetMaxOpenConns(1)
			svc := c.ok("GetService", map[string]any{"Id": c.service})["Service"].(map[string]any)
			input := c.register("cancel-me", "one-attempt")
			event := "INSERT ON aws_cloudmap_receipts"
			switch op {
			case "CreateHttpNamespace":
				input = map[string]any{"Name": "cancel-test", "CreatorRequestId": "op-attempt"}
			case "DeregisterInstance":
				c.ok("RegisterInstance", input)
				input = map[string]any{"ServiceId": c.service, "InstanceId": "cancel-me"}
				event = "INSERT ON aws_cloudmap_operations"
			case "TagResource", "UntagResource":
				input = map[string]any{"ResourceARN": svc["Arn"], "Tags": []any{map[string]any{"Key": "note", "Value": "original"}}}
				if op == "UntagResource" {
					c.ok("TagResource", input)
					input = map[string]any{"ResourceARN": svc["Arn"], "TagKeys": []any{"note"}}
				}
				event = "UPDATE ON aws_catalog_resources"
			}
			var seq int
			var name, statePath string
			if err := c.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &statePath); err != nil {
				t.Fatal(err)
			}
			// Read a fresh independent connection so failed operations cannot hide
			// behind an in-memory view. dump includes all rows, counters and receipts.
			frame := func() string {
				u := url.URL{Scheme: "file", Path: statePath, RawQuery: "mode=ro"}
				observer, err := sql.Open("sqlite3", u.String())
				if err != nil {
					t.Fatal(err)
				}
				defer observer.Close()
				return (&faultDB{DB: observer, faults: &faultCounter{}}).dump(t)
			}
			before := frame()
			source, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			parent := cloudMapLateNotification{Context: context.Background(), request: source, release: release}
			conn, err := c.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cloudmap_cancel_at_final_write", 0, 0, func(r sqlite3.Context, _ ...sqlite3.Value) { calls++; cancel(); r.ResultNull() })
			})
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER cloudmap_cancel AFTER "+event+" BEGIN SELECT cloudmap_cancel_at_final_write(); END")
			}
			closeErr := conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(parent, "POST", "/", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			req.Header.Set("X-Amz-Target", "Route53AutoNaming_v20170314."+op)
			sign(req, "servicediscovery", "us-east-1")
			r := c.do(req)
			if calls != 1 || source.Err() != context.Canceled {
				t.Fatalf("physical interruption did not fire: calls=%d, error=%v", calls, source.Err())
			}
			if r.status < 400 {
				t.Errorf("returned HTTP %d after the caller canceled at the final write", r.status)
			}
			if got := frame(); got != before {
				t.Fatalf("canceled %s changed its persisted SQLite state", op)
			}
			c.exec("DROP TRIGGER cloudmap_cancel")
			c.ok(op, input)
			if frame() == before {
				t.Fatal("fresh request did not change durable state")
			}
		})
	}
}
