package aws

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestLocalFirewallManagerResourcesListsStoredResourcesOfTheTypeAndRegion(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "fms.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	if _, err := db.Exec(cfDistributionSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := NewELBStore(db); err != nil {
		t.Fatal(err)
	}
	const (
		web   = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
		api   = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/api/60dc6c495c0c9188"
		tokyo = "arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/web/70dc6c495c0c9188"
	)
	for _, statement := range []string{
		"INSERT INTO aws_cloudfront_distributions VALUES('DBBBBBBBBBBBBBBBBBBBBBBBB','c2','r','b','t','us-east-1','{}')",
		"INSERT INTO aws_cloudfront_distributions VALUES('DAAAAAAAAAAAAAAAAAAAAAAAA','c1','r','b','t','us-east-1','{}')",
		"INSERT INTO aws_elb_load_balancers VALUES('" + web + "','us-east-1','web','{}')",
		"INSERT INTO aws_elb_load_balancers VALUES('" + api + "','us-east-1','api','{}')",
		"INSERT INTO aws_elb_load_balancers VALUES('" + tokyo + "','ap-northeast-1','web','{}')",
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
		name, kind, region string
		want               []string
	}{
		{"load balancers of one Region", "AWS::ElasticLoadBalancingV2::LoadBalancer", "us-east-1", []string{api, web}},
		{"load balancers of another Region", "AWS::ElasticLoadBalancingV2::LoadBalancer", "ap-northeast-1", []string{tokyo}},
		{"a Region without load balancers", "AWS::ElasticLoadBalancingV2::LoadBalancer", "eu-west-1", []string{}},
		{"every distribution", "AWS::CloudFront::Distribution", "us-east-1", []string{cfDistributionARN + "DAAAAAAAAAAAAAAAAAAAAAAAA", cfDistributionARN + "DBBBBBBBBBBBBBBBBBBBBBBBB"}},
		{"a type without a native store", "AWS::EC2::EIP", "us-east-1", nil},
	} {
		got, err := LocalFirewallManagerResources(ctx, tx, c.kind, c.region)
		if err != nil || fmt.Sprint(got) != fmt.Sprint(c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalFirewallManagerResources(ctx, tx, "AWS::CloudFront::Distribution", "us-east-1"); err == nil {
		t.Error("a finished transaction must report its error")
	}
}

// A damaged row (a NULL key that SQLite admits in a non-INTEGER primary key)
// is reported as an error, not skipped or listed as an empty ARN.
func TestLocalFirewallManagerResourcesReportsADamagedRow(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "fms.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	if _, err := db.Exec(cfDistributionSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := NewELBStore(db); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO aws_cloudfront_distributions VALUES('DAAAAAAAAAAAAAAAAAAAAAAAA','c1','r','b','t','us-east-1','{}')",
		"INSERT INTO aws_cloudfront_distributions VALUES(NULL,'c2','r','b','t','us-east-1','{}')",
		"INSERT INTO aws_elb_load_balancers VALUES(NULL,'us-east-1','web','{}')",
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
	for _, kind := range []string{"AWS::CloudFront::Distribution", "AWS::ElasticLoadBalancingV2::LoadBalancer"} {
		got, err := LocalFirewallManagerResources(context.Background(), tx, kind, "us-east-1")
		if err == nil || got != nil {
			t.Errorf("%s: a NULL key must be reported, got %v, %v", kind, got, err)
		}
	}
}
