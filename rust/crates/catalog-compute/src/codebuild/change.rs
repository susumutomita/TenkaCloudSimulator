//! StopBuild and BatchDeleteBuilds.
use super::{
    Scope, answer,
    build::{Steps, find},
    container::course::STOPPED,
    invalid, logs, millis, not_found,
    read::{authorize_ids, strings},
    stored,
};
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use tenka_sim_aws_catalog::{
    attach::{Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, write::exactly_one},
};
use tenka_sim_rules::aws::codebuild::{TOKEN, project_of};

pub fn stop(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = stored(input)?;
    let id = text(&input, "id");
    let project = project_of(id).ok_or_else(internal)?;
    let arn = super::arn(&q.call.region, q.env.account, "project", project);
    q.auth.authorize(&arn)?;
    let (region, now) = (q.call.region.as_str(), millis(q.env.now));
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut build = find(&tx, region, id, now)?
        .ok_or_else(|| not_found(format!("The build {id} does not exist.")))?;
    // A build that already ended, or was stopped, keeps its final status
    // whatever the clock reads.
    let stopped = !build.view(now).complete;
    if stopped {
        // A build runs only before its end, at a time no earlier than its
        // start, so the stop falls inside the build.
        let at = now.max(build.start);
        build.stop = Some(at);
        exactly_one(tx.execute(
            "UPDATE aws_codebuild_builds SET stop_ms=? WHERE region=? AND id=? AND stop_ms IS NULL",
            (at, region, id),
        ))?;
    }
    mutation::commit(q.call.request, tx)?;
    if stopped {
        let db = q.db;
        match &build.steps {
            // The containers of an earlier start of the program are gone.
            Steps::Contained(_) => {
                if let Some(containers) = &Scope::of(q).config().containers {
                    containers.stop(id);
                }
            }
            Steps::Interpreted(_) => logs::end(&Scope::of(q), db, &build, STOPPED),
        }
    }
    answer(
        q,
        vec![("build", build.render(region, q.env.account, now)?)],
    )
}

/// Keep the token of a deleted build until its window is over.
fn keep_token(tx: &Transaction<'_>, region: &str, token: &str, expires: i64) -> store::Result<()> {
    exactly_one(tx.execute(
        "INSERT INTO aws_codebuild_deleted_tokens(region, token_hash, expires_ms) VALUES(?,?,?) \
         ON CONFLICT(region, token_hash) DO UPDATE SET expires_ms=max(expires_ms, excluded.expires_ms)",
        (region, &Sha256::digest(token)[..], expires),
    ))
}

pub fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let ids = authorize_ids(q, &stored(input)?)?;
    let (region, now) = (q.call.region.as_str(), millis(q.env.now));
    let tx = mutation::begin(q.call.request, q.db)?;
    let (mut deleted, mut kept, mut missing) = (Vec::new(), Vec::new(), Vec::new());
    for id in ids {
        let Some(build) = find(&tx, region, &id, now)? else {
            missing.push(id);
            continue;
        };
        let arn = super::arn(region, q.env.account, "build", &id);
        if !build.view(now).complete {
            kept.push(Raw::Object(Fields::from([
                ("id".into(), Raw::String(arn)),
                ("statusCode".into(), Raw::String("BUILD_IN_PROGRESS".into())),
            ])));
            continue;
        }
        let expires = build.start + TOKEN;
        if !build.token.is_empty() && expires > now {
            keep_token(&tx, region, &build.token, expires)?;
        }
        exactly_one(tx.execute(
            "DELETE FROM aws_codebuild_builds WHERE region=? AND id=?",
            (region, &id),
        ))?;
        deleted.push(arn);
    }
    if !missing.is_empty() {
        return Err(invalid(format!(
            "No build was deleted, because these builds do not exist: {}.",
            missing.join(", ")
        ))
        .into());
    }
    mutation::commit(q.call.request, tx)?;
    let mut out = Vec::new();
    if !deleted.is_empty() {
        out.push(("buildsDeleted", strings(deleted)));
    }
    if !kept.is_empty() {
        out.push(("buildsNotDeleted", Raw::Array(kept)));
    }
    answer(q, out)
}
