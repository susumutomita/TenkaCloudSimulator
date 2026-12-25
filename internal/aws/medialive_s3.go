package aws

import (
	"context"
	"database/sql"
	"path"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalMediaLive lets a running AWS Elemental MediaLive channel read its
// inputs from the native S3 store and write its outputs there, with the
// permissions of the role of the channel.
func LocalMediaLive() catalog.MediaLiveIO {
	return catalog.MediaLiveIO{
		Role: func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error) {
			return serviceRoleDecision(ctx, tx, roleARN, "medialive.amazonaws.com",
				&catalog.ObjectRefusal{Message: "The role of the channel must exist in this account and trust medialive.amazonaws.com without a condition."})
		},
		Objects: catalog.B2BIObjects{Read: core.ReadObjectSnapshot, Bucket: checkB2BIBucket,
			Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
				contentType := map[string]string{".m3u8": "application/vnd.apple.mpegurl", ".ac3": "audio/ac3", ".eac3": "audio/eac3"}[path.Ext(key)]
				return writeRegionObject(ctx, tx, region, bucket, key, contentType, data)
			}},
		Delete: func(ctx context.Context, tx *sql.Tx, region, bucket, key string) error {
			if err := checkB2BIBucket(ctx, tx, region, bucket); err != nil {
				return err
			}
			return storageGatewayDelete(ctx, tx, bucket, key)
		},
	}
}
