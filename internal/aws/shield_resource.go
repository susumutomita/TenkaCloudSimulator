package aws

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// LocalShieldResource reports whether a resource that Shield Advanced is asked
// to protect exists in this simulator's own store, inside the catalog's
// transaction. It answers only for the types that have a native store here:
// CloudFront distributions, Route 53 hosted zones and Application Load
// Balancers. Any other kind, and any ARN that does not name a stored resource,
// is reported as absent.
func LocalShieldResource(ctx context.Context, tx *sql.Tx, kind, arn string) (bool, error) {
	var query, key string
	switch {
	case kind == "CLOUDFRONT_DISTRIBUTION" && strings.HasPrefix(arn, cfDistributionARN):
		query, key = "SELECT 1 FROM aws_cloudfront_distributions WHERE id=?", strings.TrimPrefix(arn, cfDistributionARN)
	case kind == "ROUTE_53_HOSTED_ZONE" && strings.HasPrefix(arn, "arn:aws:route53:::hostedzone/"):
		query, key = "SELECT 1 FROM aws_route53_zones WHERE id=?", strings.TrimPrefix(arn, "arn:aws:route53:::hostedzone/")
	case kind == "APPLICATION_LOAD_BALANCER":
		query, key = "SELECT 1 FROM aws_elb_load_balancers WHERE arn=?", arn
	default:
		return false, nil
	}
	var found int
	err := tx.QueryRowContext(ctx, query, key).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
