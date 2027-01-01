use super::*;
use crate::cloudshell::{Launching, Machine, Machines, Pending, RUNNING, Role, testing};

struct Device {
    driver: Arc<Driver>,
    opens: AtomicUsize,
    ended: Context,
}
struct Factory(Arc<Device>);
impl Machines for Factory {
    fn launch<'a>(&'a self, _: &'a Context, _: &'a str, _: Role) -> Launching<'a> {
        Box::pin(async move {
            let machine: Arc<dyn Machine> = self.0.clone();
            (Some(machine), None)
        })
    }
}
impl Machine for Device {
    fn open<'a>(&'a self, _: &'a Context, _: u16, _: u16) -> Pending<'a, Arc<Driver>> {
        Box::pin(async move {
            self.opens.fetch_add(1, SeqCst);
            tokio::task::yield_now().await;
            Ok(self.driver.clone())
        })
    }
    fn ended(&self) -> &Context {
        &self.ended
    }
    fn stop<'a>(&'a self, ctx: &'a Context) -> Pending<'a, ()> {
        Box::pin(async move {
            self.driver.revoke();
            self.driver.wait_cleanup(ctx).await?;
            Ok(())
        })
    }
}

#[tokio::test(start_paused = true)]
async fn two_openers_share_the_retained_terminal_but_another_identity_cannot_attach() -> Result<()>
{
    let (driver, mut peer, ctx) = pair().await;
    let device = Arc::new(Device {
        driver,
        opens: 0.into(),
        ended: Context::default(),
    });
    let shell = CloudShell::new(ctx.clone(), Arc::new(Factory(device.clone())));
    let visit = testing("participant");
    assert!(matches!(
        shell.attach(&ctx, &visit, 24, 80).await,
        Err(Error::NotRunning)
    ));
    shell.open(&ctx, &visit)?;
    for _ in 0..8 {
        tokio::task::yield_now().await;
    }
    assert_eq!(shell.status(&ctx, &visit)?.status, RUNNING);
    assert!(matches!(
        shell.attach(&ctx, &testing("other"), 24, 80).await,
        Err(Error::NotRunning)
    ));
    let (first, second) = tokio::join!(
        shell.attach(&ctx, &visit, 24, 80),
        shell.attach(&ctx, &visit, 24, 80)
    );
    let (first, second) = (first?, second?);
    assert_eq!(device.opens.load(SeqCst), 1);
    assert!(peer.read().await.unwrap() == frame(Kind::Resize, &[0, 24, 0, 80]));
    peer.write(&frame(Kind::Output, b"visible")).await.unwrap();
    assert_eq!(first.next().await?.unwrap(), b"visible");
    assert_eq!(second.shown(), b"visible");
    visit.alive.cancel();
    assert!(matches!(first.input(b"example").await, Err(Error::Visit)));
    second.close();
    first.close();
    shell.shutdown(&Context::default()).await
}
