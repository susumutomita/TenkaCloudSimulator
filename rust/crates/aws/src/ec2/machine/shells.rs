//! The machine behind AWS CloudShell. It belongs to no stack and no VPC, and
//! no operation of EC2 or Systems Manager shows or reaches it.
use super::{Instances, Machine, Purpose, Terminals, hex};
use crate::{
    cloudshell::{self, Launching, Pending, Role},
    ec2::vm_journal,
};
use anyhow::{Context as _, Result};
use http::{Method, Request, Response, StatusCode};
use std::{
    sync::{Arc, OnceLock},
    time::Duration,
};
use tenka_sim_guest::{
    battle::instance::{
        Plan,
        sessions::{Backend, Entry, Target},
    },
    qga::Context,
    session::Driver,
};
use tokio::{sync::watch, time::Instant};

/// Begins the ID of a machine. No instance of Amazon EC2 has such an ID.
const PREFIX: &str = "cloudshell-";
/// The start script. It needs only what every bundle has.
const SETUP: &str = include_str!("shells/setup.sh");
const OPEN: Duration = Duration::from_secs(15);

/// What the machine has instead of a stack: the credentials of the person who
/// opened it, and a start script that reports its end.
pub(crate) struct Setup {
    role: Role,
    done: watch::Sender<bool>,
}
impl Setup {
    pub(super) fn role(&self, ctx: &Context, path: &str) -> Result<Option<String>> {
        Ok(self.role.answer(ctx, path)?)
    }
    /// Answers a request of the machine that has a valid metadata token.
    pub(super) fn serve(&self, request: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        if request.method() != Method::PUT {
            return None;
        }
        self.done.send_replace(true);
        let mut reply = Response::default();
        *reply.status_mut() = StatusCode::NO_CONTENT;
        Some(reply)
    }
    async fn finished(&self, ctx: &Context, machine: &Context) -> Result<()> {
        let mut done = self.done.subscribe();
        let result = tokio::select! {
            biased;
            _ = done.wait_for(|done| *done) => return Ok(()),
            _ = machine.cancelled() => machine.check(),
            _ = ctx.cancelled() => ctx.check(),
        };
        result.context("the machine of CloudShell did not finish its start script")
    }
}

pub struct Shells {
    instances: Arc<Instances>,
    sessions: Arc<Backend<Terminals>>,
}
impl Shells {
    pub fn new(instances: Arc<Instances>, sessions: Arc<Backend<Terminals>>) -> Arc<Self> {
        Arc::new(Self {
            instances,
            sessions,
        })
    }
    fn prepare(&self, region: &str) -> Result<(Arc<Guest>, Plan)> {
        let id = format!("{PREFIX}{}", hex(&self.instances.host().random::<16>()?));
        let script = SETUP.replace("@REGION@", region).into_bytes();
        let images = self.instances.runtime.images();
        let plan = images.standalone(region, &id, script)?;
        let guest = Arc::new(Guest {
            instances: self.instances.clone(),
            sessions: self.sessions.clone(),
            target: Target {
                region: region.into(),
                stack_id: id.clone(),
                instance_id: id,
            },
            running: OnceLock::new(),
            over: Context::default(),
        });
        guest.over.cancel();
        Ok((guest, plan))
    }
}
impl cloudshell::Machines for Shells {
    fn launch<'a>(&'a self, ctx: &'a Context, region: &'a str, role: Role) -> Launching<'a> {
        Box::pin(async move {
            let (guest, plan) = match self.prepare(region) {
                Ok(prepared) => prepared,
                Err(e) => return (None, Some(e.into())),
            };
            let setup = Arc::new(Setup {
                role,
                done: watch::channel(false).0,
            });
            // A start may block on the database and the network state.
            let (starting, ctx) = (guest.clone(), ctx.clone());
            let handle = self.instances.handle.clone();
            let started = tokio::task::spawn_blocking(move || {
                handle.block_on(starting.start(&ctx, plan, setup))
            });
            let result = started.await.context("the start was interrupted").flatten();
            if let Err(e) = &result {
                (self.instances.host().log)(&format!("CloudShell did not start: {e:#}"));
            }
            let guest: Arc<dyn cloudshell::Machine> = guest;
            (Some(guest), result.err().map(Into::into))
        })
    }
}

struct Running {
    lifetime: Context,
    terminal: Arc<Entry>,
}
/// The machine of one environment.
struct Guest {
    instances: Arc<Instances>,
    sessions: Arc<Backend<Terminals>>,
    target: Target,
    running: OnceLock<Running>,
    /// For a machine that did not start.
    over: Context,
}
impl Guest {
    async fn start(&self, ctx: &Context, plan: Plan, setup: Arc<Setup>) -> Result<()> {
        let host = self.instances.host();
        let purpose = Purpose::Shell(setup.clone());
        let launch = self.instances.runtime.launch(
            ctx,
            plan,
            |owner, plan| Machine::new(ctx, host, owner, plan, purpose),
            async |receipt| setup.finished(ctx, &receipt.lifetime).await,
        );
        let receipt = launch.await?;
        let running = Running {
            lifetime: receipt.lifetime.clone(),
            terminal: receipt
                .terminal()
                .context("the machine of CloudShell has no terminal")?,
        };
        let _ = self.running.set(running);
        Ok(())
    }
    async fn finish(&self, ctx: &Context) -> Result<()> {
        let (runtime, t) = (&self.instances.runtime, &self.target);
        if !runtime.reserved(&t.instance_id) {
            return Ok(()); // Its start did not get as far as a file or a process.
        }
        runtime
            .wait_cleanup(ctx, &t.region, &t.stack_id, &t.instance_id)
            .await
            .context("the machine of CloudShell still runs")?;
        if let Some(running) = self.running.get() {
            self.sessions.forget(ctx, &running.terminal).await?;
        }
        // Also those of machines that an earlier run of the simulator left.
        vm_journal::forget(&self.instances.host().db, ctx, PREFIX)?;
        runtime.forget(&t.region, &t.stack_id, &t.instance_id)
    }
}
impl cloudshell::Machine for Guest {
    fn open<'a>(&'a self, ctx: &'a Context, rows: u16, cols: u16) -> Pending<'a, Arc<Driver>> {
        Box::pin(async move {
            let driver = self.sessions.open(ctx, &self.target).await?;
            let opening = ctx.child(Instant::now() + OPEN);
            let id = self.instances.host().random();
            let id = id.map_err(anyhow::Error::from)?;
            if let Err(e) = driver.open(&opening, id, rows, cols).await {
                driver.revoke();
                return Err(e.into());
            }
            Ok(driver)
        })
    }
    fn ended(&self) -> &Context {
        self.running.get().map_or(&self.over, |r| &r.lifetime)
    }
    fn stop<'a>(&'a self, ctx: &'a Context) -> Pending<'a, ()> {
        Box::pin(async move {
            let stopped = self.finish(ctx).await;
            if let Err(e) = &stopped {
                (self.instances.host().log)(&format!("CloudShell did not stop: {e:#}"));
            }
            Ok(stopped?)
        })
    }
}
