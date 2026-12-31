package aws

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
)

var errELBPlacement = errors.New("inconsistent load balancer placement")

// resolveELBPlacement runs in the same transaction as the authorized create.
// The simulator has no default group, so a new ALB needs an explicit group; a
// Network Load Balancer can have none. The network of a load balancer belongs to
// the same owner: EC2 API calls, or the stack that declares all of them. An identical retry of a
// historical load balancer never enters here.
func resolveELBPlacement(ctx context.Context, tx *sql.Tx, lb *ELBLoadBalancer) error {
	if len(lb.Subnets) == 0 {
		return elbConfig("A load balancer needs a subnet.")
	}
	if len(lb.Subnets) < 2 && lb.Type != elbNetwork {
		return elbConfig("An application load balancer needs at least two subnets in distinct Availability Zones.")
	}
	lb.VPCID = ""
	lb.SubnetZones = make(map[string]string, len(lb.Subnets))
	zones := make(map[string]bool, len(lb.Subnets))
	for _, id := range lb.Subnets {
		r, err := networkRead(ctx, tx, lb.Region, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != ec2NativeSubnetKind || lb.StackID != "" && r.StackID != lb.StackID) {
			return elbErr("SubnetNotFound", "A subnet does not exist in this region.")
		}
		if err != nil {
			return err
		}
		vpc, zone := r.VPCID, r.AvailabilityZone
		if lb.StackID == "" {
			if r.StackID != ec2NativeOwner {
				return elbErr("InvalidSubnet", "Placement requires EC2-managed subnets.")
			}
			subnet, err := nativeSubnetReadback(ctx, tx, r)
			if err != nil {
				return err
			}
			vpc, zone = subnet.VPC, subnet.AZ
		}
		if lb.VPCID != "" && lb.VPCID != vpc || zones[zone] {
			return elbErr("InvalidSubnet", "Use one subnet per Availability Zone in a single VPC.")
		}
		lb.VPCID = vpc
		lb.SubnetZones[id] = zone
		zones[zone] = true
	}
	if len(lb.SecurityGroups) == 0 && lb.Type != elbNetwork {
		return elbErr("InvalidSecurityGroup", "Specify an EC2-managed security group. Local VPCs have no default security group.")
	}
	for _, id := range lb.SecurityGroups {
		if lb.StackID != "" {
			r, err := networkRead(ctx, tx, lb.Region, id)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != ec2SecurityGroupKind || r.StackID != lb.StackID || r.VPCID != lb.VPCID) {
				return elbErr("InvalidSecurityGroup", "A security group does not belong to the VPC of the stack.")
			} else if err != nil {
				return err
			}
			continue
		}
		group, err := readEC2NativeSecurityGroup(ctx, tx, lb.Region, id)
		var invalid *ec2Failure
		if errors.As(err, &invalid) && (invalid.code == "InvalidGroup.NotFound" || invalid.code == "UnsupportedOperation") {
			return elbErr("InvalidSecurityGroup", "A security group does not belong to the selected native VPC.")
		}
		if err != nil {
			return err
		}
		if group.VPCID != lb.VPCID {
			return elbErr("InvalidSecurityGroup", "A security group does not belong to the selected native VPC.")
		}
	}
	return nil
}

// Before native placement, ALBs stored only the submitted subnet/group strings.
// Such rows have no verified VPC or child references, even if those IDs later exist.
func checkELBPlacementRefs(ctx context.Context, tx *sql.Tx, lb ELBLoadBalancer) error {
	// A reference in any other region can never match a submitted resource ID.
	ids, err := elbStrings(ctx, tx, "SELECT CASE WHEN region=? THEN resource_id ELSE '' END FROM aws_elb_placement_refs WHERE alb=?", lb.Region, lb.ARN)
	if err != nil {
		return err
	}
	if lb.VPCID == "" {
		if len(ids) != 0 || len(lb.SubnetZones) != 0 {
			return errELBPlacement
		}
		return nil
	}
	resolved := lb
	if err := resolveELBPlacement(ctx, tx, &resolved); err != nil {
		return errELBPlacement
	}
	if resolved.VPCID != lb.VPCID || !maps.Equal(resolved.SubnetZones, lb.SubnetZones) {
		return errELBPlacement
	}
	want := append(slices.Clone(lb.Subnets), lb.SecurityGroups...)
	if !elbSameSet(ids, want) {
		return errELBPlacement
	}
	return nil
}
