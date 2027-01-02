//! Mutate the detached EC2 catalog, not a packet filter. The caller keeps
//! authorization, this entire operation, and DryRun rollback in one transaction.
//! See internal/aws/catalog/vpc_security_group_rules.go.
use super::*;
use crate::ec2::{
    security::{KIND, OWNER, storage},
    store::{self, NATIVE, VPC},
};
use serde_json::json;
mod catalog;
mod stack;
#[cfg(test)]
mod tests;

fn source(rule: &Permission) -> &'static str {
    if rule.source.starts_with("pl-") {
        "PrefixListId"
    } else if rule.source.starts_with("sg-") {
        "ReferencedGroupInfo"
    } else if rule.source.contains(':') {
        "CidrIpv6"
    } else {
        "CidrIpv4"
    }
}

fn same(a: &Permission, b: &Permission) -> bool {
    a.egress == b.egress
        && a.protocol == b.protocol
        && a.from == b.from
        && a.to == b.to
        && a.source == b.source
}
fn missing() -> Error {
    err(
        "InvalidPermission.NotFound",
        "The specified rule does not exist in this security group.",
    )
}
fn missing_id(id: &str) -> Error {
    let clipped = if id.len() > 256 {
        format!("{}...", String::from_utf8_lossy(&id.as_bytes()[..256]))
    } else {
        id.to_owned()
    };
    err(
        "InvalidSecurityGroupRuleId.NotFound",
        format!("The security group rule ID '{clipped}' does not exist"),
    )
}
fn document(host: &dyn Host, region: &str, group: &str, rule: &Permission) -> Result<Value> {
    // newID("hex:17:sgr-") draws one random byte per digit.
    let mut bytes = [0; 17];
    host.random(&mut bytes).map_err(|_| internal())?;
    let mut id = String::from("sgr-");
    for byte in bytes {
        id.push(b"0123456789abcdef"[(byte % 16) as usize] as char);
    }
    let mut v = json!({
        "SecurityGroupRuleId":id,
        "SecurityGroupRuleArn":format!("arn:aws:ec2:{region}:{OWNER}:security-group-rule/{id}"),
        "GroupId":group,"GroupOwnerId":OWNER,"IsEgress":rule.egress,
        "IpProtocol":rule.protocol,"FromPort":rule.from,"ToPort":rule.to
    });
    let key = source(rule);
    v[key] = if key == "ReferencedGroupInfo" {
        json!({"GroupId":rule.source,"UserId":OWNER})
    } else {
        json!(rule.source)
    };
    if !rule.description.is_empty() {
        v["Description"] = json!(rule.description);
    }
    Ok(v)
}

fn place(tx: &Transaction<'_>, region: &str, vpc: &str, group: &str) -> Result<()> {
    let found = storage::load(tx, region, group).map_err(|e| match e.code.as_str() {
        "InvalidGroup.NotFound" => err("InvalidGroup.NotFound", e.message),
        "UnsupportedOperation" => err("UnsupportedOperation", e.message),
        _ => internal(),
    })?;
    if found.network.vpc_id != vpc {
        return Err(err(
            "InvalidParameter",
            format!("The security group {group} is not in the VPC {vpc}."),
        ));
    }
    Ok(())
}

fn refer(
    tx: &Transaction<'_>,
    region: &str,
    vpc: &str,
    group: &str,
    rule: &Permission,
    arn: &str,
) -> Result<()> {
    let mut named = false;
    match source(rule) {
        "PrefixListId" => {
            if catalog::prefix(tx, region, &rule.source)?.is_none() {
                return Err(err(
                    "InvalidPrefixListID.NotFound",
                    format!("The prefix list ID '{}' does not exist", rule.source),
                ));
            }
        }
        "ReferencedGroupInfo" => {
            place(tx, region, vpc, &rule.source)?;
            named = rule.source != group;
        }
        _ => {}
    }
    tx.execute("DELETE FROM aws_ec2_endpoint_refs WHERE owner=?", [arn])?;
    if named {
        tx.execute(
            "INSERT INTO aws_ec2_endpoint_refs(owner,region,resource_id) VALUES(?,?,?)",
            params![arn, region, rule.source],
        )?;
    }
    Ok(())
}

fn fits(tx: &Transaction<'_>, region: &str, rows: &[catalog::Row]) -> Result<()> {
    // Separate ingress/egress and IPv4/IPv6. A group consumes one slot
    // in both families, a list reserves its entire declared capacity.
    let mut count = [[0i128; 2]; 2];
    for row in rows {
        let rule = &row.rule;
        let family = &mut count[usize::from(rule.egress)];
        match source(rule) {
            "CidrIpv4" => family[0] += 1,
            "CidrIpv6" => family[1] += 1,
            "ReferencedGroupInfo" => {
                family[0] += 1;
                family[1] += 1;
            }
            _ => {
                let prefix = catalog::prefix(tx, region, &rule.source)?.ok_or_else(internal)?;
                let v6 = prefix["AddressFamily"] == "IPv6";
                family[usize::from(v6)] +=
                    i128::from(prefix["MaxEntries"].as_i64().unwrap_or_default());
            }
        }
    }
    if count.iter().flatten().any(|&n| n > 60) {
        return Err(err(
            "RulesPerSecurityGroupLimitExceeded",
            "The maximum number of rules per security group has been reached: 60 for each direction and address family.",
        ));
    }
    Ok(())
}

pub(super) fn change(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    q: &Query,
) -> Result<Vec<Value>> {
    let revoke = q.action.starts_with("Revoke");
    if revoke {
        if q.rules.is_empty() == q.ids.is_empty() {
            return Err(err(
                "InvalidParameterCombination",
                "Name the rules either by IpPermissions or by SecurityGroupRuleIds.",
            ));
        }
    } else {
        if q.rules.is_empty() {
            return Err(err(
                "MissingParameter",
                "The request must contain the parameter IpPermissions.",
            ));
        }
        if q.tags.len() > 50 {
            return Err(err(
                "TagLimitExceeded",
                "At most 50 tags are supported per resource.",
            ));
        }
    }
    let group = store::read(tx, region, &q.group)
        .map_err(|_| internal())?
        .filter(|r| r.kind == KIND)
        .ok_or_else(|| {
            err(
                "InvalidGroup.NotFound",
                "The SecurityGroup does not exist in this Region.",
            )
        })?;
    if group.stack_id != NATIVE {
        if q.action == "RevokeSecurityGroupIngress" {
            return stack::revoke(tx, host, region, q, group);
        }
        return Err(err(
            "UnsupportedOperation",
            "A CloudFormation stack owns this SecurityGroup; the simulator changes only those that EC2 created.",
        ));
    }
    let vpc = &group.vpc_id;
    if store::read(tx, region, vpc)
        .map_err(|_| internal())?
        .is_none_or(|r| r.kind != VPC)
    {
        return Err(err(
            "InvalidVpcID.NotFound",
            "The VPC does not exist in this Region.",
        ));
    }
    place(tx, region, vpc, &q.group)?;
    let mut have = catalog::list(tx, region, &q.group)?;
    let mut answer = Vec::new();
    if revoke {
        for rule in &q.rules {
            let i = have
                .iter()
                .position(|r| same(&r.rule, rule))
                .ok_or_else(missing)?;
            answer.push(catalog::revoke(tx, have.remove(i))?);
        }
        for id in &q.ids {
            let i = have
                .iter()
                .position(|r| &r.id == id)
                .ok_or_else(|| missing_id(id))?;
            if have[i].rule.egress != q.action.ends_with("Egress") {
                return Err(missing());
            }
            answer.push(catalog::revoke(tx, have.remove(i))?);
        }
    } else {
        let tags: Vec<Value> = q
            .tags
            .iter()
            .map(|(k, v)| json!({"Key":k,"Value":v}))
            .collect();
        for rule in &q.rules {
            if have.iter().any(|r| same(&r.rule, rule)) {
                return Err(err(
                    "InvalidPermission.Duplicate",
                    format!(
                        "the specified rule \"peer: {}, {}, from port: {}, to port: {}, ALLOW\" already exists",
                        rule.source, rule.protocol, rule.from, rule.to
                    ),
                ));
            }
            let mut doc = document(host, region, &q.group, rule)?;
            let arn = doc["SecurityGroupRuleArn"].as_str().ok_or_else(internal)?;
            refer(tx, region, vpc, &q.group, rule, arn)?;
            have.push(catalog::insert(tx, region, q, rule, &doc)?);
            // Tags are returned inline but stored in a separate column.
            doc["Tags"] = Value::Array(tags.clone());
            answer.push(doc);
        }
    }
    fits(tx, region, &have)?;
    if !revoke {
        catalog::budget(tx)?;
    }
    Ok(answer)
}
