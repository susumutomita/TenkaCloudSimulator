package aws

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// An interrupted native operation must not leave an SSM version without its
// Cloud Control progress event, or expose a successful API response.
func TestCloudControlStorageFailuresPreserveRequestAndParameter(t *testing.T) {
	const region, owner, name = "us-east-1", "operator", "/faults/value"
	const desired = `{"Name":"/faults/value","Type":"String","Value":"saved"}`
	for _, stage := range []string{"Submit", "Replay", "GetStatus", "Cancel", "Create", "Update", "Delete", "GetResource", "ListResources", "ListResourceRequests"} {
		t.Run(stage, func(t *testing.T) {
			sweepStorageFaults(t, true, func(t *testing.T, db *sql.DB) func(context.Context) error {
				const doc = `[{"op":"test","path":"/Value","value":"existing"},{"op":"replace","path":"/Value","value":"new"}]`
				faultStacks(t, db)
				c, err := NewCloudControl(db, func(context.Context, string) (func(string, string) string, error) {
					return func(string, string) string { return "allowed" }, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx := context.Background()
				verb, payload := "CREATE", desired
				switch stage {
				case "Update", "Delete", "GetResource", "ListResources":
					ssm, err := NewParameterStore(db)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = ssm.Put(region, name, "String", "existing", nil, false); err != nil {
						t.Fatal(err)
					}
					if stage == "Update" {
						verb, payload = "UPDATE", doc
					} else if stage == "Delete" {
						verb, payload = "DELETE", ""
					}
				}
				var pending controlEvent
				if stage != "Submit" {
					pending, err = c.submit(ctx, owner, region, verb, name, payload, "client")
					if err != nil {
						t.Fatal(err)
					}
				}
				return func(ctx context.Context) error {
					switch stage {
					case "Submit", "Replay":
						result, err := c.submit(ctx, owner, region, verb, name, payload, "client")
						if err == nil && (result.status != "PENDING" || stage == "Replay" && result.token != pending.token) {
							t.Fatal(result)
						}
						return err
					case "GetStatus", "Cancel":
						_, err := c.event(ctx, owner, region, pending.token, stage == "Cancel")
						return err
					case "Create", "Update", "Delete":
						return c.complete(ctx, pending)
					default:
						input := map[string]any{}
						if stage != "ListResourceRequests" {
							input["TypeName"] = cloudControlParameterType
						}
						if stage == "GetResource" {
							input["Identifier"] = name
						}
						result, code, err := c.InvokeCloudControl(ctx, owner, region, stage, input)
						if err != nil && (result != nil || code != "") {
							t.Fatalf("%s returned business success or business error on storage failure: %v %s %v", stage, result, code, err)
						}
						return err
					}
				}
			})
		})
	}
}

func TestCloudControlFullQueueRetainsReplayAndReleasesExpiredReceipts(t *testing.T) {
	db := newFaultDB(t)
	c, err := NewCloudControl(db.DB, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1200, 0)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	const region, owner, name = "us-east-1", "operator", "demo"
	first, err := c.submit(ctx, owner, region, "DELETE", name, "", "first")
	if err != nil {
		t.Fatal(err)
	}
	// Fill the remaining persisted history with genuine terminal rows, at
	// the same timestamps and retention bounds as the regular store.
	_, err = db.Exec(`WITH RECURSIVE history(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM history WHERE i < ?)
		INSERT INTO aws_cloudcontrol_requests(token,region,principal,operation,identifier,document,fingerprint,submitted,modified,status)
		SELECT 'history-' || i,?,?,'DELETE',?,'','old',?,?,'SUCCESS' FROM history`, controlMaxRequests-1, region, owner, name, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.submit(ctx, owner, region, "DELETE", name, "", "first")
	if err != nil || got.token != first.token {
		t.Fatal(got, err)
	}
	_, err = c.submit(ctx, owner, region, "DELETE", name, "", "second")
	if refusal, ok := err.(cloudControlError); !ok || refusal.code != "ServiceLimitExceededException" {
		t.Fatal(err)
	}
	now = now.Add(controlEventRetention)
	got, err = c.submit(ctx, owner, region, "DELETE", name, "", "second")
	if err != nil || got.token == first.token {
		t.Fatal(got, err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM aws_cloudcontrol_requests").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}

func TestCloudControlRejectedRequestsNeverEnterNativeWork(t *testing.T) {
	db := newFaultDB(t)
	ctx := context.Background()
	const owner, region = "participant", "us-east-1"
	const desired = `{"Name":"kept","Type":"String","Value":"original"}`
	var denied string
	var snapshotFailure error
	empty := false
	snapshot := func(context.Context, string) (func(string, string) string, error) {
		if snapshotFailure != nil || empty {
			return nil, snapshotFailure
		}
		return func(action, resource string) string {
			if action == denied {
				return "explicitDeny"
			}
			return "allowed"
		}, nil
	}
	c, err := NewCloudControl(db.DB, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		op         string
		in         map[string]any
		deny, code string
	}{
		{"GetResource", map[string]any{"TypeName": "AWS::SSM::Document", "Identifier": "kept"}, "", "TypeNotFoundException"},
		{"CreateResource", map[string]any{"RoleArn": "arn:aws:iam::000000000000:role/example", "DesiredState": desired}, "", "InvalidRequestException"},
		{"ListResources", map[string]any{"TypeVersionId": "v2"}, "", "InvalidRequestException"},
		{"ListResources", map[string]any{"ResourceModel": "{}"}, "", "InvalidRequestException"},
		{"CreateResource", map[string]any{"DesiredState": "{}"}, "", "InvalidRequestException"},
		{"GetResource", map[string]any{"Identifier": "/aws/forbidden"}, "", "InvalidRequestException"},
		{"UpdateResource", map[string]any{"Identifier": "kept", "PatchDocument": `[{"op":"replace","path":"/Name","value":"new"}]`}, "", "NotUpdatableException"},
		{"UpdateResource", map[string]any{"Identifier": "kept", "PatchDocument": "[]"}, "", "InvalidRequestException"},
		{"ListResources", map[string]any{}, "ssm:DescribeParameters", "AccessDeniedException"},
		{"GetResource", map[string]any{"Identifier": "kept"}, "ssm:ListTagsForResource", "AccessDeniedException"},
		{"CreateResource", map[string]any{"DesiredState": desired}, "ssm:PutParameter", "AccessDeniedException"},
		{"ListResourceRequests", map[string]any{}, "cloudformation:ListResourceRequests", "AccessDeniedException"},
		{"ListResourceRequests", map[string]any{"MaxResults": 101}, "", "InvalidRequestException"},
		{"ListResources", map[string]any{"MaxResults": 0}, "", "InvalidRequestException"},
		{"ListResourceRequests", map[string]any{"ResourceRequestStatusFilter": map[string]any{"Operations": []string{"READ"}}}, "", "InvalidRequestException"},
		{"ListResourceRequests", map[string]any{"ResourceRequestStatusFilter": map[string]any{"OperationStatuses": []string{"DONE"}}}, "", "InvalidRequestException"},
		{"ListResourceRequests", map[string]any{"ResourceRequestStatusFilter": map[string]any{"Unrecognized": []string{"PENDING"}}}, "", "InvalidRequestException"},
	}
	for _, tc := range cases {
		denied = tc.deny
		out, code, err := c.InvokeCloudControl(ctx, owner, region, tc.op, tc.in)
		if out != nil || err == nil || code != tc.code {
			t.Fatalf("%s %#v: result=%v, code=%s, err=%v", tc.op, tc.in, out, code, err)
		}
	}
	denied = ""
	for _, phase := range []string{"error", "missing"} {
		if phase == "error" {
			snapshotFailure = errInjectedStorage
		} else {
			snapshotFailure = nil
			empty = true
		}
		out, code, err := c.InvokeCloudControl(ctx, owner, region, "CreateResource", map[string]any{"DesiredState": desired})
		if err == nil || code != "" || out != nil {
			t.Fatal(phase, out, code, err)
		}
	}
	if n, err := c.pending(ctx); err != nil || len(n) != 0 {
		t.Fatal(n, err)
	}
}

func TestCloudControlWorkerRechecksPolicyAndReportsNativeRefusals(t *testing.T) {
	db := newFaultDB(t)
	faultStacks(t, db.DB)
	ctx := context.Background()
	const owner, region = "operator", "us-east-1"
	const desired = `{"Name":"exists","Type":"String","Value":"new"}`
	ssm, err := NewParameterStore(db.DB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ssm.Put(region, "exists", "String", "old", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = ssm.Put(region, "list", "StringList", "a,b", nil, false); err != nil {
		t.Fatal(err)
	}
	denied := ""
	paused := false
	c, err := NewCloudControl(db.DB, func(context.Context, string) (func(string, string) string, error) {
		if paused {
			return nil, errInjectedStorage
		}
		return func(action, resource string) string {
			if denied == action {
				return "explicitDeny"
			}
			return "allowed"
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, code, err := c.InvokeCloudControl(ctx, owner, region, "GetResource", map[string]any{"Identifier": "list"}); got != nil || code != "UnsupportedActionException" || err == nil {
		t.Fatal(got, code, err)
	}
	for _, tc := range []struct{ verb, name, doc, deny, code string }{
		{"CREATE", "exists", desired, "", "AlreadyExists"},
		{"UPDATE", "missing", `[{"op":"replace","path":"/Value","value":"new"}]`, "", "NotFound"},
		{"DELETE", "exists", "", "cloudformation:DeleteResource", "AccessDenied"},
		{"UPDATE", "exists", `[{"op":"test","path":"/Value","value":"other"}]`, "", "InvalidRequest"},
	} {
		e, err := c.submit(ctx, owner, region, tc.verb, tc.name, tc.doc, "")
		if err != nil {
			t.Fatal(err)
		}
		paused = true
		if err = c.complete(ctx, e); err == nil {
			t.Fatal("policy service failure acknowledged")
		}
		stored, err := c.event(ctx, owner, region, e.token, false)
		if err != nil || stored.status != "PENDING" {
			t.Fatal(stored, err)
		}
		paused = false
		denied = tc.deny
		if err = c.complete(ctx, e); err != nil {
			t.Fatal(err)
		}
		ended, err := c.event(ctx, owner, region, e.token, false)
		if err != nil || ended.status != "FAILED" || ended.code != tc.code {
			t.Fatal(ended, err)
		}
		// A stale pending snapshot cannot publish the same event twice.
		if err = c.complete(ctx, e); err != nil {
			t.Fatal(err)
		}
		denied = ""
	}
	original, err := ssm.Get(region, "exists")
	if err != nil || original.Value != "old" || original.Version != 1 {
		t.Fatal(original, err)
	}
	// Exhaust the real SSM row bound without exhausting Cloud Control request history.
	_, err = db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<998)
		INSERT INTO aws_ssm_parameters SELECT ?,'row-'||i,'String','value','',1,0 FROM n`, region)
	if err != nil {
		t.Fatal(err)
	}
	e, err := c.submit(ctx, owner, region, "CREATE", "overflow", `{"Name":"overflow","Type":"String","Value":"x"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = c.complete(ctx, e); err != nil {
		t.Fatal(err)
	}
	final, err := c.event(ctx, owner, region, e.token, false)
	if err != nil || final.code != "ServiceLimitExceeded" || final.status != "FAILED" {
		t.Fatal(final, err)
	}
}

// SQLite can see a physical write after the request has ended but before
// database/sql receives its asynchronous cancellation notification.
type cloudControlDelayedCancel struct {
	context.Context
	request context.Context
	deliver <-chan struct{}
}

func (c cloudControlDelayedCancel) Done() <-chan struct{} { return c.request.Done() }
func (c cloudControlDelayedCancel) Err() error            { return c.request.Err() }
func (c cloudControlDelayedCancel) AfterFunc(fn func()) func() bool {
	return context.AfterFunc(c.request, func() { <-c.deliver; fn() })
}

func TestCloudControlCanceledSourceNeverPublishesAParameterTransaction(t *testing.T) {
	const region, owner, name = "us-east-1", "operator", "after-write"
	const document = `{"Name":"after-write","Type":"String","Value":"accepted"}`
	for _, stage := range []string{"admit", "cancel", "complete", "native put"} {
		t.Run(stage, func(t *testing.T) {
			host, err := core.New(filepath.Join(t.TempDir(), "physical.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			db := host.Database()
			db.SetMaxOpenConns(1)
			ssm, err := NewParameterStore(db)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = NewStackStore(db); err != nil {
				t.Fatal(err)
			}
			c, err := NewCloudControl(db, func(context.Context, string) (func(string, string) string, error) {
				return func(string, string) string { return "allowed" }, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			var pending controlEvent
			if stage == "cancel" || stage == "complete" {
				pending, err = c.submit(ctx, owner, region, "CREATE", name, document, "one")
				if err != nil {
					t.Fatal(err)
				}
			}
			source, stop := context.WithCancel(ctx)
			defer stop()
			deliver := make(chan struct{})
			defer close(deliver)
			delayed := cloudControlDelayedCancel{Context: ctx, request: source, deliver: deliver}
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cancel_parameter_request", 0, 0, func(fn sqlite3.Context, _ ...sqlite3.Value) { calls++; stop(); fn.ResultNull() })
			})
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			point := map[string]string{"admit": "AFTER INSERT ON aws_cloudcontrol_requests", "cancel": "AFTER UPDATE OF status ON aws_cloudcontrol_requests", "complete": "AFTER UPDATE OF status ON aws_cloudcontrol_requests", "native put": "AFTER INSERT ON aws_ssm_parameters"}[stage]
			if _, err = db.Exec("CREATE TEMP TRIGGER witness " + point + " BEGIN SELECT cancel_parameter_request(); END"); err != nil {
				t.Fatal(err)
			}
			request := func(ctx context.Context) error {
				switch stage {
				case "admit":
					_, err := c.submit(ctx, owner, region, "CREATE", name, document, "one")
					return err
				case "cancel":
					_, err := c.event(ctx, owner, region, pending.token, true)
					return err
				case "complete":
					return c.complete(ctx, pending)
				default:
					_, err := ssm.PutContext(ctx, region, name, "String", "accepted", nil, false)
					return err
				}
			}
			err = request(delayed)
			if calls != 1 || !errors.Is(err, context.Canceled) {
				t.Fatalf("physical writes=%d; canceled request returned %v", calls, err)
			}
			if _, err := ssm.Get(region, name); err == nil {
				t.Fatal("canceled native value is visible")
			}
			rows, err := c.pending(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if (stage == "admit" || stage == "native put") && len(rows) != 0 {
				t.Fatalf("canceled operation queued %+v", rows)
			}
			if pending.token != "" && (len(rows) != 1 || rows[0].token != pending.token) {
				t.Fatal("lost original pending request", rows)
			}
			if _, err = db.Exec("DROP TRIGGER witness"); err != nil {
				t.Fatal(err)
			}
			if err = request(ctx); err != nil {
				t.Fatal("explicit retry", err)
			}
			if stage == "complete" || stage == "native put" {
				p, err := ssm.Get(region, name)
				if err != nil || p.Version != 1 || p.Value != "accepted" {
					t.Fatal(p, err)
				}
			}
		})
	}
}
