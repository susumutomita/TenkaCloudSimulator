//! In-memory agent and a paused runtime only. No guest is launched.
use super::*;
use serde_json::{Value, json};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader, DuplexStream, duplex};
use tokio::time::advance;

const LIMIT: Duration = Duration::from_secs(1);

struct Peer(BufReader<DuplexStream>);
impl Peer {
    async fn read(&mut self, method: &str) -> Value {
        let mut line = String::new();
        self.0.read_line(&mut line).await.unwrap();
        let req: Value = serde_json::from_str(&line).unwrap();
        assert_eq!(req["execute"], method);
        req
    }
    async fn result(&mut self, request: Value, result: Value) {
        let wire = json!({"id":request["id"],"return":result});
        self.0
            .get_mut()
            .write_all(format!("{wire}\n").as_bytes())
            .await
            .unwrap();
    }
    async fn accept(&mut self) {
        let req = self.read("guest-exec").await;
        assert_eq!(req["arguments"]["path"], "fixture");
        self.result(req, json!({"pid":9})).await;
    }
    async fn status(&mut self, result: Value) {
        let req = self.read("guest-exec-status").await;
        assert_eq!(req["arguments"]["pid"], 9);
        self.result(req, result).await;
    }
}

fn command() -> qga::Command {
    qga::Command {
        path: "fixture".into(),
        ..Default::default()
    }
}

async fn setup() -> (Driver, Peer) {
    let (stream, other) = duplex(1 << 20);
    let mut peer = Peer(BufReader::new(other));
    let ctx = qga::Context::default();
    let (client, ()) = tokio::join!(
        qga::Client::new(&ctx, stream, Default::default(), |b| {
            *b = 1i64.to_be_bytes();
            Ok(())
        }),
        async {
            assert_eq!(peer.0.read_u8().await.unwrap(), 255);
            let req = peer.read("guest-sync-delimited").await;
            let id = req["arguments"]["id"].clone();
            peer.0.get_mut().write_all(&[255]).await.unwrap();
            peer.result(req, id).await;
        }
    );
    (Driver::new(client.unwrap()), peer)
}

async fn accepted(driver: &Driver, peer: &mut Peer) -> Handle {
    let ctx = qga::Context::default();
    let cmd = command();
    let (start, ()) = tokio::join!(driver.start(&ctx, &cmd, LIMIT), peer.accept());
    let (handle, out) = start.unwrap();
    assert_eq!(out.snapshot.state, State::Accepted);
    assert!(out.error.is_none());
    ctx.cancel();
    handle
}

#[tokio::test(start_paused = true)]
async fn admission_poll_limits_exit_and_pid_reuse() {
    let (d, mut peer) = setup().await;
    let ctx = qga::Context::default();
    for timeout in [Duration::ZERO, MAX_EXECUTION_TIMEOUT + LIMIT] {
        assert!(matches!(
            d.start(&ctx, &command(), timeout).await,
            Err(Error::InvalidTimeout)
        ));
    }
    let (_, rejected) = d
        .start(&ctx, &qga::Command::default(), LIMIT)
        .await
        .unwrap();
    assert_eq!(rejected.snapshot.state, State::Rejected);
    assert!(!rejected.snapshot.cleanup_required);
    let h = accepted(&d, &mut peer).await;
    assert!(matches!(
        d.start(&ctx, &command(), LIMIT).await,
        Err(Error::Busy)
    ));
    let (other, _) = setup().await;
    assert_eq!(
        other.inspect(&h).unwrap_err().to_string(),
        Error::InvalidHandle.to_string()
    );
    let cancelled = qga::Context::default();
    cancelled.cancel();
    let early = d.poll(&cancelled, &h).await.unwrap();
    assert_eq!(early.snapshot.polls, 0);
    assert!(matches!(
        early.error,
        Some(Error::Client(qga::Error::Cancelled))
    ));
    let (out, ()) = tokio::join!(d.poll(&ctx, &h), peer.status(json!({"exited":false})));
    assert_eq!(out.unwrap().snapshot.polls, 1);
    assert!(matches!(
        d.poll(&ctx, &h).await.unwrap().error,
        Some(Error::PollTooSoon)
    ));
    advance(MIN_POLL_INTERVAL).await;
    let (out, ()) = tokio::join!(
        d.poll(&ctx, &h),
        peer.status(json!({"exited":true,"exitcode":-5,"out-data":"b2s="}))
    );
    let mut status = out.unwrap().snapshot.result;
    assert_eq!(status.exit_code, Some(-5));
    status.stdout.clear();
    assert_eq!(d.inspect(&h).unwrap().result.stdout, b"ok");
    let second = accepted(&d, &mut peer).await;
    assert_eq!(
        d.request_cancellation(&h).await.unwrap().snapshot.state,
        State::Exited
    );
    let (out, ()) = tokio::join!(
        d.poll(&ctx, &second),
        peer.status(json!({"exited":true,"exitcode":0,"out-truncated":true}))
    );
    let out = out.unwrap();
    assert!(matches!(
        out.error,
        Some(Error::Client(qga::Error::OutputTruncated))
    ));
    assert_eq!(out.snapshot.state, State::OutputUnavailable);
    assert_eq!(out.snapshot.result, qga::Status::default());
    assert!(d.poll(&ctx, &second).await.unwrap().error.is_none());
    let last = accepted(&d, &mut peer).await;
    last.job.lock().unwrap().snapshot.polls = MAX_POLLS;
    let limit = d.poll(&ctx, &last).await.unwrap();
    assert_eq!(limit.snapshot.reason, Reason::PollBudgetExhausted);
    assert!(
        matches!(limit.error,Some(Error::CleanupRequired(Some(e))) if matches!(*e,Error::PollLimit))
    );
}

#[tokio::test(start_paused = true)]
async fn timeout_or_cancellation_never_claim_exit() {
    for reason in [
        Reason::DeadlineExpired,
        Reason::CancellationRequested,
        Reason::ControlLost,
    ] {
        let (d, mut peer) = setup().await;
        let h = accepted(&d, &mut peer).await;
        let ctx = qga::Context::default();
        match reason {
            Reason::DeadlineExpired => {
                advance(LIMIT).await;
                tokio::task::yield_now().await;
            }
            Reason::CancellationRequested => {
                let out = d.request_cancellation(&h).await.unwrap();
                assert!(matches!(out.error, Some(Error::CleanupRequired(None))));
            }
            _ => {
                drop(peer);
                assert!(matches!(
                    d.poll(&ctx, &h).await.unwrap().error,
                    Some(Error::CleanupRequired(Some(_)))
                ));
            }
        }
        d.close().await.unwrap();
        let snapshot = d.inspect(&h).unwrap();
        assert_eq!(snapshot.state, State::Uncertain);
        assert_eq!(snapshot.reason, reason);
        assert!(snapshot.cleanup_required && !snapshot.result.exited);
        assert!(matches!(
            d.start(&ctx, &command(), LIMIT).await,
            Err(Error::Closed)
        ));
        assert!(matches!(
            d.poll(&ctx, &h).await.unwrap().error,
            Some(Error::CleanupRequired(None))
        ));
    }
}

#[tokio::test(start_paused = true)]
async fn concurrent_calls_do_not_wait_for_the_rpc_slot() {
    let (d, mut peer) = setup().await;
    let ctx = qga::Context::default();
    let cmd = command();
    let (result, ()) = tokio::join!(d.start(&ctx, &cmd, LIMIT), async {
        peer.read("guest-exec").await;
        d.close().await.unwrap();
    });
    let (_, out) = result.unwrap();
    assert_eq!(out.snapshot.reason, Reason::DriverClosed);
    assert!(out.snapshot.cleanup_required);
    let (d, mut peer) = setup().await;
    let h = accepted(&d, &mut peer).await;
    let (result, ()) = tokio::join!(d.poll(&ctx, &h), async {
        peer.read("guest-exec-status").await;
        let concurrent = d.poll(&ctx, &h).await.unwrap();
        assert!(matches!(concurrent.error, Some(Error::Busy)));
        assert_eq!(concurrent.snapshot.polls, 1);
        d.close().await.unwrap();
    });
    let out = result.unwrap();
    assert!(matches!(out.error, Some(Error::CleanupRequired(_))));
    assert_eq!(out.snapshot.reason, Reason::DriverClosed);
}

#[test]
fn definitive_rejection_and_late_acknowledgement_are_distinct() {
    let now = Instant::now();
    let mut job = Job::new(now + LIMIT);
    job.cancel(Reason::DriverClosed);
    job.cancel(Reason::DeadlineExpired);
    assert!(!job.snapshot.cleanup_required);
    let unsent = job.started(now, Err(qga::Error::Cancelled));
    assert_eq!(unsent.snapshot.state, State::Rejected);
    assert_eq!(unsent.snapshot.reason, Reason::DriverClosed);
    assert!(!unsent.snapshot.cleanup_required);
    let mut job = Job::new(now + LIMIT);
    let rejected = job.started(
        now,
        Err(qga::Error::Remote {
            class: "GenericError".into(),
            description: "rejected".into(),
        }),
    );
    assert_eq!(rejected.snapshot.state, State::Rejected);
    assert!(!job.quarantined());
    for late in [true, false] {
        let mut job = Job::new(now + LIMIT);
        let _ = job.started(
            if late { now + LIMIT } else { now },
            Ok(qga::Handle::default()),
        );
        if !late {
            assert!(matches!(job.begin_poll(now), Poll::Call(..)));
            let _ = job.polled(
                now + LIMIT,
                Ok(qga::Status {
                    exited: true,
                    exit_code: Some(0),
                    ..Default::default()
                }),
            );
        }
        assert_eq!(job.snapshot.state, State::Uncertain);
        assert_eq!(job.snapshot.reason, Reason::DeadlineExpired);
        assert!(job.snapshot.cleanup_required && !job.snapshot.result.exited);
    }
}

#[tokio::test(start_paused = true)]
async fn lost_start_and_dropped_rpc_never_allow_retry() {
    let ctx = qga::Context::default();
    let cmd = command();
    let (d, mut peer) = setup().await;
    let (attempt, ()) = tokio::join!(d.start(&ctx, &cmd, LIMIT), async move {
        peer.read("guest-exec").await;
        drop(peer);
    });
    let (_, out) = attempt.unwrap();
    assert!(
        matches!(out.error,Some(Error::CleanupRequired(Some(e))) if matches!(*e,Error::Client(qga::Error::StartUncertain(_))))
    );
    assert_eq!(out.snapshot.reason, Reason::ControlLost);
    assert!(matches!(
        d.start(&ctx, &cmd, LIMIT).await,
        Err(Error::Closed)
    ));

    let (d, mut peer) = setup().await;
    let h = accepted(&d, &mut peer).await;
    tokio::select! {
        _ = d.poll(&ctx,&h)=>panic!("unexpected reply"),
        _ = peer.read("guest-exec-status")=>{}
    }
    let snapshot = d.inspect(&h).unwrap();
    assert!(snapshot.cleanup_required && snapshot.state == State::Uncertain);
    assert!(matches!(
        d.start(&ctx, &cmd, LIMIT).await,
        Err(Error::Closed)
    ));
}

#[test]
fn the_polls_last_for_the_longest_command() {
    let (mut ran, mut polls) = (Duration::ZERO, 0);
    while ran < MAX_EXECUTION_TIMEOUT {
        ran += pause(ran);
        polls += 1;
    }
    assert!(polls < MAX_POLLS, "{polls} polls");
}
