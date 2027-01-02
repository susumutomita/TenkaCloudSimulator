//! SWF domain and type records only. No execution, polling or task callbacks.
use crate::{
    attach::{Attachment, Hook, Input, fault, internal, plain, reply},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    value::Failure,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
mod types;

pub(crate) const HOOKS: &[Attachment] = &[
    ("swf.RegisterDomain", Hook::Handle(domain)),
    ("swf.DescribeDomain", Hook::Handle(domain)),
    ("swf.DeprecateDomain", Hook::Handle(domain)),
    ("swf.UndeprecateDomain", Hook::Handle(domain)),
    ("swf.ListDomains", Hook::Handle(domain)),
    ("swf.TagResource", Hook::Handle(domain)),
    ("swf.UntagResource", Hook::Handle(domain)),
    ("swf.ListTagsForResource", Hook::Handle(domain)),
    ("swf.RegisterActivityType", Hook::Handle(types::handle)),
    ("swf.DescribeActivityType", Hook::Handle(types::handle)),
    ("swf.DeprecateActivityType", Hook::Handle(types::handle)),
    ("swf.UndeprecateActivityType", Hook::Handle(types::handle)),
    ("swf.DeleteActivityType", Hook::Handle(types::handle)),
    ("swf.ListActivityTypes", Hook::Handle(types::handle)),
    ("swf.RegisterWorkflowType", Hook::Handle(types::handle)),
    ("swf.DescribeWorkflowType", Hook::Handle(types::handle)),
    ("swf.DeprecateWorkflowType", Hook::Handle(types::handle)),
    ("swf.UndeprecateWorkflowType", Hook::Handle(types::handle)),
    ("swf.DeleteWorkflowType", Hook::Handle(types::handle)),
    ("swf.ListWorkflowTypes", Hook::Handle(types::handle)),
];

fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}
fn missing(message: impl Into<String>) -> Failure {
    fault("notfound", "UnknownResourceFault", message)
}
fn unavailable() -> Failure {
    fault(
        "unimplemented",
        "",
        "Only standalone SWF metadata without execution or role bindings is supported.",
    )
}
fn now(q: &Lookup<'_, '_, '_, '_>) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}
fn text<'a>(doc: &'a Value, key: &str) -> &'a str {
    doc[key].as_str().unwrap_or_default()
}

fn name(field: &str, value: &str, domain: bool) -> Result<()> {
    if value == "arn" || value.contains([':', '/', '|']) {
        return Err(invalid(format!("{field} must not contain a colon, slash or vertical bar and must not be the string arn.")).into());
    }
    if value.chars().any(char::is_control) {
        return Err(invalid(format!("{field} must not contain control characters.")).into());
    }
    if domain && value.trim() != value {
        return Err(invalid(format!("{field} must not start or end with whitespace.")).into());
    }
    Ok(())
}

fn duration(key: &str, s: &str, none: bool) -> Result<()> {
    if none && s == "NONE" {
        return Ok(());
    }
    if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
        let suffix = if none { " or NONE" } else { "" };
        return Err(invalid(format!("{key} must be a whole number of seconds{suffix}.")).into());
    }
    Ok(())
}

#[derive(Serialize, Deserialize)]
struct Token {
    o: String,
    r: String,
    s: String,
    k: String,
    t: i64,
}
struct Page {
    token: Token,
    reverse: bool,
    size: usize,
}
impl Page {
    fn new(q: &Lookup<'_, '_, '_, '_>, input: &Value, scope: &str) -> Result<Self> {
        let mut token = Token {
            o: q.call.name.into(),
            r: q.call.region.clone(),
            s: Sha256::digest(scope.as_bytes())[..8]
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect(),
            k: String::new(),
            t: now(q),
        };
        let encoded = text(input, "nextPageToken");
        if !encoded.is_empty() {
            let prior: Token = URL_SAFE_NO_PAD
                .decode(encoded)
                .ok()
                .and_then(|data| serde_json::from_slice(&data).ok())
                .ok_or_else(|| invalid("The nextPageToken is not valid."))?;
            if token.t.saturating_sub(prior.t) > 86_400_000 {
                return Err(invalid("Specified token has exceeded its maximum lifetime").into());
            }
            if prior.o != token.o || prior.r != token.r || prior.s != token.s {
                return Err(invalid("The nextPageToken does not belong to this request.").into());
            }
            token.k = prior.k;
        }
        Ok(Self {
            token,
            reverse: input["reverseOrder"].as_bool().unwrap_or(false),
            size: input["maximumPageSize"]
                .as_u64()
                .filter(|v| *v > 0)
                .unwrap_or(1000) as usize,
        })
    }
    fn finish(mut self, member: &str, mut items: Vec<(String, Value)>) -> Result<Value> {
        if self.reverse {
            items.reverse()
        }
        if !self.token.k.is_empty() {
            items.retain(|(k, _)| {
                if self.reverse {
                    k < &self.token.k
                } else {
                    k > &self.token.k
                }
            });
        }
        let mut out = json!({});
        if items.len() > self.size {
            items.truncate(self.size);
            self.token.k = items.last().ok_or_else(internal)?.0.clone();
            let raw = serde_json::to_string(&self.token).map_err(|_| internal())?;
            out["nextPageToken"] = URL_SAFE_NO_PAD.encode(crate::raw::escape(&raw)).into();
        }
        out[member] = Value::Array(items.into_iter().map(|(_, v)| v).collect());
        Ok(out)
    }
}

struct Domain {
    status: String,
    description: String,
    retention: String,
    tags: BTreeMap<String, String>,
    deprecated: Option<i64>,
}
fn load(tx: &Transaction<'_>, region: &str, key: &str) -> Result<Domain> {
    let (status,description,retention,tags,deprecated):(String,String,String,String,Option<i64>)=tx.query_row(
        "SELECT status,description,retention,tags,deprecated_ms FROM swf_domains WHERE region=? AND name=?",
        [region,key],|row|Ok((row.get(0)?,row.get(1)?,row.get(2)?,row.get(3)?,row.get(4)?))
    ).optional()?.ok_or_else(||missing(format!("Unknown domain: {key}")))?;
    Ok(Domain {
        status,
        description,
        retention,
        deprecated,
        tags: serde_json::from_str(&tags).map_err(|_| internal())?,
    })
}

fn info(account: &str, key: &str, d: &Domain) -> Value {
    let mut v =
        json!({"name":key,"status":d.status,"arn":format!("arn:aws:swf::{account}:/domain/{key}")});
    if !d.description.is_empty() {
        v["description"] = json!(d.description)
    }
    v
}

fn tag_input(input: &Value) -> Result<BTreeMap<String, String>> {
    let mut tags = BTreeMap::new();
    if let Some(entries) = input["tags"].as_array() {
        for item in entries {
            let k = text(item, "key");
            let v = text(item, "value");
            static ALLOWED: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
                regex::Regex::new(r"^[\p{L}\p{Nd}\s_.:/=+@-]*$").expect("SWF tag alphabet")
            });
            if !ALLOWED.is_match(k) || !ALLOWED.is_match(v) {
                return Err(invalid("Tags may only contain unicode letters, digits, whitespace, or these symbols: _ . : / = + - @").into());
            }
            tags.insert(k.to_owned(), v.to_owned());
        }
    }
    Ok(tags)
}
fn encode(tags: &BTreeMap<String, String>) -> Result<String> {
    if tags.len() > 50 {
        return Err(fault(
            "tags",
            "TooManyTagsFault",
            "A domain may carry at most 50 tags.",
        )
        .into());
    }
    Ok(serde_json::to_string(tags).map_err(|_| internal())?)
}
fn from_arn(arn: &str) -> Result<(&str, &str, &str)> {
    let bad = || invalid("resourceArn must be the ARN of an SWF domain.");
    let (region, rest) = arn
        .strip_prefix("arn:aws:swf:")
        .and_then(|s| s.split_once(':'))
        .ok_or_else(bad)?;
    let (account, key) = rest.split_once(":/domain/").ok_or_else(bad)?;
    if account.is_empty() || key.is_empty() || key.contains([':', '/']) {
        return Err(bad().into());
    }
    Ok((region, account, key))
}

fn isolated(tx: &Transaction<'_>, region: &str, key: &str) -> Result<()> {
    let linked: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM swf_executions WHERE region=? AND domain=?)",
        [region, key],
        |r| r.get(0),
    )?;
    if linked {
        return Err(unavailable().into());
    }
    Ok(())
}

fn domain(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let input = plain(q.input)?;
    let region = &q.call.region;
    let op = q.call.name;
    if op == "ListDomains" {
        let status = text(&input, "registrationStatus");
        let page = Page::new(q, &input, status)?;
        q.auth.swf_domain("*")?;
        let tx = mutation::begin(q.call.request, q.db)?;
        let mut rows =
            tx.prepare("SELECT name FROM swf_domains WHERE region=? AND status=? ORDER BY name")?;
        let mut items = Vec::new();
        for key in rows.query_map([region.as_str(), status], |r| r.get::<_, String>(0))? {
            let key = key?;
            let d = load(&tx, region, &key)?;
            items.push((key.clone(), info(q.env.account, &key, &d)));
        }
        return reply(q, &page.finish("domainInfos", items)?);
    }
    let arn = text(&input, "resourceArn");
    let target = input
        .get("resourceArn")
        .map(|_| from_arn(arn))
        .transpose()?;
    let key = if let Some((_, _, key)) = target {
        key
    } else {
        let key = text(&input, "name");
        name("name", key, true)?;
        key
    };
    let retention = text(&input, "workflowExecutionRetentionPeriodInDays");
    if op == "RegisterDomain" {
        duration("workflowExecutionRetentionPeriodInDays", retention, true)?;
        if retention != "NONE" && retention.parse::<u64>().unwrap_or(u64::MAX) > 90 {
            return Err(invalid(
                "workflowExecutionRetentionPeriodInDays must be NONE or at most 90.",
            )
            .into());
        }
    }
    let tags = tag_input(&input)?;
    let registration = if op == "RegisterDomain" {
        Some(encode(&tags)?)
    } else {
        None
    };
    if let Some((scope, account, key)) = target {
        q.auth.swf_resource(account, key)?;
        if account != q.env.account || (!scope.is_empty() && scope != region) {
            return Err(missing(format!("Unknown resource: {arn}")).into());
        }
    } else {
        q.auth.swf_domain(key)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    if let Some(encoded) = registration {
        let exists: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM swf_domains WHERE region=? AND name=?)",
            [region.as_str(), key],
            |r| r.get(0),
        )?;
        if exists {
            return Err(fault(
                "conflict",
                "DomainAlreadyExistsFault",
                format!("Domain already exists: {key}"),
            )
            .into());
        }
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM swf_domains WHERE region=?",
            [region],
            |r| r.get(0),
        )?;
        if count >= 100 {
            return Err(fault(
                "limit",
                "LimitExceededFault",
                "The simulator keeps at most 100 domains per Region.",
            )
            .into());
        }
        tx.execute("INSERT INTO swf_domains(region,name,status,description,retention,tags,created_ms) VALUES(?,?,'REGISTERED',?,?,?,?)",
            params![region,key,text(&input,"description"),retention,encoded,now(q)])?;
    } else {
        let mut d = load(&tx, region, key)?;
        match op {
            "DescribeDomain" => {
                return reply(
                    q,
                    &json!({"domainInfo":info(q.env.account,key,&d),"configuration":{"workflowExecutionRetentionPeriodInDays":d.retention}}),
                );
            }
            "ListTagsForResource" => {
                return reply(
                    q,
                    &json!({"tags":d.tags.iter().map(|(k,v)|json!({"key":k,"value":v})).collect::<Vec<_>>()}),
                );
            }
            "TagResource" | "UntagResource" => {
                d.tags.extend(tags);
                if let Some(keys) = input["tagKeys"].as_array() {
                    for k in keys {
                        d.tags.remove(k.as_str().ok_or_else(internal)?);
                    }
                }
                tx.execute(
                    "UPDATE swf_domains SET tags=? WHERE region=? AND name=?",
                    params![encode(&d.tags)?, region, key],
                )?;
            }
            "DeprecateDomain" | "UndeprecateDomain" => {
                isolated(&tx, region, key)?;
                let retire = op == "DeprecateDomain";
                if retire && d.status == "DEPRECATED" {
                    return Err(fault(
                        "conflict",
                        "DomainDeprecatedFault",
                        format!("Domain already deprecated: {key}"),
                    )
                    .into());
                }
                if !retire && d.status == "REGISTERED" {
                    return Err(fault(
                        "conflict",
                        "DomainAlreadyExistsFault",
                        format!("Domain is not deprecated: {key}"),
                    )
                    .into());
                }
                tx.execute(
                    "UPDATE swf_domains SET status=?,deprecated_ms=? WHERE region=? AND name=?",
                    params![
                        if retire { "DEPRECATED" } else { "REGISTERED" },
                        retire.then(|| now(q)),
                        region,
                        key
                    ],
                )?;
            }
            _ => return Err(unavailable().into()),
        }
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
