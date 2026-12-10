package aws

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestLocalShieldResourceFindsOnlyStoredResourcesOfTheNamedType(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "shield.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	if _, err := db.Exec(cfDistributionSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRoute53Store(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewELBStore(db); err != nil {
		t.Fatal(err)
	}
	const alb = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
	for _, statement := range []string{
		"INSERT INTO aws_cloudfront_distributions VALUES('DAAAAAAAAAAAAAAAAAAAAAAAA','c','r','b','t','us-east-1','{}')",
		"INSERT INTO aws_route53_zones VALUES('Z1ABC','example.com.','ref','')",
		"INSERT INTO aws_elb_load_balancers VALUES('" + alb + "','us-east-1','web','{}')",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx := context.Background()
	for _, c := range []struct {
		name, kind, arn string
		want            bool
	}{
		{"stored distribution", "CLOUDFRONT_DISTRIBUTION", cfDistributionARN + "DAAAAAAAAAAAAAAAAAAAAAAAA", true},
		{"missing distribution", "CLOUDFRONT_DISTRIBUTION", cfDistributionARN + "DBBBBBBBBBBBBBBBBBBBBBBBB", false},
		{"stored zone", "ROUTE_53_HOSTED_ZONE", "arn:aws:route53:::hostedzone/Z1ABC", true},
		{"missing zone", "ROUTE_53_HOSTED_ZONE", "arn:aws:route53:::hostedzone/Z2", false},
		{"stored load balancer", "APPLICATION_LOAD_BALANCER", alb, true},
		{"missing load balancer", "APPLICATION_LOAD_BALANCER", alb + "0", false},
		{"a zone ARN checked as a distribution", "CLOUDFRONT_DISTRIBUTION", "arn:aws:route53:::hostedzone/Z1ABC", false},
		{"a type without a native store", "ELASTIC_IP_ALLOCATION", "arn:aws:ec2:us-east-1:000000000000:eip-allocation/eipalloc-0", false},
	} {
		got, err := LocalShieldResource(ctx, tx, c.kind, c.arn)
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalShieldResource(ctx, tx, "ROUTE_53_HOSTED_ZONE", "arn:aws:route53:::hostedzone/Z1ABC"); err == nil {
		t.Error("a finished transaction must report its error")
	}
}
