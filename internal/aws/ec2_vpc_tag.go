package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	ec2CreateVPCTag = "CreateTags"
	ec2DeleteVPCTag = "DeleteTags"
)

var errNativeEC2TagState = errors.New("inconsistent local native EC2 tag state")

// ec2TagResourceLimit bounds the resources of one request, because each is
// checked with the whole region; AWS admits 1000.
const ec2TagResourceLimit = 100

type ec2TagTarget struct{ id, resourceType string }

type ec2TagEdit struct {
	key, value string
	hasValue   bool
}

// ec2NativeTagQuery changes the same tags on every target. A deletion without
// edits deletes every tag.
type ec2NativeTagQuery struct {
	targets []ec2TagTarget
	edits   []ec2TagEdit
	dryRun  bool
}

type ec2VPCTagResponse struct {
	XMLName   xml.Name
	XMLNS     string `xml:"xmlns,attr"`
	RequestID string `xml:"requestId"`
	Return    bool   `xml:"return"`
}

var (
	ec2TagResource = regexp.MustCompile(`^ResourceId\.([1-9][0-9]{0,2})$`)
	ec2TagMember   = regexp.MustCompile(`^Tag\.([1-9][0-9]{0,2})\.(Key|Value)$`)

	// ec2TagKinds are the native resources with tags. A kind is also the
	// resource type of its IAM ARN.
	ec2TagKinds = []struct {
		prefix, kind, malformed string
		id                      *regexp.Regexp
	}{
		{"vpc-", "vpc", "InvalidVpcID.Malformed", ec2VPCIDPattern},
		{"subnet-", "subnet", "InvalidSubnetID.Malformed", ec2SubnetIDPattern},
		{"igw-", ec2InternetGatewayARNKind, "InvalidInternetGatewayID.Malformed", ec2InternetGatewayID},
		{"rtb-", ec2RouteTableTagKind, "InvalidRouteTableID.Malformed", ec2NativeRouteTableID},
		{"sg-", ec2SecurityGroupTagKind, "InvalidGroupId.Malformed", ec2NativeSecurityGroupID},
		{"acl-", ec2NetworkACLTagKind, "InvalidNetworkAclId.Malformed", ec2NetworkACLIDPattern},
		{"vol-", ec2VolumeKind, "InvalidVolumeID.Malformed", ec2VolumeID},
		{"snap-", ec2SnapshotKind, "InvalidSnapshotID.Malformed", ec2SnapshotID},
	}
)

func ec2TagTargetOf(id string) (ec2TagTarget, *ec2Failure) {
	if kind := catalog.EC2TagType(id); kind != "" {
		return ec2TagTarget{id, kind}, nil
	}
	for _, native := range ec2TagKinds {
		if native.id.MatchString(id) {
			return ec2TagTarget{id, native.kind}, nil
		}
		if strings.HasPrefix(id, native.prefix) {
			return ec2TagTarget{}, ec2Invalid(native.malformed, "A ResourceId is not a valid "+native.kind+" ID.")
		}
	}
	return ec2TagTarget{}, ec2Invalid("InvalidID", "A ResourceId is not the ID of a VPC, subnet, internet gateway, route table, security group, network ACL, volume or snapshot, or of a resource of services.catalog ec2.")
}

func parseEC2NativeTag(action string, fields map[string][]string) (ec2Request, *ec2Failure) {
	var q ec2Request
	ids, edits := map[int]string{}, map[int]*ec2TagEdit{}
	keyed := 0
	for key, values := range fields {
		if len(values) != 1 {
			return q, ec2Invalid("InvalidParameterValue", "Tag query parameters must be sent once.")
		}
		value := values[0]
		resource, tag := ec2TagResource.FindStringSubmatch(key), ec2TagMember.FindStringSubmatch(key)
		switch {
		case key == "Action" || key == "Version":
		case resource != nil:
			n, _ := strconv.Atoi(resource[1])
			ids[n] = value
		case tag != nil:
			n, _ := strconv.Atoi(tag[1])
			if edits[n] == nil {
				edits[n] = &ec2TagEdit{}
			}
			if tag[2] == "Key" {
				edits[n].key, keyed = value, keyed+1
			} else {
				edits[n].value, edits[n].hasValue = value, true
			}
		case key == "DryRun":
			if value != "true" && value != "false" {
				return q, ec2Invalid("InvalidParameterValue", "DryRun must be true or false.")
			}
			q.nativeTag.dryRun = value == "true"
		default:
			return q, ec2Invalid("UnknownParameter", "The parameter "+key+" is not recognized.")
		}
	}
	if len(ids) == 0 || keyed != len(edits) || action == ec2CreateVPCTag && len(edits) == 0 {
		return q, ec2Invalid("MissingParameter", "The request must contain ResourceId.N, and Tag.N.Key for every tag; CreateTags needs a tag.")
	}
	if len(ids) > ec2TagResourceLimit {
		return q, ec2Invalid("InvalidParameterValue", fmt.Sprintf("The simulator changes the tags of at most %d resources per request.", ec2TagResourceLimit))
	}
	for i := 1; i <= len(ids); i++ {
		target, failure := ec2TagTargetOf(ids[i])
		if failure != nil {
			return q, failure
		}
		q.nativeTag.targets = append(q.nativeTag.targets, target)
	}
	keys := map[string]string{}
	for i := 1; i <= len(edits); i++ {
		edit := edits[i]
		if edit == nil {
			return q, ec2Invalid("InvalidParameterValue", "Tags must be numbered from 1 without gaps.")
		}
		if action == ec2CreateVPCTag && !edit.hasValue {
			return q, ec2Invalid("MissingParameter", "CreateTags requires an explicit value, which may be empty, for every tag.")
		}
		if _, repeated := keys[edit.key]; repeated {
			return q, ec2Invalid("InvalidParameterValue", "Every tag key may be sent once.")
		}
		keys[edit.key] = edit.value
		q.nativeTag.edits = append(q.nativeTag.edits, *edit)
	}
	if !validNativeEC2Tags(keys) {
		return q, ec2Invalid("InvalidParameterValue", "At most 50 tags are changed at once. Tags must be valid XML text; keys are 1–128 UTF-8 bytes, values are at most 256 bytes, and aws: keys are reserved.")
	}
	return q, nil
}

// apply changes the tags of one resource as the request asks.
func (q ec2NativeTagQuery) apply(action string, tags map[string]string) {
	if action == ec2DeleteVPCTag && len(q.edits) == 0 {
		clear(tags)
	}
	for _, edit := range q.edits {
		if action == ec2CreateVPCTag {
			tags[edit.key] = edit.value
		} else if !edit.hasValue || tags[edit.key] == edit.value {
			delete(tags, edit.key)
		}
	}
}

func validNativeEC2Tags(tags map[string]string) bool {
	if len(tags) > 50 {
		return false
	}
	members := make([]any, 0, len(tags))
	for key, value := range tags {
		if !validNetworkACLTagText(key) || !validNetworkACLTagText(value) {
			return false
		}
		members = append(members, map[string]any{"Key": key, "Value": value})
	}
	_, err := networkTags(members)
	return err == nil
}

func readNativeVPCTagTarget(ctx context.Context, tx *sql.Tx, region, id string) (EC2NetworkResource, string, error) {
	var declared map[string]bool
	vpc, err := nativeRouteTableVPC(ctx, tx, region, id, &declared)
	if err != nil {
		var f *ec2Failure
		if errors.As(err, &f) && f.code == "UnsupportedOperation" {
			return vpc, "", ec2Invalid("UnsupportedOperation", "Native tag operations cannot change a CloudFormation-owned VPC.")
		}
		return vpc, "", err
	}
	if declared == nil { // A supported legacy VPC need not have a main route table.
		_, declared, err = regionalGatewayStacks(ctx, tx, region)
		if err != nil {
			return vpc, "", err
		}
	}
	if declared[id] || !validNativeDNSGeneration(vpc) || !validNativeEC2Tags(vpc.Tags) {
		return vpc, "", errNativeEC2TagState
	}
	return exactNativeTagDocument(ctx, tx, vpc)
}

// ec2RouteTableTagKind is also the IAM ARN resource type of a route table.
const ec2RouteTableTagKind = "route-table"

// readNativeRouteTableTagTarget admits a tag change only for a saved custom
// route table of an EC2-managed VPC whose exact stored document still decodes.
// The main route table keeps no tags in this simulator. The update rewrites
// that one row; routes and subnet associations are separate rows.
func readNativeRouteTableTagTarget(ctx context.Context, tx *sql.Tx, region, id string) (EC2NetworkResource, string, error) {
	row, err := networkRead(ctx, tx, region, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && row.Kind != ec2RT {
		return row, "", ec2Invalid("InvalidRouteTableID.NotFound", "The route table does not exist in this region.")
	}
	if err != nil {
		return row, "", err
	}
	if row.StackID != ec2NativeOwner {
		return row, "", ec2Invalid("UnsupportedOperation", "Native tag operations cannot change a CloudFormation-owned route table.")
	}
	if nativeMainTableID(region, row.VPCID) == row.ID {
		return row, "", ec2Invalid("UnsupportedOperation", "Tags on a VPC's main route table are not supported in this simulator.")
	}
	// The native reader also refuses saved tags outside the CreateTags rules.
	row, err = readNativeRouteTable(ctx, tx, region, id)
	if errors.Is(err, errEC2NativeRouteTableState) {
		return row, "", errNativeEC2TagState
	}
	if err != nil {
		return row, "", err
	}
	return exactNativeTagDocument(ctx, tx, row)
}

// ec2SecurityGroupTagKind is also the IAM ARN resource type of a security group.
const ec2SecurityGroupTagKind = "security-group"

// readNativeSecurityGroupTagTarget admits a tag change only for a saved
// EC2-managed security group that the native group reader accepts; that
// reader already refuses saved tags outside the CreateTags rules. Its name and
// rules are separate rows, so the tag update rewrites the group row only.
func readNativeSecurityGroupTagTarget(ctx context.Context, tx *sql.Tx, region, id string) (EC2NetworkResource, string, error) {
	group, err := readEC2NativeSecurityGroup(ctx, tx, region, id)
	if errors.Is(err, errEC2NativeSecurityGroupState) {
		return group.EC2NetworkResource, "", errNativeEC2TagState
	}
	var f *ec2Failure
	if errors.As(err, &f) && f.code == "UnsupportedOperation" {
		return group.EC2NetworkResource, "", ec2Invalid("UnsupportedOperation", "Native tag operations cannot change a CloudFormation-owned security group.")
	}
	if err != nil {
		return group.EC2NetworkResource, "", err
	}
	return exactNativeTagDocument(ctx, tx, group.EC2NetworkResource)
}

// ec2NetworkACLTagKind is also the IAM ARN resource type of a network ACL.
const ec2NetworkACLTagKind = "network-acl"

// readNativeNetworkACLTagTarget admits a custom network ACL, attached or not.
// The default ACL of a VPC is a row of its own table, which keeps no tags.
func readNativeNetworkACLTagTarget(ctx context.Context, tx *sql.Tx, region, id string) (EC2NetworkResource, string, error) {
	var system bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_ec2_native_acl_defaults WHERE region=? AND acl_id=?)`, region, id).Scan(&system); err != nil {
		return EC2NetworkResource{}, "", err
	}
	if system {
		return EC2NetworkResource{}, "", ec2Invalid("UnsupportedOperation", "Tags on a VPC's default network ACL are not supported in this simulator.")
	}
	row, err := readNativeNetworkACL(ctx, tx, region, id)
	if errors.Is(err, errNetworkACLState) {
		return row, "", errNativeEC2TagState
	}
	if err != nil {
		return row, "", err
	}
	return exactNativeTagDocument(ctx, tx, row)
}

// Refuse unknown fields, duplicate fields, or other byte formats that a
// metadata-only rewrite would otherwise normalize or silently discard.
func exactNativeTagDocument(ctx context.Context, tx *sql.Tx, row EC2NetworkResource) (EC2NetworkResource, string, error) {
	var prior string
	encoded, err := json.Marshal(row)
	if err != nil {
		return row, "", err
	}
	if err := tx.QueryRowContext(ctx, `SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?`, row.Region, row.ID).Scan(&prior); err != nil {
		return row, "", err
	}
	if prior != string(encoded) {
		return row, "", errNativeEC2TagState
	}
	return row, prior, nil
}

// changeEC2Tags applies one request to all of its resources in one transaction:
// when one resource refuses the change, none is changed.
func (s *StackStore) changeEC2Tags(ctx context.Context, action, region string, q ec2NativeTagQuery) error {
	// core.New takes an immediate SQLite lock before either reading or writing.
	// DNS uses the same transaction boundary; the offline route repair instead
	// takes an exclusive lock on separately witnessed stopped DB state.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	apply := func(tags map[string]string) { q.apply(action, tags) }
	for _, target := range q.targets {
		if load := nativeTagTargets[target.resourceType]; load != nil {
			err = changeNativeEC2Tags(ctx, tx, load, region, target, apply)
		} else if target.resourceType == ec2VolumeKind || target.resourceType == ec2SnapshotKind {
			err = changeEC2BlockStoreTags(tx, region, target, apply)
		} else {
			err = changeCatalogEC2Tags(tx, region, target, apply)
		}
		if err != nil {
			return err
		}
	}
	if q.dryRun {
		return &ec2Failure{"DryRunOperation", "Request would have succeeded, but DryRun flag is set.", http.StatusPreconditionFailed}
	}
	return tx.Commit()
}

type nativeTagTarget func(ctx context.Context, tx *sql.Tx, region, id string) (EC2NetworkResource, string, error)

var nativeTagTargets = map[string]nativeTagTarget{
	"vpc":                     readNativeVPCTagTarget,
	"subnet":                  readNativeSubnetTagTarget,
	ec2InternetGatewayARNKind: readNativeInternetGatewayTagTarget,
	ec2RouteTableTagKind:      readNativeRouteTableTagTarget,
	ec2SecurityGroupTagKind:   readNativeSecurityGroupTagTarget,
	ec2NetworkACLTagKind:      readNativeNetworkACLTagTarget,
}

func changeNativeEC2Tags(ctx context.Context, tx *sql.Tx, load nativeTagTarget, region string, target ec2TagTarget, apply func(map[string]string)) error {
	row, prior, err := load(ctx, tx, region, target.id)
	if err != nil {
		return err
	}
	old := maps.Clone(row.Tags)
	if row.Tags == nil {
		row.Tags = map[string]string{}
	}
	if apply(row.Tags); maps.Equal(old, row.Tags) {
		return nil
	}
	if !validNativeEC2Tags(row.Tags) {
		// Both the old map and the new pairs have passed the same validator.
		return ec2Invalid("TagLimitExceeded", "Local resources allow up to 50 tags.")
	}
	next, err := json.Marshal(row)
	if err != nil {
		return err
	}
	// Tags are metadata, not a topology or DNS revision. Match the exact old
	// blob as well as the generation and exact native resource identity. No
	// sibling row, parent link, generation or ownership is rewritten.
	var changedBefore int64
	if target.resourceType != "vpc" {
		// Reject extra writes, including unexpected trigger effects on the
		// VPC, siblings or routes, without changing the prepared document.
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&changedBefore); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE aws_ec2_network_resources SET document=?
		WHERE region=? AND id=? AND kind=? AND stack_id=? AND revision=? AND document=?`,
		string(next), region, target.id, row.Kind, ec2NativeOwner, row.Revision, prior)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errNativeEC2TagState
	}
	if target.resourceType != "vpc" {
		var changedAfter int64
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&changedAfter); err != nil || changedAfter-changedBefore != 1 {
			return errNativeEC2TagState
		}
	}
	if _, observed, err := load(ctx, tx, region, target.id); err != nil || observed != string(next) {
		return errNativeEC2TagState
	}
	return nil
}

// ec2NativeTagged lists the tagged network resources and instances of a Region,
// also those of CloudFormation stacks.
func ec2NativeTagged(ctx context.Context, tx *sql.Tx, region string) ([]catalog.EC2Tagged, error) {
	kinds := map[string]string{ec2RTVPC: "vpc", ec2NativeSubnetKind: "subnet", ec2RTGateway: ec2InternetGatewayARNKind,
		ec2RT: ec2RouteTableTagKind, ec2SecurityGroupKind: ec2SecurityGroupTagKind, ec2NetworkACLKind: ec2NetworkACLTagKind}
	read, err := ec2ReadIn(ctx, tx, region, "DescribeInstances")
	if err != nil {
		return nil, err
	}
	var out []catalog.EC2Tagged
	for _, reservation := range read.Reservations {
		for _, instance := range reservation.Instances {
			tags := map[string]string{}
			for _, tag := range instance.Tags {
				tags[tag.Key] = tag.Value
			}
			out = append(out, catalog.EC2Tagged{ID: instance.ID, Type: "instance", Tags: tags})
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, document FROM aws_ec2_network_resources WHERE region=?`, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, document string
		var saved struct{ Tags map[string]string }
		if err := rows.Scan(&id, &kind, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), &saved); err != nil {
			return nil, err
		}
		if kinds[kind] != "" && len(saved.Tags) > 0 {
			out = append(out, catalog.EC2Tagged{ID: id, Type: kinds[kind], Tags: saved.Tags})
		}
	}
	return out, rows.Err()
}
