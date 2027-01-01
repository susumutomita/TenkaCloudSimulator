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
    /// Everything that a caller does with a running machine starts here.
    type Receipt: Source;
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
}

/// Historical lookup is never an operation permit. The AWS side must check
/// policy before it uses the receipt.
pub struct Target<M: Machine> {
    pub(super) entry: Arc<Entry<M>>,
    pub(super) lifetime: Context,
}
impl<M: Machine> Target<M> {
    pub fn plan(&self) -> &Plan {
        &self.entry.plan
    }
    /// The receipt of the machine, while it runs.
    pub fn receipt(&self, ctx: &Context) -> Result<Arc<M::Receipt>> {
        ensure!(
            !ctx.is_cancelled() && !self.lifetime.is_cancelled(),
            PENDING
        );
        self.entry.available()
    }
}
