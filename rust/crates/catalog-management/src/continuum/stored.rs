//! Stored policies and exceptions, and what they mean at this time.
use super::{
    MODEL, absent, fields, invalid,
    packages::Identity,
    rules::{Exception, Policy, Rule},
    texts,
};
use rusqlite::Connection;
use rusqlite::Transaction;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

/// The documented lifetime of a decision and of an expired exception.
pub(super) const RETENTION: Duration = Duration::days(45);
/// The longest life of an exception from its creation.
const LIFE: Duration = Duration::days(365);
const ACTIVE: usize = 10;
/// A bound of the simulator, not a quota of AWS.
const KEPT: usize = 1000;

/// The baseline is the documented service-managed policy, with one rule.
pub(super) const MANAGED: &str = "malicious";

pub(super) fn managed_arn(q: &Lookup<'_, '_, '_, '_>, id: &str) -> String {
    format!(
        "arn:aws:continuum:{}:{}:supply-chain-managed-policy/{id}",
        q.call.region, q.env.account
    )
}

/// The baseline of the account in this Region. It is served from code, so no
/// request can change or delete it.
pub(super) fn baseline() -> Value {
    json!({
        "name": "malicious-package-baseline",
        "description": "Denies packages that are known to be malicious.",
        "rules": [{
            "ruleId": "malicious-package",
            "enforcementMode": "ENFORCE",
            "denyWhen": {"allOf": [{"signal": "MALICIOUS", "operator": "PRESENT"}]},
        }],
    })
}

fn broken<T>(_: T) -> Error {
    internal().into()
}

fn time(text: &str) -> Result<OffsetDateTime> {
    OffsetDateTime::parse(text, &Rfc3339).map_err(broken)
}

fn expiry(row: &Row) -> Result<OffsetDateTime> {
    time(text(fields(&row.document, "exception"), "expiresAt"))
}

pub(super) fn active(row: &Row, now: OffsetDateTime) -> Result<bool> {
    Ok(expiry(row)? > now)
}

/// Hide an exception 45 days after its expiry. The next create deletes its row.
pub(super) fn gone(q: &mut Lookup<'_, '_, '_, '_>, row: &Row) -> Result<bool> {
    over(row, attach::clock(q))
}

pub(super) fn over(row: &Row, now: OffsetDateTime) -> Result<bool> {
    if row.kind != "exception" {
        return Ok(false);
    }
    let end = expiry(row)?.checked_add(RETENTION);
    Ok(end.is_some_and(|end| end <= now))
}

pub(super) fn all(q: &Lookup<'_, '_, '_, '_>, db: &Connection, kind: &str) -> Result<Vec<Row>> {
    Ok(read::list_region(db, MODEL, &q.call.region, kind)?)
}

fn rules(policy: &Fields) -> Result<Vec<Rule>> {
    Rule::all("policy", policy).map_err(broken)
}

/// Every policy that a decision reads, the baseline first.
pub(super) fn policies(q: &Lookup<'_, '_, '_, '_>, db: &Connection) -> Result<Vec<Policy>> {
    let mut out = vec![Policy::baseline(managed_arn(q, MANAGED))];
    for row in all(q, db, "policy")? {
        out.push(Policy {
            rules: rules(fields(&row.document, "policy"))?,
            arn: row.arn,
            baseline: false,
        });
    }
    Ok(out)
}

/// The exceptions that are active now.
pub(super) fn exceptions(q: &Lookup<'_, '_, '_, '_>, db: &Connection) -> Result<Vec<Exception>> {
    let now = attach::clock(q);
    let mut out = Vec::new();
    for row in all(q, db, "exception")? {
        if !active(&row, now)? {
            continue;
        }
        let body = fields(&row.document, "exception");
        out.push(Exception {
            policy: text(body, "policyArn").into(),
            rules: texts(body, "ruleIds").map(Into::into).collect(),
            package: Identity::read("package", fields(body, "package")).map_err(broken)?,
            arn: row.arn,
        });
    }
    Ok(out)
}

/// The ID of the policy of this account and Region with an ARN, and the IDs of
/// its rules.
fn named(q: &Lookup<'_, '_, '_, '_>, db: &Connection, arn: &str) -> Result<(String, Vec<String>)> {
    if arn == managed_arn(q, MANAGED) {
        let rules = Policy::baseline(String::new()).rules;
        return Ok((
            MANAGED.into(),
            rules.into_iter().map(|rule| rule.id).collect(),
        ));
    }
    match read::find_arn(db, MODEL, arn) {
        Ok(row) if row.kind == "policy" && row.region == q.call.region => {
            let rules = super::items(fields(&row.document, "policy"), "rules");
            let ids = rules.iter().filter_map(|rule| match rule {
                Raw::Object(rule) => Some(text(rule, "ruleId").into()),
                _ => None,
            });
            Ok((row.id, ids.collect()))
        }
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(absent(
            format!("The policy {arn} does not exist in this account and Region."),
        )
        .into()),
        Err(error) => Err(error.into()),
    }
}

/// Check a new resource, or the new content of a stored one, against the stored
/// policies and exceptions.
pub(super) fn admit(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let refuse = |message: String| Err(Failure::from(Fault::invalid(message)).into());
    let new = row.seq == 0;
    if row.kind == "policy" {
        if new && read::count_kind(tx, MODEL, &q.call.region, "policy", "")? > 0 {
            return refuse("You can have one customer managed policy in each Region. Delete the existing policy to create another one.".into());
        }
        return Ok(());
    }
    let now = attach::clock(q);
    let end = expiry(row)?;
    let latest = time(text(&row.document, "createdAt"))?.checked_add(LIFE);
    if end <= now || latest.is_none_or(|latest| end > latest) {
        return Err(invalid(
            "exception/expiresAt",
            "expiresAt must be in the future and no later than 365 days after the exception was created.",
        )
        .into());
    }
    let exception = fields(&row.document, "exception");
    let (policy, rules) = named(q, tx, text(exception, "policyArn"))?;
    let mut kept = 0;
    let mut used: Vec<String> = Vec::new();
    let mut oldest: Option<(OffsetDateTime, Row)> = None;
    for other in all(q, tx, "exception")? {
        if over(&other, now)? {
            write::delete_row(tx, &other)?;
            continue;
        }
        kept += 1;
        let end = expiry(&other)?;
        if end > now {
            if other.parent == policy && other.id != row.id {
                let named = fields(&other.document, "exception");
                used.extend(texts(named, "ruleIds").map(String::from));
            }
        } else if oldest.as_ref().is_none_or(|(first, _)| end < *first) {
            oldest = Some((end, other));
        }
    }
    // Only expired exceptions can fill the store: the rules of a Region allow far
    // fewer active ones. An expired one never stands in the way of a new one.
    if let Some((_, oldest)) = oldest.filter(|_| new && kept >= KEPT) {
        write::delete_row(tx, &oldest)?;
    }
    for rule in texts(exception, "ruleIds") {
        if !rules.iter().any(|id| id == rule) {
            return Err(invalid(
                "exception/ruleIds",
                format!("The policy has no rule '{rule}'."),
            )
            .into());
        }
        if used.iter().filter(|id| *id == rule).count() >= ACTIVE {
            return refuse(format!(
                "The rule '{rule}' already has {ACTIVE} active policy exceptions."
            ));
        }
    }
    row.parent = policy;
    Ok(())
}
