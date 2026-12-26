package aws

import (
	"database/sql"
	"errors"
	"regexp"
)

// stackRequestToken is the ClientRequestToken syntax of the CloudFormation API.
var stackRequestToken = regexp.MustCompile(`^[a-zA-Z0-9][-a-zA-Z0-9]{0,127}$`)

// saveStackDeleteToken keeps the token as long as the history of the deleted
// stack: the latest 100 deletions. A deletion that failed and was requested
// again has one token for each request.
func saveStackDeleteToken(tx *sql.Tx, record StackRecord, token string) error {
	if token == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO aws_cfn_delete_tokens(stack_id,token) VALUES(?,?) ON CONFLICT DO NOTHING`, record.ID, token)
	return err
}

// deletedByToken finds the stack that an earlier request with this token deleted
// or is deleting. After DELETE_FAILED the same token starts the deletion again.
func (s *StackStore) deletedByToken(region, name, token string) (*StackRecord, error) {
	if token == "" {
		return nil, nil
	}
	deleted := StackRecord{Region: region}
	err := s.db.QueryRow(`SELECT h.stack_id,h.stack_name FROM aws_cfn_delete_tokens t JOIN aws_cfn_event_history h ON h.stack_id=t.stack_id
 WHERE h.region=? AND t.token=? AND (h.stack_id=? OR h.stack_name=?)
 AND (h.deleted=1 OR EXISTS(SELECT 1 FROM aws_cfn_stacks s WHERE s.id=h.stack_id AND json_extract(s.document,'$.Status')='DELETE_IN_PROGRESS')) LIMIT 1`, region, token, name, name).Scan(&deleted.ID, &deleted.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &deleted, nil
}
