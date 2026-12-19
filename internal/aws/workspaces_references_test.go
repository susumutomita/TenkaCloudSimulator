package aws

import (
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestWorkSpacesReferencesReadNativeRoleAndSubnets(t *testing.T) {
	s := profileStore(t)
	db := s.db
	if _, err := NewEC2NetworkStore(db); err != nil {
		t.Fatal(err)
	}
	pcsSeedNetwork(t, db,
		EC2NetworkResource{ID: "vpc-cccc1111", Kind: "AWS::EC2::VPC", CIDR: "10.3.0.0/16"},
		EC2NetworkResource{ID: "subnet-cccc1111", Kind: "AWS::EC2::Subnet", VPCID: "vpc-cccc1111", CIDR: "10.3.1.0/24", AvailabilityZone: "us-east-1a"},
		EC2NetworkResource{ID: "sg-cccc1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-cccc1111"},
	)
	read := func(region string, ids ...string) catalog.WorkSpacesNetwork {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		network, err := WorkSpacesReferences(t.Context(), tx, region, ids)
		if err != nil {
			t.Fatal(err)
		}
		return network
	}
	// Without the role, the ARN is empty; a security group or a subnet of
	// another Region is not a subnet.
	got := read("us-east-1", "subnet-cccc1111", "sg-cccc1111", "subnet-absent")
	want := catalog.WorkSpacesNetwork{Subnets: []catalog.WorkSpacesSubnet{{ID: "subnet-cccc1111", VPCID: "vpc-cccc1111", AvailabilityZone: "us-east-1a"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := read("ap-northeast-1", "subnet-cccc1111"); len(got.Subnets) != 0 {
		t.Fatalf("subnet read across Regions: %+v", got)
	}
	profileRole(t, s, "workspaces_DefaultRole")
	if got := read("us-east-1"); got.DefaultRoleARN != "arn:aws:iam::000000000000:role/workspaces_DefaultRole" {
		t.Fatalf("role: %+v", got)
	}
	// Storage failures are reported, not read as missing records.
	profileSQL(t, db, "DROP TABLE aws_ec2_network_resources")
	failing := func(ids ...string) error {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = WorkSpacesReferences(t.Context(), tx, "us-east-1", ids)
		return err
	}
	if failing("subnet-cccc1111") == nil {
		t.Fatal("a subnet storage failure was not reported")
	}
	profileSQL(t, db, "DROP TABLE aws_iam_roles")
	if failing() == nil {
		t.Fatal("a role storage failure was not reported")
	}
}
