package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// efsMT is one stored mount target.
type efsMT struct {
	ID, Region, FileSystem, Subnet, VPC, Zone, IP string
	Groups                                        []string
	Seq                                           int64
}

const efsMTColumns = "id, region, file_system, subnet, vpc, zone, ip, groups, seq"

func efsScanMT(s scanner) (efsMT, error) {
	var m efsMT
	var groups string
	if err := s.Scan(&m.ID, &m.Region, &m.FileSystem, &m.Subnet, &m.VPC, &m.Zone, &m.IP, &groups, &m.Seq); err != nil {
		return m, err
	}
	if json.Unmarshal([]byte(groups), &m.Groups) != nil || len(m.Groups) == 0 {
		return m, errors.New("stored Amazon EFS mount target is invalid")
	}
	return m, nil
}

func efsMTs(db querier, query string, args ...any) ([]efsMT, error) {
	rows, err := db.Query("SELECT "+efsMTColumns+" FROM aws_efs_mount_targets WHERE "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []efsMT{}
	for rows.Next() {
		m, err := efsScanMT(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (q *request) efsDescribeMT(m efsMT) map[string]any {
	id := m.FileSystem[strings.LastIndex(m.FileSystem, "/")+1:]
	return map[string]any{
		"OwnerId": q.e.cfg.Account, "MountTargetId": m.ID, "FileSystemId": id, "SubnetId": m.Subnet,
		"LifeCycleState": "available", "IpAddress": m.IP, "AvailabilityZoneName": m.Zone, "VpcId": m.VPC,
	}
}

// efsGroups reads a SecurityGroups member: one to five distinct groups.
func efsGroups(value any) ([]string, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, efsBad("SecurityGroups is required: the native EC2 store has no default security group for the VPC.")
	}
	if len(list) == 0 {
		return nil, efsBad("SecurityGroups must name at least one security group.")
	}
	if len(list) > efsMaxSecurityGroups {
		return nil, &fault{kind: "limit", code: "SecurityGroupLimitExceeded", message: fmt.Sprintf("A mount target can have at most %d security groups.", efsMaxSecurityGroups)}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, item := range list {
		group, _ := item.(string)
		if !strings.HasPrefix(group, "sg-") || efsText("SecurityGroups", group) != nil {
			return nil, efsBad("Security group %q is not a security group ID.", group)
		}
		if seen[group] {
			return nil, efsBad("Security group %s is listed more than once.", group)
		}
		seen[group] = true
		out = append(out, group)
	}
	return out, nil
}

// efsReserved reports the five addresses AWS reserves in every subnet: the
// network address, the next three and the last one.
func efsReserved(prefix netip.Prefix, addr netip.Addr) bool {
	first := prefix.Masked().Addr()
	reserved := first
	for range 4 {
		if addr == reserved {
			return true
		}
		reserved = reserved.Next()
	}
	return addr == efsLast(prefix)
}

func efsLast(prefix netip.Prefix) netip.Addr {
	raw := prefix.Masked().Addr().As4()
	host := uint32(raw[0])<<24 | uint32(raw[1])<<16 | uint32(raw[2])<<8 | uint32(raw[3])
	host |= uint32(1)<<(32-prefix.Bits()) - 1
	return netip.AddrFrom4([4]byte{byte(host >> 24), byte(host >> 16), byte(host >> 8), byte(host)})
}

// efsAddress chooses the address of a new mount target in the subnet: the
// requested one, or the lowest address that is neither reserved nor held by
// another mount target of the subnet.
func efsAddress(cidr, requested string, used map[string]bool) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return "", errors.New("native EC2 subnet has no IPv4 CIDR block")
	}
	if requested != "" {
		addr, err := netip.ParseAddr(requested)
		if err != nil || !addr.Is4() || !prefix.Contains(addr) || efsReserved(prefix, addr) {
			return "", efsBad("IpAddress %s is not an assignable address of the subnet's CIDR block %s.", requested, cidr)
		}
		if used[addr.String()] {
			return "", &fault{kind: "conflict", code: "IpAddressInUse", message: fmt.Sprintf("IpAddress %s is already in use in the subnet.", requested)}
		}
		return addr.String(), nil
	}
	for addr := prefix.Masked().Addr(); prefix.Contains(addr); addr = addr.Next() {
		if !efsReserved(prefix, addr) && !used[addr.String()] {
			return addr.String(), nil
		}
	}
	return "", &fault{kind: "conflict", code: "NoFreeAddressesInSubnet", message: "The subnet has no free address."}
}

func efsCreateMountTarget(q *request) (map[string]any, error) {
	if t, _ := q.input["IpAddressType"].(string); t != "" && t != "IPV4_ONLY" {
		return nil, efsBad("Only the IPV4_ONLY address type is supported: native EC2 subnets have no IPv6 CIDR block.")
	}
	if _, ok := q.input["Ipv6Address"]; ok {
		return nil, efsBad("Ipv6Address is not supported: native EC2 subnets have no IPv6 CIDR block.")
	}
	subnetID, _ := q.input["SubnetId"].(string)
	requested, _ := q.input["IpAddress"].(string)
	groups, err := efsGroups(q.input["SecurityGroups"])
	if err != nil {
		return nil, err
	}
	authorized, _, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	id, err := newID("hex:17:fsmt-", "")
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system")
		if err != nil {
			return err
		}
		fs, err := efsDecodeFS(r)
		if err != nil {
			return err
		}
		subnet, err := q.efsNetwork(tx, EFSNetworkRequest{Region: q.region, SubnetID: subnetID, SecurityGroupIDs: groups})
		if err != nil {
			return err
		}
		if fs.AvailabilityZoneName != "" && subnet.AvailabilityZone != fs.AvailabilityZoneName {
			return &fault{kind: "validation", code: "AvailabilityZonesMismatch", message: fmt.Sprintf("The subnet is in %s; the One Zone file system is in %s.", subnet.AvailabilityZone, fs.AvailabilityZoneName)}
		}
		existing, err := efsMTs(tx, "file_system=?", r.ARN)
		if err != nil {
			return err
		}
		for _, m := range existing {
			switch {
			case m.VPC != subnet.VPCID:
				return &fault{kind: "conflict", code: "MountTargetConflict", message: fmt.Sprintf("The file system's mount targets are in %s; all must be in one VPC.", m.VPC)}
			case m.Zone == subnet.AvailabilityZone:
				return &fault{kind: "conflict", code: "MountTargetConflict", message: fmt.Sprintf("The file system already has mount target %s in %s.", m.ID, m.Zone)}
			}
		}
		peers, err := efsMTs(tx, "region=? AND subnet=?", q.region, subnetID)
		if err != nil {
			return err
		}
		used := map[string]bool{}
		for _, m := range peers {
			used[m.IP] = true
		}
		ip, err := efsAddress(subnet.CIDR, requested, used)
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(groups)
		m := efsMT{ID: id, Region: q.region, FileSystem: r.ARN, Subnet: subnetID, VPC: subnet.VPCID, Zone: subnet.AvailabilityZone, IP: ip, Groups: groups, Seq: seq}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_efs_mount_targets("+efsMTColumns+") VALUES(?,?,?,?,?,?,?,?,?)", m.ID, m.Region, m.FileSystem, m.Subnet, m.VPC, m.Zone, m.IP, string(raw), m.Seq)); err != nil {
			return err
		}
		out = q.efsDescribeMT(m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.efsProject(q.official.Output, out)
}

// efsMountTargetTarget resolves a mount target by ID and authorizes the
// operation on its file system's ARN. For an unknown mount target the file
// system is unknown too, and the wildcard file system ARN is evaluated.
func (q *request) efsMountTargetTarget() (efsMT, error) {
	id, _ := q.input["MountTargetId"].(string)
	m, err := efsScanMT(q.e.store.db.QueryRow("SELECT "+efsMTColumns+" FROM aws_efs_mount_targets WHERE region=? AND id=?", q.region, id))
	target := q.efsARN("file-system", "*")
	found := err == nil
	if found {
		target = m.FileSystem
	} else if !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	if err := q.authorize(target); err != nil {
		return m, err
	}
	if !found {
		return m, efsNotFound("MountTargetNotFound", "Mount target", id)
	}
	return m, nil
}

// efsSameMT re-reads an authorized mount target inside the transaction.
func efsSameMT(tx *sql.Tx, authorized efsMT) (efsMT, error) {
	m, err := efsScanMT(tx.QueryRow("SELECT "+efsMTColumns+" FROM aws_efs_mount_targets WHERE region=? AND id=?", authorized.Region, authorized.ID))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (m.FileSystem != authorized.FileSystem || m.Seq != authorized.Seq) {
		return m, efsNotFound("MountTargetNotFound", "Mount target", authorized.ID)
	}
	return m, err
}

func efsDescribeMountTargets(q *request) (map[string]any, error) {
	given := 0
	for _, member := range []string{"FileSystemId", "MountTargetId", "AccessPointId"} {
		if _, ok := q.input[member]; ok {
			given++
		}
	}
	if given != 1 {
		return nil, efsBad("Specify exactly one of FileSystemId, MountTargetId and AccessPointId.")
	}
	fsGiven, _ := q.input["FileSystemId"].(string)
	apGiven, _ := q.input["AccessPointId"].(string)
	scope := fsGiven + "\x00" + apGiven
	limit, after, err := q.efsPage("MaxItems", "Marker", efsMountTargetPage, efsMountTargetMaxPage, scope)
	if err != nil {
		return nil, err
	}
	var list []efsMT
	switch {
	case fsGiven != "" || apGiven != "":
		var arn string
		if fsGiven != "" {
			r, _, err := q.efsTarget("FileSystemId")
			if err != nil {
				return nil, err
			}
			arn = r.ARN
		} else {
			r, _, err := q.efsAccessPointTarget("AccessPointId")
			if err != nil {
				return nil, err
			}
			arn = q.efsARN("file-system", r.Parent)
		}
		if list, err = efsMTs(q.e.store.db, "file_system=? AND seq>? ORDER BY seq LIMIT ?", arn, after, limit+1); err != nil {
			return nil, err
		}
	default:
		m, err := q.efsMountTargetTarget()
		if err != nil {
			return nil, err
		}
		list, after = []efsMT{m}, 0
	}
	out := map[string]any{}
	if marker, ok := q.input["Marker"]; ok {
		out["Marker"] = marker
	}
	if len(list) > limit {
		list = list[:limit]
		out["NextMarker"] = pageToken(q.op.Name, q.region, scope, list[len(list)-1].Seq)
	}
	items := []any{}
	for _, m := range list {
		items = append(items, q.efsDescribeMT(m))
	}
	out["MountTargets"] = items
	return q.efsProject(q.official.Output, out)
}

func efsDeleteMountTarget(q *request) (map[string]any, error) {
	authorized, err := q.efsMountTargetTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := efsSameMT(tx, authorized); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_efs_mount_targets WHERE id=? AND seq=?", authorized.ID, authorized.Seq))
	})
	return map[string]any{}, err
}

func efsDescribeMountTargetSecurityGroups(q *request) (map[string]any, error) {
	m, err := q.efsMountTargetTarget()
	if err != nil {
		return nil, err
	}
	groups := make([]any, 0, len(m.Groups))
	for _, g := range m.Groups {
		groups = append(groups, g)
	}
	return q.efsProject(q.official.Output, map[string]any{"SecurityGroups": groups})
}

func efsModifyMountTargetSecurityGroups(q *request) (map[string]any, error) {
	groups, err := efsGroups(q.input["SecurityGroups"])
	if err != nil {
		return nil, err
	}
	authorized, err := q.efsMountTargetTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		m, err := efsSameMT(tx, authorized)
		if err != nil {
			return err
		}
		if _, err := q.efsNetwork(tx, EFSNetworkRequest{Region: q.region, VPCID: m.VPC, SecurityGroupIDs: groups}); err != nil {
			return err
		}
		raw, _ := json.Marshal(groups)
		return exactlyOne(tx.Exec("UPDATE aws_efs_mount_targets SET groups=? WHERE id=? AND seq=?", string(raw), m.ID, m.Seq))
	})
	return map[string]any{}, err
}
