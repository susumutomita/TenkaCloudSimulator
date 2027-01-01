//! Runs the accepted jobs, one at a time. A job that a stop of the program or
//! a failure of the store interrupted runs again from its start.
use super::jobs::{load, stamp, store};
use crate::PROJECT;
use crate::front::{Fault, Result, precondition};
use crate::jobs::{Bell, Next, Run, Runs, Work, Worker};
use crate::storage::source::{Trouble, list_objects, read_object, write_text};
use rusqlite::{OptionalExtension, Transaction};
use std::time::Duration;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::dataflow::{
    Job, Spec, State,
    wordcount::{Location, MAX_OUTPUT, Pattern, TooLong, WordCount, compressed, shard_name},
};

const MAX_INPUT: usize = 16 << 20;
const RUN_LIMIT: Duration = Duration::from_secs(60);

pub static BELL: Bell = Bell::new();
/// The one run that goes on, by the ID of its job.
pub static RUNS: Runs = Runs::new();
pub static WORKER: Worker = Worker {
    name: "Dataflow",
    bell: &BELL,
    step,
};

/// Why a pipeline failed, for the messages of its job.
fn failure(why: impl Into<String>) -> Fault {
    precondition(why)
}
impl From<TooLong> for Fault {
    fn from(_: TooLong) -> Self {
        failure(format!(
            "The output is larger than the limit of the simulator, {MAX_OUTPUT} bytes."
        ))
    }
}

/// Runs the next job, if there is one. No transaction is open while it counts.
fn step(work: &Work<'_>) -> Result<Next> {
    let Some(job) = work.transact(|tx| start(tx, work.host))? else {
        return Ok(Next::Bell);
    };
    if job.state != State::Running {
        return Ok(Next::Step);
    }
    let run = RUNS.begin(&job.id);
    let end = work.host.elapsed() + RUN_LIMIT;
    let counted = count(work, &job.spec, &run, end).and_then(|count| Ok((count.shards()?, count)));
    if (work.closing)() {
        return Ok(Next::Step); // The job runs again after the next start.
    }
    let ended = counted.and_then(|(shards, count)| {
        finish(work, job.seq, |tx, job| {
            write(tx, work.host, job, &count, &shards)
        })
    });
    match ended {
        Ok(()) => Ok(Next::Step),
        Err(Fault::Refused(why)) => {
            finish(work, job.seq, |_, job| {
                job.fail(&stamp(work.host), &why.message);
                Ok(())
            })?;
            Ok(Next::Step)
        }
        // start gives up after some attempts.
        Err(error) => Err(error),
    }
}

/// Starts the next job: the one that was interrupted, else the oldest one in
/// the queue. A job that it ends instead has another state than Running.
fn start(tx: &Transaction<'_>, host: &dyn Host) -> Result<Option<Job>> {
    let next: Option<i64> = tx
        .query_row(
            "SELECT seq FROM gcp_dataflow_jobs WHERE project=? AND ended='' ORDER BY state='QUEUED',seq LIMIT 1",
            [PROJECT.get()],
            |r| r.get(0),
        )
        .optional()?;
    let Some(seq) = next else { return Ok(None) };
    let Some((mut job, whole)) = load(tx, "seq=?", &[&seq])? else {
        return Ok(None);
    };
    if whole {
        job.start(&stamp(host));
    } else {
        host.log(&format!(
            "the stored Dataflow job {} is damaged and cannot run",
            job.id
        ));
        job.give_up(&stamp(host));
    }
    store(tx, &job)?;
    Ok(Some(job))
}

/// Ends a running job by work, or as cancelled when that was requested.
fn finish(
    work: &Work<'_>,
    seq: i64,
    end: impl FnOnce(&Transaction<'_>, &mut Job) -> Result<()>,
) -> Result<()> {
    work.transact(|tx| {
        let Some((mut job, true)) = load(tx, "seq=?", &[&seq])? else {
            return Err("the running job is not in the store".into());
        };
        if job.state == State::Cancelling {
            job.stop(&stamp(work.host));
        } else {
            end(tx, &mut job)?;
        }
        store(tx, &job)
    })
}

/// Counts the objects of the input, each read in a transaction of its own.
fn count(work: &Work<'_>, spec: &Spec, run: &Run<'_>, end: Duration) -> Result<WordCount> {
    let broken = || {
        failure(format!(
            "The input is not a valid pattern: {}",
            spec.input_file
        ))
    };
    let input = Location::read(&spec.input_file).ok_or_else(broken)?;
    let pattern = Pattern::read(input.object).ok_or_else(broken)?;
    let goes_on = || {
        if run.stopped() || (work.closing)() {
            return Err(failure("The job was stopped."));
        }
        if work.host.elapsed() >= end {
            let limit = RUN_LIMIT.as_secs() / 60;
            return Err(failure(format!(
                "The job ran over the limit of the simulator, {limit}m0s."
            )));
        }
        Ok(())
    };
    let mut names = work.transact(|tx| match list_objects(tx, input.bucket, &pattern.first) {
        Err(Trouble::NoBucket) => Ok(Vec::new()),
        listed => Ok(listed?),
    })?;
    names.retain(|(name, _)| pattern.matches(name));
    if names.is_empty() {
        return Err(failure(format!(
            "No files matched spec: {}. The simulator reads only buckets of this project in its own Cloud Storage.",
            spec.input_file
        )));
    }
    let (mut count, mut left) = (WordCount::default(), MAX_INPUT);
    for (name, _) in names {
        if compressed(&name) {
            return Err(failure(format!(
                "The simulator does not decompress the input {name}."
            )));
        }
        goes_on()?;
        let object = work.transact(|tx| match read_object(tx, input.bucket, &name, left) {
            Err(Trouble::TooLarge) => Err(failure(format!(
                "The input is larger than the limit of the simulator, {MAX_INPUT} bytes."
            ))),
            Err(Trouble::NoObject) => Err(failure(format!(
                "The input {name} was deleted during the run."
            ))),
            read => Ok(read?),
        })?;
        left = left.saturating_sub(object.data.len());
        count.add(&object.data)?;
    }
    goes_on()?;
    Ok(count)
}

/// Writes the output and ends the job in one transaction, so that a job is
/// done exactly when its output is there.
fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    job: &mut Job,
    count: &WordCount,
    shards: &[String],
) -> Result<()> {
    let output = job.spec.output.clone();
    let output =
        Location::read(&output).ok_or_else(|| failure("The output is not a gs:// path."))?;
    for (index, text) in shards.iter().enumerate() {
        let name = shard_name(output.object, index, shards.len());
        let bucket = output.bucket;
        match write_text(tx, host, bucket, &name, text.as_bytes()) {
            Err(Trouble::NoBucket) => {
                return Err(failure(format!(
                    "The bucket of the output does not exist in this project: {bucket}"
                )));
            }
            Err(Trouble::Refused) => {
                return Err(failure(format!(
                    "Cloud Storage has no room for the output gs://{bucket}/{name}, or the name is too long."
                )));
            }
            written => written?,
        }
    }
    let written = shards.iter().map(String::len).sum();
    job.done(&stamp(host), count, output, written, shards.len());
    Ok(())
}
