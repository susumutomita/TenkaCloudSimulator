use super::*;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
#[derive(Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
pub(in crate::ec2) struct Rules {
    updates: i64,
    entries: Option<Vec<Entry>>,
}
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
pub(super) struct Entry {
    rule: i64,
    protocol: String,
    action: String,
    egress: bool,
    #[serde(rename = "CIDR")]
    cidr: String,
    #[serde(rename = "IPv6CIDR", skip_serializing_if = "String::is_empty")]
    ipv6: String,
    #[serde(rename = "ICMP", skip_serializing_if = "Option::is_none")]
    icmp: Option<Icmp>,
    #[serde(skip_serializing_if = "Option::is_none")]
    port_range: Option<Ports>,
}
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
struct Icmp {
    code: i64,
    #[serde(rename = "Type")]
    kind: i64,
}
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
struct Ports {
    from: i64,
    to: i64,
}
fn number(raw: &str, min: i64, max: i64) -> Option<i64> {
    let n: i64 = raw.parse().ok()?;
    ((min..=max).contains(&n) && n.to_string() == raw).then_some(n)
}
fn masked(s: &str, v6: bool) -> Option<String> {
    let (ip, n) = s.split_once('/')?;
    let bits = number(n, 0, 128)? as u32;
    let ip = match ip.parse::<IpAddr>().ok()? {
        IpAddr::V4(v) if !v6 && bits <= 32 => IpAddr::V4(Ipv4Addr::from(
            u32::from(v) & u32::MAX.checked_shl(32 - bits).unwrap_or_default(),
        )),
        IpAddr::V6(v) if v6 => {
            let v = Ipv6Addr::from(
                u128::from(v) & u128::MAX.checked_shl(128 - bits).unwrap_or_default(),
            );
            if v.to_ipv4_mapped().is_some() {
                return None;
            }
            IpAddr::V6(v)
        }
        _ => return None,
    };
    Some(format!("{ip}/{bits}"))
}
pub(super) fn parse(action: &str, f: &Fields) -> Result<Entry> {
    let has = |k: &str| f.contains_key(k);
    let get = |k: &str| f.get(k).and_then(|v| v.first()).map_or("", String::as_str);
    if !has("RuleNumber") || !has("Egress") {
        return Err(missing("RuleNumber and Egress are required."));
    }
    let rule = number(get("RuleNumber"), 1, 32766).ok_or_else(|| {
        bad("RuleNumber must be an integer from 1 to 32766; terminal rules cannot be changed.")
    })?;
    let egress = get("Egress")
        .parse()
        .map_err(|_| bad("Egress must be true or false."))?;
    let mut e = Entry {
        rule,
        egress,
        ..Default::default()
    };
    if action == REMOVE {
        return Ok(e);
    }
    if (!has("CidrBlock") && !has("Ipv6CidrBlock")) || !has("Protocol") || !has("RuleAction") {
        return Err(missing(
            "Protocol, RuleAction and either CidrBlock or Ipv6CidrBlock are required.",
        ));
    }
    let pair = |a: &str, b: &str| -> Result<Option<(i64, i64)>> {
        if has(a) != has(b) {
            return Err(missing(&format!("{a} and {b} are given together.")));
        }
        if !has(a) {
            return Ok(None);
        }
        number(get(a), -1, 65535)
            .zip(number(get(b), -1, 65535))
            .map(Some)
            .ok_or_else(|| bad(&format!("{a} and {b} must be integers in their range.")))
    };
    e.port_range = pair("PortRange.From", "PortRange.To")?.map(|(from, to)| Ports { from, to });
    e.icmp = pair("Icmp.Type", "Icmp.Code")?.map(|(kind, code)| Icmp { kind, code });
    e.protocol = get("Protocol").into();
    e.action = get("RuleAction").into();
    let block = |s: &str, v6| masked(s, v6).unwrap_or_else(|| s.into());
    e.cidr = block(get("CidrBlock"), false);
    e.ipv6 = block(get("Ipv6CidrBlock"), true);
    e.check()?;
    Ok(e)
}
impl Entry {
    fn key(&self) -> (bool, i64) {
        (self.egress, self.rule)
    }
    fn check(&self) -> Result<()> {
        let v6 = self.cidr.is_empty();
        let block = if v6 { &self.ipv6 } else { &self.cidr };
        if v6 == self.ipv6.is_empty() || masked(block, v6).as_ref() != Some(block) {
            return Err(bad(
                "An entry needs an IPv4 prefix in CidrBlock or an IPv6 prefix in Ipv6CidrBlock.",
            ));
        }
        if !matches!(self.action.as_str(), "allow" | "deny") {
            return Err(bad("RuleAction must be allow or deny."));
        }
        let proto = number(&self.protocol, -1, 255)
            .ok_or_else(|| bad("Protocol must be -1 or a protocol number from 0 to 255."))?;
        let ports = matches!(proto, 6 | 17);
        let icmp = proto == 1 || proto == 58 && v6;
        if ports && self.port_range.is_none() {
            return Err(missing(
                "PortRange.From and PortRange.To are required for TCP and UDP.",
            ));
        }
        if icmp && self.icmp.is_none() {
            return Err(missing(
                "Icmp.Type and Icmp.Code are required for ICMP, and for ICMPv6 with an IPv6 block.",
            ));
        }
        if !ports && self.port_range.is_some() || !icmp && self.icmp.is_some() {
            return Err(unsupported(
                "PortRange is only for TCP and UDP, and Icmp is only for ICMP. EC2 ignores them elsewhere; the simulator refuses them.",
            ));
        }
        if let Some(p) = &self.port_range
            && (p.from < 0 || p.from > p.to || p.to > 65535)
        {
            return Err(bad("PortRange must be ordered integers from 0 to 65535."));
        }
        if let Some(i) = &self.icmp
            && (!(-1..=255).contains(&i.kind)
                || !(-1..=255).contains(&i.code)
                || i.kind == -1 && i.code != -1)
        {
            return Err(bad(
                "An ICMP type and code are from -1 to 255, and every type has every code.",
            ));
        }
        Ok(())
    }
    fn xml(&self, out: &mut String) {
        let _ = write!(
            out,
            "<item><ruleNumber>{}</ruleNumber><protocol>{}</protocol><ruleAction>{}</ruleAction><egress>{}</egress>",
            self.rule, self.protocol, self.action, self.egress
        );
        if !self.cidr.is_empty() {
            let _ = write!(out, "<cidrBlock>{}</cidrBlock>", self.cidr);
        }
        if !self.ipv6.is_empty() {
            let _ = write!(out, "<ipv6CidrBlock>{}</ipv6CidrBlock>", self.ipv6);
        }
        if let Some(i) = &self.icmp {
            let _ = write!(
                out,
                "<icmpTypeCode><code>{}</code><type>{}</type></icmpTypeCode>",
                i.code, i.kind
            );
        }
        if let Some(p) = &self.port_range {
            let _ = write!(
                out,
                "<portRange><from>{}</from><to>{}</to></portRange>",
                p.from, p.to
            );
        }
        out.push_str("</item>");
    }
}
pub(in crate::ec2) fn valid_rules(r: &Network) -> bool {
    let Some(s) = &r.native_acl_rules else {
        return false;
    };
    let list = s.entries.as_deref().unwrap_or_default();
    r.kind == KIND
        && r.stack_id == NATIVE
        && s.updates >= 1
        && s.updates.checked_add(1) == Some(r.revision)
        && list.len() <= 40
        && list.len() as i64 <= s.updates
        && list
            .iter()
            .all(|e| (1..32767).contains(&e.rule) && e.check().is_ok())
        && list.windows(2).all(|w| w[0].key() < w[1].key())
        && [true, false]
            .into_iter()
            .all(|b| list.iter().filter(|e| e.egress == b).count() <= 20)
}
pub(super) fn edit(r: &mut Network, q: &Query) -> Result<bool> {
    let s = r.native_acl_rules.get_or_insert_default();
    let list = s.entries.get_or_insert_default();
    let e = &q.entry;
    match (
        q.action.as_str(),
        list.binary_search_by_key(&e.key(), Entry::key),
    ) {
        (ADD, Ok(_)) => {
            return Err(Failure::invalid(
                "NetworkAclEntryAlreadyExists",
                "That rule number already exists in this direction.",
            ));
        }
        (ADD, Err(i)) => {
            if list.iter().filter(|r| r.egress == e.egress).count() >= 20 {
                return Err(Failure::invalid(
                    "NetworkAclEntryLimitExceeded",
                    "The local network ACL allows up to 20 editable rules per direction.",
                ));
            }
            list.insert(i, e.clone());
        }
        (CHANGE, Ok(i)) => {
            if list[i] == *e {
                return Ok(false);
            }
            list[i].clone_from(e);
        }
        (REMOVE, Ok(i)) => {
            list.remove(i);
        }
        _ => {
            return Err(Failure::invalid(
                "InvalidNetworkAclEntry.NotFound",
                "That rule number does not exist in this direction.",
            ));
        }
    }
    r.revision = r.revision.checked_add(1).ok_or_else(Failure::internal)?;
    s.updates = r.revision - 1;
    Ok(true)
}
pub(super) fn xml(out: &mut String, rules: Option<&Rules>, default: bool, ipv6: bool) {
    out.push_str("<entrySet>");
    for egress in [false, true] {
        let builtin = |rule: i64, action: &str, v6: bool| Entry {
            rule,
            action: action.into(),
            protocol: "-1".into(),
            egress,
            cidr: if v6 { "" } else { "0.0.0.0/0" }.into(),
            ipv6: if v6 { "::/0" } else { "" }.into(),
            ..Default::default()
        };
        if default {
            builtin(100, "allow", false).xml(out);
            if ipv6 {
                builtin(101, "allow", true).xml(out);
            }
        }
        if let Some(list) = rules.and_then(|s| s.entries.as_ref()) {
            for e in list.iter().filter(|e| e.egress == egress) {
                e.xml(out);
            }
        }
        builtin(32767, "deny", false).xml(out);
        if ipv6 {
            builtin(32768, "deny", true).xml(out);
        }
    }
    out.push_str("</entrySet>");
}
