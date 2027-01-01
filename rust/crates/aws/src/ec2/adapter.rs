//! One-shot CloudFormation admission of an EC2 launch. An attempt retains the
//! exact plan validated at preparation, even after a failed or cancelled start.
#[cfg(test)]
mod tests;

use super::{lease::Owner, runtime::Runtime};
use anyhow::{Result, bail, ensure};
use serde_json::Value;
use std::sync::{Arc, Mutex};
use tenka_sim_guest::{
    battle::{
        capabilities::registry::Source,
        instance::{Plan, fleet::Machine},
    },
    qga::Context,
};
use tokio::sync::watch;

const LEASE: &str = "guest lease requires reconciliation or has invalid authority/state";
const PENDING: &str = "guest attachment is sealed or requires reconciliation";

pub struct Resource<'a> {
    pub kind: &'a str,
    pub logical_id: &'a str,
    pub physical_id: &'a str,
    pub properties: &'a Value,
}

pub struct StackAttempt<M: Machine> {
    runtime: Arc<Runtime<M>>,
    plan: Plan,
    state: Mutex<State>,
    done: watch::Sender<bool>,
}

#[derive(Default)]
struct State {
    startup: Option<Context>,
    sealed: bool,
}

// Wake waiters even if the caller drops its launch future. Runtime tracks
// the separate lifetime of any worker and its cleanup receipt.
struct Admission<'a> {
    startup: Context,
    done: &'a watch::Sender<bool>,
}
impl Drop for Admission<'_> {
    fn drop(&mut self) {
        self.startup.cancel();
        self.done.send_replace(true);
    }
}

pub fn prepare<M: Machine>(
    ctx: &Context,
    runtime: Arc<Runtime<M>>,
    region: &str,
    stack_id: &str,
    resource: Resource<'_>,
) -> Result<Arc<StackAttempt<M>>> {
    ensure!(
        !ctx.is_cancelled() && resource.kind == "AWS::EC2::Instance" && runtime.configured(),
        LEASE
    );
    let plan = runtime.images().prepare_resource(
        region,
        stack_id,
        resource.logical_id,
        resource.physical_id,
        resource.properties,
    )?;
    Ok(Arc::new(StackAttempt {
        runtime,
        plan,
        state: Mutex::default(),
        done: watch::channel(false).0,
    }))
}

impl<M: Machine> StackAttempt<M> {
    pub fn plan(&self) -> &Plan {
        &self.plan
    }
    pub fn runtime(&self) -> &Arc<Runtime<M>> {
        &self.runtime
    }

    pub async fn launch(
        &self,
        ctx: &Context,
        make: impl FnOnce(Owner, &Plan) -> Result<Arc<M>>,
        on_ready: impl AsyncFnOnce(Arc<M::Receipt>) -> Result<()>,
    ) -> Result<()> {
        let admission = {
            let mut state = self.state.lock().unwrap();
            ensure!(!state.sealed && state.startup.is_none(), LEASE);
            let startup = ctx.scoped();
            state.startup = Some(startup.clone());
            Admission {
                startup,
                done: &self.done,
            }
        };
        let result = self
            .runtime
            .launch(&admission.startup, self.plan.clone(), make, on_ready)
            .await;
        if !self.state.lock().unwrap().sealed {
            return result.map(|_| ()).map_err(|e| e.cause);
        }
        // A late receipt is still ours to fence, including partial failures.
        // Use the caller's context, not the cancelled admission context.
        let mut errors = Vec::new();
        let receipt = match result {
            Ok(r) => Some(r),
            Err(e) => {
                errors.push(e.cause.to_string());
                e.receipt
            }
        };
        if let Some(r) = receipt
            && !r.seal(ctx).await
        {
            errors.push("guest receipt seal failed".into());
        }
        errors.push(PENDING.into());
        bail!(errors.join("\n"))
    }

    pub async fn seal(&self, ctx: &Context) -> Result<()> {
        let startup = {
            let mut state = self.state.lock().unwrap();
            state.sealed = true;
            state.startup.clone()
        };
        let Some(startup) = startup else {
            return Ok(());
        };
        startup.cancel();
        let d = self.plan.data();
        self.runtime
            .seal(ctx, &d.region, &d.stack_id, &d.instance_id)
            .await
    }

    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        ensure!(!ctx.is_cancelled(), PENDING);
        {
            let state = self.state.lock().unwrap();
            ensure!(state.sealed, PENDING);
            if state.startup.is_none() {
                return Ok(());
            }
        }
        let mut rx = self.done.subscribe();
        tokio::select! {
            _=ctx.cancelled()=>return ctx.check().map_err(Into::into),
            observed=rx.wait_for(|done|*done)=>ensure!(observed.is_ok(),PENDING),
        }
        let d = self.plan.data();
        if !self.runtime.reserved(&d.instance_id) {
            return Ok(());
        }
        self.runtime
            .wait_cleanup(ctx, &d.region, &d.stack_id, &d.instance_id)
            .await
    }
}
