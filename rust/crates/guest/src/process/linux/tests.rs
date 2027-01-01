use super::*;
use std::{env, time::Duration};
use tokio::time::Instant;

pub(in crate::process) fn fixture(mode: &str) -> Spec {
    Spec {
        executable: env::current_exe().unwrap(),
        args: vec![
            "--exact".into(),
            "--test-threads=1".into(),
            "process::linux::tests::owned_helper".into(),
            "--".into(),
            "$(not-a-shell); *".into(),
        ],
        env: vec![format!("OWNED_MODE={mode}")],
    }
}
fn deadline() -> Context {
    Context::until(Instant::now() + Duration::from_secs(5))
}
#[test]
fn owned_helper() {
    let Ok(mode) = env::var("OWNED_MODE") else {
        return;
    };
    if mode == "pipe" {
        std::fs::write("/proc/self/fd/3", b"child").unwrap();
    }
    if mode == "sleep" {
        std::thread::sleep(Duration::from_secs(15));
        return;
    }
    assert_eq!(env::args().next_back().unwrap(), "$(not-a-shell); *");
    assert!(env::var_os("PATH").is_none());
    assert_eq!(env::current_dir().unwrap(), std::path::Path::new("/"));
    for i in 0..3 {
        assert_eq!(
            std::fs::read_link(format!("/proc/self/fd/{i}")).unwrap(),
            std::path::Path::new("/dev/null")
        );
    }
    assert_eq!(rustix::process::getpgrp(), rustix::process::getpid());
}
#[tokio::test]
async fn natural_exit_is_stable() {
    for p in [
        launch(&deadline(), fixture("normal")).unwrap(),
        launch_supervisor_bound(&deadline(), fixture("bound")).unwrap(),
    ] {
        let status = p.wait(&deadline()).await.unwrap();
        assert_eq!(
            status,
            Exit {
                reaped: true,
                code: 0
            }
        );
        for _ in 0..3 {
            assert_eq!(p.kill(&deadline()).await.unwrap(), status);
        }
    }
}
#[tokio::test]
async fn timeout_does_not_establish_exit_and_kill_is_shared() {
    let p = launch_supervisor_bound(&deadline(), fixture("sleep")).unwrap();
    let short = Context::until(Instant::now() + Duration::from_millis(10));
    assert!(matches!(p.wait(&short).await, Err(Error::Deadline)));
    assert!(matches!(p.contain(&deadline()), Err(Error::Unsupported)));
    let stop = deadline();
    stop.cancel();
    assert!(matches!(p.kill(&stop).await, Err(Error::Cancelled)));
    assert!(p.done.borrow().is_none());
    let mut tasks = tokio::task::JoinSet::new();
    for _ in 0..12 {
        let p = p.clone();
        tasks.spawn(async move { p.kill(&deadline()).await.unwrap() });
    }
    for status in tasks.join_all().await {
        assert_eq!(
            status,
            Exit {
                reaped: true,
                code: -1
            }
        );
    }
}
#[test]
fn reject_invalid_launch_before_side_effects() {
    for bad in ["abc", "=x", "A=x\0", "OWNED_MODE=again"] {
        let mut s = fixture("normal");
        s.env.push(bad.into());
        assert!(matches!(
            launch(&Context::default(), s),
            Err(Error::Invalid)
        ));
    }
    let mut s = fixture("normal");
    s.executable = "relative".into();
    assert!(matches!(
        launch(&Context::default(), s),
        Err(Error::Invalid)
    ));
    let ctx = Context::default();
    ctx.cancel();
    assert!(matches!(
        launch_supervisor_bound(&ctx, fixture("normal")),
        Err(Error::Cancelled)
    ));
}

#[tokio::test]
async fn cancellation_survives_return_from_wait() {
    use super::super::attempt::begin_supervisor_bound_launch;
    let ctx = deadline();
    let (input, _output) = std::io::pipe().unwrap();
    let a = begin_supervisor_bound_launch(&ctx, fixture("sleep"), &input).unwrap();
    drop(input);
    let p = a.wait(&deadline()).await.unwrap();
    ctx.cancel();
    let cleanup = a.wait_cleanup(&deadline()).await.unwrap();
    assert_eq!(
        cleanup,
        Exit {
            reaped: true,
            code: -1
        }
    );
    assert_eq!(p.wait(&deadline()).await.unwrap(), cleanup);
    assert!(!a.started_nothing());
    assert!(matches!(a.wait(&deadline()).await, Err(Error::Cancelled)));
}

#[tokio::test]
async fn launch_errors_and_rejected_endpoints_never_report_reaping() {
    use super::super::attempt::begin_supervisor_bound_launch;
    let ctx = deadline();
    let (input, _) = std::io::pipe().unwrap();
    let (socket, _) = std::os::unix::net::UnixStream::pair().unwrap();
    assert!(matches!(
        begin_supervisor_bound_launch(&ctx, fixture("sleep"), &socket),
        Err(Error::Unsupported)
    ));
    let mut s = fixture("normal");
    let root = tempfile::tempdir().unwrap();
    s.executable = root.path().join("absent");
    let a = begin_supervisor_bound_launch(&ctx, s, &input).unwrap();
    assert!(matches!(a.wait(&ctx).await, Err(Error::Io(_))));
    assert!(matches!(a.wait_cleanup(&ctx).await, Err(Error::Io(_))));
    assert!(a.started_nothing());
}

#[test]
fn lifetime_cancel_independent_of_parked_observer() {
    let runtime = || {
        tokio::runtime::Builder::new_current_thread()
            .enable_time()
            .build()
            .unwrap()
    };
    let ctx = deadline();
    let (input, _output) = std::io::pipe().unwrap();
    let a = super::super::attempt::begin_supervisor_bound_launch(&ctx, fixture("sleep"), &input)
        .unwrap();
    let parked = runtime();
    let p = parked.block_on(a.wait(&deadline())).unwrap();
    ctx.cancel();
    let other = runtime();
    let cleanup = other.block_on(a.wait_cleanup(&deadline())).unwrap();
    assert_eq!(
        cleanup,
        Exit {
            reaped: true,
            code: -1
        }
    );
    assert_eq!(other.block_on(p.wait(&deadline())).unwrap(), cleanup);
    assert!(matches!(
        other.block_on(a.wait(&deadline())),
        Err(Error::Cancelled)
    ));
}

#[tokio::test]
async fn private_slot_is_inherited_and_natural_exit_stays_observable() {
    use std::io::Read;
    let (mut reader, writer) = std::io::pipe().unwrap();
    let a =
        super::super::attempt::begin_supervisor_bound_launch(&deadline(), fixture("pipe"), &writer)
            .unwrap();
    drop(writer);
    let status = a.wait_cleanup(&deadline()).await.unwrap();
    assert_eq!(
        status,
        Exit {
            reaped: true,
            code: 0
        }
    );
    assert_eq!(
        a.wait(&deadline())
            .await
            .unwrap()
            .wait(&deadline())
            .await
            .unwrap(),
        status
    );
    let mut bytes = Vec::new();
    reader.read_to_end(&mut bytes).unwrap();
    assert_eq!(bytes, b"child");
}
