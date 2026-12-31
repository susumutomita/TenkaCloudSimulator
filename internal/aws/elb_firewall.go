package aws

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"regexp"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// A request to a local load balancer comes from this host, which cannot have an
// address of the internet or ask for a public name. These headers say what the
// client of the exercise has instead, for the firewall and for the target.
const (
	elbSourceHeader = "X-Simulator-Source-Address"
	elbHostHeader   = "X-Simulator-Host"
	// The answer says what the firewall decided about which address.
	elbFirewallHeader = "X-Simulator-Network-Firewall"
)

var elbHostName = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9._-]{0,251}[A-Za-z0-9_])?$`)

// filterELBRequest applies the headers above and asks the firewalls on the way
// from the internet whether the request arrives. A status other than 0 is the
// answer to the client. An internal load balancer has no such way.
func (g *Gateway) filterELBRequest(w http.ResponseWriter, r *http.Request, region, name string, port uint16) (*http.Request, int, string) {
	if values := r.Header.Values(elbSourceHeader); len(values) > 0 {
		client, err := netip.ParseAddrPort(values[0])
		if err != nil || len(values) > 1 || !client.Addr().Is4() || client.Port() == 0 {
			return r, http.StatusBadRequest, elbSourceHeader + " must be one IPv4 address and port, such as 203.0.113.7:50000."
		}
		r = r.WithContext(r.Context())
		r.RemoteAddr = client.String()
	}
	if values := r.Header.Values(elbHostHeader); len(values) > 0 {
		if len(values) > 1 || !elbHostName.MatchString(values[0]) {
			return r, http.StatusBadRequest, elbHostHeader + " must be one name without a port."
		}
		r = r.WithContext(r.Context())
		r.Host = values[0]
	}
	engine, ok := g.Catalog.(*catalog.Engine)
	if !ok || g.ELB == nil {
		return r, 0, ""
	}
	// answerELB reports a load balancer that is missing or cannot be read.
	lb, err := g.ELB.balancerNamed(r.Context(), region, name)
	if err != nil || lb.Scheme != "internet-facing" || lb.VPCID == "" {
		return r, 0, ""
	}
	client, ok := elbClient(r)
	if !ok {
		client = elbLocalClient(1)
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	verdict, err := engine.FilterRequest(r.Context(), catalog.FirewallRequest{Region: region, VPC: lb.VPCID, Zones: lb.SubnetZones,
		Client: client, Port: port, Host: host})
	if err != nil {
		return r, http.StatusInternalServerError, "The route tables or the firewall on the way to the load balancer could not be read."
	}
	if verdict.Verdict != "" {
		w.Header().Set(elbFirewallHeader, verdict.Verdict+" "+verdict.Server.String())
	}
	if verdict.Unlogged != "" {
		w.Header().Set(elbFirewallHeader+"-Log", "The alert was not logged: "+verdict.Unlogged)
	}
	return r, verdict.Status, verdict.Reason
}

func elbLocalClient(port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port)
}

// elbClient is the client of a request to a load balancer. Load balancers have
// only IPv4 addresses, so a client on this host uses its own.
func elbClient(r *http.Request) (netip.AddrPort, bool) {
	client, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.AddrPort{}, false
	}
	if client.Addr().Unmap().Is6() {
		return elbLocalClient(max(client.Port(), 1)), true
	}
	return netip.AddrPortFrom(client.Addr().Unmap(), client.Port()), true
}

func (s *ELBStore) balancerNamed(ctx context.Context, region, name string) (ELBLoadBalancer, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ELBLoadBalancer{}, err
	}
	defer tx.Rollback()
	return elbReadLoadBalancer(ctx, tx, "region=? AND name=?", region, name)
}

// LocalFirewallLog writes the alerts of AWS Network Firewall to the native
// CloudWatch Logs store. It is nil when CloudWatch Logs is delegated to another
// backend, because the log groups are not here then.
func LocalFirewallLog(routes *ServiceRoutes, logs *CloudWatchLogsStore) func(context.Context, *sql.Tx, string, string, string, []string) error {
	if routes != nil && routes.external["logs"] {
		return nil
	}
	return logs.putFirewallLog
}

func (s *CloudWatchLogsStore) putFirewallLog(ctx context.Context, tx *sql.Tx, region, group, stream string, messages []string) error {
	if messages == nil {
		var exists bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?)", region, group).Scan(&exists)
		if err == nil && !exists {
			err = logsMissing()
		}
		return deliveryRefusal(err)
	}
	var failure logsFailure
	if err := s.createCatalogEntry(ctx, tx, region, group, &stream); err != nil && !(errors.As(err, &failure) && failure.code == "ResourceAlreadyExistsException") {
		return deliveryRefusal(err)
	}
	now := s.now().UnixMilli()
	events := make([]LogsInputEvent, len(messages))
	for i, message := range messages {
		events[i] = LogsInputEvent{Timestamp: now, Message: message}
	}
	plan, err := planLogsIngest(events, now, 0)
	if err == nil {
		err = s.ingestTx(ctx, tx, region, group, stream, plan, now)
	}
	return deliveryRefusal(err)
}
