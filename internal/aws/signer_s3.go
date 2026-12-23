package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalSignerS3 connects AWS Signer object jobs to the native S3 store. Both
// functions run in the caller's transaction, after the caller's S3 permissions
// were checked.
var LocalSignerS3 = catalog.SignerObjects{Read: readSignerSource, Write: writeRegionObject}

// readSignerSource returns one version of an object. As StartSigningJob
// documents, the source bucket must be in the Region of the profile and have
// versioning enabled. A missing version or a delete marker is sql.ErrNoRows.
func readSignerSource(ctx context.Context, tx *sql.Tx, region, bucket, key, version string) ([]byte, error) {
	q := &s3RequestTx{Tx: tx, context: ctx}
	var one int
	err := q.QueryRow("SELECT 1 FROM buckets b JOIN aws_s3_config c ON c.bucket=b.name WHERE b.name=? AND b.region=? AND c.status='Enabled'", bucket, region).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &catalog.ObjectRefusal{Message: "The source bucket must exist in this Region with versioning enabled."}
	}
	if err != nil {
		return nil, err
	}
	// An object older than the version history is its "null" version.
	if err := s3Import(q, bucket, key); err != nil {
		return nil, err
	}
	v, err := s3Scan(q.QueryRow("SELECT "+s3VersionColumns+" FROM aws_s3_versions WHERE bucket=? AND key=? AND version=? AND marker=0", bucket, key, version), key)
	return v.Data, err
}
