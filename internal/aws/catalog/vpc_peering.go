package catalog

import (
	"database/sql"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// VPC peering connections: a request of one VPC to another one of the account and
// Region, that the routes of both can name once it is accepted. It is a record: no
// traffic passes it.
// https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-basics.html
const (
	peeringKind     = "vpcPeeringConnection"
	peeringPending  = "pending-acceptance"
	peeringActive   = "active"
	peeringLifetime = 7 * 24 * time.Hour
	// https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-connection-quotas.html
	peeringPendingLimit = 25
	peeringActiveLimit  = 50
)

var peeringSides = [2]string{"RequesterVpcInfo", "AccepterVpcInfo"}

var peeringResources = []*Resource{{
	Kind: peeringKind, Shape: "VpcPeeringConnection", ID: "hex:17:pcx-", IDMember: "VpcPeeringConnectionId",
	ARN: "arn:{partition}:ec2:{region}:{account}:vpc-peering-connection/{id}", Missing: "InvalidVpcPeeringConnectionID.NotFound",
	Limit: 1000, LimitCode: "VpcPeeringConnectionsPerVpcLimitExceeded", TagOnCreate: "CreateTags", At: peeringAt,
}}

var peeringOps = []Op{
	{Name: "CreateVpcPeeringConnection", Kind: Create, Resource: peeringKind, Accept: []string{"VpcId", "PeerVpcId", "PeerOwnerId", "PeerRegion"}, Record: (*request).peeringRequest,
		Check: func(input map[string]any) error {
			if input["PeerVpcId"] == nil {
				return ec2Refusal("MissingParameter", "The request must contain the parameter PeerVpcId.")
			}
			return nil
		},
		AuthorizeEach: func(q *request) []string {
			return append(q.ec2KindARNs("vpc-peering-connection", "*"), q.ec2KindARNs("vpc", dataText(q.input["VpcId"]))...)
		}},
	{Name: "AcceptVpcPeeringConnection", Kind: Native, Resource: peeringKind, Handle: (*request).peeringAccept},
	{Name: "RejectVpcPeeringConnection", Kind: Update, Resource: peeringKind, Lookup: "VpcPeeringConnectionId", By: "id", Answer: ec2Returned,
		Record: func(_ *request, _ *sql.Tx, r *row) error {
			if err := peeringAwaits(*r); err != nil {
				return err
			}
			peeringBecomes(r, "rejected", "")
			return nil
		}},
	{Name: "DeleteVpcPeeringConnection", Kind: Delete, Resource: peeringKind, Lookup: "VpcPeeringConnectionId", By: "id", Answer: ec2Returned},
	{Name: "DescribeVpcPeeringConnections", Kind: List, Resource: peeringKind, Handle: (*request).peeringDescribe, Described: true, Names: "VpcPeeringConnectionIds", ListRequiresWildcard: true,
		Filters: map[string]string{
			"vpc-peering-connection-id": "VpcPeeringConnectionId", "status-code": "Status.Code", "status-message": "Status.Message", "expiration-time": "ExpirationTime",
			"accepter-vpc-info.vpc-id": "AccepterVpcInfo.VpcId", "accepter-vpc-info.owner-id": "AccepterVpcInfo.OwnerId", "accepter-vpc-info.cidr-block": "AccepterVpcInfo.CidrBlockSet[].CidrBlock",
			"requester-vpc-info.vpc-id": "RequesterVpcInfo.VpcId", "requester-vpc-info.owner-id": "RequesterVpcInfo.OwnerId", "requester-vpc-info.cidr-block": "RequesterVpcInfo.CidrBlockSet[].CidrBlock",
		}},
}

var peeringBounds = []string{
	"A VPC peering connection is a record between two VPCs that EC2 created in the same account and Region; no traffic passes it. A request between VPCs with overlapping IPv4 blocks has the status failed, and one that nobody accepts in 7 days expires. DeleteVpcPeeringConnection removes a connection at once in every status, also one that failed, was rejected or expired, which AWS removes after some time. Deleting a VPC removes its connections. A Region has at most 25 pending requests and a VPC 50 active connections, as in AWS, and a Region 1,000 connections of all statuses. The options for DNS resolution are refused.",
}

func ec2Returned(*request, row) map[string]any { return map[string]any{"Return": true} }

func peeringStatus(r row) string { return strings.Join(refValues(r.Document, "Status.Code"), "") }

// peeringVPCs is the requester VPC and the accepter VPC.
func peeringVPCs(r row) [2]string {
	var ids [2]string
	for i, side := range peeringSides {
		ids[i] = strings.Join(refValues(r.Document, side+".VpcId"), "")
	}
	return ids
}

func peeringBecomes(r *row, code, message string) {
	status := map[string]any{"Code": code}
	if message != "" {
		status["Message"] = message
	}
	r.Document["Status"] = status
	delete(r.Document, "ExpirationTime")
}

// peeringAt expires a request that nobody accepted. Only a pending one has an
// expiration time.
func peeringAt(document map[string]any, now time.Time) {
	if expires, err := time.Parse(time.RFC3339Nano, dataText(document["ExpirationTime"])); err == nil && !now.Before(expires) {
		document["Status"] = map[string]any{"Code": "expired"}
	}
}

func peeringAwaits(r row) error {
	if code := peeringStatus(r); code != peeringPending {
		return ec2Refusal("InvalidStateTransition", "Invalid state transition for %s, attempted to change a connection with the status %s.", r.ID, code)
	}
	return nil
}

func (q *request) peeringRequest(tx *sql.Tx, r *row) error {
	if owner := q.input["PeerOwnerId"]; owner != nil && owner != q.e.cfg.Account {
		return ec2Refusal("UnsupportedOperation", "The simulator has no other account to peer with.")
	}
	if region := q.input["PeerRegion"]; region != nil && region != q.region {
		return ec2Refusal("UnsupportedOperation", "The simulator does not support a peering connection to another Region.")
	}
	ids := [2]string{dataText(q.input["VpcId"]), dataText(q.input["PeerVpcId"])}
	if ids[0] == ids[1] {
		return invalid("A VPC cannot have a peering connection with itself.")
	}
	for i, side := range peeringSides {
		if _, err := ec2Native(tx, q.region, "VPC", ids[i], "InvalidVpcID.NotFound"); err != nil {
			return err
		}
		r.Document[side] = map[string]any{"OwnerId": q.e.cfg.Account, "Region": q.region, "VpcId": ids[i]}
	}
	others, err := q.peerings(tx)
	if err != nil {
		return err
	}
	pending := 0
	for _, other := range others {
		code, pair := peeringStatus(other), peeringVPCs(other)
		if code != peeringPending && code != peeringActive {
			continue
		}
		if pair == ids || pair == [2]string{ids[1], ids[0]} {
			return ec2Refusal("VpcPeeringConnectionAlreadyExists", "The connection %s between these VPCs already exists.", other.ID)
		}
		if code == peeringPending {
			pending++
		}
	}
	if pending >= peeringPendingLimit {
		return &fault{kind: "limit", code: "OutstandingVpcPeeringConnectionLimitExceeded", message: "A Region has at most 25 pending VPC peering connections."}
	}
	peeringBecomes(r, peeringPending, "Pending Acceptance by "+q.e.cfg.Account)
	r.Document["ExpirationTime"] = q.now().Add(peeringLifetime).UTC().Format(time.RFC3339Nano)
	return peeringCompare(tx, q.region, r)
}

// peeringCompare fails a connection between VPCs with overlapping IPv4 blocks. The
// IPv6 blocks of two VPCs never overlap.
func peeringCompare(tx *sql.Tx, region string, r *row) error {
	var blocks [2][]netip.Prefix
	for i, id := range peeringVPCs(*r) {
		vpc, _, err := cwanReadEC2(tx, region, id)
		if err != nil {
			return err
		}
		blocks[i] = vpc.Blocks
	}
	for _, block := range blocks[0] {
		if slices.ContainsFunc(blocks[1], block.Overlaps) {
			peeringBecomes(r, "failed", "Failed due to incorrect VPC-ID, Account ID, or overlapping CIDR range")
			break
		}
	}
	return nil
}

// peerings lists the connections of the Region as they are now.
func (q *request) peerings(db querier) ([]row, error) {
	rows, err := listRegion(db, ec2Model, q.region, peeringKind)
	for _, r := range rows {
		peeringAt(r.Document, q.now())
	}
	return rows, err
}

// peeringAccept needs the permission for the accepter VPC too, which only the
// connection names.
func (q *request) peeringAccept() (map[string]any, error) {
	id := dataText(q.input["VpcPeeringConnectionId"])
	known, missing := q.ec2Row(q.e.store.db, peeringKind, id)
	arns := q.ec2KindARNs("vpc-peering-connection", id)
	if missing == nil {
		arns = append(arns, q.ec2KindARNs("vpc", peeringVPCs(known)[1])...)
	}
	if err := q.plAuthorize(arns); err != nil {
		return nil, err
	}
	if missing != nil {
		return nil, missing
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.ec2Row(tx, peeringKind, id)
		if err != nil {
			return err
		}
		if err := peeringAwaits(r); err != nil {
			return err
		}
		for _, vpc := range peeringVPCs(r) {
			if peers, err := activePeers(tx, q.region, vpc); err != nil {
				return err
			} else if len(peers) >= peeringActiveLimit {
				return &fault{kind: "limit", code: "ActiveVpcPeeringConnectionPerVpcLimitExceeded", message: "The VPC " + vpc + " has 50 active peering connections."}
			}
		}
		peeringBecomes(&r, peeringActive, "Active")
		if err := peeringCompare(tx, q.region, &r); err != nil {
			return err
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		err = q.peeringShow(tx, r)
		out = q.ec2Answer(map[string]any{"VpcPeeringConnection": r.Document})
		return err
	})
	return out, err
}

// activePeers are the VPCs that a VPC has an active peering connection with.
func activePeers(db querier, region, vpc string) ([]string, error) {
	rows, err := listRegion(db, ec2Model, region, peeringKind)
	var peers []string
	for _, r := range rows {
		if pair := peeringVPCs(r); peeringStatus(r) == peeringActive && slices.Contains(pair[:], vpc) {
			peers = append(peers, peeringOther(pair, vpc))
		}
	}
	return peers, err
}

func peeringOther(pair [2]string, vpc string) string {
	if pair[0] == vpc {
		return pair[1]
	}
	return pair[0]
}

// peeringShow completes the stored document for an answer: "CIDR block information
// is only returned when describing an active VPC peering connection". The blocks
// belong to the VPCs, which can get others at any time.
func (q *request) peeringShow(db querier, r row) error {
	r.Document["Tags"] = q.renderTags("TagList", r.Tags)
	if peeringStatus(r) != peeringActive {
		return nil
	}
	for i, id := range peeringVPCs(r) {
		vpc, _, err := cwanReadEC2(db, q.region, id)
		if err != nil {
			return err
		}
		extended, err := EC2VPCIPv6Blocks(db, q.region, id)
		if err != nil {
			return err
		}
		info := r.Document[peeringSides[i]].(map[string]any)
		info["CidrBlock"], info["PeeringOptions"] = vpc.CIDR, map[string]any{"AllowDnsResolutionFromRemoteVpc": false}
		info["CidrBlockSet"] = blockItems("CidrBlock", vpc.Blocks)
		if len(extended) > 0 {
			info["Ipv6CidrBlockSet"] = blockItems("Ipv6CidrBlock", extended)
		}
	}
	return nil
}

func blockItems(member string, blocks []netip.Prefix) []any {
	items := make([]any, len(blocks))
	for i, block := range blocks {
		items[i] = map[string]any{member: block.String()}
	}
	return items
}

func (q *request) peeringDescribe() (map[string]any, error) {
	rows, err := q.ec2NamedRows("VpcPeeringConnectionId")
	if err != nil {
		return nil, err
	}
	err = q.readTogether(func(tx *sql.Tx) error {
		for _, r := range rows {
			if err := q.peeringShow(tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ec2Page("VpcPeeringConnections", rows)
}

// forgetPeerings removes the connections of a VPC that is deleted. The routes of
// the other VPC to them stay, as blackhole.
func forgetPeerings(tx *sql.Tx, region, vpc string) error {
	rows, err := listRegion(tx, ec2Model, region, peeringKind)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if pair := peeringVPCs(r); slices.Contains(pair[:], vpc) {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return nil
}
