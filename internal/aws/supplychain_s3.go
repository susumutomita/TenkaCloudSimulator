package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// LocalSupplyChainS3 gives AWS Supply Chain the native S3 objects that the IAM
// policy of an author allows now. Policies are read in the caller's
// transaction, so a run sees one state of permissions and objects.
var LocalSupplyChainS3 = &catalog.SupplyChainObjects{
	Author: func(ctx context.Context, tx *sql.Tx, principal string) (catalog.SupplyChainAuthor, error) {
		author := catalog.SupplyChainAuthor{Principal: principal}
		// The session knows its role better than the name does: the role may have
		// been created again since the credentials were issued.
		if caller, ok := SDKIdentityFromContext(ctx); ok && caller.Principal == principal && strings.HasPrefix(caller.UserID, "AROA") {
			author.Role, _, _ = strings.Cut(caller.UserID, ":")
			return author, nil
		}
		err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT role_id FROM aws_iam_roles WHERE name=? AND deleted=0),'')", principal).Scan(&author.Role)
		return author, err
	},
	Bucket: func(ctx context.Context, tx *sql.Tx, region, bucket string) error {
		var found bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM buckets WHERE name=? AND region=?)", bucket, region).Scan(&found)
		if err == nil && !found {
			return &catalog.ObjectRefusal{Message: fmt.Sprintf("The bucket %s does not exist in this Region.", bucket)}
		}
		return err
	},
	Latest: func(ctx context.Context, tx *sql.Tx) (int64, error) {
		var position int64
		err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM aws_s3_versions").Scan(&position)
		return position, err
	},
	Next: func(ctx context.Context, tx *sql.Tx, author catalog.SupplyChainAuthor, region, bucket, prefix string, after int64) (string, int64, error) {
		allows, err := supplyChainRights(ctx, tx, author)
		if err != nil {
			return "", after, err
		}
		if err := allows("s3:ListBucket", bucket); err != nil {
			return "", after, err
		}
		// The unary plus keeps SQLite to the positions after the last one instead
		// of sorting everything the bucket ever held.
		var key string
		var position int64
		err = tx.QueryRowContext(ctx, `SELECT v.key, v.seq FROM aws_s3_versions v JOIN buckets b ON b.name=v.bucket
			WHERE v.seq>? AND +v.bucket=? AND b.region=? AND v.marker=0 AND substr(v.key,1,length(?))=? AND substr(v.key,-1)<>'/' ORDER BY v.seq LIMIT 1`,
			after, bucket, region, prefix, prefix).Scan(&key, &position)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, "SELECT max(?,coalesce(max(seq),0)) FROM aws_s3_versions", after).Scan(&position)
		}
		return key, position, err
	},
	Keys: func(ctx context.Context, tx *sql.Tx, author catalog.SupplyChainAuthor, region, bucket, prefix string, max int) ([]string, error) {
		allows, err := supplyChainRights(ctx, tx, author)
		if err != nil {
			return nil, err
		}
		if err := allows("s3:ListBucket", bucket); err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT o.key FROM objects o JOIN buckets b ON b.name=o.bucket
			WHERE o.bucket=? AND b.region=? AND substr(o.key,1,length(?))=? AND substr(o.key,-1)<>'/' ORDER BY o.key LIMIT ?`, bucket, region, prefix, prefix, max)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var keys []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		return keys, rows.Err()
	},
	Read: func(ctx context.Context, tx *sql.Tx, author catalog.SupplyChainAuthor, region, bucket string, keys []string, max int) ([]catalog.SupplyChainFile, error) {
		allows, err := supplyChainRights(ctx, tx, author)
		if err != nil {
			return nil, err
		}
		files := make([]catalog.SupplyChainFile, 0, len(keys))
		for _, key := range keys {
			if err := allows("s3:GetObject", bucket+"/"+key); err != nil {
				return nil, err
			}
			data, err := core.ReadObjectSnapshot(ctx, tx, region, bucket, key, max)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, &catalog.ObjectRefusal{Message: fmt.Sprintf("s3://%s/%s does not exist in this Region, or the files of the run hold more than %d MiB.", bucket, key, core.MaxObjectBytes>>20)}
			}
			if err != nil {
				return nil, err
			}
			max -= len(data)
			files = append(files, catalog.SupplyChainFile{Key: key, Data: data})
		}
		return files, nil
	},
	Write: func(ctx context.Context, tx *sql.Tx, author catalog.SupplyChainAuthor, region, bucket, key, contentType string, data []byte) error {
		allows, err := supplyChainRights(ctx, tx, author)
		if err != nil {
			return err
		}
		if err := allows("s3:PutObject", bucket+"/"+key); err != nil {
			return err
		}
		return writeRegionObject(ctx, tx, region, bucket, key, contentType, data)
	},
}

// supplyChainRights reads the policy of an author once and returns what refuses
// an action that it does not allow. A role other than the one that the author
// was has no rights here, even under the same name.
func supplyChainRights(ctx context.Context, tx *sql.Tx, author catalog.SupplyChainAuthor) (func(action, resource string) error, error) {
	if author.Principal == core.Administrator {
		return func(string, string) error { return nil }, nil
	}
	var document string
	var policy core.Policy
	err := tx.QueryRowContext(ctx, `SELECT document FROM identity_policies WHERE name=?
		AND coalesce((SELECT role_id FROM aws_iam_roles WHERE name=? AND deleted=0),'')=?`, author.Principal, author.Principal, author.Role).Scan(&document)
	if err == nil {
		policy, err = core.ParseRolePolicy([]byte(document))
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return func(action, resource string) error {
		if core.Evaluate(policy, action, "arn:aws:s3:::"+resource) != "allowed" {
			return &catalog.ObjectRefusal{Message: fmt.Sprintf("Access denied: %s may not perform %s on arn:aws:s3:::%s.", author.Principal, action, resource)}
		}
		return nil
	}, nil
}
