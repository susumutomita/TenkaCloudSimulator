//! The steps of the work beside the requests. Each of them holds the state
//! only for its own transactions, never while a repository or a receiver of
//! events answers.
use super::{
    Result, SERVICE,
    events::{self, LIFE_MS},
    job::{Job, pipeline},
    plan::{Action, Plan},
    source::{Started, connection},
    source_key,
    work::{Order, Sources, Task},
};
use rusqlite::params;
use serde_json::json;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::plain,
    references::Error,
    store::{Row, read},
};

const ATTEMPTS: usize = 4;

/// The state of the process for work beside the requests.
pub trait Desk {
    /// Run a change for a Region in a transaction of its own.
    fn change(
        &self,
        region: &str,
        change: &mut dyn FnMut(&Job<'_, '_>) -> Result<()>,
    ) -> Result<()>;
    /// Milliseconds since 1970.
    fn now(&self) -> i64;
    /// Wait for a second. False when the process ends.
    fn pause(&self) -> bool;
    fn closing(&self) -> bool;
    fn log(&self, line: &str);
}

type Refs = BTreeMap<String, String>;

/// Run a change that gives a value.
fn change<T>(
    desk: &dyn Desk,
    region: &str,
    mut change: impl FnMut(&Job<'_, '_>) -> Result<T>,
) -> Result<T> {
    let mut value = None;
    desk.change(region, &mut |job| {
        value = Some(change(job)?);
        Ok(())
    })?;
    value.ok_or_else(|| super::broken("a change gave no value"))
}

/// Whether an error says that the change has no place any more, so that it
/// fails again in each attempt.
fn refused(error: &Error) -> bool {
    matches!(error, Error::Modeled(failure) if failure.fault.kind != "internal")
}

/// Do what a pipeline waits for.
pub fn work(desk: &dyn Desk, sources: &Sources, task: &Task) {
    match task {
        Task::Read(order) => fetch(desk, sources, order),
        Task::Advance { region, pipeline } => {
            // The next request for the pipeline takes a step that fails here.
            if let Err(error) = change(desk, region, |job| job.with(pipeline, |_| Ok(())))
                && !refused(&error)
            {
                desk.log(&format!(
                    "The pipeline {pipeline} waits for its next request: {error:?}"
                ));
            }
        }
    }
}

/// Read the repository of a source action and store what it answered.
fn fetch(desk: &dyn Desk, sources: &Sources, order: &Order) {
    let read = sources.read(&order.fetch, &|line| desk.log(line));
    // An interrupted action continues with the next start of the simulator.
    let mut attempt = 0;
    while !desk.closing() {
        attempt += 1;
        let stored = change(desk, &order.region, |job| {
            job.with(&order.pipeline, |row| job.fetched(row, order, &read))
        });
        let Err(error) = stored else { break };
        if refused(&error) || attempt == ATTEMPTS {
            desk.log(&format!(
                "A source action of the pipeline {} was not stored: {error:?}",
                order.pipeline
            ));
            break;
        }
        if !desk.pause() {
            break;
        }
    }
    sources.done(order);
}

/// Deliver the noted events, the oldest first.
pub fn send(desk: &dyn Desk, sources: &Sources) {
    let Some(receiver) = &sources.events else {
        return;
    };
    let run = || -> Result<()> {
        loop {
            let (events, more) = change(desk, "", |job| events::noted(job.tx))?;
            for event in events {
                if desk.closing() {
                    return Ok(());
                }
                if let Err(reason) = receiver.send(&event) {
                    if desk.now() - event.at < LIFE_MS {
                        desk.log(&format!(
                            "Events of pipelines wait for their delivery: {reason}"
                        ));
                        return Ok(());
                    }
                    desk.log(&format!(
                        "An event of the pipeline {} was given up: {}: {reason}",
                        event.pipeline, event.state
                    ));
                }
                change(desk, "", |job| events::delivered(job.tx, &event))?;
            }
            if !more {
                return Ok(());
            }
        }
    };
    if let Err(error) = run() {
        desk.log(&format!(
            "Events of pipelines wait for their delivery: {error:?}"
        ));
    }
}

/// Start the pipelines whose branches or tags changed, and continue source
/// actions that an earlier process left.
pub fn watch(desk: &dyn Desk, sources: &Sources) {
    let pipelines = match change(desk, "", |job| {
        Ok(read::list_kind(job.tx, SERVICE, "pipeline")?)
    }) {
        Ok(pipelines) => pipelines,
        Err(error) => {
            desk.log(&format!(
                "The sources of pipelines were not checked: {error:?}"
            ));
            return;
        }
    };
    let mut seen = BTreeMap::new();
    for row in pipelines {
        if desk.closing() {
            return;
        }
        if let Err(reason) = check(desk, sources, &row, &mut seen)
            && !desk.closing()
        {
            desk.log(&format!(
                "The sources of the pipeline {} were not checked: {reason}",
                row.arn
            ));
        }
    }
}

fn check(
    desk: &dyn Desk,
    sources: &Sources,
    row: &Row,
    seen: &mut BTreeMap<(String, String), Refs>,
) -> std::result::Result<(), String> {
    let region = row.region.as_str();
    let wrong = |error: Error| format!("{error:?}");
    // A request for the pipeline would also continue these actions.
    change(desk, region, |job| {
        let open: i64 = job.tx.query_row(
            "SELECT count(*) FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND json_extract(detail,'$.fetch') IS NOT NULL",
            [&row.arn],
            |row| row.get(0),
        )?;
        if open > 0 {
            job.with(&row.name, |_| Ok(()))?;
        }
        Ok(())
    })
    .map_err(wrong)?;
    let declaration = plain(&row.document).map_err(wrong)?;
    let (Ok(plan), Some(repositories)) = (
        Plan::of(&declaration, region),
        sources.repositories.as_ref(),
    ) else {
        return Ok(()); // Only a pipeline that can run starts.
    };
    for action in &plan.stages[0].actions {
        let Some(source) = plan
            .watched
            .get(&action.name)
            .and_then(|_| plan.sources.get(&action.name))
        else {
            continue;
        };
        let arn = action.option("ConnectionArn");
        let Ok(name) = change(desk, region, |job| connection(job.tx, arn)).map_err(wrong)? else {
            continue;
        };
        let repository = action.option("FullRepositoryId");
        let key = (name, repository.to_owned());
        if !seen.contains_key(&key) {
            let refs = repositories
                .refs(&key.0, repository)
                .map_err(|unread| format!("{unread:?}"))?;
            seen.insert(key.clone(), refs);
        }
        changed(desk, row, action, source, &seen[&key]).map_err(wrong)?;
    }
    Ok(())
}

/// Start the pipeline once for each of its refs that changed.
fn changed(desk: &dyn Desk, row: &Row, action: &Action, source: &str, refs: &Refs) -> Result<()> {
    change(desk, &row.region, |job| {
        let Some(row) = pipeline(job.tx, &row.arn)? else {
            return Ok(());
        };
        if source != source_key(&plain(&row.document)?, &action.name) {
            return Ok(());
        }
        let before = job
            .find::<String>(
                "SELECT refs FROM aws_codepipeline_sources WHERE pipeline=? AND action=? AND source=?",
                params![row.arn, action.name, source],
            )?
            .map(|text| {
                serde_json::from_str::<Refs>(&text)
                    .map_err(|_| super::broken("invalid stored refs"))
            })
            .transpose()?;
        if before.as_ref() == Some(refs) {
            return Ok(());
        }
        job.with(&row.name, |row| {
            job.remember(row, &action.name, source, refs, true)?;
            let declaration = plain(&row.document)?;
            let (Some(before), Ok(plan)) = (&before, Plan::of(&declaration, job.region)) else {
                return Ok(());
            };
            let Some(watched) = plan.watched.get(&action.name) else {
                return Ok(());
            };
            for (name, commit) in refs {
                if before.get(name) == Some(commit) || !watched.starts(name) {
                    continue;
                }
                let mut pin = json!({"commit": commit});
                if let Some(branch) = name.strip_prefix("refs/heads/") {
                    pin["branch"] = branch.into();
                }
                let begun = job.begin(
                    row,
                    &Started {
                        kind: "WebhookV2",
                        detail: action.option("ConnectionArn"),
                        token: None,
                        pins: json!({&action.name: pin}),
                    },
                );
                match begun {
                    Err(error) if !refused(&error) => return Err(error),
                    _ => {}
                }
                // The first of several changes takes the source stage before
                // the next one.
                job.advance(row)?;
            }
            Ok(())
        })
    })
}
