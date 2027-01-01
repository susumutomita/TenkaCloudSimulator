use super::*;

type PartialHandles<P> = (
    Option<Arc<<P as Provider>::Process>>,
    Option<Arc<<P as Provider>::Control>>,
);

// Keep every failure visible to callers rendering just the outer error.
#[derive(Debug)]
struct Joined(anyhow::Error, anyhow::Error);
impl std::fmt::Display for Joined {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}\n{}", self.0, self.1)
    }
}
impl std::error::Error for Joined {}

fn combine(result: Result<()>, other: Result<()>) -> Result<()> {
    match (result, other) {
        (Err(e), Err(next)) => Err(Joined(e, next).into()),
        (Err(e), _) | (_, Err(e)) => Err(e),
        _ => Ok(()),
    }
}

impl<P: Provider> Actor<P> {
    pub(super) fn handles(&self) -> PartialHandles<P> {
        let r = self.resources.lock().unwrap();
        (r.process.clone(), r.control.clone())
    }
    pub(super) async fn stop(&self, ctx: &Context) -> Result<()> {
        let (p, c) = self.handles();
        let process = p.context(LEASE)?;
        let mut result = process.close();
        if let Some(control) = c {
            result = combine(result, control.close().await);
        }
        combine(result, process.wait_cleanup(ctx).await)
    }
    async fn register(&self, ctx: &Context, i: &Intent) -> Result<Arc<P::Prepared>> {
        let (prepared, error) = self.provider.prepare(ctx, i).await;
        let Some(p) = prepared else {
            return Err(error.unwrap_or_else(|| anyhow::anyhow!(LEASE)));
        };
        let write = || {
            if let Some(e) = error {
                return Err(e);
            }
            ensure!(self.provider.matches_nic(&p), LEASE);
            self.provider
                .persist_prepared(ctx, &self.owner, i, p.record())
        };
        if let Err(e) = write() {
            return Err(match p.discard() {
                Ok(()) => e,
                Err(other) => Joined(e, other).into(),
            });
        }
        self.resources.lock().unwrap().prepared = Some(p.clone());
        Ok(p)
    }
    pub(super) async fn acquire(&self, ctx: &Context, i: &Intent) -> Result<()> {
        let p = self.register(ctx, i).await?;
        self.lifetime.check()?;
        let (process, error) = self.provider.launch(&self.lifetime, &p);
        self.resources.lock().unwrap().process = process.clone();
        if let Some(e) = error {
            if let Some(process) = process {
                let _ = process.close();
            }
            return Err(e);
        }
        let process = process.context(LEASE)?;
        let control = match self.ready(ctx, &p, &process).await {
            Ok(control) => control,
            Err(e) => {
                let _ = process.close();
                return Err(e);
            }
        };
        let status = control.query_status(ctx).await;
        if !matches!(&status,Ok(s) if !s.running && matches!(s.state.as_str(),"paused"|"prelaunch"))
            || self.lifetime.is_cancelled()
        {
            let _ = process.close();
            let _ = control.close().await;
            return Err(match status {
                Err(e) => Joined(e, qmp::Error::NotPaused.into()).into(),
                Ok(_) => qmp::Error::NotPaused.into(),
            });
        }
        Ok(())
    }
    async fn ready(
        &self,
        ctx: &Context,
        p: &P::Prepared,
        process: &P::Process,
    ) -> Result<Arc<P::Control>> {
        self.lifetime.check()?;
        process.wait_ready(ctx).await?;
        self.lifetime.check()?;
        let (control, error) = self.provider.control(ctx, p).await;
        self.resources.lock().unwrap().control = control.clone();
        if let Some(e) = error {
            if let Some(control) = control {
                let _ = control.close().await;
            }
            return Err(e);
        }
        control.context(LEASE)
    }
}
