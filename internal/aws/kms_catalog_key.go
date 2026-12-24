package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"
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

// LocalKMSKeyOrAlias is LocalKMSKey for a service whose key member also takes
// the name or the ARN of a customer alias of this account and Region. An alias
// that does not exist is reported as an absent key.
func LocalKMSKeyOrAlias(ctx context.Context, tx *sql.Tx, region, key string) (arn string, exists, enabled bool, err error) {
	if !strings.HasPrefix(strings.TrimPrefix(key, kmsAliasARN(region, "")), "alias/") {
		return LocalKMSKey(ctx, tx, region, key)
	}
	// The alias table is created with the first alias request.
	var created int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='aws_kms_aliases'`).Scan(&created); err != nil || created == 0 {
		return "", false, false, err
	}
	id, err := (&KMSAliasStore{region: region}).ResolveAliasTx(ctx, tx, key)
	var failure kmsError
	if errors.As(err, &failure) && (failure.code == "NotFoundException" || failure.code == "ValidationException") {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return LocalKMSKey(ctx, tx, region, id)
}
