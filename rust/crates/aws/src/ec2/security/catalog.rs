//! Project the persisted EC2 catalog rules. Native groups do not copy
//! their permissions into the network row. Stack-owned groups do.
use super::*;
use serde_json::Value;

#[derive(Default)]
pub(super) struct Rule {
    arn: String,
    seq: i64,
    generation: i64,
    egress: bool,
    protocol: String,
    from: i64,
    to: i64,
    source: String,
    description: String,
}

pub(super) fn rules(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Vec<Rule>> {
    let mut stmt = tx.prepare(
        "SELECT arn,seq,generation,document,tags FROM aws_catalog_resources
        WHERE service='ec2' AND region=? AND kind='securityGroupRule' AND parent=? ORDER BY seq",
    )?;
    let mut rows = stmt.query([region, id])?;
    let mut result = Vec::new();
    while let Some(row) = rows.next()? {
        let v: Value =
            serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| Failure::internal())?;
        require(v.is_object())?;
        let _: Tags =
            serde_json::from_str(&row.get::<_, String>(4)?).map_err(|_| Failure::internal())?;
        let source = [
            &v["ReferencedGroupInfo"]["GroupId"],
            &v["CidrIpv4"],
            &v["CidrIpv6"],
            &v["PrefixListId"],
        ]
        .into_iter()
        .filter_map(Value::as_str)
        .find(|s| !s.is_empty())
        .unwrap_or_default();
        result.push(Rule {
            arn: row.get(0)?,
            seq: row.get(1)?,
            generation: row.get(2)?,
            egress: v["IsEgress"] == true,
            protocol: v["IpProtocol"].as_str().unwrap_or_default().into(),
            from: v["FromPort"].as_f64().unwrap_or_default() as i64,
            to: v["ToPort"].as_f64().unwrap_or_default() as i64,
            source: source.into(),
            description: v["Description"].as_str().unwrap_or_default().into(),
        });
    }
    Ok(result)
}
pub(super) fn drop_rules(tx: &Transaction<'_>, rules: &[Rule]) -> Result<()> {
    for r in rules {
        require(tx.execute("DELETE FROM aws_catalog_resources WHERE service='ec2' AND arn=? AND seq=? AND generation=?",params![r.arn,r.seq,r.generation])?==1)?;
    }
    for r in rules {
        tx.execute("DELETE FROM aws_ec2_endpoint_refs WHERE owner=?", [&r.arn])?;
    }
    Ok(())
}
fn cidr(s: &str) -> bool {
    let Some((ip, bits)) = s.split_once('/') else {
        return false;
    };
    let (Ok(ip), Ok(n)) = (ip.parse::<std::net::Ipv4Addr>(), bits.parse::<u32>()) else {
        return false;
    };
    n <= 32 && bits == n.to_string() && ip.to_bits().trailing_zeros() >= 32 - n
}
pub(super) fn stack_rule(v: &Value) -> Result<Rule> {
    for field in ["Group", "CIDR", "Description"] {
        require(v[field].is_null() || v[field].is_string())?;
    }
    let group = v["Group"].as_str().unwrap_or_default();
    let block = v["CIDR"].as_str().unwrap_or_default();
    let description = v["Description"].as_str().unwrap_or_default();
    let from = v["FromPort"].as_i64().unwrap_or_default();
    let to = v["ToPort"].as_i64().unwrap_or_default();
    require(
        v["Protocol"] == "tcp"
            && from >= 1
            && to >= from
            && to <= 65535
            && crate::ec2::tags::xml(description)
            && ((group.is_empty() && cidr(block))
                || (block.is_empty() && query::valid_id(group, true))),
    )?;
    Ok(Rule {
        protocol: "tcp".into(),
        from,
        to,
        source: if group.is_empty() { block } else { group }.into(),
        description: description.into(),
        ..Rule::default()
    })
}

fn source(r: &Rule) -> (&'static str, &'static str) {
    if r.source.starts_with("sg-") {
        ("groups", "groupId")
    } else if r.source.starts_with("pl-") {
        ("prefixListIds", "prefixListId")
    } else if r.source.contains(':') {
        ("ipv6Ranges", "cidrIpv6")
    } else {
        ("ipRanges", "cidrIp")
    }
}
fn permission(out: &mut String, rules: &[Rule]) {
    let first = &rules[0];
    let _ = write!(
        out,
        "<item><ipProtocol>{}</ipProtocol>",
        escape(&first.protocol)
    );
    if matches!(first.protocol.as_str(), "tcp" | "udp") || first.protocol.starts_with("icmp") {
        let _ = write!(
            out,
            "<fromPort>{}</fromPort><toPort>{}</toPort>",
            first.from, first.to
        );
    }
    // encoding/xml always writes the ipRanges parent, even when empty.
    for container in ["groups", "ipRanges", "ipv6Ranges", "prefixListIds"] {
        let mut items = rules.iter().filter(|r| source(r).0 == container).peekable();
        if container != "ipRanges" && items.peek().is_none() {
            continue;
        }
        let _ = write!(out, "<{container}>");
        for r in items {
            out.push_str("<item>");
            if container == "groups" {
                let _ = write!(out, "<userId>{OWNER}</userId>");
            }
            let field = source(r).1;
            let _ = write!(out, "<{field}>{}</{field}>", escape(&r.source));
            if !r.description.is_empty() {
                let _ = write!(out, "<description>{}</description>", escape(&r.description));
            }
            out.push_str("</item>");
        }
        let _ = write!(out, "</{container}>");
    }
    out.push_str("</item>");
}
pub(super) fn permissions(out: &mut String, rules: &mut [Rule], native: bool) {
    out.push_str("<ipPermissions>");
    if !native {
        for item in rules {
            permission(out, std::slice::from_ref(item));
        }
        out.push_str("</ipPermissions>");
        return;
    }
    rules.sort_by(|a, b| {
        (a.egress, &a.protocol, a.from, a.to, &a.source).cmp(&(
            b.egress,
            &b.protocol,
            b.from,
            b.to,
            &b.source,
        ))
    });
    let mut egress = false;
    for items in rules.chunk_by(|a, b| {
        a.egress == b.egress && a.protocol == b.protocol && a.from == b.from && a.to == b.to
    }) {
        if !egress && items[0].egress {
            out.push_str("</ipPermissions><ipPermissionsEgress>");
            egress = true;
        }
        permission(out, items);
    }
    out.push_str(if egress {
        "</ipPermissionsEgress>"
    } else {
        "</ipPermissions>"
    });
}

#[test]
fn stored_ingress_rejects_non_string_fields() {
    let mut rule =
        serde_json::json!({"Protocol":"tcp","CIDR":"192.0.2.0/24","FromPort":22,"ToPort":22});
    assert!(stack_rule(&rule).is_ok());
    for field in ["Group", "Description"] {
        rule[field] = Value::from(42);
        assert!(stack_rule(&rule).is_err());
        rule[field] = Value::Null;
        assert!(stack_rule(&rule).is_ok());
    }
    rule["Group"] = Value::from("sg-12345678");
    rule["CIDR"] = Value::from(42);
    assert!(stack_rule(&rule).is_err());
}
