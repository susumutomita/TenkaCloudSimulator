package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// ----- members -----

type mbMember struct {
	ID, NetworkID, Name, Admin, Tags string
	Description, Logs                sql.NullString
	Seq, Created                     int64
}

const mbMemberColumns = "id,network_id,name,description,admin_username,logs,tags,created_ms,seq"

func mbScanMember(s scanner) (mbMember, error) {
	var m mbMember
	err := s.Scan(&m.ID, &m.NetworkID, &m.Name, &m.Description, &m.Admin, &m.Logs, &m.Tags, &m.Created, &m.Seq)
	return m, err
}

// mbMemberOf reads a member of the named network in the request's Region.
func (q *request) mbMemberOf(db querier, network, id string) (mbMember, error) {
	m, err := mbScanMember(db.QueryRow("SELECT "+mbMemberColumns+" FROM aws_mb_members WHERE region=? AND id=? AND network_id=?", q.region, id, network))
	if errors.Is(err, sql.ErrNoRows) {
		return m, mbNotFound("member", id)
	}
	return m, err
}

func (q *request) mbMemberSummary(m mbMember) map[string]any {
	out := map[string]any{"Id": m.ID, "Name": m.Name, "Status": "AVAILABLE", "CreationDate": mbTime(m.Created),
		"IsOwned": true, "Arn": q.mbMemberARN(m.ID)}
	if m.Description.Valid {
		out["Description"] = m.Description.String
	}
	return out
}

func (q *request) mbGetMember() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["MemberId"].(string)
	if err := q.authorize(q.mbMemberARN(id)); err != nil {
		return nil, err
	}
	m, err := q.mbMemberOf(q.e.store.db, network, id)
	if err != nil {
		return nil, err
	}
	doc := q.mbMemberSummary(m)
	delete(doc, "IsOwned")
	doc["NetworkId"] = m.NetworkID
	doc["FrameworkAttributes"] = map[string]any{"Fabric": map[string]any{"AdminUsername": m.Admin}}
	doc["KmsKeyArn"] = "AWS Owned KMS Key"
	doc["Tags"] = mbTagsOf(m.Tags)
	if logs := mbDecodeObject(m.Logs); logs != nil {
		doc["LogPublishingConfiguration"] = logs
	}
	return map[string]any{"Member": doc}, nil
}

func (q *request) mbListMembers() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	if err := q.authorize(q.mbNetworkARN(network)); err != nil {
		return nil, err
	}
	if _, err := q.mbNetwork(q.e.store.db, network); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	status, _ := q.input["Status"].(string)
	// Every member of this single-account simulator is owned by the caller.
	owned := -1
	if v, ok := q.input["IsOwned"].(bool); ok {
		owned = 0
		if v {
			owned = 1
		}
	}
	scope := mbEncode([]any{network, name, status, owned})
	query := "SELECT " + mbMemberColumns + " FROM aws_mb_members WHERE region=? AND network_id=? AND (?='' OR name=?) AND (?='' OR ?='AVAILABLE') AND (?<>0) AND seq>? ORDER BY seq LIMIT ?"
	items, token, err := q.mbPage(scope, mbMemberPage, query, []any{q.region, network, name, name, status, status, owned},
		func(rows *sql.Rows) (any, int64, error) {
			m, err := mbScanMember(rows)
			return q.mbMemberSummary(m), m.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Members": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) mbUpdateMember() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["MemberId"].(string)
	if err := q.authorize(q.mbMemberARN(id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.mbMemberOf(tx, network, id); err != nil {
			return err
		}
		logs, ok := q.input["LogPublishingConfiguration"]
		if !ok {
			return nil
		}
		return exactlyOne(tx.Exec("UPDATE aws_mb_members SET logs=? WHERE region=? AND id=?", mbEncode(logs), q.region, id))
	})
	return map[string]any{}, err
}

// DeleteMember removes the member and its nodes. The network goes with its
// last member, as the operation documents; the network's proposals and
// invitations go with it.
func (q *request) mbDeleteMember() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["MemberId"].(string)
	if err := q.authorize(q.mbMemberARN(id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.mbMemberOf(tx, network, id); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_mb_members WHERE region=? AND id=?", q.region, id)); err != nil {
			return err
		}
		var left int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_members WHERE region=? AND network_id=?", q.region, network).Scan(&left); err != nil {
			return err
		}
		if left > 0 {
			return nil
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_mb_networks WHERE region=? AND id=?", q.region, network))
	})
	return map[string]any{}, err
}

// ----- nodes -----

type mbNode struct {
	ID, NetworkID, MemberID, InstanceType, StateDB, Tags string
	Zone, Logs                                           sql.NullString
	Seq, Created                                         int64
}

const mbNodeColumns = "id,network_id,member_id,instance_type,availability_zone,state_db,logs,tags,created_ms,seq"

func mbScanNode(s scanner) (mbNode, error) {
	var n mbNode
	err := s.Scan(&n.ID, &n.NetworkID, &n.MemberID, &n.InstanceType, &n.Zone, &n.StateDB, &n.Logs, &n.Tags, &n.Created, &n.Seq)
	return n, err
}

func (q *request) mbNodeSummary(n mbNode) map[string]any {
	out := map[string]any{"Id": n.ID, "Status": "AVAILABLE", "CreationDate": mbTime(n.Created),
		"InstanceType": n.InstanceType, "Arn": q.mbNodeARN(n.ID)}
	if n.Zone.Valid {
		out["AvailabilityZone"] = n.Zone.String
	}
	return out
}

func (q *request) mbNodeOf(db querier, network, member, id string) (mbNode, error) {
	n, err := mbScanNode(db.QueryRow("SELECT "+mbNodeColumns+" FROM aws_mb_nodes WHERE region=? AND id=? AND network_id=? AND (?='' OR member_id=?)", q.region, id, network, member, member))
	if errors.Is(err, sql.ErrNoRows) {
		return n, mbNotFound("node", id)
	}
	return n, err
}

func (q *request) mbNodeOperation() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	member, _ := q.input["MemberId"].(string)
	id, _ := q.input["NodeId"].(string)
	// Hyperledger Fabric requires MemberId; UpdateNode documents it only as applicable.
	if member == "" && q.op.Name != "UpdateNode" {
		return nil, invalid("MemberId is required for a Hyperledger Fabric network.")
	}
	switch q.op.Name {
	case "CreateNode":
		if err := q.mbAuthorizeAny(q.mbMemberARN(member), q.mbNetworkARN(network)); err != nil {
			return nil, err
		}
		return q.mbCreateNode(network, member)
	case "ListNodes":
		if err := q.mbAuthorizeAny(q.mbMemberARN(member), q.mbNetworkARN(network)); err != nil {
			return nil, err
		}
		return q.mbListNodes(network, member)
	}
	if err := q.authorize(q.mbNodeARN(id)); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetNode":
		n, err := q.mbNodeOf(q.e.store.db, network, member, id)
		if err != nil {
			return nil, err
		}
		doc := q.mbNodeSummary(n)
		doc["NetworkId"], doc["MemberId"], doc["StateDB"] = n.NetworkID, n.MemberID, n.StateDB
		doc["KmsKeyArn"] = "AWS Owned KMS Key"
		doc["Tags"] = mbTagsOf(n.Tags)
		if logs := mbDecodeObject(n.Logs); logs != nil {
			doc["LogPublishingConfiguration"] = logs
		}
		return map[string]any{"Node": doc}, nil
	case "UpdateNode":
		err := q.commit(func(tx *sql.Tx) error {
			if _, err := q.mbNodeOf(tx, network, member, id); err != nil {
				return err
			}
			logs, ok := q.input["LogPublishingConfiguration"]
			if !ok {
				return nil
			}
			return exactlyOne(tx.Exec("UPDATE aws_mb_nodes SET logs=? WHERE region=? AND id=?", mbEncode(logs), q.region, id))
		})
		return map[string]any{}, err
	default: // DeleteNode
		err := q.commit(func(tx *sql.Tx) error {
			if _, err := q.mbNodeOf(tx, network, member, id); err != nil {
				return err
			}
			return exactlyOne(tx.Exec("DELETE FROM aws_mb_nodes WHERE region=? AND id=?", q.region, id))
		})
		return map[string]any{}, err
	}
}

func (q *request) mbCreateNode(network, member string) (map[string]any, error) {
	config, _ := q.input["NodeConfiguration"].(map[string]any)
	tags, err := q.mbTags("Tags")
	if err != nil {
		return nil, err
	}
	instance, _ := config["InstanceType"].(string)
	zone, hasZone := config["AvailabilityZone"].(string)
	if hasZone && !regexp.MustCompile("^"+regexp.QuoteMeta(q.region)+"[a-z]$").MatchString(zone) {
		return nil, invalid("AvailabilityZone must be an Availability Zone of %s, for example %sa.", q.region, q.region)
	}
	stateDB := "CouchDB" // documented default for Fabric 1.4 and later
	if s, ok := config["StateDB"].(string); ok {
		stateDB = s
	}
	id, err := mbNewID("nd-")
	if err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(mbService+":TagResource", q.mbNodeARN(id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if ids, replay, err := q.mbReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			var one int
			if err := tx.QueryRow("SELECT 1 FROM aws_mb_nodes WHERE region=? AND id=?", q.region, ids).Scan(&one); errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "conflict", message: "The node created with this client request token no longer exists."}
			} else if err != nil {
				return err
			}
			out = map[string]any{"NodeId": ids}
			return nil
		}
		if _, err := q.mbMemberOf(tx, network, member); err != nil {
			return err
		}
		net, err := q.mbNetwork(tx, network)
		if err != nil {
			return err
		}
		maxNodes := mbStarterNodes
		if net.Edition == "STANDARD" {
			maxNodes = mbStandardNodes
			if !slices.Contains(mbStandardTypes, instance) {
				return invalid("Standard Edition nodes use %s.", strings.Join(mbStandardTypes, ", "))
			}
		} else if instance != "bc.t3.small" && instance != "bc.t3.medium" {
			return invalid("Starter Edition nodes use bc.t3.small or bc.t3.medium.")
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_nodes WHERE region=? AND member_id=?", q.region, member).Scan(&count); err != nil {
			return err
		}
		if count >= maxNodes {
			return mbFault("limit", "ResourceLimitExceededException", "A member of a %s network can have at most %d peer nodes.", net.Edition, maxNodes)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		var az, logs any
		if hasZone {
			az = zone
		}
		if l, ok := config["LogPublishingConfiguration"]; ok {
			logs = mbEncode(l)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_nodes VALUES(?,?,?,?,?,?,?,?,?,?,?)", q.region, id, network, member, seq, instance, az, stateDB, logs, mbEncode(tags), q.now().UnixMilli())); err != nil {
			return err
		}
		if err := q.mbRemember(tx, id); err != nil {
			return err
		}
		out = map[string]any{"NodeId": id}
		return nil
	})
	return out, err
}

func (q *request) mbListNodes(network, member string) (map[string]any, error) {
	if _, err := q.mbMemberOf(q.e.store.db, network, member); err != nil {
		return nil, err
	}
	status, _ := q.input["Status"].(string)
	scope := mbEncode([]string{network, member, status})
	query := "SELECT " + mbNodeColumns + " FROM aws_mb_nodes WHERE region=? AND network_id=? AND member_id=? AND (?='' OR ?='AVAILABLE') AND seq>? ORDER BY seq LIMIT ?"
	items, token, err := q.mbPage(scope, mbNodePage, query, []any{q.region, network, member, status, status},
		func(rows *sql.Rows) (any, int64, error) {
			n, err := mbScanNode(rows)
			return q.mbNodeSummary(n), n.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Nodes": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

// ----- tags -----

// mbTagTable names the table and ARN form of a Managed Blockchain resource
// this service owns. Accessors stay generic catalog rows.
func (q *request) mbTagTarget(arn string) (table, id string, ok bool) {
	prefix := "arn:aws:managedblockchain:" + q.region + ":"
	rest, found := strings.CutPrefix(arn, prefix)
	if !found {
		return "", "", false
	}
	for _, kind := range []struct{ marker, table string }{
		{":networks/", "aws_mb_networks"}, {":nodes/", "aws_mb_nodes"}, {":members/", "aws_mb_members"},
		{":proposals/", "aws_mb_proposals"}, {":invitations/", "aws_mb_invitations"}} {
		account, tail, cut := strings.Cut(rest, kind.marker)
		want := q.e.cfg.Account
		if kind.table == "aws_mb_networks" || kind.table == "aws_mb_proposals" {
			want = ""
		}
		if cut && account == want {
			return kind.table, tail, true
		}
	}
	return "", "", false
}

// mbTagOperation serves TagResource, UntagResource and ListTagsForResource for the
// networks, members, nodes, proposals and invitations; any other ARN falls
// through to the generic code.
func mbTagOperation(q *request) (map[string]any, error) {
	arn, _ := q.input["ResourceArn"].(string)
	table, id, mine := q.mbTagTarget(arn)
	if !mine {
		if q.op.Kind == ListTags {
			return q.listTags()
		}
		return q.tag()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		var text string
		err := tx.QueryRow("SELECT tags FROM "+table+" WHERE region=? AND id=?", q.region, id).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
		}
		if err != nil {
			return err
		}
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(text), &tags); err != nil {
			return err
		}
		switch q.op.Kind {
		case ListTags:
			out = map[string]any{"Tags": mbTagsOf(text)}
			return nil
		case Tag:
			for k, v := range q.input["Tags"].(map[string]any) {
				tags[k], _ = v.(string)
			}
			if len(tags) > maxTagsPerResource {
				return &fault{kind: "tags", message: "At most 50 tags are supported per resource."}
			}
		default:
			for _, k := range q.input["TagKeys"].([]any) {
				delete(tags, k.(string))
			}
		}
		out = map[string]any{}
		return exactlyOne(tx.Exec("UPDATE "+table+" SET tags=? WHERE region=? AND id=?", mbEncode(tags), q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
