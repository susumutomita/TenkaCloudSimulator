//! StartBuild: a repeated token answers with the build that it started, and
//! every other request admits a new one.
use super::{
    Scope, admit, answer,
    build::select,
    finish::finish,
    invalid, limited, millis,
    ports::{Handoff, Ran},
    stored,
};
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store,
    value::Failure,
};
use tenka_sim_rules::aws::codebuild::{MAX_BUILDS, TOKEN, control};

/// The StartBuild members that a build honours.
const MEMBERS: [&str; 6] = [
    "projectName",
    "buildspecOverride",
    "timeoutInMinutesOverride",
    "idempotencyToken",
    "logsConfigOverride",
    "environmentVariablesOverride",
];

/// The last build that a token started in its window.
const REPEATED: &str = "region=? AND token=? AND start_ms > ? ORDER BY start_ms DESC, id LIMIT 1";

/// Refuse every member that a build would ignore, and text with control
/// characters, which nothing stores.
pub fn check(input: &mut Fields) -> Checked {
    let ignored = input.keys().map(String::as_str);
    let ignored = ignored.filter(|member| !MEMBERS.contains(member));
    let ignored = ignored.collect::<Vec<_>>();
    if !ignored.is_empty() {
        return Err(invalid(format!(
            "{} is not supported by the simulator: only buildspecOverride, timeoutInMinutesOverride, logsConfigOverride, idempotencyToken and the worker's environmentVariablesOverride are supported.",
            ignored.join(", ")
        )));
    }
    for member in MEMBERS {
        if let Some(path) = input
            .get(member)
            .and_then(|value| controlled(member, value))
        {
            return Err(invalid(format!(
                "{path} must not contain control characters."
            )));
        }
    }
    Ok(())
}

/// The first member below `path` whose text holds a control character.
fn controlled(path: &str, value: &Raw) -> Option<String> {
    match value {
        Raw::String(text) => control(text, path == "buildspecOverride").then(|| path.into()),
        Raw::Array(items) => items.iter().find_map(|item| controlled(path, item)),
        Raw::Object(fields) => fields
            .iter()
            .find_map(|(name, value)| controlled(&format!("{path}.{name}"), value)),
        _ => None,
    }
}

/// Whether the token may start a build. A deleted build keeps its token until
/// the window of five minutes is over, so nothing runs twice.
fn reserve(tx: &Transaction<'_>, region: &str, token: &str, now: i64) -> Result<()> {
    let count = |sql: &str, args: &[&dyn rusqlite::ToSql]| -> store::Result<i64> {
        Ok(tx.query_row(sql, args, |row| row.get(0))?)
    };
    tx.execute(
        "DELETE FROM aws_codebuild_deleted_tokens WHERE region=? AND expires_ms<=?",
        (region, now),
    )
    .map_err(store::Error::from)?;
    if token.is_empty() {
        return Ok(());
    }
    let hash = Sha256::digest(token);
    let deleted = count(
        "SELECT EXISTS(SELECT 1 FROM aws_codebuild_deleted_tokens WHERE region=? AND token_hash=?)",
        &[&region, &&hash[..]],
    )?;
    if deleted != 0 {
        return Err(invalid("The idempotencyToken refers to a deleted build and is still within its 5 minute validity window.").into());
    }
    let active = count(
        "SELECT (SELECT count(*) FROM aws_codebuild_deleted_tokens WHERE region=?1) \
         + (SELECT count(*) FROM aws_codebuild_builds WHERE region=?1 AND token<>'' AND start_ms>?2)",
        &[&region, &(now - TOKEN)],
    )?;
    if active >= MAX_BUILDS {
        return Err(limited(
            "The simulator allows up to 1000 active idempotency tokens per Region.",
        )
        .into());
    }
    Ok(())
}

pub fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if let Some(ran) = q.call.request.extensions().get::<Ran>() {
        return finish(q, ran);
    }
    let members = stored(input)?;
    let name = text(&members, "projectName");
    let arn = super::arn(&q.call.region, q.env.account, "project", name);
    q.auth.authorize(&arn)?;
    let now = millis(q.env.now);
    let token = text(&members, "idempotencyToken");
    let fingerprint = store::fingerprint(input, &["idempotencyToken"]).map_err(Failure::from)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = q.call.region.as_str();
    if !token.is_empty()
        && let Some(build) = select(&tx, REPEATED, (region, token, now - TOKEN))?
    {
        if build.fingerprint != fingerprint {
            return Err(invalid("The idempotencyToken was used within the last 5 minutes with different parameters.").into());
        }
        mutation::commit(q.call.request, tx)?;
        return answer(
            q,
            vec![("build", build.render(region, q.env.account, now)?)],
        );
    }
    reserve(&tx, region, token, now)?;
    let start = admit::Start {
        project: name,
        input: &members,
        token,
        fingerprint: &fingerprint,
        pipeline: None,
    };
    let mut admission = admit::admit(&mut Scope::of(q), &tx, &start)?;
    mutation::commit(q.call.request, tx)?;
    if let Some(emit) = admission.log.take() {
        emit(q.db);
    }
    if let Some(job) = admission.job.take() {
        let handoff = q.call.request.extensions().get::<Handoff>();
        handoff.ok_or_else(internal)?.give(job);
    }
    let build = admission.launch(None);
    answer(
        q,
        vec![("build", build.render(region, q.env.account, now)?)],
    )
}
