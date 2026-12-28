package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// The local traffic that a firewall filters is a request from the internet to an
// internet-facing load balancer. The stored route tables decide whether it goes
// through a firewall: the one that the internet gateway of the VPC uses for the
// way in, and the one of the load balancer's subnet for the way back. AWS
// describes this layout and requires both ways to use the same endpoint.
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/arch-single-zone-igw.html
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/asymmetric-routing.html

// FirewallRequest is such a request. Zones maps the subnets of the load balancer
// to their Availability Zones.
type FirewallRequest struct {
	Region, VPC string
	Zones       map[string]string
	Client      netip.AddrPort
	Port        uint16
	Host        string
}

// FirewallVerdict says whether the request arrives. Verdict is empty when no
// route of the VPC names a firewall endpoint, and NONE when the ones on the way
// name none. Status is 0 for a request that arrives. Unlogged is why an alert
// was not written although logging is configured.
type FirewallVerdict struct {
	Verdict, Reason, Unlogged string
	Server                    netip.AddrPort
	Status                    int
}

// nfPath is the way to one address of the load balancer and back.
// ELBNodeHost is the address of a load balancer in each of its subnets, counted from
// the first. AWS reserves the first four, and an instance of a stack has the next one.
const ELBNodeHost = 5

type nfPath struct {
	verdict FirewallVerdict
	gates   []nfGate
}

type nfGate struct {
	endpoint   nfEndpoint
	evaluation nfwEvaluation
}

// FilterRequest decides about a request before it is delivered. A load balancer
// has an address in each of its subnets, and a client that gets no answer from
// one tries the next, so the request arrives when one of the ways lets it pass.
// The simulator tries them in the order of the zones and answers at once where a
// real client would wait for its timeout.
func (e *Engine) FilterRequest(ctx context.Context, in FirewallRequest) (FirewallVerdict, error) {
	q := &request{e: e, region: in.Region, ctx: ctx}
	var paths []nfPath
	if err := q.readTogether(func(tx *sql.Tx) (err error) {
		var routed bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_ec2_gateway_routes WHERE region=? AND vpc=? AND gateway GLOB 'vpce-*')", in.Region, in.VPC).Scan(&routed); err == nil && routed {
			paths, err = q.nfPaths(tx, in)
		}
		return err
	}); err != nil {
		return FirewallVerdict{}, err
	}
	var first FirewallVerdict
	for i, path := range paths {
		verdict, err := q.nfPass(path, in)
		if err != nil || verdict.Status == 0 {
			return verdict, err
		}
		if i == 0 {
			first = verdict
		}
	}
	return first, nil
}

// nfPaths reads the way to each address of the load balancer, with a copy of
// what the firewalls on it evaluate.
func (q *request) nfPaths(tx *sql.Tx, in FirewallRequest) ([]nfPath, error) {
	network, _, err := cwanReadEC2(tx, q.region, in.VPC)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(network.Blocks, func(block netip.Prefix) bool { return block.Contains(in.Client.Addr()) }) {
		return []nfPath{{verdict: FirewallVerdict{Status: http.StatusBadRequest, Verdict: "UNDECIDED", Reason: "The source address is inside the VPC, and a request from the internet has an address outside it."}}}, nil
	}
	tables, err := q.e.cfg.EC2RouteTables(q.ctx, tx, q.region, in.VPC)
	if err != nil {
		return nil, err
	}
	read := map[string][]EC2RouteTable{in.VPC: tables}
	gateway := ""
	for _, table := range tables {
		gateway = cmp.Or(gateway, strings.Join(table.Gateways, "")) // a VPC has one internet gateway
	}
	evaluations := map[string]nfwEvaluation{}
	var paths []nfPath
	for _, subnet := range slices.SortedFunc(maps.Keys(in.Zones), func(a, b string) int { return cmp.Or(cmp.Compare(in.Zones[a], in.Zones[b]), cmp.Compare(a, b)) }) {
		stored, _, err := cwanReadEC2(tx, q.region, subnet)
		if err != nil {
			return nil, err
		}
		block, err := netip.ParsePrefix(stored.CIDR)
		if err != nil {
			return nil, err
		}
		address := block.Masked().Addr()
		for range ELBNodeHost {
			address = address.Next()
		}
		path := nfPath{verdict: FirewallVerdict{Verdict: "NONE", Server: netip.AddrPortFrom(address, in.Port)}}
		inbound, outbound := &ec2RouteAnswer{Result: "REACHED", tables: read}, &ec2RouteAnswer{tables: read}
		if gateway != "" {
			if err := q.walkEC2Route(tx, inbound, in.VPC, gateway, in.Zones[subnet], address); err != nil {
				return nil, err
			}
		}
		if err := q.walkEC2Route(tx, outbound, in.VPC, subnet, in.Zones[subnet], in.Client.Addr()); err != nil {
			return nil, err
		}
		back := slices.Clone(outbound.firewalls)
		slices.Reverse(back)
		refuse := func(status int, verdict, reason string) {
			path.verdict.Status, path.verdict.Verdict, path.verdict.Reason = status, verdict, reason
		}
		switch {
		case !slices.ContainsFunc(slices.Concat(inbound.Steps, outbound.Steps), func(s ec2RouteStep) bool { return strings.HasPrefix(s.Target, "vpce-") }):
		case inbound.Result != "REACHED" || outbound.Result != "LEAVES":
			refuse(http.StatusGatewayTimeout, "UNREACHABLE", "The route tables on the way through the firewall do not carry the connection to the load balancer and back to the internet, so a real client would wait until it times out. GET "+ec2RoutePath+" says where the way ends.")
		case len(outbound.consulted) > 0 || !slices.EqualFunc(inbound.firewalls, back, func(a, b nfEndpoint) bool { return a.ID == b.ID }):
			refuse(http.StatusNotImplemented, "ASYMMETRIC", "The request and its answer do not go through the same firewall endpoints, which AWS Network Firewall does not support. Route both ways through the same endpoint: the route table of the load balancer's subnet and the one associated with the internet gateway.")
		default:
			for _, endpoint := range inbound.firewalls {
				evaluation, loaded := evaluations[endpoint.Firewall.ARN]
				if !loaded {
					if _, evaluation, err = q.nfwLoad(tx, endpoint.Firewall); err != nil {
						return nil, err
					}
					evaluations[endpoint.Firewall.ARN] = evaluation
				}
				path.gates = append(path.gates, nfGate{endpoint, evaluation})
			}
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// nfPass evaluates the connection in each firewall on the way, outside any
// transaction, and writes the alerts. The first one that stops it decides.
func (q *request) nfPass(path nfPath, in FirewallRequest) (FirewallVerdict, error) {
	verdict := path.verdict
	if len(path.gates) == 0 {
		return verdict, nil
	}
	packets, err := nfwPackets(url.Values{"protocol": {"tcp"}, "source": {in.Client.String()}, "destination": {verdict.Server.String()}})
	if err != nil {
		return verdict, err
	}
	last := &packets[len(packets)-1]
	last.application, last.host = "HTTP", strings.ToLower(in.Host)
	connection := "the connection from " + in.Client.String() + " to " + verdict.Server.String()
	verdict.Verdict = "PASS"
	for _, gate := range path.gates {
		if err := q.ctx.Err(); err != nil {
			return verdict, err
		}
		answer, err := gate.evaluation.evaluate(packets)
		var refused *fault
		if errors.As(err, &refused) {
			verdict.Status, verdict.Verdict = http.StatusNotImplemented, "UNDECIDED"
			verdict.Reason = "The simulator cannot evaluate the firewall policy for " + connection + ". GET " + nfwEvaluatePath + " says why."
			return verdict, nil
		}
		if err != nil {
			return verdict, err
		}
		verdict.Unlogged = cmp.Or(verdict.Unlogged, q.nfLogAlerts(gate, packets, answer))
		if answer.Verdict == "PASS" {
			continue
		}
		verdict.Verdict = answer.Verdict
		switch answer.Verdict {
		case "DROP":
			verdict.Status = http.StatusGatewayTimeout
			verdict.Reason = "A firewall dropped " + connection + ". A real client would wait until it times out. GET " + nfwEvaluatePath + " names the rule."
			return verdict, nil
		case "REJECT":
			verdict.Status = http.StatusBadGateway
			verdict.Reason = "A firewall rejected " + connection + ". A real client would get a TCP reset. GET " + nfwEvaluatePath + " names the rule."
			return verdict, nil
		}
	}
	return verdict, nil
}
