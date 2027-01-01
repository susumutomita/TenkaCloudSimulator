use super::*;
use std::sync::atomic::AtomicBool;

pub(super) struct Local;
impl Backend for Local {
    type Error = std::io::Error;
    fn dispatch<'a>(
        &'a self,
        _: &'a Context,
        _: Intent,
    ) -> Pending<'a, (Disposition, Option<Self::Error>)> {
        Box::pin(async { (Disposition::Accepted, None) })
    }
    fn observe<'a>(
        &'a self,
        _: &'a Context,
        intent: Intent,
    ) -> Pending<'a, std::result::Result<Observation, Self::Error>> {
        Box::pin(async move {
            Ok(Observation {
                intent,
                lease: "issued".into(),
                state: Observed::Acquired,
            })
        })
    }
}
pub(super) struct Memory {
    lease: Lease,
    pub captures: AtomicUsize,
    pub closes: AtomicUsize,
    pub block: AtomicBool,
    pub entered: Context,
    pub release: Context,
}
impl Resource for Memory {
    fn admit_exchange(&self, _: &Context, _: u16, _: u16) -> probe::Result<owned::Permit> {
        unreachable!()
    }
    fn transact(
        &self,
        _: &Context,
        _: owned::Acceptance<'_>,
        _: &mut dyn FnMut() -> Outcome,
    ) -> Outcome {
        unreachable!()
    }
    async fn read(&self, _: &mut [u8]) -> probe::Result<usize> {
        unreachable!()
    }
    async fn writable(&self) -> probe::Result<()> {
        unreachable!()
    }
    fn deliver(&self, _: &[u8]) -> probe::Result<bool> {
        unreachable!()
    }
    async fn close(&self) -> probe::Result<()> {
        self.closes.fetch_add(1, SeqCst);
        self.entered.cancel();
        if self.block.load(SeqCst) {
            self.release.cancelled().await
        }
        Ok(())
    }
}
impl PersistentResource for Memory {
    fn persistent_descriptor(&self) -> Descriptor {
        self.captures.fetch_add(1, SeqCst);
        let nic = ProbeNic {
            local_ip: [198, 51, 100, 2].into(),
            peer_ip: [10, 0, 1, 4].into(),
            local_mac: [2; 6],
            peer_mac: [4; 6],
            service_ports: vec![80],
        };
        Descriptor {
            passive: TcpRoute {
                local_ip: [169, 254, 169, 254].into(),
                peer_ip: nic.peer_ip,
                local_mac: nic.local_mac,
                peer_mac: nic.peer_mac,
                local_port: 80,
                peer_port: 0,
                any_peer_port: true,
            },
            config: Config {
                nic,
                paths: vec!["/healthz".into()],
                evidence_limit: 2,
            },
            services: vec![Service {
                name: "web".into(),
                port: 80,
                path: "/healthz".into(),
            }],
            arp: None,
            binding: Binding {
                owner: [1; 32],
                deployment: [2; 32],
                lease: [3; 32],
                backend_incarnation: [4; 32],
            },
        }
    }
}
impl Issued for Memory {
    fn issuance(&self) -> Issuance {
        Issuance {
            lease: self.lease.clone(),
            backend_incarnation: [4; 32],
            policy_generation: "b".repeat(64),
        }
    }
}

#[derive(Default)]
pub(super) struct Link(Context);
impl probe::operation::Backend for Link {
    fn now(&self) -> Time {
        unreachable!()
    }
    fn admission(&self) -> probe::Result<()> {
        Ok(())
    }
    fn dispatch(&self, _: Context, _: Worker) {
        unreachable!()
    }
}
impl Persistent for Link {
    type Probe = Self;
    fn lifetime(&self) -> &Context {
        &self.0
    }
    fn bind(self: &Arc<Self>, d: &Descriptor) -> probe::Result<Scope> {
        Registry::new(d.config.nic.service_ports.clone(), self.clone()).bind(d.binding, &d.services)
    }
    fn begin_close(&self) {
        self.0.cancel()
    }
    async fn close(&self, _: &Context) -> probe::Result<()> {
        self.0.cancel();
        Ok(())
    }
    async fn wait(&self, _: &Context) -> probe::Result<()> {
        Err(probe::Error::Closed)
    }
    fn open(self: &Arc<Self>, _: &Context, _: u16) -> probe::Result<Arc<Self>> {
        unreachable!()
    }
}
impl Exchange for Link {
    type Stream = ();
    fn local_port(&self) -> u16 {
        unreachable!()
    }
    fn begin_close(&self) {
        unreachable!()
    }
    async fn close(&self) -> probe::Result<()> {
        unreachable!()
    }
    async fn done(&self) {
        unreachable!()
    }
    async fn dial(&self, _: &Context) -> probe::Result<()> {
        unreachable!()
    }
}
pub(super) type TestCoordinator = Coordinator<Local, Memory, Link>;
pub(super) fn window() -> Window {
    let start = OffsetDateTime::from_unix_timestamp(1_800_000_000).unwrap();
    Window {
        deadline: start + Duration::from_secs(5),
        original_lifetime: start + Duration::from_secs(10),
    }
}
pub(super) async fn fixture() -> (TestCoordinator, Arc<Memory>, Context, Lease) {
    let ctx = Context::until(Instant::now() + Duration::from_secs(10));
    let owner = Owner {
        account: "000000000000".into(),
        region: "us-east-1".into(),
        instance: "i-test".into(),
        deployment: "stack:1".into(),
        ..Default::default()
    };
    let db = Arc::new(Mutex::new(rusqlite::Connection::open_in_memory().unwrap()));
    let store = Arc::new(Store::new(db, Arc::new(Local)).unwrap());
    let pending = store.acquire(&ctx, &owner, || Ok([1; 32])).await.unwrap();
    let lease = store.reconcile(&ctx, &pending).await.unwrap();
    let r = Arc::new(Memory {
        lease: lease.clone(),
        captures: 0.into(),
        closes: 0.into(),
        block: false.into(),
        entered: Context::default(),
        release: Context::default(),
    });
    (
        Coordinator::new(store, "a".repeat(64)).unwrap(),
        r,
        ctx,
        lease,
    )
}
