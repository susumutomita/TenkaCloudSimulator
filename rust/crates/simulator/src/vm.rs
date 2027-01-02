//! Virtual machines of one simulator: what runs them, and the two things only
//! the simulator can give them, its AWS API and the access of their roles.
pub(crate) mod shell;
mod terminal;
use crate::{Host, NativeHost, Simulator, schema};
use anyhow::{Context as _, Result, anyhow};
use http::{Request, Response, StatusCode};
use std::{
    future::Future,
    sync::{Arc, Mutex, OnceLock, Weak},
    time::Duration,
};
use tenka_sim_aws::{
    cloudshell::CloudShell,
    ec2::{
        lease::Owner,
        machine::{self, Commands, Instances, Receipt, Terminals},
        network,
    },
    shared::Principal,
    ssm,
};
use tenka_sim_guest::{
    battle::{
        self, capabilities,
        instance::{commands, sessions::Slot},
    },
    probe::command::CommandClock,
    probeclock::Clock,
    qga::Context,
};
use time::OffsetDateTime;
use tokio::{runtime::Handle, time::Instant};

const SHUTDOWN: Duration = Duration::from_secs(8);
pub const PATH: &str = "/_simulator/v1/battle-capabilities/";

type Shared = Arc<Mutex<schema::Database>>;

/// The simulator is ready only after its machines, which need it.
#[derive(Default)]
struct Calls(OnceLock<Weak<Simulator<NativeHost>>>);
impl machine::Calls for Calls {
    fn api(&self, _: &Context, _: &str, request: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        let simulator = self.0.get().and_then(Weak::upgrade);
        crate::ingress::guest::api(simulator.as_deref(), request)
    }
    fn role(&self, _: &Context, owner: &Owner, path: &str) -> Result<Option<String>> {
        match self.0.get().and_then(Weak::upgrade) {
            Some(simulator) => simulator.instance_role(owner, path),
            None => Ok(None),
        }
    }
}

pub struct Machines {
    instances: Arc<Instances>,
    /// The image that the console offers first.
    image: Option<String>,
    run: ssm::commands::Api<commands::Backend<Commands>>,
    running: Arc<commands::Backend<Commands>>,
    /// Without a shell in the image there is none.
    shells: Option<terminal::Shells>,
    cloudshell: Option<Arc<CloudShell>>,
    db: Shared,
    capabilities: Arc<capabilities::registry::Registry<Receipt>>,
    calls: Arc<Calls>,
    handle: Handle,
}

fn random<const N: usize>(host: &NativeHost) -> Result<[u8; N]> {
    let mut bytes = [0; N];
    host.random(&mut bytes).map_err(|e| anyhow!(e))?;
    Ok(bytes)
}

impl Machines {
    /// `origin` is the address at which this simulator answers.
    pub fn new(
        db: &Shared,
        origin: &str,
        command: CommandClock,
        monotonic: Option<Clock>,
        runtime: battle::loader::Runtime,
    ) -> Result<Arc<Self>> {
        let host = NativeHost::default();
        let calls = Arc::new(Calls::default());
        let until = OffsetDateTime::from_unix_timestamp_nanos(
            i128::from(command.valid_until_ms) * 1_000_000,
        )?;
        let lifetime = runtime.lifetime;
        let first = runtime.image_ids.first().cloned();
        let image = Some(runtime.session_image_sha256.clone()).filter(|s| !s.is_empty());
        let machines = Arc::new(machine::Host {
            db: db.clone(),
            networks: Arc::new(network::Registry::sqlite(db.clone())),
            lifetime: lifetime.clone(),
            until,
            bundle: runtime.bundle,
            layout: runtime.layout,
            directory: runtime.directory,
            session_image_sha256: runtime.session_image_sha256,
            random: Box::new(|bytes| {
                NativeHost::default()
                    .random(bytes)
                    .map_err(std::io::Error::other)
            }),
            now: Arc::new(|| {
                let nanos = NativeHost::default().unix_nanos();
                Ok(OffsetDateTime::from_unix_timestamp_nanos(nanos)?)
            }),
            calls: calls.clone(),
            log: Arc::new(|line| NativeHost::default().log(line)),
        });
        let capabilities = capabilities::registry::Registry::new(
            origin,
            command,
            monotonic,
            move || host.unix_millis(),
            || random(&NativeHost::default()),
        )?;
        let capabilities = Arc::new(capabilities.with_driver(|_, receipt: &Receipt| {
            use capabilities::registry::Source;
            receipt.ready()
        }));
        let known = capabilities.clone();
        let handle = Handle::current();
        let instances = Arc::new(Instances::new(
            machines,
            runtime.image_ids,
            handle.clone(),
            move |receipt| known.register_provider(receipt),
        )?);
        let (shells, cloudshell) = match image {
            Some(image) => {
                let terminals = Terminals::new(instances.clone());
                let backend = Slot::default().get(terminals, image)?;
                let machines = machine::Shells::new(instances.clone(), backend.clone());
                let cloudshell = CloudShell::new(lifetime.clone(), machines);
                let shells = terminal::Shells::new(backend, db, origin, lifetime)?;
                (Some(shells), Some(Arc::new(cloudshell)))
            }
            None => (None, None),
        };
        let (run, running) =
            Commands::api(instances.clone(), || NativeHost::default().unix_millis())?;
        Ok(Arc::new(Self {
            instances,
            image: first,
            run,
            running,
            shells,
            cloudshell,
            db: db.clone(),
            capabilities,
            calls,
            handle,
        }))
    }
    /// Lets the machines reach the API of this simulator.
    pub fn serve(&self, simulator: &Arc<Simulator<NativeHost>>) {
        let _ = self.calls.0.set(Arc::downgrade(simulator));
    }
    pub(crate) fn instances(&self) -> &Arc<Instances> {
        &self.instances
    }
    /// The caller runs on a thread that may block.
    pub(crate) fn wait<T>(&self, work: impl Future<Output = T>) -> T {
        self.handle.block_on(work)
    }
    /// Answers the host of an event about its deployments.
    pub(crate) fn capabilities(
        &self,
        operator: bool,
        request: Request<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        let ctx = Context::until(Instant::now() + Duration::from_secs(30));
        self.wait(capabilities::response::handle(
            &self.capabilities,
            &ctx,
            operator,
            request,
        ))
    }
    /// What machines add to the capabilities of a simulator without them. The
    /// console `launches` an instance only for the operator at this computer.
    pub(crate) fn describe(&self, launches: bool, document: &mut serde_json::Value) {
        if launches && self.instances.configured() {
            let ec2 = &mut document["services"]["ec2"];
            ec2["instanceStackImageId"] = self.image.as_deref().unwrap_or_default().into();
            ec2["instanceStackLaunch"] = "CloudFormation/CreateStack".into();
        }
        let services = document.pointer_mut("/consoleHandoff/services");
        if let Some(services) = services.and_then(serde_json::Value::as_array_mut) {
            services.extend(["ec2-instance".into(), "ssm-inventory".into()]);
        }
        crate::cloudshell::capabilities(self.cloudshell.as_deref(), document);
        let ssm = &mut document["services"]["ssm"];
        ssm["runCommand"]["enabled"] = true.into();
        ssm["runCommand"]["operations"] =
            serde_json::json!(["SendCommand", "GetCommandInvocation", "ListCommands"]);
        ssm["customInventory"]["enabled"] = true.into();
        ssm["customInventory"]["operations"] =
            serde_json::json!(["PutInventory", "ListInventoryEntries"]);
        ssm["interactiveSession"]["enabled"] = self.shells.is_some().into();
        if self.shells.is_some() {
            ssm["interactiveSession"]["operations"] =
                serde_json::json!(["StartSession", "ResumeSession", "TerminateSession"]);
        }
    }
    /// Answers a Run Command request of a role.
    pub(crate) fn run_command(
        &self,
        principal: Principal<'_>,
        request: &Request<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        let ctx = Context::until(Instant::now() + Duration::from_secs(60));
        let host = NativeHost::default();
        self.wait(self.run.handle(&ctx, &host, principal, false, request))
    }
    /// Answers about the inventory that roles keep for the machines.
    pub(crate) fn inventory(
        &self,
        principal: Principal<'_>,
        request: &Request<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        let Ok(mut db) = self.db.lock() else {
            return plain(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
        };
        let host = NativeHost::default();
        ssm::inventory::handle_with_runtime(
            &mut db,
            &host,
            principal,
            request,
            Some(&*self.instances),
        )
    }
    pub async fn shutdown(&self) -> Result<()> {
        let ctx = Context::until(Instant::now() + SHUTDOWN);
        let cloudshell = match &self.cloudshell {
            Some(shell) => shell.shutdown(&ctx).await,
            None => Ok(()),
        };
        let ctx = Context::until(Instant::now() + SHUTDOWN);
        let shells = match &self.shells {
            Some(shells) => shells.shutdown(&ctx).await,
            None => Ok(()),
        };
        let commands = self.running.shutdown(&ctx).await;
        // The machines stop in any case, and their end has its own time.
        let ctx = Context::until(Instant::now() + SHUTDOWN);
        let machines = self.instances.shutdown(&ctx).await;
        machines.context("a virtual machine did not stop")?;
        cloudshell?;
        commands.context("the outcome of a Run Command is not known")?;
        shells.context("the end of a terminal is not known")
    }
}

/// Marks a request that a machine sent.
#[derive(Clone, Copy)]
pub(crate) struct Inside;

pub(crate) fn plain(status: StatusCode, message: &str) -> Response<Vec<u8>> {
    let mut reply = Response::new(format!("{message}\n").into_bytes());
    *reply.status_mut() = status;
    reply
}
