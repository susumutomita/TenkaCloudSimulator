//! BatchGetBuilds and the two lists of build IDs.
use super::{
    Scope, admit, answer,
    build::{LIVE, find},
    invalid, millis, stored,
};
use rusqlite::{Connection, types::Value};
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{
        self,
        page::{page_after, page_token},
    },
};
use tenka_sim_rules::aws::codebuild::{PAGE, RETENTION, project_of};

/// Refuse a build ID that names no project, before authorization needs the
/// name inside it.
pub fn check_ids(input: &mut Fields) -> Checked {
    let single = input.get("id").filter(|id| matches!(id, Raw::String(_)));
    let ids = match (single, input.get("ids")) {
        (Some(id), _) => std::slice::from_ref(id),
        (None, Some(Raw::Array(ids))) => ids,
        _ => &[],
    };
    let known = |id: &Raw| matches!(id, Raw::String(id) if project_of(id).is_some());
    if ids.iter().all(known) {
        return Ok(());
    }
    Err(invalid(
        "Invalid build ID provided: a build ID is <project-name>:<build-uuid>.",
    ))
}

/// Authorize every project that the build IDs name, in the order of the
/// request, and return the distinct IDs.
pub(super) fn authorize_ids(q: &mut Lookup<'_, '_, '_, '_>, input: &Fields) -> Result<Vec<String>> {
    let (mut ids, mut projects) = (Vec::<String>::new(), Vec::<String>::new());
    let Some(Raw::Array(requested)) = input.get("ids") else {
        return Err(internal().into());
    };
    for id in requested {
        let Raw::String(id) = id else {
            return Err(internal().into());
        };
        if ids.contains(id) {
            continue;
        }
        ids.push(id.clone());
        let project = project_of(id).ok_or_else(internal)?;
        if projects.iter().any(|known| known == project) {
            continue;
        }
        projects.push(project.into());
        let arn = super::arn(&q.call.region, q.env.account, "project", project);
        q.auth.authorize(&arn)?;
    }
    Ok(ids)
}

pub(super) fn strings(items: impl IntoIterator<Item = String>) -> Raw {
    Raw::Array(items.into_iter().map(Raw::String).collect())
}

pub fn batch_get(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let ids = authorize_ids(q, &stored(input)?)?;
    let (region, now) = (q.call.region.as_str(), millis(q.env.now));
    let (mut builds, mut missing) = (Vec::new(), Vec::new());
    for id in ids {
        match find(q.db, region, &id, now)? {
            Some(build) => builds.push(build.render(region, q.env.account, now)?),
            None => missing.push(id),
        }
    }
    let mut out = vec![("builds", Raw::Array(builds))];
    if !missing.is_empty() {
        out.push(("buildsNotFound", strings(missing)));
    }
    answer(q, out)
}

/// The digest that binds the token of a page to its operation, Region and
/// scope. The place in the list follows it.
fn digest(op: &str, region: &str, scope: &str) -> String {
    let mut token = page_token(op, region, scope, 0);
    token.truncate(16);
    token
}

fn cursor(op: &str, region: &str, scope: &str, last: &str) -> String {
    use std::fmt::Write;
    last.bytes()
        .fold(digest(op, region, scope), |mut token, byte| {
            let _ = write!(token, "{byte:02x}");
            token
        })
}

fn cursor_after(token: &str, op: &str, region: &str, scope: &str) -> Option<String> {
    let last = token.strip_prefix(&digest(op, region, scope))?;
    let hex = |b: u8| b.is_ascii_digit() || matches!(b, b'a'..=b'f');
    if last.is_empty() || !last.len().is_multiple_of(2) || !last.bytes().all(hex) {
        return None;
    }
    let bytes = (0..last.len())
        .step_by(2)
        .map(|at| u8::from_str_radix(&last[at..at + 2], 16).ok());
    String::from_utf8(bytes.collect::<Option<_>>()?).ok()
}

fn stale() -> tenka_sim_aws_catalog::value::Failure {
    invalid("The nextToken is not valid for this request.")
}

/// The builds that a query selects, with their numbers.
fn listed(db: &Connection, sql: &str, args: Vec<Value>) -> store::Result<Vec<(String, i64)>> {
    let mut statement = db.prepare(sql)?;
    let rows = statement.query_map(rusqlite::params_from_iter(args), |row| {
        Ok((row.get(0)?, row.get(1)?))
    })?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

/// Cut the list to a page. Returns the last build of a page that has a next.
fn cut(builds: &mut Vec<(String, i64)>) -> Option<(String, i64)> {
    if builds.len() <= PAGE {
        return None;
    }
    builds.truncate(PAGE);
    builds.last().cloned()
}

fn page(
    q: &Lookup<'_, '_, '_, '_>,
    builds: Vec<(String, i64)>,
    next: Option<String>,
) -> Result<Fields> {
    let mut out = vec![("ids", strings(builds.into_iter().map(|(id, _)| id)))];
    if let Some(next) = next {
        out.push(("nextToken", Raw::String(next)));
    }
    answer(q, out)
}

pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let input = stored(input)?;
    let (op, region) = (q.call.name, q.call.region.as_str());
    // The API reference states no default order. Newest first is what
    // ListBuildsForProject documents, and the simulator's choice here.
    let (order, sort, compare) = match text(&input, "sortOrder") {
        "ASCENDING" => ("ASCENDING", "ASC", ">"),
        _ => ("DESCENDING", "DESC", "<"),
    };
    let mut sql = format!("SELECT id, number FROM aws_codebuild_builds WHERE region=? AND {LIVE}");
    let mut args = vec![
        Value::from(region.to_owned()),
        RETENTION.into(),
        millis(q.env.now).into(),
    ];
    let token = text(&input, "nextToken");
    if !token.is_empty() {
        let last = cursor_after(token, op, region, order).ok_or_else(stale)?;
        sql += &format!(" AND id {compare} ?");
        args.push(last.into());
    }
    sql += &format!(" ORDER BY id {sort} LIMIT {}", PAGE + 1);
    let mut builds = listed(q.db, &sql, args)?;
    let next = cut(&mut builds).map(|(id, _)| cursor(op, region, order, &id));
    page(q, builds, next)
}

pub fn list_for_project(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = stored(input)?;
    let name = text(&input, "projectName");
    let arn = super::arn(&q.call.region, q.env.account, "project", name);
    q.auth.authorize(&arn)?;
    // One transaction, so a project deleted meanwhile reads as missing.
    let tx = mutation::begin(q.call.request, q.db)?;
    let seq = admit::project(&Scope::of(q), &tx, name)?.seq;
    let (op, region) = (q.call.name, q.call.region.as_str());
    let scope = format!("region=? AND project_seq=? AND project=? AND {LIVE}");
    let mut args = vec![
        Value::from(region.to_owned()),
        seq.into(),
        name.to_owned().into(),
        RETENTION.into(),
        millis(q.env.now).into(),
    ];
    let (order, sort, compare) = match text(&input, "sortOrder") {
        "ASCENDING" => ("ASCENDING", "ASC", ">"),
        _ => ("DESCENDING", "DESC", "<"),
    };
    if !text(&input, "sortOrder").is_empty() {
        let total: i64 = tx
            .query_row(
                &format!("SELECT count(*) FROM aws_codebuild_builds WHERE {scope}"),
                rusqlite::params_from_iter(&args),
                |row| row.get(0),
            )
            .map_err(store::Error::from)?;
        if total > PAGE as i64 {
            return Err(invalid(
                "sortOrder cannot be set for a project with more than 100 builds.",
            )
            .into());
        }
    }
    let bound = format!("{name}\0{seq}\0{order}");
    let mut sql = format!("SELECT id, number FROM aws_codebuild_builds WHERE {scope}");
    let token = text(&input, "nextToken");
    if !token.is_empty() {
        let after = page_after(token, op, region, &bound).ok_or_else(stale)?;
        sql += &format!(" AND number {compare} ?");
        args.push(after.into());
    }
    sql += &format!(" ORDER BY number {sort} LIMIT {}", PAGE + 1);
    let mut builds = listed(&tx, &sql, args)?;
    let next = cut(&mut builds).map(|(_, number)| page_token(op, region, &bound, number));
    drop(tx);
    page(q, builds, next)
}
