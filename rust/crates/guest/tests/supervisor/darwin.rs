//! Re-enter this test executable as the private supervisor and as its fixed
//! finite helpers. No emulator, guest image, user data or network is involved.
#![allow(
    clippy::disallowed_methods,
    reason = "bounded macOS supervisor integration test under a private temporary root"
)]
use nix::{
    errno::Errno,
    sys::signal::kill,
    unistd::{Pid, getpid, getppid},
};
use std::{
    env, fs,
    path::{Path, PathBuf},
    time::Duration,
};
use tenka_sim_guest::{
    process::{
        Error, Exit, Process, Spec, launch, launch_supervisor_bound, run_supervisor_if_requested,
    },
    qga::Context,
};
use tokio::time::{Instant, sleep, timeout};

const LIMIT: Duration = Duration::from_secs(4);
const CHILD: &str = "darwin-test-child";
const OWNER: &str = "darwin-test-owner";
const EXIT: &str = "darwin-test-exit";
const LITERAL: &str = "literal argument with ; $ and *";

fn spec(mode: &str, path: &Path) -> Spec {
    Spec {
        executable: env::current_exe().unwrap(),
        args: vec![mode.into(), path.to_str().unwrap().into(), LITERAL.into()],
        env: vec!["SIM_TEST_CHILD=darwin".into()],
    }
}

fn helper(mode: &str, marker: &Path) {
    assert_eq!(env::current_dir().unwrap(), Path::new("/"));
    assert_eq!(env::var("SIM_TEST_CHILD").as_deref(), Ok("darwin"));
    assert_eq!(env::args().nth(3).as_deref(), Some(LITERAL));
    if mode == EXIT {
        std::process::exit(7)
    }
    if mode == OWNER {
        let _child = launch_supervisor_bound(&Context::default(), spec(CHILD, marker)).unwrap();
        std::thread::sleep(Duration::from_secs(18));
        return;
    }
    // Publish both identities only after validating the child's environment.
    // The temporary file keeps readers from observing a partial PID.
    let tmp = marker.with_extension("tmp");
    fs::write(&tmp, format!("{} {}", getpid(), getppid())).unwrap();
    fs::rename(tmp, marker).unwrap();
    std::thread::sleep(Duration::from_secs(15));
    fs::write(marker.with_extension("expired"), b"natural exit").unwrap();
}

async fn ready(marker: &Path) -> [Pid; 2] {
    timeout(LIMIT, async {
        loop {
            if let Ok(ids) = fs::read_to_string(marker) {
                let mut ids = ids
                    .split_whitespace()
                    .map(|s| Pid::from_raw(s.parse().unwrap()));
                let pair = [ids.next().unwrap(), ids.next().unwrap()];
                assert_ne!(pair[0], pair[1]);
                for id in pair {
                    assert!(id.as_raw() > 1);
                    assert_ne!(id, getpid());
                    // Signal zero is only an existence check. Actual termination always
                    // goes through the owned Process and its private control descriptor.
                    kill(id, None).unwrap();
                }
                return pair;
            }
            sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("supervised child did not become ready")
}

async fn stop(process: &Process) {
    let ctx = Context::until(Instant::now() + LIMIT);
    let (first, second, observed) =
        tokio::join!(process.kill(&ctx), process.kill(&ctx), process.wait(&ctx));
    for result in [
        first,
        second,
        observed,
        process.wait(&ctx).await,
        process.kill(&ctx).await,
    ] {
        assert_eq!(
            result.unwrap(),
            Exit {
                reaped: true,
                code: -1
            }
        );
    }
}

async fn exercise() {
    let root = tempfile::tempdir().unwrap();
    let marker = root.path().join("direct");
    let ctx = Context::default();
    let exited = launch(&ctx, spec(EXIT, &marker)).unwrap();
    let end = Context::until(Instant::now() + LIMIT);
    let expected = Exit {
        reaped: true,
        code: 7,
    };
    assert_eq!(exited.wait(&end).await.unwrap(), expected);
    assert_eq!(exited.kill(&end).await.unwrap(), expected);

    let mut absent = spec(EXIT, &marker);
    absent.executable = root.path().join("missing");
    assert!(matches!(launch(&ctx, absent), Err(Error::Io(_))));

    let child = launch_supervisor_bound(&ctx, spec(CHILD, &marker)).unwrap();
    let direct = ready(&marker).await;
    let short = Context::until(Instant::now() + Duration::from_millis(25));
    assert!(matches!(child.wait(&short).await, Err(Error::Deadline)));
    stop(&child).await;
    for id in direct {
        assert_eq!(kill(id, None), Err(Errno::ESRCH));
    }

    // A separate owner holds the only write side of the inner supervisor's
    // control socket. Kill that owner and require its child to disappear
    // before the helper could exit on its own.
    let marker = root.path().join("nested");
    let owner = launch_supervisor_bound(&ctx, spec(OWNER, &marker)).unwrap();
    let [nested, _supervisor] = ready(&marker).await;
    stop(&owner).await;
    timeout(LIMIT, async {
        loop {
            match kill(nested, None) {
                Err(Errno::ESRCH) => break,
                Ok(()) => sleep(Duration::from_millis(10)).await,
                Err(e) => panic!("unexpected child observation error: {e}"),
            }
        }
    })
    .await
    .expect("supervised child survived owner death");
    assert!(!marker.with_extension("expired").exists());
}

pub fn run() {
    run_supervisor_if_requested();
    let mut args = env::args_os().skip(1);
    if let (Some(mode), Some(marker)) = (args.next(), args.next())
        && let Some(mode @ (CHILD | OWNER | EXIT)) = mode.to_str()
    {
        helper(mode, &PathBuf::from(marker));
        return;
    }
    tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .build()
        .unwrap()
        .block_on(exercise());
}
