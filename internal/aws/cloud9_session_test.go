package aws

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCloud9IssuedSessionRequiresCurrentRoleGeneration(t *testing.T) {
	store, _ := s3TestState(t)
	roles, err := NewIAMRoleStore(store.Database())
	if err != nil {
		t.Fatal(err)
	}
	authority := NewSTSAuthority("local-only")
	now := time.Now()
	authority.now = func() time.Time { return now }
	ctx := context.Background()
	create := func() IAMRole {
		t.Helper()
		r, err := roles.Create(ctx, "MemberRole", lambdaServiceTrust, "", 3600)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	role := create()
	issue := func(role IAMRole) {
		t.Helper()
		_, err := authority.Issue(STSSessionRequest{Principal: role.RoleName, RoleARN: role.Arn, RoleID: role.RoleID, SessionName: "sharing", Duration: 15 * time.Minute,
			Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) { return core.Policy{}, nil }})
		if err != nil {
			t.Fatal(err)
		}
	}
	arn := "arn:aws:sts::000000000000:assumed-role/MemberRole/sharing"
	resolve := func(a *STSAuthority, target, arn string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/", nil)
		req.Header.Set("X-Amz-Target", "AWSCloud9WorkspaceManagementService."+target)
		req = a.WithCloud9SessionLookup(req)
		if _, ok := STSAuthorityFromContext(req.Context()); ok {
			t.Fatal("lookup must not grant issuance authority")
		}
		tx, err := store.Database().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		id, err := Cloud9SessionUserID(req.Context(), tx, arn)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const op = "CreateEnvironmentMembership"
	if got := resolve(authority, op, arn); got != "" {
		t.Fatal(got)
	}
	issue(role)
	if got := resolve(authority, op, arn); got != role.RoleID+":sharing" {
		t.Fatal(got)
	}
	if got := resolve(NewSTSAuthority("other"), op, arn); got != "" {
		t.Fatal(got)
	}
	if got := resolve(authority, "UpdateEnvironmentMembership", arn); got != "" {
		t.Fatal(got)
	}
	if err := roles.Delete(ctx, role.RoleName); err != nil {
		t.Fatal(err)
	}
	if got := resolve(authority, op, arn); got != "" {
		t.Fatalf("deleted native IAM role still resolved to %q", got)
	}
	fresh := create()
	if fresh.RoleID == role.RoleID || resolve(authority, op, arn) != "" {
		t.Fatal("stale generation was accepted")
	}
	issue(fresh)
	if got := resolve(authority, op, arn); got != fresh.RoleID+":sharing" {
		t.Fatal(got)
	}
	// A current issued session still cannot publish an identity when the caller's
	// transaction no longer has a readable IAM role snapshot.
	tx, err := store.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if id, err := authority.cloud9SessionUserID(ctx, tx, arn); id != "" || !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("invalid IAM transaction returned %q, %v", id, err)
	}
	now = now.Add(15 * time.Minute)
	if got := resolve(authority, op, arn); got != "" {
		t.Fatal(got)
	}
}
