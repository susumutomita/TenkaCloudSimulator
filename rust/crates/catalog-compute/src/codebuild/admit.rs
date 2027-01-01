//! Check a new build of a project and store it, in the transaction of the
//! caller. Nothing of the build runs before that transaction has committed.
use super::{
    Scope,
    build::{Build, Steps, object, retire},
    container::course::{Course, IN_PROGRESS},
    download, limited, logs, not_found,
    plan::{self, Plan},
    ports::{Container, Containers, Done, Emit, Job, Pipeline},
    settings::{self, Abilities, Settings, Work},
};
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use std::sync::Arc;
use tenka_sim_aws_catalog::{
    attach::{internal, text},
    dispatch::Fields,
    generate::Generator,
    raw::Raw,
    references::Result,
    store::{self, read},
};
use tenka_sim_rules::aws::codebuild::{MAX_BUILDS, MAX_DELEGATED_GENERATIONS};

/// What starts a build: a request, or an action of a pipeline.
pub struct Start<'a> {
    pub project: &'a str,
    /// The members of StartBuild, after `start::check`.
    pub input: &'a Fields,
    pub token: &'a str,
    pub fingerprint: &'a str,
    pub pipeline: Option<&'a Pipeline>,
}

/// A build in an open transaction. Dropping it gives its place back.
pub struct Admission {
    pub build: Build,
    region: String,
    container: Option<(Place, Box<dyn Container>)>,
    /// What the host has to run before the request is answered.
    pub(super) job: Option<Job>,
    /// The first event of the default log.
    pub(super) log: Option<Emit>,
}

/// A place among the containers that a build took.
struct Place {
    containers: Arc<dyn Containers>,
    id: String,
    taken: bool,
}
impl Drop for Place {
    fn drop(&mut self) {
        if self.taken {
            self.containers.release(&self.id);
        }
    }
}

impl Admission {
    /// Run the build, once its transaction has committed.
    pub fn launch(self, done: Option<Done>) -> Build {
        if let Some((mut place, container)) = self.container {
            place.taken = false;
            container.launch(&self.region, &self.build, done);
        }
        self.build
    }
}

/// A project and the identity that its builds and their numbers belong to.
pub(super) struct Project {
    pub seq: i64,
    pub document: Fields,
}

/// The project from the one store that owns it.
pub(super) fn project(scope: &Scope<'_>, tx: &Transaction<'_>, name: &str) -> Result<Project> {
    let missing = || not_found(format!("The project {name} does not exist."));
    let Some(projects) = &scope.config().projects else {
        return match read::find_by(tx, super::MODEL, scope.region, "project", "", name, "name") {
            Ok(row) => Ok(Project {
                seq: row.seq,
                document: row.document,
            }),
            Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                Err(missing().into())
            }
            Err(error) => Err(error.into()),
        };
    };
    let document = projects
        .project(scope.caller(), name)?
        .ok_or_else(missing)?;
    let arn = scope.arn("project", name);
    let created = settings::number(document.get("created")).filter(|created| *created > 0.);
    let Some(created) =
        created.filter(|_| text(&document, "arn") == arn && text(&document, "name") == name)
    else {
        return Err(super::invalid("The delegated project identity is invalid.").into());
    };
    // Local sequence numbers are positive. A project of another store that was
    // created again gets its own counter and pages. An update keeps them.
    let digest = Sha256::digest(format!("{arn}\0{}", shortest(created)));
    let mut first = [0; 8];
    first.copy_from_slice(&digest[..8]);
    Ok(Project {
        seq: (u64::from_be_bytes(first) | 1 << 63).cast_signed(),
        document,
    })
}

/// strconv.FormatFloat(v, 'g', -1, 64) of a positive number. The digest in an
/// existing database has this text, so the exponent starts where Go starts it.
fn shortest(value: f64) -> String {
    let text = format!("{value:e}");
    let (digits, exponent) = text.split_once('e').unwrap_or((&text, "0"));
    let exponent: i32 = exponent.parse().unwrap_or_default();
    if (-4..6).contains(&exponent) {
        return value.to_string();
    }
    let sign = if exponent < 0 { '-' } else { '+' };
    format!("{digits}e{sign}{:02}", exponent.unsigned_abs())
}

#[test]
fn a_time_has_the_text_that_go_gives_it() {
    // Printed by Go 1.26.
    for (value, text) in [
        (1_700_000_000., "1.7e+09"),
        (1_700_000_000.123, "1.700000000123e+09"),
        (1e6, "1e+06"),
        (999_999.5, "999999.5"),
        (123_456., "123456"),
        (0.0001, "0.0001"),
        (0.000_012, "1.2e-05"),
        (1e100, "1e+100"),
    ] {
        assert_eq!(shortest(value), text);
    }
}

/// How the build runs. The operator enables containers for all builds or for
/// none, so the same project never runs in two ways.
fn settle(scope: &Scope<'_>, project: &Fields, start: &Start<'_>) -> Result<Settings> {
    let config = scope.config();
    if let Some(containers) = &config.containers {
        return Ok(containers.settle(project, start.input, start.pipeline)?);
    }
    if start.input.contains_key("environmentVariablesOverride") && !config.worker {
        return Err(super::invalid(
            "environmentVariablesOverride is not supported without a configured worker.",
        )
        .into());
    }
    let can = Abilities {
        sources: config.sources.is_some(),
        worker_logs: config.worker && config.logs.is_some(),
    };
    Ok(settings::interpreted(project, start.input, can)?)
}

fn count(tx: &Transaction<'_>, region: &str, seq: i64, now: i64) -> store::Result<(i64, i64)> {
    Ok(tx.query_row(
        "SELECT count(*), COALESCE(sum(project_seq=? AND stop_ms IS NULL AND end_ms > max(start_ms, ?)), 0) \
         FROM aws_codebuild_builds WHERE region=?",
        (seq, now, region),
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?)
}

pub fn admit(scope: &mut Scope<'_>, tx: &Transaction<'_>, start: &Start<'_>) -> Result<Admission> {
    let now = scope.millis();
    let name = start.project;
    let project = project(scope, tx, name)?;
    let Settings {
        work,
        limits,
        mut snapshot,
    } = settle(scope, &project.document, start)?;
    retire(tx, scope.region, now)?;
    if project.seq < 0 {
        let others: i64 = tx
            .query_row(
                "SELECT count(*) FROM aws_codebuild_numbers WHERE region=? AND project_seq<0 AND project_seq<>?",
                (scope.region, project.seq),
                |row| row.get(0),
            )
            .map_err(store::Error::from)?;
        if others >= MAX_DELEGATED_GENERATIONS {
            return Err(limited("The simulator retains counters for at most 1000 delegated project generations per Region.").into());
        }
    }
    let (kept, running) = count(tx, scope.region, project.seq, now)?;
    if limits.concurrent.is_some_and(|limit| running >= limit) {
        return Err(limited(
            "The project already runs as many builds as its concurrentBuildLimit allows.",
        )
        .into());
    }
    if kept >= MAX_BUILDS {
        return Err(limited("The simulator stores at most 1000 builds per Region; delete builds with BatchDeleteBuilds.").into());
    }
    let uuid = Generator::parse("uuid")
        .and_then(|format| format.issue("", &mut *scope.entropy))
        .map_err(|_| internal())?;
    let id = format!("{name}:{uuid}");
    let (mut container, mut guest, mut log) = (None, None, None);
    let (steps, end) = match work {
        Work::Contained(job) => {
            let containers = scope.config().containers.clone().ok_or_else(internal)?;
            let waits = containers.reserve(scope.caller(), &id)?;
            let place = Place {
                containers,
                id: id.clone(),
                taken: true,
            };
            container = Some((place, job));
            let logs = contained_logs(object(&snapshot, "logs"), name, &uuid);
            snapshot.insert("logs".into(), Raw::Object(logs));
            let minutes = if waits { limits.queued } else { limits.timeout };
            (
                Steps::Contained(Course::admitted(now, waits)),
                now + minutes * 60_000,
            )
        }
        Work::Interpreted(plan) => interpreted(*plan, start, now, limits.timeout)?,
        Work::Download => {
            let (plan, work) = download::read(scope, tx, start, &mut snapshot)?;
            guest = work;
            match guest {
                Some(_) => {
                    let end = plan::natural_end(now, &plan, limits.timeout);
                    (Steps::Interpreted(plan), end)
                }
                None => interpreted(plan, start, now, limits.timeout)?,
            }
        }
    };
    if let Steps::Interpreted(plan) = &steps
        && !snapshot.contains_key("logs")
    {
        if guest.is_some() {
            snapshot.insert("logs".into(), default_logs(name, &uuid));
            let event = logs::event(&snapshot, IN_PROGRESS);
            log = match (&scope.config().logs, event) {
                (Some(logs), Some(event)) => logs.prepare(scope.caller(), tx, event)?,
                _ => None,
            };
            if log.is_none() {
                return Err(super::invalid("The service role cannot deliver the default build log to local CloudWatch Logs.").into());
            }
        } else if plan[0].source_error.is_empty() {
            return Err(
                super::invalid("Default build logs require an isolated worker build.").into(),
            );
        }
    }
    let number = tx
        .query_row(
            "INSERT INTO aws_codebuild_numbers(region, project_seq, next) VALUES(?,?,2) \
             ON CONFLICT(region, project_seq) DO UPDATE SET next=next+1 RETURNING next-1",
            (scope.region, project.seq),
            |row| row.get(0),
        )
        .map_err(store::Error::from)?;
    let build = Build {
        id,
        project: name.into(),
        project_seq: project.seq,
        number,
        start: now,
        end,
        stop: None,
        timeout: limits.timeout,
        steps,
        snapshot,
        token: start.token.into(),
        fingerprint: start.fingerprint.into(),
    };
    build.insert(tx, scope.region)?;
    let job = guest.map(|work| Job {
        region: scope.region.into(),
        id: build.id.clone(),
        end: build.end,
        archive: work.archive(scope.region, &scope.arn("build", &build.id), &build),
        has_install: work.installs(),
    });
    Ok(Admission {
        build,
        region: scope.region.into(),
        container,
        job,
        log,
    })
}

fn interpreted(plan: Plan, start: &Start<'_>, now: i64, timeout: i64) -> Result<(Steps, i64)> {
    if start.input.contains_key("environmentVariablesOverride") && plan[0].source_error.is_empty() {
        return Err(super::invalid(
            "environmentVariablesOverride is not supported for this buildspec.",
        )
        .into());
    }
    let end = plan::natural_end(now, &plan, timeout);
    Ok((Steps::Interpreted(plan), end))
}

/// Where the log of a build is whose project does not say it: the documented
/// default group, and a stream of its own.
fn default_logs(name: &str, uuid: &str) -> Raw {
    Raw::Object(contained_logs(None, name, uuid))
}

/// Where the log of a container build is: the documented default group and
/// stream, or the configured group and a stream below its prefix.
fn contained_logs(logs: Option<&Fields>, name: &str, uuid: &str) -> Fields {
    let mut out = logs.cloned().unwrap_or_default();
    let configured = object(&out, "cloudWatchLogs").cloned();
    let cloud_watch = configured.clone().unwrap_or_default();
    if text(&cloud_watch, "status") == "DISABLED" {
        return out;
    }
    let group = match text(&cloud_watch, "groupName") {
        "" => format!("/aws/codebuild/{name}"),
        group => group.into(),
    };
    let stream = match text(&cloud_watch, "streamName") {
        "" => uuid.into(),
        prefix => format!("{prefix}/{uuid}"),
    };
    out.insert("groupName".into(), Raw::String(group));
    out.insert("streamName".into(), Raw::String(stream));
    if configured.is_none() {
        let enabled = Fields::from([("status".into(), Raw::String("ENABLED".into()))]);
        out.insert("cloudWatchLogs".into(), Raw::Object(enabled));
    }
    out
}
