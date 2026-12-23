package aws

import (
	"context"
	"database/sql"
)

// LocalFirewallManagerResources lists, inside the catalog's transaction, the
// ARNs of the resources a Firewall Manager policy of the given resource type
// covers in this simulator's own stores: the Application Load Balancers of the Region for
// AWS::ElasticLoadBalancingV2::LoadBalancer, and every distribution for
// AWS::CloudFront::Distribution. Any other type has no native store and
// yields no resources.
func LocalFirewallManagerResources(ctx context.Context, tx *sql.Tx, resourceType, region string) ([]string, error) {
	var query, prefix string
	args := []any{}
	switch resourceType {
	case "AWS::ElasticLoadBalancingV2::LoadBalancer":
		query, args = "SELECT arn FROM aws_elb_load_balancers WHERE region=? AND instr(arn,':loadbalancer/app/')>0 ORDER BY arn", append(args, region)
	case "AWS::CloudFront::Distribution":
		query, prefix = "SELECT id FROM aws_cloudfront_distributions ORDER BY id", cfDistributionARN
	default:
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, prefix+id)
	}
	return out, rows.Err()
}
