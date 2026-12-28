package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guesttcp"
)

// Target groups of type instance forward to a port of a local virtual machine.
// The load balancer connects from its own network interface, so the security
// groups of the instance decide by that interface, not by the client's address.
// https://docs.aws.amazon.com/elasticloadbalancing/latest/application/target-group-register-targets.html
const elbTargetInstance = "instance"

// elbConnectTimeout is the documented limit to connect to a target. Local
// instances answer a whole exchange in it.
const elbConnectTimeout = guesttcp.DialLifetime

var elbInstancePattern = regexp.MustCompile(`^(i-[0-9a-f]{17})(?::([1-9][0-9]{0,4}))?$`)

// elbInstanceTarget reads a registered instance: its ID and the port on it. The
// port is 0 when the caller of the API left it out.
func elbInstanceTarget(target string) (string, uint16, bool) {
	parts := elbInstancePattern.FindStringSubmatch(target)
	if parts == nil {
		return "", 0, false
	}
	if parts[2] == "" {
		return parts[1], 0, true
	}
	port, err := strconv.ParseUint(parts[2], 10, 16)
	if err != nil {
		return "", 0, false
	}
	return parts[1], uint16(port), true
}

// elbInstanceHealth are the documented defaults for instance targets. Health
// checks are always on for this target type.
func elbInstanceHealth() ELBHealthCheck {
	return ELBHealthCheck{Enabled: true, Path: "/", Matcher: "200", Interval: 30, Timeout: 5, Healthy: 5, Unhealthy: 2}
}

// elbInstanceTargetGroup reads the members that only an instance target group has.
func elbInstanceTargetGroup(f *elbForm, tg *ELBTargetGroup) error {
	if protocol, _ := f.get("Protocol"); protocol != "HTTP" {
		return elbConfig("A target group of type instance needs Protocol HTTP; the simulator has no TLS listener.")
	}
	if version, ok := f.get("ProtocolVersion"); ok && version != "HTTP1" {
		return elbConfig("Only ProtocolVersion HTTP1 is simulated.")
	}
	tg.Type = elbTargetInstance
	if err := elbTargetGroupNetwork(f, tg); err != nil {
		return err
	}
	var err error
	tg.Health, err = elbParseHealth(f, elbInstanceHealth())
	return err
}

// elbTargetGroupNetwork reads what target groups in a VPC have in common.
func elbTargetGroupNetwork(f *elbForm, tg *ELBTargetGroup) error {
	port, ok, err := f.integer("Port", 1, 65535)
	if err != nil {
		return err
	}
	if !ok {
		return elbInvalid("Port is required for a target group of type " + tg.Type + ".")
	}
	tg.Port = port
	if tg.VPCID, _ = f.get("VpcId"); tg.VPCID == "" {
		return elbInvalid("VpcId is required for a target group of type " + tg.Type + ".")
	}
	if protocol, ok := f.get("HealthCheckProtocol"); ok && protocol != "HTTP" {
		return elbConfig("Health checks use HTTP; the simulator has no TLS listener.")
	}
	if on, ok := f.get("HealthCheckPort"); ok && on != "traffic-port" && (tg.Type == elbTargetInstance || on != fmt.Sprint(port)) {
		return elbConfig("Health checks use the port of the target (traffic-port).")
	}
	if address, ok := f.get("IpAddressType"); ok && address != "ipv4" {
		return elbConfig("Only the ipv4 address type is simulated.")
	}
	return nil
}

// ec2InstancePlacement returns the subnet of an instance that a stack declares.
func ec2InstancePlacement(ctx context.Context, tx *sql.Tx, region, instance string) (EC2NetworkResource, error) {
	const kind = "AWS::EC2::Instance"
	var data string
	err := tx.QueryRowContext(ctx, `SELECT s.document FROM aws_cfn_ownership o JOIN aws_cfn_stacks s ON s.id=o.stack_id WHERE o.namespace=? AND o.kind=? AND o.physical_id=?`,
		stackResourceNamespace(region, kind), kind, instance).Scan(&data)
	if err != nil {
		return EC2NetworkResource{}, err
	}
	var stack StackRecord
	if err = json.Unmarshal([]byte(data), &stack); err != nil {
		return EC2NetworkResource{}, err
	}
	for _, r := range stack.Resources {
		if r.Type == kind && r.PhysicalID == instance {
			return networkRead(ctx, tx, region, stringValue(r.Properties["SubnetId"]))
		}
	}
	return EC2NetworkResource{}, sql.ErrNoRows
}

func elbRegisterInstance(ctx context.Context, tx *sql.Tx, region, arn, target string, authorize func(string, string) error) error {
	tg, epoch, target, err := elbInstanceGroup(ctx, tx, region, arn, target, "RegisterTargets", authorize)
	if err != nil {
		return err
	}
	var current string
	switch err = tx.QueryRowContext(ctx, "SELECT function_arn FROM aws_elb_targets WHERE target_group=?", arn).Scan(&current); {
	case err == nil && current == target:
		return nil
	case err == nil:
		return elbErr("TooManyTargets", "A target group can have only one registered target in the simulator.")
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	instance, _, _ := elbInstanceTarget(target)
	subnet, err := ec2InstancePlacement(ctx, tx, region, instance)
	if errors.Is(err, sql.ErrNoRows) || err == nil && subnet.VPCID != tg.VPCID {
		return elbErr("InvalidTarget", "The instance '"+instance+"' does not exist in the VPC of the target group.")
	} else if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_elb_targets(target_group,function_arn,epoch,state,reason,description,successes,failures,due) VALUES(?,?,?,'initial','Elb.InitialHealthChecking','Initial health checking in progress.',0,0,0)", arn, target, epoch); err != nil {
		return err
	}
	return elbBump(ctx, tx, arn, time.Now())
}

// elbDeregisterInstance removes it at once; an unregistered target succeeds.
func elbDeregisterInstance(ctx context.Context, tx *sql.Tx, region, arn, target string, authorize func(string, string) error) error {
	_, _, target, err := elbInstanceGroup(ctx, tx, region, arn, target, "DeregisterTargets", authorize)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM aws_elb_targets WHERE target_group=? AND function_arn=?", arn, target)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err
	}
	return elbBump(ctx, tx, arn, time.Now())
}

// elbInstanceGroup authorizes the change of an instance target group, and fills
// in the port of the group for a target without its own.
func elbInstanceGroup(ctx context.Context, tx *sql.Tx, region, arn, target, action string, authorize func(string, string) error) (ELBTargetGroup, int64, string, error) {
	if err := elbARN(elbTGARNPattern, region, arn, "target group"); err != nil {
		return ELBTargetGroup{}, 0, "", err
	}
	if err := authorize("elasticloadbalancing:"+action, arn); err != nil {
		return ELBTargetGroup{}, 0, "", err
	}
	tg, epoch, err := elbTargetGroupFor(ctx, tx, region, arn)
	if err == nil && tg.Type != elbTargetInstance {
		err = elbErr("InvalidTarget", "An instance is a target only of a target group of type instance.")
	}
	return tg, epoch, elbTargetKey(target, tg.Port), err
}

func elbTargetKey(target string, port int) string {
	if instance, own, ok := elbInstanceTarget(target); ok && own == 0 {
		return instance + ":" + strconv.Itoa(port)
	}
	return target
}

// changeInstanceTarget runs one of the two functions above in its own transaction.
func (s *ELBStore) changeInstanceTarget(ctx context.Context, change func(context.Context, *sql.Tx, string, string, string, func(string, string) error) error, region, arn, target string, authorize func(string, string) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = change(ctx, tx, region, arn, target, authorize); err != nil {
		return err
	}
	return tx.Commit()
}

// elbNode is the network interface of a load balancer that reaches an instance:
// the one in the Availability Zone of the instance, or else the first.
func elbNode(ctx context.Context, tx *sql.Tx, region, balancer, instance string) (*EC2PrivateSource, error) {
	lb, err := elbReadLoadBalancer(ctx, tx, "arn=? AND region=?", balancer, region)
	if err != nil {
		return nil, err
	}
	target, err := ec2InstancePlacement(ctx, tx, region, instance)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // It was deleted: nothing answers.
	} else if err != nil {
		return nil, err
	}
	if len(lb.Subnets) == 0 || lb.VPCID != target.VPCID {
		return nil, nil
	}
	id := lb.Subnets[max(0, slices.IndexFunc(lb.Subnets, func(id string) bool { return lb.SubnetZones[id] == target.AvailabilityZone }))]
	subnet, err := networkRead(ctx, tx, region, id)
	if err != nil {
		return nil, err
	}
	address, err := subnetAddress(subnet, catalog.ELBNodeHost)
	if err != nil {
		return nil, err
	}
	return &EC2PrivateSource{Address: address, Groups: lb.SecurityGroups}, nil
}

// ec2InstanceHost is the address of a local instance in its subnet, counted from the
// first. See catalog.ELBNodeHost for the one of a load balancer.
const ec2InstanceHost = 4

func subnetAddress(subnet EC2NetworkResource, host int) (netip.Addr, error) {
	prefix, err := netip.ParsePrefix(subnet.CIDR)
	address := prefix.Masked().Addr()
	for range host {
		address = address.Next()
	}
	return address, err
}

// serveInstanceTarget passes one request to the registered instance. When it
// wrote nothing it returns the status and reason of the load balancer's answer.
// A positive limit is the time that the caller of the load balancer waits.
func (g *Gateway) serveInstanceTarget(w http.ResponseWriter, r *http.Request, region string, route elbRoute, path string, body []byte, limit time.Duration) (int, string) {
	if limit <= 0 || limit > elbConnectTimeout {
		limit = elbConnectTimeout
	}
	exchange := instanceExchange{region: region, method: r.Method, path: path, query: r.URL.RawQuery, host: r.Host, body: body, source: route.source, header: r.Header.Clone()}
	exchange.header.Set("X-Forwarded-For", forwardedFor(r, strings.Join(r.Header.Values("X-Forwarded-For"), ", ")))
	exchange.header.Set("X-Forwarded-Proto", "http")
	exchange.header.Set("X-Forwarded-Port", strconv.Itoa(route.port))
	exchange.instance, exchange.port, _ = elbInstanceTarget(route.target)
	answer, err := g.askInstance(r.Context(), exchange, limit)
	switch {
	case err == nil:
		answer.write(w)
		return 0, ""
	case errors.Is(err, errInstanceRequest):
		return 400, "The request headers or the path cannot be passed on."
	case errors.Is(err, ErrInstanceMissing):
		return 503, "The registered instance does not run."
	case errors.Is(err, ErrInstancePortClosed):
		return 504, "The instance did not answer: none of its security groups opens this one port to the load balancer."
	case errors.Is(err, context.DeadlineExceeded):
		return 504, "The instance did not answer within " + limit.String() + "."
	case errors.Is(err, errInstanceAnswer), errors.Is(err, guesttcp.ErrExchangeBudget):
		return 502, "The answer of the instance is not a complete HTTP answer of at most 512 KiB."
	}
	return 502, "The instance refused the connection, or broke it off."
}

// checkInstanceTarget sends one health check of a load balancer to an instance.
func (g *Gateway) checkInstanceTarget(ctx context.Context, region string, check elbCheck) (int, error) {
	exchange := instanceExchange{region: region, method: http.MethodGet, header: http.Header{"User-Agent": {"ELB-HealthChecker/2.0"}}}
	exchange.instance, exchange.port, _ = elbInstanceTarget(check.function)
	exchange.path, exchange.query, _ = strings.Cut(check.health.Path, "?")
	err := func() error {
		tx, err := g.ELB.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var balancer string
		if err = tx.QueryRowContext(ctx, "SELECT load_balancer FROM aws_elb_listeners WHERE target_group=? LIMIT 1", check.group).Scan(&balancer); err != nil {
			return err
		}
		subnet, err := ec2InstancePlacement(ctx, tx, region, exchange.instance)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // It was deleted: the check fails below.
		} else if err != nil {
			return err
		}
		address, err := subnetAddress(subnet, ec2InstanceHost)
		if err != nil {
			return err
		}
		exchange.host = netip.AddrPortFrom(address, exchange.port).String()
		exchange.source, err = elbNode(ctx, tx, region, balancer, exchange.instance)
		return err
	}()
	if err != nil {
		return 0, errELBInternal
	}
	answer, err := g.askInstance(ctx, exchange, min(elbConnectTimeout, time.Duration(check.health.Timeout)*time.Second))
	switch {
	case err == nil:
		return answer.status, nil
	case errors.Is(err, ErrInstancePortClosed), errors.Is(err, context.DeadlineExceeded):
		return 0, errELBTargetTimeout
	}
	return 0, errELBTargetFailed
}
