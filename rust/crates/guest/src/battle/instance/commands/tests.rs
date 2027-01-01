//! Synthetic agent frames on an in-memory duplex only.
use super::*;
use serde_json::{Value, json};
use std::{
    sync::atomic::{AtomicBool, Ordering::SeqCst},
    time::Duration,
};
mod mock;
use mock::*;
fn intent() -> Intent {
    Intent {
        token: "one".into(),
        command: "request".into(),
        script_json: r#"["fixture-a","fixture-b"]"#.into(),
        lease: "fixture".into(),
        requested_at: 1000,
        timeout_seconds: 10,
        ..Default::default()
    }
}

#[tokio::test(start_paused = true)]
async fn sequential_duplicate_and_restart() {
    let (b, p, mut peer) = setup().await;
    let ctx = Context::default();
    let mut i = intent();
    for token in ["one", "two"] {
        i.token = token.into();
        b.dispatch(&ctx, &i).await.unwrap();
        let start = peer.request("guest-exec").await;
        assert_eq!(start["arguments"]["path"], "/bin/bash");
        assert_eq!(
            start["arguments"]["arg"],
            json!(["-c", "fixture-a\nfixture-b"])
        );
        b.dispatch(&ctx, &i).await.unwrap();
        let mut wrong = i.clone();
        wrong.command.push('2');
        assert!(b.dispatch(&ctx, &wrong).await.is_err());
        peer.respond(start, json!({"pid":5})).await;
        let poll = peer.request("guest-exec-status").await;
        assert_eq!(b.observe(&ctx, &i).await.unwrap().state, State::InProgress);
        let restart = Backend::new(p.clone());
        restart.dispatch(&ctx, &i).await.unwrap();
        assert!(restart.observe(&ctx, &i).await.unwrap().cleanup_required);
        peer.respond(poll, json!({"exited":true,"exitcode":0,"out-data":"b2s="}))
            .await;
        b.jobs_done(&ctx).await.unwrap();
        let result = restart.observe(&ctx, &i).await.unwrap();
        assert_eq!(result.state, State::Success);
        assert_eq!(result.stdout, "ok");
        let mut altered = result.clone();
        altered.stdout = "changed".into();
        assert!(persist(&*p, &ctx, &altered).is_err());
        assert!(restart.observe(&ctx, &i).await.unwrap() == result);
    }
    b.shutdown(&ctx).await.unwrap();
    assert!(b.dispatch(&ctx, &i).await.is_err());
    assert!(!p.revoked.is_cancelled());
}

#[tokio::test(start_paused = true)]
async fn a_started_command_outlives_the_time_for_its_start() {
    let (b, p, mut peer) = setup().await;
    let ctx = Context::default();
    let i = intent();
    b.dispatch(&ctx, &i).await.unwrap();
    let start = peer.request("guest-exec").await;
    peer.respond(start, json!({"pid":5})).await;
    let begun = Instant::now();
    while begun.elapsed() < Duration::from_secs(30) {
        let poll = peer.request("guest-exec-status").await;
        peer.respond(poll, json!({"exited":false})).await;
    }
    let poll = peer.request("guest-exec-status").await;
    peer.respond(poll, json!({"exited":true,"exitcode":0}))
        .await;
    b.jobs_done(&ctx).await.unwrap();
    assert_eq!(b.observe(&ctx, &i).await.unwrap().state, State::Success);
    assert!(!p.revoked.is_cancelled());
    b.shutdown(&ctx).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn shutdown_waits_for_dispatch_and_never_retries_commit_gap() {
    let (b, p, _peer) = setup().await;
    let ctx = Context::default();
    let i = intent();
    p.reject.store(true, SeqCst);
    assert!(b.dispatch(&ctx, &i).await.is_err());
    assert!(p.rows.lock().unwrap().0.is_empty());
    p.reject.store(false, SeqCst);
    p.blocked.store(true, SeqCst);
    let worker = b.clone();
    let call = tokio::spawn(async move { worker.dispatch(&Context::default(), &intent()).await });
    p.entered.cancelled().await;
    b.dispatch(&ctx, &i).await.unwrap();
    assert!(!b.observe(&ctx, &i).await.unwrap().cleanup_required);
    assert!(
        b.shutdown(&Context::until(Instant::now() + Duration::from_secs(1)))
            .await
            .is_err()
    );
    p.gate.cancel();
    assert!(call.await.unwrap().is_err());
    assert!(b.observe(&ctx, &i).await.unwrap().cleanup_required);
    b.shutdown(&ctx).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn interrupted_submission_is_uncertain_and_seals_owner() {
    let (b, p, mut peer) = setup().await;
    let ctx = Context::default();
    let i = intent();
    b.dispatch(&ctx, &i).await.unwrap();
    peer.request("guest-exec").await;
    assert!(b.shutdown(&ctx).await.is_err());
    assert!(b.observe(&ctx, &i).await.unwrap().cleanup_required);
    assert!(p.revoked.is_cancelled());
    assert!(b.shutdown(&ctx).await.is_err());
}

#[test]
fn output_bounds() {
    let status = |out: Vec<u8>, exit, signal| qga::Status {
        stdout: out,
        stderr: vec![],
        exited: true,
        exit_code: exit,
        signal,
    };
    let done = |s| completed(&intent(), 1000, 1001, s);
    assert_eq!(done(status(vec![], None, Some(15))).unwrap().exit_code, 143);
    assert!(done(status(vec![], Some(-1), None)).is_none());
    assert!(done(status(vec![255], Some(0), None)).is_none());
    let outcome = done(status(
        format!("{}界", "a".repeat(4095)).into_bytes(),
        Some(0),
        None,
    ))
    .unwrap();
    assert!(outcome.output_truncated);
    assert_eq!(outcome.stdout.len(), 4095);
    assert_eq!(outcome.state, State::Failed);
}

#[test]
fn synchronous_seal_outside_runtime() {
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_time()
        .start_paused(true)
        .build()
        .unwrap();
    let (_b, p, _peer) = runtime.block_on(setup());
    p.owner.request_seal();
    runtime.block_on(async {
        wait(
            &Context::until(Instant::now() + Duration::from_secs(2)),
            std::iter::once(&p.owner.closed),
        )
        .await
        .unwrap();
    });
}

#[tokio::test(start_paused = true)]
async fn cancelled_during_poll_does_not_infer_exit() {
    let (b, p, mut peer) = setup().await;
    let ctx = Context::default();
    let i = intent();
    b.dispatch(&ctx, &i).await.unwrap();
    let req = peer.request("guest-exec").await;
    peer.respond(req, json!({"pid":42})).await;
    peer.request("guest-exec-status").await;
    p.owner.lifetime.cancel();
    assert!(b.jobs_done(&ctx).await.is_err());
    let observed = b.observe(&ctx, &i).await.unwrap();
    assert!(observed.cleanup_required && observed.state == State::Unknown);
    assert!(p.revoked.is_cancelled());
}
