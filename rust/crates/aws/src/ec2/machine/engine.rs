//! The database engine of a stack as its virtual machine sees it. The machine
//! asks for the settings at its metadata address, starts the engine with them
//! and reports the version that runs. From then on it gets no settings, so
//! nobody can read the password there while an exercise runs.
use super::Time;
use crate::{
    cloudformation::machines,
    ec2::{
        lease::Database,
        network::{PrivateSource, Registry, Scope},
    },
};
use anyhow::{Result, anyhow, bail, ensure};
use http::{Method, Request, Response, StatusCode};
use rusqlite::Transaction;
use std::{
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_guest::qga::Context;
use tokio::{sync::watch, time::Instant};

/// After the system inside runs.
const START: Duration = Duration::from_secs(120);
const REPORT: usize = 1024;

#[derive(Clone)]
enum Phase {
    /// What the last request failed with, if one did.
    Waiting(Option<String>),
    Running,
    Failed(String),
}

pub(crate) struct Engine {
    db: Database,
    networks: Arc<Registry>,
    now: Arc<Time>,
    engine: Arc<dyn machines::Engine>,
    region: String,
    stack_id: String,
    guest: PrivateSource,
    phase: watch::Sender<Phase>,
    /// One request at a time.
    turn: Mutex<()>,
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Report {
    version: String,
}

fn answer(status: StatusCode, body: String) -> Response<Vec<u8>> {
    let mut answer = Response::new(body.into_bytes());
    *answer.status_mut() = status;
    answer
}

impl Engine {
    pub fn new(
        db: Database,
        networks: Arc<Registry>,
        now: Arc<Time>,
        (region, stack_id): (String, String),
        guest: PrivateSource,
        engine: Arc<dyn machines::Engine>,
    ) -> Self {
        Self {
            db,
            networks,
            now,
            engine,
            region,
            stack_id,
            guest,
            phase: watch::channel(Phase::Waiting(None)).0,
            turn: Mutex::default(),
        }
    }
    fn read<T>(
        &self,
        ctx: &Context,
        work: impl FnOnce(&Transaction<'_>) -> Result<T>,
    ) -> Result<T> {
        let db = self.db.lock();
        let mut db = db.map_err(|_| anyhow!("the database is not usable"))?;
        ctx.check()?;
        let tx = db.transaction()?;
        let value = work(&tx)?;
        tx.commit()?;
        Ok(value)
    }
    fn settings(&self, ctx: &Context) -> Result<String> {
        let place = self.read(ctx, |tx| self.engine.place(tx).map_err(|e| anyhow!(e)))?;
        let scope = Scope {
            region: self.region.clone(),
            owner: self.stack_id.clone(),
            subnet: place.subnet.clone(),
            groups: place.groups.clone(),
        };
        let network = super::failed(self.networks.snapshot(ctx, &scope))?;
        let reachable = network.allows_private_ingress(&self.guest, place.port.into());
        Ok(self.engine.settings(&place, reachable).to_string())
    }
    fn report(&self, ctx: &Context, version: &str) -> Result<()> {
        let now = (self.now)()?;
        self.read(ctx, |tx| {
            self.engine.runs(tx, version, now).map_err(|e| anyhow!(e))
        })
    }

    /// Answers a request with a valid metadata token.
    pub fn serve(&self, ctx: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        let _turn = self.turn.lock().unwrap();
        if !matches!(*self.phase.borrow(), Phase::Waiting(_)) {
            return None;
        }
        let result = match *r.method() {
            Method::GET => self
                .settings(ctx)
                .map(|settings| answer(StatusCode::OK, settings)),
            Method::PUT => {
                let report = Some(r.body()).filter(|body| body.len() <= REPORT);
                let report = report.and_then(|body| serde_json::from_slice::<Report>(body).ok());
                let Some(report) = report else {
                    let body = "invalid report\n".into();
                    return Some(answer(StatusCode::BAD_REQUEST, body));
                };
                self.report(ctx, &report.version).map(|()| {
                    self.phase.send_replace(Phase::Running);
                    answer(StatusCode::NO_CONTENT, String::new())
                })
            }
            _ => {
                let body = "method\n".into();
                return Some(answer(StatusCode::METHOD_NOT_ALLOWED, body));
            }
        };
        Some(result.unwrap_or_else(|e| {
            let reason = format!("{e:#}");
            // The settings would fail the same way again.
            self.phase.send_replace(match *r.method() {
                Method::GET => Phase::Failed(reason),
                _ => Phase::Waiting(Some(reason)),
            });
            let body = "database unavailable\n".into();
            answer(StatusCode::INTERNAL_SERVER_ERROR, body)
        }))
    }

    /// Returns when the engine accepts connections. Nothing can report to it
    /// any more once `metadata` has ended.
    pub async fn ready(&self, ctx: &Context, metadata: &Context) -> Result<()> {
        let ctx = ctx.child(Instant::now() + START);
        let mut phase = self.phase.subscribe();
        let ended = async {
            let ended = phase.wait_for(|p| !matches!(p, Phase::Waiting(_))).await;
            ended.map(|p| p.clone())
        };
        let phase = tokio::select! {
            biased;
            phase = ended => phase?,
            _ = metadata.cancelled() => self.phase.borrow().clone(),
            _ = ctx.cancelled() => self.phase.borrow().clone(),
        };
        let reason = match phase {
            Phase::Running => {
                ensure!(!metadata.is_cancelled(), "the machine was stopped");
                return Ok(());
            }
            Phase::Waiting(None) => "its image has no PostgreSQL, or PostgreSQL did not start. Build the bundle again with test/battle/image/build_bundle.py".into(),
            Phase::Waiting(Some(reason)) | Phase::Failed(reason) => reason,
        };
        bail!("the virtual machine reported no database engine: {reason}")
    }
}
