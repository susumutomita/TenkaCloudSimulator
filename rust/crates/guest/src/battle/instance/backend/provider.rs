use super::*;

/// Partial acquisition can return both an error and a cleanup obligation.
pub type Receipt<T> = (Option<Arc<T>>, Option<anyhow::Error>);

/// Trusted deployment adapter. Bind exactly one owner, bundle, layout, private
/// directory, network, user data and immutable probe descriptor. Never derive
/// file names, endpoints or process options from a lease request.
pub trait Provider: Send + Sync + 'static {
    type Owner: Eq + Send + Sync;
    type Prepared: Preparation;
    type Process: Process;
    type Control: Control;
    /// Validate the owner and configuration and ensure the intents table exists.
    fn initialize(&self, owner: &Self::Owner) -> Result<()>;
    /// Insert a unique bounded reservation, or atomically compare and replace
    /// the exact previous intent. Commit exactly one row before returning.
    fn reserve(
        &self,
        ctx: &Context,
        owner: &Self::Owner,
        prior: Option<&Intent>,
        next: &Intent,
        limit: usize,
    ) -> Result<()>;
    fn prepare(
        &self,
        ctx: &Context,
        intent: &Intent,
    ) -> impl Future<Output = Receipt<Self::Prepared>> + Send;
    fn matches_nic(&self, prepared: &Self::Prepared) -> bool;
    /// Store once against the exact owner and intent, checking the affected
    /// count and rereading the canonical bytes. Do not adopt an existing row.
    fn persist_prepared(
        &self,
        ctx: &Context,
        owner: &Self::Owner,
        intent: &Intent,
        record: &Record,
    ) -> Result<()>;
    /// Begin only, retaining any partial attempt. The process is owned by the
    /// supplied lifetime, not the shorter readiness phase.
    fn launch(&self, lifetime: &Context, prepared: &Self::Prepared) -> Receipt<Self::Process>;
    fn control(
        &self,
        ctx: &Context,
        prepared: &Self::Prepared,
    ) -> impl Future<Output = Receipt<Self::Control>> + Send;
}

pub trait Preparation: Send + Sync {
    fn record(&self) -> &Record;
    fn discard(&self) -> Result<()>;
}
pub trait Process: Send + Sync {
    fn close(&self) -> Result<()>;
    fn wait_ready(&self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
    fn wait_cleanup(&self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
}
pub trait Control: Send + Sync {
    fn close(&self) -> impl Future<Output = Result<()>> + Send;
    fn query_status(&self, ctx: &Context) -> impl Future<Output = Result<qmp::Status>> + Send;
}

impl Preparation for crate::vm::prepare::Prepared {
    fn record(&self) -> &Record {
        self.record()
    }
    fn discard(&self) -> Result<()> {
        self.discard()
    }
}
impl Process for crate::process::NicLaunch {
    fn close(&self) -> Result<()> {
        Ok(self.close()?)
    }
    async fn wait_ready(&self, ctx: &Context) -> Result<()> {
        Ok(self.wait_ready(ctx).await?)
    }
    async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        Ok(self.wait_cleanup(ctx).await?)
    }
}
impl Control for qmp::Client {
    async fn close(&self) -> Result<()> {
        Ok(self.close().await?)
    }
    async fn query_status(&self, ctx: &Context) -> Result<qmp::Status> {
        let scope = ctx.deadline().map(qmp::Context::until).unwrap_or_default();
        let mut query = std::pin::pin!(self.query_status(&scope));
        tokio::select! {
            biased;
            _=ctx.cancelled()=>{scope.cancel();Ok(query.await?)}
            result=&mut query=>Ok(result?),
        }
    }
}
