//! Tags of agent runtimes and their endpoints. Every other ARN is that of a
//! workload identity or a token vault, which have the tags of the catalog.
use super::{invalid, not_found, runtimes};
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::write::MAX_TAGS_PER_RESOURCE,
};

/// What an ARN of an agent runtime or of its endpoint names.
#[derive(Debug, PartialEq)]
pub struct Target<'a> {
    region: &'a str,
    account: &'a str,
    runtime: &'a str,
    endpoint: Option<&'a str>,
}

pub fn parse(arn: &str) -> Option<Target<'_>> {
    let rest = arn.strip_prefix("arn:aws:bedrock-agentcore:")?;
    let (region, rest) = rest.split_once(':')?;
    let (account, rest) = rest.split_once(':')?;
    let name = rest.strip_prefix("runtime/")?;
    let (runtime, endpoint) = match name.split_once('/') {
        None => (name, None),
        Some((runtime, rest)) => (runtime, Some(rest.strip_prefix("runtime-endpoint/")?)),
    };
    let part = |text: &str| !text.is_empty() && !text.contains('/');
    let is_region = !region.is_empty()
        && region
            .bytes()
            .all(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9' | b'-'));
    let is_account = account.len() == 12 && account.bytes().all(|b| b.is_ascii_digit());
    (is_region && is_account && part(runtime) && endpoint.is_none_or(part)).then_some(Target {
        region,
        account,
        runtime,
        endpoint,
    })
}

/// The runtime or endpoint that the caller may ask about, if it can be one of
/// this account and Region. Nothing when the ARN is of another kind.
fn admit<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<Option<Target<'a>>> {
    let arn = text(q.input, "resourceArn");
    let Some(target) = parse(arn) else {
        return Ok(None);
    };
    let action = format!("bedrock-agentcore:{}", q.call.name);
    q.auth.action(&action, arn)?;
    if target.region != q.call.region || target.account != q.env.account {
        return Err(missing(arn));
    }
    Ok(Some(target))
}

fn missing(arn: &str) -> tenka_sim_aws_catalog::references::Error {
    not_found(format!(
        "No agent runtime or runtime endpoint has the ARN {arn} in this Region."
    ))
    .into()
}

fn read(db: &Connection, target: &Target<'_>) -> Result<Option<Fields>> {
    let found: Option<String> = match target.endpoint {
        None => db.query_row(
            "SELECT tags FROM aws_agentcore_runtimes WHERE region=? AND id=?",
            [target.region, target.runtime],
            |row| row.get(0),
        ),
        Some(endpoint) => db.query_row(
            "SELECT tags FROM aws_agentcore_endpoints WHERE region=? AND runtime=? AND name=?",
            [target.region, target.runtime, endpoint],
            |row| row.get(0),
        ),
    }
    .optional()?;
    found
        .map(|tags| raw::json_object(tags.as_bytes()).map_err(|_| internal().into()))
        .transpose()
}

pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let Some(target) = admit(q)? else {
        return attach::generic(q, input, out);
    };
    let tags = read(q.db, &target)?.ok_or_else(|| missing(text(q.input, "resourceArn")))?;
    Ok(Fields::from([("tags".into(), Raw::Object(tags))]))
}

/// Add the tags or remove the tag keys of the request.
pub fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let Some(target) = admit(q)? else {
        return attach::generic(q, input, out);
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut tags = read(&tx, &target)?.ok_or_else(|| missing(text(q.input, "resourceArn")))?;
    tags.extend(runtimes::tags(q.input));
    if let Some(Raw::Array(keys)) = q.input.get("tagKeys") {
        tags.retain(|key, _| {
            !keys
                .iter()
                .any(|removed| matches!(removed, Raw::String(removed) if removed == key))
        });
    }
    if tags.len() > MAX_TAGS_PER_RESOURCE {
        return Err(invalid("A resource holds at most 50 tags.").into());
    }
    let tags = runtimes::encoded(&tags)?;
    match target.endpoint {
        None => tx.execute(
            "UPDATE aws_agentcore_runtimes SET tags=? WHERE region=? AND id=?",
            params![tags, target.region, target.runtime],
        ),
        Some(endpoint) => tx.execute(
            "UPDATE aws_agentcore_endpoints SET tags=? WHERE region=? AND runtime=? AND name=?",
            params![tags, target.region, target.runtime, endpoint],
        ),
    }?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
