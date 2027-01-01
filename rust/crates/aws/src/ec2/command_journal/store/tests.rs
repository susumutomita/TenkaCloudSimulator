use super::super::tests::fixture;
use super::*;
use std::sync::atomic::{AtomicBool, AtomicU8, Ordering::SeqCst};
use tenka_sim_core::Task;
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        100
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, SeqCst));
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}
struct Local {
    db: Database,
    calls: AtomicU8,
    observations: AtomicU8,
    fail: AtomicBool,
}
impl DurableBackend for Local {
    type Error = anyhow::Error;
    async fn dispatch(&self, _: &Context, i: &Intent) -> Result<()> {
        let db = self.db.try_lock().unwrap();
        assert!(db.is_autocommit());
        let count: i64 = db.query_row(
            "SELECT count(*) FROM aws_ssm_command_tokens WHERE command_id=?",
            [&i.command],
            |r| r.get(0),
        )?;
        assert_eq!(count, 2);
        self.calls.fetch_add(1, SeqCst);
        ensure!(!self.fail.load(SeqCst), "lost acknowledgement");
        Ok(())
    }
    async fn observe(&self, _: &Context, i: &Intent) -> Result<Observed> {
        if self.observations.fetch_add(1, SeqCst) == 0 {
            tokio::task::yield_now().await;
        }
        Ok(Observed {
            intent: i.clone(),
            state: DurableState::Success,
            started_at: i.requested_at,
            finished_at: i.requested_at,
            stdout: "hello".into(),
            ..Default::default()
        })
    }
}
fn setup() -> (Store<Local>, Authority, Request, Vec<Lease>) {
    let (db, _, c) = fixture();
    let first = c.targets[0].lease.clone();
    let mut second = first.clone();
    second.owner.instance = "j".into();
    second.intent.lease = "second".into();
    let leases = vec![second, first];
    {
        let conn = db.lock().unwrap();
        conn.execute_batch(include_str!(
            "../../../../../../generated/schema/source-aws_ec2_guest_leases.sql"
        ))
        .unwrap();
        for l in &leases {
            conn.execute(
                "INSERT INTO aws_ec2_guest_leases VALUES(?,?,?,?,?)",
                params![
                    l.owner.account,
                    l.owner.region,
                    l.owner.instance,
                    lease::canonical(l).unwrap(),
                    l.intent.lease
                ],
            )
            .unwrap();
        }
    }
    let mut request = c.request;
    request.instance_ids = vec!["j".into(), "i".into()];
    let backend = Arc::new(Local {
        db: db.clone(),
        calls: 0.into(),
        observations: 0.into(),
        fail: false.into(),
    });
    (
        Store::new(db, backend).unwrap(),
        c.authority,
        request,
        leases,
    )
}
#[tokio::test]
async fn all_obligations_commit_before_dispatch_and_terminal_is_not_reobserved() -> Result<()> {
    let (s, a, r, l) = setup();
    let ctx = Context::default();
    let clock = Clock(1.into());
    let c = s.send(&ctx, &clock, a.clone(), r, l).await?;
    assert_eq!(c.request.instance_ids, ["i", "j"]);
    assert_eq!(s.backend.calls.load(SeqCst), 2);
    assert!(!c.successful());
    let id = &c.command_id;
    let mut other = a.clone();
    other.principal = "other".into();
    assert!(s.get(&ctx, &other, id).is_err());
    for instance in ["i", "i", "j"] {
        s.reconcile(&ctx, &clock, &a, id, instance).await?;
    }
    assert_eq!(s.backend.observations.load(SeqCst), 2);
    assert!(s.get(&ctx, &a, id)?.successful());
    assert_eq!(
        s.invocation(&ctx, &a, id, "i")?.state,
        DurableState::Success
    );
    s.db.lock()
        .unwrap()
        .execute("DELETE FROM aws_ssm_command_tokens", [])?;
    assert!(s.get(&ctx, &a, id).is_err());
    Ok(())
}
#[tokio::test]
async fn stale_lease_or_ignored_token_write_has_no_effect() -> Result<()> {
    let (s, a, r, l) = setup();
    let ctx = Context::default();
    let clock = Clock(1.into());
    let mut stale = l.clone();
    stale[1].intent.fence = "d".repeat(64);
    assert!(
        s.send(&ctx, &clock, a.clone(), r.clone(), stale)
            .await
            .is_err()
    );
    s.db.lock().unwrap().execute_batch("CREATE TRIGGER fault BEFORE INSERT ON aws_ssm_command_tokens WHEN (SELECT count(*) FROM aws_ssm_command_tokens)>0 BEGIN SELECT RAISE(IGNORE); END")?;
    assert!(s.send(&ctx, &clock, a, r, l).await.is_err());
    assert_eq!(s.backend.calls.load(SeqCst), 0);
    for table in ["aws_ssm_commands", "aws_ssm_command_tokens"] {
        assert_eq!(
            s.db.lock()
                .unwrap()
                .query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r
                    .get::<_, i64>(0))?,
            0
        );
    }
    Ok(())
}
#[tokio::test]
async fn lost_acknowledgement_recovers_by_observation_only() -> Result<()> {
    let (s, a, r, l) = setup();
    let ctx = Context::default();
    let clock = Clock(1.into());
    s.backend.fail.store(true, SeqCst);
    let err = s.send(&ctx, &clock, a.clone(), r, l).await.err().unwrap();
    assert!(err.uncertain);
    let id = &err.command.unwrap().command_id;
    assert_eq!(
        s.invocation(&ctx, &a, id, "i")?.state,
        DurableState::Unknown
    );
    s.reconcile(&ctx, &clock, &a, id, "i").await?;
    assert_eq!(s.backend.calls.load(SeqCst), 1);
    assert_eq!(s.backend.observations.load(SeqCst), 1);
    Ok(())
}
mod replay;

#[tokio::test]
async fn stale_observer_cannot_erase_a_newer_target_result() -> Result<()> {
    let (s, a, r, leases) = setup();
    let ctx = Context::default();
    let clock = Clock(1.into());
    let cmd = s.send(&ctx, &clock, a.clone(), r, leases).await?;
    let id = &cmd.command_id;
    // First observer yields after its read. The second commits a different
    // target on the same command before the first returns from the backend.
    let (stale, new) = tokio::join!(biased;
        s.reconcile(&ctx,&clock,&a,id,"i"),
        s.reconcile(&ctx,&clock,&a,id,"j"));
    assert!(stale.is_err());
    new?;
    assert_eq!(
        s.invocation(&ctx, &a, id, "i")?.state,
        DurableState::Unknown
    );
    assert_eq!(
        s.invocation(&ctx, &a, id, "j")?.state,
        DurableState::Success
    );
    assert!(s.reconcile(&ctx, &clock, &a, id, "i").await?.successful());
    assert_eq!(s.backend.calls.load(SeqCst), 2);
    Ok(())
}
