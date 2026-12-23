package catalog

import (
	"database/sql"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// nfwEvaluatePath asks what a firewall's stored policy would decide about one
// connection. It is a control of this simulator: AWS has no such operation. The
// same evaluation decides about requests that the route tables send through a
// firewall, see network_firewall_traffic.go.
// GET /_network-firewall/evaluate?firewall={name or ARN}&protocol=tcp&source={address}:{port}&destination={address}:{port}&sni={name}
const nfwEvaluatePath = "/_network-firewall/evaluate"

const nfwNotice = "Computed by this simulator from the stored firewall policy: no packet was sent or moved, and no alert was logged. Whether the route tables send a connection through the firewall is not part of this answer."

// nfwMatch says which engine and rule decided about one packet.
type nfwMatch struct {
	Packet    string `json:"packet"`
	Engine    string `json:"engine"` // STATELESS or STATEFUL
	RuleGroup string `json:"ruleGroupArn,omitempty"`
	Rule      string `json:"rule"`
	Action    string `json:"action"`
	by        *nfwRule
}

// nfwAnswer is the decision about one connection.
type nfwAnswer struct {
	FirewallARN string `json:"firewallArn"`
	PolicyARN   string `json:"firewallPolicyArn"`
	// Verdict is PASS, ALERT, DROP or REJECT. ALERT passes the connection and
	// would log at least one alert.
	Verdict   string     `json:"verdict"`
	DecidedBy nfwMatch   `json:"decidedBy"`
	Packets   []nfwMatch `json:"packets"`
	// Alerts are the rules with an alert action that the packets matched.
	Alerts       []nfwMatch `json:"alerts"`
	TrafficMoved bool       `json:"trafficMoved"` // never set: nothing here moves traffic
	Notice       string     `json:"notice"`
}

// nfwPacket is one packet of the judged connection.
type nfwPacket struct {
	name                string
	protocol            string // tcp, udp or icmp
	number              int    // the IANA protocol number
	source, destination netip.AddrPort
	flags               []string
	toServer            bool
	established         bool
	later               bool   // not the first packet in its direction
	application, host   string // HTTP or TLS and the name the client sent
}

var (
	nfwProtocols = map[string]int{"tcp": 6, "udp": 17, "icmp": 1}
	nfwHostName  = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9._-]{0,251}[A-Za-z0-9_])?$`)
)

// nfwPackets reads the connection of a question as the three packets that
// decide whether it can carry a request: the client's first packet, the
// server's first answer and the client's next packet. The last one carries the
// HTTP request or the TLS client hello, and only on an established connection.
func nfwPackets(query url.Values) ([]nfwPacket, error) {
	protocol := strings.ToLower(query.Get("protocol"))
	number, known := nfwProtocols[protocol]
	if !known {
		return nil, nfInvalid("protocol must be tcp, udp or icmp.")
	}
	ends := [2]netip.AddrPort{}
	for i, name := range []string{"source", "destination"} {
		end, err := netip.ParseAddrPort(query.Get(name))
		if protocol == "icmp" {
			var address netip.Addr
			address, err = netip.ParseAddr(query.Get(name))
			end = netip.AddrPortFrom(address, 0)
		}
		if err != nil || end.Addr().Zone() != "" || end.Addr().Is4In6() || (end.Port() == 0) != (protocol == "icmp") {
			return nil, nfInvalid(name + " must be an IP address and port such as 10.0.0.5:50000 or [2001:db8::1]:443, and for icmp an address without a port.")
		}
		ends[i] = end
	}
	if ends[0].Addr().Is4() != ends[1].Addr().Is4() {
		return nil, nfInvalid("source and destination must be addresses of the same IP version.")
	}
	if protocol == "icmp" && ends[0].Addr().Is6() {
		number = 58 // ICMPv6
	}
	application, host := "", ""
	for parameter, kind := range map[string]string{"host": "HTTP", "sni": "TLS"} {
		if !query.Has(parameter) {
			continue
		}
		if application != "" || protocol != "tcp" || !nfwHostName.MatchString(query.Get(parameter)) {
			return nil, nfInvalid("A tcp connection takes either host, the name in the Host header of an HTTP request, or sni, the server name of a TLS client hello, as a name without a port.")
		}
		application, host = kind, query.Get(parameter)
	}
	if application == "HTTP" {
		host = strings.ToLower(host) // as Suricata normalizes http.host
	}
	packet := func(name string, from, to int, established bool, flags ...string) nfwPacket {
		return nfwPacket{name: name, protocol: protocol, number: number, source: ends[from], destination: ends[to], toServer: from == 0, established: established, flags: flags}
	}
	if protocol != "tcp" {
		// Such a flow counts as established after traffic from both sides.
		next := packet("client to server, next packet", 0, 1, true)
		next.later = true
		return []nfwPacket{packet("client to server, first packet", 0, 1, false), packet("server to client, answer", 1, 0, true), next}, nil
	}
	data := packet("client to server, data on the established connection", 0, 1, true, "PSH", "ACK")
	data.later, data.application, data.host = true, application, host
	return []nfwPacket{packet("client to server, SYN", 0, 1, false, "SYN"), packet("server to client, SYN ACK", 1, 0, false, "SYN", "ACK"), data}, nil
}

// matches applies the match attributes of a stateless rule. A setting that is
// absent matches everything. Ports are used for TCP and UDP only, and TCP flags
// for TCP only.
func (m nfwMatchAttributes) matches(p nfwPacket) bool {
	address := func(list []nfwAddress, address netip.Addr) bool {
		return len(list) == 0 || slices.ContainsFunc(list, func(a nfwAddress) bool {
			prefix, err := nfwPrefix(a.AddressDefinition)
			return err == nil && prefix.Contains(address)
		})
	}
	port := func(list []nfwPortRange, port uint16) bool {
		return len(list) == 0 || p.protocol == "icmp" || slices.ContainsFunc(list, func(r nfwPortRange) bool { return r.FromPort <= int(port) && int(port) <= r.ToPort })
	}
	flags := len(m.TCPFlags) == 0 || p.protocol != "tcp" || slices.ContainsFunc(m.TCPFlags, func(f nfwTCPFlagField) bool {
		masks := f.Masks
		if len(masks) == 0 {
			masks = nfwTCPFlags
		}
		return !slices.ContainsFunc(masks, func(flag string) bool { return slices.Contains(p.flags, flag) != slices.Contains(f.Flags, flag) })
	})
	return flags && (len(m.Protocols) == 0 || slices.Contains(m.Protocols, p.number)) &&
		address(m.Sources, p.source.Addr()) && address(m.Destinations, p.destination.Addr()) &&
		port(m.SourcePorts, p.source.Port()) && port(m.DestinationPorts, p.destination.Port())
}

// matches applies the header, the flow state and the name of a stateful rule.
func (r *nfwRule) matches(p nfwPacket) bool {
	header := r.toClient
	if p.toServer {
		header = r.toServer
	}
	if !header || r.ipOnly && p.later || r.protocol != "ip" && r.protocol != p.protocol || r.application != "" && r.application != p.application ||
		r.established != nil && *r.established != p.established || r.server != nil && *r.server != p.toServer ||
		p.protocol == "icmp" && !r.portless {
		return false
	}
	host := p.host
	if r.dotprefix {
		host = "." + host
	}
	return !slices.ContainsFunc(r.contents, func(c nfwContent) bool { return !c.matches(host) })
}

// nfwEvaluation holds one consistent copy of everything a decision reads.
type nfwEvaluation struct {
	policy  nfwPolicy
	groups  map[string]nfwRuleGroup
	vpcCIDR string
}

// stateless applies the stateless rules by the priority of the groups in the
// policy and of the rules in each group, and stops at the first match. The
// policy's default action decides about a packet that matches none.
func (e nfwEvaluation) stateless(p nfwPacket) (nfwMatch, string, error) {
	for _, reference := range nfwInOrder(e.policy.StatelessRuleGroupReferences, true) {
		group := e.groups[reference.ResourceArn]
		if err := group.check(); err != nil {
			return nfwMatch{}, "", err
		}
		source := group.RulesSource.StatelessRulesAndCustomActions
		if source == nil {
			return nfwMatch{}, "", nfwUnsupported("%s holds no stateless rules.", reference.ResourceArn)
		}
		rules := slices.Clone(source.StatelessRules)
		slices.SortFunc(rules, func(a, b nfwStatelessRule) int { return a.Priority - b.Priority })
		for _, rule := range rules {
			if rule.RuleDefinition.MatchAttributes.matches(p) {
				where := "priority " + strconv.Itoa(rule.Priority)
				action, err := nfwStandardAction(where, rule.RuleDefinition.Actions, source.CustomActions)
				return nfwMatch{p.name, "STATELESS", reference.ResourceArn, where, strings.Join(rule.RuleDefinition.Actions, ", "), nil}, action, err
			}
		}
	}
	action, err := nfwStandardAction("StatelessDefaultActions", e.policy.StatelessDefaultActions, e.policy.StatelessCustomActions)
	return nfwMatch{p.name, "STATELESS", "", "StatelessDefaultActions", strings.Join(e.policy.StatelessDefaultActions, ", "), nil}, action, err
}

// stateful applies the ordered stateful rules to a forwarded packet and also
// returns whether a pass rule lets the whole flow through. A pass rule ends the
// evaluation. A drop or reject rule decides unless a rule before it did, and
// later rules can still alert. An alert rule decides nothing. The stateful
// default actions of strict order are for packets no rule decided about, and
// without one the engine lets the packet pass.
func (e nfwEvaluation) stateful(rules []nfwRule, p nfwPacket, alert func(nfwMatch)) (nfwMatch, bool) {
	decided, flow := nfwMatch{}, false
	for i := range rules {
		rule := &rules[i]
		if !rule.matches(p) {
			continue
		}
		match := nfwMatch{p.name, "STATEFUL", rule.group, rule.label, strings.ToUpper(rule.action), rule}
		if rule.alert {
			alert(match)
		}
		if decided.Action == "" && rule.action != "alert" {
			decided, flow = match, rule.action == "pass" && !rule.packetOnly
		}
		if rule.action == "pass" {
			break
		}
	}
	if decided.Action != "" {
		return decided, flow
	}
	decided = nfwMatch{p.name, "STATEFUL", "", "no stateful rule decides", "PASS", nil}
	for _, action := range e.policy.StatefulDefaultActions {
		// The strict actions take every packet. The established ones take
		// client to server packets of established connections, and every
		// packet of the connectionless protocols.
		if !strings.HasSuffix(action, "_strict") && p.protocol == "tcp" && !(p.established && p.toServer) {
			continue
		}
		match := nfwMatch{p.name, "STATEFUL", "", "StatefulDefaultActions", action, nil}
		if strings.HasPrefix(action, "aws:alert") {
			alert(match)
		} else {
			decided = match
		}
	}
	return decided, false
}

// evaluate sends the packets through both engines and stops at the first one
// that does not arrive.
func (e nfwEvaluation) evaluate(packets []nfwPacket) (nfwAnswer, error) {
	answer := nfwAnswer{Verdict: "PASS", Packets: []nfwMatch{}, Alerts: []nfwMatch{}, Notice: nfwNotice}
	if err := e.policy.check(); err != nil {
		return answer, err
	}
	seen := map[nfwMatch]bool{} // a rule alerts once here, for its first packet
	alert := func(match nfwMatch) {
		rule := match
		if rule.Packet = ""; !seen[rule] {
			seen[rule] = true
			answer.Alerts = append(answer.Alerts, match)
		}
	}
	var rules []nfwRule
	var passed *nfwMatch // the pass rule that lets the whole flow through
	first := ""          // the stateless action of the first packet
	for _, p := range packets {
		match, action, err := e.stateless(p)
		if err != nil {
			return answer, err
		}
		if first == "" {
			first = action
		}
		if action == nfwDrop {
			answer.Verdict = "DROP"
		} else if action != first {
			return answer, nfwUnsupported("the stateless rules forward only some packets of this connection to the stateful engine, whose stream exception policy the simulator does not apply.")
		}
		if action == nfwForward {
			if rules == nil {
				if e.policy.TLSInspectionConfigurationArn != "" && packets[len(packets)-1].application == "TLS" {
					return answer, nfwUnsupported("the policy decrypts TLS with %s, and the simulator has no decrypted content.", e.policy.TLSInspectionConfigurationArn)
				}
				if rules, err = nfwStatefulRules(e.policy, e.groups, e.vpcCIDR, packets[0].source, packets[0].destination); err != nil {
					return answer, err
				}
			}
			if passed != nil {
				match = *passed
				match.Packet = p.name
			} else {
				var flow bool
				if match, flow = e.stateful(rules, p, alert); flow {
					passed = &match
				}
			}
			switch {
			case match.Action == "REJECT":
				answer.Verdict = "REJECT"
			case match.Action != "PASS":
				answer.Verdict = "DROP"
			}
		}
		answer.DecidedBy, answer.Packets = match, append(answer.Packets, match)
		if answer.Verdict != "PASS" {
			return answer, nil
		}
	}
	if len(answer.Alerts) > 0 {
		answer.Verdict = "ALERT"
	}
	return answer, nil
}

// nfwLoad copies the policy and the rule groups of a firewall, so that they are
// evaluated after the transaction.
func (q *request) nfwLoad(tx *sql.Tx, firewall row) (row, nfwEvaluation, error) {
	evaluation := nfwEvaluation{groups: map[string]nfwRuleGroup{}}
	policy, err := q.nfPolicy(tx, dataText(firewall.Document["FirewallPolicyArn"]), nfNotFound)
	if err != nil {
		return policy, evaluation, err
	}
	if evaluation.policy, err = nfwDecode[nfwPolicy](policy.Document["FirewallPolicy"]); err != nil {
		return policy, evaluation, err
	}
	for _, reference := range slices.Concat(evaluation.policy.StatelessRuleGroupReferences, evaluation.policy.StatefulRuleGroupReferences) {
		if _, read := evaluation.groups[reference.ResourceArn]; read {
			continue
		}
		group, err := findARN(tx, nfModel, reference.ResourceArn)
		if err != nil {
			return policy, evaluation, err
		}
		if evaluation.groups[group.ARN], err = nfwDecode[nfwRuleGroup](group.Document["RuleGroup"]); err != nil {
			return policy, evaluation, err
		}
	}
	vpc, found, err := cwanReadEC2(tx, firewall.Region, dataText(firewall.Document["VpcId"]))
	if found && vpc.Kind == "AWS::EC2::VPC" {
		evaluation.vpcCIDR = vpc.CIDR
	}
	return policy, evaluation, err
}

// nfwEvaluate answers nfwEvaluatePath. The answer discloses the firewall, its
// policy and the rules of its rule groups, so it needs the permission to
// describe each of them.
func (q *request) nfwEvaluate(query url.Values) (any, error) {
	packets, err := nfwPackets(query)
	if err != nil {
		return nil, err
	}
	member := "FirewallName"
	if strings.HasPrefix(query.Get("firewall"), "arn:") {
		member = "FirewallArn"
	}
	q.input = map[string]any{member: query.Get("firewall")}
	arn, err := q.nfTarget()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var policy row
	var evaluation nfwEvaluation
	if err = q.readTogether(func(tx *sql.Tx) error {
		firewall, err := q.nfFirewall(tx, arn)
		if err == nil {
			policy, evaluation, err = q.nfwLoad(tx, firewall)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("network-firewall:DescribeFirewallPolicy", policy.ARN); err != nil {
		return nil, err
	}
	for _, group := range slices.Sorted(maps.Keys(evaluation.groups)) {
		if err := q.authorizeAction("network-firewall:DescribeRuleGroup", group); err != nil {
			return nil, err
		}
	}
	answer, err := evaluation.evaluate(packets)
	answer.FirewallARN, answer.PolicyARN = arn, policy.ARN
	return answer, err
}
