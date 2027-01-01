//! The private relay of each machine that runs: one channel for one shell.
//! A caller names an instance. Only the machine itself knows its socket.
use super::{Instances, Receipt};
use std::sync::Arc;
use tenka_sim_guest::{
    battle::instance::sessions::{Dial, Entry, Provider},
    qga::Context,
};
use tokio::net::UnixStream;

pub struct Terminals(Arc<Instances>);
impl Terminals {
    pub fn new(instances: Arc<Instances>) -> Arc<Self> {
        Arc::new(Self(instances))
    }
    fn receipt(&self, region: &str, instance: &str) -> Option<Arc<Receipt>> {
        let lifetime = &self.0.host().lifetime;
        self.0.receipt(lifetime, region, instance).ok()
    }
}

impl Provider for Terminals {
    type Stream = UnixStream;
    fn configured(&self) -> bool {
        self.0.configured()
    }
    fn retained(&self, region: &str, instance: &str) -> Option<Arc<Entry>> {
        self.receipt(region, instance)?.terminal()
    }
    fn current(&self, entry: &Arc<Entry>) -> bool {
        let target = &entry.target;
        self.configured()
            && self
                .retained(&target.region, &target.instance_id)
                .is_some_and(|current| Arc::ptr_eq(&current, entry))
    }
    fn ready(&self, ctx: &Context, entry: &Entry) -> bool {
        let target = &entry.target;
        self.0
            .held(ctx, &target.region, &target.instance_id)
            .is_ok_and(|(_, lease)| lease.owner.deployment == target.stack_id)
    }
    async fn dial(&self, ctx: &Context, entry: &Entry) -> Dial<UnixStream> {
        tokio::select! {
            biased;
            _ = ctx.cancelled() => (None, None),
            stream = UnixStream::connect(&entry.session_socket) => match stream {
                Ok(stream) => (Some(stream), None),
                Err(e) => (None, Some(e.into())),
            },
        }
    }
}
