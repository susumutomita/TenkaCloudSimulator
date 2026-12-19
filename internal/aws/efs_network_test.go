package aws

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func efsNetworkDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	if _, err := NewEC2NetworkStore(db); err != nil {
		t.Fatal(err)
	}
	pcsSeedNetwork(t, db,
		EC2NetworkResource{ID: "vpc-aaaa1111", Kind: "AWS::EC2::VPC", CIDR: "10.1.0.0/16"},
		EC2NetworkResource{ID: "vpc-bbbb2222", Kind: "AWS::EC2::VPC", CIDR: "10.2.0.0/16"},
		EC2NetworkResource{ID: "subnet-aaaa1111", Kind: "AWS::EC2::Subnet", VPCID: "vpc-aaaa1111", CIDR: "10.1.1.0/24", AvailabilityZone: "us-east-1a"},
		EC2NetworkResource{ID: "sg-aaaa1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-aaaa1111"},
		EC2NetworkResource{ID: "sg-bbbb1111", Kind: "AWS::EC2::SecurityGroup", VPCID: "vpc-bbbb2222"},
	)
	return db
}

func efsNetworkCall(t *testing.T, db *sql.DB, req catalog.EFSNetworkRequest) (catalog.EFSSubnet, error) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return EFSNetwork(t.Context(), tx, req)
}

func TestEFSNetworkResolvesNativeSubnetsAndSecurityGroups(t *testing.T) {
	db := efsNetworkDB(t)
	subnet, err := efsNetworkCall(t, db, catalog.EFSNetworkRequest{Region: pcsFixtureRegion, SubnetID: "subnet-aaaa1111", SecurityGroupIDs: []string{"sg-aaaa1111"}})
	if err != nil || subnet != (catalog.EFSSubnet{VPCID: "vpc-aaaa1111", AvailabilityZone: "us-east-1a", CIDR: "10.1.1.0/24"}) {
		t.Fatalf("subnet %+v %v", subnet, err)
	}
	if _, err := efsNetworkCall(t, db, catalog.EFSNetworkRequest{Region: pcsFixtureRegion, VPCID: "vpc-bbbb2222", SecurityGroupIDs: []string{"sg-bbbb1111"}}); err != nil {
		t.Fatalf("VPC group check: %v", err)
	}
	for _, c := range []struct {
		name string
		req  catalog.EFSNetworkRequest
		code string
	}{
		{"unknown subnet", catalog.EFSNetworkRequest{Region: pcsFixtureRegion, SubnetID: "subnet-ffff0000"}, "SubnetNotFound"},
		{"VPC is not a subnet", catalog.EFSNetworkRequest{Region: pcsFixtureRegion, SubnetID: "vpc-aaaa1111"}, "SubnetNotFound"},
		{"subnet of another Region", catalog.EFSNetworkRequest{Region: "ap-northeast-1", SubnetID: "subnet-aaaa1111"}, "SubnetNotFound"},
		{"group of another VPC", catalog.EFSNetworkRequest{Region: pcsFixtureRegion, SubnetID: "subnet-aaaa1111", SecurityGroupIDs: []string{"sg-bbbb1111"}}, "SecurityGroupNotFound"},
		{"unknown group", catalog.EFSNetworkRequest{Region: pcsFixtureRegion, SubnetID: "subnet-aaaa1111", SecurityGroupIDs: []string{"sg-ffff0000"}}, "SecurityGroupNotFound"},
		{"subnet given as group", catalog.EFSNetworkRequest{Region: pcsFixtureRegion, VPCID: "vpc-aaaa1111", SecurityGroupIDs: []string{"subnet-aaaa1111"}}, "SecurityGroupNotFound"},
	} {
		_, err := efsNetworkCall(t, db, c.req)
		var problem *catalog.EFSNetworkProblem
		if !errors.As(err, &problem) || problem.Code != c.code || problem.Error() != problem.Message || problem.Message == "" {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancel()
	if _, err := EFSNetwork(ctx, tx, catalog.EFSNetworkRequest{Region: pcsFixtureRegion}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
}

// A storage failure, here a row whose document no longer matches its
// revision column, is returned as itself and never as a missing subnet or
// security group.
func TestEFSNetworkReturnsStorageFailures(t *testing.T) {
	db := efsNetworkDB(t)
	if _, err := db.Exec(`UPDATE aws_ec2_network_resources SET revision=revision+1 WHERE id IN ('subnet-aaaa1111','sg-bbbb1111')`); err != nil {
		t.Fatal(err)
	}
	for _, req := range []catalog.EFSNetworkRequest{
		{Region: pcsFixtureRegion, SubnetID: "subnet-aaaa1111"},
		{Region: pcsFixtureRegion, VPCID: "vpc-bbbb2222", SecurityGroupIDs: []string{"sg-bbbb1111"}},
	} {
		_, err := efsNetworkCall(t, db, req)
		var problem *catalog.EFSNetworkProblem
		if err == nil || errors.As(err, &problem) || err.Error() != "network state identity invariant failed" {
			t.Errorf("%+v: %v", req, err)
		}
	}
}
