//! What becomes of a Dataflow job: its states, its messages and its counters.
//! The caller supplies the time and stores the job after every change.
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};
use serde::{Deserialize, Serialize};

pub mod wordcount;

use wordcount::{Location, WordCount, shard_name};

/// The runs of a job that the simulator did not finish.
pub const MAX_ATTEMPTS: i64 = 4;

/// The levels of messages, from the least important.
pub const IMPORTANCES: [&str; 6] = [
    "JOB_MESSAGE_IMPORTANCE_UNKNOWN",
    "JOB_MESSAGE_DEBUG",
    "JOB_MESSAGE_DETAILED",
    BASIC,
    WARNING,
    ERROR,
];
const BASIC: &str = "JOB_MESSAGE_BASIC";
const WARNING: &str = "JOB_MESSAGE_WARNING";
const ERROR: &str = "JOB_MESSAGE_ERROR";

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum State {
    #[default]
    Queued,
    Running,
    Done,
    Failed,
    Cancelling,
    Cancelled,
}

impl State {
    const ALL: [Self; 6] = [
        Self::Queued,
        Self::Running,
        Self::Done,
        Self::Failed,
        Self::Cancelling,
        Self::Cancelled,
    ];
    pub fn name(self) -> &'static str {
        match self {
            Self::Queued => "QUEUED",
            Self::Running => "RUNNING",
            Self::Done => "DONE",
            Self::Failed => "FAILED",
            Self::Cancelling => "CANCELLING",
            Self::Cancelled => "CANCELLED",
        }
    }
    pub fn named(text: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|state| state.name() == text)
    }
}

/// A JobMessage.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Message {
    pub id: String,
    pub time: String,
    pub message_text: String,
    pub message_importance: String,
}

/// A MetricUpdate.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Metric {
    pub name: MetricName,
    pub kind: String,
    pub scalar: i64,
    pub update_time: String,
}
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct MetricName {
    pub origin: String,
    pub name: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub context: BTreeMap<String, String>,
}

/// What a launch configures.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Spec {
    #[serde(rename = "templateLocation")]
    pub template: String,
    pub input_file: String,
    pub output: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub temp_location: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
}

#[derive(Clone, Debug, Default)]
pub struct Job {
    pub seq: i64,
    pub location: String,
    pub id: String,
    pub name: String,
    pub state: State,
    pub created: String,
    pub updated: String,
    /// Empty until the first run.
    pub started: String,
    /// Empty until the job is done, failed or cancelled.
    pub ended: String,
    /// The runs that began.
    pub attempts: i64,
    pub spec: Spec,
    pub messages: Vec<Message>,
    pub metrics: Vec<Metric>,
}

impl Job {
    /// A job that was accepted now.
    pub fn accepted(now: &str, id: String, location: &str, name: &str, spec: Spec) -> Self {
        let mut job = Self {
            id,
            location: location.into(),
            name: name.into(),
            created: now.into(),
            updated: now.into(),
            spec,
            ..Self::default()
        };
        job.set(now, State::Queued, BASIC, "The job was created from the template Word_Count and waits for its turn. The simulator runs one job at a time.");
        job
    }

    fn say(&mut self, now: &str, importance: &str, text: impl Into<String>) {
        self.messages.push(Message {
            id: format!("m{:04}", self.messages.len() + 1),
            time: now.into(),
            message_text: text.into(),
            message_importance: importance.into(),
        });
    }

    /// The one way that a stored job changes: its state, with a message.
    fn set(&mut self, now: &str, state: State, importance: &str, text: impl Into<String>) {
        self.say(now, importance, text);
        if self.state != state {
            self.state = state;
            self.updated = now.into();
        }
        match state {
            State::Running if self.started.is_empty() => self.started = now.into(),
            State::Done | State::Failed | State::Cancelled => self.ended = now.into(),
            _ => {}
        }
    }

    /// Starts the next run. A job that cannot run ends instead, and has then
    /// another state than Running.
    pub fn start(&mut self, now: &str) {
        self.attempts += 1;
        match self.state {
            State::Cancelling => self.stop(now),
            _ if self.attempts > MAX_ATTEMPTS => self.fail(now, &format!("The simulator stopped or could not store the result in each of {MAX_ATTEMPTS} runs.")),
            State::Running => self.set(now, State::Running, WARNING, "The simulator stopped or could not store the result during the last run, which wrote no output. The pipeline starts again."),
            _ => self.set(now, State::Running, BASIC, "The pipeline started in the simulator process. There is no worker VM."),
        }
    }

    /// Ends a job whose cancellation was requested.
    pub fn stop(&mut self, now: &str) {
        self.set(
            now,
            State::Cancelled,
            BASIC,
            "The job was cancelled. It wrote no output.",
        );
    }

    pub fn fail(&mut self, now: &str, why: &str) {
        let text = format!("Workflow failed. Causes: {why}");
        self.set(now, State::Failed, ERROR, text);
    }

    /// Ends a job of which the store holds no readable document.
    pub fn give_up(&mut self, now: &str) {
        let text = "The stored job is damaged and cannot run.";
        self.set(now, State::Failed, ERROR, text);
    }

    /// Cancels the job for the caller. A queued job ends at once; the worker
    /// ends a running one. Whether the job changed, or why it cannot.
    pub fn cancel(&mut self, now: &str) -> Result<bool, String> {
        let (state, text) = match self.state {
            State::Queued => (State::Cancelled, "The job was cancelled before it started."),
            State::Running => (
                State::Cancelling,
                "The cancellation of the job was requested.",
            ),
            State::Cancelling => return Ok(false),
            ended => {
                let ended = ended.name();
                return Err(format!("The job has already ended in JOB_STATE_{ended}."));
            }
        };
        self.set(now, state, BASIC, text);
        Ok(true)
    }

    /// Ends the job after its output was written: the bytes and the number of
    /// the objects, whose names begin with that of output.
    pub fn done(
        &mut self,
        now: &str,
        count: &WordCount,
        output: Location<'_>,
        written: usize,
        shards: usize,
    ) {
        let (distinct, input) = (count.words.len(), &self.spec.input_file);
        let read = format!(
            "ReadLines read {} lines ({} bytes) from {} objects that match {input}.",
            count.lines, count.bytes, count.objects
        );
        let counted = format!(
            "WordCount.CountWords counted {} words, {distinct} of them distinct, and {} empty lines.",
            count.tokens, count.empty
        );
        let wrote = format!(
            "WriteCounts wrote {distinct} lines ({written} bytes) to {shards} objects, the first of which is gs://{}/{}.",
            output.bucket,
            shard_name(output.object, 0, shards)
        );
        for text in [read, counted, wrote] {
            self.say(now, BASIC, text);
        }
        let mut add = |origin: &str, name: &str, scalar: i64, context: &[(&str, &str)]| {
            self.metrics.push(Metric {
                name: MetricName {
                    origin: origin.into(),
                    name: name.into(),
                    context: context
                        .iter()
                        .map(|(k, v)| ((*k).into(), (*v).into()))
                        .collect(),
                },
                kind: "Sum".into(),
                scalar,
                update_time: now.into(),
            });
        };
        add(
            "user",
            "emptyLines",
            count.empty,
            &[
                (
                    "namespace",
                    "com.google.cloud.teleport.templates.WordCount$ExtractWordsFn",
                ),
                ("step", "WordCount.CountWords/ParDo(ExtractWords)"),
            ],
        );
        for (step, n) in [
            ("ReadLines/Read.out0", count.lines),
            (
                "WordCount.CountWords/ParDo(ExtractWords).out0",
                count.tokens,
            ),
            (
                "WordCount.CountWords/Count.PerElement.out0",
                distinct as i64,
            ),
            ("MapElements/Map.out0", distinct as i64),
        ] {
            let original = format!("{step}-ElementCount");
            let context = [("output_user_name", step), ("original_name", &original)];
            add("dataflow/v1b3", "ElementCount", n, &context);
        }
        add("simulator", "ObjectsRead", count.objects, &[]);
        add("simulator", "BytesRead", count.bytes, &[]);
        add("simulator", "ObjectsWritten", shards as i64, &[]);
        add("simulator", "BytesWritten", written as i64, &[]);
        self.set(now, State::Done, BASIC, "The job is done.");
    }
}

/// Which jobs a list shows, in the order of the names in the API.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Filter {
    Unknown,
    All,
    Terminated,
    Active,
}

impl Filter {
    pub const ALL: [Self; 4] = [Self::Unknown, Self::All, Self::Terminated, Self::Active];
    pub const NAMES: [&str; 4] = ["UNKNOWN", "ALL", "TERMINATED", "ACTIVE"];

    pub fn takes(self, job: &Job) -> bool {
        match self {
            Self::Unknown | Self::All => true,
            Self::Terminated => !job.ended.is_empty(),
            Self::Active => job.ended.is_empty(),
        }
    }
    /// What the list is ordered by, the largest first: without a filter the
    /// IDs, which begin with the time of their creation, and with one the
    /// active jobs by creation before the others by their end.
    pub fn key(self, job: &Job) -> String {
        match self {
            Self::Unknown => job.id.clone(),
            _ if job.ended.is_empty() => format!("1{}{}", job.created, job.id),
            _ => format!("0{}{}", job.ended, job.id),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn states(job: &Job) -> (State, &str, &str) {
        let last = job.messages.last().unwrap();
        (job.state, &last.message_importance, &last.message_text)
    }

    #[test]
    fn a_job_ends_once_and_runs_again_only_after_a_stop() {
        let mut job = Job::accepted("1", "id".into(), "us-east1", "count", Spec::default());
        let mut queued = job.clone();
        assert_eq!(queued.cancel("2"), Ok(true));
        assert_eq!((queued.state, &*queued.ended), (State::Cancelled, "2"));
        assert_eq!(
            queued.cancel("3").unwrap_err(),
            "The job has already ended in JOB_STATE_CANCELLED."
        );
        job.start("2");
        assert_eq!((job.state, &*job.started), (State::Running, "2"));
        let mut cancelled = job.clone();
        assert_eq!(
            (cancelled.cancel("3"), cancelled.cancel("4")),
            (Ok(true), Ok(false))
        );
        cancelled.start("5");
        assert_eq!(states(&cancelled).0, State::Cancelled);
        for run in 2..=MAX_ATTEMPTS {
            job.start("3");
            assert_eq!(states(&job).1, WARNING, "{run}");
        }
        assert_eq!((&*job.started, &*job.updated), ("2", "2"));
        job.start("4");
        assert_eq!(
            states(&job),
            (
                State::Failed,
                ERROR,
                "Workflow failed. Causes: The simulator stopped or could not store the result in each of 4 runs."
            )
        );
        assert_eq!(job.ended, "4");
        assert_eq!(job.messages[5].id, "m0006");
    }
}
