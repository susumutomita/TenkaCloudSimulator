package aws

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// EC2Network gives the EC2 kinds of the catalog the native VPC and load balancer
// stores. gateway is read per request because it is composed after the catalog.
func EC2Network(gateway func() *Gateway) *catalog.EC2Network {
	return &catalog.EC2Network{LoadBalancer: ec2EndpointBalancer, Place: ec2EndpointPlace, Refer: ec2EndpointRefer, Tags: ec2NativeTagged,
		RevokeIngress: func(ctx context.Context, region, group string, rules []catalog.EC2SecurityGroupRule, dry bool) ([]catalog.EC2SecurityGroupRule, error) {
			g := gateway()
			if g == nil || g.Stacks == nil {
				return nil, errors.New("the store of the stacks is not available")
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			removed, err := (&EC2NetworkStore{g.Stacks.db}).RevokeIngress(ctx, region, group, rules, dry)
			if errors.Is(err, context.DeadlineExceeded) {
				err = &catalog.EC2NetworkProblem{Code: "IncorrectState", Message: "The virtual machine of the stack did not take a packet for 10 seconds, and its network cannot change before. Read the rules of the group and repeat the request."}
			}
			return removed, err
		},
		Forward: func(w http.ResponseWriter, r *http.Request, region, balancer string, port int, path string) (int, string) {
			found := elbAnyARNPattern.FindStringSubmatch(balancer)
			if g := gateway(); g != nil && found != nil {
				return g.answerELB(w, r, region, found[2], port, path, 0)
			}
			return http.StatusServiceUnavailable, "The load balancer of the service is not available."
		}}
}

func ec2EndpointBalancer(ctx context.Context, tx *sql.Tx, region, arn string) (catalog.EC2LoadBalancer, error) {
	if found := elbAnyARNPattern.FindStringSubmatch(arn); found == nil || found[1] != region {
		return catalog.EC2LoadBalancer{}, &catalog.EC2NetworkProblem{Code: "InvalidNetworkLoadBalancerArn.Malformed", Message: "The load balancer ARN is not valid in this Region."}
	}
	lb, err := elbReadLoadBalancer(ctx, tx, "arn=? AND region=?", arn, region)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.EC2LoadBalancer{}, &catalog.EC2NetworkProblem{Code: "InvalidNetworkLoadBalancerArn.NotFound", Message: "The load balancer " + arn + " does not exist."}
	}
	kind := "application"
	if lb.Type != "" {
		kind = lb.Type
	}
	return catalog.EC2LoadBalancer{Type: kind, Scheme: lb.Scheme, VPC: lb.VPCID, Zones: lb.SubnetZones}, err
}

// ec2EndpointPlace checks the VPC, subnets and security groups of an endpoint.
// Like the placement of a load balancer it needs EC2-managed ones, because
// CloudFormation deletes its own without asking who uses them.
func ec2EndpointPlace(ctx context.Context, tx *sql.Tx, region, vpc string, subnets, groups []string) (catalog.EC2Placement, error) {
	placed := catalog.EC2Placement{Zones: map[string]string{}, Groups: map[string]string{}}
	refuse := func(code, message string) (catalog.EC2Placement, error) {
		return catalog.EC2Placement{}, &catalog.EC2NetworkProblem{Code: code, Message: message}
	}
	switch r, err := networkRead(ctx, tx, region, vpc); {
	case errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != ec2RTVPC:
		return refuse("InvalidVpcID.NotFound", "The VPC does not exist in this Region.")
	case err != nil:
		return placed, err
	}
	used := map[string]bool{}
	for _, id := range subnets {
		r, err := networkRead(ctx, tx, region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != ec2NativeSubnetKind || r.StackID != ec2NativeOwner) {
			return refuse("InvalidSubnetID.NotFound", "An EC2-managed subnet named by the request does not exist in this Region.")
		} else if err != nil {
			return placed, err
		}
		subnet, err := nativeSubnetReadback(ctx, tx, r)
		if err != nil {
			return placed, err
		}
		if subnet.VPC != vpc {
			return refuse("InvalidParameter", "The subnet "+id+" is not in the VPC "+vpc+".")
		}
		if used[subnet.AZ] {
			return refuse("DuplicateSubnetsInSameZone", "Use one subnet per Availability Zone.")
		}
		used[subnet.AZ], placed.Zones[id] = true, subnet.AZ
	}
	for _, id := range groups {
		if _, twice := placed.Groups[id]; twice {
			return refuse("InvalidParameter", "The request names the security group "+id+" twice.")
		}
		group, err := readEC2NativeSecurityGroup(ctx, tx, region, id)
		var invalid *ec2Failure
		if errors.As(err, &invalid) {
			return refuse(invalid.code, invalid.message)
		} else if err != nil {
			return placed, err
		}
		if group.VPCID != vpc {
			return refuse("InvalidParameter", "The security group "+id+" is not in the VPC "+vpc+".")
		}
		placed.Groups[id] = group.Name
	}
	return placed, nil
}

// ec2EndpointRefer stores what an endpoint service or endpoint uses. The foreign
// keys keep each of them from being deleted, and a Network Load Balancer "can be
// associated with a single endpoint service".
func ec2EndpointRefer(ctx context.Context, tx *sql.Tx, owner, region string, balancers, resources []string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_ec2_endpoint_refs WHERE owner=?", owner); err != nil {
		return err
	}
	for _, arn := range balancers {
		var taken bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_ec2_endpoint_refs WHERE balancer=? AND owner GLOB '*:vpc-endpoint-service/*')", arn).Scan(&taken); err != nil {
			return err
		}
		if taken && strings.Contains(owner, ":vpc-endpoint-service/") {
			return &catalog.EC2NetworkProblem{Code: "InvalidParameter", Message: "The load balancer " + arn + " is associated with another endpoint service."}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO aws_ec2_endpoint_refs(owner,balancer) VALUES(?,?)", owner, arn); err != nil {
			return err
		}
	}
	for _, id := range resources {
		if _, err := tx.ExecContext(ctx, "INSERT INTO aws_ec2_endpoint_refs(owner,region,resource_id) VALUES(?,?,?)", owner, region, id); err != nil {
			return err
		}
	}
	return nil
}

// ec2EndpointFree refuses deleting a subnet or security group that an endpoint
// or a network interface uses, or an Amazon EVS environment.
func ec2EndpointFree(ctx context.Context, tx *sql.Tx, region, id string) error {
	var owner string
	err := tx.QueryRowContext(ctx, "SELECT owner FROM aws_ec2_endpoint_refs WHERE region=? AND resource_id=? LIMIT 1", region, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return ec2Invalid("DependencyViolation", owner[strings.LastIndex(owner, "/")+1:]+" still uses "+id+".")
}

func isPrivateLink(r *http.Request) bool { return catalog.IsPrivateLinkTraffic(r) }

// servePrivateLink takes a request to an interface endpoint to the catalog,
// which knows the endpoint, unless the session is limited to one instance.
func (g *Gateway) servePrivateLink(w http.ResponseWriter, r *http.Request) {
	engine, ok := g.Catalog.(*catalog.Engine)
	if _, scoped := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary); scoped || !ok {
		http.Error(w, "Interface endpoints are not available to this session.", http.StatusForbidden)
		return
	}
	engine.ServePrivateLink(w, r)
}
