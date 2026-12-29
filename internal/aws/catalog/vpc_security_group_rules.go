package catalog

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The rules of the security groups that EC2 created. A rule is a record with an
// ID and tags of its own, beside the group that the native EC2 store keeps. No
// rule filters a packet.
// https://docs.aws.amazon.com/vpc/latest/userguide/security-group-rules.html
const (
	sgRuleKind = "securityGroupRule"
	// https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html#vpc-limits-security-groups
	sgRuleLimit = 60
)

var sgRuleResources = []*Resource{{
	Kind: sgRuleKind, Shape: "SecurityGroupRule", ID: "hex:17:sgr-", IDMember: "SecurityGroupRuleId",
	ARN: "arn:{partition}:ec2:{region}:{account}:security-group-rule/{id}", Missing: "InvalidSecurityGroupRuleId.NotFound",
	Limit: 4 * sgRuleLimit, TagOnCreate: "CreateTags", // of one group: two directions and two address families
}}

var sgRuleOps = []Op{
	{Name: "AuthorizeSecurityGroupIngress", Kind: Create, Resource: sgRuleKind, Handle: (*request).sgAuthorize},
	{Name: "AuthorizeSecurityGroupEgress", Kind: Create, Resource: sgRuleKind, Handle: (*request).sgAuthorize},
	{Name: "RevokeSecurityGroupIngress", Kind: Native, Handle: (*request).sgRevoke},
	{Name: "RevokeSecurityGroupEgress", Kind: Native, Handle: (*request).sgRevoke},
	{Name: "ModifySecurityGroupRules", Kind: Native, Handle: (*request).sgModify},
	{Name: "UpdateSecurityGroupRuleDescriptionsIngress", Kind: Native, Handle: (*request).sgDescribeRules},
	{Name: "UpdateSecurityGroupRuleDescriptionsEgress", Kind: Native, Handle: (*request).sgDescribeRules},
	{Name: "DescribeSecurityGroupRules", Kind: List, Resource: sgRuleKind, ListRequiresWildcard: true, Names: "SecurityGroupRuleIds", Described: true,
		Handle: (*request).sgRules, Filters: map[string]string{"group-id": "GroupId", "security-group-rule-id": "SecurityGroupRuleId"}},
}

var sgRuleBounds = []string{
	"Security group rules allow a protocol and its ports, or an ICMP type and code, for an IPv4 or IPv6 CIDR block, a customer-managed prefix list or a security group of the same VPC. They are records: no packet is filtered. Only groups that EC2 created have them. Of a CloudFormation group, only RevokeSecurityGroupIngress removes rules, and the virtual machine of its stack follows. A group has at most 60 rules for each direction and address family, where a prefix list counts as many as its MaxEntries. A new group has no egress rule, unlike in AWS. Groups are named by ID, and rules that name a group of a peered VPC are refused.",
}

// EC2SecurityGroupRule is one rule. Source is a CIDR block, a prefix list ID or a
// security group ID. ICMP keeps its type and code in From and To, and a protocol
// without ports has -1 there.
type EC2SecurityGroupRule struct {
	Egress      bool
	Protocol    string
	From, To    int64
	Source      string
	Description string
}

// sgSources are the members that hold the source in each shape of a rule: the
// stored one and those of a permission.
var sgSources = []struct{ stored, list, member string }{
	{"CidrIpv4", "IpRanges", "CidrIp"},
	{"CidrIpv6", "Ipv6Ranges", "CidrIpv6"},
	{"PrefixListId", "PrefixListIds", "PrefixListId"},
	{"ReferencedGroupInfo", "UserIdGroupPairs", "GroupId"},
}

// SourceMember names the stored member that holds the source.
func (rule EC2SecurityGroupRule) SourceMember() string {
	switch {
	case strings.HasPrefix(rule.Source, "pl-"):
		return "PrefixListId"
	case strings.HasPrefix(rule.Source, "sg-"):
		return "ReferencedGroupInfo"
	case strings.Contains(rule.Source, ":"):
		return "CidrIpv6"
	}
	return "CidrIpv4"
}

// same reports whether two rules allow the same: a description makes no other rule.
func (rule EC2SecurityGroupRule) same(other EC2SecurityGroupRule) bool {
	rule.Description, other.Description = "", ""
	return rule == other
}

func sgRuleOf(r row) EC2SecurityGroupRule {
	from, _ := int64Of(r.Document["FromPort"])
	to, _ := int64Of(r.Document["ToPort"])
	rule := EC2SecurityGroupRule{Egress: r.Document["IsEgress"] == true, Protocol: dataText(r.Document["IpProtocol"]), From: from, To: to,
		Source: dataText(lookupPath(r.Document, "ReferencedGroupInfo.GroupId")), Description: dataText(r.Document["Description"])}
	for _, source := range sgSources[:3] {
		rule.Source = cmp.Or(rule.Source, dataText(r.Document[source.stored]))
	}
	return rule
}

// write stores a rule in its row.
func (rule EC2SecurityGroupRule) write(r *row, account string) {
	for _, source := range sgSources {
		delete(r.Document, source.stored)
	}
	r.Document["IsEgress"], r.Document["IpProtocol"], r.Document["FromPort"], r.Document["ToPort"] = rule.Egress, rule.Protocol, rule.From, rule.To
	r.Document[rule.SourceMember()] = rule.Source
	if rule.SourceMember() == "ReferencedGroupInfo" {
		r.Document["ReferencedGroupInfo"] = map[string]any{"GroupId": rule.Source, "UserId": account}
	}
	if delete(r.Document, "Description"); rule.Description != "" {
		r.Document["Description"] = rule.Description
	}
}

// newSGRule is the row of a new rule. Its parent is its group.
func newSGRule(region, account, group string, rule EC2SecurityGroupRule) row {
	id := newID(sgRuleResources[0].ID, "")
	arn := "arn:aws:ec2:" + region + ":" + account + ":security-group-rule/" + id
	r := row{Service: ec2Model, Region: region, Kind: sgRuleKind, Parent: group, ID: id, Name: id, ARN: arn, Tags: map[string]string{},
		Document: map[string]any{"SecurityGroupRuleId": id, "SecurityGroupRuleArn": arn, "GroupId": group, "GroupOwnerId": account}}
	rule.write(&r, account)
	return r
}

// sgProtocols are the numbers of the protocols that have a name.
var sgProtocols = map[string]string{"6": "tcp", "17": "udp", "1": "icmp", "58": "icmpv6"}

// allow reads the protocol and ports of a permission or a rule.
func (rule *EC2SecurityGroupRule) allow(input map[string]any) error {
	name := strings.ToLower(dataText(input["IpProtocol"]))
	name = cmp.Or(sgProtocols[name], name)
	from, first := int64Of(input["FromPort"])
	to, last := int64Of(input["ToPort"])
	least, most := int64(-1), int64(255)
	switch name {
	case "":
		return ec2Refusal("MissingParameter", "Each rule must contain the parameter IpProtocol.")
	case "tcp", "udp":
		least, most = 0, 65535
	case "icmpv6":
		if !first && !last { // "if you omit the port range, traffic for all types and codes is allowed"
			from, first, to, last = -1, true, -1, true
		}
	case "icmp":
	default:
		if number, err := strconv.Atoi(name); err != nil || number < -1 || number > 255 || strconv.Itoa(number) != name {
			return invalid("Invalid value '%s' for IP protocol. Unknown protocol.", clip(name))
		}
		// "allows traffic on all ports, regardless of any port range you specify"
		from, first, to, last = -1, true, -1, true
	}
	if !first || !last {
		return invalid("Must specify both from and to ports, or an ICMP type and code, with %s.", name)
	}
	if from < least || from > most || to < least || to > most || most > 255 && from > to || from == -1 && to != -1 {
		return invalid("Invalid port range or ICMP type and code %d to %d for %s.", from, to, name)
	}
	rule.Protocol, rule.From, rule.To = name, from, to
	return nil
}

var sgDescription = regexp.MustCompile(`^[a-zA-Z0-9 ._:/()#,@\[\]+=&;{}!$*-]{0,255}$`)

// from reads the source and the description. The form of an ID is checked before.
func (rule *EC2SecurityGroupRule) from(stored string, source, description any) error {
	rule.Source, rule.Description = dataText(source), dataText(description)
	if rule.Source == "" {
		return ec2Refusal("MissingParameter", "Each source of a rule must have a CIDR block or an ID.")
	}
	if strings.HasPrefix(stored, "Cidr") {
		block, err := netip.ParsePrefix(rule.Source)
		if err != nil || block != block.Masked() || block.Addr().Is4() != (stored == "CidrIpv4") || block.Addr().Is4In6() {
			return invalid("CIDR block %s is malformed or has host bits.", clip(rule.Source))
		}
		rule.Source = block.String()
	}
	if !sgDescription.MatchString(rule.Description) {
		return invalid("The description of a rule has at most 255 characters: letters, digits, spaces and ._-:/()#,@[]+=&;{}!$*")
	}
	return nil
}

// sgPermissions reads one rule for each source of the permissions of a request.
func (q *request) sgPermissions() ([]EC2SecurityGroupRule, error) {
	var rules []EC2SecurityGroupRule
	for _, item := range erList(q.input["IpPermissions"]) {
		rule, before := EC2SecurityGroupRule{Egress: strings.HasSuffix(q.op.Name, "Egress")}, len(rules)
		if err := rule.allow(item); err != nil {
			return nil, err
		}
		for _, kind := range sgSources {
			for _, source := range erList(item[kind.list]) {
				if owner := source["UserId"]; owner != nil && owner != q.e.cfg.Account {
					return nil, ec2Refusal("InvalidGroup.NotFound", "The simulator has no security group of the account %s.", clip(dataText(owner)))
				}
				if err := ec2Accepts(source, kind.list, kind.member, "Description", "UserId"); err != nil {
					return nil, err
				}
				description := source["Description"]
				if strings.HasPrefix(q.op.Name, "Revoke") {
					description = nil // It does not select a rule.
				}
				if err := rule.from(kind.stored, source[kind.member], description); err != nil {
					return nil, err
				}
				rules = append(rules, rule)
			}
		}
		if len(rules) == before {
			return nil, ec2Refusal("MissingParameter", "Each permission must name a CIDR block, a prefix list or a security group.")
		}
	}
	return rules, nil
}

// sgStart authorizes a change of the rules of one group, as the service
// authorization reference lists it, and refuses members that have no effect.
func (q *request) sgStart(more []string, members ...string) (string, error) {
	group := dataText(q.input["GroupId"])
	if _, named := q.input["GroupName"]; named {
		return "", ec2Refusal("InvalidParameterValue", "GroupName names a group of a default VPC, which the simulator does not have; use GroupId.")
	}
	if group == "" {
		return "", ec2Refusal("MissingParameter", "The request must contain the parameter GroupId.")
	}
	found, _, err := cwanReadEC2(q.e.store.db, q.region, group)
	if err != nil {
		return "", err
	}
	if err := q.authorizeTagged("ec2:"+q.op.Name, q.ec2KindARNs("security-group", group)[0], found.Tags); err != nil {
		return "", err
	}
	if err := q.plAuthorize(more); err != nil {
		return "", err
	}
	return group, ec2Accepts(q.input, q.op.Name, append(members, "GroupId")...)
}

// sgChange runs a change of the rules of a group in one transaction. The change
// gets the rules and gives back those that the group then has.
func (q *request) sgChange(group string, change func(tx *sql.Tx, vpc string, have []row) ([]row, error)) error {
	return q.commit(func(tx *sql.Tx) error {
		network, err := q.ec2Network()
		if err != nil {
			return err
		}
		found, err := ec2Native(tx, q.region, "SecurityGroup", group, "InvalidGroup.NotFound")
		if err != nil {
			return err
		}
		if _, err := network.Place(q.ctx, tx, q.region, found.VPCID, nil, []string{group}); err != nil {
			return ec2Problem(err)
		}
		have, err := list(tx, ec2Model, q.region, sgRuleKind, group)
		if err != nil {
			return err
		}
		if have, err = change(tx, found.VPCID, have); err != nil {
			return err
		}
		if err := sgFits(tx, have, row{}); err != nil {
			return err
		}
		if strings.HasPrefix(q.op.Name, "Revoke") {
			return nil // It only makes room.
		}
		return withinBudget(tx) // The changes write their rows without this check.
	})
}

// sgFind is the place of a rule among the rules of its group, or -1.
func sgFind(have []row, rule EC2SecurityGroupRule) int {
	return slices.IndexFunc(have, func(r row) bool { return sgRuleOf(r).same(rule) })
}

// sgFindID is the place of a rule ID among the rules of a group.
func sgFindID(have []row, id string) (int, error) {
	at := slices.IndexFunc(have, func(r row) bool { return r.ID == id })
	if at < 0 {
		return at, ec2Refusal("InvalidSecurityGroupRuleId.NotFound", "The security group rule ID '%s' does not exist", clip(id))
	}
	return at, nil
}

func sgDuplicate(rule EC2SecurityGroupRule) error {
	return ec2Refusal("InvalidPermission.Duplicate", "the specified rule \"peer: %s, %s, from port: %d, to port: %d, ALLOW\" already exists", rule.Source, rule.Protocol, rule.From, rule.To)
}

// sgRefer checks what a rule names. A group that another group names cannot be
// deleted before the rule; a group that names itself can.
func (q *request) sgRefer(tx *sql.Tx, vpc string, r row) error {
	network, err := q.ec2Network()
	if err != nil {
		return err
	}
	var named []string
	switch rule := sgRuleOf(r); rule.SourceMember() {
	case "PrefixListId":
		if _, err := findBy(tx, ec2Model, q.region, prefixListKind, "", rule.Source, "id"); errors.Is(err, sql.ErrNoRows) {
			return ec2Refusal("InvalidPrefixListID.NotFound", "The prefix list ID '%s' does not exist", rule.Source)
		} else if err != nil {
			return err
		}
	case "ReferencedGroupInfo":
		if _, err := network.Place(q.ctx, tx, q.region, vpc, nil, []string{rule.Source}); err != nil {
			return ec2Problem(err)
		}
		if rule.Source != r.Parent {
			named = append(named, rule.Source)
		}
	}
	return ec2Problem(network.Refer(q.ctx, tx, r.ARN, q.region, nil, named))
}

// sgFits enforces the quota, "enforced separately for inbound and outbound rules"
// and "separately for IPv4 rules and IPv6 rules". A rule that names a group counts
// once in both families, and one that names a prefix list counts "as the maximum
// size of the prefix list". changed is a prefix list that is not stored yet.
func sgFits(tx *sql.Tx, rules []row, changed row) error {
	count := map[[2]bool]int64{}
	for _, r := range rules {
		rule := sgRuleOf(r)
		switch rule.SourceMember() {
		case "CidrIpv4":
			count[[2]bool{rule.Egress, false}]++
		case "CidrIpv6":
			count[[2]bool{rule.Egress, true}]++
		case "ReferencedGroupInfo":
			count[[2]bool{rule.Egress, false}]++
			count[[2]bool{rule.Egress, true}]++
		case "PrefixListId":
			named := changed
			if named.ID != rule.Source {
				var err error
				if named, err = findBy(tx, ec2Model, r.Region, prefixListKind, "", rule.Source, "id"); err != nil {
					return err
				}
			}
			size, _ := int64Of(named.Document["MaxEntries"])
			count[[2]bool{rule.Egress, named.Document["AddressFamily"] == ec2IPv6}] += size
		}
	}
	for _, rules := range count {
		if rules > sgRuleLimit {
			return &fault{kind: "limit", code: "RulesPerSecurityGroupLimitExceeded",
				message: fmt.Sprintf("The maximum number of rules per security group has been reached: %d for each direction and address family.", sgRuleLimit)}
		}
	}
	return nil
}

func (q *request) sgAuthorize() (map[string]any, error) {
	group, err := q.sgStart(nil, "IpPermissions", "TagSpecifications")
	if err != nil {
		return nil, err
	}
	rules, err := q.sgPermissions()
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return nil, ec2Refusal("MissingParameter", "The request must contain the parameter IpPermissions.")
	}
	tags := map[string]string{}
	if sent, ok := q.input["TagSpecifications"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["TagSpecifications"].Shape, sent)
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("ec2:CreateTags", q.ec2ARNs("security-group-rule/*")[0]); err != nil {
			return nil, err
		}
	}
	var made []any
	err = q.sgChange(group, func(tx *sql.Tx, vpc string, have []row) ([]row, error) {
		for _, rule := range rules {
			if sgFind(have, rule) >= 0 {
				return nil, sgDuplicate(rule)
			}
			r := newSGRule(q.region, q.e.cfg.Account, group, rule)
			r.Tags = tags
			if err := q.sgRefer(tx, vpc, r); err != nil {
				return nil, err
			}
			if err := admitNewResource(tx, sgRuleResources[0], &r, nil); err != nil {
				return nil, err
			}
			if err := insertUnchecked(tx, r); err != nil {
				return nil, err
			}
			have, made = append(have, r), append(made, q.sgAnswer(r))
		}
		return have, nil
	})
	return q.ec2Answer(map[string]any{"Return": true, "SecurityGroupRules": made}), err
}

func (q *request) sgAnswer(r row) map[string]any {
	r.Document["Tags"] = q.renderTags("TagList", r.Tags)
	return r.Document
}

func (q *request) sgRevoke() (map[string]any, error) {
	group, err := q.sgStart(nil, "IpPermissions", "SecurityGroupRuleIds")
	if err != nil {
		return nil, err
	}
	rules, err := q.sgPermissions()
	if err != nil {
		return nil, err
	}
	ids := crStrings(q.input["SecurityGroupRuleIds"])
	if (len(rules) == 0) == (len(ids) == 0) {
		return nil, ec2Refusal("InvalidParameterCombination", "Name the rules either by IpPermissions or by SecurityGroupRuleIds.")
	}
	if found, ok, err := cwanReadEC2(q.e.store.db, q.region, group); err != nil {
		return nil, err
	} else if ok && found.Kind == "AWS::EC2::SecurityGroup" && found.StackID != "ec2:native" && q.op.Name == "RevokeSecurityGroupIngress" {
		return q.sgRevokeOfStack(group, rules, ids)
	}
	var revoked []any
	err = q.sgChange(group, func(tx *sql.Tx, _ string, have []row) ([]row, error) {
		network, err := q.ec2Network()
		if err != nil {
			return nil, err
		}
		revoke := func(at int) error {
			r := have[at]
			if group := lookupPath(r.Document, "ReferencedGroupInfo.GroupId"); group != nil {
				r.Document["ReferencedGroupId"] = group
			}
			have, revoked = slices.Delete(have, at, at+1), append(revoked, r.Document)
			if err := network.Refer(q.ctx, tx, r.ARN, q.region, nil, nil); err != nil {
				return err
			}
			return deleteRow(tx, r)
		}
		for _, rule := range rules {
			at := sgFind(have, rule)
			if at < 0 {
				return nil, sgMissing()
			}
			if err := revoke(at); err != nil {
				return nil, err
			}
		}
		for _, id := range ids {
			at, err := sgFindID(have, id)
			if err != nil {
				return nil, err
			}
			if sgRuleOf(have[at]).Egress != strings.HasSuffix(q.op.Name, "Egress") {
				return nil, sgMissing()
			}
			if err := revoke(at); err != nil {
				return nil, err
			}
		}
		return have, nil
	})
	return q.ec2Answer(map[string]any{"Return": true, "RevokedSecurityGroupRules": revoked}), err
}

// sgRevokeOfStack removes ingress rules from a group that a CloudFormation stack
// owns. The virtual machine of the stack follows them at once. They have no IDs.
func (q *request) sgRevokeOfStack(group string, rules []EC2SecurityGroupRule, ids []string) (map[string]any, error) {
	if len(ids) > 0 {
		_, err := sgFindID(nil, ids[0])
		return nil, err
	}
	// The engine of the stack's database read its group when the machine started.
	databases, err := listRegion(q.e.store.db, "rds", q.region, StackDBInstance)
	if err != nil {
		return nil, err
	}
	for _, database := range databases {
		if _, declared := database.Document[rdsStackMember]; !declared {
			continue
		}
		for _, used := range erList(database.Document["VpcSecurityGroups"]) {
			if used["VpcSecurityGroupId"] == group {
				return nil, ec2Refusal("UnsupportedOperation", "The DB instance %s uses this security group. The simulator gives its rules to the database once, when the virtual machine of the stack starts.", database.Name)
			}
		}
	}
	network, err := q.ec2Network()
	if err != nil {
		return nil, err
	}
	if network.RevokeIngress == nil {
		return nil, ec2Refusal("UnsupportedOperation", "This simulator composition changes only the security groups that EC2 created.")
	}
	removed, err := network.RevokeIngress(q.ctx, q.region, group, rules, q.dryRun)
	if err != nil {
		return nil, ec2Problem(err)
	}
	if q.dryRun {
		return nil, ec2DryRun()
	}
	var revoked []any
	for _, rule := range removed {
		r := newSGRule(q.region, q.e.cfg.Account, group, rule)
		delete(r.Document, "SecurityGroupRuleId")
		if rule.SourceMember() == "ReferencedGroupInfo" {
			r.Document["ReferencedGroupId"] = rule.Source
		}
		revoked = append(revoked, r.Document)
	}
	return q.ec2Answer(map[string]any{"Return": true, "RevokedSecurityGroupRules": revoked}), nil
}

func sgMissing() error {
	return ec2Refusal("InvalidPermission.NotFound", "The specified rule does not exist in this security group.")
}

// sgModify replaces what rules allow. They keep their IDs, directions and tags.
func (q *request) sgModify() (map[string]any, error) {
	var named []string
	for _, item := range erList(q.input["SecurityGroupRules"]) {
		named = append(named, q.ec2KindARNs("security-group-rule", dataText(item["SecurityGroupRuleId"]))...)
		if prefixList := dataText(lookupPath(item, "SecurityGroupRule.PrefixListId")); prefixList != "" {
			named = append(named, q.ec2KindARNs("prefix-list", prefixList)...)
		}
	}
	group, err := q.sgStart(named, "SecurityGroupRules")
	if err != nil {
		return nil, err
	}
	err = q.sgChange(group, func(tx *sql.Tx, vpc string, have []row) ([]row, error) {
		changed := map[int]bool{}
		for _, item := range erList(q.input["SecurityGroupRules"]) {
			at, err := sgFindID(have, dataText(item["SecurityGroupRuleId"]))
			if err != nil {
				return nil, err
			}
			if changed[at] {
				return nil, invalid("The request changes the rule %s twice.", have[at].ID)
			}
			changed[at] = true
			wanted, _ := item["SecurityGroupRule"].(map[string]any)
			rule := EC2SecurityGroupRule{Egress: sgRuleOf(have[at]).Egress}
			if err := rule.allow(wanted); err != nil {
				return nil, err
			}
			sources := 0
			for _, member := range []string{"CidrIpv4", "CidrIpv6", "PrefixListId", "ReferencedGroupId"} {
				if source, sent := wanted[member]; sent {
					sources++
					if err := rule.from(member, source, wanted["Description"]); err != nil {
						return nil, err
					}
				}
			}
			if sources != 1 {
				return nil, invalid("Each rule needs exactly one of CidrIpv4, CidrIpv6, PrefixListId and ReferencedGroupId.")
			}
			rule.write(&have[at], q.e.cfg.Account)
			if err := q.sgRefer(tx, vpc, have[at]); err != nil {
				return nil, err
			}
			if err := updateUnchecked(tx, have[at]); err != nil {
				return nil, err
			}
		}
		for at := range changed {
			if rule := sgRuleOf(have[at]); sgFind(have[at+1:], rule) >= 0 || sgFind(have[:at], rule) >= 0 {
				return nil, sgDuplicate(rule)
			}
		}
		return have, nil
	})
	return map[string]any{"Return": true}, err
}

// sgDescribeRules sets or removes the descriptions of rules.
func (q *request) sgDescribeRules() (map[string]any, error) {
	group, err := q.sgStart(nil, "IpPermissions", "SecurityGroupRuleDescriptions")
	if err != nil {
		return nil, err
	}
	rules, err := q.sgPermissions()
	if err != nil {
		return nil, err
	}
	named := erList(q.input["SecurityGroupRuleDescriptions"])
	if (len(rules) == 0) == (len(named) == 0) {
		return nil, ec2Refusal("InvalidParameterCombination", "Name the rules either by IpPermissions or by SecurityGroupRuleDescriptions.")
	}
	err = q.sgChange(group, func(tx *sql.Tx, _ string, have []row) ([]row, error) {
		for _, item := range named {
			at, err := sgFindID(have, dataText(item["SecurityGroupRuleId"]))
			if err != nil {
				return nil, err
			}
			rule := sgRuleOf(have[at])
			if rule.Egress != strings.HasSuffix(q.op.Name, "Egress") {
				return nil, sgMissing()
			}
			if err := rule.from(rule.SourceMember(), rule.Source, item["Description"]); err != nil {
				return nil, err
			}
			rules = append(rules, rule)
		}
		for _, rule := range rules {
			at := sgFind(have, rule)
			if at < 0 {
				return nil, sgMissing()
			}
			rule.write(&have[at], q.e.cfg.Account)
			if err := updateUnchecked(tx, have[at]); err != nil {
				return nil, err
			}
			have[at].Generation++ // The request may describe the rule again.
		}
		return have, nil
	})
	return map[string]any{"Return": true}, err
}

func (q *request) sgRules() (map[string]any, error) {
	rows, err := q.ec2NamedRows("SecurityGroupRuleId")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		q.sgAnswer(r)
	}
	return q.ec2Page("SecurityGroupRules", rows)
}

// EC2SecurityGroupRules reads the rules of a security group for the native EC2
// store, in the order of their ports and sources.
func EC2SecurityGroupRules(db querier, region, group string) ([]EC2SecurityGroupRule, error) {
	rows, err := list(db, ec2Model, region, sgRuleKind, group)
	rules := make([]EC2SecurityGroupRule, len(rows))
	for i, r := range rows {
		rules[i] = sgRuleOf(r)
	}
	slices.SortFunc(rules, func(a, b EC2SecurityGroupRule) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.Source, b.Source))
	})
	return rules, err
}

// DropEC2SecurityGroupRules deletes the rules of a security group that the native
// store deletes, and returns their ARNs, which can refer to other groups.
func DropEC2SecurityGroupRules(tx *sql.Tx, region, group string) ([]string, error) {
	rows, err := list(tx, ec2Model, region, sgRuleKind, group)
	if err != nil {
		return nil, err
	}
	arns := make([]string, len(rows))
	for i, r := range rows {
		if arns[i] = r.ARN; deleteRow(tx, r) != nil {
			return nil, errNotOneRow
		}
	}
	return arns, nil
}

// sgRulesNaming lists the rules that name a prefix list.
func sgRulesNaming(db querier, region, prefixList string) ([]row, error) {
	rows, err := listRegion(db, ec2Model, region, sgRuleKind)
	return slices.DeleteFunc(rows, func(r row) bool { return r.Document["PrefixListId"] != prefixList }), err
}

// sgFitsResized checks the quota of every security group that names a prefix list
// whose MaxEntries changes.
func sgFitsResized(tx *sql.Tx, changed row) error {
	naming, err := sgRulesNaming(tx, changed.Region, changed.ID)
	if err != nil {
		return err
	}
	for _, r := range naming {
		rules, err := list(tx, ec2Model, r.Region, sgRuleKind, r.Parent)
		if err != nil {
			return err
		}
		if err := sgFits(tx, rules, changed); err != nil {
			return err
		}
	}
	return nil
}

// ec2PrefixListAssociations lists the security groups with a rule that names a
// prefix list. Nothing else of the simulator can name one.
func (q *request) ec2PrefixListAssociations() (map[string]any, error) {
	named, err := q.ec2PrefixList()
	if err != nil {
		return nil, err
	}
	rules, err := sgRulesNaming(q.e.store.db, q.region, named.ID)
	if err != nil {
		return nil, err
	}
	var groups []string
	for _, r := range rules {
		groups = append(groups, r.Parent)
	}
	slices.Sort(groups)
	rows := []row{}
	for _, group := range slices.Compact(groups) {
		rows = append(rows, row{Document: map[string]any{"ResourceId": group, "ResourceOwner": q.e.cfg.Account}})
	}
	return q.ec2Page("PrefixListAssociations", rows)
}

// adoptSecurityGroupRules moves the rules that an earlier version kept in a table
// of their own, without IDs, to the catalog. The table goes, so each rule stays in
// one place.
func (e *Engine) adoptSecurityGroupRules() error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if missing, err := ec2TableMissing(tx, "aws_ec2_native_security_group_rules"); missing || err != nil {
		return err
	}
	rows, err := tx.Query("SELECT region, group_id, egress, from_port, to_port, cidr FROM aws_ec2_native_security_group_rules")
	if err != nil {
		return err
	}
	var old []row
	for rows.Next() {
		rule := EC2SecurityGroupRule{Protocol: "tcp"}
		var region, group string
		if err := rows.Scan(&region, &group, &rule.Egress, &rule.From, &rule.To, &rule.Source); err != nil {
			return errors.Join(err, rows.Close())
		}
		old = append(old, newSGRule(region, e.cfg.Account, group, rule))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range old {
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertUnchecked(tx, r); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DROP TABLE aws_ec2_native_security_group_rules"); err != nil {
		return err
	}
	return tx.Commit()
}
