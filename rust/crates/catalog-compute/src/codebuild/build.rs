//! The stored builds and how they read at a moment.
use super::{
    MODEL,
    container::course::{Course, View},
    plan::{self, Plan},
};
use rusqlite::{Connection, OptionalExtension, Params};
use serde::Serialize;
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    raw::{Raw, encode, json_object},
    store::{Error, Result},
    value::{Failure, stamp},
};
use tenka_sim_rules::aws::codebuild::RETENTION;
use time::OffsetDateTime;

pub(super) const COLUMNS: &str = "id, project, project_seq, number, start_ms, end_ms, stop_ms, \
     timeout_min, plan, snapshot, token, fingerprint";
/// A build whose history is still retained at the bound time.
pub(super) const LIVE: &str = "COALESCE(stop_ms, end_ms) + ? > ?";
const SNAPSHOT: &str = "stored CodeBuild build snapshot is corrupt; preserved for explicit repair";
const PLAN: &str = "stored CodeBuild build plan is corrupt; preserved for explicit repair";

/// What a build does, in the column that holds its plan.
#[derive(Clone, Debug, PartialEq)]
pub enum Steps {
    Interpreted(Plan),
    Contained(Course),
}

#[derive(Clone, Debug, PartialEq)]
pub struct Build {
    pub id: String,
    pub project: String,
    /// The identity of the project. One of another store has a negative one.
    pub project_seq: i64,
    pub number: i64,
    /// Milliseconds since 1970.
    pub start: i64,
    pub end: i64,
    pub stop: Option<i64>,
    /// Minutes.
    pub timeout: i64,
    pub steps: Steps,
    /// The members of the project that the build reports as they were.
    pub snapshot: Fields,
    pub token: String,
    pub fingerprint: String,
}

/// The text that encoding/json gives a value.
pub fn stored(value: &impl Serialize) -> Result<String> {
    let text = serde_json::to_string(value).map_err(|_| Error::Invalid(PLAN))?;
    let mut out = String::with_capacity(text.len());
    for c in text.chars() {
        match c {
            '<' => out.push_str(r"\u003c"),
            '>' => out.push_str(r"\u003e"),
            '&' => out.push_str(r"\u0026"),
            '\u{2028}' => out.push_str(r"\u2028"),
            '\u{2029}' => out.push_str(r"\u2029"),
            c => out.push(c),
        }
    }
    Ok(out)
}

pub(super) fn object<'a>(fields: &'a Fields, key: &str) -> Option<&'a Fields> {
    match fields.get(key) {
        Some(Raw::Object(fields)) => Some(fields),
        _ => None,
    }
}

fn steps(plan: &str, start: i64, end: i64, timeout: i64) -> Option<Steps> {
    if timeout < 1 {
        return None;
    }
    if plan.starts_with('{') {
        let course = Course::read(plan).ok()?;
        return (end <= course.latest(start, timeout)).then_some(Steps::Contained(course));
    }
    let plan = serde_json::from_str::<Plan>(plan).ok()?;
    (plan.iter().all(|phase| phase.seconds >= 0) && end == plan::natural_end(start, &plan, timeout))
        .then_some(Steps::Interpreted(plan))
}

/// The one build that `rest` selects, or none.
pub(super) fn select(db: &Connection, rest: &str, args: impl Params) -> Result<Option<Build>> {
    let sql = format!("SELECT {COLUMNS} FROM aws_codebuild_builds WHERE {rest}");
    let row = db.query_row(&sql, args, |row| {
        let build = Build {
            id: row.get(0)?,
            project: row.get(1)?,
            project_seq: row.get(2)?,
            number: row.get(3)?,
            start: row.get(4)?,
            end: row.get(5)?,
            stop: row.get(6)?,
            timeout: row.get(7)?,
            steps: Steps::Interpreted(Plan::default()),
            snapshot: Fields::new(),
            token: row.get(10)?,
            fingerprint: row.get(11)?,
        };
        Ok((build, row.get::<_, String>(8)?, row.get::<_, String>(9)?))
    });
    let Some((mut build, plan, snapshot)) = row.optional()? else {
        return Ok(None);
    };
    build.snapshot = json_object(snapshot.as_bytes()).map_err(|_| Error::Invalid(SNAPSHOT))?;
    build.steps =
        steps(&plan, build.start, build.end, build.timeout).ok_or(Error::Invalid(PLAN))?;
    Ok(Some(build))
}

/// A build whose history is still retained at `now`.
pub fn find(db: &Connection, region: &str, id: &str, now: i64) -> Result<Option<Build>> {
    let live = format!("region=? AND id=? AND {LIVE}");
    select(db, &live, (region, id, RETENTION, now))
}

/// Who a running build is. It comes from the stored build, never from what
/// the build says about itself.
#[derive(Clone, Debug)]
pub struct Identity {
    pub region: String,
    pub role: String,
    pub project: String,
}

/// The identity of a build that runs at `now`, or none.
pub fn active(db: &Connection, region: &str, id: &str, now: i64) -> Result<Option<Identity>> {
    Ok(find(db, region, id, now)?
        .filter(|build| !build.view(now).complete)
        .map(|build| Identity {
            region: region.into(),
            role: build.role().into(),
            project: build.project,
        }))
}

fn time(millis: i64) -> std::result::Result<Raw, Failure> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(millis) * 1_000_000)
        .map(|time| Raw::String(stamp::format(time)))
        .map_err(|_| tenka_sim_aws_catalog::attach::internal())
}

impl Build {
    pub fn role(&self) -> &str {
        text(&self.snapshot, "serviceRole")
    }

    pub fn view(&self, now: i64) -> View {
        match &self.steps {
            Steps::Contained(course) => course.view(self.end, self.stop, now),
            Steps::Interpreted(plan) => {
                let view = plan::timeline(self.start, plan, self.timeout, self.stop, now);
                let source = object(&self.snapshot, "source");
                if source.is_some_and(|source| text(source, "type") == "S3") {
                    return plan::downloaded(view, self.start, plan);
                }
                view
            }
        }
    }

    pub(super) fn insert(&self, db: &Connection, region: &str) -> Result<()> {
        let plan = match &self.steps {
            Steps::Interpreted(plan) => stored(plan)?,
            Steps::Contained(course) => course.text(),
        };
        let snapshot = encode(&Raw::Object(self.snapshot.clone()))?;
        let snapshot = String::from_utf8(snapshot).map_err(|_| Error::Invalid(SNAPSHOT))?;
        db.execute(
            &format!(
                "INSERT INTO aws_codebuild_builds({COLUMNS}, region) \
                 VALUES(?,?,?,?,?,?,NULL,?,?,?,?,?,?)"
            ),
            rusqlite::params![
                self.id,
                self.project,
                self.project_seq,
                self.number,
                self.start,
                self.end,
                self.timeout,
                plan,
                snapshot,
                self.token,
                self.fingerprint,
                region
            ],
        )?;
        Ok(())
    }

    /// The Build structure of the service at `now`, with times as text.
    pub(super) fn render(
        &self,
        region: &str,
        account: &str,
        now: i64,
    ) -> std::result::Result<Raw, Failure> {
        let text = |text: &str| Raw::String(text.into());
        let number = |n: i64| Raw::Number(n.to_string());
        let view = self.view(now);
        let mut out = Fields::from([
            ("id".into(), text(&self.id)),
            (
                "arn".into(),
                Raw::String(super::arn(region, account, "build", &self.id)),
            ),
            ("buildNumber".into(), number(self.number)),
            ("projectName".into(), text(&self.project)),
            ("startTime".into(), time(self.start)?),
            ("currentPhase".into(), text(&view.current)),
            ("buildStatus".into(), text(&view.status)),
            ("buildComplete".into(), Raw::Bool(view.complete)),
            ("timeoutInMinutes".into(), number(self.timeout)),
        ]);
        out.extend(self.snapshot.clone());
        if let Steps::Contained(course) = &self.steps {
            let exported = course.exported.iter().map(|variable| {
                Raw::Object(Fields::from([
                    ("name".into(), text(&variable.name)),
                    ("value".into(), text(&variable.value)),
                ]))
            });
            out.insert(
                "exportedEnvironmentVariables".into(),
                Raw::Array(exported.collect()),
            );
            if !course.artifacts.is_empty() {
                let artifacts = course.artifacts.iter();
                let artifacts = artifacts.map(|(k, v)| (k.clone(), text(v))).collect();
                out.insert("artifacts".into(), Raw::Object(artifacts));
            }
        }
        let mut phases = Vec::with_capacity(view.phases.len() + 1);
        for phase in &view.phases {
            let mut item = Fields::from([
                ("phaseType".into(), text(&phase.kind)),
                ("phaseStatus".into(), text(&phase.status)),
                ("startTime".into(), time(phase.start)?),
            ]);
            if phase.status != "IN_PROGRESS" {
                item.insert("endTime".into(), time(phase.end)?);
                let seconds = (phase.end - phase.start) / 1000;
                item.insert("durationInSeconds".into(), number(seconds));
            }
            if !phase.code.is_empty() {
                let context = Fields::from([
                    ("statusCode".into(), text(&phase.code)),
                    ("message".into(), text(&phase.message)),
                ]);
                item.insert("contexts".into(), Raw::Array(vec![Raw::Object(context)]));
            }
            phases.push(Raw::Object(item));
        }
        if view.complete {
            out.insert("endTime".into(), time(view.end)?);
            phases.push(Raw::Object(Fields::from([
                ("phaseType".into(), text("COMPLETED")),
                ("startTime".into(), time(view.end)?),
            ])));
        }
        out.insert("phases".into(), Raw::Array(phases));
        Ok(Raw::Object(out))
    }
}

/// Remove what nothing reads again: the history past its time, and the
/// counters of local projects that are gone. An empty history says nothing
/// about the life of a project in another store.
pub(super) fn retire(db: &Connection, region: &str, now: i64) -> Result<()> {
    db.execute(
        &format!("DELETE FROM aws_codebuild_builds WHERE region=? AND NOT ({LIVE})"),
        (region, RETENTION, now),
    )?;
    db.execute(
        "DELETE FROM aws_codebuild_numbers WHERE region=? AND project_seq>0 AND project_seq NOT IN \
         (SELECT seq FROM aws_catalog_resources WHERE service=? AND region=? AND kind='project')",
        (region, MODEL, region),
    )?;
    Ok(())
}
