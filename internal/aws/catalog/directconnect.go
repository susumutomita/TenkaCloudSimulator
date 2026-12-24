package catalog

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// AWS Direct Connect connections and private or transit virtual interfaces are
// control-plane records. No port, cross connect, BGP session or route exists,
// so a connection keeps the documented initial state requested, an interface
// pending and its gateway attachment attaching. No operation sets another state.

const directConnectFault = "DirectConnectClientException"

// Documented quotas of "Direct Connect quotas" in the user guide.
const (
	directConnectPrivate        = 50 // private interfaces per connection
	directConnectTransit        = 4  // transit interfaces per connection
	directConnectInterfaces     = 51 // interfaces of any type per connection
	directConnectGatewayAttach  = 30 // interfaces per Direct Connect gateway
	directConnectLargestASN     = 2147483646
	directConnectLargestLongASN = 4294967294
)

// directConnectNamed authorizes a request on each resource of the given kinds
// that it names by ID, or on every resource of the first kind when it names
// none: the resource types of the service authorization reference.
func directConnectNamed(kinds ...string) func(*request) []string {
	return func(q *request) []string {
		var named []string
		for _, kind := range kinds {
			res := q.b.spec.resource(kind)
			if id := dataText(q.input[res.IDMember]); id != "" {
				named = append(named, q.formatARN(res, id, id, nil))
			}
		}
		if named == nil {
			named = []string{q.formatARN(q.b.spec.resource(kinds[0]), "*", "*", nil)}
		}
		return named
	}
}

// directConnectOrder checks a request for a dedicated connection.
func directConnectOrder(in map[string]any) error {
	if err := refuseMembers(in, directConnectFault, "link aggregation groups are not simulated.", "lagId"); err != nil {
		return err
	}
	if in["requestMACSec"] == true {
		return Failure(directConnectFault, "requestMACSec: MAC Security runs on a physical port, which the simulator does not have.")
	}
	switch in["bandwidth"] {
	case "1Gbps", "10Gbps", "100Gbps", "400Gbps":
	default:
		return Failure(directConnectFault, "bandwidth of a dedicated connection must be 1Gbps, 10Gbps, 100Gbps or 400Gbps.")
	}
	if in["location"] == "" {
		return Failure(directConnectFault, "location must name a Direct Connect location.")
	}
	return directConnectLabel(in)
}

func directConnectLabel(in map[string]any) error {
	if in["connectionName"] == "" {
		return Failure(directConnectFault, "connectionName must not be empty.")
	}
	return nil
}

var directConnectInterfaceName = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)

// directConnectAttributes checks the attributes an interface can change later.
func directConnectAttributes(in map[string]any) error {
	if name, ok := in["virtualInterfaceName"].(string); ok && !directConnectInterfaceName.MatchString(name) {
		return Failure(directConnectFault, "virtualInterfaceName must be 1 to 100 letters, digits and hyphens.")
	}
	if mtu, ok := Number(in["mtu"]); ok && mtu != 1500 && mtu != 8500 {
		return Failure(directConnectFault, "mtu must be 1500 or 8500.")
	}
	return nil
}

// directConnectInterface checks the new interface held by an input member.
func directConnectInterface(member string) func(map[string]any) error {
	return func(in map[string]any) error {
		vif, _ := in[member].(map[string]any)
		if err := refuseMembers(vif, directConnectFault, "no BGP session exists, and the simulator does not store BGP keys.", "authKey"); err != nil {
			return err
		}
		if err := refuseMembers(vif, directConnectFault, "the simulator joins no virtual interface to a virtual private gateway itself; associate that with a Direct Connect gateway and use directConnectGatewayId.", "virtualGatewayId"); err != nil {
			return err
		}
		if vif["virtualInterfaceName"] == nil || dataText(vif["directConnectGatewayId"]) == "" {
			return Failure(directConnectFault, "virtualInterfaceName and directConnectGatewayId are required.")
		}
		if err := directConnectAttributes(vif); err != nil {
			return err
		}
		if vlan, _ := Number(vif["vlan"]); vlan < 1 || vlan > 4094 {
			return Failure(directConnectFault, "vlan must be 1 to 4094.")
		}
		asn, largest := vif["asn"], float64(directConnectLargestASN)
		if long, ok := vif["asnLong"]; ok {
			asn, largest = long, directConnectLargestLongASN
		}
		if n, _ := Number(asn); n < 1 || n > largest {
			return Failure(directConnectFault, "asn must be 1 to 2147483646, or asnLong 1 to 4294967294.")
		}
		return directConnectPeers(vif)
	}
}

// directConnectPeers checks the BGP peer addresses, which are optional.
func directConnectPeers(vif map[string]any) error {
	if vif["amazonAddress"] == nil && vif["customerAddress"] == nil {
		return nil
	}
	if vif["addressFamily"] == "ipv6" {
		return Failure(directConnectFault, "Amazon allocates IPv6 peer addresses; amazonAddress and customerAddress cannot be specified.")
	}
	amazon, amazonErr := netip.ParsePrefix(dataText(vif["amazonAddress"]))
	customer, customerErr := netip.ParsePrefix(dataText(vif["customerAddress"]))
	if amazonErr != nil || customerErr != nil || !amazon.Addr().Is4() || amazon.Addr() == customer.Addr() || amazon.Masked() != customer.Masked() {
		return Failure(directConnectFault, "amazonAddress and customerAddress must be two IPv4 addresses of one subnet with its mask, for example 192.168.0.1/30 and 192.168.0.2/30.")
	}
	return nil
}

// directConnectASNs stores both forms of the interface's ASN. asnLong wins, and
// asn is 0 when it cannot hold the number, as the API reference documents.
func directConnectASNs(vif map[string]any) {
	value, ok := vif["asnLong"]
	if !ok {
		value = vif["asn"]
	}
	asn, _ := Number(value)
	vif["asnLong"], vif["asn"] = int64(asn), int64(asn)
	if asn > directConnectLargestASN+1 {
		vif["asn"] = int64(0)
	}
}

// directConnectInherit copies what an interface takes from the connection and
// the gateway it names. Both members are fixed there, so the copies stay right.
func directConnectInherit(_, _ string, vif map[string]any, target row) error {
	if target.Kind == "connection" {
		vif["location"] = target.Document["location"]
		return nil
	}
	vif["amazonSideAsn"] = target.Document["amazonSideAsn"]
	own, _ := Number(vif["asnLong"])
	if amazon, _ := Number(vif["amazonSideAsn"]); own == amazon {
		return Failure(directConnectFault, "The ASN of the interface must differ from the ASN of its Direct Connect gateway.")
	}
	return nil
}

// directConnectPlace admits an interface to its connection and gateway: its
// VLAN and peer addresses are free on the connection, no quota is exceeded, and
// a private interface meets no transit gateway, as directConnectAdmit has it.
func directConnectPlace(tx querier, r row) error {
	if r.Document["virtualInterfaceType"] == "private" {
		associations, err := listKind(tx, r.Service, directConnectAssociation)
		if err != nil {
			return err
		}
		for _, other := range associations {
			if id := dataText(lookupPath(other.Document, "associatedGateway.id")); other.Document["directConnectGatewayId"] == r.Document["directConnectGatewayId"] && strings.HasPrefix(id, "tgw-") {
				return directConnectRefusal("The Direct Connect gateway is associated with the transit gateway %s, so it takes no private virtual interface.", id)
			}
		}
	}
	others, err := listKind(tx, r.Service, r.Kind)
	if err != nil {
		return err
	}
	vlan, _ := Number(r.Document["vlan"])
	subnet, _ := netip.ParsePrefix(dataText(r.Document["amazonAddress"]))
	var onGateway, onConnection, ofType int
	for _, other := range others {
		if other.ID == r.ID {
			continue
		}
		if other.Document["directConnectGatewayId"] == r.Document["directConnectGatewayId"] {
			onGateway++
		}
		if other.Document["connectionId"] != r.Document["connectionId"] {
			continue
		}
		onConnection++
		if other.Document["virtualInterfaceType"] == r.Document["virtualInterfaceType"] {
			ofType++
		}
		if used, _ := Number(other.Document["vlan"]); used == vlan {
			return Failure(directConnectFault, fmt.Sprintf("VLAN %d is already in use on the connection by %s.", int64(vlan), other.ID))
		}
		if used, err := netip.ParsePrefix(dataText(other.Document["amazonAddress"])); err == nil && used.Overlaps(subnet) {
			return Failure(directConnectFault, "The peer addresses conflict with "+other.ID+" on the same connection.")
		}
	}
	quota := directConnectPrivate
	if r.Document["virtualInterfaceType"] == "transit" {
		quota = directConnectTransit
	}
	if ofType >= quota || onConnection >= directConnectInterfaces || onGateway >= directConnectGatewayAttach {
		return &fault{kind: "limit", message: fmt.Sprintf("A connection takes at most %d private, %d transit and %d virtual interfaces in total, and a Direct Connect gateway %d.",
			directConnectPrivate, directConnectTransit, directConnectInterfaces, directConnectGatewayAttach)}
	}
	return nil
}

// directConnectAttachment adds the members of the interface's second official
// view, its attachment to the Direct Connect gateway.
func directConnectAttachment(vif map[string]any) {
	vif["virtualInterfaceRegion"], vif["virtualInterfaceOwnerAccount"] = vif["region"], vif["ownerAccount"]
	vif["attachmentState"], vif["attachmentType"] = "attaching", "PrivateVirtualInterface"
	if vif["virtualInterfaceType"] == "transit" {
		vif["attachmentType"] = "TransitVirtualInterface"
	}
}

func directConnectAttachmentQuery(in map[string]any) error {
	if dataText(in["directConnectGatewayId"]) == "" && dataText(in["virtualInterfaceId"]) == "" {
		return Failure(directConnectFault, "Specify directConnectGatewayId, virtualInterfaceId or both.")
	}
	return nil
}
