package catalog

import (
	"database/sql"
	"errors"
	"net/netip"
	"slices"
)

// A firewall endpoint is the target that a VPC route table names to send
// traffic through a firewall. Its ID belongs to one subnet mapping of the
// firewall and is stored with the firewall. It exists only while that subnet is
// in the native EC2 store, in the firewall's VPC, so a firewall of a VPC that
// the simulator does not hold has none and stays PROVISIONING.
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-high-level-steps.html

type nfEndpoint struct {
	ID, Subnet, VPC, Zone string
	Firewall              row
}

// nfSubnetZone is the Availability Zone of a subnet of the VPC, or "".
func nfSubnetZone(db querier, region, vpc, subnet string) (string, error) {
	stored, found, err := cwanReadEC2(db, region, subnet)
	if err != nil || !found || stored.Kind != "AWS::EC2::Subnet" || stored.VPCID != vpc {
		return "", err
	}
	return stored.AvailabilityZone, nil
}

// nfPlaceEndpoints keeps one endpoint for each subnet mapping that has a
// subnet, the first one in each Availability Zone. A subnet that keeps its
// mapping keeps the ID, and one that is associated again gets a new ID.
func (q *request) nfPlaceEndpoints(tx *sql.Tx, r *row) error {
	stored, _ := r.Document["EndpointIds"].(map[string]any)
	next, zones := map[string]any{}, map[string]bool{"": true}
	for _, item := range anyList(r.Document["SubnetMappings"]) {
		mapping := item.(map[string]any)
		subnet := dataText(mapping["SubnetId"])
		zone, err := nfSubnetZone(tx, q.region, dataText(r.Document["VpcId"]), subnet)
		if err != nil {
			return err
		}
		// Every address of the simulator is IPv4.
		if zones[zone] || mapping["IPAddressType"] == "IPV6" {
			continue
		}
		zones[zone] = true
		if next[subnet] = stored[subnet]; next[subnet] == nil {
			if next[subnet], err = newID("hex:17:vpce-", ""); err != nil {
				return err
			}
		}
	}
	r.Document["EndpointIds"] = next
	return nil
}

// nfEndpoints lists the endpoints of a firewall that exist now.
func nfEndpoints(db querier, r row) ([]nfEndpoint, error) {
	ids, _ := r.Document["EndpointIds"].(map[string]any)
	var out []nfEndpoint
	for _, subnet := range refValues(r.Document, "SubnetMappings[].SubnetId") {
		endpoint := nfEndpoint{ID: dataText(ids[subnet]), Subnet: subnet, VPC: dataText(r.Document["VpcId"]), Firewall: r}
		if endpoint.ID == "" {
			continue
		}
		var err error
		if endpoint.Zone, err = nfSubnetZone(db, r.Region, endpoint.VPC, subnet); err != nil {
			return nil, err
		}
		if endpoint.Zone != "" {
			out = append(out, endpoint)
		}
	}
	return out, nil
}

// nfFindEndpoint finds the endpoint with an ID. The ID can also stand in the
// text of another firewall, so each firewall that contains it is looked at.
func nfFindEndpoint(db querier, region, id string) (nfEndpoint, bool, error) {
	firewalls, err := listWhere(db, "service=? AND region=? AND kind=? AND instr(document,?)>0", nfModel, region, nfFirewallKind, id)
	if err != nil {
		return nfEndpoint{}, false, err
	}
	for _, firewall := range firewalls {
		endpoints, err := nfEndpoints(db, firewall)
		if err != nil {
			return nfEndpoint{}, false, err
		}
		if i := slices.IndexFunc(endpoints, func(e nfEndpoint) bool { return e.ID == id }); i >= 0 {
			return endpoints[i], true, nil
		}
	}
	return nfEndpoint{}, false, nil
}

// EC2SubnetFirewall names the firewall endpoint in a subnet, or "". The native
// EC2 store refuses to delete a subnet that has one.
func EC2SubnetFirewall(db querier, region, subnet string) (string, error) {
	firewalls, err := listWhere(db, "service=? AND region=? AND kind=? AND instr(document,?)>0", nfModel, region, nfFirewallKind, subnet)
	if err != nil {
		return "", err
	}
	for _, firewall := range firewalls {
		endpoints, err := nfEndpoints(db, firewall)
		if err != nil {
			return "", err
		}
		if i := slices.IndexFunc(endpoints, func(e nfEndpoint) bool { return e.Subnet == subnet }); i >= 0 {
			return endpoints[i].ID, nil
		}
	}
	return "", nil
}

// nfDescribeStatus is the FirewallStatus of a stored firewall. It is READY when
// every subnet has its endpoint and the simulator can evaluate the policy,
// because only then does a request on the way through the firewall get the
// answer of its rules.
func (q *request) nfDescribeStatus(arn string) (row, map[string]any, error) {
	var firewall, policy row
	var endpoints []nfEndpoint
	var evaluation nfwEvaluation
	var unread error
	err := q.readTogether(func(tx *sql.Tx) (err error) {
		if firewall, err = q.nfFirewall(tx, arn); err != nil {
			return err
		}
		if endpoints, err = nfEndpoints(tx, firewall); err != nil || len(endpoints) == 0 {
			return err
		}
		policy, evaluation, unread = q.nfwLoad(tx, firewall)
		return nil
	})
	if err != nil {
		return row{}, nil, err
	}
	status := nfStatus(nfStatusProvisioning)
	if len(endpoints) == 0 {
		return firewall, status, nil
	}
	if unread = errors.Join(unread, q.ctx.Err()); unread == nil {
		unread = evaluation.ready()
	}
	states := map[string]any{}
	for _, endpoint := range endpoints {
		attachment := map[string]any{"SubnetId": endpoint.Subnet, "EndpointId": endpoint.ID, "Status": "READY"}
		sync := map[string]any{"SyncStatus": "IN_SYNC", "UpdateToken": policy.Document["UpdateToken"]}
		if unread != nil {
			attachment["Status"], attachment["StatusMessage"] = "ERROR", "The simulator cannot evaluate the firewall policy, so it answers a request on the way through this endpoint with HTTP 501. GET "+nfwEvaluatePath+" says why."
			sync["SyncStatus"] = nfSyncPending
		}
		state := map[string]any{"Attachment": attachment}
		if policy.Name != "" {
			state["Config"] = map[string]any{policy.Name: sync}
		}
		states[endpoint.Zone] = state
	}
	status["SyncStates"] = states
	if unread == nil && len(endpoints) == len(anyList(firewall.Document["SubnetMappings"])) {
		status["Status"], status["ConfigurationSyncStateSummary"] = "READY", "IN_SYNC"
	}
	return firewall, status, nil
}

// ready reports what keeps the simulator from evaluating the policy, whatever
// the addresses of a connection are.
func (e nfwEvaluation) ready() error {
	if err := e.policy.check(); err != nil {
		return err
	}
	for _, reference := range e.policy.StatelessRuleGroupReferences {
		group := e.groups[reference.ResourceArn]
		if err := group.check(); err != nil {
			return err
		}
		source := group.RulesSource.StatelessRulesAndCustomActions
		if source == nil {
			return nfwUnsupported("%s holds no stateless rules.", reference.ResourceArn)
		}
		for _, rule := range source.StatelessRules {
			if _, err := nfwStandardAction("a stateless rule", rule.RuleDefinition.Actions, source.CustomActions); err != nil {
				return err
			}
		}
	}
	// Whether the rules compile does not depend on the connection.
	end := netip.AddrPortFrom(netip.IPv4Unspecified(), 1)
	_, err := nfwStatefulRules(e.policy, e.groups, e.vpcCIDR, end, end)
	return err
}
