//! Audits of Device Defender. An audit reads the stored certificates and
//! policies and runs to its end inside StartOnDemandAuditTask, so a stored
//! audit is always a completed one.
mod checks;
mod findings;
mod policies;
mod settings;
#[cfg(test)]
mod tests;

use super::{
    BY_TOKEN, absent, answer, given, millis, not_found, number, object, paged, principals, refuse,
    scope, shown, words,
};
use checks::{Finding, Setup};
use rusqlite::{OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, issue, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::{Error::Database, read},
    value::{Canonical, Failure},
};
use time::{Duration, OffsetDateTime};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.StartOnDemandAuditTask.handle", Hook::Handle(start)),
    ("iot.DescribeAuditTask.handle", Hook::Handle(describe)),
    ("iot.ListAuditTasks.handle", Hook::Handle(list)),
];
pub(super) use {findings::HOOKS as FINDINGS, settings::HOOKS as SETTINGS};

const RETENTION: Duration = Duration::days(90);
// Simulator choices that bound the stored audits of a Region. The oldest go
// first, but the newest audit stays whole.
const MAX_AUDITS: i64 = 100;
const MAX_FINDINGS: i64 = 25_000;

fn now(q: &Lookup<'_, '_, '_, '_>) -> OffsetDateTime {
    tenka_sim_aws_catalog::rds::clock(q.env.now)
}

/// The start of the time for which audits are kept, in milliseconds.
fn cutoff(q: &Lookup<'_, '_, '_, '_>) -> i64 {
    millis(now(q) - RETENTION)
}

/// The counts of one check. Its official status follows from them.
#[derive(Clone, Copy)]
struct Count {
    total: i64,
    bad: i64,
}

/// The names of the counts in a stored audit.
const TOTAL: &str = "Total";
const BAD: &str = "NonCompliant";

fn counts_text(counts: &BTreeMap<&str, Count>) -> String {
    let items = counts
        .iter()
        .map(|(name, Count { total, bad })| {
            format!(r#""{name}":{{"{TOTAL}":{total},"{BAD}":{bad}}}"#)
        })
        .collect::<Vec<_>>();
    format!("{{{}}}", items.join(","))
}

/// The checks that a request names, as the configuration sets them up.
fn chosen(configured: Option<&Raw>, names: &[Raw]) -> Result<Vec<Setup>> {
    let mut setups = Vec::<Setup>::new();
    for name in names {
        let name = match name {
            Raw::String(name) => name.as_str(),
            _ => "",
        };
        let setup = match configured {
            Some(Raw::Object(all)) => checks::setup(name, all.get(name)),
            _ => None,
        };
        let setup = setup.ok_or_else(|| {
            refuse(format!("The audit check {name} is not enabled; enable it with UpdateAccountAuditConfiguration."))
        })?;
        if setups.iter().all(|other| other.check.name != name) {
            setups.push(setup);
        }
    }
    setups.sort_by_key(|setup| setup.check.name);
    Ok(setups)
}

/// Run the named checks and store what they find in one transaction, so the
/// counts and the findings describe the same state.
fn start(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let names = match q.input.get("targetCheckNames") {
        Some(Raw::Array(names)) if !names.is_empty() => names,
        _ => return Err(refuse("targetCheckNames must name at least one audit check.").into()),
    };
    let id = issue(q, "hex:32")?;
    let (now, region) = (now(q), q.call.region.as_str());
    let tx = mutation::begin(q.call.request, q.db)?;
    let settings = match read::find(&tx, "iot", region, "auditConfiguration", "", "default") {
        Ok(row) => row.document,
        Err(error) if absent(&error) => Fields::new(),
        Err(error) => return Err(error.into()),
    };
    let (mut counts, mut found) = (BTreeMap::new(), Vec::new());
    for setup in chosen(settings.get("auditCheckConfigurations"), names)? {
        let (total, findings) = checks::run(&tx, region, q.env.account, now, &setup)?;
        let bad = findings.len() as i64;
        counts.insert(setup.check.name, Count { total, bad });
        found.extend(
            findings
                .into_iter()
                .map(|finding| (setup.check.name, finding)),
        );
    }
    tx.execute(
        "INSERT INTO aws_iot_audit_tasks(region,id,started,checks,findings) VALUES(?,?,?,?,?)",
        params![
            region,
            id,
            millis(now),
            counts_text(&counts),
            found.len() as i64
        ],
    )
    .map_err(Database)?;
    keep(&tx, region, &id, found)?;
    tx.execute(
        "DELETE FROM aws_iot_audit_tasks WHERE seq IN (SELECT seq FROM (
            SELECT seq, started, row_number() OVER newest AS place, sum(findings) OVER newest AS kept
            FROM aws_iot_audit_tasks WHERE region=? WINDOW newest AS (ORDER BY seq DESC))
            WHERE started<? OR place>? OR place>1 AND kept>?)",
        params![region, millis(now - RETENTION), MAX_AUDITS, MAX_FINDINGS],
    )
    .map_err(Database)?;
    mutation::commit(q.call.request, tx)?;
    answer(q, super::fields([("taskId", words(id))]))
}

fn keep(
    tx: &Transaction<'_>,
    region: &str,
    task: &str,
    found: Vec<(&'static str, Finding)>,
) -> Result<()> {
    for (index, (name, finding)) in found.into_iter().enumerate() {
        let resource = raw::encode(&finding.resource).map_err(Failure::from)?;
        let resource = String::from_utf8(resource).map_err(|_| internal())?;
        tx.execute(
            "INSERT INTO aws_iot_audit_findings(region,id,task,name,code,reason,resource) VALUES(?,?,?,?,?,?,?)",
            params![region, format!("{task}-{}", index + 1), task, name, finding.code, finding.reason, resource],
        )
        .map_err(Database)?;
    }
    Ok(())
}

/// The official view of the stored counts.
fn details(counts: &BTreeMap<String, Count>) -> [(&'static str, Raw); 2] {
    let whole = |n: i64| Raw::Number(n.to_string());
    let all = counts.len() as i64;
    let good = counts.values().filter(|count| count.bad == 0).count() as i64;
    let checks = counts.iter().map(|(name, count)| {
        let status = if count.bad == 0 {
            "COMPLETED_COMPLIANT"
        } else {
            "COMPLETED_NON_COMPLIANT"
        };
        let check = object([
            ("checkRunStatus", words(status)),
            ("checkCompliant", Raw::Bool(count.bad == 0)),
            ("totalResourcesCount", whole(count.total)),
            ("nonCompliantResourcesCount", whole(count.bad)),
            ("suppressedNonCompliantResourcesCount", whole(0)),
        ]);
        (name.clone(), check)
    });
    let statistics = object([
        ("totalChecks", whole(all)),
        ("compliantChecks", whole(good)),
        ("nonCompliantChecks", whole(all - good)),
        ("inProgressChecks", whole(0)),
        ("waitingForDataCollectionChecks", whole(0)),
        ("failedChecks", whole(0)),
        ("canceledChecks", whole(0)),
    ]);
    [
        ("auditDetails", Raw::Object(checks.collect())),
        ("taskStatistics", statistics),
    ]
}

fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let id = text(q.input, "taskId");
    let (started, stored) =
        q.db.query_row(
            "SELECT started,checks FROM aws_iot_audit_tasks WHERE region=? AND id=? AND started>=?",
            params![q.call.region, id, cutoff(q)],
            |row| Ok((row.get::<_, i64>(0)?, row.get::<_, String>(1)?)),
        )
        .optional()
        .map_err(Database)?
        .ok_or_else(|| not_found(format!("The audit {id} does not exist.")))?;
    let counts = raw::json_object(stored.as_bytes())
        .map_err(Failure::from)?
        .into_iter()
        .map(|(name, count)| {
            let Raw::Object(count) = count else {
                return Err(internal());
            };
            let of = |member| number(&count, member).ok_or_else(internal);
            Ok((
                name,
                Count {
                    total: of(TOTAL)?,
                    bad: of(BAD)?,
                },
            ))
        })
        .collect::<std::result::Result<_, Failure>>()?;
    let [checks, statistics] = details(&counts);
    answer(
        q,
        super::fields([
            ("taskStatus", words("COMPLETED")),
            ("taskType", words("ON_DEMAND_AUDIT_TASK")),
            ("taskStartTime", shown(started)?),
            checks,
            statistics,
        ]),
    )
}

/// The startTime and endTime of a list request, in milliseconds. An absent
/// one is the first moment of year 1.
pub(super) fn period(input: &Input) -> Result<(i64, i64)> {
    let time = |member| match input.get(member) {
        Some(Canonical::Timestamp(time)) => *time,
        _ => time::macros::datetime!(0001-01-01 0:00 UTC),
    };
    let (from, to) = (time("startTime"), time("endTime"));
    if to < from {
        return Err(refuse("endTime must not be earlier than startTime.").into());
    }
    Ok((millis(from), millis(to)))
}

/// Whether a filter on a member that has one possible value here lets the
/// stored items through.
pub(super) fn only(input: &Fields, member: &str, value: &str) -> bool {
    given(input, member).is_none_or(|sent| sent == value)
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let (from, to) = period(input)?;
    if from < cutoff(q) {
        return Err(refuse(
            "startTime must not be earlier than 90 days ago, the time audits are retained.",
        )
        .into());
    }
    let any = only(q.input, "taskType", "ON_DEMAND_AUDIT_TASK")
        && only(q.input, "taskStatus", "COMPLETED");
    let items = if any {
        principals::rows(
            q.db,
            "SELECT seq,id,'' FROM aws_iot_audit_tasks WHERE region=? AND started BETWEEN ? AND ? ORDER BY seq DESC",
            params![q.call.region, from, to],
            |id, _| {
                object([
                    ("taskId", words(id)),
                    ("taskStatus", words("COMPLETED")),
                    ("taskType", words("ON_DEMAND_AUDIT_TASK")),
                ])
            },
        )?
    } else {
        Vec::new()
    };
    paged(q, items, &scope(input)?, false, &BY_TOKEN, "tasks")
}
