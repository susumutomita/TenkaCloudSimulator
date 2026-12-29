//! No attempt launches a child. Only an anonymous socket pair is exercised.
use super::*;
use std::{
    sync::atomic::{AtomicUsize, Ordering},
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    time::Instant,
};

fn spec() -> Spec {
    Spec {
        executable: "/inert/qemu".into(),
        args: vec![],
        env: vec![],
    }
}
fn limit(seconds: u64) -> Context {
    Context::until(Instant::now() + Duration::from_secs(seconds))
}

#[derive(Clone)]
struct Mock {
    lifetime: Context,
    closes: Arc<AtomicUsize>,
    done: watch::Sender<Option<Result<()>>>,
    close_error: bool,
}
impl Mock {
    fn new(ctx: &Context) -> Self {
        Self {
            lifetime: ctx.child(ctx.deadline().unwrap()),
            closes: Arc::default(),
            done: watch::channel(None).0,
            close_error: false,
        }
    }
    fn finish(&self, result: Result<()>) {
        self.done.send_replace(Some(result));
        self.lifetime.cancel();
    }
}
impl Attempt for Mock {
    fn cancel(&self) -> Result<()> {
        self.closes.fetch_add(1, Ordering::SeqCst);
        self.lifetime.cancel();
        if self.close_error {
            Err(Error::OwnershipUncertain)
        } else {
            Ok(())
        }
    }
    fn lifetime(&self) -> &Context {
        &self.lifetime
    }
    fn ready<'a>(&'a self, ctx: &'a Context) -> Observation<'a> {
        Box::pin(async move {
            check(ctx)?;
            check(&self.lifetime)
        })
    }
    fn cleanup(&self) -> Observation<'_> {
        Box::pin(
            async move { super::super::observe(&Context::default(), self.done.subscribe()).await },
        )
    }
}

fn mock_pair(registry: &Registry, ctx: &Context, mock: &Mock) -> (NicLaunch, UnixStream) {
    let mut peer = None;
    let launch = begin(registry, ctx, spec(), UnixStream::pair, |_, s, child| {
        assert_eq!(s.executable, spec().executable);
        let std_stream = std::os::unix::net::UnixStream::from(child);
        assert!(rustix::fs::fcntl_getfl(&std_stream)?.contains(rustix::fs::OFlags::NONBLOCK));
        assert!(rustix::io::fcntl_getfd(&std_stream)?.contains(rustix::io::FdFlags::CLOEXEC));
        peer = Some(UnixStream::from_std(std_stream)?);
        Ok(Box::new(mock.clone()))
    })
    .unwrap();
    (launch, peer.unwrap())
}

#[tokio::test(start_paused = true)]
async fn owned_pair_close_does_not_confirm_reaping() {
    let registry = Registry::default();
    let ctx = limit(60);
    let mock = Mock::new(&ctx);
    let (mut launch, mut peer) = mock_pair(&registry, &ctx, &mock);
    launch.wait_ready(&ctx).await.unwrap();
    launch.write_all(&[3, 4]).await.unwrap();
    assert_eq!(peer.read_u16().await.unwrap(), 0x0304);
    peer.write_all(&[7, 8]).await.unwrap();
    assert_eq!(launch.read_u16().await.unwrap(), 0x0708);
    launch.close().unwrap();
    assert!(mock.lifetime.is_cancelled());
    launch.close().unwrap();
    assert_eq!(peer.read(&mut [0]).await.unwrap(), 0);
    assert!(launch.write_all(&[1]).await.is_err());
    assert!(matches!(
        launch.wait_cleanup(&limit(1)).await,
        Err(Error::Deadline)
    ));
    assert_eq!(registry.lock().unwrap().len(), 1);
    mock.finish(Ok(()));
    launch.wait_cleanup(&ctx).await.unwrap();
    assert_eq!(mock.closes.load(Ordering::SeqCst), 1);
    assert!(registry.lock().unwrap().is_empty());
    let observer = Context::default();
    observer.cancel();
    assert!(matches!(
        launch.wait_cleanup(&observer).await,
        Err(Error::Cancelled)
    ));
}

#[tokio::test(start_paused = true)]
async fn expiry_seals_a_pending_read_without_losing_owner() {
    let registry = Registry::default();
    let ctx = limit(1);
    let mock = Mock::new(&ctx);
    let (mut n, _peer) = mock_pair(&registry, &ctx, &mock);
    let read = tokio::time::timeout(Duration::from_secs(2), n.read_u8())
        .await
        .unwrap();
    assert!(read.is_err());
    assert_eq!(registry.lock().unwrap().len(), 1);
    mock.finish(Ok(()));
    n.wait_cleanup(&limit(1)).await.unwrap();
    assert_eq!(mock.closes.load(Ordering::SeqCst), 1);
}

#[tokio::test]
async fn validate_and_reserve_before_pair_creation() {
    let registry = Registry::default();
    let reject = |ctx: &Context, spec: Spec| {
        begin(
            &registry,
            ctx,
            spec,
            || panic!("pair created"),
            |_, _, _| panic!("attempt"),
        )
        .err()
        .unwrap()
    };
    assert!(matches!(
        reject(&Context::default(), spec()).error,
        Error::Invalid
    ));
    assert!(matches!(reject(&limit(0), spec()).error, Error::Deadline));
    let ctx = limit(60);
    assert!(matches!(
        reject(
            &ctx,
            Spec {
                executable: "relative".into(),
                ..spec()
            }
        )
        .error,
        Error::Invalid
    ));
    let failed = begin(
        &registry,
        &ctx,
        spec(),
        || Err(io::Error::other("pair failure")),
        |_, _, _| panic!("attempt"),
    )
    .err()
    .unwrap();
    assert!(failed.launch.is_none());
    assert!(registry.lock().unwrap().is_empty());
    let mut mocks = vec![];
    for _ in 0..LIMIT {
        let mock = Mock::new(&ctx);
        // Even a dropped observation retains the reservation until cleanup.
        drop(mock_pair(&registry, &ctx, &mock));
        mocks.push(mock);
    }
    assert!(matches!(
        reject(&ctx, spec()).error,
        Error::SupervisorBudget
    ));
    for mock in mocks {
        mock.finish(Ok(()));
    }
    tokio::task::yield_now().await;
    assert!(registry.lock().unwrap().is_empty());
}

#[tokio::test]
async fn attempted_handoff_failure_preserves_cleanup_receipt() {
    for uncertain in [false, true] {
        let ctx = limit(60);
        let registry = Registry::default();
        let rejected = begin(&registry, &ctx, spec(), UnixStream::pair, |_, _, child| {
            nix::unistd::close(child).unwrap();
            Err(if uncertain {
                Error::OwnershipUncertain
            } else {
                Error::SupervisorBudget
            })
        })
        .err()
        .unwrap();
        let n = rejected.launch.unwrap();
        assert!(matches!(n.wait_ready(&ctx).await, Err(Error::Invalid)));
        assert_eq!(n.wait_cleanup(&ctx).await.is_err(), uncertain);
        assert_eq!(registry.lock().unwrap().len(), usize::from(uncertain));
    }
}

#[tokio::test]
async fn uncertain_attempt_or_close_retains_debt() {
    for failed_close in [false, true] {
        let registry = Registry::default();
        let ctx = limit(60);
        let mut mock = Mock::new(&ctx);
        mock.close_error = failed_close;
        let (launch, _peer) = mock_pair(&registry, &ctx, &mock);
        mock.finish(if failed_close {
            Ok(())
        } else {
            Err(Error::OwnershipUncertain)
        });
        assert!(launch.wait_cleanup(&ctx).await.is_err());
        assert_eq!(launch.close().is_err(), failed_close);
        assert_eq!(mock.closes.load(Ordering::SeqCst), 1);
        drop(launch);
        assert_eq!(registry.lock().unwrap().len(), 1);
    }
}

#[test]
fn only_proven_refusal_or_reaping_settles() {
    let exit = |reaped| Ok(Exit { reaped, code: 0 });
    assert!(confirm(exit(true), false).is_ok());
    assert!(confirm(Err(Error::Invalid), true).is_ok());
    assert!(confirm(Err(Error::Invalid), false).is_err());
    assert!(confirm(Err(Error::OwnershipUncertain), true).is_err());
    assert!(confirm(exit(false), false).is_err());
}
