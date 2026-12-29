//! SG catalog rows and budgets (internal/aws/catalog/store.go). Never commit
//! here: exceeding the aggregate limit rolls back all writes and references.
use super::*;
use crate::parameters::wire::encode;

pub(super) struct Row {
    pub id: String,
    pub rule: Permission,
    arn: String,
    seq: i64,
    generation: i64,
    document: Value,
}

pub(super) fn decode(document: &str, tags: &str) -> Result<Value> {
    let v: Value = serde_json::from_str(document).map_err(|_| internal())?;
    let _: BTreeMap<String, String> = serde_json::from_str(tags).map_err(|_| internal())?;
    if !v.is_object() {
        return Err(internal());
    }
    Ok(v)
}
fn permission(doc: &Value) -> Permission {
    let source = [
        &doc["ReferencedGroupInfo"]["GroupId"],
        &doc["CidrIpv4"],
        &doc["CidrIpv6"],
        &doc["PrefixListId"],
    ]
    .into_iter()
    .filter_map(Value::as_str)
    .find(|s| !s.is_empty())
    .unwrap_or_default();
    Permission {
        egress: doc["IsEgress"] == true,
        protocol: doc["IpProtocol"].as_str().unwrap_or_default().into(),
        from: doc["FromPort"].as_i64().unwrap_or_default(),
        to: doc["ToPort"].as_i64().unwrap_or_default(),
        source: source.into(),
        description: doc["Description"].as_str().unwrap_or_default().into(),
    }
}
pub(super) fn list(tx: &Transaction<'_>, region: &str, group: &str) -> Result<Vec<Row>> {
    let mut query = tx.prepare(
        "SELECT id,arn,seq,generation,document,tags FROM aws_catalog_resources
        WHERE service='ec2' AND region=? AND kind='securityGroupRule' AND parent=? ORDER BY seq",
    )?;
    let mut rows = query.query([region, group])?;
    let mut out = Vec::new();
    while let Some(r) = rows.next()? {
        let document = decode(&r.get::<_, String>(4)?, &r.get::<_, String>(5)?)?;
        out.push(Row {
            id: r.get(0)?,
            arn: r.get(1)?,
            seq: r.get(2)?,
            generation: r.get(3)?,
            rule: permission(&document),
            document,
        });
    }
    Ok(out)
}
pub(super) fn prefix(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Option<Value>> {
    let raw:Option<(String,String)>=tx.query_row("SELECT document,tags FROM aws_catalog_resources
        WHERE service='ec2' AND region=? AND kind='prefixList' AND parent='' AND id=? ORDER BY seq LIMIT 1",
        [region,id],|r|Ok((r.get(0)?,r.get(1)?))).optional()?;
    raw.map(|(doc, tags)| decode(&doc, &tags)).transpose()
}
fn exactly_one(written: rusqlite::Result<usize>) -> Result<()> {
    match written {
        Ok(1) => Ok(()),
        Ok(_) => Err(err(
            "IncorrectState",
            "The resource changed concurrently; read it again before retrying.",
        )),
        Err(e) if e.to_string().contains("UNIQUE") => Err(err(
            "IncorrectState",
            "A resource with this identity already exists.",
        )),
        Err(e) => Err(e.into()),
    }
}

pub(super) fn insert(
    tx: &Transaction<'_>,
    region: &str,
    q: &Query,
    rule: &Permission,
    document: &Value,
) -> Result<Row> {
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_catalog_resources
        WHERE service='ec2' AND region=? AND kind='securityGroupRule' AND parent=?",
        [region, &q.group],
        |r| r.get(0),
    )?;
    if count >= 240 {
        return Err(err(
            "ResourceLimitExceeded",
            "The simulator allows at most 240 securityGroupRule resources per scope.",
        ));
    }
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    if tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        [seq.checked_add(1).ok_or_else(internal)?, seq],
    )? != 1
    {
        return Err(internal());
    }
    let raw = encode(document);
    if raw.len() > 64 << 10 {
        return Err(err(
            "ResourceLimitExceeded",
            "The resource description exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    let id = document["SecurityGroupRuleId"]
        .as_str()
        .ok_or_else(internal)?;
    let arn = document["SecurityGroupRuleArn"]
        .as_str()
        .ok_or_else(internal)?;
    exactly_one(tx.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
         VALUES('ec2',?1,'securityGroupRule',?2,?3,?3,?4,?5,?6,?7,1)",
        params![region,q.group,id,arn,raw,encode(&q.tags),seq]))?;
    Ok(Row {
        id: id.into(),
        arn: arn.into(),
        seq,
        generation: 1,
        rule: rule.clone(),
        document: document.clone(),
    })
}
pub(super) fn revoke(tx: &Transaction<'_>, mut row: Row) -> Result<Value> {
    tx.execute(
        "DELETE FROM aws_ec2_endpoint_refs WHERE owner=?",
        [&row.arn],
    )?;
    exactly_one(tx.execute("DELETE FROM aws_catalog_resources WHERE service='ec2' AND arn=? AND seq=? AND generation=?",
          params![row.arn,row.seq,row.generation]))?;
    if !row.document["ReferencedGroupInfo"]["GroupId"].is_null() {
        row.document["ReferencedGroupId"] = row.document["ReferencedGroupInfo"]["GroupId"].clone();
    }
    Ok(row.document)
}
pub(super) fn budget(tx: &Transaction<'_>) -> Result<()> {
    let total:i64=tx.query_row("SELECT
        (SELECT COALESCE(sum(length(document)+length(tags)),0) FROM aws_catalog_resources) +
        (SELECT COALESCE(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",
        [],|r|r.get(0))?;
    if total > 32 << 20 {
        return Err(err(
            "ResourceLimitExceeded",
            "The simulator catalog metadata budget is exhausted.",
        ));
    }
    Ok(())
}
