use super::*;
use std::{
    sync::atomic::{AtomicUsize, Ordering::SeqCst},
    time::Duration,
};
use tenka_sim_guest::{
    lease::{Disposition, Intent, Observation, Pending, State as Observed},
    net::{routes::TcpRoute, sessions::ProbeNic},
    probe::{
        operation::{Registry, Worker},
        owned::{Config, Resource},
        scope::{Binding, Service},
        wire::Time,
    },
};

mod mock;
use mock::*;

#[tokio::test]
async fn intent_before_transfer_and_no_restart_adoption() {
    let (c, r, ctx, held) = fixture().await;
    let link = Arc::new(Link::default());
    let h = c
        .attach(&ctx, &ctx, &held, r.clone(), window(), |_, _, _| {
            let s = c.get(&ctx, &held.owner).unwrap();
            assert_eq!(
                (s.state.as_str(), s.revision, s.recovery_required),
                ("preparing", 1, true)
            );
            Ok(link.clone())
        })
        .ok()
        .unwrap();
    assert_eq!(h.ownership(), (true, true, false));
    assert!(h.scope().is_some());
    assert_eq!(r.captures.load(SeqCst), 1);
    assert!(!c.get(&ctx, &held.owner).unwrap().recovery_required);
    let restart = TestCoordinator::new(c.store.clone(), "b".repeat(64)).unwrap();
    assert!(restart.get(&ctx, &held.owner).unwrap().recovery_required);
    assert!(restart.seal(&ctx, &h).is_err());
    assert!(restart.observe_cleanup(&ctx, &h).await.is_err());
    assert!(
        restart
            .advance(&ctx, &held)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    assert!(
        c.store
            .advance(&ctx, &held)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    assert!(c.observe_cleanup(&ctx, &h).await.is_err());
    let pending = c.advance(&ctx, &held).await.unwrap();
    assert_eq!(pending.state, State::ContainPending);
    assert!(h.scope().is_some());
    assert!(
        h.dial(&ctx, 80, None)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    c.observe_cleanup(&ctx, &h).await.unwrap();
    c.observe_cleanup(&ctx, &h).await.unwrap();
    let status = restart.get(&ctx, &held.owner).unwrap();
    assert_eq!(
        (
            status.state.as_str(),
            status.revision,
            status.recovery_required
        ),
        ("locally_drained", 4, false)
    );
    assert_eq!(r.closes.load(SeqCst), 1);
    assert_eq!(c.store.get(&ctx, &held.owner).unwrap(), pending);
}

#[tokio::test]
async fn refused_before_journal_and_unconsumed_after_prepare_failure() {
    let (c, r, ctx, held) = fixture().await;
    let mut wrong = held.clone();
    wrong.intent.fence = "d".repeat(64);
    let err = c
        .attach(
            &ctx,
            &ctx,
            &wrong,
            r.clone(),
            window(),
            |_, _, _| unreachable!(),
        )
        .err()
        .unwrap();
    assert!(err.receipt.is_none());
    assert!(c.get(&ctx, &held.owner).is_err());
    c.store.db.lock().unwrap().execute_batch("CREATE TRIGGER no_insert BEFORE INSERT ON aws_ec2_guest_attachments BEGIN SELECT RAISE(IGNORE); END").unwrap();
    let err = c
        .attach(
            &ctx,
            &ctx,
            &held,
            r.clone(),
            window(),
            |_, _, _| unreachable!(),
        )
        .err()
        .unwrap();
    assert!(err.error.is_attachment_pending());
    let h = err.receipt.unwrap();
    assert_eq!(h.ownership(), (false, false, false));
    assert!(
        c.observe_cleanup(&ctx, &h)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    assert_eq!(r.closes.load(SeqCst), 0);
}

#[tokio::test(start_paused = true)]
async fn blocked_close_preserves_obligation_and_database_access() {
    let (c, r, ctx, held) = fixture().await;
    let h = c
        .attach(&ctx, &ctx, &held, r.clone(), window(), |_, _, _| {
            Ok(Arc::new(Link::default()))
        })
        .ok()
        .unwrap();
    r.block.store(true, SeqCst);
    c.seal(&ctx, &h).unwrap();
    r.entered.cancelled().await;
    assert!(c.store.db.try_lock().is_ok());
    let short = Context::until(Instant::now() + Duration::from_millis(20));
    assert!(
        c.observe_cleanup(&short, &h)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    let status = c.get(&ctx, &held.owner).unwrap();
    assert_eq!(
        (status.state.as_str(), status.recovery_required),
        ("seal_pending", true)
    );
    r.release.cancel();
    c.observe_cleanup(&ctx, &h).await.unwrap();
    assert_eq!(c.get(&ctx, &held.owner).unwrap().state, "locally_drained");
}

#[tokio::test]
async fn cancel_after_transfer_never_publishes_scope() {
    let (c, r, ctx, held) = fixture().await;
    let admission = Context::default();
    let err = c
        .attach(&admission, &ctx, &held, r.clone(), window(), |_, _, _| {
            admission.cancel();
            Ok(Arc::new(Link::default()))
        })
        .err()
        .unwrap();
    let h = err.receipt.unwrap();
    assert!(h.scope().is_none());
    assert_eq!(h.ownership(), (true, true, false));
    assert!(err.seal_error.is_some());
    c.seal(&ctx, &h).unwrap();
    c.observe_cleanup(&ctx, &h).await.unwrap();
}

#[tokio::test]
async fn advance_during_construction_cannot_publish_a_sealed_scope() {
    let (c, r, ctx, held) = fixture().await;
    use std::task::{Context as PollContext, Poll, Waker};
    let err = c
        .attach(&ctx, &ctx, &held, r.clone(), window(), |owner, _, _| {
            // No reservation or journal lock may surround the constructor.
            // The in-memory dispatch callback completes synchronously.
            let mut advance = std::pin::pin!(c.advance(&ctx, &held));
            let Poll::Ready(Ok(pending)) = advance
                .as_mut()
                .poll(&mut PollContext::from_waker(Waker::noop()))
            else {
                panic!("could not advance while reserved")
            };
            assert_eq!(pending.state, State::ContainPending);
            assert!(owner.lifetime().is_cancelled());
            Ok(Arc::new(Link::default()))
        })
        .err()
        .unwrap();
    let h = err.receipt.unwrap();
    assert_eq!(h.ownership(), (true, true, false));
    assert!(h.scope().is_none());
    c.observe_cleanup(&ctx, &h).await.unwrap();
    assert_eq!(r.closes.load(SeqCst), 1);
}

#[tokio::test]
async fn pending_launch_close_failure_prevents_dispatch() {
    let (c, _r, ctx, held) = fixture().await;
    let db = c.store.db.clone();
    c.retain_vm(
        &held.owner,
        Arc::new(move || {
            assert!(db.try_lock().is_ok());
            Err(Error::pending())
        }),
    )
    .unwrap();
    assert!(c.retain_vm(&held.owner, Arc::new(|| Ok(()))).is_err());
    let error = c.advance(&ctx, &held).await.unwrap_err();
    assert!(error.is_attachment_pending());
    assert_eq!(error.candidate(), Some(&held));
    assert_eq!(c.store.get(&ctx, &held.owner).unwrap(), held);
}

#[tokio::test]
async fn original_zero_time_cannot_reserve_an_unreadable_journal() {
    let (c, r, ctx, held) = fixture().await;
    let zero = OffsetDateTime::from_unix_timestamp(-62_135_596_800).unwrap();
    let invalid = Window {
        deadline: zero - Duration::from_secs(1),
        original_lifetime: zero,
    };
    let err = c
        .attach(
            &ctx,
            &ctx,
            &held,
            r.clone(),
            invalid,
            |_, _, _| unreachable!(),
        )
        .err()
        .unwrap();
    assert!(err.receipt.is_none());
    assert!(c.entries.lock().unwrap().is_empty());
    assert_eq!(r.captures.load(SeqCst), 0);
}

#[test]
fn no_handle_cleanup_error_preserves_uncertain_close_and_raw_cause() {
    use std::error::Error as _;
    let err = capture::cleanup_error(probe::Error::DrainUncertain, Some(Err(probe::Error::Io)));
    assert!(err.is_attachment_pending());
    assert_eq!(
        err.source().unwrap().to_string(),
        format!("{}\n{}", probe::Error::DrainUncertain, probe::Error::Io)
    );
    assert_eq!(
        err.source()
            .unwrap()
            .source()
            .unwrap()
            .downcast_ref::<probe::Error>(),
        Some(&probe::Error::Io)
    );
    let cancelled = capture::cleanup_error(probe::Error::Cancelled, Some(Err(probe::Error::Io)));
    assert_eq!(
        cancelled.source().unwrap().downcast_ref::<probe::Error>(),
        Some(&probe::Error::Cancelled)
    );
}

// Go 0044818b, memory transport with identical descriptor, lease and bounds.
// Hash all nine columns, preserving the original serialized record bytes.
#[tokio::test]
async fn go_attachment_journal_at_every_transition() {
    use sha2::{Digest, Sha256};
    let (c, r, ctx, held) = fixture().await;
    let snapshot = || {
        c.store.db.lock().unwrap().query_row(
 "SELECT account,region,instance,profile_name,profile_id,lease,record,state,revision FROM aws_ec2_guest_attachments",[],|row|{
 let mut values=(0..8).map(|i|row.get::<_,String>(i).map(serde_json::Value::String)).collect::<rusqlite::Result<Vec<_>>>()?;
 values.push(row.get::<_,i64>(8)?.into());
 Ok(serde_json::to_string(&values).unwrap())
 }).unwrap()
    };
    let mut rows = Vec::new();
    let receipt = c
        .attach(&ctx, &ctx, &held, r, window(), |_, _, _| {
            rows.push(snapshot());
            Ok(Arc::new(Link::default()))
        })
        .ok()
        .unwrap();
    rows.push(snapshot());
    c.seal(&ctx, &receipt).unwrap();
    rows.push(snapshot());
    c.observe_cleanup(&ctx, &receipt).await.unwrap();
    rows.push(snapshot());
    for (value, expected) in rows.iter().zip([
        "8a2f3aabafaa4d5b5dfbba6b5446bae841618c726eefc27c30b55aa404ec0c3e",
        "2bece4e27744d8b5af76eff9c9f9bffad246b150bc1f12c9b265400db73dc12f",
        "4191d0ea165ad7bb5206e4f90663950bffc363fb2d8bfc09e9a11df06e1d3f2c",
        "7501fda1f3420aae168c5a3f6282c2f532455426109e2978e8d7da697e84ad2a",
    ]) {
        assert_eq!(
            Sha256::digest(value)
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect::<String>(),
            expected,
            "{value}"
        );
    }
}
