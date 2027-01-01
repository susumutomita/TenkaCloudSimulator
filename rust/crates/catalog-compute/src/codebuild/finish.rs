//! Store how the worker ended, and answer the request that started the build.
//! A late result never reverses a stop or a timeout.
use super::{
    Scope, answer,
    build::{find, select, stored},
    logs, millis, not_found,
    plan::{self, Phase, Plan},
    ports::{Exit, Ran},
};
use tenka_sim_aws_catalog::{dispatch::Fields, lookup::Lookup, references::Result, store};
use tenka_sim_rules::aws::codebuild::WORKER_FAILURE;

fn outcome(exit: Exit, seconds: i64) -> Plan {
    let (phase, failed) = match exit {
        Exit::Build(0) => (2, String::new()),
        Exit::Build(status) => (2, format!("exit {status}")),
        Exit::Install(status) => (0, format!("exit {status}")),
        Exit::Lost => (2, WORKER_FAILURE.into()),
    };
    let mut plan = Plan::default();
    plan[phase] = Phase {
        seconds,
        failed,
        ..Phase::default()
    };
    plan
}

pub fn finish(q: &mut Lookup<'_, '_, '_, '_>, ran: &Ran) -> Result<Fields> {
    let (region, now) = (q.call.region.as_str(), millis(q.env.now));
    // The result is stored also when the client has gone, so this transaction
    // does not belong to the request.
    let tx = q.db.unchecked_transaction().map_err(store::Error::from)?;
    let mut ended = false;
    if let Some(build) = select(&tx, "region=? AND id=?", (region, &ran.id))? {
        let plan = outcome(ran.exit, ((now - build.start) / 1000).max(0));
        let end = plan::natural_end(build.start, &plan, build.timeout);
        ended = 1
            == tx
                .execute(
                    "UPDATE aws_codebuild_builds SET plan=?, end_ms=? \
                     WHERE region=? AND id=? AND end_ms=? AND end_ms>? AND stop_ms IS NULL",
                    (stored(&plan)?, end, region, &ran.id, ran.end, now),
                )
                .map_err(store::Error::from)?;
    }
    let build = find(&tx, region, &ran.id, now)?.ok_or_else(|| {
        not_found(format!(
            "The build {} was deleted before the worker replied.",
            ran.id
        ))
    })?;
    tx.commit().map_err(store::Error::from)?;
    if ended {
        let (status, db) = (build.view(now).status, q.db);
        logs::end(&Scope::of(q), db, &build, &status);
    }
    // The request was authorized before its build started.
    q.auth.decision = Some("allowed".into());
    let built = build.render(&q.call.region, q.env.account, now)?;
    answer(q, vec![("build", built)])
}
