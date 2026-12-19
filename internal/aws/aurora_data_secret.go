package aws

import (
	"context"
	"database/sql"
	"errors"
)

// LocalAuroraSecret reads the AWSCURRENT SecretString of a secret named by
// its full ARN in a Region of the native Secrets Manager, inside the
// caller's transaction, for the RDS Data API of the service catalog. It
// performs no authorization: the caller has checked
// secretsmanager:GetSecretValue on the ARN before its transaction began.
func LocalAuroraSecret(ctx context.Context, tx *sql.Tx, region, arn string) (string, bool, error) {
	if !secretRegion(region) || !secretFullARN(region, arn) {
		return "", false, nil
	}
	meta, err := secretResolve(ctx, tx, region, arn)
	var failure secretFailure
	if errors.As(err, &failure) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	current, err := secretCurrent(ctx, tx, region, meta.ARN)
	if err != nil {
		return "", false, err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT value FROM aws_secret_versions WHERE region=? AND arn=? AND version_id=?", region, meta.ARN, current).Scan(&raw); err != nil {
		return "", false, err
	}
	return string(raw), true, nil
}
