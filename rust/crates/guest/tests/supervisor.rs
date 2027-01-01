//! A separate harness keeps the subreaper setting and the test's own
//! child processes isolated. PR_GET_PDEATHSIG must run on the exec thread.
#![allow(
    clippy::disallowed_methods,
    reason = "finite native child and subreaper integration test"
)]
#[cfg(target_os = "linux")]
fn main() {
    use rustix::process::{self, Signal, WaitOptions};
    use std::{env, fs, path::PathBuf, time::Duration};
    use tenka_sim_guest::{
        process::{Spec, launch_supervisor_bound},
        qga::Context,
    };
    let spec = |mode: &str, path: &std::path::Path| Spec {
        executable: env::current_exe().unwrap(),
        args: vec![mode.into(), path.to_str().unwrap().into()],
        env: vec![],
    };
    let pause = || std::thread::sleep(Duration::from_millis(10));
    let mut args = env::args_os().skip(1);
    if let (Some(mode), Some(marker)) = (args.next(), args.next()) {
        let marker = PathBuf::from(marker);
        if mode == "child" {
            assert_eq!(
                process::parent_process_death_signal().unwrap(),
                Some(Signal::KILL)
            );
            fs::write(marker, b"ready").unwrap();
            std::thread::sleep(Duration::from_secs(10));
            return;
        }
        if mode == "owner" {
            let _child =
                launch_supervisor_bound(&Context::default(), spec("child", &marker)).unwrap();
            std::thread::sleep(Duration::from_secs(12));
            return;
        }
    }
    process::set_child_subreaper(Some(process::Pid::INIT)).unwrap();
    let root = tempfile::tempdir().unwrap();
    let marker = root.path().join("child-ready");
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .unwrap();
    let owner = launch_supervisor_bound(&Context::default(), spec("owner", &marker)).unwrap();
    for _ in 0..300 {
        if fs::read(&marker).as_deref().ok() == Some(b"ready") {
            break;
        }
        pause();
    }
    let killed = runtime.block_on(async {
        owner
            .kill(&Context::until(
                tokio::time::Instant::now() + Duration::from_secs(2),
            ))
            .await
            .unwrap()
    });
    assert!(killed.reaped);
    assert_eq!(killed.code, -1);
    assert_eq!(fs::read(marker).unwrap(), b"ready");
    for _ in 0..300 {
        if let Some((_, status)) = process::wait(WaitOptions::NOHANG).unwrap() {
            assert_eq!(status.terminating_signal(), Some(libc::SIGKILL));
            return;
        }
        pause();
    }
    panic!("supervised child not reaped after owner died");
}
#[cfg(not(any(target_os = "linux", target_os = "macos")))]
fn main() {}

#[cfg(target_os = "macos")]
#[path = "supervisor/darwin.rs"]
mod darwin;
#[cfg(target_os = "macos")]
fn main() {
    darwin::run()
}
