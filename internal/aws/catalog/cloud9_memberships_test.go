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

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const cloud9TestRole = "arn:aws:sts::000000000000:assumed-role/Dev/"

func TestCloud9MembershipsLifecycleAndIsolation(t *testing.T) {
	h := newHarness(t, cloud9)
	identities := map[string]string{cloud9TestRole + "owner": "issued-generation:owner", cloud9TestRole + "guest": "issued-generation:guest"}
	h.engine.cfg.Cloud9SessionUserID = func(_ context.Context, _ *sql.Tx, arn string) (string, error) { return identities[arn], nil }
	create := func(owner string) string {
		t.Helper()
		reply := h.json1("cloud9", "CreateEnvironmentEC2", map[string]any{"name": "env", "imageId": "amazonlinux-2023-x86_64", "instanceType": "t3.small", "ownerArn": owner})
		expect(t, reply, 200, "")
		return reply.body["environmentId"].(string)
	}
	env := create(cloud9TestRole + "owner")
	envARN := "arn:aws:cloud9:us-east-1:000000000000:environment:" + env
	guest := cloud9TestRole + "guest"
	action := func(op string, args map[string]any) reply {
		t.Helper()
		input := map[string]any{"environmentId": env}
		for k, v := range args {
			input[k] = v
		}
		return h.json1("cloud9", op, input)
	}
	createGuest := map[string]any{"userArn": guest, "permissions": "read-only"}
	h.policy.deny["cloud9:CreateEnvironmentMembership "+envARN] = true
	expect(t, action("CreateEnvironmentMembership", createGuest), 400, "ForbiddenException")
	delete(h.policy.deny, "cloud9:CreateEnvironmentMembership "+envARN)
	expect(t, action("UpdateEnvironmentMembership", createGuest), 400, "NotFoundException")
	expect(t, action("CreateEnvironmentMembership", map[string]any{"userArn": "arn:aws:iam::000000000000:user/dev", "permissions": "read-only"}), 400, "BadRequestException")
	expect(t, action("CreateEnvironmentMembership", map[string]any{"userArn": cloud9TestRole + "unissued", "permissions": "read-only"}), 400, "NotFoundException")
	expect(t, action("CreateEnvironmentMembership", map[string]any{"userArn": guest, "permissions": "owner"}), 400, "BadRequestException")
	first := action("CreateEnvironmentMembership", createGuest)
	expect(t, first, 200, "")
	member := first.body["membership"].(map[string]any)
	if member["userId"] != identities[guest] || member["permissions"] != "read-only" || len(member) != 4 {
		t.Fatal(member)
	}
	expect(t, action("CreateEnvironmentMembership", createGuest), 400, "ConflictException")
	owner := map[string]any{"userArn": cloud9TestRole + "owner"}
	expect(t, action("DeleteEnvironmentMembership", owner), 400, "ConflictException")
	owner["permissions"] = "read-write"
	expect(t, action("UpdateEnvironmentMembership", owner), 400, "ConflictException")
	expect(t, action("CreateEnvironmentMembership", owner), 400, "ConflictException")
	page := action("DescribeEnvironmentMemberships", map[string]any{"maxResults": 1})
	expect(t, page, 200, "")
	if row := page.body["memberships"].([]any)[0].(map[string]any); row["permissions"] != "owner" || row["userId"] != identities[cloud9TestRole+"owner"] {
		t.Fatal(row)
	}
	token := page.body["nextToken"].(string)
	next := map[string]any{"maxResults": 1, "nextToken": token}
	h.policy.deny["cloud9:DescribeEnvironmentMemberships "+envARN] = true
	expect(t, action("DescribeEnvironmentMemberships", next), 400, "ForbiddenException")
	delete(h.policy.deny, "cloud9:DescribeEnvironmentMemberships "+envARN)
	expect(t, action("DescribeEnvironmentMemberships", map[string]any{"nextToken": token, "userArn": guest}), 400, "BadRequestException")
	expect(t, action("DescribeEnvironmentMemberships", map[string]any{"nextToken": "invalid"}), 400, "BadRequestException")
	if xs := action("DescribeEnvironmentMemberships", map[string]any{"maxResults": 0}).body["memberships"].([]any); len(xs) != 0 {
		t.Fatal(xs)
	}
	if _, err := h.db.Exec(`CREATE TRIGGER reject_cloud9_update BEFORE UPDATE ON aws_cloud9_memberships BEGIN SELECT RAISE(ABORT,'failure'); END`); err != nil {
		t.Fatal(err)
	}
	change := map[string]any{"userArn": guest, "permissions": "read-write"}
	expect(t, action("UpdateEnvironmentMembership", change), 500, "InternalServerErrorException")
	if _, err := h.db.Exec("DROP TRIGGER reject_cloud9_update"); err != nil {
		t.Fatal(err)
	}
	if result := action("DescribeEnvironmentMemberships", next); result.body["memberships"].([]any)[0].(map[string]any)["permissions"] != "read-only" {
		t.Fatal(result)
	}
	expect(t, action("UpdateEnvironmentMembership", change), 200, "")
	peer := newHarness(t, cloud9)
	expect(t, peer.json1("cloud9", "DescribeEnvironmentMemberships", map[string]any{"environmentId": env}), 400, "NotFoundException")
	var path string
	if err := h.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	cfg := h.engine.cfg
	cfg.Cloud9SessionUserID = nil
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h.db = db.Database()
	h.engine, err = New(h.db, cfg, []*Service{cloud9})
	if err != nil {
		t.Fatal(err)
	}
	page = action("DescribeEnvironmentMemberships", next)
	expect(t, page, 200, "")
	record := page.body["memberships"].([]any)[0].(map[string]any)
	if record["userId"] != identities[guest] || record["permissions"] != "read-write" || page.body["nextToken"] != nil {
		t.Fatal(page)
	}
	expect(t, action("DeleteEnvironmentMembership", map[string]any{"userArn": guest}), 200, "")
	expect(t, action("DeleteEnvironmentMembership", map[string]any{"userArn": guest}), 400, "NotFoundException")
	expect(t, action("DeleteEnvironment", nil), 200, "")
	var remaining int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_cloud9_memberships").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal(remaining, err)
	}
	expect(t, action("DescribeEnvironmentMemberships", nil), 400, "NotFoundException")
}

func TestCloud9LegacyOwnerConcurrentCreateAndCanceledWrite(t *testing.T) {
	h := newHarness(t, cloud9)
	guest := cloud9TestRole + "guest"
	h.engine.cfg.Cloud9SessionUserID = func(_ context.Context, _ *sql.Tx, arn string) (string, error) { return "generation:guest", nil }
	legacy := h.json1("cloud9", "CreateEnvironmentEC2", map[string]any{"name": "older", "instanceType": "t3.small", "imageId": "amazonlinux-2023-x86_64", "ownerArn": "arn:aws:iam::000000000000:user/legacy"})
	expect(t, legacy, 200, "")
	id := legacy.body["environmentId"].(string)
	args := map[string]any{"environmentId": id, "userArn": guest, "permissions": "read-only"}
	start := make(chan struct{})
	results := make(chan reply, 2)
	var done sync.WaitGroup
	for range 2 {
		done.Add(1)
		go func() { defer done.Done(); <-start; results <- h.json1("cloud9", "CreateEnvironmentMembership", args) }()
	}
	close(start)
	done.Wait()
	close(results)
	var success, conflict int
	for r := range results {
		switch {
		case r.status == 200:
			success++
		case r.status == 400 && r.code() == "ConflictException":
			conflict++
		default:
			t.Fatal(r)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatal(success, conflict)
	}
	expect(t, h.json1("cloud9", "DescribeEnvironmentMemberships", map[string]any{"environmentId": id}), 400, "BadRequestException")
	res := h.json1("cloud9", "DescribeEnvironmentMemberships", map[string]any{"environmentId": id, "permissions": []string{"read-only", "read-write"}})
	expect(t, res, 200, "")
	if len(res.body["memberships"].([]any)) != 1 {
		t.Fatal(res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input, _ := json.Marshal(map[string]any{"environmentId": id, "userArn": guest})
	req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(input))
	req.Header.Set("X-Amz-Target", "AWSCloud9WorkspaceManagementService.DeleteEnvironmentMembership")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	expect(t, h.do(req), 500, "InternalServerErrorException")
	res = h.json1("cloud9", "DescribeEnvironmentMemberships", map[string]any{"environmentId": id, "userArn": guest})
	if !strings.Contains(res.raw, "generation:guest") {
		t.Fatal(res)
	}
}

func TestCloud9MembershipCapacityAndFilteredContinuation(t *testing.T) {
	h := newHarness(t, cloud9)
	owner := cloud9TestRole + "owner"
	identities := map[string]string{owner: "current-role:owner"}
	h.engine.cfg.Cloud9SessionUserID = func(_ context.Context, _ *sql.Tx, arn string) (string, error) { return identities[arn], nil }
	created := h.json1("cloud9", "CreateEnvironmentEC2", map[string]any{"name": "capacity", "imageId": "amazonlinux-2023-x86_64", "instanceType": "t3.small", "ownerArn": owner})
	expect(t, created, 200, "")
	env := created.body["environmentId"].(string)
	memberARN := func(i int) string { return fmt.Sprintf("%suser-%03d", cloud9TestRole, i) }
	add := func(i int, permission string) reply {
		arn := memberARN(i)
		identities[arn] = fmt.Sprintf("current-role:user-%03d", i)
		return h.json1("cloud9", "CreateEnvironmentMembership", map[string]any{"environmentId": env, "userArn": arn, "permissions": permission})
	}
	list := func(fields map[string]any) reply {
		fields["environmentId"] = env
		return h.json1("cloud9", "DescribeEnvironmentMemberships", fields)
	}
	// Use the public wire action for every member, including the two ends of
	// the project's documented 100-collaborator boundary. The owner is extra.
	for i := 1; i <= 100; i++ {
		permission := "read-only"
		if i%2 == 0 {
			permission = "read-write"
		}
		result := add(i, permission)
		expect(t, result, 200, "")
		if result.body["membership"].(map[string]any)["userId"] != identities[memberARN(i)] {
			t.Fatal(result)
		}
	}
	page := list(map[string]any{"permissions": []string{"read-only"}, "maxResults": 1})
	expect(t, page, 200, "")
	if page.body["memberships"].([]any)[0].(map[string]any)["userArn"] != memberARN(1) {
		t.Fatal(page)
	}
	token := page.body["nextToken"].(string)
	expect(t, add(101, "read-only"), 400, "LimitExceededException")
	next := list(map[string]any{"permissions": []string{"read-only"}, "maxResults": 1, "nextToken": token})
	expect(t, next, 200, "")
	if next.body["memberships"].([]any)[0].(map[string]any)["userArn"] != memberARN(3) {
		t.Fatal(next)
	}
	expect(t, list(map[string]any{"permissions": []string{"read-write"}, "nextToken": token}), 400, "BadRequestException")
	expect(t, list(map[string]any{"userArn": memberARN(3), "nextToken": token}), 400, "BadRequestException")
	for _, f := range []map[string]any{
		{"userArn": memberARN(101)}, {"userArn": memberARN(100), "permissions": []string{"read-only"}},
	} {
		res := list(f)
		expect(t, res, 200, "")
		if len(res.body["memberships"].([]any)) != 0 || res.body["nextToken"] != nil {
			t.Fatal(res)
		}
	}
	seen := map[string]string{}
	for cursor := ""; ; {
		req := map[string]any{"maxResults": 25}
		if cursor != "" {
			req["nextToken"] = cursor
		}
		res := list(req)
		expect(t, res, 200, "")
		for _, v := range res.body["memberships"].([]any) {
			m := v.(map[string]any)
			arn := m["userArn"].(string)
			if seen[arn] != "" || m["userId"] != identities[arn] {
				t.Fatal(m)
			}
			seen[arn] = m["permissions"].(string)
		}
		cursor, _ = res.body["nextToken"].(string)
		if cursor == "" {
			break
		}
	}
	if len(seen) != 101 || seen[owner] != "owner" || seen[memberARN(100)] != "read-write" || seen[memberARN(101)] != "" {
		t.Fatal(seen)
	}
	expect(t, h.json1("cloud9", "DeleteEnvironmentMembership", map[string]any{"environmentId": env, "userArn": memberARN(1)}), 200, "")
	expect(t, add(101, "read-only"), 200, "")
}

func TestCloud9MembershipReadAndCommitFailures(t *testing.T) {
	h := newHarness(t, cloud9)
	owner, guest := cloud9TestRole+"owner", cloud9TestRole+"enrolled"
	identities := map[string]string{owner: "role:owner", guest: "role:enrolled"}
	h.engine.cfg.Cloud9SessionUserID = func(_ context.Context, _ *sql.Tx, arn string) (string, error) { return identities[arn], nil }
	environment := map[string]any{"name": "failed-owner", "imageId": "amazonlinux-2023-x86_64", "instanceType": "t3.small", "ownerArn": cloud9TestRole + "not-issued"}
	expect(t, h.json1("cloud9", "CreateEnvironmentEC2", environment), 400, "NotFoundException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='cloud9'").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	environment["ownerArn"] = owner
	created := h.json1("cloud9", "CreateEnvironmentEC2", environment)
	expect(t, created, 200, "")
	env := created.body["environmentId"].(string)
	membership := map[string]any{"userArn": guest, "permissions": "read-only", "environmentId": env}
	expect(t, h.json1("cloud9", "CreateEnvironmentMembership", membership), 200, "")
	all := map[string]any{"environmentId": env}
	filter := map[string]any{"environmentId": env, "userArn": guest}
	read := func(fields map[string]any) reply { return h.json1("cloud9", "DescribeEnvironmentMemberships", fields) }
	original := read(all)
	expect(t, original, 200, "")
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, read(map[string]any{}), 400, "BadRequestException")
	expect(t, h.json1("cloud9", "UpdateEnvironmentMembership", map[string]any{"environmentId": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "userArn": guest, "permissions": "read-write"}), 400, "NotFoundException")
	canceled := func(op string, fields map[string]any, ctx context.Context) reply {
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", "AWSCloud9WorkspaceManagementService."+op)
		sign(req, "cloud9", "us-east-1")
		return h.do(req)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	expect(t, canceled("DescribeEnvironmentMemberships", filter, ctx), 500, "InternalServerErrorException")
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	h.engine.cfg.Cloud9SessionUserID = func(_ context.Context, _ *sql.Tx, arn string) (string, error) { cancel(); return "role:cancelled", nil }
	expect(t, canceled("CreateEnvironmentMembership", map[string]any{"environmentId": env, "userArn": cloud9TestRole + "cancelled", "permissions": "read-only"}, ctx), 500, "InternalServerErrorException")
	// Corruption of the environment record must not be mistaken for a missing
	// user or a successful empty list. Restore its exact reviewed bytes.
	var document string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='cloud9' AND id=?", env).Scan(&document); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE aws_catalog_resources SET document=? WHERE service='cloud9' AND id=?", "{", env)
	expect(t, read(filter), 500, "InternalServerErrorException")
	exec("UPDATE aws_catalog_resources SET document=? WHERE service='cloud9' AND id=?", document, env)
	// Simulate loss of the persisted cursor signing record. Reads must fail
	// even with a valid native environment and a user filter.
	var key []byte
	if err := h.db.QueryRow("SELECT key FROM aws_cloud9_cursor_key WHERE id=1").Scan(&key); err != nil {
		t.Fatal(err)
	}
	exec("DELETE FROM aws_cloud9_cursor_key WHERE id=1")
	expect(t, read(filter), 500, "InternalServerErrorException")
	exec("INSERT INTO aws_cloud9_cursor_key(id,key) VALUES(1,?)", key)
	// A temporarily unavailable membership relation fails both the owner check
	// and the filtered enumeration. The same failure must abort an update.
	exec("ALTER TABLE aws_cloud9_memberships RENAME TO saved_cloud9_memberships")
	expect(t, read(all), 500, "InternalServerErrorException")
	expect(t, read(filter), 500, "InternalServerErrorException")
	membership["permissions"] = "read-write"
	expect(t, h.json1("cloud9", "UpdateEnvironmentMembership", membership), 500, "InternalServerErrorException")
	// A corrupt later row must not disclose a successful partial page after
	// the preceding owner's row was read. Keep the original table intact.
	exec(`CREATE VIEW aws_cloud9_memberships AS SELECT seq, environment_arn, user_arn,
        CASE WHEN permission='owner' THEN user_id ELSE NULL END AS user_id, permission
        FROM saved_cloud9_memberships`)
	brokenPage := read(all)
	expect(t, brokenPage, 500, "InternalServerErrorException")
	if brokenPage.body["memberships"] != nil || brokenPage.body["nextToken"] != nil {
		t.Fatalf("failed list exposed a partial page: %s", brokenPage.raw)
	}
	exec("DROP VIEW aws_cloud9_memberships")
	exec("ALTER TABLE saved_cloud9_memberships RENAME TO aws_cloud9_memberships")
	// A deferred foreign-key violation happens at COMMIT, after UPDATE has
	// affected the member. Its response and the next independent read of the member
	// must both show that the transaction rolled back.
	exec("CREATE TABLE cloud9_test_parent(id INTEGER PRIMARY KEY)")
	exec("CREATE TABLE cloud9_test_child(id INTEGER REFERENCES cloud9_test_parent(id) DEFERRABLE INITIALLY DEFERRED)")
	exec("CREATE TRIGGER fail_cloud9_commit AFTER UPDATE ON aws_cloud9_memberships BEGIN INSERT INTO cloud9_test_child VALUES(1); END")
	expect(t, h.json1("cloud9", "UpdateEnvironmentMembership", membership), 500, "InternalServerErrorException")
	exec("DROP TRIGGER fail_cloud9_commit")
	if err := h.db.QueryRow("SELECT count(*) FROM cloud9_test_child").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	after := read(all)
	expect(t, after, 200, "")
	if after.raw != original.raw {
		t.Fatalf("refused operations changed memberships: %s", after.raw)
	}
	expect(t, h.json1("cloud9", "UpdateEnvironmentMembership", membership), 200, "")
}
