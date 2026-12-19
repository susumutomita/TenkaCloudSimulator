package aws

import (
	"context"
	"database/sql"
	"errors"
)

// LocalKMSKey resolves a customer managed key for another local service inside
// that service's transaction. key is a key ID or the key ARN of this account
// and Region; any other text, and a key that does not exist, is reported as
// absent. A disabled key and a key pending deletion exist but are not enabled.
func LocalKMSKey(ctx context.Context, tx *sql.Tx, region, key string) (arn string, exists, enabled bool, err error) {
	id, err := kmsID(region, key)
	if err != nil {
		return "", false, false, nil
	}
	stored, err := kmsRead(ctx, tx, region, id)
	var failure kmsError
	if errors.As(err, &failure) && failure.code == "NotFoundException" {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return stored.metadata.Arn, true, stored.metadata.KeyState == "Enabled", nil
}
