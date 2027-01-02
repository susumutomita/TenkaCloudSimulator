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
    if q.call.name == "UpdateResourceCollection" {
        return update(q);
    }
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

fn invalid(message: impl Into<String>) -> crate::references::Error {
    Failure::from(crate::raw::Fault::invalid(message)).into()
}

fn unique(items: Option<&Raw>) -> Result<Vec<&str>> {
    let mut values = vec![];
    if let Some(Raw::Array(items)) = items {
        for value in items {
            let Raw::String(s) = value else {
                return Err(attach::internal().into());
            };
            if !values.contains(&s.as_str()) {
                values.push(s.as_str());
            }
        }
    }
    Ok(values)
}

// Collection membership stores names only, with no access to the named stacks.
fn update(q: &Lookup) -> Result<Fields> {
    use crate::mutation;
    let Some(Raw::Object(collection)) = q.input.get("ResourceCollection") else {
        return Err(attach::internal().into());
    };
    let (key, values) = match (collection.get("CloudFormation"), collection.get("Tags")) {
        (Some(_), Some(_)) => {
            return Err(invalid(
                "Name CloudFormation stacks or tags, not both: a resource collection is one or the other.",
            ));
        }
        (Some(Raw::Object(stacks)), None) => {
            let values = unique(stacks.get("StackNames"))?;
            if values.is_empty() {
                return Err(invalid(
                    "CloudFormation.StackNames must name at least one stack.",
                ));
            }
            (None, values)
        }
        (None, Some(Raw::Array(tags))) => {
            let [Raw::Object(tag)] = tags.as_slice() else {
                return Err(invalid(
                    "Tags must hold exactly one AppBoundaryKey: DevOps Guru analyzes resources of one tag key.",
                ));
            };
            let key = text(tag, "AppBoundaryKey");
            if !key.to_ascii_lowercase().starts_with("devops-guru-") {
                return Err(invalid(
                    "AppBoundaryKey must begin with the prefix Devops-guru- (in any letter case).",
                ));
            }
            (Some(key), unique(tag.get("TagValues"))?)
        }
        _ => {
            return Err(invalid(
                "ResourceCollection must name CloudFormation stacks or tags.",
            ));
        }
    };
    let region = &q.call.region;
    let add = text(q.input, "Action") == "ADD";
    let tx = mutation::begin(q.call.request, q.db)?;
    let (stacks, stored) = tx.query_row(
        "SELECT count(*),(SELECT tag_key FROM aws_devopsguru_tag_key WHERE region=?1)
 FROM aws_devopsguru_stacks WHERE region=?1",
        [region],
        |r| Ok((r.get::<_, i64>(0)?, r.get::<_, Option<String>>(1)?)),
    )?;
    if add && q.env.now >= time::macros::datetime!(2026-10-29 00:00 UTC) {
        let history:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_devopsguru_stacks) OR EXISTS(SELECT 1 FROM aws_devopsguru_tag_key)",[],|r|r.get(0))?;
        if !history {
            return Err(invalid(
                "Amazon DevOps Guru stopped accepting new customers on October 29, 2026; this account has no DevOps Guru history.",
            ));
        }
    }
    if let Some(key) = key {
        if add {
            if stacks > 0 {
                return Err(invalid(
                    "The resource collection of this Region uses CloudFormation stacks; remove them before adding a tag key.",
                ));
            }
            if let Some(stored) = stored {
                if stored != key {
                    return Err(invalid(format!(
                        "The resource collection of this Region already uses tag key {stored}; DevOps Guru analyzes resources of one tag key."
                    )));
                }
            } else {
                tx.execute(
                    "INSERT INTO aws_devopsguru_tag_key(region,tag_key) VALUES(?,?)",
                    [region.as_str(), key],
                )?;
            }
            for value in values {
                tx.execute("INSERT INTO aws_devopsguru_tag_values(region,value) VALUES(?,?) ON CONFLICT(region,value) DO NOTHING",[region.as_str(),value])?;
            }
            let count: i64 = tx.query_row(
                "SELECT count(*) FROM aws_devopsguru_tag_values WHERE region=?",
                [region],
                |r| r.get(0),
            )?;
            if count > 1000 {
                return Err(invalid(
                    "A resource collection holds at most 1000 tag values in this simulator.",
                ));
            }
        } else {
            if stored.as_deref() != Some(key) {
                return Err(invalid(format!(
                    "Tag key {key} is not in the resource collection."
                )));
            }
            if values.is_empty() {
                tx.execute(
                    "DELETE FROM aws_devopsguru_tag_key WHERE region=?",
                    [region],
                )?;
            }
            for value in values {
                if tx.execute(
                    "DELETE FROM aws_devopsguru_tag_values WHERE region=? AND value=?",
                    [region.as_str(), value],
                )? != 1
                {
                    return Err(invalid(format!(
                        "Tag value {value:?} is not in the resource collection."
                    )));
                }
            }
        }
    } else if add {
        if stored.is_some() {
            return Err(invalid(
                "The resource collection of this Region uses a tag key; remove it before adding CloudFormation stacks.",
            ));
        }
        let mut total = stacks;
        for name in values {
            total+=tx.execute("INSERT INTO aws_devopsguru_stacks(region,name) VALUES(?,?) ON CONFLICT(region,name) DO NOTHING",[region.as_str(),name])? as i64;
        }
        if total > 1000 {
            return Err(invalid(
                "A resource collection holds at most 1000 CloudFormation stacks.",
            ));
        }
    } else {
        for name in values {
            if tx.execute(
                "DELETE FROM aws_devopsguru_stacks WHERE region=? AND name=?",
                [region.as_str(), name],
            )? != 1
            {
                return Err(invalid(format!(
                    "Stack {name} is not in the resource collection."
                )));
            }
        }
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
