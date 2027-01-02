//! What a build does whose source is in S3.
use super::{
    Scope,
    admit::Start,
    build::object,
    buildspec::{self, Refusal},
    plan::{Phase, Plan, unusable},
    source::unpack,
    worker::Work,
};
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{internal, text},
    dispatch::Fields,
    references::Result,
};
use tenka_sim_rules::aws::codebuild::{
    MAX_BUILDSPEC, RUNTIME_MISSING, WORKER_FAILURE, source::WORKER,
};

const UNREADABLE: &str = "S3 source could not be read under the project service role";
const UNSUPPORTED: &str = "Unsupported or invalid source buildspec";
/// How long a build runs at the most whose worker does not answer.
const ABANDONED: i64 = 20;

/// The plan of the build, and its work when only the worker can run it.
pub fn read(
    scope: &Scope<'_>,
    tx: &Transaction<'_>,
    start: &Start<'_>,
    snapshot: &mut Fields,
) -> Result<(Plan, Option<Work>)> {
    let config = scope.config();
    let sources = config.sources.as_ref().ok_or_else(internal)?;
    let source = object(snapshot, "source").ok_or_else(internal)?;
    let setting = text(source, "buildspec").to_owned();
    let (bucket, key) = text(source, "location")
        .split_once('/')
        .ok_or_else(internal)?;
    let role = text(snapshot, "serviceRole");
    let Some(data) = sources.object(scope.caller(), tx, role, bucket, key)? else {
        return Ok((unusable(UNREADABLE), None));
    };
    let (source, admitted) = match unpack(&data, &setting, &WORKER, MAX_BUILDSPEC) {
        Ok(read) => read,
        Err(reason) => return Ok((unusable(reason), None)),
    };
    let Ok(spec) = String::from_utf8(source.spec) else {
        return Ok((unusable(UNSUPPORTED), None));
    };
    match buildspec::plan(&spec, Some(&admitted.files)) {
        Ok(plan) => Ok((plan, None)),
        Err(Refusal::Other(_)) => Ok((unusable(UNSUPPORTED), None)),
        Err(Refusal::Runtime) if config.worker => {
            let (entries, region) = (source.entries, scope.region);
            let history = &config.history;
            let work = Work::of(&spec, entries, snapshot, start.input, region, history)?;
            // A worker that is interrupted must never count as a success.
            let mut plan = Plan::default();
            plan[2] = Phase {
                seconds: ABANDONED,
                failed: WORKER_FAILURE.into(),
                ..Phase::default()
            };
            Ok((plan, Some(work)))
        }
        Err(Refusal::Runtime) => {
            let mut plan = Plan::default();
            plan[0].failed = RUNTIME_MISSING.into();
            Ok((plan, None))
        }
    }
}
