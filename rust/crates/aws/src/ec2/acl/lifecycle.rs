use super::*;
use sha2::{Digest, Sha256};

fn parent(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let v = store::read(tx, region, id)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The parent VPC does not exist in this region.",
            )
        })?;
    if v.stack_id != NATIVE {
        return Err(unsupported(
            "Only EC2-managed VPCs can own detached native network ACLs.",
        ));
    }
    require(!tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND physical_id=?)",
        params![format!("ec2-network:{region}"), id],
        |r| r.get::<_, bool>(0),
    )?)
}
pub(in crate::ec2) fn read(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    let r = store::read(tx, region, id)?
        .filter(|v| v.kind == KIND && v.stack_id == NATIVE)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidNetworkAclID.NotFound",
                "The detached network ACL does not exist in this region.",
            )
        })?;
    require(
        valid(id, "acl-")
            && valid(&r.vpc_id, "vpc-")
            && r.subnet_id.is_empty()
            && r.gateway_id.is_empty()
            && r.route_table_id.is_empty()
            && r.cidr.is_empty()
            && r.availability_zone.is_empty()
            && r.description.is_empty()
            && !r.dns_hostnames
            && !r.dns_support
            && !r.public_ip
            && !r.route_enabled
            && r.ingress.as_ref().is_none_or(Vec::is_empty)
            && (r.native_acl_rules.is_some() || r.revision == 1),
    )?;
    if let Some(tags) = &r.tags {
        require(
            tags.len() <= 50
                && tags
                    .iter()
                    .all(|(k, v)| tags::xml(k) && tags::xml(v) && tags::pair(k, v)),
        )?;
    }
    parent(tx, region, &r.vpc_id).map_err(|_| Failure::internal())?;
    require(!tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=?)",[region,KIND,id],|r|r.get::<_,bool>(0))?)?;
    Ok(r)
}
pub(super) fn marker(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Option<String>> {
    Ok(tx
        .query_row(
            "SELECT vpc_id FROM aws_ec2_native_acl_defaults WHERE region=? AND acl_id=?",
            [region, id],
            |r| r.get(0),
        )
        .optional()?)
}
pub(in crate::ec2) fn tag_target(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    if marker(tx, region, id)?.is_some() {
        return Err(unsupported(
            "Tags on a VPC's default network ACL are not supported in this simulator.",
        ));
    }
    read(tx, region, id)
}
fn custom(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    if marker(tx, region, id)?.is_some() {
        return Err(unsupported(
            "The system default network ACL is read-only in this profile.",
        ));
    }
    Ok(())
}
#[derive(Serialize)]
struct Request<'a> {
    #[serde(rename = "VPC")]
    vpc: &'a str,
    #[serde(rename = "Tags")]
    tags: &'a BTreeMap<String, String>,
}
fn receipt(tx: &Transaction<'_>, region: &str, key: &[u8]) -> Result<Option<(Vec<u8>, String)>> {
    Ok(tx.query_row("SELECT request_hash,acl_id FROM aws_ec2_network_acl_replay WHERE region=? AND token_hash=?",params![region,key],|r|Ok((r.get(0)?,r.get(1)?))).optional()?)
}
// Receipts outlive deleted ACLs. Replaying one can only read its original ID.
pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    q: &Query,
    auth: &Access<'_>,
) -> Result<String> {
    let region = auth.region;
    let digest = if q.token.is_empty() {
        None
    } else {
        let key = Sha256::digest(q.token.as_bytes());
        let hash = Sha256::digest(crate::parameters::wire::encode(&Request {
            vpc: &q.vpc,
            tags: &q.tags,
        }));
        if let Some((saved, id)) = receipt(tx, region, &key)? {
            require(saved.len() == 32 && valid(&id, "acl-"))?;
            auth.create(&id, !q.tags.is_empty())?;
            if saved != hash[..] {
                return Err(Failure::invalid(
                    "IdempotentParameterMismatch",
                    "ClientToken was already used with different parameters in this region.",
                ));
            }
            let row = read(tx, region, &id)?;
            require(row.vpc_id == q.vpc && marker(tx, region, &id)?.is_none())?;
            return view::custom(tx, &row, false);
        }
        if tx.query_row("SELECT count(*) FROM aws_ec2_network_acl_replay", [], |r| {
            r.get::<_, i64>(0)
        })? >= 4096
        {
            return Err(Failure::invalid(
                "NetworkAclLimitExceeded",
                "The local network ACL create-replay bound has been reached.",
            ));
        }
        Some((key, hash))
    };
    parent(tx, region, &q.vpc)?;
    if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    })? >= 1000
    {
        return Err(Failure::invalid(
            "NetworkAclLimitExceeded",
            "The local network resource bound has been reached.",
        ));
    }
    let entropy = tenka_sim_core::id::random_hex::<9>(host).map_err(|_| Failure::internal())?;
    let id = format!("acl-{}", &entropy[..17]);
    custom(tx, region, &id)?;
    auth.create(&id, !q.tags.is_empty())?;
    let row = Network::acl(id.clone(), region.into(), q.vpc.clone(), q.tags.clone());
    store::write(tx, &row, true)?;
    if let Some((key, hash)) = digest {
        require(tx.execute("INSERT INTO aws_ec2_network_acl_replay(region,token_hash,request_hash,acl_id) VALUES(?,?,?,?)",params![region,&key[..],&hash[..],id])?==1)?;
        require(receipt(tx, region, &key)? == Some((hash.to_vec(), id)))?;
    }
    view::custom(tx, &row, true)
}
pub(super) fn change(tx: &Transaction<'_>, region: &str, q: &Query) -> Result<()> {
    let id = &q.id;
    custom(tx, region, id)?;
    let mut row = read(tx, region, id)?;
    view::custom(tx, &row, true)?;
    let before = tx.total_changes();
    if q.action == DELETE {
        require(tx.execute("DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND kind=? AND stack_id=? AND revision=?",params![region,id,KIND,NATIVE,row.revision])?==1)?;
        require(store::read(tx, region, id)?.is_none())?;
    } else {
        if !entry::edit(&mut row, q)? {
            return Ok(());
        }
        store::write(tx, &row, false)?;
        view::custom(tx, &read(tx, region, id)?, true)?;
    }
    require(tx.total_changes() == before + 1)
}
