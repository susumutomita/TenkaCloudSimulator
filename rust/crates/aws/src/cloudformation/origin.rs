//! Global VPC origins share their lifecycle and ownership transaction with
//! the stack. A native change after creation invalidates the stored ETag.
use super::{
    Error, Result, from_json, internal,
    records::{Record, Resource},
    store::{authorize, namespace},
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, clock::timestamp, id::random_hex, policy::Snapshot};
use tenka_sim_rules::cfn::{
    Object,
    origin::{Config, Tag, config},
};

#[cfg(test)]
mod tests;

pub(super) const KIND: &str = "AWS::CloudFront::VpcOrigin";

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Origin {
    #[serde(rename = "ID")]
    id: String,
    #[serde(rename = "ARN")]
    arn: String,
    status: String,
    created_time: String,
    last_modified_time: String,
    config: Config,
    #[serde(rename = "ETag")]
    etag: String,
    tags: Option<Vec<Tag>>,
}

fn arn(id: &str) -> String {
    format!("arn:aws:cloudfront::000000000000:vpcorigin/{id}")
}

fn is_alb(value: &str) -> bool {
    value.split(':').nth(3).is_some_and(|region| {
        tenka_sim_rules::aws::REGIONS.contains(&region)
            && crate::elb::arn(region, value, "Application Load Balancer").is_ok()
    })
}

pub(super) fn compile(
    stack: &Record,
    logical: &str,
    p: &Object,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    config(p, is_alb).map_err(Error::validation)?;
    let hash = crate::sdk::digest_text(format!("{}\0{logical}", stack.id).as_bytes());
    let id = format!("vo_{}", &hash[..16]);
    attrs.insert(format!("{logical}.Id"), id.clone());
    attrs.insert(format!("{logical}.Arn"), arn(&id));
    Ok(id)
}

pub(super) fn permissions(policy: &Snapshot, r: &Resource, deleting: bool) -> Result<()> {
    let resource = arn(&r.physical_id);
    if !deleting {
        authorize(policy, "cloudfront:CreateVpcOrigin", "*")?;
    }
    authorize(policy, "cloudfront:GetVpcOrigin", &resource)?;
    if deleting {
        authorize(policy, "cloudfront:DeleteVpcOrigin", &resource)?;
    } else if r.properties["Tags"]
        .as_array()
        .is_some_and(|tags| !tags.is_empty())
    {
        authorize(policy, "cloudfront:TagResource", &resource)?;
    }
    Ok(())
}

fn check(tx: &Transaction<'_>, id: &str, c: &Config) -> Result<()> {
    if !id
        .strip_prefix("vo_")
        .is_some_and(|s| s.len() == 16 && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f')))
    {
        return Err(Error::validation("Invalid VPC origin ID."));
    }
    let document: String = tx
        .query_row(
            "SELECT document FROM aws_elb_load_balancers WHERE arn=?",
            [&c.arn],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| {
            Error::validation("The endpoint Application Load Balancer does not exist.")
        })?;
    let lb: crate::elb::LoadBalancer = serde_json::from_str(&document).map_err(|_| internal())?;
    if lb.scheme != "internal" {
        return Err(Error::validation(
            "Use an internal Application Load Balancer.",
        ));
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cloudfront_vpc_origins WHERE name=? AND id<>?)",
        params![c.name, id],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(Error::validation("The VPC origin name is already in use."));
    }
    let count: i64 = tx.query_row("SELECT COUNT(*) FROM aws_cloudfront_vpc_origins", [], |r| {
        r.get(0)
    })?;
    if count >= 50 {
        return Err(Error::validation("The local limit is 50 VPC origins."));
    }
    Ok(())
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    index: usize,
) -> Result<()> {
    let r = &stack.resources[index];
    let properties = from_json(&r.properties);
    let (config, tags) =
        config(properties.object().unwrap_or(&Object::new()), is_alb).map_err(Error::validation)?;
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![namespace(stack, r), r.kind, r.physical_id, stack.id],
    )?;
    check(tx, &r.physical_id, &config)?;
    let now = timestamp(host).map_err(|_| internal())?;
    let origin = Origin {
        id: r.physical_id.clone(),
        arn: arn(&r.physical_id),
        status: "Deployed".into(),
        created_time: now.clone(),
        last_modified_time: now,
        config,
        etag: random_hex::<8>(host).map_err(|_| internal())?,
        tags,
    };
    tx.execute(
        "INSERT INTO aws_cloudfront_vpc_origins(id,name,alb,document) VALUES(?,?,?,?)",
        params![
            origin.id,
            origin.config.name,
            origin.config.arn,
            crate::parameters::wire::encode(&origin)
        ],
    )?;
    stack.resources[index].state_parts = BTreeMap::from([("ETag".into(), origin.etag)]);
    Ok(())
}

pub(super) fn remove(tx: &Transaction<'_>, r: &Resource) -> Result<()> {
    let Some(document) = tx
        .query_row(
            "SELECT document FROM aws_cloudfront_vpc_origins WHERE id=?",
            [&r.physical_id],
            |row| row.get::<_, String>(0),
        )
        .optional()?
    else {
        return Ok(());
    };
    let origin: Origin = serde_json::from_str(&document).map_err(|_| internal())?;
    let etag = r
        .state_parts
        .get("ETag")
        .filter(|s| !s.is_empty())
        .ok_or_else(|| Error::validation("Provide the ETag from GetVpcOrigin in If-Match."))?;
    if etag != &origin.etag {
        return Err(Error::validation("The VPC origin has changed."));
    }
    tx.execute(
        "DELETE FROM aws_cloudfront_vpc_origins WHERE id=?",
        [&r.physical_id],
    )?;
    Ok(())
}
