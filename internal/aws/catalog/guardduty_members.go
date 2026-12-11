package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

// Member accounts are stored with the relationship status Created: the
// administrator has added the account, but no invitation is sent and no
// other account exists in the simulator to accept one.
const guardDutyMemberCreated = "Created"

const guardDutyNotMember = "The account is not a member of this GuardDuty administrator account."

// guardDutyEmail applies the email rules of the official AccountDetail.Email
// documentation.
func guardDutyEmail(email string) bool {
	if len(email) < 6 || len(email) > 64 || strings.Count(email, "@") != 1 {
		return false
	}
	for i := 0; i < len(email); i++ {
		if email[i] >= 0x80 {
			return false
		}
	}
	local, domain, _ := strings.Cut(email, "@")
	if local == "" || strings.HasPrefix(local, ".") || strings.ContainsAny(local, " \t\r\n\v\f\"'()<>[]:,\\|%&") {
		return false
	}
	if domain == "" || !strings.Contains(domain, ".") || strings.IndexFunc(domain, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.')
	}) >= 0 {
		return false
	}
	first, last := domain[0], domain[len(domain)-1]
	return first != '.' && first != '-' && last != '.' && last != '-'
}

var guardDutyAccountPattern = regexp.MustCompile(`^[0-9]{12}$`)

func guardDutyAccountID(id string) bool { return guardDutyAccountPattern.MatchString(id) }

func guardDutyUnprocessed(id, result string) map[string]any {
	return map[string]any{"AccountId": id, "Result": result}
}

func guardDutyCreateMembers(q *request) (map[string]any, error) {
	details, _ := q.input["AccountDetails"].([]any)
	type member struct{ id, email string }
	var members []member
	for _, item := range details {
		detail, _ := item.(map[string]any)
		id, _ := detail["AccountId"].(string)
		email, _ := detail["Email"].(string)
		if !guardDutyAccountID(id) {
			return nil, guardDutyInvalid("AccountId %q is not a 12-digit AWS account ID.", id)
		}
		if !guardDutyEmail(email) {
			return nil, guardDutyInvalid("The email address of account %s does not follow the documented email address rules.", id)
		}
		members = append(members, member{id, email})
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	unprocessed := []any{}
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		detector, err := q.guardDutyDetector(tx)
		if err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_guardduty_members WHERE detector_arn=?", detector.ARN).Scan(&count); err != nil {
			return err
		}
		for _, m := range members {
			if m.id == q.e.cfg.Account {
				unprocessed = append(unprocessed, guardDutyUnprocessed(m.id, "An AWS account cannot be a GuardDuty administrator account and member account at the same time."))
				continue
			}
			n, err := guardDutyAffected(tx.Exec("INSERT INTO aws_guardduty_members(detector_arn,account_id,email,updated_ms) VALUES(?,?,?,?) ON CONFLICT(detector_arn,account_id) DO NOTHING", detector.ARN, m.id, m.email, now))
			if err != nil {
				return err
			}
			if n == 0 {
				unprocessed = append(unprocessed, guardDutyUnprocessed(m.id, "The account is already a member of this GuardDuty administrator account."))
				continue
			}
			if count++; count > guardDutyMemberLimit {
				return guardDutyInvalid("An administrator account can have at most %d member accounts added by invitation.", guardDutyMemberLimit)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.guardDutyOutput(map[string]any{"UnprocessedAccounts": unprocessed})
}

func (q *request) guardDutyOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode GuardDuty output")
	}
	return raw.(map[string]any), nil
}

func (q *request) guardDutyMember(id, email string, updated int64) map[string]any {
	return map[string]any{
		"AccountId": id, "Email": email, "MasterId": q.e.cfg.Account, "AdministratorId": q.e.cfg.Account,
		"RelationshipStatus": guardDutyMemberCreated, "UpdatedAt": guardDutyTime(updated),
	}
}

// guardDutyAccountIDs returns AccountIds, refusing any that is not a 12-digit
// account ID as CreateMembers does.
func guardDutyAccountIDs(q *request) ([]string, error) {
	ids := guardDutyStrings(q.input["AccountIds"])
	for _, id := range ids {
		if !guardDutyAccountID(id) {
			return nil, guardDutyInvalid("AccountId %q is not a 12-digit AWS account ID.", id)
		}
	}
	return ids, nil
}

func guardDutyGetMembers(q *request) (map[string]any, error) {
	ids, err := guardDutyAccountIDs(q)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return q.guardDutyRead(func(tx *sql.Tx, detector row) (map[string]any, error) {
		members, unprocessed := []any{}, []any{}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			var email string
			var updated int64
			err := tx.QueryRow("SELECT email,updated_ms FROM aws_guardduty_members WHERE detector_arn=? AND account_id=?", detector.ARN, id).Scan(&email, &updated)
			if errors.Is(err, sql.ErrNoRows) {
				unprocessed = append(unprocessed, guardDutyUnprocessed(id, guardDutyNotMember))
				continue
			}
			if err != nil {
				return nil, err
			}
			members = append(members, q.guardDutyMember(id, email, updated))
		}
		return map[string]any{"Members": members, "UnprocessedAccounts": unprocessed}, nil
	})
}

func guardDutyListMembers(q *request) (map[string]any, error) {
	onlyAssociated := true
	if value, ok := q.input["OnlyAssociated"].(string); ok {
		switch value {
		case "true":
		case "false":
			onlyAssociated = false
		default:
			return nil, guardDutyInvalid("OnlyAssociated must be true or false.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return q.guardDutyRead(func(tx *sql.Tx, detector row) (map[string]any, error) {
		members := []any{}
		// Every stored member has the status Created, which is not associated.
		if !onlyAssociated {
			rows, err := tx.Query("SELECT account_id,email,updated_ms FROM aws_guardduty_members WHERE detector_arn=? ORDER BY seq", detector.ARN)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				var id, email string
				var updated int64
				if err := rows.Scan(&id, &email, &updated); err != nil {
					return nil, err
				}
				members = append(members, q.guardDutyMember(id, email, updated))
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		out := map[string]any{}
		return out, q.guardDutyPage(tx, members, "Members", out)
	})
}

func guardDutyDeleteMembers(q *request) (map[string]any, error) {
	ids, err := guardDutyAccountIDs(q)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	unprocessed := []any{}
	err = q.commit(func(tx *sql.Tx) error {
		detector, err := q.guardDutyDetector(tx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			n, err := guardDutyAffected(tx.Exec("DELETE FROM aws_guardduty_members WHERE detector_arn=? AND account_id=?", detector.ARN, id))
			if err != nil {
				return err
			}
			if n == 0 {
				unprocessed = append(unprocessed, guardDutyUnprocessed(id, guardDutyNotMember))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.guardDutyOutput(map[string]any{"UnprocessedAccounts": unprocessed})
}
