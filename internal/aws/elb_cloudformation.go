package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A stack makes load balancers through the same readers and store functions as
// the API: its properties are the members of the Query request, one for one.
const (
	stackLoadBalancer = "AWS::ElasticLoadBalancingV2::LoadBalancer"
	stackTargetGroup  = "AWS::ElasticLoadBalancingV2::TargetGroup"
	stackListener     = "AWS::ElasticLoadBalancingV2::Listener"
)

func stackELBKind(kind string) bool {
	return kind == stackLoadBalancer || kind == stackTargetGroup || kind == stackListener
}

func stackELBAttribute(kind, field string) bool {
	return slices.Contains(map[string][]string{
		stackLoadBalancer: {"DNSName", "LoadBalancerArn", "LoadBalancerFullName", "LoadBalancerName"},
		stackTargetGroup:  {"TargetGroupArn", "TargetGroupFullName", "TargetGroupName"},
		stackListener:     {"ListenerArn"},
	}[kind], field)
}

// A key with a dot, or the key member, would name another field of the request.
var stackELBProperty = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// stackELBForm writes resolved properties as the members of a Query request.
func stackELBForm(properties map[string]any) (*elbForm, error) {
	values := url.Values{}
	var add func(string, any) error
	add = func(name string, value any) error {
		switch v := value.(type) {
		case map[string]any:
			for key, item := range v {
				if !stackELBProperty.MatchString(key) {
					return fmt.Errorf("unsupported property %s", key)
				}
				if err := add(strings.TrimPrefix(name+"."+key, "."), item); err != nil {
					return err
				}
			}
		case []any:
			for i, item := range v {
				if err := add(name+".member."+strconv.Itoa(i+1), item); err != nil {
					return err
				}
			}
		case bool:
			values.Set(name, strconv.FormatBool(v))
		default:
			text, ok := stackScalarText(v)
			if !ok {
				return fmt.Errorf("unsupported value of %s", name)
			}
			values.Set(name, text)
		}
		return nil
	}
	return &elbForm{values: values, used: map[string]bool{}}, add("", properties)
}

// stackELB is what one resource of a stack declares; only its own kind is set.
type stackELB struct {
	balancer ELBLoadBalancer
	group    ELBTargetGroup
	target   string
	listener ELBListener
}

func compileStackELB(region, stackName, stackID, logical, kind string, p map[string]any, attrs map[string]string) (string, error) {
	declared, err := readStackELB(region, stackName, stackID, logical, kind, p)
	if err != nil {
		return "", err
	}
	switch kind {
	case stackLoadBalancer:
		lb := declared.balancer
		attrs[logical+".DNSName"] = elbDNSName(lb)
		attrs[logical+".LoadBalancerArn"] = lb.ARN
		attrs[logical+".LoadBalancerName"] = lb.Name
		_, attrs[logical+".LoadBalancerFullName"], _ = strings.Cut(lb.ARN, ":loadbalancer/")
		return lb.ARN, nil
	case stackTargetGroup:
		tg := declared.group
		attrs[logical+".TargetGroupArn"] = tg.ARN
		attrs[logical+".TargetGroupName"] = tg.Name
		attrs[logical+".TargetGroupFullName"] = "targetgroup/" + tg.Name + "/" + tg.ID
		return tg.ARN, nil
	}
	attrs[logical+".ListenerArn"] = declared.listener.ARN
	return declared.listener.ARN, nil
}

func readStackELB(region, stackName, stackID, logical, kind string, p map[string]any) (stackELB, error) {
	var out stackELB
	sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
	id := hex.EncodeToString(sum[:8])
	fields := make(map[string]any, len(p)+1)
	for key, value := range p {
		fields[key] = value
	}
	if _, named := p["Name"]; !named && kind != stackListener {
		fields["Name"] = stackELBName(stackName, logical, hex.EncodeToString(sum[8:14]))
	}
	targets := map[string]any{}
	if kind == stackTargetGroup && p["Targets"] != nil {
		targets["Targets"] = p["Targets"] // They have their own request in the API.
		delete(fields, "Targets")
	}
	form, err := stackELBForm(fields)
	if err != nil {
		return out, err
	}
	switch kind {
	case stackLoadBalancer:
		if out.balancer, err = elbLoadBalancerForm(form, region); err != nil {
			return out, err
		}
		lb := &out.balancer
		lb.ID, lb.StackID = id, stackID
		if lb.ARN = elbLoadBalancerARN(region, lb.Name, id); lb.Type == elbNetwork {
			lb.ARN = elbNetworkARN(region, lb.Name, id)
		}
	case stackTargetGroup:
		if out.group, err = elbTargetGroupForm(form, region); err != nil {
			return out, err
		}
		if err = form.finish(); err != nil {
			return out, err
		}
		out.group.ID, out.group.ARN = id, elbTargetGroupARN(region, out.group.Name, id)
		if form, err = stackELBForm(targets); err != nil {
			return out, err
		}
		ids, port, err := elbTargets(form, 1)
		if err != nil {
			return out, err
		}
		if len(ids) == 1 {
			if _, _, instance := elbInstanceTarget(ids[0]); !instance || port != 0 {
				return out, fmt.Errorf("a target group of a stack can only register an instance; register a Lambda function or a load balancer through the API")
			}
			out.target = ids[0]
		}
	default:
		if out.listener, err = elbListenerForm(form, region); err != nil {
			return out, err
		}
		if err = elbARN(elbAnyARNPattern, region, out.listener.LoadBalancerARN, "load balancer"); err != nil {
			return out, err
		}
		out.listener.ARN = elbListenerARN(out.listener.LoadBalancerARN, id)
	}
	return out, form.finish()
}

// stackELBName is the generated name: parts of both names and a unique end, in
// the 32 characters that a load balancer can have. A stack that is called
// internal must not get the prefix that AWS reserves.
func stackELBName(stack, logical, unique string) string {
	return stack[:min(len(stack), 7)] + "-" + logical[:min(len(logical), 11)] + "-" + unique
}

func createStackELB(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) error {
	declared, err := readStackELB(record.Region, record.Name, record.ID, r.LogicalID, r.Type, r.Properties)
	if err != nil {
		return ssmFailure{"ValidationError", err.Error()}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
		stackResourceNamespace(record.Region, r.Type), r.Type, r.PhysicalID, record.ID); err != nil {
		return stackConflict(err, r.PhysicalID+" already belongs to a stack.")
	}
	allow := func(string, string) error { return nil } // stackELBPermissions decided.
	var arn string
	switch r.Type {
	case stackLoadBalancer:
		var created ELBLoadBalancer
		created, err = elbCreateLoadBalancerTx(ctx, tx, declared.balancer, allow)
		arn = created.ARN
	case stackTargetGroup:
		var created ELBTargetGroup
		if created, err = elbCreateTargetGroupTx(ctx, tx, declared.group, allow); err == nil && declared.target != "" && created.ARN == r.PhysicalID {
			err = elbRegisterInstance(ctx, tx, record.Region, created.ARN, declared.target, allow)
		}
		arn = created.ARN
	default:
		var created ELBListener
		created, err = elbCreateListenerTx(ctx, tx, declared.listener, allow)
		arn = created.ARN
	}
	if err == nil && arn != r.PhysicalID {
		return ssmFailure{"AlreadyExistsException", "A load balancing resource with the same name or port exists outside this stack."}
	}
	return stackELBError(err)
}

func stackELBError(err error) error {
	var failure elbFailure
	if errors.As(err, &failure) {
		return ssmFailure{"ValidationError", failure.message}
	}
	return err
}

// checkStackFree refuses to delete a stack while something that it does not declare
// uses one of its load balancers, target groups or web ACLs, and would survive it.
// DeleteStack asks before its instance stops.
func checkStackFree(ctx context.Context, q elbQuery, record StackRecord) error {
	for _, r := range record.Resources {
		var err error
		query, id := "", r.PhysicalID
		switch r.Type {
		case stackTargetGroup:
			query = "SELECT load_balancer FROM aws_elb_listeners WHERE target_group=?"
		case stackLoadBalancer:
			query = `SELECT target_group FROM aws_elb_targets WHERE function_arn=?1 UNION ALL SELECT owner FROM aws_ec2_endpoint_refs WHERE balancer=?1
				UNION ALL SELECT id FROM aws_cloudfront_vpc_origins WHERE alb=?1`
		case stackWebACL:
			query = "SELECT resource_arn FROM aws_wafv2_balancer_associations WHERE acl_id=?1 UNION ALL SELECT resource_arn FROM aws_wafv2_associations WHERE acl_id=?1"
			id, _, err = wafACLParts(record.Region, id)
		case stackWebACLAssociation:
			_, err = stackWAFBinding(ctx, q, record, r)
		}
		if err != nil {
			return err
		}
		if query == "" {
			continue
		}
		users, err := elbStrings(ctx, q, query, id)
		if err != nil {
			return err
		}
		for _, user := range users {
			if !slices.ContainsFunc(record.Resources, func(own StackResource) bool { return own.PhysicalID == user }) {
				return ssmFailure{"ValidationError", r.PhysicalID + " is in use by " + user + ", and this stack does not declare that use. Delete or detach that first."}
			}
		}
	}
	return nil
}

// deleteStackELB tolerates a resource that an API call has deleted already.
func deleteStackELB(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) error {
	region, allow := record.Region, func(string, string) error { return nil }
	var err error
	switch r.Type {
	case stackLoadBalancer:
		// The API can have registered it in a target group of the stack.
		if _, err = tx.ExecContext(ctx, `DELETE FROM aws_elb_targets WHERE function_arn=? AND target_group IN
			(SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)`, r.PhysicalID, record.ID, stackTargetGroup); err == nil {
			err = elbDeleteLoadBalancerTx(ctx, tx, region, r.PhysicalID, allow)
		}
	case stackTargetGroup:
		// The declared listeners are gone. The API can have given a load balancer of the
		// stack another one, which goes with that load balancer.
		if _, err = tx.ExecContext(ctx, `DELETE FROM aws_elb_listeners WHERE target_group=? AND load_balancer IN
			(SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)`, r.PhysicalID, record.ID, stackLoadBalancer); err == nil {
			err = elbDeleteTargetGroupTx(ctx, tx, region, r.PhysicalID, allow)
		}
	default:
		var failure elbFailure
		if err = elbDeleteListenerTx(ctx, tx, region, r.PhysicalID, allow); errors.As(err, &failure) && failure.code == "ListenerNotFound" {
			err = nil
		}
	}
	return stackELBError(err)
}

func stackELBTable(kind string) string {
	return map[string]string{stackLoadBalancer: "aws_elb_load_balancers", stackTargetGroup: "aws_elb_target_groups", stackListener: "aws_elb_listeners"}[kind]
}

func stackELBPermissions(r StackResource, deleting bool, authorize func(string, string) error) error {
	action := strings.TrimPrefix(r.Type, "AWS::ElasticLoadBalancingV2::")
	if deleting {
		return authorize("elasticloadbalancing:Delete"+action, r.PhysicalID)
	}
	resource := r.PhysicalID
	if r.Type == stackListener {
		resource = stringValue(r.Properties["LoadBalancerArn"])
	}
	err := authorize("elasticloadbalancing:Create"+action, resource)
	if targets, _ := r.Properties["Targets"].([]any); err == nil && len(targets) > 0 {
		err = authorize("elasticloadbalancing:RegisterTargets", r.PhysicalID)
	}
	if tags, _ := r.Properties["Tags"].([]any); err == nil && len(tags) > 0 {
		err = authorize("elasticloadbalancing:AddTags", r.PhysicalID)
	}
	return err
}
