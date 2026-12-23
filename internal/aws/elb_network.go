package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Network Load Balancers. The one target the simulator can really reach behind
// a TCP listener is a local Application Load Balancer, AWS's own pattern for
// putting HTTP behind AWS PrivateLink: a target group of type alb holds one
// Application Load Balancer, whose listener on the target group's port answers.
// https://docs.aws.amazon.com/elasticloadbalancing/latest/network/application-load-balancer-target.html
const (
	elbNetwork   = "network"
	elbTargetALB = "alb"
	// elbNetworkPerALB: "You can associate an Application Load Balancer as a
	// target of up to two Network Load Balancers."
	elbNetworkPerALB = 2
)

// elbApplicationRows selects the Application Load Balancers among the stored
// rows. It names what it leaves out, so that a damaged row without an ARN still
// reaches the reader and is reported.
const elbApplicationRows = "coalesce(instr(arn,':loadbalancer/net/'),0)=0"

// errELBNoBackend says that the Application Load Balancer behind a Network Load
// Balancer listens no longer on the port of the target group.
var errELBNoBackend = errors.New("the Application Load Balancer behind this Network Load Balancer has no listener on the port of the target group")

func (lb ELBLoadBalancer) kind() string {
	if lb.Type == elbNetwork {
		return "net"
	}
	return "app"
}

func elbNetworkARN(region, name, id string) string {
	return elbPrefix(region) + "loadbalancer/net/" + name + "/" + id
}

// elbNetworkHealth are the documented defaults of an HTTP health check of a TCP
// target group; it cannot be disabled for this target type.
func elbNetworkHealth() ELBHealthCheck {
	return ELBHealthCheck{Enabled: true, Path: "/", Matcher: "200-399", Interval: 30, Timeout: 6, Healthy: 5, Unhealthy: 2}
}

// elbNetworkTargetGroup reads the members that only a target group of type alb has.
func elbNetworkTargetGroup(f *elbForm, tg *ELBTargetGroup) error {
	if protocol, _ := f.get("Protocol"); protocol != "TCP" {
		return elbConfig("A target group of type alb needs Protocol TCP.")
	}
	port, ok, err := f.integer("Port", 1, 65535)
	if err != nil {
		return err
	}
	if !ok {
		return elbInvalid("Port is required for a target group of type alb.")
	}
	tg.Type, tg.Port = elbTargetALB, port
	if tg.VPCID, _ = f.get("VpcId"); tg.VPCID == "" {
		return elbInvalid("VpcId is required for a target group of type alb.")
	}
	if protocol, ok := f.get("HealthCheckProtocol"); ok && protocol != "HTTP" {
		return elbConfig("Health checks of an Application Load Balancer use HTTP; the simulator has no TLS listener.")
	}
	if on, ok := f.get("HealthCheckPort"); ok && on != "traffic-port" && on != fmt.Sprint(port) {
		return elbConfig("Health checks use the port of the target group (traffic-port).")
	}
	if address, ok := f.get("IpAddressType"); ok && address != "ipv4" {
		return elbConfig("Only the ipv4 address type is simulated.")
	}
	tg.Health, err = elbParseHealth(f, elbNetworkHealth())
	return err
}

// elbListenerFits refuses a listener whose protocol or target group belongs to
// the other type of load balancer.
func elbListenerFits(lb ELBLoadBalancer, listener ELBListener, tg *ELBTargetGroup) error {
	network := lb.Type == elbNetwork
	if network != (listener.Protocol == "TCP") {
		return elbErr("UnsupportedProtocol", "Application Load Balancers have HTTP listeners and Network Load Balancers have TCP listeners in the simulator.")
	}
	if network && tg == nil {
		return elbErr("InvalidLoadBalancerAction", "A Network Load Balancer listener can only forward to a target group.")
	}
	if tg != nil && network != (tg.Type == elbTargetALB) {
		return elbConfig("A Network Load Balancer forwards to a target group of type alb and an Application Load Balancer to one of type lambda.")
	}
	if tg != nil && network && tg.VPCID != lb.VPCID {
		return elbConfig("The target group and the load balancer must be in the same VPC.")
	}
	return nil
}

// RegisterLoadBalancerTarget registers the Application Load Balancer of a target
// group of type alb. It must be in the VPC of the target group and have a
// listener on its port.
func (s *ELBStore) RegisterLoadBalancerTarget(ctx context.Context, region, arn, target string, port int, authorize func(string, string) error) error {
	return s.changeLoadBalancerTarget(ctx, "RegisterTargets", region, arn, target, port, authorize, func(tx *sql.Tx, tg ELBTargetGroup, epoch int64) (bool, error) {
		var current string
		switch err := tx.QueryRowContext(ctx, "SELECT function_arn FROM aws_elb_targets WHERE target_group=?", arn).Scan(&current); {
		case err == nil && current == target:
			return false, nil
		case err == nil:
			return false, elbErr("TooManyTargets", "A target group of type alb can have only one registered Application Load Balancer.")
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
		lb, err := elbReadLoadBalancer(ctx, tx, "arn=? AND region=?", target, region)
		if errors.Is(err, sql.ErrNoRows) || err == nil && lb.VPCID != tg.VPCID {
			return false, elbErr("InvalidTarget", "The Application Load Balancer does not exist in the VPC of the target group.")
		} else if err != nil {
			return false, err
		}
		if _, err = elbReadListener(ctx, tx, "load_balancer=? AND port=?", target, tg.Port); errors.Is(err, sql.ErrNoRows) {
			return false, elbErr("InvalidTarget", fmt.Sprintf("The Application Load Balancer needs a listener on port %d, the port of the target group.", tg.Port))
		} else if err != nil {
			return false, err
		}
		var used int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_elb_targets WHERE function_arn=?", target).Scan(&used); err != nil {
			return false, err
		}
		if used >= elbNetworkPerALB {
			return false, elbErr("TooManyRegistrationsForTargetId", fmt.Sprintf("An Application Load Balancer can be registered with at most %d target groups.", elbNetworkPerALB))
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO aws_elb_targets(target_group,function_arn,epoch,state,reason,description,successes,failures,due) VALUES(?,?,?,'initial','Elb.InitialHealthChecking','Initial health checking in progress.',0,0,0)", arn, target, epoch)
		return true, err
	})
}

// DeregisterLoadBalancerTarget removes it; an unregistered target succeeds.
func (s *ELBStore) DeregisterLoadBalancerTarget(ctx context.Context, region, arn, target string, port int, authorize func(string, string) error) error {
	return s.changeLoadBalancerTarget(ctx, "DeregisterTargets", region, arn, target, port, authorize, func(tx *sql.Tx, _ ELBTargetGroup, _ int64) (bool, error) {
		result, err := tx.ExecContext(ctx, "DELETE FROM aws_elb_targets WHERE target_group=? AND function_arn=?", arn, target)
		if err != nil {
			return false, err
		}
		changed, err := result.RowsAffected()
		return changed > 0, err
	})
}

func (s *ELBStore) changeLoadBalancerTarget(ctx context.Context, action, region, arn, target string, port int, authorize func(string, string) error, change func(*sql.Tx, ELBTargetGroup, int64) (bool, error)) error {
	if err := elbARN(elbTGARNPattern, region, arn, "target group"); err != nil {
		return err
	}
	if err := elbARN(elbLBARNPattern, region, target, "Application Load Balancer"); err != nil {
		return err
	}
	if err := authorize("elasticloadbalancing:"+action, arn); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tg, epoch, err := elbTargetGroupFor(ctx, tx, region, arn)
	if err != nil {
		return err
	}
	if tg.Type != elbTargetALB || port != 0 && port != tg.Port {
		return elbErr("InvalidTarget", "An Application Load Balancer is a target only of a target group of type alb, on the port of that group.")
	}
	changed, err := change(tx, tg, epoch)
	if err != nil {
		return err
	}
	if changed {
		if err := elbBump(ctx, tx, arn, time.Now()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// elbThroughNetwork follows a TCP listener to the listener of the Application
// Load Balancer that its target group holds, in the snapshot of the request.
// Without a registered target the route stays as it is and has no target.
func elbThroughNetwork(ctx context.Context, tx *sql.Tx, route elbRoute) (elbRoute, error) {
	tg, _, err := elbReadTargetGroup(ctx, tx, "arn=?", route.listener.Action.TargetGroupARN)
	if err != nil {
		return route, err
	}
	var balancer string
	if err = tx.QueryRowContext(ctx, "SELECT function_arn FROM aws_elb_targets WHERE target_group=?", tg.ARN).Scan(&balancer); errors.Is(err, sql.ErrNoRows) {
		return route, nil
	} else if err != nil {
		return route, err
	}
	next := elbRoute{port: tg.Port}
	next.listener, err = elbReadListener(ctx, tx, "load_balancer=? AND port=?", balancer, tg.Port)
	if errors.Is(err, sql.ErrNoRows) {
		return route, errELBNoBackend
	}
	return next, err
}

// elbProbe keeps the status of a health check answer and drops the rest.
type elbProbe struct {
	header http.Header
	status int
}

func (p *elbProbe) Header() http.Header { return p.header }
func (p *elbProbe) WriteHeader(status int) {
	if p.status == 0 {
		p.status = status
	}
}
func (p *elbProbe) Write(data []byte) (int, error) {
	p.WriteHeader(http.StatusOK)
	return len(data), nil
}

// checkLoadBalancerTarget sends one HTTP health check of a Network Load Balancer
// to the Application Load Balancer that is its target. It returns the status
// that load balancer answered, or an error when it answered nothing.
func (g *Gateway) checkLoadBalancerTarget(ctx context.Context, region string, check elbCheck) (int, error) {
	var name, data string
	if err := g.ELB.db.QueryRowContext(ctx, "SELECT b.name,g.document FROM aws_elb_load_balancers b, aws_elb_target_groups g WHERE b.arn=? AND g.arn=?", check.function, check.group).Scan(&name, &data); errors.Is(err, sql.ErrNoRows) {
		return 0, errELBTargetFailed
	} else if err != nil {
		return 0, errELBInternal
	}
	var tg ELBTargetGroup
	target, err := url.Parse(check.health.Path)
	if json.Unmarshal([]byte(data), &tg) != nil || err != nil {
		return 0, errELBInternal
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+strings.ToLower(name)+target.RequestURI(), http.NoBody)
	if err != nil {
		return 0, errELBTargetFailed
	}
	r.Header.Set("User-Agent", "ELB-HealthChecker/2.0")
	probe := &elbProbe{header: http.Header{}}
	switch status, _ := g.answerELB(probe, r, region, name, tg.Port, target.EscapedPath(), time.Duration(check.health.Timeout)*time.Second); status {
	case 0:
		return probe.status, nil
	case http.StatusNotFound:
		return 0, errELBTargetFailed // Nothing listens on the port.
	case http.StatusGatewayTimeout:
		return 0, errELBTargetTimeout
	default:
		return status, nil // What the load balancer itself would answer.
	}
}
