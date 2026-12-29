use super::*;
use sha2::{Digest, Sha256};

fn require(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(Failure::internal()) }
}

fn endpoints(tx: &Transaction<'_>, region: &str, table: &str, subnet: &str) -> Result<String> {
    let t = mutation::read(tx, region, table)?;
    let n = store::read(tx, region, subnet)?
        .filter(|r| r.kind == "AWS::EC2::Subnet")
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidSubnetID.NotFound",
                "The subnet does not exist in this region.",
            )
        })?;
    if n.stack_id != NATIVE {
        return Err(unsupported(
            "CloudFormation manages this subnet; its associations are not changed here.",
        ));
    }
    crate::ec2::subnet::validate(tx, &n)?;
    if t.vpc_id != n.vpc_id {
        return Err(invalid(
            "The native route table and subnet must be in the same VPC.",
        ));
    }
    Ok(n.vpc_id)
}

pub(super) fn unclaimed(tx: &Transaction<'_>, region: &str, key: &str) -> Result<()> {
    let claimed: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership
         WHERE namespace=? AND physical_id=?)",
        params![format!("ec2-network:{region}"), key],
        |r| r.get(0),
    )?;
    require(!claimed)
}

pub(in crate::ec2) fn validate(tx: &Transaction<'_>, r: &Network) -> Result<()> {
    require(
        r.kind == KIND
            && r.stack_id == NATIVE
            && r.revision == 1
            && id(&r.id, "rtbassoc-")
            && id(&r.route_table_id, "rtb-")
            && id(&r.subnet_id, "subnet-")
            && r.vpc_id.strip_prefix("vpc-").is_some_and(|v| {
                (8..=17).contains(&v.len())
                    && v.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
            })
            && r.gateway_id.is_empty()
            && r.cidr.is_empty()
            && r.availability_zone.is_empty()
            && r.description.is_empty()
            && !r.dns_hostnames
            && !r.dns_support
            && !r.public_ip
            && !r.route_enabled
            && r.tags.as_ref().is_none_or(BTreeMap::is_empty)
            && r.ingress.as_ref().is_none_or(Vec::is_empty),
    )?;
    unclaimed(tx, &r.region, &r.id)?;
    require(endpoints(tx, &r.region, &r.route_table_id, &r.subnet_id).is_ok_and(|v| v == r.vpc_id))
}

// Include the ID namespace to detect rows mislabeled as another resource.
pub(in crate::ec2::routes) fn inventory(
    tx: &Transaction<'_>,
    region: &str,
) -> Result<Vec<Network>> {
    let mut stmt = tx.prepare(
        "SELECT id FROM aws_ec2_network_resources
        WHERE region=? AND stack_id=? AND (kind=? OR id LIKE 'rtbassoc-%')
        ORDER BY id LIMIT 1001",
    )?;
    let mut rows = Vec::new();
    let mut seen = BTreeSet::new();
    for key in stmt.query_map([region, NATIVE, KIND], |r| r.get::<_, String>(0))? {
        let r = store::load(tx, region, &key?)?;
        validate(tx, &r)?;
        require(rows.len() < 1000 && seen.insert(r.subnet_id.clone()))?;
        rows.push(r);
    }
    Ok(rows)
}

fn fresh(host: &dyn Host, region: &str, vpc: String, subnet: &str, table: &str) -> Result<Network> {
    let id = format!(
        "rtbassoc-{}",
        &tenka_sim_core::id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
    );
    Ok(Network::association(
        id,
        region.into(),
        vpc,
        subnet.into(),
        table.into(),
    ))
}

fn insert(tx: &Transaction<'_>, row: &Network, replacing: bool) -> Result<()> {
    if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    })? >= 1000
    {
        if replacing {
            return Err(Failure::internal());
        }
        return Err(Failure::invalid(
            "ResourceLimitExceeded",
            "The local network resource bound has been reached.",
        ));
    }
    validate(tx, row)?;
    require(
        !store::native_rows(tx, &row.region)?
            .iter()
            .any(|v| v.kind == KIND && v.subnet_id == row.subnet_id),
    )?;
    store::write(tx, row, true)
}

pub(super) fn associate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    table: &str,
    subnet: &str,
) -> Result<String> {
    let vpc = endpoints(tx, region, table, subnet)?;
    for r in inventory(tx, region)? {
        if r.subnet_id == subnet {
            if r.route_table_id != table {
                return Err(Failure::invalid(
                    "Resource.AlreadyAssociated",
                    "This subnet already has a different explicit route table association.",
                ));
            }
            return Ok(r.id);
        }
    }
    let row = fresh(host, region, vpc, subnet, table)?;
    unclaimed(tx, region, &row.id)?;
    insert(tx, &row, false)?;
    Ok(row.id)
}

pub(super) fn remove(tx: &Transaction<'_>, old: &Network) -> Result<()> {
    require(
        tx.execute(
            "DELETE FROM aws_ec2_network_resources
        WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=1",
            params![old.region, old.id, NATIVE, KIND],
        )? == 1,
    )?;
    require(store::read(tx, &old.region, &old.id)?.is_none())
}

// Bind all indexed fields and the exact documents, not just their XML.
fn witness(tx: &Transaction<'_>, old: &Network, next: &Network) -> Result<[u8; 32]> {
    let region = &old.region;
    let declared = store::Declarations::new(tx, region)?;
    for key in [
        &old.id,
        &next.id,
        &old.vpc_id,
        &old.subnet_id,
        &old.route_table_id,
        &next.route_table_id,
    ] {
        declared.unclaimed(tx, region, key)?;
    }
    let mut stmt = tx.prepare(
        "SELECT id,stack_id,kind,CAST(revision AS text),document
        FROM aws_ec2_network_resources WHERE region=? AND id NOT IN (?,?)
        ORDER BY id LIMIT 1001",
    )?;
    let mut rows = stmt.query([region, &old.id, &next.id])?;
    let mut digest = Sha256::new();
    let mut count = 0;
    while let Some(row) = rows.next()? {
        count += 1;
        require(count <= 1000)?;
        for i in 0..5 {
            let field = row
                .get_ref(i)?
                .as_bytes()
                .map_err(|_| Failure::internal())?;
            digest.update((field.len() as u64).to_be_bytes());
            digest.update(field);
        }
    }
    Ok(digest.finalize().into())
}
fn canonical(tx: &Transaction<'_>, row: &Network) -> Result<()> {
    let raw = crate::parameters::wire::encode(row);
    require(tx.query_row(
        "SELECT document=? FROM aws_ec2_network_resources
        WHERE region=? AND id=?",
        params![raw, row.region, row.id],
        |r| r.get(0),
    )?)
}
pub(super) fn replace(
    tx: &Transaction<'_>,
    host: &dyn Host,
    old: &Network,
    table: &str,
) -> Result<String> {
    if old.route_table_id == table {
        return Err(invalid(
            "This subnet already uses the requested route table.",
        ));
    }
    let region = &old.region;
    inventory(tx, region)?;
    canonical(tx, old)?;
    let vpc = endpoints(tx, region, table, &old.subnet_id)?;
    require(vpc == old.vpc_id)?;
    let next = fresh(host, region, vpc, &old.subnet_id, table)?;
    require(next.id != old.id && store::read(tx, region, &next.id)?.is_none())?;
    let before = witness(tx, old, &next)?;
    remove(tx, old)?;
    insert(tx, &next, true)?;
    require(store::read(tx, region, &old.id)?.is_none())?;
    canonical(tx, &next)?;
    inventory(tx, region)?;
    require(before == witness(tx, old, &next)?)?;
    Ok(next.id)
}
