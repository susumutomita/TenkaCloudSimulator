//! The operations on policies and on policy exceptions. Both kinds are named
//! like the member of a request that holds their definition.
use super::{
    MODEL, conflict, fields, invalid, items, missing, page,
    stored::{self, MANAGED, baseline, managed_arn},
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{self, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    members, mutation,
    project::Projection,
    raw::Raw,
    references::{Error, Result},
    store::{self, Row, fingerprint, read, replay, write},
    tags::render_tags,
    value::{Failure, stamp},
};

/// How long a client token is recognized, in seconds.
const TOKEN_LIFE: i64 = 3600;
const TAGS: usize = 50;

fn kind(q: &Lookup<'_, '_, '_, '_>) -> String {
    members::text(q.call.spec, "Resource").into()
}

/// A stored resource as its operations return it. The status is computed at
/// each read, so it needs no background work to be right.
fn view(q: &Lookup<'_, '_, '_, '_>, row: &Row) -> Result<Fields> {
    let mut out = row.document.clone();
    if !row.tags.is_empty() {
        let tags = render_tags(q.call.service.model(), "TagMap", &row.tags);
        out.insert("tags".into(), tags);
    }
    if row.kind == "exception" {
        let status = match stored::active(row, attach::clock(q))? {
            true => "ACTIVE",
            false => "EXPIRED",
        };
        out.insert("status".into(), Raw::String(status.into()));
    }
    Ok(out)
}

fn show(q: &Lookup<'_, '_, '_, '_>, row: &Row) -> Result<Fields> {
    attach::output(q, view(q, row)?)
}

/// The ARN of the resource that the request names, which IAM is asked about.
fn authorized(q: &mut Lookup<'_, '_, '_, '_>) -> Result<String> {
    let arn = attach::arn(q, &kind(q), text(q.input, "id"))?;
    q.auth.authorize(&arn)?;
    Ok(arn)
}

fn find(q: &Lookup<'_, '_, '_, '_>, db: &Connection, arn: &str) -> Result<Row> {
    let absent = || Error::from(missing(text(q.input, "id")));
    let row = match read::find_arn(db, MODEL, arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Err(absent()),
        found => found?,
    };
    if stored::over(&row, attach::clock(q))? {
        return Err(absent());
    }
    Ok(row)
}

/// The earlier resource of a create whose client token was used within the last
/// hour. Tags are not compared, as AWS documents.
fn replayed(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    token: &str,
    request: &str,
) -> Result<Option<Row>> {
    let since = q.env.now.unix_timestamp() - TOKEN_LIFE;
    let earlier: Option<(String, String)> = tx
        .query_row(
            "SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
            params![MODEL, q.call.region, q.call.name, token, since],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    let Some((previous, arn)) = earlier else {
        return Ok(None);
    };
    if previous != request {
        return Err(conflict("The client token was already used with a different request.").into());
    }
    match read::find_arn(tx, MODEL, &arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(conflict(
            "The client token was already used for a resource that no longer exists.",
        )
        .into()),
        found => Ok(Some(found?)),
    }
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let kind = kind(q);
    let id = attach::issue(q, "alnum:26")?;
    let arn = attach::arn(q, &kind, &id)?;
    let body = fields(q.input, &kind).clone();
    let now = Raw::String(stamp::format(attach::clock(q)));
    let mut row = Row {
        service: MODEL.into(),
        region: q.call.region.clone(),
        name: text(&body, "name").into(),
        document: Fields::from([
            ("id".into(), Raw::String(id.clone())),
            ("arn".into(), Raw::String(arn.clone())),
            (kind.clone(), Raw::Object(body)),
            ("createdAt".into(), now.clone()),
            ("updatedAt".into(), now),
        ]),
        kind,
        id,
        arn,
        ..Row::default()
    };
    q.auth.authorize(&row.arn)?;
    if q.input.contains_key("tags") {
        row.tags = attach::requested_tags(q, "tags");
        if row.tags.len() > TAGS {
            return Err(invalid(
                "tags",
                format!("At most {TAGS} tags are supported per resource."),
            )
            .into());
        }
        q.auth.action("continuum:TagResource", &row.arn)?;
    }
    let token = text(q.input, "clientToken");
    let request = fingerprint(input, &["clientToken", "tags"]).map_err(Failure::from)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    if !token.is_empty()
        && let Some(earlier) = replayed(q, &tx, token, &request)?
    {
        mutation::commit(q.call.request, tx)?;
        return show(q, &earlier);
    }
    stored::admit(q, &tx, &mut row)?;
    row.seq = write::next_seq(&tx)?;
    write::insert_row(&tx, &row)?;
    let digest = Some(request.as_str());
    if let Some(token) = replay::Intent::new(&row, q.call.name, input, "clientToken", digest)? {
        token.record(&tx, q.env.now.unix_timestamp())?;
    }
    mutation::commit(q.call.request, tx)?;
    show(q, &row)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorized(q)?;
    let row = find(q, q.db, &arn)?;
    show(q, &row)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorized(q)?;
    let now = attach::clock(q);
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut row = find(q, &tx, &arn)?;
    let (old, body) = (fields(&row.document, &row.kind), fields(q.input, &row.kind));
    if row.kind == "exception" {
        if !stored::active(&row, now)? {
            return Err(conflict(format!(
                "Expired policy exception '{}' cannot be updated. Create a new exception instead.",
                row.id
            ))
            .into());
        }
        if text(body, "policyArn") != text(old, "policyArn") {
            return Err(invalid(
                "exception/policyArn",
                "The policy of an exception can't be changed.",
            )
            .into());
        }
    } else {
        unchanged(q, &tx, &row.arn, old, body)?;
    }
    if text(body, "name") != text(old, "name") {
        return Err(invalid(&format!("{}/name", row.kind), "The name can't be changed.").into());
    }
    row.document
        .insert(row.kind.clone(), Raw::Object(body.clone()));
    row.document
        .insert("updatedAt".into(), Raw::String(stamp::format(now)));
    stored::admit(q, &tx, &mut row)?;
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    show(q, &row)
}

/// Refuse to remove a rule, and to change one that an active exception names:
/// the exception was granted for the rule as it is.
fn unchanged(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    policy: &str,
    old: &Fields,
    new: &Fields,
) -> Result<()> {
    let exceptions = stored::exceptions(q, tx)?;
    for rule in items(old, "rules") {
        let Raw::Object(fields) = rule else { continue };
        let id = text(fields, "ruleId");
        let same = |new: &&Raw| matches!(new, Raw::Object(new) if text(new, "ruleId") == id);
        let Some(changed) = items(new, "rules").iter().find(same) else {
            return Err(invalid(
                "policy/rules",
                format!("The rule '{id}' is missing. Existing rules can't be removed."),
            )
            .into());
        };
        let excepted = exceptions
            .iter()
            .any(|one| one.policy == policy && one.rules.iter().any(|rule| rule == id));
        if changed != rule && excepted {
            return Err(conflict(format!(
                "The rule '{id}' has an active policy exception. Delete the exception, or wait until it expires, to change the rule."
            ))
            .into());
        }
    }
    Ok(())
}

pub(super) fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorized(q)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    match find(q, &tx, &arn) {
        Ok(row) => {
            if row.kind == "policy" {
                write::delete_children(&tx, MODEL, &row.region, &row.id, &["exception"])?;
            }
            write::delete_row(&tx, &row)?;
        }
        // Deleting an ID that does not exist succeeds, as AWS documents.
        Err(Error::Modeled(refused)) if refused.fault.kind == "notfound" => {}
        Err(error) => return Err(error),
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

fn managed(q: &Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let policy = baseline();
    Ok(attach::document(&json!({
        "id": MANAGED,
        "arn": managed_arn(q, MANAGED),
        "managedBy": "continuum.amazonaws.com",
        "name": policy["name"],
        "policy": policy,
        "policyType": "SERVICE_MANAGED",
    }))?)
}

pub(super) fn get_managed(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "id");
    let arn = managed_arn(q, id);
    q.auth.authorize(&arn)?;
    if id != MANAGED {
        return Err(missing(id).into());
    }
    attach::output(q, managed(q)?)
}

/// Ask IAM about every resource of the kind before a list.
fn authorize_list(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    let arn = attach::arn(q, &kind(q), "*")?;
    Ok(q.auth.authorize(&arn)?)
}

pub(super) fn list_policies(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_list(q)?;
    let rows = stored::all(q, q.db, "policy")?;
    let wanted = text(q.input, "policyType");
    let held = |member: &str, fields| Fields::from([(member.into(), Raw::Object(fields))]);
    let mut items = Vec::new();
    if wanted != "SERVICE_MANAGED" {
        for row in rows {
            let of = |member: &str| (member.to_owned(), row.document.get(member).cloned());
            let own = [of("id"), of("arn"), of("createdAt"), of("updatedAt")];
            let mut summary = own
                .into_iter()
                .filter_map(|(member, value)| Some((member, value?)))
                .collect::<Fields>();
            summary.insert("name".into(), Raw::String(row.name.clone()));
            let kind = Raw::String("CUSTOMER_MANAGED".into());
            summary.insert("policyType".into(), kind);
            items.push((1, held("policy", summary)));
        }
    }
    if wanted != "CUSTOMER_MANAGED" {
        items.push((2, held("managedPolicy", managed(q)?)));
    }
    page(q, input, "policies", items)
}

pub(super) fn list_exceptions(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_list(q)?;
    let now = attach::clock(q);
    let mut items = Vec::new();
    for row in stored::all(q, q.db, "exception")? {
        if stored::over(&row, now)? {
            continue;
        }
        let mut shown = view(q, &row)?;
        // A list entry holds these members beside the ID, not inside exception.
        for (member, value) in fields(&row.document, "exception") {
            if matches!(
                member.as_str(),
                "name" | "policyArn" | "ruleIds" | "expiresAt"
            ) {
                shown.insert(member.clone(), value.clone());
            }
        }
        items.push((row.seq, shown));
    }
    page(q, input, "exceptions", items)
}
