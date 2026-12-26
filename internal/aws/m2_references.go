package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// M2Network resolves the networking of one AWS Mainframe Modernization
// runtime environment in the native EC2 store, in the transaction that
// creates the environment: every subnet and every security group must exist
// in the Region and lie in one VPC, whose identifier is returned.
//
// It does not check Availability Zones, IPv6 addressing for the dual network
// type, free addresses in a subnet or the rules of the security groups.
func M2Network(ctx context.Context, tx *sql.Tx, region string, subnets, groups []string) (string, error) {
	vpc := ""
	check := func(kind, label, id string) error {
		found, err := networkRead(ctx, tx, region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != kind {
			return catalog.Failure("ValidationException", fmt.Sprintf("The %s %s does not exist in Region %s.", label, id, region))
		}
		if err != nil {
			return err
		}
		if vpc == "" {
			vpc = found.VPCID
		}
		if found.VPCID != vpc {
			return catalog.Failure("ValidationException", fmt.Sprintf("The %s %s is not in the VPC %s of the other subnets and security groups.", label, id, vpc))
		}
		return nil
	}
	for _, id := range subnets {
		if err := check("AWS::EC2::Subnet", "subnet", id); err != nil {
			return "", err
		}
	}
	for _, id := range groups {
		if err := check("AWS::EC2::SecurityGroup", "security group", id); err != nil {
			return "", err
		}
	}
	return vpc, ctx.Err()
}

// LocalMainframeS3 is the S3 access of AWS Mainframe Modernization applications.
// The engine has authorized the caller.
var LocalMainframeS3 = catalog.MainframeObjects{List: mainframeObjects, Write: writeRegionObject}

// mainframeObjects returns the objects directly below a prefix that ends in "/",
// or the one object with that key. Empty folder markers are left out.
func mainframeObjects(ctx context.Context, tx *sql.Tx, region, bucket, key string, maxObjects, maxBytes int) ([]catalog.ComprehendS3Object, error) {
	refuse := func(format string, args ...any) ([]catalog.ComprehendS3Object, error) {
		return nil, &catalog.ObjectRefusal{Message: fmt.Sprintf(format, args...)}
	}
	selected := "key=?1"
	if strings.HasSuffix(key, "/") {
		selected = "substr(key, 1, length(?1))=?1 AND instr(substr(key, length(?1)+1), '/')=0 AND key<>?1"
	}
	selected += " AND bucket=(SELECT name FROM buckets WHERE name=?2 AND region=?3)"
	var count, size int
	if err := tx.QueryRowContext(ctx, "SELECT count(*), coalesce(sum(length(data)),0) FROM objects WHERE "+selected, key, bucket, region).Scan(&count, &size); err != nil {
		return nil, err
	}
	switch {
	case count == 0:
		return refuse("There is no object at s3://%s/%s in this Region.", bucket, key)
	case count > maxObjects:
		return refuse("There are more than %d objects at s3://%s/%s.", maxObjects, bucket, key)
	case size > maxBytes:
		return refuse("The objects at s3://%s/%s hold more than %d bytes.", bucket, key, maxBytes)
	}
	rows, err := tx.QueryContext(ctx, "SELECT key, data FROM objects WHERE "+selected+" ORDER BY key", key, bucket, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects []catalog.ComprehendS3Object
	for rows.Next() {
		var object catalog.ComprehendS3Object
		if err := rows.Scan(&object.Key, &object.Data); err != nil {
			return nil, err
		}
		objects = append(objects, object)
	}
	return objects, rows.Err()
}
