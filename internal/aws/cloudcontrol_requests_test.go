package aws

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCloudControlPendingWorkCommitsWithProgress(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "work.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db := host.Database()
	ssm, err := NewParameterStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewStackStore(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	blocked := ""
	snapshot := func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if action == blocked {
				return "explicitDeny"
			}
			return "allowed"
		}, nil
	}
	newStore := func() *CloudControl {
		t.Helper()
		c, err := NewCloudControl(db, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := newStore()
	const p, region, id = "operator", "us-east-1", "/prepared"
	params := map[string]any{"TypeName": cloudControlParameterType, "ClientToken": "token-for-create", "DesiredState": `{"Name":"/prepared","Type":"String","Value":"saved"}`}
	call := func(principal, where, op string, input map[string]any) map[string]any {
		t.Helper()
		r, code, err := c.InvokeCloudControl(ctx, principal, where, op, input)
		if err != nil {
			t.Fatalf("%s returned %s, %v", op, code, err)
		}
		return r
	}
	pending := call(p, region, "CreateResource", params)["ProgressEvent"].(map[string]any)
	token := pending["RequestToken"].(string)
	if token == params["ClientToken"] || pending["OperationStatus"] != "PENDING" {
		t.Fatal(pending)
	}
	if _, err := ssm.Get(region, id); err == nil {
		t.Fatal("pending work already mutated SSM")
	}
	if got := call(p, region, "CreateResource", params)["ProgressEvent"].(map[string]any); got["RequestToken"] != token {
		t.Fatal(got)
	}
	for _, scope := range [][2]string{{"other", region}, {p, "ap-northeast-1"}} {
		_, code, _ := c.InvokeCloudControl(ctx, scope[0], scope[1], "GetResourceRequestStatus", map[string]any{"RequestToken": token})
		if code != "RequestTokenNotFoundException" {
			t.Fatalf("exposed request to %v: %s", scope, code)
		}
	}
	c = newStore()
	// Real failure between the native parameter write and its completion record.
	if _, err := db.Exec(`CREATE TRIGGER fail_after_parameter BEFORE UPDATE OF status ON aws_cloudcontrol_requests WHEN NEW.status='SUCCESS' BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := runNextControlRequest(ctx, c); err == nil {
		t.Fatal("lost final outcome")
	}
	if _, err := ssm.Get(region, id); err == nil {
		t.Fatal("parameter survived failed progress commit")
	}
	readEvent := func(key string) map[string]any {
		return call(p, region, "GetResourceRequestStatus", map[string]any{"RequestToken": key})["ProgressEvent"].(map[string]any)
	}
	if readEvent(token)["OperationStatus"] != "PENDING" {
		t.Fatal(readEvent(token))
	}
	if _, err := db.Exec("DROP TRIGGER fail_after_parameter"); err != nil {
		t.Fatal(err)
	}
	if ok, err := runNextControlRequest(ctx, c); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got := readEvent(token); got["OperationStatus"] != "SUCCESS" || got["Identifier"] != id {
		t.Fatal(got)
	}
	if got, err := ssm.Get(region, id); err != nil || got.Value != "saved" || got.Version != 1 {
		t.Fatal(got, err)
	}
	if got := call(p, region, "CreateResource", params)["ProgressEvent"].(map[string]any); got["RequestToken"] != token || got["OperationStatus"] != "SUCCESS" {
		t.Fatal(got)
	}
	params["DesiredState"] = `{"Name":"/prepared","Type":"String","Value":"another"}`
	if _, code, _ := c.InvokeCloudControl(ctx, p, region, "CreateResource", params); code != "ClientTokenConflictException" {
		t.Fatal(code)
	}
	del := map[string]any{"TypeName": cloudControlParameterType, "Identifier": id, "ClientToken": "first-delete"}
	token2 := call(p, region, "DeleteResource", del)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	blocked = "ssm:DeleteParameter"
	if _, err := runNextControlRequest(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := readEvent(token2); got["OperationStatus"] != "FAILED" || got["ErrorCode"] != "AccessDenied" {
		t.Fatal(got)
	}
	if _, err := ssm.Get(region, id); err != nil {
		t.Fatal("revoked action deleted the parameter", err)
	}
	blocked = ""
	del["ClientToken"] = "second-delete"
	token3 := call(p, region, "DeleteResource", del)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	if got := call(p, region, "CancelResourceRequest", map[string]any{"RequestToken": token3})["ProgressEvent"].(map[string]any); got["OperationStatus"] != "CANCEL_COMPLETE" {
		t.Fatal(got)
	}
	if ok, err := runNextControlRequest(ctx, c); ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, code, _ := c.InvokeCloudControl(ctx, p, region, "CancelResourceRequest", map[string]any{"RequestToken": token}); code != "ConcurrentModificationException" {
		t.Fatal(code)
	}
	rows := call(p, region, "ListResourceRequests", map[string]any{"MaxResults": 1, "ResourceRequestStatusFilter": map[string]any{"Operations": []string{"DELETE"}}})
	cursor := rows["NextToken"].(string)
	for _, f := range []map[string]any{{"NextToken": cursor}, {"NextToken": cursor, "ResourceRequestStatusFilter": map[string]any{"Operations": []string{"CREATE"}}}} {
		if _, code, _ := c.InvokeCloudControl(ctx, p, region, "ListResourceRequests", f); code != "InvalidRequestException" {
			t.Fatal(code)
		}
	}
	if _, err := ssm.Get(region, id); err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(8 * 24 * time.Hour)
	c.now = func() time.Time { return expiry }
	if _, code, _ := c.InvokeCloudControl(ctx, p, region, "GetResourceRequestStatus", map[string]any{"RequestToken": token}); code != "RequestTokenNotFoundException" {
		t.Fatal(code)
	}
	del["ClientToken"] = "first-delete"
	next := call(p, region, "DeleteResource", del)["ProgressEvent"].(map[string]any)
	if next["RequestToken"] == token2 {
		t.Fatal("expired client token reused its old operation")
	}
	if ok, err := runNextControlRequest(ctx, c); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_ssm_parameters").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM aws_cloudcontrol_requests WHERE document!=''").Scan(&n); err != nil || n != 0 {
		t.Fatal("terminal records retained submitted values", n, err)
	}
}

func TestCloudControlWorkerReturnsOnShutdown(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "shutdown.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db := host.Database()
	ids := core.NewIdentities(host)
	c, err := NewCloudControl(db, ids.DecisionSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker continued after shutdown")
	}
	if _, err := runNextControlRequest(ctx, c); !errors.Is(err, context.Canceled) && !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
}

func runNextControlRequest(ctx context.Context, c *CloudControl) (bool, error) {
	events, err := c.pending(ctx)
	if err != nil || len(events) == 0 {
		return false, err
	}
	return true, c.complete(ctx, events[0])
}

func TestCloudControlDispatchDeadlineAndFairRetry(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "fair.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db := host.Database()
	ssm, err := NewParameterStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewStackStore(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snapshot := func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	now := time.Unix(1000, 0)
	open := func() *CloudControl {
		t.Helper()
		c, err := NewCloudControl(db, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		c.now = func() time.Time { return now }
		return c
	}
	c := open()
	const principal, region = "operator", "us-east-1"
	for _, name := range []string{"blocked", "second", "cancel"} {
		desired := `{"Name":"` + name + `","Type":"String","Value":"stored"}`
		event, err := c.submit(ctx, principal, region, "CREATE", name, desired, name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "cancel" {
			got, err := c.event(ctx, principal, region, event.token, true)
			if err != nil || got.status != "CANCEL_COMPLETE" {
				t.Fatal(got, err)
			}
		}
	}
	c = open()
	now = now.Add(controlDispatchDelay - time.Millisecond)
	if delay := c.dispatch(ctx); delay != time.Millisecond {
		t.Fatalf("before deadline: %v", delay)
	}
	if _, err := ssm.Get(region, "second"); err == nil {
		t.Fatal("native work started early")
	}
	if _, err := db.Exec(`CREATE TRIGGER block_first BEFORE UPDATE OF status ON aws_cloudcontrol_requests WHEN NEW.identifier='blocked' AND NEW.status='SUCCESS' BEGIN SELECT RAISE(ABORT,'fail first'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Millisecond)
	if delay := c.dispatch(ctx); delay != time.Second {
		t.Fatal("retry delay", delay)
	}
	if v, err := ssm.Get(region, "second"); err != nil || v.Version != 1 {
		t.Fatal(v, err)
	}
	for _, name := range []string{"blocked", "cancel"} {
		if _, err := ssm.Get(region, name); err == nil {
			t.Fatalf("%s was published", name)
		}
	}
	if _, err := db.Exec("DROP TRIGGER block_first"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if delay := c.dispatch(ctx); delay >= 0 {
		t.Fatal("unexpected pending work", delay)
	}
	if v, err := ssm.Get(region, "blocked"); err != nil || v.Version != 1 {
		t.Fatal(v, err)
	}
}

func TestCloudControlPaginationTokensUseTheOfficialWireAlphabet(t *testing.T) {
	now := time.Unix(1000, 0)
	c := &CloudControl{pageKey: []byte("fixed pagination test key"), now: func() time.Time { return now }}
	cursor := controlCursor{Region: "us-east-1", Principal: "user", Operation: "ListResourceRequests", After: "a", Until: now.Add(time.Minute).UnixMilli()}
	token := c.signCursor(cursor)
	wire := regexp.MustCompile(`^[-A-Za-z0-9+/=]+$`)
	if len(token) > 2048 || !wire.MatchString(token) || !strings.ContainsAny(token, "+/") {
		t.Fatal("expected an opaque modeled token with a non-alphanumeric base64 digit", token)
	}
	if got, err := c.cursorAfter(token, cursor); err != nil || got != cursor.After {
		t.Fatal(got, err)
	}
	now = now.Add(time.Minute)
	if _, err := c.cursorAfter(token, cursor); err == nil {
		t.Fatal("cursor survived its expiry")
	}
}
