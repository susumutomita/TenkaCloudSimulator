//! Deterministic, in-memory receipts only. No files, VM, or private sockets.
use super::*;
use crate::lease::Backend as _;
use std::{
    sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
    time::Duration,
};
mod mock;
use mock::*;

fn intent(action: Action) -> Intent {
    Intent {
        fence: "f".repeat(64),
        operation: match action {
            Action::Acquire => 1,
            Action::Contain => 2,
            Action::Release => 3,
        },
        action,
        lease: if action == Action::Acquire {
            String::new()
        } else {
            "issued".into()
        },
    }
}
fn lifetime() -> Context {
    Context::until(Instant::now() + Duration::from_secs(30))
}
fn backend(p: &Arc<Mock>) -> Backend<Mock> {
    Backend::new(&lifetime(), p.clone(), "owner").unwrap()
}

#[tokio::test]
async fn durable_replay_and_exact_handle() {
    let ctx = lifetime();
    let p = fixture("");
    let b = backend(&p);
    let i = intent(Action::Acquire);
    let mut invalid = i.clone();
    invalid.fence = "A".repeat(64);
    assert_eq!(b.dispatch(&ctx, invalid).await.0, Disposition::Rejected);
    assert_eq!(b.dispatch(&ctx, i.clone()).await.0, Disposition::Accepted);
    let (d, e) = b.dispatch(&ctx, i.clone()).await;
    assert_eq!(d, Disposition::Uncertain);
    assert!(e.is_none());
    let obs = b.observe(&ctx, i.clone()).await.unwrap();
    assert_eq!(obs.state, State::Acquired);
    let restarted = backend(&p);
    assert_eq!(
        restarted.observe(&ctx, i.clone()).await.unwrap().state,
        State::Unknown
    );
    assert!(restarted.dispatch(&ctx, i.clone()).await.1.is_some());
    assert_eq!(p.launches.load(SeqCst), 1);
    let prep = b.prepared().unwrap();
    let mut held = i;
    held.lease = obs.lease;
    assert!(b.take_acquired(&"other", &held, &prep).is_err());
    let alias = Arc::new(File {
        record: prep.record.clone(),
        discarded: Default::default(),
    });
    assert!(b.take_acquired(&"owner", &held, &alias).is_err());
    let (proc, ctl) = b.take_acquired(&"owner", &held, &prep).unwrap();
    assert!(Arc::ptr_eq(&proc, &p.device) && Arc::ptr_eq(&ctl, &p.device));
    assert!(b.take_acquired(&"owner", &held, &prep).is_err());
    assert_eq!(
        b.dispatch(&ctx, intent(Action::Release)).await.0,
        Disposition::Rejected
    );
    for (a, s) in [
        (Action::Contain, State::Contained),
        (Action::Release, State::Released),
    ] {
        assert_eq!(b.dispatch(&ctx, intent(a)).await.0, Disposition::Accepted);
        assert_eq!(b.observe(&ctx, intent(a)).await.unwrap().state, s);
    }
    assert_eq!(p.device.joins.load(SeqCst), 2);
    b.wait_cleanup(&ctx).await.unwrap();
    assert_eq!(p.device.joins.load(SeqCst), 3);
    assert_eq!(
        b.dispatch(&ctx, intent(Action::Acquire)).await.0,
        Disposition::Rejected
    );
}
#[tokio::test]
async fn discard_only_before_registration() {
    for fault in [
        "prepare", "nic", "persist", "launch", "ready", "control", "running", "state",
    ] {
        let p = fixture(fault);
        let b = backend(&p);
        let ctx = lifetime();
        let i = intent(Action::Acquire);
        let (d, e) = b.dispatch(&ctx, i.clone()).await;
        assert_eq!(d, Disposition::Uncertain);
        assert!(e.is_some());
        assert_eq!(
            b.observe(&ctx, i.clone()).await.unwrap().state,
            State::Unknown
        );
        let unused = matches!(fault, "prepare" | "nic" | "persist");
        assert_eq!(p.file.discarded.load(SeqCst), unused);
        assert_eq!(b.prepared().is_none(), unused);
        assert_eq!(b.process().is_none(), unused);
        assert_eq!(p.device.closed.load(SeqCst), !unused);
        assert_eq!(
            p.device.control_closed.load(SeqCst),
            matches!(fault, "control" | "running" | "state")
        );
        assert!(b.dispatch(&ctx, i).await.1.is_none());
        assert_eq!(p.launches.load(SeqCst), usize::from(!unused));
    }
}
#[tokio::test]
async fn close_failure_still_waits_for_cleanup() {
    let p = fixture("close");
    let b = backend(&p);
    let ctx = lifetime();
    assert_eq!(
        b.dispatch(&ctx, intent(Action::Acquire)).await.0,
        Disposition::Accepted
    );
    let i = intent(Action::Contain);
    assert_eq!(
        b.dispatch(&ctx, i.clone()).await.1.unwrap().to_string(),
        "failed to close\ncontrol close failed\njoin failed"
    );
    assert_eq!(b.observe(&ctx, i).await.unwrap().state, State::Unknown);
    assert!(p.device.control_closed.load(SeqCst));
    assert_eq!(p.device.joins.load(SeqCst), 1);
    assert_eq!(
        b.dispatch(&ctx, intent(Action::Release)).await.0,
        Disposition::Rejected
    );
}

#[tokio::test(start_paused = true)]
async fn cancelled_caller_retains_process_and_seal() {
    let p = fixture("block");
    let b = Arc::new(backend(&p));
    let ctx = lifetime();
    let i = intent(Action::Acquire);
    let actor = b.clone();
    let task =
        tokio::spawn(async move { actor.dispatch(&lifetime(), intent(Action::Acquire)).await });
    p.device.entered.cancelled().await;
    assert!(b.process().is_some() && b.prepared().is_some());
    assert!(b.wait_cleanup(&ctx).await.is_err());
    assert!(b.dispatch(&ctx, i.clone()).await.1.is_some());
    assert_eq!(
        b.observe(&ctx, i.clone()).await.unwrap().state,
        State::Unknown
    );
    task.abort();
    let _ = task.await;
    p.device.stopped.cancelled().await;
    b.seal_nic();
    assert!(b.lifetime().is_cancelled());
    assert_eq!(p.launches.load(SeqCst), 1);
    assert!(p.device.closed.load(SeqCst));
    assert!(
        b.take_acquired(&"owner", &i, &b.prepared().unwrap())
            .is_err()
    );
}

#[tokio::test]
async fn seal_between_acquisition_and_handoff_revokes_access() {
    let p = fixture("");
    let b = backend(&p);
    let ctx = lifetime();
    let mut i = intent(Action::Acquire);
    assert_eq!(b.dispatch(&ctx, i.clone()).await.0, Disposition::Accepted);
    let prep = b.prepared().unwrap();
    i.lease = prep.record().lease.clone();
    b.seal_nic();
    assert!(b.take_acquired(&"owner", &i, &prep).is_err());
    b.seal_nic();
    p.device.stopped.cancelled().await;
    assert!(!ctx.is_cancelled());
    assert_eq!(
        b.dispatch(&ctx, intent(Action::Contain)).await.0,
        Disposition::Accepted
    );
}

#[tokio::test]
async fn held_before_nic_requires_the_same_owner_and_successful_process_join() {
    for fault in ["close", "handoff", ""] {
        let mut p = fixture(fault);
        let record = &mut Arc::get_mut(&mut Arc::get_mut(&mut p).unwrap().file)
            .unwrap()
            .record;
        record.uuid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee".into();
        record.base_sha256 = "b".repeat(64);
        record.seed_sha256 = "c".repeat(64);
        record.lease = format!("vm-{}", record.intent.fence);
        let ctx = lifetime();
        let b = backend(&p);
        let i = intent(Action::Acquire);
        assert_eq!(b.dispatch(&ctx, i.clone()).await.0, Disposition::Accepted);
        assert_eq!(b.observe(&ctx, i).await.unwrap().state, State::Acquired);
        assert!(
            b.record_pre_nic_exit(&ctx, &"owner", |_, _| panic!())
                .await
                .is_err()
        );
        if fault == "handoff" {
            let mut held = p.file.record.intent.clone();
            held.lease = p.file.record.lease.clone();
            b.take_acquired(&"owner", &held, &p.file).unwrap();
            b.seal_nic();
            p.device.stopped.cancelled().await;
            assert!(
                b.record_pre_nic_exit(&ctx, &"owner", |_, _| panic!())
                    .await
                    .is_err()
            );
            assert_eq!(p.device.joins.load(SeqCst), 0);
            continue;
        }
        b.seal_nic();
        p.device.stopped.cancelled().await;
        assert!(
            b.record_pre_nic_exit(&ctx, &"other", |_, _| panic!())
                .await
                .is_err()
        );
        let cancelled = lifetime();
        cancelled.cancel();
        assert!(
            b.record_pre_nic_exit(&cancelled, &"owner", |_, _| panic!())
                .await
                .is_err()
        );
        if fault.is_empty() {
            let mut attempted = false;
            assert!(
                b.record_pre_nic_exit(&ctx, &"owner", |_, _| {
                    attempted = true;
                    anyhow::bail!("journal write failed")
                })
                .await
                .is_err()
            );
            assert!(attempted);
            assert!(b.process().is_some() && b.prepared().is_some());
        }
        let mut saved = None;
        let result = b
            .record_pre_nic_exit(&ctx, &"owner", |r, state| {
                assert_eq!(r, &p.file.record);
                assert_eq!(p.device.joins.load(SeqCst), 2);
                saved = Some(state.to_owned());
                Ok(())
            })
            .await;
        if fault == "close" {
            assert!(result.is_err());
            assert!(saved.is_none());
        } else {
            result.unwrap();
            assert_eq!(
                saved.as_deref(),
                Some("stopped:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
            );
        }
        assert_eq!(p.launches.load(SeqCst), 1);
        assert!(!p.file.discarded.load(SeqCst));
    }
}
