package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// slRolePolicy is the inline policy that holds a subscriber's permissions.
const slRolePolicy = "AmazonSecurityLakeSubscriberAccess"

// LocalSecurityLake keeps the resources of Amazon Security Lake in the native
// S3, IAM and SQS stores, so their own request paths enforce the access.
var LocalSecurityLake = &catalog.SecurityLakeResources{
	Objects: catalog.B2BIObjects{Write: func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error {
		return writeRegionObject(ctx, tx, region, bucket, key, "application/x-ndjson", data)
	}},
	Bucket: func(ctx context.Context, tx *sql.Tx, region, bucket string) error {
		return slRefusal(s3CreateBucket(&s3RequestTx{Tx: tx, context: ctx}, bucket, region))
	},
	RoleExists: func(ctx context.Context, db *sql.DB, role string) (bool, error) {
		_, err := iamReadRole(ctx, db, role, false)
		if slMissing(err) {
			return false, nil
		}
		return err == nil, err
	},
	Grant: func(ctx context.Context, tx *sql.Tx, role, trust, policy string, create bool) (bool, error) {
		err := slReplaceTrust(ctx, tx, role, trust)
		if slMissing(err) {
			if !create {
				return false, nil
			}
			_, err = iamCreateRoleTx(ctx, tx, role, trust, "Security Lake subscriber access", 3600, "")
		}
		if err != nil {
			return false, slRefusal(err)
		}
		if policy != "" {
			return true, slRefusal(iamPutRolePolicyTx(ctx, tx, role, slRolePolicy, policy))
		}
		if err = iamDeleteRolePolicyTx(ctx, tx, role, slRolePolicy); slMissing(err) {
			return true, nil
		}
		return true, slRefusal(err)
	},
	Revoke: func(ctx context.Context, tx *sql.Tx, role string) error {
		if err := iamDeleteRolePolicyTx(ctx, tx, role, slRolePolicy); err != nil && !slMissing(err) {
			return slRefusal(err)
		}
		if err := iamDeleteRoleTx(ctx, tx, role); err != nil && !slMissing(err) {
			return slRefusal(err)
		}
		return nil
	},
	Queue: func(_ context.Context, tx *sql.Tx, region, queue string) error {
		_, err := sqsCreateQueueTx(tx, region, SQSQueue{Name: queue, VisibilityTimeout: 30, RetentionSeconds: 345600})
		return slRefusal(err)
	},
	DropQueue: func(_ context.Context, tx *sql.Tx, region, queue string) error {
		if err := sqsDeleteQueueTx(tx, region, queue); err != nil && err != error(errQueueMissing) {
			return slRefusal(err)
		}
		return nil
	},
}

// slReplaceTrust does what IAMRoleStore.UpdateTrust does, in the caller's
// transaction. The provenance gate pins the file of that method.
func slReplaceTrust(ctx context.Context, tx *sql.Tx, name, trust string) error {
	if _, err := iamTrust(trust); err != nil {
		return err
	}
	role, err := iamReadRole(ctx, tx, name, false)
	if err != nil {
		return err
	}
	return iamExactlyOne(tx.ExecContext(ctx, "UPDATE aws_iam_roles SET trust=? WHERE name=? AND role_id=? AND deleted=0", trust, role.RoleName, role.RoleID))
}

func slMissing(err error) bool {
	var failure ssmFailure
	return errors.As(err, &failure) && failure.code == "NoSuchEntity"
}

// slRefusal keeps the reason of a native store that refused the change.
func slRefusal(err error) error {
	var object *core.Error
	var role ssmFailure
	var queue sqsFailure
	switch {
	case errors.As(err, &object):
		return &catalog.ObjectRefusal{Message: object.Message}
	case errors.As(err, &role):
		return &catalog.ObjectRefusal{Message: role.message}
	case errors.As(err, &queue):
		return &catalog.ObjectRefusal{Message: queue.message}
	}
	return err
}
