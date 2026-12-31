use super::*;
use crate::{
    battle::capabilities::registry::Launch,
    lease::{Disposition, Intent, Observation, Pending},
};
use std::{
    sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
    time::Duration,
};
use tokio::time::Instant;

#[derive(Default)]
struct Receipt {
    sealed: AtomicBool,
    fenced: AtomicBool,
}
impl Source for Receipt {
    fn launch(&self) -> Result<Launch> {
        anyhow::bail!("fixture has no physical launch")
    }
    fn ready(&self) -> bool {
        !self.sealed.load(SeqCst) && !self.fenced.load(SeqCst)
    }
    async fn seal(&self, _: &Context) -> bool {
        self.sealed.store(true, SeqCst);
        true
    }
    async fn wait_cleanup(&self, _: &Context) -> bool {
        !self.ready()
    }
}

#[derive(Default)]
struct Device<const ID: u16> {
    failed: bool,
    blocked: bool,
    entered: Context,
    release: Context,
    stopped: AtomicBool,
    cleanup: AtomicUsize,
    uncertain: AtomicBool,
    receipt: Arc<Receipt>,
}
impl<const ID: u16> lease::Backend for Device<ID> {
    type Error = std::io::Error;
    fn dispatch<'a>(
        &'a self,
        _: &'a Context,
        _: Intent,
    ) -> Pending<'a, (Disposition, Option<Self::Error>)> {
        Box::pin(async { (Disposition::Rejected, None) })
    }
    fn observe<'a>(
        &'a self,
        _: &'a Context,
        _: Intent,
    ) -> Pending<'a, std::io::Result<Observation>> {
        Box::pin(async { Err(std::io::ErrorKind::Unsupported.into()) })
    }
}
impl<const ID: u16> Machine for Device<ID> {
    type Receipt = Receipt;
    type Stream = u16;
    type Command = u16;
    type Output = u16;
    type Session = u16;
    type Terminal = u16;
    async fn launch(&self, _: &Context, lifetime: &Context, plan: &Plan) -> LaunchResult<Receipt> {
        assert!(!lifetime.is_cancelled());
        assert_eq!(plan.data().image_id, "ami-1");
        self.entered.cancel();
        if self.blocked {
            self.release.cancelled().await;
        }
        LaunchResult {
            receipt: Some(self.receipt.clone()),
            result: if self.failed {
                Err(anyhow::anyhow!("failed after acquisition"))
            } else {
                Ok(())
            },
        }
    }
    fn seal_nic(&self) {
        self.stopped.store(true, SeqCst);
        self.receipt.fenced.store(true, SeqCst);
    }
    async fn wait_cleanup(&self, c: &Context, r: Option<&Receipt>) -> Result<()> {
        assert!(self.stopped.load(SeqCst));
        if let Some(r) = r {
            assert!(r.wait_cleanup(c).await);
        }
        self.cleanup.fetch_add(1, SeqCst);
        ensure!(!self.uncertain.load(SeqCst), "unconfirmed");
        Ok(())
    }
    async fn dial(
        &self,
        _: &Context,
        _: &Receipt,
        port: u16,
        _: Option<Opened<'_>>,
    ) -> Result<u16> {
        Ok(ID + port)
    }
    async fn run(&self, _: &Context, _: &Receipt, v: u16) -> Result<u16> {
        Ok(ID + v)
    }
    async fn terminal(&self, _: &Context, _: &Receipt, v: u16) -> Result<u16> {
        Ok(ID + v)
    }
}

fn deadline() -> Context {
    Context::until(Instant::now() + Duration::from_secs(10))
}
fn make<const ID: u16>() -> Arc<Fleet<Device<ID>>> {
    Fleet::new(Images::new(vec!["ami-1".into()]), deadline()).unwrap()
}
fn plan(images: &Images) -> Plan {
    let c=super::super::compile("stack","Server",serde_json::json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"subnet","SecurityGroupIds":["sg-1"],"UserData":"YQ=="})).unwrap();
    images.prepare("region", &c).unwrap()
}

async fn exercise<const ID: u16>() {
    let f = make::<ID>();
    let p = plan(f.images());
    let id = p.data().instance_id.clone();
    assert!(f.configured());
    assert!(f.begin(plan(make::<ID>().images())).is_err());
    let mut a = f.begin(p).unwrap();
    let d = Arc::new(Device::default());
    a.reserve().unwrap();
    assert!(f.reserved(&id));
    assert!(f.target("region", &id).is_err());
    a.install(d.clone()).unwrap();
    let c = deadline();
    let r = a.launch(&c).await.unwrap();
    assert!(Arc::ptr_eq(&a.finish().unwrap(), &r));
    assert!(f.target("other", &id).is_err());
    assert!(f.seal(&c, "region", "other", &id).await.is_err());
    let t = f.target("region", &id).unwrap();
    assert_eq!(t.dial(&c, 80, None).await.unwrap(), ID + 80);
    assert_eq!(t.run(&c, 1).await.unwrap(), ID + 1);
    assert_eq!(t.terminal(&c, 2).await.unwrap(), ID + 2);
    f.seal(&c, "region", "stack", &id).await.unwrap();
    assert!(!r.ready());
    assert!(t.run(&c, 1).await.is_err());
    assert!(f.target("region", &id).is_err());
    f.wait_cleanup(&c, "region", "stack", &id).await.unwrap();
    assert_eq!(d.cleanup.load(SeqCst), 1);
    assert!(f.begin(plan(f.images())).unwrap().reserve().is_err());
    f.shutdown(&c).await.unwrap();
    assert!(!f.configured());
    assert!(f.begin(plan(f.images())).is_err());
}
#[tokio::test(start_paused = true)]
async fn same_ec2_calls_with_two_machine_types() {
    exercise::<1>().await;
    exercise::<2>().await;
}

#[tokio::test(start_paused = true)]
async fn shutdown_during_reservation() {
    let f = make::<1>();
    let mut a = f.begin(plan(f.images())).unwrap();
    let id = a.plan().data().instance_id.clone();
    let waiter = f.clone();
    let task = tokio::spawn(async move { waiter.shutdown(&deadline()).await });
    tokio::task::yield_now().await;
    assert!(!f.configured());
    assert!(a.reserve().is_err());
    assert!(f.reserved(&id));
    assert!(!task.is_finished());
    drop(a);
    task.await.unwrap().unwrap();
}
#[tokio::test(start_paused = true)]
async fn seal_before_backend_install() {
    let f = make::<1>();
    let mut a = f.begin(plan(f.images())).unwrap();
    a.reserve().unwrap();
    assert!(
        f.seal(&deadline(), "region", "stack", &a.plan().data().instance_id)
            .await
            .is_err()
    );
    let d = Arc::new(Device::default());
    assert!(a.install(d.clone()).is_err());
    assert!(d.stopped.load(SeqCst));
    drop(a);
    f.shutdown(&deadline()).await.unwrap();
    assert_eq!(d.cleanup.load(SeqCst), 1);
}
#[tokio::test(start_paused = true)]
async fn partial_receipt_and_repeated_cleanup() {
    let f = make::<1>();
    let mut a = f.begin(plan(f.images())).unwrap();
    let d = Arc::new(Device {
        failed: true,
        uncertain: true.into(),
        ..Default::default()
    });
    a.reserve().unwrap();
    a.install(d.clone()).unwrap();
    assert!(a.launch(&deadline()).await.is_err());
    assert!(!a.receipt().unwrap().ready());
    assert!(a.finish().is_err());
    assert!(f.shutdown(&deadline()).await.is_err());
    d.uncertain.store(false, SeqCst);
    f.shutdown(&deadline()).await.unwrap();
    assert_eq!(d.cleanup.load(SeqCst), 2);
}

#[tokio::test(start_paused = true)]
async fn cancelled_launch_retains_late_receipt() {
    let f = make::<1>();
    let mut a = f.begin(plan(f.images())).unwrap();
    let d = Arc::new(Device {
        blocked: true,
        ..Default::default()
    });
    a.reserve().unwrap();
    a.install(d.clone()).unwrap();
    let task = tokio::spawn(async move { a.launch(&deadline()).await });
    d.entered.cancelled().await;
    task.abort();
    assert!(matches!(task.await,Err(e) if e.is_cancelled()));
    assert!(d.stopped.load(SeqCst));
    assert!(
        f.shutdown(&Context::until(Instant::now() + Duration::from_millis(5)))
            .await
            .is_err()
    );
    assert_eq!(d.cleanup.load(SeqCst), 0);
    d.release.cancel();
    f.shutdown(&deadline()).await.unwrap();
    assert!(!d.receipt.ready());
    assert_eq!(d.cleanup.load(SeqCst), 1);
}

#[tokio::test(start_paused = true)]
async fn journal_between_network_and_receipt_including_repeated_shutdown() {
    let d = Arc::new(Device::<1>::default());
    let calls = Arc::new(AtomicUsize::new(0));
    let (seen, counter) = (d.clone(), calls.clone());
    let f = Fleet::with_journal(
        Images::new(vec!["ami-1".into()]),
        deadline(),
        Arc::new(move |_, p| {
            assert_eq!(p.data().stack_id, "stack");
            assert!(seen.stopped.load(SeqCst));
            if counter.fetch_add(1, SeqCst) == 0 {
                assert!(!seen.receipt.sealed.load(SeqCst));
                anyhow::bail!("journal unavailable")
            }
            Ok(())
        }),
    )
    .unwrap();
    let mut a = f.begin(plan(f.images())).unwrap();
    a.reserve().unwrap();
    a.install(d.clone()).unwrap();
    a.launch(&deadline()).await.unwrap();
    a.finish().unwrap();
    let err = f.shutdown(&deadline()).await.unwrap_err();
    assert!(err.to_string().contains("journal unavailable"));
    assert!(!d.receipt.ready());
    assert_eq!(calls.load(SeqCst), 2);
    assert_eq!(d.cleanup.load(SeqCst), 1);
    f.shutdown(&deadline()).await.unwrap();
    assert_eq!(calls.load(SeqCst), 4);
}
#[tokio::test(start_paused = true)]
async fn no_receipt_is_journalled_before_join() {
    let calls = Arc::new(AtomicUsize::new(0));
    let counter = calls.clone();
    let f = Fleet::<Device<1>>::with_journal(
        Images::new(vec!["ami-1".into()]),
        deadline(),
        Arc::new(move |_, _| {
            counter.fetch_add(1, SeqCst);
            anyhow::bail!("journal unavailable")
        }),
    )
    .unwrap();
    let mut a = f.begin(plan(f.images())).unwrap();
    a.reserve().unwrap();
    let id = a.plan().data().instance_id.clone();
    drop(a);
    let error = f
        .seal(&deadline(), "region", "stack", &id)
        .await
        .unwrap_err()
        .to_string();
    assert!(error.contains(PENDING) && error.contains("journal unavailable"));
    f.shutdown(&deadline()).await.unwrap();
    assert_eq!(calls.load(SeqCst), 4);
}

#[tokio::test(start_paused = true)]
async fn uncommitted_launch_fences_and_retains_seal() {
    for ending in ["abort", "drop", "finish_failed"] {
        let calls = Arc::new(AtomicUsize::new(0));
        let counter = calls.clone();
        let f = Fleet::with_journal(
            Images::new(vec!["ami-1".into()]),
            deadline(),
            Arc::new(move |_, _| {
                counter.fetch_add(1, SeqCst);
                Ok(())
            }),
        )
        .unwrap();
        let d = Arc::new(Device::<1>::default());
        let mut a = f.begin(plan(f.images())).unwrap();
        a.reserve().unwrap();
        a.install(d.clone()).unwrap();
        let r = a.launch(&deadline()).await.unwrap();
        assert!(r.ready());
        match ending {
            "abort" => a.abort(&deadline()).await.unwrap(),
            "drop" => drop(a),
            _ => {
                r.sealed.store(true, SeqCst);
                assert!(a.finish().is_err());
            }
        }
        assert!(d.stopped.load(SeqCst));
        assert!(!r.ready());
        wait(&deadline(), &f.launches, |n| *n == 0).await.unwrap();
        assert!(r.sealed.load(SeqCst));
        assert_eq!(calls.load(SeqCst), 1);
    }
}
