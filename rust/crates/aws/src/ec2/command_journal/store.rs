//! The command API's durable obligations. Only the original successful
//! transaction may dispatch. Recovery observes the original tokens.
mod list;
mod native;
#[cfg(test)]
mod tests;
use super::*;
pub use list::{Filter, Summary};
use std::{sync::Arc, time::Duration};
use tenka_sim_core::{Host, id};
use tenka_sim_guest::command::{DurableBackend, DurableState};
use tokio::time::Instant;

pub struct Store<B> {
    db: Database,
    backend: Arc<B>,
}
pub struct Failure {
    pub command: Option<Box<Command>>,
    pub uncertain: bool,
    pub cause: anyhow::Error,
}
impl std::fmt::Debug for Failure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Failure")
            .field("uncertain", &self.uncertain)
            .field("cause", &self.cause)
            .finish()
    }
}
impl std::fmt::Display for Failure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.uncertain {
            write!(f, "{UNKNOWN}: ")?;
        }
        self.cause.fmt(f)
    }
}
impl std::error::Error for Failure {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(self.cause.as_ref())
    }
}
impl From<anyhow::Error> for Failure {
    fn from(cause: anyhow::Error) -> Self {
        Self {
            command: None,
            uncertain: false,
            cause,
        }
    }
}
fn read(tx: &Transaction<'_>, authority: &Authority, id: &str) -> Result<(Command, String)> {
    let raw = tx
        .query_row(
            "SELECT record FROM aws_ssm_commands WHERE id=?",
            [id],
            |r| bounded(r, 0),
        )?
        .context(INVALID)?;
    let c = Command::decode(&raw)?;
    ensure!(c.command_id == id && c.authority == *authority, INVALID);
    for target in &c.targets {
        let bound: String = tx.query_row(
            "SELECT command_id FROM aws_ssm_command_tokens WHERE token=?",
            [&target.intent.token],
            |r| r.get(0),
        )?;
        ensure!(bound == id, INVALID);
    }
    Ok((c, raw))
}

fn prepare(
    host: &dyn Host,
    authority: Authority,
    mut request: Request,
    leases: Vec<Lease>,
) -> Result<Command> {
    request.instance_ids.sort();
    ensure!(
        authority.valid() && request.valid() && leases.len() == request.instance_ids.len(),
        INVALID
    );
    let mut bytes = [0u8; 16];
    host.random(&mut bytes).map_err(anyhow::Error::msg)?;
    bytes[6] = (bytes[6] & 15) | 64;
    bytes[8] = (bytes[8] & 63) | 128;
    let raw = u128::from_be_bytes(bytes);
    let hex = format!("{raw:032x}");
    let command_id = format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    );
    let requested_at = host.unix_millis();
    let mut targets = Vec::new();
    let scripts = lease::canonical(&request.parameters["commands"])?;
    for instance in &request.instance_ids {
        let held = leases
            .iter()
            .find(|l| &l.owner.instance == instance)
            .context(INVALID)?;
        let intent = Intent {
            command: command_id.clone(),
            token: id::random_hex::<32>(host).map_err(anyhow::Error::msg)?,
            lease: held.intent.lease.clone(),
            lease_fence: held.intent.fence.clone(),
            script_json: scripts.clone(),
            timeout_seconds: request.timeout_seconds,
            requested_at,
            ..Default::default()
        };
        targets.push(Target {
            lease: held.clone(),
            intent,
            observation: Observed::default(),
        });
    }
    let mut c = Command {
        command_id,
        authority,
        request,
        requested_at,
        targets,
    };
    let digest = c.digest()?;
    for target in &mut c.targets {
        target.intent.request = digest.clone();
        target.observation.intent = target.intent.clone();
    }
    ensure!(c.valid(), INVALID);
    Ok(c)
}
impl Command {
    pub fn successful(&self) -> bool {
        self.valid()
            && self
                .targets
                .iter()
                .all(|t| t.observation.state == DurableState::Success)
    }
}
impl<B: DurableBackend> Store<B>
where
    B::Error: Into<anyhow::Error>,
{
    pub fn new(db: Database, backend: Arc<B>) -> Result<Self> {
        db.lock()
            .map_err(|_| anyhow::anyhow!(INVALID))?
            .execute_batch(include_str!(
                "../../../../../generated/schema/source-aws_ssm_commands.sql"
            ))?;
        Ok(Self { db, backend })
    }
    fn transaction<T>(
        &self,
        ctx: &Context,
        committing: &mut bool,
        run: impl FnOnce(&Transaction<'_>) -> Result<T>,
    ) -> Result<T> {
        ctx.check()?;
        let mut conn = self.db.lock().map_err(|_| anyhow::anyhow!(INVALID))?;
        ctx.check()?;
        let tx = conn.transaction()?;
        let v = run(&tx)?;
        ctx.check()?;
        *committing = true;
        tx.commit()?;
        Ok(v)
    }
    pub fn get(&self, ctx: &Context, a: &Authority, id: &str) -> Result<Command> {
        ensure!(a.valid() && record::valid_id(id), INVALID);
        self.transaction(ctx, &mut false, |tx| Ok(read(tx, a, id)?.0))
    }
    pub fn invocation(
        &self,
        ctx: &Context,
        a: &Authority,
        id: &str,
        instance: &str,
    ) -> Result<Observed> {
        self.get(ctx, a, id)?
            .targets
            .into_iter()
            .find(|t| t.lease.owner.instance == instance)
            .map(|t| t.observation)
            .context(INVALID)
    }
    pub async fn send(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        authority: Authority,
        request: Request,
        leases: Vec<Lease>,
    ) -> Result<Command, Failure> {
        let c = prepare(host, authority, request, leases)?;
        let mut committing = false;
        let result=self.transaction(ctx,&mut committing,|tx|{
 for t in &c.targets{ensure!(lease::read(tx,&t.lease.owner)?.0==t.lease,INVALID);}
 let raw=lease::canonical(&c)?;
 ensure!(raw.len()<=MAX_BYTES,INVALID);
 let n=tx.execute("INSERT INTO aws_ssm_commands(id,record) SELECT ?,? WHERE (SELECT count(*) FROM aws_ssm_commands)<128",params![c.command_id,raw])?;
 ensure!(n==1,INVALID);
 for t in &c.targets{
 ensure!(tx.execute("INSERT INTO aws_ssm_command_tokens(token,command_id) VALUES(?,?)",params![t.intent.token,c.command_id])?==1,INVALID);
 }
 ensure!(read(tx,&c.authority,&c.command_id)?.1==raw,INVALID);
 Ok(())
 });
        if let Err(cause) = result {
            return Err(Failure {
                command: Some(Box::new(c)),
                uncertain: committing,
                cause,
            });
        }
        for t in &c.targets {
            let call = ctx.child(Instant::now() + Duration::from_secs(30));
            let dispatched = match ctx.check() {
                Ok(()) => self
                    .backend
                    .dispatch(&call, &t.intent)
                    .await
                    .map_err(Into::into),
                Err(e) => Err(e.into()),
            };
            call.cancel();
            if let Err(cause) = dispatched {
                return Err(Failure {
                    command: Some(Box::new(c)),
                    uncertain: true,
                    cause,
                });
            }
        }
        Ok(c)
    }
    pub async fn reconcile(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        a: &Authority,
        id: &str,
        instance: &str,
    ) -> Result<Command, Failure> {
        let mut c = self.get(ctx, a, id)?;
        let result: Result<()> = async {
            let raw = lease::canonical(&c)?;
            let target = c
                .targets
                .iter_mut()
                .find(|t| t.lease.owner.instance == instance)
                .context(INVALID)?;
            let prior = &target.observation;
            if prior.terminal() {
                return Ok(());
            }
            let call = ctx.child(Instant::now() + Duration::from_secs(30));
            let result = self.backend.observe(&call, &target.intent).await;
            call.cancel();
            let next = result.map_err(Into::into)?;
            let now = host.unix_millis();
            ensure!(
                prior.allows_transition(&next) && next.started_at <= now && next.finished_at <= now,
                INVALID
            );
            ensure!(
                prior.state != DurableState::InProgress
                    || next.state != DurableState::Unknown
                    || next.cleanup_required,
                INVALID
            );
            ensure!(
                !prior.cleanup_required || next.cleanup_required || next.terminal(),
                INVALID
            );
            target.observation = next;
            let updated = lease::canonical(&c)?;
            self.transaction(ctx, &mut false, |tx| {
                ensure!(read(tx, a, id)?.1 == raw, INVALID);
                let n = tx.execute(
                    "UPDATE aws_ssm_commands SET record=? WHERE id=? AND record=?",
                    params![updated, id, raw],
                )?;
                ensure!(n == 1 && read(tx, a, id)?.1 == updated, INVALID);
                Ok(())
            })
        }
        .await;
        match result {
            Ok(()) => Ok(c),
            Err(cause) => Err(Failure {
                command: Some(Box::new(c)),
                uncertain: false,
                cause,
            }),
        }
    }
}
impl<B> Store<B> {
    pub(crate) fn database(&self) -> &Database {
        &self.db
    }
    pub(crate) fn backend(&self) -> &B {
        &self.backend
    }
}
