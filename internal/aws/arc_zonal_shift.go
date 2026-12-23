package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalZonalShiftResources lists, inside the catalog's transaction, the
// Application Load Balancers of the Region that a zonal shift can name. A load balancer stored
// by a release without subnets has no recorded zones and is left out.
func LocalZonalShiftResources(ctx context.Context, tx *sql.Tx, region string) ([]catalog.ZonalResource, error) {
	rows, err := tx.QueryContext(ctx, "SELECT rowid,arn,name,document FROM aws_elb_load_balancers WHERE region=? AND instr(arn,':loadbalancer/app/')>0 ORDER BY rowid", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.ZonalResource
	for rows.Next() {
		var resource catalog.ZonalResource
		var document []byte
		if err := rows.Scan(&resource.Seq, &resource.ARN, &resource.Name, &document); err != nil {
			return nil, err
		}
		var lb ELBLoadBalancer
		if err := json.Unmarshal(document, &lb); err != nil {
			return nil, err
		}
		if len(lb.SubnetZones) == 0 {
			continue
		}
		resource.Zones = slices.Sorted(maps.Values(lb.SubnetZones))
		out = append(out, resource)
	}
	return out, rows.Err()
}
