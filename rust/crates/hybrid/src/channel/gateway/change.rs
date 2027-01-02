//! Brings the methods of a REST API from one state to another through the API of the
//! emulator, or back if a step fails.
use super::{Plan, State, Write, arn, path};
use crate::{
    channel::{
        Channel,
        asks::{FOREIGN, MISSING, StackAction, UNREAD, Unproven},
        request::CustomRequest,
    },
    clock::Ctx,
    emulator::Emulator,
    failure::unanswered,
    form::Form,
    provision::{Method as Gateway, PATH_TYPE, new_fault},
};
use anyhow::{Error, Result, bail};
use http::Method;
use std::collections::BTreeSet;

const REST_API: &str = "AWS::ApiGateway::RestApi";
const READS: &str = "GetMethod";

/// One method in the emulator.
pub struct Target<'a> {
    pub emulator: &'a Emulator,
    pub region: &'a str,
    pub method: Gateway,
    pub plan: Plan,
}

impl Target<'_> {
    /// None if there is no such method.
    pub fn read(&self, ctx: &Ctx) -> Result<Option<State>> {
        let (data, status) = self
            .call(ctx, Method::GET, "", None)
            .map_err(|error| error.context(unanswered(READS, "ResourceId", 0)))?;
        match status {
            404 => Ok(None),
            200 => match State::read(&data, &self.method.http_method) {
                Some(state) => Ok(Some(state)),
                None => bail!(new_fault(
                    READS,
                    "HttpMethod",
                    "the method or its responses do not match the supported configuration"
                )),
            },
            _ => bail!(unanswered(READS, "ResourceId", status)),
        }
    }

    fn call(
        &self,
        ctx: &Ctx,
        verb: Method,
        suffix: &str,
        body: Option<Vec<u8>>,
    ) -> Result<(Vec<u8>, u16)> {
        let path = path(&self.method) + suffix;
        let none = Form::default();
        self.emulator
            .rest(ctx, self.region, "apigateway", verb, &path, none, body)
    }

    fn write(&self, ctx: &Ctx, write: &Write) -> Result<()> {
        let body = write.input.as_ref().map(|input| input.to_string().into());
        let (_, status) = self
            .call(ctx, write.verb.clone(), &write.suffix, body)
            .map_err(|error| error.context(unanswered(write.operation, "HttpMethod", 0)))?;
        if status / 100 != 2 {
            bail!(unanswered(write.operation, "HttpMethod", status));
        }
        Ok(())
    }

    pub fn change(self, live: Option<State>, wanted: Option<State>) -> Change<Self> {
        let writes = (self.plan)(live.as_ref(), wanted.as_ref());
        let undo = match wanted {
            Some(_) => (self.plan)(wanted.as_ref(), live.as_ref()),
            None => Vec::new(),
        };
        Change {
            target: self,
            live,
            wanted,
            writes,
            undo,
        }
    }
}

/// Brings a method from the state that it has to the wanted one, or back.
pub struct Change<T> {
    target: T,
    live: Option<State>,
    wanted: Option<State>,
    writes: Vec<Write>,
    undo: Vec<Write>,
}

impl Change<Target<'_>> {
    /// What the stack needs for every step and its opposite.
    fn actions(&self) -> impl Iterator<Item = StackAction> {
        let arn = arn(self.target.region, &self.target.method);
        let steps = self.writes.iter().chain(&self.undo);
        steps.map(move |write| StackAction::new(write.action(), format!("{arn}{}", write.suffix)))
    }

    /// Returns how many steps were done, and the error that ended them.
    fn run(&self, ctx: &Ctx, steps: &[Write], want: Option<&State>) -> Result<(), (usize, Error)> {
        for (done, write) in steps.iter().enumerate() {
            self.target
                .write(ctx, write)
                .map_err(|error| (done, error))?;
        }
        let unconfirmed = || new_fault(READS, "HttpMethod", "the change was not confirmed").into();
        match self.target.read(ctx) {
            Ok(got) if got.as_ref() == want => Ok(()),
            Ok(_) => Err((steps.len(), unconfirmed())),
            Err(error) => Err((steps.len(), error)),
        }
    }

    /// A successful write must be visible in GetMethod. After a failure only the steps
    /// of the authorized plan go back, while the work may still last. If the provider is
    /// unavailable, the answer tells that nobody could verify the cleanup.
    fn apply(&self, ctx: &Ctx) -> Result<()> {
        if self.writes.is_empty() {
            return Ok(());
        }
        let Err((written, error)) = self.run(ctx, &self.writes, self.wanted.as_ref()) else {
            return Ok(());
        };
        if self.restore(ctx, written).is_err() {
            bail!(new_fault(
                READS,
                "HttpMethod",
                "the change failed and the previous method could not be confirmed"
            ));
        }
        Err(error)
    }

    fn restore(&self, ctx: &Ctx, written: usize) -> Result<()> {
        let live = self.target.read(ctx)?;
        if live == self.live {
            return Ok(());
        }
        // A first write that failed may have taken effect, but nobody can tell that from
        // a competing writer. So never adopt or delete an unconfirmed creation, and never
        // create a deleted method again.
        if written == 0 || self.wanted.is_none() || live.is_none() {
            bail!(MISSING);
        }
        let back = (self.target.plan)(live.as_ref(), self.live.as_ref());
        let allowed = |step: &Write| {
            let mut undo = self.undo.iter();
            undo.any(|known| known.verb == step.verb && known.suffix == step.suffix)
        };
        if !back.iter().all(allowed) {
            bail!(FOREIGN);
        }
        self.run(ctx, &back, self.live.as_ref())
            .map_err(|(_, error)| error)
    }
}

pub fn apply(ctx: &Ctx, changes: &[Change<Target<'_>>]) -> Result<()> {
    changes.iter().try_for_each(|change| change.apply(ctx))
}

impl Channel {
    /// Checks that a stack has the API of a method, and its path unless the caller
    /// leaves that out.
    pub(super) fn owns_gateway(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        api: &str,
        path: &str,
    ) -> Result<(), Unproven> {
        self.poll(ctx, |ctx| {
            let ids = self.emulator.stack_ids(ctx, region, stack, |row| {
                let known = row.kind == REST_API || row.kind == PATH_TYPE;
                known.then(|| format!("{}/{}", row.kind, row.physical))
            });
            let ids = ids.map_err(|_| UNREAD)?;
            let ids = ids.into_values().collect::<BTreeSet<_>>();
            let has = |kind: &str, id: &str| ids.contains(&format!("{kind}/{id}"));
            let owned = has(REST_API, api) && (path.is_empty() || has(PATH_TYPE, path));
            owned.then_some(()).ok_or(FOREIGN)
        })
    }

    /// Whether the stack may do every step of the changes and its opposite.
    pub(super) fn authorize_changes(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        changes: &[Change<Target<'_>>],
    ) -> Result<()> {
        let actions = changes.iter().flat_map(Change::actions).collect::<Vec<_>>();
        self.allow_all(ctx, region, request, "HttpMethod", &actions)
    }
}
