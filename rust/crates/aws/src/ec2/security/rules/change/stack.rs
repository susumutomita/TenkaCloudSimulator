//! A CloudFormation group's ingress has no catalog IDs. Its network row
//! records the actual post-revoke permissions, independent of the template.
use super::*;

fn check_databases(tx: &Transaction<'_>, region: &str, group: &str) -> Result<()> {
    let mut stmt = tx.prepare(
        "SELECT name,document,tags FROM aws_catalog_resources
        WHERE service='rds' AND region=? AND kind='dbInstance' ORDER BY seq",
    )?;
    let mut rows = stmt.query([region])?;
    let mut databases = Vec::new();
    while let Some(row) = rows.next()? {
        let doc = catalog::decode(&row.get::<_, String>(1)?, &row.get::<_, String>(2)?)?;
        databases.push((row.get::<_, String>(0)?, doc));
    }
    for (name, doc) in databases {
        if doc.get("SimulatorStack").is_some()
            && doc["VpcSecurityGroups"]
                .as_array()
                .is_some_and(|groups| groups.iter().any(|g| g["VpcSecurityGroupId"] == group))
        {
            return Err(err(
                "UnsupportedOperation",
                format!(
                    "The DB instance {name} uses this security group. The simulator gives its rules to the database once, when the virtual machine of the stack starts."
                ),
            ));
        }
    }
    Ok(())
}
fn matches(rule: &Permission, entry: &Value) -> bool {
    let peer = entry["Group"]
        .as_str()
        .filter(|s| !s.is_empty())
        .or_else(|| entry["CIDR"].as_str());
    !rule.egress
        && entry["Protocol"] == rule.protocol
        && entry["FromPort"] == rule.from
        && entry["ToPort"] == rule.to
        && peer == Some(rule.source.as_str())
}
pub(super) fn revoke(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    q: &Query,
    mut group: store::Network,
) -> Result<Vec<Value>> {
    if let Some(id) = q.ids.first() {
        return Err(missing_id(id));
    }
    check_databases(tx, region, &group.id)?;
    let ingress = group.ingress.as_mut().ok_or_else(missing)?;
    let mut removed = Vec::new();
    for rule in &q.rules {
        let saved = ingress
            .iter()
            .find(|entry| matches(rule, entry))
            .ok_or_else(missing)?;
        let mut original = rule.clone();
        original.description = saved["Description"].as_str().unwrap_or_default().into();
        removed.push(original);
        // A repeated template rule represents one EC2 permission.
        ingress.retain(|entry| !matches(rule, entry));
    }
    if q.dry {
        return Ok(Vec::new());
    }
    group.revision = group.revision.checked_add(1).ok_or_else(internal)?;
    store::write(tx, &group, false).map_err(|_| internal())?;
    removed
        .into_iter()
        .map(|rule| {
            let mut doc = document(host, region, &group.id, &rule)?;
            doc.as_object_mut()
                .ok_or_else(internal)?
                .remove("SecurityGroupRuleId");
            if source(&rule) == "ReferencedGroupInfo" {
                doc["ReferencedGroupId"] = Value::String(rule.source);
            }
            Ok(doc)
        })
        .collect()
}
