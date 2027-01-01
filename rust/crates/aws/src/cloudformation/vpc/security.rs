//! CloudFormation security groups keep an ordered snapshot of their ingress
//! in the network row. A stack may spell out only the default IPv4 egress.
use super::{Error, Network, Record, Resource, Result, Value, internal, tags};
use serde::{Deserialize, Serialize, Serializer, ser::SerializeSeq};
use std::net::Ipv4Addr;
pub(crate) const KIND: &str = "AWS::EC2::SecurityGroup";
const EGRESS: &str = "a local security group filters no outbound traffic: SecurityGroupEgress can only be the default rule, protocol -1 to 0.0.0.0/0";

#[derive(Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Rule {
    protocol: String,
    from_port: i64,
    to_port: i64,
    #[serde(rename = "CIDR")]
    cidr: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    group: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    description: String,
}

// Validate persisted values before any network writer serializes the row.
pub(crate) fn deserialize_ingress<'de, D: serde::Deserializer<'de>>(
    d: D,
) -> std::result::Result<Option<Vec<Value>>, D::Error> {
    let rules = Option::<Vec<Value>>::deserialize(d)?;
    for item in rules.iter().flatten() {
        Rule::deserialize(item).map_err(serde::de::Error::custom)?;
    }
    Ok(rules)
}

// EC2IngressRule is a Go struct, not an alphabetically ordered JSON map.
// Native groups have null ingress, stack groups with no rules have [].
pub(crate) fn serialize_ingress<S: Serializer>(
    v: &Option<Vec<Value>>,
    s: S,
) -> std::result::Result<S::Ok, S::Error> {
    let Some(rules) = v else {
        return s.serialize_none();
    };
    let mut seq = s.serialize_seq(Some(rules.len()))?;
    for item in rules {
        let rule = Rule::deserialize(item).map_err(serde::ser::Error::custom)?;
        seq.serialize_element(&rule)?;
    }
    seq.end()
}

fn default_egress(raw: &Value) -> Result<()> {
    if raw.is_null() {
        return Ok(());
    }
    let ok = raw.as_array().is_some_and(|items| {
        let [rule] = items.as_slice() else {
            return false;
        };
        (rule["IpProtocol"] == "-1" || rule["IpProtocol"] == -1)
            && rule["CidrIp"] == "0.0.0.0/0"
            && rule.as_object().is_some_and(|m| {
                m.iter().all(|(k, v)| match k.as_str() {
                    "IpProtocol" | "CidrIp" => true,
                    "Description" => v.is_string(),
                    _ => false,
                })
            })
    });
    if ok {
        Ok(())
    } else {
        Err(Error::validation(EGRESS))
    }
}

fn cidr(raw: &Value) -> Result<String> {
    let s = raw
        .as_str()
        .ok_or_else(|| Error::validation("CIDR must be a string"))?;
    let bad = || Error::validation("unsupported IPv4 CIDR");
    let (ip, bits) = s.split_once('/').ok_or_else(bad)?;
    let ip = ip.parse::<Ipv4Addr>().map_err(|_| bad())?;
    let n = bits.parse::<u32>().map_err(|_| bad())?;
    if n > 32 || n.to_string() != bits {
        return Err(bad());
    }
    let mask = u32::MAX.checked_shl(32 - n).unwrap_or_default();
    Ok(format!("{}/{n}", Ipv4Addr::from(ip.to_bits() & mask)))
}

fn printable(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        Value::Null => "<nil>".into(),
        Value::Array(a) => format!(
            "[{}]",
            a.iter().map(printable).collect::<Vec<_>>().join(" ")
        ),
        Value::Object(m) => format!(
            "map[{}]",
            m.iter()
                .map(|(k, v)| format!("{k}:{}", printable(v)))
                .collect::<Vec<_>>()
                .join(" ")
        ),
        _ => v.to_string(),
    }
}

// Match strconv.Quote on malformed integer input in validation responses.
fn quote_port(s: &str) -> String {
    use std::{fmt::Write, sync::LazyLock};
    static PRINT: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"[\pL\pM\pN\pP\pS]").expect("printable Unicode categories")
    });
    let mut out = String::from("\"");
    for c in s.chars() {
        match c {
            '"' | '\\' => {
                out.push('\\');
                out.push(c);
            }
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\x0b' => out.push_str("\\v"),
            '\0'..='\x1f' | '\x7f' => {
                let _ = write!(out, "\\x{:02x}", c as u32);
            }
            _ if c.is_ascii() || PRINT.is_match(c.encode_utf8(&mut [0; 4])) => out.push(c),
            _ if c as u32 <= 0xffff => {
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            _ => {
                let _ = write!(out, "\\U{:08x}", c as u32);
            }
        }
    }
    out.push('"');
    out
}

#[test]
fn invalid_port_format() {
    assert_eq!(quote_port("日\x07\x01\u{00a0}"), r#""日\a\x01\u00a0""#);
}
fn ingress(item: &Value) -> Result<Rule> {
    for key in item.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            key.as_str(),
            "IpProtocol"
                | "FromPort"
                | "ToPort"
                | "CidrIp"
                | "SourceSecurityGroupId"
                | "Description"
        ) {
            return Err(Error::validation(format!(
                "unsupported ingress field {key}"
            )));
        }
    }
    if !matches!(item["IpProtocol"].as_str(), Some("tcp" | "6")) {
        return Err(Error::validation("only bounded TCP ingress is supported"));
    }
    let from = printable(&item["FromPort"]);
    let from_port = from.parse::<i64>().map_err(|err| {
        use std::num::IntErrorKind;
        let reason = if matches!(
            err.kind(),
            IntErrorKind::PosOverflow | IntErrorKind::NegOverflow
        ) {
            "value out of range"
        } else {
            "invalid syntax"
        };
        Error::validation(format!(
            "strconv.Atoi: parsing {}: {reason}",
            quote_port(&from)
        ))
    })?;
    let to_port = printable(&item["ToPort"])
        .parse::<i64>()
        .ok()
        .filter(|to| from_port >= 1 && *to >= from_port && *to <= 65535)
        .ok_or_else(|| Error::validation("invalid TCP port range"))?;
    let mut rule = Rule {
        protocol: "tcp".into(),
        from_port,
        to_port,
        ..Default::default()
    };
    if let Some(group) = item.get("SourceSecurityGroupId") {
        rule.group = group
            .as_str()
            .filter(|s| {
                item.get("CidrIp").is_none()
                    && s.strip_prefix("sg-").is_some_and(|id| {
                        matches!(id.len(), 8 | 17)
                            && id
                                .bytes()
                                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
                    })
            })
            .ok_or_else(|| {
                Error::validation(
                    "an ingress rule needs either CidrIp or the ID of a SourceSecurityGroupId",
                )
            })?
            .into();
    } else {
        rule.cidr = cidr(&item["CidrIp"])?;
    }
    if let Some(v) = item.get("Description") {
        rule.description = v
            .as_str()
            .filter(|s| s.len() <= 255 && crate::ec2::tags::xml(s))
            .ok_or_else(|| Error::validation("invalid ingress description"))?
            .into();
    }
    Ok(rule)
}

pub(crate) fn compile(stack: &Record, member: &Resource) -> Result<Network> {
    let p = &member.properties;
    for key in p.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            key.as_str(),
            "VpcId" | "GroupDescription" | "SecurityGroupIngress" | "SecurityGroupEgress" | "Tags"
        ) {
            return Err(Error::validation(format!(
                "unsupported {KIND} property {key}"
            )));
        }
    }
    let mut group = Network::default();
    group.tags = Some(tags(&p["Tags"])?);
    group.vpc_id = p["VpcId"]
        .as_str()
        .filter(|s| (1..=128).contains(&s.len()))
        .ok_or_else(|| Error::validation("VpcId requires a bounded ID"))?
        .into();
    group.description = p["GroupDescription"]
        .as_str()
        .filter(|s| (1..=255).contains(&s.len()))
        .ok_or_else(|| Error::validation("invalid security group description"))?
        .into();
    default_egress(&p["SecurityGroupEgress"])?;
    let items = match &p["SecurityGroupIngress"] {
        Value::Null => &[][..],
        Value::Array(list) if list.len() <= 60 => list.as_slice(),
        _ => return Err(Error::validation("invalid ingress rules")),
    };
    let mut rules = Vec::with_capacity(items.len());
    for item in items {
        rules.push(serde_json::to_value(ingress(item)?).map_err(|_| internal())?);
    }
    group.ingress = Some(rules);
    let digest = crate::sdk::digest_text(format!("{}\0{}", stack.id, member.logical_id).as_bytes());
    group.id = format!("sg-{}", &digest[..17]);
    group.kind = KIND.into();
    group.stack_id.clone_from(&stack.id);
    group.region.clone_from(&stack.region);
    group.revision = 1;
    Ok(group)
}

// The caller supplies previously created rows from the same transaction.
pub(super) fn connect(row: &Network, existing: &[Network]) -> Result<()> {
    let parent = |id: &str, kind: &str| {
        existing
            .iter()
            .find(|p| {
                p.id == id && p.kind == kind && p.stack_id == row.stack_id && p.region == row.region
            })
            .ok_or_else(internal)
    };
    parent(&row.vpc_id, super::KIND)?;
    for rule in row.ingress.iter().flatten() {
        if let Some(source) = rule["Group"].as_str().filter(|s| !s.is_empty())
            && parent(source, KIND)?.vpc_id != row.vpc_id
        {
            return Err(internal());
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    fn fixture() -> (Record, Resource) {
        let record = Record {
            id: "stack-a".into(),
            name: "network".into(),
            region: "us-east-1".into(),
            ..Default::default()
        };
        let member = Resource {
            kind: KIND.into(),
            logical_id: "Network".into(),
            physical_id: "sg-0e75d20602adda89c".into(),
            properties: json!({
            "GroupDescription":"web",
            "VpcId":"vpc-12345678",
            "SecurityGroupEgress":[{"IpProtocol":"-1","CidrIp":"0.0.0.0/0"}],
            "SecurityGroupIngress":[
                {"IpProtocol":"6","FromPort":"80","ToPort":"80","CidrIp":"10.0.0.1/16"},
                {"IpProtocol":"tcp","FromPort":443,"ToPort":443,"SourceSecurityGroupId":"sg-12345678","Description":"peer"}
            ]}),
            ..Default::default()
        };
        (record, member)
    }
    #[test]
    fn ordered_rules_and_same_stack_sources() -> Result<()> {
        let (stack, member) = fixture();
        let row = compile(&stack, &member)?;
        assert_eq!(row.id, member.physical_id);
        let document = crate::parameters::wire::encode(&row);
        assert!(document.contains(r#""Ingress":[{"Protocol":"tcp","FromPort":80,"ToPort":80,"CIDR":"10.0.0.0/16"},{"Protocol":"tcp","FromPort":443,"ToPort":443,"CIDR":"","Group":"sg-12345678","Description":"peer"}]"#));
        let mut vpc = Network::default();
        vpc.kind = super::super::KIND.into();
        vpc.id = row.vpc_id.clone();
        vpc.stack_id.clone_from(&stack.id);
        vpc.region.clone_from(&stack.region);
        assert!(connect(&row, std::slice::from_ref(&vpc)).is_err());
        let mut peer = compile(&stack, &member)?;
        peer.id = "sg-12345678".into();
        let mut prior = [vpc, peer];
        connect(&row, &prior)?;
        prior[1].vpc_id = "vpc-87654321".into();
        assert!(connect(&row, &prior).is_err());
        prior[1].vpc_id.clone_from(&row.vpc_id);
        prior[1].stack_id = "stack-b".into();
        assert!(connect(&row, &prior).is_err());
        Ok(())
    }
    #[test]
    fn only_bounded_tcp_and_default_egress() -> Result<()> {
        let (stack, mut member) = fixture();
        for field in ["SecurityGroupIngress", "SecurityGroupEgress"] {
            member.properties[field] = Value::Null;
        }
        assert_eq!(compile(&stack, &member)?.ingress, Some(vec![]));
        member.properties["SecurityGroupEgress"] = json!([]);
        assert_eq!(compile(&stack, &member).unwrap_err().1, EGRESS);
        member.properties["SecurityGroupEgress"] = Value::Null;
        for (key, value, message) in [
            (
                "FromPort",
                json!("a"),
                "strconv.Atoi: parsing \"a\": invalid syntax",
            ),
            ("ToPort", json!(65536), "invalid TCP port range"),
            (
                "IpProtocol",
                json!("udp"),
                "only bounded TCP ingress is supported",
            ),
            ("Description", json!("\0"), "invalid ingress description"),
            ("CidrIp", json!("::/0"), "unsupported IPv4 CIDR"),
            (
                "SourceSecurityGroupId",
                json!("sg-12345678"),
                "an ingress rule needs either CidrIp or the ID of a SourceSecurityGroupId",
            ),
        ] {
            member.properties["SecurityGroupIngress"] =
                json!([{"IpProtocol":"tcp","FromPort":22,"ToPort":22,"CidrIp":"0.0.0.0/0"}]);
            member.properties["SecurityGroupIngress"][0][key] = value;
            assert_eq!(compile(&stack, &member).unwrap_err().1, message);
        }
        Ok(())
    }

    #[test]
    fn group_permissions_include_parent_ingress_and_tags() {
        use crate::ec2::gateway::stack_permissions;
        use tenka_sim_core::policy::{Identities, Policy};
        let (stack, mut member) = fixture();
        let mut db = crate::schema::test_db().unwrap();
        let mut ids = Identities::new(&mut db);
        let grant=Policy::parse(br#"{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":["ec2:CreateSecurityGroup","ec2:DeleteSecurityGroup"],"Resource":["arn:aws:ec2:us-east-1:000000000000:security-group/sg-0e75d20602adda89c","arn:aws:ec2:us-east-1:000000000000:vpc/vpc-12345678"]}}"#).unwrap();
        ids.create("network-author", &grant).unwrap();
        let policy = ids.snapshot("network-author").unwrap();
        let missing = |r: &Resource| stack_permissions(&policy, &stack, r, false).unwrap_err().1;
        assert!(missing(&member).contains("ec2:AuthorizeSecurityGroupIngress"));
        member.properties["SecurityGroupIngress"] = json!([]);
        stack_permissions(&policy, &stack, &member, false).unwrap();
        member.properties["Tags"] = json!([{"Key":"Name","Value":"web"}]);
        assert!(missing(&member).contains("ec2:CreateTags"));
        member.properties["VpcId"] = "vpc-87654321".into();
        assert!(missing(&member).contains("vpc-87654321"));
        stack_permissions(&policy, &stack, &member, true).unwrap();
    }
}
