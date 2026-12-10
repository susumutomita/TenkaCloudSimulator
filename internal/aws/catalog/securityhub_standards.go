package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// shStandard is one standard of the built-in catalogue. The three entries,
// their names, descriptions and EnabledByDefault values are those of the
// describe-standards example in the AWS CLI command reference.
type shStandard struct {
	key, path, name, description string
	byDefault, regional          bool
}

var shStandards = []shStandard{
	{"fsbp", "aws-foundational-security-best-practices/v/1.0.0", "AWS Foundational Security Best Practices v1.0.0",
		"The AWS Foundational Security Best Practices standard is a set of automated security checks that detect when AWS accounts and deployed resources do not align to security best practices. The standard is defined by AWS security experts. This curated set of controls helps improve your security posture in AWS, and cover AWS's most popular and foundational services.", true, true},
	{"cis", "cis-aws-foundations-benchmark/v/1.2.0", "CIS AWS Foundations Benchmark v1.2.0",
		"The Center for Internet Security (CIS) AWS Foundations Benchmark v1.2.0 is a set of security configuration best practices for AWS. This Security Hub standard automatically checks for your compliance readiness against a subset of CIS requirements.", true, false},
	{"pci", "pci-dss/v/3.2.1", "PCI DSS v3.2.1",
		"The Payment Card Industry Data Security Standard (PCI DSS) v3.2.1 is an information security standard for entities that store, process, and/or transmit cardholder data. This Security Hub standard automatically checks for your compliance readiness against a subset of PCI DSS requirements.", false, true},
}

// arn is the StandardsArn in a Region. The CIS v1.2.0 ruleset ARN names
// neither a Region nor an account.
func (s shStandard) arn(region string) string {
	if !s.regional {
		return "arn:aws:securityhub:::ruleset/" + s.path
	}
	return "arn:aws:securityhub:" + region + "::standards/" + s.path
}

func (q *request) shSubscriptionARN(s shStandard) string {
	return "arn:aws:securityhub:" + q.region + ":" + q.e.cfg.Account + ":subscription/" + s.path
}

func (q *request) shControlARN(s shStandard, control string) string {
	return "arn:aws:securityhub:" + q.region + ":" + q.e.cfg.Account + ":control/" + s.path + "/" + control
}

// shStandardBy finds a catalogue entry by one of its ARNs in this Region.
func (q *request) shStandardBy(arn string, render func(shStandard) string) (shStandard, bool) {
	for _, standard := range shStandards {
		if render(standard) == arn {
			return standard, true
		}
	}
	return shStandard{}, false
}

func (q *request) shSubscription(s shStandard, status string) map[string]any {
	out := map[string]any{"StandardsSubscriptionArn": q.shSubscriptionARN(s), "StandardsArn": s.arn(q.region), "StandardsInput": map[string]any{}, "StandardsStatus": status}
	if status == "READY" {
		out["StandardsControlsUpdatable"] = "READY_FOR_UPDATES"
	}
	return out
}

// shSlice pages a list that is ordered by position.
func (q *request) shSlice(items []any, scope string, fallback int) ([]any, string, error) {
	limit, after, err := q.shPage(scope, fallback)
	if err != nil {
		return nil, "", err
	}
	if after > int64(len(items)) {
		after = int64(len(items))
	}
	items = items[after:]
	if len(items) > limit {
		return items[:limit], pageToken(q.op.Name, q.region, scope, after+int64(limit)), nil
	}
	return items, "", nil
}

func shListOutput(member string, items []any, next string) map[string]any {
	out := map[string]any{member: items}
	if next != "" {
		out["NextToken"] = next
	}
	return out
}

func shDescribeStandards(q *request) (map[string]any, error) {
	if _, err := q.shEnabledHub(q.e.store.db); err != nil {
		return nil, err
	}
	items := []any{}
	for _, standard := range shStandards {
		items = append(items, map[string]any{"StandardsArn": standard.arn(q.region), "Name": standard.name, "Description": standard.description, "EnabledByDefault": standard.byDefault})
	}
	page, next, err := q.shSlice(items, "", len(shStandards))
	if err != nil {
		return nil, err
	}
	return shListOutput("Standards", page, next), nil
}

// shEnabled reads the keys of the standards enabled in the Region.
func shEnabled(db querier, region string) (map[string]int64, error) {
	rows, err := db.Query("SELECT standard,enabled_ms FROM aws_securityhub_standard WHERE region=?", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	enabled := map[string]int64{}
	for rows.Next() {
		var key string
		var at int64
		if err := rows.Scan(&key, &at); err != nil {
			return nil, err
		}
		enabled[key] = at
	}
	return enabled, rows.Err()
}

func shCheckEnableStandards(input map[string]any) error {
	seen := map[string]bool{}
	for _, item := range anyList(input["StandardsSubscriptionRequests"]) {
		request, _ := item.(map[string]any)
		arn := dataText(request["StandardsArn"])
		if seen[arn] {
			return shInvalid("StandardsSubscriptionRequests names %s more than once.", arn)
		}
		seen[arn] = true
		if parameters, _ := request["StandardsInput"].(map[string]any); len(parameters) > 0 {
			return shInvalid("No standard of the simulator takes StandardsInput.")
		}
	}
	return nil
}

func shBatchEnableStandards(q *request) (map[string]any, error) {
	var chosen []shStandard
	for _, item := range anyList(q.input["StandardsSubscriptionRequests"]) {
		request, _ := item.(map[string]any)
		standard, known := q.shStandardBy(dataText(request["StandardsArn"]), func(s shStandard) string { return s.arn(q.region) })
		if !known {
			return nil, shInvalid("StandardsArn %s is not a standard DescribeStandards lists in this Region.", dataText(request["StandardsArn"]))
		}
		chosen = append(chosen, standard)
	}
	subscriptions := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		for _, standard := range chosen {
			if _, err := tx.Exec("INSERT INTO aws_securityhub_standard(region,standard,enabled_ms) VALUES(?,?,?) ON CONFLICT(region,standard) DO NOTHING",
				q.region, standard.key, q.now().UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, standard := range chosen {
		subscriptions = append(subscriptions, q.shSubscription(standard, "READY"))
	}
	return map[string]any{"StandardsSubscriptions": subscriptions}, nil
}

func shGetEnabledStandards(q *request) (map[string]any, error) {
	wanted, filtered := map[string]bool{}, false
	for _, arn := range anyList(q.input["StandardsSubscriptionArns"]) {
		wanted[dataText(arn)], filtered = true, true
	}
	var enabled map[string]int64
	err := q.shRead(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		var err error
		enabled, err = shEnabled(tx, q.region)
		return err
	})
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, standard := range shStandards {
		if _, on := enabled[standard.key]; on && (!filtered || wanted[q.shSubscriptionARN(standard)]) {
			items = append(items, q.shSubscription(standard, "READY"))
		}
	}
	page, next, err := q.shSlice(items, fingerprint(q.input, "NextToken", "MaxResults"), len(shStandards))
	if err != nil {
		return nil, err
	}
	return shListOutput("StandardsSubscriptions", page, next), nil
}

func shBatchDisableStandards(q *request) (map[string]any, error) {
	var chosen []shStandard
	for _, item := range anyList(q.input["StandardsSubscriptionArns"]) {
		standard, known := q.shStandardBy(dataText(item), q.shSubscriptionARN)
		if !known {
			return nil, shInvalid("StandardsSubscriptionArns must name standards subscriptions of this account and Region; %s does not.", dataText(item))
		}
		chosen = append(chosen, standard)
	}
	subscriptions := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		for _, standard := range chosen {
			result, err := tx.Exec("DELETE FROM aws_securityhub_standard WHERE region=? AND standard=?", q.region, standard.key)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return shInvalid("The standard %s is not enabled.", q.shSubscriptionARN(standard))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, standard := range chosen {
		subscriptions = append(subscriptions, q.shSubscription(standard, "DELETING"))
	}
	return map[string]any{"StandardsSubscriptions": subscriptions}, nil
}

var errSHNoSubscription = shFault("notfound", "ResourceNotFoundException", "The standards subscription or control does not exist or its standard is not enabled.")

func shDescribeStandardsControls(q *request) (map[string]any, error) {
	standard, known := q.shStandardBy(dataText(q.input["StandardsSubscriptionArn"]), q.shSubscriptionARN)
	type override struct {
		status, reason string
		updated        int64
	}
	overrides := map[string]override{}
	var enabledAt int64
	err := q.shRead(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		if !known {
			return errSHNoSubscription
		}
		err := tx.QueryRow("SELECT enabled_ms FROM aws_securityhub_standard WHERE region=? AND standard=?", q.region, standard.key).Scan(&enabledAt)
		if errors.Is(err, sql.ErrNoRows) {
			return errSHNoSubscription
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT control,status,reason,updated_ms FROM aws_securityhub_control WHERE region=? AND standard=?", q.region, standard.key)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var control string
			var o override
			if err := rows.Scan(&control, &o.status, &o.reason, &o.updated); err != nil {
				return err
			}
			overrides[control] = o
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, control := range shControls[standard.key] {
		// A control is ENABLED from the time its standard was enabled until
		// UpdateStandardsControl stores another status.
		item := map[string]any{"StandardsControlArn": q.shControlARN(standard, control.id), "ControlId": control.id, "Title": control.title,
			"SeverityRating": control.severity, "ControlStatus": "ENABLED", "ControlStatusUpdatedAt": time.UnixMilli(enabledAt).UTC()}
		if o, changed := overrides[control.id]; changed {
			item["ControlStatus"], item["ControlStatusUpdatedAt"] = o.status, time.UnixMilli(o.updated).UTC()
			if o.reason != "" {
				item["DisabledReason"] = o.reason
			}
		}
		items = append(items, item)
	}
	page, next, err := q.shSlice(items, standard.key, 100)
	if err != nil {
		return nil, err
	}
	return shListOutput("Controls", page, next), nil
}

func shCheckUpdateControl(input map[string]any) error {
	status, sent := input["ControlStatus"].(string)
	if !sent {
		return shInvalid("ControlStatus is required to change a control.")
	}
	if _, reason := input["DisabledReason"]; status == "DISABLED" && !reason {
		return shInvalid("DisabledReason is required to disable a control.")
	}
	return nil
}

func shUpdateStandardsControl(q *request) (map[string]any, error) {
	arn := dataText(q.input["StandardsControlArn"])
	var standard shStandard
	control, known := "", false
	for _, candidate := range shStandards {
		if id, ok := strings.CutPrefix(arn, q.shControlARN(candidate, "")); ok {
			for _, entry := range shControls[candidate.key] {
				if entry.id == id {
					standard, control, known = candidate, id, true
				}
			}
		}
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		if !known {
			return errSHNoSubscription
		}
		var enabledAt int64
		err := tx.QueryRow("SELECT enabled_ms FROM aws_securityhub_standard WHERE region=? AND standard=?", q.region, standard.key).Scan(&enabledAt)
		if errors.Is(err, sql.ErrNoRows) {
			return errSHNoSubscription
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO aws_securityhub_control(region,standard,control,status,reason,updated_ms) VALUES(?,?,?,?,?,?)
			ON CONFLICT(region,standard,control) DO UPDATE SET status=excluded.status,reason=excluded.reason,updated_ms=excluded.updated_ms`,
			q.region, standard.key, control, q.input["ControlStatus"], dataText(q.input["DisabledReason"]), q.now().UnixMilli())
		return err
	})
}

func shCheckMembers(input map[string]any) error {
	for _, item := range anyList(input["AccountDetails"]) {
		details, _ := item.(map[string]any)
		if !shAccountID.MatchString(dataText(details["AccountId"])) {
			return shInvalid("AccountId must be a 12-digit AWS account ID.")
		}
	}
	for _, item := range anyList(input["AccountIds"]) {
		if !shAccountID.MatchString(dataText(item)) {
			return shInvalid("AccountIds must hold 12-digit AWS account IDs.")
		}
	}
	if _, sent := input["AccountIds"]; sent && len(anyList(input["AccountIds"])) == 0 {
		return shInvalid("AccountIds needs at least one account ID.")
	}
	return nil
}

func shUnprocessed(account, reason string) map[string]any {
	return map[string]any{"AccountId": account, "ProcessingResult": reason}
}

func shCreateMembers(q *request) (map[string]any, error) {
	unprocessed := []any{}
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		unprocessed = unprocessed[:0]
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		for _, item := range anyList(q.input["AccountDetails"]) {
			details, _ := item.(map[string]any)
			account := dataText(details["AccountId"])
			if account == q.e.cfg.Account {
				unprocessed = append(unprocessed, shUnprocessed(account, "The administrator account cannot be its own member."))
				continue
			}
			result, err := tx.Exec("INSERT INTO aws_securityhub_member(region,account_id,email,updated_ms) VALUES(?,?,?,?) ON CONFLICT(region,account_id) DO NOTHING",
				q.region, account, dataText(details["Email"]), now)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				unprocessed = append(unprocessed, shUnprocessed(account, "The account is already a member of this administrator account."))
			}
		}
		var members int
		if err := tx.QueryRow("SELECT COUNT(*) FROM aws_securityhub_member WHERE region=?", q.region).Scan(&members); err != nil {
			return err
		}
		if members > shMemberQuota {
			return shFault("limit", "LimitExceededException", "An administrator account has at most 10000 member accounts in each Region.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"UnprocessedAccounts": unprocessed}, nil
}

// shMember renders a member record. Every member has the status Created:
// no invitation is sent, so none can be accepted.
func (q *request) shMember(account, email string, updated int64) map[string]any {
	out := map[string]any{"AccountId": account, "MasterId": q.e.cfg.Account, "AdministratorId": q.e.cfg.Account, "MemberStatus": "Created", "UpdatedAt": time.UnixMilli(updated).UTC()}
	if email != "" {
		out["Email"] = email
	}
	return out
}

func shGetMembers(q *request) (map[string]any, error) {
	members, unprocessed := []any{}, []any{}
	err := q.shRead(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, item := range anyList(q.input["AccountIds"]) {
			account := dataText(item)
			if seen[account] {
				continue
			}
			seen[account] = true
			var email string
			var updated int64
			err := tx.QueryRow("SELECT email,updated_ms FROM aws_securityhub_member WHERE region=? AND account_id=?", q.region, account).Scan(&email, &updated)
			if errors.Is(err, sql.ErrNoRows) {
				unprocessed = append(unprocessed, shUnprocessed(account, "The account is not a member of this administrator account."))
				continue
			}
			if err != nil {
				return err
			}
			members = append(members, q.shMember(account, email, updated))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Members": members, "UnprocessedAccounts": unprocessed}, nil
}

func shListMembers(q *request) (map[string]any, error) {
	// The documented default of OnlyAssociated is TRUE: only members whose
	// status is Enabled. No member of the simulator reaches that status.
	all := false
	if only, sent := q.input["OnlyAssociated"].(bool); sent {
		all = !only
	}
	scope := "associated"
	if all {
		scope = "all"
	}
	limit, after, err := q.shPage(scope, shMembersPage)
	if err != nil {
		return nil, err
	}
	members, next := []any{}, ""
	err = q.shRead(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		if !all {
			return nil
		}
		rows, err := tx.Query("SELECT seq,account_id,email,updated_ms FROM aws_securityhub_member WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			var seq, updated int64
			var account, email string
			if err := rows.Scan(&seq, &account, &email, &updated); err != nil {
				return err
			}
			if len(members) == limit {
				next = pageToken(q.op.Name, q.region, scope, last)
				break
			}
			members, last = append(members, q.shMember(account, email, updated)), seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return shListOutput("Members", members, next), nil
}

func shDeleteMembers(q *request) (map[string]any, error) {
	unprocessed := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		unprocessed = unprocessed[:0]
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, item := range anyList(q.input["AccountIds"]) {
			account := dataText(item)
			if seen[account] {
				continue
			}
			seen[account] = true
			result, err := tx.Exec("DELETE FROM aws_securityhub_member WHERE region=? AND account_id=?", q.region, account)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				unprocessed = append(unprocessed, shUnprocessed(account, "The account is not a member of this administrator account."))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"UnprocessedAccounts": unprocessed}, nil
}
