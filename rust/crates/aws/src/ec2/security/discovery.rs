use super::{storage::Group, *};
use crate::{cfn::records::Record, ec2::tags::xml};

fn stacks(tx: &Transaction<'_>, region: &str) -> Result<Vec<Group>> {
    let mut stmt=tx.prepare("SELECT o.physical_id,o.stack_id,s.document FROM aws_cfn_ownership o
        JOIN aws_cfn_stacks s ON s.id=o.stack_id WHERE o.namespace=? AND o.kind=? AND s.region=? ORDER BY o.physical_id LIMIT 1001")?;
    let mut rows = stmt.query(params![format!("ec2-network:{region}"), KIND, region])?;
    let mut groups = Vec::new();
    while let Some(row) = rows.next()? {
        require(groups.len() < LIMIT)?;
        let id: String = row.get(0)?;
        let stack: String = row.get(1)?;
        let record: Record =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| Failure::internal())?;
        require(record.id == stack && record.region == region)?;
        let mut declarations = record
            .resources
            .iter()
            .filter(|r| r.kind == KIND && r.physical_id == id);
        let props = &declarations
            .next()
            .ok_or_else(Failure::internal)?
            .properties;
        require(declarations.next().is_none())?;
        let g = store::load(tx, region, &id)?;
        require(
            g.kind == KIND
                && g.stack_id == stack
                && props["VpcId"] == g.vpc_id
                && props["GroupDescription"] == g.description
                && (1..=255).contains(&g.description.len())
                && xml(&id)
                && xml(&g.vpc_id)
                && xml(&g.description)
                && g.ingress.as_ref().is_none_or(|rs| rs.len() <= 60)
                && g.tags
                    .as_ref()
                    .is_none_or(|t| t.len() <= 50 && t.iter().all(|(k, v)| xml(k) && xml(v))),
        )?;
        let parent = store::load(tx, region, &g.vpc_id)?;
        require(
            parent.kind == VPC
                && parent.stack_id == stack
                && storage::owner(tx, region, VPC, &g.vpc_id)?.as_ref() == Some(&stack)
                && record
                    .resources
                    .iter()
                    .filter(|r| r.kind == VPC && r.physical_id == g.vpc_id)
                    .count()
                    == 1,
        )?;
        let rules = g
            .ingress
            .iter()
            .flatten()
            .map(catalog::stack_rule)
            .collect::<Result<_>>()?;
        groups.push(Group {
            network: g,
            name: String::new(),
            rules,
        });
    }
    Ok(groups)
}
fn all(tx: &Transaction<'_>, region: &str) -> Result<Vec<Group>> {
    let mut groups = stacks(tx, region)?;
    // A join would hide a missing name row or an orphan name reservation.
    let mut stmt = tx.prepare(
        "SELECT id FROM aws_ec2_network_resources WHERE region=? AND stack_id=? AND kind=?
        UNION SELECT id FROM aws_ec2_native_security_groups WHERE region=? ORDER BY id LIMIT 1001",
    )?;
    for id in stmt.query_map([region, NATIVE, KIND, region], |r| r.get::<_, String>(0))? {
        require(groups.len() < LIMIT)?;
        groups.push(storage::load(tx, region, &id?)?);
    }
    groups.sort_by(|a, b| a.network.id.cmp(&b.network.id));
    Ok(groups)
}

pub(super) fn describe(
    tx: &Transaction<'_>,
    region: &str,
    ids: &[String],
    vpcs: &[String],
) -> Result<String> {
    let mut out = String::from("<securityGroupInfo>");
    let mut found = 0;
    for mut group in all(tx, region).map_err(|_| Failure::internal())? {
        let g = group.network;
        if !ids.is_empty() && !ids.contains(&g.id) {
            continue;
        }
        found += 1;
        if !vpcs.is_empty() && !vpcs.contains(&g.vpc_id) {
            continue;
        }
        let _ = write!(
            out,
            "<item><ownerId>{OWNER}</ownerId><groupId>{}</groupId>",
            escape(&g.id)
        );
        let native = !group.name.is_empty();
        if native {
            let _ = write!(out, "<groupName>{}</groupName>", escape(&group.name));
        }
        let _ = write!(
            out,
            "<groupDescription>{}</groupDescription><vpcId>{}</vpcId>",
            escape(&g.description),
            escape(&g.vpc_id)
        );
        catalog::permissions(&mut out, &mut group.rules, native);
        tags(&mut out, g.tags.as_ref());
        if native {
            out.push_str(
                "<simulatorSecurityGroupMode>detached-config-only</simulatorSecurityGroupMode>",
            );
        }
        out.push_str("</item>");
    }
    if !ids.is_empty() && found != ids.len() {
        return Err(Failure::invalid(
            "InvalidGroup.NotFound",
            "One or more security groups do not exist in this region.",
        ));
    }
    out.push_str("</securityGroupInfo>");
    Ok(out)
}
