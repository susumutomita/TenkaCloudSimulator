//! Roles that send requests for a role whose policies have conditions that the
//! emulator cannot evaluate. Each one exists for one request and signs it. It has the
//! policies of the caller's role and the statements that apply, without their
//! conditions. So no other session of the caller's role can do more than before.
mod caller;
mod change;
mod form;
mod judge;
mod leftovers;
mod stack;

pub(super) use caller::Caller;
pub(super) use judge::applies;

use super::{
    read::{self, ask, iam},
    repeat,
};
use crate::{
    Input, Reply,
    clock::Ctx,
    emulator::Emulator,
    form::Form,
    grants::{Grant, Grants, Issued, Loan},
    ports::{Conditions, StandIn, StoodIn},
    provision::json::{Html, write_string},
    say,
    sign::{Signature, Signer},
    stacks::{at, text_at, xml},
    start::Start,
};
use anyhow::{Context, Result, ensure};
use stack::Stack;
use std::{
    cell::Cell,
    sync::{Arc, Mutex, PoisonError},
    thread::{Builder, JoinHandle},
    time::{Duration, Instant},
};

const PATH: &str = "/tenka/stand-in/";
/// The longest that IAM allows.
const SESSION: &str = "43200";
const PURPOSE: &str = "TenkaCloud Simulator uses this role until this stack is at rest: ";
const ONCE: &str = "TenkaCloud Simulator uses this role for one request";
/// Between two looks at a stack.
const PAUSE: Duration = Duration::from_secs(2);
/// Until a change shows in the state of its stack.
const GRACE: Duration = Duration::from_secs(30);

/// 130 random bits in the letters that the name of a role can have.
fn random_text() -> Result<String> {
    let mut bytes = [0; 26];
    openssl::rand::rand_bytes(&mut bytes).context("no random name for a role")?;
    let letters = b"abcdefghijklmnopqrstuvwxyz234567";
    let letter = |byte| char::from(letters[usize::from(byte % 32)]);
    Ok(bytes.map(letter).iter().collect())
}

#[derive(Clone)]
pub struct StandIns {
    emulator: Arc<Emulator>,
    grants: Arc<Grants>,
    /// Ends with the simulator.
    ctx: Ctx,
    /// Of the names of the roles that this simulator makes.
    prefix: Arc<str>,
    /// Nothing once the simulator ends.
    workers: Arc<Mutex<Option<Vec<JoinHandle<()>>>>>,
}

impl StandIns {
    pub fn open(start: &Start) -> Result<Self> {
        Ok(Self {
            emulator: start.emulator.clone(),
            grants: start.grants.clone(),
            ctx: Ctx::until_stopped(start.stop.clone()),
            prefix: format!("tenka-{}-", random_text()?).into(),
            workers: Arc::new(Mutex::new(Some(Vec::new()))),
        })
    }

    /// Takes care of the roles that an earlier simulator left behind.
    pub fn resume(&self) {
        let roles = self.clone();
        self.work("left stand-in roles", move || roles.take_over());
    }

    /// Waits for the workers, which end when the simulator stops. Call it after that,
    /// in a thread that may block. `resume` of the next start finds what is left.
    pub fn close(&self) {
        let mut workers = self.workers.lock().unwrap_or_else(PoisonError::into_inner);
        let left = workers.take();
        drop(workers);
        for worker in left.into_iter().flatten() {
            if worker.join().is_err() {
                say(format_args!("the work for a stand-in role failed"));
            }
        }
    }

    #[expect(clippy::disallowed_methods, reason = "a wait for the native emulator")]
    fn work(&self, name: &str, task: impl FnOnce() + Send + 'static) {
        let mut workers = self.workers.lock().unwrap_or_else(PoisonError::into_inner);
        let Some(workers) = workers.as_mut().filter(|_| !self.ctx.ended()) else {
            return;
        };
        workers.retain(|worker| !worker.is_finished());
        match Builder::new().name(name.into()).spawn(task) {
            Ok(worker) => workers.push(worker),
            Err(error) => say(format_args!("cannot start the work for {name}: {error}")),
        }
    }

    /// Makes the role and starts its session.
    pub(super) fn create(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        session: &Grant,
        caller: &Caller,
        settled: &str,
    ) -> Result<Made> {
        let emulator = &*self.emulator;
        let purpose = if stack.is_empty() {
            ONCE.into()
        } else {
            format!("{PURPOSE}{region} {stack}")
        };
        let mut operator = String::new();
        let identity = read::operator(emulator, ctx, region)?;
        write_string(&identity, Html::Escape, &mut operator);
        let trust = format!(
            r#"{{"Statement":{{"Action":"sts:AssumeRole","Effect":"Allow","Principal":{{"AWS":{operator}}}}},"Version":"2012-10-17"}}"#
        );
        let name = format!("{}{}", self.prefix, random_text()?);
        let mut form = ask(
            "CreateRole",
            &[
                ("RoleName", &name),
                ("Path", PATH),
                ("AssumeRolePolicyDocument", &trust),
                ("MaxSessionDuration", SESSION),
                ("Description", &purpose),
            ],
        );
        let boundary = caller.role.boundaries.join(" ");
        if !boundary.is_empty() {
            form.set("PermissionsBoundary", boundary); // IAM refuses more than one.
        }
        // Only AWS can set the others.
        let tags = caller.role.tags.iter();
        let tags = tags.filter(|(key, _)| !key.starts_with("aws:"));
        for (i, (key, value)) in tags.enumerate() {
            form.set(format!("Tags.member.{}.Key", i + 1), key);
            form.set(format!("Tags.member.{}.Value", i + 1), value);
        }
        let mut steps = vec![form];
        let put = |policy: &str, document: &str| {
            let fields = [
                ("RoleName", name.as_str()),
                ("PolicyName", policy),
                ("PolicyDocument", document),
            ];
            ask("PutRolePolicy", &fields)
        };
        for policy in caller.policies.iter().filter(|policy| !policy.limits) {
            steps.push(if policy.inline {
                put(&policy.name, &policy.document)
            } else {
                let fields = [("RoleName", name.as_str()), ("PolicyArn", &policy.name)];
                ask("AttachRolePolicy", &fields)
            });
        }
        steps.push(put(&name, settled));
        // From here on, the role goes if a step fails.
        let task = Task {
            owner: self.clone(),
            name: name.clone(),
            region: region.into(),
            stack: stack.into(),
            loan: None,
        };
        let mut made = Made {
            signer: Signer {
                key: String::new(),
                secret: String::new(),
                token: String::new(),
            },
            name: name.clone(),
            task: Cell::new(Some(task)),
        };
        for step in &steps {
            self.change_role(ctx, region, step)?;
        }
        let assume = Form::of([
            ("Action", "AssumeRole"),
            ("Version", "2011-06-15"),
            (
                "RoleArn",
                &format!("arn:aws:iam::{}:role{PATH}{name}", caller.account()),
            ),
            ("RoleSessionName", &caller.principal.session),
            ("DurationSeconds", SESSION),
        ]);
        let (data, status) = emulator.query(ctx, region, "sts", &assume)?;
        let whole = |issued: &Issued| {
            let signer = &issued.signer;
            ![&signer.key, &signer.secret, &signer.token].contains(&&String::new())
        };
        let issued = (status == 200).then_some(&data);
        let issued = issued.and_then(|data| Issued::parse(data)).filter(whole);
        let issued =
            issued.with_context(|| format!("cannot assume the role {name} (HTTP {status})"))?;
        made.signer = issued.signer.clone();
        // What Tenka does for the stack is still a matter of the caller's role.
        let loan = self
            .grants
            .lend(issued.signer, &session.session, issued.until);
        if let Some(task) = made.task.get_mut() {
            task.loan = Some(loan);
        }
        Ok(made)
    }

    /// Sends a request to IAM. Something that does not exist is already gone.
    fn change_role(&self, ctx: &Ctx, region: &str, form: &Form) -> Result<()> {
        let (data, status) = self.emulator.query(ctx, region, "iam", form)?;
        let code = xml(&data, |root| text_at(root, "Error>Code")).unwrap_or_default();
        let action = form.get("Action");
        let gone =
            code == "NoSuchEntity" && !["PutRolePolicy", "AttachRolePolicy"].contains(&action);
        ensure!(
            status == 200 || gone,
            "the AWS Emulator refused {action} (HTTP {status}, {code})"
        );
        Ok(())
    }

    /// Waits until nothing changes the stack. It tells false if the simulator stops
    /// first.
    #[expect(clippy::disallowed_methods, reason = "a wait for the native emulator")]
    fn rest(&self, region: &str, stack: &str) -> bool {
        let (mut seen, start) = (false, Instant::now());
        loop {
            let state = Stack::read(&self.emulator, &self.ctx, region, stack);
            let moving = matches!(&state, Ok(Some(stack)) if stack.moves());
            seen |= moving;
            if state.is_ok() && !moving && (seen || start.elapsed() >= GRACE) {
                return true;
            }
            if self.ctx.pause(PAUSE).is_err() {
                return false;
            }
        }
    }

    /// Deletes a role and tries again until it is gone.
    fn remove(&self, region: &str, name: &str) {
        while let Err(error) = self.delete(region, name) {
            say(format_args!(
                "cannot remove the role {name} from the AWS Emulator yet: {error:#}"
            ));
            if self.ctx.pause(GRACE).is_err() {
                return;
            }
        }
    }

    fn delete(&self, region: &str, name: &str) -> Result<()> {
        let (emulator, ctx) = (&*self.emulator, &self.ctx);
        let role = [("RoleName", name)];
        let change = |form| self.change_role(ctx, region, &form);
        let policies = match read::policies(emulator, ctx, region, name, &[]) {
            Ok(policies) => policies,
            Err(error) => {
                let known = iam(emulator, ctx, region, &ask("GetRole", &role), |root| {
                    Some(at(root, "GetRoleResult>Role").len())
                });
                return match known {
                    // It was already gone.
                    Err(_) if change(ask("DeleteRole", &role)).is_ok() => Ok(()),
                    _ => Err(error),
                };
            }
        };
        for policy in &policies {
            let (action, field) = if policy.inline {
                ("DeleteRolePolicy", "PolicyName")
            } else {
                ("DetachRolePolicy", "PolicyArn")
            };
            change(ask(action, &[("RoleName", name), (field, &policy.name)]))?;
        }
        change(ask("DeleteRole", &role))
    }
}

/// What is left to do for a role.
struct Task {
    owner: StandIns,
    name: String,
    region: String,
    /// The one that the role changes, or nothing.
    stack: String,
    loan: Option<Loan>,
}

impl Task {
    /// Removes the role in the background.
    fn leave(self) {
        let owner = self.owner.clone();
        owner.work("a stand-in role", move || self.remove());
    }

    fn remove(self) {
        drop(self.loan);
        self.owner.remove(&self.region, &self.name);
    }

    /// Decides how long the role stays. A request without an answer can have started
    /// the change.
    fn sent(self, refused: bool) {
        if refused {
            return self.leave();
        }
        let owner = self.owner.clone();
        owner.work("the stand-in role of a stack", move || {
            if self.owner.rest(&self.region, &self.stack) {
                self.remove();
            }
        });
    }
}

/// A role that signs one request. It goes if nobody tells that the request was sent.
pub(super) struct Made {
    pub signer: Signer,
    pub name: String,
    task: Cell<Option<Task>>,
}

impl StandIn for Made {
    fn signer(&self) -> &Signer {
        &self.signer
    }

    fn sent(&self, refused: bool) {
        if let Some(task) = self.task.take() {
            task.sent(refused);
        }
    }
}

impl Drop for Made {
    fn drop(&mut self) {
        if let Some(task) = self.task.take() {
            task.leave();
        }
    }
}

impl Conditions for StandIns {
    fn for_change(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Grant,
        body: Vec<u8>,
    ) -> Result<(Option<StoodIn>, Vec<u8>)> {
        let (made, body) = self.change(ctx, region, caller, body)?;
        Ok((made.map(|made| Box::new(made) as StoodIn), body))
    }

    fn repeatable(&self, request: &Input, signature: &Signature, caller: &Grant) -> bool {
        repeat::repeatable(request, signature, caller)
    }

    fn repeat(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        caller: &Grant,
        body: &[u8],
        answer: Reply,
    ) -> Result<Reply> {
        let asked = repeat::Asked {
            emulator: &self.emulator,
            request,
            signature,
            caller,
            body,
        };
        repeat::repeat(self, ctx, &asked, answer)
    }
}
