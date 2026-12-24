package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Private Service Connect inside one team project. A service attachment
// publishes an internal forwarding rule of a producer network; a regional
// forwarding rule in another network that targets the attachment is an
// endpoint of it. Only the control plane exists: the connection of an
// endpoint is decided and stored, and no packet is forwarded.

// computeOnly refuses every top-level request field outside a reviewed list.
func computeOnly(reason string, fields ...string) func(map[string]any) error {
	reviewed := map[string]bool{}
	for _, field := range fields {
		reviewed[field] = true
	}
	return func(body map[string]any) error {
		others := []string{}
		for field := range body {
			if !reviewed[field] {
				others = append(others, field)
			}
		}
		sort.Strings(others)
		return computeRefuse(reason, others...)(body)
	}
}

var pscAffinities = map[string]bool{"": true, "NONE": true, "CLIENT_IP": true, "CLIENT_IP_PROTO": true, "CLIENT_IP_PORT_PROTO": true, "CLIENT_IP_NO_DESTINATION": true}

// pscBackendService accepts the regional backend service of an internal
// passthrough Network Load Balancer, the only regional kind simulated.
func pscBackendService(body map[string]any) error {
	if computeText(body, "loadBalancingScheme") != "INTERNAL" {
		return invalid("Field 'loadBalancingScheme' must be INTERNAL: only the regional backend service of an internal passthrough Network Load Balancer is simulated.")
	}
	if protocol := computeText(body, "protocol"); protocol != "" && protocol != "TCP" && protocol != "UDP" && protocol != "UNSPECIFIED" {
		return invalid("Field 'protocol' must be TCP, UDP or UNSPECIFIED for an internal passthrough Network Load Balancer.")
	}
	if affinity := computeText(body, "sessionAffinity"); !pscAffinities[affinity] {
		return invalid("Field 'sessionAffinity' does not allow %s for an internal passthrough Network Load Balancer.", affinity)
	}
	if len(computeList(body, "healthChecks")) > 1 {
		return invalid("Field 'healthChecks' may name at most one health check.")
	}
	return nil
}

// pscForeign refuses the fields of a request that belong to the other kind of
// regional forwarding rule: an endpoint has a target, a load balancer has not.
func pscForeign(rule, body map[string]any) error {
	if computeText(rule, "target") != "" {
		return computeRefuse("a Private Service Connect endpoint reaches every port of its service and has no load balancing scheme.",
			"loadBalancingScheme", "backendService", "IPProtocol", "ports", "allPorts", "allowGlobalAccess")(body)
	}
	return computeRefuse("only a Private Service Connect endpoint has it.", "allowPscGlobalAccess")(body)
}

// pscRule checks a new regional forwarding rule: an endpoint, or the front end
// of an internal passthrough Network Load Balancer.
func pscRule(body map[string]any) error {
	if addr, err := netip.ParseAddr(computeText(body, "IPAddress")); err != nil || !addr.Is4() {
		return invalid("Field 'IPAddress' must be an IPv4 address: the simulator allocates no address and has no reserved addresses.")
	}
	for _, field := range [][2]string{{"ipVersion", "IPV4"}, {"networkTier", "PREMIUM"}} {
		if value := computeText(body, field[0]); value != "" && value != field[1] {
			return invalid("Field '%s' must be %s: only internal IPv4 addresses are simulated.", field[0], field[1])
		}
	}
	if err := pscForeign(body, body); err != nil {
		return err
	}
	if computeText(body, "target") != "" {
		if computeText(body, "network") == "" && computeText(body, "subnetwork") == "" {
			return invalid("Field 'network' or 'subnetwork' is required: the simulator has no default network.")
		}
		return nil
	}
	if computeText(body, "loadBalancingScheme") != "INTERNAL" || computeText(body, "backendService") == "" || computeText(body, "subnetwork") == "" {
		return invalid("A regional forwarding rule needs a 'target' that names a service attachment, or loadBalancingScheme INTERNAL with 'backendService' and 'subnetwork': no other regional load balancer is simulated.")
	}
	protocol := computeText(body, "IPProtocol")
	if protocol != "" && protocol != "TCP" && protocol != "UDP" && protocol != "L3_DEFAULT" {
		return invalid("Field 'IPProtocol' must be TCP, UDP or L3_DEFAULT for an internal passthrough Network Load Balancer.")
	}
	ports, all := computeList(body, "ports"), body["allPorts"] == true
	if len(ports) > 0 == all || len(ports) > 5 || protocol == "L3_DEFAULT" && !all {
		return invalid("An internal forwarding rule needs either one to five 'ports' or 'allPorts' true; L3_DEFAULT needs 'allPorts'.")
	}
	seen := map[uint64]bool{}
	for i, port := range ports {
		n, err := strconv.ParseUint(fmt.Sprint(port), 10, 16)
		if err != nil || n == 0 || seen[n] {
			return invalid("Field 'ports[%d]' must be a different port number from 1 to 65535.", i)
		}
		seen[n] = true
	}
	return nil
}

// pscAddressConflict keeps each address of a network with one regional rule.
func pscAddressConflict(candidate, other map[string]any) error {
	if candidate["network"] == other["network"] && candidate["IPAddress"] == other["IPAddress"] {
		return invalid("Invalid value for field 'IPAddress': '%s'. The address is in use by forwarding rule '%s'.", candidate["IPAddress"], other["name"])
	}
	return nil
}

// pscSubnetConflict keeps a NAT subnetwork with one service attachment.
func pscSubnetConflict(candidate, other map[string]any) error {
	used := map[any]bool{}
	for _, subnet := range computeList(other, "natSubnets") {
		used[subnet] = true
	}
	for _, subnet := range computeList(candidate, "natSubnets") {
		if used[subnet] {
			return invalid("Subnetwork '%s' is already a NAT subnetwork of service attachment '%s'.", subnet, other["name"])
		}
	}
	return nil
}

// regional reads the resource a resolved reference names and requires it in
// the region of the request.
func (q *request) regional(tx *sql.Tx, field, link string) (row, error) {
	name := strings.TrimPrefix(link, q.b.api.SelfLink)
	if !strings.HasPrefix(name, q.root()+"/") {
		return row{}, invalid("Field '%s' must name a resource in %s.", field, q.scopePath)
	}
	return findName(tx, q.b.model.Name, name)
}

// pscPlace finds the subnetwork that holds the address of a rule and records
// it with its network, so that neither can be deleted under the rule. The
// first two and the last two addresses of a range are not usable.
func (q *request) pscPlace(tx *sql.Tx, rule map[string]any) error {
	addr, err := netip.ParseAddr(computeText(rule, "IPAddress"))
	if err != nil {
		return err
	}
	var subnets []row
	if link := computeText(rule, "subnetwork"); link != "" {
		subnet, err := q.regional(tx, "subnetwork", link)
		if err != nil {
			return err
		}
		subnets = []row{subnet}
	} else if subnets, err = listChildren(tx, q.b.model.Name, q.root(), "subnetworks"); err != nil {
		return err
	}
	for _, subnet := range subnets {
		network := subnet.Document["network"]
		if rule["network"] != nil && rule["network"] != network || subnet.Document["purpose"] != "PRIVATE" {
			continue
		}
		primary, err := netip.ParsePrefix(computeText(subnet.Document, "ipCidrRange"))
		if err == nil && primary.Contains(addr.Prev().Prev()) && primary.Contains(addr.Next().Next()) {
			rule["network"], rule["subnetwork"] = network, q.link(subnet.Name)
			return nil
		}
	}
	return invalid("Invalid value for field 'IPAddress': '%s'. It must be a usable address of a subnetwork with purpose PRIVATE in %s, in the network of the rule.", addr, q.scopePath)
}

// pscFitRule places a new regional rule and opens the connection of an
// endpoint. Everything it decides on is immutable afterwards.
func pscFitRule(q *request, tx *sql.Tx, previous, rule map[string]any) error {
	if previous != nil {
		return nil
	}
	if err := q.pscPlace(tx, rule); err != nil {
		return err
	}
	target := computeText(rule, "target")
	if target == "" {
		service, err := q.regional(tx, "backendService", computeText(rule, "backendService"))
		if err != nil {
			return err
		}
		if rule["IPProtocol"] == nil {
			rule["IPProtocol"] = "TCP"
		}
		if protocol := service.Document["protocol"]; protocol != "UNSPECIFIED" && protocol != rule["IPProtocol"] {
			return invalid("Forwarding rule protocol %s needs a backend service with the same protocol or UNSPECIFIED, not %s.", rule["IPProtocol"], protocol)
		}
		return nil
	}
	attachment, err := q.regional(tx, "target", target)
	if err != nil {
		return err
	}
	service, err := q.regional(tx, "targetService", computeText(attachment.Document, "targetService"))
	if err != nil {
		return err
	}
	if service.Document["network"] == rule["network"] {
		return invalid("Field 'network' must differ from the network of the published service: an endpoint connects from another VPC network.")
	}
	rule["pscConnectionId"], rule["pscConnectionStatus"] = numericID(), "PENDING"
	return nil
}

// pscFitAttachment checks the published service, NAT subnetworks and consumer
// lists of a service attachment as they would be stored.
func pscFitAttachment(q *request, tx *sql.Tx, previous, attachment map[string]any) error {
	service, err := q.regional(tx, "targetService", computeText(attachment, "targetService"))
	if err != nil {
		return err
	}
	network := service.Document["network"]
	if service.Document["loadBalancingScheme"] != "INTERNAL" || service.Document["IPProtocol"] == "L3_DEFAULT" {
		return invalid("Field 'targetService' must name the forwarding rule of an internal load balancer with IPProtocol TCP or UDP: neither L3_DEFAULT nor an endpoint can be published.")
	}
	subnets, usable := computeList(attachment, "natSubnets"), map[any]int{}
	if len(subnets) == 0 {
		return invalid("Field 'natSubnets' needs at least one subnetwork with purpose PRIVATE_SERVICE_CONNECT.")
	}
	for i, link := range subnets {
		field := fmt.Sprintf("natSubnets[%d]", i)
		subnet, err := q.regional(tx, field, fmt.Sprint(link))
		if err != nil {
			return err
		}
		if usable[link] > 0 || subnet.Document["purpose"] != "PRIVATE_SERVICE_CONNECT" || subnet.Document["network"] != network {
			return invalid("Field '%s' must name a different subnetwork with purpose PRIVATE_SERVICE_CONNECT in the network of the target service.", field)
		}
		primary, err := netip.ParsePrefix(computeText(subnet.Document, "ipCidrRange"))
		if err != nil {
			return err
		}
		usable[link] = 1<<(32-primary.Bits()) - 4
	}
	perEndpoint, _ := computeNumber(attachment["natIpsPerEndpoint"])
	if perEndpoint != 1 && perEndpoint != 2 {
		return invalid("Field 'natIpsPerEndpoint' must be 1 or 2.")
	}
	if previous == nil {
		attachment["pscServiceAttachmentId"] = map[string]any{"high": numericID(), "low": numericID()}
		return q.pscLists(attachment)
	}
	if before, _ := computeNumber(previous["natIpsPerEndpoint"]); perEndpoint < before {
		return invalid("Field 'natIpsPerEndpoint' cannot be decreased.")
	}
	replaced, err := q.regional(tx, "targetService", computeText(previous, "targetService"))
	if err != nil {
		return err
	}
	if replaced.Document["network"] != network || (replaced.Document["allowGlobalAccess"] == true) != (service.Document["allowGlobalAccess"] == true) {
		return invalid("Field 'targetService' must name a rule with the network and the allowGlobalAccess of the current target service.")
	}
	if err := q.pscNATInUse(tx, previous, usable); err != nil {
		return err
	}
	return q.pscLists(attachment)
}

// pscNATInUse refuses removing NAT subnetworks from the current attachment
// when those that stay, with their usable addresses, cannot hold the address
// of every accepted endpoint: then a removed one certainly is in use. Which
// subnetwork an endpoint uses is otherwise unknown, as none is allocated.
func (q *request) pscNATInUse(tx *sql.Tx, current map[string]any, usable map[any]int) error {
	removed, capacity := false, 0
	for _, link := range computeList(current, "natSubnets") {
		removed, capacity = removed || usable[link] == 0, capacity+usable[link]
	}
	if !removed {
		return nil
	}
	endpoints, err := q.pscEndpoints(tx, q.targetName)
	if err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		if endpoint.Document["pscConnectionStatus"] == "ACCEPTED" {
			capacity--
		}
	}
	if capacity < 0 {
		return &status{"FAILED_PRECONDITION", "Field 'natSubnets' cannot leave out a subnetwork whose addresses are in use: the current subnetworks that stay cannot hold the accepted connections."}
	}
	return nil
}

// pscConsumer resolves one consumer of an accept or reject list to its kind,
// named by the accept list field that carries it, and the form it is stored
// and compared in. A consumer that can never connect here, such as another
// project, is refused.
func (q *request) pscConsumer(value string) (kind, consumer string, err error) {
	project := value
	name, resolved := q.resolveName(value)
	if resolved {
		project = strings.Split(name, "/")[1]
	} else if strings.Contains(value, "/") {
		project = q.e.cfg.Project
	}
	if project != q.e.cfg.Project && project != q.e.cfg.ProjectNumber {
		return "", "", &status{"NOT_FOUND", fmt.Sprintf("The resource 'projects/%s' was not found.", project)}
	}
	if !strings.Contains(value, "/") {
		return "projectIdOrNum", q.e.cfg.Project, nil
	}
	if id, found := strings.CutPrefix(name, "projects/"+q.e.cfg.Project+"/global/networks/"); found && resourceID.MatchString(id) {
		return "networkUrl", q.link(name), nil
	}
	if id, found := strings.CutPrefix(name, q.root()+"/forwardingRules/"); found {
		if _, err := strconv.ParseUint(id, 10, 64); err == nil {
			return "endpointUrl", q.link(name), nil
		}
	}
	return "", "", invalid("Consumer '%s' must be a project, the URL of a network or the selfLinkWithId of an endpoint in %s.", value, q.scopePath)
}

// pscAccepted is the consumer an accept list entry names.
func pscAccepted(entry map[string]any) string {
	return computeText(entry, "projectIdOrNum") + computeText(entry, "networkUrl") + computeText(entry, "endpointUrl")
}

// pscLists checks the connection preference with its consumer lists and
// stores every consumer in one form.
func (q *request) pscLists(attachment map[string]any) error {
	accept, reject := computeList(attachment, "consumerAcceptLists"), computeList(attachment, "consumerRejectLists")
	switch attachment["connectionPreference"] {
	case "ACCEPT_MANUAL":
	case "ACCEPT_AUTOMATIC":
		if len(accept)+len(reject) > 0 {
			return invalid("Fields 'consumerAcceptLists' and 'consumerRejectLists' must be empty with ACCEPT_AUTOMATIC.")
		}
		return nil
	default:
		return invalid("Field 'connectionPreference' must be ACCEPT_AUTOMATIC or ACCEPT_MANUAL.")
	}
	if len(accept) > 5000 || len(reject) > 64 {
		return invalid("A service attachment has at most 5000 consumers in 'consumerAcceptLists' and 64 in 'consumerRejectLists'.")
	}
	kinds := map[string]bool{}
	for _, list := range []string{"consumerAcceptLists", "consumerRejectLists"} {
		seen := map[string]bool{}
		for _, member := range []string{"", ".projectIdOrNum", ".networkUrl", ".endpointUrl"} {
			_, err := eachString(attachment, list+"[]"+member, func(value string) (string, error) {
				kind, consumer, err := q.pscConsumer(value)
				if err != nil {
					return "", err
				}
				if member != "" && member != "."+kind || seen[consumer] {
					return "", invalid("Field '%s' names '%s' twice or in the wrong field.", list, value)
				}
				kinds[kind], seen[consumer] = true, true
				return consumer, nil
			})
			if err != nil {
				return err
			}
		}
	}
	if len(kinds) > 1 {
		return invalid("The consumer accept and reject lists must hold only projects, only networks or only endpoints.")
	}
	for i, item := range accept {
		entry, _ := item.(map[string]any)
		limit, _ := computeNumber(entry["connectionLimit"])
		if pscAccepted(entry) == "" || kinds["endpointUrl"] && limit > 1 || !kinds["endpointUrl"] && limit < 1 {
			return invalid("Field 'consumerAcceptLists[%d]' needs a consumer and a connectionLimit: at least 1 for a project or network, at most 1 for an endpoint.", i)
		}
	}
	return nil
}

// pscEndpoints lists the endpoints connected to a service attachment, oldest
// first. The connection is stored on the endpoint only; one that was closed
// when its attachment was deleted belongs to no later attachment of that name.
func (q *request) pscEndpoints(db querier, attachment string) ([]row, error) {
	parent, _, _ := strings.Cut(attachment, "/serviceAttachments/")
	target := q.link(attachment)
	rows, err := scanRows(db.Query("SELECT "+columns+" FROM gcp_catalog_resources WHERE api=? AND parent=? AND collection='forwardingRules' AND instr(document, ?)>0 ORDER BY seq",
		q.b.model.Name, parent, mustJSON(target)))
	connected := []row{}
	for _, r := range rows {
		if r.Document["target"] == target && r.Document["pscConnectionStatus"] != "CLOSED" {
			connected = append(connected, r)
		}
	}
	return connected, err
}

// pscConnected reports on a service attachment the endpoints that target it.
func pscConnected(q *request, db querier, r row) error {
	endpoints, err := q.pscEndpoints(db, r.Name)
	connected := []any{}
	for _, endpoint := range endpoints {
		d := endpoint.Document
		connected = append(connected, map[string]any{"endpoint": d["selfLink"], "endpointWithId": d["selfLinkWithId"], "consumerNetwork": d["network"],
			"pscConnectionId": d["pscConnectionId"], "status": d["pscConnectionStatus"]})
	}
	if len(connected) > 0 {
		r.Document["connectedEndpoints"] = connected
	}
	return err
}

// pscSettleRule settles the attachment a changed or deleted endpoint targets.
func pscSettleRule(q *request, tx *sql.Tx, _ string, rule map[string]any) error {
	target := computeText(rule, "target")
	if target == "" {
		return nil
	}
	return pscSettle(q, tx, strings.TrimPrefix(target, q.b.api.SelfLink), nil)
}

// pscSettle decides every connection of one service attachment from its
// stored settings. It is the only writer of a decision and running it again
// changes nothing, so every write that can matter simply calls it.
func pscSettle(q *request, tx *sql.Tx, name string, _ map[string]any) error {
	endpoints, err := q.pscEndpoints(tx, name)
	if err != nil {
		return err
	}
	attachment, err := findName(tx, q.b.model.Name, name)
	deleted := errors.Is(err, sql.ErrNoRows)
	if err != nil && !deleted {
		return err
	}
	automatic, reconcile := attachment.Document["connectionPreference"] == "ACCEPT_AUTOMATIC", attachment.Document["reconcileConnections"] == true
	limits, rejected, used := map[string]int64{}, map[string]bool{}, map[string]int64{}
	for _, item := range computeList(attachment.Document, "consumerAcceptLists") {
		entry, _ := item.(map[string]any)
		limit, _ := computeNumber(entry["connectionLimit"])
		limits[pscAccepted(entry)] = max(limit, 1) // the limit of an endpoint entry has no effect
	}
	for _, item := range computeList(attachment.Document, "consumerRejectLists") {
		rejected[fmt.Sprint(item)] = true
	}
	// match names the accept list entry of an endpoint and whether the reject
	// list, which wins, names it.
	match := func(endpoint map[string]any) (entry string, denied bool) {
		for _, consumer := range []string{q.e.cfg.Project, computeText(endpoint, "network"), computeText(endpoint, "selfLinkWithId")} {
			if limits[consumer] > 0 {
				entry = consumer
			}
			denied = denied || rejected[consumer]
		}
		return entry, denied
	}
	// Settled connections come first: a lower limit never ends one, and it
	// keeps its place before every waiting endpoint.
	decided, waiting := make([]string, len(endpoints)), []int{}
	for i, endpoint := range endpoints {
		entry, denied := match(endpoint.Document)
		decided[i] = computeText(endpoint.Document, "pscConnectionStatus")
		switch {
		case deleted:
			decided[i] = "CLOSED"
		case decided[i] == "PENDING" || reconcile && decided[i] == "REJECTED":
			waiting = append(waiting, i)
		case reconcile && denied:
			decided[i] = "REJECTED"
		case reconcile && !automatic && entry == "":
			decided[i] = "PENDING"
		case decided[i] == "ACCEPTED":
			used[entry]++
		}
	}
	for _, i := range waiting {
		entry, denied := match(endpoints[i].Document)
		switch {
		case denied:
			decided[i] = "REJECTED"
		case automatic || used[entry] < limits[entry]:
			decided[i] = "ACCEPTED"
			used[entry]++
		default:
			decided[i] = "PENDING"
		}
	}
	for i, endpoint := range endpoints {
		if endpoint.Document["pscConnectionStatus"] == decided[i] {
			continue
		}
		endpoint.Document["pscConnectionStatus"] = decided[i]
		if err := exactlyOne(tx.Exec("UPDATE gcp_catalog_resources SET document=?, generation=generation+1 WHERE api=? AND name=? AND generation=?",
			mustJSON(endpoint.Document), endpoint.API, endpoint.Name, endpoint.Generation)); err != nil {
			return err
		}
	}
	return nil
}
