//! One native interpreter run. Never use a host shell or a container daemon.
use std::{
    collections::BTreeMap,
    sync::{
        Arc, Mutex, OnceLock,
        atomic::{AtomicBool, Ordering},
    },
};
use tenka_sim_aws_catalog::{
    container::{ChangeError, End, RUN_LIMIT, Termination as EndReason, outcome},
    store::Row,
};
use tenka_sim_python::{Invocation, Native, Termination, package::Program};

#[derive(Default)]
pub(super) struct Slot(Mutex<Option<Guest>>);
#[derive(Clone)]
pub struct Guest {
    pub arn: String,
    pub region: String,
    pub parent: String,
    cancelled: Arc<AtomicBool>,
}
impl Guest {
    pub fn cancelled(&self) -> bool {
        self.cancelled.load(Ordering::Acquire)
    }
}

struct Lease<'a>(&'a Slot);
impl Drop for Lease<'_> {
    fn drop(&mut self) {
        if let Some(g) = self.0.0.lock().unwrap_or_else(|e| e.into_inner()).take() {
            g.cancelled.store(true, Ordering::Release);
        }
    }
}

pub fn source(args: &[String]) -> Option<Program> {
    let [_, _, code, rest @ ..] = args else {
        return None;
    };
    Some(Program {
        source: code.clone(),
        argv: Some(
            std::iter::once("-c".into())
                .chain(rest.iter().cloned())
                .collect(),
        ),
    })
}

use super::worker::Worker;
pub enum StartError {
    Deadline,
    Failed(String),
}
impl Worker {
    pub fn stop_guest(&self, matches: impl FnOnce(&Guest) -> bool) {
        // Inspect the captured run, never a successor installed during the callback.
        let active = self
            .slot
            .0
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone();
        if let Some(g) = active
            && matches(&g)
        {
            g.cancelled.store(true, Ordering::Release)
        }
    }
    /// The worker obtains the interpreter after publishing the run to stop requests.
    pub fn run_container<'a>(
        &self,
        owner: &Row,
        args: &[String],
        environment: BTreeMap<String, String>,
        acquire: impl FnOnce(&Guest) -> Result<&'a Native, StartError>,
        log: impl FnOnce(&str),
        begin: impl FnOnce(&Guest) -> Result<(), ChangeError> + Send + 'static,
    ) -> (Vec<u8>, End) {
        let guest = Guest {
            arn: owner.arn.clone(),
            region: owner.region.clone(),
            parent: owner.parent.clone(),
            cancelled: Arc::default(),
        };
        {
            let mut slot = self.slot.0.lock().unwrap_or_else(|e| e.into_inner());
            if self.stopped() {
                return (vec![], outcome(true, false, EndReason::Withdrawn));
            }
            if slot.is_some() {
                return (vec![], outcome(false, false, EndReason::Other));
            }
            *slot = Some(guest.clone());
        }
        let _lease = Lease(&self.slot);
        let started = Arc::new(OnceLock::new());
        let record = started.clone();
        let handle = guest.clone();
        let execute = || {
            let native = acquire(&guest)?;
            let bundle = source(args)
                .ok_or_else(|| StartError::Failed("missing program source".into()))?
                .invocation()
                .map_err(|e| StartError::Failed(e.to_string()))?;
            native
                .run(Invocation {
                    code: bundle.code,
                    handler: bundle.handler,
                    event: bundle.event,
                    environment,
                    timeout: RUN_LIMIT,
                    background: true,
                    cancelled: guest.cancelled.clone(),
                    begin: Some(Box::new(move || {
                        let result = begin(&handle);
                        let msg = result.as_ref().err().map(ToString::to_string);
                        let result = result.map_err(|e| match e {
                            ChangeError::Cancelled | ChangeError::Withdrawn => EndReason::Withdrawn,
                            ChangeError::NotStarted(reason) => EndReason::NotStarted(reason),
                            ChangeError::Store(_) => EndReason::Other,
                        });

                        let _ = record.set(result);
                        if let Some(msg) = msg {
                            return Err(std::io::Error::other(msg).into());
                        }
                        Ok(())
                    })),
                    ..Invocation::default()
                })
                .map_err(|e| StartError::Failed(e.to_string()))
        };
        let (execution, error) = match execute() {
            Ok(result) => (result, None),
            Err(err) => (Default::default(), Some(err)),
        };
        let status = Arc::into_inner(started).and_then(OnceLock::into_inner);
        let began = matches!(status, Some(Ok(())));
        let reason = if let Some(Err(e)) = status {
            e
        } else if matches!(error, Some(StartError::Deadline)) {
            EndReason::Deadline
        } else {
            match execution.stopped {
                Some(Termination::MissingResult) => EndReason::MissingResult,
                Some(Termination::Exit(code)) => EndReason::Exit(code),
                Some(Termination::Deadline) => EndReason::Deadline,

                _ => EndReason::Other,
            }
        };
        let cancelled = guest.cancelled();
        if !began
            && !cancelled
            && reason == EndReason::Other
            && let Some(StartError::Failed(message)) = error
        {
            log(&format!(
                "The interpreter for a container could not start: {message}"
            ));
        }
        (execution.logs, outcome(cancelled, began, reason))
    }
}

#[cfg(test)]
mod tests;
