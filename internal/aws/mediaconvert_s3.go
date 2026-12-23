package aws

import (
	"context"
	"database/sql"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalMediaConvert lets AWS Elemental MediaConvert jobs read and write the
// native S3 store with the permissions of the role of the job.
func LocalMediaConvert() catalog.MediaConvertIO {
	return catalog.MediaConvertIO{
		Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
			return serviceRoleDecision(ctx, tx, roleARN, "mediaconvert.amazonaws.com",
				&catalog.MediaConvertFailure{Code: 1433, Message: "Unable to assume role. The role must exist in this account and trust mediaconvert.amazonaws.com without a condition."})
		},
		Objects: catalog.B2BIObjects{Read: core.ReadObjectSnapshot, Bucket: checkB2BIBucket,
			Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
				contentType := "application/octet-stream"
				if strings.HasSuffix(key, ".wav") {
					contentType = "audio/wav"
				}
				return writeRegionObject(ctx, tx, region, bucket, key, contentType, data)
			}},
	}
}
