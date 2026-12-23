package aws

import (
	"context"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestValidateSecureBrowserNetworkChecksNativeEC2References(t *testing.T) {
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
		EC2NetworkResource{ID: "subnet-aaaa3333", Kind: "AWS::EC2::Subnet", VPCID: "vpc-aaaa1111", CIDR: "10.1.3.0/24", AvailabilityZone: "us-east-1a"},
		EC2NetworkResource{ID: "subnet-bbbb1111", Kind: "AWS::EC2::Subnet", VPCID: "vpc-bbbb2222", CIDR: "10.2.1.0/24", AvailabilityZone: "us-east-1b"},
		EC2NetworkResource{ID: "sg-aaaa1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-aaaa1111"},
		EC2NetworkResource{ID: "sg-bbbb1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-bbbb2222"},
	)
	good := func(change func(*catalog.SecureBrowserNetwork)) catalog.SecureBrowserNetwork {
		refs := catalog.SecureBrowserNetwork{Region: pcsFixtureRegion, VPCID: "vpc-aaaa1111",
			SubnetIDs: []string{"subnet-aaaa1111", "subnet-aaaa2222"}, SecurityGroupIDs: []string{"sg-aaaa1111"}}
		if change != nil {
			change(&refs)
		}
		return refs
	}
	for _, test := range []struct {
		name string
		refs catalog.SecureBrowserNetwork
		want string
	}{
		{"two zones", good(nil), ""},
		{"missing VPC", good(func(r *catalog.SecureBrowserNetwork) { r.VPCID = "vpc-nothere" }), "VPC vpc-nothere does not exist"},
		{"subnet as VPC", good(func(r *catalog.SecureBrowserNetwork) { r.VPCID = "subnet-aaaa1111" }), "VPC subnet-aaaa1111 does not exist"},
		{"other Region", good(func(r *catalog.SecureBrowserNetwork) { r.Region = "us-west-2" }), "does not exist in Region us-west-2"},
		{"missing subnet", good(func(r *catalog.SecureBrowserNetwork) { r.SubnetIDs[1] = "subnet-nothere" }), "subnet subnet-nothere does not exist"},
		{"duplicate subnet", good(func(r *catalog.SecureBrowserNetwork) { r.SubnetIDs[1] = "subnet-aaaa1111" }), "named more than once"},
		{"subnet in other VPC", good(func(r *catalog.SecureBrowserNetwork) { r.SubnetIDs[1] = "subnet-bbbb1111" }), "subnet subnet-bbbb1111 is not in the VPC"},
		{"one zone", good(func(r *catalog.SecureBrowserNetwork) { r.SubnetIDs[1] = "subnet-aaaa3333" }), "two of the subnets"},
		{"missing group", good(func(r *catalog.SecureBrowserNetwork) { r.SecurityGroupIDs = []string{"sg-nothere"} }), "security group sg-nothere does not exist"},
		{"duplicate group", good(func(r *catalog.SecureBrowserNetwork) { r.SecurityGroupIDs = []string{"sg-aaaa1111", "sg-aaaa1111"} }), "named more than once"},
		{"group in other VPC", good(func(r *catalog.SecureBrowserNetwork) { r.SecurityGroupIDs = []string{"sg-bbbb1111"} }), "security group sg-bbbb1111 is not in the VPC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = ValidateSecureBrowserNetwork(t.Context(), tx, test.refs)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancel()
	if err := ValidateSecureBrowserNetwork(ctx, tx, good(nil)); err == nil {
		t.Fatal("a canceled request validated")
	}
}
