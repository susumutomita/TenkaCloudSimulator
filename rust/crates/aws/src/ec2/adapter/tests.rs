use super::*;
use crate::ec2::runtime::tests::{Device, db, state};
use std::time::Duration;
use tenka_sim_guest::battle::instance::Images;
use tokio::time::Instant;

type Attempt = StackAttempt<Device<9>>;
fn input() -> Value {
    serde_json::json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"subnet","SecurityGroupIds":["sg-1"],"UserData":"YQ=="})
}
fn resource(properties: &Value) -> Resource<'_> {
    Resource {
        kind: "AWS::EC2::Instance",
        logical_id: "Server",
        physical_id: "",
        properties,
    }
}
fn fixture(ctx: &Context) -> Result<Arc<Attempt>> {
    let lifetime = Context::until(Instant::now() + Duration::from_secs(30));
    let runtime = Arc::new(Runtime::new(
        db(),
        Images::new(vec!["ami-1".into()]),
        lifetime,
    )?);
    prepare(ctx, runtime, "us-east-1", "stack", resource(&input()))
}
async fn replay(a: &Attempt, ctx: &Context) {
    let err = a
        .launch(ctx, |_, _| unreachable!(), async |_| unreachable!())
        .await
        .unwrap_err();
    assert_eq!(err.to_string(), LEASE);
}

#[tokio::test]
async fn checked_resource_sealed_before_admission() -> Result<()> {
    let ctx = Context::default();
    let a = fixture(&ctx)?;
    let props = input();
    for invalid in [
        Resource {
            kind: "AWS::EC2::Volume",
            ..resource(&props)
        },
        Resource {
            physical_id: "i-other",
            ..resource(&props)
        },
    ] {
        assert!(prepare(&ctx, a.runtime().clone(), "us-east-1", "stack", invalid).is_err());
    }
    let stopped = Context::default();
    stopped.cancel();
    assert!(fixture(&stopped).is_err());
    assert!(a.wait_cleanup(&ctx).await.is_err());
    a.seal(&ctx).await?;
    replay(&a, &ctx).await;
    a.wait_cleanup(&ctx).await?;
    assert!(!a.runtime().reserved(&a.plan().data().instance_id));
    assert_eq!(
        a.wait_cleanup(&stopped).await.unwrap_err().to_string(),
        PENDING
    );
    a.runtime().shutdown(&ctx).await?;
    assert!(
        prepare(
            &ctx,
            a.runtime().clone(),
            "us-east-1",
            "stack",
            resource(&props)
        )
        .is_err()
    );
    Ok(())
}

#[tokio::test]
async fn launch_persists_the_prepared_plan_once() -> Result<()> {
    let ctx = Context::default();
    let db = db();
    let lifetime = Context::until(Instant::now() + Duration::from_secs(30));
    let r = Arc::new(Runtime::<Device<9>>::new(
        db.clone(),
        Images::new(vec!["ami-1".into()]),
        lifetime.clone(),
    )?);
    let mut props = input();
    let a = prepare(&ctx, r.clone(), "us-east-1", "stack", resource(&props))?;
    props["SubnetId"] = "different".into();
    let device = Arc::new(Device::default());
    a.launch(
        &ctx,
        |owner, plan| {
            assert_eq!(plan.data().subnet_id, "subnet");
            assert_eq!(owner.instance, a.plan().data().instance_id);
            Ok(device.clone())
        },
        async |_| Ok(()),
    )
    .await?;
    let persisted: String =
        db.lock()
            .unwrap()
            .query_row("SELECT plan FROM aws_ec2_instance_runtime", [], |row| {
                row.get(0)
            })?;
    assert_eq!(persisted, a.plan().canonical());
    assert!(Arc::ptr_eq(a.runtime(), &r));
    assert!(device.receipt.ready());
    assert!(!ctx.is_cancelled() && !lifetime.is_cancelled());
    replay(&a, &ctx).await;
    assert!(a.wait_cleanup(&ctx).await.is_err());
    assert_eq!(state(&db), "ready");
    a.seal(&ctx).await?;
    assert!(!device.receipt.ready());
    replay(&a, &ctx).await;
    a.wait_cleanup(&ctx).await?;
    assert_eq!(state(&db), "seal_pending");
    Ok(())
}

#[tokio::test]
async fn cancelled_before_reservation_has_no_cleanup_owner() -> Result<()> {
    let ctx = Context::default();
    let a = fixture(&ctx)?;
    let stopped = ctx.scoped();
    stopped.cancel();
    assert!(
        a.launch(&stopped, |_, _| unreachable!(), async |_| unreachable!())
            .await
            .is_err()
    );
    assert!(!a.runtime().reserved(&a.plan().data().instance_id));
    assert!(a.seal(&ctx).await.is_err());
    a.wait_cleanup(&ctx).await?;
    replay(&a, &ctx).await;
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn sealing_during_publication_waits_and_preserves_the_error() -> Result<()> {
    let ctx = Context::default();
    let a = fixture(&ctx)?;
    let device = Arc::new(Device::default());
    let entered = Context::default();
    let release = Context::default();
    let (result, ()) = tokio::join!(
        a.launch(
            &ctx,
            |_, _| Ok(device.clone()),
            async |_| {
                entered.cancel();
                release.cancelled().await;
                anyhow::bail!("publication failed")
            }
        ),
        async {
            entered.cancelled().await;
            a.seal(&ctx).await.unwrap();
            assert!(!device.receipt.ready());
            let short = ctx.child(Instant::now() + Duration::from_millis(1));
            let err = a.wait_cleanup(&short).await.unwrap_err();
            assert!(matches!(
                err.downcast_ref(),
                Some(tenka_sim_guest::qga::Error::Deadline)
            ));
            release.cancel();
        }
    );
    assert_eq!(
        result.unwrap_err().to_string(),
        format!("publication failed\n{PENDING}")
    );
    assert!(!ctx.is_cancelled());
    a.wait_cleanup(&ctx).await?;
    Ok(())
}

#[tokio::test]
async fn dropped_publication_cannot_strand_the_done_waiter() -> Result<()> {
    let ctx = Context::until(Instant::now() + Duration::from_secs(5));
    let a = fixture(&ctx)?;
    let entered = Context::default();
    tokio::select! {
        _=a.launch(&ctx,|_,_|Ok(Arc::default()),async |_|{
            entered.cancel();
            std::future::pending().await
        })=>unreachable!(),
        _=entered.cancelled()=>{}
    }
    a.seal(&ctx).await?;
    a.wait_cleanup(&ctx).await?;
    replay(&a, &ctx).await;
    Ok(())
}
