package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const ssoAccount = "000000000000"

// ssoLab drives IAM Identity Center over HTTP with a settable clock, a
// Region per request and a policy that can answer any decision.
type ssoLab struct {
	t      *testing.T
	db     *sql.DB
	engine *Engine
	now    time.Time
	mu     sync.Mutex
	deny   map[string]string // action or "action resource" -> decision
	calls  []string
	hook   func(action, resource string)
}

func newSSOLab(t *testing.T) *ssoLab {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newSSOLabOn(t, store.Database())
}

func newSSOLabOn(t *testing.T, db *sql.DB) *ssoLab {
	// The clock has non-zero milliseconds, so second precision is noticed.
	l := &ssoLab{t: t, db: db, now: time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC), deny: map[string]string{}}
	l.restart()
	return l
}

func (l *ssoLab) authorize(_ context.Context, _, action, resource string) (string, error) {
	l.mu.Lock()
	l.calls = append(l.calls, action+" "+resource)
	hook := l.hook
	decision := "allowed"
	if d, ok := l.deny[action+" "+resource]; ok {
		decision = d
	} else if d, ok := l.deny[action]; ok {
		decision = d
	}
	l.mu.Unlock()
	if hook != nil {
		hook(action, resource)
	}
	return decision, nil
}

func (l *ssoLab) restart() {
	l.t.Helper()
	engine, err := New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: ssoAccount, DefaultPrincipal: "simulator-admin",
		Authorize: l.authorize, Now: func() time.Time { return l.now }}, []*Service{identityCenter})
	if err != nil {
		l.t.Fatal(err)
	}
	l.engine = engine
}

func (l *ssoLab) in(region, op string, input any) reply {
	l.t.Helper()
	body, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(body))
	req.Header.Set("X-Amz-Target", "SWBExternalService."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "sso", region)
	if !l.engine.Owns(req) {
		l.t.Fatalf("engine does not own %s", op)
	}
	rec := httptest.NewRecorder()
	l.engine.ServeHTTP(rec, req)
	out := reply{status: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (l *ssoLab) call(op string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", op, input)
}

func (l *ssoLab) ok(op string, input any) map[string]any {
	l.t.Helper()
	r := l.call(op, input)
	expect(l.t, r, 200, "")
	return r.body
}

func (l *ssoLab) advance(d time.Duration) { l.now = l.now.Add(d) }

// instance creates the instance and one permission set per name.
func (l *ssoLab) instance(sets ...string) (string, []string) {
	l.t.Helper()
	instance := str(l.ok("CreateInstance", map[string]any{"Name": "center"})["InstanceArn"])
	var arns []string
	for _, name := range sets {
		arns = append(arns, l.set(instance, name))
	}
	return instance, arns
}

func (l *ssoLab) set(instance, name string) string {
	l.t.Helper()
	created := l.ok("CreatePermissionSet", map[string]any{"InstanceArn": instance, "Name": name})
	return str(created["PermissionSet"].(map[string]any)["PermissionSetArn"])
}

// principal returns a distinct, well-formed principal identifier.
func principal(n int) string { return fmt.Sprintf("f81d4fae-7dec-11d0-a765-%012x", n) }

func assignment(instance, set, kind, id string) map[string]any {
	return map[string]any{"InstanceArn": instance, "TargetId": ssoAccount, "TargetType": "AWS_ACCOUNT", "PermissionSetArn": set, "PrincipalType": kind, "PrincipalId": id}
}

// assign creates an assignment and waits until its request has succeeded.
func (l *ssoLab) assign(instance, set, kind, id string) string {
	l.t.Helper()
	status := l.ok("CreateAccountAssignment", assignment(instance, set, kind, id))["AccountAssignmentCreationStatus"].(map[string]any)
	l.advance(ssoStepMillis * time.Millisecond)
	return str(status["RequestId"])
}

func (l *ssoLab) assignments(instance, set string) []any {
	l.t.Helper()
	return l.ok("ListAccountAssignments", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": set})["AccountAssignments"].([]any)
}

func (l *ssoLab) snapshot() string {
	l.t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_catalog_resources", "aws_sso_assignments", "aws_sso_assignment_requests", "aws_catalog_sequence"} {
		rows, err := l.db.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			l.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				l.t.Fatal(err)
			}
			fmt.Fprintln(&out, table, values)
		}
		_ = rows.Close()
	}
	return out.String()
}

// unchanged runs a request that must be refused and must change nothing.
func (l *ssoLab) unchanged(status int, code, op string, input any) reply {
	l.t.Helper()
	before := l.snapshot()
	r := l.call(op, input)
	expect(l.t, r, status, code)
	if after := l.snapshot(); after != before {
		l.t.Fatalf("refused %s changed state:\n%s\n%s", op, before, after)
	}
	return r
}

var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestIdentityCenterAssignmentLifecycleOverTheWire(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	set, user := sets[0], principal(1)
	created := l.call("CreateAccountAssignment", assignment(instance, set, "USER", user))
	expect(t, created, 200, "")
	if created.header.Get("Content-Type") != "application/x-amz-json-1.1" {
		t.Fatal(created.header)
	}
	status := created.body["AccountAssignmentCreationStatus"].(map[string]any)
	id := str(status["RequestId"])
	want := map[string]any{"Status": "IN_PROGRESS", "RequestId": id, "TargetId": ssoAccount, "TargetType": "AWS_ACCOUNT", "PermissionSetArn": set,
		"PrincipalType": "USER", "PrincipalId": user, "CreatedDate": json.Number("1793966400.123")}
	if !uuidShape.MatchString(id) || !reflect.DeepEqual(status, want) {
		t.Fatalf("creation status %v", status)
	}
	describe := func(op, member, request string) map[string]any {
		t.Helper()
		out := l.ok(op, map[string]any{"InstanceArn": instance, strings.Replace(member, "Status", "RequestId", 1): request})
		return out[member].(map[string]any)
	}
	// The request is IN_PROGRESS for exactly two seconds of the engine clock,
	// and the assignment is listed nowhere until it has succeeded.
	l.advance(1999 * time.Millisecond)
	if got := describe("DescribeAccountAssignmentCreationStatus", "AccountAssignmentCreationStatus", id); !reflect.DeepEqual(got, want) {
		t.Fatalf("status after 1999 ms %v", got)
	}
	provisioned := func() (accounts, permissionSets, forPrincipal []any) {
		t.Helper()
		accounts = l.ok("ListAccountsForProvisionedPermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": set})["AccountIds"].([]any)
		permissionSets = l.ok("ListPermissionSetsProvisionedToAccount", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount})["PermissionSets"].([]any)
		forPrincipal = l.ok("ListAccountAssignmentsForPrincipal", map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": user})["AccountAssignments"].([]any)
		return
	}
	if a, p, f := provisioned(); len(l.assignments(instance, set))+len(a)+len(p)+len(f) != 0 {
		t.Fatal("an assignment was listed before its creation request succeeded")
	}
	l.advance(time.Millisecond)
	want["Status"] = "SUCCEEDED"
	if got := describe("DescribeAccountAssignmentCreationStatus", "AccountAssignmentCreationStatus", id); !reflect.DeepEqual(got, want) {
		t.Fatalf("status after 2000 ms %v", got)
	}
	listed := map[string]any{"AccountId": ssoAccount, "PermissionSetArn": set, "PrincipalType": "USER", "PrincipalId": user}
	a, p, f := provisioned()
	if !reflect.DeepEqual(l.assignments(instance, set), []any{listed}) || !reflect.DeepEqual(f, []any{listed}) || !reflect.DeepEqual(a, []any{ssoAccount}) || !reflect.DeepEqual(p, []any{set}) {
		t.Fatalf("listed %v %v %v %v", l.assignments(instance, set), a, p, f)
	}
	// A creation request is not a deletion request.
	l.unchanged(400, "ResourceNotFoundException", "DescribeAccountAssignmentDeletionStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentDeletionRequestId": id})

	deleted := l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", user))["AccountAssignmentDeletionStatus"].(map[string]any)
	deletion := str(deleted["RequestId"])
	wantDeleted := map[string]any{"Status": "IN_PROGRESS", "RequestId": deletion, "TargetId": ssoAccount, "TargetType": "AWS_ACCOUNT", "PermissionSetArn": set,
		"PrincipalType": "USER", "PrincipalId": user, "CreatedDate": json.Number("1793966402.123")}
	if deletion == id || !reflect.DeepEqual(deleted, wantDeleted) {
		t.Fatalf("deletion status %v", deleted)
	}
	// The assignment stays listed until the deletion request succeeds.
	l.advance(1999 * time.Millisecond)
	if len(l.assignments(instance, set)) != 1 {
		t.Fatal("the assignment vanished before its deletion succeeded")
	}
	l.unchanged(400, "ResourceNotFoundException", "DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": deletion})
	l.advance(time.Millisecond)
	wantDeleted["Status"] = "SUCCEEDED"
	if got := describe("DescribeAccountAssignmentDeletionStatus", "AccountAssignmentDeletionStatus", deletion); !reflect.DeepEqual(got, wantDeleted) {
		t.Fatalf("deletion status after 2000 ms %v", got)
	}
	if a, p, f := provisioned(); len(l.assignments(instance, set))+len(a)+len(p)+len(f) != 0 {
		t.Fatal("a deleted assignment is still listed")
	}
	// A second period behaves like the first: the same assignment can be
	// created again, is hidden for two seconds and then listed once.
	again := l.ok("CreateAccountAssignment", assignment(instance, set, "USER", user))["AccountAssignmentCreationStatus"].(map[string]any)
	if again["Status"] != "IN_PROGRESS" || len(l.assignments(instance, set)) != 0 {
		t.Fatal(again)
	}
	l.advance(30 * 24 * time.Hour)
	if got := l.assignments(instance, set); !reflect.DeepEqual(got, []any{listed}) {
		t.Fatalf("assignment after a second period %v", got)
	}
	var rows int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_sso_assignments").Scan(&rows); err != nil || rows != 1 {
		t.Fatal("the removed row was not replaced", rows, err)
	}
}

func TestIdentityCenterAssignmentRefusalsChangeNothing(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin", "Other")
	set, user := sets[0], principal(1)
	missingInstance := "arn:aws:sso:::instance/ssoins-0000000000000000"
	missingSet := "arn:aws:sso:::permissionSet/" + strings.TrimPrefix(instance, "arn:aws:sso:::instance/") + "/ps-0000000000000000"
	foreignSet := "arn:aws:sso:::permissionSet/ssoins-0000000000000000/ps-0000000000000000"
	with := func(key string, value any) map[string]any {
		input := assignment(instance, set, "USER", user)
		if value == nil {
			delete(input, key)
		} else {
			input[key] = value
		}
		return input
	}
	for _, op := range []string{"CreateAccountAssignment", "DeleteAccountAssignment"} {
		l.unchanged(400, "ResourceNotFoundException", op, with("InstanceArn", missingInstance))
		l.unchanged(400, "ResourceNotFoundException", op, with("PermissionSetArn", missingSet))
		l.unchanged(400, "ResourceNotFoundException", op, with("PermissionSetArn", foreignSet))
		// A permission set ARN is not an instance ARN, and the reverse.
		l.unchanged(400, "ValidationException", op, with("InstanceArn", set))
		l.unchanged(400, "ValidationException", op, with("PermissionSetArn", instance))
		r := l.unchanged(400, "ValidationException", op, with("TargetId", "111111111111"))
		if !strings.Contains(r.raw, "TargetId must be the simulator account 000000000000") {
			t.Fatal(r.raw)
		}
		l.unchanged(400, "ValidationException", op, with("TargetId", "12345"))
		l.unchanged(400, "ValidationException", op, with("TargetType", "ALL_PROVISIONED_ACCOUNTS"))
		l.unchanged(400, "ValidationException", op, with("PrincipalType", "ROLE"))
		l.unchanged(400, "ValidationException", op, with("PrincipalId", "alice"))
		l.unchanged(400, "ValidationException", op, with("PrincipalId", nil))
		l.unchanged(400, "ValidationException", op, with("Extra", "x"))
	}
	l.unchanged(400, "ResourceNotFoundException", "DeleteAccountAssignment", assignment(instance, set, "USER", user))
	l.ok("CreateAccountAssignment", assignment(instance, set, "USER", user))
	// While the creation is in progress neither a second creation nor a
	// deletion is accepted.
	for _, op := range []string{"CreateAccountAssignment", "DeleteAccountAssignment"} {
		if r := l.unchanged(400, "ConflictException", op, assignment(instance, set, "USER", user)); !strings.Contains(r.raw, "creation request") {
			t.Fatal(r.raw)
		}
	}
	l.advance(2 * time.Second)
	if r := l.unchanged(400, "ConflictException", "CreateAccountAssignment", assignment(instance, set, "USER", user)); !strings.Contains(r.raw, "The account assignment already exists.") {
		t.Fatal(r.raw)
	}
	// The same principal identifier as a group, or on the other permission
	// set, is a different assignment.
	l.unchanged(400, "ResourceNotFoundException", "DeleteAccountAssignment", assignment(instance, set, "GROUP", user))
	l.unchanged(400, "ResourceNotFoundException", "DeleteAccountAssignment", assignment(instance, sets[1], "USER", user))
	l.unchanged(400, "ResourceNotFoundException", "DeleteAccountAssignment", assignment(instance, set, "USER", principal(2)))
	l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", user))
	for _, op := range []string{"CreateAccountAssignment", "DeleteAccountAssignment"} {
		if r := l.unchanged(400, "ConflictException", op, assignment(instance, set, "USER", user)); !strings.Contains(r.raw, "deletion request") {
			t.Fatal(r.raw)
		}
	}
	// Reads refuse what they cannot resolve or would ignore.
	for op, input := range map[string]map[string]any{
		"ListAccountAssignments":                  {"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": set},
		"ListAccountAssignmentsForPrincipal":      {"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": user},
		"ListAccountsForProvisionedPermissionSet": {"InstanceArn": instance, "PermissionSetArn": set},
		"ListPermissionSetsProvisionedToAccount":  {"InstanceArn": instance, "AccountId": ssoAccount},
		"ListAccountAssignmentCreationStatus":     {"InstanceArn": instance},
		"ListAccountAssignmentDeletionStatus":     {"InstanceArn": instance},
		"DescribeAccountAssignmentCreationStatus": {"InstanceArn": instance, "AccountAssignmentCreationRequestId": "00000000-0000-4000-8000-000000000000"},
		"DescribeAccountAssignmentDeletionStatus": {"InstanceArn": instance, "AccountAssignmentDeletionRequestId": "00000000-0000-4000-8000-000000000000"},
	} {
		change := func(key string, value any) map[string]any {
			out := map[string]any{}
			for k, v := range input {
				out[k] = v
			}
			out[key] = value
			return out
		}
		l.unchanged(400, "ResourceNotFoundException", op, change("InstanceArn", missingInstance))
		l.unchanged(400, "ValidationException", op, change("Unknown", true))
		if _, ok := input["PermissionSetArn"]; ok {
			l.unchanged(400, "ResourceNotFoundException", op, change("PermissionSetArn", missingSet))
			l.unchanged(400, "ResourceNotFoundException", op, change("PermissionSetArn", foreignSet))
		}
		if _, ok := input["AccountId"]; ok {
			l.unchanged(400, "ValidationException", op, change("AccountId", "111111111111"))
		}
		if strings.HasPrefix(op, "Describe") {
			l.unchanged(400, "ResourceNotFoundException", op, input)
			continue
		}
		l.unchanged(400, "ValidationException", op, change("MaxResults", 0))
		l.unchanged(400, "ValidationException", op, change("MaxResults", 101))
		l.unchanged(400, "ValidationException", op, change("NextToken", "0123456789abcdef0000000000000001"))
		expect(t, l.call(op, change("MaxResults", 100)), 200, "")
	}
	for op, input := range map[string]map[string]any{
		"ListAccountsForProvisionedPermissionSet": {"InstanceArn": instance, "PermissionSetArn": set},
		"ListPermissionSetsProvisionedToAccount":  {"InstanceArn": instance, "AccountId": ssoAccount},
	} {
		for _, value := range []string{"LATEST_PERMISSION_SET_PROVISIONED", "LATEST_PERMISSION_SET_NOT_PROVISIONED"} {
			input["ProvisioningStatus"] = value
			r := l.unchanged(400, "ValidationException", op, input)
			if !strings.Contains(r.raw, "ProvisioningStatus is not supported") {
				t.Fatal(r.raw)
			}
		}
	}
	l.unchanged(400, "ValidationException", "ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "Filter": map[string]any{"Status": "DONE"}})
}

func TestIdentityCenterUnboundOperationsAnswer501(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	for op, input := range map[string]map[string]any{
		"ProvisionPermissionSet":                  {"InstanceArn": instance, "PermissionSetArn": sets[0], "TargetType": "ALL_PROVISIONED_ACCOUNTS"},
		"DescribePermissionSetProvisioningStatus": {"InstanceArn": instance, "ProvisionPermissionSetRequestId": "00000000-0000-4000-8000-000000000000"},
		"ListPermissionSetProvisioningStatus":     {"InstanceArn": instance},
		"PutInlinePolicyToPermissionSet":          {"InstanceArn": instance, "PermissionSetArn": sets[0], "InlinePolicy": "{}"},
		"AttachManagedPolicyToPermissionSet":      {"InstanceArn": instance, "PermissionSetArn": sets[0], "ManagedPolicyArn": "arn:aws:iam::aws:policy/ReadOnlyAccess"},
		"CreateApplicationAssignment":             {"ApplicationArn": "arn:aws:sso::000000000000:application/ssoins-0000000000000000/apl-0000000000000000", "PrincipalId": principal(1), "PrincipalType": "USER"},
		"ListApplications":                        {"InstanceArn": instance},
	} {
		l.unchanged(501, "UnknownOperationException", op, input)
	}
	// A name the pinned model does not have is not an operation at all.
	expect(t, l.call("CreateOrganizationInstance", map[string]any{}), 400, "UnknownOperationException")
}

func TestIdentityCenterAuthorizesEveryListedResourceBeforeDisclosure(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	set, user := sets[0], principal(1)
	request := l.assign(instance, set, "USER", user)
	account := "arn:aws:sso:::account/" + ssoAccount
	cases := []struct {
		op        string
		input     map[string]any
		resources []string
	}{
		{"CreateAccountAssignment", assignment(instance, set, "GROUP", user), []string{account, instance, set}},
		{"DeleteAccountAssignment", assignment(instance, set, "USER", user), []string{account, instance, set}},
		{"ListAccountAssignments", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": set}, []string{account, instance, set}},
		{"ListAccountsForProvisionedPermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": set}, []string{instance, set}},
		{"ListPermissionSetsProvisionedToAccount", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount}, []string{account, instance}},
		{"ListAccountAssignmentsForPrincipal", map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": user}, []string{instance}},
		{"ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance}, []string{instance}},
		{"ListAccountAssignmentDeletionStatus", map[string]any{"InstanceArn": instance}, []string{instance}},
		{"DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": request}, []string{instance}},
		{"DescribeAccountAssignmentDeletionStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentDeletionRequestId": request}, []string{instance}},
	}
	for _, c := range cases {
		t.Run(c.op, func(t *testing.T) {
			action := "sso:" + c.op
			var want []string
			for _, resource := range c.resources {
				want = append(want, action+" "+resource)
			}
			for _, decision := range []string{"implicitDeny", "explicitDeny"} {
				// A denial of the whole action, and of each resource alone.
				for _, key := range append([]string{action}, want...) {
					l.deny = map[string]string{key: decision}
					r := l.unchanged(400, "AccessDeniedException", c.op, c.input)
					if r.header.Get("X-Simulator-IAM-Decision") != decision || !strings.Contains(r.raw, decision) {
						t.Fatalf("%s denied by %s: %v %s", c.op, key, r.header, r.raw)
					}
				}
			}
			// A denied caller gets the same answer for an instance and a
			// permission set that do not exist.
			missing := map[string]any{}
			for k, v := range c.input {
				missing[k] = v
			}
			missing["InstanceArn"] = "arn:aws:sso:::instance/ssoins-0000000000000000"
			l.deny = map[string]string{action: "implicitDeny"}
			l.unchanged(400, "AccessDeniedException", c.op, missing)
			l.deny = map[string]string{}
			l.calls = nil
			expect(t, l.call(c.op, missing), 400, "ResourceNotFoundException")
			// Exactly the listed resources are evaluated, with this action.
			l.calls = nil
			r := l.call(c.op, c.input)
			if c.op == "DescribeAccountAssignmentDeletionStatus" {
				expect(t, r, 400, "ResourceNotFoundException")
			} else {
				expect(t, r, 200, "")
			}
			if !reflect.DeepEqual(l.calls, want) || r.header.Get("X-Simulator-IAM-Decision") != "allowed" {
				t.Fatalf("%s evaluated %v, want %v", c.op, l.calls, want)
			}
			if c.op == "CreateAccountAssignment" || c.op == "DeleteAccountAssignment" {
				l.advance(2 * time.Second)
			}
		})
	}
}

func TestIdentityCenterPermissionSetOperationsAuthorizeInstanceAndPermissionSet(t *testing.T) {
	l := newSSOLab(t)
	instance := str(l.ok("CreateInstance", map[string]any{"Name": "center"})["InstanceArn"])
	set := l.set(instance, "Admin")
	for _, c := range []struct {
		op        string
		input     map[string]any
		resources []string
	}{
		{"DescribePermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": set}, []string{instance, set}},
		{"UpdatePermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": set, "Description": "d"}, []string{instance, set}},
		{"ListPermissionSets", map[string]any{"InstanceArn": instance}, []string{instance}},
		{"DeletePermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": set}, []string{instance, set}},
	} {
		var want []string
		for _, resource := range c.resources {
			want = append(want, "sso:"+c.op+" "+resource)
		}
		for _, key := range want {
			l.deny = map[string]string{key: "explicitDeny"}
			l.unchanged(400, "AccessDeniedException", c.op, c.input)
		}
		l.deny = map[string]string{}
		l.calls = nil
		l.ok(c.op, c.input)
		if !reflect.DeepEqual(l.calls, want) {
			t.Fatalf("%s evaluated %v, want %v", c.op, l.calls, want)
		}
	}
	// A new permission set is authorized on its instance and on itself.
	l.deny = map[string]string{"sso:CreatePermissionSet " + instance: "implicitDeny"}
	l.unchanged(400, "AccessDeniedException", "CreatePermissionSet", map[string]any{"InstanceArn": instance, "Name": "Next"})
	l.deny = map[string]string{}
	l.calls = nil
	next := l.set(instance, "Next")
	if want := []string{"sso:CreatePermissionSet " + instance, "sso:CreatePermissionSet " + next}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("CreatePermissionSet evaluated %v, want %v", l.calls, want)
	}
}

func TestIdentityCenterCreateWithTagsAlsoNeedsTagResource(t *testing.T) {
	l := newSSOLab(t)
	tags := []any{map[string]any{"Key": "team", "Value": "a"}}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		l.deny = map[string]string{"sso:TagResource": decision}
		l.unchanged(400, "AccessDeniedException", "CreateInstance", map[string]any{"Name": "center", "Tags": tags})
	}
	// Without tags TagResource is not evaluated at all.
	l.calls = nil
	instance := str(l.ok("CreateInstance", map[string]any{"Name": "center"})["InstanceArn"])
	if want := []string{"sso:CreateInstance " + instance}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("CreateInstance evaluated %v", l.calls)
	}
	l.unchanged(400, "AccessDeniedException", "CreatePermissionSet", map[string]any{"InstanceArn": instance, "Name": "Tagged", "Tags": tags})
	l.calls = nil
	plain := l.set(instance, "Plain")
	if want := []string{"sso:CreatePermissionSet " + instance, "sso:CreatePermissionSet " + plain}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("CreatePermissionSet evaluated %v", l.calls)
	}
	l.deny = map[string]string{}
	l.calls = nil
	tagged := str(l.ok("CreatePermissionSet", map[string]any{"InstanceArn": instance, "Name": "Tagged", "Tags": tags})["PermissionSet"].(map[string]any)["PermissionSetArn"])
	if want := []string{"sso:CreatePermissionSet " + instance, "sso:CreatePermissionSet " + tagged, "sso:TagResource " + tagged}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("tagged CreatePermissionSet evaluated %v", l.calls)
	}
	expect(t, l.call("DeleteInstance", map[string]any{"InstanceArn": instance}), 200, "")
	l.calls = nil
	instance = str(l.ok("CreateInstance", map[string]any{"Name": "center", "Tags": tags})["InstanceArn"])
	if want := []string{"sso:CreateInstance " + instance, "sso:TagResource " + instance}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("tagged CreateInstance evaluated %v", l.calls)
	}
}

func TestIdentityCenterAllowsOneInstancePerAccountAcrossRegions(t *testing.T) {
	l := newSSOLab(t)
	instance := str(l.ok("CreateInstance", map[string]any{"Name": "center"})["InstanceArn"])
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		before := l.snapshot()
		expect(t, l.in(region, "CreateInstance", map[string]any{"Name": "second"}), 400, "ServiceQuotaExceededException")
		if l.snapshot() != before {
			t.Fatal("a refused CreateInstance changed state")
		}
	}
	// ListInstances has no resource type in the reference: it is checked on *.
	l.calls = nil
	l.ok("ListInstances", map[string]any{})
	if want := []string{"sso:ListInstances *"}; !reflect.DeepEqual(l.calls, want) {
		t.Fatalf("ListInstances evaluated %v", l.calls)
	}
	// The instance belongs to its Region: the other Region does not have it.
	if got := l.in("ap-northeast-1", "ListInstances", map[string]any{}).body["Instances"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	expect(t, l.in("ap-northeast-1", "ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance}), 400, "ResourceNotFoundException")
	expect(t, l.call("DeleteInstance", map[string]any{"InstanceArn": instance}), 200, "")
	expect(t, l.in("ap-northeast-1", "CreateInstance", map[string]any{"Name": "moved"}), 200, "")
}

// legacyInstance stores an instance and a permission set exactly as the
// release before account assignments wrote them: two rows of
// aws_catalog_resources and nothing else.
func legacyInstance(t *testing.T, db *sql.DB, region, id string, seq int) (string, string) {
	t.Helper()
	instance := "arn:aws:sso:::instance/ssoins-" + id
	set := "arn:aws:sso:::permissionSet/ssoins-" + id + "/ps-" + id
	inject(t, db,
		fmt.Sprintf(`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('sso-admin','%s','instance','','ssoins-%s','center','%s','{"CreatedDate":"2026-11-06T12:00:00Z","InstanceArn":"%s","Name":"center","OwnerAccountId":"000000000000","Status":"ACTIVE"}','{"k":"v"}',%d,1)`, region, id, instance, instance, seq),
		fmt.Sprintf(`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('sso-admin','%s','permissionSet','ssoins-%s','ps-%s','Admin','%s','{"CreatedDate":"2026-11-06T12:00:00Z","Name":"Admin","PermissionSetArn":"%s","SessionDuration":"PT1H"}','{}',%d,1)`, region, id, id, set, set, seq+1),
		fmt.Sprintf("UPDATE aws_catalog_sequence SET next=%d WHERE next<%d", seq+2, seq+2))
	return instance, set
}

func TestIdentityCenterServesRowsOfThePreviousReleaseAndKeepsRegionsApart(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	// The previous release created only the shared catalog tables, and it
	// allowed one instance per Region.
	if _, err := newStoreAt(db, time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	east, eastSet := legacyInstance(t, db, "us-east-1", "aaaaaaaaaaaaaaaa", 1)
	west, westSet := legacyInstance(t, db, "ap-northeast-1", "bbbbbbbbbbbbbbbb", 3)
	l := newSSOLabOn(t, db)
	for region, instance := range map[string]string{"us-east-1": east, "ap-northeast-1": west} {
		got := l.in(region, "DescribeInstance", map[string]any{"InstanceArn": instance})
		expect(t, got, 200, "")
		if got.body["Name"] != "center" || got.body["Status"] != "ACTIVE" || got.body["CreatedDate"] != json.Number("1793966400") {
			t.Fatal(got.raw)
		}
		if list := l.in(region, "ListInstances", map[string]any{}).body["Instances"].([]any); len(list) != 1 || list[0].(map[string]any)["InstanceArn"] != instance {
			t.Fatal(list)
		}
		// No further instance can be created while either exists.
		expect(t, l.in(region, "CreateInstance", map[string]any{"Name": "third"}), 400, "ServiceQuotaExceededException")
	}
	user := principal(1)
	expect(t, l.in("us-east-1", "CreateAccountAssignment", assignment(east, eastSet, "USER", user)), 200, "")
	created := l.in("ap-northeast-1", "CreateAccountAssignment", assignment(west, westSet, "GROUP", user))
	expect(t, created, 200, "")
	request := str(created.body["AccountAssignmentCreationStatus"].(map[string]any)["RequestId"])
	l.advance(2 * time.Second)
	// Each Region sees its own instance, permission set, assignment and request.
	for _, c := range []struct{ region, instance, set, other, otherSet, kind string }{
		{"us-east-1", east, eastSet, west, westSet, "USER"}, {"ap-northeast-1", west, westSet, east, eastSet, "GROUP"},
	} {
		list := l.in(c.region, "ListAccountAssignments", map[string]any{"InstanceArn": c.instance, "AccountId": ssoAccount, "PermissionSetArn": c.set})
		expect(t, list, 200, "")
		if got := list.body["AccountAssignments"].([]any); len(got) != 1 || got[0].(map[string]any)["PrincipalType"] != c.kind {
			t.Fatal(c.region, got)
		}
		if got := l.in(c.region, "ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": c.instance}).body["AccountAssignmentsCreationStatus"].([]any); len(got) != 1 {
			t.Fatal(c.region, got)
		}
		if got := l.in(c.region, "ListPermissionSetsProvisionedToAccount", map[string]any{"InstanceArn": c.instance, "AccountId": ssoAccount}).body["PermissionSets"].([]any); !reflect.DeepEqual(got, []any{c.set}) {
			t.Fatal(c.region, got)
		}
		for _, kind := range []string{"USER", "GROUP"} {
			got := l.in(c.region, "ListAccountAssignmentsForPrincipal", map[string]any{"InstanceArn": c.instance, "PrincipalType": kind, "PrincipalId": user}).body["AccountAssignments"].([]any)
			if want := map[bool]int{true: 1, false: 0}[kind == c.kind]; len(got) != want {
				t.Fatal(c.region, kind, got)
			}
		}
		// The other Region's instance and permission set do not exist here.
		expect(t, l.in(c.region, "ListAccountAssignments", map[string]any{"InstanceArn": c.other, "AccountId": ssoAccount, "PermissionSetArn": c.otherSet}), 400, "ResourceNotFoundException")
		expect(t, l.in(c.region, "ListAccountAssignments", map[string]any{"InstanceArn": c.instance, "AccountId": ssoAccount, "PermissionSetArn": c.otherSet}), 400, "ResourceNotFoundException")
		expect(t, l.in(c.region, "CreateAccountAssignment", assignment(c.other, c.otherSet, "USER", principal(2))), 400, "ResourceNotFoundException")
	}
	// A request belongs to its instance.
	expect(t, l.in("ap-northeast-1", "DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": west, "AccountAssignmentCreationRequestId": request}), 200, "")
	expect(t, l.in("us-east-1", "DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": east, "AccountAssignmentCreationRequestId": request}), 400, "ResourceNotFoundException")
	// A write prunes only its own instance's request records: 1000 newer
	// requests in one Region do not push out the other Region's request.
	inject(t, l.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000)
		INSERT INTO aws_sso_assignment_requests SELECT printf('00000000-0000-4000-8000-%012d', i), instance, 0, permission_set_arn, account, principal_type, principal_id, 500000+i, created_ms, done_ms
		FROM n, aws_sso_assignment_requests r JOIN aws_catalog_resources c ON c.seq=r.instance WHERE c.region='us-east-1'`)
	expect(t, l.in("us-east-1", "CreateAccountAssignment", assignment(east, eastSet, "GROUP", principal(3))), 200, "")
	expect(t, l.in("ap-northeast-1", "DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": west, "AccountAssignmentCreationRequestId": request}), 200, "")
	l.advance(2 * time.Second)
	// Deleting one instance leaves the other Region's records alone.
	expect(t, l.in("us-east-1", "DeleteInstance", map[string]any{"InstanceArn": east}), 200, "")
	var assignments, requests int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignments").Scan(&assignments)
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignment_requests").Scan(&requests)
	if assignments != 1 || requests != 1 {
		t.Fatal(assignments, requests)
	}
	expect(t, l.in("ap-northeast-1", "DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": west, "AccountAssignmentCreationRequestId": request}), 200, "")
}

func TestIdentityCenterStartsWithoutWritingRows(t *testing.T) {
	l := newSSOLab(t)
	l.restart()
	if got := l.snapshot(); got != "aws_catalog_sequence [1 1]\n" {
		t.Fatalf("start-up wrote rows:\n%s", got)
	}
}

func TestIdentityCenterAssignmentsSurviveRestart(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	done := l.assign(instance, sets[0], "USER", principal(1))
	pending := str(l.ok("CreateAccountAssignment", assignment(instance, sets[0], "GROUP", principal(2)))["AccountAssignmentCreationStatus"].(map[string]any)["RequestId"])
	before := l.snapshot()
	l.restart()
	if l.snapshot() != before {
		t.Fatal("a restart changed stored state")
	}
	status := func(id string) any {
		t.Helper()
		return l.ok("DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": id})["AccountAssignmentCreationStatus"].(map[string]any)["Status"]
	}
	if status(done) != "SUCCEEDED" || status(pending) != "IN_PROGRESS" || len(l.assignments(instance, sets[0])) != 1 {
		t.Fatal(status(done), status(pending), l.assignments(instance, sets[0]))
	}
	// The pending request finishes on the clock after the restart.
	l.advance(2 * time.Second)
	if status(pending) != "SUCCEEDED" || len(l.assignments(instance, sets[0])) != 2 {
		t.Fatal(status(pending), l.assignments(instance, sets[0]))
	}
}

func TestIdentityCenterLimitsOutstandingCreationsAndAssignments(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	set := sets[0]
	for i := 0; i < 15; i++ {
		l.ok("CreateAccountAssignment", assignment(instance, set, "USER", principal(i)))
	}
	r := l.unchanged(400, "ThrottlingException", "CreateAccountAssignment", assignment(instance, set, "USER", principal(15)))
	if !strings.Contains(r.raw, "15 outstanding") {
		t.Fatal(r.raw)
	}
	// One millisecond before the requests succeed the limit still holds.
	l.advance(1999 * time.Millisecond)
	l.unchanged(400, "ThrottlingException", "CreateAccountAssignment", assignment(instance, set, "USER", principal(15)))
	l.advance(time.Millisecond)
	// Deletions in progress do not count as outstanding creations.
	for i := 0; i < 15; i++ {
		l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", principal(i)))
	}
	l.ok("CreateAccountAssignment", assignment(instance, set, "USER", principal(15)))
	l.advance(2 * time.Second)

	// 1000 assignments per instance: fill the table as the handler would.
	var instanceSeq, setSeq int64
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", instance).Scan(&instanceSeq)
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", set).Scan(&setSeq)
	for i := 0; i < 999; i++ {
		inject(t, l.db, fmt.Sprintf("INSERT INTO aws_sso_assignments(instance, permission_set, account, principal_type, principal_id, seq, active_ms) VALUES(%d,%d,'%s','GROUP','%s',%d,0)", instanceSeq, setSeq, ssoAccount, principal(i), 100000+i))
	}
	r = l.unchanged(400, "ServiceQuotaExceededException", "CreateAccountAssignment", assignment(instance, set, "USER", principal(16)))
	if !strings.Contains(r.raw, "1000 account assignments") {
		t.Fatal(r.raw)
	}
	// An assignment that is being deleted still counts; a removed one does not.
	l.ok("DeleteAccountAssignment", assignment(instance, set, "GROUP", principal(0)))
	l.unchanged(400, "ServiceQuotaExceededException", "CreateAccountAssignment", assignment(instance, set, "USER", principal(16)))
	l.advance(2 * time.Second)
	l.ok("CreateAccountAssignment", assignment(instance, set, "USER", principal(16)))
}

func TestIdentityCenterPagesEveryListWithBoundTokens(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin", "Audit", "Billing")
	user := principal(1)
	for _, set := range sets {
		l.assign(instance, set, "USER", user)
	}
	for i := 2; i < 5; i++ {
		l.assign(instance, sets[0], "USER", principal(i))
	}
	l.ok("DeleteAccountAssignment", assignment(instance, sets[0], "USER", principal(4)))
	l.advance(2 * time.Second)
	// walk follows NextToken with MaxResults 1 and returns every item.
	walk := func(op, member string, input map[string]any) []any {
		t.Helper()
		var all []any
		token := ""
		for page := 0; ; page++ {
			request := map[string]any{"MaxResults": 1}
			for k, v := range input {
				request[k] = v
			}
			if token != "" {
				request["NextToken"] = token
			}
			out := l.ok(op, request)
			items := out[member].([]any)
			if len(items) > 1 || page > 20 {
				t.Fatalf("%s page %d holds %v", op, page, items)
			}
			all = append(all, items...)
			next, more := out["NextToken"].(string)
			if !more {
				break
			}
			if len(items) != 1 || len(next) != 32 {
				t.Fatalf("%s returned a token %q with %v", op, next, items)
			}
			// A token is bound to its operation and parameters.
			for _, other := range []struct {
				op    string
				input map[string]any
			}{{"ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance}}, {"ListAccountAssignmentsForPrincipal", map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": principal(9)}}} {
				if other.op == op && reflect.DeepEqual(other.input, input) {
					continue
				}
				other.input["NextToken"] = next
				l.unchanged(400, "ValidationException", other.op, other.input)
				delete(other.input, "NextToken")
			}
			token = next
		}
		whole := l.ok(op, input)
		if _, more := whole["NextToken"]; more || !reflect.DeepEqual(whole[member], all) && len(all) > 0 {
			t.Fatalf("%s pages %v differ from the whole list %v", op, all, whole[member])
		}
		return all
	}
	if got := walk("ListAccountAssignments", "AccountAssignments", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": sets[0]}); len(got) != 3 {
		t.Fatal(got)
	}
	forPrincipal := walk("ListAccountAssignmentsForPrincipal", "AccountAssignments", map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": user})
	if len(forPrincipal) != 3 {
		t.Fatal(forPrincipal)
	}
	for i, item := range forPrincipal {
		if item.(map[string]any)["PermissionSetArn"] != sets[i] {
			t.Fatal(forPrincipal)
		}
	}
	// The account filter of the principal list keeps only that account.
	for account, want := range map[string]int{ssoAccount: 3, "111111111111": 0} {
		if got := walk("ListAccountAssignmentsForPrincipal", "AccountAssignments", map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": user, "Filter": map[string]any{"AccountId": account}}); len(got) != want {
			t.Fatal(account, got)
		}
	}
	if got := walk("ListAccountAssignmentsForPrincipal", "AccountAssignments", map[string]any{"InstanceArn": instance, "PrincipalType": "GROUP", "PrincipalId": user}); len(got) != 0 {
		t.Fatal(got)
	}
	// Rows of another account, which only a changed account setting could
	// leave behind, are kept apart by every account filter.
	empty := l.set(instance, "Empty")
	var instanceSeq, emptySeq, adminSeq int64
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", instance).Scan(&instanceSeq)
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", empty).Scan(&emptySeq)
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", sets[0]).Scan(&adminSeq)
	inject(t, l.db,
		fmt.Sprintf("INSERT INTO aws_sso_assignments(instance, permission_set, account, principal_type, principal_id, seq, active_ms) VALUES(%d,%d,'111111111111','USER','%s',900001,0)", instanceSeq, emptySeq, user),
		fmt.Sprintf("INSERT INTO aws_sso_assignments(instance, permission_set, account, principal_type, principal_id, seq, active_ms) VALUES(%d,%d,'111111111111','USER','%s',900002,0)", instanceSeq, adminSeq, principal(8)))
	if got := walk("ListAccountAssignments", "AccountAssignments", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": sets[0]}); len(got) != 3 {
		t.Fatal(got)
	}
	// Accounts are listed once each, in the order of their first assignment,
	// and only for the named permission set.
	if got := walk("ListAccountsForProvisionedPermissionSet", "AccountIds", map[string]any{"InstanceArn": instance, "PermissionSetArn": sets[0]}); !reflect.DeepEqual(got, []any{ssoAccount, "111111111111"}) {
		t.Fatal(got)
	}
	if got := walk("ListAccountsForProvisionedPermissionSet", "AccountIds", map[string]any{"InstanceArn": instance, "PermissionSetArn": empty}); !reflect.DeepEqual(got, []any{"111111111111"}) {
		t.Fatal(got)
	}
	if got := walk("ListAccountsForProvisionedPermissionSet", "AccountIds", map[string]any{"InstanceArn": instance, "PermissionSetArn": sets[1]}); !reflect.DeepEqual(got, []any{ssoAccount}) {
		t.Fatal(got)
	}
	// A permission set with several assignments is listed once.
	if got := walk("ListPermissionSetsProvisionedToAccount", "PermissionSets", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount}); !reflect.DeepEqual(got, []any{sets[0], sets[1], sets[2]}) {
		t.Fatal(got)
	}
	if got := walk("ListAccountAssignmentCreationStatus", "AccountAssignmentsCreationStatus", map[string]any{"InstanceArn": instance}); len(got) != 6 {
		t.Fatal(got)
	}
	if got := walk("ListAccountAssignmentDeletionStatus", "AccountAssignmentsDeletionStatus", map[string]any{"InstanceArn": instance}); len(got) != 1 {
		t.Fatal(got)
	}
	// Status filters: one creation and one deletion are still in progress.
	l.ok("CreateAccountAssignment", assignment(instance, sets[1], "GROUP", principal(7)))
	l.ok("DeleteAccountAssignment", assignment(instance, sets[2], "USER", user))
	for op, counts := range map[string]map[string]int{
		"ListAccountAssignmentCreationStatus": {"IN_PROGRESS": 1, "SUCCEEDED": 6, "FAILED": 0},
		"ListAccountAssignmentDeletionStatus": {"IN_PROGRESS": 1, "SUCCEEDED": 1, "FAILED": 0},
	} {
		member := "AccountAssignments" + strings.TrimPrefix(op, "ListAccountAssignment")
		for status, want := range counts {
			got := walk(op, member, map[string]any{"InstanceArn": instance, "Filter": map[string]any{"Status": status}})
			if len(got) != want {
				t.Fatalf("%s %s: %v", op, status, got)
			}
			for _, item := range got {
				entry := item.(map[string]any)
				if entry["Status"] != status || len(entry) != 3 || !uuidShape.MatchString(str(entry["RequestId"])) {
					t.Fatal(entry)
				}
				if _, ok := entry["CreatedDate"].(json.Number); !ok {
					t.Fatalf("CreatedDate is not epoch seconds: %v", entry)
				}
			}
		}
	}
}

func TestIdentityCenterRequestStatusRetention(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	set, user := sets[0], principal(1)
	first := l.assign(instance, set, "USER", user)
	describe := func(id string) reply {
		return l.call("DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": id})
	}
	count := func() int {
		return len(l.ok("ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance})["AccountAssignmentsCreationStatus"].([]any))
	}
	// Readable until 24 hours after the request, not at 24 hours.
	l.advance(24*time.Hour - 2*time.Second - time.Millisecond)
	expect(t, describe(first), 200, "")
	if count() != 1 {
		t.Fatal(count())
	}
	l.advance(time.Millisecond)
	expect(t, describe(first), 400, "ResourceNotFoundException")
	if count() != 0 || len(l.assignments(instance, set)) != 1 {
		t.Fatal("an expired request is listed, or its assignment is gone")
	}
	// The next write removes the expired record.
	l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", user))
	var stored int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignment_requests WHERE request_id=?", first).Scan(&stored)
	if stored != 0 {
		t.Fatal("the expired request record was kept")
	}
	l.advance(2 * time.Second)

	// Only the newest 1000 requests of the instance stay readable: 500
	// creations and 500 deletions later the first of them is still there,
	// and one request more pushes it out.
	var ids []string
	for i := 0; i < 500; i++ {
		ids = append(ids, l.assign(instance, set, "USER", user))
		l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", user))
		l.advance(2 * time.Second)
	}
	// The deletion above plus these 1000 make 1001; the oldest is that deletion.
	expect(t, describe(ids[0]), 200, "")
	if got := len(l.ok("ListAccountAssignmentDeletionStatus", map[string]any{"InstanceArn": instance})["AccountAssignmentsDeletionStatus"].([]any)); got != 100 {
		t.Fatal(got)
	}
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignment_requests").Scan(&stored)
	if stored != 1000 {
		t.Fatalf("%d request records are stored", stored)
	}
	// Reads apply the rule themselves: put one record back below the horizon.
	inject(t, l.db, fmt.Sprintf("INSERT INTO aws_sso_assignment_requests SELECT '00000000-0000-4000-8000-000000000000', instance, 0, permission_set_arn, account, principal_type, principal_id, 3, created_ms, done_ms FROM aws_sso_assignment_requests WHERE request_id='%s'", ids[0]))
	expect(t, describe("00000000-0000-4000-8000-000000000000"), 400, "ResourceNotFoundException")
	l.assign(instance, set, "GROUP", user)
	expect(t, describe(ids[0]), 400, "ResourceNotFoundException")
	expect(t, describe(ids[1]), 200, "")
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignment_requests").Scan(&stored)
	if stored != 1000 {
		t.Fatalf("%d request records are stored after pruning", stored)
	}
}

func TestIdentityCenterDeletingPermissionSetsAndInstances(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin", "Audit")
	set, user := sets[0], principal(1)
	remove := map[string]any{"InstanceArn": instance, "PermissionSetArn": set}
	l.ok("CreateAccountAssignment", assignment(instance, set, "USER", user))
	// Refused while an assignment is being created, exists or is being deleted.
	l.unchanged(400, "ConflictException", "DeletePermissionSet", remove)
	l.advance(2 * time.Second)
	l.unchanged(400, "ConflictException", "DeletePermissionSet", remove)
	l.ok("DeleteAccountAssignment", assignment(instance, set, "USER", user))
	l.advance(1999 * time.Millisecond)
	l.unchanged(400, "ConflictException", "DeletePermissionSet", remove)
	l.advance(time.Millisecond)
	// The other permission set never had one.
	l.ok("DeletePermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": sets[1]})
	l.ok("DeletePermissionSet", remove)
	var assignments, requests int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignments").Scan(&assignments)
	_ = l.db.QueryRow("SELECT count(*) FROM aws_sso_assignment_requests").Scan(&requests)
	if assignments != 0 || requests != 2 {
		t.Fatal(assignments, requests)
	}
	// The request records outlive the permission set and still name it.
	list := l.ok("ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance})["AccountAssignmentsCreationStatus"].([]any)
	got := l.ok("DescribeAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": list[0].(map[string]any)["RequestId"]})
	if got["AccountAssignmentCreationStatus"].(map[string]any)["PermissionSetArn"] != set {
		t.Fatal(got)
	}
	expect(t, l.call("ListAccountAssignments", map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": set}), 400, "ResourceNotFoundException")

	// Deleting the instance deletes its permission sets, assignments and requests.
	again := l.set(instance, "Admin")
	l.assign(instance, again, "USER", user)
	l.ok("CreateAccountAssignment", assignment(instance, again, "GROUP", user))
	l.ok("DeleteInstance", map[string]any{"InstanceArn": instance})
	if got := l.snapshot(); strings.Contains(got, "aws_sso_") || strings.Contains(got, "aws_catalog_resources") {
		t.Fatalf("the instance left rows behind:\n%s", got)
	}
	expect(t, l.call("ListAccountAssignmentCreationStatus", map[string]any{"InstanceArn": instance}), 400, "ResourceNotFoundException")
}

func TestIdentityCenterConcurrentAssignmentsNeverFailInternally(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	run := func(n int, input func(i int) (string, map[string]any)) map[string]int {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		got := map[string]int{}
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				op, in := input(i)
				r := l.call(op, in)
				mu.Lock()
				defer mu.Unlock()
				if r.status == 200 {
					got["ok"]++
				} else {
					got[r.code()]++
				}
				if r.status >= 500 {
					t.Errorf("%s answered %d %s", op, r.status, r.raw)
				}
			}(i)
		}
		wg.Wait()
		return got
	}
	// The same assignment from 24 callers is created once.
	if got := run(24, func(int) (string, map[string]any) {
		return "CreateAccountAssignment", assignment(instance, sets[0], "USER", principal(1))
	}); got["ok"] != 1 || got["ConflictException"] != 23 {
		t.Fatal(got)
	}
	// 24 different assignments: 14 more fit under the outstanding limit.
	if got := run(24, func(i int) (string, map[string]any) {
		return "CreateAccountAssignment", assignment(instance, sets[0], "GROUP", principal(i))
	}); got["ok"] != 14 || got["ThrottlingException"] != 10 {
		t.Fatal(got)
	}
	l.advance(2 * time.Second)
	// One assignment deleted by 24 callers, while others delete the set.
	got := run(48, func(i int) (string, map[string]any) {
		if i%2 == 0 {
			return "DeleteAccountAssignment", assignment(instance, sets[0], "USER", principal(1))
		}
		return "DeletePermissionSet", map[string]any{"InstanceArn": instance, "PermissionSetArn": sets[0]}
	})
	if got["ok"] != 1 || got["ConflictException"] != 47 {
		t.Fatal(got)
	}
	if len(l.assignments(instance, sets[0])) != 15 {
		t.Fatal("concurrent requests lost an assignment")
	}
}

// A caller is authorized on the ARNs of the request before anything is read.
// When the instance is replaced meanwhile, the write resolves the request's
// ARNs inside its transaction and never touches the replacement.
func TestIdentityCenterWriteResolvesTheRequestedInstanceInsideItsTransaction(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	var replacement string
	swapped := false
	l.hook = func(action, resource string) {
		if action != "sso:CreateAccountAssignment" || resource != sets[0] || swapped {
			return
		}
		swapped = true
		l.hook = nil
		expect(t, l.call("DeleteInstance", map[string]any{"InstanceArn": instance}), 200, "")
		replacement = str(l.ok("CreateInstance", map[string]any{"Name": "replacement"})["InstanceArn"])
	}
	expect(t, l.call("CreateAccountAssignment", assignment(instance, sets[0], "USER", principal(1))), 400, "ResourceNotFoundException")
	if !swapped || replacement == instance {
		t.Fatal("the instance was not replaced")
	}
	if got := l.snapshot(); strings.Contains(got, "aws_sso_") {
		t.Fatalf("an assignment was written for a replaced instance:\n%s", got)
	}
}

func TestIdentityCenterAssignmentWritesSurviveStorageFaults(t *testing.T) {
	setup := func(op string) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			l := newSSOLabOn(t, db)
			instance, sets := l.instance("Admin")
			if op != "CreateAccountAssignment" {
				l.assign(instance, sets[0], "USER", principal(1))
			}
			input := assignment(instance, sets[0], "USER", principal(1))
			if op == "DeletePermissionSet" {
				l.ok("DeleteAccountAssignment", input)
				l.advance(2 * time.Second)
				input = map[string]any{"InstanceArn": instance, "PermissionSetArn": sets[0]}
			}
			if op == "DeleteInstance" {
				input = map[string]any{"InstanceArn": instance}
			}
			return func(context.Context) error {
				if r := l.call(op, input); r.status != 200 {
					return errors.New(r.raw)
				}
				return nil
			}
		}
	}
	for _, op := range []string{"CreateAccountAssignment", "DeleteAccountAssignment", "DeletePermissionSet", "DeleteInstance"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup(op))
			sweepFaultsMode(t, faultRecover, setup(op))
		})
	}
}

func TestIdentityCenterReadsReportStorageFaults(t *testing.T) {
	for _, op := range []string{"ListAccountAssignments", "ListAccountAssignmentsForPrincipal", "ListAccountAssignmentCreationStatus", "DescribeAccountAssignmentCreationStatus"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				l := newSSOLabOn(t, db)
				instance, sets := l.instance("Admin")
				id := l.assign(instance, sets[0], "USER", principal(1))
				input := map[string]any{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": sets[0]}
				switch op {
				case "ListAccountAssignmentsForPrincipal":
					input = map[string]any{"InstanceArn": instance, "PrincipalType": "USER", "PrincipalId": principal(1)}
				case "ListAccountAssignmentCreationStatus":
					input = map[string]any{"InstanceArn": instance}
				case "DescribeAccountAssignmentCreationStatus":
					input = map[string]any{"InstanceArn": instance, "AccountAssignmentCreationRequestId": id}
				}
				return func(context.Context) error {
					r := l.call(op, input)
					if r.status == 500 && r.code() == "InternalServerException" {
						return errors.New(r.raw)
					}
					if r.status != 200 {
						t.Fatalf("%s answered %d %s", op, r.status, r.raw)
					}
					return nil
				}
			})
		})
	}
}

func TestIdentityCenterAccessDeniedIsHTTP400OnEveryOperation(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin")
	for op, input := range map[string]map[string]any{
		"DescribeInstance":      {"InstanceArn": instance},
		"ListInstances":         {},
		"UpdateInstance":        {"InstanceArn": instance, "Name": "n"},
		"DescribePermissionSet": {"InstanceArn": instance, "PermissionSetArn": sets[0]},
		"TagResource":           {"ResourceArn": sets[0], "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"ListTagsForResource":   {"ResourceArn": sets[0]},
		"DeleteInstance":        {"InstanceArn": instance},
	} {
		l.deny = map[string]string{"sso:" + op: "implicitDeny"}
		l.unchanged(400, "AccessDeniedException", op, input)
	}
}

// The served reference documents the statuses the wire uses: no 403, and
// AccessDeniedException under 400.
func TestIdentityCenterServedReferenceMatchesTheDeniedStatus(t *testing.T) {
	l := newSSOLab(t)
	document := l.engine.OpenAPI()[ssoModel]
	responses := document["paths"].(map[string]any)["/"].(map[string]any)["post"].(map[string]any)["responses"].(map[string]any)
	if _, served := responses["403"]; served {
		t.Fatal("the reference documents HTTP 403, which the service never answers")
	}
	if text := fmt.Sprint(responses["400"]); !strings.Contains(text, "AccessDeniedException") {
		t.Fatal(text)
	}
	l.deny = map[string]string{"sso:ListInstances": "implicitDeny"}
	denied := l.call("ListInstances", map[string]any{})
	if _, documented := responses[fmt.Sprint(denied.status)]; !documented || denied.status != 400 {
		t.Fatalf("the wire answered %d, which the reference does not document", denied.status)
	}
}

// A NextToken is bound to every parameter that selects the listed rows: a
// token sent with another permission set, principal or filter is refused,
// never read as a position in a different list.
func TestIdentityCenterTokensAreBoundToEveryListParameter(t *testing.T) {
	l := newSSOLab(t)
	instance, sets := l.instance("Admin", "Audit")
	for i := 1; i < 4; i++ {
		l.assign(instance, sets[0], "USER", principal(i))
		l.assign(instance, sets[1], "USER", principal(i))
	}
	l.assign(instance, sets[0], "GROUP", principal(1))
	var instanceSeq, setSeq int64
	_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", instance).Scan(&instanceSeq)
	for i, set := range sets {
		_ = l.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", set).Scan(&setSeq)
		// A second account per permission set gives the account list a page.
		inject(t, l.db, fmt.Sprintf("INSERT INTO aws_sso_assignments(instance, permission_set, account, principal_type, principal_id, seq, active_ms) VALUES(%d,%d,'111111111111','USER','%s',%d,0)", instanceSeq, setSeq, principal(1), 900001+i))
	}
	l.advance(2 * time.Second)
	l.ok("DeleteAccountAssignment", assignment(instance, sets[1], "USER", principal(3)))
	l.ok("DeleteAccountAssignment", assignment(instance, sets[0], "USER", principal(3)))
	forPrincipal := func(kind, id string, filter any) map[string]any {
		input := map[string]any{"InstanceArn": instance, "PrincipalType": kind, "PrincipalId": id}
		if filter != nil {
			input["Filter"] = filter
		}
		return input
	}
	cases := []struct {
		op           string
		from, others []map[string]any
	}{
		{"ListAccountAssignments", []map[string]any{{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": sets[0]}},
			[]map[string]any{{"InstanceArn": instance, "AccountId": ssoAccount, "PermissionSetArn": sets[1]}}},
		{"ListAccountsForProvisionedPermissionSet", []map[string]any{{"InstanceArn": instance, "PermissionSetArn": sets[0]}},
			[]map[string]any{{"InstanceArn": instance, "PermissionSetArn": sets[1]}}},
		{"ListAccountAssignmentsForPrincipal", []map[string]any{forPrincipal("USER", principal(1), nil)},
			[]map[string]any{forPrincipal("USER", principal(2), nil), forPrincipal("GROUP", principal(1), nil), forPrincipal("USER", principal(1), map[string]any{"AccountId": ssoAccount})}},
		{"ListAccountAssignmentCreationStatus", []map[string]any{{"InstanceArn": instance}},
			[]map[string]any{{"InstanceArn": instance, "Filter": map[string]any{"Status": "SUCCEEDED"}}}},
		{"ListAccountAssignmentDeletionStatus", []map[string]any{{"InstanceArn": instance, "Filter": map[string]any{"Status": "IN_PROGRESS"}}},
			[]map[string]any{{"InstanceArn": instance}}},
	}
	for _, c := range cases {
		input := c.from[0]
		input["MaxResults"] = 1
		token, ok := l.ok(c.op, input)["NextToken"].(string)
		if !ok {
			t.Fatalf("%s %v returned no token", c.op, input)
		}
		// The token continues its own list.
		input["NextToken"] = token
		l.ok(c.op, input)
		for _, other := range c.others {
			other["MaxResults"] = 1
			l.ok(c.op, other)
			other["NextToken"] = token
			l.unchanged(400, "ValidationException", c.op, other)
		}
	}
}
