package catalog

import (
	"database/sql"
	"slices"
	"time"
)

// The response team access, proactive engagement and emergency contact
// operations store settings only. The simulator contacts nobody and grants
// the Shield Response Team nothing.

func shieldInvalidOp(message string) error {
	return &fault{kind: "conflict", code: "InvalidOperationException", message: message}
}

// shieldUpdate reads the subscription and applies change inside one transaction.
func shieldUpdate(q *request, change func(*shieldSub) error) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		s, err := q.shieldCurrent(tx)
		if err != nil {
			return err
		}
		if err := change(s); err != nil {
			return err
		}
		return shieldSave(tx, s)
	})
}

func shieldHasPhone(contacts []any) bool {
	for _, c := range contacts {
		if phone, _ := c.(map[string]any)["PhoneNumber"].(string); phone != "" {
			return true
		}
	}
	return false
}

func shieldContacts(q *request) []any {
	contacts, _ := q.input["EmergencyContactList"].([]any)
	return contacts
}

func shieldAssociateProactive(q *request) (map[string]any, error) {
	contacts := shieldContacts(q)
	if !shieldHasPhone(contacts) {
		return nil, Failure("InvalidParameterException", "The emergency contact list needs at least one phone number.")
	}
	return shieldUpdate(q, func(s *shieldSub) error {
		s.contacts, s.proactive = contacts, "ENABLED"
		return nil
	})
}

func shieldUpdateContacts(q *request) (map[string]any, error) {
	contacts := shieldContacts(q)
	return shieldUpdate(q, func(s *shieldSub) error {
		if s.proactive == "ENABLED" && !shieldHasPhone(contacts) {
			return Failure("InvalidParameterException", "With proactive engagement enabled the contact list needs at least one phone number.")
		}
		s.contacts = contacts
		return nil
	})
}

func shieldSetProactive(status string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		return shieldUpdate(q, func(s *shieldSub) error {
			if s.proactive == "" {
				return shieldInvalidOp("Proactive engagement has not been initialized with AssociateProactiveEngagementDetails.")
			}
			if s.proactive == status {
				return shieldInvalidOp("Proactive engagement is already " + status + ".")
			}
			if status == "ENABLED" && !shieldHasPhone(s.contacts) {
				return shieldInvalidOp("Proactive engagement needs at least one phone number in the contact list.")
			}
			s.proactive = status
			return nil
		})
	}
}

func shieldDescribeContacts(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	s, err := q.shieldCurrent(q.e.store.db)
	if err != nil {
		return nil, err
	}
	return map[string]any{"EmergencyContactList": s.contacts}, nil
}

func shieldAssociateRole(q *request) (map[string]any, error) {
	role, _ := q.input["RoleArn"].(string)
	return shieldUpdate(q, func(s *shieldSub) error {
		s.role = role
		return nil
	})
}

func shieldDisassociateRole(q *request) (map[string]any, error) {
	return shieldUpdate(q, func(s *shieldSub) error {
		if s.role == "" {
			return shieldInvalidOp("No role is associated with the subscription.")
		}
		s.role = ""
		return nil
	})
}

func shieldAssociateBucket(q *request) (map[string]any, error) {
	bucket, _ := q.input["LogBucket"].(string)
	return shieldUpdate(q, func(s *shieldSub) error {
		if s.role == "" {
			return &fault{kind: "validation", code: "NoAssociatedRoleException", message: "Associate a role with AssociateDRTRole before sharing a log bucket."}
		}
		if slices.Contains(s.buckets, any(bucket)) {
			return shieldInvalidOp("The log bucket is already associated.")
		}
		if len(s.buckets) >= shieldBucketLimit {
			return &fault{kind: "limit", code: "LimitsExceededException", message: "At most 10 log buckets can be associated."}
		}
		s.buckets = append(s.buckets, bucket)
		return nil
	})
}

func shieldDisassociateBucket(q *request) (map[string]any, error) {
	bucket, _ := q.input["LogBucket"].(string)
	return shieldUpdate(q, func(s *shieldSub) error {
		i := slices.Index(s.buckets, any(bucket))
		if i < 0 {
			return shieldMissing("The log bucket is not associated.")
		}
		s.buckets = slices.Delete(s.buckets, i, i+1)
		return nil
	})
}

func shieldDescribeAccess(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	s, err := q.shieldCurrent(q.e.store.db)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"LogBucketList": s.buckets}
	if s.role != "" {
		out["RoleArn"] = s.role
	}
	return out, nil
}

// shieldListAttacks lists no attack: none ever happens in the simulator.
func shieldListAttacks(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	if _, sent := q.input["NextToken"]; sent {
		return nil, Failure("InvalidParameterException", "No attack listing was ever continued by this simulator, so the NextToken is not valid.")
	}
	for _, member := range []string{"StartTime", "EndTime"} {
		window, _ := q.input[member].(map[string]any)
		from, hasFrom := window["FromInclusive"].(time.Time)
		to, hasTo := window["ToExclusive"].(time.Time)
		if hasFrom && hasTo && !from.Before(to) {
			return nil, Failure("InvalidParameterException", member+" must have FromInclusive before ToExclusive.")
		}
	}
	return map[string]any{"AttackSummaries": []any{}}, nil
}

// shieldDescribeAttack answers every attack ID with the documented error for
// an attack that does not exist.
func shieldDescribeAttack(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	return nil, Failure("AccessDeniedException", "The attack does not exist, or you do not have permission to access it.")
}

// shieldAttackStatistics reports zero attacks for the documented range: from
// midnight UTC one year ago to midnight UTC today.
func shieldAttackStatistics(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	today := q.now().Truncate(24 * time.Hour)
	return map[string]any{
		"TimeRange": map[string]any{"FromInclusive": today.AddDate(-1, 0, 0), "ToExclusive": today},
		"DataItems": []any{map[string]any{"AttackCount": int64(0)}},
	}, nil
}
