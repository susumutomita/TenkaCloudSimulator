use super::terminal::Terminal;
use super::*;
use std::{
    sync::{Mutex, Weak},
    time::Duration,
};
use tokio::{sync::watch, time::Instant};
mod lifecycle;
#[cfg(test)]
pub(super) mod tests;
const IDLE: Duration = Duration::from_secs(20 * 60);
const RETURN: Duration = Duration::from_secs(10);
const RETRY: Duration = Duration::from_secs(5);
const PATH: &str = "/latest/meta-data/iam/security-credentials";

struct Grant {
    visit: Visit,
    issued: Mutex<Option<String>>,
}
struct State {
    status: &'static str,
    reason: &'static str,
    used: Instant,
    machine: Option<Arc<dyn Machine>>,
    terminal: Option<Arc<Terminal>>,
    grants: Vec<Arc<Grant>>,
}
impl State {
    fn gone(&self) -> bool {
        matches!(self.status, SUSPENDED | FAILED)
    }
    fn sign(&mut self, visit: &Visit) {
        if !self
            .grants
            .iter()
            .any(|g| Arc::ptr_eq(&visit.alive, &g.visit.alive))
        {
            self.grants.push(Arc::new(Grant {
                visit: visit.clone(),
                issued: Mutex::default(),
            }));
        }
    }
    fn grant(&mut self) -> Option<Arc<Grant>> {
        self.grants.retain(|g| !g.visit.alive.is_cancelled());
        self.grants.last().cloned()
    }
    fn in_use(&mut self) -> bool {
        if self.status == CREATING {
            return self.grant().is_some();
        }
        self.terminal.as_ref().is_some_and(|t| t.readers() > 0) || self.used.elapsed() < RETURN
    }
    fn stop(&mut self, lifetime: &Context, reason: &'static str) {
        if self.reason.is_empty() {
            self.reason = reason;
            self.status = SUSPENDING;
            self.grants.clear();
            lifetime.cancel();
        }
    }
}

pub(super) struct Environment {
    id: String,
    region: String,
    pub(super) lifetime: Context,
    pub(super) opening: tokio::sync::Mutex<()>,
    state: Mutex<State>,
    done: watch::Sender<bool>,
}
type Connection = (Option<Arc<Terminal>>, Arc<dyn Machine>);
impl Environment {
    pub(super) fn running(&self) -> Result<Connection> {
        let state = self.state.lock().unwrap();
        if state.status != RUNNING || self.lifetime.is_cancelled() {
            return Err(Error::NotRunning);
        }
        Ok((
            state.terminal.clone(),
            state.machine.clone().ok_or(Error::NotRunning)?,
        ))
    }
    pub(super) fn touch(&self) {
        self.state.lock().unwrap().used = Instant::now();
    }
    pub(super) fn install(&self, terminal: Arc<Terminal>) -> Result<()> {
        let mut s = self.state.lock().unwrap();
        if s.status != RUNNING || self.lifetime.is_cancelled() {
            return Err(Error::NotRunning);
        }
        s.terminal = Some(terminal);
        Ok(())
    }
}

/// The local metadata router receives a weak handle to exactly one
/// environment. A later machine cannot inherit any of its sign-ins.
#[derive(Clone)]
pub struct Role(Weak<Environment>);
impl Role {
    pub fn answer(&self, ctx: &Context, path: &str) -> Result<Option<String>> {
        let Some(name) = path.strip_prefix(PATH) else {
            return Ok(None);
        };
        let Some(env) = self.0.upgrade() else {
            return Ok(None);
        };
        let Some(grant) = env.state.lock().unwrap().grant() else {
            return Ok(None);
        };
        let visit = &grant.visit;
        if env.lifetime.is_cancelled() {
            return Ok(None);
        }
        match visit.authorize(ctx, &[PUT]) {
            Err(Error::Denied(_) | Error::Visit) => return Ok(None),
            result => result?,
        }
        let principal = visit.identity.role();
        if name.is_empty() || name == "/" {
            return Ok(Some(principal.into()));
        }
        if name.strip_prefix('/') != Some(principal) {
            return Ok(None);
        }
        let mut issued = grant.issued.lock().unwrap();
        if env.lifetime.is_cancelled() || visit.alive.is_cancelled() {
            return Ok(None);
        }
        if issued.is_none() {
            *issued = Some(visit.identity.issue(ctx, &visit.alive, &env.lifetime)?);
        }
        if env.lifetime.is_cancelled() || visit.alive.is_cancelled() {
            return Ok(None);
        }
        Ok(issued.clone())
    }
}

#[derive(Default)]
struct Slot {
    closed: bool,
    current: Option<Arc<Environment>>,
}
pub struct CloudShell {
    lifetime: Context,
    machines: Arc<dyn Machines>,
    slot: Mutex<Slot>,
}
impl CloudShell {
    pub fn new(lifetime: Context, machines: Arc<dyn Machines>) -> Self {
        Self {
            lifetime,
            machines,
            slot: Mutex::default(),
        }
    }
    pub fn open(&self, ctx: &Context, visit: &Visit) -> Result<Status> {
        visit.authorize(
            ctx,
            &[
                "cloudshell:CreateEnvironment",
                GET,
                "cloudshell:StartEnvironment",
                "cloudshell:CreateSession",
            ],
        )?;
        let mut slot = self.slot.lock().unwrap();
        if slot.closed || self.lifetime.is_cancelled() {
            return Err(Error::NotRunning);
        }
        let mut switching = false;
        let mut start = true;
        if let Some(env) = &slot.current {
            let mut state = env.state.lock().unwrap();
            if !state.gone() {
                start = false;
                if env.id == visit.id {
                    if state.status != SUSPENDING {
                        state.sign(visit);
                    }
                } else if state.status != SUSPENDING && state.in_use() {
                    return Err(Error::Busy);
                } else {
                    state.stop(&env.lifetime, "requested");
                    switching = true;
                }
            }
        }
        if start {
            slot.current = Some(self.start(visit)?);
        }
        drop(slot);
        let mut status = self.view(ctx, visit);
        if switching {
            status.status = SUSPENDING.into();
        }
        Ok(status)
    }
    pub fn status(&self, ctx: &Context, visit: &Visit) -> Result<Status> {
        visit.authorize(ctx, &[GET])?;
        Ok(self.view(ctx, visit))
    }
    fn view(&self, ctx: &Context, visit: &Visit) -> Status {
        let current = self.slot.lock().unwrap().current.clone();
        let (status, reason) = current
            .filter(|e| e.id == visit.id)
            .map(|e| {
                let state = e.state.lock().unwrap();
                (state.status, state.reason)
            })
            .unwrap_or((SUSPENDED, ""));
        Status {
            environment_id: visit.id.clone(),
            region: visit.region.clone(),
            status: status.into(),
            reason: reason.into(),
            signed_in: visit.authorize(ctx, &[PUT]).is_ok(),
        }
    }
    pub fn stop(&self, ctx: &Context, visit: &Visit) -> Result<Status> {
        visit.authorize(ctx, &[GET, "cloudshell:StopEnvironment"])?;
        if let Some(e) = &self.slot.lock().unwrap().current
            && e.id == visit.id
        {
            let mut s = e.state.lock().unwrap();
            if !s.gone() {
                s.stop(&e.lifetime, "requested")
            }
        }
        Ok(self.view(ctx, visit))
    }
    pub(super) fn attaching(&self, ctx: &Context, visit: &Visit) -> Result<Arc<Environment>> {
        visit.authorize(ctx, &["cloudshell:CreateSession"])?;
        let env = self
            .slot
            .lock()
            .unwrap()
            .current
            .clone()
            .filter(|e| e.id == visit.id)
            .ok_or(Error::NotRunning)?;
        {
            let mut state = env.state.lock().unwrap();
            if state.status != RUNNING || env.lifetime.is_cancelled() {
                return Err(Error::NotRunning);
            }
            state.sign(visit);
            state.used = Instant::now();
        }
        Ok(env)
    }
}
