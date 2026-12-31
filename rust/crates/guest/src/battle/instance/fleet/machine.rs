use super::*;

/// A failed launch may still own a receipt and cleanup obligations.
#[must_use]
pub struct LaunchResult<R> {
    pub receipt: Option<Arc<R>>,
    pub result: Result<()>,
}

/// The trusted adapter binds one exclusive machine to its plan, issuer,
/// network lease, metadata service and lifetime. No protocol or hypervisor
/// types are visible through this API. All effects must recheck live authority
/// and the supplied context. Stop is idempotent even before launch returns.
pub trait Machine: lease::Backend + 'static {
    type Receipt: Source;
    type Stream: Send;
    type Command: Send;
    type Output: Send;
    type Session: Send;
    type Terminal: Send;
    fn launch(
        &self,
        ctx: &Context,
        lifetime: &Context,
        plan: &Plan,
    ) -> impl Future<Output = LaunchResult<Self::Receipt>> + Send;
    /// Synchronously stop NIC admission and close the retained network lease.
    /// Existing and pending receipts must immediately cease reporting ready.
    fn seal_nic(&self);
    /// Confirm cleanup even after partial startup. For a stack, join the
    /// receipt or reconcile a retained process. For a shell, join its end
    /// before the backend. Unknown ownership must remain an error.
    fn wait_cleanup(
        &self,
        ctx: &Context,
        receipt: Option<&Self::Receipt>,
    ) -> impl Future<Output = Result<()>> + Send;
    fn dial(
        &self,
        ctx: &Context,
        receipt: &Self::Receipt,
        port: u16,
        opened: Option<Opened<'_>>,
    ) -> impl Future<Output = Result<Self::Stream>> + Send;
    fn run(
        &self,
        ctx: &Context,
        receipt: &Self::Receipt,
        command: Self::Command,
    ) -> impl Future<Output = Result<Self::Output>> + Send;
    fn terminal(
        &self,
        ctx: &Context,
        receipt: &Self::Receipt,
        request: Self::Session,
    ) -> impl Future<Output = Result<Self::Terminal>> + Send;
}

/// Historical lookup is never an operation permit. The AWS side must check
/// policy before dial and supply the same source for client-port admission.
pub struct Target<M: Machine> {
    pub(super) entry: Arc<Entry<M>>,
    pub(super) lifetime: Context,
}
impl<M: Machine> Target<M> {
    fn current(&self, ctx: &Context) -> Result<(Arc<M>, Arc<M::Receipt>)> {
        ensure!(
            !ctx.is_cancelled() && !self.lifetime.is_cancelled(),
            PENDING
        );
        self.entry.available()
    }
    pub fn plan(&self) -> &Plan {
        &self.entry.plan
    }
    pub async fn dial(
        &self,
        ctx: &Context,
        port: u16,
        opened: Option<Opened<'_>>,
    ) -> Result<M::Stream> {
        let (machine, receipt) = self.current(ctx)?;
        machine.dial(ctx, &receipt, port, opened).await
    }
    pub async fn run(&self, ctx: &Context, command: M::Command) -> Result<M::Output> {
        let (machine, receipt) = self.current(ctx)?;
        machine.run(ctx, &receipt, command).await
    }
    pub async fn terminal(&self, ctx: &Context, request: M::Session) -> Result<M::Terminal> {
        let (machine, receipt) = self.current(ctx)?;
        machine.terminal(ctx, &receipt, request).await
    }
}
