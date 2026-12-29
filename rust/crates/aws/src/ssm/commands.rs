//! Opt-in command API. The durable store and retained target resolver share
//! the same backend. Standalone SSM never constructs this adapter.
#[cfg(test)]
mod tests;
mod wire;
use crate::{
    ec2::{
        command_journal::{
            self, Authority, Command,
            store::{self, Filter, Store},
        },
        lease::{self, Lease},
    },
    parameters::{Principal, wire::encode},
    sdk::Verified,
};
use http::{Request, Response};
use rusqlite::Transaction;
use serde::Serialize;
use std::{collections::BTreeMap, time::Duration};
use tenka_sim_core::{
    Host,
    policy::{Decision, PolicyContext, Snapshot},
};
use tenka_sim_guest::{command::DurableBackend, qga::Context};
use tenka_sim_rules::{
    aws::ACCOUNT,
    parameters::{Failure, Result},
    sdk,
    ssm::{Native, command_principal},
};
use tokio::time::Instant;

type Reply = Response<Vec<u8>>;

/// Only the retained simulator runtime may resolve a live target. Its tags
/// callback must validate the completed, canonical stack, profile, plan and
/// unique ownership claim in the transaction holding the exact current lease.
pub trait Targets: DurableBackend {
    fn resolve(
        &self,
        ctx: &Context,
        region: &str,
        id: &str,
    ) -> impl Future<Output = anyhow::Result<Lease>> + Send;
    fn tags(
        &self,
        ctx: &Context,
        tx: &Transaction<'_>,
        lease: &Lease,
    ) -> anyhow::Result<BTreeMap<String, String>>;
}

pub struct Api<B> {
    store: Store<B>,
}

// Keep cancellation coupled to the lifetime of the request future, including
// when the client drops it while a target lookup is pending.
struct Cancel(Context);
impl Drop for Cancel {
    fn drop(&mut self) {
        self.0.cancel()
    }
}

struct Caller<'a> {
    user_id: &'a str,
    principal: &'a str,
    region: &'a str,
    snapshot: &'a (dyn Fn() -> Option<Snapshot> + Sync),
}

struct Permission {
    resource: String,
    tags: BTreeMap<String, String>,
}
impl Permission {
    fn new(resource: String) -> Self {
        Self {
            resource,
            tags: BTreeMap::new(),
        }
    }
}
impl Caller<'_> {
    fn authorize(&self, action: &str, permissions: &[Permission]) -> Result<()> {
        let policy = (self.snapshot)().ok_or_else(Failure::internal)?;
        for p in permissions {
            let mut values = PolicyContext::from([("aws:userid".into(), self.user_id.into())]);
            for (key, value) in &p.tags {
                for prefix in ["aws:ResourceTag/", "ssm:resourceTag/"] {
                    values.insert(format!("{prefix}{key}"), value.clone());
                }
            }
            let absent = [
                "aws:ResourceTag/",
                "ssm:resourceTag/",
                "aws:RequestTag/",
                "iam:PassedToService",
                "iam:PermissionsBoundary",
                "iam:PolicyARN",
            ];
            if policy.decision_known(action, &p.resource, &values, &absent) != Decision::Allowed {
                return Err(Failure::denied(
                    "The current role policy does not allow this command action.",
                ));
            }
        }
        Ok(())
    }
    fn read(&self, action: &str) -> Result<()> {
        self.authorize(action, &[Permission::new("*".into())])
    }
}

fn decode(req: &Request<Vec<u8>>, service: Option<sdk::Service>) -> Result<(&str, wire::Input)> {
    let field = |name: &str| {
        req.headers()
            .get(name)
            .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
    };
    let target = field("x-amz-target");
    if req.method() != "POST"
        || req.uri().path() != "/"
        || req.uri().query().is_some_and(|s| !s.is_empty())
        || ["content-type", "x-amz-target"]
            .iter()
            .any(|name| req.headers().get_all(*name).iter().count() != 1)
        || field("content-type") != "application/x-amz-json-1.1"
        || Native::parse(target.as_bytes()) != Some(Native::Command)
    {
        return Err(Failure::invalid(
            "Use the exact regional SSM JSON root operation.",
        ));
    }
    let sig = sdk::parse(field("authorization"))
        .filter(|s| s.service == sdk::Service::Ssm && service == Some(s.service))
        .ok_or_else(|| Failure::denied("Signed SSM scope required."))?;
    let header = field("x-simulator-region");
    if !header.is_empty() && header != sig.region {
        return Err(Failure::invalid(
            "Signed region and region header disagree.",
        ));
    }
    if req.body().len() > 48 << 10 {
        return Err(Failure::invalid("Command requests are limited to 48 KiB."));
    }
    let input = wire::decode(target.trim_start_matches("AmazonSSM."), req.body())
        .ok_or_else(|| Failure::invalid("Unsupported or ambiguous bounded command request."))?;
    Ok((sig.region, input))
}

fn invalid() -> Failure {
    Failure::new(
        "InvalidCommandId",
        "Command or exact target scope is unavailable.",
    )
}
fn unknown() -> Failure {
    Failure::new(
        "InternalServerError",
        "Command outcome is unknown. Reconcile with ListCommands/GetCommandInvocation; do not resubmit.",
    )
}
fn failure(error: anyhow::Error) -> Failure {
    let mut mapped = Failure::internal();
    for cause in error.chain() {
        if cause.to_string() == command_journal::UNKNOWN {
            return unknown();
        }
        if cause.to_string() == command_journal::INVALID
            || matches!(
                cause.downcast_ref(),
                Some(rusqlite::Error::QueryReturnedNoRows)
            )
        {
            mapped = invalid();
        }
    }
    mapped
}
fn store_error(e: store::Failure) -> Failure {
    if e.uncertain {
        unknown()
    } else {
        failure(e.cause)
    }
}
fn json(body: &impl Serialize) -> Reply {
    let mut bytes = encode(body).into_bytes();
    bytes.push(b'\n');
    Response::builder()
        .header("content-type", "application/x-amz-json-1.1")
        .body(bytes)
        .expect("fixed SSM headers")
}

impl<B: Targets> Api<B>
where
    B::Error: Into<anyhow::Error>,
{
    pub fn new(store: Store<B>) -> anyhow::Result<Self> {
        store.initialize_native()?;
        Ok(Self { store })
    }

    pub async fn handle(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        principal: Principal<'_>,
        terminal: bool,
        req: &Request<Vec<u8>>,
    ) -> Reply {
        self.serve(ctx, host, principal, terminal, req)
            .await
            .unwrap_or_else(super::error)
    }

    async fn serve(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        principal: Principal<'_>,
        terminal: bool,
        req: &Request<Vec<u8>>,
    ) -> Result<Reply> {
        let database = self.store.database();
        let session = {
            let db = database.lock().map_err(|_| Failure::internal())?;
            super::caller(&db, host, principal, req)
                .map_err(|_| Failure::denied("A verified assumed-role request is required."))?
        };
        if terminal {
            return Err(Failure::denied(
                "Terminal handoffs cannot run host commands.",
            ));
        }
        let user_id = session.user_id();
        let principal = command_principal(user_id)
            .ok_or_else(|| Failure::denied("A native local role incarnation is required."))?;
        let proof = req.extensions().get::<Verified>();
        let (region, input) = decode(req, proof.map(Verified::service))?;
        let remaining = session.expires().saturating_sub(host.unix_millis()).max(0) as u64;
        let end = Instant::now()
            .checked_add(Duration::from_millis(remaining))
            .ok_or_else(Failure::internal)?;
        let scope = Cancel(ctx.child(end));
        let call = &scope.0;
        let snapshot = || {
            let db = database.lock().ok()?;
            if call.is_cancelled() || session.expires() <= host.unix_millis() {
                return None;
            }
            session
                .snapshot(&db)
                .filter(|_| !call.is_cancelled() && session.expires() > host.unix_millis())
        };
        let caller = Caller {
            user_id,
            principal,
            region,
            snapshot: &snapshot,
        };
        self.execute(call, host, caller, input).await
    }

    async fn execute(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        caller: Caller<'_>,
        input: wire::Input,
    ) -> Result<Reply> {
        match input {
            wire::Input::Send(request) => {
                let c = self.send(ctx, host, caller, request).await?;
                #[derive(Serialize)]
                struct Sent<T> {
                    #[serde(rename = "Command")]
                    command: T,
                }
                Ok(json(&Sent {
                    command: wire::summary(&c.command_id, &c.request, c.requested_at),
                }))
            }
            wire::Input::Get {
                command_id,
                instance_id,
            } => {
                const ACTION: &str = "ssm:GetCommandInvocation";
                caller.read(ACTION)?;
                let authority = self
                    .store
                    .retained_authority(ctx, caller.principal, caller.region, &command_id)
                    .map_err(failure)?;
                let c = self
                    .store
                    .reconcile(ctx, host, &authority, &command_id, &instance_id)
                    .await
                    .map_err(store_error)?;
                let target = c
                    .targets
                    .iter()
                    .find(|t| t.lease.owner.instance == instance_id)
                    .ok_or_else(invalid)?;
                let output =
                    wire::invocation(&c, &instance_id, &target.observation).ok_or_else(unknown)?;
                caller.read(ACTION)?;
                Ok(json(&output))
            }
            wire::Input::List {
                invoked_after,
                next_token,
                max_results,
            } => {
                const ACTION: &str = "ssm:ListCommands";
                caller.read(ACTION)?;
                let filter = Filter {
                    invoked_after: &invoked_after,
                    next_token: &next_token,
                    max_results,
                };
                let (page, next_token) = self
                    .store
                    .native_list(ctx, host, caller.principal, caller.region, filter)
                    .map_err(failure)?;
                caller.read(ACTION)?;
                #[derive(Serialize)]
                #[serde(rename_all = "PascalCase")]
                struct Listed<T> {
                    commands: Vec<T>,
                    next_token: String,
                }
                let commands = page
                    .iter()
                    .map(|s| wire::summary(&s.command_id, &s.request, s.requested_at))
                    .collect();
                Ok(json(&Listed {
                    commands,
                    next_token,
                }))
            }
        }
    }

    async fn send(
        &self,
        ctx: &Context,
        host: &(dyn Host + Sync),
        caller: Caller<'_>,
        request: command_journal::Request,
    ) -> Result<Command> {
        const ACTION: &str = "ssm:SendCommand";
        let region = caller.region;
        let mut permissions = vec![Permission::new(format!(
            "arn:aws:ssm:{region}::document/AWS-RunShellScript"
        ))];
        caller.authorize(ACTION, &permissions)?;
        let mut leases = Vec::new();
        let mut deployment = String::new();
        for id in &request.instance_ids {
            let held = self
                .store
                .backend()
                .resolve(ctx, region, id)
                .await
                .map_err(failure)?;
            let owner = &held.owner;
            if !held.valid()
                || held.state != lease::State::Held
                || owner.account != ACCOUNT
                || owner.region != region
                || owner.instance != *id
            {
                return Err(invalid());
            }
            if !deployment.is_empty() && deployment != owner.deployment {
                return Err(Failure::internal());
            }
            deployment.clone_from(&owner.deployment);
            let tags = self.tags(ctx, &held)?;
            let p = Permission {
                resource: format!("arn:aws:ec2:{region}:{ACCOUNT}:instance/{id}"),
                tags,
            };
            caller.authorize(ACTION, std::slice::from_ref(&p))?;
            permissions.push(p);
            leases.push(held);
        }
        // A series of policy snapshots cannot jointly authorize the set.
        caller.authorize(ACTION, &permissions)?;
        let authority = Authority {
            account: ACCOUNT.into(),
            principal: caller.principal.into(),
            region: region.into(),
            deployment,
        };
        self.store
            .send(ctx, host, authority, request, leases)
            .await
            .map_err(store_error)
    }
    fn tags(&self, ctx: &Context, held: &Lease) -> Result<BTreeMap<String, String>> {
        let mut db = self
            .store
            .database()
            .lock()
            .map_err(|_| Failure::internal())?;
        ctx.check().map_err(|_| Failure::internal())?;
        let tx = db.transaction().map_err(|_| Failure::internal())?;
        let (current, _) = lease::read(&tx, &held.owner).map_err(|_| invalid())?;
        if &current != held {
            return Err(invalid());
        }
        let tags = self.store.backend().tags(ctx, &tx, held).map_err(failure)?;
        ctx.check().map_err(|_| Failure::internal())?;
        tx.commit().map_err(|_| Failure::internal())?;
        Ok(tags)
    }
}
