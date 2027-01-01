use super::*;
use std::{
    sync::{
        Mutex,
        atomic::{AtomicBool, Ordering::SeqCst},
    },
    time::Duration,
};
use tenka_sim_guest::battle::capabilities::registry::Source;
use tenka_sim_guest::{
    battle::{capabilities::registry::Launch, instance::fleet::LaunchResult},
    lease::{Backend, Disposition, Intent, Observation, Pending},
    probe::attachment::Opened,
};
use tokio::time::Instant;

#[derive(Default)]
pub(in crate::ec2) struct Receipt(AtomicBool);
impl Source for Receipt {
    fn launch(&self) -> Result<Launch> {
        anyhow::bail!("test has no physical receipt")
    }
    fn ready(&self) -> bool {
        !self.0.load(SeqCst)
    }
    async fn seal(&self, _: &Context) -> bool {
        self.0.store(true, SeqCst);
        true
    }
    async fn wait_cleanup(&self, _: &Context) -> bool {
        !self.ready()
    }
}
#[derive(Default)]
pub(in crate::ec2) struct Device<const ID: u16> {
    pub(in crate::ec2) receipt: Arc<Receipt>,
    stopped: AtomicBool,
}
impl<const ID: u16> Backend for Device<ID> {
    type Error = std::io::Error;
    fn dispatch<'a>(
        &'a self,
        _: &'a Context,
        _: Intent,
    ) -> Pending<'a, (Disposition, Option<Self::Error>)> {
        unreachable!()
    }
    fn observe<'a>(
        &'a self,
        _: &'a Context,
        _: Intent,
    ) -> Pending<'a, std::io::Result<Observation>> {
        unreachable!()
    }
}
impl<const ID: u16> Machine for Device<ID> {
    type Receipt = Receipt;
    type Stream = u16;
    type Command = ();
    type Output = u16;
    type Session = ();
    type Terminal = u16;
    fn seal_nic(&self) {
        self.receipt.0.store(true, SeqCst);
        self.stopped.store(true, SeqCst)
    }
    async fn launch(&self, _: &Context, _: &Context, _: &Plan) -> LaunchResult<Receipt> {
        LaunchResult {
            receipt: Some(self.receipt.clone()),
            result: Ok(()),
        }
    }
    async fn wait_cleanup(&self, ctx: &Context, receipt: Option<&Receipt>) -> Result<()> {
        ensure!(self.stopped.load(SeqCst));
        if let Some(r) = receipt {
            ensure!(r.wait_cleanup(ctx).await)
        }
        Ok(())
    }
    async fn dial(&self, _: &Context, _: &Receipt, _: u16, _: Option<Opened<'_>>) -> Result<u16> {
        Ok(ID)
    }
    async fn run(&self, _: &Context, _: &Receipt, _: ()) -> Result<u16> {
        Ok(ID)
    }
    async fn terminal(&self, _: &Context, _: &Receipt, _: ()) -> Result<u16> {
        Ok(ID)
    }
}
pub(in crate::ec2) fn db() -> Database {
    let db = rusqlite::Connection::open_in_memory().unwrap();
    db.execute_batch("CREATE TABLE aws_iam_instance_profiles(name TEXT PRIMARY KEY COLLATE NOCASE,profile_id TEXT,created TEXT,deleted INTEGER);
 CREATE TABLE aws_iam_instance_profile_roles(profile_name TEXT,profile_id TEXT,role_name TEXT,role_id TEXT);
 INSERT INTO aws_iam_instance_profiles VALUES('profile','AIPA0123456789ABCDEF','2026-01-01T00:00:00Z',0)").unwrap();
    Arc::new(Mutex::new(db))
}
pub(in crate::ec2) fn state(db: &Database) -> String {
    db.lock()
        .unwrap()
        .query_row("SELECT state FROM aws_ec2_instance_runtime", [], |r| {
            r.get(0)
        })
        .unwrap()
}
fn prepare<M: Machine>(r: &Runtime<M>) -> Plan {
    r.images().prepare_resource("us-east-1","stack","Server","",&serde_json::json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"subnet","SecurityGroupIds":["sg-1"],"UserData":"YQ=="})).unwrap()
}
async fn exercise<const ID: u16>() -> Result<()> {
    let db = db();
    let ctx = Context::until(Instant::now() + Duration::from_secs(30));
    let r = Runtime::<Device<ID>>::new(db.clone(), Images::new(vec!["ami-1".into()]), ctx.clone())?;
    let plan = prepare(&r);
    let instance = plan.data().instance_id.clone();
    let receipt = r
        .launch(
            &ctx,
            plan,
            |owner, _| {
                assert_eq!(owner.profile_id, "AIPA0123456789ABCDEF");
                assert_eq!(state(&db), "launch_pending");
                Ok(Arc::default())
            },
            async |receipt| {
                assert!(receipt.ready());
                assert_eq!(state(&db), "launch_pending");
                Ok(())
            },
        )
        .await?;
    assert_eq!(state(&db), "ready");
    let target = r.target("us-east-1", &instance)?;
    assert_eq!(target.dial(&ctx, 80, None).await?, ID);
    assert_eq!(target.run(&ctx, ()).await?, ID);
    assert_eq!(target.terminal(&ctx, ()).await?, ID);
    assert!(
        r.launch(
            &ctx,
            prepare(&r),
            |_, _| unreachable!(),
            async |_| unreachable!()
        )
        .await
        .is_err()
    );
    assert!(receipt.ready());
    r.seal(&ctx, "us-east-1", "stack", &instance).await?;
    assert_eq!(state(&db), "seal_pending");
    assert!(!receipt.ready());
    assert!(target.run(&ctx, ()).await.is_err());
    r.wait_cleanup(&ctx, "us-east-1", "stack", &instance)
        .await?;
    r.shutdown(&ctx).await?;
    Ok(())
}
#[tokio::test]
async fn same_runtime_accepts_distinct_machine_types() -> Result<()> {
    exercise::<1>().await?;
    exercise::<2>().await
}
#[tokio::test]
async fn failure_after_launch_seals_without_replacing_a_changed_plan() -> Result<()> {
    for fail_callback in [false, true] {
        let db = db();
        let ctx = Context::until(Instant::now() + Duration::from_secs(30));
        let r =
            Runtime::<Device<1>>::new(db.clone(), Images::new(vec!["ami-1".into()]), ctx.clone())?;
        let plan = prepare(&r);
        let machine = Arc::new(Device::default());
        let result = r
            .launch(
                &ctx,
                plan,
                |_, _| Ok(machine.clone()),
                async |_| {
                    if fail_callback {
                        anyhow::bail!("registration failed")
                    }
                    db.lock()
                        .unwrap()
                        .execute("UPDATE aws_ec2_instance_runtime SET plan='different'", [])?;
                    Ok(())
                },
            )
            .await;
        assert!(result.is_err());
        assert!(machine.stopped.load(SeqCst));
        assert!(!machine.receipt.ready());
        assert_eq!(state(&db), "seal_pending");
        r.shutdown(&ctx).await?;
    }
    Ok(())
}

#[tokio::test]
async fn publication_fault_or_lost_readiness_returns_the_registered_receipt_sealed() -> Result<()> {
    for trigger in [false, true] {
        let db = db();
        let ctx = Context::until(Instant::now() + Duration::from_secs(30));
        let r =
            Runtime::<Device<1>>::new(db.clone(), Images::new(vec!["ami-1".into()]), ctx.clone())?;
        if trigger {
            lock(&db)?.execute_batch("CREATE TRIGGER fault BEFORE UPDATE OF state ON aws_ec2_instance_runtime WHEN NEW.state='ready' BEGIN SELECT RAISE(ABORT,'injected EC2 ready publication failure'); END")?;
        }
        let mut registered = None;
        let failure = r
            .launch(
                &ctx,
                prepare(&r),
                |_, _| Ok(Arc::default()),
                async |receipt| {
                    if !trigger {
                        receipt.0.store(true, SeqCst)
                    }
                    registered = Some(receipt);
                    Ok(())
                },
            )
            .await
            .err()
            .unwrap();
        if trigger {
            assert!(
                failure
                    .to_string()
                    .contains("injected EC2 ready publication failure")
            )
        }
        let receipt = failure.receipt.unwrap();
        assert!(Arc::ptr_eq(&receipt, &registered.unwrap()));
        assert!(!receipt.ready());
        assert_eq!(state(&db), "seal_pending");
        r.shutdown(&ctx).await?;
    }
    Ok(())
}

#[tokio::test]
async fn disabled_and_shutdown_runtime_never_reserve() -> Result<()> {
    let db = db();
    let ctx = Context::until(Instant::now() + Duration::from_secs(30));
    assert!(Runtime::<Device<1>>::new(db.clone(), Images::new(vec![]), ctx.clone()).is_err());
    assert!(!lock(&db)?.table_exists(None, "aws_ec2_instance_runtime")?);
    let r = Runtime::<Device<1>>::new(db.clone(), Images::new(vec!["ami-1".into()]), ctx.clone())?;
    let plan = prepare(&r);
    r.shutdown(&ctx).await?;
    assert!(!r.configured());
    assert!(
        r.launch(&ctx, plan, |_, _| unreachable!(), async |_| unreachable!())
            .await
            .is_err()
    );
    assert_eq!(
        lock(&db)?.query_row("SELECT count(*) FROM aws_ec2_instance_runtime", [], |r| r
            .get::<_, i64>(
            0
        ))?,
        0
    );
    Ok(())
}

// Go TestCanonicalInstanceRuntimeMemoryLaunchAndSealPublication at 0044818b.
// Compare launch outcome and the complete runtime row, including raw plan.
#[tokio::test]
async fn go_publication_and_seal_during_registration() -> Result<()> {
    for (seal, expected) in [
        (
            false,
            r#"true|true|true|us-east-1|stack:incarnation-1|i-5cbcb5d5ec831345c|{"StackID":"stack:incarnation-1","Region":"us-east-1","LogicalID":"Instance","InstanceID":"i-5cbcb5d5ec831345c","SubnetID":"subnet-test","ProfileName":"RuntimeProfile","ImageID":"ami-pinned","InstanceType":"t3.small","SecurityGroupIDs":["sg-test"],"UserData":"IyEvYmluL2Jhc2gKdW5jaGFuZ2VkCg==","MetadataHops":1}|ready"#,
        ),
        (
            true,
            r#"false|true|false|us-east-1|stack:incarnation-1|i-5cbcb5d5ec831345c|{"StackID":"stack:incarnation-1","Region":"us-east-1","LogicalID":"Instance","InstanceID":"i-5cbcb5d5ec831345c","SubnetID":"subnet-test","ProfileName":"RuntimeProfile","ImageID":"ami-pinned","InstanceType":"t3.small","SecurityGroupIDs":["sg-test"],"UserData":"IyEvYmluL2Jhc2gKdW5jaGFuZ2VkCg==","MetadataHops":1}|seal_pending"#,
        ),
    ] {
        let db = db();
        lock(&db)?.execute(
            "UPDATE aws_iam_instance_profiles SET name='RuntimeProfile'",
            [],
        )?;
        let ctx = Context::until(Instant::now() + Duration::from_secs(30));
        let r = Runtime::<Device<1>>::new(
            db.clone(),
            Images::new(vec!["ami-pinned".into()]),
            ctx.clone(),
        )?;
        let plan=r.images().prepare_resource("us-east-1","stack:incarnation-1","Instance","",&serde_json::json!({
 "ImageId":"ami-pinned","InstanceType":"t3.small","MetadataOptions":{"HttpPutResponseHopLimit":1},
 "IamInstanceProfile":"RuntimeProfile","SubnetId":"subnet-test","SecurityGroupIds":["sg-test"],"UserData":"IyEvYmluL2Jhc2gKdW5jaGFuZ2VkCg=="
 }))?;
        let id = plan.data().instance_id.clone();
        let result = r
            .launch(
                &ctx,
                plan,
                |_, _| Ok(Arc::default()),
                async |receipt| {
                    assert!(receipt.ready());
                    if seal {
                        r.seal(&ctx, "us-east-1", "stack:incarnation-1", &id)
                            .await?;
                    }
                    Ok(())
                },
            )
            .await;
        let ok = result.is_ok();
        let receipt = match result {
            Ok(value) => Some(value),
            Err(failure) => failure.receipt,
        };
        let row = lock(&db)?.query_row(
            "SELECT region,stack_id,instance,plan,state FROM aws_ec2_instance_runtime",
            [],
            |row| {
                (0..5)
                    .map(|i| row.get::<_, String>(i))
                    .collect::<rusqlite::Result<Vec<_>>>()
            },
        )?;
        assert_eq!(
            format!(
                "{ok}|{}|{}|{}",
                receipt.is_some(),
                receipt.is_some_and(|v| v.ready()),
                row.join("|")
            ),
            expected
        );
        r.shutdown(&ctx).await?;
    }
    Ok(())
}
