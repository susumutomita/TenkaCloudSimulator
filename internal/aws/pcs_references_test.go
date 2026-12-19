package aws

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const pcsFixtureRegion = "us-east-1"

func pcsSeedNetwork(t *testing.T, db *sql.DB, rows ...EC2NetworkResource) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, row := range rows {
		row.Region, row.StackID = pcsFixtureRegion, "pcs-fixture-stack"
		if err := createEC2Network(ctx, tx, row); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePCSReferencesChecksNativeNetworkAndInstanceProfile(t *testing.T) {
	s := profileStore(t)
	db := s.db
	if _, err := NewEC2NetworkStore(db); err != nil {
		t.Fatal(err)
	}
	pcsSeedNetwork(t, db,
		EC2NetworkResource{ID: "vpc-aaaa1111", Kind: "AWS::EC2::VPC", CIDR: "10.1.0.0/16"},
		EC2NetworkResource{ID: "vpc-bbbb2222", Kind: "AWS::EC2::VPC", CIDR: "10.2.0.0/16"},
		EC2NetworkResource{ID: "subnet-aaaa1111", Kind: "AWS::EC2::Subnet", VPCID: "vpc-aaaa1111", CIDR: "10.1.1.0/24", AvailabilityZone: "us-east-1a"},
		EC2NetworkResource{ID: "subnet-aaaa2222", Kind: "AWS::EC2::Subnet", VPCID: "vpc-aaaa1111", CIDR: "10.1.2.0/24", AvailabilityZone: "us-east-1b"},
		EC2NetworkResource{ID: "subnet-bbbb1111", Kind: "AWS::EC2::Subnet", VPCID: "vpc-bbbb2222", CIDR: "10.2.1.0/24", AvailabilityZone: "us-east-1a"},
		EC2NetworkResource{ID: "sg-aaaa1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-aaaa1111"},
		EC2NetworkResource{ID: "sg-bbbb1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-bbbb2222"},
	)
	good := profileCreate(t, s, "pcs-good")
	role := profileRole(t, s, "AWSPCS-compute")
	if err := s.ChangeInstanceProfileRole(t.Context(), good.InstanceProfileName, good.InstanceProfileID, role.RoleName, role.RoleID, true); err != nil {
		t.Fatal(err)
	}
	wrongRole := profileCreate(t, s, "pcs-wrong-role")
	plain := profileRole(t, s, "plain-role")
	if err := s.ChangeInstanceProfileRole(t.Context(), wrongRole.InstanceProfileName, wrongRole.InstanceProfileID, plain.RoleName, plain.RoleID, true); err != nil {
		t.Fatal(err)
	}
	profileCreate(t, s, "pcs-empty")
	profileARN := func(name string) string { return iamInstanceProfileARN + name }

	for _, test := range []struct {
		name string
		refs catalog.PCSReferences
		want string
	}{
		{"cluster", catalog.PCSReferences{SubnetIDs: []string{"subnet-aaaa1111"}, SecurityGroupIDs: []string{"sg-aaaa1111"}}, ""},
		{"cluster without groups", catalog.PCSReferences{SubnetIDs: []string{"subnet-aaaa1111"}}, ""},
		{"missing subnet", catalog.PCSReferences{SubnetIDs: []string{"subnet-nothere"}}, "subnet subnet-nothere does not exist"},
		{"security group is not a subnet", catalog.PCSReferences{SubnetIDs: []string{"sg-aaaa1111"}}, "does not exist"},
		{"missing group", catalog.PCSReferences{SubnetIDs: []string{"subnet-aaaa1111"}, SecurityGroupIDs: []string{"sg-nothere"}}, "security group sg-nothere does not exist"},
		{"group in another VPC", catalog.PCSReferences{SubnetIDs: []string{"subnet-aaaa1111"}, SecurityGroupIDs: []string{"sg-bbbb1111"}}, "not in the VPC"},
		{"group subnets", catalog.PCSReferences{ClusterSubnetIDs: []string{"subnet-aaaa1111"}, SubnetIDs: []string{"subnet-aaaa2222"}, InstanceProfileARN: profileARN("pcs-good")}, ""},
		{"group subnet in another VPC", catalog.PCSReferences{ClusterSubnetIDs: []string{"subnet-aaaa1111"}, SubnetIDs: []string{"subnet-bbbb1111"}}, "of the cluster"},
		{"missing cluster subnet", catalog.PCSReferences{ClusterSubnetIDs: []string{"subnet-gone"}, SubnetIDs: []string{"subnet-aaaa1111"}}, "subnet-gone does not exist"},
		{"profile only", catalog.PCSReferences{InstanceProfileARN: profileARN("pcs-good")}, ""},
		{"missing profile", catalog.PCSReferences{InstanceProfileARN: profileARN("pcs-absent")}, "does not exist"},
		{"foreign account profile", catalog.PCSReferences{InstanceProfileARN: "arn:aws:iam::111111111111:instance-profile/pcs-good"}, "not a native IAM instance profile"},
		{"profile without role", catalog.PCSReferences{InstanceProfileARN: profileARN("pcs-empty")}, "must have a name that starts with AWSPCS"},
		{"profile with another role", catalog.PCSReferences{InstanceProfileARN: profileARN("pcs-wrong-role")}, "must have a name that starts with AWSPCS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			test.refs.Region = pcsFixtureRegion
			err = ValidatePCSReferences(t.Context(), tx, test.refs)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("want %q, got %v", test.want, err)
			}
		})
	}
	t.Run("another Region", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := ValidatePCSReferences(t.Context(), tx, catalog.PCSReferences{Region: "us-west-2", SubnetIDs: []string{"subnet-aaaa1111"}}); err == nil {
			t.Fatal("a subnet of another Region was accepted")
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stop()
		if err := ValidatePCSReferences(ctx, tx, catalog.PCSReferences{Region: pcsFixtureRegion, InstanceProfileARN: profileARN("pcs-good")}); err == nil {
			t.Fatal("a canceled context was accepted")
		}
	})
}
