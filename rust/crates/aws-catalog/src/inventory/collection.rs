//! DevOps Guru resource collection membership, without live insights.
use super::*;
use sha2::{Digest, Sha256};

fn token(region: &str, scope: &str, key: &str) -> String {
    let hash = Sha256::digest(format!("GetResourceCollection\0{region}\0{scope}\0{key}"));
    let hex = format!(
        "{:032x}",
        u128::from_be_bytes(hash[..16].try_into().expect("16 bytes"))
    );
    format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    )
}

pub(super) fn read(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let invalid = |message: String| Failure::from(crate::raw::Fault::invalid(message));
    if q.env.now >= time::macros::datetime!(2027-10-01 00:00 UTC) {
        return Err(invalid(
            "Amazon DevOps Guru reached its end of support on September 30, 2027.".into(),
        )
        .into());
    }
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let mut key = String::new();
    let mut names = Vec::new();
    let kind = text(q.input, "ResourceCollectionType");
    match kind{
        "AWS_CLOUD_FORMATION"=>{
            let mut stmt=q.db.prepare("SELECT name FROM aws_devopsguru_stacks WHERE region=? ORDER BY seq")?;
            names=stmt.query_map([region],|r|r.get::<_,String>(0))?.collect::<rusqlite::Result<_>>()?;
        }
        "AWS_TAGS"=>{
            let mut stmt=q.db.prepare("SELECT k.tag_key,v.value FROM aws_devopsguru_tag_key k
              LEFT JOIN aws_devopsguru_tag_values v ON v.region=k.region WHERE k.region=? ORDER BY v.seq")?;
            let mut rows=stmt.query([region])?;
            while let Some(r)=rows.next()?{
                key=r.get(0)?;
                if let Some(value)=r.get::<_,Option<String>>(1)?{names.push(value)}
            }
        }
        _=>return Err(invalid(format!("ResourceCollectionType {kind} is not supported by the simulator; use AWS_CLOUD_FORMATION or AWS_TAGS.")).into()),
    }
    let scope = store::fingerprint(input, &["NextToken", "MaxResults"]).map_err(Failure::from)?;
    let cursor = |name: &str| {
        if key.is_empty() {
            token(region, &scope, name)
        } else {
            token(region, &scope, &format!("{key}\0{name}"))
        }
    };
    let start = match q.input.get("NextToken") {
        Some(Raw::String(given)) => {
            names
                .iter()
                .position(|name| cursor(name) == *given)
                .ok_or_else(|| invalid("The NextToken is not valid for this request.".into()))?
                + 1
        }
        _ => 0,
    };
    let end = (start + 500).min(names.len());
    let values = &names[start..end];
    let collection = if kind == "AWS_CLOUD_FORMATION" {
        json!({"CloudFormation":{"StackNames":values}})
    } else if key.is_empty() {
        json!({"Tags":[]})
    } else {
        json!({"Tags":[{"AppBoundaryKey":key,"TagValues":values}]})
    };
    let mut out = json!({"ResourceCollection":collection});
    if end < names.len() {
        out["NextToken"] = json!(cursor(&names[end - 1]))
    }
    attach::reply(q, &out)
}
