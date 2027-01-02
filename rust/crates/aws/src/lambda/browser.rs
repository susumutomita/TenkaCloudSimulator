//! One authorized invocation owned by the simulator while the Python worker
//! runs. Only the encoded guest frame and timeout go to the worker. The local
//! SDK channel always uses the role and region captured before execution.
use super::*;
use crate::logs::lambda::Destination;
use std::time::Duration;
use tenka_sim_python::{
    Execution, Termination,
    package::{self, Frame},
};

pub enum Start {
    Ready(Output),
    Run(Box<Pending>),
}

pub struct Pending {
    frame: Vec<u8>,
    timeout: Duration,
    started: (i64, Duration),
    role: String,
    region: String,
    principal: String,
    revision: String,
    dest: Destination,
    mode: Mode,
    header: Option<&'static str>,
}

impl Context<'_> {
    #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
    pub(crate) fn begin_proxy(&self, function: Function, event: Vec<u8>) -> Start {
        self.start(Prepared::run(function, event, Mode::Gateway))
    }

    pub fn begin(&self, request: &Input) -> Start {
        self.start(self.prepare(request))
    }
    pub fn begin_visit(&self, request: &Input) -> Start {
        self.start(url::visit::handle(self, request))
    }
    fn start(&self, prepared: Prepared) -> Start {
        match prepared {
            Prepared::Ready(response) => Start::Ready(response),
            Prepared::Run(call) => {
                let mode = call.mode;
                let header = call.header;
                match self.pending(*call) {
                    Ok(pending) => Start::Run(Box::new(pending)),
                    Err(err) => Start::Ready(mode.render(Err(err), header)),
                }
            }
        }
    }

    fn pending(&self, call: execution::Call) -> Result<Pending> {
        #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
        let proxy_start = matches!(call.mode, Mode::Gateway)
            .then(|| (self.host.unix_millis(), self.host.elapsed()));
        let f = call.function;
        let dest = self.destination(&f)?;
        let timeout = Duration::from_secs(f.timeout.try_into().map_err(|_| Error::internal())?);
        // REST integrations also have a 29-second deadline, including setup.
        #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
        let timeout = if proxy_start.is_some() {
            timeout.min(Duration::from_secs(29))
        } else {
            timeout
        };
        let package = package::validate_code(&f.code, &f.handler).map_err(|_| Error::internal())?;
        let frame = package::encode(
            &package,
            Frame {
                handler: &f.handler,
                event: &call.event,
                environment: f.environment.as_ref().unwrap_or(&BTreeMap::new()),
                context: &execution::context(&f, &dest),
                modules: Some(&bridge::modules()),
                timeout,
                answer: Duration::ZERO,
            },
        )
        .map_err(|_| Error::internal())?;
        let started = (self.host.unix_millis(), self.host.elapsed());
        #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
        let started = proxy_start.unwrap_or(started);
        Ok(Pending {
            frame,
            timeout,
            started,
            role: f.role,
            region: f.region,
            revision: f.revision,
            principal: self.principal.into(),
            dest,
            mode: call.mode,
            header: call.header,
        })
    }
}

impl Pending {
    pub fn frame(&self) -> &[u8] {
        &self.frame
    }
    pub fn timeout_ms(&self) -> u32 {
        self.timeout.as_millis() as u32
    }
    pub fn principal(&self) -> &str {
        &self.principal
    }
    pub fn revision(&self) -> &str {
        &self.revision
    }

    #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
    pub fn remaining_ms(&self, host: &dyn Host) -> u32 {
        if matches!(self.mode, Mode::Gateway) {
            let elapsed = host.elapsed().saturating_sub(self.started.1);
            return self.timeout.saturating_sub(elapsed).as_millis() as u32;
        }
        self.timeout_ms()
    }

    fn expired(&self, host: &dyn Host) -> bool {
        host.elapsed().saturating_sub(self.started.1) >= self.timeout
    }

    /// The embedding simulator resolves the handle and supplies its own
    /// database and SSM key. Recheck the deadline after acquiring the lock.
    pub fn exchange(
        &self,
        state: &Mutex<Connection>,
        host: &dyn Host,
        key: Option<&[u8; 32]>,
        body: &[u8],
    ) -> Option<Vec<u8>> {
        if body.len() > 64 << 10 || self.expired(host) {
            return None;
        }
        let mut db = state.lock().ok()?;
        if self.expired(host) {
            return None;
        }
        Some(bridge::exchange(
            &mut db,
            host,
            &self.role,
            &self.region,
            body,
            key,
        ))
    }

    pub fn finish(self, state: &Mutex<Connection>, host: &dyn Host, output: &[u8]) -> Output {
        let execution = package::decode(output).unwrap_or_else(|_| Execution {
            stopped: Some(Termination::InvalidResult),
            ..Default::default()
        });
        self.complete(state, host, execution)
    }
    pub fn cancel(self, state: &Mutex<Connection>, host: &dyn Host) -> Output {
        self.complete(
            state,
            host,
            Execution {
                stopped: Some(Termination::Cancelled),
                ..Default::default()
            },
        )
    }
    fn complete(self, state: &Mutex<Connection>, host: &dyn Host, mut output: Execution) -> Output {
        if self.expired(host) {
            output.stopped = Some(Termination::Deadline);
        }
        execution::logs(state, host, &self.role, &self.dest, self.started, &output);
        self.mode.render(Ok(output), self.header)
    }
}

#[cfg(test)]
mod tests;
