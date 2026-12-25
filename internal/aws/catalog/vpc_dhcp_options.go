package catalog

import (
	"database/sql"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

const (
	dhcpOptionsKind = "dhcpOptions"
	// noDHCPOptions names no option set, in AssociateDhcpOptions and in the VPC.
	noDHCPOptions = "default"
)

const ec2DHCPSchema = `CREATE TABLE IF NOT EXISTS aws_ec2_vpc_dhcp_options(
 region TEXT NOT NULL, vpc TEXT NOT NULL, options TEXT NOT NULL, PRIMARY KEY(region, vpc));`

var dhcpOptionsResources = []*Resource{{
	Kind: dhcpOptionsKind, Shape: "DhcpOptions", ID: "hex:17:dopt-", IDMember: "DhcpOptionsId",
	ARN: "arn:{partition}:ec2:{region}:{account}:dhcp-options/{id}", Missing: "InvalidDhcpOptionsID.NotFound",
	Limit: 100, LimitCode: "ResourceLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"OwnerId": "$account"},
}}

var dhcpOptionsOps = []Op{
	{Name: "CreateDhcpOptions", Kind: Create, Resource: dhcpOptionsKind, Accept: []string{"DhcpConfigurations"},
		Record: func(q *request, _ *sql.Tx, r *row) (err error) {
			r.Document["DhcpConfigurations"], err = dhcpConfigurations(q.input["DhcpConfigurations"])
			return err
		}},
	ec2Describe("DescribeDhcpOptions", dhcpOptionsKind, "DhcpOptionsIds", map[string]string{
		"dhcp-options-id": "DhcpOptionsId", "key": "DhcpConfigurations[].Key", "owner-id": "OwnerId", "value": "DhcpConfigurations[].Values[].Value"}),
	{Name: "AssociateDhcpOptions", Kind: Native, Handle: (*request).ec2AssociateDHCPOptions},
	{Name: "DeleteDhcpOptions", Kind: Delete, Resource: dhcpOptionsKind, Lookup: "DhcpOptionsId", By: "id", CheckDelete: dhcpOptionsUnused},
}

var dhcpOptionsBounds = []string{
	"DHCP option sets are configuration of a VPC that EC2 created: no DHCP server answers an instance. A new VPC has no option set, which DescribeVpcs answers as default; AWS gives it the default set of the Region, which the simulator does not have. AssociateDhcpOptions with default removes the association. A Region has at most 100 sets, a limit of the simulator.",
}

// dhcpConfigurations checks the options by the reference of CreateDhcpOptions
// and gives them the form that DescribeDhcpOptions answers.
func dhcpConfigurations(items any) ([]any, error) {
	seen, out := map[string]bool{}, []any{}
	for _, item := range erList(items) {
		key, values := dataText(item["Key"]), []string{}
		sent, _ := item["Values"].([]any)
		for _, value := range sent {
			if key == "domain-name" {
				values = append(values, dataText(value))
				continue
			}
			for _, part := range strings.Split(dataText(value), ",") {
				values = append(values, strings.TrimSpace(part))
			}
		}
		if seen[key] || len(values) == 0 || !dhcpOptionValid(key, values) {
			return nil, invalid("The DHCP option '%s' is unknown, repeated or has an invalid value.", clip(key))
		}
		seen[key] = true
		rendered := make([]any, len(values))
		for i, value := range values {
			rendered[i] = map[string]any{"Value": value}
		}
		out = append(out, map[string]any{"Key": key, "Values": rendered})
	}
	if len(out) == 0 {
		return nil, invalid("DhcpConfigurations needs at least one option.")
	}
	return out, nil
}

func dhcpOptionValid(key string, values []string) bool {
	addresses := func(ipv4, ipv6 int) bool {
		for _, value := range values {
			address, err := netip.ParseAddr(value)
			if err != nil || address.Zone() != "" {
				return false
			}
			if address.Is4() {
				ipv4--
			} else {
				ipv6--
			}
		}
		return ipv4 >= 0 && ipv6 >= 0
	}
	switch key {
	case "domain-name":
		return len(values) == 1 && values[0] != "" && len(values[0]) <= 255
	case "domain-name-servers":
		return slices.Equal(values, []string{"AmazonProvidedDNS"}) || len(values) <= 4 && addresses(4, 4)
	case "ntp-servers":
		return addresses(4, 4)
	case "netbios-name-servers":
		return addresses(4, 0)
	case "netbios-node-type":
		return len(values) == 1 && slices.Contains([]string{"1", "2", "4", "8"}, values[0])
	case "ipv6-address-preferred-lease-time":
		seconds, err := strconv.ParseInt(values[0], 10, 64)
		return err == nil && len(values) == 1 && seconds >= 140 && seconds <= 2147483647
	}
	return false
}

func (q *request) ec2AssociateDHCPOptions() (map[string]any, error) {
	id, vpc := dataText(q.input["DhcpOptionsId"]), dataText(q.input["VpcId"])
	for _, arn := range q.ec2ARNs("dhcp-options/"+id, "vpc/"+vpc) {
		if err := q.authorizeAction("ec2:"+q.op.Name, arn); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := ec2Native(tx, q.region, "VPC", vpc, "InvalidVpcID.NotFound"); err != nil {
			return err
		}
		if id == noDHCPOptions {
			_, err := tx.Exec("DELETE FROM aws_ec2_vpc_dhcp_options WHERE region=? AND vpc=?", q.region, vpc)
			return err
		}
		if _, err := findBy(tx, ec2Model, q.region, dhcpOptionsKind, "", id, "id"); err == sql.ErrNoRows {
			return ec2Refusal("InvalidDhcpOptionsID.NotFound", "The dhcpOption ID '%s' does not exist", clip(id))
		} else if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_ec2_vpc_dhcp_options VALUES(?,?,?) ON CONFLICT(region, vpc) DO UPDATE SET options=excluded.options", q.region, vpc, id))
	})
}

func dhcpOptionsUnused(db querier, r row) error {
	var vpc string
	err := db.QueryRow("SELECT vpc FROM aws_ec2_vpc_dhcp_options WHERE region=? AND options=? ORDER BY vpc LIMIT 1", r.Region, r.ID).Scan(&vpc)
	if err == nil {
		return ec2Refusal("DependencyViolation", "The dhcpOptions '%s' has dependencies and cannot be deleted: %s uses it.", r.ID, vpc)
	}
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}

// EC2VPCOptions is the option set of each VPC of a Region that has one.
func EC2VPCOptions(db querier, region string) (map[string]string, error) {
	rows, err := db.Query("SELECT vpc, options FROM aws_ec2_vpc_dhcp_options WHERE region=?", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var vpc, options string
		if err := rows.Scan(&vpc, &options); err != nil {
			return nil, err
		}
		out[vpc] = options
	}
	return out, rows.Err()
}
