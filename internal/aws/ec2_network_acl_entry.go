package aws

import (
	"cmp"
	"context"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
)

const (
	ec2CreateNetworkACLEntry  = "CreateNetworkAclEntry"
	ec2ReplaceNetworkACLEntry = "ReplaceNetworkAclEntry"
	ec2DeleteNetworkACLEntry  = "DeleteNetworkAclEntry"
	ec2NetworkACLRuleLimit    = 20 // editable rules per direction, excluding the terminal deny
	ec2NetworkACLTerminalRule = 32767
)

type ec2NetworkACLPortRange struct {
	From int `xml:"from"`
	To   int `xml:"to"`
}

// ec2NetworkACLICMP has -1 for every type or every code.
type ec2NetworkACLICMP struct {
	Code int `xml:"code"`
	Type int `xml:"type"`
}

// Kept on the one ACL row. A missing state denotes an unmodified legacy ACL;
// no second rule table or implicit rule adoption is needed on reopen.
type nativeNetworkACLRuleState struct {
	Updates int64
	Entries []ec2NetworkACLEntry
}

func networkACLEntryParameter(action, key string) bool {
	if action == "DeleteNetworkAcl" {
		return false
	}
	switch key {
	case "RuleNumber", "Egress":
		return true
	case "Protocol", "RuleAction", "CidrBlock", "Ipv6CidrBlock", "Icmp.Type", "Icmp.Code", "PortRange.From", "PortRange.To":
		return action != ec2DeleteNetworkACLEntry
	}
	return false
}

func networkACLQueryNumber(raw string, min, max int) (int, bool) {
	if len(raw) == 0 || len(raw) > 5 {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	return n, err == nil && n >= min && n <= max && strconv.Itoa(n) == raw
}

// The caller has already rejected unknown and repeated Query fields.
func parseNetworkACLEntry(action string, fields map[string][]string) (ec2NetworkACLEntry, *ec2Failure) {
	var entry ec2NetworkACLEntry
	get := func(key string) string {
		if values := fields[key]; len(values) == 1 {
			return values[0]
		}
		return ""
	}
	if len(fields["RuleNumber"]) == 0 || len(fields["Egress"]) == 0 {
		return entry, ec2Invalid("MissingParameter", "RuleNumber and Egress are required.")
	}
	n, ok := networkACLQueryNumber(get("RuleNumber"), 1, ec2NetworkACLTerminalRule-1)
	if !ok {
		return entry, ec2Invalid("InvalidParameterValue", "RuleNumber must be an integer from 1 to 32766; terminal rules cannot be changed.")
	}
	direction := get("Egress")
	if direction != "true" && direction != "false" {
		return entry, ec2Invalid("InvalidParameterValue", "Egress must be true or false.")
	}
	entry.Rule, entry.Egress = n, direction == "true"
	if action == ec2DeleteNetworkACLEntry {
		return entry, nil
	}
	if len(fields["CidrBlock"])+len(fields["Ipv6CidrBlock"]) == 0 || len(fields["Protocol"]) == 0 || len(fields["RuleAction"]) == 0 {
		return entry, ec2Invalid("MissingParameter", "Protocol, RuleAction and either CidrBlock or Ipv6CidrBlock are required.")
	}
	entry.Protocol, entry.Action, entry.CIDR, entry.IPv6CIDR = get("Protocol"), get("RuleAction"), get("CidrBlock"), get("Ipv6CidrBlock")
	for _, block := range []*string{&entry.CIDR, &entry.IPv6CIDR} {
		if prefix, err := netip.ParsePrefix(*block); err == nil { // the check refuses any other text
			*block = prefix.Masked().String()
		}
	}
	// pair reads two numbers that are given together. A number that is out of
	// range is one that the check refuses.
	pair := func(first, second string) (int, int, bool, *ec2Failure) {
		if len(fields[first]) != len(fields[second]) {
			return 0, 0, false, ec2Invalid("MissingParameter", first+" and "+second+" are given together.")
		}
		a, firstOK := networkACLQueryNumber(get(first), -1, 65535)
		b, secondOK := networkACLQueryNumber(get(second), -1, 65535)
		if len(fields[first]) != 0 && (!firstOK || !secondOK) {
			return 0, 0, false, ec2Invalid("InvalidParameterValue", first+" and "+second+" must be integers in their range.")
		}
		return a, b, len(fields[first]) != 0, nil
	}
	if from, to, sent, failure := pair("PortRange.From", "PortRange.To"); failure != nil {
		return entry, failure
	} else if sent {
		entry.PortRange = &ec2NetworkACLPortRange{From: from, To: to}
	}
	if kind, code, sent, failure := pair("Icmp.Type", "Icmp.Code"); failure != nil {
		return entry, failure
	} else if sent {
		entry.ICMP = &ec2NetworkACLICMP{Type: kind, Code: code}
	}
	return entry, entry.check()
}

// check is the one rule for what an entry allows or denies, in a request and in
// the stored state.
// https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateNetworkAclEntry.html
func (entry ec2NetworkACLEntry) check() *ec2Failure {
	prefix, err := netip.ParsePrefix(cmp.Or(entry.CIDR, entry.IPv6CIDR))
	if (entry.CIDR == "") == (entry.IPv6CIDR == "") || err != nil || prefix.Addr().Is4() != (entry.CIDR != "") || prefix.Addr().Is4In6() {
		return ec2Invalid("InvalidParameterValue", "An entry needs an IPv4 prefix in CidrBlock or an IPv6 prefix in Ipv6CidrBlock.")
	}
	if entry.Action != "allow" && entry.Action != "deny" {
		return ec2Invalid("InvalidParameterValue", "RuleAction must be allow or deny.")
	}
	protocol, ok := networkACLQueryNumber(entry.Protocol, -1, 255)
	if !ok {
		return ec2Invalid("InvalidParameterValue", "Protocol must be -1 or a protocol number from 0 to 255.")
	}
	ports := protocol == 6 || protocol == 17
	// "ICMPv6 with an IPv4 CIDR block: traffic for all ICMP types and codes".
	icmp := protocol == 1 || protocol == 58 && entry.IPv6CIDR != ""
	switch p, i := entry.PortRange, entry.ICMP; {
	case ports && p == nil:
		return ec2Invalid("MissingParameter", "PortRange.From and PortRange.To are required for TCP and UDP.")
	case icmp && i == nil:
		return ec2Invalid("MissingParameter", "Icmp.Type and Icmp.Code are required for ICMP, and for ICMPv6 with an IPv6 block.")
	case !ports && p != nil || !icmp && i != nil:
		return ec2Invalid("UnsupportedOperation", "PortRange is only for TCP and UDP, and Icmp is only for ICMP. EC2 ignores them elsewhere; the simulator refuses them.")
	case ports && (p.From < 0 || p.From > p.To || p.To > 65535):
		return ec2Invalid("InvalidParameterValue", "PortRange must be ordered integers from 0 to 65535.")
	case icmp && (i.Type < -1 || i.Type > 255 || i.Code < -1 || i.Code > 255 || i.Type == -1 && i.Code != -1):
		return ec2Invalid("InvalidParameterValue", "An ICMP type and code are from -1 to 255, and every type has every code.")
	}
	return nil
}

func compareNetworkACLEntryKey(a, b ec2NetworkACLEntry) int {
	if a.Egress != b.Egress {
		if a.Egress {
			return 1
		}
		return -1
	}
	return cmp.Compare(a.Rule, b.Rule)
}

func sameNetworkACLEntry(a, b ec2NetworkACLEntry) bool { return reflect.DeepEqual(a, b) }

func validNativeNetworkACLRuleState(r EC2NetworkResource) bool {
	state := r.NativeACLRules
	if r.Kind != ec2NetworkACLKind || r.StackID != ec2NativeOwner || state == nil || state.Updates < 1 ||
		state.Updates != r.Revision-1 || len(state.Entries) > 2*ec2NetworkACLRuleLimit || int64(len(state.Entries)) > state.Updates {
		return false
	}
	var counts [2]int
	for i, entry := range state.Entries {
		if entry.Rule < 1 || entry.Rule >= ec2NetworkACLTerminalRule || entry.check() != nil ||
			i > 0 && compareNetworkACLEntryKey(state.Entries[i-1], entry) >= 0 {
			return false
		}
		direction := 0
		if entry.Egress {
			direction = 1
		}
		counts[direction]++
		if counts[direction] > ec2NetworkACLRuleLimit {
			return false
		}
		block := cmp.Or(entry.CIDR, entry.IPv6CIDR)
		if prefix, _ := netip.ParsePrefix(block); prefix.Masked().String() != block {
			return false
		}
	}
	return true
}

// networkACLRecordEntries adds the rules that nobody can change, which deny what
// no other rule matched. A VPC with an IPv6 block has one for each family.
func networkACLRecordEntries(state *nativeNetworkACLRuleState, ipv6 bool) []ec2NetworkACLEntry {
	var out []ec2NetworkACLEntry
	if state != nil {
		out = slices.Clone(state.Entries)
	}
	for _, egress := range []bool{false, true} {
		out = append(out, ec2NetworkACLEntry{Rule: ec2NetworkACLTerminalRule, Protocol: "-1", Action: "deny", Egress: egress, CIDR: "0.0.0.0/0"})
		if ipv6 {
			out = append(out, ec2NetworkACLEntry{Rule: ec2NetworkACLTerminalRule + 1, Protocol: "-1", Action: "deny", Egress: egress, IPv6CIDR: "::/0"})
		}
	}
	slices.SortFunc(out, compareNetworkACLEntryKey)
	return out
}

func (s *StackStore) mutateNativeNetworkACLEntry(ctx context.Context, action, region, id string, entry ec2NetworkACLEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := rejectNativeDefaultACLID(ctx, tx, region, id); err != nil {
		return err
	}
	r, err := readNativeNetworkACL(ctx, tx, region, id)
	if err != nil {
		return err
	}
	if err := validateDetachedNativeACLForWrite(ctx, tx, r); err != nil {
		return err
	}
	state := r.NativeACLRules
	if state == nil {
		state = &nativeNetworkACLRuleState{}
	}
	index, exists := slices.BinarySearchFunc(state.Entries, entry, compareNetworkACLEntryKey)
	switch action {
	case ec2CreateNetworkACLEntry:
		if exists {
			return ec2Invalid("NetworkAclEntryAlreadyExists", "That rule number already exists in this direction.")
		}
		count := 0
		for _, rule := range state.Entries {
			if rule.Egress == entry.Egress {
				count++
			}
		}
		if count >= ec2NetworkACLRuleLimit {
			return ec2Invalid("NetworkAclEntryLimitExceeded", "The local network ACL allows up to 20 editable rules per direction.")
		}
		state.Entries = slices.Insert(state.Entries, index, entry)
	case ec2ReplaceNetworkACLEntry, ec2DeleteNetworkACLEntry:
		if !exists {
			return ec2Invalid("InvalidNetworkAclEntry.NotFound", "That rule number does not exist in this direction.")
		}
		if action == ec2ReplaceNetworkACLEntry {
			if sameNetworkACLEntry(state.Entries[index], entry) {
				return tx.Commit()
			}
			state.Entries[index] = entry
		} else {
			state.Entries = slices.Delete(state.Entries, index, index+1)
		}
	default:
		return ec2Invalid("UnsupportedOperation", "Only native detached network ACL entry configuration is supported.")
	}
	if r.Revision == math.MaxInt64 {
		return errNetworkACLState
	}
	state.Updates++
	r.Revision++
	r.NativeACLRules = state
	before, err := nativeACLWriteCount(ctx, tx)
	if err != nil {
		return err
	}
	if err := networkWrite(ctx, tx, r, false); err != nil {
		return err
	}
	// networkWrite has already verified the exact re-encoded row; recheck the
	// parent and CloudFormation claim before committing any success.
	stored, err := readNativeNetworkACL(ctx, tx, region, id)
	if err != nil {
		return err
	}
	if err := validateDetachedNativeACLForWrite(ctx, tx, stored); err != nil {
		return err
	}
	if err := nativeACLRequireWriteDelta(ctx, tx, before, 1); err != nil {
		return err
	}
	return tx.Commit()
}
