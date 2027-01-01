//! The course of one container build. `Host` gives it the container and the
//! service role, `Ledger` the clock and the database of the simulator.
mod artifacts;
mod prepare;
mod script;
mod source;
#[cfg(test)]
mod tests;

use crate::{
    agent::{File, frame::Environment},
    failure::{Cause, Failure, Halt, Result},
    routes::Later,
};
use std::{collections::BTreeMap, io::Read, sync::Arc, time::Duration};
use tenka_sim_catalog_compute::codebuild::{
    Build,
    container::{
        course::{
            self, Course, Exported, FAILED, FAULT, IN_PROGRESS, STOPPED, SUCCEEDED, TIMED_OUT,
        },
        settle::Job,
        spec::{OnFailure, Spec},
    },
    ports::Repositories,
};
use tenka_sim_rules::policy::quoted_key;
use time::{OffsetDateTime, macros::format_description};
use tokio::time::sleep;

/// Gives one build its container and its service role. All requests to AWS
/// services are made as that role.
pub trait Host: Send + Sync {
    /// Start the container and the log. Returns the environment that AWS
    /// clients in the container need.
    fn open(&self) -> impl Future<Output = Result<Environment>> + Send;
    fn log(&self, line: &str) -> impl Future<Output = ()> + Send;
    /// Keep a value out of the log.
    fn hide(&self, value: &str);
    fn object(&self, bucket: &str, key: &str) -> impl Future<Output = Result<Vec<u8>>> + Send;
    fn store(
        &self,
        bucket: &str,
        key: &str,
        data: &[u8],
        metadata: &BTreeMap<&str, String>,
    ) -> impl Future<Output = Result<()>> + Send;
    fn parameter(&self, name: &str) -> impl Future<Output = Result<String>> + Send;
    fn secret(
        &self,
        id: &str,
        stage: &str,
        version: &str,
    ) -> impl Future<Output = Result<String>> + Send;
    fn allows(&self, action: &str, resource: &str) -> impl Future<Output = Result<()>> + Send;
    fn place(&self, files: &[File]) -> impl Future<Output = Result<()>> + Send;
    /// Run a script in the shell that all these scripts share. Its output goes
    /// to the log. An environment starts a new shell, and so does the first
    /// script after one that ended it.
    fn share(
        &self,
        shell: &str,
        script: &str,
        env: Option<&Environment>,
    ) -> impl Future<Output = Result<i32>> + Send;
    /// Run a script in a shell of its own, and return what it prints.
    fn run(&self, shell: &str, script: &str)
    -> impl Future<Output = Result<(i32, Vec<u8>)>> + Send;
    /// Read a directory of the container as a TAR archive whose names are
    /// relative to it.
    fn files<T: Send + 'static>(
        &self,
        directory: &str,
        read: impl FnOnce(&mut dyn Read) -> Result<T> + Send + 'static,
    ) -> impl Future<Output = Result<T>> + Send;
    fn close(&self) -> impl Future<Output = ()> + Send;
    /// Tell the operator which phase the build is in.
    fn reached(&self, phase: &str);
    /// Tell the operator how the build ended, with the message of the first
    /// phase that did not succeed.
    fn ended(&self, status: &str, message: &str);
}

/// The clock of the simulator and what its database keeps about a build.
pub trait Ledger: Send + Sync {
    fn now(&self) -> OffsetDateTime;
    /// Store the course of a build that was not stopped or deleted
    /// (`container::store::save`).
    fn save<'a>(
        &'a self,
        region: &'a str,
        id: &'a str,
        course: &'a Course,
        end: i64,
    ) -> Later<'a, Result<(), String>>;
    /// The name of an available connection to a repository, or why there is
    /// none (Go: cpConnection).
    fn connection<'a>(&'a self, arn: &'a str) -> Later<'a, Result<String, String>>;
}

/// One build on its way through the phases. Only it writes the course.
pub struct Run<H> {
    pub host: H,
    pub ledger: Arc<dyn Ledger>,
    pub repositories: Option<Arc<dyn Repositories>>,
    pub halt: Arc<Halt>,
    pub region: String,
    pub job: Job,
    /// As it was admitted.
    pub build: Build,
    pub stream: String,
    pub arn: String,
    pub project_arn: String,
    pub state: Course,
    pub env: Environment,
    pub end: i64,
    pub failed: bool,
}

fn status(cause: Cause) -> &'static str {
    match cause {
        Cause::Timeout => TIMED_OUT,
        Cause::Stopped => STOPPED,
        Cause::Shutdown => FAULT,
    }
}

fn span(millis: i64) -> Duration {
    Duration::from_millis(u64::try_from(millis).unwrap_or_default())
}

impl<H: Host> Run<H> {
    fn now(&self) -> i64 {
        (self
            .ledger
            .now()
            .unix_timestamp_nanos()
            .div_euclid(1_000_000)) as i64
    }

    async fn log(&self, text: &str) {
        let now = self.ledger.now();
        let time = now.format(format_description!(
            "[year]/[month]/[day] [hour]:[minute]:[second].[subsecond digits:6]"
        ));
        let time = time.unwrap_or_default();
        self.host.log(&format!("[Container] {time} {text}")).await;
    }

    async fn save(&self) -> Result<(), String> {
        let work = self
            .ledger
            .save(&self.region, &self.build.id, &self.state, self.end);
        tokio::time::timeout(Duration::from_secs(5), work)
            .await
            .unwrap_or_else(|_| Err("the database does not answer".into()))
    }

    fn spec(&self) -> Result<&Spec> {
        let spec = self.job.spec.as_ref();
        spec.ok_or_else(|| "the build has no buildspec".into())
    }

    /// Record the start of a phase.
    async fn enter(&mut self, kind: &str) -> Result<()> {
        self.state.phases.push(course::Phase {
            kind: kind.into(),
            status: IN_PROGRESS.into(),
            start: self.now(),
            ..course::Phase::default()
        });
        self.save().await?;
        self.host.reached(kind);
        self.log(&format!("Entering phase {kind}")).await;
        Ok(())
    }

    /// Record how a phase ended, and report whether it succeeded.
    async fn leave(&mut self, result: Result<()>) -> bool {
        let (now, cause) = (self.now(), self.halt.cause());
        let Some(phase) = self.state.phases.last_mut() else {
            return false;
        };
        phase.end = now.max(phase.start);
        phase.status = match (cause, &result) {
            (Some(cause), _) => status(cause),
            (None, Ok(())) => SUCCEEDED,
            (None, Err(failure)) => {
                phase.code = failure.code().into();
                phase.message = failure.message.clone();
                FAILED
            }
        }
        .into();
        let phase = phase.clone();
        let succeeded = phase.status == SUCCEEDED;
        self.failed |= !succeeded;
        let course::Phase {
            kind,
            status,
            code,
            message,
            ..
        } = phase;
        self.log(&format!("Phase complete: {kind} State: {status}"))
            .await;
        self.log(&format!(
            "Phase context status code: {code} Message: {message}"
        ))
        .await;
        succeeded
    }

    /// Keep a build in QUEUED until its turn. Its timeout begins only then. A
    /// build that reads as TIMED_OUT by the clock of the simulator never runs
    /// any more, even when its turn comes before the timer ends.
    async fn wait(&mut self, turn: impl Future<Output = ()>) {
        let Some(phase) = self.state.phases.last().filter(|p| p.status == IN_PROGRESS) else {
            return;
        };
        let start = phase.start;
        self.host.reached(&phase.kind);
        let limit = span(self.end - self.build.start);
        tokio::select! {
            biased;
            _ = self.halt.ended() => return,
            () = turn => {}
            () = sleep(limit) => return self.halt.end(Cause::Timeout),
        }
        let now = self.now().max(start);
        if now >= self.end {
            return self.halt.end(Cause::Timeout);
        }
        if let Some(phase) = self.state.phases.last_mut() {
            (phase.status, phase.end) = (SUCCEEDED.into(), now);
        }
        self.end = now + self.build.timeout * 60_000;
    }

    /// Run the build once `turn` is ready. Returns when its end is stored.
    pub async fn main(mut self, turn: impl Future<Output = ()>) {
        self.wait(turn).await;
        let halt = self.halt.clone();
        if halt.cause().is_none() {
            let limit = sleep(span(self.build.timeout * 60_000));
            let course = self.course();
            tokio::pin!(limit, course);
            let mut late = false;
            loop {
                tokio::select! {
                    biased;
                    () = &mut course => break,
                    () = &mut limit, if !late => {
                        late = true;
                        halt.end(Cause::Timeout);
                    }
                }
            }
        }
        self.state.status = match halt.cause() {
            Some(cause) => status(cause),
            None if self.now() >= self.end => TIMED_OUT,
            None if self.failed => FAILED,
            None => SUCCEEDED,
        }
        .into();
        // The container is gone before the build reads as complete.
        self.host.close().await;
        if self.state.status != TIMED_OUT {
            self.end = self.now().min(self.end);
        }
        for _ in 0..3 {
            if self.save().await.is_ok() {
                break;
            }
            sleep(Duration::from_secs(1)).await;
        }
        let failed = self.state.phases.iter().find(|p| p.status != SUCCEEDED);
        let message = failed.map_or("", |phase| &phase.message);
        self.host.ended(&self.state.status, message);
    }

    /// Follow the documented phase transitions: a failed INSTALL or PRE_BUILD
    /// ends the commands, a failed BUILD still runs POST_BUILD, and
    /// UPLOAD_ARTIFACTS is attempted once the build phase was reached.
    async fn course(&mut self) {
        let halt = self.halt.clone();
        // A phase that the end of the build cut off still records that end.
        macro_rules! phase {
            ($kind:expr, $work:expr) => {{
                halt.cause().is_none() && {
                    let result = match self.enter($kind).await {
                        Ok(()) => halt.limit($work).await,
                        Err(failure) => Err(failure),
                    };
                    self.leave(result).await
                }
            }};
        }
        if !phase!("PROVISIONING", self.provision()) || !phase!("DOWNLOAD_SOURCE", self.prepare()) {
            return;
        }
        let Some(spec) = self.job.spec.clone() else {
            return;
        };
        let mut built = false;
        for (i, phase) in spec.phases.iter().enumerate() {
            built |= i == 2;
            let kind = ["INSTALL", "PRE_BUILD", "BUILD", "POST_BUILD"][i];
            let succeeded = phase!(kind, self.commands(&phase.commands, &phase.finally));
            let goes_on = match phase.on_failure {
                OnFailure::Abort => false,
                OnFailure::Continue => true,
                OnFailure::Default => i >= 2,
            };
            if !succeeded && !goes_on {
                break;
            }
        }
        // The shell ends with the last command. An EXIT trap of the build runs now.
        let _ = halt
            .limit(self.host.share(&spec.shell, "exit\n", None))
            .await;
        if built {
            let _ = phase!("UPLOAD_ARTIFACTS", self.upload());
        }
        let _ = phase!("FINALIZING", self.export());
    }

    async fn provision(&mut self) -> Result<()> {
        self.env = self.host.open().await?;
        Ok(())
    }

    /// Run the commands of one phase until one fails, and then its finally
    /// block.
    async fn commands(&self, commands: &[String], finally: &[String]) -> Result<()> {
        let shell = &self.spec()?.shell;
        let mut result = Ok(());
        for block in [commands, finally] {
            for command in block {
                self.log(&format!("Running command {command}")).await;
                let script = script::command(command, !self.failed && result.is_ok());
                let answer = self.host.share(shell, &script, None).await;
                let code = *answer.as_ref().unwrap_or(&0);
                let Err(failure) = answer.and_then(|code| match code {
                    0 => Ok(()),
                    code => Err(Failure::coded(
                        "COMMAND_EXECUTION_ERROR",
                        format!(
                            "Error while executing command: {command}. Reason: exit status {code}"
                        ),
                    )),
                }) else {
                    continue;
                };
                self.log(&format!(
                    "Command did not exit successfully {command} exit status {code}"
                ))
                .await;
                result = result.and(Err(failure));
                break;
            }
        }
        result
    }

    /// The text that a shell word expands to.
    async fn evaluate(&self, word: &str) -> Result<String> {
        let shell = &self.spec()?.shell;
        let (code, output) = self.host.run(shell, &script::expand(word)).await?;
        if code != 0 {
            return Err(format!("the shell cannot evaluate {}", quoted_key(word)).into());
        }
        Ok(String::from_utf8_lossy(&output).into_owned())
    }

    /// Read the exported variables after the last command.
    async fn export(&mut self) -> Result<()> {
        for name in self.spec()?.exported.clone() {
            let value = self.evaluate(&format!("${{{name}-}}")).await?;
            self.state.exported.push(Exported { name, value });
        }
        Ok(())
    }
}
