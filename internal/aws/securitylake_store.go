package aws

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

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
	RoleID: func(ctx context.Context, db *sql.DB, role string) (string, error) {
		current, err := iamReadRole(ctx, db, role, false)
		if slMissing(err) {
			return "", nil
		}
		return current.RoleID, err
	},
	Grant: func(ctx context.Context, tx *sql.Tx, role, roleID, trust, policy string, create bool) (string, error) {
		owned, err := slOwnRole(ctx, tx, role, roleID)
		switch {
		case err == nil && owned:
			err = slReplaceTrust(ctx, tx, role, roleID, trust)
		case err == nil && !create:
			return "", nil
		case err == nil:
			// This refuses a name that another role has.
			var made IAMRole
			made, err = iamCreateRoleTx(ctx, tx, role, trust, "Security Lake subscriber access", 3600, "")
			roleID = made.RoleID
		}
		if err != nil {
			return "", slRefusal(err)
		}
		if policy != "" {
			err = iamPutRolePolicyTx(ctx, tx, role, slRolePolicy, policy, roleID)
		} else if err = iamDeleteRolePolicyTx(ctx, tx, role, slRolePolicy, roleID); slMissing(err) {
			err = nil
		}
		return roleID, slRefusal(err)
	},
	Revoke: func(ctx context.Context, tx *sql.Tx, role, roleID string) error {
		if owned, err := slOwnRole(ctx, tx, role, roleID); err != nil || !owned {
			return slRefusal(err)
		}
		if err := iamDeleteRolePolicyTx(ctx, tx, role, slRolePolicy, roleID); err != nil && !slMissing(err) {
			return slRefusal(err)
		}
		return slRefusal(iamDeleteRoleTx(ctx, tx, role, roleID))
	},
	Queue: func(ctx context.Context, tx *sql.Tx, region, queue string) (string, error) {
		if _, err := sqsQueueContextTx(ctx, tx, region, queue); err == nil {
			return "", &catalog.ObjectRefusal{Message: "A queue named " + queue + " already exists, and it is not the subscriber's."}
		} else if !errors.Is(err, errQueueMissing) {
			return "", err
		}
		made, err := sqsCreateQueueTx(tx, region, SQSQueue{Name: queue, VisibilityTimeout: 30, RetentionSeconds: 345600})
		return slQueueMade(made), slRefusal(err)
	},
	QueueStands: slQueueStands,
	DropQueue: func(ctx context.Context, tx *sql.Tx, region, queue, made string) error {
		if stands, err := slQueueStands(ctx, tx, region, queue, made); err != nil || !stands {
			return err
		}
		return slRefusal(sqsDeleteQueueTx(tx, region, queue))
	},
}

func slQueueStands(ctx context.Context, tx *sql.Tx, region, queue, made string) (bool, error) {
	current, err := sqsQueueContextTx(ctx, tx, region, queue)
	if errors.Is(err, errQueueMissing) {
		return false, nil
	}
	return err == nil && slQueueMade(current) == made, err
}

// slQueueMade tells a queue from a later one with the same name by its time of
// creation, which the store keeps to the millisecond.
func slQueueMade(q SQSQueue) string { return strconv.FormatFloat(q.Created, 'g', -1, 64) }

// slOwnRole reports whether the role that has the name now is the one with that
// unique ID. IAM gives a role that is created again under the name a new ID.
func slOwnRole(ctx context.Context, tx *sql.Tx, name, roleID string) (bool, error) {
	role, err := iamReadRole(ctx, tx, name, false)
	if slMissing(err) {
		return false, nil
	}
	return err == nil && role.RoleID == roleID, err
}

// slReplaceTrust does what IAMRoleStore.UpdateTrust does, in the caller's
// transaction. The provenance gate pins the file of that method.
func slReplaceTrust(ctx context.Context, tx *sql.Tx, name, roleID, trust string) error {
	if _, err := iamTrust(trust); err != nil {
		return err
	}
	return iamExactlyOne(tx.ExecContext(ctx, "UPDATE aws_iam_roles SET trust=? WHERE name=? AND role_id=? AND deleted=0", trust, name, roleID))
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
