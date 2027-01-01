//! AWS CloudShell: a shell in the console with an AWS CLI that is signed in as
//! the person who opened it. AWS publishes no API of it, so what its page
//! calls is of this simulator only.
use super::{Calls, Machines, Shared, plain, terminal};
use crate::cloudshell::{self, Opening};
use anyhow::{Context as _, anyhow};
use http::{Request, Response, StatusCode};
use std::{
    sync::{Arc, Weak},
    time::Duration,
};
use tenka_sim_aws::{
    cloudshell::{Error, Identity, Policy, Result, Visit},
    sdk::Session,
};
use tenka_sim_guest::qga::Context;
use tenka_sim_rules::policy::{Decision, PolicyContext};
use tokio::time::Instant;

type Reply = Response<Vec<u8>>;
const WAIT: Duration = Duration::from_secs(30);

/// A page of the console, with the role session of its sign-in.
#[derive(Clone)]
pub(crate) struct Visitor {
    pub(crate) session: Session,
    pub(crate) region: String,
    /// Ends with the sign-in.
    pub(crate) alive: Arc<Context>,
}

struct Person {
    session: Session,
    db: Shared,
    calls: Arc<Calls>,
}
impl Identity for Person {
    fn arn(&self) -> &str {
        self.session.arn()
    }
    fn user_id(&self) -> &str {
        self.session.user_id()
    }
    fn role(&self) -> &str {
        self.session.name()
    }
    fn snapshot(&self, _: &Context) -> Result<Policy> {
        let db = self.db.lock().map_err(|_| anyhow!("state unavailable"))?;
        let snapshot = self.session.snapshot(&db).ok_or(Error::Visit)?;
        Ok(Box::new(move |action, resource, user| {
            let values = PolicyContext::from([("aws:userid".into(), user.to_owned())]);
            snapshot.decision_known(action, resource, &values, &[]) == Decision::Allowed
        }))
    }
    fn issue(&self, _: &Context, signed_in: &Context, machine: &Context) -> Result<String> {
        let until = [signed_in.clone(), machine.clone()];
        let simulator = self.calls.0.get().and_then(Weak::upgrade);
        let simulator = simulator.context("the simulator ends")?;
        let alive = Arc::new(move || !until.iter().any(Context::is_cancelled));
        Ok(simulator.lend(&self.session, alive)?)
    }
}

impl Machines {
    /// Answers a request for CloudShell. Nothing if the image has no shell.
    pub(crate) fn cloudshell(
        &self,
        visitor: Option<Visitor>,
        request: &mut Request<Vec<u8>>,
    ) -> Option<Reply> {
        let shell = self.cloudshell.as_ref()?;
        let ctx = Context::until(Instant::now() + WAIT);
        let (visit, alive) = match visitor {
            Some(Visitor {
                session,
                region,
                alive,
            }) => {
                let person = Arc::new(Person {
                    session,
                    db: self.db.clone(),
                    calls: self.calls.clone(),
                });
                let visit = Visit::bind(&ctx, person, &region, alive.clone());
                (visit.ok(), alive.scoped())
            }
            None => (None, ctx.clone()),
        };
        self.wait(async {
            cloudshell::handle(&ctx, shell, visit.as_ref(), request, |request, opening| {
                self.shell_page(request, opening, alive)
            })
        })
    }

    fn shell_page(
        &self,
        request: &mut Request<Vec<u8>>,
        opening: Opening,
        alive: Context,
    ) -> Reply {
        let Ok((reply, upgrade)) = tenka_sim_wire::websocket::accept(request, "") else {
            return plain(
                StatusCode::INTERNAL_SERVER_ERROR,
                "Terminal upgrade unavailable",
            );
        };
        self.handle.spawn(async move {
            let Ok(socket) = upgrade.within(terminal::UPGRADE).await else {
                return;
            };
            tokio::select! {
                _ = alive.cancelled() => {}
                _ = terminal::page::visit(socket, &alive, opening) => {}
            }
            alive.cancel();
        });
        reply
    }
}
