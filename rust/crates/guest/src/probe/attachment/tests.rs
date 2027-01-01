use super::super::{
    operation::{Backend, Registry, Worker},
    outcome::Outcome,
    owned::{Acceptance, SLOT_TEST},
    wire::Time,
};
use super::*;
use crate::net::sessions::ProbeNic;
use std::sync::{
    Mutex,
    atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
};
use std::time::Duration;

struct Memory {
    descriptor: Mutex<Descriptor>,
    released: Arc<AtomicUsize>,
    closed: AtomicBool,
}

fn descriptor() -> Descriptor {
    let nic = ProbeNic {
        local_ip: [10, 0, 0, 1].into(),
        peer_ip: [10, 0, 0, 2].into(),
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_mac: [2, 0, 0, 0, 0, 2],
        service_ports: vec![80],
    };
    Descriptor {
        passive: TcpRoute {
            local_ip: nic.local_ip,
            peer_ip: nic.peer_ip,
            local_mac: nic.local_mac,
            peer_mac: nic.peer_mac,
            local_port: 8080,
            peer_port: 0,
            any_peer_port: true,
        },
        arp: Some(arp::Config {
            guest_ip: nic.peer_ip.into(),
            gateway_ip: nic.local_ip.into(),
            guest_mac: nic.peer_mac,
            gateway_mac: nic.local_mac,
        }),
        config: Config {
            nic,
            paths: vec!["/".into(), "/healthz".into()],
            evidence_limit: 2,
        },
        services: vec![Service {
            name: "web".into(),
            port: 80,
            path: "/healthz".into(),
        }],
        binding: Binding {
            owner: [1; 32],
            deployment: [2; 32],
            lease: [3; 32],
            backend_incarnation: [4; 32],
        },
    }
}

impl PersistentResource for Memory {
    fn persistent_descriptor(&self) -> Descriptor {
        self.descriptor.lock().unwrap().clone()
    }
}
impl Resource for Memory {
    fn admit_exchange(&self, _: &Context, client: u16, port: u16) -> Result<Permit> {
        assert_eq!((client, port), (PROBE_SOURCE_PORT, 80));
        let count = self.released.clone();
        Ok(Box::new(move || {
            count.fetch_add(1, SeqCst);
        }))
    }
    fn transact(&self, _: &Context, _: Acceptance<'_>, _: &mut dyn FnMut() -> Outcome) -> Outcome {
        unreachable!()
    }
    async fn read(&self, _: &mut [u8]) -> Result<usize> {
        unreachable!()
    }
    async fn writable(&self) -> Result<()> {
        unreachable!()
    }
    fn deliver(&self, _: &[u8]) -> Result<bool> {
        unreachable!()
    }
    async fn close(&self) -> Result<()> {
        self.closed.store(true, SeqCst);
        Ok(())
    }
}
fn resource() -> Arc<Memory> {
    Arc::new(Memory {
        descriptor: Mutex::new(descriptor()),
        released: Default::default(),
        closed: AtomicBool::new(false),
    })
}
fn deadline() -> Instant {
    Instant::now() + Duration::from_secs(30)
}

#[tokio::test]
async fn reject_before_ownership_transfer() {
    let _guard = SLOT_TEST.lock().await;
    let r = resource();
    let ctx = Context::until(deadline());
    let cases: [fn(&mut Descriptor); 8] = [
        |d| d.binding.owner = [0; 32],
        |d| d.passive.local_port = PROBE_SOURCE_PORT,
        |d| d.passive.any_peer_port = false,
        |d| d.services.push(d.services[0].clone()),
        |d| d.services[0].port = 8080,
        |d| d.services[0].path = "/other".into(),
        |d| d.arp.as_mut().unwrap().guest_mac[5] += 1,
        |d| d.passive.local_port = 0,
    ];
    for edit in cases {
        let mut d = descriptor();
        edit(&mut d);
        *r.descriptor.lock().unwrap() = d;
        assert!(new_session(&ctx, r.clone()).is_err());
    }
    assert!(!r.closed.load(SeqCst));
}

#[derive(Default)]
struct Link {
    lifetime: Context,
    stall: AtomicBool,
    done: Context,
    capacity: AtomicBool,
    closed: AtomicBool,
    dials: AtomicUsize,
}
impl Backend for Link {
    fn now(&self) -> Time {
        unreachable!()
    }
    fn admission(&self) -> Result<()> {
        Ok(())
    }
    fn dispatch(&self, _: Context, _: Worker) {
        unreachable!()
    }
}
impl Persistent for Link {
    type Probe = Self;
    fn lifetime(&self) -> &Context {
        &self.lifetime
    }
    fn bind(self: &Arc<Self>, d: &Descriptor) -> Result<Scope> {
        Registry::new(d.config.nic.service_ports.clone(), self.clone()).bind(d.binding, &d.services)
    }
    fn begin_close(&self) {
        self.closed.store(true, SeqCst);
    }
    async fn close(&self, _: &Context) -> Result<()> {
        Persistent::begin_close(self);
        Ok(())
    }
    async fn wait(&self, _: &Context) -> Result<()> {
        Ok(())
    }
    fn open(self: &Arc<Self>, ctx: &Context, _: u16) -> Result<Arc<Self>> {
        assert!(std::ptr::eq(ctx, self.lifetime()));
        if self.capacity.load(SeqCst) {
            Err(Error::Capacity)
        } else {
            Ok(self.clone())
        }
    }
}
impl Exchange for Link {
    type Stream = ();
    fn local_port(&self) -> u16 {
        PROBE_SOURCE_PORT
    }
    fn begin_close(&self) {
        self.done.cancel()
    }
    async fn close(&self) -> Result<()> {
        self.done.cancel();
        Ok(())
    }
    async fn done(&self) {
        self.done.cancelled().await;
    }
    async fn dial(&self, ctx: &Context) -> Result<()> {
        assert!(std::ptr::eq(ctx, self.lifetime()));
        self.dials.fetch_add(1, SeqCst);
        if self.stall.load(SeqCst) {
            self.done.cancelled().await;
            return Err(Error::Closed);
        }
        Ok(())
    }
}
type Handle = Attachment<Memory, Link>;

#[tokio::test]
async fn transfer_failure_keeps_distinct_cleanup_obligations() {
    let _guard = SLOT_TEST.lock().await;
    for transferred in [false, true] {
        let r = resource();
        let link = Arc::new(Link::default());
        let ctx = Context::until(deadline());
        let owner = new_session(&ctx, r.clone()).unwrap();
        let admission = Context::default();
        let err = Handle::attach(owner.clone(), &admission, deadline(), |_, _, _| {
            if !transferred {
                return Err(Error::Deadline);
            }
            admission.cancel();
            Ok(link.clone())
        })
        .err()
        .unwrap();
        let h = err.0.unwrap();
        assert!(h.scope().is_none());
        assert_eq!(h.service_transferred(), transferred);
        assert_eq!(link.closed.load(SeqCst), transferred);
        h.close(&ctx).await.unwrap();
        assert!(r.closed.load(SeqCst));
        assert!(matches!(
            Handle::attach(owner, &ctx, deadline(), |_, _, _| unreachable!()),
            Err((None, _))
        ));
    }
}

#[tokio::test(start_paused = true)]
async fn successful_attachment_outlives_admission_and_drains_exchange() {
    let _guard = SLOT_TEST.lock().await;
    let r = resource();
    let link = Arc::new(Link::default());
    let ctx = Context::until(deadline());
    let admission = Context::default();
    let owner = new_session(&ctx, r.clone()).unwrap();
    r.descriptor.lock().unwrap().services.clear();
    let h = Handle::attach(owner, &admission, deadline(), |_, _, _| Ok(link.clone()))
        .ok()
        .unwrap();
    admission.cancel();
    assert!(h.scope().unwrap().service("web").is_some());
    link.capacity.store(true, SeqCst);
    let short = Context::until(Instant::now() + Duration::from_millis(2));
    let err = h.dial(&short, 80, None).await.unwrap_err();
    assert_eq!(err.0, vec![Error::Capacity, Error::Deadline]);
    link.capacity.store(false, SeqCst);
    h.dial(&ctx, 80, None).await.unwrap();
    assert_eq!(link.dials.load(SeqCst), 1);
    tokio::time::advance(DIAL_LIFETIME).await;
    tokio::task::yield_now().await;
    assert_eq!(r.released.load(SeqCst), 1);
    assert!(!link.closed.load(SeqCst));
    h.close(&ctx).await.unwrap();
    h.wait(&ctx).await.unwrap();
    assert!(h.scope().unwrap().service("web").is_some());
}

#[tokio::test(start_paused = true)]
async fn refusal_sends_nothing_and_pending_dial_only_closes_exchange() {
    let _guard = SLOT_TEST.lock().await;
    for refuse in [true, false] {
        let ctx = Context::until(deadline());
        let r = resource();
        let owner = new_session(&ctx, r.clone()).unwrap();
        let link = Arc::new(Link::default());
        link.stall.store(true, SeqCst);
        let h = Handle::attach(owner, &ctx, deadline(), |_, _, _| Ok(link.clone()))
            .ok()
            .unwrap();
        let short = Context::until(Instant::now() + Duration::from_millis(5));
        let refusal: Opened<'_> = Box::new(|_| Err(Error::Binding));
        let err = h
            .dial(&short, 80, refuse.then_some(refusal))
            .await
            .unwrap_err();
        tokio::task::yield_now().await;
        if refuse {
            assert_eq!(err.causes(), &[Error::Binding]);
        } else {
            assert_eq!(err.causes(), &[Error::Closed, Error::Deadline]);
        }
        assert_eq!(link.dials.load(SeqCst), usize::from(!refuse));
        assert_eq!(r.released.load(SeqCst), usize::from(!refuse));
        assert!(link.done.is_cancelled());
        assert!(!link.lifetime.is_cancelled());
        h.close(&ctx).await.unwrap();
    }
}

#[test]
fn close_reports_both_obligations_and_original_error() {
    let err = drained(
        Err(Error::Deadline),
        Err(Error::DrainUncertain),
        Some(Err(Error::Io)),
    )
    .unwrap_err();
    assert_eq!(
        err.causes(),
        &[Error::Deadline, Error::DrainUncertain, Error::Io]
    );
    assert_eq!(
        drained(Ok(()), Err(Error::Cancelled), Some(Err(Error::Io)))
            .unwrap_err()
            .causes(),
        &[Error::Cancelled]
    );
}

#[test]
fn missing_runtime_cannot_take_admission() {
    use std::task::{Context as PollContext, Poll, Waker};
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .unwrap();
    let _guard = runtime.block_on(SLOT_TEST.lock());
    let ctx = Context::until(deadline());
    let link = Arc::new(Link::default());
    let h = runtime.block_on(async {
        let owner = new_session(&ctx, resource()).unwrap();
        Handle::attach(owner, &ctx, deadline(), |_, _, _| Ok(link.clone()))
            .ok()
            .unwrap()
    });
    let mut call = std::pin::pin!(h.dial(
        &ctx,
        80,
        Some(Box::new(|_| panic!("admitted without runtime")))
    ));
    let Poll::Ready(Err(err)) = call
        .as_mut()
        .poll(&mut PollContext::from_waker(Waker::noop()))
    else {
        panic!("runtime error required")
    };
    assert_eq!(err.causes(), &[Error::OwnedSession]);
    runtime.block_on(h.close(&ctx)).unwrap();
}
