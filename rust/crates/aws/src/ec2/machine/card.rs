//! The network card of one acquired machine, as the only resource that may
//! carry its frames. The security groups decide when a connection opens.
use super::super::{
    coordinator::Issued,
    lease::attachment::Issuance,
    network::{Lease, PrivateSource},
};
use std::{
    collections::HashMap,
    net::IpAddr,
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
};
use tenka_sim_guest::{
    net::packet::parse_tcp_frame,
    probe::{
        Error, Result,
        attachment::{Descriptor, PersistentResource},
        outcome::{Failure, Outcome},
        owned::{Acceptance, Payload, Permit, Resource},
    },
    process::NicLaunch,
    qga::Context,
};

pub struct Card {
    pub(super) process: Arc<NicLaunch>,
    pub(super) network: Arc<Lease>,
    pub(super) issuance: Issuance,
    pub(super) descriptor: Descriptor,
    pub(super) sealed: Arc<AtomicBool>,
    one: Mutex<()>,
    /// The service port of every open connection by its client port.
    admitted: Arc<Mutex<HashMap<u16, u16>>>,
}

impl Card {
    pub(super) fn new(
        process: Arc<NicLaunch>,
        network: Arc<Lease>,
        issuance: Issuance,
        descriptor: Descriptor,
    ) -> Self {
        Self {
            process,
            network,
            issuance,
            descriptor,
            sealed: Arc::default(),
            one: Mutex::default(),
            admitted: Arc::default(),
        }
    }
    pub(super) fn sealed(&self) -> bool {
        self.sealed.load(Ordering::SeqCst)
    }
    pub(super) fn seal(&self) -> Result<()> {
        self.sealed.store(true, Ordering::SeqCst);
        self.process.close().map_err(|_| Error::Io)
    }
    /// Whether a security group lets this client in at all.
    pub(super) fn opens(
        &self,
        ctx: &Context,
        port: u16,
        source: Option<&PrivateSource>,
    ) -> super::network::Result<bool> {
        let nic = &self.descriptor.config.nic;
        let local = IpAddr::V4(nic.local_ip);
        let allowed = self
            .network
            .transact(ctx, |s| Ok(s.allows(local, port, source)))?;
        Ok(allowed && nic.service_ports.contains(&port))
    }
    /// Asks the security groups once whether a connection opens, for a client
    /// outside the VPC or for `source`. An open one goes on when its rule is
    /// revoked, as a tracked connection does on AWS.
    /// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/security-group-connection-tracking.html
    pub(super) fn admit(
        &self,
        ctx: &Context,
        client: u16,
        port: u16,
        source: Option<&PrivateSource>,
    ) -> Result<Permit> {
        let local = IpAddr::V4(self.descriptor.config.nic.local_ip);
        self.network
            .transact(ctx, |s| {
                if !s.allows(local, port, source) {
                    return Err("the security groups refuse this connection".into());
                }
                self.admitted.lock().unwrap().insert(client, port);
                Ok(())
            })
            .map_err(|_| Error::Closed)?;
        let admitted = self.admitted.clone();
        Ok(Box::new(move || {
            admitted.lock().unwrap().remove(&client);
        }))
    }
    /// Link-local metadata is a private service, and ARP has been checked by
    /// the owner. All else belongs to a connection that was admitted.
    fn carries(&self, payload: &Payload<'_>) -> bool {
        let (client, port) = match payload {
            Payload::Observation(o) => (o.route.local_port, o.route.peer_port),
            Payload::Frame(direction, frame) => {
                let Ok(p) = parse_tcp_frame(frame) else {
                    return true;
                };
                let metadata = self.descriptor.passive.local_ip;
                if p.source_ip == metadata || p.destination_ip == metadata {
                    return true;
                }
                match direction {
                    tenka_sim_guest::net::routes::TcpDirection::ToPeer => {
                        (p.source_port, p.destination_port)
                    }
                    tenka_sim_guest::net::routes::TcpDirection::FromPeer => {
                        (p.destination_port, p.source_port)
                    }
                }
            }
        };
        self.admitted.lock().unwrap().get(&client) == Some(&port)
    }
}

impl Resource for Card {
    fn admit_exchange(&self, ctx: &Context, client: u16, port: u16) -> Result<Permit> {
        self.admit(ctx, client, port, None)
    }
    fn transact(
        &self,
        ctx: &Context,
        a: Acceptance<'_>,
        apply: &mut dyn FnMut() -> Outcome,
    ) -> Outcome {
        let refused = || Err(Failure::new(Error::OwnedSession));
        // A close does not wait here: it interrupts blocked I/O first.
        let _one = self.one.lock().unwrap();
        if self.sealed()
            || ctx.is_cancelled()
            || a.descriptor != Some(&self.descriptor)
            || *a.nic != self.descriptor.config.nic
        {
            return refused();
        }
        let owner = &self.issuance.lease.owner;
        let result = self.network.transact(ctx, |s| {
            if s.stack_id != owner.deployment || s.region != owner.region {
                return Ok(refused());
            }
            if !self.carries(&a.payload) {
                return Ok(refused());
            }
            Ok(apply())
        });
        match result {
            Ok(outcome) if outcome.is_err() || !self.sealed() => outcome,
            _ => refused(),
        }
    }
    async fn read(&self, buf: &mut [u8]) -> Result<usize> {
        if self.sealed() {
            return Err(Error::Closed);
        }
        self.process.read(buf).await.map_err(|_| Error::Io)
    }
    async fn writable(&self) -> Result<()> {
        if self.sealed() {
            return Err(Error::Closed);
        }
        self.process.writable().await.map_err(|_| Error::Io)
    }
    fn deliver(&self, packet: &[u8]) -> Result<bool> {
        match self.process.try_write(packet) {
            Ok(n) if n == packet.len() => Ok(true),
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => Ok(false),
            _ => Err(Error::Io),
        }
    }
    async fn close(&self) -> Result<()> {
        self.seal()
    }
}
impl PersistentResource for Card {
    fn persistent_descriptor(&self) -> Descriptor {
        self.descriptor.clone()
    }
}
impl Issued for Card {
    fn issuance(&self) -> Issuance {
        self.issuance.clone()
    }
}
