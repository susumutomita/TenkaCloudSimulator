package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// This file reads the stored FirewallPolicy and RuleGroup bodies into the rules
// that network_firewall_evaluate.go applies. Every kind of stateful rule group
// becomes Suricata compatible rules, as the Developer Guide describes, and one
// parser accepts the bounded grammar docs/aws-network-firewall.md lists. A rule
// outside it is an error, so it can never count as a rule that did not match.

const (
	nfwPass    = "aws:pass"
	nfwDrop    = "aws:drop"
	nfwForward = "aws:forward_to_sfe"
)

// nfwStatefulDefaults are the valid stateful default actions of the
// FirewallPolicy API reference.
var nfwStatefulDefaults = []string{"aws:drop_strict", "aws:drop_established", "aws:alert_strict", "aws:alert_established",
	"aws:drop_established_app_layer", "aws:alert_established_app_layer", "aws:drop_established_app_layer_to_server", "aws:alert_established_app_layer_to_server"}

var nfwTCPFlags = []string{"FIN", "SYN", "RST", "PSH", "ACK", "URG", "ECE", "CWR"}

type nfwDefinition struct{ Definition []string }

type nfwCustomAction struct{ ActionName string }

type nfwReference struct {
	ResourceArn string
	Priority    int
	Override    *struct{ Action string }
}

type nfwPolicy struct {
	StatelessDefaultActions, StatelessFragmentDefaultActions  []string
	StatelessCustomActions                                    []nfwCustomAction
	StatelessRuleGroupReferences, StatefulRuleGroupReferences []nfwReference
	StatefulDefaultActions                                    []string
	StatefulEngineOptions                                     struct{ RuleOrder string }
	PolicyVariables                                           struct{ RuleVariables map[string]nfwDefinition }
	TLSInspectionConfigurationArn                             string
}

type nfwAddress struct{ AddressDefinition string }

type nfwPortRange struct{ FromPort, ToPort int }

type nfwTCPFlagField struct{ Flags, Masks []string }

type nfwMatchAttributes struct {
	Sources, Destinations         []nfwAddress
	SourcePorts, DestinationPorts []nfwPortRange
	Protocols                     []int
	TCPFlags                      []nfwTCPFlagField
}

type nfwStatelessRule struct {
	Priority       int
	RuleDefinition struct {
		Actions         []string
		MatchAttributes nfwMatchAttributes
	}
}

type nfwDomainList struct {
	Targets, TargetTypes []string
	GeneratedRulesType   string
}

type nfwStatefulRule struct {
	Action string
	Header struct {
		Protocol, Source, SourcePort, Direction, Destination, DestinationPort string
	}
	RuleOptions []struct {
		Keyword  string
		Settings []string
	}
}

type nfwRuleGroup struct {
	RuleVariables       struct{ IPSets, PortSets map[string]nfwDefinition }
	StatefulRuleOptions struct{ RuleOrder string }
	RulesSource         struct {
		RulesString                    string
		RulesSourceList                *nfwDomainList
		StatefulRules                  []nfwStatefulRule
		StatelessRulesAndCustomActions *struct {
			StatelessRules []nfwStatelessRule
			CustomActions  []nfwCustomAction
		}
	}
}

// nfwDecode reads a FirewallPolicy or RuleGroup body of a request or a stored
// row.
func nfwDecode[T any](body any) (T, error) {
	var out T
	text, err := json.Marshal(body)
	if err == nil {
		err = json.Unmarshal(text, &out)
	}
	return out, err
}

// nfwCheck applies the documented rules of a body before it is written.
func nfwCheck[T interface{ check() error }](body any) error {
	decoded, err := nfwDecode[T](body)
	if err != nil {
		return err
	}
	return decoded.check()
}

// nfwStandardAction returns the one standard action that a list of stateless
// actions must name. The other entries are custom actions, which publish a
// metric and decide nothing.
func nfwStandardAction(where string, actions []string, custom []nfwCustomAction) (string, error) {
	standard := ""
	for _, action := range actions {
		if action != nfwPass && action != nfwDrop && action != nfwForward {
			if !slices.Contains(custom, nfwCustomAction{action}) {
				return "", nfInvalid(where + " names the custom action " + action + ", which is not defined.")
			}
			continue
		}
		if standard != "" {
			return "", nfInvalid(where + " must name exactly one of aws:pass, aws:drop and aws:forward_to_sfe.")
		}
		standard = action
	}
	if standard == "" {
		return "", nfInvalid(where + " must name exactly one of aws:pass, aws:drop and aws:forward_to_sfe.")
	}
	return standard, nil
}

func (p nfwPolicy) strict() bool { return p.StatefulEngineOptions.RuleOrder == "STRICT_ORDER" }

// check applies the documented rules of a firewall policy that decide its
// evaluation order. Writes refuse what it refuses, and an evaluation repeats it
// for a policy stored by an earlier release.
func (p nfwPolicy) check() error {
	if _, err := nfwStandardAction("StatelessDefaultActions", p.StatelessDefaultActions, p.StatelessCustomActions); err != nil {
		return err
	}
	if _, err := nfwStandardAction("StatelessFragmentDefaultActions", p.StatelessFragmentDefaultActions, p.StatelessCustomActions); err != nil {
		return err
	}
	ordered := func(member string, references []nfwReference) error {
		seen := map[int]bool{0: true}
		for _, reference := range references {
			if seen[reference.Priority] {
				return nfInvalid(member + " needs a different Priority for each rule group.")
			}
			seen[reference.Priority] = true
		}
		return nil
	}
	if err := ordered("StatelessRuleGroupReferences", p.StatelessRuleGroupReferences); err != nil {
		return err
	}
	if !p.strict() {
		if len(p.StatefulDefaultActions) > 0 {
			return nfInvalid("StatefulDefaultActions is only valid with the rule order STRICT_ORDER.")
		}
		return nil
	}
	if err := ordered("StatefulRuleGroupReferences", p.StatefulRuleGroupReferences); err != nil {
		return err
	}
	drops, alerts, established, application := 0, 0, false, false
	for _, action := range p.StatefulDefaultActions {
		if !slices.Contains(nfwStatefulDefaults, action) {
			return nfInvalid(action + " is not a stateful default action.")
		}
		if strings.HasPrefix(action, "aws:drop") {
			drops++
		} else if action != "aws:alert_strict" {
			alerts++
		}
		established = established || strings.HasSuffix(action, "_established")
		application = application || strings.Contains(action, "_app_layer")
	}
	if drops > 1 || alerts > 1 || established && application {
		return nfInvalid("StatefulDefaultActions takes at most one drop action and one alert action beside aws:alert_strict, and does not combine established with application layer actions.")
	}
	return nil
}

// nfwDomain is the documented form of a domain list target: an explicit name,
// or a name with an initial dot that also matches its subdomains.
var nfwDomain = regexp.MustCompile(`^\.?[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// check applies the documented rules of stateless rules and domain lists, for
// writes and evaluations alike.
func (g nfwRuleGroup) check() error {
	if list := g.RulesSource.RulesSourceList; list != nil {
		for _, target := range list.Targets {
			if !nfwDomain.MatchString(target) {
				return nfInvalid(strconv.Quote(target) + " is not a domain name, with an initial dot to include its subdomains.")
			}
		}
	}
	source := g.RulesSource.StatelessRulesAndCustomActions
	if source == nil {
		return nil
	}
	seen := map[int]bool{}
	for _, rule := range source.StatelessRules {
		where := fmt.Sprintf("The stateless rule with priority %d", rule.Priority)
		if seen[rule.Priority] {
			return nfInvalid(where + " shares its priority with another rule of the group.")
		}
		seen[rule.Priority] = true
		if _, err := nfwStandardAction(where, rule.RuleDefinition.Actions, source.CustomActions); err != nil {
			return err
		}
		match := rule.RuleDefinition.MatchAttributes
		for _, address := range slices.Concat(match.Sources, match.Destinations) {
			if _, err := nfwPrefix(address.AddressDefinition); err != nil {
				return nfInvalid(where + " names " + address.AddressDefinition + ", which is not an IP address or CIDR block.")
			}
		}
		for _, ports := range slices.Concat(match.SourcePorts, match.DestinationPorts) {
			if ports.FromPort > ports.ToPort {
				return nfInvalid(where + " has a port range whose FromPort is above its ToPort.")
			}
		}
		for _, field := range match.TCPFlags {
			if len(field.Masks) > 0 && slices.ContainsFunc(field.Flags, func(flag string) bool { return !slices.Contains(field.Masks, flag) }) {
				return nfInvalid(where + " names TCP flags that are not in its Masks.")
			}
		}
	}
	return nil
}

func nfwPrefix(text string) (netip.Prefix, error) {
	if address, err := netip.ParseAddr(text); err == nil {
		return address.Prefix(address.BitLen())
	}
	prefix, err := netip.ParsePrefix(text)
	return prefix.Masked(), err
}

// nfwText is one Suricata compatible rule before it is compiled.
type nfwText struct {
	label                                                         string
	action, protocol, source, sourcePort, direction, target, port string
	options                                                       []string
}

// nfwLine is a rule of a RulesString: action, protocol, source, port,
// direction, destination, port and options in parentheses.
var nfwLine = regexp.MustCompile(`^([a-z]+)\s+([a-z0-9]+)\s+(!?\[[^()]*\]|[^\s()]+)\s+(!?\[[^()]*\]|[^\s()]+)\s+(->|<>)\s+(!?\[[^()]*\]|[^\s()]+)\s+(!?\[[^()]*\]|[^\s()]+)\s*\((.*)\)$`)

func nfwParseLine(line string) (nfwText, error) {
	match := nfwLine.FindStringSubmatch(line)
	if match == nil {
		return nfwText{}, errors.New("it does not have the form action protocol source port direction destination port (options)")
	}
	text := nfwText{action: match[1], protocol: match[2], source: match[3], sourcePort: match[4], direction: match[5], target: match[6], port: match[7]}
	start, escaped := 0, false
	for i, r := range match[8] {
		if r == ';' && !escaped {
			text.options = append(text.options, match[8][start:i])
			start = i + 1
		}
		escaped = r == '\\' && !escaped
	}
	if strings.TrimSpace(match[8][start:]) != "" {
		return nfwText{}, errors.New("its last option does not end with a semicolon")
	}
	return text, nil
}

// nfwDomainRules are the rules the Developer Guide lists for a domain list
// ("Stateful rules examples: domain list rules"). The final drop rule of an
// allow list exists in action order only.
var nfwDomainRules = map[string]struct{ protocol, buffer, modifier string }{
	"TLS_SNI":   {"tls", "ssl_state:client_hello; tls.sni;", " nocase;"},
	"HTTP_HOST": {"http", "http.host;", ""},
}

var nfwDomainActions = map[string]string{"ALLOWLIST": "pass", "DENYLIST": "drop", "REJECTLIST": "reject", "ALERTLIST": "alert"}

func (l nfwDomainList) lines(strict bool) ([]nfwText, error) {
	var out []nfwText
	priority := " priority:1;"
	if strict {
		priority = ""
	}
	add := func(label, action, protocol, options string) error {
		text, err := nfwParseLine(action + " " + protocol + " $HOME_NET any -> $EXTERNAL_NET any (" + options + priority + " flow:to_server, established; sid:1;)")
		text.label = l.GeneratedRulesType + " " + label
		out = append(out, text)
		return err
	}
	action := nfwDomainActions[l.GeneratedRulesType]
	for _, kind := range l.TargetTypes {
		rule, known := nfwDomainRules[kind]
		if !known || action == "" {
			return nil, fmt.Errorf("the simulator does not judge a domain list of the type %s for %s", l.GeneratedRulesType, kind)
		}
		for _, target := range l.Targets {
			options := rule.buffer + ` content:"` + target + `"; startswith; endswith;` + rule.modifier
			if strings.HasPrefix(target, ".") {
				options = rule.buffer + ` dotprefix; content:"` + target + `"; endswith;` + rule.modifier
			}
			if err := add(kind+" "+target, action, rule.protocol, options); err != nil {
				return nil, err
			}
		}
		if action == "pass" && !strict {
			if err := add(kind+" matches no target", "drop", rule.protocol, ""); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// lines returns the rules of a stateful rule group in the order they are
// defined.
func (g nfwRuleGroup) lines(strict bool) ([]nfwText, error) {
	source := g.RulesSource
	if source.StatelessRulesAndCustomActions != nil || source.RulesSourceList != nil && (source.RulesString != "" || source.StatefulRules != nil) || source.RulesString != "" && source.StatefulRules != nil {
		return nil, errors.New("it does not hold exactly one kind of stateful rules")
	}
	if source.RulesSourceList != nil {
		return source.RulesSourceList.lines(strict)
	}
	var out []nfwText
	for _, rule := range source.StatefulRules {
		h := rule.Header
		text := nfwText{action: strings.ToLower(rule.Action), protocol: strings.ToLower(h.Protocol), source: h.Source, sourcePort: h.SourcePort,
			direction: map[string]string{"FORWARD": "->", "ANY": "<>"}[h.Direction], target: h.Destination, port: h.DestinationPort}
		for _, option := range rule.RuleOptions {
			if len(option.Settings) > 0 {
				option.Keyword += ":" + strings.Join(option.Settings, ",")
			}
			text.options = append(text.options, option.Keyword)
		}
		out = append(out, text)
	}
	for number, line := range strings.Split(source.RulesString, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		text, err := nfwParseLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", number+1, err)
		}
		out = append(out, text)
	}
	return out, nil
}

// nfwContent is one content match on the HTTP host or the TLS SNI.
type nfwContent struct {
	text                             string
	negated, starts, ends, foldsCase bool
}

func (c nfwContent) matches(value string) bool {
	text := c.text
	if c.foldsCase {
		text, value = strings.ToLower(text), strings.ToLower(value)
	}
	found := strings.Contains(value, text)
	switch {
	case c.starts && c.ends:
		found = value == text
	case c.starts:
		found = strings.HasPrefix(value, text)
	case c.ends:
		found = strings.HasSuffix(value, text)
	}
	return found != c.negated
}

// nfwRule is one compiled stateful rule.
type nfwRule struct {
	group, label, action string
	protocol             string // ip, tcp, udp or icmp
	application          string // HTTP or TLS when the rule needs that protocol
	priority             int
	alert                bool
	established, server  *bool
	both                 bool // <> also matches the reverse header
	portless             bool // both ports are any
	source, target       func(netip.Addr) bool
	sourcePort, port     func(uint16) bool
	buffer               string
	dotprefix            bool
	contents             []nfwContent
}

var nfwQuoted = regexp.MustCompile(`^(!?)\s*"([^"\\|;:]+)"$`)

// compile accepts the bounded grammar and refuses everything else by name.
func (t nfwText) compile(strict bool, group nfwRuleGroup, addresses map[string]nfwDefinition) (nfwRule, error) {
	// 3 is Suricata's priority of a rule without the keyword (DETECT_DEFAULT_PRIO).
	r := nfwRule{action: t.action, protocol: t.protocol, priority: 3, alert: t.action == "alert", both: t.direction == "<>"}
	r.portless = strings.EqualFold(t.sourcePort, "any") && strings.EqualFold(t.port, "any")
	fail := func(format string, args ...any) (nfwRule, error) { return nfwRule{}, fmt.Errorf(format, args...) }
	need := func(application string) bool {
		fits := r.application == "" && r.protocol == "tcp" || r.application == application
		r.application = application
		return fits
	}
	switch t.protocol {
	case "http", "tls":
		r.protocol, r.application = "tcp", strings.ToUpper(t.protocol)
	case "ip", "tcp", "udp", "icmp":
	default:
		return fail("the protocol %s", t.protocol)
	}
	if !slices.Contains([]string{"pass", "drop", "reject", "alert"}, t.action) || t.direction == "" {
		return fail("the action %s or its direction", t.action)
	}
	if t.action == "reject" && r.protocol != "tcp" {
		return fail("the action reject for %s, which AWS offers for TCP only", t.protocol)
	}
	var err error
	if r.source, err = nfwSet(t.source, addresses, 0, nfwAddressLeaf); err != nil {
		return nfwRule{}, err
	}
	if r.target, err = nfwSet(t.target, addresses, 0, nfwAddressLeaf); err != nil {
		return nfwRule{}, err
	}
	if r.sourcePort, err = nfwSet(t.sourcePort, group.RuleVariables.PortSets, 0, nfwPortLeaf); err != nil {
		return nfwRule{}, err
	}
	if r.port, err = nfwSet(t.port, group.RuleVariables.PortSets, 0, nfwPortLeaf); err != nil {
		return nfwRule{}, err
	}
	sid, message := "", ""
	for _, option := range t.options {
		keyword, value, valued := strings.Cut(option, ":")
		keyword, value = strings.TrimSpace(keyword), strings.TrimSpace(value)
		if valued {
			keyword += ":"
		}
		last := len(r.contents) - 1
		switch keyword {
		case "msg:":
			message = ": " + strings.Trim(value, `"`)
		case "rev:", "reference:", "metadata:":
		case "sid:":
			if _, err := strconv.ParseUint(value, 10, 32); err != nil {
				return fail("the sid %s", value)
			}
			sid = value
		case "priority:":
			if r.priority, err = strconv.Atoi(value); err != nil || r.priority < 1 || r.priority > 65535 || strict {
				return fail("the priority %s, which takes 1 to 65535 and no STRICT_ORDER", value)
			}
		case "flow:":
			for _, state := range strings.Split(value, ",") {
				state = strings.TrimSpace(state)
				condition, wanted := &r.server, state == "to_server" || state == "from_client"
				switch state {
				case "to_server", "from_client", "to_client", "from_server":
				case "established", "not_established":
					condition, wanted = &r.established, state == "established"
				case "stateless": // a packet of a flow in any state
					continue
				default:
					return fail("the flow option %s", state)
				}
				if *condition != nil && **condition != wanted {
					return fail("the contradicting flow options %s", value)
				}
				*condition = &wanted
			}
		case "ssl_state:":
			if value != "client_hello" || !need("TLS") {
				return fail("ssl_state:%s in a %s rule", value, t.protocol)
			}
		case "http.host", "tls.sni":
			if r.buffer != "" || !need(map[string]string{"http.host": "HTTP", "tls.sni": "TLS"}[keyword]) {
				return fail("%s in a %s rule or beside another buffer", keyword, t.protocol)
			}
			r.buffer = keyword
		case "dotprefix":
			if r.buffer == "" || last >= 0 {
				return fail("dotprefix anywhere but between the buffer and its content")
			}
			r.dotprefix = true
		case "content:":
			quoted := nfwQuoted.FindStringSubmatch(value)
			if r.buffer == "" || quoted == nil {
				return fail("content:%s outside http.host and tls.sni, or with hexadecimal or escaped characters", value)
			}
			if r.buffer == "http.host" && strings.ToLower(quoted[2]) != quoted[2] {
				return fail("an uppercase content for http.host, which Suricata compares in lowercase")
			}
			r.contents = append(r.contents, nfwContent{text: quoted[2], negated: quoted[1] != ""})
		case "startswith", "endswith", "nocase":
			if last < 0 {
				return fail("%s before a content", keyword)
			}
			r.contents[last].starts = r.contents[last].starts || keyword == "startswith"
			r.contents[last].ends = r.contents[last].ends || keyword == "endswith"
			r.contents[last].foldsCase = r.contents[last].foldsCase || keyword == "nocase"
		case "alert", "noalert":
			r.alert = keyword == "alert"
		default:
			return fail("the keyword %s", strings.TrimSuffix(keyword, ":"))
		}
	}
	if sid == "" || r.buffer != "" && len(r.contents) == 0 {
		return fail("a rule without a sid, or %s without a content", r.buffer)
	}
	if r.label = t.label; r.label == "" {
		r.label = "sid " + sid + message
	}
	return r, nil
}

// nfwEverything finds an element that covers every address or port. Suricata
// refuses to negate it, because nothing would be left to match.
var nfwEverything = regexp.MustCompile(`(?i)(^|[\[\s,])any($|[\],\s])|/0($|[\],\s])`)

// nfwSet compiles an address or port specification: any, one element, a $NAME
// variable or a list in brackets, each negated by an exclamation mark. A list
// matches what one of its elements matches and none of its negated ones.
func nfwSet[T any](text string, variables map[string]nfwDefinition, depth int, leaf func(string) (func(T) bool, error)) (func(T) bool, error) {
	text = strings.TrimSpace(text)
	if depth > 8 {
		return nil, errors.New("an address or port list nested deeper than 8 levels")
	}
	if strings.EqualFold(text, "any") {
		return func(T) bool { return true }, nil
	}
	body, negated := strings.CutPrefix(text, "!")
	body = strings.TrimSpace(body)
	if name, variable := strings.CutPrefix(body, "$"); variable {
		definition, defined := variables[name]
		if !defined {
			return nil, fmt.Errorf("the variable $%s, which has no value here", name)
		}
		// A definition holds addresses or ports, not other variables.
		body, variables = "["+strings.Join(definition.Definition, ",")+"]", nil
	}
	if negated && nfwEverything.MatchString(body) {
		return nil, fmt.Errorf("%s, which negates everything", text)
	}
	inner, list := strings.CutPrefix(body, "[")
	if !list {
		match, err := leaf(body)
		if err != nil {
			return nil, err
		}
		return func(v T) bool { return match(v) != negated }, nil
	}
	inner, closed := strings.CutSuffix(inner, "]")
	if !closed {
		return nil, fmt.Errorf("the list %s", text)
	}
	var some, every []func(T) bool
	level, start := 0, 0
	for i := 0; i <= len(inner); i++ {
		if i < len(inner) && (inner[i] != ',' || level != 0) {
			switch inner[i] {
			case '[':
				level++
			case ']':
				level--
			}
			continue
		}
		element := strings.TrimSpace(inner[start:i])
		start = i + 1
		match, err := nfwSet(element, variables, depth+1, leaf)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(element, "!") {
			every = append(every, match)
		} else {
			some = append(some, match)
		}
	}
	return func(v T) bool {
		holds := func(match func(T) bool) bool { return match(v) }
		fails := func(match func(T) bool) bool { return !match(v) }
		return ((len(some) == 0 || slices.ContainsFunc(some, holds)) && !slices.ContainsFunc(every, fails)) != negated
	}, nil
}

func nfwAddressLeaf(text string) (func(netip.Addr) bool, error) {
	prefix, err := nfwPrefix(text)
	if err != nil {
		return nil, fmt.Errorf("the address %s", text)
	}
	return prefix.Contains, nil
}

// nfwPortLeaf reads a port or a range with a colon, open at either end.
func nfwPortLeaf(text string) (func(uint16) bool, error) {
	from, to, ranged := strings.Cut(text, ":")
	if !ranged {
		to = from
	} else if from == "" {
		from = "0"
	} else if to == "" {
		to = "65535"
	}
	low, err := strconv.ParseUint(from, 10, 16)
	high, other := strconv.ParseUint(to, 10, 16)
	if err != nil || other != nil || low > high {
		return nil, fmt.Errorf("the port %s", text)
	}
	return func(port uint16) bool { return uint64(port) >= low && uint64(port) <= high }, nil
}

// nfwUnsupported refuses an evaluation that would need something the simulator
// does not judge.
func nfwUnsupported(format string, args ...any) error {
	return &fault{kind: "missing", code: "UnsupportedOperationException", message: "Not evaluated: " + fmt.Sprintf(format, args...)}
}

// nfwStatefulRules compiles the stateful rules of a policy in the order the
// engine evaluates them. In strict order that is the priority of the rule
// groups and the order of definition inside each. In action order it is pass,
// drop, reject and alert, and the priority keyword inside each action.
func nfwStatefulRules(policy nfwPolicy, groups map[string]nfwRuleGroup, vpcCIDR string) ([]nfwRule, error) {
	home := policy.PolicyVariables.RuleVariables["HOME_NET"].Definition
	if len(home) == 0 && vpcCIDR != "" {
		home = []string{vpcCIDR}
	}
	references := slices.Clone(policy.StatefulRuleGroupReferences)
	if policy.strict() {
		slices.SortFunc(references, func(a, b nfwReference) int { return a.Priority - b.Priority })
	}
	var rules []nfwRule
	for _, reference := range references {
		group := groups[reference.ResourceArn]
		if err := group.check(); err != nil {
			return nil, err
		}
		if reference.Override != nil {
			return nil, nfwUnsupported("the policy overrides %s, which AWS allows for managed rule groups only.", reference.ResourceArn)
		}
		if policy.strict() != (group.StatefulRuleOptions.RuleOrder == "STRICT_ORDER") {
			return nil, nfwUnsupported("the rule order of %s does not match the rule order of the firewall policy.", reference.ResourceArn)
		}
		// A rule group that sets a variable replaces the inherited value. The
		// inherited EXTERNAL_NET is the negation of the policy's HOME_NET.
		addresses := map[string]nfwDefinition{}
		if len(home) > 0 {
			addresses["HOME_NET"] = nfwDefinition{home}
			addresses["EXTERNAL_NET"] = nfwDefinition{[]string{"![" + strings.Join(home, ",") + "]"}}
		}
		for name, set := range group.RuleVariables.IPSets {
			addresses[name] = set
		}
		texts, err := group.lines(policy.strict())
		if err != nil {
			return nil, nfwUnsupported("%s: %v.", reference.ResourceArn, err)
		}
		for i, text := range texts {
			rule, err := text.compile(policy.strict(), group, addresses)
			if err != nil {
				return nil, nfwUnsupported("rule %d of %s uses %v.", i+1, reference.ResourceArn, err)
			}
			rule.group = reference.ResourceArn
			rule.label = fmt.Sprintf("rule %d, %s", i+1, rule.label)
			rules = append(rules, rule)
		}
	}
	if !policy.strict() {
		order := []string{"pass", "drop", "reject", "alert"}
		slices.SortStableFunc(rules, func(a, b nfwRule) int {
			if a.action != b.action {
				return slices.Index(order, a.action) - slices.Index(order, b.action)
			}
			return a.priority - b.priority
		})
	}
	return rules, nil
}
