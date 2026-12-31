//! Bounded, one-shot child admission. Observation is independent of lifetime.
//! The dedicated owner survives cancellation while exec is in flight.
#![allow(
    clippy::disallowed_methods,
    reason = "native creator thread and anonymous pipe validation"
)]
#[cfg(target_os = "macos")]
use super::darwin::{Owner, require_anonymous_pipe, start};
#[cfg(target_os = "linux")]
use super::linux::{Owner, start};
use super::*;
use std::os::fd::{AsFd, OwnedFd};

#[cfg(target_os = "linux")]
fn require_anonymous_pipe(fd: &OwnedFd) -> Result<()> {
    use std::os::fd::AsRawFd;
    let link = std::fs::read_link(format!("/proc/self/fd/{}", fd.as_raw_fd()))?;
    let bytes = link.as_os_str().as_encoded_bytes();
    if !bytes.starts_with(b"pipe:[") || !bytes.ends_with(b"]") {
        return Err(Error::Unsupported);
    }
    Ok(())
}

#[derive(Default)]
struct Evidence {
    child: std::sync::OnceLock<Process>,
    exit: std::sync::OnceLock<Exit>,
}
pub struct LaunchAttempt {
    evidence: Arc<Evidence>,
    life: Context,
    completion: Arc<std::sync::OnceLock<Result<()>>>,
    ready: watch::Receiver<Option<Result<Process>>>,
    done: watch::Receiver<Option<Result<Exit>>>,
}
impl LaunchAttempt {
    /// A readiness error can accompany an owned child. The handle is
    /// observational only and never licenses retry or release of the lease.
    pub fn process(&self) -> Option<Process> {
        self.ready.borrow().as_ref()?;
        self.evidence.child.get().cloned()
    }
    /// A kernel wait may have completed despite other cleanup errors.
    pub fn reaped_exit(&self) -> Option<Exit> {
        self.done.borrow().as_ref()?;
        self.evidence.exit.get().copied()
    }
    pub fn lifetime(&self) -> &Context {
        &self.life
    }
    pub fn cancel(&self) -> Result<()> {
        self.life.cancel();
        Ok(())
    }
    pub async fn wait(&self, ctx: &Context) -> Result<Process> {
        check(ctx)?;
        tokio::select! {
            biased;
            result=observe(ctx,self.ready.clone())=>{
                let child=result?;
                check(ctx)?;
                let current=check(&self.life);
                self.completion.get().cloned().unwrap_or(current)?;
                Ok(child)
            }
            _=self.life.cancelled()=>Err(check(&self.life).err().unwrap_or(Error::Cancelled)),
        }
    }
    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<Exit> {
        let result = observe(ctx, self.done.clone()).await;
        check(ctx)?;
        result
    }
    pub fn started_nothing(&self) -> bool {
        matches!(&*self.ready.borrow(),Some(Err(e)) if !matches!(e,Error::OwnershipUncertain))
    }
}

pub fn begin_supervisor_bound_launch(
    ctx: &Context,
    spec: Spec,
    pipe: &impl AsFd,
) -> Result<LaunchAttempt> {
    check(ctx)?;
    spec.validate()?;
    let permit = SLOTS.try_acquire().map_err(|_| Error::SupervisorBudget)?;
    let fd = rustix::io::fcntl_dupfd_cloexec(pipe, PRIVATE_FD)?;
    let checked = (|| {
        let stat = rustix::fs::fstat(&fd)?;
        if rustix::fs::FileType::from_raw_mode(stat.st_mode) != rustix::fs::FileType::Fifo {
            return Err(Error::Unsupported);
        }
        require_anonymous_pipe(&fd)
    })();
    if let Err(e) = checked {
        nix::unistd::close(fd).map_err(|_| Error::OwnershipUncertain)?;
        return Err(e);
    }
    admit(ctx, spec, fd, permit, start)
}

// Keep the exact handle and permit on an uncertain launch or wait. The
// registry is bounded by the same permits as new launches.
static UNCERTAIN: Mutex<Vec<Option<Process>>> = Mutex::new(Vec::new());

pub(super) fn begin_owned(ctx: &Context, spec: Spec, private: OwnedFd) -> Result<LaunchAttempt> {
    let admission = (|| {
        check(ctx)?;
        spec.validate()?;

        let permit = SLOTS.try_acquire().map_err(|_| Error::SupervisorBudget)?;
        Ok(permit)
    })();
    let permit = match admission {
        Ok(v) => v,
        Err(e) => {
            nix::unistd::close(private).map_err(|_| Error::OwnershipUncertain)?;
            return Err(e);
        }
    };
    admit(ctx, spec, private, permit, start)
}

type Start = fn(&Context, Spec, bool, Option<OwnedFd>) -> Result<(Process, Owner, bool)>;
fn admit(
    ctx: &Context,
    spec: Spec,
    private: OwnedFd,
    permit: tokio::sync::SemaphorePermit<'static>,
    launch: Start,
) -> Result<LaunchAttempt> {
    let evidence = Arc::new(Evidence::default());
    let (ready, rx) = watch::channel(None);
    let (done, finished) = watch::channel(None);
    let life = ctx.scoped();
    let completion = Arc::new(std::sync::OnceLock::new());
    let attempt = LaunchAttempt {
        evidence: evidence.clone(),
        completion: completion.clone(),
        life: life.clone(),
        ready: rx,
        done: finished,
    };
    let fd = Arc::new(Mutex::new(Some(private)));
    let worker = fd.clone();
    let thread = std::thread::Builder::new()
        .name("guest-attempt".into())
        .spawn(move || {
            let private = worker.lock().unwrap().take();
            let (result, uncertain, handle) = match launch(&life, spec, true, private) {
                Err(error) => {
                    ready.send_replace(Some(Err(error.clone())));
                    let debt = matches!(error, Error::OwnershipUncertain);
                    (Err(error), debt, None)
                }
                Ok((process, owner, confirmed)) => {
                    let _ = evidence.child.set(process.clone());
                    let watched = process.clone();
                    let cancel = life.clone();
                    let monitor = std::thread::Builder::new()
                        .name("guest-lifetime".into())
                        .spawn(move || watch_lifetime(watched, cancel));
                    let confirmed = confirmed && monitor.is_ok();
                    if monitor.is_err() {
                        let _ = process.terminate();
                    }
                    if confirmed {
                        ready.send_replace(Some(Ok(process.clone())));
                    } else {
                        ready.send_replace(Some(Err(Error::OwnershipUncertain)));
                        life.cancel();
                    }
                    let reaped = owner.reap();
                    if let Ok(exit) = &reaped {
                        let _ = evidence.exit.set(*exit);
                    }
                    let signal = monitor
                        .map_err(Error::from)
                        .and_then(|task| task.join().unwrap_or(Err(Error::OwnershipUncertain)));
                    let debt = !confirmed || reaped.is_err();
                    let result = if confirmed {
                        reaped.and_then(|exit| signal.map(|()| exit))
                    } else {
                        Err(Error::OwnershipUncertain)
                    };
                    (result, debt, Some(process))
                }
            };
            if uncertain {
                UNCERTAIN.lock().unwrap().push(handle);
                permit.forget();
            } else {
                drop(permit);
            }
            // Preserve prior cancellation even after the child has been reaped.
            let _ = completion.set(check(&life));
            done.send_replace(Some(result));
            life.cancel();
        });
    if let Err(e) = thread {
        if let Some(file) = fd.lock().unwrap().take() {
            nix::unistd::close(file).map_err(|_| Error::OwnershipUncertain)?;
        }
        return Err(e.into());
    }
    Ok(attempt)
}

// A caller may park or drop its executor after observing readiness. One
// timer driver per admitted attempt remains independent of that executor.
fn watch_lifetime(process: Process, life: Context) -> Result<()> {
    let runtime = match tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
    {
        Ok(runtime) => runtime,
        Err(e) => {
            process.terminate()?;
            return Err(e.into());
        }
    };
    runtime.block_on(async {
        let observer = Context::default();
        tokio::select! {
            biased;
            _=process.wait(&observer)=>Ok(()),
            _=life.cancelled()=>process.terminate(),
        }
    })
}

#[cfg(all(test, target_os = "linux"))]
#[tokio::test]
async fn uncertain_release_keeps_reaping_evidence_and_admission_debt() {
    static TEST_SLOT: Semaphore = Semaphore::const_new(1);
    let spec = super::linux::tests::fixture("sleep");
    let (input, _output) = std::io::pipe().unwrap();
    let ctx = Context::until(tokio::time::Instant::now() + std::time::Duration::from_secs(5));
    let a = admit(
        &ctx,
        spec,
        input.into(),
        TEST_SLOT.try_acquire().unwrap(),
        |ctx, spec, bound, fd| {
            let (process, owner, _) = start(ctx, spec, bound, fd)?;
            // The real duplicate was closed. Inject uncertainty only in the receipt.
            Ok((process, owner, false))
        },
    )
    .unwrap();
    assert!(matches!(
        a.wait_cleanup(&ctx).await,
        Err(Error::OwnershipUncertain)
    ));
    assert!(matches!(a.wait(&ctx).await, Err(Error::OwnershipUncertain)));
    assert!(a.process().is_some());
    assert_eq!(
        a.reaped_exit(),
        Some(Exit {
            reaped: true,
            code: -1
        })
    );
    assert!(!a.started_nothing());
    assert_eq!(TEST_SLOT.available_permits(), 0);
}

#[cfg(all(test, target_os = "linux"))]
#[tokio::test]
async fn cancelled_after_start_before_publication_is_still_reaped() {
    static TEST_SLOT: Semaphore = Semaphore::const_new(1);
    static STARTED: tokio::sync::Notify = tokio::sync::Notify::const_new();
    let (input, _output) = std::io::pipe().unwrap();
    let ctx = Context::until(tokio::time::Instant::now() + std::time::Duration::from_secs(5));
    let a = admit(
        &ctx,
        super::linux::tests::fixture("sleep"),
        input.into(),
        TEST_SLOT.try_acquire().unwrap(),
        |ctx, spec, bound, fd| {
            let child = start(ctx, spec, bound, fd);
            STARTED.notify_one();
            while !ctx.is_cancelled() {
                std::thread::sleep(std::time::Duration::from_millis(1));
            }
            child
        },
    )
    .unwrap();
    STARTED.notified().await;
    a.cancel().unwrap();
    assert!(matches!(a.wait(&ctx).await, Err(Error::Cancelled)));
    assert_eq!(
        a.wait_cleanup(&ctx).await.unwrap(),
        Exit {
            reaped: true,
            code: -1
        }
    );
    assert!(matches!(a.wait(&ctx).await, Err(Error::Cancelled)));
    assert_eq!(TEST_SLOT.available_permits(), 1);
}
