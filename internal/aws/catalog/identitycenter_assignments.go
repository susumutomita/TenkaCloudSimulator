package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// IAM Identity Center account assignments. An assignment binds a principal
// identifier to a permission set in the simulator account. It is recorded
// state only: no identity store, IAM role, SAML provider, portal, sign-in or
// token exists, so an assignment gives nobody access to anything.
//
// CreateAccountAssignment and DeleteAccountAssignment answer with a request
// that is IN_PROGRESS for ssoStepMillis of the engine clock and SUCCEEDED
// afterwards. Nothing runs in the background: every read derives the status
// and the visibility of an assignment from the stored times and the clock.
const (
	ssoModel  = "sso-admin"
	ssoSchema = `CREATE TABLE IF NOT EXISTS aws_sso_assignments(
 instance INTEGER NOT NULL, permission_set INTEGER NOT NULL, account TEXT NOT NULL,
 principal_type TEXT NOT NULL, principal_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 active_ms INTEGER NOT NULL, removed_ms INTEGER,
 PRIMARY KEY(permission_set, account, principal_type, principal_id));
CREATE INDEX IF NOT EXISTS aws_sso_assignments_instance ON aws_sso_assignments(instance, seq);
CREATE TABLE IF NOT EXISTS aws_sso_assignment_requests(
 request_id TEXT PRIMARY KEY, instance INTEGER NOT NULL, deletion INTEGER NOT NULL,
 permission_set_arn TEXT NOT NULL, account TEXT NOT NULL, principal_type TEXT NOT NULL,
 principal_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, created_ms INTEGER NOT NULL,
 done_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_sso_assignment_requests_instance ON aws_sso_assignment_requests(instance, seq)`

	// ssoStepMillis is how long a request stays IN_PROGRESS. AWS documents no
	// duration; this is the simulator's choice.
	ssoStepMillis = 2000
	// ssoOutstandingCreations is the documented limit of outstanding
	// asynchronous CreateAccountAssignment calls (user guide, "Quotas and
	// limits in IAM Identity Center", IAM Identity Center throttle limits).
	ssoOutstandingCreations = 15
	// ssoAssignmentLimit bounds the assignments of one instance. It is a
	// simulator limit; AWS documents no quota for assignments.
	ssoAssignmentLimit = 1000
	// A request status can be read for ssoRequestRetentionMillis after the
	// request was made, and only while it is among the newest 1000 requests
	// of its instance (the OFFSET in ssoRetained). Both are simulator choices.
	ssoRequestRetentionMillis = 24 * 3600 * 1000
	// ssoPageSize is the page size without MaxResults, a simulator choice;
	// the official model only bounds MaxResults to 1-100.
	ssoPageSize = 100

	// ssoLive selects assignments that are not yet removed at clock ?: being
	// created, listed, or being deleted.
	ssoLive = "(removed_ms IS NULL OR removed_ms > ?)"
	// ssoRetained selects the request records of instance ?2 that can still
	// be read at a clock whose retention horizon is ?1.
	ssoRetained = `created_ms > ?1 AND seq >= COALESCE((SELECT seq FROM aws_sso_assignment_requests
 WHERE instance = ?2 ORDER BY seq DESC LIMIT 1 OFFSET 999), 0)`
)

// ssoInstanceUnique refuses a second instance in the account, whatever its
// Region: CreateInstance documents one instance per account across Regions.
func ssoInstanceUnique(tx querier, _ row) error {
	instances, err := listKind(tx, ssoModel, "instance")
	if err != nil {
		return err
	}
	if len(instances) > 0 {
		return &fault{kind: "limit", message: "The account already has an IAM Identity Center instance; AWS allows one instance per account across all Regions."}
	}
	return nil
}

// ssoNoProvisioningFilter refuses the ProvisioningStatus filter. The
// simulator provisions nothing, so it cannot tell a current copy of a
// permission set from an outdated one.
func ssoNoProvisioningFilter(input map[string]any) error {
	if _, ok := input["ProvisioningStatus"]; ok {
		return Failure("ValidationException", "ProvisioningStatus is not supported: the simulator creates no IAM role, so it records no provisioned version of a permission set.")
	}
	return nil
}

// ssoDeleting runs in the transaction that deletes an instance or a
// permission set. An instance takes its assignments and request records with
// it; a permission set that still has an assignment is refused.
func (q *request) ssoDeleting(tx *sql.Tx, r row) error {
	switch r.Kind {
	case "instance":
		if _, err := tx.Exec("DELETE FROM aws_sso_assignments WHERE instance=?", r.Seq); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM aws_sso_assignment_requests WHERE instance=?", r.Seq)
		return err
	case "permissionSet":
		now := q.now().UnixMilli()
		var live int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sso_assignments WHERE permission_set=? AND "+ssoLive, r.Seq, now).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return &fault{kind: "conflict", code: "ConflictException", message: "The permission set still has account assignments; delete them and wait for the deletion requests to succeed."}
		}
		_, err := tx.Exec("DELETE FROM aws_sso_assignments WHERE permission_set=?", r.Seq)
		return err
	}
	return nil
}

// ssoScope is the resolved instance and, when the operation names one, the
// permission set of a request.
type ssoScope struct {
	instance, permissionSet row
}

func (q *request) ssoText(member string) string {
	text, _ := q.input[member].(string)
	return text
}

func (q *request) ssoAccountARN(account string) string {
	return "arn:aws:sso:::account/" + account
}

// ssoAuthorize authorizes the operation on every resource the service
// authorization reference lists for it, as named by the request. It runs
// before any row is read, so a refused caller learns nothing about the store.
func (q *request) ssoAuthorize(accountMember string, permissionSet bool) error {
	var arns []string
	if accountMember != "" {
		arns = append(arns, q.ssoAccountARN(q.ssoText(accountMember)))
	}
	arns = append(arns, q.ssoText("InstanceArn"))
	if permissionSet {
		arns = append(arns, q.ssoText("PermissionSetArn"))
	}
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

// ssoResolve finds the instance of the request's Region by its ARN and, when
// asked, the permission set of that Region by its ARN. The official ARN
// patterns keep the two kinds apart, and a Region never holds two instances.
func (q *request) ssoResolve(db querier, permissionSet bool) (ssoScope, error) {
	var scope ssoScope
	arn := q.ssoText("InstanceArn")
	instance, err := findARN(db, ssoModel, arn)
	if err == nil && instance.Region != q.region {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return scope, &fault{kind: "notfound", message: "The instance " + arn + " does not exist."}
	}
	if err != nil {
		return scope, err
	}
	scope.instance = instance
	if !permissionSet {
		return scope, nil
	}
	arn = q.ssoText("PermissionSetArn")
	set, err := findARN(db, ssoModel, arn)
	if err == nil && set.Region != q.region {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return scope, &fault{kind: "notfound", message: "The permission set " + arn + " does not exist in the instance."}
	}
	if err != nil {
		return scope, err
	}
	scope.permissionSet = set
	return scope, nil
}

// ssoRead runs reads that span several rows in one read transaction, so a
// concurrent delete yields the not-found answer of one consistent state.
func (q *request) ssoRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

func (q *request) ssoProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode IAM Identity Center output")
	}
	return out.(map[string]any), nil
}

func ssoStatus(done, now int64) string {
	if done > now {
		return "IN_PROGRESS"
	}
	return "SUCCEEDED"
}

// ssoPruneRequests removes the request records of an instance that can no
// longer be read. It applies exactly the rule reads apply, so a status never
// depends on whether a later write has happened.
func ssoPruneRequests(tx *sql.Tx, instance, now int64) error {
	_, err := tx.Exec("DELETE FROM aws_sso_assignment_requests WHERE instance=?2 AND NOT ("+ssoRetained+")", now-ssoRequestRetentionMillis, instance)
	return err
}

// ssoAssign serves CreateAccountAssignment and DeleteAccountAssignment.
func ssoAssign(q *request) (map[string]any, error) {
	if err := q.ssoAuthorize("TargetId", true); err != nil {
		return nil, err
	}
	deletion := q.op.Name == "DeleteAccountAssignment"
	account, principalType, principalID := q.ssoText("TargetId"), q.ssoText("PrincipalType"), q.ssoText("PrincipalId")
	requestID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	now := q.now()
	at := now.UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		scope, err := q.ssoResolve(tx, true)
		if err != nil {
			return err
		}
		instance, set := scope.instance.Seq, scope.permissionSet.Seq
		key := []any{set, account, principalType, principalID}
		// A removed assignment no longer exists; its row only waits for this.
		if _, err := tx.Exec("DELETE FROM aws_sso_assignments WHERE permission_set=? AND account=? AND principal_type=? AND principal_id=? AND removed_ms <= ?", append(key, at)...); err != nil {
			return err
		}
		var active int64
		var removed sql.NullInt64
		err = tx.QueryRow("SELECT active_ms, removed_ms FROM aws_sso_assignments WHERE permission_set=? AND account=? AND principal_type=? AND principal_id=?", key...).Scan(&active, &removed)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case exists && removed.Valid:
			return &fault{kind: "conflict", code: "ConflictException", message: "A deletion request for this account assignment is still in progress."}
		case exists && active > at:
			return &fault{kind: "conflict", code: "ConflictException", message: "A creation request for this account assignment is still in progress."}
		case exists && !deletion:
			return &fault{kind: "conflict", code: "ConflictException", message: "The account assignment already exists."}
		case !exists && deletion:
			return &fault{kind: "notfound", message: "The account assignment does not exist."}
		}
		if deletion {
			if err := exactlyOne(tx.Exec("UPDATE aws_sso_assignments SET removed_ms=? WHERE permission_set=? AND account=? AND principal_type=? AND principal_id=? AND removed_ms IS NULL", append([]any{at + ssoStepMillis}, key...)...)); err != nil {
				return err
			}
		} else {
			var outstanding, live int
			if err := tx.QueryRow("SELECT count(*) FROM aws_sso_assignments WHERE instance=? AND active_ms > ?", instance, at).Scan(&outstanding); err != nil {
				return err
			}
			if outstanding >= ssoOutstandingCreations {
				return &fault{kind: "limit", code: "ThrottlingException", message: "The instance already has 15 outstanding CreateAccountAssignment requests; wait for one to succeed."}
			}
			if err := tx.QueryRow("SELECT count(*) FROM aws_sso_assignments WHERE instance=? AND "+ssoLive, instance, at).Scan(&live); err != nil {
				return err
			}
			if live >= ssoAssignmentLimit {
				return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator allows at most 1000 account assignments per instance."}
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if err := exactlyOne(tx.Exec("INSERT INTO aws_sso_assignments(instance, permission_set, account, principal_type, principal_id, seq, active_ms) VALUES(?,?,?,?,?,?,?)", instance, set, account, principalType, principalID, seq, at+ssoStepMillis)); err != nil {
				return err
			}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_sso_assignment_requests(request_id, instance, deletion, permission_set_arn, account, principal_type, principal_id, seq, created_ms, done_ms) VALUES(?,?,?,?,?,?,?,?,?,?)",
			requestID, instance, deletion, scope.permissionSet.ARN, account, principalType, principalID, seq, at, at+ssoStepMillis)); err != nil {
			return err
		}
		return ssoPruneRequests(tx, instance, at)
	})
	if err != nil {
		return nil, err
	}
	member := "AccountAssignmentCreationStatus"
	if deletion {
		member = "AccountAssignmentDeletionStatus"
	}
	return q.ssoProject(map[string]any{member: map[string]any{
		"Status": "IN_PROGRESS", "RequestId": requestID, "TargetId": account, "TargetType": "AWS_ACCOUNT",
		"PermissionSetArn": q.ssoText("PermissionSetArn"), "PrincipalType": principalType, "PrincipalId": principalID, "CreatedDate": now,
	}})
}

// ssoRequestKind maps a status operation to the request kind it reads and
// the members that carry the request identifier and the answer.
func (q *request) ssoRequestKind() (deletion bool, idMember, outMember string) {
	switch q.op.Name {
	case "DescribeAccountAssignmentDeletionStatus":
		return true, "AccountAssignmentDeletionRequestId", "AccountAssignmentDeletionStatus"
	case "ListAccountAssignmentDeletionStatus":
		return true, "", "AccountAssignmentsDeletionStatus"
	case "ListAccountAssignmentCreationStatus":
		return false, "", "AccountAssignmentsCreationStatus"
	}
	return false, "AccountAssignmentCreationRequestId", "AccountAssignmentCreationStatus"
}

// ssoDescribeRequest serves DescribeAccountAssignmentCreationStatus and
// DescribeAccountAssignmentDeletionStatus.
func ssoDescribeRequest(q *request) (map[string]any, error) {
	if err := q.ssoAuthorize("", false); err != nil {
		return nil, err
	}
	deletion, idMember, outMember := q.ssoRequestKind()
	id, now := q.ssoText(idMember), q.now().UnixMilli()
	var status map[string]any
	err := q.ssoRead(func(tx *sql.Tx) error {
		scope, err := q.ssoResolve(tx, false)
		if err != nil {
			return err
		}
		var set, account, principalType, principalID string
		var created, done int64
		err = tx.QueryRow("SELECT permission_set_arn, account, principal_type, principal_id, created_ms, done_ms FROM aws_sso_assignment_requests WHERE request_id=?3 AND instance=?2 AND deletion=?4 AND "+ssoRetained,
			now-ssoRequestRetentionMillis, scope.instance.Seq, id, deletion).Scan(&set, &account, &principalType, &principalID, &created, &done)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: "The request " + id + " does not exist in the instance."}
		}
		if err != nil {
			return err
		}
		status = map[string]any{
			"Status": ssoStatus(done, now), "RequestId": id, "TargetId": account, "TargetType": "AWS_ACCOUNT",
			"PermissionSetArn": set, "PrincipalType": principalType, "PrincipalId": principalID, "CreatedDate": time.UnixMilli(created).UTC(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ssoProject(map[string]any{outMember: status})
}

// ssoPage reads MaxResults and NextToken. The scope binds a token to the
// operation, the Region and everything that selects the listed rows.
func (q *request) ssoPage(scope string) (limit int, after int64, err error) {
	limit = ssoPageSize
	if value, ok := Number(q.input["MaxResults"]); ok {
		limit = int(value)
	}
	if token, ok := q.input["NextToken"].(string); ok {
		after, ok = pageAfter(token, q.op.Name, q.region, scope)
		if !ok {
			return 0, 0, &fault{kind: "token", message: "NextToken is not a token this operation returned for these parameters."}
		}
	}
	return limit, after, nil
}

// ssoListOutput cuts the rows read with one extra row down to a page and
// adds the token that continues after the last listed sequence number.
func (q *request) ssoListOutput(member, scope string, items []any, seqs []int64, limit int) (map[string]any, error) {
	out := map[string]any{}
	if len(items) > limit {
		items = items[:limit]
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, seqs[limit-1])
	}
	out[member] = items
	return q.ssoProject(out)
}

// ssoListRequests serves ListAccountAssignmentCreationStatus and
// ListAccountAssignmentDeletionStatus.
func ssoListRequests(q *request) (map[string]any, error) {
	if err := q.ssoAuthorize("", false); err != nil {
		return nil, err
	}
	deletion, _, outMember := q.ssoRequestKind()
	filter, _ := q.input["Filter"].(map[string]any)
	wanted, _ := filter["Status"].(string)
	now := q.now().UnixMilli()
	var items []any
	var seqs []int64
	var limit int
	var scopeKey string
	err := q.ssoRead(func(tx *sql.Tx) error {
		scope, err := q.ssoResolve(tx, false)
		if err != nil {
			return err
		}
		scopeKey = strconv.FormatInt(scope.instance.Seq, 10) + "\x00" + wanted
		var after int64
		if limit, after, err = q.ssoPage(scopeKey); err != nil {
			return err
		}
		// A request is IN_PROGRESS until done_ms and SUCCEEDED from then on;
		// FAILED never occurs, so that filter selects nothing.
		rows, err := tx.Query("SELECT request_id, seq, created_ms, done_ms FROM aws_sso_assignment_requests WHERE instance=?2 AND deletion=?3 AND seq > ?4 AND "+ssoRetained+
			" AND (?5 = '' OR (?5 = 'IN_PROGRESS' AND done_ms > ?6) OR (?5 = 'SUCCEEDED' AND done_ms <= ?6)) ORDER BY seq LIMIT ?7",
			now-ssoRequestRetentionMillis, scope.instance.Seq, deletion, after, wanted, now, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var seq, created, done int64
			if err := rows.Scan(&id, &seq, &created, &done); err != nil {
				return err
			}
			items = append(items, map[string]any{"Status": ssoStatus(done, now), "RequestId": id, "CreatedDate": time.UnixMilli(created).UTC()})
			seqs = append(seqs, seq)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.ssoListOutput(outMember, scopeKey, items, seqs, limit)
}

// ssoListed selects assignments a list reports at clock ?: created, and not
// yet removed.
const ssoListed = "a.active_ms <= ? AND (a.removed_ms IS NULL OR a.removed_ms > ?)"

// ssoListAssignments serves ListAccountAssignments,
// ListAccountAssignmentsForPrincipal, ListAccountsForProvisionedPermissionSet
// and ListPermissionSetsProvisionedToAccount.
func ssoListAssignments(q *request) (map[string]any, error) {
	name := q.op.Name
	accountMember := map[string]string{"ListAccountAssignments": "AccountId", "ListPermissionSetsProvisionedToAccount": "AccountId"}[name]
	bySet := name == "ListAccountAssignments" || name == "ListAccountsForProvisionedPermissionSet"
	if err := q.ssoAuthorize(accountMember, bySet); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	var items []any
	var seqs []int64
	var limit int
	var scopeKey, member string
	err := q.ssoRead(func(tx *sql.Tx) error {
		scope, err := q.ssoResolve(tx, bySet)
		if err != nil {
			return err
		}
		instance := scope.instance.Seq
		// Assignments join their permission set, so a row whose permission
		// set is gone is never listed.
		query := " FROM aws_sso_assignments a JOIN aws_catalog_resources p ON p.seq = a.permission_set WHERE a.instance = ? AND " + ssoListed
		args := []any{instance, now, now}
		scopeKey = strconv.FormatInt(instance, 10)
		bind := func(clause string, value any) {
			query += " AND " + clause
			args = append(args, value)
			// Every bound value, the permission set's sequence number
			// included, is part of the token's scope.
			scopeKey += "\x00" + clause + "\x00" + fmt.Sprint(value)
		}
		selected, order := "a.account, p.arn, a.principal_type, a.principal_id, a.seq", "a.seq"
		switch name {
		case "ListAccountAssignments":
			member = "AccountAssignments"
			bind("a.permission_set = ?", scope.permissionSet.Seq)
			bind("a.account = ?", q.ssoText("AccountId"))
		case "ListAccountAssignmentsForPrincipal":
			member = "AccountAssignments"
			bind("a.principal_type = ?", q.ssoText("PrincipalType"))
			bind("a.principal_id = ?", q.ssoText("PrincipalId"))
			if filter, ok := q.input["Filter"].(map[string]any); ok {
				if account, ok := filter["AccountId"].(string); ok {
					bind("a.account = ?", account)
				}
			}
		case "ListAccountsForProvisionedPermissionSet":
			// One row per account that has a listed assignment of the set.
			member = "AccountIds"
			bind("a.permission_set = ?", scope.permissionSet.Seq)
			selected, order = "a.account, '', '', '', min(a.seq)", "min(a.seq)"
		default:
			// One row per permission set that has a listed assignment.
			member = "PermissionSets"
			bind("a.account = ?", q.ssoText("AccountId"))
			selected, order = "'', p.arn, '', '', p.seq", "p.seq"
		}
		var after int64
		if limit, after, err = q.ssoPage(scopeKey); err != nil {
			return err
		}
		switch member {
		case "AccountIds":
			query += " GROUP BY a.account HAVING min(a.seq) > ?"
		case "PermissionSets":
			query += " AND p.seq > ? GROUP BY p.seq"
		default:
			query += " AND a.seq > ?"
		}
		rows, err := tx.Query("SELECT "+selected+query+" ORDER BY "+order+" LIMIT ?", append(args, after, limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var account, set, principalType, principalID string
			var seq int64
			if err := rows.Scan(&account, &set, &principalType, &principalID, &seq); err != nil {
				return err
			}
			switch member {
			case "AccountIds":
				items = append(items, account)
			case "PermissionSets":
				items = append(items, set)
			default:
				items = append(items, map[string]any{"AccountId": account, "PermissionSetArn": set, "PrincipalType": principalType, "PrincipalId": principalID})
			}
			seqs = append(seqs, seq)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.ssoListOutput(member, scopeKey, items, seqs, limit)
}
