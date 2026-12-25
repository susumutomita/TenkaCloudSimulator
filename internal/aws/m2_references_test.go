package aws

import (
	"context"
	"strings"
	"testing"
)

func TestM2NetworkResolvesOneVPCInTheNativeStore(t *testing.T) {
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
	for _, test := range []struct {
		name            string
		region          string
		subnets, groups []string
		vpc, want       string
	}{
		{"two subnets and a group", pcsFixtureRegion, []string{"subnet-aaaa1111", "subnet-aaaa2222"}, []string{"sg-aaaa1111"}, "vpc-aaaa1111", ""},
		{"missing subnet", pcsFixtureRegion, []string{"subnet-nothere"}, []string{"sg-aaaa1111"}, "", "subnet subnet-nothere does not exist"},
		{"group named as a subnet", pcsFixtureRegion, []string{"sg-aaaa1111"}, nil, "", "subnet sg-aaaa1111 does not exist"},
		{"subnet named as a group", pcsFixtureRegion, []string{"subnet-aaaa1111"}, []string{"subnet-aaaa2222"}, "", "security group subnet-aaaa2222 does not exist"},
		{"subnets in two VPCs", pcsFixtureRegion, []string{"subnet-aaaa1111", "subnet-bbbb1111"}, []string{"sg-aaaa1111"}, "", "subnet subnet-bbbb1111 is not in the VPC vpc-aaaa1111"},
		{"group in another VPC", pcsFixtureRegion, []string{"subnet-aaaa1111"}, []string{"sg-bbbb1111"}, "", "security group sg-bbbb1111 is not in the VPC vpc-aaaa1111"},
		{"another Region", "us-west-2", []string{"subnet-aaaa1111"}, []string{"sg-aaaa1111"}, "", "does not exist in Region us-west-2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			vpc, err := M2Network(t.Context(), tx, test.region, test.subnets, test.groups)
			if test.want == "" && (err != nil || vpc != test.vpc) || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %q %v, want %q %q", vpc, err, test.vpc, test.want)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := M2Network(ctx, tx, pcsFixtureRegion, nil, nil); err == nil {
			t.Fatal("a cancelled request resolved its network")
		}
	})
}

func TestMainframeObjectsReadsOneFolderOrOneObject(t *testing.T) {
	db, _ := s3TestState(t)
	run := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.Database().Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO buckets(name,region,created) VALUES('sources','us-east-1','2026-11-06T12:00:00Z')")
	for _, key := range []string{"v1/jcl/", "v1/jcl/a.jcl", "v1/jcl/b.jcl", "v1/jcl/old/c.jcl", "v1/jclx"} {
		run("INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('sources',?,'text/plain','e','2026-11-06T12:00:00Z',?)", key, []byte(key))
	}
	tx, err := db.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, test := range []struct {
		region, key       string
		objects, bytes    int
		found, refusedFor string
	}{
		{"us-east-1", "v1/jcl/", 2, 24, "v1/jcl/a.jcl v1/jcl/b.jcl", ""},
		{"us-east-1", "v1/jclx", 1, 100, "v1/jclx", ""},
		{"us-east-1", "v1/jcl/", 1, 100, "", "more than 1 objects"},
		{"us-east-1", "v1/jcl/", 2, 23, "", "more than 23 bytes"},
		{"us-east-1", "v1/jcl/none", 1, 100, "", "no object at s3://sources/v1/jcl/none"},
		{"eu-west-1", "v1/jclx", 1, 100, "", "in this Region"},
	} {
		objects, err := mainframeObjects(t.Context(), tx, test.region, "sources", test.key, test.objects, test.bytes)
		var keys []string
		for _, object := range objects {
			if keys = append(keys, object.Key); string(object.Data) != object.Key {
				t.Errorf("%s holds %q", object.Key, object.Data)
			}
		}
		if strings.Join(keys, " ") != test.found || (err != nil) != (test.refusedFor != "") || err != nil && !strings.Contains(err.Error(), test.refusedFor) {
			t.Errorf("%s in %s: %q, %v", test.key, test.region, keys, err)
		}
	}
}
